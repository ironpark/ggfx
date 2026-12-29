const std = @import("std");
const objc = @import("objc.zig");
const iosurface = @import("iosurface.zig");
const errors = @import("../errors.zig");

const Id = objc.Id;
const Class = objc.Class;
const Sel = objc.Sel;
const Diag = errors.Diag;
const Error = errors.Error;

pub const GPUFamily = enum(isize) {
    apple1 = 1001,
    apple2 = 1002,
    apple3 = 1003,
    apple4 = 1004,
    apple5 = 1005,
    apple6 = 1006,
    apple7 = 1007,
    apple8 = 1008,
    mac2 = 2002,
};

pub const FeatureSet = enum(usize) {
    mac_os_gpu_family1_v1 = 10000,
};

pub const TextureType = enum(usize) {
    type_2d = 2,
};

pub const PixelFormat = enum(u16) {
    invalid = 0,
    r8_unorm = 10,
    rg8_unorm = 30,
    rgba8_unorm = 70,
    rgba8_unorm_srgb = 71,
    bgra8_unorm = 80,
    bgra8_unorm_srgb = 81,
    depth32_float = 252,
    stencil8 = 253,
};

pub const CompareFunction = enum(usize) {
    never = 0,
    less = 1,
    equal = 2,
    less_equal = 3,
    greater = 4,
    not_equal = 5,
    greater_equal = 6,
    always = 7,
};

pub const CullMode = enum(usize) {
    none = 0,
    front = 1,
    back = 2,
};

pub const Winding = enum(usize) {
    clockwise = 0,
    counter_clockwise = 1,
};

pub const PrimitiveType = enum(usize) {
    point = 0,
    line = 1,
    line_strip = 2,
    triangle = 3,
    triangle_strip = 4,
};

pub const LoadAction = enum(usize) {
    dont_care = 0,
    load = 1,
    clear = 2,
};

pub const StoreAction = enum(usize) {
    dont_care = 0,
    store = 1,
};

pub const StorageMode = enum(usize) {
    shared = 0,
    managed = 1,
    private = 2,
    memoryless = 3,
};

pub const ResourceOptions = enum(usize) {
    storage_mode_shared = 0 << 4,
    storage_mode_managed = 1 << 4,
};

pub const IndexType = enum(usize) {
    uint16 = 0,
    uint32 = 1,
};

pub const texture_usage_shader_read: usize = 0x0001;
pub const texture_usage_shader_write: usize = 0x0002;
pub const texture_usage_render_target: usize = 0x0004;
pub const texture_usage_pixel_format_view: usize = 0x0008;

pub const BlendFactor = enum(u8) {
    zero = 0,
    one = 1,
    source_color = 2,
    one_minus_source_color = 3,
    source_alpha = 4,
    one_minus_source_alpha = 5,
    destination_color = 6,
    one_minus_destination_color = 7,
    destination_alpha = 8,
    one_minus_destination_alpha = 9,
    source_alpha_saturated = 10,
};

pub const BlendOperation = enum(u8) {
    add = 0,
    subtract = 1,
    reverse_subtract = 2,
    min = 3,
    max = 4,
};

/// Reports whether the blend state is a pure source overwrite (`BlendCopy`: one/one/zero/zero/add/add).
/// For unorm8 color attachments, disabling blending in MTLRenderPipelineDescriptor is bit-identical
/// and unlocks Apple Silicon TBDR hardware Hidden Surface Removal (HSR).
pub inline fn isCopyBlend(
    src_rgb: BlendFactor,
    src_a: BlendFactor,
    dst_rgb: BlendFactor,
    dst_a: BlendFactor,
    op_rgb: BlendOperation,
    op_a: BlendOperation,
) bool {
    return src_rgb == .one and
        src_a == .one and
        dst_rgb == .zero and
        dst_a == .zero and
        op_rgb == .add and
        op_a == .add;
}

pub const color_write_mask_none: usize = 0;
pub const color_write_mask_all: usize = 0xf;

pub const VertexFormat = enum(usize) {
    float = 28,
    float2 = 29,
    float3 = 30,
    float4 = 31,
};

pub const CommandBufferStatus = enum(usize) {
    not_enqueued = 0,
    enqueued = 1,
    committed = 2,
    scheduled = 3,
    completed = 4,
    @"error" = 5,
    _,
};

pub const TextureSwizzle = enum(u8) {
    zero = 0,
    one = 1,
    red = 2,
    green = 3,
    blue = 4,
    alpha = 5,
};

pub const TextureSwizzleChannels = extern struct {
    red: u8,
    green: u8,
    blue: u8,
    alpha: u8,

    pub const rrrr = TextureSwizzleChannels{
        .red = @backingInt(TextureSwizzle.red),
        .green = @backingInt(TextureSwizzle.red),
        .blue = @backingInt(TextureSwizzle.red),
        .alpha = @backingInt(TextureSwizzle.red),
    };

    pub const rgb1 = TextureSwizzleChannels{
        .red = @backingInt(TextureSwizzle.red),
        .green = @backingInt(TextureSwizzle.green),
        .blue = @backingInt(TextureSwizzle.blue),
        .alpha = @backingInt(TextureSwizzle.one),
    };
};

pub const Origin = extern struct {
    x: usize,
    y: usize,
    z: usize,
};

pub const Size = extern struct {
    width: usize,
    height: usize,
    depth: usize,
};

pub const Region = extern struct {
    origin: Origin,
    size: Size,
};

pub const Viewport = extern struct {
    origin_x: f64,
    origin_y: f64,
    width: f64,
    height: f64,
    znear: f64,
    zfar: f64,
};

pub const ScissorRect = extern struct {
    x: usize,
    y: usize,
    width: usize,
    height: usize,
};

pub const ClearColor = extern struct {
    red: f64 = 0,
    green: f64 = 0,
    blue: f64 = 0,
    alpha: f64 = 0,
};

pub const TextureDescriptor = struct {
    texture_type: TextureType = .type_2d,
    pixel_format: PixelFormat,
    width: usize,
    height: usize,
    storage_mode: StorageMode,
    usage: usize,
};

pub const DepthPassConfig = struct {
    texture: Texture = .{},
    load_action: LoadAction = .load,
    store_action: StoreAction = .store,
    clear_depth: f64 = 1.0,
};

