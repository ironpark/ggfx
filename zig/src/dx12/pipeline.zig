const std = @import("std");
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const vertex_cache = @import("../vertex_cache.zig");
const win32 = @import("win32.zig");
const d3d12 = @import("d3d12.zig");
const dxgi = @import("dxgi.zig");
const d3dcompiler = @import("d3dcompiler.zig");
const policy = @import("policy.zig");

const Allocator = std.mem.Allocator;
const Error = errors.Error;
const Diag = errors.Diag;

/// Vertex input layout matching ggfx vertex format (12 floats = 48 bytes per vertex):
/// LOC0: float2 (pos), LOC1: float2 (tex), LOC2: float4 (color), LOC3: float4 (custom)
pub const vertex_stride_bytes: u32 = 12 * @sizeOf(f32);

pub const input_elements = [_]d3d12.D3D12_INPUT_ELEMENT_DESC{
    .{
        .SemanticName = "LOC",
        .SemanticIndex = 0,
        .Format = dxgi.DXGI_FORMAT_R32G32_FLOAT,
        .InputSlot = 0,
        .AlignedByteOffset = d3d12.D3D12_APPEND_ALIGNED_ELEMENT,
        .InputSlotClass = d3d12.D3D12_INPUT_CLASSIFICATION_PER_VERTEX_DATA,
        .InstanceDataStepRate = 0,
    },
    .{
        .SemanticName = "LOC",
        .SemanticIndex = 1,
        .Format = dxgi.DXGI_FORMAT_R32G32_FLOAT,
        .InputSlot = 0,
        .AlignedByteOffset = d3d12.D3D12_APPEND_ALIGNED_ELEMENT,
        .InputSlotClass = d3d12.D3D12_INPUT_CLASSIFICATION_PER_VERTEX_DATA,
        .InstanceDataStepRate = 0,
    },
    .{
        .SemanticName = "LOC",
        .SemanticIndex = 2,
        .Format = dxgi.DXGI_FORMAT_R32G32B32A32_FLOAT,
        .InputSlot = 0,
        .AlignedByteOffset = d3d12.D3D12_APPEND_ALIGNED_ELEMENT,
        .InputSlotClass = d3d12.D3D12_INPUT_CLASSIFICATION_PER_VERTEX_DATA,
        .InstanceDataStepRate = 0,
    },
    .{
        .SemanticName = "LOC",
        .SemanticIndex = 3,
        .Format = dxgi.DXGI_FORMAT_R32G32B32A32_FLOAT,
        .InputSlot = 0,
        .AlignedByteOffset = d3d12.D3D12_APPEND_ALIGNED_ELEMENT,
        .InputSlotClass = d3d12.D3D12_INPUT_CLASSIFICATION_PER_VERTEX_DATA,
        .InstanceDataStepRate = 0,
    },
};

pub const OwnedBytecode = union(enum) {
    blob: *d3dcompiler.ID3DBlob,
    owned: []u8,

    pub fn slice(self: OwnedBytecode) []const u8 {
        return switch (self) {
            .blob => |b| b.slice(),
            .owned => |buf| buf,
        };
    }

    pub fn deinit(self: *OwnedBytecode, gpa: Allocator) void {
        switch (self.*) {
            .blob => |b| _ = b.release(),
            .owned => |buf| gpa.free(buf),
        }
    }
};

pub const PsoKey = policy.PsoKey;

pub const Shader = struct {
    texture_count: u32,
    user_uniform_dwords: u32 = 0,
    user_cb_size: u32,
    flags: u32,
    /// For 2D shaders, borrowed from PipelineCache.vs_cache; for 3D shaders (`abi.shader_is_3d`),
    /// points into `owned_vs` so custom 3D vertex shaders are freed on `disposeShader`.
    vs_bytecode: []const u8,
    owned_vs: ?OwnedBytecode = null,
    ps_bytecode: OwnedBytecode,
    psos: std.AutoHashMapUnmanaged(u64, *d3d12.ID3D12PipelineState) = .empty,

    pub inline fn is3D(self: *const Shader) bool {
        return (self.flags & abi.shader_is_3d) != 0;
    }

    pub fn deinit(self: *Shader, gpa: Allocator, live_pipelines: *u64) void {
        var it = self.psos.valueIterator();
        while (it.next()) |pso_ptr| {
            _ = pso_ptr.*.release();
            if (live_pipelines.* > 0) live_pipelines.* -= 1;
        }
        self.psos.deinit(gpa);
        self.ps_bytecode.deinit(gpa);
        if (self.owned_vs) |*ovs| {
            ovs.deinit(gpa);
            self.owned_vs = null;
        }
    }
};

