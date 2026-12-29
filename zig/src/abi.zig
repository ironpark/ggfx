const std = @import("std");
const builtin = @import("builtin");

comptime {
    if (@sizeOf(usize) != 8 or builtin.cpu.arch.endian() != .little) {
        @compileError("ggfx_driver ABI requires a 64-bit little-endian target");
    }
}

pub const driver_abi_version: u32 = 3;

pub const Status = enum(i32) {
    ok = 0,
    err_invalid_argument = 1,
    err_abi_mismatch = 2,
    err_backend_unavailable = 3,
    err_out_of_memory = 4,
    err_device_lost = 5,
    err_unknown_handle = 6,
    err_duplicate_handle = 7,
    err_shader_compile = 8,
    err_unsupported = 9,
    err_malformed_batch = 10,
    err_surface_lost = 11,
    err_internal = 12,
    err_leak_detected = 13,
};

pub const Backend = enum(u32) {
    auto = 0,
    metal = 1,
    dx12 = 2,
    vulkan = 3,
    null = 255,
    _,
};

pub const FlushMode = enum(u32) {
    intermediate = 0,
    end_frame = 1,
    present = 2,
};

pub const PixelFormat = enum(u32) {
    rgba8 = 0,
    a8 = 1,

    pub fn bytesPerPixel(self: PixelFormat) u32 {
        return switch (self) {
            .rgba8 => 4,
            .a8 => 1,
        };
    }
};

pub const ShaderFormat = enum(u32) {
    msl = 1,
    hlsl = 2,
    dxbc = 3,
    dxil = 4,
    spirv = 5,
    _,
};

pub const SurfaceKind = enum(u32) {
    nsview = 1,
    hwnd = 2,
    x11 = 3,
    wayland = 4,
    _,
};

pub const MainThreadMode = enum(u32) {
    @"inline" = 0,
    deferred = 1,
    dispatch = 2,
    _,
};

pub const NativeFormat = enum(u32) {
    bgra8 = 1,
    rgba8 = 2,
};

pub const Op = enum(u8) {
    set_vertices = 1,
    new_image = 2,
    new_screen_image = 3,
    dispose_image = 4,
    dispose_shader = 5,
    dispose_surface = 6,
    write_pixels = 7,
    draw_triangles = 8,
    set_damage = 9,
    clear_depth = 10,
    set_quads = 11,
    draw_quads = 12,
    _,

    pub fn name(self: Op) []const u8 {
        return switch (self) {
            .set_vertices => "SET_VERTICES",
            .new_image => "NEW_IMAGE",
            .new_screen_image => "NEW_SCREEN_IMAGE",
            .dispose_image => "DISPOSE_IMAGE",
            .dispose_shader => "DISPOSE_SHADER",
            .dispose_surface => "DISPOSE_SURFACE",
            .write_pixels => "WRITE_PIXELS",
            .draw_triangles => "DRAW_TRIANGLES",
            .set_damage => "SET_DAMAGE",
            .clear_depth => "CLEAR_DEPTH",
            .set_quads => "SET_QUADS",
            .draw_quads => "DRAW_QUADS",
            _ => "UNKNOWN",
        };
    }
};

pub const DepthFunc = enum(u8) {
    none = 0,
    less = 1,
    less_equal = 2,
    greater = 3,
    greater_equal = 4,
    equal = 5,
    always = 6,
};

pub const CullMode = enum(u8) {
    none = 0,
    back = 1,
    front = 2,
};

// DeviceOptions.flags
pub const device_debug: u32 = 1 << 0;
pub const device_warp: u32 = 1 << 1;
pub const device_dred: u32 = 1 << 2;
pub const device_metal_no_iosurface: u32 = 1 << 3;
pub const device_low_power: u32 = 1 << 4;
pub const device_allow_dxil: u32 = 1 << 5;

// DriverCaps.flags
pub const cap_flips_y: u32 = 1 << 0;
pub const cap_supports_a8: u32 = 1 << 1;
pub const cap_needs_clearing_screen: u32 = 1 << 2;
pub const cap_direct_composition: u32 = 1 << 3;
pub const cap_unified_memory: u32 = 1 << 4;
pub const cap_kept_surfaces: u32 = 1 << 5;
pub const cap_damage_surfaces: u32 = 1 << 6;
pub const cap_shared_upload_arena: u32 = 1 << 7;
pub const cap_supports_3d: u32 = 1 << 8;
pub const cap_instanced_quads: u32 = 1 << 9;

// UploadArena.flags
pub const arena_flag_gpu_mapped: u32 = 1 << 0;
pub const arena_flag_coherent: u32 = 1 << 1;

// SubmitResult.flags
pub const result_occluded: u32 = 1 << 0;
pub const result_needs_main_thread_present: u32 = 1 << 1;
pub const result_composition_failed: u32 = 1 << 2;

// ShaderDesc.flags
pub const shader_fragment_reads_internal: u32 = 1 << 0;
pub const shader_is_3d: u32 = 1 << 1;
pub const shader_vertex_reads_user: u32 = 1 << 2;

// CmdNewImage.hdr.flags
pub const image_flag_depth: u8 = 1 << 0;

// CmdSetVertices.hdr.flags / CmdSetQuads.hdr.flags
pub const vertices_shared_arena: u8 = 1 << 0;
pub const quads_shared_arena: u8 = 1 << 0;

// SurfaceDesc.flags
pub const surface_transparent: u32 = 1 << 0;

// SurfaceCaps.flags
pub const surface_cap_flips_y: u32 = 1 << 0;
pub const surface_cap_readable: u32 = 1 << 1;
pub const surface_cap_kept: u32 = 1 << 2;
pub const surface_cap_damage: u32 = 1 << 3;
pub const surface_cap_window_state: u32 = 1 << 4;

// Window state flags
pub const window_live_resizing: u32 = 1 << 0;
pub const window_fullscreen: u32 = 1 << 1;
pub const window_hidden: u32 = 1 << 2;

// Miscellaneous constants
pub const damage_full: u32 = 0xFFFF_FFFF;
pub const internal_uniform_dwords: u32 = 72;
pub const internal_uniform_bytes: u32 = internal_uniform_dwords * 4; // 288
pub const max_user_uniform_dwords: u32 = 16384;
pub const max_src_images: usize = 4;
/// Floats per vertex in OP_SET_VERTICES: the fixed 48-byte layout every backend binds
/// (dst xy, src uv, color rgba, custom xyzw), for 2D and 3D shaders alike.
pub const vertex_floats: u32 = 12;

// Linux DRM/DMA-BUF constants (optional exports, discovered by symbol; the ABI version is unchanged)
pub const dmabuf_max_planes: u32 = 4;
pub const drm_format_mod_invalid: u64 = 0x00ff_ffff_ffff_ffff;
pub const drm_format_argb8888: u32 = 0x34325241; // 'AR24'
pub const drm_format_xrgb8888: u32 = 0x34325258; // 'XR24'
pub const drm_format_abgr8888: u32 = 0x34324241; // 'AB24'
pub const drm_format_xbgr8888: u32 = 0x34324258; // 'XB24'
/// 'NV12': an 8-bit Y plane, then an interleaved CbCr plane at half size each way. Only
/// `ggfx_image_import_dmabuf_nv12` imports it; `ggfx_image_import_dmabuf` rejects it.
pub const drm_format_nv12: u32 = 0x3231564e;