pub const RenderPassConfig = struct {
    texture: Texture,
    load_action: LoadAction,
    store_action: StoreAction = .store,
    clear_color: ClearColor = .{},
    depth: DepthPassConfig = .{},
};

const CreateSystemDefaultDeviceFn = *const fn () callconv(.c) Id;

pub fn createSystemDefaultDevice() ?Device {
    const rt = objc.ensureLoaded() orelse return null;
    var lib_metal = rt.lib_metal orelse return null;
    const create_fn = lib_metal.lookup(CreateSystemDefaultDeviceFn, "MTLCreateSystemDefaultDevice") orelse return null;
    const d = create_fn() orelse return null;

    var has_unified = false;
    if (objc.respondsToSelector(d, rt.sels.hasUnifiedMemory)) {
        has_unified = objc.send(*const fn (Id, Sel) callconv(.c) u8)(d, rt.sels.hasUnifiedMemory) != 0;
    }

    return .{
        .id = d,
        .has_unified_memory = has_unified,
    };
}

pub fn textureSwizzleAvailable() bool {
    const rt = objc.get();
    if (rt.classes.MTLTextureDescriptor == null) return false;
    const td = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLTextureDescriptor, rt.sels.new);
    if (td == null) return false;
    defer objc.release(td);
    return objc.respondsToSelector(td, rt.sels.setSwizzle);
}

