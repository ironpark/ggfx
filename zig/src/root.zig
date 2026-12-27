const std = @import("std");
pub const abi = @import("abi.zig");
pub const errors = @import("errors.zig");
pub const alloc = @import("alloc.zig");
pub const sync = @import("sync.zig");
pub const time = @import("time.zig");
pub const dynlib = @import("dynlib.zig");
pub const handles = @import("handles.zig");
pub const state_cache = @import("state_cache.zig");
pub const upload_arena = @import("upload_arena.zig");
pub const pixel_regions = @import("pixel_regions.zig");
pub const vertex_cache = @import("vertex_cache.zig");
pub const replayer = @import("replayer.zig");
pub const backend = @import("backend.zig");
pub const null_backend = @import("null/backend.zig");

const Diag = errors.Diag;
const Error = errors.Error;

pub const Device = struct {
    alloc_state: alloc.AllocatorState,
    impl: *backend.Impl,
    lost: std.atomic.Value(bool) = .init(false),
    vertices_valid: bool = false,
    active_index_count: u32 = 0,
    active_quad_count: u32 = 0,

    pub fn isLost(self: *const Device) bool {
        return self.lost.load(.acquire);
    }

    pub fn markLost(self: *Device) void {
        self.lost.store(true, .release);
    }

    /// Forgets every binding a batch leaves behind for the next one (SET_VERTICES and SET_QUADS
    /// state). Called wherever the backend's bindings are discarded — `abortBatch`, a
    /// non-intermediate flush, `trim` — so Pass 1 of the next batch never validates a draw
    /// against a binding the backend no longer holds.
    pub fn resetBatchBindings(self: *Device) void {
        self.vertices_valid = false;
        self.active_index_count = 0;
        self.active_quad_count = 0;
    }
};

inline fn enterAutoreleasePool() ?*anyopaque {
    if (@hasDecl(backend.Impl, "enterAutoreleasePool")) {
        return backend.Impl.enterAutoreleasePool();
    }
    return null;
}

inline fn leaveAutoreleasePool(pool: ?*anyopaque) void {
    if (@hasDecl(backend.Impl, "leaveAutoreleasePool")) {
        backend.Impl.leaveAutoreleasePool(pool);
    }
}

/// Two-phase transactional batch execution:
/// - Pass 1 (`validateBatch`) + `HandleUndo` capacity reservation run before `beginBatch`
///   so any malformed batch, handle error, or pre-reservation OOM causes zero backend mutations.
/// - Pass 2 (`executeBatch` + `endBatch`) aborts uncommitted GPU state and rolls back any
///   newly registered image handles in reverse order on recoverable errors, latching terminal
///   device-lost only when `DeviceLost` or unrecoverable backend/WSI failure occurs.
fn runBatch(
    dev: *Device,
    batch: *const abi.Batch,
    mode: abi.FlushMode,
    out_res: *abi.SubmitResult,
    diag: *Diag,
) Error!void {
    const gpa = dev.alloc_state.allocator();

    // Pass 1: zero-mutation full preflight validation before beginBatch.
    const validated = try replayer.validateBatchEx(gpa, dev.impl, batch, dev.active_index_count, dev.active_quad_count, diag);

    // Pre-reserve HandleUndo log capacity before beginBatch so Pass 2 recording cannot OOM.
    var undo: replayer.HandleUndo = .{};
    defer undo.deinit(gpa);
    try undo.ensureCapacity(gpa, validated.new_image_count);

    // Pass 2: execute and commit.
    dev.impl.beginBatch(diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return error.DeviceLost;
        }
        return err;
    };
    replayer.executeBatchEx(dev.impl, &validated, &dev.active_index_count, &dev.active_quad_count, &undo, diag) catch |err| {
        dev.resetBatchBindings();
        const terminal = dev.impl.abortBatch() or err == error.DeviceLost or dev.impl.isDeviceLost();
        if (terminal) {
            dev.markLost();
        } else if (!undo.rollback(dev.impl)) {
            dev.markLost();
        }
        return if (dev.isLost()) error.DeviceLost else err;
    };
    dev.impl.endBatch(mode, out_res, diag) catch |err| {
        dev.resetBatchBindings();
        const terminal = dev.impl.abortBatch() or err == error.DeviceLost or dev.impl.isDeviceLost();
        if (terminal) {
            dev.markLost();
        } else if (!undo.rollback(dev.impl)) {
            dev.markLost();
        }
        return if (dev.isLost()) error.DeviceLost else err;
    };
    if (mode != .intermediate) {
        dev.resetBatchBindings();
    } else {
        dev.vertices_valid = dev.active_index_count > 0;
    }
}

fn checkNotLost(dev: *const Device, diag: *Diag) bool {
    if (dev.isLost()) {
        diag.set("device is lost");
        return false;
    }
    return true;
}

fn parseFlushMode(mode: u32) Error!abi.FlushMode {
    return switch (mode) {
        @backingInt(abi.FlushMode.intermediate) => .intermediate,
        @backingInt(abi.FlushMode.end_frame) => .end_frame,
        @backingInt(abi.FlushMode.present) => .present,
        else => error.InvalidArgument,
    };
}