// macOS IOSurface & Windows D3D shared texture external image constants (optional exports;
// discovered by symbol; the ABI version is unchanged)
pub const external_max_formats: u32 = 8;
pub const external_image_flag_opaque: u32 = 1 << 0;

// NV12 (two-plane YCbCr 4:2:0) external image constants (optional exports as well; discovered
// by symbol; the ABI version is unchanged).

/// `ExternalNV12Out.yuv_matrix`: the YCbCr-to-RGB matrix the surface's own metadata names;
/// `yuv_matrix_default` where it names none.
pub const yuv_matrix_default: u32 = 0;
pub const yuv_matrix_bt601: u32 = 1;
pub const yuv_matrix_bt709: u32 = 2;
pub const yuv_matrix_bt2020: u32 = 3;

/// `ExternalNV12Out.yuv_range`: the sample range the surface's own metadata names;
/// `yuv_range_default` where it names none.
pub const yuv_range_default: u32 = 0;
/// Y in 16..235, Cb and Cr in 16..240.
pub const yuv_range_limited: u32 = 1;
/// Y, Cb and Cr in 0..255.
pub const yuv_range_full: u32 = 2;

/// `MetalExternalInfo` / `DX12ExternalInfo` NV12 flags: the device imports NV12 through the
/// `_nv12` export. The flags are where a `reserved: u32` was, which older drivers leave 0 and
/// older callers do not read.
pub const external_nv12_flag_supported: u32 = 1 << 0;

pub const Rect = extern struct {
    x0: i32,
    y0: i32,
    x1: i32,
    y1: i32,

    pub fn eql(a: Rect, b: Rect) bool {
        return a.x0 == b.x0 and a.y0 == b.y0 and a.x1 == b.x1 and a.y1 == b.y1;
    }

    /// A rect known to lie inside a `w` x `h` image, as unsigned origin and extent.
    pub const Valid = struct {
        x0: u32,
        y0: u32,
        dx: u32,
        dy: u32,
    };

    /// Returns null when the rect is inverted or reaches outside `w` x `h`.
    /// Empty rects are accepted.
    pub fn validate(r: Rect, w: u32, h: u32) ?Valid {
        if (r.x0 < 0 or r.y0 < 0 or r.x1 < r.x0 or r.y1 < r.y0) return null;
        const x0: u32 = @intCast(r.x0);
        const y0: u32 = @intCast(r.y0);
        const x1: u32 = @intCast(r.x1);
        const y1: u32 = @intCast(r.y1);
        if (x1 > w or y1 > h) return null;
        return .{
            .x0 = x0,
            .y0 = y0,
            .dx = x1 - x0,
            .dy = y1 - y0,
        };
    }
};

pub const Blend = extern struct {
    pub const max_factor: u8 = 10;
    pub const max_op: u8 = 4;

    src_rgb: u8,
    src_a: u8,
    dst_rgb: u8,
    dst_a: u8,
    op_rgb: u8,
    op_a: u8,

    pub fn eql(a: Blend, b: Blend) bool {
        return a.src_rgb == b.src_rgb and
            a.src_a == b.src_a and
            a.dst_rgb == b.dst_rgb and
            a.dst_a == b.dst_a and
            a.op_rgb == b.op_rgb and
            a.op_a == b.op_a;
    }

    pub fn isValid(self: Blend) bool {
        return self.src_rgb <= max_factor and
            self.src_a <= max_factor and
            self.dst_rgb <= max_factor and
            self.dst_a <= max_factor and
            self.op_rgb <= max_op and
            self.op_a <= max_op;
    }
};

pub const RenderState = extern struct {
    depth_func: u8 = 0,
    depth_write: u8 = 0,
    cull_mode: u8 = 0,
    reserved: u8 = 0,

    pub fn eql(a: RenderState, b: RenderState) bool {
        return a.depth_func == b.depth_func and
            a.depth_write == b.depth_write and
            a.cull_mode == b.cull_mode;
    }

    pub fn isValid(self: RenderState) bool {
        return self.depth_func <= @backingInt(DepthFunc.always) and
            self.depth_write <= 1 and
            self.cull_mode <= @backingInt(CullMode.front);
    }
};

pub const DeviceOptions = extern struct {
    struct_size: u32,
    abi_version: u32,
    backend: u32,
    color_space: u32,
    flags: u32,
    frames_in_flight: u32,
    dx_feature_level: u32,
    main_thread_mode: u32,
    reserved: [2]u64,
};

pub const DriverCaps = extern struct {
    struct_size: u32,
    backend: u32,
    max_image_size: u32,
    flags: u32,
    shader_format: u32,
    shader_version: u32,
    color_space: u32,
    frames_in_flight: u32,
    device_name: [64]u8,
    max_upload_arena_bytes: u64,
    vertex_alignment: u32,
    reserved0: u32,
};

pub const CmdHeader = extern struct {
    op: u8,
    flags: u8,
    aux: u16,
    size: u32,
};

pub const Batch = extern struct {
    struct_size: u32,
    cmd_count: u32,
    cmds: ?[*]const u8,
    cmds_len: u64,
    payload: ?[*]const u8,
    payload_len: u64,
    sequence: u64,
};

pub const SubmitResult = extern struct {
    flags: u32,
    presented_surfaces: u32,
    completed_frames: u64,
    reserved: u64,
};

pub const ShaderStage = extern struct {
    code: ?[*]const u8,
    code_len: u64,
    entry: ?[*:0]const u8,
    entry_len: u32,
    reserved: u32,
};

pub const ShaderDesc = extern struct {
    struct_size: u32,
    format: u32,
    texture_count: u32,
    user_uniform_dwords: u32,
    flags: u32,
    reserved: u32,
    vertex: ShaderStage,
    fragment: ShaderStage,
};

pub const SurfaceDesc = extern struct {
    struct_size: u32,
    kind: u32,
    flags: u32,
    reserved: u32,
    handle1: u64,
    handle2: u64,
    width_hint: u32,
    height_hint: u32,
};

pub const SurfaceCaps = extern struct {
    struct_size: u32,
    flags: u32,
    native_format: u32,
    reserved: u32,
};

pub const ReadRegion = extern struct {
    rect: Rect,
    dst: ?[*]u8,
    dst_len: u64,
};

pub const DebugStats = extern struct {
    live_images: u64,
    live_shaders: u64,
    live_surfaces: u64,
    live_pipelines: u64,
    submits: u64,
    draws: u64,
    binds_skipped: u64,
    uploaded_bytes: u64,
};

/// `NativeLoop.kind`: the content turns clockwise, once around per period.
pub const native_loop_rotate: u32 = 0;
/// `NativeLoop.kind`: the content's opacity eases from 1 to `min_opacity` and back per period.
pub const native_loop_pulse: u32 = 1;
/// `NativeLoop.kind`: the content moves down by `hop_px` and back per period.
pub const native_loop_hop: u32 = 2;