fn destroyOwnedBytecode(gpa: Allocator, entry: *OwnedBytecode) void {
    entry.deinit(gpa);
}

pub const PipelineCache = struct {
    root_signature: *d3d12.ID3D12RootSignature,
    allow_dxil: bool,
    vs_cache: vertex_cache.VertexStageCache(OwnedBytecode) = .{},

    pub fn init(
        device: *d3d12.ID3D12Device,
        d3d12_lib: *const d3d12.D3D12Lib,
        allow_dxil: bool,
        diag: *Diag,
    ) Error!PipelineCache {
        // Root Signature v1.0 (§4.2):
        //   [0] Root CBV b0 (VISIBILITY_ALL) — internal uniforms
        //   [1] Root CBV b1 (VISIBILITY_ALL) — user uniforms (read by both PS and 3D VS)
        //   [2] Descriptor Table SRV t0..t3 (VISIBILITY_PIXEL) — source textures
        const srv_range = [1]d3d12.D3D12_DESCRIPTOR_RANGE{.{
            .RangeType = d3d12.D3D12_DESCRIPTOR_RANGE_TYPE_SRV,
            .NumDescriptors = abi.max_src_images,
            .BaseShaderRegister = 0,
            .RegisterSpace = 0,
            .OffsetInDescriptorsFromTableStart = 0,
        }};

        const root_params = [3]d3d12.D3D12_ROOT_PARAMETER{
            .{
                .ParameterType = d3d12.D3D12_ROOT_PARAMETER_TYPE_CBV,
                .u = .{ .Descriptor = .{ .ShaderRegister = 0, .RegisterSpace = 0 } },
                .ShaderVisibility = d3d12.D3D12_SHADER_VISIBILITY_ALL,
            },
            .{
                .ParameterType = d3d12.D3D12_ROOT_PARAMETER_TYPE_CBV,
                .u = .{ .Descriptor = .{ .ShaderRegister = 1, .RegisterSpace = 0 } },
                .ShaderVisibility = d3d12.D3D12_SHADER_VISIBILITY_ALL,
            },
            .{
                .ParameterType = d3d12.D3D12_ROOT_PARAMETER_TYPE_DESCRIPTOR_TABLE,
                .u = .{ .DescriptorTable = .{ .NumDescriptorRanges = 1, .pDescriptorRanges = &srv_range } },
                .ShaderVisibility = d3d12.D3D12_SHADER_VISIBILITY_PIXEL,
            },
        };

        const rs_desc = d3d12.D3D12_ROOT_SIGNATURE_DESC{
            .NumParameters = root_params.len,
            .pParameters = &root_params,
            .NumStaticSamplers = 0,
            .pStaticSamplers = null,
            .Flags = d3d12.D3D12_ROOT_SIGNATURE_FLAG_ALLOW_INPUT_ASSEMBLER_INPUT_LAYOUT,
        };

        var sig_blob: ?*d3dcompiler.ID3DBlob = null;
        var err_blob: ?*d3dcompiler.ID3DBlob = null;
        defer if (err_blob) |eb| {
            _ = eb.release();
        };

        const ser_hr = d3d12_lib.serialize_root_signature(
            &rs_desc,
            d3d12.D3D_ROOT_SIGNATURE_VERSION_1_0,
            &sig_blob,
            &err_blob,
        );
        if (win32.failed(ser_hr) or sig_blob == null) {
            if (sig_blob) |sb| _ = sb.release();
            if (err_blob) |eb| {
                const msg = std.mem.trimEnd(u8, eb.slice(), "\r\n\x00 ");
                diag.print("directx: D3D12SerializeRootSignature failed (0x{x:0>8}): {s}", .{
                    win32.hrHex(ser_hr),
                    msg,
                });
            } else {
                diag.print("directx: D3D12SerializeRootSignature failed (0x{x:0>8})", .{win32.hrHex(ser_hr)});
            }
            return win32.hrToError(ser_hr);
        }
        const blob = sig_blob.?;
        defer _ = blob.release();

        const blob_ptr = blob.getBufferPointer() orelse {
            diag.set("directx: serialized root signature blob has null pointer");
            return error.Internal;
        };
        var rs: ?*d3d12.ID3D12RootSignature = null;
        const create_hr = device.createRootSignature(0, blob_ptr, blob.getBufferSize(), &rs);
        if (win32.failed(create_hr) or rs == null) {
            diag.print("directx: CreateRootSignature failed (0x{x:0>8})", .{win32.hrHex(create_hr)});
            return win32.hrToError(create_hr);
        }

        return .{
            .root_signature = rs.?,
            .allow_dxil = allow_dxil,
        };
    }

    pub fn deinit(self: *PipelineCache, gpa: Allocator) void {
        self.vs_cache.deinit(gpa, gpa, destroyOwnedBytecode);
        _ = self.root_signature.release();
    }

    pub fn compileShader(
        self: *PipelineCache,
        gpa: Allocator,
        compiler: *const d3dcompiler.CompilerLib,
        desc: *const abi.ShaderDesc,
        diag: *Diag,
    ) Error!Shader {
        if (desc.texture_count > abi.max_src_images) {
            diag.print("directx: shader texture_count {d} > {d}", .{ desc.texture_count, abi.max_src_images });
            return error.InvalidArgument;
        }
        const user_cb_size = policy.validateUserUniformDwords(desc.user_uniform_dwords) catch {
            diag.print("directx: shader user_uniform_dwords {d} > {d}", .{
                desc.user_uniform_dwords,
                abi.max_user_uniform_dwords,
            });
            return error.InvalidArgument;
        };
        if (desc.vertex.code == null or desc.vertex.code_len == 0) {
            diag.set("directx: vertex shader code is empty");
            return error.InvalidArgument;
        }
        if (desc.fragment.code == null or desc.fragment.code_len == 0) {
            diag.set("directx: fragment shader code is empty");
            return error.InvalidArgument;
        }

        const format: abi.ShaderFormat = @fromBackingInt(@intCast(desc.format));
        switch (format) {
            .hlsl, .dxbc => {},
            .dxil => {
                if (!self.allow_dxil) {
                    diag.set("directx: DXIL shaders require GGFX_DEVICE_ALLOW_DXIL");
                    return error.Unsupported;
                }
            },
            else => {
                diag.print("directx: unsupported shader format {d}", .{desc.format});
                return error.Unsupported;
            },
        }

        const vs_len = std.math.cast(usize, desc.vertex.code_len) orelse return error.InvalidArgument;
        const ps_len = std.math.cast(usize, desc.fragment.code_len) orelse return error.InvalidArgument;
        const vs_code = desc.vertex.code.?[0..vs_len];
        const ps_code = desc.fragment.code.?[0..ps_len];

        const vs_entry: [*:0]const u8 = desc.vertex.entry orelse "main";
        const ps_entry: [*:0]const u8 = desc.fragment.entry orelse "main";
        const vs_entry_slice = std.mem.span(vs_entry);

        const is_3d = (desc.flags & abi.shader_is_3d) != 0;

        // Vertex shader bytecode:
        // - 3D shaders own their compiled custom vertex shader bytecode (freed on disposeShader).
        // - 2D shaders share cached VS bytecode in `self.vs_cache` across the device.
        var owned_vs: ?OwnedBytecode = null;
        errdefer if (owned_vs) |*ovs| ovs.deinit(gpa);

        const vs_bytecode: []const u8 = if (is_3d) blk: {
            const compiled_vs: OwnedBytecode = switch (format) {
                .hlsl => .{ .blob = try compiler.compile(vs_code, vs_entry, "vs_5_0", diag) },
                .dxbc, .dxil => .{ .owned = gpa.dupe(u8, vs_code) catch return error.OutOfMemory },
                else => unreachable,
            };
            owned_vs = compiled_vs;
            break :blk compiled_vs.slice();
        } else if (self.vs_cache.getPtr(vs_code, vs_entry_slice, desc.format)) |cached|
            cached.slice()
        else blk: {
            var compiled_vs: OwnedBytecode = switch (format) {
                .hlsl => .{ .blob = try compiler.compile(vs_code, vs_entry, "vs_5_0", diag) },
                .dxbc, .dxil => .{ .owned = gpa.dupe(u8, vs_code) catch return error.OutOfMemory },
                else => unreachable,
            };
            errdefer compiled_vs.deinit(gpa);
            const s = compiled_vs.slice();
            try self.vs_cache.put(gpa, vs_code, vs_entry_slice, desc.format, compiled_vs);
            break :blk s;
        };

        // Pixel shader bytecode (owned by Shader).
        var ps_bytecode: OwnedBytecode = switch (format) {
            .hlsl => .{ .blob = try compiler.compile(ps_code, ps_entry, "ps_5_0", diag) },
            .dxbc, .dxil => .{ .owned = gpa.dupe(u8, ps_code) catch return error.OutOfMemory },
            else => unreachable,
        };
        errdefer ps_bytecode.deinit(gpa);

        return .{
            .texture_count = desc.texture_count,
            .user_uniform_dwords = desc.user_uniform_dwords,
            .user_cb_size = user_cb_size,
            .flags = desc.flags,
            .vs_bytecode = vs_bytecode,
            .owned_vs = owned_vs,
            .ps_bytecode = ps_bytecode,
        };
    }

    pub fn getOrCreatePsoByKey(
        self: *PipelineCache,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        shader: *Shader,
        key: PsoKey,
        live_pipelines: *u64,
        diag: *Diag,
    ) Error!*d3d12.ID3D12PipelineState {
        const raw_key = key.asU64();
        if (shader.psos.get(raw_key)) |existing| {
            return existing;
        }

        const pso_desc = try buildPsoDesc(
            self.root_signature,
            shader.vs_bytecode,
            shader.ps_bytecode.slice(),
            shader.is3D(),
            key,
            diag,
        );

        var pso: ?*d3d12.ID3D12PipelineState = null;
        const hr = device.createGraphicsPipelineState(&pso_desc, &pso);
        if (win32.failed(hr) or pso == null) {
            diag.print("directx: CreateGraphicsPipelineState failed (0x{x:0>8})", .{win32.hrHex(hr)});
            return win32.hrToError(hr);
        }
        const created = pso.?;
        shader.psos.put(gpa, raw_key, created) catch {
            _ = created.release();
            return error.OutOfMemory;
        };
        live_pipelines.* += 1;
        return created;
    }

    pub fn getOrCreatePso(
        self: *PipelineCache,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        shader: *Shader,
        blend: abi.Blend,
        rtv_format: dxgi.DXGI_FORMAT,
        has_depth: bool,
        render_state: abi.RenderState,
        live_pipelines: *u64,
        diag: *Diag,
    ) Error!*d3d12.ID3D12PipelineState {
        const key = PsoKey.init(blend, rtv_format, has_depth, render_state) catch |err| {
            diag.set("directx: invalid blend or render state");
            return err;
        };
        return self.getOrCreatePsoByKey(gpa, device, shader, key, live_pipelines, diag);
    }
};