pub export fn ggfx_abi_version() callconv(.c) u32 {
    return abi.driver_abi_version;
}

pub export fn ggfx_device_create(
    opts_opt: ?*const abi.DeviceOptions,
    out_dev_opt: ?*?*Device,
    out_caps_opt: ?*abi.DriverCaps,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const opts = opts_opt orelse {
        diag.set("opts is null");
        return .err_invalid_argument;
    };
    const out_dev = out_dev_opt orelse {
        diag.set("out_dev is null");
        return .err_invalid_argument;
    };
    const out_caps = out_caps_opt orelse {
        diag.set("out_caps is null");
        return .err_invalid_argument;
    };

    // Validate the caller's ABI version before inspecting full struct size or writing any output
    // struct so a mismatched caller's memory is never touched.
    if (opts.struct_size < @offsetOf(abi.DeviceOptions, "abi_version") + @sizeOf(u32)) {
        diag.print("DeviceOptions struct_size too small: got {d}, want {d}", .{
            opts.struct_size,
            @sizeOf(abi.DeviceOptions),
        });
        return .err_invalid_argument;
    }
    if (opts.abi_version != abi.driver_abi_version) {
        diag.print("ABI version mismatch: got {d}, want {d}", .{
            opts.abi_version,
            abi.driver_abi_version,
        });
        return .err_abi_mismatch;
    }
    if (opts.struct_size != @sizeOf(abi.DeviceOptions)) {
        diag.print("DeviceOptions struct_size mismatch: got {d}, want {d}", .{
            opts.struct_size,
            @sizeOf(abi.DeviceOptions),
        });
        return .err_invalid_argument;
    }

    out_dev.* = null;

    const dev = std.heap.page_allocator.create(Device) catch {
        diag.set("out of memory allocating Device");
        return .err_out_of_memory;
    };
    dev.alloc_state = .init;
    dev.lost = .init(false);
    dev.resetBatchBindings();

    out_caps.* = std.mem.zeroes(abi.DriverCaps);
    const impl = backend.Impl.init(dev.alloc_state.allocator(), opts, out_caps, &diag) catch |err| {
        _ = dev.alloc_state.deinit();
        std.heap.page_allocator.destroy(dev);
        return errors.toStatus(err);
    };
    dev.impl = impl;
    out_dev.* = dev;
    return .ok;
}

pub export fn ggfx_device_destroy(
    dev_opt: ?*Device,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };

    dev.impl.deinit();
    const check = dev.alloc_state.deinit();
    std.heap.page_allocator.destroy(dev);

    if (check == .leak) {
        diag.set("memory leak detected on device destroy");
        return .err_leak_detected;
    }
    return .ok;
}

pub export fn ggfx_device_set_main_thread_mode(
    dev_opt: ?*Device,
    mode: u32,
) callconv(.c) void {
    const dev = dev_opt orelse return;
    if (dev.isLost()) return;
    dev.impl.setMainThreadMode(mode);
}

