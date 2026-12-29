const std = @import("std");
const Allocator = std.mem.Allocator;
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const handles = @import("../handles.zig");
const state_cache = @import("../state_cache.zig");
const sync = @import("../sync.zig");
const time = @import("../time.zig");
const replayer = @import("../replayer.zig");
const upload_arena = @import("../upload_arena.zig");
const dynlib = @import("../dynlib.zig");
const pixel_regions = @import("../pixel_regions.zig");

const objc = @import("objc.zig");
const cf = @import("cf.zig");
const iosurface = @import("iosurface.zig");
const mtl = @import("mtl.zig");
const ca = @import("ca.zig");
const buffers = @import("buffers.zig");
const pipeline = @import("pipeline.zig");
const swapchain = @import("swapchain.zig");
const layer_surface = @import("layer_surface.zig");
const surface_mod = @import("surface.zig");

const Diag = errors.Diag;
const Error = errors.Error;
const Surface = surface_mod.Surface;
const MainPresentItem = surface_mod.MainPresentItem;

const max_command_buffers_in_flight: usize = 16;
const max_encoders_per_command_buffer: u32 = 512;
const metal_vertex_buffer_index: usize = 0;
const metal_internal_uniform_buffer_index: usize = 1;
const metal_user_uniform_buffer_index: usize = 2;
const metal_depth_clear_buffer_index: usize = 3;
const metal_max_inline_uniform_bytes: usize = 4096;
const metal_max_inline_quads: usize = metal_max_inline_uniform_bytes / @sizeOf(abi.QuadInstance); // 85 quads (4080 B <= 4096 B)
const max_inline_upload_regions: usize = metal_max_inline_uniform_bytes / @sizeOf(UploadParams); // 128 regions (4096 B <= 4096 B)
const housekeeping_tick_ns: u64 = 50 * std.time.ns_per_ms;

const quad_vertex_msl =
    \\#include <metal_stdlib>
    \\using namespace metal;
    \\struct GgfxQuadInstance {
    \\    float4 dst_rect;
    \\    float4 src_rect;
    \\    float4 color;
    \\};
    \\struct GgfxQuadInternal {
    \\    float4 _pad[14];
    \\    float4x4 projection;
    \\};
    \\struct GgfxQuadOut {
    \\    float4 position [[position]];
    \\    float2 src_pos  [[user(loc0)]];
    \\    float4 color    [[user(loc1)]];
    \\    float4 custom   [[user(loc2)]];
    \\};
    \\vertex GgfxQuadOut ggfx_quad_vertex(
    \\    uint vid [[vertex_id]],
    \\    uint iid [[instance_id]],
    \\    const device GgfxQuadInstance* quads [[buffer(0)]],
    \\    constant GgfxQuadInternal& internal [[buffer(1)]]
    \\) {
    \\    const GgfxQuadInstance q = quads[iid];
    \\    const bool right = (vid & 1u) != 0u;
    \\    const bool bottom = (vid & 2u) != 0u;
    \\    const float2 dst_pos = float2(
    \\        right ? q.dst_rect.z : q.dst_rect.x,
    \\        bottom ? q.dst_rect.w : q.dst_rect.y
    \\    );
    \\    const float2 src_pos = float2(
    \\        right ? q.src_rect.z : q.src_rect.x,
    \\        bottom ? q.src_rect.w : q.src_rect.y
    \\    );
    \\    GgfxQuadOut out;
    \\    out.position = internal.projection * float4(dst_pos, 0.0, 1.0);
    \\    out.src_pos = src_pos;
    \\    out.color = q.color;
    \\    out.custom = float4(0.0);
    \\    return out;
    \\}
    \\
;

const depth_clear_msl =
    \\#include <metal_stdlib>
    \\using namespace metal;
    \\vertex float4 ggfx_clear_depth_vs(uint vid [[vertex_id]], constant float& depth [[buffer(3)]]) {
    \\    float2 pos = float2((vid == 1) ? 3.0 : -1.0, (vid == 2) ? 3.0 : -1.0);
    \\    return float4(pos, depth, 1.0);
    \\}
    \\fragment void ggfx_clear_depth_fs() {}
    \\
;

// Render-pass pixel upload, texture copy, and unified-memory readback shaders. Executing
// WritePixels, kept-swapchain copies, and unified-memory ReadPixels through
// MTLRenderCommandEncoder instead of MTLBlitCommandEncoder avoids initializing Apple Silicon
// AGX's separate ~212 MB Blit/Compute kernel shmem pool while keeping .private texture
// compression and exact GPU command ordering.
const blit_render_msl =
    \\#include <metal_stdlib>
    \\using namespace metal;
    \\struct GgfxUploadParams {
    \\    float4 ndc_rect;
    \\    uint2  origin;
    \\    uint   bpr;
    \\    uint   byte_off;
    \\};
    \\struct GgfxUploadOut {
    \\    float4 position [[position]];
    \\    uint   iid      [[flat]];
    \\};
    \\vertex GgfxUploadOut ggfx_upload_vs(
    \\    uint vid [[vertex_id]],
    \\    uint iid [[instance_id]],
    \\    constant GgfxUploadParams* params [[buffer(1)]]
    \\) {
    \\    constant GgfxUploadParams& p = params[iid];
    \\    float x = (vid & 1u) ? p.ndc_rect.z : p.ndc_rect.x;
    \\    float y = (vid & 2u) ? p.ndc_rect.w : p.ndc_rect.y;
    \\    GgfxUploadOut out;
    \\    out.position = float4(x, y, 0.0f, 1.0f);
    \\    out.iid = iid;
    \\    return out;
    \\}
    \\fragment float4 ggfx_upload_rgba8_fs(
    \\    GgfxUploadOut in [[stage_in]],
    \\    const device uchar4* src [[buffer(0)]],
    \\    constant GgfxUploadParams* params [[buffer(1)]]
    \\) {
    \\    constant GgfxUploadParams& p = params[in.iid];
    \\    uint x = uint(in.position.x) - p.origin.x;
    \\    uint y = uint(in.position.y) - p.origin.y;
    \\    return float4(src[(p.byte_off >> 2u) + y * (p.bpr >> 2u) + x]) * (1.0f / 255.0f);
    \\}
    \\fragment float4 ggfx_upload_r8_fs(
    \\    GgfxUploadOut in [[stage_in]],
    \\    const device uchar* src [[buffer(0)]],
    \\    constant GgfxUploadParams* params [[buffer(1)]]
    \\) {
    \\    constant GgfxUploadParams& p = params[in.iid];
    \\    uint x = uint(in.position.x) - p.origin.x;
    \\    uint y = uint(in.position.y) - p.origin.y;
    \\    uint off = p.byte_off + y * p.bpr + x;
    \\    return float4(float(src[off]) * (1.0f / 255.0f), 0.0f, 0.0f, 1.0f);
    \\}
    \\vertex float4 ggfx_tex_copy_vs(uint vid [[vertex_id]]) {
    \\    float2 pos = float2((vid == 1u) ? 3.0f : -1.0f, (vid == 2u) ? 3.0f : -1.0f);
    \\    return float4(pos, 0.0f, 1.0f);
    \\}
    \\fragment float4 ggfx_tex_copy_fs(
    \\    float4 pos [[position]],
    \\    texture2d<float> src [[texture(0)]],
    \\    constant int2& offset [[buffer(0)]]
    \\) {
    \\    return src.read(uint2(int2(pos.xy) + offset));
    \\}
    \\
;

const UploadParams = extern struct {
    ndc_rect: [4]f32,
    origin_x: u32,
    origin_y: u32,
    bpr: u32,
    byte_off: u32,
};

const DepthStencilKey = struct {
    compare: mtl.CompareFunction = .always,
    write: bool = false,

    fn eql(a: DepthStencilKey, b: DepthStencilKey) bool {
        return a.compare == b.compare and a.write == b.write;
    }
};

/// Metal-specific per-encoder state cached alongside `state_cache.BindCache`.
const MetalEncoderState = struct {
    vertex_internal_version: u64 = 0,
    fragment_internal_shader: u32 = 0,
    user_shader: u32 = 0,
    user_bytes: usize = 0,
    user_vertex_bound: bool = false,
    dss_key: DepthStencilKey = .{},
    dss_set: bool = false,
    cull_mode: mtl.CullMode = .none,
    cull_set: bool = false,
    winding: mtl.Winding = .clockwise,
    winding_set: bool = false,
    inline_quads_bound: bool = false,
    inline_quads_gen: u64 = 0,

    fn reset(self: *MetalEncoderState) void {
        self.* = .{};
    }
};

/// Copy of the live surface list, taken so Metal calls run without `surfaces_lock` held.
/// Apps have a handful of surfaces; past the inline capacity the list spills to the heap.
const SurfaceSnapshot = struct {
    stack: [16]*Surface = undefined,
    spill: std.ArrayList(*Surface) = .empty,
    len: usize = 0,

    fn take(self: *SurfaceSnapshot, be: *Backend, diag: *Diag) Error!void {
        be.surfaces_lock.lock();
        defer be.surfaces_lock.unlock();
        var it = be.surfaces.iterator();
        while (it.next()) |entry| {
            const s = entry.value.*;
            if (self.len < self.stack.len) {
                self.stack[self.len] = s;
            } else {
                if (self.spill.items.len == 0) {
                    self.spill.appendSlice(be.gpa, &self.stack) catch return oomSnapshot(diag);
                }
                self.spill.append(be.gpa, s) catch return oomSnapshot(diag);
            }
            self.len += 1;
        }
    }

    fn oomSnapshot(diag: *Diag) Error {
        diag.set("metal: out of memory snapshotting the surface list");
        return error.OutOfMemory;
    }

    fn items(self: *SurfaceSnapshot) []*Surface {
        return if (self.spill.items.len > 0) self.spill.items else self.stack[0..self.len];
    }

    fn deinit(self: *SurfaceSnapshot, gpa: Allocator) void {
        self.spill.deinit(gpa);
    }
};

const Image = struct {
    width: u32,
    height: u32,
    internal_width: u32,
    internal_height: u32,
    format: abi.PixelFormat,
    is_screen: bool,
    surface_handle: u64,
    texture: mtl.Texture = .{},
    /// Swizzled view used when sampling an A8 (R8Unorm -> RRRR) or opaque external (RGB1) texture.
    sampled: mtl.Texture = .{},
    /// 32-bit float depth attachment (`storageModePrivate`, `usageRenderTarget`) when `has_depth`.
    depth_texture: mtl.Texture = .{},
    has_depth: bool = false,

    // External IOSurface image state (read-only, non-atlased, exact width/height). `texture` and
    // `sampled` are those of `ext_backing`, which owns them: the two images of an NV12 surface
    // share one backing. `is_nv12_plane` tells one of those two, whose `texture` is the R8 texture
    // of the Y plane or the RG8 texture of the chroma plane, which only a shader makes pixels of.
    is_external: bool = false,
    ext_backing: ?*ExternalBacking = null,
    is_nv12_plane: bool = false,
    readback_swap_rb: bool = false,
    readback_force_opaque: bool = false,

    fn colorPixelFormat(self: *const Image) mtl.PixelFormat {
        if (self.is_screen) return .bgra8_unorm;
        return switch (self.format) {
            .rgba8 => .rgba8_unorm,
            .a8 => .r8_unorm,
        };
    }

    /// Bytes of the textures an offscreen image owns; a screen's belong to its surface and an
    /// external IOSurface belongs to its producer.
    fn textureBytes(self: *const Image) u64 {
        if (self.is_screen or self.is_external) return 0;
        const bpp: u64 = switch (self.format) {
            .rgba8 => 4,
            .a8 => 1,
        };
        const depth: u64 = if (self.has_depth) 4 else 0; // Depth32Float
        return @as(u64, self.internal_width) * self.internal_height * (bpp + depth);
    }

    fn viewportSize(self: *const Image) [2]u32 {
        if (self.is_screen) return .{ self.width, self.height };
        return .{ self.internal_width, self.internal_height };
    }
};

/// The backing of one imported external IOSurface: its Metal textures, the IOSurface use count
/// and CF reference, and the release token. The images of the import refer to it, one for a
/// surface of one plane and two, the Y and the chroma plane, for an NV12 surface, and it is
/// released, and its token retired, once, after all of them are disposed and the GPU is done
/// with every command buffer that read either texture.
const ExternalBacking = struct {
    surface: iosurface.IOSurfaceRef = null,
    /// The texture of a surface of one plane, or of the Y plane of an NV12 surface.
    y_tex: mtl.Texture = .{},
    /// The opaque view of `y_tex`, for a surface of one plane imported as opaque.
    sampled: mtl.Texture = .{},
    /// The texture of the chroma plane of an NV12 surface.
    uv_tex: mtl.Texture = .{},
    release_token: u64 = 0,
    /// The images that are not disposed yet.
    plane_refs: u32,
    /// The latest epoch whose command buffer reads one of the textures; null if none ever did.
    max_used_epoch: ?u64 = null,
    /// Whether every image is disposed, and the backing waits in `deferred_external_backings`
    /// for the GPU.
    retired: bool = false,

    fn markUsed(self: *ExternalBacking, epoch: u64) void {
        if (self.max_used_epoch) |prev| {
            if (epoch <= prev) return;
        }
        self.max_used_epoch = epoch;
    }

    /// Releases what the backing holds, in the one order that is right: the view, the textures,
    /// the use count, the CF reference. What an import that failed never took is null, and left.
    fn releaseResources(self: *ExternalBacking) void {
        if (!self.sampled.isNull()) self.sampled.release();
        if (!self.uv_tex.isNull()) self.uv_tex.release();
        if (!self.y_tex.isNull()) self.y_tex.release();
        if (self.surface != null) {
            iosurface.decrementUseCount(self.surface);
            cf.release(self.surface);
        }
        self.sampled = .{};
        self.uv_tex = .{};
        self.y_tex = .{};
        self.surface = null;
    }
};

fn fixupExternalReadback(px: []u8, swap_rb: bool, force_opaque: bool) void {
    if (!swap_rb and !force_opaque) return;
    var i: usize = 0;
    while (i + 3 < px.len) : (i += 4) {
        if (swap_rb) {
            const tmp = px[i];
            px[i] = px[i + 2];
            px[i + 2] = tmp;
        }
        if (force_opaque) {
            px[i + 3] = 0xFF;
        }
    }
}

/// What `memoryStats` reports beyond the device's own count and the buffer pool. The rendering
/// thread stores them as resources come and go and after each submission; any thread reads.
const MemoryCounters = struct {
    const Count = std.atomic.Value(u64);

    image_bytes: Count = .init(0),
    image_count: Count = .init(0),
    released_image_bytes: Count = .init(0),
    in_flight_buffer_bytes: Count = .init(0),
    in_flight_buffer_count: Count = .init(0),
    in_flight_submissions: Count = .init(0),
    upload_arena_bytes: Count = .init(0),
    readback_buffer_bytes: Count = .init(0),
    committed_command_buffers: Count = .init(0),
};