/// Builds a `D3D12_GRAPHICS_PIPELINE_STATE_DESC` matching Go DX12 (`pipeline12_windows.go`).
pub fn buildPsoDesc(
    root_signature: ?*d3d12.ID3D12RootSignature,
    vs_bytes: []const u8,
    ps_bytes: []const u8,
    is_3d: bool,
    key: PsoKey,
    diag: *Diag,
) Error!d3d12.D3D12_GRAPHICS_PIPELINE_STATE_DESC {
    const src_rgb = try blendFactorToD3D12(key.src_rgb, false, diag);
    const dst_rgb = try blendFactorToD3D12(key.dst_rgb, false, diag);
    const op_rgb = try blendOpToD3D12(key.op_rgb, diag);
    const src_a = try blendFactorToD3D12(key.src_a, true, diag);
    const dst_a = try blendFactorToD3D12(key.dst_a, true, diag);
    const op_a = try blendOpToD3D12(key.op_a, diag);
    const cull_mode = try cullModeToD3D12(key.cull_mode, diag);

    const depth_active = key.has_depth and (key.depth_func != @backingInt(abi.DepthFunc.none) or key.depth_write);
    const depth_enable: win32.BOOL = if (depth_active) 1 else 0;
    const depth_write_mask: d3d12.D3D12_DEPTH_WRITE_MASK = if (depth_active and key.depth_write)
        d3d12.D3D12_DEPTH_WRITE_MASK_ALL
    else
        d3d12.D3D12_DEPTH_WRITE_MASK_ZERO;
    const depth_func: d3d12.D3D12_COMPARISON_FUNC = if (depth_active)
        try depthFuncToD3D12(key.depth_func, diag)
    else
        d3d12.D3D12_COMPARISON_FUNC_ALWAYS;
    const depth_clip_enable: win32.BOOL = if (is_3d or depth_enable != 0) 1 else 0;
    const front_ccw: win32.BOOL = if (is_3d) 1 else 0;

    var pso_desc = d3d12.D3D12_GRAPHICS_PIPELINE_STATE_DESC{
        .pRootSignature = root_signature,
        .VS = .{
            .pShaderBytecode = vs_bytes.ptr,
            .BytecodeLength = vs_bytes.len,
        },
        .PS = .{
            .pShaderBytecode = ps_bytes.ptr,
            .BytecodeLength = ps_bytes.len,
        },
        .BlendState = .{
            .AlphaToCoverageEnable = 0,
            .IndependentBlendEnable = 0,
            .RenderTarget = @splat(.{}),
        },
        .SampleMask = 0xFFFF_FFFF,
        .RasterizerState = .{
            .FillMode = d3d12.D3D12_FILL_MODE_SOLID,
            .CullMode = cull_mode,
            .FrontCounterClockwise = front_ccw,
            .DepthBias = d3d12.D3D12_DEFAULT_DEPTH_BIAS,
            .DepthBiasClamp = d3d12.D3D12_DEFAULT_DEPTH_BIAS_CLAMP,
            .SlopeScaledDepthBias = d3d12.D3D12_DEFAULT_SLOPE_SCALED_DEPTH_BIAS,
            .DepthClipEnable = depth_clip_enable,
            .MultisampleEnable = 0,
            .AntialiasedLineEnable = 0,
            .ForcedSampleCount = 0,
            .ConservativeRaster = d3d12.D3D12_CONSERVATIVE_RASTERIZATION_MODE_OFF,
        },
        .DepthStencilState = .{
            .DepthEnable = depth_enable,
            .DepthWriteMask = depth_write_mask,
            .DepthFunc = depth_func,
            .StencilEnable = 0,
            .StencilReadMask = 0xFF,
            .StencilWriteMask = 0xFF,
            .FrontFace = .{},
            .BackFace = .{},
        },
        .InputLayout = .{
            .pInputElementDescs = &input_elements,
            .NumElements = input_elements.len,
        },
        .IBStripCutValue = d3d12.D3D12_INDEX_BUFFER_STRIP_CUT_VALUE_DISABLED,
        .PrimitiveTopologyType = d3d12.D3D12_PRIMITIVE_TOPOLOGY_TYPE_TRIANGLE,
        .NumRenderTargets = 1,
        .RTVFormats = @splat(dxgi.DXGI_FORMAT_UNKNOWN),
        .DSVFormat = if (key.has_depth) dxgi.DXGI_FORMAT_D32_FLOAT else dxgi.DXGI_FORMAT_UNKNOWN,
        .SampleDesc = .{ .Count = 1, .Quality = 0 },
        .NodeMask = 0,
        .CachedPSO = .{},
        .Flags = d3d12.D3D12_PIPELINE_STATE_FLAG_NONE,
    };
    pso_desc.BlendState.RenderTarget[0] = .{
        .BlendEnable = if (key.isOpaqueBlendCopy()) 0 else 1,
        .LogicOpEnable = 0,
        .SrcBlend = src_rgb,
        .DestBlend = dst_rgb,
        .BlendOp = op_rgb,
        .SrcBlendAlpha = src_a,
        .DestBlendAlpha = dst_a,
        .BlendOpAlpha = op_a,
        .LogicOp = d3d12.D3D12_LOGIC_OP_NOOP,
        .RenderTargetWriteMask = d3d12.D3D12_COLOR_WRITE_ENABLE_ALL,
    };
    pso_desc.RTVFormats[0] = key.rtv_format;
    return pso_desc;
}