pub const Device = struct {
    id: Id = null,
    has_unified_memory: bool = false,

    pub inline fn release(self: Device) void {
        objc.release(self.id);
    }

    pub fn name(self: Device) []const u8 {
        const rt = objc.get();
        const ns_name = objc.send(*const fn (Id, Sel) callconv(.c) Id)(self.id, rt.sels.name);
        return objc.nsStringSlice(ns_name);
    }

    pub fn maxImageSize(self: Device) u32 {
        const rt = objc.get();
        if (objc.respondsToSelector(self.id, rt.sels.supportsFamily)) {
            if (self.supportsFamily(.apple3) or self.supportsFamily(.mac2)) {
                return 16384;
            }
            return 8192;
        }
        if (self.supportsFeatureSet(.mac_os_gpu_family1_v1)) {
            return 16384;
        }
        return 8192;
    }

    /// Bytes the device has allocated for this process's resources, or null on a system
    /// without the property (before macOS 10.13). Safe to call from any thread.
    pub fn currentAllocatedSize(self: Device) ?u64 {
        const rt = objc.get();
        if (!objc.respondsToSelector(self.id, rt.sels.currentAllocatedSize)) return null;
        return objc.send(*const fn (Id, Sel) callconv(.c) usize)(self.id, rt.sels.currentAllocatedSize);
    }

    pub fn supportsFamily(self: Device, family: GPUFamily) bool {
        const rt = objc.get();
        return objc.send(*const fn (Id, Sel, isize) callconv(.c) u8)(self.id, rt.sels.supportsFamily, @backingInt(family)) != 0;
    }

    pub fn supportsFeatureSet(self: Device, fs: FeatureSet) bool {
        const rt = objc.get();
        return objc.send(*const fn (Id, Sel, usize) callconv(.c) u8)(self.id, rt.sels.supportsFeatureSet, @backingInt(fs)) != 0;
    }

    /// Minimum byte alignment for rows and offsets of a linear 2D texture backed by an MTLBuffer,
    /// or 0 if the device does not report linear texture alignment.
    pub fn minimumLinearTextureAlignmentForPixelFormat(self: Device, pf: PixelFormat) usize {
        const rt = objc.get();
        if (!objc.respondsToSelector(self.id, rt.sels.minimumLinearTextureAlignmentForPixelFormat)) {
            return 0;
        }
        return objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) usize)(
            self.id,
            rt.sels.minimumLinearTextureAlignmentForPixelFormat,
            @backingInt(pf),
        );
    }

    pub inline fn textureStorageMode(self: Device) StorageMode {
        return if (self.has_unified_memory) .shared else .managed;
    }

    pub inline fn bufferResourceOptions(self: Device) ResourceOptions {
        return if (self.has_unified_memory) .storage_mode_shared else .storage_mode_managed;
    }

    pub fn newCommandQueue(self: Device) CommandQueue {
        const rt = objc.get();
        return .{ .id = objc.send(*const fn (Id, Sel) callconv(.c) Id)(self.id, rt.sels.newCommandQueue) };
    }

    pub fn newCommandQueueWithMaxCommandBufferCount(self: Device, max_count: usize) CommandQueue {
        const rt = objc.get();
        return .{ .id = objc.send(*const fn (Id, Sel, usize) callconv(.c) Id)(
            self.id,
            rt.sels.newCommandQueueWithMaxCommandBufferCount,
            max_count,
        ) };
    }

    pub fn newBufferWithLength(self: Device, length: usize, opt: ResourceOptions) Buffer {
        const rt = objc.get();
        const id = objc.send(*const fn (Id, Sel, usize, usize) callconv(.c) Id)(
            self.id,
            rt.sels.newBufferWithLength_options,
            length,
            @backingInt(opt),
        );
        if (id == null) return .{};
        return .{
            .id = id,
            .length = length,
            .managed = (opt == .storage_mode_managed),
        };
    }

    pub fn newTextureWithDescriptor(self: Device, desc: TextureDescriptor) Texture {
        const rt = objc.get();
        const td = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLTextureDescriptor, rt.sels.new);
        if (td == null) return .{};
        defer objc.release(td);

        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setTextureType, @backingInt(desc.texture_type));
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setPixelFormat, @backingInt(desc.pixel_format));
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setWidth, desc.width);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setHeight, desc.height);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setStorageMode, @backingInt(desc.storage_mode));
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setUsage, desc.usage);

        return .{
            .id = objc.send(*const fn (Id, Sel, Id) callconv(.c) Id)(self.id, rt.sels.newTextureWithDescriptor, td),
        };
    }

    pub fn newTextureWithIOSurface(self: Device, desc: TextureDescriptor, surface: iosurface.IOSurfaceRef, plane: usize) Texture {
        const rt = objc.get();
        const td = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLTextureDescriptor, rt.sels.new);
        if (td == null) return .{};
        defer objc.release(td);

        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setTextureType, @backingInt(desc.texture_type));
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setPixelFormat, @backingInt(desc.pixel_format));
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setWidth, desc.width);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setHeight, desc.height);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setStorageMode, @backingInt(desc.storage_mode));
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setUsage, desc.usage);

        return .{
            .id = objc.send(*const fn (Id, Sel, Id, iosurface.IOSurfaceRef, usize) callconv(.c) Id)(
                self.id,
                rt.sels.newTextureWithDescriptor_iosurface_plane,
                td,
                surface,
                plane,
            ),
        };
    }

    pub fn newLibraryWithSource(self: Device, source: []const u8, diag: *Diag) Error!Library {
        const rt = objc.get();
        const ns_src = objc.nsStringFromSlice(source);
        if (ns_src == null) {
            diag.set("metal: failed to create NSString for MSL source");
            return error.OutOfMemory;
        }
        defer objc.release(ns_src);

        var ns_err: Id = null;
        const lib = objc.send(*const fn (Id, Sel, Id, Id, *Id) callconv(.c) Id)(
            self.id,
            rt.sels.newLibraryWithSource_options_error,
            ns_src,
            null,
            &ns_err,
        );
        if (lib == null) {
            const desc = objc.nsErrorDescription(ns_err);
            const snippet_len = @min(source.len, 256);
            diag.print("metal: newLibraryWithSource failed: {s} (source prefix: {s})", .{ desc, source[0..snippet_len] });
            return error.ShaderCompile;
        }
        return .{ .id = lib };
    }

    pub fn newRenderPipelineState(
        self: Device,
        vs: Function,
        fs: Function,
        pix: PixelFormat,
        depth_pix: PixelFormat,
        src_rgb: BlendFactor,
        src_a: BlendFactor,
        dst_rgb: BlendFactor,
        dst_a: BlendFactor,
        op_rgb: BlendOperation,
        op_a: BlendOperation,
        use_vertex_descriptor: bool,
        diag: *Diag,
    ) Error!RenderPipelineState {
        const rt = objc.get();
        const rpd = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLRenderPipelineDescriptor, rt.sels.new);
        if (rpd == null) {
            diag.set("metal: failed to allocate MTLRenderPipelineDescriptor");
            return error.OutOfMemory;
        }
        defer objc.release(rpd);

        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(rpd, rt.sels.setVertexFunction, vs.id);
        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(rpd, rt.sels.setFragmentFunction, fs.id);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(rpd, rt.sels.setDepthAttachmentPixelFormat, @backingInt(depth_pix));

        const attachments = objc.send(*const fn (Id, Sel) callconv(.c) Id)(rpd, rt.sels.colorAttachments);
        const att0 = objc.send(*const fn (Id, Sel, usize) callconv(.c) Id)(attachments, rt.sels.objectAtIndexedSubscript, 0);

        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setPixelFormat, @backingInt(pix));
        if (isCopyBlend(src_rgb, src_a, dst_rgb, dst_a, op_rgb, op_a)) {
            objc.sendWith(rt, *const fn (Id, Sel, u8) callconv(.c) void)(att0, rt.sels.setBlendingEnabled, 0);
        } else {
            objc.sendWith(rt, *const fn (Id, Sel, u8) callconv(.c) void)(att0, rt.sels.setBlendingEnabled, 1);
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setSourceRGBBlendFactor, @backingInt(src_rgb));
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setSourceAlphaBlendFactor, @backingInt(src_a));
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setDestinationRGBBlendFactor, @backingInt(dst_rgb));
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setDestinationAlphaBlendFactor, @backingInt(dst_a));
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setRgbBlendOperation, @backingInt(op_rgb));
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setAlphaBlendOperation, @backingInt(op_a));
        }
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setWriteMask, color_write_mask_all);

        if (use_vertex_descriptor) {
            // Fixed ggfx vertex layout: buffer 0, stride 48 bytes:
            // attr 0: float2 @ 0  (dst pos)
            // attr 1: float2 @ 8  (src pos)
            // attr 2: float4 @ 16 (color)
            // attr 3: float4 @ 32 (custom)
            const vd = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLVertexDescriptor, rt.sels.vertexDescriptor);
            const attrs = objc.send(*const fn (Id, Sel) callconv(.c) Id)(vd, rt.sels.attributes);
            const attr_specs = [_]struct { fmt: VertexFormat, offset: usize }{
                .{ .fmt = .float2, .offset = 0 },
                .{ .fmt = .float2, .offset = 8 },
                .{ .fmt = .float4, .offset = 16 },
                .{ .fmt = .float4, .offset = 32 },
            };
            for (attr_specs, 0..) |spec, i| {
                const attr = objc.send(*const fn (Id, Sel, usize) callconv(.c) Id)(attrs, rt.sels.objectAtIndexedSubscript, i);
                objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(attr, rt.sels.setFormat, @backingInt(spec.fmt));
                objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(attr, rt.sels.setOffset, spec.offset);
                objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(attr, rt.sels.setBufferIndex, 0);
            }
            const layouts = objc.send(*const fn (Id, Sel) callconv(.c) Id)(vd, rt.sels.layouts);
            const layout0 = objc.send(*const fn (Id, Sel, usize) callconv(.c) Id)(layouts, rt.sels.objectAtIndexedSubscript, 0);
            objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(layout0, rt.sels.setStride, 48);
            objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(rpd, rt.sels.setVertexDescriptor, vd);
        }

        var ns_err: Id = null;
        const rps = objc.send(*const fn (Id, Sel, Id, *Id) callconv(.c) Id)(
            self.id,
            rt.sels.newRenderPipelineStateWithDescriptor_error,
            rpd,
            &ns_err,
        );
        if (rps == null) {
            diag.print("metal: newRenderPipelineStateWithDescriptor failed: {s}", .{objc.nsErrorDescription(ns_err)});
            return error.ShaderCompile;
        }
        return .{ .id = rps };
    }

    pub fn newDepthClearPipelineState(
        self: Device,
        vs: Function,
        fs: Function,
        pix: PixelFormat,
        diag: *Diag,
    ) Error!RenderPipelineState {
        const rt = objc.get();
        const rpd = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLRenderPipelineDescriptor, rt.sels.new);
        if (rpd == null) {
            diag.set("metal: failed to allocate MTLRenderPipelineDescriptor for depth clear");
            return error.OutOfMemory;
        }
        defer objc.release(rpd);

        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(rpd, rt.sels.setVertexFunction, vs.id);
        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(rpd, rt.sels.setFragmentFunction, fs.id);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(rpd, rt.sels.setDepthAttachmentPixelFormat, @backingInt(PixelFormat.depth32_float));

        const attachments = objc.send(*const fn (Id, Sel) callconv(.c) Id)(rpd, rt.sels.colorAttachments);
        const att0 = objc.send(*const fn (Id, Sel, usize) callconv(.c) Id)(attachments, rt.sels.objectAtIndexedSubscript, 0);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setPixelFormat, @backingInt(pix));
        objc.send(*const fn (Id, Sel, u8) callconv(.c) void)(att0, rt.sels.setBlendingEnabled, 0);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setWriteMask, color_write_mask_none);

        var ns_err: Id = null;
        const rps = objc.send(*const fn (Id, Sel, Id, *Id) callconv(.c) Id)(
            self.id,
            rt.sels.newRenderPipelineStateWithDescriptor_error,
            rpd,
            &ns_err,
        );
        if (rps == null) {
            diag.print("metal: newRenderPipelineStateWithDescriptor (depth clear) failed: {s}", .{objc.nsErrorDescription(ns_err)});
            return error.ShaderCompile;
        }
        return .{ .id = rps };
    }

    pub fn newColorCopyPipelineState(
        self: Device,
        vs: Function,
        fs: Function,
        pix: PixelFormat,
        diag: *Diag,
    ) Error!RenderPipelineState {
        const rt = objc.get();
        const rpd = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLRenderPipelineDescriptor, rt.sels.new);
        if (rpd == null) {
            diag.set("metal: failed to allocate MTLRenderPipelineDescriptor for color copy");
            return error.OutOfMemory;
        }
        defer objc.release(rpd);

        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(rpd, rt.sels.setVertexFunction, vs.id);
        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(rpd, rt.sels.setFragmentFunction, fs.id);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(rpd, rt.sels.setDepthAttachmentPixelFormat, @backingInt(PixelFormat.invalid));

        const attachments = objc.send(*const fn (Id, Sel) callconv(.c) Id)(rpd, rt.sels.colorAttachments);
        const att0 = objc.send(*const fn (Id, Sel, usize) callconv(.c) Id)(attachments, rt.sels.objectAtIndexedSubscript, 0);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setPixelFormat, @backingInt(pix));
        objc.send(*const fn (Id, Sel, u8) callconv(.c) void)(att0, rt.sels.setBlendingEnabled, 0);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setWriteMask, color_write_mask_all);

        var ns_err: Id = null;
        const rps = objc.send(*const fn (Id, Sel, Id, *Id) callconv(.c) Id)(
            self.id,
            rt.sels.newRenderPipelineStateWithDescriptor_error,
            rpd,
            &ns_err,
        );
        if (rps == null) {
            diag.print("metal: newRenderPipelineStateWithDescriptor (color copy) failed: {s}", .{objc.nsErrorDescription(ns_err)});
            return error.ShaderCompile;
        }
        return .{ .id = rps };
    }

    pub fn newDepthStencilState(
        self: Device,
        compare: CompareFunction,
        write_enabled: bool,
        diag: *Diag,
    ) Error!DepthStencilState {
        const rt = objc.get();
        const dsd = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLDepthStencilDescriptor, rt.sels.new);
        if (dsd == null) {
            diag.set("metal: failed to allocate MTLDepthStencilDescriptor");
            return error.OutOfMemory;
        }
        defer objc.release(dsd);

        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(dsd, rt.sels.setDepthCompareFunction, @backingInt(compare));
        objc.send(*const fn (Id, Sel, u8) callconv(.c) void)(dsd, rt.sels.setDepthWriteEnabled, @intFromBool(write_enabled));

        const dss = objc.send(*const fn (Id, Sel, Id) callconv(.c) Id)(
            self.id,
            rt.sels.newDepthStencilStateWithDescriptor,
            dsd,
        );
        if (dss == null) {
            diag.set("metal: newDepthStencilStateWithDescriptor returned nil");
            return error.OutOfMemory;
        }
        return .{ .id = dss };
    }
};

