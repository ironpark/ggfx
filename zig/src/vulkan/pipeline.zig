const std = @import("std");
const deps = @import("deps.zig");
const abi = deps.abi;
const errors = deps.errors;
const vertex_cache = deps.vertex_cache;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const device_mod = @import("device.zig");
const renderpass_mod = @import("renderpass.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

const spirv_magic: u32 = 0x07230203;
const vertex_stride_bytes: u32 = 48; // 12 * sizeof(f32)

pub const ShaderPsoKey = struct {
    blend: abi.Blend,
    format: vk.Format,
    has_depth: bool = false,
    depth_func: u8 = @backingInt(abi.DepthFunc.none),
    depth_write: bool = false,
    cull_mode: u8 = @backingInt(abi.CullMode.none),
};

pub const Shader = struct {
    texture_count: u32,
    user_uniform_dwords: u32,
    flags: u32,
    owns_vert_module: bool, // true for 3D shaders (custom VS); false when shared via PipelineCache.vertex_cache
    vert_module: vk.ShaderModule,
    frag_module: vk.ShaderModule, // owned by Shader
    vert_entry: [:0]u8,
    frag_entry: [:0]u8,
    psos: std.AutoHashMapUnmanaged(ShaderPsoKey, vk.Pipeline) = .empty,

    pub fn is3D(self: *const Shader) bool {
        return (self.flags & abi.shader_is_3d) != 0;
    }

    pub fn deinit(self: *Shader, gpa: Allocator, dev: *const device_mod.Device) void {
        var pit = self.psos.valueIterator();
        while (pit.next()) |pipe| {
            if (pipe.* != .null_handle) {
                dev.disp.vkDestroyPipeline(dev.handle, pipe.*, null);
            }
        }
        self.psos.deinit(gpa);

        if (self.owns_vert_module and self.vert_module != .null_handle) {
            dev.disp.vkDestroyShaderModule(dev.handle, self.vert_module, null);
            self.vert_module = .null_handle;
        }
        if (self.frag_module != .null_handle) {
            dev.disp.vkDestroyShaderModule(dev.handle, self.frag_module, null);
            self.frag_module = .null_handle;
        }
        gpa.free(self.vert_entry);
        gpa.free(self.frag_entry);
    }
};

/// Enforces exact user uniform dword count between a draw call and its bound shader so
/// direct C-ABI callers cannot bind an undersized UBO (or the 256B dummy UBO) on devices
/// without `robustBufferAccess`.
pub fn validateUserUniformDwords(got_dwords: usize, expected_dwords: u32, diag: *Diag) Error!void {
    if (got_dwords != expected_dwords) {
        diag.print("vulkan: drawTriangles user uniform dwords mismatch: got {d}, shader expects {d}", .{
            got_dwords,
            expected_dwords,
        });
        return error.InvalidArgument;
    }
}

/// Returns true when at least one draw region emits triangles (`index_count > 0`), matching
/// Pass 1 (`replayer.zig`) so all-zero-`index_count` draws return early in Pass 2 before
/// checking VB/IB bindings or acquiring swapchain images.
pub fn hasActiveDrawRegions(regions: []align(4) const abi.DrawRegion) bool {
    for (regions) |r| {
        if (r.index_count > 0) return true;
    }
    return false;
}

pub fn mapBlendFactor(f: u8) Error!vk.BlendFactor {
    // Matches internal/graphicsdriver/blend.go BlendFactor iota order.
    return switch (f) {
        0 => .zero,
        1 => .one,
        2 => .src_color,
        3 => .one_minus_src_color,
        4 => .src_alpha,
        5 => .one_minus_src_alpha,
        6 => .dst_color,
        7 => .one_minus_dst_color,
        8 => .dst_alpha,
        9 => .one_minus_dst_alpha,
        10 => .src_alpha_saturate,
        else => error.InvalidArgument,
    };
}

pub fn mapBlendOp(op: u8) Error!vk.BlendOp {
    // Matches internal/graphicsdriver/blend.go BlendOperation iota order.
    return switch (op) {
        0 => .add,
        1 => .subtract,
        2 => .reverse_subtract,
        3 => .min,
        4 => .max,
        else => error.InvalidArgument,
    };
}

pub fn mapDepthFunc(f: u8) Error!vk.CompareOp {
    return switch (f) {
        @backingInt(abi.DepthFunc.none), @backingInt(abi.DepthFunc.always) => .always,
        @backingInt(abi.DepthFunc.less) => .less,
        @backingInt(abi.DepthFunc.less_equal) => .less_or_equal,
        @backingInt(abi.DepthFunc.greater) => .greater,
        @backingInt(abi.DepthFunc.greater_equal) => .greater_or_equal,
        @backingInt(abi.DepthFunc.equal) => .equal,
        else => error.InvalidArgument,
    };
}

pub fn mapCullMode(c: u8) Error!vk.Flags {
    return switch (c) {
        @backingInt(abi.CullMode.none) => vk.CullMode.none,
        @backingInt(abi.CullMode.back) => vk.CullMode.back_bit,
        @backingInt(abi.CullMode.front) => vk.CullMode.front_bit,
        else => error.InvalidArgument,
    };
}

fn validateSpirv(stage_name: []const u8, stage: abi.ShaderStage, diag: *Diag) Error!struct {
    code: []const u8,
    entry: []const u8,
} {
    const code_ptr = stage.code orelse {
        diag.print("vulkan: {s} shader code is null", .{stage_name});
        return error.ShaderCompile;
    };
    const code_len = std.math.cast(usize, stage.code_len) orelse {
        diag.print("vulkan: {s} shader code_len overflow", .{stage_name});
        return error.ShaderCompile;
    };
    if (code_len < 20 or (code_len % 4) != 0) {
        diag.print("vulkan: {s} SPIR-V code_len ({d}) must be >= 20 and multiple of 4", .{ stage_name, code_len });
        return error.ShaderCompile;
    }
    const code = code_ptr[0..code_len];
    const magic = std.mem.readInt(u32, code[0..4], .little);
    if (magic != spirv_magic) {
        diag.print("vulkan: {s} SPIR-V invalid magic 0x{x:0>8} (expected 0x07230203)", .{ stage_name, magic });
        return error.ShaderCompile;
    }
    const entry_ptr = stage.entry orelse {
        diag.print("vulkan: {s} shader entry point is null", .{stage_name});
        return error.InvalidArgument;
    };
    const entry_slice: []const u8 = if (stage.entry_len > 0)
        entry_ptr[0..stage.entry_len]
    else
        std.mem.span(entry_ptr);
    if (entry_slice.len == 0) {
        diag.print("vulkan: {s} shader entry point is empty", .{stage_name});
        return error.InvalidArgument;
    }
    return .{ .code = code, .entry = entry_slice };
}

fn dupeSentinelZ(gpa: Allocator, s: []const u8) Error![:0]u8 {
    const out = gpa.allocSentinel(u8, s.len, 0) catch return error.OutOfMemory;
    @memcpy(out, s);
    return out;
}

fn createShaderModule(
    gpa: Allocator,
    dev: *const device_mod.Device,
    code: []const u8,
    diag: *Diag,
) Error!vk.ShaderModule {
    var aligned_buf: ?[]u32 = null;
    defer if (aligned_buf) |b| gpa.free(b);

    const words_ptr: [*]const u32 = if (@intFromPtr(code.ptr) % @alignOf(u32) == 0)
        @ptrCast(@alignCast(code.ptr))
    else blk: {
        const tmp = gpa.alloc(u32, code.len / 4) catch return error.OutOfMemory;
        aligned_buf = tmp;
        @memcpy(std.mem.sliceAsBytes(tmp), code);
        break :blk tmp.ptr;
    };

    const ci = vk.ShaderModuleCreateInfo{
        .codeSize = code.len,
        .pCode = words_ptr,
    };
    var mod: vk.ShaderModule = .null_handle;
    const res = dev.disp.vkCreateShaderModule(dev.handle, &ci, null, &mod);
    if (res != .success) {
        diag.print("vulkan: vkCreateShaderModule failed (VkResult={d})", .{@backingInt(res)});
        return if (res == .error_out_of_host_memory or res == .error_out_of_device_memory)
            error.OutOfMemory
        else
            error.ShaderCompile;
    }
    return mod;
}

fn destroyShaderModule(dev: *const device_mod.Device, mod: *vk.ShaderModule) void {
    if (mod.* != .null_handle) {
        dev.disp.vkDestroyShaderModule(dev.handle, mod.*, null);
    }
}

pub const PipelineCache = struct {
    vk_cache: vk.PipelineCache = .null_handle,
    vertex_cache: vertex_cache.VertexStageCache(vk.ShaderModule) = .{},
    live_pipelines: u64 = 0,

    pub fn init(dev: *const device_mod.Device, diag: *Diag) Error!PipelineCache {
        const ci = vk.PipelineCacheCreateInfo{};
        var vk_cache: vk.PipelineCache = .null_handle;
        // PipelineCache creation is optional optimization; tolerate failure gracefully unless OOM.
        const res = dev.disp.vkCreatePipelineCache(dev.handle, &ci, null, &vk_cache);
        if (res != .success and res != .error_initialization_failed) {
            try loader_mod.check(res, diag, "vkCreatePipelineCache");
        }
        return .{ .vk_cache = vk_cache };
    }

    pub fn createShader(
        self: *PipelineCache,
        gpa: Allocator,
        dev: *const device_mod.Device,
        desc: *const abi.ShaderDesc,
        diag: *Diag,
    ) Error!Shader {
        if (desc.format != @backingInt(abi.ShaderFormat.spirv)) {
            diag.print("vulkan: unsupported shader format {d} (expected SPIR-V)", .{desc.format});
            return error.Unsupported;
        }
        if (desc.texture_count > abi.max_src_images) {
            diag.print("vulkan: shader texture_count {d} exceeds {d}", .{ desc.texture_count, abi.max_src_images });
            return error.InvalidArgument;
        }
        if (desc.user_uniform_dwords > abi.max_user_uniform_dwords) {
            diag.print("vulkan: shader user_uniform_dwords {d} exceeds {d}", .{
                desc.user_uniform_dwords,
                abi.max_user_uniform_dwords,
            });
            return error.InvalidArgument;
        }

        const vs = try validateSpirv("vertex", desc.vertex, diag);
        const fs = try validateSpirv("fragment", desc.fragment, diag);

        const is_3d = (desc.flags & abi.shader_is_3d) != 0;

        // 3D shaders carry user-defined vertex programs: let each Shader own its custom
        // VkShaderModule so disposing the shader destroys it cleanly rather than growing
        // the shared cache unboundedly. 2D shaders share the small fixed prelude VS set.
        const vert_mod: vk.ShaderModule = if (is_3d)
            try createShaderModule(gpa, dev, vs.code, diag)
        else if (self.vertex_cache.get(vs.code, "", 0)) |cached|
            cached
        else blk: {
            const created = try createShaderModule(gpa, dev, vs.code, diag);
            errdefer dev.disp.vkDestroyShaderModule(dev.handle, created, null);
            try self.vertex_cache.put(gpa, vs.code, "", 0, created);
            break :blk created;
        };
        errdefer if (is_3d) dev.disp.vkDestroyShaderModule(dev.handle, vert_mod, null);

        const frag_mod = try createShaderModule(gpa, dev, fs.code, diag);
        errdefer dev.disp.vkDestroyShaderModule(dev.handle, frag_mod, null);

        const vert_entry = try dupeSentinelZ(gpa, vs.entry);
        errdefer gpa.free(vert_entry);
        const frag_entry = try dupeSentinelZ(gpa, fs.entry);
        errdefer gpa.free(frag_entry);

        return .{
            .texture_count = desc.texture_count,
            .user_uniform_dwords = desc.user_uniform_dwords,
            .flags = desc.flags,
            .owns_vert_module = is_3d,
            .vert_module = vert_mod,
            .frag_module = frag_mod,
            .vert_entry = vert_entry,
            .frag_entry = frag_entry,
        };
    }

    pub fn getOrCreatePipeline(
        self: *PipelineCache,
        gpa: Allocator,
        dev: *const device_mod.Device,
        pipeline_layout: vk.PipelineLayout,
        rp_cache: *renderpass_mod.RenderPassCache,
        shader: *Shader,
        blend: abi.Blend,
        color_format: vk.Format,
        has_depth: bool,
        render_state: abi.RenderState,
        diag: *Diag,
    ) Error!vk.Pipeline {
        const eff_depth_func: u8 = if (has_depth) render_state.depth_func else @backingInt(abi.DepthFunc.none);
        const eff_depth_write: bool = has_depth and render_state.depth_write != 0;
        const key = ShaderPsoKey{
            .blend = blend,
            .format = color_format,
            .has_depth = has_depth,
            .depth_func = eff_depth_func,
            .depth_write = eff_depth_write,
            .cull_mode = render_state.cull_mode,
        };
        if (shader.psos.get(key)) |pipe| return pipe;

        const src_rgb = mapBlendFactor(blend.src_rgb) catch {
            diag.print("vulkan: invalid blend src_rgb {d}", .{blend.src_rgb});
            return error.InvalidArgument;
        };
        const dst_rgb = mapBlendFactor(blend.dst_rgb) catch {
            diag.print("vulkan: invalid blend dst_rgb {d}", .{blend.dst_rgb});
            return error.InvalidArgument;
        };
        const op_rgb = mapBlendOp(blend.op_rgb) catch {
            diag.print("vulkan: invalid blend op_rgb {d}", .{blend.op_rgb});
            return error.InvalidArgument;
        };
        const src_a = mapBlendFactor(blend.src_a) catch {
            diag.print("vulkan: invalid blend src_a {d}", .{blend.src_a});
            return error.InvalidArgument;
        };
        const dst_a = mapBlendFactor(blend.dst_a) catch {
            diag.print("vulkan: invalid blend dst_a {d}", .{blend.dst_a});
            return error.InvalidArgument;
        };
        const op_a = mapBlendOp(blend.op_a) catch {
            diag.print("vulkan: invalid blend op_a {d}", .{blend.op_a});
            return error.InvalidArgument;
        };
        const cull_mode = mapCullMode(render_state.cull_mode) catch {
            diag.print("vulkan: invalid cull_mode {d}", .{render_state.cull_mode});
            return error.InvalidArgument;
        };
        const depth_compare_op = mapDepthFunc(eff_depth_func) catch {
            diag.print("vulkan: invalid depth_func {d}", .{eff_depth_func});
            return error.InvalidArgument;
        };

        // Compatible render pass (loadOp does not affect render pass compatibility).
        const compat_rp = try rp_cache.getOrCreate(gpa, dev, .{
            .format = color_format,
            .load_op = .load,
            .has_depth = has_depth,
            .depth_load_op = .load,
        }, diag);

        const stages = [_]vk.PipelineShaderStageCreateInfo{
            .{
                .stage = vk.ShaderStage.vertex_bit,
                .module = shader.vert_module,
                .pName = shader.vert_entry.ptr,
            },
            .{
                .stage = vk.ShaderStage.fragment_bit,
                .module = shader.frag_module,
                .pName = shader.frag_entry.ptr,
            },
        };

        const binding_desc = vk.VertexInputBindingDescription{
            .binding = 0,
            .stride = vertex_stride_bytes,
            .inputRate = .vertex,
        };
        const attr_descs = [_]vk.VertexInputAttributeDescription{
            .{ .location = 0, .binding = 0, .format = .r32g32_sfloat, .offset = 0 },
            .{ .location = 1, .binding = 0, .format = .r32g32_sfloat, .offset = 8 },
            .{ .location = 2, .binding = 0, .format = .r32g32b32a32_sfloat, .offset = 16 },
            .{ .location = 3, .binding = 0, .format = .r32g32b32a32_sfloat, .offset = 32 },
        };
        const vertex_input = vk.PipelineVertexInputStateCreateInfo{
            .vertexBindingDescriptionCount = 1,
            .pVertexBindingDescriptions = @ptrCast(&binding_desc),
            .vertexAttributeDescriptionCount = attr_descs.len,
            .pVertexAttributeDescriptions = &attr_descs,
        };

        const input_assembly = vk.PipelineInputAssemblyStateCreateInfo{
            .topology = .triangle_list,
            .primitiveRestartEnable = vk.FALSE,
        };

        const viewport_state = vk.PipelineViewportStateCreateInfo{
            .viewportCount = 1,
            .pViewports = null,
            .scissorCount = 1,
            .pScissors = null,
        };

        // Vulkan uses FlipsY=false with positive viewport height (+X right, +Y down framebuffer),
        // where Vulkan's signed area formula is a = -1/2 * sum(x_i * y_{i+1} - x_{i+1} * y_i):
        // - 2D shaders project Y-down pixel space directly into framebuffer coords, so CW in
        //   destination coordinates has negative signed area (a < 0) -> VK_FRONT_FACE_CLOCKWISE.
        // - 3D shaders negate clip.y (y_sign = -1 in Prelude3D), mapping Y-up CCW triangles to
        //   CCW in framebuffer coords with positive signed area (a > 0) -> VK_FRONT_FACE_COUNTER_CLOCKWISE.
        const front_face: vk.FrontFace = if (shader.is3D()) .counter_clockwise else .clockwise;
        const rasterization = vk.PipelineRasterizationStateCreateInfo{
            .polygonMode = .fill,
            .cullMode = cull_mode,
            .frontFace = front_face,
            .lineWidth = 1.0,
        };

        const multisample = vk.PipelineMultisampleStateCreateInfo{
            .rasterizationSamples = vk.SampleCount.@"1_bit",
            .sampleShadingEnable = vk.FALSE,
        };

        // Vulkan requires depthTestEnable = TRUE whenever depthWriteEnable = TRUE (otherwise
        // depth writes are suppressed). DepthFunc.none maps to CompareOp.always so DepthNone +
        // DepthWrite=true passes all fragments and writes depth, matching OpenGL/Metal/D3D12.
        const depth_test_enable = eff_depth_func != @backingInt(abi.DepthFunc.none) or eff_depth_write;
        const depth_stencil = vk.PipelineDepthStencilStateCreateInfo{
            .depthTestEnable = if (depth_test_enable) vk.TRUE else vk.FALSE,
            .depthWriteEnable = if (eff_depth_write) vk.TRUE else vk.FALSE,
            .depthCompareOp = depth_compare_op,
            .depthBoundsTestEnable = vk.FALSE,
            .stencilTestEnable = vk.FALSE,
            .minDepthBounds = 0.0,
            .maxDepthBounds = 1.0,
        };

        // Opaque BlendCopy (src=ONE, dst=ZERO, op=ADD for RGB and Alpha) is bit-exact with
        // blendEnable = VK_FALSE on UNORM color targets and skips ROP destination reads.
        const is_blend_copy =
            src_rgb == .one and dst_rgb == .zero and op_rgb == .add and
            src_a == .one and dst_a == .zero and op_a == .add;
        const color_blend_att = vk.PipelineColorBlendAttachmentState{
            .blendEnable = if (is_blend_copy) vk.FALSE else vk.TRUE,
            .srcColorBlendFactor = src_rgb,
            .dstColorBlendFactor = dst_rgb,
            .colorBlendOp = op_rgb,
            .srcAlphaBlendFactor = src_a,
            .dstAlphaBlendFactor = dst_a,
            .alphaBlendOp = op_a,
            .colorWriteMask = vk.ColorComponent.rgba_bits,
        };
        const color_blend = vk.PipelineColorBlendStateCreateInfo{
            .logicOpEnable = vk.FALSE,
            .attachmentCount = 1,
            .pAttachments = @ptrCast(&color_blend_att),
        };

        const dyn_states = [_]vk.DynamicState{ .viewport, .scissor };
        const dynamic_state = vk.PipelineDynamicStateCreateInfo{
            .dynamicStateCount = dyn_states.len,
            .pDynamicStates = &dyn_states,
        };

        const gp_ci = vk.GraphicsPipelineCreateInfo{
            .stageCount = stages.len,
            .pStages = &stages,
            .pVertexInputState = &vertex_input,
            .pInputAssemblyState = &input_assembly,
            .pViewportState = &viewport_state,
            .pRasterizationState = &rasterization,
            .pMultisampleState = &multisample,
            .pDepthStencilState = if (has_depth) &depth_stencil else null,
            .pColorBlendState = &color_blend,
            .pDynamicState = &dynamic_state,
            .layout = pipeline_layout,
            .renderPass = compat_rp,
            .subpass = 0,
        };

        var pipe: vk.Pipeline = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateGraphicsPipelines(dev.handle, self.vk_cache, 1, @ptrCast(&gp_ci), null, @ptrCast(&pipe)),
            diag,
            "vkCreateGraphicsPipelines",
        );
        errdefer dev.disp.vkDestroyPipeline(dev.handle, pipe, null);

        shader.psos.put(gpa, key, pipe) catch return error.OutOfMemory;
        self.live_pipelines += 1;
        return pipe;
    }

    /// Updates live pipeline accounting when a `Shader` is removed from the live table.
    pub fn onShaderDisposed(self: *PipelineCache, shader: *const Shader) void {
        const n: u64 = shader.psos.count();
        std.debug.assert(self.live_pipelines >= n);
        self.live_pipelines -= n;
    }

    pub fn liveCount(self: *const PipelineCache) u64 {
        return self.live_pipelines;
    }

    pub fn deinit(self: *PipelineCache, gpa: Allocator, dev: *const device_mod.Device) void {
        self.vertex_cache.deinit(gpa, dev, destroyShaderModule);

        if (self.vk_cache != .null_handle) {
            dev.disp.vkDestroyPipelineCache(dev.handle, self.vk_cache, null);
            self.vk_cache = .null_handle;
        }
        self.live_pipelines = 0;
    }
};