/// A looping visual the system's compositor shows and animates over a surface, a spinner or a
/// pulsing placeholder, so that the app submits no GPU work while only loops move. Rectangles
/// are in the surface's pixels from its top left, as damage is.
pub const NativeLoop = extern struct {
    /// Names the loop across calls, so that its layers and its animation's phase are kept when
    /// it moves or resizes. 0 names it by its place in the list.
    id: u64,
    bounds: Rect,
    /// What of the loop shows; empty shows all of it within the surface.
    clip: Rect,
    /// Pixels per point.
    scale: f64,
    /// Names the sprite's pixels for the driver's cache; 0 lets the pixels name themselves.
    sprite_id: u64,
    /// `sprite_height` rows of `sprite_width` premultiplied RGBA pixels, `sprite_stride` bytes
    /// apart, tinted with `color`; null shows a rectangle of `color` with `corner_radius`.
    /// Read only during the call.
    sprite: ?[*]const u8,
    sprite_width: u32,
    sprite_height: u32,
    sprite_stride: u32,
    /// Red, green, blue and alpha, not premultiplied.
    color: [4]u8,
    /// Corner radius of `clip`, in pixels.
    clip_radius: f32,
    corner_radius: f32,
    /// One of the `native_loop_*` kinds; a loop of another kind is shown still.
    kind: u32,
    min_opacity: f32,
    period_ns: u64,
    /// How far into its period the loop is now.
    phase_ns: u64,
    hop_px: f32,
    reserved: u32,
};

/// `MotionTrack.property`: what of a layer a track moves.
pub const motion_opacity: u8 = 0;
/// In pixels along the axes of what holds the layer; rotation and scale do not turn them.
pub const motion_translate_x: u8 = 1;
pub const motion_translate_y: u8 = 2;
/// About the layer's anchor, both ways alike. A layer has either this or the two below.
pub const motion_scale: u8 = 3;
pub const motion_scale_x: u8 = 4;
pub const motion_scale_y: u8 = 5;
/// About the layer's anchor, in radians, clockwise on the screen.
pub const motion_rotate: u8 = 6;
/// Which frame of `motion_content_frames` shows. The track's values are frames, counted from 0
/// and held within those there are, each of which shows from its time until the next one's: it
/// jumps, and has no easings. The last value, at time 1, is the one before it over again. Only
/// a layer of `motion_content_frames` has such a track; with none the first frame shows.
pub const motion_frame: u8 = 7;
pub const motion_property_count: u8 = 8;

/// `MotionEase.kind`: at a constant rate.
pub const motion_ease_linear: u32 = 0;
/// The earlier value until the later one's time, then the later.
pub const motion_ease_step: u32 = 1;
/// As CSS's cubic-bezier(x1, y1, x2, y2).
pub const motion_ease_bezier: u32 = 2;

/// `MotionTrack.flags`: every other pass runs backwards.
pub const motion_track_alternate: u8 = 1 << 0;
/// The first value shows before the first pass and the last after the last one; otherwise the
/// property is at rest then.
pub const motion_track_hold: u8 = 1 << 1;
/// Given again with the same fields but `begin_ns`, the track goes on as it was whatever
/// `begin_ns` says: a loop's.
pub const motion_track_keep_phase: u8 = 1 << 2;

/// `MotionLayer.content`: nothing, a layer that only holds others.
pub const motion_content_none: u32 = 0;
/// A rectangle of `color` with corners of `corner_radius`.
pub const motion_content_rect: u32 = 1;
/// The sprite's pixels multiplied by `color`; a `color` all zero leaves them as they are.
pub const motion_content_sprite: u32 = 2;
/// An image the GPU drew. No driver shows one yet.
pub const motion_content_image: u32 = 3;
/// Frames shown one at a time, multiplied by `color` as a sprite is: `sprite` points at
/// `sprite_stride` `MotionFrame`s of `sprite_width` by `sprite_height` pixels each.
pub const motion_content_frames: u32 = 4;

/// `ggfx_surface_motion_caps`: layers of no content, rectangles and sprites, with any tracks.
pub const motion_caps_tracks: u32 = 1 << 0;
/// `motion_content_image`.
pub const motion_caps_images: u32 = 1 << 1;
/// `motion_commit_now`.
pub const motion_caps_commit_now: u32 = 1 << 2;
/// `motion_content_frames` and tracks of `motion_frame`.
pub const motion_caps_frames: u32 = 1 << 3;
pub const motion_caps_clip_fade: u32 = 1 << 4;
/// Resident keyed sprites and flip books (`sprite == null` with non-zero `sprite_id` and
/// `sprite_version`), plus `ggfx_surface_has_motion_sprite` and `ggfx_surface_motion_frames_count`.
pub const motion_caps_resident_sprites: u32 = 1 << 5;

/// `ggfx_surface_set_motion_layers` flags: the layers show before the call returns, with no
/// frame and no GPU work, rather than with the surface's next present. A surface that shows
/// nothing, hidden or not presented yet, shows them with its next present all the same.
pub const motion_commit_now: u32 = 1 << 0;

/// The most values a `MotionTrack` has.
pub const motion_max_keys: u32 = 1024;

/// The most frames of `motion_content_frames`.
pub const motion_max_frames: u32 = 4096;
/// The most pixels, wide or high, of the one image the driver keeps the frames of a layer in:
/// side by side, with a pixel around each.
pub const motion_max_frames_side: u32 = 8192;

/// One frame of `motion_content_frames`: rows of premultiplied RGBA pixels, `stride` bytes
/// apart. Read only during the call.
pub const MotionFrame = extern struct {
    pixels: ?[*]const u8,
    stride: u32,
    reserved: u32,
};

/// How a track gets from one value to the next.
pub const MotionEase = extern struct {
    /// One of the `motion_ease_*` kinds.
    kind: u32,
    /// The control points of `motion_ease_bezier`; `x1` and `x2` within 0 and 1.
    x1: f32,
    y1: f32,
    x2: f32,
    y2: f32,
};

/// Moves one property of a `MotionLayer` through `values` over `duration_ns`, as the system's
/// compositor computes it. The arrays are read only during the call.
pub const MotionTrack = extern struct {
    /// `count` values. One holds the property there with no motion, and the fields after
    /// `flags` are ignored.
    values: ?[*]const f32,
    /// When in a pass, 0 to 1, each value is reached: `count` of them, the first 0, the last
    /// 1, none before the one it follows. Null spaces the values evenly.
    times: ?[*]const f32,
    /// `count - 1` easings, each between a value and the next. Null is linear throughout.
    eases: ?[*]const MotionEase,
    count: u32,
    /// One of the `motion_*` properties.
    property: u8,
    /// `motion_track_*`.
    flags: u8,
    reserved: u16,
    /// How long one pass takes.
    duration_ns: u64,
    /// How many passes run; 0 means 1, infinity without end.
    repeat: f64,
    /// When the first pass starts, from the moment of the call: before 0 it has started.
    begin_ns: i64,
};