pub const CommandQueue = struct {
    id: Id = null,

    pub inline fn isNull(self: CommandQueue) bool {
        return self.id == null;
    }

    pub inline fn release(self: CommandQueue) void {
        objc.release(self.id);
    }

    /// Returns an autoreleased MTLCommandBuffer. Retain if kept beyond current pool!
    pub inline fn commandBuffer(self: CommandQueue) CommandBuffer {
        const rt = objc.get();
        return .{ .id = objc.send(*const fn (Id, Sel) callconv(.c) Id)(self.id, rt.sels.commandBuffer) };
    }
};

pub const CommandBuffer = struct {
    id: Id = null,

    pub inline fn isNull(self: CommandBuffer) bool {
        return self.id == null;
    }

    pub inline fn retain(self: CommandBuffer) void {
        _ = objc.retain(self.id);
    }

    pub inline fn release(self: CommandBuffer) void {
        objc.release(self.id);
    }

    pub inline fn status(self: CommandBuffer) CommandBufferStatus {
        const rt = objc.get();
        const raw = objc.send(*const fn (Id, Sel) callconv(.c) usize)(self.id, rt.sels.status);
        return @fromBackingInt(@intCast(raw));
    }

    pub inline fn hasError(self: CommandBuffer) bool {
        return !self.isNull() and self.status() == .@"error";
    }

    pub inline fn presentDrawable(self: CommandBuffer, drawable_id: Id) void {
        const rt = objc.get();
        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(self.id, rt.sels.presentDrawable, drawable_id);
    }

    pub inline fn commit(self: CommandBuffer) void {
        const rt = objc.get();
        objc.send(*const fn (Id, Sel) callconv(.c) void)(self.id, rt.sels.commit);
    }

    pub inline fn waitUntilCompleted(self: CommandBuffer) void {
        const rt = objc.get();
        objc.send(*const fn (Id, Sel) callconv(.c) void)(self.id, rt.sels.waitUntilCompleted);
    }

    pub inline fn waitUntilScheduled(self: CommandBuffer) void {
        const rt = objc.get();
        objc.send(*const fn (Id, Sel) callconv(.c) void)(self.id, rt.sels.waitUntilScheduled);
    }

    /// Creates a render command encoder (autoreleased; caller retains if stored across calls).
    pub fn renderCommandEncoder(self: CommandBuffer, cfg: RenderPassConfig) RenderCommandEncoder {
        const rt = objc.get();
        const rpd = objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLRenderPassDescriptor, rt.sels.new);
        if (rpd == null) return .{};
        defer objc.release(rpd);

        const attachments = objc.send(*const fn (Id, Sel) callconv(.c) Id)(rpd, rt.sels.colorAttachments);
        const att0 = objc.send(*const fn (Id, Sel, usize) callconv(.c) Id)(attachments, rt.sels.objectAtIndexedSubscript, 0);
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setLoadAction, @backingInt(cfg.load_action));
        objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setStoreAction, @backingInt(cfg.store_action));
        objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(att0, rt.sels.setTexture, cfg.texture.id);
        if (cfg.load_action == .clear) {
            objc.send(*const fn (Id, Sel, ClearColor) callconv(.c) void)(att0, rt.sels.setClearColor, cfg.clear_color);
        }

        if (!cfg.depth.texture.isNull()) {
            const depth_att = objc.send(*const fn (Id, Sel) callconv(.c) Id)(rpd, rt.sels.depthAttachment);
            objc.send(*const fn (Id, Sel, Id) callconv(.c) void)(depth_att, rt.sels.setTexture, cfg.depth.texture.id);
            objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(depth_att, rt.sels.setLoadAction, @backingInt(cfg.depth.load_action));
            objc.send(*const fn (Id, Sel, usize) callconv(.c) void)(depth_att, rt.sels.setStoreAction, @backingInt(cfg.depth.store_action));
            if (cfg.depth.load_action == .clear) {
                objc.send(*const fn (Id, Sel, f64) callconv(.c) void)(depth_att, rt.sels.setClearDepth, cfg.depth.clear_depth);
            }
        }

        const rce = objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) Id)(
            self.id,
            rt.sels.renderCommandEncoderWithDescriptor,
            rpd,
        );
        return .{ .id = rce, .rt = rt };
    }

    /// Creates an autoreleased blit command encoder.
    pub inline fn blitCommandEncoder(self: CommandBuffer) BlitCommandEncoder {
        const rt = objc.get();
        return .{ .id = objc.sendWith(rt, *const fn (Id, Sel) callconv(.c) Id)(self.id, rt.sels.blitCommandEncoder), .rt = rt };
    }
};