pub export fn ggfx_device_trim(
    dev_opt: ?*Device,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    dev.resetBatchBindings();
    dev.impl.trim(&diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_submit(
    dev_opt: ?*Device,
    batch_opt: ?*const abi.Batch,
    flush_mode_raw: u32,
    out_res_opt: ?*abi.SubmitResult,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const batch = batch_opt orelse {
        diag.set("batch is null");
        return .err_invalid_argument;
    };
    const out_res = out_res_opt orelse {
        diag.set("out_res is null");
        return .err_invalid_argument;
    };
    out_res.* = std.mem.zeroes(abi.SubmitResult);

    const flush_mode = parseFlushMode(flush_mode_raw) catch {
        diag.print("invalid flush_mode: {d}", .{flush_mode_raw});
        return .err_invalid_argument;
    };

    runBatch(dev, batch, flush_mode, out_res, &diag) catch |err| return errors.toStatus(err);
    return .ok;
}

pub export fn ggfx_create_shader(
    dev_opt: ?*Device,
    shader_id: u32,
    desc_opt: ?*const abi.ShaderDesc,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    if (desc.struct_size != @sizeOf(abi.ShaderDesc)) {
        diag.print("ShaderDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.ShaderDesc),
        });
        return .err_invalid_argument;
    }

    dev.impl.createShader(shader_id, desc, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_read_pixels(
    dev_opt: ?*Device,
    image_id: u32,
    regions_opt: ?[*]const abi.ReadRegion,
    region_count: u32,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const regions: []const abi.ReadRegion = if (region_count == 0)
        &.{}
    else blk: {
        const ptr = regions_opt orelse {
            diag.set("regions is null with non-zero region_count");
            return .err_invalid_argument;
        };
        break :blk ptr[0..region_count];
    };

    dev.impl.readPixels(image_id, regions, &diag) catch |err| {
        dev.resetBatchBindings();
        if (dev.impl.abortBatch() or err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_finish_forced_frame(
    dev_opt: ?*Device,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    dev.impl.finishForcedFrame(&diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_present_on_main_thread(
    dev_opt: ?*Device,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    dev.impl.presentOnMainThread(&diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_present_on_main_thread_no_flush(
    dev_opt: ?*Device,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const res = if (@hasDecl(backend.Impl, "presentOnMainThreadEx"))
        dev.impl.presentOnMainThreadEx(false, &diag)
    else
        dev.impl.presentOnMainThread(&diag);
    res catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_finish_sync_present(
    dev_opt: ?*Device,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    if (!@hasDecl(backend.Impl, "finishSyncPresent")) {
        diag.set("synchronized DirectComposition presents are not supported by this backend");
        return .err_unsupported;
    }
    dev.impl.finishSyncPresent(&diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_present_next_on_main_thread(
    dev_opt: ?*Device,
    flush_flag: u32,
    out_surface_handle_opt: ?*u64,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const out_surface_handle = out_surface_handle_opt orelse {
        diag.set("out_surface_handle is null");
        return .err_invalid_argument;
    };
    out_surface_handle.* = 0;
    if (!@hasDecl(backend.Impl, "presentNextOnMainThread")) {
        dev.impl.presentOnMainThread(&diag) catch |err| {
            if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
                dev.markLost();
                return .err_device_lost;
            }
            return errors.toStatus(err);
        };
        return .ok;
    }
    const handle = dev.impl.presentNextOnMainThread(flush_flag != 0, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    out_surface_handle.* = handle;
    return .ok;
}

pub export fn ggfx_device_is_occluded(dev_opt: ?*Device) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost()) return 0;
    return if (dev.impl.isOccluded()) 1 else 0;
}

pub export fn ggfx_surface_create(
    dev_opt: ?*Device,
    desc_opt: ?*const abi.SurfaceDesc,
    out_surface_handle_opt: ?*u64,
    out_caps_opt: ?*abi.SurfaceCaps,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    const out_surface_handle = out_surface_handle_opt orelse {
        diag.set("out_surface_handle is null");
        return .err_invalid_argument;
    };
    const out_caps = out_caps_opt orelse {
        diag.set("out_caps is null");
        return .err_invalid_argument;
    };
    if (desc.struct_size != @sizeOf(abi.SurfaceDesc)) {
        diag.print("SurfaceDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.SurfaceDesc),
        });
        return .err_invalid_argument;
    }

    out_surface_handle.* = 0;
    out_caps.* = std.mem.zeroes(abi.SurfaceCaps);
    const handle = dev.impl.createSurface(desc, out_caps, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    out_surface_handle.* = handle;
    return .ok;
}

pub export fn ggfx_surface_set_window_state(
    dev_opt: ?*Device,
    surface_handle: u64,
    state_flags: u32,
) callconv(.c) void {
    const dev = dev_opt orelse return;
    if (dev.isLost()) return;
    dev.impl.setWindowState(surface_handle, state_flags);
}

pub export fn ggfx_surface_kept(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost()) return 0;
    return if (dev.impl.surfaceKept(surface_handle)) 1 else 0;
}

pub export fn ggfx_surface_reset_kept(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) void {
    const dev = dev_opt orelse return;
    if (dev.isLost()) return;
    dev.impl.surfaceResetKept(surface_handle);
}

pub export fn ggfx_debug_stats(
    dev_opt: ?*Device,
    out_opt: ?*abi.DebugStats,
) callconv(.c) abi.Status {
    const dev = dev_opt orelse return .err_invalid_argument;
    const out = out_opt orelse return .err_invalid_argument;
    out.* = std.mem.zeroes(abi.DebugStats);
    dev.impl.stats(out);
    return .ok;
}

pub export fn ggfx_surface_supports_loops(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost()) return 0;
    if (!@hasDecl(backend.Impl, "surfaceSupportsLoops")) return 0;
    return @intFromBool(dev.impl.surfaceSupportsLoops(surface_handle));
}

pub export fn ggfx_surface_set_loops(
    dev_opt: ?*Device,
    surface_handle: u64,
    loops: ?[*]const abi.NativeLoop,
    count: u32,
    loop_size: u32,
) callconv(.c) abi.Status {
    const dev = dev_opt orelse return .err_invalid_argument;
    if (dev.isLost()) return .err_device_lost;
    if (loop_size != @sizeOf(abi.NativeLoop)) return .err_invalid_argument;
    if (count != 0 and loops == null) return .err_invalid_argument;
    if (!@hasDecl(backend.Impl, "surfaceSetLoops")) return .err_unsupported;
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);
    const list: []const abi.NativeLoop = if (loops) |p| p[0..count] else &.{};
    dev.impl.surfaceSetLoops(surface_handle, list) catch |err| return errors.toStatus(err);
    return .ok;
}

pub export fn ggfx_surface_motion_caps(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost()) return 0;
    if (!@hasDecl(backend.Impl, "surfaceMotionCaps")) return 0;
    return dev.impl.surfaceMotionCaps(surface_handle);
}

pub export fn ggfx_surface_set_motion_layers(
    dev_opt: ?*Device,
    surface_handle: u64,
    layers: ?[*]const abi.MotionLayer,
    count: u32,
    layer_size: u32,
    track_size: u32,
    flags: u32,
) callconv(.c) abi.Status {
    const dev = dev_opt orelse return .err_invalid_argument;
    if (dev.isLost()) return .err_device_lost;
    const legacy_size = @offsetOf(abi.MotionLayer, "clip_fade");
    if ((layer_size != @sizeOf(abi.MotionLayer) and layer_size != legacy_size) or track_size != @sizeOf(abi.MotionTrack)) return .err_invalid_argument;
    if (count != 0 and layers == null) return .err_invalid_argument;
    if (flags & ~abi.motion_commit_now != 0) return .err_invalid_argument;
    if (!@hasDecl(backend.Impl, "surfaceSetMotionLayers")) return .err_unsupported;
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);
    // Older callers pass the prefix alone, packed at the old stride.
    const gpa = dev.alloc_state.allocator();
    var expanded: ?[]abi.MotionLayer = null;
    defer if (expanded) |buf| gpa.free(buf);
    const list: []const abi.MotionLayer = if (layer_size == legacy_size and count != 0) blk: {
        const src: [*]const [legacy_size]u8 = @ptrCast(layers.?);
        const buf = gpa.alloc(abi.MotionLayer, count) catch return .err_out_of_memory;
        expanded = buf;
        for (buf, 0..) |*dst, i| {
            @memcpy(std.mem.asBytes(dst)[0..legacy_size], &src[i]);
            dst.clip_fade = @splat(0);
        }
        break :blk buf;
    } else if (layers) |p| p[0..count] else &.{};
    dev.impl.surfaceSetMotionLayers(surface_handle, list, flags & abi.motion_commit_now != 0) catch |err| return errors.toStatus(err);
    return .ok;
}

pub export fn ggfx_surface_has_motion_sprite(
    dev_opt: ?*Device,
    surface_handle: u64,
    sprite_id: u64,
    sprite_version: u64,
) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost() or sprite_id == 0 or sprite_version == 0) return 0;
    if (!@hasDecl(backend.Impl, "surfaceHasMotionSprite")) return 0;
    return @intFromBool(dev.impl.surfaceHasMotionSprite(surface_handle, sprite_id, sprite_version));
}

pub export fn ggfx_surface_motion_frames_count(
    dev_opt: ?*Device,
    surface_handle: u64,
    sprite_id: u64,
    sprite_version: u64,
    color_rgba: u32,
) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost() or sprite_id == 0 or sprite_version == 0) return 0;
    if (!@hasDecl(backend.Impl, "surfaceMotionFramesCount")) return 0;
    const color = [4]u8{
        @truncate(color_rgba),
        @truncate(color_rgba >> 8),
        @truncate(color_rgba >> 16),
        @truncate(color_rgba >> 24),
    };
    return dev.impl.surfaceMotionFramesCount(surface_handle, sprite_id, sprite_version, color);
}

pub export fn ggfx_surface_supports_underlay(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost()) return 0;
    if (!@hasDecl(backend.Impl, "surfaceSupportsUnderlay")) return 0;
    return @intFromBool(dev.impl.surfaceSupportsUnderlay(surface_handle));
}

pub export fn ggfx_surface_set_opaque(
    dev_opt: ?*Device,
    surface_handle: u64,
    opaque_flag: u32,
) callconv(.c) void {
    const dev = dev_opt orelse return;
    if (dev.isLost()) return;
    if (!@hasDecl(backend.Impl, "surfaceSetOpaque")) return;
    dev.impl.surfaceSetOpaque(surface_handle, opaque_flag != 0);
}

pub export fn ggfx_surface_request_main_thread_present(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) void {
    const dev = dev_opt orelse return;
    if (dev.isLost()) return;
    if (!@hasDecl(backend.Impl, "surfaceRequestMainThreadPresent")) return;
    dev.impl.surfaceRequestMainThreadPresent(surface_handle);
}

pub export fn ggfx_surface_try_sync_present(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (dev.isLost()) return 0;
    if (!@hasDecl(backend.Impl, "surfaceTrySyncPresent")) return 0;
    return @intFromBool(dev.impl.surfaceTrySyncPresent(surface_handle));
}

pub export fn ggfx_surface_dcomp_device(
    dev_opt: ?*Device,
    surface_handle: u64,
) callconv(.c) ?*anyopaque {
    const dev = dev_opt orelse return null;
    if (dev.isLost()) return null;
    if (!@hasDecl(backend.Impl, "surfaceDCompDevice")) return null;
    return dev.impl.surfaceDCompDevice(surface_handle);
}

pub export fn ggfx_surface_dcomp_create_underlay_visual(
    dev_opt: ?*Device,
    surface_handle: u64,
    out_visual_opt: ?*?*anyopaque,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const out_visual = out_visual_opt orelse {
        diag.set("out_visual is null");
        return .err_invalid_argument;
    };
    out_visual.* = null;
    if (!@hasDecl(backend.Impl, "surfaceDCompCreateUnderlayVisual")) {
        diag.set("DirectComposition underlay visuals are not supported by this backend");
        return .err_unsupported;
    }
    const vis = dev.impl.surfaceDCompCreateUnderlayVisual(surface_handle, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    out_visual.* = vis;
    return .ok;
}

/// Origin and size of an `abi.Rect`; an empty or inverted rect is all zeros, and a size too large
/// for i32 saturates.
const RectParts = struct { x: i32, y: i32, w: i32, h: i32 };

fn rectParts(r: abi.Rect) RectParts {
    if (r.x1 <= r.x0 or r.y1 <= r.y0) return .{ .x = 0, .y = 0, .w = 0, .h = 0 };
    const max: i64 = std.math.maxInt(i32);
    return .{
        .x = r.x0,
        .y = r.y0,
        .w = @intCast(@min(@as(i64, r.x1) - r.x0, max)),
        .h = @intCast(@min(@as(i64, r.y1) - r.y0, max)),
    };
}

// Keep this export at no more than eight arguments: Go calls it through purego, which passes
// stack arguments in 8-byte slots, while darwin/arm64 packs smaller ones.
pub export fn ggfx_surface_dcomp_set_underlay_visual_bounds(
    dev_opt: ?*Device,
    surface_handle: u64,
    visual: ?*anyopaque,
    bounds_opt: ?*const abi.Rect,
    clip_opt: ?*const abi.Rect,
    visible: u32,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const bounds = rectParts((bounds_opt orelse {
        diag.set("bounds is null");
        return .err_invalid_argument;
    }).*);
    const clip = if (clip_opt) |c| rectParts(c.*) else RectParts{ .x = 0, .y = 0, .w = 0, .h = 0 };
    if (!@hasDecl(backend.Impl, "surfaceDCompSetUnderlayVisualBounds")) {
        diag.set("DirectComposition underlay visuals are not supported by this backend");
        return .err_unsupported;
    }
    dev.impl.surfaceDCompSetUnderlayVisualBounds(
        surface_handle,
        visual,
        bounds.x,
        bounds.y,
        bounds.w,
        bounds.h,
        clip.x,
        clip.y,
        clip.w,
        clip.h,
        visible != 0,
        &diag,
    ) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_surface_dcomp_remove_underlay_visual(
    dev_opt: ?*Device,
    surface_handle: u64,
    visual: ?*anyopaque,
) callconv(.c) void {
    const dev = dev_opt orelse return;
    if (dev.isLost()) return;
    if (!@hasDecl(backend.Impl, "surfaceDCompRemoveUnderlayVisual")) return;
    dev.impl.surfaceDCompRemoveUnderlayVisual(surface_handle, visual);
}

pub export fn ggfx_surface_dcomp_commit(
    dev_opt: ?*Device,
    surface_handle: u64,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    if (!@hasDecl(backend.Impl, "surfaceDCompCommit")) {
        diag.set("DirectComposition commit is not supported by this backend");
        return .err_unsupported;
    }
    dev.impl.surfaceDCompCommit(surface_handle, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_vulkan_drm_info(
    dev_opt: ?*Device,
    out_info_opt: ?*abi.VulkanDRMInfo,
    out_mods_opt: ?[*]abi.VulkanDRMModifier,
    mod_cap: u32,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const out_info = out_info_opt orelse {
        diag.set("out_info is null");
        return .err_invalid_argument;
    };
    if (out_info.struct_size != 0 and out_info.struct_size != @sizeOf(abi.VulkanDRMInfo)) {
        diag.print("VulkanDRMInfo struct_size mismatch: got {d}, want {d}", .{
            out_info.struct_size,
            @sizeOf(abi.VulkanDRMInfo),
        });
        return .err_invalid_argument;
    }
    if (mod_cap > 0 and out_mods_opt == null) {
        diag.set("out_mods is null with non-zero mod_cap");
        return .err_invalid_argument;
    }
    out_info.* = std.mem.zeroes(abi.VulkanDRMInfo);
    out_info.struct_size = @sizeOf(abi.VulkanDRMInfo);
    if (!@hasDecl(backend.Impl, "vulkanDRMInfo")) {
        return .err_unsupported;
    }
    const mods_slice: ?[]abi.VulkanDRMModifier = if (out_mods_opt) |p| p[0..mod_cap] else null;
    dev.impl.vulkanDRMInfo(out_info, mods_slice);
    return .ok;
}

pub export fn ggfx_image_import_dmabuf(
    dev_opt: ?*Device,
    image_id: u32,
    desc_opt: ?*const abi.DMABufDesc,
    release_token: u64,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    if (!@hasDecl(backend.Impl, "importDMABufImage")) {
        diag.set("DMA-BUF external image import is not supported by this backend");
        return .err_unsupported;
    }
    dev.impl.importDMABufImage(image_id, desc, release_token, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_image_retire_poll(
    dev_opt: ?*Device,
    out_tokens_opt: ?[*]u64,
    token_cap: u32,
    out_count_opt: ?*u32,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const out_count = out_count_opt orelse {
        diag.set("out_count is null");
        return .err_invalid_argument;
    };
    out_count.* = 0;
    if (token_cap > 0 and out_tokens_opt == null) {
        diag.set("out_tokens is null with non-zero token_cap");
        return .err_invalid_argument;
    }
    if (!@hasDecl(backend.Impl, "pollRetiredExternalImages")) {
        return .ok;
    }
    const tokens_slice: []u64 = if (out_tokens_opt) |p| p[0..token_cap] else &.{};
    const count = dev.impl.pollRetiredExternalImages(tokens_slice, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    out_count.* = count;
    return .ok;
}

pub export fn ggfx_submit_would_wait(dev_opt: ?*Device) callconv(.c) u32 {
    const dev = dev_opt orelse return 0;
    if (!@hasDecl(backend.Impl, "submitWouldWait")) return 0;
    if (dev.impl.isDeviceLost()) return 0;
    return @intFromBool(dev.impl.submitWouldWait());
}

pub export fn ggfx_memory_stats(
    dev_opt: ?*Device,
    out_opt: ?*abi.MemoryStats,
) callconv(.c) abi.Status {
    const dev = dev_opt orelse return .err_invalid_argument;
    const out = out_opt orelse return .err_invalid_argument;
    if (out.struct_size < @sizeOf(abi.MemoryStats)) return .err_invalid_argument;
    if (!@hasDecl(backend.Impl, "memoryStats")) return .err_unsupported;
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);
    out.* = std.mem.zeroes(abi.MemoryStats);
    dev.impl.memoryStats(out);
    return .ok;
}

pub export fn ggfx_acquire_upload_arena(
    dev_opt: ?*Device,
    min_bytes: u64,
    out_arena_opt: ?*abi.UploadArena,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    const pool = enterAutoreleasePool();
    defer leaveAutoreleasePool(pool);

    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    if (!checkNotLost(dev, &diag)) return .err_device_lost;
    const out_arena = out_arena_opt orelse {
        diag.set("out_arena is null");
        return .err_invalid_argument;
    };
    out_arena.* = std.mem.zeroes(abi.UploadArena);

    dev.impl.acquireUploadArena(min_bytes, out_arena, &diag) catch |err| {
        if (err == error.DeviceLost or dev.impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

test "device_create rejects ABI version mismatch without writing output structs" {
    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version - 1,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    const sentinel_ptr: *Device = @ptrFromInt(0x12340);
    var out_dev: ?*Device = sentinel_ptr;
    var out_caps: abi.DriverCaps = undefined;
    @memset(std.mem.asBytes(&out_caps), 0xA5);
    var err_buf: [256]u8 = @splat(0);

    const st = ggfx_device_create(&opts, &out_dev, &out_caps, &err_buf, err_buf.len);
    try std.testing.expectEqual(abi.Status.err_abi_mismatch, st);
    try std.testing.expectEqual(@as(?*Device, sentinel_ptr), out_dev);
    for (std.mem.asBytes(&out_caps)) |b| {
        try std.testing.expectEqual(@as(u8, 0xA5), b);
    }
}

test "terminal device-lost state rejects all subsequent operations until destroy" {
    if (backend.Impl != null_backend.Backend) return;

    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var dev: ?*Device = null;
    var caps: abi.DriverCaps = undefined;
    var err_buf: [256]u8 = @splat(0);
    try std.testing.expectEqual(abi.Status.ok, ggfx_device_create(&opts, &dev, &caps, &err_buf, err_buf.len));
    errdefer _ = ggfx_device_destroy(dev, &err_buf, err_buf.len);

    // A non-terminal surface condition during endBatch does not latch device-lost.
    dev.?.impl.fail_next_end_batch = .{ .err = error.SurfaceLost, .mark_lost = false };
    const empty_batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 0,
        .cmds = null,
        .cmds_len = 0,
        .payload = null,
        .payload_len = 0,
        .sequence = 1,
    };
    var res: abi.SubmitResult = undefined;
    try std.testing.expectEqual(
        abi.Status.err_surface_lost,
        ggfx_submit(dev, &empty_batch, @backingInt(abi.FlushMode.present), &res, &err_buf, err_buf.len),
    );
    try std.testing.expect(!dev.?.isLost());
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx_submit(dev, &empty_batch, @backingInt(abi.FlushMode.end_frame), &res, &err_buf, err_buf.len),
    );

    // An uncertain submission failure latches terminal device-lost state and immediately returns
    // err_device_lost on the triggering call while preserving the root cause in `err_buf`.
    dev.?.impl.fail_next_end_batch = .{ .err = error.OutOfMemory, .mark_lost = true };
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_submit(dev, &empty_batch, @backingInt(abi.FlushMode.end_frame), &res, &err_buf, err_buf.len),
    );
    try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(&err_buf, 0), "OutOfMemory") != null);
    try std.testing.expect(dev.?.isLost());

    // Every subsequent API entry point must report err_device_lost without mutating outputs.
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_submit(dev, &empty_batch, @backingInt(abi.FlushMode.end_frame), &res, &err_buf, err_buf.len),
    );
    const shader_desc = std.mem.zeroes(abi.ShaderDesc);
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_create_shader(dev, 1, &shader_desc, &err_buf, err_buf.len),
    );
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_read_pixels(dev, 1, null, 0, &err_buf, err_buf.len),
    );
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_finish_forced_frame(dev, &err_buf, err_buf.len),
    );
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_present_on_main_thread(dev, &err_buf, err_buf.len),
    );
    // ggfx_present_next_on_main_thread must check device_lost before null-checking or zeroing out_surface_handle.
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_present_next_on_main_thread(dev, 0, null, &err_buf, err_buf.len),
    );
    var next_present_handle: u64 = 0xCAFEBABE;
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_present_next_on_main_thread(dev, 0, &next_present_handle, &err_buf, err_buf.len),
    );
    try std.testing.expectEqual(@as(u64, 0xCAFEBABE), next_present_handle);
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_device_trim(dev, &err_buf, err_buf.len),
    );
    const surf_desc = std.mem.zeroes(abi.SurfaceDesc);
    var surf_handle: u64 = 0xDEADBEEF;
    var surf_caps: abi.SurfaceCaps = undefined;
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_surface_create(dev, &surf_desc, &surf_handle, &surf_caps, &err_buf, err_buf.len),
    );
    try std.testing.expectEqual(@as(u64, 0xDEADBEEF), surf_handle);
    var arena: abi.UploadArena = undefined;
    @memset(std.mem.asBytes(&arena), 0x5A);
    try std.testing.expectEqual(
        abi.Status.err_device_lost,
        ggfx_acquire_upload_arena(dev, 4096, &arena, &err_buf, err_buf.len),
    );
    for (std.mem.asBytes(&arena)) |b| {
        try std.testing.expectEqual(@as(u8, 0x5A), b);
    }
    try std.testing.expectEqual(abi.Status.ok, ggfx_device_destroy(dev, &err_buf, err_buf.len));
}