pub fn cullModeToD3D12(mode: u8, diag: *Diag) Error!d3d12.D3D12_CULL_MODE {
    return switch (mode) {
        @backingInt(abi.CullMode.none) => d3d12.D3D12_CULL_MODE_NONE,
        @backingInt(abi.CullMode.back) => d3d12.D3D12_CULL_MODE_BACK,
        @backingInt(abi.CullMode.front) => d3d12.D3D12_CULL_MODE_FRONT,
        else => {
            diag.print("directx: invalid cull mode {d}", .{mode});
            return error.InvalidArgument;
        },
    };
}

pub fn depthFuncToD3D12(func: u8, diag: *Diag) Error!d3d12.D3D12_COMPARISON_FUNC {
    return switch (func) {
        @backingInt(abi.DepthFunc.none), @backingInt(abi.DepthFunc.always) => d3d12.D3D12_COMPARISON_FUNC_ALWAYS,
        @backingInt(abi.DepthFunc.less) => d3d12.D3D12_COMPARISON_FUNC_LESS,
        @backingInt(abi.DepthFunc.less_equal) => d3d12.D3D12_COMPARISON_FUNC_LESS_EQUAL,
        @backingInt(abi.DepthFunc.greater) => d3d12.D3D12_COMPARISON_FUNC_GREATER,
        @backingInt(abi.DepthFunc.greater_equal) => d3d12.D3D12_COMPARISON_FUNC_GREATER_EQUAL,
        @backingInt(abi.DepthFunc.equal) => d3d12.D3D12_COMPARISON_FUNC_EQUAL,
        else => {
            diag.print("directx: invalid depth func {d}", .{func});
            return error.InvalidArgument;
        },
    };
}