/// Reusable MTLRenderPassDescriptor + colorAttachment[0] + depthAttachment handles to avoid per-pass ObjC allocations.
pub const ReusableRenderPass = struct {
    rpd: Id = null,
    att0: Id = null,
    depth_att: Id = null,
    rt: ?*const objc.Runtime = null,
    last_load_action: LoadAction = .dont_care,
    last_tex: Id = null,
    last_depth_tex: Id = null,
    last_depth_load_action: LoadAction = .dont_care,
    last_depth_store_action: StoreAction = .dont_care,
    last_clear_depth: f64 = 1.0,

    pub fn init() ReusableRenderPass {
        const rt = objc.get();
        const rpd = objc.sendWith(rt, *const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLRenderPassDescriptor, rt.sels.new);
        if (rpd == null) return .{};
        const attachments = objc.sendWith(rt, *const fn (Id, Sel) callconv(.c) Id)(rpd, rt.sels.colorAttachments);
        const att0 = objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) Id)(attachments, rt.sels.objectAtIndexedSubscript, 0);
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setStoreAction, @backingInt(StoreAction.store));
        objc.sendWith(rt, *const fn (Id, Sel, ClearColor) callconv(.c) void)(att0, rt.sels.setClearColor, .{});
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(att0, rt.sels.setLoadAction, @backingInt(LoadAction.load));

        const depth_att = objc.sendWith(rt, *const fn (Id, Sel) callconv(.c) Id)(rpd, rt.sels.depthAttachment);
        if (depth_att != null) {
            objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(depth_att, rt.sels.setTexture, null);
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(depth_att, rt.sels.setLoadAction, @backingInt(LoadAction.dont_care));
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(depth_att, rt.sels.setStoreAction, @backingInt(StoreAction.dont_care));
            objc.sendWith(rt, *const fn (Id, Sel, f64) callconv(.c) void)(depth_att, rt.sels.setClearDepth, 1.0);
        }

        return .{
            .rpd = rpd,
            .att0 = att0,
            .depth_att = depth_att,
            .rt = rt,
            .last_load_action = .load,
            .last_tex = null,
            .last_depth_tex = null,
            .last_depth_load_action = .dont_care,
            .last_depth_store_action = .dont_care,
            .last_clear_depth = 1.0,
        };
    }

    pub fn clearTexture(self: *ReusableRenderPass) void {
        const rt = self.rt orelse objc.get();
        if (self.att0 != null and self.last_tex != null) {
            objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.att0, rt.sels.setTexture, null);
            self.last_tex = null;
        }
        if (self.depth_att != null and self.last_depth_tex != null) {
            objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.depth_att, rt.sels.setTexture, null);
            self.last_depth_tex = null;
        }
    }

    pub fn clearTextureIfMatches(self: *ReusableRenderPass, tex: Texture) void {
        if (tex.id == null) return;
        const rt = self.rt orelse objc.get();
        if (self.att0 != null and self.last_tex == tex.id) {
            objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.att0, rt.sels.setTexture, null);
            self.last_tex = null;
        }
        if (self.depth_att != null and self.last_depth_tex == tex.id) {
            objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.depth_att, rt.sels.setTexture, null);
            self.last_depth_tex = null;
        }
    }

    pub fn beginEncoder(
        self: *ReusableRenderPass,
        cb: CommandBuffer,
        texture: Texture,
        load_action: LoadAction,
        depth_cfg: DepthPassConfig,
    ) RenderCommandEncoder {
        if (self.rpd == null) {
            return cb.renderCommandEncoder(.{
                .texture = texture,
                .load_action = load_action,
                .store_action = .store,
                .clear_color = .{},
                .depth = depth_cfg,
            });
        }
        const rt = self.rt orelse objc.get();
        if (self.last_load_action != load_action) {
            objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(self.att0, rt.sels.setLoadAction, @backingInt(load_action));
            self.last_load_action = load_action;
        }
        if (self.last_tex != texture.id) {
            objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.att0, rt.sels.setTexture, texture.id);
            self.last_tex = texture.id;
        }
        if (self.depth_att != null) {
            if (depth_cfg.texture.isNull()) {
                if (self.last_depth_tex != null) {
                    objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.depth_att, rt.sels.setTexture, null);
                    self.last_depth_tex = null;
                }
                if (self.last_depth_load_action != .dont_care) {
                    objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(self.depth_att, rt.sels.setLoadAction, @backingInt(LoadAction.dont_care));
                    self.last_depth_load_action = .dont_care;
                }
                if (self.last_depth_store_action != .dont_care) {
                    objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(self.depth_att, rt.sels.setStoreAction, @backingInt(StoreAction.dont_care));
                    self.last_depth_store_action = .dont_care;
                }
            } else {
                if (self.last_depth_tex != depth_cfg.texture.id) {
                    objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.depth_att, rt.sels.setTexture, depth_cfg.texture.id);
                    self.last_depth_tex = depth_cfg.texture.id;
                }
                if (self.last_depth_load_action != depth_cfg.load_action) {
                    objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(self.depth_att, rt.sels.setLoadAction, @backingInt(depth_cfg.load_action));
                    self.last_depth_load_action = depth_cfg.load_action;
                }
                if (self.last_depth_store_action != depth_cfg.store_action) {
                    objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(self.depth_att, rt.sels.setStoreAction, @backingInt(depth_cfg.store_action));
                    self.last_depth_store_action = depth_cfg.store_action;
                }
                if (depth_cfg.load_action == .clear and self.last_clear_depth != depth_cfg.clear_depth) {
                    objc.sendWith(rt, *const fn (Id, Sel, f64) callconv(.c) void)(self.depth_att, rt.sels.setClearDepth, depth_cfg.clear_depth);
                    self.last_clear_depth = depth_cfg.clear_depth;
                }
            }
        }
        const rce = objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) Id)(
            cb.id,
            rt.sels.renderCommandEncoderWithDescriptor,
            self.rpd,
        );
        return .{ .id = rce, .rt = rt };
    }

    pub fn deinit(self: *ReusableRenderPass) void {
        if (self.rpd != null) {
            self.clearTexture();
            objc.release(self.rpd);
            self.rpd = null;
            self.att0 = null;
            self.depth_att = null;
            self.rt = null;
        }
    }
};