pub const Backend = struct {
    gpa: Allocator,
    device: mtl.Device,
    cq: mtl.CommandQueue,
    color_space: u32,
    no_iosurface: bool,
    max_image_size: u32,
    supports_a8: bool,
    iosurface_available: bool,

    // Active command buffer & encoders (render thread only; at most one encoder active at a time).
    cb: mtl.CommandBuffer = .{},
    /// Monotonically increasing generation assigned to each newly allocated command buffer.
    cb_gen: u64 = 0,
    rce: mtl.RenderCommandEncoder = .{},
    bce: mtl.BlitCommandEncoder = .{},
    reusable_rpd: mtl.ReusableRenderPass = .{},
    encoders: u32 = 0,
    encoder_has_drawn: bool = false,
    cache: state_cache.BindCache = .{},
    enc_state: MetalEncoderState = .{},
    last_dst_id: u32 = 0,
    last_dst_surface_handle: u64 = 0,

    // Current vertex & index buffer sub-allocations (owned by the ring's submission records,
    // carried forward across intermediate commits while bound).
    vb: mtl.Buffer = .{},
    vb_offset: usize = 0,
    ib: mtl.Buffer = .{},
    ib_offset: usize = 0,
    bound_vb_offset: usize = 0,

    // Current instanced quad source: either inline staging (<= 85 quads via setVertexBytes,
    // zero MTLBuffer) or a buffer sub-allocation / shared upload arena slice.
    qb: mtl.Buffer = .{},
    qb_offset: usize = 0,
    inline_quads: [metal_max_inline_quads]abi.QuadInstance = undefined,
    inline_quad_count: u32 = 0,
    using_inline_quads: bool = false,
    inline_quads_gen: u64 = 0,

    // Standalone GPU-mapped shared upload arena (exclusively owned by Backend until retired).
    shared_upload_buf: mtl.Buffer = .{},
    shared_upload_ptr: ?[*]u8 = null,
    shared_arena_id: u32 = 0,
    next_arena_id: u32 = 0,

    /// Shared readback buffer reused by every `readPixels` call, grown up to
    /// `buffers.large_buffer_threshold`; a larger readback uses a buffer of its own that it
    /// releases when done. `readPixels` waits for its copy to complete before returning, so no
    /// GPU work still writes it on reuse. Released on `trim` and `deinit`.
    readback_buf: mtl.Buffer = .{},

    ring: buffers.ResourceRing,
    vertex_cache: pipeline.VertexStageCache = .{},
    depth_stencil_states: [8][2]mtl.DepthStencilState = @splat(@splat(.{})),
    depth_clear_lib: mtl.Library = .{},
    depth_clear_vs: mtl.Function = .{},
    depth_clear_fs: mtl.Function = .{},
    depth_clear_pipelines: [3]mtl.RenderPipelineState = @splat(.{}),
    quad_lib: mtl.Library = .{},
    quad_vs: mtl.Function = .{},
    blit_render_lib: mtl.Library = .{},
    upload_rgba8_rps: mtl.RenderPipelineState = .{},
    upload_r8_rps: mtl.RenderPipelineState = .{},
    tex_copy_pipelines: [3]mtl.RenderPipelineState = @splat(.{}),

    images: handles.HandleTable(Image) = .{},
    shaders: handles.HandleTable(pipeline.Shader) = .{},
    surfaces: handles.SurfaceTable(*Surface) = .{},
    surfaces_lock: sync.Mutex = .{},

    // Deferred main-thread present queue.
    // Lock order: present_exec_lock -> main_present_lock.
    present_exec_lock: sync.Mutex = .{},
    main_present_lock: sync.Mutex = .{},
    main_presents: std.ArrayList(MainPresentItem) = .empty,

    // Housekeeping thread (250ms swapchain purgeable + 500ms displaylink idle stop + idle pooled
    // buffer eviction). Sleeps without a timeout until armed by a present, waitForRefresh, or a
    // gc that leaves buffers in the pool.
    hk_mu: sync.Mutex = .{},
    hk_cv: sync.Condition = .{},
    hk_stop: bool = false,
    hk_armed: bool = false,
    hk_thread: ?std.Thread = null,

    main_thread_mode: std.atomic.Value(u32) = std.atomic.Value(u32).init(0),
    device_lost: std.atomic.Value(bool) = .init(false),

    // DebugStats counters.
    live_pipelines: u64 = 0,
    submits: u64 = 0,
    draws: u64 = 0,
    binds_skipped: u64 = 0,
    uploaded_bytes: u64 = 0,
    completed_frames: u64 = 0,

    mem: MemoryCounters = .{},
    /// Textures of disposed images that submissions in flight may still hold.
    released_images_mu: sync.Mutex = .{},
    released_images: buffers.ReleasedBytes = .{},

    // Render-thread-only external IOSurface retirement state (never mutated by housekeepingMain).
    // A backing is live while an image refers to it, then deferred until the GPU is done with it.
    // Both lists have room, taken when a backing is imported, for every backing that may yet be
    // deferred and for every token that may yet be retired: nothing allocates on the way out.
    //   deferred_external_backings.capacity >= deferred.len + live_external_backings
    //   retired_release_tokens.capacity     >= retired.len + outstanding_release_tokens
    deferred_external_backings: std.ArrayList(*ExternalBacking) = .empty,
    retired_release_tokens: std.ArrayList(u64) = .empty,
    live_external_backings: usize = 0,
    outstanding_release_tokens: usize = 0,
    force_blit_readback_for_test: bool = false,

    /// Optional autorelease pool hooks called by `root.zig` around every exported C entry point.
    pub fn enterAutoreleasePool() ?*anyopaque {
        return objc.autoreleasePoolPush();
    }

    pub fn leaveAutoreleasePool(pool: ?*anyopaque) void {
        objc.autoreleasePoolPop(pool);
    }

    pub fn init(gpa: Allocator, opts: *const abi.DeviceOptions, caps: *abi.DriverCaps, diag: *Diag) Error!*Backend {
        if (objc.ensureLoaded() == null) {
            diag.set("metal: failed to load Objective-C runtime");
            return error.BackendUnavailable;
        }
        const dev = mtl.createSystemDefaultDevice() orelse {
            diag.set("metal: MTLCreateSystemDefaultDevice returned nil");
            return error.BackendUnavailable;
        };
        errdefer dev.release();

        // Cap max command buffers to 16 (Apple default is 64) to keep the AGX driver's
        // per-queue command buffer pool tight; ggfx has at most 2-3 frames in flight. The cap
        // counts uncompleted command buffers only: retained-but-completed ones (the ring keeps
        // them until `gc`) do not hold a slot, so a frame committing more than 16 (readback
        // loops, drawable acquisitions, encoder rollover) just waits for the GPU to drain, never
        // deadlocks.
        const cq = dev.newCommandQueueWithMaxCommandBufferCount(max_command_buffers_in_flight);
        if (cq.isNull()) {
            diag.set("metal: newCommandQueueWithMaxCommandBufferCount returned nil");
            return error.BackendUnavailable;
        }
        errdefer cq.release();

        const max_img_size = dev.maxImageSize();
        const supports_a8 = mtl.textureSwizzleAvailable();
        const iosurface_available = cf.ensureLoaded() != null and iosurface.ensureLoaded() != null;
        const color_space: u32 = if (opts.color_space == 2) 2 else 1;
        const frames_in_flight: u32 = if (opts.frames_in_flight == 3) 3 else 2;

        const self = gpa.create(Backend) catch return error.OutOfMemory;
        errdefer gpa.destroy(self);

        self.* = .{
            .gpa = gpa,
            .device = dev,
            .cq = cq,
            .color_space = color_space,
            .no_iosurface = (opts.flags & abi.device_metal_no_iosurface) != 0,
            .max_image_size = max_img_size,
            .supports_a8 = supports_a8,
            .iosurface_available = iosurface_available,
            .reusable_rpd = mtl.ReusableRenderPass.init(),
            .ring = buffers.ResourceRing.init(dev),
            .main_thread_mode = std.atomic.Value(u32).init(opts.main_thread_mode),
        };

        // Start per-device housekeeping thread (50ms tick for idle purge & display link stop).
        self.hk_thread = std.Thread.spawn(.{}, housekeepingMain, .{self}) catch null;

        caps.* = std.mem.zeroes(abi.DriverCaps);
        caps.struct_size = @sizeOf(abi.DriverCaps);
        caps.backend = @backingInt(abi.Backend.metal);
        caps.max_image_size = max_img_size;
        caps.flags = abi.cap_flips_y |
            (if (supports_a8) abi.cap_supports_a8 else 0) |
            abi.cap_kept_surfaces |
            abi.cap_damage_surfaces |
            abi.cap_shared_upload_arena |
            abi.cap_supports_3d |
            abi.cap_instanced_quads |
            (if (dev.has_unified_memory) abi.cap_unified_memory else 0);
        caps.shader_format = @backingInt(abi.ShaderFormat.msl);
        caps.shader_version = 0;
        caps.color_space = color_space;
        caps.frames_in_flight = frames_in_flight;

        const dev_name = dev.name();
        const copy_len = @min(dev_name.len, caps.device_name.len - 1);
        if (copy_len > 0) @memcpy(caps.device_name[0..copy_len], dev_name[0..copy_len]);
        caps.device_name[copy_len] = 0;
        caps.max_upload_arena_bytes = upload_arena.max_size;
        caps.vertex_alignment = upload_arena.default_vertex_alignment;
        caps.reserved0 = 0;

        return self;
    }

    pub fn deinit(self: *Backend) void {
        const gpa = self.gpa;

        // 1. Stop and join housekeeping thread first so no background thread touches surfaces.
        if (self.hk_thread) |t| {
            self.hk_mu.lock();
            self.hk_stop = true;
            self.hk_cv.broadcast();
            self.hk_mu.unlock();
            t.join();
            self.hk_thread = null;
        }
        self.hk_cv.deinit();
        self.hk_mu.deinit();

        // 2. End any active encoder and commit any active command buffer so waits never stall.
        self.flushRenderCommandEncoderIfNeeded();
        self.flushBlitCommandEncoderIfNeeded();
        self.reusable_rpd.deinit();
        if (!self.cb.isNull()) {
            _ = self.commitActiveCommandBuffer(true);
        }

        // 3. Cancel/drain any pending main-thread presents before waiting/destroying surfaces.
        self.present_exec_lock.lock();
        self.main_present_lock.lock();
        for (self.main_presents.items) |*item| {
            item.cancel();
        }
        self.main_presents.deinit(gpa);
        self.main_present_lock.unlock();
        self.present_exec_lock.unlock();
        self.main_present_lock.deinit();
        self.present_exec_lock.deinit();

        // 4. Wait for all in-flight GPU work and release pooled/transient buffers & CBs.
        self.ring.deinit(gpa);
        if (!self.shared_upload_buf.isNull()) {
            self.shared_upload_buf.release();
            self.shared_upload_buf = .{};
            self.shared_upload_ptr = null;
        }
        self.releaseReadbackBuffer();

        // 4b. Release all deferred external IOSurface backings now that GPU work is idle.
        for (self.deferred_external_backings.items) |backing| {
            backing.releaseResources();
            gpa.destroy(backing);
        }
        self.deferred_external_backings.deinit(gpa);
        self.retired_release_tokens.deinit(gpa);
        self.live_external_backings = 0;
        self.outstanding_release_tokens = 0;

        // 5. Release all live images. An external backing goes with the last image that refers
        // to it, so that the two planes of an NV12 surface release it once.
        for (self.images.items.items) |*slot| {
            if (slot.*) |*img| {
                if (img.is_external) {
                    if (img.ext_backing) |backing| {
                        backing.plane_refs -= 1;
                        if (backing.plane_refs == 0) {
                            backing.releaseResources();
                            gpa.destroy(backing);
                        }
                    }
                } else {
                    if (!img.depth_texture.isNull()) img.depth_texture.release();
                    if (!img.sampled.isNull()) img.sampled.release();
                    if (!img.texture.isNull()) img.texture.release();
                }
                slot.* = null;
            }
        }
        self.images.deinit(gpa);

        // 6. Release all live shaders, cached vertex stages, depth-stencil states, and depth-clear pipeline.
        for (self.shaders.items.items) |*slot| {
            if (slot.*) |*sh| {
                _ = sh.deinit(gpa);
                slot.* = null;
            }
        }
        self.shaders.deinit(gpa);
        self.vertex_cache.deinit(gpa);

        for (&self.depth_stencil_states) |*row| {
            for (row) |*dss| {
                if (!dss.isNull()) {
                    dss.release();
                    dss.* = .{};
                }
            }
        }
        for (&self.depth_clear_pipelines) |*rps| {
            if (!rps.isNull()) {
                rps.release();
                rps.* = .{};
            }
        }
        if (!self.depth_clear_fs.isNull()) {
            self.depth_clear_fs.release();
            self.depth_clear_fs = .{};
        }
        if (!self.depth_clear_vs.isNull()) {
            self.depth_clear_vs.release();
            self.depth_clear_vs = .{};
        }
        if (!self.depth_clear_lib.isNull()) {
            self.depth_clear_lib.release();
            self.depth_clear_lib = .{};
        }
        if (!self.quad_vs.isNull()) {
            self.quad_vs.release();
            self.quad_vs = .{};
        }
        if (!self.quad_lib.isNull()) {
            self.quad_lib.release();
            self.quad_lib = .{};
        }
        for (&self.tex_copy_pipelines) |*rps| {
            if (!rps.isNull()) {
                rps.release();
                rps.* = .{};
            }
        }
        if (!self.upload_r8_rps.isNull()) {
            self.upload_r8_rps.release();
            self.upload_r8_rps = .{};
        }
        if (!self.upload_rgba8_rps.isNull()) {
            self.upload_rgba8_rps.release();
            self.upload_rgba8_rps = .{};
        }
        if (!self.blit_render_lib.isNull()) {
            self.blit_render_lib.release();
            self.blit_render_lib = .{};
        }

        // 7. Release all live surfaces.
        self.surfaces_lock.lock();
        var surf_it = self.surfaces.iterator();
        while (surf_it.next()) |entry| {
            const surf = entry.value.*;
            surf.deinit(gpa);
            gpa.destroy(surf);
        }
        self.surfaces.deinit(gpa);
        self.surfaces_lock.unlock();
        self.surfaces_lock.deinit();

        self.released_images.deinit(gpa);
        self.released_images_mu.deinit();

        // 8. Release command queue and device.
        self.cq.release();
        self.device.release();

        gpa.destroy(self);
    }

    pub fn armHousekeeping(self: *Backend) void {
        self.hk_mu.lock();
        if (!self.hk_armed) {
            self.hk_armed = true;
            self.hk_cv.signal();
        }
        self.hk_mu.unlock();
    }

    fn housekeepingMain(self: *Backend) void {
        while (true) {
            self.hk_mu.lock();
            while (!self.hk_stop and !self.hk_armed) {
                self.hk_cv.wait(&self.hk_mu);
            }
            if (self.hk_stop) {
                self.hk_mu.unlock();
                return;
            }
            _ = self.hk_cv.timedWaitNs(&self.hk_mu, housekeeping_tick_ns);
            const stop = self.hk_stop;
            // Clear hk_armed before scanning surfaces so a concurrent present or
            // waitForRefresh re-arms the thread and cannot lose its wakeup.
            self.hk_armed = false;
            self.hk_mu.unlock();
            if (stop) return;

            const pool = objc.autoreleasePoolPush();
            defer objc.autoreleasePoolPop(pool);

            const now = time.monotonicNs();
            var pending = false;
            self.surfaces_lock.lock();
            var hk_it = self.surfaces.iterator();
            while (hk_it.next()) |entry| {
                if (entry.value.*.tickHousekeeping(now)) {
                    pending = true;
                }
            }
            self.surfaces_lock.unlock();

            // Reclaim completed sealed submissions and expire idle pooled buffers even when
            // the app stops submitting.
            const hk = self.ring.tickHousekeeping(self.gpa);
            if (hk.had_error) {
                self.markDeviceLost();
            }
            self.reclaimReleasedImages(hk.oldest_epoch);
            self.mem.in_flight_buffer_bytes.store(hk.in_flight.bytes, .monotonic);
            self.mem.in_flight_buffer_count.store(hk.in_flight.count, .monotonic);
            self.mem.in_flight_submissions.store(hk.in_flight_submissions, .monotonic);
            if (hk.pending) {
                pending = true;
            }

            if (pending) {
                self.hk_mu.lock();
                self.hk_armed = true;
                self.hk_mu.unlock();
            }
        }
    }

    pub fn beginBatch(self: *Backend, diag: *Diag) Error!void {
        // Safety net: if caller did not call presentOnMainThread for previously queued presents,
        // drain them inline so no frames/buffers stay pinned.
        if (self.drainMainPresents()) {
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }

        const mode = self.main_thread_mode.load(.acquire);
        var snapshot: SurfaceSnapshot = .{};
        defer snapshot.deinit(self.gpa);
        try snapshot.take(self, diag);
        const surfs = snapshot.items();

        for (surfs) |surf| {
            surf.beginFrame();
            surf.updatePresentationState(mode, &self.ring);
        }
    }

    pub fn abortBatch(self: *Backend) bool {
        self.flushRenderCommandEncoderIfNeeded();
        self.flushBlitCommandEncoderIfNeeded();
        self.reusable_rpd.clearTexture();
        if (!self.cb.isNull()) {
            // Discard uncommitted command buffer cleanly so partial commands are never sent to GPU.
            self.ring.untrackCommandBuffer(self.cb);
            self.cb = .{};
            self.encoders = 0;
        }

        // Roll back uncommitted surface state: discard drawables acquired only in the aborted
        // uncommitted CB, and restore `cleared` to `committed_cleared` so already-committed
        // mid-batch command buffers are preserved.
        var snapshot: SurfaceSnapshot = .{};
        defer snapshot.deinit(self.gpa);
        var no_diag = Diag.none();
        var need_flush = false;
        if (snapshot.take(self, &no_diag)) |_| {
            for (snapshot.items()) |s| {
                if (s.rollbackUncommittedNoFlush()) need_flush = true;
                if (s.endFrameAndDropIfHiddenNoFlush(false)) need_flush = true;
            }
        } else |_| {
            self.surfaces_lock.lock();
            var it = self.surfaces.iterator();
            while (it.next()) |entry| {
                if (entry.value.*.rollbackUncommittedNoFlush()) need_flush = true;
                if (entry.value.*.endFrameAndDropIfHiddenNoFlush(false)) need_flush = true;
            }
            self.surfaces_lock.unlock();
        }
        if (need_flush) ca.Transaction.flush();

        self.resetEncoderState();
        self.vb = .{};
        self.vb_offset = 0;
        self.ib = .{};
        self.ib_offset = 0;
        self.qb = .{};
        self.qb_offset = 0;
        self.inline_quad_count = 0;
        self.using_inline_quads = false;
        self.last_dst_id = 0;
        self.last_dst_surface_handle = 0;
        return self.isDeviceLost();
    }

    fn markDeviceLost(self: *Backend) void {
        self.device_lost.store(true, .release);
    }

    pub fn isDeviceLost(self: *const Backend) bool {
        return self.device_lost.load(.acquire);
    }

    pub fn hasImage(self: *const Backend, id: u32) bool {
        return self.images.contains(id);
    }

    pub fn hasShader(self: *const Backend, id: u32) bool {
        return self.shaders.contains(id);
    }

    pub fn hasSurface(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        return self.surfaces.contains(handle);
    }

    pub fn imageMeta(self: *const Backend, id: u32) ?replayer.ImageMeta {
        if (id == 0 or id >= self.images.items.items.len) return null;
        const img = self.images.items.items[id] orelse return null;
        return .{
            .internal_width = img.internal_width,
            .internal_height = img.internal_height,
            .format = img.format,
            .is_screen = img.is_screen,
            .surface_handle = img.surface_handle,
            .is_external = img.is_external,
        };
    }

    pub fn activeSharedArenaInfo(self: *const Backend) upload_arena.SharedArenaInfo {
        if (self.shared_upload_buf.isNull() or self.shared_arena_id == 0) return .{};
        return .{
            .arena_id = self.shared_arena_id,
            .capacity = self.shared_upload_buf.length,
            .vertex_alignment = upload_arena.default_vertex_alignment,
            // Shared storage with the default CPU cache mode: Pass 1 can read the indices.
            .cpu_base = self.shared_upload_ptr,
        };
    }

    pub fn maxImageSize(self: *const Backend) u32 {
        return self.max_image_size;
    }

    pub fn surfaceScreenImageId(self: *Backend, handle: u64) u32 {
        return if (self.getSurfacePtr(handle)) |surf| surf.screen_image_id else 0;
    }

    pub fn rollbackNewImage(self: *Backend, id: u32, surface_handle: u64, prev_screen_image_id: u32) Error!void {
        const img = try self.images.remove(id);
        if (self.last_dst_id == id) {
            self.flushRenderCommandEncoderIfNeeded();
        }
        if (img.is_screen) {
            const target_handle = if (surface_handle != 0) surface_handle else img.surface_handle;
            if (self.getSurfacePtr(target_handle)) |surf| {
                if (surf.screen_image_id == id) {
                    const prev: ?*const Image = if (prev_screen_image_id != 0)
                        self.images.get(prev_screen_image_id) catch null
                    else
                        null;
                    if (prev) |p| {
                        surf.rollbackScreenImage(prev_screen_image_id, p.width, p.height, self);
                    } else {
                        surf.rollbackScreenImage(0, 0, 0, self);
                    }
                }
            }
            return;
        }
        if (!img.depth_texture.isNull()) {
            self.reusable_rpd.clearTextureIfMatches(img.depth_texture);
        }
        if (!img.texture.isNull()) {
            self.reusable_rpd.clearTextureIfMatches(img.texture);
            self.cache.invalidateTexture(@intFromPtr(img.texture.id));
        }
        if (!img.sampled.isNull()) {
            self.cache.invalidateTexture(@intFromPtr(img.sampled.id));
        }
        self.noteImageReleased(&img);
        if (!img.depth_texture.isNull()) img.depth_texture.release();
        if (!img.sampled.isNull()) img.sampled.release();
        if (!img.texture.isNull()) img.texture.release();
    }

    pub fn endBatch(self: *Backend, mode: abi.FlushMode, res: *abi.SubmitResult, diag: *Diag) Error!void {
        self.submits += 1;
        res.* = std.mem.zeroes(abi.SubmitResult);
        const end_of_frame = mode != .intermediate;

        try self.flushCommandBufferIfNeeded(mode == .present, end_of_frame, res, diag);

        // Everything this batch encoded is committed now, so no surface state it touched can
        // be rolled back by a later batch's abort. Also run any deferred hidden-window drops.
        {
            var snapshot: SurfaceSnapshot = .{};
            defer snapshot.deinit(self.gpa);
            var no_diag = Diag.none();
            var need_flush = false;
            if (snapshot.take(self, &no_diag)) |_| {
                for (snapshot.items()) |s| {
                    s.onBatchEnded();
                    if (end_of_frame) {
                        if (s.window_hidden.load(.acquire) and (s.chained or !s.drawable.isNull())) {
                            self.onDiscardSurfaceTexture(s.handle, s.drawable_tex);
                            s.discardPendingResources();
                            s.clearPendingDrawable();
                        }
                        s.endFrameWithoutPresent();
                    }
                    if (s.endFrameAndDropIfHiddenNoFlush(end_of_frame)) need_flush = true;
                }
            } else |_| {
                self.surfaces_lock.lock();
                var it = self.surfaces.iterator();
                while (it.next()) |entry| {
                    const s = entry.value.*;
                    s.onBatchEnded();
                    if (end_of_frame) {
                        if (s.window_hidden.load(.acquire) and (s.chained or !s.drawable.isNull())) {
                            self.onDiscardSurfaceTexture(s.handle, s.drawable_tex);
                            s.discardPendingResources();
                            s.clearPendingDrawable();
                        }
                        s.endFrameWithoutPresent();
                    }
                    if (s.endFrameAndDropIfHiddenNoFlush(end_of_frame)) need_flush = true;
                }
                self.surfaces_lock.unlock();
            }
            if (need_flush) ca.Transaction.flush();
        }

        if (end_of_frame) {
            self.vb = .{};
            self.vb_offset = 0;
            self.ib = .{};
            self.ib_offset = 0;
            self.qb = .{};
            self.qb_offset = 0;
            self.inline_quad_count = 0;
            self.using_inline_quads = false;
            self.bound_vb_offset = 0;
            // If an earlier intermediate flush carried buffers into an open record and this
            // final batch had no new CB to commit, seal that record now so gc/housekeeping can
            // reclaim it once the earlier CBs complete.
            self.ring.resetUploadBuffer();
            self.ring.sealSubmission(self.gpa, &.{});
            self.ring.frame += 1;
            self.completed_frames += 1;
        }
        self.gcBuffers();
        if (self.isDeviceLost()) {
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }

        res.completed_frames = self.completed_frames;
        // `result_occluded` is never set: see `isOccluded`.
    }

    pub fn setVertices(self: *Backend, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        if (vertices.len == 0 or indices.len == 0) return;

        try self.ensureCommandBuffer(diag);

        const v_bytes = std.mem.sliceAsBytes(vertices);
        const i_bytes = std.mem.sliceAsBytes(indices);
        const v_aligned = buffers.alignUploadOffset(v_bytes.len);
        const total_bytes = std.math.add(usize, v_aligned, i_bytes.len) catch {
            diag.set("metal: vertex + index buffer size overflow");
            return error.OutOfMemory;
        };

        const alloc = self.ring.uploadSpace(self.gpa, total_bytes) catch {
            diag.print("metal: allocating vertex/index upload space ({d} bytes) failed", .{total_bytes});
            return error.OutOfMemory;
        };
        const base = alloc.buf.contents() orelse {
            diag.set("metal: upload buffer contents() returned null");
            return error.Internal;
        };
        @memcpy(base[alloc.offset .. alloc.offset + v_bytes.len], v_bytes);
        @memcpy(base[alloc.offset + v_aligned .. alloc.offset + v_aligned + i_bytes.len], i_bytes);
        alloc.buf.didModifyRange(alloc.offset, total_bytes);

        self.vb = alloc.buf;
        self.vb_offset = alloc.offset;
        self.ib = alloc.buf;
        self.ib_offset = alloc.offset + v_aligned;

        self.uploaded_bytes += v_bytes.len + i_bytes.len;
    }

    pub fn setVerticesShared(
        self: *Backend,
        arena_id: u32,
        v_offset: u32,
        v_bytes: u32,
        i_offset: u32,
        i_bytes: u32,
        diag: *Diag,
    ) Error!void {
        if (v_bytes == 0 or i_bytes == 0) return;
        if (self.shared_upload_buf.isNull() or arena_id == 0 or arena_id != self.shared_arena_id) {
            diag.print("metal: invalid or stale shared upload arena_id {d}", .{arena_id});
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(v_offset, v_bytes, upload_arena.default_vertex_alignment, self.shared_upload_buf.length)) {
            diag.set("metal: shared vertex slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(i_offset, i_bytes, @alignOf(u32), self.shared_upload_buf.length)) {
            diag.set("metal: shared index slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        try self.ensureCommandBuffer(diag);
        self.shared_upload_buf.didModifyRange(v_offset, v_bytes);
        self.shared_upload_buf.didModifyRange(i_offset, i_bytes);
        self.vb = self.shared_upload_buf;
        self.vb_offset = v_offset;
        self.ib = self.shared_upload_buf;
        self.ib_offset = i_offset;
        self.uploaded_bytes += @as(u64, v_bytes) + @as(u64, i_bytes);
    }

    pub fn setQuads(self: *Backend, quads: []const abi.QuadInstance, diag: *Diag) Error!void {
        if (quads.len == 0) return;

        try self.ensureCommandBuffer(diag);

        const q_bytes = std.mem.sliceAsBytes(quads);
        if (quads.len <= metal_max_inline_quads) {
            // Bufferless fast path: stage inline and bind via setVertexBytes (<= 4096 B).
            @memcpy(self.inline_quads[0..quads.len], quads);
            self.inline_quad_count = @intCast(quads.len);
            self.using_inline_quads = true;
            self.inline_quads_gen +%= 1;
            self.qb = .{};
            self.qb_offset = 0;
            self.uploaded_bytes += q_bytes.len;
            return;
        }

        const alloc = self.ring.uploadSpace(self.gpa, q_bytes.len) catch {
            diag.print("metal: allocating quad instance upload space ({d} bytes) failed", .{q_bytes.len});
            return error.OutOfMemory;
        };
        const base = alloc.buf.contents() orelse {
            diag.set("metal: upload buffer contents() returned null");
            return error.Internal;
        };
        @memcpy(base[alloc.offset .. alloc.offset + q_bytes.len], q_bytes);
        alloc.buf.didModifyRange(alloc.offset, q_bytes.len);

        self.qb = alloc.buf;
        self.qb_offset = alloc.offset;
        self.inline_quad_count = 0;
        self.using_inline_quads = false;
        self.uploaded_bytes += q_bytes.len;
    }

    pub fn setQuadsShared(
        self: *Backend,
        arena_id: u32,
        offset: u32,
        bytes: u32,
        diag: *Diag,
    ) Error!void {
        if (bytes == 0) return;
        if (self.shared_upload_buf.isNull() or arena_id == 0 or arena_id != self.shared_arena_id) {
            diag.print("metal: invalid or stale shared upload arena_id {d}", .{arena_id});
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(offset, bytes, upload_arena.default_vertex_alignment, self.shared_upload_buf.length)) {
            diag.set("metal: shared quad slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        try self.ensureCommandBuffer(diag);
        self.shared_upload_buf.didModifyRange(offset, bytes);
        self.qb = self.shared_upload_buf;
        self.qb_offset = offset;
        self.inline_quad_count = 0;
        self.using_inline_quads = false;
        self.uploaded_bytes += @as(u64, bytes);
    }

    pub fn newImage(
        self: *Backend,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        with_depth: bool,
        diag: *Diag,
    ) Error!void {
        if (w == 0 or h == 0 or w > self.max_image_size or h > self.max_image_size) {
            diag.print("metal: invalid image size {d}x{d} (max {d})", .{ w, h, self.max_image_size });
            return error.InvalidArgument;
        }
        const tex_w = if (iw > 0) iw else w;
        const tex_h = if (ih > 0) ih else h;
        if (tex_w > self.max_image_size or tex_h > self.max_image_size) {
            diag.print("metal: invalid internal image size {d}x{d} (max {d})", .{ tex_w, tex_h, self.max_image_size });
            return error.InvalidArgument;
        }
        if (fmt == .a8 and !self.supports_a8) {
            diag.set("metal: A8 pixel format requires texture swizzle support");
            return error.Unsupported;
        }

        const pix_fmt: mtl.PixelFormat = switch (fmt) {
            .rgba8 => .rgba8_unorm,
            .a8 => .r8_unorm,
        };
        var usage: usize = mtl.texture_usage_shader_read | mtl.texture_usage_render_target;
        if (fmt == .a8) usage |= mtl.texture_usage_pixel_format_view;

        // Offscreen textures are only touched by the GPU: uploaded through a render pass
        // (`uploadRegionsViaRenderPass`) and read back with a blit `copyFromTexture:toBuffer:`
        // (`readPixels`), so Private storage lets Apple Silicon use lossless framebuffer
        // compression and avoids Managed shadow copies on discrete GPUs.
        const tex = self.device.newTextureWithDescriptor(.{
            .texture_type = .type_2d,
            .pixel_format = pix_fmt,
            .width = tex_w,
            .height = tex_h,
            .storage_mode = .private,
            .usage = usage,
        });
        if (tex.isNull()) {
            diag.print("metal: newTextureWithDescriptor({d}x{d}) failed", .{ tex_w, tex_h });
            return error.OutOfMemory;
        }
        errdefer tex.release();

        var sampled: mtl.Texture = .{};
        if (fmt == .a8) {
            sampled = tex.newTextureViewWithSwizzle(.r8_unorm, .type_2d, mtl.TextureSwizzleChannels.rrrr);
            if (sampled.isNull()) {
                diag.print("metal: newTextureViewWithSwizzle({d}x{d}) failed", .{ tex_w, tex_h });
                return error.Internal;
            }
        }
        errdefer if (!sampled.isNull()) sampled.release();

        var depth_tex: mtl.Texture = .{};
        if (with_depth) {
            depth_tex = self.device.newTextureWithDescriptor(.{
                .texture_type = .type_2d,
                .pixel_format = .depth32_float,
                .width = tex_w,
                .height = tex_h,
                .storage_mode = .private,
                .usage = mtl.texture_usage_render_target,
            });
            if (depth_tex.isNull()) {
                diag.print("metal: newTextureWithDescriptor({d}x{d}, Depth32Float) failed", .{ tex_w, tex_h });
                return error.OutOfMemory;
            }
        }
        errdefer if (!depth_tex.isNull()) depth_tex.release();

        if (with_depth) {
            self.flushBlitCommandEncoderIfNeeded();
            self.flushRenderCommandEncoderIfNeeded();
            const cb = try self.encoderCommandBuffer(diag);
            const clear_rce = self.reusable_rpd.beginEncoder(cb, tex, .clear, .{
                .texture = depth_tex,
                .load_action = .clear,
                .store_action = .store,
                .clear_depth = 1.0,
            });
            if (clear_rce.isNull()) {
                diag.set("metal: renderCommandEncoderWithDescriptor(initial depth clear) returned nil");
                return error.Internal;
            }
            clear_rce.endEncoding();
        }

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = tex_w,
            .internal_height = tex_h,
            .format = fmt,
            .is_screen = false,
            .surface_handle = 0,
            .texture = tex,
            .sampled = sampled,
            .depth_texture = depth_tex,
            .has_depth = with_depth,
        });
        const created = self.images.get(id) catch return;
        _ = self.mem.image_bytes.fetchAdd(created.textureBytes(), .monotonic);
        _ = self.mem.image_count.fetchAdd(1, .monotonic);
    }

    pub fn newScreenImage(
        self: *Backend,
        id: u32,
        surface_handle: u64,
        w: u32,
        h: u32,
        diag: *Diag,
    ) Error!void {
        if (w == 0 or h == 0 or w > self.max_image_size or h > self.max_image_size) {
            diag.print("metal: invalid screen image size {d}x{d}", .{ w, h });
            return error.InvalidArgument;
        }

        const surf = self.getSurfacePtr(surface_handle) orelse {
            diag.print("metal: unknown surface_handle 0x{x}", .{surface_handle});
            return error.UnknownHandle;
        };

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = w,
            .internal_height = h,
            .format = .rgba8,
            .is_screen = true,
            .surface_handle = surface_handle,
        });
        surf.prepareScreenImage(w, h, self);
        surf.screen_image_id = id;
    }

    pub fn disposeImage(self: *Backend, id: u32) Error!void {
        const img = try self.images.remove(id);
        if (self.last_dst_id == id) {
            self.flushRenderCommandEncoderIfNeeded();
        }
        if (img.is_screen) {
            if (self.getSurfacePtr(img.surface_handle)) |surf| {
                if (surf.screen_image_id == id) {
                    surf.onScreenImageDisposed(self);
                }
            }
            return;
        }
        if (!img.depth_texture.isNull()) {
            self.reusable_rpd.clearTextureIfMatches(img.depth_texture);
        }
        if (!img.texture.isNull()) {
            self.reusable_rpd.clearTextureIfMatches(img.texture);
            self.cache.invalidateTexture(@intFromPtr(img.texture.id));
        }
        if (!img.sampled.isNull()) {
            self.cache.invalidateTexture(@intFromPtr(img.sampled.id));
        }
        if (img.is_external) {
            const backing = img.ext_backing orelse return;
            backing.plane_refs -= 1;
            // The other plane of an NV12 surface is not disposed yet: the textures of both stay.
            if (backing.plane_refs > 0) return;
            self.live_external_backings -= 1;
            if (backing.max_used_epoch == null) {
                // No command buffer ever read it.
                self.destroyExternalBacking(backing);
            } else {
                backing.retired = true;
                self.deferred_external_backings.appendAssumeCapacity(backing);
                self.reclaimDeferredExternalImages();
            }
            return;
        }
        self.noteImageReleased(&img);
        if (!img.depth_texture.isNull()) img.depth_texture.release();
        if (!img.sampled.isNull()) img.sampled.release();
        if (!img.texture.isNull()) img.texture.release();
    }

    fn reclaimReleasedImages(self: *Backend, oldest: ?u64) void {
        self.released_images_mu.lock();
        self.released_images.reclaim(oldest);
        self.mem.released_image_bytes.store(self.released_images.total, .monotonic);
        self.released_images_mu.unlock();
    }

    /// Takes an offscreen image the driver is letting go of out of the live count. A submission
    /// in flight may have drawn with its textures, which the GPU then keeps until it is done.
    fn noteImageReleased(self: *Backend, img: *const Image) void {
        const bytes = img.textureBytes();
        _ = self.mem.image_bytes.fetchSub(bytes, .monotonic);
        _ = self.mem.image_count.fetchSub(1, .monotonic);
        const active_epoch = self.ring.newestEpoch() orelse return;
        self.released_images_mu.lock();
        self.released_images.add(self.gpa, active_epoch, bytes);
        self.mem.released_image_bytes.store(self.released_images.total, .monotonic);
        self.released_images_mu.unlock();
        // Re-check in case housekeeping reclaimed `active_epoch` concurrently before `add`.
        if (self.ring.oldestEpoch()) |oldest| {
            if (active_epoch < oldest) self.reclaimReleasedImages(oldest);
        } else {
            self.reclaimReleasedImages(null);
        }
    }

    /// Stores what the ring and the standalone buffers hold, for `memoryStats`.
    /// Returns whether housekeeping should be armed for pooled or sealed in-flight resources.
    fn publishMemory(self: *Backend) bool {
        const snap = self.ring.snapshot();
        self.reclaimReleasedImages(snap.oldest_epoch);
        self.mem.in_flight_buffer_bytes.store(snap.in_flight.bytes, .monotonic);
        self.mem.in_flight_buffer_count.store(snap.in_flight.count, .monotonic);
        self.mem.in_flight_submissions.store(snap.in_flight_submissions, .monotonic);
        self.mem.upload_arena_bytes.store(self.shared_upload_buf.length, .monotonic);
        self.mem.readback_buffer_bytes.store(self.readback_buf.length, .monotonic);
        return snap.needs_housekeeping;
    }

    /// Reports what the device holds on the GPU. Safe to call from any thread.
    pub fn memoryStats(self: *Backend, out: *abi.MemoryStats) void {
        const pooled = self.ring.inPool();
        const allocated = self.device.currentAllocatedSize();
        out.* = .{
            .struct_size = @sizeOf(abi.MemoryStats),
            .flags = if (allocated != null) abi.memory_stats_device_allocated else 0,
            .device_allocated_bytes = allocated orelse 0,
            .image_bytes = self.mem.image_bytes.load(.monotonic),
            .image_count = self.mem.image_count.load(.monotonic),
            .released_image_bytes = self.mem.released_image_bytes.load(.monotonic),
            .pooled_buffer_bytes = pooled.bytes,
            .pooled_buffer_count = pooled.count,
            .in_flight_buffer_bytes = self.mem.in_flight_buffer_bytes.load(.monotonic),
            .in_flight_buffer_count = self.mem.in_flight_buffer_count.load(.monotonic),
            .in_flight_submissions = self.mem.in_flight_submissions.load(.monotonic),
            .upload_arena_bytes = self.mem.upload_arena_bytes.load(.monotonic),
            .readback_buffer_bytes = self.mem.readback_buffer_bytes.load(.monotonic),
            .committed_command_buffers = self.mem.committed_command_buffers.load(.monotonic),
        };
    }

    pub fn disposeShader(self: *Backend, id: u32) Error!void {
        var sh = try self.shaders.remove(id);
        const released = sh.deinit(self.gpa);
        if (self.live_pipelines >= released) {
            self.live_pipelines -= released;
        } else {
            self.live_pipelines = 0;
        }
        self.cache.pipeline = 0;
        if (self.enc_state.fragment_internal_shader == id) {
            self.cache.fragment_internal_version = 0;
            self.enc_state.fragment_internal_shader = 0;
        }
        if (self.enc_state.user_shader == id) {
            self.cache.user_version = 0;
            self.enc_state.user_shader = 0;
            self.enc_state.user_bytes = 0;
            self.enc_state.user_vertex_bound = false;
        }
    }

    pub fn disposeSurface(self: *Backend, handle: u64) Error!void {
        const surf_pre = self.getSurfacePtr(handle) orelse return error.UnknownHandle;
        if (self.last_dst_surface_handle == handle) {
            // A non-present flush only commits; it cannot fail.
            var no_diag = Diag.none();
            self.flushCommandBufferIfNeeded(false, false, null, &no_diag) catch {};
            self.last_dst_surface_handle = 0;
            self.last_dst_id = 0;
        }
        self.onDiscardSurfaceTexture(handle, surf_pre.drawable_tex);

        // Serialize with any in-flight drainMainPresents item.execute() so `surf` cannot be freed
        // while a popped MainPresentItem is still accessing its swapchain.
        self.present_exec_lock.lock();
        defer self.present_exec_lock.unlock();

        // Cancel any deferred present items targeting this surface before destroying it.
        self.main_present_lock.lock();
        var i: usize = 0;
        while (i < self.main_presents.items.len) {
            if (self.main_presents.items[i].surface_handle == handle) {
                var item = self.main_presents.orderedRemove(i);
                item.cancel();
            } else {
                i += 1;
            }
        }
        self.main_present_lock.unlock();

        self.surfaces_lock.lock();
        const surf = self.surfaces.remove(handle) catch |err| {
            self.surfaces_lock.unlock();
            return err;
        };
        self.surfaces_lock.unlock();

        self.onDiscardSurfaceTexture(handle, surf.drawable_tex);
        surf.mu.lock();
        const last_tex = surf.last;
        surf.mu.unlock();
        if (!last_tex.isNull()) {
            self.reusable_rpd.clearTextureIfMatches(last_tex);
            self.cache.invalidateTexture(@intFromPtr(last_tex.id));
        }

        surf.deinit(self.gpa);
        self.gpa.destroy(surf);
    }

    pub fn writePixels(
        self: *Backend,
        id: u32,
        regions: []align(4) const abi.PixelsRegion,
        payload: []const u8,
        row_pitch_align: u32,
        diag: *Diag,
    ) Error!void {
        const img = self.images.get(id) catch {
            diag.print("metal: writePixels unknown image {d}", .{id});
            return error.UnknownHandle;
        };
        if (img.is_screen) {
            diag.set("metal: writePixels cannot be called on a screen image");
            return error.InvalidArgument;
        }
        if (img.is_external) {
            diag.set("metal: writePixels cannot be called on an external image");
            return error.InvalidArgument;
        }
        if (img.texture.isNull()) {
            diag.set("metal: writePixels on disposed texture");
            return error.UnknownHandle;
        }

        const bpp = img.format.bytesPerPixel();
        const summary = try pixel_regions.validateWriteRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            row_pitch_align,
            "metal",
            diag,
        );
        if (!summary.has_non_empty) return;

        var total_aligned: usize = 0;
        for (regions) |r| {
            if (r.payload_len > 0) {
                total_aligned += buffers.alignUploadOffset(r.payload_len);
            }
        }
        const total_raw = summary.total_raw_bytes;

        // Zero-copy fast path: payload already resides in the GPU-mapped shared upload arena.
        if (self.sharedPayloadOffset(payload)) |base_off| {
            if (!self.device.has_unified_memory) {
                var min_off: usize = std.math.maxInt(usize);
                var max_end: usize = 0;
                for (regions) |r| {
                    if (r.payload_len == 0) continue;
                    const r_off: usize = base_off + r.payload_offset;
                    const r_end: usize = r_off + r.payload_len;
                    if (r_off < min_off) min_off = r_off;
                    if (r_end > max_end) max_end = r_end;
                }
                if (max_end > min_off) {
                    self.shared_upload_buf.didModifyRange(min_off, max_end - min_off);
                }
            }
            try self.uploadRegionsViaRenderPass(img, self.shared_upload_buf, base_off, true, regions, bpp, row_pitch_align, diag);
            self.uploaded_bytes += total_raw;
            return;
        }

        // Fallback staging path: copy into per-frame upload ring buffer, then unpack via render pass.
        // Roll a full command buffer over before staging, not in `uploadRegionsViaRenderPass`:
        // a large staging buffer belongs to the open submission alone (it is not carried into the
        // next one like the frame's upload buffer), so the encoder that reads it must be in the
        // same command buffer.
        if (!self.cb.isNull() and self.encoders >= max_encoders_per_command_buffer) {
            try self.flushCommandBufferIfNeeded(false, false, null, diag);
        }
        try self.ensureCommandBuffer(diag);
        const alloc = self.ring.uploadSpace(self.gpa, total_aligned) catch {
            diag.print("metal: writePixels uploadSpace({d}) failed", .{total_aligned});
            return error.OutOfMemory;
        };

        const dst_base = alloc.buf.contents() orelse {
            diag.set("metal: upload buffer contents() returned null");
            return error.Internal;
        };

        var o: usize = alloc.offset;
        for (regions) |r| {
            if (r.payload_len == 0) continue;
            const src = payload[r.payload_offset .. r.payload_offset + r.payload_len];
            @memcpy(dst_base[o .. o + r.payload_len], src);
            o += buffers.alignUploadOffset(r.payload_len);
        }
        alloc.buf.didModifyRange(alloc.offset, total_aligned);

        try self.uploadRegionsViaRenderPass(img, alloc.buf, alloc.offset, false, regions, bpp, row_pitch_align, diag);
        self.uploaded_bytes += total_raw;
    }

    fn uploadRegionsViaRenderPass(
        self: *Backend,
        img: *const Image,
        buf: mtl.Buffer,
        base_off: usize,
        use_region_payload_offset: bool,
        regions: []align(4) const abi.PixelsRegion,
        bpp: u32,
        row_pitch_align: u32,
        diag: *Diag,
    ) Error!void {
        const rps = try self.getOrCreateUploadPipeline(img.format, diag);

        self.flushBlitCommandEncoderIfNeeded();
        self.flushRenderCommandEncoderIfNeeded();
        const cb = try self.encoderCommandBuffer(diag);

        var load_action: mtl.LoadAction = .load;
        if (regions.len == 1) {
            const r = regions[0].rect;
            if (r.x0 == 0 and r.y0 == 0 and
                r.x1 == @as(i32, @intCast(img.internal_width)) and
                r.y1 == @as(i32, @intCast(img.internal_height)))
            {
                load_action = .dont_care;
            }
        }

        const rce = self.reusable_rpd.beginEncoder(cb, img.texture, load_action, .{});
        if (rce.isNull()) {
            diag.set("metal: renderCommandEncoderWithDescriptor(writePixels) returned nil");
            return error.Internal;
        }
        defer rce.endEncoding();

        const iw: f32 = @floatFromInt(img.internal_width);
        const ih: f32 = @floatFromInt(img.internal_height);
        rce.setViewport(.{
            .origin_x = 0,
            .origin_y = 0,
            .width = @floatFromInt(img.internal_width),
            .height = @floatFromInt(img.internal_height),
            .znear = 0.0,
            .zfar = 1.0,
        });
        rce.setScissorRect(.{
            .x = 0,
            .y = 0,
            .width = img.internal_width,
            .height = img.internal_height,
        });
        rce.setRenderPipelineState(rps);
        rce.setCullMode(.none);

        const FlushChunk = struct {
            fn flush(
                enc: mtl.RenderCommandEncoder,
                src_buf: mtl.Buffer,
                bound_off: *usize,
                chunk_base: usize,
                params: []const UploadParams,
            ) void {
                if (params.len == 0) return;
                if (chunk_base != bound_off.*) {
                    enc.setFragmentBuffer(src_buf, chunk_base, 0);
                    bound_off.* = chunk_base;
                }
                const byte_len = params.len * @sizeOf(UploadParams);
                enc.setVertexBytes(params.ptr, byte_len, 1);
                enc.setFragmentBytes(params.ptr, byte_len, 1);
                enc.drawPrimitivesInstanced(.triangle_strip, 0, 4, params.len, 0);
            }
        };

        var chunk_params: [max_inline_upload_regions]UploadParams = undefined;
        var chunk_count: usize = 0;
        var chunk_base_off: usize = 0;
        var bound_buf_off: usize = std.math.maxInt(usize);
        var staging_off: usize = base_off;

        for (regions) |r| {
            if (r.payload_len == 0) continue;
            const raw_off: usize = if (use_region_payload_offset) base_off + r.payload_offset else staging_off;
            if (!use_region_payload_offset) {
                staging_off += buffers.alignUploadOffset(r.payload_len);
            }
            const dx: u32 = @intCast(r.rect.x1 - r.rect.x0);
            const dy: u32 = @intCast(r.rect.y1 - r.rect.y0);
            if (dx == 0 or dy == 0) continue;

            const bpr: u32 = @intCast(pixel_regions.rowPitch(dx, bpp, row_pitch_align));
            if (img.format == .rgba8) {
                std.debug.assert((raw_off & 3) == 0);
                std.debug.assert((bpr & 3) == 0);
            }

            if (chunk_count > 0) {
                const fits_chunk = chunk_count < max_inline_upload_regions and
                    raw_off >= chunk_base_off and
                    (raw_off - chunk_base_off) <= (@as(usize, std.math.maxInt(u32)) - @as(usize, r.payload_len));
                if (!fits_chunk) {
                    FlushChunk.flush(rce, buf, &bound_buf_off, chunk_base_off, chunk_params[0..chunk_count]);
                    chunk_count = 0;
                }
            }
            if (chunk_count == 0) {
                chunk_base_off = raw_off & ~@as(usize, 15);
            }
            const byte_off: u32 = @intCast(raw_off - chunk_base_off);
            const x0f: f32 = @floatFromInt(r.rect.x0);
            const y0f: f32 = @floatFromInt(r.rect.y0);
            const x1f: f32 = @floatFromInt(r.rect.x1);
            const y1f: f32 = @floatFromInt(r.rect.y1);
            chunk_params[chunk_count] = .{
                .ndc_rect = .{
                    (2.0 * x0f) / iw - 1.0,
                    1.0 - (2.0 * y0f) / ih,
                    (2.0 * x1f) / iw - 1.0,
                    1.0 - (2.0 * y1f) / ih,
                },
                .origin_x = @intCast(r.rect.x0),
                .origin_y = @intCast(r.rect.y0),
                .bpr = bpr,
                .byte_off = byte_off,
            };
            chunk_count += 1;
        }
        FlushChunk.flush(rce, buf, &bound_buf_off, chunk_base_off, chunk_params[0..chunk_count]);
    }

    pub fn copyTextureRegions(
        self: *Backend,
        cb: mtl.CommandBuffer,
        src: mtl.Texture,
        dst: mtl.Texture,
        dst_w: u32,
        dst_h: u32,
        copies: []const abi.Rect,
        diag: *Diag,
    ) Error!void {
        const rps = try self.getOrCreateTexCopyPipeline(.bgra8_unorm, diag);

        const wi: i32 = @intCast(dst_w);
        const hi: i32 = @intCast(dst_h);
        var load_action: mtl.LoadAction = .load;
        if (copies.len == 1) {
            const c = copies[0];
            if (c.x0 <= 0 and c.y0 <= 0 and c.x1 >= wi and c.y1 >= hi) {
                load_action = .dont_care;
            }
        }

        const rce = self.reusable_rpd.beginEncoder(cb, dst, load_action, .{});
        if (rce.isNull()) {
            diag.set("metal: renderCommandEncoderWithDescriptor(kept surface copy) returned nil");
            return error.Internal;
        }
        defer rce.endEncoding();

        rce.setViewport(.{
            .origin_x = 0,
            .origin_y = 0,
            .width = @floatFromInt(dst_w),
            .height = @floatFromInt(dst_h),
            .znear = 0.0,
            .zfar = 1.0,
        });
        rce.setRenderPipelineState(rps);
        rce.setCullMode(.none);
        rce.setFragmentTexture(src, 0);
        const zero_off: [2]i32 = .{ 0, 0 };
        rce.setFragmentBytes(&zero_off, @sizeOf([2]i32), 0);

        for (copies) |raw| {
            const x0 = @max(raw.x0, 0);
            const y0 = @max(raw.y0, 0);
            const x1 = @min(raw.x1, wi);
            const y1 = @min(raw.y1, hi);
            if (x1 <= x0 or y1 <= y0) continue;
            rce.setScissorRect(.{
                .x = @intCast(x0),
                .y = @intCast(y0),
                .width = @intCast(x1 - x0),
                .height = @intCast(y1 - y0),
            });
            rce.drawPrimitives(.triangle, 0, 3);
        }
    }

    pub fn drawTriangles(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        return self.drawCommon(dc, false, diag);
    }

    pub fn drawQuads(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        return self.drawCommon(dc, true, diag);
    }

    fn drawCommon(self: *Backend, dc: *const replayer.DrawCall, comptime instanced: bool, diag: *Diag) Error!void {
        self.flushBlitCommandEncoderIfNeeded();

        const dst = self.images.get(dc.dst) catch {
            diag.print("metal: draw unknown dst image {d}", .{dc.dst});
            return error.UnknownHandle;
        };
        if (dst.is_external) {
            diag.set("metal: cannot draw into an external image");
            return error.InvalidArgument;
        }
        const sh = self.shaders.get(dc.shader) catch {
            diag.print("metal: draw unknown shader {d}", .{dc.shader});
            return error.UnknownHandle;
        };
        if (comptime instanced) {
            if (sh.is_3d) {
                diag.set("metal: drawQuads does not support 3D shaders");
                return error.InvalidArgument;
            }
        }

        // Resolve source textures BEFORE opening dst render pass (a screen src may acquire/copy/clear).
        var src_textures: [abi.max_src_images]mtl.Texture = @splat(.{});
        var src_screen_surfs: [abi.max_src_images]?*Surface = @splat(null);
        var has_external_src = false;
        for (dc.srcs, 0..) |src_id, i| {
            if (src_id == 0) continue;
            if (src_id == dc.dst) {
                diag.set("metal: destination and source images must be different");
                return error.InvalidArgument;
            }
            const src_img = self.images.get(src_id) catch {
                diag.print("metal: drawTriangles unknown src image {d}", .{src_id});
                return error.UnknownHandle;
            };
            if (src_img.is_external) has_external_src = true;
            const stex = try self.sampledTexture(src_img, diag);
            src_textures[i] = stex;
            if (src_img.is_screen) {
                if (stex.isNull()) {
                    // No drawable available for this screen source: skip draw (matches Go).
                    return;
                }
                const surf = self.getSurfacePtr(src_img.surface_handle) orelse return;
                src_screen_surfs[i] = surf;
                if (!surf.cleared) {
                    self.flushRenderCommandEncoderIfNeeded();
                    const cb = try self.encoderCommandBuffer(diag);
                    const clear_rce = self.reusable_rpd.beginEncoder(cb, stex, .clear, .{});
                    if (clear_rce.isNull()) {
                        diag.set("metal: renderCommandEncoderWithDescriptor(src clear) returned nil");
                        return error.Internal;
                    }
                    clear_rce.endEncoding();
                    surf.cleared = true;
                    surf.encoded_cb_gen = self.cb_gen;
                    surf.cleared_cb_gen = self.cb_gen;
                }
            }
        }

        var total_indices: u64 = 0;
        for (dc.regions) |r| {
            total_indices += r.index_count;
        }
        if (total_indices == 0) return;

        const dst_surface_handle: u64 = if (dst.is_screen) dst.surface_handle else 0;

        // A render pass has one destination. Passes to other destinations, a screen's or
        // offscreen images', share the command buffer: switching destinations commits nothing.
        // The work encoded before a surface takes its drawable is committed as it takes it
        // (`commitBeforeAcquire`), and the rest when the batch ends.
        if (self.last_dst_id != dc.dst) {
            self.flushRenderCommandEncoderIfNeeded();
        }
        self.last_dst_id = dc.dst;
        self.last_dst_surface_handle = dst_surface_handle;

        if (self.rce.isNull()) {
            const dst_tex = try self.imageTexture(dst, diag);
            if (dst_tex.isNull()) {
                // No drawable available for screen destination: skip draw cleanly.
                self.last_dst_id = 0;
                self.last_dst_surface_handle = 0;
                return;
            }

            var dst_surf: ?*Surface = null;
            var load_action: mtl.LoadAction = .load;
            if (dst.is_screen) {
                if (self.getSurfacePtr(dst.surface_handle)) |surf| {
                    dst_surf = surf;
                    if (!surf.cleared) {
                        load_action = .clear;
                    }
                }
            }

            const depth_cfg: mtl.DepthPassConfig = if (dst.has_depth) .{
                .texture = dst.depth_texture,
                .load_action = .load,
                .store_action = .store,
            } else .{};

            const cb = try self.encoderCommandBuffer(diag);
            const rce = self.reusable_rpd.beginEncoder(cb, dst_tex, load_action, depth_cfg);
            if (rce.isNull()) {
                diag.set("metal: renderCommandEncoderWithDescriptor returned nil");
                return error.Internal;
            }
            if (dst_surf) |surf| {
                surf.encoded_cb_gen = self.cb_gen;
                if (load_action == .clear) {
                    surf.cleared = true;
                    surf.cleared_cb_gen = self.cb_gen;
                } else if (surf.cleared and surf.cleared_cb_gen == 0 and !surf.committed_cleared) {
                    // Surface entered via `startFrom` coversLocked path (no blit encoded):
                    // record `cleared_cb_gen` once the destination RCE is established on `self.cb_gen`.
                    surf.cleared_cb_gen = self.cb_gen;
                }
            }
            // rce is autoreleased in the current ggfx_submit autorelease pool and is
            // always ended before the pool pops (via endBatch or abortBatch).
            self.rce = rce;
            self.encoder_has_drawn = false;
            self.resetEncoderState();
        }
        for (src_screen_surfs) |src_surf_opt| {
            if (src_surf_opt) |surf| {
                if (surf.encoded_cb_gen == 0) {
                    surf.encoded_cb_gen = self.cb_gen;
                }
            }
        }

        // 1. Viewport (internal size for offscreen, actual size for screen).
        const vp = dst.viewportSize();
        if (self.cache.viewport[0] == vp[0] and self.cache.viewport[1] == vp[1]) {
            self.binds_skipped += 1;
        } else {
            self.rce.setViewport(.{
                .origin_x = 0,
                .origin_y = 0,
                .width = @floatFromInt(vp[0]),
                .height = @floatFromInt(vp[1]),
                .znear = 0.0,
                .zfar = 1.0,
            });
            self.cache.viewport = vp;
        }

        // 2. Vertex / Quad instance buffer 0.
        if (comptime instanced) {
            if (self.using_inline_quads) {
                if (self.inline_quad_count == 0) {
                    diag.set("metal: drawQuads called without quads set");
                    return error.InvalidArgument;
                }
                if (self.enc_state.inline_quads_bound and self.enc_state.inline_quads_gen == self.inline_quads_gen) {
                    self.binds_skipped += 1;
                } else {
                    const byte_len: usize = @as(usize, self.inline_quad_count) * @sizeOf(abi.QuadInstance);
                    self.rce.setVertexBytes(&self.inline_quads, byte_len, metal_vertex_buffer_index);
                    self.cache.vertex_buffer = 0;
                    self.bound_vb_offset = 0;
                    self.enc_state.inline_quads_bound = true;
                    self.enc_state.inline_quads_gen = self.inline_quads_gen;
                }
            } else {
                if (self.qb.isNull()) {
                    diag.set("metal: drawQuads called without quads set");
                    return error.InvalidArgument;
                }
                const qb_handle = @intFromPtr(self.qb.id);
                if (!self.enc_state.inline_quads_bound and self.cache.vertex_buffer == qb_handle and self.bound_vb_offset == self.qb_offset) {
                    self.binds_skipped += 1;
                } else {
                    self.rce.setVertexBuffer(self.qb, self.qb_offset, metal_vertex_buffer_index);
                    self.cache.vertex_buffer = qb_handle;
                    self.bound_vb_offset = self.qb_offset;
                    self.enc_state.inline_quads_bound = false;
                }
            }
        } else {
            if (self.vb.isNull() or self.ib.isNull()) {
                diag.set("metal: drawTriangles called without vertices/indices set");
                return error.InvalidArgument;
            }
            const vb_handle = @intFromPtr(self.vb.id);
            if (!self.enc_state.inline_quads_bound and self.cache.vertex_buffer == vb_handle and self.bound_vb_offset == self.vb_offset) {
                self.binds_skipped += 1;
            } else {
                self.rce.setVertexBuffer(self.vb, self.vb_offset, metal_vertex_buffer_index);
                self.cache.vertex_buffer = vb_handle;
                self.bound_vb_offset = self.vb_offset;
                self.enc_state.inline_quads_bound = false;
            }
        }

        // 3. Internal uniform block (288 bytes):
        //    - 2D vertex shaders read only projection [56..72].
        //    - 3D vertex shaders (Prelude3D) may read dst_texture_size/dst_origin/dst_size as well,
        //      so key on the full `dc.internal_version`.
        const proj = dc.internal[56..72];
        const need_vertex_internal = if (sh.is_3d)
            !self.cache.vertex_internal_set or
                dc.internal_version == 0 or
                self.enc_state.vertex_internal_version != dc.internal_version
        else
            !self.cache.vertex_internal_set or !std.mem.eql(u32, &self.cache.projection, proj);
        if (!need_vertex_internal) {
            self.binds_skipped += 1;
        } else {
            self.rce.setVertexBytes(dc.internal, abi.internal_uniform_bytes, metal_internal_uniform_buffer_index);
            @memcpy(&self.cache.projection, proj);
            self.cache.vertex_internal_set = true;
            self.enc_state.vertex_internal_version = dc.internal_version;
        }

        // 4. Internal uniform block for fragment (only when shader reads it).
        if (sh.fragment_reads_internal) {
            if (dc.internal_version != 0 and
                self.cache.fragment_internal_version == dc.internal_version and
                self.enc_state.fragment_internal_shader == dc.shader)
            {
                self.binds_skipped += 1;
            } else {
                self.rce.setFragmentBytes(dc.internal, abi.internal_uniform_bytes, metal_internal_uniform_buffer_index);
                self.cache.fragment_internal_version = dc.internal_version;
                self.enc_state.fragment_internal_shader = dc.shader;
            }
        }

        // 5. User uniform block (<=4096B inline via set*Bytes, >4096B via shared arena or aligned upload buffer).
        if (dc.user.len > 0) {
            const user_bytes = std.mem.sliceAsBytes(dc.user);
            const need_vertex_user = sh.vertex_reads_user;
            if (dc.user_version != 0 and
                self.cache.user_version == dc.user_version and
                self.enc_state.user_bytes == user_bytes.len and
                self.enc_state.user_shader == dc.shader and
                (!need_vertex_user or self.enc_state.user_vertex_bound))
            {
                self.binds_skipped += 1;
            } else {
                try self.bindUserUniforms(user_bytes, need_vertex_user, diag);
                self.cache.user_version = dc.user_version;
                self.enc_state.user_bytes = user_bytes.len;
                self.enc_state.user_shader = dc.shader;
                self.enc_state.user_vertex_bound = need_vertex_user;
            }
        }

        // 6. Fragment textures 0..3.
        for (src_textures, 0..) |tex, i| {
            const h = @intFromPtr(tex.id);
            if (self.cache.textures[i] == h) {
                if (self.encoder_has_drawn) self.binds_skipped += 1;
            } else {
                self.rce.setFragmentTexture(tex, i);
                self.cache.textures[i] = h;
            }
        }
        // Stamp the backings' max_used_epoch AFTER the final CB & RCE are established (handles encoder rollover
        // and epoch 0 without any 0-sentinel ambiguity).
        if (has_external_src) {
            const use_epoch = self.ring.currentEpoch();
            for (dc.srcs) |src_id| {
                if (src_id == 0) continue;
                if (self.images.get(src_id)) |src_img| {
                    if (src_img.ext_backing) |backing| backing.markUsed(use_epoch);
                } else |_| {}
            }
        }

        // 7. RenderPipelineState.
        const rps_lookup = if (comptime instanced) blk: {
            const quad_vs = try self.getOrCreateQuadVertexFunction(diag);
            break :blk try sh.getOrCreateInstancedQuadPipeline(
                self.gpa,
                self.device,
                quad_vs,
                dst.colorPixelFormat(),
                dst.has_depth,
                dc.blend,
                diag,
            );
        } else try sh.getOrCreatePipeline(
            self.gpa,
            self.device,
            dst.colorPixelFormat(),
            dst.has_depth,
            dc.blend,
            diag,
        );
        if (rps_lookup.created_new) {
            self.live_pipelines += 1;
        }
        const rps_h = @intFromPtr(rps_lookup.rps.id);
        if (self.cache.pipeline == rps_h) {
            self.binds_skipped += 1;
        } else {
            self.rce.setRenderPipelineState(rps_lookup.rps);
            self.cache.pipeline = rps_h;
        }

        // 8. DepthStencilState (always + no-write when dst has no depth buffer).
        const dk: DepthStencilKey = if (dst.has_depth) .{
            .compare = pipeline.depthFuncToMetal(dc.render_state.depth_func) catch {
                diag.print("metal: invalid depth_func {d}", .{dc.render_state.depth_func});
                return error.InvalidArgument;
            },
            .write = dc.render_state.depth_write != 0,
        } else .{
            .compare = .always,
            .write = false,
        };
        if (self.enc_state.dss_set and self.enc_state.dss_key.eql(dk)) {
            self.binds_skipped += 1;
        } else {
            const dss = try self.getOrCreateDepthStencilState(dk, diag);
            self.rce.setDepthStencilState(dss);
            self.enc_state.dss_key = dk;
            self.enc_state.dss_set = true;
        }

        // 9. Front-facing winding & face culling (matches Go Metal graphics_darwin.go).
        const winding: mtl.Winding = if (sh.is_3d) .counter_clockwise else .clockwise;
        if (self.enc_state.winding_set and self.enc_state.winding == winding) {
            self.binds_skipped += 1;
        } else {
            self.rce.setFrontFacingWinding(winding);
            self.enc_state.winding = winding;
            self.enc_state.winding_set = true;
        }

        const cull_mode = pipeline.cullModeToMetal(dc.render_state.cull_mode) catch {
            diag.print("metal: invalid cull_mode {d}", .{dc.render_state.cull_mode});
            return error.InvalidArgument;
        };
        if (self.enc_state.cull_set and self.enc_state.cull_mode == cull_mode) {
            self.binds_skipped += 1;
        } else {
            self.rce.setCullMode(cull_mode);
            self.enc_state.cull_mode = cull_mode;
            self.enc_state.cull_set = true;
        }

        // 10. Scissor + DrawIndexedPrimitives per region.
        const vp_w: i32 = @intCast(vp[0]);
        const vp_h: i32 = @intCast(vp[1]);
        var idx_off: usize = dc.index_offset;
        for (dc.regions) |r| {
            const x0 = @max(r.rect.x0, 0);
            const y0 = @max(r.rect.y0, 0);
            const x1 = @min(r.rect.x1, vp_w);
            const y1 = @min(r.rect.y1, vp_h);
            const clamped = abi.Rect{ .x0 = x0, .y0 = y0, .x1 = x1, .y1 = y1 };

            if (x1 > x0 and y1 > y0 and r.index_count > 0) {
                if (self.cache.scissor_valid and self.cache.scissor.eql(clamped)) {
                    self.binds_skipped += 1;
                } else {
                    self.rce.setScissorRect(.{
                        .x = @intCast(x0),
                        .y = @intCast(y0),
                        .width = @intCast(x1 - x0),
                        .height = @intCast(y1 - y0),
                    });
                    self.cache.scissor = clamped;
                    self.cache.scissor_valid = true;
                }
                if (comptime instanced) {
                    self.rce.drawPrimitivesInstanced(
                        .triangle_strip,
                        0,
                        4,
                        r.index_count,
                        idx_off,
                    );
                } else {
                    self.rce.drawIndexedPrimitives(
                        .triangle,
                        r.index_count,
                        .uint32,
                        self.ib,
                        self.ib_offset + idx_off * @sizeOf(u32),
                    );
                }
                self.draws += 1;
                self.encoder_has_drawn = true;
            }
            idx_off += r.index_count;
        }
    }

    pub fn clearDepth(self: *Backend, id: u32, depth: f32, rect: abi.Rect, diag: *Diag) Error!void {
        const img = self.images.get(id) catch {
            diag.print("metal: clearDepth unknown image {d}", .{id});
            return error.UnknownHandle;
        };
        if (!img.has_depth or img.is_screen or img.texture.isNull() or img.depth_texture.isNull()) {
            return;
        }

        const iw: i32 = @intCast(img.internal_width);
        const ih: i32 = @intCast(img.internal_height);
        const x0 = @max(rect.x0, 0);
        const y0 = @max(rect.y0, 0);
        const x1 = @min(rect.x1, iw);
        const y1 = @min(rect.y1, ih);
        if (x1 <= x0 or y1 <= y0) return;

        const is_full_clear = x0 == 0 and y0 == 0 and x1 == iw and y1 == ih;

        self.flushBlitCommandEncoderIfNeeded();

        if (is_full_clear) {
            // Issue a color-load + depth-clear render pass and leave it open so subsequent draws
            // targeting the same image coalesce into the same pass without an extra round-trip.
            self.flushRenderCommandEncoderIfNeeded();
            const cb = try self.encoderCommandBuffer(diag);
            const rce = self.reusable_rpd.beginEncoder(cb, img.texture, .load, .{
                .texture = img.depth_texture,
                .load_action = .clear,
                .store_action = .store,
                .clear_depth = @as(f64, depth),
            });
            if (rce.isNull()) {
                diag.set("metal: renderCommandEncoderWithDescriptor(clearDepth) returned nil");
                return error.Internal;
            }
            self.rce = rce;
            self.last_dst_id = id;
            self.last_dst_surface_handle = 0;
            self.encoder_has_drawn = false;
            self.resetEncoderState();
            return;
        }

        // Sub-rect clear: color write mask NONE + DepthAlways write enabled + scissor-clipped fullscreen triangle.
        const rps = try self.getOrCreateDepthClearPipeline(img.colorPixelFormat(), diag);
        const dk = DepthStencilKey{ .compare = .always, .write = true };
        const dss = try self.getOrCreateDepthStencilState(dk, diag);

        if (self.last_dst_id != id) {
            self.flushRenderCommandEncoderIfNeeded();
        }
        self.last_dst_id = id;
        self.last_dst_surface_handle = 0;

        if (self.rce.isNull()) {
            const cb = try self.encoderCommandBuffer(diag);
            const rce = self.reusable_rpd.beginEncoder(cb, img.texture, .load, .{
                .texture = img.depth_texture,
                .load_action = .load,
                .store_action = .store,
            });
            if (rce.isNull()) {
                diag.set("metal: renderCommandEncoderWithDescriptor(clearDepth sub-rect) returned nil");
                return error.Internal;
            }
            self.rce = rce;
            self.encoder_has_drawn = false;
            self.resetEncoderState();
        }

        const vp = img.viewportSize();
        if (self.cache.viewport[0] != vp[0] or self.cache.viewport[1] != vp[1]) {
            self.rce.setViewport(.{
                .origin_x = 0,
                .origin_y = 0,
                .width = @floatFromInt(vp[0]),
                .height = @floatFromInt(vp[1]),
                .znear = 0.0,
                .zfar = 1.0,
            });
            self.cache.viewport = vp;
        }

        const rps_h = @intFromPtr(rps.id);
        if (self.cache.pipeline != rps_h) {
            self.rce.setRenderPipelineState(rps);
            self.cache.pipeline = rps_h;
        }

        if (!self.enc_state.dss_set or !self.enc_state.dss_key.eql(dk)) {
            self.rce.setDepthStencilState(dss);
            self.enc_state.dss_key = dk;
            self.enc_state.dss_set = true;
        }

        if (!self.enc_state.cull_set or self.enc_state.cull_mode != .none) {
            self.rce.setCullMode(.none);
            self.enc_state.cull_mode = .none;
            self.enc_state.cull_set = true;
        }

        const clamped = abi.Rect{ .x0 = x0, .y0 = y0, .x1 = x1, .y1 = y1 };
        if (!self.cache.scissor_valid or !self.cache.scissor.eql(clamped)) {
            self.rce.setScissorRect(.{
                .x = @intCast(x0),
                .y = @intCast(y0),
                .width = @intCast(x1 - x0),
                .height = @intCast(y1 - y0),
            });
            self.cache.scissor = clamped;
            self.cache.scissor_valid = true;
        }

        var clear_z: f32 = depth;
        self.rce.setVertexBytes(&clear_z, @sizeOf(f32), metal_depth_clear_buffer_index);
        self.rce.drawPrimitives(.triangle, 0, 3);
    }

    pub fn setDamage(self: *Backend, surface_handle: u64, rects: ?[]align(4) const abi.Rect) Error!void {
        const surf = self.getSurfacePtr(surface_handle) orelse return error.UnknownHandle;
        try surf.setDamage(self.gpa, rects);
    }

    pub fn createShader(self: *Backend, id: u32, desc: *const abi.ShaderDesc, diag: *Diag) Error!void {
        if (desc.format != @backingInt(abi.ShaderFormat.msl)) {
            diag.print("metal: unsupported shader format {d} (expected MSL=1)", .{desc.format});
            return error.Unsupported;
        }
        if (desc.texture_count > abi.max_src_images) {
            diag.print("metal: shader texture_count {d} > {d}", .{ desc.texture_count, abi.max_src_images });
            return error.InvalidArgument;
        }
        if (desc.vertex.code == null or desc.vertex.code_len == 0 or desc.vertex.entry == null) {
            diag.set("metal: shader vertex stage code/entry is empty");
            return error.InvalidArgument;
        }
        if (desc.fragment.code == null or desc.fragment.code_len == 0 or desc.fragment.entry == null) {
            diag.set("metal: shader fragment stage code/entry is empty");
            return error.InvalidArgument;
        }

        const vs_code = desc.vertex.code.?[0..@intCast(desc.vertex.code_len)];
        const vs_entry = if (desc.vertex.entry_len > 0)
            desc.vertex.entry.?[0..desc.vertex.entry_len]
        else
            std.mem.span(desc.vertex.entry.?);

        const fs_code = desc.fragment.code.?[0..@intCast(desc.fragment.code_len)];
        const fs_entry = if (desc.fragment.entry_len > 0)
            desc.fragment.entry.?[0..desc.fragment.entry_len]
        else
            std.mem.span(desc.fragment.entry.?);

        const is_3d = (desc.flags & abi.shader_is_3d) != 0;
        const vertex_reads_user = (desc.flags & abi.shader_vertex_reads_user) != 0;
        const fragment_reads_internal = (desc.flags & abi.shader_fragment_reads_internal) != 0;

        var vs_lib: mtl.Library = .{};
        errdefer if (is_3d) vs_lib.release();
        var vs_fn: mtl.Function = .{};
        errdefer if (is_3d) vs_fn.release();

        if (is_3d) {
            vs_lib = try self.device.newLibraryWithSource(vs_code, diag);
            vs_fn = try vs_lib.newFunctionWithName(vs_entry, diag);
        } else {
            vs_fn = try self.vertex_cache.getOrCompile(self.gpa, self.device, vs_code, vs_entry, diag);
        }

        const fs_lib = try self.device.newLibraryWithSource(fs_code, diag);
        errdefer fs_lib.release();

        const fs_fn = try fs_lib.newFunctionWithName(fs_entry, diag);
        errdefer fs_fn.release();

        try self.shaders.put(self.gpa, id, .{
            .lib = fs_lib,
            .fs = fs_fn,
            .vs = vs_fn,
            .vs_lib = vs_lib,
            .owns_vs = is_3d,
            .texture_count = desc.texture_count,
            .user_uniform_dwords = desc.user_uniform_dwords,
            .fragment_reads_internal = fragment_reads_internal,
            .is_3d = is_3d,
            .vertex_reads_user = vertex_reads_user,
        });
    }

    pub fn readPixels(self: *Backend, id: u32, regions: []const abi.ReadRegion, diag: *Diag) Error!void {
        const img = self.images.get(id) catch {
            diag.print("metal: readPixels unknown image {d}", .{id});
            return error.UnknownHandle;
        };
        if (img.is_screen) {
            diag.set("metal: readPixels cannot be called on a screen image");
            return error.InvalidArgument;
        }
        if (img.is_nv12_plane) {
            // A plane holds Y or CbCr samples, not the RGBA8 pixels the image's format tells of.
            diag.set("metal: readPixels cannot be called on a plane of an NV12 external image");
            return error.Unsupported;
        }
        if (img.texture.isNull()) {
            diag.set("metal: readPixels on disposed image");
            return error.UnknownHandle;
        }

        // Validate all regions up front before waiting on GPU.
        const bpp = img.format.bytesPerPixel();
        const summary = try pixel_regions.validateReadRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            "metal",
            diag,
        );
        if (!summary.has_non_empty) return;

        const pix_fmt = img.colorPixelFormat();
        // On unified memory, copy each region via a render pass into a linear MTLTexture view over
        // `read_buf` instead of opening an MTLBlitCommandEncoder, which would permanently trigger
        // Apple Silicon AGX's ~212 MB Blit/Compute kernel shmem pool.
        const min_linear_align: usize = if (self.device.has_unified_memory)
            self.device.minimumLinearTextureAlignmentForPixelFormat(pix_fmt)
        else
            0;
        const by_render_pass = !self.force_blit_readback_for_test and min_linear_align > 0 and std.math.isPowerOfTwo(min_linear_align);
        const align_bytes: usize = if (by_render_pass)
            @max(buffers.upload_alignment, min_linear_align)
        else
            buffers.upload_alignment;

        var total_aligned: usize = 0;
        for (regions) |r| {
            const dx: usize = @intCast(r.rect.x1 - r.rect.x0);
            const dy: usize = @intCast(r.rect.y1 - r.rect.y0);
            if (dx == 0 or dy == 0) continue;
            const row_bytes = bpp * dx;
            const bpr = if (by_render_pass) buffers.alignUp(row_bytes, align_bytes) else row_bytes;
            const region_bytes = std.math.mul(usize, bpr, dy) catch {
                diag.set("metal: readPixels buffer size overflow");
                return error.OutOfMemory;
            };
            const aligned_region = buffers.alignUp(region_bytes, align_bytes);
            total_aligned = std.math.add(usize, total_aligned, aligned_region) catch {
                diag.set("metal: readPixels total buffer size overflow");
                return error.OutOfMemory;
            };
        }

        const copy_rps = if (by_render_pass) try self.getOrCreateTexCopyPipeline(pix_fmt, diag) else mtl.RenderPipelineState{};

        // Flush any open encoder and commit pending CB without presenting.
        self.flushBlitCommandEncoderIfNeeded();
        try self.flushCommandBufferIfNeeded(false, false, null, diag);

        const read_buf = try self.ensureReadbackBuffer(total_aligned, diag);
        // A large readback's buffer is not kept for the next call.
        defer if (read_buf.id != self.readback_buf.id) read_buf.release();

        const cb = self.cq.commandBuffer();
        if (cb.isNull()) {
            diag.set("metal: commandBuffer returned nil in readPixels");
            return error.Internal;
        }

        if (by_render_pass) {
            defer self.reusable_rpd.clearTexture();
            var o: usize = 0;
            for (regions) |r| {
                const dx: usize = @intCast(r.rect.x1 - r.rect.x0);
                const dy: usize = @intCast(r.rect.y1 - r.rect.y0);
                if (dx == 0 or dy == 0) continue;
                const bpr = buffers.alignUp(bpp * dx, align_bytes);
                const dst = read_buf.newTextureWithDescriptor(.{
                    .texture_type = .type_2d,
                    .pixel_format = pix_fmt,
                    .width = dx,
                    .height = dy,
                    .storage_mode = .shared,
                    .usage = mtl.texture_usage_render_target,
                }, o, bpr);
                if (dst.isNull()) {
                    diag.print("metal: newTextureWithDescriptor({d}x{d}) on readback buffer failed", .{ dx, dy });
                    return error.OutOfMemory;
                }
                defer dst.release();

                const rce = self.reusable_rpd.beginEncoder(cb, dst, .dont_care, .{});
                if (rce.isNull()) {
                    diag.set("metal: renderCommandEncoderWithDescriptor(readPixels) returned nil");
                    return error.Internal;
                }
                rce.setViewport(.{
                    .origin_x = 0,
                    .origin_y = 0,
                    .width = @floatFromInt(dx),
                    .height = @floatFromInt(dy),
                    .znear = 0.0,
                    .zfar = 1.0,
                });
                rce.setScissorRect(.{
                    .x = 0,
                    .y = 0,
                    .width = dx,
                    .height = dy,
                });
                rce.setRenderPipelineState(copy_rps);
                rce.setCullMode(.none);
                const read_src = if (img.is_external and !img.sampled.isNull()) img.sampled else img.texture;
                rce.setFragmentTexture(read_src, 0);
                const src_off: [2]i32 = .{ r.rect.x0, r.rect.y0 };
                rce.setFragmentBytes(&src_off, @sizeOf([2]i32), 0);
                rce.drawPrimitives(.triangle, 0, 3);
                rce.endEncoding();

                o += buffers.alignUp(bpr * dy, align_bytes);
            }
            self.reusable_rpd.clearTexture();
        } else {
            const bce = cb.blitCommandEncoder();
            if (bce.isNull()) {
                diag.set("metal: blitCommandEncoder returned nil in readPixels");
                return error.Internal;
            }
            var o: usize = 0;
            for (regions) |r| {
                const dx: usize = @intCast(r.rect.x1 - r.rect.x0);
                const dy: usize = @intCast(r.rect.y1 - r.rect.y0);
                if (dx == 0 or dy == 0) continue;
                const bpr = bpp * dx;
                bce.copyFromTextureToBuffer(
                    img.texture,
                    0,
                    0,
                    .{ .x = @intCast(r.rect.x0), .y = @intCast(r.rect.y0), .z = 0 },
                    .{ .width = dx, .height = dy, .depth = 1 },
                    read_buf,
                    o,
                    bpr,
                    0, // Apple Metal 2D texture spec: destinationBytesPerImage must be 0.
                );
                o += buffers.alignUploadOffset(bpr * dy);
            }
            bce.endEncoding();
        }

        cb.commit();
        _ = self.mem.committed_command_buffers.fetchAdd(1, .monotonic);
        cb.waitUntilCompleted();
        const had_err = cb.hasError() or self.ring.waitAllInFlightChecked();
        self.gcBuffers();
        if (had_err or self.isDeviceLost()) {
            self.markDeviceLost();
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }

        const src_base = read_buf.contents() orelse {
            diag.set("metal: readPixels buffer contents() returned null");
            return error.Internal;
        };
        var o: usize = 0;
        for (regions) |r| {
            const dx: usize = @intCast(r.rect.x1 - r.rect.x0);
            const dy: usize = @intCast(r.rect.y1 - r.rect.y0);
            if (dx == 0 or dy == 0) continue;
            const row_bytes = bpp * dx;
            const bpr = if (by_render_pass) buffers.alignUp(row_bytes, align_bytes) else row_bytes;
            const dst_ptr = r.dst.?;
            const raw_len = row_bytes * dy;
            if (bpr == row_bytes) {
                @memcpy(dst_ptr[0..raw_len], src_base[o .. o + raw_len]);
            } else {
                for (0..dy) |y| {
                    const dst_off = y * row_bytes;
                    const src_off = o + y * bpr;
                    @memcpy(dst_ptr[dst_off .. dst_off + row_bytes], src_base[src_off .. src_off + row_bytes]);
                }
            }
            if (img.is_external and !by_render_pass) {
                fixupExternalReadback(dst_ptr[0..raw_len], img.readback_swap_rb, img.readback_force_opaque);
            }
            o += buffers.alignUp(bpr * dy, align_bytes);
        }
    }

    pub fn finishForcedFrame(self: *Backend, diag: *Diag) Error!void {
        try self.flushCommandBufferIfNeeded(false, false, null, diag);
        const had_err = self.ring.waitAllInFlightChecked();
        self.gcBuffers();
        if (had_err or self.isDeviceLost()) {
            self.markDeviceLost();
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }
    }

    pub fn presentOnMainThread(self: *Backend, diag: *Diag) Error!void {
        return self.presentOnMainThreadEx(true, diag);
    }

    pub fn presentOnMainThreadEx(self: *Backend, flush: bool, diag: *Diag) Error!void {
        if (self.drainMainPresentsEx(flush)) {
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }
    }

    /// Presents at most one queued main-thread item and returns its surface handle (0 when empty).
    pub fn presentNextOnMainThread(self: *Backend, flush: bool, diag: *Diag) Error!u64 {
        self.present_exec_lock.lock();
        defer self.present_exec_lock.unlock();

        self.main_present_lock.lock();
        if (self.main_presents.items.len == 0) {
            self.main_present_lock.unlock();
            return 0;
        }
        var item = self.main_presents.orderedRemove(0);
        const handle = item.surface_handle;
        self.main_present_lock.unlock();

        if (item.executeEx(flush)) {
            self.markDeviceLost();
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }
        return handle;
    }

    pub fn createSurface(
        self: *Backend,
        desc: *const abi.SurfaceDesc,
        caps: *abi.SurfaceCaps,
        diag: *Diag,
    ) Error!u64 {
        if (desc.kind != @backingInt(abi.SurfaceKind.nsview)) {
            diag.print("metal: createSurface requires NSView kind (1), got {d}", .{desc.kind});
            return error.InvalidArgument;
        }
        if (desc.handle1 == 0) {
            diag.set("metal: createSurface handle1 (NSView*) is null");
            return error.InvalidArgument;
        }
        const ns_view: objc.Id = @ptrFromInt(@as(usize, @intCast(desc.handle1)));
        const transparent = (desc.flags & abi.surface_transparent) != 0;

        const surf = self.gpa.create(Surface) catch return error.OutOfMemory;
        errdefer self.gpa.destroy(surf);

        try surf.init(0, self.device, self.color_space, ns_view, transparent, self.no_iosurface, diag);
        errdefer surf.deinit(self.gpa);

        self.surfaces_lock.lock();
        const handle = self.surfaces.insert(self.gpa, surf) catch |err| {
            self.surfaces_lock.unlock();
            return err;
        };
        surf.handle = handle;
        self.surfaces_lock.unlock();

        caps.* = .{
            .struct_size = @sizeOf(abi.SurfaceCaps),
            .flags = abi.surface_cap_flips_y |
                abi.surface_cap_readable |
                abi.surface_cap_kept |
                abi.surface_cap_damage |
                abi.surface_cap_window_state,
            .native_format = @backingInt(abi.NativeFormat.bgra8),
            .reserved = 0,
        };
        return handle;
    }

    pub fn setWindowState(self: *Backend, handle: u64, flags: u32) void {
        const hidden = (flags & abi.window_hidden) != 0;
        const pool = if (hidden) objc.autoreleasePoolPush() else null;
        defer if (pool != null) objc.autoreleasePoolPop(pool);

        var need_flush = false;
        self.surfaces_lock.lock();
        const surf_opt = self.surfaces.getOpt(handle);
        const surf: ?*Surface = if (surf_opt) |p| p.* else null;
        // Note: setWindowStateNoFlush only touches atomic fields and per-surface/swapchain
        // mutexes; CATransaction.flush() runs after unlocking surfaces_lock (O6).
        if (surf) |s| {
            need_flush = s.setWindowStateNoFlush(flags);
        }
        self.surfaces_lock.unlock();
        if (need_flush) ca.Transaction.flush();
    }

    pub fn surfaceKept(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |p| {
            return p.*.kept();
        }
        return false;
    }

    /// Whether the surface shows compositor-driven loops: one on the IOSurface swap chain does.
    /// Safe to call from any thread.
    pub fn surfaceSupportsLoops(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const p = self.surfaces.getOpt(handle) orelse return false;
        if (p.*.swap_chain) |*sc| return sc.supportsLoops();
        return false;
    }

    /// Sets the loops the surface shows from its next present on. Safe to call from any thread.
    pub fn surfaceSetLoops(self: *Backend, handle: u64, loops: []const abi.NativeLoop) Error!void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const p = self.surfaces.getOpt(handle) orelse return error.Unsupported;
        if (p.*.swap_chain) |*sc| return sc.setLoops(self.gpa, loops);
        return error.Unsupported;
    }

    /// What of motion layers the surface shows, `abi.motion_caps_*`: one on the IOSurface swap
    /// chain shows them. Safe to call from any thread.
    pub fn surfaceMotionCaps(self: *Backend, handle: u64) u32 {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const p = self.surfaces.getOpt(handle) orelse return 0;
        if (p.*.swap_chain) |*sc| {
            if (sc.supportsLoops()) return abi.motion_caps_tracks | abi.motion_caps_commit_now | abi.motion_caps_frames | abi.motion_caps_clip_fade | abi.motion_caps_resident_sprites;
        }
        return 0;
    }

    /// Sets the layers the surface shows, from its next present on or, with `now`, at once.
    /// Safe to call from any thread.
    pub fn surfaceSetMotionLayers(self: *Backend, handle: u64, layers: []const abi.MotionLayer, now: bool) Error!void {
        var need_flush = false;
        {
            self.surfaces_lock.lock();
            defer self.surfaces_lock.unlock();
            const p = self.surfaces.getOpt(handle) orelse return error.Unsupported;
            if (p.*.swap_chain) |*sc| {
                need_flush = try sc.setMotionLayersNoFlush(self.gpa, layers, now);
            } else {
                return error.Unsupported;
            }
        }
        // Flush outside surfaces_lock so WindowServer IPC does not block other surface calls (O6).
        if (need_flush) ca.Transaction.flush();
    }

    /// Whether the surface currently holds a GPU-resident sprite or flip book for
    /// `(sprite_id, sprite_version)`. Safe to call from any thread.
    pub fn surfaceHasMotionSprite(self: *Backend, handle: u64, sprite_id: u64, sprite_version: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const p = self.surfaces.getOpt(handle) orelse return false;
        if (p.*.swap_chain) |*sc| return sc.hasMotionSprite(sprite_id, sprite_version);
        return false;
    }

    /// Frame count (> 0) of a GPU-resident flip book matching `(sprite_id, sprite_version, color)`,
    /// or 0 if none is resident. Safe to call from any thread.
    pub fn surfaceMotionFramesCount(self: *Backend, handle: u64, sprite_id: u64, sprite_version: u64, color: [4]u8) u32 {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const p = self.surfaces.getOpt(handle) orelse return 0;
        if (p.*.swap_chain) |*sc| return sc.motionFramesCount(sprite_id, sprite_version, color);
        return 0;
    }

    /// Whether the surface supports dynamic opacity and synchronized main-thread present for underlays.
    pub fn surfaceSupportsUnderlay(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const p = self.surfaces.getOpt(handle) orelse return false;
        return p.*.supportsUnderlay();
    }

    /// Updates the surface's target layer opacity, applied atomically on the next present.
    pub fn surfaceSetOpaque(self: *Backend, handle: u64, opaque_flag: bool) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |p| {
            p.*.setOpaque(opaque_flag);
        }
    }

    /// Requests that the surface's next presentation run on the main thread (synchronized CATransaction).
    pub fn surfaceRequestMainThreadPresent(self: *Backend, handle: u64) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |p| {
            p.*.requestMainThreadPresent();
        }
    }

    pub fn surfaceResetKept(self: *Backend, handle: u64) void {
        const pool = objc.autoreleasePoolPush();
        defer objc.autoreleasePoolPop(pool);

        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |p| {
            const s = p.*;
            s.mu.lock();
            s.keep = false;
            s.forgetLastLocked();
            s.mu.unlock();
        }
    }

    pub fn trim(self: *Backend, diag: *Diag) Error!void {
        try self.flushCommandBufferIfNeeded(false, false, null, diag);
        const had_err = self.ring.trim(self.gpa);
        if (!self.shared_upload_buf.isNull()) {
            self.shared_upload_buf.release();
            self.shared_upload_buf = .{};
            self.shared_upload_ptr = null;
        }
        self.releaseReadbackBuffer();
        self.shared_arena_id = 0;
        self.vb = .{};
        self.vb_offset = 0;
        self.ib = .{};
        self.ib_offset = 0;
        self.qb = .{};
        self.qb_offset = 0;
        self.inline_quad_count = 0;
        self.using_inline_quads = false;
        self.bound_vb_offset = 0;
        self.reclaimDeferredExternalImages();
        _ = self.publishMemory();
        if (had_err or self.isDeviceLost()) {
            self.markDeviceLost();
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }
    }

    /// Queries macOS Metal IOSurface external image import capabilities into `out_info`.
    /// Safe to call from any thread (reads only immutable capabilities cached at `init`).
    ///
    /// `formats` are the pixel formats of single-plane surfaces alone: a caller that does not know
    /// of `importIOSurfaceNV12` reads them, and must not be told of a format it cannot import.
    /// The NV12 formats ('420v', '420f') are told of by `nv12_flags`.
    pub fn metalExternalInfo(self: *const Backend, out_info: *abi.MetalExternalInfo) void {
        if (!self.iosurface_available) {
            out_info.available = 0;
            return;
        }
        out_info.available = 1;
        out_info.supports_opaque = @intFromBool(self.supports_a8);
        out_info.supports_shared_event = 0;
        out_info.format_count = 2;
        out_info.formats[0] = iosurface.pixel_format_bgra;
        out_info.formats[1] = iosurface.pixel_format_rgba;
        out_info.nv12_flags = abi.external_nv12_flag_supported;
    }

    /// What every IOSurface import checks of its descriptor before it looks at the surface's
    /// layout, and the surface of the descriptor.
    fn checkIOSurfaceDesc(self: *Backend, desc: *const abi.IOSurfaceDesc, diag: *Diag) Error!iosurface.IOSurfaceRef {
        if ((desc.flags & ~abi.external_image_flag_opaque) != 0) {
            diag.print("metal: IOSurfaceDesc contains unknown flags: 0x{x}", .{desc.flags});
            return error.InvalidArgument;
        }
        if (desc.shared_event != 0 or desc.shared_event_value != 0) {
            diag.set("metal: IOSurfaceDesc shared_event is not supported");
            return error.Unsupported;
        }
        if (desc.surface == 0 or desc.surface > std.math.maxInt(usize)) {
            diag.set("metal: IOSurfaceDesc surface handle is invalid");
            return error.InvalidArgument;
        }
        if (!self.iosurface_available or cf.ensureLoaded() == null or iosurface.ensureLoaded() == null) {
            diag.set("metal: IOSurface framework is unavailable");
            return error.Unsupported;
        }

        const surf: iosurface.IOSurfaceRef = @ptrFromInt(@as(usize, @intCast(desc.surface)));

        const cf_type = cf.getTypeID(surf);
        const io_type = iosurface.getTypeID();
        if (cf_type != io_type) {
            diag.print("metal: CFTypeID {d} is not IOSurface ({d})", .{ cf_type, io_type });
            return error.InvalidArgument;
        }
        return surf;
    }

    /// Takes the room a new external backing may need on its way out, before anything of it is
    /// taken: a slot of `deferred_external_backings`, and one of `retired_release_tokens` for a
    /// token that is not 0. A backing that is imported after this is disposed, deferred and
    /// retired without an allocation, and so without a failure that would drop its token.
    fn reserveExternalBacking(self: *Backend, release_token: u64, diag: *Diag) Error!void {
        self.deferred_external_backings.ensureUnusedCapacity(self.gpa, self.live_external_backings + 1) catch {
            diag.set("metal: out of memory reserving deferred external image slot");
            return error.OutOfMemory;
        };
        if (release_token != 0) {
            self.retired_release_tokens.ensureUnusedCapacity(self.gpa, self.outstanding_release_tokens + 1) catch {
                diag.set("metal: out of memory reserving retired release token slot");
                return error.OutOfMemory;
            };
        }
    }

    /// Releases a backing no image refers to and the GPU is done with, retires its token, into
    /// the room `reserveExternalBacking` took, and frees it.
    fn destroyExternalBacking(self: *Backend, backing: *ExternalBacking) void {
        backing.releaseResources();
        if (backing.release_token != 0) {
            self.retired_release_tokens.appendAssumeCapacity(backing.release_token);
            self.outstanding_release_tokens -= 1;
        }
        self.gpa.destroy(backing);
    }

    /// Imports a macOS IOSurface of one plane as an unmanaged, read-only, non-atlased external
    /// image under `id`. Must be called on the render thread. On failure, `release_token` is not
    /// registered, `out_width`/`out_height` are unchanged, and no IOSurface ref or use count is
    /// leaked. An NV12 surface ('420v', '420f') is refused: `importIOSurfaceNV12` imports one.
    pub fn importIOSurfaceImage(
        self: *Backend,
        id: u32,
        desc: *const abi.IOSurfaceDesc,
        release_token: u64,
        out_width: *u32,
        out_height: *u32,
        diag: *Diag,
    ) Error!void {
        if (self.isDeviceLost()) {
            diag.set("metal: device is lost");
            return error.DeviceLost;
        }
        if (id == 0) {
            diag.set("metal: importIOSurfaceImage image_id must not be 0");
            return error.InvalidArgument;
        }
        if (self.images.contains(id)) {
            diag.print("metal: duplicate image id {d}", .{id});
            return error.DuplicateHandle;
        }
        const surf = try self.checkIOSurfaceDesc(desc, diag);

        // An NV12 surface is two images, which this import has no second ID for, whatever its
        // planes are.
        const pf = iosurface.getPixelFormat(surf);
        if (iosurface.isNV12PixelFormat(pf)) {
            diag.print("metal: NV12 IOSurface (pixel format 0x{x}) is not a single-plane surface: import it with ggfx_image_import_iosurface_nv12", .{pf});
            return error.Unsupported;
        }

        const size = try self.importSinglePlaneSurface(id, surf, pf, desc.flags, release_token, diag);
        out_width.* = size[0];
        out_height.* = size[1];
    }

    /// Imports a macOS IOSurface as one or two unmanaged, read-only, non-atlased external images.
    /// Must be called on the render thread, with `y_id` and `uv_id` two IDs that differ.
    ///
    /// A 'BGRA' or 'RGBA' surface is imported as `importIOSurfaceImage` imports it, under `y_id`
    /// alone: `uv_id` stays unused, and `out` has its size and nothing else.
    ///
    /// A '420v' or '420f' surface (NV12) is imported as two images over one backing: its Y plane
    /// under `y_id`, an R8 texture, and its chroma plane under `uv_id`, an RG8 texture of half the
    /// size, rounded up. `release_token` is retired once, after both are disposed and the GPU is
    /// done with either. `out` has both sizes, the matrix the surface names in its
    /// "IOSurfaceYCbCrMatrix" value, or 0, and the range of its pixel format. The surface has no
    /// alpha, so that the opaque flag of its descriptor says nothing of it.
    ///
    /// On failure neither ID nor `release_token` is registered, an image that is under one of
    /// the IDs already stays as it is, and no IOSurface ref or use count is leaked.
    pub fn importIOSurfaceNV12(
        self: *Backend,
        y_id: u32,
        uv_id: u32,
        desc: *const abi.IOSurfaceDesc,
        release_token: u64,
        out: *abi.ExternalNV12Out,
        diag: *Diag,
    ) Error!void {
        if (self.isDeviceLost()) {
            diag.set("metal: device is lost");
            return error.DeviceLost;
        }
        if (y_id == 0 or uv_id == 0) {
            diag.set("metal: importIOSurfaceNV12 image IDs must not be 0");
            return error.InvalidArgument;
        }
        if (y_id == uv_id) {
            diag.print("metal: importIOSurfaceNV12 image IDs must differ: both are {d}", .{y_id});
            return error.InvalidArgument;
        }
        // Both, whatever the surface is: an import must not find out halfway that it has no ID
        // for its second plane.
        for ([_]u32{ y_id, uv_id }) |id| {
            if (self.images.contains(id)) {
                diag.print("metal: duplicate image id {d}", .{id});
                return error.DuplicateHandle;
            }
        }
        const surf = try self.checkIOSurfaceDesc(desc, diag);

        // The pixel format tells which of the two layouts the surface is checked against, before
        // anything of the layout is: the top-level element of an NV12 surface is not 4 bytes.
        const pf = iosurface.getPixelFormat(surf);
        if (!iosurface.isNV12PixelFormat(pf)) {
            const size = try self.importSinglePlaneSurface(y_id, surf, pf, desc.flags, release_token, diag);
            out.width = size[0];
            out.height = size[1];
            return;
        }

        var reason_buf: [192]u8 = undefined;
        var reason: []const u8 = "";
        const layout = iosurface.nv12Layout(iosurface.getNV12Info(surf), self.max_image_size, &reason_buf, &reason) orelse {
            diag.print("metal: {s}", .{reason});
            return error.InvalidArgument;
        };

        // Everything that may fail for want of memory, before anything of the surface is taken.
        try self.reserveExternalBacking(release_token, diag);
        self.images.items.ensureTotalCapacity(self.gpa, @as(usize, @max(y_id, uv_id)) + 1) catch {
            diag.set("metal: out of memory reserving the image slots of an NV12 surface");
            return error.OutOfMemory;
        };
        const backing = self.gpa.create(ExternalBacking) catch {
            diag.set("metal: out of memory allocating the backing of an NV12 surface");
            return error.OutOfMemory;
        };
        backing.* = .{ .release_token = release_token, .plane_refs = 2 };
        // Whatever of the backing is taken by the time an error returns, in the one order.
        errdefer {
            backing.releaseResources();
            self.gpa.destroy(backing);
        }

        // Retain surface and pin its use count.
        _ = cf.retain(surf);
        iosurface.incrementUseCount(surf);
        backing.surface = surf;

        backing.y_tex = self.device.newTextureWithIOSurface(.{
            .texture_type = .type_2d,
            .pixel_format = .r8_unorm,
            .width = layout.width,
            .height = layout.height,
            .storage_mode = self.device.textureStorageMode(),
            .usage = mtl.texture_usage_shader_read,
        }, surf, 0);
        if (backing.y_tex.isNull()) {
            diag.print("metal: newTextureWithIOSurface({d}x{d}, format=0x{x}, plane 0) failed", .{ layout.width, layout.height, pf });
            return error.OutOfMemory;
        }
        backing.uv_tex = self.device.newTextureWithIOSurface(.{
            .texture_type = .type_2d,
            .pixel_format = .rg8_unorm,
            .width = layout.uv_width,
            .height = layout.uv_height,
            .storage_mode = self.device.textureStorageMode(),
            .usage = mtl.texture_usage_shader_read,
        }, surf, 1);
        if (backing.uv_tex.isNull()) {
            diag.print("metal: newTextureWithIOSurface({d}x{d}, format=0x{x}, plane 1) failed", .{ layout.uv_width, layout.uv_height, pf });
            return error.OutOfMemory;
        }

        const w32: u32 = @intCast(layout.width);
        const h32: u32 = @intCast(layout.height);
        const uv_w32: u32 = @intCast(layout.uv_width);
        const uv_h32: u32 = @intCast(layout.uv_height);
        try self.images.put(self.gpa, y_id, .{
            .width = w32,
            .height = h32,
            .internal_width = w32,
            .internal_height = h32,
            .format = .rgba8,
            .is_screen = false,
            .surface_handle = 0,
            .texture = backing.y_tex,
            .is_external = true,
            .ext_backing = backing,
            .is_nv12_plane = true,
        });
        self.images.put(self.gpa, uv_id, .{
            .width = uv_w32,
            .height = uv_h32,
            .internal_width = uv_w32,
            .internal_height = uv_h32,
            .format = .rgba8,
            .is_screen = false,
            .surface_handle = 0,
            .texture = backing.uv_tex,
            .is_external = true,
            .ext_backing = backing,
            .is_nv12_plane = true,
        }) catch |err| {
            // Neither ID is left registered. The room for both was taken above, so that this is
            // not reached.
            _ = self.images.remove(y_id) catch {};
            return err;
        };

        self.live_external_backings += 1;
        if (release_token != 0) self.outstanding_release_tokens += 1;
        out.width = w32;
        out.height = h32;
        out.uv_width = uv_w32;
        out.uv_height = uv_h32;
        out.yuv_matrix = switch (iosurface.yCbCrMatrix(surf)) {
            .bt601 => abi.yuv_matrix_bt601,
            .bt709 => abi.yuv_matrix_bt709,
            .bt2020 => abi.yuv_matrix_bt2020,
            .unknown => abi.yuv_matrix_default,
        };
        out.yuv_range = if (pf == iosurface.pixel_format_nv12_full) abi.yuv_range_full else abi.yuv_range_limited;
    }

    /// Imports `surf`, whose pixel format is `pf` and which is not an NV12 one, as a surface of
    /// one plane under `id`, which must be unused, and returns its width and height.
    fn importSinglePlaneSurface(
        self: *Backend,
        id: u32,
        surf: iosurface.IOSurfaceRef,
        pf: u32,
        flags: u32,
        release_token: u64,
        diag: *Diag,
    ) Error![2]u32 {
        const plane_count = iosurface.getPlaneCount(surf);
        if (plane_count != 0) {
            diag.print("metal: planar IOSurface (planeCount={d}) is not supported", .{plane_count});
            return error.Unsupported;
        }

        const w = iosurface.getWidth(surf);
        const h = iosurface.getHeight(surf);
        if (w == 0 or h == 0 or w > self.max_image_size or h > self.max_image_size) {
            diag.print("metal: IOSurface dimensions {d}x{d} out of range [1, {d}]", .{ w, h, self.max_image_size });
            return error.InvalidArgument;
        }

        const bpe = iosurface.getBytesPerElement(surf);
        if (bpe != 4) {
            diag.print("metal: IOSurface bytesPerElement {d} must be 4", .{bpe});
            return error.InvalidArgument;
        }
        const elem_w = iosurface.getElementWidth(surf);
        const elem_h = iosurface.getElementHeight(surf);
        if (elem_w != 1 or elem_h != 1) {
            diag.print("metal: IOSurface element size {d}x{d} must be 1x1", .{ elem_w, elem_h });
            return error.InvalidArgument;
        }

        const bpr = iosurface.getBytesPerRow(surf);
        const min_bpr = std.math.mul(usize, w, 4) catch {
            diag.set("metal: IOSurface bytesPerRow calculation overflow");
            return error.InvalidArgument;
        };
        if (bpr < min_bpr) {
            diag.print("metal: IOSurface bytesPerRow {d} < width*4 ({d})", .{ bpr, min_bpr });
            return error.InvalidArgument;
        }

        const alloc_size = iosurface.getAllocSize(surf);
        const min_alloc = std.math.mul(usize, bpr, h) catch {
            diag.set("metal: IOSurface allocSize calculation overflow");
            return error.InvalidArgument;
        };
        if (alloc_size < min_alloc) {
            diag.print("metal: IOSurface allocSize {d} < bytesPerRow*height ({d})", .{ alloc_size, min_alloc });
            return error.InvalidArgument;
        }

        const mtl_pf: mtl.PixelFormat = switch (pf) {
            iosurface.pixel_format_bgra => .bgra8_unorm,
            iosurface.pixel_format_rgba => .rgba8_unorm,
            else => {
                diag.print("metal: unsupported IOSurface pixel format 0x{x}", .{pf});
                return error.Unsupported;
            },
        };
        const swap_rb = (pf == iosurface.pixel_format_bgra);
        const is_opaque = (flags & abi.external_image_flag_opaque) != 0;
        if (is_opaque and !self.supports_a8) {
            diag.set("metal: Opaque IOSurface requires MTLTextureSwizzle support");
            return error.Unsupported;
        }

        // Everything that may fail for want of memory, before anything of the surface is taken.
        try self.reserveExternalBacking(release_token, diag);
        const backing = self.gpa.create(ExternalBacking) catch {
            diag.set("metal: out of memory allocating the backing of an external image");
            return error.OutOfMemory;
        };
        backing.* = .{ .release_token = release_token, .plane_refs = 1 };
        // Whatever of the backing is taken by the time an error returns, in the one order.
        errdefer {
            backing.releaseResources();
            self.gpa.destroy(backing);
        }

        // Retain surface and pin its use count.
        _ = cf.retain(surf);
        iosurface.incrementUseCount(surf);
        backing.surface = surf;

        var usage: usize = mtl.texture_usage_shader_read;
        if (is_opaque) usage |= mtl.texture_usage_pixel_format_view;
        backing.y_tex = self.device.newTextureWithIOSurface(.{
            .texture_type = .type_2d,
            .pixel_format = mtl_pf,
            .width = w,
            .height = h,
            .storage_mode = self.device.textureStorageMode(),
            .usage = usage,
        }, surf, 0);
        if (backing.y_tex.isNull()) {
            diag.print("metal: newTextureWithIOSurface({d}x{d}, format=0x{x}) failed", .{ w, h, pf });
            return error.OutOfMemory;
        }

        if (is_opaque) {
            const sampled = backing.y_tex.newTextureViewWithSwizzle(mtl_pf, .type_2d, mtl.TextureSwizzleChannels.rgb1);
            if (sampled.isNull()) {
                diag.print("metal: newTextureViewWithSwizzle({d}x{d}) for opaque IOSurface failed", .{ w, h });
                return error.Internal;
            }
            if (sampled.id == backing.y_tex.id) {
                // The one object is released once, as the backing's texture.
                diag.set("metal: newTextureViewWithSwizzle returned alias of backing texture");
                return error.Internal;
            }
            backing.sampled = sampled;
        }

        const w32: u32 = @intCast(w);
        const h32: u32 = @intCast(h);
        try self.images.put(self.gpa, id, .{
            .width = w32,
            .height = h32,
            .internal_width = w32,
            .internal_height = h32,
            .format = .rgba8,
            .is_screen = false,
            .surface_handle = 0,
            .texture = backing.y_tex,
            .sampled = backing.sampled,
            .is_external = true,
            .ext_backing = backing,
            .readback_swap_rb = swap_rb,
            .readback_force_opaque = is_opaque,
        });

        self.live_external_backings += 1;
        if (release_token != 0) self.outstanding_release_tokens += 1;
        return .{ w32, h32 };
    }

    /// Releases the deferred backings the GPU is done with: those whose textures no command
    /// buffer that is pending, nor the open one, reads.
    fn reclaimDeferredExternalImages(self: *Backend) void {
        if (self.deferred_external_backings.items.len == 0) return;
        const oldest_cb_epoch = self.ring.oldestPendingCommandBufferEpoch();
        const retire_before: ?u64 = if (!self.cb.isNull()) blk: {
            const cur = self.ring.currentEpoch();
            break :blk if (oldest_cb_epoch) |o| @min(o, cur) else cur;
        } else oldest_cb_epoch;

        var write_idx: usize = 0;
        for (self.deferred_external_backings.items) |backing| {
            const ready = if (retire_before) |rb| (if (backing.max_used_epoch) |used| used < rb else true) else true;
            if (ready) {
                self.destroyExternalBacking(backing);
            } else {
                self.deferred_external_backings.items[write_idx] = backing;
                write_idx += 1;
            }
        }
        self.deferred_external_backings.shrinkRetainingCapacity(write_idx);
    }

    pub fn pollRetiredExternalImages(
        self: *Backend,
        out_tokens: []u64,
        diag: *Diag,
    ) Error!u32 {
        const hk = self.ring.tickHousekeeping(self.gpa);
        self.reclaimReleasedImages(hk.oldest_epoch);
        self.mem.in_flight_buffer_bytes.store(hk.in_flight.bytes, .monotonic);
        self.mem.in_flight_buffer_count.store(hk.in_flight.count, .monotonic);
        self.mem.in_flight_submissions.store(hk.in_flight_submissions, .monotonic);
        if (hk.had_error) {
            self.markDeviceLost();
            self.reclaimDeferredExternalImages();
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }
        if (self.isDeviceLost()) {
            diag.set("metal: device is lost");
            return error.DeviceLost;
        }
        self.reclaimDeferredExternalImages();
        if (hk.pending) self.armHousekeeping();

        const n = @min(out_tokens.len, self.retired_release_tokens.items.len);
        if (n == 0) return 0;
        const start = self.retired_release_tokens.items.len - n;
        @memcpy(out_tokens[0..n], self.retired_release_tokens.items[start..]);
        self.retired_release_tokens.shrinkRetainingCapacity(start);
        return @intCast(n);
    }

    pub fn submitWouldWait(self: *Backend) bool {
        if (self.isDeviceLost()) return false;
        return self.ring.inFlightCommandBufferCount() >= max_command_buffers_in_flight;
    }

    pub fn setMainThreadMode(self: *Backend, mode: u32) void {
        self.main_thread_mode.store(mode, .release);
    }

    /// Always false. Occlusion means "the present returned without waiting for the display"
    /// (DXGI_STATUS_OCCLUDED). Metal has no such status: every drawable acquire waits for the
    /// surface's CVDisplayLink refresh (and, on CAMetalLayer, `nextDrawable`), visible or not.
    /// This matches the Go Metal driver, which does not report occlusion at all, and
    /// `host.FlushResult.Occluded`, documented as known only to DirectX.
    pub fn isOccluded(self: *Backend) bool {
        _ = self;
        return false;
    }

    pub fn acquireUploadArena(
        self: *Backend,
        min_bytes: u64,
        out_arena: *abi.UploadArena,
        diag: *Diag,
    ) Error!void {
        if (min_bytes > upload_arena.max_size) {
            diag.print("metal: requested upload arena ({d} bytes) exceeds max ({d} bytes)", .{
                min_bytes,
                upload_arena.max_size,
            });
            return error.OutOfMemory;
        }

        // Flush any open command buffer so commands referencing the previous shared arena
        // are committed and tracked before we retire the buffer.
        if (!self.cb.isNull()) {
            try self.flushCommandBufferIfNeeded(false, false, null, diag);
        }

        // If active VB/IB/quads still reference the previous shared buffer across an intermediate
        // flush, pre-reserve its slot in the ring's open submission record before allocating
        // the replacement so retiring it cannot fail with OOM after rotation. The ring carries
        // it forward for as long as VB/IB keep pointing at it.
        const old_buf = self.shared_upload_buf;
        const old_still_bound = !old_buf.isNull() and
            (self.vb.id == old_buf.id or self.ib.id == old_buf.id or self.qb.id == old_buf.id);
        if (old_still_bound) {
            try self.ring.ensureOpenRecordBufferCapacity(self.gpa, 1);
        }

        // Allocate and map the replacement buffer before retiring the previous one so a
        // failed rotation never leaves Go holding a mapping to an already-retired buffer.
        // acquireStandaloneBuffer reclaims completed submissions first and reports a reclaimed
        // command buffer's execution error as terminal DeviceLost.
        const req: usize = @intCast(@max(min_bytes, upload_arena.default_size));
        const buf = self.ring.acquireStandaloneBuffer(self.gpa, req) catch |err| switch (err) {
            error.DeviceLost => {
                self.markDeviceLost();
                diag.set("metal: command buffer execution failed");
                return error.DeviceLost;
            },
            else => {
                diag.print("metal: allocating shared upload arena ({d} bytes) failed", .{req});
                return error.OutOfMemory;
            },
        };
        const ptr = buf.contents() orelse {
            buf.release();
            diag.set("metal: shared upload buffer contents() returned null");
            return error.Internal;
        };

        if (!old_buf.isNull()) {
            self.ring.retireSharedBuffer(self.gpa, old_buf, old_still_bound);
            // With no command buffer in flight the old arena went straight to the pool;
            // otherwise a sealed submission owns it and housekeeping will reclaim it when idle.
            if (self.ring.needsHousekeeping()) self.armHousekeeping();
        }
        self.shared_upload_buf = buf;
        self.shared_upload_ptr = ptr;
        self.shared_arena_id = upload_arena.nextId(&self.next_arena_id);

        out_arena.* = .{
            .struct_size = @sizeOf(abi.UploadArena),
            .arena_id = self.shared_arena_id,
            .ptr = ptr,
            .capacity = buf.length,
            .alignment = buffers.upload_alignment,
            .flags = abi.arena_flag_gpu_mapped |
                (if (self.device.has_unified_memory) abi.arena_flag_coherent else 0),
            .row_pitch_alignment = 0,
            .reserved = 0,
        };
    }

    pub fn stats(self: *Backend, out: *abi.DebugStats) void {
        self.surfaces_lock.lock();
        const live_surfaces: u64 = self.surfaces.liveCount();
        self.surfaces_lock.unlock();

        out.* = .{
            .live_images = self.images.live,
            .live_shaders = self.shaders.live,
            .live_surfaces = live_surfaces,
            .live_pipelines = self.live_pipelines,
            .submits = self.submits,
            .draws = self.draws,
            .binds_skipped = self.binds_skipped,
            .uploaded_bytes = self.uploaded_bytes,
        };
    }

    // ---- Internal helpers ----

    fn resetEncoderState(self: *Backend) void {
        self.cache.reset();
        self.enc_state.reset();
        self.bound_vb_offset = 0;
    }

    fn getOrCreateDepthStencilState(self: *Backend, key: DepthStencilKey, diag: *Diag) Error!mtl.DepthStencilState {
        const c_idx: usize = @backingInt(key.compare);
        const w_idx: usize = @intFromBool(key.write);
        if (!self.depth_stencil_states[c_idx][w_idx].isNull()) {
            return self.depth_stencil_states[c_idx][w_idx];
        }
        const dss = try self.device.newDepthStencilState(key.compare, key.write, diag);
        self.depth_stencil_states[c_idx][w_idx] = dss;
        return dss;
    }

    fn depthClearPipelineIndex(pix: mtl.PixelFormat) ?usize {
        return switch (pix) {
            .rgba8_unorm => 0,
            .r8_unorm => 1,
            .bgra8_unorm => 2,
            else => null,
        };
    }

    fn getOrCreateDepthClearPipeline(self: *Backend, pix: mtl.PixelFormat, diag: *Diag) Error!mtl.RenderPipelineState {
        const idx = depthClearPipelineIndex(pix) orelse {
            diag.print("metal: unsupported color pixel format {d} for depth clear", .{@backingInt(pix)});
            return error.InvalidArgument;
        };
        if (!self.depth_clear_pipelines[idx].isNull()) {
            return self.depth_clear_pipelines[idx];
        }
        if (self.depth_clear_vs.isNull()) {
            const lib = try self.device.newLibraryWithSource(depth_clear_msl, diag);
            errdefer lib.release();
            const vs = try lib.newFunctionWithName("ggfx_clear_depth_vs", diag);
            errdefer vs.release();
            const fs = try lib.newFunctionWithName("ggfx_clear_depth_fs", diag);
            errdefer fs.release();
            self.depth_clear_lib = lib;
            self.depth_clear_vs = vs;
            self.depth_clear_fs = fs;
        }
        const rps = try self.device.newDepthClearPipelineState(self.depth_clear_vs, self.depth_clear_fs, pix, diag);
        self.depth_clear_pipelines[idx] = rps;
        return rps;
    }

    fn getOrCreateQuadVertexFunction(self: *Backend, diag: *Diag) Error!mtl.Function {
        if (!self.quad_vs.isNull()) {
            return self.quad_vs;
        }
        const lib = try self.device.newLibraryWithSource(quad_vertex_msl, diag);
        errdefer lib.release();
        const vs = try lib.newFunctionWithName("ggfx_quad_vertex", diag);
        errdefer vs.release();
        self.quad_lib = lib;
        self.quad_vs = vs;
        return vs;
    }

    /// Returns the kept readback buffer, growing it (to the next power of two) when it is
    /// smaller than `len`. A large readback (see `buffers.large_buffer_threshold`) instead gets a
    /// buffer of its own, which the caller releases: one screenshot does not keep a full-window
    /// buffer until the next trim.
    fn ensureReadbackBuffer(self: *Backend, len: usize, diag: *Diag) Error!mtl.Buffer {
        if (!self.readback_buf.isNull() and self.readback_buf.length >= len) return self.readback_buf;
        const alloc_len = buffers.allocationLength(@max(len, buffers.upload_alignment));
        const buf = self.device.newBufferWithLength(alloc_len, .storage_mode_shared);
        if (buf.isNull()) {
            diag.print("metal: readPixels newBufferWithLength({d}) failed", .{alloc_len});
            return error.OutOfMemory;
        }
        if (buffers.isLargeBuffer(alloc_len)) return buf;
        self.releaseReadbackBuffer();
        self.readback_buf = buf;
        return buf;
    }

    fn releaseReadbackBuffer(self: *Backend) void {
        if (self.readback_buf.isNull()) return;
        self.readback_buf.release();
        self.readback_buf = .{};
    }

    fn ensureBlitRenderLib(self: *Backend, diag: *Diag) Error!mtl.Library {
        if (!self.blit_render_lib.isNull()) return self.blit_render_lib;
        const lib = try self.device.newLibraryWithSource(blit_render_msl, diag);
        self.blit_render_lib = lib;
        return lib;
    }

    fn getOrCreateUploadPipeline(self: *Backend, fmt: abi.PixelFormat, diag: *Diag) Error!mtl.RenderPipelineState {
        const slot = switch (fmt) {
            .rgba8 => &self.upload_rgba8_rps,
            .a8 => &self.upload_r8_rps,
        };
        if (!slot.isNull()) return slot.*;
        const lib = try self.ensureBlitRenderLib(diag);
        const vs = try lib.newFunctionWithName("ggfx_upload_vs", diag);
        defer vs.release();
        const fs_name: []const u8 = switch (fmt) {
            .rgba8 => "ggfx_upload_rgba8_fs",
            .a8 => "ggfx_upload_r8_fs",
        };
        const fs = try lib.newFunctionWithName(fs_name, diag);
        defer fs.release();
        const pix: mtl.PixelFormat = switch (fmt) {
            .rgba8 => .rgba8_unorm,
            .a8 => .r8_unorm,
        };
        const rps = try self.device.newColorCopyPipelineState(vs, fs, pix, diag);
        slot.* = rps;
        return rps;
    }

    fn getOrCreateTexCopyPipeline(self: *Backend, pix: mtl.PixelFormat, diag: *Diag) Error!mtl.RenderPipelineState {
        const idx = depthClearPipelineIndex(pix) orelse {
            diag.print("metal: unsupported color pixel format {d} for texture copy", .{@backingInt(pix)});
            return error.InvalidArgument;
        };
        if (!self.tex_copy_pipelines[idx].isNull()) return self.tex_copy_pipelines[idx];
        const lib = try self.ensureBlitRenderLib(diag);
        const vs = try lib.newFunctionWithName("ggfx_tex_copy_vs", diag);
        defer vs.release();
        const fs = try lib.newFunctionWithName("ggfx_tex_copy_fs", diag);
        defer fs.release();
        const rps = try self.device.newColorCopyPipelineState(vs, fs, pix, diag);
        self.tex_copy_pipelines[idx] = rps;
        return rps;
    }

    fn bindUserUniforms(self: *Backend, user_bytes: []const u8, bind_vertex: bool, diag: *Diag) Error!void {
        if (user_bytes.len <= metal_max_inline_uniform_bytes) {
            self.rce.setFragmentBytes(user_bytes.ptr, user_bytes.len, metal_user_uniform_buffer_index);
            if (bind_vertex) {
                self.rce.setVertexBytes(user_bytes.ptr, user_bytes.len, metal_user_uniform_buffer_index);
            }
            return;
        }
        if (self.sharedPayloadOffset(user_bytes)) |off| {
            if ((off % buffers.uniform_buffer_alignment) == 0) {
                if (!self.device.has_unified_memory) {
                    self.shared_upload_buf.didModifyRange(off, user_bytes.len);
                }
                self.rce.setFragmentBuffer(self.shared_upload_buf, off, metal_user_uniform_buffer_index);
                if (bind_vertex) {
                    self.rce.setVertexBuffer(self.shared_upload_buf, off, metal_user_uniform_buffer_index);
                }
                self.uploaded_bytes += user_bytes.len;
                return;
            }
        }
        const alloc = self.ring.uploadSpaceAligned(self.gpa, user_bytes.len, buffers.uniform_buffer_alignment) catch {
            diag.print("metal: allocating user uniform upload buffer ({d} bytes) failed", .{user_bytes.len});
            return error.OutOfMemory;
        };
        const ptr = alloc.buf.contents() orelse {
            diag.set("metal: upload buffer contents() returned null");
            return error.Internal;
        };
        @memcpy(ptr[alloc.offset .. alloc.offset + user_bytes.len], user_bytes);
        alloc.buf.didModifyRange(alloc.offset, user_bytes.len);
        self.rce.setFragmentBuffer(alloc.buf, alloc.offset, metal_user_uniform_buffer_index);
        if (bind_vertex) {
            self.rce.setVertexBuffer(alloc.buf, alloc.offset, metal_user_uniform_buffer_index);
        }
        self.uploaded_bytes += user_bytes.len;
    }

    fn getSurfacePtr(self: *Backend, surface_handle: u64) ?*Surface {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const p = self.surfaces.getOpt(surface_handle) orelse return null;
        return p.*;
    }

    fn sampledTexture(self: *Backend, img: *const Image, diag: *Diag) Error!mtl.Texture {
        if (!img.sampled.isNull()) return img.sampled;
        return self.imageTexture(img, diag);
    }

    fn imageTexture(self: *Backend, img: *const Image, diag: *Diag) Error!mtl.Texture {
        if (img.is_screen) {
            const surf = self.getSurfacePtr(img.surface_handle) orelse return .{};
            return surf.acquireTexture(self.main_thread_mode.load(.acquire), self, diag);
        }
        return img.texture;
    }

    /// Commits the work encoded so far, the offscreen passes a frame draws before its screen,
    /// right before a surface takes the drawable its screen is drawn into: taking it can block,
    /// for the display link's next refresh and for the window server to let go of a drawable,
    /// and the GPU runs the committed work meanwhile. Besides a batch's end, a readPixels, an
    /// upload arena rotation and every `max_encoders_per_command_buffer` encoders, it is the
    /// one commit a frame makes per surface. A command buffer nothing was encoded into (setting
    /// vertices opens one) is left open: committing it would cost a submission for no work.
    pub fn commitBeforeAcquire(self: *Backend, diag: *Diag) Error!void {
        if (self.cb.isNull() or self.encoders == 0) return;
        try self.flushCommandBufferIfNeeded(false, false, null, diag);
    }

    pub fn gcBuffers(self: *Backend) void {
        self.ring.gc(self.gpa) catch self.markDeviceLost();
        self.reclaimDeferredExternalImages();
        // The housekeeping thread reclaims completed sealed submissions and evicts what stays
        // idle in the pool, should no further gc come.
        if (self.publishMemory()) self.armHousekeeping();
    }

    fn ensureCommandBuffer(self: *Backend, diag: *Diag) Error!void {
        if (!self.cb.isNull()) return;
        const cb = self.cq.commandBuffer();
        if (cb.isNull()) {
            diag.set("metal: MTLCommandQueue commandBuffer returned nil");
            return error.Internal;
        }
        self.ring.trackCommandBuffer(self.gpa, cb) catch |err| {
            diag.set("metal: out of memory tracking a command buffer");
            return err;
        };
        self.cb = cb;
        self.cb_gen += 1;
        self.encoders = 0;
    }

    fn sharedPayloadOffset(self: *const Backend, slice: []const u8) ?usize {
        if (self.shared_upload_buf.isNull() or slice.len == 0) return null;
        return upload_arena.offsetWithin(self.shared_upload_ptr, self.shared_upload_buf.length, slice);
    }

    pub fn encoderCommandBuffer(self: *Backend, diag: *Diag) Error!mtl.CommandBuffer {
        std.debug.assert(self.bce.isNull());
        if (!self.cb.isNull() and self.encoders >= max_encoders_per_command_buffer) {
            try self.flushCommandBufferIfNeeded(false, false, null, diag);
        }
        try self.ensureCommandBuffer(diag);
        self.encoders += 1;
        return self.cb;
    }

    pub fn onDiscardSurfaceTexture(self: *Backend, surface_handle: u64, tex: mtl.Texture) void {
        if (self.last_dst_surface_handle == surface_handle) {
            self.flushRenderCommandEncoderIfNeeded();
            self.last_dst_surface_handle = 0;
            self.last_dst_id = 0;
        }
        if (!tex.isNull()) {
            self.reusable_rpd.clearTextureIfMatches(tex);
            self.cache.invalidateTexture(@intFromPtr(tex.id));
        }
    }

    pub fn flushRenderCommandEncoderIfNeeded(self: *Backend) void {
        if (self.rce.isNull()) return;
        self.rce.endEncoding();
        self.rce = .{};
        self.encoder_has_drawn = false;
        self.resetEncoderState();
        self.last_dst_id = 0;
        self.last_dst_surface_handle = 0;
    }

    pub fn flushBlitCommandEncoderIfNeeded(self: *Backend) void {
        if (self.bce.isNull()) return;
        self.bce.endEncoding();
        self.bce.release();
        self.bce = .{};
    }

    fn ensureBlitCommandEncoder(self: *Backend, diag: *Diag) Error!mtl.BlitCommandEncoder {
        self.flushRenderCommandEncoderIfNeeded();
        if (!self.bce.isNull()) return self.bce;
        const cb = try self.encoderCommandBuffer(diag);
        const bce = cb.blitCommandEncoder();
        if (bce.isNull()) {
            diag.set("metal: blitCommandEncoder returned nil");
            return error.Internal;
        }
        bce.retain();
        self.bce = bce;
        return bce;
    }

    const DispatchSwapCtx = struct {
        sc: *swapchain.SwapChain,
        cb: mtl.CommandBuffer,
        tok: swapchain.PresentToken,
        failed: bool = false,
    };

    fn dispatchSwapShow(raw: ?*anyopaque) callconv(.c) void {
        const ctx: *DispatchSwapCtx = @ptrCast(@alignCast(raw.?));
        ctx.cb.waitUntilCompleted();
        ctx.failed = ctx.cb.hasError();
        ctx.sc.finishShow(ctx.tok);
    }

    const DispatchDrawableCtx = struct {
        cb: mtl.CommandBuffer,
        ls: ?*layer_surface.LayerSurface,
        drawable: ca.MetalDrawable,
        failed: bool = false,
    };

    fn dispatchDrawableShow(raw: ?*anyopaque) callconv(.c) void {
        const ctx: *DispatchDrawableCtx = @ptrCast(@alignCast(raw.?));
        ctx.cb.waitUntilCompleted();
        ctx.failed = ctx.cb.hasError();
        if (ctx.ls) |ls| {
            if (ls.isDropped()) return;
        }
        ca.Transaction.begin();
        ca.Transaction.setDisableActions(true);
        if (ctx.ls) |ls| ls.applyOpaque();
        if (!ctx.drawable.isNull()) ctx.drawable.present();
        ca.Transaction.commit();
        ca.Transaction.flush();
    }

    fn drainMainPresents(self: *Backend) bool {
        return self.drainMainPresentsEx(true);
    }

    fn drainMainPresentsEx(self: *Backend, flush: bool) bool {
        var had_err = false;
        while (true) {
            self.present_exec_lock.lock();
            self.main_present_lock.lock();
            if (self.main_presents.items.len == 0) {
                self.main_present_lock.unlock();
                self.present_exec_lock.unlock();
                return had_err;
            }
            var item = self.main_presents.orderedRemove(0);
            self.main_present_lock.unlock();
            if (item.executeEx(flush)) {
                self.markDeviceLost();
                had_err = true;
            }
            self.present_exec_lock.unlock();
        }
    }

    /// Single commit boundary for `self.cb`: commits the command buffer, seals its submission
    /// record in the ring (so it is recycled once it completes, whether or not the frame ends),
    /// and promotes `committed_cleared` / clears `batch_acquired` on every live surface so
    /// mid-batch commits (drawable acquisition, readPixels, encoder cap, arena rotation) stay
    /// consistent with `abortBatch()` rollback.
    /// When `end_of_frame` is true, frame-scoped upload/geometry bindings are NOT carried into a
    /// new open record so every dead end-of-frame buffer is reclaimed as soon as `cb` completes.
    fn commitActiveCommandBuffer(self: *Backend, end_of_frame: bool) mtl.CommandBuffer {
        const cb = self.cb;
        const committed_gen = self.cb_gen;
        std.debug.assert(!cb.isNull());
        cb.commit();
        _ = self.mem.committed_command_buffers.fetchAdd(1, .monotonic);
        self.cb = .{};
        self.encoders = 0;
        if (end_of_frame) {
            self.ring.resetUploadBuffer();
            self.ring.sealSubmission(self.gpa, &.{});
        } else {
            // Vertex/index/quad bindings survive intermediate flushes, so later command buffers
            // of this frame may still read them.
            self.ring.sealSubmission(self.gpa, &.{ self.vb, self.ib, self.qb });
        }

        self.surfaces_lock.lock();
        var it = self.surfaces.iterator();
        while (it.next()) |entry| {
            entry.value.*.onCommandBufferCommitted(committed_gen);
        }
        self.surfaces_lock.unlock();
        return cb;
    }

    fn flushCommandBufferIfNeeded(self: *Backend, present: bool, end_of_frame: bool, out_res: ?*abi.SubmitResult, diag: *Diag) Error!void {
        self.flushBlitCommandEncoderIfNeeded();
        self.flushRenderCommandEncoderIfNeeded();
        self.reusable_rpd.clearTexture();

        if (!present) {
            if (self.cb.isNull()) return;
            _ = self.commitActiveCommandBuffer(end_of_frame);
            return;
        }

        var snapshot: SurfaceSnapshot = .{};
        defer snapshot.deinit(self.gpa);
        try snapshot.take(self, diag);
        const surfs = snapshot.items();

        if (self.cb.isNull()) {
            var has_pending = false;
            for (surfs) |s| {
                if (s.chained or !s.drawable.isNull()) {
                    has_pending = true;
                    break;
                }
            }
            if (!has_pending) return;
            try self.ensureCommandBuffer(diag);
        }

        const mode = self.main_thread_mode.load(.acquire);

        // Pre-commit: enqueue non-transaction CAMetalLayer drawables via presentDrawable:.
        for (surfs) |s| {
            if (s.chained or s.drawable.isNull()) continue;
            if (s.layer_surf) |*ls| {
                if (!ls.shouldPresentWithTransaction()) {
                    self.cb.presentDrawable(s.drawable.id);
                }
            }
        }

        const cb = self.commitActiveCommandBuffer(end_of_frame);

        var presented_count: u32 = 0;
        var cb_failed = false;
        for (surfs) |s| {
            if (s.chained) {
                const sc = &(s.swap_chain.?);
                const tex = s.drawable_tex;
                s.chained = false;
                s.drawable_tex = .{};
                s.cleared = false;
                s.committed_cleared = false;
                s.batch_acquired = false;
                s.encoded_cb_gen = 0;
                s.cleared_cb_gen = 0;
                s.clearPendingDrawable();

                if (sc.beginPresent()) |tok| {
                    // Use `tok.tex` (retained by `beginPresent` under `sc.mu`) rather than the
                    // borrowed `tex`, so a concurrent `setWindowState(window_hidden) -> sc.drop()`
                    // cannot deallocate the MTLTexture before `presented` retains it.
                    s.presented(self.gpa, if (!tok.tex.isNull()) tok.tex else tex);
                    presented_count += 1;

                    const sync_req = s.sync_present.swap(false, .acq_rel);
                    const need_main = s.live_resizing.load(.acquire) or sync_req;
                    if (need_main and mode == @backingInt(abi.MainThreadMode.deferred)) {
                        cb.retain();
                        self.main_present_lock.lock();
                        const push_err = self.main_presents.append(self.gpa, .{
                            .surface_handle = s.handle,
                            .cb = cb,
                            .kind = .{ .swap_chain = .{ .sc = sc, .tok = tok } },
                        });
                        self.main_present_lock.unlock();
                        if (push_err) |_| {
                            if (out_res) |r| r.flags |= abi.result_needs_main_thread_present;
                        } else |_| {
                            // OOM fallback: show inline so we never leak cb/tok.
                            cb.waitUntilCompleted();
                            if (cb.hasError()) cb_failed = true;
                            cb.release();
                            sc.finishShow(tok);
                        }
                    } else if (need_main and mode == @backingInt(abi.MainThreadMode.dispatch)) {
                        var ctx = DispatchSwapCtx{ .sc = sc, .cb = cb, .tok = tok };
                        objc.dispatchSyncMain(&ctx, dispatchSwapShow);
                        if (ctx.failed) cb_failed = true;
                    } else {
                        cb.waitUntilScheduled();
                        if (cb.hasError()) cb_failed = true;
                        sc.finishShow(tok);
                    }
                }
                continue;
            }

            if (!s.drawable.isNull()) {
                const d = s.drawable;
                const tex = s.drawable_tex;
                s.drawable = .{};
                s.drawable_tex = .{};
                s.cleared = false;
                s.committed_cleared = false;
                s.batch_acquired = false;
                s.encoded_cb_gen = 0;
                s.cleared_cb_gen = 0;
                s.clearPendingDrawable();
                s.presented(self.gpa, tex);
                presented_count += 1;

                const ls_ptr = if (s.layer_surf) |*ls| ls else null;
                const with_tx = if (ls_ptr) |ls| ls.shouldPresentWithTransaction() else false;
                const sync_req = s.sync_present.swap(false, .acq_rel);
                if (!with_tx) {
                    // Already scheduled via cb.presentDrawable before commit.
                    d.release();
                    if (sync_req and mode == @backingInt(abi.MainThreadMode.deferred)) {
                        cb.retain();
                        self.main_present_lock.lock();
                        const push_err = self.main_presents.append(self.gpa, .{
                            .surface_handle = s.handle,
                            .cb = cb,
                            .kind = .{ .metal_drawable = .{ .ls = ls_ptr, .drawable = .{} } },
                        });
                        self.main_present_lock.unlock();
                        if (push_err) |_| {
                            if (out_res) |r| r.flags |= abi.result_needs_main_thread_present;
                        } else |_| {
                            cb.waitUntilCompleted();
                            if (cb.hasError()) cb_failed = true;
                            cb.release();
                            if (ls_ptr) |ls| {
                                if (ls.hasPendingOpaqueChange()) {
                                    ca.Transaction.begin();
                                    ca.Transaction.setDisableActions(true);
                                    ls.applyOpaque();
                                    ca.Transaction.commit();
                                    ca.Transaction.flush();
                                }
                            }
                        }
                    } else if (sync_req and mode == @backingInt(abi.MainThreadMode.dispatch)) {
                        var ctx = DispatchDrawableCtx{ .cb = cb, .ls = ls_ptr, .drawable = .{} };
                        objc.dispatchSyncMain(&ctx, dispatchDrawableShow);
                        if (ctx.failed) cb_failed = true;
                    } else if (ls_ptr) |ls| {
                        if (ls.hasPendingOpaqueChange()) {
                            ca.Transaction.begin();
                            ca.Transaction.setDisableActions(true);
                            ls.applyOpaque();
                            ca.Transaction.commit();
                            ca.Transaction.flush();
                        }
                    }
                } else {
                    const need_main = s.live_resizing.load(.acquire) or sync_req;
                    if (need_main and mode == @backingInt(abi.MainThreadMode.deferred)) {
                        cb.retain();
                        self.main_present_lock.lock();
                        const push_err = self.main_presents.append(self.gpa, .{
                            .surface_handle = s.handle,
                            .cb = cb,
                            .kind = .{ .metal_drawable = .{ .ls = ls_ptr, .drawable = d } },
                        });
                        self.main_present_lock.unlock();
                        if (push_err) |_| {
                            if (out_res) |r| r.flags |= abi.result_needs_main_thread_present;
                        } else |_| {
                            cb.waitUntilCompleted();
                            if (cb.hasError()) cb_failed = true;
                            cb.release();
                            ca.Transaction.begin();
                            ca.Transaction.setDisableActions(true);
                            if (ls_ptr) |ls| ls.applyOpaque();
                            d.present();
                            ca.Transaction.commit();
                            ca.Transaction.flush();
                            d.release();
                        }
                    } else if (need_main and mode == @backingInt(abi.MainThreadMode.dispatch)) {
                        var ctx = DispatchDrawableCtx{ .cb = cb, .ls = ls_ptr, .drawable = d };
                        objc.dispatchSyncMain(&ctx, dispatchDrawableShow);
                        if (ctx.failed) cb_failed = true;
                        d.release();
                    } else {
                        cb.waitUntilScheduled();
                        if (cb.hasError()) cb_failed = true;
                        ca.Transaction.begin();
                        ca.Transaction.setDisableActions(true);
                        if (ls_ptr) |ls| ls.applyOpaque();
                        d.present();
                        ca.Transaction.commit();
                        ca.Transaction.flush();
                        d.release();
                    }
                }
            }
        }

        if (presented_count > 0) {
            self.armHousekeeping();
        }
        if (out_res) |r| {
            r.presented_surfaces = presented_count;
        }
        if (cb_failed or cb.hasError()) {
            self.markDeviceLost();
            diag.set("metal: command buffer execution failed");
            return error.DeviceLost;
        }
    }
};