pub fn blendFactorToD3D12(factor: u8, alpha: bool, diag: *Diag) Error!d3d12.D3D12_BLEND {
    return switch (factor) {
        0 => d3d12.D3D12_BLEND_ZERO,
        1 => d3d12.D3D12_BLEND_ONE,
        2 => if (alpha) d3d12.D3D12_BLEND_SRC_ALPHA else d3d12.D3D12_BLEND_SRC_COLOR,
        3 => if (alpha) d3d12.D3D12_BLEND_INV_SRC_ALPHA else d3d12.D3D12_BLEND_INV_SRC_COLOR,
        4 => d3d12.D3D12_BLEND_SRC_ALPHA,
        5 => d3d12.D3D12_BLEND_INV_SRC_ALPHA,
        6 => if (alpha) d3d12.D3D12_BLEND_DEST_ALPHA else d3d12.D3D12_BLEND_DEST_COLOR,
        7 => if (alpha) d3d12.D3D12_BLEND_INV_DEST_ALPHA else d3d12.D3D12_BLEND_INV_DEST_COLOR,
        8 => d3d12.D3D12_BLEND_DEST_ALPHA,
        9 => d3d12.D3D12_BLEND_INV_DEST_ALPHA,
        10 => d3d12.D3D12_BLEND_SRC_ALPHA_SAT,
        else => {
            diag.print("directx: invalid blend factor {d}", .{factor});
            return error.InvalidArgument;
        },
    };
}