test "read_pixels error clears vertices_valid to match abortBatch" {
    if (backend.Impl != null_backend.Backend) return;

    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var dev: ?*Device = null;
    var caps: abi.DriverCaps = undefined;
    var err_buf: [256]u8 = @splat(0);
    try std.testing.expectEqual(abi.Status.ok, ggfx_device_create(&opts, &dev, &caps, &err_buf, err_buf.len));
    errdefer _ = ggfx_device_destroy(dev, &err_buf, err_buf.len);

    const verts: [3 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2 };
    var sv: abi.CmdSetVertices align(8) = .{
        .hdr = .{
            .op = @backingInt(abi.Op.set_vertices),
            .flags = 0,
            .aux = 0,
            .size = @sizeOf(abi.CmdSetVertices),
        },
        .vertex_float_count = verts.len,
        .index_count = indices.len,
        .data = .{ .host = .{ .vertices = &verts, .indices = &indices } },
    };
    const batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = @ptrCast(&sv),
        .cmds_len = @sizeOf(abi.CmdSetVertices),
        .payload = null,
        .payload_len = 0,
        .sequence = 1,
    };
    var res: abi.SubmitResult = undefined;
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx_submit(dev, &batch, @backingInt(abi.FlushMode.intermediate), &res, &err_buf, err_buf.len),
    );
    try std.testing.expect(dev.?.vertices_valid);

    // Failing read_pixels calls abortBatch() and must also clear dev.vertices_valid.
    var dst_buf: [16]u8 = @splat(0);
    const region = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
        .dst = &dst_buf,
        .dst_len = dst_buf.len,
    }};
    try std.testing.expectEqual(
        abi.Status.err_unknown_handle,
        ggfx_read_pixels(dev, 999, &region, 1, &err_buf, err_buf.len),
    );
    try std.testing.expect(!dev.?.vertices_valid);
    try std.testing.expectEqual(abi.Status.ok, ggfx_device_destroy(dev, &err_buf, err_buf.len));
}