/// Something the system's compositor shows over a surface and moves by itself, so that the app
/// submits no GPU work while only such layers move. Lengths are in the surface's pixels.
pub const MotionLayer = extern struct {
    /// Names the layer across calls, so that it keeps its layers and its running tracks. 0
    /// names it by its place in the list. IDs are unique in a list.
    id: u64,
    /// The ID of the layer this one is in, which precedes it in the list; 0 for the surface.
    /// A layer moves, scales, turns and fades with its parent.
    parent: u64,
    /// Where the layer is with every track at rest, from the top left of the surface or of its
    /// parent's frame. It may be empty, for a layer that only holds others.
    frame: Rect,
    /// What of the layer and of those in it shows, in `frame`'s coordinates; it does not move
    /// with the layer. Empty with no `clip_radius` or `clip_fade` is no clip.
    clip: Rect,
    /// Pixels per point; 0 or less takes the first layer's, or 1.
    scale: f64,
    /// The point the layer scales and turns about, from `frame`'s top left. It may lie outside.
    anchor_x: f32,
    anchor_y: f32,
    /// Corner radius of `clip`; with `clip` empty, of `frame`.
    clip_radius: f32,
    corner_radius: f32,
    /// Red, green, blue and alpha, not premultiplied.
    color: [4]u8,
    /// One of the `motion_content_*` kinds.
    content: u32,
    /// Name the sprite's pixels: the driver does not read pixels it was given under the same
    /// name and size before, in the call before this one or in its cache. `sprite_id` 0 lets
    /// the pixels name themselves, which are then read at every call.
    sprite_id: u64,
    sprite_version: u64,
    /// `sprite_height` rows of `sprite_width` premultiplied RGBA pixels, `sprite_stride` bytes
    /// apart. Read only during the call. For `motion_content_frames` it points at
    /// `sprite_stride` `MotionFrame`s instead, each of `sprite_width` by `sprite_height`
    /// pixels. May be null (with `sprite_width == 0` and `sprite_height == 0`) when both
    /// `sprite_id` and `sprite_version` are non-zero to reference a sprite or flip book already
    /// resident on the surface (for `motion_content_frames`, a non-zero `sprite_stride` then
    /// verifies the expected frame count).
    sprite: ?[*]const u8,
    sprite_width: u32,
    sprite_height: u32,
    sprite_stride: u32,
    track_count: u32,
    /// `track_count` tracks, one a property at most.
    tracks: ?[*]const MotionTrack,
    /// Top, bottom, left, right in pixels. Zero leaves an edge hard.
    clip_fade: [4]f32 = @splat(0),
};

/// `MemoryStats.flags`: `device_allocated_bytes` is the device's own count.
pub const memory_stats_device_allocated: u32 = 1 << 0;

/// What a device holds on the GPU, for a host to set beside the OS's memory report.
/// `struct_size` is set by the caller to the size it knows; every field is bytes or a count.
pub const MemoryStats = extern struct {
    struct_size: u32,
    flags: u32,
    /// Everything the graphics API says the device has allocated (Metal:
    /// `MTLDevice.currentAllocatedSize`), with `memory_stats_device_allocated` set in `flags`.
    device_allocated_bytes: u64,
    /// Textures of the live offscreen images, their depth attachments included.
    image_bytes: u64,
    image_count: u64,
    /// Textures of disposed images that a submission not yet reclaimed may still hold: an upper
    /// bound, as the driver lets go of them at once and the GPU frees them once it is done.
    released_image_bytes: u64,
    /// Idle buffers kept for reuse.
    pooled_buffer_bytes: u64,
    pooled_buffer_count: u64,
    /// Buffers of submissions not yet reclaimed, the frame's upload buffer among them, as of
    /// the last submission: they return to the pool once the GPU completes and a later
    /// submission reclaims them.
    in_flight_buffer_bytes: u64,
    in_flight_buffer_count: u64,
    in_flight_submissions: u64,
    /// The shared upload arena the host writes vertices and pixels into.
    upload_arena_bytes: u64,
    /// The buffer kept for reading pixels back.
    readback_buffer_bytes: u64,
    /// Command buffers committed to the GPU since the device was created. Read twice, it
    /// tells whether anything was submitted in between: the OS keeps its own GPU working
    /// memory for a process for as long as it keeps submitting.
    committed_command_buffers: u64,
};

pub const UploadArena = extern struct {
    struct_size: u32,
    arena_id: u32,
    ptr: ?[*]u8,
    capacity: u64,
    alignment: u32,
    flags: u32,
    row_pitch_alignment: u32,
    /// Optional uniform buffer offset alignment (power of 2, >= 16); 0 falls back to `alignment`.
    /// Kept named `reserved` for ABI v3 source compatibility across backends.
    reserved: u32,
};

pub const DMABufPlane = extern struct {
    fd: i32,
    stride: u32,
    offset: u32,
    reserved: u32 = 0,
    modifier: u64,
};

pub const DMABufDesc = extern struct {
    struct_size: u32,
    width: u32,
    height: u32,
    fourcc: u32,
    sync_file_fd: i32,
    plane_count: u32,
    planes: [4]DMABufPlane,
};

pub const VulkanDRMModifier = extern struct {
    fourcc: u32,
    reserved: u32 = 0,
    modifier: u64,
};

pub const VulkanDRMInfo = extern struct {
    struct_size: u32,
    available: u32,
    has_render: u32,
    modifier_count: u32,
    render_major: i64,
    render_minor: i64,
};

pub const MetalExternalInfo = extern struct {
    struct_size: u32,
    available: u32,
    supports_opaque: u32,
    supports_shared_event: u32,
    format_count: u32,
    /// OSType pixel formats of single-plane surfaces; never an NV12 one, which the flags tell of.
    formats: [external_max_formats]u32,
    /// `external_nv12_flag_*`. Was `reserved`, always 0.
    nv12_flags: u32 = 0,
};

pub const IOSurfaceDesc = extern struct {
    struct_size: u32,
    flags: u32,
    surface: u64,
    shared_event: u64 = 0,
    shared_event_value: u64 = 0,
};

pub const DX12ExternalInfo = extern struct {
    struct_size: u32,
    available: u32,
    adapter_luid_low: u32,
    adapter_luid_high: i32,
    supports_fence: u32,
    supports_opaque_swizzle: u32,
    format_count: u32,
    /// DXGI_FORMAT values of single-plane formats; never 103 (NV12), which `nv12_flags` tells of.
    formats: [external_max_formats]u32,
    /// `external_nv12_flag_*`. Was `reserved`, always 0.
    nv12_flags: u32 = 0,
};

pub const D3DTextureDesc = extern struct {
    struct_size: u32,
    flags: u32,
    handle: u64,
    fence: u64 = 0,
    fence_value: u64 = 0,
};

/// What `ggfx_image_import_iosurface_nv12`, `ggfx_image_import_d3d_texture_nv12` and
/// `ggfx_image_import_dmabuf_nv12` imported.
pub const ExternalNV12Out = extern struct {
    /// Set by the caller to `@sizeOf(ExternalNV12Out)`, exactly.
    struct_size: u32 = @sizeOf(ExternalNV12Out),
    /// Luma size, each greater than 0.
    width: u32 = 0,
    height: u32 = 0,
    /// Chroma size, `(width + 1) / 2` by `(height + 1) / 2`; 0 for a single-plane image.
    uv_width: u32 = 0,
    uv_height: u32 = 0,
    /// One of `yuv_matrix_*`; 0 for a single-plane image.
    yuv_matrix: u32 = 0,
    /// One of `yuv_range_*`; 0 for a single-plane image.
    yuv_range: u32 = 0,
    reserved: u32 = 0,
};

pub const VerticesHost = extern struct {
    vertices: ?[*]const f32,
    indices: ?[*]const u32,
    reserved: u64 = 0,
};

pub const VerticesShared = extern struct {
    arena_id: u32,
    v_offset: u32,
    v_bytes: u32,
    i_offset: u32,
    i_bytes: u32,
    reserved: u32 = 0,
};

pub const VerticesData = extern union {
    host: VerticesHost,
    shared: VerticesShared,
};