test {
    _ = buffers;
    _ = pipeline;
    _ = mtl;
}

test "intermediate submits and readbacks stay bounded without a frame boundary (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const w = 8;
    const h = 4;
    try be.newImage(1, w, h, 0, 0, .rgba8, false, &diag);

    // Like a headless ReadPixels loop: every iteration uploads (an intermediate submit, which
    // takes a fresh upload buffer since each upload exceeds the minimum size) and reads back,
    // more times than the queue's 16 command buffers, with no frame ever ending.
    const iterations = 40;
    var payload: [w * h * 4]u8 = undefined;
    var got: [w * h * 4]u8 = undefined;
    const regions = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
        .payload_offset = 0,
        .payload_len = payload.len,
    }};
    var readback_id: objc.Id = null;
    var max_retained: usize = 0;
    for (0..iterations) |i| {
        const pool = Backend.enterAutoreleasePool();
        defer Backend.leaveAutoreleasePool(pool);

        @memset(&payload, @truncate(i));
        try be.beginBatch(&diag);
        // Pin a large upload in the same submission so each one owns its own upload buffer.
        _ = try be.ring.uploadSpace(gpa, buffers.min_upload_buffer_bytes);
        try be.writePixels(1, &regions, &payload, 0, &diag);
        var res: abi.SubmitResult = undefined;
        try be.endBatch(.intermediate, &res, &diag);

        @memset(&got, 0xAA);
        const reads = [_]abi.ReadRegion{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
            .dst = &got,
            .dst_len = got.len,
        }};
        try be.readPixels(1, &reads, &diag);
        try std.testing.expectEqualSlices(u8, &payload, &got);

        if (i == 0) readback_id = be.readback_buf.id;
        try std.testing.expectEqual(readback_id, be.readback_buf.id);

        max_retained = @max(max_retained, be.ring.retainedCommandBuffers());
    }
    try std.testing.expectEqual(@as(u64, 0), be.ring.frame);
    // The readback waited for everything, so the next submit's gc recycles every earlier
    // submission: at most the one committed since then is still tracked.
    try std.testing.expect(max_retained <= 1);
    try std.testing.expect(!be.isDeviceLost());

    try be.trim(&diag);
    try std.testing.expect(be.readback_buf.isNull());
}