pub const RenderCommandEncoder = struct {
    id: Id = null,
    rt: ?*const objc.Runtime = null,

    inline fn runtime(self: RenderCommandEncoder) *const objc.Runtime {
        return self.rt orelse objc.get();
    }

    pub inline fn isNull(self: RenderCommandEncoder) bool {
        return self.id == null;
    }

    pub inline fn retain(self: RenderCommandEncoder) void {
        if (self.id == null) return;
        _ = self.runtime().objc_retain(self.id);
    }

    pub inline fn release(self: RenderCommandEncoder) void {
        if (self.id == null) return;
        self.runtime().objc_release(self.id);
    }

    pub inline fn endEncoding(self: RenderCommandEncoder) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel) callconv(.c) void)(self.id, rt.sels.endEncoding);
    }

    pub inline fn setRenderPipelineState(self: RenderCommandEncoder, rps: RenderPipelineState) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.id, rt.sels.setRenderPipelineState, rps.id);
    }

    pub inline fn setDepthStencilState(self: RenderCommandEncoder, dss: DepthStencilState) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id) callconv(.c) void)(self.id, rt.sels.setDepthStencilState, dss.id);
    }

    pub inline fn setCullMode(self: RenderCommandEncoder, mode: CullMode) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(self.id, rt.sels.setCullMode, @backingInt(mode));
    }

    pub inline fn setFrontFacingWinding(self: RenderCommandEncoder, winding: Winding) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(self.id, rt.sels.setFrontFacingWinding, @backingInt(winding));
    }

    pub inline fn setViewport(self: RenderCommandEncoder, vp: Viewport) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Viewport) callconv(.c) void)(self.id, rt.sels.setViewport, vp);
    }

    pub inline fn setScissorRect(self: RenderCommandEncoder, rect: ScissorRect) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, ScissorRect) callconv(.c) void)(self.id, rt.sels.setScissorRect, rect);
    }

    pub inline fn setVertexBuffer(self: RenderCommandEncoder, buf: Buffer, offset: usize, index: usize) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.setVertexBuffer_offset_atIndex,
            buf.id,
            offset,
            index,
        );
    }

    pub inline fn setVertexBytes(self: RenderCommandEncoder, bytes: *const anyopaque, length: usize, index: usize) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, *const anyopaque, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.setVertexBytes_length_atIndex,
            bytes,
            length,
            index,
        );
    }

    pub inline fn setFragmentBytes(self: RenderCommandEncoder, bytes: *const anyopaque, length: usize, index: usize) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, *const anyopaque, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.setFragmentBytes_length_atIndex,
            bytes,
            length,
            index,
        );
    }

    pub inline fn setFragmentBuffer(self: RenderCommandEncoder, buf: Buffer, offset: usize, index: usize) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.setFragmentBuffer_offset_atIndex,
            buf.id,
            offset,
            index,
        );
    }

    pub inline fn setFragmentTexture(self: RenderCommandEncoder, tex: Texture, index: usize) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id, usize) callconv(.c) void)(
            self.id,
            rt.sels.setFragmentTexture_atIndex,
            tex.id,
            index,
        );
    }

    pub inline fn drawPrimitives(
        self: RenderCommandEncoder,
        prim_type: PrimitiveType,
        vertex_start: usize,
        vertex_count: usize,
    ) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, usize, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.drawPrimitives_vertexStart_vertexCount,
            @backingInt(prim_type),
            vertex_start,
            vertex_count,
        );
    }

    pub inline fn drawPrimitivesInstanced(
        self: RenderCommandEncoder,
        prim_type: PrimitiveType,
        vertex_start: usize,
        vertex_count: usize,
        instance_count: usize,
        base_instance: usize,
    ) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, usize, usize, usize, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.drawPrimitives_vertexStart_vertexCount_instanceCount_baseInstance,
            @backingInt(prim_type),
            vertex_start,
            vertex_count,
            instance_count,
            base_instance,
        );
    }

    pub inline fn drawIndexedPrimitives(
        self: RenderCommandEncoder,
        prim_type: PrimitiveType,
        index_count: usize,
        index_type: IndexType,
        index_buffer: Buffer,
        index_buffer_offset: usize,
    ) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, usize, usize, usize, Id, usize) callconv(.c) void)(
            self.id,
            rt.sels.drawIndexedPrimitives_indexCount_indexType_indexBuffer_indexBufferOffset,
            @backingInt(prim_type),
            index_count,
            @backingInt(index_type),
            index_buffer.id,
            index_buffer_offset,
        );
    }
};