pub const CmdSetVertices = extern struct {
    hdr: CmdHeader,
    vertex_float_count: u32,
    index_count: u32,
    data: VerticesData,
};

pub const QuadInstance = extern struct {
    dst_x0: f32,
    dst_y0: f32,
    dst_x1: f32,
    dst_y1: f32,
    src_x0: f32,
    src_y0: f32,
    src_x1: f32,
    src_y1: f32,
    color_r: f32,
    color_g: f32,
    color_b: f32,
    color_a: f32,
};

pub const QuadsHost = extern struct {
    quads: ?[*]const QuadInstance,
    reserved: u64 = 0,
};

pub const QuadsShared = extern struct {
    arena_id: u32,
    offset: u32,
    bytes: u32,
    reserved: u32 = 0,
};

pub const QuadsData = extern union {
    host: QuadsHost,
    shared: QuadsShared,
};

pub const CmdSetQuads = extern struct {
    hdr: CmdHeader,
    quad_count: u32,
    reserved: u32 = 0,
    data: QuadsData,
};

/// Wire layout of `OP_DRAW_QUADS` matches `CmdDrawTriangles` (`index_offset` is `quad_offset`
/// and each `DrawRegion.index_count` is `quad_count`).
pub const CmdDrawQuads = CmdDrawTriangles;

pub const CmdNewImage = extern struct {
    hdr: CmdHeader,
    id: u32,
    width: u32,
    height: u32,
    internal_width: u32,
    internal_height: u32,
    reserved: u32,
};

pub const CmdNewScreenImage = extern struct {
    hdr: CmdHeader,
    surface_handle: u64,
    id: u32,
    width: u32,
    height: u32,
    reserved: u32,
};

pub const CmdDisposeImage = extern struct {
    hdr: CmdHeader,
    id: u32,
    reserved: u32,
};

pub const CmdDisposeShader = extern struct {
    hdr: CmdHeader,
    id: u32,
    reserved: u32,
};

pub const CmdDisposeSurface = extern struct {
    hdr: CmdHeader,
    surface_handle: u64,
};

pub const PixelsRegion = extern struct {
    rect: Rect,
    payload_offset: u32,
    payload_len: u32,
};

pub const CmdWritePixels = extern struct {
    hdr: CmdHeader,
    image_id: u32,
    count: u32,
};

pub const DrawRegion = extern struct {
    rect: Rect,
    index_count: u32,
    reserved: u32,
};

pub const CmdDrawTriangles = extern struct {
    hdr: CmdHeader,
    dst_id: u32,
    shader_id: u32,
    src_ids: [4]u32,
    index_offset: u32,
    region_count: u32,
    blend: Blend,
    reserved0: u16,
    internal_version: u64,
    user_version: u64,
    internal_offset: u32,
    user_offset: u32,
    user_dwords: u32,
    render_state: RenderState,
};

pub const CmdSetDamage = extern struct {
    hdr: CmdHeader,
    surface_handle: u64,
    count: u32,
    reserved: u32,
};

pub const CmdClearDepth = extern struct {
    hdr: CmdHeader,
    image_id: u32,
    depth: f32,
    rect: Rect,
};

// Exhaustive comptime size and offset assertions (mirrors zig/tests/abi_check.c and zigdriver/abi_test.go).
fn checkSize(comptime T: type, comptime expected: usize) void {
    if (@sizeOf(T) != expected) {
        @compileError(std.fmt.comptimePrint(
            "ABI size mismatch for {s}: got {d}, want {d}",
            .{ @typeName(T), @sizeOf(T), expected },
        ));
    }
}

fn checkAlign(comptime T: type, comptime expected: usize) void {
    if (@alignOf(T) != expected) {
        @compileError(std.fmt.comptimePrint(
            "ABI alignment mismatch for {s}: got {d}, want {d}",
            .{ @typeName(T), @alignOf(T), expected },
        ));
    }
}

fn checkOffset(comptime T: type, comptime field: []const u8, comptime expected: usize) void {
    const actual = @offsetOf(T, field);
    if (actual != expected) {
        @compileError(std.fmt.comptimePrint(
            "ABI offset mismatch for {s}.{s}: got {d}, want {d}",
            .{ @typeName(T), field, actual, expected },
        ));
    }
}