test "large uploads and readbacks use buffers of their own (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    // 1280x1024 RGBA = 5 MiB: above the large-buffer threshold.
    const w = 1280;
    const h = 1024;
    try be.newImage(1, w, h, 0, 0, .rgba8, false, &diag);
    const payload = try gpa.alloc(u8, w * h * 4);
    defer gpa.free(payload);
    for (payload, 0..) |*p, i| p.* = @truncate(i *% 7 +% 3);
    const got = try gpa.alloc(u8, payload.len);
    defer gpa.free(got);

    try be.beginBatch(&diag);
    const regions = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
        .payload_offset = 0,
        .payload_len = @intCast(payload.len),
    }};
    // The open command buffer is full, so this write rolls it over.
    try be.ensureCommandBuffer(&diag);
    be.encoders = max_encoders_per_command_buffer;
    const full_cb = be.cb;
    // Not in the shared arena: the staging copy takes a buffer of its own, not the frame's
    // upload buffer, and it belongs to the submission whose encoder reads it.
    try be.writePixels(1, &regions, payload, 0, &diag);
    try std.testing.expect(be.ring.upload_buffer.isNull());
    try std.testing.expect(be.cb.id != full_cb.id);
    try std.testing.expectEqual(@as(u32, 1), be.encoders);
    try std.testing.expect(be.ring.openRecordHasBufferLen(buffers.allocationLength(payload.len)));
    var res: abi.SubmitResult = undefined;
    try be.endBatch(.intermediate, &res, &diag);

    const full = [_]abi.ReadRegion{.{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h }, .dst = got.ptr, .dst_len = got.len }};
    try be.readPixels(1, &full, &diag);
    try std.testing.expectEqualSlices(u8, payload, got);
    // The 5 MiB readback buffer was released, not kept for the next call.
    try std.testing.expect(be.readback_buf.isNull());

    // A small readback keeps its buffer, and a large one afterwards leaves it in place.
    var small: [16 * 16 * 4]u8 = undefined;
    const part = [_]abi.ReadRegion{.{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 16, .y1 = 16 }, .dst = &small, .dst_len = small.len }};
    try be.readPixels(1, &part, &diag);
    try std.testing.expectEqualSlices(u8, payload[0 .. 16 * 4], small[0 .. 16 * 4]);
    const kept = be.readback_buf;
    try std.testing.expect(!kept.isNull());
    @memset(got, 0);
    try be.readPixels(1, &full, &diag);
    try std.testing.expectEqualSlices(u8, payload, got);
    try std.testing.expectEqual(kept.id, be.readback_buf.id);
    try std.testing.expect(!be.isDeviceLost());
}