pub fn blendOpToD3D12(op: u8, diag: *Diag) Error!d3d12.D3D12_BLEND_OP {
    return switch (op) {
        0 => d3d12.D3D12_BLEND_OP_ADD,
        1 => d3d12.D3D12_BLEND_OP_SUBTRACT,
        2 => d3d12.D3D12_BLEND_OP_REV_SUBTRACT,
        3 => d3d12.D3D12_BLEND_OP_MIN,
        4 => d3d12.D3D12_BLEND_OP_MAX,
        else => {
            diag.print("directx: invalid blend operation {d}", .{op});
            return error.InvalidArgument;
        },
    };
}

test "PsoKey and buildPsoDesc match Go DX12 3D/Depth/Cull conventions" {
    var diag = Diag.none();
    const blend = abi.Blend{
        .src_rgb = 1,
        .src_a = 1,
        .dst_rgb = 5,
        .dst_a = 5,
        .op_rgb = 0,
        .op_a = 0,
    };
    const dummy_vs = "vs";
    const dummy_ps = "ps";

    // 2D without depth: depth disabled, CCW off, depth clip off, DSVFormat UNKNOWN.
    const k2d = try PsoKey.init(blend, dxgi.DXGI_FORMAT_R8G8B8A8_UNORM, false, .{
        .depth_func = @backingInt(abi.DepthFunc.less),
        .depth_write = 1,
        .cull_mode = @backingInt(abi.CullMode.none),
    });
    // Non-depth target normalizes depth_func and depth_write off in key.
    try std.testing.expectEqual(@as(u8, @backingInt(abi.DepthFunc.none)), k2d.depth_func);
    try std.testing.expect(!k2d.depth_write);
    const d2d = try buildPsoDesc(null, dummy_vs, dummy_ps, false, k2d, &diag);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d2d.BlendState.RenderTarget[0].BlendEnable);
    try std.testing.expectEqual(@as(win32.BOOL, 0), d2d.DepthStencilState.DepthEnable);
    try std.testing.expectEqual(d3d12.D3D12_DEPTH_WRITE_MASK_ZERO, d2d.DepthStencilState.DepthWriteMask);
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_ALWAYS, d2d.DepthStencilState.DepthFunc);
    try std.testing.expectEqual(d3d12.D3D12_CULL_MODE_NONE, d2d.RasterizerState.CullMode);
    try std.testing.expectEqual(@as(win32.BOOL, 0), d2d.RasterizerState.FrontCounterClockwise);
    try std.testing.expectEqual(@as(win32.BOOL, 0), d2d.RasterizerState.DepthClipEnable);
    try std.testing.expectEqual(dxgi.DXGI_FORMAT_UNKNOWN, d2d.DSVFormat);

    // 3D with depth + DepthLess + DepthWrite + CullBack.
    const k3d = try PsoKey.init(blend, dxgi.DXGI_FORMAT_R8G8B8A8_UNORM, true, .{
        .depth_func = @backingInt(abi.DepthFunc.less),
        .depth_write = 1,
        .cull_mode = @backingInt(abi.CullMode.back),
    });
    const d3d = try buildPsoDesc(null, dummy_vs, dummy_ps, true, k3d, &diag);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d3d.DepthStencilState.DepthEnable);
    try std.testing.expectEqual(d3d12.D3D12_DEPTH_WRITE_MASK_ALL, d3d.DepthStencilState.DepthWriteMask);
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_LESS, d3d.DepthStencilState.DepthFunc);
    try std.testing.expectEqual(d3d12.D3D12_CULL_MODE_BACK, d3d.RasterizerState.CullMode);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d3d.RasterizerState.FrontCounterClockwise);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d3d.RasterizerState.DepthClipEnable);
    try std.testing.expectEqual(dxgi.DXGI_FORMAT_D32_FLOAT, d3d.DSVFormat);

    // 3D without depth + CullFront still sets FrontCounterClockwise=1 and DepthClipEnable=1.
    const k3d_nodepth = try PsoKey.init(blend, dxgi.DXGI_FORMAT_B8G8R8A8_UNORM, false, .{
        .depth_func = @backingInt(abi.DepthFunc.none),
        .depth_write = 0,
        .cull_mode = @backingInt(abi.CullMode.front),
    });
    const d3d_nd = try buildPsoDesc(null, dummy_vs, dummy_ps, true, k3d_nodepth, &diag);
    try std.testing.expectEqual(@as(win32.BOOL, 0), d3d_nd.DepthStencilState.DepthEnable);
    try std.testing.expectEqual(d3d12.D3D12_CULL_MODE_FRONT, d3d_nd.RasterizerState.CullMode);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d3d_nd.RasterizerState.FrontCounterClockwise);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d3d_nd.RasterizerState.DepthClipEnable);
    try std.testing.expectEqual(dxgi.DXGI_FORMAT_UNKNOWN, d3d_nd.DSVFormat);

    // DepthWrite=1 with DepthFunc=none on depth target enables depth with ALWAYS func.
    const k_write_only = try PsoKey.init(blend, dxgi.DXGI_FORMAT_R8G8B8A8_UNORM, true, .{
        .depth_func = @backingInt(abi.DepthFunc.none),
        .depth_write = 1,
        .cull_mode = @backingInt(abi.CullMode.none),
    });
    const d_wo = try buildPsoDesc(null, dummy_vs, dummy_ps, false, k_write_only, &diag);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d_wo.DepthStencilState.DepthEnable);
    try std.testing.expectEqual(d3d12.D3D12_DEPTH_WRITE_MASK_ALL, d_wo.DepthStencilState.DepthWriteMask);
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_ALWAYS, d_wo.DepthStencilState.DepthFunc);
    try std.testing.expectEqual(@as(win32.BOOL, 1), d_wo.RasterizerState.DepthClipEnable);
    try std.testing.expectEqual(@as(win32.BOOL, 0), d_wo.RasterizerState.FrontCounterClockwise);

    // O6: Opaque BlendCopy disables ROP blending (BlendEnable = 0).
    const blend_copy = abi.Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 };
    const k_copy = try PsoKey.init(blend_copy, dxgi.DXGI_FORMAT_R8G8B8A8_UNORM, false, .{});
    const d_copy = try buildPsoDesc(null, dummy_vs, dummy_ps, false, k_copy, &diag);
    try std.testing.expectEqual(@as(win32.BOOL, 0), d_copy.BlendState.RenderTarget[0].BlendEnable);

    // Verify all DepthFunc & CullMode mappings.
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_LESS_EQUAL, try depthFuncToD3D12(@backingInt(abi.DepthFunc.less_equal), &diag));
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_GREATER, try depthFuncToD3D12(@backingInt(abi.DepthFunc.greater), &diag));
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_GREATER_EQUAL, try depthFuncToD3D12(@backingInt(abi.DepthFunc.greater_equal), &diag));
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_EQUAL, try depthFuncToD3D12(@backingInt(abi.DepthFunc.equal), &diag));
    try std.testing.expectEqual(d3d12.D3D12_COMPARISON_FUNC_ALWAYS, try depthFuncToD3D12(@backingInt(abi.DepthFunc.always), &diag));
    try std.testing.expectError(error.InvalidArgument, depthFuncToD3D12(99, &diag));
    try std.testing.expectError(error.InvalidArgument, cullModeToD3D12(99, &diag));
}