comptime {
    checkSize(Rect, 16);
    checkOffset(Rect, "x0", 0);
    checkOffset(Rect, "y0", 4);
    checkOffset(Rect, "x1", 8);
    checkOffset(Rect, "y1", 12);

    checkSize(Blend, 6);
    checkOffset(Blend, "src_rgb", 0);
    checkOffset(Blend, "src_a", 1);
    checkOffset(Blend, "dst_rgb", 2);
    checkOffset(Blend, "dst_a", 3);
    checkOffset(Blend, "op_rgb", 4);
    checkOffset(Blend, "op_a", 5);

    checkSize(RenderState, 4);
    checkOffset(RenderState, "depth_func", 0);
    checkOffset(RenderState, "depth_write", 1);
    checkOffset(RenderState, "cull_mode", 2);
    checkOffset(RenderState, "reserved", 3);

    checkSize(DeviceOptions, 48);
    checkOffset(DeviceOptions, "struct_size", 0);
    checkOffset(DeviceOptions, "abi_version", 4);
    checkOffset(DeviceOptions, "backend", 8);
    checkOffset(DeviceOptions, "color_space", 12);
    checkOffset(DeviceOptions, "flags", 16);
    checkOffset(DeviceOptions, "frames_in_flight", 20);
    checkOffset(DeviceOptions, "dx_feature_level", 24);
    checkOffset(DeviceOptions, "main_thread_mode", 28);
    checkOffset(DeviceOptions, "reserved", 32);

    checkSize(DriverCaps, 112);
    checkOffset(DriverCaps, "struct_size", 0);
    checkOffset(DriverCaps, "backend", 4);
    checkOffset(DriverCaps, "max_image_size", 8);
    checkOffset(DriverCaps, "flags", 12);
    checkOffset(DriverCaps, "shader_format", 16);
    checkOffset(DriverCaps, "shader_version", 20);
    checkOffset(DriverCaps, "color_space", 24);
    checkOffset(DriverCaps, "frames_in_flight", 28);
    checkOffset(DriverCaps, "device_name", 32);
    checkOffset(DriverCaps, "max_upload_arena_bytes", 96);
    checkOffset(DriverCaps, "vertex_alignment", 104);
    checkOffset(DriverCaps, "reserved0", 108);

    checkSize(CmdHeader, 8);
    checkOffset(CmdHeader, "op", 0);
    checkOffset(CmdHeader, "flags", 1);
    checkOffset(CmdHeader, "aux", 2);
    checkOffset(CmdHeader, "size", 4);

    checkSize(Batch, 48);
    checkOffset(Batch, "struct_size", 0);
    checkOffset(Batch, "cmd_count", 4);
    checkOffset(Batch, "cmds", 8);
    checkOffset(Batch, "cmds_len", 16);
    checkOffset(Batch, "payload", 24);
    checkOffset(Batch, "payload_len", 32);
    checkOffset(Batch, "sequence", 40);

    checkSize(SubmitResult, 24);
    checkOffset(SubmitResult, "flags", 0);
    checkOffset(SubmitResult, "presented_surfaces", 4);
    checkOffset(SubmitResult, "completed_frames", 8);
    checkOffset(SubmitResult, "reserved", 16);

    checkSize(ShaderStage, 32);
    checkOffset(ShaderStage, "code", 0);
    checkOffset(ShaderStage, "code_len", 8);
    checkOffset(ShaderStage, "entry", 16);
    checkOffset(ShaderStage, "entry_len", 24);
    checkOffset(ShaderStage, "reserved", 28);

    checkSize(ShaderDesc, 88);
    checkOffset(ShaderDesc, "struct_size", 0);
    checkOffset(ShaderDesc, "format", 4);
    checkOffset(ShaderDesc, "texture_count", 8);
    checkOffset(ShaderDesc, "user_uniform_dwords", 12);
    checkOffset(ShaderDesc, "flags", 16);
    checkOffset(ShaderDesc, "reserved", 20);
    checkOffset(ShaderDesc, "vertex", 24);
    checkOffset(ShaderDesc, "fragment", 56);

    checkSize(SurfaceDesc, 40);
    checkOffset(SurfaceDesc, "struct_size", 0);
    checkOffset(SurfaceDesc, "kind", 4);
    checkOffset(SurfaceDesc, "flags", 8);
    checkOffset(SurfaceDesc, "reserved", 12);
    checkOffset(SurfaceDesc, "handle1", 16);
    checkOffset(SurfaceDesc, "handle2", 24);
    checkOffset(SurfaceDesc, "width_hint", 32);
    checkOffset(SurfaceDesc, "height_hint", 36);

    checkSize(SurfaceCaps, 16);
    checkOffset(SurfaceCaps, "struct_size", 0);
    checkOffset(SurfaceCaps, "flags", 4);
    checkOffset(SurfaceCaps, "native_format", 8);
    checkOffset(SurfaceCaps, "reserved", 12);

    checkSize(ReadRegion, 32);
    checkOffset(ReadRegion, "rect", 0);
    checkOffset(ReadRegion, "dst", 16);
    checkOffset(ReadRegion, "dst_len", 24);

    checkSize(DebugStats, 64);
    checkOffset(DebugStats, "live_images", 0);
    checkOffset(DebugStats, "live_shaders", 8);
    checkOffset(DebugStats, "live_surfaces", 16);
    checkOffset(DebugStats, "live_pipelines", 24);
    checkOffset(DebugStats, "submits", 32);
    checkOffset(DebugStats, "draws", 40);
    checkOffset(DebugStats, "binds_skipped", 48);
    checkOffset(DebugStats, "uploaded_bytes", 56);

    checkSize(NativeLoop, 120);
    checkOffset(NativeLoop, "id", 0);
    checkOffset(NativeLoop, "bounds", 8);
    checkOffset(NativeLoop, "clip", 24);
    checkOffset(NativeLoop, "scale", 40);
    checkOffset(NativeLoop, "sprite_id", 48);
    checkOffset(NativeLoop, "sprite", 56);
    checkOffset(NativeLoop, "sprite_width", 64);
    checkOffset(NativeLoop, "sprite_height", 68);
    checkOffset(NativeLoop, "sprite_stride", 72);
    checkOffset(NativeLoop, "color", 76);
    checkOffset(NativeLoop, "clip_radius", 80);
    checkOffset(NativeLoop, "corner_radius", 84);
    checkOffset(NativeLoop, "kind", 88);
    checkOffset(NativeLoop, "min_opacity", 92);
    checkOffset(NativeLoop, "period_ns", 96);
    checkOffset(NativeLoop, "phase_ns", 104);
    checkOffset(NativeLoop, "hop_px", 112);

    checkSize(MotionEase, 20);
    checkOffset(MotionEase, "kind", 0);
    checkOffset(MotionEase, "x1", 4);
    checkOffset(MotionEase, "y2", 16);

    checkSize(MotionTrack, 56);
    checkOffset(MotionTrack, "values", 0);
    checkOffset(MotionTrack, "times", 8);
    checkOffset(MotionTrack, "eases", 16);
    checkOffset(MotionTrack, "count", 24);
    checkOffset(MotionTrack, "property", 28);
    checkOffset(MotionTrack, "flags", 29);
    checkOffset(MotionTrack, "duration_ns", 32);
    checkOffset(MotionTrack, "repeat", 40);
    checkOffset(MotionTrack, "begin_ns", 48);

    checkSize(MotionLayer, 144);
    checkOffset(MotionLayer, "clip_fade", 128);
    checkOffset(MotionLayer, "id", 0);
    checkOffset(MotionLayer, "parent", 8);
    checkOffset(MotionLayer, "frame", 16);
    checkOffset(MotionLayer, "clip", 32);
    checkOffset(MotionLayer, "scale", 48);
    checkOffset(MotionLayer, "anchor_x", 56);
    checkOffset(MotionLayer, "anchor_y", 60);
    checkOffset(MotionLayer, "clip_radius", 64);
    checkOffset(MotionLayer, "corner_radius", 68);
    checkOffset(MotionLayer, "color", 72);
    checkOffset(MotionLayer, "content", 76);
    checkOffset(MotionLayer, "sprite_id", 80);
    checkOffset(MotionLayer, "sprite_version", 88);
    checkOffset(MotionLayer, "sprite", 96);
    checkOffset(MotionLayer, "sprite_width", 104);
    checkOffset(MotionLayer, "sprite_height", 108);
    checkOffset(MotionLayer, "sprite_stride", 112);
    checkOffset(MotionLayer, "track_count", 116);
    checkOffset(MotionLayer, "tracks", 120);

    checkSize(MemoryStats, 104);
    checkOffset(MemoryStats, "struct_size", 0);
    checkOffset(MemoryStats, "flags", 4);
    checkOffset(MemoryStats, "device_allocated_bytes", 8);
    checkOffset(MemoryStats, "image_bytes", 16);
    checkOffset(MemoryStats, "image_count", 24);
    checkOffset(MemoryStats, "released_image_bytes", 32);
    checkOffset(MemoryStats, "pooled_buffer_bytes", 40);
    checkOffset(MemoryStats, "pooled_buffer_count", 48);
    checkOffset(MemoryStats, "in_flight_buffer_bytes", 56);
    checkOffset(MemoryStats, "in_flight_buffer_count", 64);
    checkOffset(MemoryStats, "in_flight_submissions", 72);
    checkOffset(MemoryStats, "upload_arena_bytes", 80);
    checkOffset(MemoryStats, "readback_buffer_bytes", 88);
    checkOffset(MemoryStats, "committed_command_buffers", 96);

    checkSize(UploadArena, 40);
    checkOffset(UploadArena, "struct_size", 0);
    checkOffset(UploadArena, "arena_id", 4);
    checkOffset(UploadArena, "ptr", 8);
    checkOffset(UploadArena, "capacity", 16);
    checkOffset(UploadArena, "alignment", 24);
    checkOffset(UploadArena, "flags", 28);
    checkOffset(UploadArena, "row_pitch_alignment", 32);
    checkOffset(UploadArena, "reserved", 36);

    checkSize(VerticesHost, 24);
    checkOffset(VerticesHost, "vertices", 0);
    checkOffset(VerticesHost, "indices", 8);
    checkOffset(VerticesHost, "reserved", 16);

    checkSize(VerticesShared, 24);
    checkOffset(VerticesShared, "arena_id", 0);
    checkOffset(VerticesShared, "v_offset", 4);
    checkOffset(VerticesShared, "v_bytes", 8);
    checkOffset(VerticesShared, "i_offset", 12);
    checkOffset(VerticesShared, "i_bytes", 16);
    checkOffset(VerticesShared, "reserved", 20);

    checkSize(CmdSetVertices, 40);
    checkOffset(CmdSetVertices, "hdr", 0);
    checkOffset(CmdSetVertices, "vertex_float_count", 8);
    checkOffset(CmdSetVertices, "index_count", 12);
    checkOffset(CmdSetVertices, "data", 16);

    checkSize(CmdNewImage, 32);
    checkOffset(CmdNewImage, "hdr", 0);
    checkOffset(CmdNewImage, "id", 8);
    checkOffset(CmdNewImage, "width", 12);
    checkOffset(CmdNewImage, "height", 16);
    checkOffset(CmdNewImage, "internal_width", 20);
    checkOffset(CmdNewImage, "internal_height", 24);
    checkOffset(CmdNewImage, "reserved", 28);

    checkSize(CmdNewScreenImage, 32);
    checkOffset(CmdNewScreenImage, "hdr", 0);
    checkOffset(CmdNewScreenImage, "surface_handle", 8);
    checkOffset(CmdNewScreenImage, "id", 16);
    checkOffset(CmdNewScreenImage, "width", 20);
    checkOffset(CmdNewScreenImage, "height", 24);
    checkOffset(CmdNewScreenImage, "reserved", 28);

    checkSize(CmdDisposeImage, 16);
    checkOffset(CmdDisposeImage, "hdr", 0);
    checkOffset(CmdDisposeImage, "id", 8);
    checkOffset(CmdDisposeImage, "reserved", 12);

    checkSize(CmdDisposeShader, 16);
    checkOffset(CmdDisposeShader, "hdr", 0);
    checkOffset(CmdDisposeShader, "id", 8);
    checkOffset(CmdDisposeShader, "reserved", 12);

    checkSize(CmdDisposeSurface, 16);
    checkOffset(CmdDisposeSurface, "hdr", 0);
    checkOffset(CmdDisposeSurface, "surface_handle", 8);

    checkSize(PixelsRegion, 24);
    checkOffset(PixelsRegion, "rect", 0);
    checkOffset(PixelsRegion, "payload_offset", 16);
    checkOffset(PixelsRegion, "payload_len", 20);

    checkSize(CmdWritePixels, 16);
    checkOffset(CmdWritePixels, "hdr", 0);
    checkOffset(CmdWritePixels, "image_id", 8);
    checkOffset(CmdWritePixels, "count", 12);

    checkSize(DrawRegion, 24);
    checkOffset(DrawRegion, "rect", 0);
    checkOffset(DrawRegion, "index_count", 16);
    checkOffset(DrawRegion, "reserved", 20);

    checkSize(CmdDrawTriangles, 80);
    checkOffset(CmdDrawTriangles, "hdr", 0);
    checkOffset(CmdDrawTriangles, "dst_id", 8);
    checkOffset(CmdDrawTriangles, "shader_id", 12);
    checkOffset(CmdDrawTriangles, "src_ids", 16);
    checkOffset(CmdDrawTriangles, "index_offset", 32);
    checkOffset(CmdDrawTriangles, "region_count", 36);
    checkOffset(CmdDrawTriangles, "blend", 40);
    checkOffset(CmdDrawTriangles, "reserved0", 46);
    checkOffset(CmdDrawTriangles, "internal_version", 48);
    checkOffset(CmdDrawTriangles, "user_version", 56);
    checkOffset(CmdDrawTriangles, "internal_offset", 64);
    checkOffset(CmdDrawTriangles, "user_offset", 68);
    checkOffset(CmdDrawTriangles, "user_dwords", 72);
    checkOffset(CmdDrawTriangles, "render_state", 76);

    checkSize(CmdSetDamage, 24);
    checkOffset(CmdSetDamage, "hdr", 0);
    checkOffset(CmdSetDamage, "surface_handle", 8);
    checkOffset(CmdSetDamage, "count", 16);
    checkOffset(CmdSetDamage, "reserved", 20);

    checkSize(CmdClearDepth, 32);
    checkOffset(CmdClearDepth, "hdr", 0);
    checkOffset(CmdClearDepth, "image_id", 8);
    checkOffset(CmdClearDepth, "depth", 12);
    checkOffset(CmdClearDepth, "rect", 16);

    checkSize(QuadInstance, 48);
    checkOffset(QuadInstance, "dst_x0", 0);
    checkOffset(QuadInstance, "src_x0", 16);
    checkOffset(QuadInstance, "color_r", 32);

    checkSize(QuadsHost, 16);
    checkOffset(QuadsHost, "quads", 0);
    checkOffset(QuadsHost, "reserved", 8);

    checkSize(QuadsShared, 16);
    checkOffset(QuadsShared, "arena_id", 0);
    checkOffset(QuadsShared, "offset", 4);
    checkOffset(QuadsShared, "bytes", 8);
    checkOffset(QuadsShared, "reserved", 12);

    checkSize(CmdSetQuads, 32);
    checkOffset(CmdSetQuads, "hdr", 0);
    checkOffset(CmdSetQuads, "quad_count", 8);
    checkOffset(CmdSetQuads, "reserved", 12);
    checkOffset(CmdSetQuads, "data", 16);

    checkSize(DMABufPlane, 24);
    checkOffset(DMABufPlane, "fd", 0);
    checkOffset(DMABufPlane, "stride", 4);
    checkOffset(DMABufPlane, "offset", 8);
    checkOffset(DMABufPlane, "reserved", 12);
    checkOffset(DMABufPlane, "modifier", 16);

    checkSize(DMABufDesc, 120);
    checkOffset(DMABufDesc, "struct_size", 0);
    checkOffset(DMABufDesc, "width", 4);
    checkOffset(DMABufDesc, "height", 8);
    checkOffset(DMABufDesc, "fourcc", 12);
    checkOffset(DMABufDesc, "sync_file_fd", 16);
    checkOffset(DMABufDesc, "plane_count", 20);
    checkOffset(DMABufDesc, "planes", 24);

    checkSize(VulkanDRMModifier, 16);
    checkOffset(VulkanDRMModifier, "fourcc", 0);
    checkOffset(VulkanDRMModifier, "reserved", 4);
    checkOffset(VulkanDRMModifier, "modifier", 8);

    checkSize(VulkanDRMInfo, 32);
    checkOffset(VulkanDRMInfo, "struct_size", 0);
    checkOffset(VulkanDRMInfo, "available", 4);
    checkOffset(VulkanDRMInfo, "has_render", 8);
    checkOffset(VulkanDRMInfo, "modifier_count", 12);
    checkOffset(VulkanDRMInfo, "render_major", 16);
    checkOffset(VulkanDRMInfo, "render_minor", 24);

    checkSize(MetalExternalInfo, 56);
    checkAlign(MetalExternalInfo, 4);
    checkOffset(MetalExternalInfo, "struct_size", 0);
    checkOffset(MetalExternalInfo, "available", 4);
    checkOffset(MetalExternalInfo, "supports_opaque", 8);
    checkOffset(MetalExternalInfo, "supports_shared_event", 12);
    checkOffset(MetalExternalInfo, "format_count", 16);
    checkOffset(MetalExternalInfo, "formats", 20);
    checkOffset(MetalExternalInfo, "nv12_flags", 52);

    checkSize(IOSurfaceDesc, 32);
    checkAlign(IOSurfaceDesc, 8);
    checkOffset(IOSurfaceDesc, "struct_size", 0);
    checkOffset(IOSurfaceDesc, "flags", 4);
    checkOffset(IOSurfaceDesc, "surface", 8);
    checkOffset(IOSurfaceDesc, "shared_event", 16);
    checkOffset(IOSurfaceDesc, "shared_event_value", 24);

    checkSize(DX12ExternalInfo, 64);
    checkAlign(DX12ExternalInfo, 4);
    checkOffset(DX12ExternalInfo, "struct_size", 0);
    checkOffset(DX12ExternalInfo, "available", 4);
    checkOffset(DX12ExternalInfo, "adapter_luid_low", 8);
    checkOffset(DX12ExternalInfo, "adapter_luid_high", 12);
    checkOffset(DX12ExternalInfo, "supports_fence", 16);
    checkOffset(DX12ExternalInfo, "supports_opaque_swizzle", 20);
    checkOffset(DX12ExternalInfo, "format_count", 24);
    checkOffset(DX12ExternalInfo, "formats", 28);
    checkOffset(DX12ExternalInfo, "nv12_flags", 60);

    checkSize(D3DTextureDesc, 32);
    checkAlign(D3DTextureDesc, 8);
    checkOffset(D3DTextureDesc, "struct_size", 0);
    checkOffset(D3DTextureDesc, "flags", 4);
    checkOffset(D3DTextureDesc, "handle", 8);
    checkOffset(D3DTextureDesc, "fence", 16);
    checkOffset(D3DTextureDesc, "fence_value", 24);

    checkSize(ExternalNV12Out, 32);
    checkAlign(ExternalNV12Out, 4);
    checkOffset(ExternalNV12Out, "struct_size", 0);
    checkOffset(ExternalNV12Out, "width", 4);
    checkOffset(ExternalNV12Out, "height", 8);
    checkOffset(ExternalNV12Out, "uv_width", 12);
    checkOffset(ExternalNV12Out, "uv_height", 16);
    checkOffset(ExternalNV12Out, "yuv_matrix", 20);
    checkOffset(ExternalNV12Out, "yuv_range", 24);
    checkOffset(ExternalNV12Out, "reserved", 28);
}