test "memoryStats follows images, in-flight buffers and the pool (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var st: abi.MemoryStats = undefined;
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u32, @sizeOf(abi.MemoryStats)), st.struct_size);
    try std.testing.expectEqual(@as(u64, 0), st.image_bytes);
    try std.testing.expectEqual(@as(u64, 0), st.image_count);

    try be.beginBatch(&diag);
    // Color and depth, then alpha only.
    try be.newImage(1, 256, 128, 0, 0, .rgba8, true, &diag);
    try be.newImage(2, 64, 64, 0, 0, .a8, false, &diag);
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 256 * 128 * 8 + 64 * 64), st.image_bytes);
    try std.testing.expectEqual(@as(u64, 2), st.image_count);
    try std.testing.expect(st.flags & abi.memory_stats_device_allocated != 0);
    try std.testing.expect(st.device_allocated_bytes > 0);

    var payload: [64 * 64]u8 = @splat(9);
    const regions = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 64, .y1 = 64 },
        .payload_offset = 0,
        .payload_len = payload.len,
    }};
    try be.writePixels(2, &regions, &payload, 0, &diag);
    // Disposed while the submission that wrote it is open: the GPU may still hold it.
    try be.disposeImage(2);
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 256 * 128 * 8), st.image_bytes);
    try std.testing.expectEqual(@as(u64, 1), st.image_count);
    try std.testing.expectEqual(@as(u64, 64 * 64), st.released_image_bytes);

    var res: abi.SubmitResult = undefined;
    try be.endBatch(.end_frame, &res, &diag);
    // Once the GPU is done the submission is reclaimed and holds the texture no more. The
    // frame's upload buffer is still counted: in the pool, or in the record that carried it
    // past the frame's last commit until a later submission lets go of it.
    try be.finishForcedFrame(&diag);
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.released_image_bytes);
    try std.testing.expect(st.in_flight_buffer_bytes + st.pooled_buffer_bytes >= buffers.min_upload_buffer_bytes);
    try std.testing.expect(st.in_flight_buffer_count + st.pooled_buffer_count >= 1);

    // The batch's work went to the GPU in one command buffer; a batch that encodes nothing
    // commits none, whether or not it asks to present.
    try std.testing.expectEqual(@as(u64, 1), st.committed_command_buffers);
    for ([_]abi.FlushMode{ .intermediate, .end_frame, .present }) |mode| {
        try be.beginBatch(&diag);
        try be.endBatch(mode, &res, &diag);
    }
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 1), st.committed_command_buffers);

    try be.trim(&diag);
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.pooled_buffer_bytes);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_buffer_bytes);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_submissions);
    try std.testing.expectEqual(@as(u64, 256 * 128 * 8), st.image_bytes);

    try be.disposeImage(1);
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.image_bytes);
    try std.testing.expectEqual(@as(u64, 0), st.released_image_bytes);
}

test "a frame commits once as it takes its drawable and once at its end (real Metal)" {
    const gpa = std.testing.allocator;
    const rt = objc.ensureLoaded() orelse return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;
    // AppKit registers NSView; a view in no window is enough to host a surface's layer.
    var appkit = dynlib.DynLib.openZ("/System/Library/Frameworks/AppKit.framework/AppKit") catch return error.SkipZigTest;
    defer appkit.close();
    const view_class = rt.objc_getClass("NSView") orelse return error.SkipZigTest;

    const outer_pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(outer_pool);
    const view = objc.send(*const fn (objc.Class, objc.Sel) callconv(.c) objc.Id)(view_class, rt.sels.new);
    if (view == null) return error.SkipZigTest;
    defer objc.release(view);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const desc = std.mem.zeroInit(abi.SurfaceDesc, .{
        .struct_size = @sizeOf(abi.SurfaceDesc),
        .kind = @backingInt(abi.SurfaceKind.nsview),
        .handle1 = @as(u64, @intFromPtr(view)),
    });
    var surf_caps: abi.SurfaceCaps = undefined;
    const surface = try be.createSurface(&desc, &surf_caps, &diag);
    defer be.disposeSurface(surface) catch {};

    const w = 8;
    const h = 4;
    try be.newImage(1, w, h, 0, 0, .rgba8, false, &diag);
    var payload: [w * h * 4]u8 = undefined;
    const regions = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
        .payload_offset = 0,
        .payload_len = payload.len,
    }};

    for (0..3) |frame| {
        const pool = Backend.enterAutoreleasePool();
        defer Backend.leaveAutoreleasePool(pool);
        @memset(&payload, @truncate(frame + 1));

        try be.beginBatch(&diag);
        try be.newScreenImage(2, surface, 64, 48, &diag);
        // The offscreen work a frame does before its screen.
        try be.writePixels(1, &regions, &payload, 0, &diag);
        const before_acquire = be.cb_gen;
        try std.testing.expect(!be.cb.isNull());

        // Taking the drawable commits that work first, so the GPU runs it during the wait.
        const screen = try be.images.get(2);
        const tex = try be.imageTexture(screen, &diag);
        try std.testing.expect(!tex.isNull());
        try std.testing.expect(be.cb.isNull() or be.cb_gen == before_acquire + 1);

        // Offscreen passes after the drawable is taken share the frame's last command buffer,
        // and taking the drawable again commits nothing.
        try be.writePixels(1, &regions, &payload, 0, &diag);
        const after_acquire = be.cb_gen;
        try std.testing.expectEqual(before_acquire + 1, after_acquire);
        _ = try be.imageTexture(screen, &diag);
        try be.writePixels(1, &regions, &payload, 0, &diag);
        try std.testing.expectEqual(after_acquire, be.cb_gen);

        var res: abi.SubmitResult = undefined;
        try be.endBatch(.present, &res, &diag);
        try std.testing.expectEqual(@as(u32, 1), res.presented_surfaces);
        try std.testing.expectEqual(after_acquire, be.cb_gen);
        try be.disposeImage(2);

        var got: [w * h * 4]u8 = undefined;
        const reads = [_]abi.ReadRegion{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
            .dst = &got,
            .dst_len = got.len,
        }};
        try be.readPixels(1, &reads, &diag);
        try std.testing.expectEqualSlices(u8, &payload, &got);
    }

    // A frame that encoded nothing before its screen commits once: the command buffer its
    // vertices opened is not committed empty as the drawable is taken.
    {
        const pool = Backend.enterAutoreleasePool();
        defer Backend.leaveAutoreleasePool(pool);

        try be.beginBatch(&diag);
        try be.newScreenImage(2, surface, 64, 48, &diag);
        const vertices: [24]f32 = @splat(0);
        const indices = [_]u32{ 0, 1, 2 };
        try be.setVertices(&vertices, &indices, &diag);
        try std.testing.expect(!be.cb.isNull());
        const opened = be.cb_gen;

        const screen = try be.images.get(2);
        const tex = try be.imageTexture(screen, &diag);
        try std.testing.expect(!tex.isNull());
        try be.writePixels(1, &regions, &payload, 0, &diag);
        try std.testing.expectEqual(opened, be.cb_gen);

        var res: abi.SubmitResult = undefined;
        try be.endBatch(.present, &res, &diag);
        try std.testing.expectEqual(@as(u32, 1), res.presented_surfaces);
        try std.testing.expectEqual(opened, be.cb_gen);
        try be.disposeImage(2);
    }
    try std.testing.expect(!be.isDeviceLost());
}

test "endBatch seals dead end-of-frame buffers and housekeeping reclaims them while idle (B4/B8, real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    // Case 1 (B4 + B8): Submit a frame with vertices, large quads, writePixels, and a disposed
    // image, then go completely idle without calling finishForcedFrame or another beginBatch.
    {
        const pool = Backend.enterAutoreleasePool();
        defer Backend.leaveAutoreleasePool(pool);

        try be.beginBatch(&diag);
        try be.newImage(1, 32, 32, 0, 0, .rgba8, false, &diag);
        const verts: [24]f32 = @splat(0);
        const idxs = [_]u32{ 0, 1, 2 };
        try be.setVertices(&verts, &idxs, &diag);
        var quads: [metal_max_inline_quads + 4]abi.QuadInstance = @splat(std.mem.zeroes(abi.QuadInstance));
        try be.setQuads(&quads, &diag);
        var payload: [32 * 32 * 4]u8 = @splat(0x7F);
        const regions = [_]abi.PixelsRegion{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 32, .y1 = 32 },
            .payload_offset = 0,
            .payload_len = payload.len,
        }};
        try be.writePixels(1, &regions, &payload, 0, &diag);
        try be.disposeImage(1);

        var res: abi.SubmitResult = undefined;
        try be.endBatch(.end_frame, &res, &diag);
    }

    // Wait up to 1s for housekeepingMain to asynchronously reclaim the final frame's sealed
    // submission and released_image_bytes while completely idle.
    var st: abi.MemoryStats = undefined;
    var waited_ms: u64 = 0;
    while (waited_ms < 1000) : (waited_ms += 10) {
        be.memoryStats(&st);
        if (st.in_flight_submissions == 0 and st.in_flight_buffer_count == 0 and st.released_image_bytes == 0) {
            break;
        }
        time.sleepNs(10 * std.time.ns_per_ms);
    }
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_submissions);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_buffer_count);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_buffer_bytes);
    try std.testing.expectEqual(@as(u64, 0), st.released_image_bytes);
    try std.testing.expect(st.pooled_buffer_count >= 1);

    // Case 2 (B4): Intermediate flush carries vb/ib/upload_buffer into an open record, followed by
    // an empty end_frame batch with no new CB -> open record must still be sealed & reclaimed.
    {
        const pool = Backend.enterAutoreleasePool();
        defer Backend.leaveAutoreleasePool(pool);

        try be.beginBatch(&diag);
        const verts: [24]f32 = @splat(0);
        const idxs = [_]u32{ 0, 1, 2 };
        try be.setVertices(&verts, &idxs, &diag);
        var res: abi.SubmitResult = undefined;
        try be.endBatch(.intermediate, &res, &diag);

        try be.beginBatch(&diag);
        try be.endBatch(.end_frame, &res, &diag);
        try be.finishForcedFrame(&diag);
    }
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_submissions);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_buffer_count);
    try std.testing.expect(!be.isDeviceLost());
}