pub const BlitCommandEncoder = struct {
    id: Id = null,
    rt: ?*const objc.Runtime = null,

    inline fn runtime(self: BlitCommandEncoder) *const objc.Runtime {
        return self.rt orelse objc.get();
    }

    pub inline fn isNull(self: BlitCommandEncoder) bool {
        return self.id == null;
    }

    pub inline fn retain(self: BlitCommandEncoder) void {
        if (self.id == null) return;
        _ = self.runtime().objc_retain(self.id);
    }

    pub inline fn release(self: BlitCommandEncoder) void {
        if (self.id == null) return;
        self.runtime().objc_release(self.id);
    }

    pub inline fn endEncoding(self: BlitCommandEncoder) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel) callconv(.c) void)(self.id, rt.sels.endEncoding);
    }

    pub inline fn synchronizeTexture(self: BlitCommandEncoder, tex: Texture, slice: usize, level: usize) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.synchronizeTexture_slice_level,
            tex.id,
            slice,
            level,
        );
    }

    pub inline fn copyFromTexture(
        self: BlitCommandEncoder,
        src_tex: Texture,
        src_slice: usize,
        src_level: usize,
        src_origin: Origin,
        src_size: Size,
        dst_tex: Texture,
        dst_slice: usize,
        dst_level: usize,
        dst_origin: Origin,
    ) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id, usize, usize, Origin, Size, Id, usize, usize, Origin) callconv(.c) void)(
            self.id,
            rt.sels.copyFromTexture_sourceSlice_sourceLevel_sourceOrigin_sourceSize_toTexture_destinationSlice_destinationLevel_destinationOrigin,
            src_tex.id,
            src_slice,
            src_level,
            src_origin,
            src_size,
            dst_tex.id,
            dst_slice,
            dst_level,
            dst_origin,
        );
    }

    pub inline fn copyFromBuffer(
        self: BlitCommandEncoder,
        src_buf: Buffer,
        src_offset: usize,
        src_bytes_per_row: usize,
        src_bytes_per_image: usize,
        src_size: Size,
        dst_tex: Texture,
        dst_slice: usize,
        dst_level: usize,
        dst_origin: Origin,
    ) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id, usize, usize, usize, Size, Id, usize, usize, Origin) callconv(.c) void)(
            self.id,
            rt.sels.copyFromBuffer_sourceOffset_sourceBytesPerRow_sourceBytesPerImage_sourceSize_toTexture_destinationSlice_destinationLevel_destinationOrigin,
            src_buf.id,
            src_offset,
            src_bytes_per_row,
            src_bytes_per_image,
            src_size,
            dst_tex.id,
            dst_slice,
            dst_level,
            dst_origin,
        );
    }

    pub inline fn copyFromTextureToBuffer(
        self: BlitCommandEncoder,
        src_tex: Texture,
        src_slice: usize,
        src_level: usize,
        src_origin: Origin,
        src_size: Size,
        dst_buf: Buffer,
        dst_offset: usize,
        dst_bytes_per_row: usize,
        dst_bytes_per_image: usize,
    ) void {
        const rt = self.runtime();
        objc.sendWith(rt, *const fn (Id, Sel, Id, usize, usize, Origin, Size, Id, usize, usize, usize) callconv(.c) void)(
            self.id,
            rt.sels.copyFromTexture_sourceSlice_sourceLevel_sourceOrigin_sourceSize_toBuffer_destinationOffset_destinationBytesPerRow_destinationBytesPerImage,
            src_tex.id,
            src_slice,
            src_level,
            src_origin,
            src_size,
            dst_buf.id,
            dst_offset,
            dst_bytes_per_row,
            dst_bytes_per_image,
        );
    }
};

pub const Library = struct {
    id: Id = null,

    pub inline fn isNull(self: Library) bool {
        return self.id == null;
    }

    pub inline fn release(self: Library) void {
        objc.release(self.id);
    }

    pub fn newFunctionWithName(self: Library, fn_name: []const u8, diag: *Diag) Error!Function {
        const rt = objc.get();
        const ns_name = objc.nsStringFromSlice(fn_name);
        if (ns_name == null) {
            diag.set("metal: failed to allocate NSString for function name");
            return error.OutOfMemory;
        }
        defer objc.release(ns_name);

        const f = objc.send(*const fn (Id, Sel, Id) callconv(.c) Id)(self.id, rt.sels.newFunctionWithName, ns_name);
        if (f == null) {
            diag.print("metal: function '{s}' not found in compiled library", .{fn_name});
            return error.ShaderCompile;
        }
        return .{ .id = f };
    }
};

pub const Function = struct {
    id: Id = null,

    pub inline fn isNull(self: Function) bool {
        return self.id == null;
    }

    pub inline fn release(self: Function) void {
        objc.release(self.id);
    }
};

pub const RenderPipelineState = struct {
    id: Id = null,

    pub inline fn isNull(self: RenderPipelineState) bool {
        return self.id == null;
    }

    pub inline fn release(self: RenderPipelineState) void {
        objc.release(self.id);
    }
};

pub const DepthStencilState = struct {
    id: Id = null,

    pub inline fn isNull(self: DepthStencilState) bool {
        return self.id == null;
    }

    pub inline fn release(self: DepthStencilState) void {
        objc.release(self.id);
    }
};