test "abi version and status constants" {
    try std.testing.expectEqual(@as(u32, 3), driver_abi_version);
    try std.testing.expectEqual(@as(u32, 8), external_max_formats);
    try std.testing.expectEqual(@as(u32, 1), external_image_flag_opaque);
    // The NV12 additions leave the ABI version and the pixel formats as they were.
    try std.testing.expectEqual(@as(usize, 2), @typeInfo(PixelFormat).@"enum".field_values.len);
    try std.testing.expectEqual(@as(u32, 0), @backingInt(PixelFormat.rgba8));
    try std.testing.expectEqual(@as(u32, 1), @backingInt(PixelFormat.a8));
    try std.testing.expectEqual(@as(i32, 0), @backingInt(Status.ok));
    try std.testing.expectEqual(@as(i32, 13), @backingInt(Status.err_leak_detected));
    try std.testing.expectEqual(@as(u32, 255), @backingInt(Backend.null));
    try std.testing.expectEqual(@as(u8, 10), @backingInt(Op.clear_depth));
    try std.testing.expectEqual(@as(u32, 4), PixelFormat.rgba8.bytesPerPixel());
    try std.testing.expectEqual(@as(u32, 1), PixelFormat.a8.bytesPerPixel());
    try std.testing.expect((RenderState{}).isValid());
    try std.testing.expect((RenderState{ .depth_func = 6, .depth_write = 1, .cull_mode = 2 }).isValid());
    try std.testing.expect(!(RenderState{ .depth_func = 7 }).isValid());
    try std.testing.expect(!(RenderState{ .depth_write = 2 }).isValid());
    try std.testing.expect(!(RenderState{ .cull_mode = 3 }).isValid());

    try std.testing.expect((Blend{ .src_rgb = 0, .src_a = 10, .dst_rgb = 5, .dst_a = 1, .op_rgb = 0, .op_a = 4 }).isValid());
    try std.testing.expect(!(Blend{ .src_rgb = 11, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 }).isValid());
    try std.testing.expect(!(Blend{ .src_rgb = 1, .src_a = 11, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 }).isValid());
    try std.testing.expect(!(Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 11, .dst_a = 0, .op_rgb = 0, .op_a = 0 }).isValid());
    try std.testing.expect(!(Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 11, .op_rgb = 0, .op_a = 0 }).isValid());
    try std.testing.expect(!(Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 5, .op_a = 0 }).isValid());
    try std.testing.expect(!(Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 5 }).isValid());
}