test "Backend mid-frame hide drops SwapChain at endBatch, LayerSurface sync_present, disposeSurface cache/RPD clear, and off-thread autorelease (B3/B6/B9/B10, real Metal)" {
    const gpa = std.testing.allocator;
    const rt = objc.ensureLoaded() orelse return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;
    var appkit = dynlib.DynLib.openZ("/System/Library/Frameworks/AppKit.framework/AppKit") catch return error.SkipZigTest;
    defer appkit.close();
    const view_class = rt.objc_getClass("NSView") orelse return error.SkipZigTest;

    const outer_pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(outer_pool);

    // --- Part A (B3 + B9 + B10): SwapChain backend ---
    {
        const view = objc.send(*const fn (objc.Class, objc.Sel) callconv(.c) objc.Id)(view_class, rt.sels.new);
        if (view == null) return error.SkipZigTest;
        defer objc.release(view);

        var err_buf: [256]u8 = undefined;
        var diag = Diag.init(&err_buf, err_buf.len);
        const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
        var caps: abi.DriverCaps = undefined;
        const be = try Backend.init(gpa, &opts, &caps, &diag);
        defer be.deinit();

        const desc = std.mem.zeroInit(abi.SurfaceDesc, .{
            .struct_size = @sizeOf(abi.SurfaceDesc),
            .kind = @backingInt(abi.SurfaceKind.nsview),
            .handle1 = @as(u64, @intFromPtr(view)),
        });
        var surf_caps: abi.SurfaceCaps = undefined;
        const surface = try be.createSurface(&desc, &surf_caps, &diag);

        // B3: Hide mid-frame, then present -> endBatch runs deferred SwapChain drop.
        try be.beginBatch(&diag);
        try be.newScreenImage(1, surface, 32, 24, &diag);
        const screen = try be.images.get(1);
        const tex = try be.imageTexture(screen, &diag);
        try std.testing.expect(!tex.isNull());
        be.setWindowState(surface, abi.window_hidden);
        var res: abi.SubmitResult = undefined;
        try be.endBatch(.present, &res, &diag);

        const surf_ptr = be.getSurfacePtr(surface).?;
        try std.testing.expect(surf_ptr.swap_chain.?.dropped);
        try std.testing.expectEqual(@as(i32, -1), surf_ptr.swap_chain.?.front);
        try std.testing.expect(surf_ptr.swap_chain.?.bufs[0].surface == null);
        try std.testing.expect(surf_ptr.swap_chain.?.bufs[1].surface == null);
        try std.testing.expect(!be.surfaceKept(surface));

        // B10: Calling setWindowState(hidden) and surfaceResetKept off the main thread (no outer pool).
        be.setWindowState(surface, 0);
        try be.beginBatch(&diag);
        _ = try be.imageTexture(screen, &diag);
        try be.endBatch(.present, &res, &diag);
        try std.testing.expect(be.surfaceKept(surface));

        const OffThread = struct {
            fn run(b: *Backend, h: u64) void {
                b.surfaceResetKept(h);
                b.setWindowState(h, abi.window_hidden);
            }
        };
        const t = try std.Thread.spawn(.{}, OffThread.run, .{ be, surface });
        t.join();
        try std.testing.expect(!be.surfaceKept(surface));
        try std.testing.expect(surf_ptr.swap_chain.?.dropped);

        // B9: disposeSurface must clear ReusableRenderPass and BindCache for surf.drawable_tex
        // even when last_dst_surface_handle == 0 (e.g., offscreen pass sampled drawable_tex).
        be.setWindowState(surface, 0);
        try be.beginBatch(&diag);
        const live_tex = try be.imageTexture(screen, &diag);
        try std.testing.expect(!live_tex.isNull());
        // Simulate reusable_rpd and BindCache holding surf.drawable_tex while offscreen is target.
        const cb = try be.encoderCommandBuffer(&diag);
        const tmp_rce = be.reusable_rpd.beginEncoder(cb, live_tex, .load, .{});
        try std.testing.expect(!tmp_rce.isNull());
        tmp_rce.endEncoding();
        be.cache.textures[0] = @intFromPtr(live_tex.id);
        be.last_dst_surface_handle = 0;

        try be.disposeSurface(surface);
        try std.testing.expect(be.reusable_rpd.last_tex == null);
        try std.testing.expectEqual(@as(usize, 0), be.cache.textures[0]);
        try be.endBatch(.end_frame, &res, &diag);
    }

    // --- Part B (B6): LayerSurface (no_iosurface) fullscreen late sync_present in deferred mode ---
    {
        const view = objc.send(*const fn (objc.Class, objc.Sel) callconv(.c) objc.Id)(view_class, rt.sels.new);
        if (view == null) return error.SkipZigTest;
        defer objc.release(view);

        var err_buf: [256]u8 = undefined;
        var diag = Diag.init(&err_buf, err_buf.len);
        const opts = std.mem.zeroInit(abi.DeviceOptions, .{
            .struct_size = @sizeOf(abi.DeviceOptions),
            .flags = abi.device_metal_no_iosurface,
            .main_thread_mode = @backingInt(abi.MainThreadMode.deferred),
        });
        var caps: abi.DriverCaps = undefined;
        const be = try Backend.init(gpa, &opts, &caps, &diag);
        defer be.deinit();

        const desc = std.mem.zeroInit(abi.SurfaceDesc, .{
            .struct_size = @sizeOf(abi.SurfaceDesc),
            .kind = @backingInt(abi.SurfaceKind.nsview),
            .handle1 = @as(u64, @intFromPtr(view)),
        });
        var surf_caps: abi.SurfaceCaps = undefined;
        const surface = try be.createSurface(&desc, &surf_caps, &diag);
        defer be.disposeSurface(surface) catch {};

        // Fullscreen opaque -> presentsWithTransaction = false, supportsUnderlay = false.
        be.setWindowState(surface, abi.window_fullscreen);
        try be.beginBatch(&diag);
        try std.testing.expect(!be.surfaceSupportsUnderlay(surface));
        try be.newScreenImage(1, surface, 32, 24, &diag);
        const screen = try be.images.get(1);
        const tex = try be.imageTexture(screen, &diag);
        // Late setOpaque(false) after beginBatch must NOT silently drop sync_present!
        be.surfaceSetOpaque(surface, false);
        var res: abi.SubmitResult = undefined;
        try be.endBatch(.present, &res, &diag);
        if (!tex.isNull()) {
            try std.testing.expect((res.flags & abi.result_needs_main_thread_present) != 0);
            const presented_h = try be.presentNextOnMainThread(true, &diag);
            try std.testing.expectEqual(surface, presented_h);
            const surf_ptr = be.getSurfacePtr(surface).?;
            try std.testing.expect(!surf_ptr.layer_surf.?.hasPendingOpaqueChange());
        }
        try be.disposeImage(1);
        try std.testing.expect(!be.isDeviceLost());
    }
}

test "render-pass linear readback handles RGBA8, A8, non-aligned widths, partial sub-rects, and gcBuffers (O1, real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    // 1. RGBA8 non-aligned 17x13 texture: full write + multi-region partial sub-rect reads (including 1x1 and 3x5).
    const rw = 17;
    const rh = 13;
    try be.newImage(1, rw, rh, 0, 0, .rgba8, false, &diag);
    var rgba_src: [rw * rh * 4]u8 = undefined;
    for (0..rh) |y| {
        for (0..rw) |x| {
            const idx = (y * rw + x) * 4;
            rgba_src[idx + 0] = @truncate(x * 13 + y * 3 + 1);
            rgba_src[idx + 1] = @truncate(y * 19 + x * 5 + 7);
            rgba_src[idx + 2] = @truncate(x * 7 ^ y * 11);
            rgba_src[idx + 3] = @truncate((x + y * rw) & 0xFF);
        }
    }
    try be.beginBatch(&diag);
    const rgba_write = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = rw, .y1 = rh },
        .payload_offset = 0,
        .payload_len = rgba_src.len,
    }};
    try be.writePixels(1, &rgba_write, &rgba_src, 0, &diag);
    var res: abi.SubmitResult = undefined;
    try be.endBatch(.end_frame, &res, &diag);

    var r_full: [rw * rh * 4]u8 = @splat(0);
    var r_1x1: [4]u8 = @splat(0);
    var r_3x5: [3 * 5 * 4]u8 = @splat(0);
    const rgba_reads = [_]abi.ReadRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = rw, .y1 = rh }, .dst = &r_full, .dst_len = r_full.len },
        .{ .rect = .{ .x0 = 11, .y0 = 7, .x1 = 12, .y1 = 8 }, .dst = &r_1x1, .dst_len = r_1x1.len },
        .{ .rect = .{ .x0 = 5, .y0 = 3, .x1 = 8, .y1 = 8 }, .dst = &r_3x5, .dst_len = r_3x5.len },
    };
    try be.readPixels(1, &rgba_reads, &diag);
    try std.testing.expectEqualSlices(u8, &rgba_src, &r_full);
    const off_1x1 = (7 * rw + 11) * 4;
    try std.testing.expectEqualSlices(u8, rgba_src[off_1x1 .. off_1x1 + 4], &r_1x1);
    for (0..5) |y| {
        const s_off = ((3 + y) * rw + 5) * 4;
        const d_off = y * 3 * 4;
        try std.testing.expectEqualSlices(u8, rgba_src[s_off .. s_off + 12], r_3x5[d_off .. d_off + 12]);
    }

    // readPixels must call gcBuffers() after GPU completion so the completed frame is reclaimed immediately.
    var st: abi.MemoryStats = undefined;
    be.memoryStats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_submissions);
    try std.testing.expectEqual(@as(u64, 0), st.in_flight_buffer_count);

    // 2. A8 (r8_unorm) non-aligned 19x15 texture covering all 256 alpha values 0..255 + 1x1 & 7x9 sub-rects.
    if (be.supports_a8) {
        const aw = 19;
        const ah = 15;
        try be.newImage(2, aw, ah, 0, 0, .a8, false, &diag);
        var a8_src: [aw * ah]u8 = undefined;
        for (&a8_src, 0..) |*p, i| p.* = @truncate(i);

        try be.beginBatch(&diag);
        const a8_write = [_]abi.PixelsRegion{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = aw, .y1 = ah },
            .payload_offset = 0,
            .payload_len = a8_src.len,
        }};
        try be.writePixels(2, &a8_write, &a8_src, 0, &diag);
        try be.endBatch(.end_frame, &res, &diag);

        var a_full: [aw * ah]u8 = @splat(0);
        var a_1x1: [1]u8 = @splat(0);
        var a_7x9: [7 * 9]u8 = @splat(0);
        const a8_reads = [_]abi.ReadRegion{
            .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = aw, .y1 = ah }, .dst = &a_full, .dst_len = a_full.len },
            .{ .rect = .{ .x0 = 13, .y0 = 11, .x1 = 14, .y1 = 12 }, .dst = &a_1x1, .dst_len = a_1x1.len },
            .{ .rect = .{ .x0 = 3, .y0 = 2, .x1 = 10, .y1 = 11 }, .dst = &a_7x9, .dst_len = a_7x9.len },
        };
        try be.readPixels(2, &a8_reads, &diag);
        try std.testing.expectEqualSlices(u8, &a8_src, &a_full);
        try std.testing.expectEqual(a8_src[11 * aw + 13], a_1x1[0]);
        for (0..9) |y| {
            const s_off = (2 + y) * aw + 3;
            const d_off = y * 7;
            try std.testing.expectEqualSlices(u8, a8_src[s_off .. s_off + 7], a_7x9[d_off .. d_off + 7]);
        }

        if (be.device.has_unified_memory) {
            try std.testing.expect(!be.tex_copy_pipelines[0].isNull()); // .rgba8_unorm
            try std.testing.expect(!be.tex_copy_pipelines[1].isNull()); // .r8_unorm
        }
    }
    try std.testing.expect(!be.isDeviceLost());
}

fn fillExternalTestIOSurface(
    surf: iosurface.IOSurfaceRef,
    w: usize,
    h: usize,
    pixel_format: u32,
    is_opaque: bool,
    want: []u8,
) !void {
    const px = iosurface.lock(surf) orelse return error.TestUnexpectedResult;
    defer iosurface.unlock(surf);
    const is_bgra = (pixel_format == iosurface.pixel_format_bgra);
    for (0..h) |y| {
        for (0..w) |x| {
            const b0: u8 = if (x == 0 and y == 0) 17 else @truncate(17 + x * 7 + y * 3);
            const b1: u8 = if (x == 0 and y == 0) 34 else @truncate(34 + x * 5 + y * 11);
            const b2: u8 = if (x == 0 and y == 0) 51 else @truncate(51 + x * 13 + y * 2);
            const b3: u8 = if ((x == 0 and y == 0) or (x == w - 1 and y == h - 1)) 0 else @truncate(x * 17 + y * 19);

            const s_off = y * px.stride + x * 4;
            px.base[s_off + 0] = b0;
            px.base[s_off + 1] = b1;
            px.base[s_off + 2] = b2;
            px.base[s_off + 3] = b3;

            const d_off = (y * w + x) * 4;
            if (is_bgra) {
                want[d_off + 0] = b2;
                want[d_off + 1] = b1;
                want[d_off + 2] = b0;
            } else {
                want[d_off + 0] = b0;
                want[d_off + 1] = b1;
                want[d_off + 2] = b2;
            }
            want[d_off + 3] = if (is_opaque) 0xFF else b3;
        }
    }
}

fn createMalformedTestIOSurface(width: u32, height: u32, pixel_format: u32, bpe: i32) iosurface.IOSurfaceRef {
    const f = iosurface.ensureLoaded() orelse return null;
    const dict = cf.createMutableDictionary() orelse return null;
    defer cf.release(dict);

    const kvs = [_]struct { key: cf.CFStringRef, val: i32 }{
        .{ .key = f.k_width, .val = @intCast(width) },
        .{ .key = f.k_height, .val = @intCast(height) },
        .{ .key = f.k_bytes_per_element, .val = bpe },
        .{ .key = f.k_pixel_format, .val = @bitCast(pixel_format) },
    };
    for (kvs) |kv| {
        const num = cf.createNumberI32(kv.val) orelse return null;
        cf.dictionarySetValue(dict, kv.key, num);
        cf.release(num);
    }
    return f.create(dict);
}

fn createExternalSampleTestShader(be: *Backend, shader_id: u32, diag: *Diag) Error!void {
    const vs_src =
        \\#include <metal_stdlib>
        \\using namespace metal;
        \\struct VIn {
        \\    float2 pos   [[attribute(0)]];
        \\    float2 tex   [[attribute(1)]];
        \\    float4 color [[attribute(2)]];
        \\    float4 custom [[attribute(3)]];
        \\};
        \\struct Internal {
        \\    float4 pad[14];
        \\    float4x4 projection;
        \\};
        \\struct VOut {
        \\    float4 pos [[position]];
        \\    float2 tex;
        \\};
        \\vertex VOut ggfx_ext_vs(VIn in [[stage_in]], constant Internal& u [[buffer(1)]]) {
        \\    VOut out;
        \\    out.pos = u.projection * float4(in.pos, 0.0f, 1.0f);
        \\    out.tex = in.tex;
        \\    return out;
        \\}
    ;
    const fs_src =
        \\#include <metal_stdlib>
        \\using namespace metal;
        \\struct VOut {
        \\    float4 pos [[position]];
        \\    float2 tex;
        \\};
        \\fragment float4 ggfx_ext_fs(VOut in [[stage_in]], texture2d<float> src0 [[texture(0)]]) {
        \\    return src0.read(uint2(in.tex));
        \\}
    ;
    const desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.msl),
        .texture_count = 1,
        .user_uniform_dwords = 0,
        .flags = 0,
        .reserved = 0,
        .vertex = .{
            .code = vs_src.ptr,
            .code_len = vs_src.len,
            .entry = "ggfx_ext_vs",
            .entry_len = "ggfx_ext_vs".len,
            .reserved = 0,
        },
        .fragment = .{
            .code = fs_src.ptr,
            .code_len = fs_src.len,
            .entry = "ggfx_ext_fs",
            .entry_len = "ggfx_ext_fs".len,
            .reserved = 0,
        },
    };
    try be.createShader(shader_id, &desc, diag);
}

fn makeOrthoInternalUniforms(w: u32, h: u32) [abi.internal_uniform_dwords]u32 {
    var u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const fw: f32 = @floatFromInt(w);
    const fh: f32 = @floatFromInt(h);
    // Projection matrix at dwords [56..72] mapping [0..w]x[0..h] to [-1..1]x[1..-1].
    u[56 + 0] = @bitCast(2.0 / fw);
    u[56 + 5] = @bitCast(-2.0 / fh);
    u[56 + 10] = @bitCast(@as(f32, 1.0));
    u[56 + 12] = @bitCast(@as(f32, -1.0));
    u[56 + 13] = @bitCast(@as(f32, 1.0));
    u[56 + 15] = @bitCast(@as(f32, 1.0));
    return u;
}

fn makeFullQuadVertices(w: u32, h: u32) [4 * 12]f32 {
    const fw: f32 = @floatFromInt(w);
    const fh: f32 = @floatFromInt(h);
    return .{
        0,  0,  0,  0,  1, 1, 1, 1, 0, 0, 0, 0,
        fw, 0,  fw, 0,  1, 1, 1, 1, 0, 0, 0, 0,
        0,  fh, 0,  fh, 1, 1, 1, 1, 0, 0, 0, 0,
        fw, fh, fw, fh, 1, 1, 1, 1, 0, 0, 0, 0,
    };
}

test "metalExternalInfo reports IOSurface capabilities (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    var info = std.mem.zeroes(abi.MetalExternalInfo);
    info.struct_size = @sizeOf(abi.MetalExternalInfo);
    be.metalExternalInfo(&info);
    try std.testing.expectEqual(@as(u32, 1), info.available);
    try std.testing.expectEqual(@as(u32, @intFromBool(be.supports_a8)), info.supports_opaque);
    try std.testing.expectEqual(@as(u32, 0), info.supports_shared_event);
    try std.testing.expectEqual(@as(u32, 2), info.format_count);
    try std.testing.expectEqual(iosurface.pixel_format_bgra, info.formats[0]);
    try std.testing.expectEqual(iosurface.pixel_format_rgba, info.formats[1]);
    // NV12 is told of by the flags, and never by the formats a caller of the single-plane import
    // reads.
    try std.testing.expectEqual(abi.external_nv12_flag_supported, info.nv12_flags);
    for (info.formats) |format| {
        try std.testing.expect(!iosurface.isNV12PixelFormat(format));
    }
    try std.testing.expect(!be.submitWouldWait());
}

test "importIOSurfaceImage 17x9 BGRA/RGBA and Opaque draw and readPixels parity (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const w: u32 = 17;
    const h: u32 = 9;
    try createExternalSampleTestShader(be, 1, &diag);
    try be.newImage(100, w, h, w, h, .rgba8, false, &diag);

    const formats = [_]u32{ iosurface.pixel_format_bgra, iosurface.pixel_format_rgba };
    const opaques = [_]bool{ false, true };
    var next_id: u32 = 10;

    for (formats) |pf| {
        for (opaques) |is_opaque| {
            if (is_opaque and !be.supports_a8) continue;

            const surf = iosurface.createWithFormat(w, h, pf, 1) orelse return error.TestUnexpectedResult;
            defer cf.release(surf);

            var want: [w * h * 4]u8 = undefined;
            try fillExternalTestIOSurface(surf, w, h, pf, is_opaque, &want);
            try std.testing.expect(!iosurface.isInUse(surf));

            const id = next_id;
            next_id += 1;
            const desc = abi.IOSurfaceDesc{
                .struct_size = @sizeOf(abi.IOSurfaceDesc),
                .flags = if (is_opaque) abi.external_image_flag_opaque else 0,
                .surface = @intFromPtr(surf),
            };
            var out_w: u32 = 0;
            var out_h: u32 = 0;
            try be.importIOSurfaceImage(id, &desc, id, &out_w, &out_h, &diag);
            try std.testing.expectEqual(w, out_w);
            try std.testing.expectEqual(h, out_h);
            try std.testing.expect(iosurface.isInUse(surf));

            // 1. Direct readPixels via both unified-memory render-pass AND forced blit + CPU fixup.
            for ([_]bool{ false, true }) |force_blit| {
                be.force_blit_readback_for_test = force_blit;
                var full: [w * h * 4]u8 = @splat(0);
                var corner: [4]u8 = @splat(0);
                var sub: [3 * 5 * 4]u8 = @splat(0);
                const reads = [_]abi.ReadRegion{
                    .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h }, .dst = &full, .dst_len = full.len },
                    .{ .rect = .{ .x0 = w - 1, .y0 = h - 1, .x1 = w, .y1 = h }, .dst = &corner, .dst_len = corner.len },
                    .{ .rect = .{ .x0 = 5, .y0 = 2, .x1 = 8, .y1 = 7 }, .dst = &sub, .dst_len = sub.len },
                };
                try be.readPixels(id, &reads, &diag);
                try std.testing.expectEqualSlices(u8, &want, &full);
                const br_off = ((h - 1) * w + (w - 1)) * 4;
                try std.testing.expectEqualSlices(u8, want[br_off .. br_off + 4], &corner);
                for (0..5) |y| {
                    const s_off = ((2 + y) * w + 5) * 4;
                    const d_off = y * 3 * 4;
                    try std.testing.expectEqualSlices(u8, want[s_off .. s_off + 12], sub[d_off .. d_off + 12]);
                }
            }
            be.force_blit_readback_for_test = false;

            // 2. Sample external image via drawTriangles into offscreen target 100 and read back.
            try be.beginBatch(&diag);
            const verts = makeFullQuadVertices(w, h);
            const idxs = [_]u32{ 0, 1, 2, 1, 3, 2 };
            try be.setVertices(&verts, &idxs, &diag);
            const internal = makeOrthoInternalUniforms(w, h);
            const regions = [_]abi.DrawRegion{.{
                .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
                .index_count = 6,
                .reserved = 0,
            }};
            const dc = replayer.DrawCall{
                .dst = 100,
                .srcs = .{ id, 0, 0, 0 },
                .shader = 1,
                .index_offset = 0,
                .blend = .{
                    .src_rgb = @backingInt(mtl.BlendFactor.one),
                    .src_a = @backingInt(mtl.BlendFactor.one),
                    .dst_rgb = @backingInt(mtl.BlendFactor.zero),
                    .dst_a = @backingInt(mtl.BlendFactor.zero),
                    .op_rgb = @backingInt(mtl.BlendOperation.add),
                    .op_a = @backingInt(mtl.BlendOperation.add),
                },
                .internal = &internal,
                .internal_version = id,
                .user = &.{},
                .user_version = 0,
                .regions = &regions,
            };
            try be.drawTriangles(&dc, &diag);
            var res: abi.SubmitResult = undefined;
            try be.endBatch(.end_frame, &res, &diag);

            var drawn: [w * h * 4]u8 = @splat(0);
            const dst_reads = [_]abi.ReadRegion{.{
                .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h },
                .dst = &drawn,
                .dst_len = drawn.len,
            }};
            try be.readPixels(100, &dst_reads, &diag);
            try std.testing.expectEqualSlices(u8, &want, &drawn);

            try be.disposeImage(id);
            var toks: [4]u64 = undefined;
            var got_tok: u64 = 0;
            var waited: usize = 0;
            while (waited < 200) : (waited += 1) {
                const n = try be.pollRetiredExternalImages(&toks, &diag);
                if (n > 0) {
                    try std.testing.expectEqual(@as(u32, 1), n);
                    got_tok = toks[0];
                    break;
                }
                time.sleepNs(2 * std.time.ns_per_ms);
            }
            try std.testing.expectEqual(@as(u64, id), got_tok);
            try std.testing.expect(!iosurface.isInUse(surf));
        }
    }
    try std.testing.expect(!be.isDeviceLost());
}

test "importIOSurfaceImage rejects malformed surfaces without SIGABRT (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    var w: u32 = 99;
    var h: u32 = 88;

    // 1. surface == 0 -> InvalidArgument
    const zero_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = 0 };
    try std.testing.expectError(error.InvalidArgument, be.importIOSurfaceImage(1, &zero_desc, 1, &w, &h, &diag));

    // 2. Valid non-IOSurface CFType (CFStringRef) -> InvalidArgument
    const cf_str = cf.colorSpaceName(1) orelse return error.TestUnexpectedResult;
    const str_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(cf_str) };
    try std.testing.expectError(error.InvalidArgument, be.importIOSurfaceImage(1, &str_desc, 1, &w, &h, &diag));

    // 3. Mismatched BytesPerElement=1 with 'BGRA' (would SIGABRT inside Metal if unvalidated!) -> InvalidArgument
    const bad_bpe = createMalformedTestIOSurface(64, 64, iosurface.pixel_format_bgra, 1) orelse return error.TestUnexpectedResult;
    defer cf.release(bad_bpe);
    const bad_bpe_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(bad_bpe) };
    try std.testing.expectError(error.InvalidArgument, be.importIOSurfaceImage(1, &bad_bpe_desc, 1, &w, &h, &diag));
    try std.testing.expect(!iosurface.isInUse(bad_bpe));

    // 4. Unsupported pixel format ('ARGB' = 0x41524742) -> Unsupported
    const bad_pf = createMalformedTestIOSurface(16, 16, 0x41524742, 4) orelse return error.TestUnexpectedResult;
    defer cf.release(bad_pf);
    const bad_pf_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(bad_pf) };
    try std.testing.expectError(error.Unsupported, be.importIOSurfaceImage(1, &bad_pf_desc, 1, &w, &h, &diag));
    try std.testing.expect(!iosurface.isInUse(bad_pf));

    // 5. shared_event != 0 -> Unsupported
    const good = iosurface.createBGRA(16, 16, 1) orelse return error.TestUnexpectedResult;
    defer cf.release(good);
    const ev_desc = abi.IOSurfaceDesc{
        .struct_size = @sizeOf(abi.IOSurfaceDesc),
        .flags = 0,
        .surface = @intFromPtr(good),
        .shared_event = 1,
    };
    try std.testing.expectError(error.Unsupported, be.importIOSurfaceImage(1, &ev_desc, 1, &w, &h, &diag));
    try std.testing.expect(!iosurface.isInUse(good));

    // 6. Duplicate ID -> DuplicateHandle, leaving surface unpinned and dims unchanged.
    const good_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(good) };
    try be.importIOSurfaceImage(1, &good_desc, 7, &w, &h, &diag);
    try std.testing.expectEqual(@as(u32, 16), w);
    try std.testing.expectEqual(@as(u32, 16), h);
    try std.testing.expectError(error.DuplicateHandle, be.importIOSurfaceImage(1, &good_desc, 8, &w, &h, &diag));
    try be.disposeImage(1);
    var toks: [4]u64 = undefined;
    try std.testing.expectEqual(@as(u32, 1), try be.pollRetiredExternalImages(&toks, &diag));
    try std.testing.expectEqual(@as(u64, 7), toks[0]);
    try std.testing.expect(!iosurface.isInUse(good));
}

test "external IOSurface epoch 0 draw, Pass 1 refusal, token cap draining, and deinit cleanup (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    var be_deinited = false;
    defer if (!be_deinited) be.deinit();

    const w: u32 = 17;
    const h: u32 = 9;
    try createExternalSampleTestShader(be, 1, &diag);
    try be.newImage(2, w, h, w, h, .rgba8, false, &diag);

    const surf0 = iosurface.createBGRA(w, h, 1) orelse return error.TestUnexpectedResult;
    defer cf.release(surf0);

    const desc0 = abi.IOSurfaceDesc{
        .struct_size = @sizeOf(abi.IOSurfaceDesc),
        .flags = 0,
        .surface = @intFromPtr(surf0),
    };
    var out_w: u32 = 0;
    var out_h: u32 = 0;
    try be.importIOSurfaceImage(1, &desc0, 0xCAFE, &out_w, &out_h, &diag);
    try std.testing.expect(iosurface.isInUse(surf0));

    // imageMeta reports is_external == true so replayer Pass 1 refuses WRITE_PIXELS and draw dst.
    const meta = be.imageMeta(1) orelse return error.TestUnexpectedResult;
    try std.testing.expect(meta.is_external);
    try std.testing.expectEqual(w, meta.internal_width);
    try std.testing.expectEqual(h, meta.internal_height);

    // Pass 1 refusal via replayer.validateBatch for WRITE_PIXELS on external image.
    {
        var cmd_buf: [256]u8 align(8) = @splat(0);
        const rec_size = @sizeOf(abi.CmdWritePixels) + @sizeOf(abi.PixelsRegion);
        const cmd: *abi.CmdWritePixels = @ptrCast(@alignCast(&cmd_buf[0]));
        cmd.* = .{
            .hdr = .{ .op = @backingInt(abi.Op.write_pixels), .flags = 0, .size = rec_size, .aux = 0 },
            .image_id = 1,
            .count = 1,
        };
        const reg: *abi.PixelsRegion = @ptrCast(@alignCast(&cmd_buf[@sizeOf(abi.CmdWritePixels)]));
        reg.* = .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 1, .y1 = 1 }, .payload_offset = 0, .payload_len = 4 };
        var payload: [4]u8 align(16) = .{ 1, 2, 3, 4 };
        var batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = &cmd_buf,
            .cmds_len = rec_size,
            .payload = &payload,
            .payload_len = payload.len,
            .sequence = 1,
        };
        try std.testing.expectError(error.InvalidArgument, replayer.validateBatch(gpa, be, &batch, null, &diag));
    }

    // Pass 1 refusal via replayer.validateBatch for DRAW_TRIANGLES targeting external image.
    {
        var cmd_buf: [512]u8 align(8) = @splat(0);
        const rec_size = @sizeOf(abi.CmdDrawTriangles) + @sizeOf(abi.DrawRegion);
        const cmd: *abi.CmdDrawTriangles = @ptrCast(@alignCast(&cmd_buf[0]));
        cmd.* = std.mem.zeroInit(abi.CmdDrawTriangles, .{
            .hdr = .{ .op = @backingInt(abi.Op.draw_triangles), .flags = 0, .size = rec_size, .aux = 0 },
            .dst_id = 1,
            .shader_id = 1,
            .region_count = 1,
            .internal_version = 1,
            .internal_offset = 0,
        });
        const reg: *abi.DrawRegion = @ptrCast(@alignCast(&cmd_buf[@sizeOf(abi.CmdDrawTriangles)]));
        reg.* = .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h }, .index_count = 0, .reserved = 0 };
        var payload: [abi.internal_uniform_bytes]u8 align(16) = @splat(0);
        var batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = &cmd_buf,
            .cmds_len = rec_size,
            .payload = &payload,
            .payload_len = payload.len,
            .sequence = 2,
        };
        try std.testing.expectError(error.InvalidArgument, replayer.validateBatch(gpa, be, &batch, null, &diag));
    }

    // Backend-level guards refuse direct writePixels and drawTriangles(dst=external).
    {
        const wreg = [_]abi.PixelsRegion{.{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 1, .y1 = 1 }, .payload_offset = 0, .payload_len = 4 }};
        const wpay = [_]u8{ 1, 2, 3, 4 };
        try std.testing.expectError(error.InvalidArgument, be.writePixels(1, &wreg, &wpay, 0, &diag));
    }

    // Epoch 0 first-submit draw + immediate dispose BEFORE endBatch: must NOT retire while CB 0 is open!
    try std.testing.expectEqual(@as(u64, 0), be.ring.currentEpoch());
    try be.beginBatch(&diag);
    const verts = makeFullQuadVertices(w, h);
    const idxs = [_]u32{ 0, 1, 2, 1, 3, 2 };
    try be.setVertices(&verts, &idxs, &diag);
    const internal = makeOrthoInternalUniforms(w, h);
    const regions = [_]abi.DrawRegion{.{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h }, .index_count = 6, .reserved = 0 }};
    const bad_dst_dc = replayer.DrawCall{
        .dst = 1,
        .srcs = .{ 2, 0, 0, 0 },
        .shader = 1,
        .index_offset = 0,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 },
        .internal = &internal,
        .internal_version = 1,
        .user = &.{},
        .user_version = 0,
        .regions = &regions,
    };
    try std.testing.expectError(error.InvalidArgument, be.drawTriangles(&bad_dst_dc, &diag));

    const dc = replayer.DrawCall{
        .dst = 2,
        .srcs = .{ 1, 0, 0, 0 },
        .shader = 1,
        .index_offset = 0,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 },
        .internal = &internal,
        .internal_version = 1,
        .user = &.{},
        .user_version = 0,
        .regions = &regions,
    };
    try be.drawTriangles(&dc, &diag);
    try std.testing.expectEqual(@as(?u64, 0), (try be.images.get(1)).ext_backing.?.max_used_epoch);
    try be.disposeImage(1);

    // Still inside uncommitted epoch 0: poll must return 0 and surface must stay in use!
    var toks: [8]u64 = undefined;
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
    try std.testing.expect(iosurface.isInUse(surf0));

    var res: abi.SubmitResult = undefined;
    try be.endBatch(.intermediate, &res, &diag);

    // Wait for GPU completion via pollRetiredExternalImages without ending the frame.
    var got_cafe = false;
    var waited: usize = 0;
    while (waited < 300) : (waited += 1) {
        const n = try be.pollRetiredExternalImages(&toks, &diag);
        if (n > 0) {
            try std.testing.expectEqual(@as(u32, 1), n);
            try std.testing.expectEqual(@as(u64, 0xCAFE), toks[0]);
            got_cafe = true;
            break;
        }
        time.sleepNs(2 * std.time.ns_per_ms);
    }
    try std.testing.expect(got_cafe);
    try std.testing.expect(!iosurface.isInUse(surf0));

    // Verify 2-level capacity invariant with >64 imports + cap=0 / cap=1 draining + token=0 release.
    const bulk_count = 70;
    var bulk_surfs: [bulk_count]iosurface.IOSurfaceRef = undefined;
    for (0..bulk_count) |i| {
        bulk_surfs[i] = iosurface.createBGRA(4, 4, 1) orelse return error.TestUnexpectedResult;
    }
    defer for (bulk_surfs) |s| cf.release(s);

    for (0..bulk_count) |i| {
        const d = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(bulk_surfs[i]) };
        const id: u32 = @intCast(200 + i);
        // Make i == 0 a token-0 image to test zero-token reclamation too.
        const tok: u64 = if (i == 0) 0 else @as(u64, 1000 + i);
        try be.importIOSurfaceImage(id, &d, tok, &out_w, &out_h, &diag);
    }
    for (0..bulk_count) |i| {
        try be.disposeImage(@intCast(200 + i));
    }
    // cap == 0 must not lose any tokens and token-0 surface must already be released.
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&.{}, &diag));
    try std.testing.expect(!iosurface.isInUse(bulk_surfs[0]));

    var drained: usize = 0;
    var single: [1]u64 = undefined;
    while (try be.pollRetiredExternalImages(&single, &diag) == 1) {
        drained += 1;
    }
    try std.testing.expectEqual(@as(usize, bulk_count - 1), drained);
    for (bulk_surfs) |s| {
        try std.testing.expect(!iosurface.isInUse(s));
    }

    // Verify deinit releases both a live external image and an unpolled deferred external image cleanly.
    const surf_live = iosurface.createBGRA(8, 8, 1) orelse return error.TestUnexpectedResult;
    defer cf.release(surf_live);
    const surf_def = iosurface.createBGRA(8, 8, 1) orelse return error.TestUnexpectedResult;
    defer cf.release(surf_def);

    const d_live = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf_live) };
    const d_def = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf_def) };
    try be.importIOSurfaceImage(500, &d_live, 500, &out_w, &out_h, &diag);
    try be.importIOSurfaceImage(501, &d_def, 501, &out_w, &out_h, &diag);

    try be.beginBatch(&diag);
    try be.setVertices(&verts, &idxs, &diag);
    const dc_def = replayer.DrawCall{
        .dst = 2,
        .srcs = .{ 501, 0, 0, 0 },
        .shader = 1,
        .index_offset = 0,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 },
        .internal = &internal,
        .internal_version = 2,
        .user = &.{},
        .user_version = 0,
        .regions = &regions,
    };
    try be.drawTriangles(&dc_def, &diag);
    try be.disposeImage(501);
    // Leave 500 live and 501 deferred on an uncommitted CB, then call deinit()!
    be.deinit();
    be_deinited = true;

    try std.testing.expect(!iosurface.isInUse(surf_live));
    try std.testing.expect(!iosurface.isInUse(surf_def));
}