test "optional DComp and Vulkan DMA-BUF exports enforce null checks, unsupported fallback, and device-lost" {
    if (backend.Impl != null_backend.Backend) return;

    var err_buf: [256]u8 = @splat(0);
    var visual: ?*anyopaque = @ptrFromInt(0x1234);
    const underlay_rect = abi.Rect{ .x0 = 0, .y0 = 0, .x1 = 10, .y1 = 10 };
    var drm_info: abi.VulkanDRMInfo = std.mem.zeroes(abi.VulkanDRMInfo);
    drm_info.struct_size = @sizeOf(abi.VulkanDRMInfo);
    var retired_count: u32 = 99;
    var dmabuf_desc: abi.DMABufDesc = std.mem.zeroes(abi.DMABufDesc);
    dmabuf_desc.struct_size = @sizeOf(abi.DMABufDesc);

    // Null device checks.
    try std.testing.expectEqual(@as(?*anyopaque, null), ggfx_surface_dcomp_device(null, 1));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_surface_dcomp_create_underlay_visual(null, 1, &visual, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_surface_dcomp_set_underlay_visual_bounds(null, 1, visual, &underlay_rect, &underlay_rect, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_surface_dcomp_commit(null, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_finish_sync_present(null, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0), ggfx_surface_try_sync_present(null, 1));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_vulkan_drm_info(null, &drm_info, null, 0, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf(null, 1, &dmabuf_desc, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_retire_poll(null, null, 0, &retired_count, &err_buf, err_buf.len));

    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var dev: ?*Device = null;
    var caps: abi.DriverCaps = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx_device_create(&opts, &dev, &caps, &err_buf, err_buf.len));
    errdefer _ = ggfx_device_destroy(dev, &err_buf, err_buf.len);

    // Null backend degrades cleanly (unsupported for DComp/DRM/DMA-BUF, ok with 0 for retire poll).
    try std.testing.expectEqual(@as(?*anyopaque, null), ggfx_surface_dcomp_device(dev, 1));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_surface_dcomp_create_underlay_visual(dev, 1, &visual, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(?*anyopaque, null), visual);
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_surface_dcomp_set_underlay_visual_bounds(dev, 1, @ptrFromInt(0x10), null, null, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_surface_dcomp_set_underlay_visual_bounds(dev, 1, @ptrFromInt(0x10), &underlay_rect, null, 1, &err_buf, err_buf.len));
    ggfx_surface_dcomp_remove_underlay_visual(dev, 1, @ptrFromInt(0x10));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_surface_dcomp_commit(dev, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_finish_sync_present(dev, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0), ggfx_surface_try_sync_present(dev, 1));

    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_vulkan_drm_info(dev, &drm_info, null, 4, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_vulkan_drm_info(dev, &drm_info, null, 0, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_dmabuf(dev, 1, &dmabuf_desc, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_retire_poll(dev, null, 4, &retired_count, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.ok, ggfx_image_retire_poll(dev, null, 0, &retired_count, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0), retired_count);
    try std.testing.expectEqual(@as(u32, 0), ggfx_submit_would_wait(null));
    try std.testing.expectEqual(@as(u32, 0), ggfx_submit_would_wait(dev));

    // Lost device rejects every export with err_device_lost, before checking the other
    // arguments and without writing to its outputs.
    dev.?.markLost();
    visual = @ptrFromInt(0x20);
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_surface_dcomp_create_underlay_visual(dev, 1, &visual, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(?*anyopaque, @ptrFromInt(0x20)), visual);
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_surface_dcomp_set_underlay_visual_bounds(dev, 1, @ptrFromInt(0x10), null, null, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_vulkan_drm_info(dev, &drm_info, null, 4, &err_buf, err_buf.len));
    retired_count = 7;
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_retire_poll(dev, null, 4, &retired_count, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 7), retired_count);
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_surface_dcomp_set_underlay_visual_bounds(dev, 1, @ptrFromInt(0x10), &underlay_rect, null, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_surface_dcomp_commit(dev, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_finish_sync_present(dev, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0), ggfx_surface_try_sync_present(dev, 1));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_vulkan_drm_info(dev, &drm_info, null, 0, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_dmabuf(dev, 1, &dmabuf_desc, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_retire_poll(dev, null, 0, &retired_count, &err_buf, err_buf.len));

    try std.testing.expectEqual(abi.Status.ok, ggfx_device_destroy(dev, &err_buf, err_buf.len));
}

test {
    _ = abi;
    _ = errors;
    _ = sync;
    _ = time;
    _ = dynlib;
    _ = state_cache;
    _ = upload_arena;
    _ = pixel_regions;
    _ = vertex_cache;
    _ = null_backend;
}

test "rectParts turns an ABI rect into origin and size, saturating and zeroing empty rects" {
    const max = std.math.maxInt(i32);
    const min = std.math.minInt(i32);
    try std.testing.expectEqual(RectParts{ .x = 2, .y = 3, .w = 5, .h = 7 }, rectParts(.{ .x0 = 2, .y0 = 3, .x1 = 7, .y1 = 10 }));
    try std.testing.expectEqual(RectParts{ .x = 0, .y = 0, .w = 0, .h = 0 }, rectParts(.{ .x0 = 5, .y0 = 0, .x1 = 5, .y1 = 10 }));
    try std.testing.expectEqual(RectParts{ .x = 0, .y = 0, .w = 0, .h = 0 }, rectParts(.{ .x0 = 9, .y0 = 9, .x1 = 1, .y1 = 1 }));
    try std.testing.expectEqual(RectParts{ .x = min, .y = min, .w = max, .h = max }, rectParts(.{ .x0 = min, .y0 = min, .x1 = max, .y1 = max }));
}