test "3D Shader owns and releases compiled VS bytecode on deinit" {
    const gpa = std.testing.allocator;
    const vs_buf = try gpa.dupe(u8, "custom-3d-vs");
    const ps_buf = try gpa.dupe(u8, "custom-3d-ps");
    var live_pipelines: u64 = 0;
    var sh = Shader{
        .texture_count = 1,
        .user_cb_size = 64,
        .flags = abi.shader_is_3d,
        .vs_bytecode = vs_buf,
        .owned_vs = .{ .owned = vs_buf },
        .ps_bytecode = .{ .owned = ps_buf },
    };
    try std.testing.expect(sh.is3D());
    sh.deinit(gpa, &live_pipelines);
    try std.testing.expect(sh.owned_vs == null);
}

test "B3: PipelineCache.compileShader rejects overflowing user_uniform_dwords before touching compiler" {
    const gpa = std.testing.allocator;
    const fake_rs: *d3d12.ID3D12RootSignature = @ptrFromInt(0x1000);
    var cache = PipelineCache{
        .root_signature = fake_rs,
        .allow_dxil = false,
    };
    const fake_compiler: d3dcompiler.CompilerLib = undefined;
    var diag_buf: [128]u8 = undefined;
    var diag = Diag.init(&diag_buf, diag_buf.len);
    const dummy = "code";

    for ([_]u32{
        abi.max_user_uniform_dwords + 1,
        0x3FFF_FFC1,
        0x3FFF_FFFD,
        0x3FFF_FFFF,
    }) |bad_dwords| {
        const desc = abi.ShaderDesc{
            .struct_size = @sizeOf(abi.ShaderDesc),
            .format = @backingInt(abi.ShaderFormat.dxbc),
            .texture_count = 1,
            .user_uniform_dwords = bad_dwords,
            .flags = 0,
            .reserved = 0,
            .vertex = .{ .code = dummy.ptr, .code_len = dummy.len, .entry = "main", .entry_len = 4, .reserved = 0 },
            .fragment = .{ .code = dummy.ptr, .code_len = dummy.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        };
        try std.testing.expectError(error.InvalidArgument, cache.compileShader(gpa, &fake_compiler, &desc, &diag));
    }
}