test "instanced multi-region writePixels with uchar4, non-PoT bounds, >128 regions, and out-of-order shared offsets (O2/O5, real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    // 1. Non-PoT 17x13 RGBA8 texture: fill with sentinel 0xAA, then upload 3 disjoint regions
    //    (with row_pitch_align = 64) in one instanced draw; verify zero stray pixels outside regions.
    const nw = 17;
    const nh = 13;
    try be.newImage(1, nw, nh, 0, 0, .rgba8, false, &diag);
    var expected_npot: [nw * nh * 4]u8 = @splat(0xAA);
    try be.beginBatch(&diag);
    const init_reg = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = nw, .y1 = nh },
        .payload_offset = 0,
        .payload_len = expected_npot.len,
    }};
    try be.writePixels(1, &init_reg, &expected_npot, 0, &diag);

    // Build 3 pitched regions (row_pitch_align = 64): (1,1)-(4,3), (7,5)-(12,8), (14,10)-(17,13).
    const specs = [_]abi.Rect{
        .{ .x0 = 1, .y0 = 1, .x1 = 4, .y1 = 3 },
        .{ .x0 = 7, .y0 = 5, .x1 = 12, .y1 = 8 },
        .{ .x0 = 14, .y0 = 10, .x1 = 17, .y1 = 13 },
    };
    var pitched_payload = std.ArrayList(u8).empty;
    defer pitched_payload.deinit(gpa);
    var pitched_regs: [specs.len]abi.PixelsRegion = undefined;
    for (specs, 0..) |rect, si| {
        const dx: usize = @intCast(rect.x1 - rect.x0);
        const dy: usize = @intCast(rect.y1 - rect.y0);
        const pitch: usize = @intCast(pixel_regions.rowPitch(@intCast(dx), 4, 64));
        const len: usize = @intCast(pixel_regions.expectedPayloadLen(@intCast(dx), @intCast(dy), 4, 64));
        const off = buffers.alignUploadOffset(pitched_payload.items.len);
        try pitched_payload.resize(gpa, off + len);
        @memset(pitched_payload.items[off .. off + len], 0x55);
        for (0..dy) |y| {
            for (0..dx) |x| {
                const px = [4]u8{
                    @truncate(si * 70 + x * 11 + 3),
                    @truncate(si * 50 + y * 17 + 9),
                    @truncate((x ^ y) * 23 + si),
                    0xFE,
                };
                const p_off = off + y * pitch + x * 4;
                @memcpy(pitched_payload.items[p_off .. p_off + 4], &px);
                const e_off = ((@as(usize, @intCast(rect.y0)) + y) * nw + (@as(usize, @intCast(rect.x0)) + x)) * 4;
                @memcpy(expected_npot[e_off .. e_off + 4], &px);
            }
        }
        pitched_regs[si] = .{
            .rect = rect,
            .payload_offset = @intCast(off),
            .payload_len = @intCast(len),
        };
    }
    try be.writePixels(1, &pitched_regs, pitched_payload.items, 64, &diag);
    var res: abi.SubmitResult = undefined;
    try be.endBatch(.end_frame, &res, &diag);

    var got_npot: [nw * nh * 4]u8 = @splat(0);
    const read_npot = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = nw, .y1 = nh },
        .dst = &got_npot,
        .dst_len = got_npot.len,
    }};
    try be.readPixels(1, &read_npot, &diag);
    try std.testing.expectEqualSlices(u8, &expected_npot, &got_npot);

    // 2. >128 regions (160 disjoint 2x2 regions on 64x32 RGBA8 -> 2 instanced chunks: 128 + 32).
    const gw = 64;
    const gh = 32;
    try be.newImage(2, gw, gh, 0, 0, .rgba8, false, &diag);
    var expected_grid: [gw * gh * 4]u8 = @splat(0x11);
    const n_regs = 160;
    var grid_regs: [n_regs]abi.PixelsRegion = undefined;
    var grid_payload: [n_regs * 16]u8 = undefined; // 2x2 * 4B = 16B per region (already 16B aligned)

    for (0..n_regs) |ri| {
        const gx = (ri % 32) * 2;
        const gy = (ri / 32) * 2;
        const off = ri * 16;
        for (0..2) |dy| {
            for (0..2) |dx| {
                const px = [4]u8{
                    @truncate(ri),
                    @truncate(ri *% 3 +% dx),
                    @truncate(ri *% 7 +% dy),
                    @truncate(255 - ri),
                };
                const p_off = off + (dy * 2 + dx) * 4;
                @memcpy(grid_payload[p_off .. p_off + 4], &px);
                const e_off = ((gy + dy) * gw + (gx + dx)) * 4;
                @memcpy(expected_grid[e_off .. e_off + 4], &px);
            }
        }
        grid_regs[ri] = .{
            .rect = .{ .x0 = @intCast(gx), .y0 = @intCast(gy), .x1 = @intCast(gx + 2), .y1 = @intCast(gy + 2) },
            .payload_offset = @intCast(off),
            .payload_len = 16,
        };
    }

    try be.beginBatch(&diag);
    const fill_grid = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = gw, .y1 = gh },
        .payload_offset = 0,
        .payload_len = gw * gh * 4,
    }};
    var init_grid: [gw * gh * 4]u8 = @splat(0x11);
    try be.writePixels(2, &fill_grid, &init_grid, 0, &diag);
    try be.writePixels(2, &grid_regs, &grid_payload, 0, &diag);
    try be.endBatch(.end_frame, &res, &diag);

    var got_grid: [gw * gh * 4]u8 = @splat(0);
    const read_grid = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = gw, .y1 = gh },
        .dst = &got_grid,
        .dst_len = got_grid.len,
    }};
    try be.readPixels(2, &read_grid, &diag);
    try std.testing.expectEqualSlices(u8, &expected_grid, &got_grid);

    // 3. Out-of-order payload_offset in shared upload arena (descending offsets force chunk split without underflow).
    var arena: abi.UploadArena = undefined;
    try be.acquireUploadArena(4096, &arena, &diag);
    const shared_slice = arena.ptr.?[0..256];
    const color_a = [4]u8{ 0x10, 0x20, 0x30, 0x40 };
    const color_b = [4]u8{ 0x90, 0xA0, 0xB0, 0xC0 };
    for (0..4) |p| {
        @memcpy(shared_slice[p * 4 .. p * 4 + 4], &color_b); // offset 0
        @memcpy(shared_slice[64 + p * 4 .. 64 + p * 4 + 4], &color_a); // offset 64
    }
    try be.newImage(3, 8, 4, 0, 0, .rgba8, false, &diag);
    try be.beginBatch(&diag);
    const ooo_regs = [_]abi.PixelsRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 }, .payload_offset = 64, .payload_len = 16 },
        .{ .rect = .{ .x0 = 4, .y0 = 0, .x1 = 6, .y1 = 2 }, .payload_offset = 0, .payload_len = 16 },
    };
    try be.writePixels(3, &ooo_regs, shared_slice, 0, &diag);
    try be.endBatch(.end_frame, &res, &diag);

    var got_a: [16]u8 = @splat(0);
    var got_b: [16]u8 = @splat(0);
    const ooo_reads = [_]abi.ReadRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 }, .dst = &got_a, .dst_len = got_a.len },
        .{ .rect = .{ .x0 = 4, .y0 = 0, .x1 = 6, .y1 = 2 }, .dst = &got_b, .dst_len = got_b.len },
    };
    try be.readPixels(3, &ooo_reads, &diag);
    try std.testing.expectEqualSlices(u8, shared_slice[64..80], &got_a);
    try std.testing.expectEqualSlices(u8, shared_slice[0..16], &got_b);
    try std.testing.expect(!be.isDeviceLost());
}

test "BlendCopy pipeline disables blending and overwrites destination bit-identically (O3, real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    const vs_src =
        \\#include <metal_stdlib>
        \\using namespace metal;
        \\struct VIn {
        \\    float2 pos   [[attribute(0)]];
        \\    float2 uv    [[attribute(1)]];
        \\    float4 color [[attribute(2)]];
        \\    float4 cust  [[attribute(3)]];
        \\};
        \\struct VOut {
        \\    float4 pos   [[position]];
        \\    float4 color [[user(loc0)]];
        \\};
        \\vertex VOut test_vs(VIn in [[stage_in]]) {
        \\    VOut out;
        \\    out.pos = float4(in.pos, 0.0f, 1.0f);
        \\    out.color = in.color;
        \\    return out;
        \\}
    ;
    const fs_src =
        \\#include <metal_stdlib>
        \\using namespace metal;
        \\struct VOut {
        \\    float4 pos   [[position]];
        \\    float4 color [[user(loc0)]];
        \\};
        \\fragment float4 test_fs(VOut in [[stage_in]]) {
        \\    return in.color;
        \\}
    ;

    const sh_desc = std.mem.zeroInit(abi.ShaderDesc, .{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.msl),
        .flags = 0,
        .texture_count = 0,
        .user_uniform_dwords = 0,
        .vertex = std.mem.zeroInit(abi.ShaderStage, .{
            .code = vs_src.ptr,
            .code_len = vs_src.len,
            .entry = "test_vs",
            .entry_len = "test_vs".len,
        }),
        .fragment = std.mem.zeroInit(abi.ShaderStage, .{
            .code = fs_src.ptr,
            .code_len = fs_src.len,
            .entry = "test_fs",
            .entry_len = "test_fs".len,
        }),
    });
    try be.createShader(1, &sh_desc, &diag);
    try be.newImage(1, 4, 4, 0, 0, .rgba8, false, &diag);

    // Pre-fill dst with opaque (200, 150, 100, 255).
    var init_px: [4 * 4 * 4]u8 = undefined;
    for (0..16) |p| {
        init_px[p * 4 + 0] = 200;
        init_px[p * 4 + 1] = 150;
        init_px[p * 4 + 2] = 100;
        init_px[p * 4 + 3] = 255;
    }

    // Fullscreen quad with zero-alpha color (10/255, 20/255, 30/255, 0) drawn with BlendCopy.
    const r: f32 = 10.0 / 255.0;
    const g: f32 = 20.0 / 255.0;
    const b: f32 = 30.0 / 255.0;
    const a: f32 = 0.0;
    const verts = [_]f32{
        -1, -1, 0, 0, r, g, b, a, 0, 0, 0, 0,
        1,  -1, 0, 0, r, g, b, a, 0, 0, 0, 0,
        -1, 1,  0, 0, r, g, b, a, 0, 0, 0, 0,
        1,  1,  0, 0, r, g, b, a, 0, 0, 0, 0,
    };
    const idxs = [_]u32{ 0, 1, 2, 2, 1, 3 };
    const internal: [abi.internal_uniform_dwords]u32 = @splat(0);
    const draw_regs = [_]abi.DrawRegion{std.mem.zeroInit(abi.DrawRegion, .{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
        .index_count = 6,
    })};
    const dc = replayer.DrawCall{
        .dst = 1,
        .srcs = .{ 0, 0, 0, 0 },
        .shader = 1,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 },
        .render_state = std.mem.zeroes(abi.RenderState),
        .index_offset = 0,
        .internal = &internal,
        .user = &.{},
        .internal_version = 1,
        .user_version = 0,
        .regions = &draw_regs,
    };

    try be.beginBatch(&diag);
    const fill_reg = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
        .payload_offset = 0,
        .payload_len = init_px.len,
    }};
    try be.writePixels(1, &fill_reg, &init_px, 0, &diag);
    try be.setVertices(&verts, &idxs, &diag);
    try be.drawTriangles(&dc, &diag);
    var res: abi.SubmitResult = undefined;
    try be.endBatch(.end_frame, &res, &diag);

    var got: [4 * 4 * 4]u8 = @splat(0xFF);
    const read_reg = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
        .dst = &got,
        .dst_len = got.len,
    }};
    try be.readPixels(1, &read_reg, &diag);
    for (0..16) |p| {
        try std.testing.expectEqual(@as(u8, 10), got[p * 4 + 0]);
        try std.testing.expectEqual(@as(u8, 20), got[p * 4 + 1]);
        try std.testing.expectEqual(@as(u8, 30), got[p * 4 + 2]);
        try std.testing.expectEqual(@as(u8, 0), got[p * 4 + 3]);
    }
    try std.testing.expect(!be.isDeviceLost());
}

test "NoFlush methods report need_flush so Backend flushes outside surfaces_lock (O6, real Metal)" {
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    const dynlib_mod = @import("../dynlib.zig");
    _ = dynlib_mod.DynLib.openZ("/System/Library/Frameworks/AppKit.framework/AppKit") catch return error.SkipZigTest;
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const dev = mtl.createSystemDefaultDevice() orelse return error.SkipZigTest;
    defer dev.release();

    var surf = Surface{ .handle = 99 };
    defer surf.deinit(std.testing.allocator);
    surf.swap_chain = swapchain.SwapChain.create(dev, 1, false) orelse return error.SkipZigTest;

    // Quiescent hide returns need_flush = true; repeated hide returns false.
    const flushed1 = surf.setWindowStateNoFlush(abi.window_hidden);
    try std.testing.expect(flushed1);
    ca.Transaction.flush();
    try std.testing.expect(!surf.setWindowStateNoFlush(abi.window_hidden));

    // Mid-frame hide returns need_flush = false (deferred), then endFrameAndDropIfHiddenNoFlush returns true.
    try std.testing.expect(!surf.setWindowStateNoFlush(0));
    surf.beginFrame();
    try std.testing.expect(!surf.setWindowStateNoFlush(abi.window_hidden));
    const flushed2 = surf.endFrameAndDropIfHiddenNoFlush(true);
    try std.testing.expect(flushed2);
    ca.Transaction.flush();

    // SwapChain.setMotionLayersNoFlush returns false when not on screen, true when on screen + now=true.
    const sc = &(surf.swap_chain.?);
    try std.testing.expect(!try sc.setMotionLayersNoFlush(std.testing.allocator, &.{}, true));
    const acq = sc.acquire(8, 8);
    try std.testing.expect(!acq.tex.isNull());
    const tok = sc.beginPresent() orelse return error.TestUnexpectedResult;
    sc.finishShow(tok);
    try std.testing.expect(!try sc.setMotionLayersNoFlush(std.testing.allocator, &.{}, false));
    const motion_flushed = try sc.setMotionLayersNoFlush(std.testing.allocator, &.{}, true);
    try std.testing.expect(motion_flushed);
    ca.Transaction.flush();
}

/// What the tests of planar surfaces call in IOSurface and Core Foundation besides what the
/// backend itself loads.
const PlanarTestSyms = struct {
    const CFArrayCreateFn = *const fn (cf.CFAllocatorRef, [*]const ?*const anyopaque, isize, ?*const anyopaque) callconv(.c) ?*anyopaque;
    const CFStringCreateWithCStringFn = *const fn (cf.CFAllocatorRef, [*:0]const u8, u32) callconv(.c) cf.CFStringRef;

    k_plane_info: cf.CFStringRef,
    k_plane_width: cf.CFStringRef,
    k_plane_height: cf.CFStringRef,
    k_plane_bytes_per_element: cf.CFStringRef,
    k_plane_bytes_per_row: cf.CFStringRef,
    k_plane_offset: cf.CFStringRef,
    k_plane_size: cf.CFStringRef,
    k_alloc_size: cf.CFStringRef,
    array_create: CFArrayCreateFn,
    array_callbacks: *const anyopaque,
    string_create: CFStringCreateWithCStringFn,

    fn load() ?PlanarTestSyms {
        // The libraries stay open: these are copies of their handles, to look symbols up with.
        var lib_io = (iosurface.ensureLoaded() orelse return null).lib_iosurface;
        var lib_cf = (cf.ensureLoaded() orelse return null).lib_cf;
        return .{
            .k_plane_info = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfacePlaneInfo") orelse return null).*,
            .k_plane_width = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfacePlaneWidth") orelse return null).*,
            .k_plane_height = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfacePlaneHeight") orelse return null).*,
            .k_plane_bytes_per_element = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfacePlaneBytesPerElement") orelse return null).*,
            .k_plane_bytes_per_row = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfacePlaneBytesPerRow") orelse return null).*,
            .k_plane_offset = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfacePlaneOffset") orelse return null).*,
            .k_plane_size = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfacePlaneSize") orelse return null).*,
            .k_alloc_size = (lib_io.lookup(*const cf.CFStringRef, "kIOSurfaceAllocSize") orelse return null).*,
            .array_create = lib_cf.lookup(CFArrayCreateFn, "CFArrayCreate") orelse return null,
            .array_callbacks = lib_cf.lookup(*const anyopaque, "kCFTypeArrayCallBacks") orelse return null,
            .string_create = lib_cf.lookup(CFStringCreateWithCStringFn, "CFStringCreateWithCString") orelse return null,
        };
    }
};

/// One plane of a test surface. A zero `bpr` or `size` is left to IOSurface.
const TestPlane = struct {
    w: u32,
    h: u32,
    bpe: u32,
    bpr: u32 = 0,
    offset: u32 = 0,
    size: u32 = 0,
};

/// A test surface with planes. A zero `alloc_size` is left to IOSurface.
const TestPlanarSpec = struct {
    pf: u32,
    w: u32,
    h: u32,
    planes: [3]TestPlane = undefined,
    plane_count: usize = 0,
    alloc_size: u32 = 0,
};

/// The layout of a `w` x `h` NV12 surface of pixel format `pf` as a decoder gives it: a chroma
/// plane of half the size, rounded up, and rows padded to 64 bytes.
fn nv12TestSpec(pf: u32, w: u32, h: u32) TestPlanarSpec {
    const uv_w = (w + 1) / 2;
    const uv_h = (h + 1) / 2;
    const y_bpr = (w + 63) & ~@as(u32, 63);
    const uv_bpr = (uv_w * 2 + 63) & ~@as(u32, 63);
    var spec: TestPlanarSpec = .{ .pf = pf, .w = w, .h = h, .plane_count = 2, .alloc_size = y_bpr * h + uv_bpr * uv_h };
    spec.planes[0] = .{ .w = w, .h = h, .bpe = 1, .bpr = y_bpr, .offset = 0, .size = y_bpr * h };
    spec.planes[1] = .{ .w = uv_w, .h = uv_h, .bpe = 2, .bpr = uv_bpr, .offset = y_bpr * h, .size = uv_bpr * uv_h };
    return spec;
}

/// Makes the surface of `spec`. The caller owns the result (+1), which is null if IOSurface
/// refuses the layout.
fn createPlanarTestIOSurface(spec: TestPlanarSpec) iosurface.IOSurfaceRef {
    const f = iosurface.ensureLoaded() orelse return null;
    const syms = PlanarTestSyms.load() orelse return null;

    const set = struct {
        fn number(dict: cf.CFMutableDictionaryRef, key: cf.CFStringRef, value: u32) void {
            const num = cf.createNumberI32(@bitCast(value)) orelse return;
            cf.dictionarySetValue(dict, key, num);
            cf.release(num);
        }
    }.number;

    var plane_dicts: [3]?*const anyopaque = @splat(null);
    defer for (plane_dicts) |d| cf.release(@constCast(d));
    for (spec.planes[0..spec.plane_count], 0..) |p, i| {
        const d = cf.createMutableDictionary() orelse return null;
        plane_dicts[i] = d;
        set(d, syms.k_plane_width, p.w);
        set(d, syms.k_plane_height, p.h);
        set(d, syms.k_plane_bytes_per_element, p.bpe);
        if (p.bpr != 0) set(d, syms.k_plane_bytes_per_row, p.bpr);
        if (p.size != 0) {
            set(d, syms.k_plane_offset, p.offset);
            set(d, syms.k_plane_size, p.size);
        }
    }

    const dict = cf.createMutableDictionary() orelse return null;
    defer cf.release(dict);
    set(dict, f.k_width, spec.w);
    set(dict, f.k_height, spec.h);
    set(dict, f.k_pixel_format, spec.pf);
    if (spec.alloc_size != 0) set(dict, syms.k_alloc_size, spec.alloc_size);
    if (spec.plane_count > 0) {
        const arr = syms.array_create(null, &plane_dicts, @intCast(spec.plane_count), syms.array_callbacks) orelse return null;
        defer cf.release(arr);
        cf.dictionarySetValue(dict, syms.k_plane_info, arr);
    }
    return f.create(dict);
}

/// The Y sample at (x, y) of the pattern `fillNV12TestIOSurface` writes. No two neighbors are
/// alike, on either axis.
fn nv12TestY(x: usize, y: usize) u8 {
    return @intCast(16 + (x * 7 + y * 13) % 220);
}

/// The Cb and Cr samples at (x, y) of the chroma plane of that pattern.
fn nv12TestCbCr(x: usize, y: usize) [2]u8 {
    return .{ @intCast(16 + (x * 29 + y * 5) % 225), @intCast(240 - (x * 3 + y * 31) % 225) };
}

/// Writes the test pattern into the planes of the `w` x `h` NV12 surface `surf`, 0xEE into the
/// padding of every row, which nothing may show, and into `want` what `createNV12PlanesTestShader`
/// draws of the surface: (Y, Cb, Cr, 255) for every pixel.
fn fillNV12TestIOSurface(surf: iosurface.IOSurfaceRef, w: usize, h: usize, want: []u8) !void {
    const f = iosurface.ensureLoaded() orelse return error.TestUnexpectedResult;
    if (f.lock(surf, 0, null) != 0) return error.TestUnexpectedResult;
    defer _ = f.unlock(surf, 0, null);
    const uv_w = (w + 1) / 2;
    const uv_h = (h + 1) / 2;

    const y_base = f.get_base_address_of_plane(surf, 0) orelse return error.TestUnexpectedResult;
    const y_bpr = f.get_bytes_per_row_of_plane(surf, 0);
    try std.testing.expect(y_bpr >= w);
    for (0..h) |y| {
        const row = y_base[y * y_bpr ..][0..y_bpr];
        @memset(row, 0xEE);
        for (0..w) |x| row[x] = nv12TestY(x, y);
    }
    const uv_base = f.get_base_address_of_plane(surf, 1) orelse return error.TestUnexpectedResult;
    const uv_bpr = f.get_bytes_per_row_of_plane(surf, 1);
    try std.testing.expect(uv_bpr >= uv_w * 2);
    for (0..uv_h) |y| {
        const row = uv_base[y * uv_bpr ..][0..uv_bpr];
        @memset(row, 0xEE);
        for (0..uv_w) |x| {
            const c = nv12TestCbCr(x, y);
            row[2 * x] = c[0];
            row[2 * x + 1] = c[1];
        }
    }

    for (0..h) |y| {
        for (0..w) |x| {
            const c = nv12TestCbCr(x / 2, y / 2);
            const o = (y * w + x) * 4;
            want[o + 0] = nv12TestY(x, y);
            want[o + 1] = c[0];
            want[o + 2] = c[1];
            want[o + 3] = 0xFF;
        }
    }
}

/// Makes a shader that shows the samples of an NV12 image as they are: the Y of source 0 in
/// red, and the Cb and Cr of source 1, at half the position, in green and blue.
fn createNV12PlanesTestShader(be: *Backend, shader_id: u32, diag: *Diag) Error!void {
    const vs_src =
        \\#include <metal_stdlib>
        \\using namespace metal;
        \\struct VIn {
        \\    float2 pos   [[attribute(0)]];
        \\    float2 tex   [[attribute(1)]];
        \\    float4 color [[attribute(2)]];
        \\    float4 custom [[attribute(3)]];
        \\};
        \\struct Internal {
        \\    float4 pad[14];
        \\    float4x4 projection;
        \\};
        \\struct VOut {
        \\    float4 pos [[position]];
        \\    float2 tex;
        \\};
        \\vertex VOut ggfx_nv12_vs(VIn in [[stage_in]], constant Internal& u [[buffer(1)]]) {
        \\    VOut out;
        \\    out.pos = u.projection * float4(in.pos, 0.0f, 1.0f);
        \\    out.tex = in.tex;
        \\    return out;
        \\}
    ;
    const fs_src =
        \\#include <metal_stdlib>
        \\using namespace metal;
        \\struct VOut {
        \\    float4 pos [[position]];
        \\    float2 tex;
        \\};
        \\fragment float4 ggfx_nv12_fs(VOut in [[stage_in]],
        \\                            texture2d<float> src0 [[texture(0)]],
        \\                            texture2d<float> src1 [[texture(1)]]) {
        \\    float y = src0.read(uint2(in.tex)).r;
        \\    float2 c = src1.read(uint2(in.tex * 0.5f)).rg;
        \\    return float4(y, c.x, c.y, 1.0f);
        \\}
    ;
    const desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.msl),
        .texture_count = 2,
        .user_uniform_dwords = 0,
        .flags = 0,
        .reserved = 0,
        .vertex = .{
            .code = vs_src.ptr,
            .code_len = vs_src.len,
            .entry = "ggfx_nv12_vs",
            .entry_len = "ggfx_nv12_vs".len,
            .reserved = 0,
        },
        .fragment = .{
            .code = fs_src.ptr,
            .code_len = fs_src.len,
            .entry = "ggfx_nv12_fs",
            .entry_len = "ggfx_nv12_fs".len,
            .reserved = 0,
        },
    };
    try be.createShader(shader_id, &desc, diag);
}

/// Draws sources `src0` and `src1` over all of the `w` x `h` image `dst` with `shader`, replacing
/// what is there. A batch must be open.
fn drawNV12TestQuad(be: *Backend, dst: u32, src0: u32, src1: u32, shader: u32, w: u32, h: u32, version: u64, diag: *Diag) !void {
    const verts = makeFullQuadVertices(w, h);
    const idxs = [_]u32{ 0, 1, 2, 1, 3, 2 };
    try be.setVertices(&verts, &idxs, diag);
    const internal = makeOrthoInternalUniforms(w, h);
    const regions = [_]abi.DrawRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = @intCast(w), .y1 = @intCast(h) },
        .index_count = 6,
        .reserved = 0,
    }};
    const dc = replayer.DrawCall{
        .dst = dst,
        .srcs = .{ src0, src1, 0, 0 },
        .shader = shader,
        .index_offset = 0,
        .blend = .{
            .src_rgb = @backingInt(mtl.BlendFactor.one),
            .src_a = @backingInt(mtl.BlendFactor.one),
            .dst_rgb = @backingInt(mtl.BlendFactor.zero),
            .dst_a = @backingInt(mtl.BlendFactor.zero),
            .op_rgb = @backingInt(mtl.BlendOperation.add),
            .op_a = @backingInt(mtl.BlendOperation.add),
        },
        .internal = &internal,
        .internal_version = version,
        .user = &.{},
        .user_version = 0,
        .regions = &regions,
    };
    try be.drawTriangles(&dc, diag);
}

/// Polls `be` until a release token is retired, and returns it, or null if none is in a second.
/// More than one token at once is an error.
fn pollOneRetiredToken(be: *Backend, diag: *Diag) !?u64 {
    var toks: [4]u64 = undefined;
    var waited: usize = 0;
    while (waited < 500) : (waited += 1) {
        const n = try be.pollRetiredExternalImages(&toks, diag);
        if (n > 0) {
            try std.testing.expectEqual(@as(u32, 1), n);
            return toks[0];
        }
        time.sleepNs(2 * std.time.ns_per_ms);
    }
    return null;
}

/// Sets the "IOSurfaceYCbCrMatrix" value of `surf` to the string `name`. Returns false on a macOS
/// that does not export the key.
fn setTestIOSurfaceYCbCrMatrix(surf: iosurface.IOSurfaceRef, name: [:0]const u8) !bool {
    const f = iosurface.ensureLoaded() orelse return error.TestUnexpectedResult;
    if (f.k_ycbcr_matrix == null) return false;
    const syms = PlanarTestSyms.load() orelse return error.TestUnexpectedResult;
    const str = syms.string_create(null, name.ptr, cf.string_encoding_utf8) orelse return error.TestUnexpectedResult;
    defer cf.release(@constCast(str));
    f.set_value(surf, f.k_ycbcr_matrix, str);
    return true;
}

const nv12_test_formats = [_]struct { pf: u32, range: u32 }{
    .{ .pf = iosurface.pixel_format_nv12_limited, .range = abi.yuv_range_limited },
    .{ .pf = iosurface.pixel_format_nv12_full, .range = abi.yuv_range_full },
};

test "importIOSurfaceNV12 '420v'/'420f' planes draw parity, readPixels Unsupported, one retirement (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    try createNV12PlanesTestShader(be, 1, &diag);

    const sizes = [_][2]u32{ .{ 1, 1 }, .{ 5, 3 }, .{ 17, 9 }, .{ 1920, 1088 } };
    var next_id: u32 = 10;
    var version: u64 = 1;
    for (nv12_test_formats) |fc| {
        for (sizes) |sz| {
            const w = sz[0];
            const h = sz[1];
            const uv_w = (w + 1) / 2;
            const uv_h = (h + 1) / 2;

            const surf = createPlanarTestIOSurface(nv12TestSpec(fc.pf, w, h)) orelse return error.TestUnexpectedResult;
            defer cf.release(surf);
            const want = try gpa.alloc(u8, @as(usize, w) * h * 4);
            defer gpa.free(want);
            try fillNV12TestIOSurface(surf, w, h, want);
            try std.testing.expect(!iosurface.isInUse(surf));

            const y_id = next_id;
            const uv_id = next_id + 1;
            const dst_id = next_id + 2;
            const token: u64 = 0xA000 + @as(u64, next_id);
            next_id += 3;

            // The opaque flag says nothing of a surface without alpha, and is not an error.
            const desc = abi.IOSurfaceDesc{
                .struct_size = @sizeOf(abi.IOSurfaceDesc),
                .flags = abi.external_image_flag_opaque,
                .surface = @intFromPtr(surf),
            };
            var out: abi.ExternalNV12Out = .{};
            try be.importIOSurfaceNV12(y_id, uv_id, &desc, token, &out, &diag);
            try std.testing.expectEqual(w, out.width);
            try std.testing.expectEqual(h, out.height);
            try std.testing.expectEqual(uv_w, out.uv_width);
            try std.testing.expectEqual(uv_h, out.uv_height);
            try std.testing.expectEqual(fc.range, out.yuv_range);
            try std.testing.expectEqual(abi.yuv_matrix_default, out.yuv_matrix);
            try std.testing.expect(iosurface.isInUse(surf));

            // Two images over one backing.
            const y_img = try be.images.get(y_id);
            const uv_img = try be.images.get(uv_id);
            try std.testing.expect(y_img.is_external and y_img.is_nv12_plane);
            try std.testing.expect(uv_img.is_external and uv_img.is_nv12_plane);
            try std.testing.expect(y_img.ext_backing != null and y_img.ext_backing == uv_img.ext_backing);
            try std.testing.expectEqual(@as(u32, 2), y_img.ext_backing.?.plane_refs);
            try std.testing.expectEqual(uv_w, uv_img.width);
            try std.testing.expectEqual(uv_h, uv_img.height);
            const y_meta = be.imageMeta(y_id) orelse return error.TestUnexpectedResult;
            const uv_meta = be.imageMeta(uv_id) orelse return error.TestUnexpectedResult;
            try std.testing.expect(y_meta.is_external and uv_meta.is_external);
            try std.testing.expectEqual(w, y_meta.internal_width);
            try std.testing.expectEqual(uv_h, uv_meta.internal_height);

            // A plane is not RGBA8 pixels: reading one is refused, on both readback paths, and
            // does not count as a use.
            for ([_]bool{ false, true }) |force_blit| {
                be.force_blit_readback_for_test = force_blit;
                for ([_]u32{ y_id, uv_id }) |id| {
                    var px: [4]u8 = @splat(0);
                    const reads = [_]abi.ReadRegion{.{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 1, .y1 = 1 }, .dst = &px, .dst_len = px.len }};
                    try std.testing.expectError(error.Unsupported, be.readPixels(id, &reads, &diag));
                }
            }
            be.force_blit_readback_for_test = false;
            try std.testing.expectEqual(@as(?u64, null), y_img.ext_backing.?.max_used_epoch);

            // A shader reads from the planes the samples the surface holds, texel for texel.
            try be.newImage(dst_id, w, h, w, h, .rgba8, false, &diag);
            try be.beginBatch(&diag);
            try drawNV12TestQuad(be, dst_id, y_id, uv_id, 1, w, h, version, &diag);
            version += 1;
            var res: abi.SubmitResult = undefined;
            try be.endBatch(.end_frame, &res, &diag);

            const drawn = try gpa.alloc(u8, @as(usize, w) * h * 4);
            defer gpa.free(drawn);
            const dst_reads = [_]abi.ReadRegion{.{
                .rect = .{ .x0 = 0, .y0 = 0, .x1 = @intCast(w), .y1 = @intCast(h) },
                .dst = drawn.ptr,
                .dst_len = drawn.len,
            }};
            try be.readPixels(dst_id, &dst_reads, &diag);
            try std.testing.expectEqualSlices(u8, want, drawn);
            try be.disposeImage(dst_id);

            // The Y plane goes first: the backing stays, for the chroma plane, and so does the
            // token.
            try be.disposeImage(y_id);
            try std.testing.expect(!be.images.contains(y_id));
            var toks: [4]u64 = undefined;
            for (0..10) |_| {
                try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
                time.sleepNs(1 * std.time.ns_per_ms);
            }
            try std.testing.expect(iosurface.isInUse(surf));
            try std.testing.expectEqual(@as(u32, 1), (try be.images.get(uv_id)).ext_backing.?.plane_refs);
            try std.testing.expectEqual(@as(usize, 1), be.live_external_backings);

            // With the last plane the token is retired, once.
            try be.disposeImage(uv_id);
            try std.testing.expectEqual(@as(usize, 0), be.live_external_backings);
            try std.testing.expectEqual(@as(?u64, token), try pollOneRetiredToken(be, &diag));
            try std.testing.expect(!iosurface.isInUse(surf));
            try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
            try std.testing.expectEqual(@as(usize, 0), be.outstanding_release_tokens);
            try std.testing.expectEqual(@as(usize, 0), be.deferred_external_backings.items.len);
        }
    }
    try std.testing.expect(!be.isDeviceLost());
}