pub const Texture = struct {
    id: Id = null,

    pub inline fn isNull(self: Texture) bool {
        return self.id == null;
    }

    pub inline fn eql(a: Texture, b: Texture) bool {
        return a.id == b.id;
    }

    pub inline fn retain(self: Texture) void {
        _ = objc.retain(self.id);
    }

    pub inline fn release(self: Texture) void {
        objc.release(self.id);
    }

    pub inline fn width(self: Texture) u32 {
        if (self.id == null) return 0;
        const rt = objc.get();
        return @intCast(objc.send(*const fn (Id, Sel) callconv(.c) usize)(self.id, rt.sels.width));
    }

    pub inline fn height(self: Texture) u32 {
        if (self.id == null) return 0;
        const rt = objc.get();
        return @intCast(objc.send(*const fn (Id, Sel) callconv(.c) usize)(self.id, rt.sels.height));
    }

    pub fn newTextureViewWithSwizzle(self: Texture, pf: PixelFormat, tt: TextureType, swizzle: TextureSwizzleChannels) Texture {
        const rt = objc.get();
        const range = objc.NSRange{ .location = 0, .length = 1 };
        const view = objc.send(*const fn (Id, Sel, usize, usize, objc.NSRange, objc.NSRange, TextureSwizzleChannels) callconv(.c) Id)(
            self.id,
            rt.sels.newTextureViewWithPixelFormat_textureType_levels_slices_swizzle,
            @backingInt(pf),
            @backingInt(tt),
            range,
            range,
            swizzle,
        );
        return .{ .id = view };
    }

    pub inline fn getBytes(self: Texture, dst: [*]u8, bytes_per_row: usize, region: Region, mipmap_level: usize) void {
        const rt = objc.get();
        objc.send(*const fn (Id, Sel, [*]u8, usize, Region, usize) callconv(.c) void)(
            self.id,
            rt.sels.getBytes_bytesPerRow_fromRegion_mipmapLevel,
            dst,
            bytes_per_row,
            region,
            mipmap_level,
        );
    }
};

pub const Buffer = struct {
    id: Id = null,
    length: usize = 0,
    managed: bool = false,

    pub inline fn isNull(self: Buffer) bool {
        return self.id == null;
    }

    pub inline fn release(self: Buffer) void {
        objc.release(self.id);
    }

    pub inline fn contents(self: Buffer) ?[*]u8 {
        if (self.id == null) return null;
        const rt = objc.get();
        return objc.send(*const fn (Id, Sel) callconv(.c) ?[*]u8)(self.id, rt.sels.contents);
    }

    pub inline fn didModifyRange(self: Buffer, offset: usize, len: usize) void {
        if (!self.managed or self.id == null or len == 0) return;
        const rt = objc.get();
        objc.send(*const fn (Id, Sel, objc.NSRange) callconv(.c) void)(
            self.id,
            rt.sels.didModifyRange,
            .{ .location = offset, .length = len },
        );
    }

    /// Creates a +1 retained linear 2D texture view backed by this buffer at `offset` with row
    /// stride `bytes_per_row` (both aligned to `Device.minimumLinearTextureAlignmentForPixelFormat`).
    /// Caller must call `release()` on the returned Texture.
    pub fn newTextureWithDescriptor(self: Buffer, desc: TextureDescriptor, offset: usize, bytes_per_row: usize) Texture {
        if (self.id == null) return .{};
        const rt = objc.get();
        const td = objc.sendWith(rt, *const fn (Class, Sel) callconv(.c) Id)(rt.classes.MTLTextureDescriptor, rt.sels.new);
        if (td == null) return .{};
        defer objc.release(td);

        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setTextureType, @backingInt(desc.texture_type));
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setPixelFormat, @backingInt(desc.pixel_format));
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setWidth, desc.width);
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setHeight, desc.height);
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setStorageMode, @backingInt(desc.storage_mode));
        objc.sendWith(rt, *const fn (Id, Sel, usize) callconv(.c) void)(td, rt.sels.setUsage, desc.usage);

        return .{
            .id = objc.sendWith(rt, *const fn (Id, Sel, Id, usize, usize) callconv(.c) Id)(
                self.id,
                rt.sels.newTextureWithDescriptor_offset_bytesPerRow,
                td,
                offset,
                bytes_per_row,
            ),
        };
    }

    pub fn copyFromSlice(self: Buffer, data: []const u8) void {
        if (data.len == 0) return;
        const ptr = self.contents() orelse return;
        @memcpy(ptr[0..data.len], data);
        self.didModifyRange(0, data.len);
    }
};

test "isCopyBlend matches only pure overwrite BlendCopy (O3)" {
    try std.testing.expect(isCopyBlend(.one, .one, .zero, .zero, .add, .add));
    try std.testing.expect(!isCopyBlend(.one, .one, .one_minus_source_alpha, .one_minus_source_alpha, .add, .add));
    try std.testing.expect(!isCopyBlend(.zero, .zero, .zero, .zero, .add, .add));
    try std.testing.expect(!isCopyBlend(.one, .one, .zero, .zero, .subtract, .add));
    try std.testing.expect(!isCopyBlend(.one, .one, .zero, .zero, .add, .max));
    try std.testing.expect(!isCopyBlend(.source_alpha, .one, .zero, .zero, .add, .add));
    try std.testing.expect(!isCopyBlend(.one, .source_alpha, .zero, .zero, .add, .add));
    try std.testing.expect(!isCopyBlend(.one, .one, .one, .zero, .add, .add));
    try std.testing.expect(!isCopyBlend(.one, .one, .zero, .one, .add, .add));
}

test "RenderCommandEncoder caches objc.Runtime and linear texture alignment works (O1/O7, real Metal)" {
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const dev = createSystemDefaultDevice() orelse return error.SkipZigTest;
    defer dev.release();

    if (dev.has_unified_memory) {
        const align_rgba = dev.minimumLinearTextureAlignmentForPixelFormat(.rgba8_unorm);
        const align_r8 = dev.minimumLinearTextureAlignmentForPixelFormat(.r8_unorm);
        try std.testing.expect(align_rgba > 0 and std.math.isPowerOfTwo(align_rgba));
        try std.testing.expect(align_r8 > 0 and std.math.isPowerOfTwo(align_r8));
    }

    const cq = dev.newCommandQueue();
    defer cq.release();
    const tex = dev.newTextureWithDescriptor(.{
        .pixel_format = .rgba8_unorm,
        .width = 4,
        .height = 4,
        .storage_mode = .private,
        .usage = texture_usage_render_target,
    });
    defer tex.release();

    var rrpd = ReusableRenderPass.init();
    defer rrpd.deinit();
    try std.testing.expect(rrpd.rt != null);

    const cb = cq.commandBuffer();
    const rce = rrpd.beginEncoder(cb, tex, .clear, .{});
    try std.testing.expect(!rce.isNull());
    try std.testing.expect(rce.rt != null);
    rce.endEncoding();
    cb.commit();
    cb.waitUntilCompleted();
}