test "NV12 external image constants and ExternalNV12Out layout" {
    try std.testing.expectEqual(@as(u32, 0), yuv_matrix_default);
    try std.testing.expectEqual(@as(u32, 1), yuv_matrix_bt601);
    try std.testing.expectEqual(@as(u32, 2), yuv_matrix_bt709);
    try std.testing.expectEqual(@as(u32, 3), yuv_matrix_bt2020);
    try std.testing.expectEqual(@as(u32, 0), yuv_range_default);
    try std.testing.expectEqual(@as(u32, 1), yuv_range_limited);
    try std.testing.expectEqual(@as(u32, 2), yuv_range_full);
    try std.testing.expectEqual(@as(u32, 1), external_nv12_flag_supported);

    // 'NV12' as a little-endian fourcc, and none of the single-plane formats.
    try std.testing.expectEqual(std.mem.readInt(u32, "NV12", .little), drm_format_nv12);
    try std.testing.expectEqual(@as(u32, 0x3231564e), drm_format_nv12);
    for ([_]u32{ drm_format_argb8888, drm_format_xrgb8888, drm_format_abgr8888, drm_format_xbgr8888 }) |single| {
        try std.testing.expect(single != drm_format_nv12);
    }

    // A default-initialized out is what a caller passes: its own size, and nothing else.
    const out: ExternalNV12Out = .{};
    try std.testing.expectEqual(@as(u32, 32), out.struct_size);
    for (std.mem.asBytes(&out)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0), b);

    // The flags took the place of the trailing reserved word: the structs are as large as before.
    try std.testing.expectEqual(@as(usize, 56), @sizeOf(MetalExternalInfo));
    try std.testing.expectEqual(@as(usize, 52), @offsetOf(MetalExternalInfo, "nv12_flags"));
    try std.testing.expectEqual(@as(usize, @sizeOf(MetalExternalInfo) - 4), @offsetOf(MetalExternalInfo, "nv12_flags"));
    try std.testing.expectEqual(@as(usize, 64), @sizeOf(DX12ExternalInfo));
    try std.testing.expectEqual(@as(usize, 60), @offsetOf(DX12ExternalInfo, "nv12_flags"));
    try std.testing.expectEqual(@as(usize, @sizeOf(DX12ExternalInfo) - 4), @offsetOf(DX12ExternalInfo, "nv12_flags"));
    inline for (.{ MetalExternalInfo, DX12ExternalInfo }) |Info| {
        try std.testing.expect(!@hasField(Info, "reserved"));
        try std.testing.expectEqual(u32, @FieldType(Info, "nv12_flags"));
    }
}