test "importIOSurfaceImage rejects NV12; importIOSurfaceNV12 imports a single plane under y_id alone (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    var toks: [4]u64 = undefined;

    // 1. The single-plane import refuses an NV12 surface, whether or not it has the planes of one.
    for (nv12_test_formats) |fc| {
        const real = createPlanarTestIOSurface(nv12TestSpec(fc.pf, 17, 9)) orelse return error.TestUnexpectedResult;
        defer cf.release(real);
        const no_planes = createMalformedTestIOSurface(16, 16, fc.pf, 4) orelse return error.TestUnexpectedResult;
        defer cf.release(no_planes);
        for ([_]iosurface.IOSurfaceRef{ real, no_planes }) |surf| {
            const desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf) };
            var w: u32 = 0xAAAA;
            var h: u32 = 0xBBBB;
            try std.testing.expectError(error.Unsupported, be.importIOSurfaceImage(1, &desc, 77, &w, &h, &diag));
            try std.testing.expect(std.mem.indexOf(u8, diag.buf.?[0..@min(diag.len, diag.cap)], "ggfx_image_import_iosurface_nv12") != null);
            try std.testing.expectEqual(@as(u32, 0xAAAA), w);
            try std.testing.expectEqual(@as(u32, 0xBBBB), h);
            try std.testing.expect(!be.images.contains(1));
            try std.testing.expect(!iosurface.isInUse(surf));
        }
    }
    try std.testing.expectEqual(@as(usize, 0), be.live_external_backings);
    try std.testing.expectEqual(@as(usize, 0), be.outstanding_release_tokens);
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));

    // 2. The NV12 import takes a 'BGRA' or an 'RGBA' surface as the single-plane import does,
    // under y_id alone.
    const w: u32 = 17;
    const h: u32 = 9;
    var next_id: u32 = 10;
    for ([_]u32{ iosurface.pixel_format_bgra, iosurface.pixel_format_rgba }) |pf| {
        for ([_]bool{ false, true }) |is_opaque| {
            if (is_opaque and !be.supports_a8) continue;
            const surf = iosurface.createWithFormat(w, h, pf, 1) orelse return error.TestUnexpectedResult;
            defer cf.release(surf);
            var want: [w * h * 4]u8 = undefined;
            try fillExternalTestIOSurface(surf, w, h, pf, is_opaque, &want);
            // A matrix the surface names says nothing of a surface that is not YCbCr.
            _ = try setTestIOSurfaceYCbCrMatrix(surf, "ITU_R_601_4");

            const y_id = next_id;
            const uv_id = next_id + 1;
            next_id += 2;
            const desc = abi.IOSurfaceDesc{
                .struct_size = @sizeOf(abi.IOSurfaceDesc),
                .flags = if (is_opaque) abi.external_image_flag_opaque else 0,
                .surface = @intFromPtr(surf),
            };
            var out: abi.ExternalNV12Out = .{};
            try be.importIOSurfaceNV12(y_id, uv_id, &desc, y_id, &out, &diag);
            try std.testing.expectEqual(w, out.width);
            try std.testing.expectEqual(h, out.height);
            try std.testing.expectEqual(@as(u32, 0), out.uv_width);
            try std.testing.expectEqual(@as(u32, 0), out.uv_height);
            try std.testing.expectEqual(@as(u32, 0), out.yuv_matrix);
            try std.testing.expectEqual(@as(u32, 0), out.yuv_range);
            try std.testing.expect(be.images.contains(y_id));
            try std.testing.expect(!be.images.contains(uv_id));
            try std.testing.expect(be.imageMeta(uv_id) == null);
            const img = try be.images.get(y_id);
            try std.testing.expect(img.is_external and !img.is_nv12_plane);
            try std.testing.expectEqual(@as(u32, 1), img.ext_backing.?.plane_refs);

            // It is read as one imported the other way is.
            var full: [w * h * 4]u8 = @splat(0);
            const reads = [_]abi.ReadRegion{.{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = w, .y1 = h }, .dst = &full, .dst_len = full.len }};
            try be.readPixels(y_id, &reads, &diag);
            try std.testing.expectEqualSlices(u8, &want, &full);

            // uv_id is free for anything else.
            try be.newImage(uv_id, 4, 4, 4, 4, .rgba8, false, &diag);
            try be.disposeImage(uv_id);

            try be.disposeImage(y_id);
            try std.testing.expectEqual(@as(?u64, y_id), try pollOneRetiredToken(be, &diag));
            try std.testing.expect(!iosurface.isInUse(surf));
        }
    }
    try std.testing.expect(!be.isDeviceLost());
}

test "importIOSurfaceNV12 refuses used and invalid IDs and keeps the images there (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const nv12 = createPlanarTestIOSurface(nv12TestSpec(iosurface.pixel_format_nv12_limited, 17, 9)) orelse return error.TestUnexpectedResult;
    defer cf.release(nv12);
    const bgra = iosurface.createBGRA(8, 8, 1) orelse return error.TestUnexpectedResult;
    defer cf.release(bgra);
    const nv12_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(nv12) };
    const bgra_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(bgra) };

    // An image of the backend's own under 5, and an NV12 import under 6 and 7.
    try be.newImage(5, 3, 2, 16, 16, .rgba8, false, &diag);
    const held = createPlanarTestIOSurface(nv12TestSpec(iosurface.pixel_format_nv12_full, 5, 3)) orelse return error.TestUnexpectedResult;
    defer cf.release(held);
    const held_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(held) };
    var held_out: abi.ExternalNV12Out = .{};
    try be.importIOSurfaceNV12(6, 7, &held_desc, 600, &held_out, &diag);

    const Probe = struct {
        fn untouched(out: *const abi.ExternalNV12Out) !void {
            try std.testing.expectEqual(@as(u32, 0), out.width);
            try std.testing.expectEqual(@as(u32, 0), out.height);
            try std.testing.expectEqual(@as(u32, 0), out.uv_width);
            try std.testing.expectEqual(@as(u32, 0), out.uv_height);
            try std.testing.expectEqual(@as(u32, 0), out.yuv_matrix);
            try std.testing.expectEqual(@as(u32, 0), out.yuv_range);
        }
    };

    // Either ID in use, by an image of any kind, for a surface of either kind: nothing is imported,
    // the other ID stays free, and what was there stays.
    const taken = [_][2]u32{ .{ 5, 20 }, .{ 20, 5 }, .{ 6, 20 }, .{ 20, 6 }, .{ 7, 20 }, .{ 20, 7 }, .{ 6, 7 }, .{ 7, 6 }, .{ 5, 6 } };
    for ([_]*const abi.IOSurfaceDesc{ &nv12_desc, &bgra_desc }) |desc| {
        for (taken) |ids| {
            var out: abi.ExternalNV12Out = .{};
            try std.testing.expectError(error.DuplicateHandle, be.importIOSurfaceNV12(ids[0], ids[1], desc, 999, &out, &diag));
            try Probe.untouched(&out);
            try std.testing.expect(!be.images.contains(20));
        }
        // IDs the export itself refuses, were they to come through.
        for ([_][2]u32{ .{ 0, 20 }, .{ 20, 0 }, .{ 0, 0 }, .{ 20, 20 } }) |ids| {
            var out: abi.ExternalNV12Out = .{};
            try std.testing.expectError(error.InvalidArgument, be.importIOSurfaceNV12(ids[0], ids[1], desc, 999, &out, &diag));
            try Probe.untouched(&out);
            try std.testing.expect(!be.images.contains(20));
        }
    }
    try std.testing.expect(!iosurface.isInUse(nv12));
    try std.testing.expect(!iosurface.isInUse(bgra));
    try std.testing.expectEqual(@as(usize, 1), be.live_external_backings);
    try std.testing.expectEqual(@as(usize, 1), be.outstanding_release_tokens);

    // What was there is as it was.
    const own = be.imageMeta(5) orelse return error.TestUnexpectedResult;
    try std.testing.expect(!own.is_external);
    try std.testing.expectEqual(@as(u32, 16), own.internal_width);
    const y_img = try be.images.get(6);
    const uv_img = try be.images.get(7);
    try std.testing.expect(y_img.is_nv12_plane and uv_img.is_nv12_plane);
    try std.testing.expect(y_img.ext_backing == uv_img.ext_backing);
    try std.testing.expectEqual(@as(u32, 2), y_img.ext_backing.?.plane_refs);
    try std.testing.expectEqual(@as(u64, 600), y_img.ext_backing.?.release_token);
    try std.testing.expect(iosurface.isInUse(held));

    // The token of a refused import is never retired; that of the held one is, once.
    var toks: [4]u64 = undefined;
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
    try be.disposeImage(7);
    try be.disposeImage(6);
    try std.testing.expectEqual(@as(?u64, 600), try pollOneRetiredToken(be, &diag));
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
    try std.testing.expect(!iosurface.isInUse(held));

    // The IDs are free again, for an import of either kind.
    var out: abi.ExternalNV12Out = .{};
    try be.importIOSurfaceNV12(6, 7, &nv12_desc, 601, &out, &diag);
    try std.testing.expectEqual(@as(u32, 9), out.uv_width);
    try be.disposeImage(6);
    try be.disposeImage(7);
    try std.testing.expectEqual(@as(?u64, 601), try pollOneRetiredToken(be, &diag));
}

test "importIOSurfaceNV12 reports the YCbCr matrix the surface names (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    // The names themselves, as text.
    try std.testing.expectEqual(iosurface.YCbCrMatrix.bt601, iosurface.yCbCrMatrixFromName("ITU_R_601_4"));
    try std.testing.expectEqual(iosurface.YCbCrMatrix.bt709, iosurface.yCbCrMatrixFromName("ITU_R_709_2"));
    try std.testing.expectEqual(iosurface.YCbCrMatrix.bt2020, iosurface.yCbCrMatrixFromName("ITU_R_2020"));
    for ([_][]const u8{ "", "ITU_R_709", "ITU_R_709_2 ", "itu_r_709_2", "SMPTE_240M_1995", "IOSurfaceYCbCrMatrix" }) |name| {
        try std.testing.expectEqual(iosurface.YCbCrMatrix.unknown, iosurface.yCbCrMatrixFromName(name));
    }
    try std.testing.expectEqual(iosurface.YCbCrMatrix.unknown, iosurface.yCbCrMatrix(null));

    const Case = struct { name: ?[:0]const u8, want: u32 };
    const cases = [_]Case{
        .{ .name = null, .want = abi.yuv_matrix_default },
        .{ .name = "ITU_R_601_4", .want = abi.yuv_matrix_bt601 },
        .{ .name = "ITU_R_709_2", .want = abi.yuv_matrix_bt709 },
        .{ .name = "ITU_R_2020", .want = abi.yuv_matrix_bt2020 },
        .{ .name = "SMPTE_240M_1995", .want = abi.yuv_matrix_default },
        .{ .name = "ITU_R_709", .want = abi.yuv_matrix_default },
        .{ .name = "", .want = abi.yuv_matrix_default },
        // A name that does not fit the buffer it is read into is none ggfx knows.
        .{ .name = "ITU_R_2020_and_a_name_that_does_not_fit_the_buffer_it_is_read_into", .want = abi.yuv_matrix_default },
    };
    var id: u32 = 1;
    var have_key = true;
    for (nv12_test_formats) |fc| {
        for (cases) |c| {
            const surf = createPlanarTestIOSurface(nv12TestSpec(fc.pf, 17, 9)) orelse return error.TestUnexpectedResult;
            defer cf.release(surf);
            if (c.name) |name| {
                if (!try setTestIOSurfaceYCbCrMatrix(surf, name)) {
                    have_key = false;
                    continue;
                }
            }
            const desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf) };
            var out: abi.ExternalNV12Out = .{};
            try be.importIOSurfaceNV12(id, id + 1, &desc, 0, &out, &diag);
            try std.testing.expectEqual(c.want, out.yuv_matrix);
            try std.testing.expectEqual(fc.range, out.yuv_range);
            try be.disposeImage(id);
            try be.disposeImage(id + 1);
            try std.testing.expect(!iosurface.isInUse(surf));
            id += 2;
        }
    }

    // A value that is no string, a CFNumber here, is told apart by its type, and is no matrix.
    if (have_key) {
        const f = iosurface.ensureLoaded() orelse return error.TestUnexpectedResult;
        const surf = createPlanarTestIOSurface(nv12TestSpec(iosurface.pixel_format_nv12_limited, 17, 9)) orelse return error.TestUnexpectedResult;
        defer cf.release(surf);
        const num = cf.createNumberI32(709) orelse return error.TestUnexpectedResult;
        defer cf.release(num);
        f.set_value(surf, f.k_ycbcr_matrix, num);
        try std.testing.expectEqual(iosurface.YCbCrMatrix.unknown, iosurface.yCbCrMatrix(surf));
        const desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf) };
        var out: abi.ExternalNV12Out = .{};
        try be.importIOSurfaceNV12(id, id + 1, &desc, 0, &out, &diag);
        try std.testing.expectEqual(abi.yuv_matrix_default, out.yuv_matrix);
        try be.disposeImage(id);
        try be.disposeImage(id + 1);

        // The text of a string is read whole or not at all.
        var small: [4]u8 = undefined;
        var large: [32]u8 = undefined;
        const key: cf.CFTypeRef = @constCast(f.k_ycbcr_matrix);
        try std.testing.expect(cf.stringText(key, &small) == null);
        try std.testing.expectEqualStrings("IOSurfaceYCbCrMatrix", cf.stringText(key, &large) orelse return error.TestUnexpectedResult);
        try std.testing.expect(cf.stringText(num, &large) == null);
        try std.testing.expect(cf.stringText(null, &large) == null);
        try std.testing.expect(cf.stringText(surf, &large) == null);
    }
}

test "nv12Layout accepts decoder layouts and refuses every other" {
    const max_size: usize = 16384;
    const Probe = struct {
        fn valid(w: usize, h: usize) iosurface.NV12Info {
            const uv_w = (w + 1) / 2;
            const uv_h = (h + 1) / 2;
            return .{
                .plane_count = 2,
                .width = w,
                .height = h,
                .alloc_size = w * h + uv_w * 2 * uv_h,
                .y = .{ .width = w, .height = h, .bytes_per_element = 1, .bytes_per_row = w, .element_width = 1, .element_height = 1 },
                .uv = .{ .width = uv_w, .height = uv_h, .bytes_per_element = 2, .bytes_per_row = uv_w * 2, .element_width = 1, .element_height = 1 },
            };
        }
        fn refused(info: iosurface.NV12Info) !void {
            var buf: [192]u8 = undefined;
            var reason: []const u8 = "";
            try std.testing.expect(iosurface.nv12Layout(info, max_size, &buf, &reason) == null);
            try std.testing.expect(std.mem.startsWith(u8, reason, "NV12 IOSurface "));
        }
    };
    var buf: [192]u8 = undefined;
    var reason: []const u8 = "";

    for ([_][2]usize{ .{ 1, 1 }, .{ 2, 2 }, .{ 5, 3 }, .{ 17, 9 }, .{ 1920, 1080 }, .{ 1920, 1088 }, .{ max_size, max_size }, .{ max_size, 1 }, .{ 1, max_size } }) |sz| {
        var info = Probe.valid(sz[0], sz[1]);
        const layout = iosurface.nv12Layout(info, max_size, &buf, &reason) orelse return error.TestUnexpectedResult;
        try std.testing.expectEqual(sz[0], layout.width);
        try std.testing.expectEqual(sz[1], layout.height);
        try std.testing.expectEqual((sz[0] + 1) / 2, layout.uv_width);
        try std.testing.expectEqual((sz[1] + 1) / 2, layout.uv_height);
        // Rows and an allocation with padding are as good.
        info.y.bytes_per_row += 64;
        info.uv.bytes_per_row += 64;
        info.alloc_size = info.y.bytes_per_row * info.y.height + info.uv.bytes_per_row * info.uv.height + 4096;
        try std.testing.expect(iosurface.nv12Layout(info, max_size, &buf, &reason) != null);
    }

    const huge: usize = 1 << (@bitSizeOf(usize) - 1);
    const all_ones: usize = std.math.maxInt(usize);
    var info = Probe.valid(16, 16);

    info.plane_count = 0;
    try Probe.refused(info);
    info.plane_count = 1;
    try Probe.refused(info);
    info.plane_count = 3;
    try Probe.refused(info);

    info = Probe.valid(16, 16);
    info.width = 0;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.height = 0;
    try Probe.refused(info);
    try Probe.refused(Probe.valid(max_size + 1, 16));
    try Probe.refused(Probe.valid(16, max_size + 1));
    // A width that would wrap as it is halved and rounded up.
    info = Probe.valid(16, 16);
    info.width = all_ones;
    info.y.width = all_ones;
    try Probe.refused(info);

    // The Y plane.
    info = Probe.valid(16, 16);
    info.y.width = 15;
    try Probe.refused(info);
    info.y.width = 17;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.y.height = 15;
    try Probe.refused(info);
    info.y.height = 17;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.y.element_width = 2;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.y.element_height = 2;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.y.element_width = 0;
    info.y.element_height = 0;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.y.bytes_per_element = 0;
    try Probe.refused(info);
    info.y.bytes_per_element = 2;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.y.bytes_per_row = 15;
    try Probe.refused(info);
    info.y.bytes_per_row = 0;
    try Probe.refused(info);

    // The chroma plane. One of half the size rounded down has nothing under a last odd column
    // or row.
    info = Probe.valid(17, 9);
    info.uv.width = 8;
    try Probe.refused(info);
    info = Probe.valid(17, 9);
    info.uv.height = 4;
    try Probe.refused(info);
    info = Probe.valid(1, 1);
    info.uv.width = 0;
    info.uv.height = 0;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.width = 16;
    info.uv.height = 16;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.width = 9;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.height = 9;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.element_width = 2;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.element_height = 2;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.bytes_per_element = 1;
    try Probe.refused(info);
    info.uv.bytes_per_element = 4;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.bytes_per_row = 15;
    try Probe.refused(info);
    // 17 bytes hold the 17 texels of the Y plane's row, not the 9 pairs of the chroma plane's.
    info = Probe.valid(17, 9);
    info.uv.bytes_per_row = 17;
    try Probe.refused(info);

    // The allocation.
    info = Probe.valid(16, 16);
    info.alloc_size -= 1;
    try Probe.refused(info);
    info.alloc_size = 16 * 16;
    try Probe.refused(info);
    info.alloc_size = 0;
    try Probe.refused(info);
    // Sizes whose products or whose sum wrap are not taken for small ones.
    info = Probe.valid(16, 16);
    info.y.bytes_per_row = huge;
    info.alloc_size = all_ones;
    try Probe.refused(info);
    info = Probe.valid(16, 16);
    info.uv.bytes_per_row = huge;
    info.alloc_size = all_ones;
    try Probe.refused(info);
    info = Probe.valid(16, 1);
    info.y.bytes_per_row = all_ones - 15;
    info.uv.bytes_per_row = 16;
    info.alloc_size = 0;
    try Probe.refused(info);
}

test "importIOSurfaceNV12 rejects malformed NV12 surfaces without SIGABRT (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const Mutation = enum { no_planes, one_plane, three_planes, chroma_floor, chroma_full_size, luma_smaller, luma_two_bytes, chroma_one_byte, chroma_four_bytes };
    var refused: usize = 0;
    for (nv12_test_formats) |fc| {
        for (std.enums.values(Mutation)) |mutation| {
            var spec = nv12TestSpec(fc.pf, 17, 9);
            switch (mutation) {
                .no_planes => {
                    spec.plane_count = 0;
                    spec.alloc_size = 0;
                },
                .one_plane => {
                    spec.plane_count = 1;
                    spec.alloc_size = spec.planes[0].size;
                },
                .three_planes => {
                    spec.planes[2] = spec.planes[1];
                    spec.planes[2].offset = spec.planes[1].offset + spec.planes[1].size;
                    spec.plane_count = 3;
                    spec.alloc_size += spec.planes[2].size;
                },
                // Half the size rounded down: what a 17x9 surface must not be.
                .chroma_floor => {
                    spec.planes[1].w = spec.w / 2;
                    spec.planes[1].h = spec.h / 2;
                },
                .chroma_full_size => {
                    const uv = &spec.planes[1];
                    uv.w = spec.w;
                    uv.h = spec.h;
                    uv.bpr = (spec.w * 2 + 63) & ~@as(u32, 63);
                    uv.size = uv.bpr * uv.h;
                    spec.alloc_size = uv.offset + uv.size;
                },
                .luma_smaller => {
                    spec.planes[0].w = spec.w - 1;
                    spec.planes[0].h = spec.h - 1;
                },
                .luma_two_bytes => {
                    const y = &spec.planes[0];
                    y.bpe = 2;
                    y.bpr = (spec.w * 2 + 63) & ~@as(u32, 63);
                    y.size = y.bpr * y.h;
                    spec.planes[1].offset = y.size;
                    spec.alloc_size = y.size + spec.planes[1].size;
                },
                .chroma_one_byte => spec.planes[1].bpe = 1,
                .chroma_four_bytes => {
                    const uv = &spec.planes[1];
                    uv.bpe = 4;
                    uv.bpr = (uv.w * 4 + 63) & ~@as(u32, 63);
                    uv.size = uv.bpr * uv.h;
                    spec.alloc_size = uv.offset + uv.size;
                },
            }
            // IOSurface may refuse the layout itself, or make a valid one of it.
            const surf = createPlanarTestIOSurface(spec) orelse continue;
            defer cf.release(surf);
            var reason_buf: [192]u8 = undefined;
            var reason: []const u8 = "";
            if (iosurface.nv12Layout(iosurface.getNV12Info(surf), be.max_image_size, &reason_buf, &reason) != null) continue;

            const desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf) };
            var out: abi.ExternalNV12Out = .{};
            try std.testing.expectError(error.InvalidArgument, be.importIOSurfaceNV12(1, 2, &desc, 55, &out, &diag));
            try std.testing.expectEqual(@as(u32, 0), out.width);
            try std.testing.expectEqual(@as(u32, 0), out.uv_width);
            try std.testing.expect(!be.images.contains(1));
            try std.testing.expect(!be.images.contains(2));
            try std.testing.expect(!iosurface.isInUse(surf));
            refused += 1;
        }
    }
    // Something was tested: IOSurface does make surfaces that claim to be NV12 and are not.
    try std.testing.expect(refused >= 2 * 4);
    try std.testing.expectEqual(@as(usize, 0), be.live_external_backings);
    try std.testing.expectEqual(@as(usize, 0), be.outstanding_release_tokens);
    var toks: [4]u64 = undefined;
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
    try std.testing.expect(!be.isDeviceLost());
}

test "NV12 planes share one backing: one deferral per backing, one token, and deinit cleanup (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    var be_deinited = false;
    defer if (!be_deinited) be.deinit();

    const w: u32 = 17;
    const h: u32 = 9;
    try createNV12PlanesTestShader(be, 1, &diag);
    try be.newImage(100, w, h, w, h, .rgba8, false, &diag);
    // An image of the backend's own, to draw with in place of a plane.
    try be.newImage(101, (w + 1) / 2, (h + 1) / 2, 16, 16, .rgba8, false, &diag);

    const Imported = struct {
        surf: iosurface.IOSurfaceRef,
        y_id: u32,
        uv_id: u32,
        token: u64,

        fn make(backend: *Backend, y_id: u32, token: u64, d: *Diag) !@This() {
            const surf = createPlanarTestIOSurface(nv12TestSpec(iosurface.pixel_format_nv12_limited, w, h)) orelse return error.TestUnexpectedResult;
            errdefer cf.release(surf);
            const desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf) };
            var out: abi.ExternalNV12Out = .{};
            try backend.importIOSurfaceNV12(y_id, y_id + 1, &desc, token, &out, d);
            return .{ .surf = surf, .y_id = y_id, .uv_id = y_id + 1, .token = token };
        }
    };
    var toks: [8]u64 = undefined;

    // 1. Neither plane was read by a command buffer: the token is retired with the second
    // dispose, at once, in either order, and with no deferral.
    for ([_]bool{ false, true }) |uv_first| {
        const im = try Imported.make(be, 10, 0x1000, &diag);
        defer cf.release(im.surf);
        try be.disposeImage(if (uv_first) im.uv_id else im.y_id);
        try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
        try std.testing.expect(iosurface.isInUse(im.surf));
        try std.testing.expectEqual(@as(usize, 1), be.live_external_backings);
        try be.disposeImage(if (uv_first) im.y_id else im.uv_id);
        try std.testing.expect(!iosurface.isInUse(im.surf));
        try std.testing.expectEqual(@as(usize, 0), be.deferred_external_backings.items.len);
        try std.testing.expectEqual(@as(u32, 1), try be.pollRetiredExternalImages(&toks, &diag));
        try std.testing.expectEqual(@as(u64, 0x1000), toks[0]);
        try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
        // A plane that is disposed is no image: disposing it again is an error, and no release.
        try std.testing.expectError(error.UnknownHandle, be.disposeImage(im.y_id));
        try std.testing.expectError(error.UnknownHandle, be.disposeImage(im.uv_id));
    }

    // 2. A draw read the planes: the backing waits for its command buffer, whichever plane is
    // disposed last and whether or not that one was itself bound, and is deferred once.
    const Case = struct { bind_uv: bool, last_is_uv: bool };
    var version: u64 = 1;
    for ([_]Case{
        .{ .bind_uv = true, .last_is_uv = false },
        .{ .bind_uv = true, .last_is_uv = true },
        .{ .bind_uv = false, .last_is_uv = true },
        .{ .bind_uv = false, .last_is_uv = false },
    }) |c| {
        const im = try Imported.make(be, 20, 0x2000, &diag);
        defer cf.release(im.surf);

        try be.beginBatch(&diag);
        try drawNV12TestQuad(be, 100, im.y_id, if (c.bind_uv) im.uv_id else 101, 1, w, h, version, &diag);
        version += 1;
        const backing = (try be.images.get(im.y_id)).ext_backing.?;
        try std.testing.expectEqual(@as(?u64, be.ring.currentEpoch()), backing.max_used_epoch);
        try std.testing.expect(!backing.retired);

        const first = if (c.last_is_uv) im.y_id else im.uv_id;
        const last = if (c.last_is_uv) im.uv_id else im.y_id;
        try be.disposeImage(first);
        try std.testing.expectEqual(@as(usize, 0), be.deferred_external_backings.items.len);
        try std.testing.expect(!backing.retired);
        try be.disposeImage(last);
        try std.testing.expectEqual(@as(usize, 1), be.deferred_external_backings.items.len);
        try std.testing.expect(backing.retired);
        try std.testing.expectEqual(@as(usize, 0), be.live_external_backings);

        // Still inside the uncommitted command buffer: nothing is retired, and the surface stays.
        try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
        try std.testing.expect(iosurface.isInUse(im.surf));

        var res: abi.SubmitResult = undefined;
        try be.endBatch(.intermediate, &res, &diag);
        try std.testing.expectEqual(@as(?u64, 0x2000), try pollOneRetiredToken(be, &diag));
        try std.testing.expect(!iosurface.isInUse(im.surf));
        try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
        try std.testing.expectEqual(@as(usize, 0), be.deferred_external_backings.items.len);
        try std.testing.expectEqual(@as(usize, 0), be.outstanding_release_tokens);
    }

    // 3. More backings than the lists first held, each of two planes, with and without a token:
    // every token comes back once, through a buffer of one.
    const bulk_count = 70;
    var bulk: [bulk_count]Imported = undefined;
    for (0..bulk_count) |i| {
        const tok: u64 = if (i == 0) 0 else @as(u64, 3000 + i);
        bulk[i] = try Imported.make(be, @intCast(200 + 2 * i), tok, &diag);
    }
    defer for (bulk) |im| cf.release(im.surf);
    try std.testing.expectEqual(@as(usize, bulk_count), be.live_external_backings);
    try std.testing.expectEqual(@as(usize, bulk_count - 1), be.outstanding_release_tokens);
    for (bulk) |im| try be.disposeImage(im.uv_id);
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
    for (bulk) |im| try be.disposeImage(im.y_id);
    try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&.{}, &diag));
    var seen: [bulk_count]bool = @splat(false);
    var drained: usize = 0;
    var single: [1]u64 = undefined;
    while (try be.pollRetiredExternalImages(&single, &diag) == 1) {
        const i: usize = @intCast(single[0] - 3000);
        try std.testing.expect(i >= 1 and i < bulk_count and !seen[i]);
        seen[i] = true;
        drained += 1;
    }
    try std.testing.expectEqual(@as(usize, bulk_count - 1), drained);
    for (bulk) |im| try std.testing.expect(!iosurface.isInUse(im.surf));

    // 4. deinit releases each backing once, whatever state it is in: both planes live, one
    // plane disposed, and deferred on a command buffer that was never committed. The allocator
    // of the test tells a backing that is freed twice or never.
    const live = try Imported.make(be, 500, 500, &diag);
    defer cf.release(live.surf);
    const half = try Imported.make(be, 510, 510, &diag);
    defer cf.release(half.surf);
    const deferred = try Imported.make(be, 520, 520, &diag);
    defer cf.release(deferred.surf);
    const half_used = try Imported.make(be, 530, 530, &diag);
    defer cf.release(half_used.surf);

    try be.beginBatch(&diag);
    try drawNV12TestQuad(be, 100, deferred.y_id, deferred.uv_id, 1, w, h, version, &diag);
    try drawNV12TestQuad(be, 100, half_used.y_id, half_used.uv_id, 1, w, h, version + 1, &diag);
    try be.disposeImage(half.y_id);
    try be.disposeImage(deferred.y_id);
    try be.disposeImage(deferred.uv_id);
    try be.disposeImage(half_used.uv_id);
    try std.testing.expectEqual(@as(usize, 3), be.live_external_backings);
    try std.testing.expectEqual(@as(usize, 1), be.deferred_external_backings.items.len);

    be.deinit();
    be_deinited = true;
    for ([_]Imported{ live, half, deferred, half_used }) |im| {
        try std.testing.expect(!iosurface.isInUse(im.surf));
    }
}

test "importIOSurfaceNV12 out of memory takes nothing of the surface and registers nothing (real Metal)" {
    const gpa = std.testing.allocator;
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;

    const pool = Backend.enterAutoreleasePool();
    defer Backend.leaveAutoreleasePool(pool);

    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions) });
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const nv12 = createPlanarTestIOSurface(nv12TestSpec(iosurface.pixel_format_nv12_full, 17, 9)) orelse return error.TestUnexpectedResult;
    defer cf.release(nv12);
    const bgra = iosurface.createBGRA(8, 8, 1) orelse return error.TestUnexpectedResult;
    defer cf.release(bgra);

    // Every allocation of an import fails in turn, of a surface of each kind, into a backend
    // whose lists hold nothing yet: whichever fails, nothing of the surface is taken, neither
    // ID is registered, and no token is owed.
    var y_id: u32 = 40;
    var failures: usize = 0;
    for ([_]iosurface.IOSurfaceRef{ nv12, bgra }) |surf| {
        const desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = @intFromPtr(surf) };
        const token: u64 = 0x7000 + @as(u64, y_id);
        const live_before = be.live_external_backings;
        const owed_before = be.outstanding_release_tokens;
        var fail_at: usize = 0;
        while (true) : (fail_at += 1) {
            try std.testing.expect(fail_at < 32);
            var failing = std.testing.FailingAllocator.init(gpa, .{ .fail_index = fail_at, .resize_fail_index = 0 });
            be.gpa = failing.allocator();
            var out: abi.ExternalNV12Out = .{};
            const result = be.importIOSurfaceNV12(y_id, y_id + 1, &desc, token, &out, &diag);
            be.gpa = gpa;
            if (result) |_| {
                try std.testing.expect(out.width > 0);
                break;
            } else |err| {
                try std.testing.expectEqual(error.OutOfMemory, err);
                failures += 1;
                try std.testing.expectEqual(@as(u32, 0), out.width);
                try std.testing.expect(!iosurface.isInUse(surf));
                try std.testing.expect(!be.images.contains(y_id));
                try std.testing.expect(!be.images.contains(y_id + 1));
                try std.testing.expectEqual(live_before, be.live_external_backings);
                try std.testing.expectEqual(owed_before, be.outstanding_release_tokens);
                var toks: [4]u64 = undefined;
                try std.testing.expectEqual(@as(u32, 0), try be.pollRetiredExternalImages(&toks, &diag));
            }
        }
        // The import that got its memory is whole: its token comes back when it is disposed,
        // with an allocator that gives nothing more.
        try std.testing.expect(iosurface.isInUse(surf));
        var none = std.testing.FailingAllocator.init(gpa, .{ .fail_index = 0, .resize_fail_index = 0 });
        be.gpa = none.allocator();
        try be.disposeImage(y_id);
        if (be.images.contains(y_id + 1)) try be.disposeImage(y_id + 1);
        const got = try pollOneRetiredToken(be, &diag);
        be.gpa = gpa;
        try std.testing.expectEqual(@as(?u64, token), got);
        try std.testing.expect(!iosurface.isInUse(surf));
        y_id += 2;
    }
    // The backing of each import, at the least, is an allocation that failed.
    try std.testing.expect(failures >= 2);
}
