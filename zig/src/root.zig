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

/// Origin and 64-bit size of an `abi.Rect`; an empty or inverted rect is all zeros. Using i64
/// extents preserves the full right/bottom endpoint even when `x1 - x0` exceeds `maxInt(i32)`
/// (e.g. `[-2147483648, 1024)`).
const RectParts = struct { x: i32, y: i32, w: i64, h: i64 };

fn rectParts(r: abi.Rect) RectParts {
    if (r.x1 <= r.x0 or r.y1 <= r.y0) return .{ .x = 0, .y = 0, .w = 0, .h = 0 };
    return .{
        .x = r.x0,
        .y = r.y0,
        .w = @as(i64, r.x1) - r.x0,
        .h = @as(i64, r.y1) - r.y0,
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

/// Validates and dispatches `ggfx_surface_dcomp_set_underlay_visual_background`; generic over the
/// backend so that tests can run it against a mock. The backend gets the visual as a raw address,
/// to compare with the addresses of its live visuals before it casts it to a typed pointer: a
/// caller's bogus address may be misaligned.
fn callSurfaceDCompSetUnderlayVisualBackground(
    comptime Impl: type,
    dev: *Device,
    impl: *Impl,
    surface_handle: u64,
    visual: ?*anyopaque,
    has_color: u32,
    rgb: u32,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    if (surface_handle == 0) {
        diag.set("surface_handle is 0");
        return .err_invalid_argument;
    }
    const visual_addr: usize = @intFromPtr(visual orelse {
        diag.set("visual is null");
        return .err_invalid_argument;
    });
    if (has_color != 0 and (rgb & 0xff000000) != 0) {
        diag.print("rgb 0x{x:0>8} has bits set above 0x00RRGGBB", .{rgb});
        return .err_invalid_argument;
    }
    if (!comptime @hasDecl(Impl, "surfaceDCompSetUnderlayVisualBackground")) {
        diag.set("DirectComposition underlay visual backgrounds are not supported by this backend");
        return .err_unsupported;
    }
    // rgb means nothing without a color; the backend never sees what the caller left there.
    impl.surfaceDCompSetUnderlayVisualBackground(
        surface_handle,
        visual_addr,
        has_color != 0,
        if (has_color != 0) rgb else 0,
        diag,
    ) catch |err| {
        if (err == error.DeviceLost or impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    return .ok;
}

pub export fn ggfx_surface_dcomp_set_underlay_visual_background(
    dev_opt: ?*Device,
    surface_handle: u64,
    visual: ?*anyopaque,
    has_color: u32,
    rgb: u32,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    return callSurfaceDCompSetUnderlayVisualBackground(
        backend.Impl,
        dev,
        dev.impl,
        surface_handle,
        visual,
        has_color,
        rgb,
        &diag,
    );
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
    // This export registers one image, so it never takes a format of two planes, whatever the
    // backend imports. A desc of another size is the backend's to reject, unread here.
    if (desc.struct_size == @sizeOf(abi.DMABufDesc) and desc.fourcc == abi.drm_format_nv12) {
        diag.set("DRM_FORMAT_NV12 is not a single-plane format: import it with ggfx_image_import_dmabuf_nv12");
        return .err_unsupported;
    }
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

/// Optional backend contract for Metal IOSurface external images:
///   pub fn metalExternalInfo(self: *Backend, out_info: *abi.MetalExternalInfo) void
///   pub fn importIOSurfaceImage(self: *Backend, id: u32, desc: *const abi.IOSurfaceDesc, release_token: u64, out_width: *u32, out_height: *u32, diag: *Diag) Error!void
fn callMetalExternalInfo(
    comptime Impl: type,
    dev: *const Device,
    impl: *Impl,
    out_info_opt: ?*abi.MetalExternalInfo,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const out_info = out_info_opt orelse {
        diag.set("out_info is null");
        return .err_invalid_argument;
    };
    if (out_info.struct_size != @sizeOf(abi.MetalExternalInfo)) {
        diag.print("MetalExternalInfo struct_size mismatch: got {d}, want {d}", .{
            out_info.struct_size,
            @sizeOf(abi.MetalExternalInfo),
        });
        return .err_invalid_argument;
    }
    if (!@hasDecl(Impl, "metalExternalInfo")) {
        diag.set("Metal external image import is not supported by this backend");
        return .err_unsupported;
    }
    out_info.* = std.mem.zeroes(abi.MetalExternalInfo);
    out_info.struct_size = @sizeOf(abi.MetalExternalInfo);
    impl.metalExternalInfo(out_info);
    out_info.struct_size = @sizeOf(abi.MetalExternalInfo);
    if (out_info.format_count > abi.external_max_formats) {
        out_info.format_count = abi.external_max_formats;
    }
    out_info.nv12_flags = nv12InfoFlags(Impl, "importIOSurfaceNV12", out_info.available, out_info.nv12_flags);
    return .ok;
}

fn callImportIOSurface(
    comptime Impl: type,
    dev: *Device,
    impl: *Impl,
    image_id: u32,
    desc_opt: ?*const abi.IOSurfaceDesc,
    release_token: u64,
    out_width_opt: ?*u32,
    out_height_opt: ?*u32,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    const out_width = out_width_opt orelse {
        diag.set("out_width is null");
        return .err_invalid_argument;
    };
    const out_height = out_height_opt orelse {
        diag.set("out_height is null");
        return .err_invalid_argument;
    };
    if (desc.struct_size != @sizeOf(abi.IOSurfaceDesc)) {
        diag.print("IOSurfaceDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.IOSurfaceDesc),
        });
        return .err_invalid_argument;
    }
    if (image_id == 0) {
        diag.set("image_id must not be 0");
        return .err_invalid_argument;
    }
    if ((desc.flags & ~abi.external_image_flag_opaque) != 0) {
        diag.print("IOSurfaceDesc contains unknown flags: 0x{x}", .{desc.flags});
        return .err_invalid_argument;
    }
    if (desc.surface == 0) {
        diag.set("IOSurfaceDesc surface is 0");
        return .err_invalid_argument;
    }
    if (desc.shared_event != 0 or desc.shared_event_value != 0) {
        diag.set("IOSurfaceDesc shared_event is not supported");
        return .err_unsupported;
    }
    if (!@hasDecl(Impl, "importIOSurfaceImage")) {
        diag.set("IOSurface external image import is not supported by this backend");
        return .err_unsupported;
    }
    var width: u32 = 0;
    var height: u32 = 0;
    impl.importIOSurfaceImage(image_id, desc, release_token, &width, &height, diag) catch |err| {
        if (err == error.DeviceLost or impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    out_width.* = width;
    out_height.* = height;
    return .ok;
}

/// Optional backend contract for Direct3D 12 shared texture external images:
///   pub fn dx12ExternalInfo(self: *Backend, out_info: *abi.DX12ExternalInfo) void
///   pub fn importD3DTextureImage(self: *Backend, id: u32, desc: *const abi.D3DTextureDesc, release_token: u64, out_width: *u32, out_height: *u32, diag: *Diag) Error!void
fn callDX12ExternalInfo(
    comptime Impl: type,
    dev: *const Device,
    impl: *Impl,
    out_info_opt: ?*abi.DX12ExternalInfo,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const out_info = out_info_opt orelse {
        diag.set("out_info is null");
        return .err_invalid_argument;
    };
    if (out_info.struct_size != @sizeOf(abi.DX12ExternalInfo)) {
        diag.print("DX12ExternalInfo struct_size mismatch: got {d}, want {d}", .{
            out_info.struct_size,
            @sizeOf(abi.DX12ExternalInfo),
        });
        return .err_invalid_argument;
    }
    if (!@hasDecl(Impl, "dx12ExternalInfo")) {
        diag.set("Direct3D 12 external image import is not supported by this backend");
        return .err_unsupported;
    }
    out_info.* = std.mem.zeroes(abi.DX12ExternalInfo);
    out_info.struct_size = @sizeOf(abi.DX12ExternalInfo);
    impl.dx12ExternalInfo(out_info);
    out_info.struct_size = @sizeOf(abi.DX12ExternalInfo);
    if (out_info.format_count > abi.external_max_formats) {
        out_info.format_count = abi.external_max_formats;
    }
    out_info.nv12_flags = nv12InfoFlags(Impl, "importD3DTextureNV12", out_info.available, out_info.nv12_flags);
    return .ok;
}

fn callImportD3DTexture(
    comptime Impl: type,
    dev: *Device,
    impl: *Impl,
    image_id: u32,
    desc_opt: ?*const abi.D3DTextureDesc,
    release_token: u64,
    out_width_opt: ?*u32,
    out_height_opt: ?*u32,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    const out_width = out_width_opt orelse {
        diag.set("out_width is null");
        return .err_invalid_argument;
    };
    const out_height = out_height_opt orelse {
        diag.set("out_height is null");
        return .err_invalid_argument;
    };
    if (desc.struct_size != @sizeOf(abi.D3DTextureDesc)) {
        diag.print("D3DTextureDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.D3DTextureDesc),
        });
        return .err_invalid_argument;
    }
    if (image_id == 0) {
        diag.set("image_id must not be 0");
        return .err_invalid_argument;
    }
    if ((desc.flags & ~abi.external_image_flag_opaque) != 0) {
        diag.print("D3DTextureDesc contains unknown flags: 0x{x}", .{desc.flags});
        return .err_invalid_argument;
    }
    if (desc.handle == 0) {
        diag.set("D3DTextureDesc handle is 0");
        return .err_invalid_argument;
    }
    if (!@hasDecl(Impl, "importD3DTextureImage")) {
        diag.set("Direct3D 12 external image import is not supported by this backend");
        return .err_unsupported;
    }
    var width: u32 = 0;
    var height: u32 = 0;
    impl.importD3DTextureImage(image_id, desc, release_token, &width, &height, diag) catch |err| {
        if (err == error.DeviceLost or impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    out_width.* = width;
    out_height.* = height;
    return .ok;
}

/// The NV12 flags of an external info query: those a backend may set, and none unless it also
/// has the import that goes with them, so that a caller is never told of NV12 it cannot import.
fn nv12InfoFlags(comptime Impl: type, comptime import_decl: []const u8, available: u32, flags: u32) u32 {
    if (!@hasDecl(Impl, import_decl) or available == 0) return 0;
    return flags & abi.external_nv12_flag_supported;
}

/// What the three `_nv12` imports check of `out` and of the image IDs, alike and before the
/// backend is asked. Returns `out`, or null with `diag` set: the status is then
/// `err_invalid_argument`. `*out` is only read.
fn checkNV12Targets(
    y_image_id: u32,
    uv_image_id: u32,
    out_opt: ?*abi.ExternalNV12Out,
    diag: *Diag,
) ?*abi.ExternalNV12Out {
    const out = out_opt orelse {
        diag.set("out is null");
        return null;
    };
    if (out.struct_size != @sizeOf(abi.ExternalNV12Out)) {
        diag.print("ExternalNV12Out struct_size mismatch: got {d}, want {d}", .{
            out.struct_size,
            @sizeOf(abi.ExternalNV12Out),
        });
        return null;
    }
    if (y_image_id == 0) {
        diag.set("y_image_id must not be 0");
        return null;
    }
    if (uv_image_id == 0) {
        diag.set("uv_image_id must not be 0");
        return null;
    }
    if (y_image_id == uv_image_id) {
        diag.print("y_image_id and uv_image_id must differ: both are {d}", .{y_image_id});
        return null;
    }
    return out;
}

/// Asks the backend's `method` for an import that `checkNV12Targets` and the caller's own checks
/// of `desc` have passed, and publishes what it imported. The backend writes to a scratch value:
/// `*out` changes on success alone, whatever the backend wrote before it failed.
///
/// Optional backend contract, one method per platform, each registering `y_id` alone for a
/// single-plane surface and `y_id` with `uv_id` over one backing for an NV12 one, and neither
/// ID nor `release_token` on any error:
///   pub fn importIOSurfaceNV12(self: *Backend, y_id: u32, uv_id: u32, desc: *const abi.IOSurfaceDesc, release_token: u64, out: *abi.ExternalNV12Out, diag: *Diag) Error!void
///   pub fn importD3DTextureNV12(self: *Backend, y_id: u32, uv_id: u32, desc: *const abi.D3DTextureDesc, release_token: u64, out: *abi.ExternalNV12Out, diag: *Diag) Error!void
///   pub fn importDMABufNV12(self: *Backend, y_id: u32, uv_id: u32, desc: *const abi.DMABufDesc, release_token: u64, out: *abi.ExternalNV12Out, diag: *Diag) Error!void
/// `out` comes in with `struct_size` set and every other field 0.
fn dispatchImportNV12(
    comptime Impl: type,
    comptime method: []const u8,
    comptime unsupported: []const u8,
    dev: *Device,
    impl: *Impl,
    y_image_id: u32,
    uv_image_id: u32,
    desc: anytype,
    release_token: u64,
    out: *abi.ExternalNV12Out,
    diag: *Diag,
) abi.Status {
    if (!@hasDecl(Impl, method)) {
        diag.set(unsupported);
        return .err_unsupported;
    }
    var imported: abi.ExternalNV12Out = .{};
    @field(Impl, method)(impl, y_image_id, uv_image_id, desc, release_token, &imported, diag) catch |err| {
        if (err == error.DeviceLost or impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    imported.struct_size = @sizeOf(abi.ExternalNV12Out);
    imported.reserved = 0;
    out.* = imported;
    return .ok;
}

fn callImportIOSurfaceNV12(
    comptime Impl: type,
    dev: *Device,
    impl: *Impl,
    y_image_id: u32,
    uv_image_id: u32,
    desc_opt: ?*const abi.IOSurfaceDesc,
    release_token: u64,
    out_opt: ?*abi.ExternalNV12Out,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    const out = checkNV12Targets(y_image_id, uv_image_id, out_opt, diag) orelse return .err_invalid_argument;
    if (desc.struct_size != @sizeOf(abi.IOSurfaceDesc)) {
        diag.print("IOSurfaceDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.IOSurfaceDesc),
        });
        return .err_invalid_argument;
    }
    if ((desc.flags & ~abi.external_image_flag_opaque) != 0) {
        diag.print("IOSurfaceDesc contains unknown flags: 0x{x}", .{desc.flags});
        return .err_invalid_argument;
    }
    if (desc.surface == 0) {
        diag.set("IOSurfaceDesc surface is 0");
        return .err_invalid_argument;
    }
    if (desc.shared_event != 0 or desc.shared_event_value != 0) {
        diag.set("IOSurfaceDesc shared_event is not supported");
        return .err_unsupported;
    }
    return dispatchImportNV12(
        Impl,
        "importIOSurfaceNV12",
        "IOSurface NV12 external image import is not supported by this backend",
        dev,
        impl,
        y_image_id,
        uv_image_id,
        desc,
        release_token,
        out,
        diag,
    );
}

fn callImportD3DTextureNV12(
    comptime Impl: type,
    dev: *Device,
    impl: *Impl,
    y_image_id: u32,
    uv_image_id: u32,
    desc_opt: ?*const abi.D3DTextureDesc,
    release_token: u64,
    out_opt: ?*abi.ExternalNV12Out,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    const out = checkNV12Targets(y_image_id, uv_image_id, out_opt, diag) orelse return .err_invalid_argument;
    if (desc.struct_size != @sizeOf(abi.D3DTextureDesc)) {
        diag.print("D3DTextureDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.D3DTextureDesc),
        });
        return .err_invalid_argument;
    }
    if ((desc.flags & ~abi.external_image_flag_opaque) != 0) {
        diag.print("D3DTextureDesc contains unknown flags: 0x{x}", .{desc.flags});
        return .err_invalid_argument;
    }
    if (desc.handle == 0) {
        diag.set("D3DTextureDesc handle is 0");
        return .err_invalid_argument;
    }
    return dispatchImportNV12(
        Impl,
        "importD3DTextureNV12",
        "Direct3D 12 NV12 external image import is not supported by this backend",
        dev,
        impl,
        y_image_id,
        uv_image_id,
        desc,
        release_token,
        out,
        diag,
    );
}

fn callImportDMABufNV12(
    comptime Impl: type,
    dev: *Device,
    impl: *Impl,
    y_image_id: u32,
    uv_image_id: u32,
    desc_opt: ?*const abi.DMABufDesc,
    release_token: u64,
    out_opt: ?*abi.ExternalNV12Out,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const desc = desc_opt orelse {
        diag.set("desc is null");
        return .err_invalid_argument;
    };
    const out = checkNV12Targets(y_image_id, uv_image_id, out_opt, diag) orelse return .err_invalid_argument;
    // The planes, the format and the modifier are the backend's to check, as they are for
    // ggfx_image_import_dmabuf.
    if (desc.struct_size != @sizeOf(abi.DMABufDesc)) {
        diag.print("DMABufDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.DMABufDesc),
        });
        return .err_invalid_argument;
    }
    return dispatchImportNV12(
        Impl,
        "importDMABufNV12",
        "DMA-BUF NV12 external image import is not supported by this backend",
        dev,
        impl,
        y_image_id,
        uv_image_id,
        desc,
        release_token,
        out,
        diag,
    );
}

/// Optional backend contract for the NV12 modifiers of Vulkan DMA-BUF import:
///   pub fn queryVulkanDRMNV12Info(self: *Backend, out_mods: ?[*]u64, mod_cap: u32, out_count: *u32, diag: *Diag) Error!void
/// It writes at most `mod_cap` modifiers to `out_mods`, which is null only when `mod_cap` is 0,
/// and stores how many there are in all in `out_count`, which comes in as 0. Any thread may call
/// it. `*out_count` of the caller changes on success alone.
fn callVulkanDRMNV12Info(
    comptime Impl: type,
    dev: *Device,
    impl: *Impl,
    out_mods_opt: ?[*]u64,
    mod_cap: u32,
    out_count_opt: ?*u32,
    diag: *Diag,
) abi.Status {
    if (!checkNotLost(dev, diag)) return .err_device_lost;
    const out_count = out_count_opt orelse {
        diag.set("out_count is null");
        return .err_invalid_argument;
    };
    if (mod_cap > 0 and out_mods_opt == null) {
        diag.set("out_mods is null with non-zero mod_cap");
        return .err_invalid_argument;
    }
    if (!@hasDecl(Impl, "queryVulkanDRMNV12Info")) {
        diag.set("DMA-BUF NV12 external image import is not supported by this backend");
        return .err_unsupported;
    }
    var count: u32 = 0;
    impl.queryVulkanDRMNV12Info(out_mods_opt, mod_cap, &count, diag) catch |err| {
        if (err == error.DeviceLost or impl.isDeviceLost()) {
            dev.markLost();
            return .err_device_lost;
        }
        return errors.toStatus(err);
    };
    out_count.* = count;
    return .ok;
}

pub export fn ggfx_metal_external_info(
    dev_opt: ?*Device,
    out_info_opt: ?*abi.MetalExternalInfo,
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
    return callMetalExternalInfo(backend.Impl, dev, dev.impl, out_info_opt, &diag);
}

// Keep this export at no more than eight arguments: Go calls it through purego, which passes
// stack arguments in 8-byte slots, while darwin/arm64 packs smaller ones.
pub export fn ggfx_image_import_iosurface(
    dev_opt: ?*Device,
    image_id: u32,
    desc_opt: ?*const abi.IOSurfaceDesc,
    release_token: u64,
    out_width_opt: ?*u32,
    out_height_opt: ?*u32,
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
    return callImportIOSurface(
        backend.Impl,
        dev,
        dev.impl,
        image_id,
        desc_opt,
        release_token,
        out_width_opt,
        out_height_opt,
        &diag,
    );
}

pub export fn ggfx_dx12_external_info(
    dev_opt: ?*Device,
    out_info_opt: ?*abi.DX12ExternalInfo,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    return callDX12ExternalInfo(backend.Impl, dev, dev.impl, out_info_opt, &diag);
}

// Keep this export at no more than eight arguments: Go calls it through purego, which passes
// stack arguments in 8-byte slots, while darwin/arm64 packs smaller ones.
pub export fn ggfx_image_import_d3d_texture(
    dev_opt: ?*Device,
    image_id: u32,
    desc_opt: ?*const abi.D3DTextureDesc,
    release_token: u64,
    out_width_opt: ?*u32,
    out_height_opt: ?*u32,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    return callImportD3DTexture(
        backend.Impl,
        dev,
        dev.impl,
        image_id,
        desc_opt,
        release_token,
        out_width_opt,
        out_height_opt,
        &diag,
    );
}

// The three NV12 imports take eight arguments, as many as the two above may.
pub export fn ggfx_image_import_iosurface_nv12(
    dev_opt: ?*Device,
    y_image_id: u32,
    uv_image_id: u32,
    desc_opt: ?*const abi.IOSurfaceDesc,
    release_token: u64,
    out_opt: ?*abi.ExternalNV12Out,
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
    return callImportIOSurfaceNV12(
        backend.Impl,
        dev,
        dev.impl,
        y_image_id,
        uv_image_id,
        desc_opt,
        release_token,
        out_opt,
        &diag,
    );
}

pub export fn ggfx_image_import_d3d_texture_nv12(
    dev_opt: ?*Device,
    y_image_id: u32,
    uv_image_id: u32,
    desc_opt: ?*const abi.D3DTextureDesc,
    release_token: u64,
    out_opt: ?*abi.ExternalNV12Out,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    return callImportD3DTextureNV12(
        backend.Impl,
        dev,
        dev.impl,
        y_image_id,
        uv_image_id,
        desc_opt,
        release_token,
        out_opt,
        &diag,
    );
}

pub export fn ggfx_image_import_dmabuf_nv12(
    dev_opt: ?*Device,
    y_image_id: u32,
    uv_image_id: u32,
    desc_opt: ?*const abi.DMABufDesc,
    release_token: u64,
    out_opt: ?*abi.ExternalNV12Out,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    return callImportDMABufNV12(
        backend.Impl,
        dev,
        dev.impl,
        y_image_id,
        uv_image_id,
        desc_opt,
        release_token,
        out_opt,
        &diag,
    );
}

pub export fn ggfx_vulkan_drm_nv12_info(
    dev_opt: ?*Device,
    out_mods_opt: ?[*]u64,
    mod_cap: u32,
    out_count_opt: ?*u32,
    err_buf: ?[*]u8,
    err_cap: usize,
) callconv(.c) abi.Status {
    var diag = Diag.init(err_buf, err_cap);
    const dev = dev_opt orelse {
        diag.set("dev is null");
        return .err_invalid_argument;
    };
    return callVulkanDRMNV12Info(backend.Impl, dev, dev.impl, out_mods_opt, mod_cap, out_count_opt, &diag);
}

pub export fn ggfx_image_retire_poll(
    dev_opt: ?*Device,
    out_tokens_opt: ?[*]u64,
    token_cap: u32,
    out_count_opt: ?*u32,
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
    if (dev.isLost()) return 0;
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
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_surface_dcomp_set_underlay_visual_background(null, 1, visual, 1, 0x00112233, &err_buf, err_buf.len));
    try std.testing.expectEqualStrings("dev is null", std.mem.sliceTo(&err_buf, 0));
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
    // The background export checks its arguments before it reports the backend as unsupported.
    // 0x11 is a misaligned address: no backend may cast it before it knows the visual.
    const bg = ggfx_surface_dcomp_set_underlay_visual_background;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, bg(dev, 0, @ptrFromInt(0x11), 1, 0x00112233, &err_buf, err_buf.len));
    try std.testing.expectEqualStrings("surface_handle is 0", std.mem.sliceTo(&err_buf, 0));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, bg(dev, 1, null, 1, 0x00112233, &err_buf, err_buf.len));
    try std.testing.expectEqualStrings("visual is null", std.mem.sliceTo(&err_buf, 0));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, bg(dev, 1, null, 0, 0, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, bg(dev, 1, @ptrFromInt(0x11), 1, 0x01000000, &err_buf, err_buf.len));
    try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(&err_buf, 0), "0x01000000") != null);
    try std.testing.expectEqual(abi.Status.err_invalid_argument, bg(dev, 1, @ptrFromInt(0x11), 0xffffffff, 0xff000000, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_unsupported, bg(dev, 1, @ptrFromInt(0x11), 1, 0x00ffffff, &err_buf, err_buf.len));
    try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(&err_buf, 0), "not supported by this backend") != null);
    try std.testing.expectEqual(abi.Status.err_unsupported, bg(dev, 1, @ptrFromInt(0x11), 1, 0, &err_buf, err_buf.len));
    // Without a color, rgb is ignored, whatever its high bits.
    try std.testing.expectEqual(abi.Status.err_unsupported, bg(dev, 1, @ptrFromInt(0x11), 0, 0x01000000, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_unsupported, bg(dev, 1, @ptrFromInt(0x11), 0, 0xffffffff, &err_buf, err_buf.len));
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
    try std.testing.expectEqual(abi.Status.err_device_lost, bg(dev, 0, null, 1, 0xff000000, &err_buf, err_buf.len));
    try std.testing.expectEqualStrings("device is lost", std.mem.sliceTo(&err_buf, 0));
    try std.testing.expectEqual(abi.Status.err_device_lost, bg(dev, 1, @ptrFromInt(0x11), 1, 0x00112233, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_surface_dcomp_commit(dev, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_finish_sync_present(dev, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0), ggfx_surface_try_sync_present(dev, 1));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_vulkan_drm_info(dev, &drm_info, null, 0, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_dmabuf(dev, 1, &dmabuf_desc, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_retire_poll(dev, null, 0, &retired_count, &err_buf, err_buf.len));

    try std.testing.expectEqual(abi.Status.ok, ggfx_device_destroy(dev, &err_buf, err_buf.len));
}

test "external Metal IOSurface and DX12 D3D texture exports enforce strict validation, unsupported fallback, and device-lost" {
    if (backend.Impl != null_backend.Backend) return;

    var err_buf: [256]u8 = @splat(0);
    var metal_info: abi.MetalExternalInfo = undefined;
    @memset(std.mem.asBytes(&metal_info), 0xA5);
    metal_info.struct_size = @sizeOf(abi.MetalExternalInfo);

    var dx12_info: abi.DX12ExternalInfo = undefined;
    @memset(std.mem.asBytes(&dx12_info), 0x5A);
    dx12_info.struct_size = @sizeOf(abi.DX12ExternalInfo);

    const valid_iosurface = abi.IOSurfaceDesc{
        .struct_size = @sizeOf(abi.IOSurfaceDesc),
        .flags = 0,
        .surface = 0x1000,
        .shared_event = 0,
        .shared_event_value = 0,
    };
    const valid_d3d = abi.D3DTextureDesc{
        .struct_size = @sizeOf(abi.D3DTextureDesc),
        .flags = 0,
        .handle = 0x2000,
        .fence = 0,
        .fence_value = 0,
    };

    var out_w: u32 = 0xCAFE_1111;
    var out_h: u32 = 0xBEEF_2222;

    // 1. Null device checks leave all output buffers untouched.
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_metal_external_info(null, &metal_info, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_dx12_external_info(null, &dx12_info, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(null, 1, &valid_iosurface, 10, &out_w, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(null, 1, &valid_d3d, 20, &out_w, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0xCAFE_1111), out_w);
    try std.testing.expectEqual(@as(u32, 0xBEEF_2222), out_h);
    for (std.mem.asBytes(&metal_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0xA5), b);
    for (std.mem.asBytes(&dx12_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0x5A), b);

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

    // 2. Null pointer argument checks.
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_metal_external_info(dev, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_dx12_external_info(dev, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 1, null, 1, &out_w, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 1, &valid_iosurface, 1, null, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 1, &valid_iosurface, 1, &out_w, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 1, null, 1, &out_w, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 1, &valid_d3d, 1, null, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 1, &valid_d3d, 1, &out_w, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0xCAFE_1111), out_w);
    try std.testing.expectEqual(@as(u32, 0xBEEF_2222), out_h);

    // 3. Strict struct_size checks (0, smaller, larger) must NOT read or write past struct_size.
    for ([_]u32{ 0, 4, @sizeOf(abi.MetalExternalInfo) - 4, @sizeOf(abi.MetalExternalInfo) + 4 }) |bad_sz| {
        @memset(std.mem.asBytes(&metal_info), 0xA5);
        metal_info.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_metal_external_info(dev, &metal_info, &err_buf, err_buf.len));
        try std.testing.expectEqual(bad_sz, metal_info.struct_size);
        for (std.mem.asBytes(&metal_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0xA5), b);
    }
    for ([_]u32{ 0, 4, @sizeOf(abi.DX12ExternalInfo) - 4, @sizeOf(abi.DX12ExternalInfo) + 4 }) |bad_sz| {
        @memset(std.mem.asBytes(&dx12_info), 0x5A);
        dx12_info.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_dx12_external_info(dev, &dx12_info, &err_buf, err_buf.len));
        try std.testing.expectEqual(bad_sz, dx12_info.struct_size);
        for (std.mem.asBytes(&dx12_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0x5A), b);
    }
    for ([_]u32{ 0, 4, @sizeOf(abi.IOSurfaceDesc) - 8, @sizeOf(abi.IOSurfaceDesc) + 8 }) |bad_sz| {
        var bad_io = valid_iosurface;
        bad_io.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 1, &bad_io, 1, &out_w, &out_h, &err_buf, err_buf.len));
        try std.testing.expectEqual(@as(u32, 0xCAFE_1111), out_w);
        try std.testing.expectEqual(@as(u32, 0xBEEF_2222), out_h);
    }
    for ([_]u32{ 0, 4, @sizeOf(abi.D3DTextureDesc) - 8, @sizeOf(abi.D3DTextureDesc) + 8 }) |bad_sz| {
        var bad_d3d = valid_d3d;
        bad_d3d.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 1, &bad_d3d, 1, &out_w, &out_h, &err_buf, err_buf.len));
        try std.testing.expectEqual(@as(u32, 0xCAFE_1111), out_w);
        try std.testing.expectEqual(@as(u32, 0xBEEF_2222), out_h);
    }

    // 4. Tiny 4-byte/8-byte caller buffers with bad struct_size must only read offset 0.
    var tiny_metal: u32 align(@alignOf(abi.MetalExternalInfo)) = 4;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_metal_external_info(dev, @ptrCast(&tiny_metal), &err_buf, err_buf.len));
    var tiny_dx12: u32 align(@alignOf(abi.DX12ExternalInfo)) = 4;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_dx12_external_info(dev, @ptrCast(&tiny_dx12), &err_buf, err_buf.len));
    var tiny_desc: [2]u32 align(@alignOf(abi.IOSurfaceDesc)) = .{ 8, 0xFFFF_FFFF };
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 1, @ptrCast(&tiny_desc), 1, &out_w, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 1, @ptrCast(&tiny_desc), 1, &out_w, &out_h, &err_buf, err_buf.len));

    // 5. IOSurface field validation (image_id == 0, unknown flags, surface == 0, shared_event != 0).
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 0, &valid_iosurface, 1, &out_w, &out_h, &err_buf, err_buf.len));
    for ([_]u32{ 2, 3, 1 << 31, 0xFFFF_FFFF }) |bad_flags| {
        var d = valid_iosurface;
        d.flags = bad_flags;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 1, &d, 1, &out_w, &out_h, &err_buf, err_buf.len));
    }
    {
        var d = valid_iosurface;
        d.surface = 0;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface(dev, 1, &d, 1, &out_w, &out_h, &err_buf, err_buf.len));
    }
    {
        var d = valid_iosurface;
        d.shared_event = 0x5555;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_iosurface(dev, 1, &d, 1, &out_w, &out_h, &err_buf, err_buf.len));
        try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(&err_buf, 0), "shared_event") != null);
    }
    {
        var d = valid_iosurface;
        d.shared_event = 0;
        d.shared_event_value = 1;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_iosurface(dev, 1, &d, 1, &out_w, &out_h, &err_buf, err_buf.len));
        try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(&err_buf, 0), "shared_event") != null);
    }

    // 6. D3D texture field validation (image_id == 0, unknown flags, handle == 0; fence_value ignored when fence == 0).
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 0, &valid_d3d, 1, &out_w, &out_h, &err_buf, err_buf.len));
    for ([_]u32{ 2, 3, 1 << 31, 0xFFFF_FFFF }) |bad_flags| {
        var d = valid_d3d;
        d.flags = bad_flags;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 1, &d, 1, &out_w, &out_h, &err_buf, err_buf.len));
    }
    {
        var d = valid_d3d;
        d.handle = 0;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture(dev, 1, &d, 1, &out_w, &out_h, &err_buf, err_buf.len));
    }

    // 7. Valid requests on null backend return err_unsupported without mutating outputs.
    @memset(std.mem.asBytes(&metal_info), 0xA5);
    metal_info.struct_size = @sizeOf(abi.MetalExternalInfo);
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_metal_external_info(dev, &metal_info, &err_buf, err_buf.len));
    for (std.mem.asBytes(&metal_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0xA5), b);

    @memset(std.mem.asBytes(&dx12_info), 0x5A);
    dx12_info.struct_size = @sizeOf(abi.DX12ExternalInfo);
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_dx12_external_info(dev, &dx12_info, &err_buf, err_buf.len));
    for (std.mem.asBytes(&dx12_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0x5A), b);

    {
        var opaque_io = valid_iosurface;
        opaque_io.flags = abi.external_image_flag_opaque;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_iosurface(dev, 1, &opaque_io, 1, &out_w, &out_h, &err_buf, err_buf.len));
        try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(&err_buf, 0), "not supported by this backend") != null);
    }
    {
        // fence == 0 with non-zero fence_value is accepted by validation and reaches backend check.
        var ready_d3d = valid_d3d;
        ready_d3d.flags = abi.external_image_flag_opaque;
        ready_d3d.fence = 0;
        ready_d3d.fence_value = 42;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_d3d_texture(dev, 1, &ready_d3d, 1, &out_w, &out_h, &err_buf, err_buf.len));
        try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(&err_buf, 0), "not supported by this backend") != null);
    }
    try std.testing.expectEqual(@as(u32, 0xCAFE_1111), out_w);
    try std.testing.expectEqual(@as(u32, 0xBEEF_2222), out_h);

    // 8. Lost device returns err_device_lost before checking other arguments and without mutating outputs.
    dev.?.markLost();
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_metal_external_info(dev, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_metal_external_info(dev, &metal_info, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_dx12_external_info(dev, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_dx12_external_info(dev, &dx12_info, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_iosurface(dev, 0, null, 0, null, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_iosurface(dev, 1, &valid_iosurface, 1, &out_w, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_d3d_texture(dev, 0, null, 0, null, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_d3d_texture(dev, 1, &valid_d3d, 1, &out_w, &out_h, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0xCAFE_1111), out_w);
    try std.testing.expectEqual(@as(u32, 0xBEEF_2222), out_h);
    for (std.mem.asBytes(&metal_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0xA5), b);
    for (std.mem.asBytes(&dx12_info)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0x5A), b);

    try std.testing.expectEqual(abi.Status.ok, ggfx_device_destroy(dev, &err_buf, err_buf.len));
}

test "external image dispatch publishes dimensions only on success, clamps format_count, and latches device-lost" {
    const MockBackend = struct {
        fail_err: ?Error = null,
        lost: bool = false,
        clobber_dims_on_fail: bool = false,
        overreport_formats: bool = false,
        last_token: u64 = 0,
        last_id: u32 = 0,

        pub fn isDeviceLost(self: *const @This()) bool {
            return self.lost;
        }

        pub fn metalExternalInfo(self: *const @This(), out: *abi.MetalExternalInfo) void {
            out.available = 1;
            out.supports_opaque = 1;
            out.supports_shared_event = 0;
            out.format_count = if (self.overreport_formats) 99 else 2;
            out.formats[0] = 0x42475241; // 'BGRA'
            out.formats[1] = 0x52474241; // 'RGBA'
            out.nv12_flags = 0xDEAD_BEEF;
        }

        pub fn dx12ExternalInfo(self: *const @This(), out: *abi.DX12ExternalInfo) void {
            out.available = 1;
            out.adapter_luid_low = 0x1234_5678;
            out.adapter_luid_high = -1;
            out.supports_fence = 1;
            out.supports_opaque_swizzle = 1;
            out.format_count = if (self.overreport_formats) 42 else 3;
            out.formats[0] = 87;
            out.formats[1] = 88;
            out.formats[2] = 28;
            out.nv12_flags = 0xDEAD_BEEF;
        }

        pub fn importIOSurfaceImage(
            self: *@This(),
            id: u32,
            _: *const abi.IOSurfaceDesc,
            release_token: u64,
            out_width: *u32,
            out_height: *u32,
            diag: *Diag,
        ) Error!void {
            self.last_id = id;
            self.last_token = release_token;
            if (self.fail_err) |err| {
                if (self.clobber_dims_on_fail) {
                    out_width.* = 777;
                    out_height.* = 888;
                }
                diag.set("mock iosurface failure");
                return err;
            }
            out_width.* = 17;
            out_height.* = 9;
        }

        pub fn importD3DTextureImage(
            self: *@This(),
            id: u32,
            _: *const abi.D3DTextureDesc,
            release_token: u64,
            out_width: *u32,
            out_height: *u32,
            diag: *Diag,
        ) Error!void {
            self.last_id = id;
            self.last_token = release_token;
            if (self.fail_err) |err| {
                if (self.clobber_dims_on_fail) {
                    out_width.* = 555;
                    out_height.* = 666;
                }
                diag.set("mock d3d failure");
                return err;
            }
            out_width.* = 33;
            out_height.* = 19;
        }
    };

    var dev = Device{
        .alloc_state = .init,
        .impl = undefined,
    };
    var mock = MockBackend{};
    var err_buf: [256]u8 = @splat(0);
    var diag = Diag.init(&err_buf, err_buf.len);

    // Info queries succeed, preserve struct_size, and clamp format_count <= 8. A backend without
    // the NV12 imports reports no NV12 flags, whatever it wrote there.
    mock.overreport_formats = true;
    var m_info = std.mem.zeroes(abi.MetalExternalInfo);
    m_info.struct_size = @sizeOf(abi.MetalExternalInfo);
    try std.testing.expectEqual(abi.Status.ok, callMetalExternalInfo(MockBackend, &dev, &mock, &m_info, &diag));
    try std.testing.expectEqual(@as(u32, @sizeOf(abi.MetalExternalInfo)), m_info.struct_size);
    try std.testing.expectEqual(@as(u32, 1), m_info.available);
    try std.testing.expectEqual(@as(u32, abi.external_max_formats), m_info.format_count);
    try std.testing.expectEqual(@as(u32, 0), m_info.nv12_flags);

    var d_info = std.mem.zeroes(abi.DX12ExternalInfo);
    d_info.struct_size = @sizeOf(abi.DX12ExternalInfo);
    try std.testing.expectEqual(abi.Status.ok, callDX12ExternalInfo(MockBackend, &dev, &mock, &d_info, &diag));
    try std.testing.expectEqual(@as(u32, @sizeOf(abi.DX12ExternalInfo)), d_info.struct_size);
    try std.testing.expectEqual(@as(u32, 0x1234_5678), d_info.adapter_luid_low);
    try std.testing.expectEqual(@as(i32, -1), d_info.adapter_luid_high);
    try std.testing.expectEqual(@as(u32, abi.external_max_formats), d_info.format_count);
    try std.testing.expectEqual(@as(u32, 0), d_info.nv12_flags);

    // Import failure leaves out_width/out_height untouched even if backend mutates its scratch out params.
    const io_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = 0x1234 };
    const d3d_desc = abi.D3DTextureDesc{ .struct_size = @sizeOf(abi.D3DTextureDesc), .flags = 0, .handle = 0x5678 };
    var w: u32 = 111;
    var h: u32 = 222;
    mock.fail_err = error.Unsupported;
    mock.clobber_dims_on_fail = true;
    try std.testing.expectEqual(abi.Status.err_unsupported, callImportIOSurface(MockBackend, &dev, &mock, 5, &io_desc, 99, &w, &h, &diag));
    try std.testing.expectEqual(@as(u32, 111), w);
    try std.testing.expectEqual(@as(u32, 222), h);
    try std.testing.expect(!dev.isLost());

    try std.testing.expectEqual(abi.Status.err_unsupported, callImportD3DTexture(MockBackend, &dev, &mock, 6, &d3d_desc, 100, &w, &h, &diag));
    try std.testing.expectEqual(@as(u32, 111), w);
    try std.testing.expectEqual(@as(u32, 222), h);
    try std.testing.expect(!dev.isLost());

    // Success publishes authoritative width/height.
    mock.fail_err = null;
    try std.testing.expectEqual(abi.Status.ok, callImportIOSurface(MockBackend, &dev, &mock, 7, &io_desc, 101, &w, &h, &diag));
    try std.testing.expectEqual(@as(u32, 17), w);
    try std.testing.expectEqual(@as(u32, 9), h);
    try std.testing.expectEqual(@as(u32, 7), mock.last_id);
    try std.testing.expectEqual(@as(u64, 101), mock.last_token);

    try std.testing.expectEqual(abi.Status.ok, callImportD3DTexture(MockBackend, &dev, &mock, 8, &d3d_desc, 102, &w, &h, &diag));
    try std.testing.expectEqual(@as(u32, 33), w);
    try std.testing.expectEqual(@as(u32, 19), h);
    try std.testing.expectEqual(@as(u32, 8), mock.last_id);
    try std.testing.expectEqual(@as(u64, 102), mock.last_token);

    // Backend DeviceLost latches device-lost and preserves previous out_width/out_height.
    mock.fail_err = error.OutOfMemory;
    mock.lost = true;
    try std.testing.expectEqual(abi.Status.err_device_lost, callImportD3DTexture(MockBackend, &dev, &mock, 9, &d3d_desc, 103, &w, &h, &diag));
    try std.testing.expect(dev.isLost());
    try std.testing.expectEqual(@as(u32, 33), w);
    try std.testing.expectEqual(@as(u32, 19), h);

    // Also verify DeviceLost latching via importIOSurfaceImage on a fresh device.
    var dev2 = Device{
        .alloc_state = .init,
        .impl = undefined,
    };
    mock.fail_err = error.DeviceLost;
    mock.lost = false;
    try std.testing.expectEqual(abi.Status.err_device_lost, callImportIOSurface(MockBackend, &dev2, &mock, 10, &io_desc, 104, &w, &h, &diag));
    try std.testing.expect(dev2.isLost());
    try std.testing.expectEqual(@as(u32, 33), w);
    try std.testing.expectEqual(@as(u32, 19), h);
}

test "DComp underlay background dispatch validates first, passes the raw visual address, and latches device-lost" {
    const MockBackend = struct {
        fail_err: ?Error = null,
        lost: bool = false,
        calls: u32 = 0,
        last_handle: u64 = 0,
        last_visual_addr: usize = 0,
        last_has_color: bool = false,
        last_rgb: u32 = 0,

        pub fn isDeviceLost(self: *const @This()) bool {
            return self.lost;
        }

        pub fn surfaceDCompSetUnderlayVisualBackground(
            self: *@This(),
            handle: u64,
            visual_addr: usize,
            has_color: bool,
            rgb: u32,
            diag: *Diag,
        ) Error!void {
            self.calls += 1;
            self.last_handle = handle;
            self.last_visual_addr = visual_addr;
            self.last_has_color = has_color;
            self.last_rgb = rgb;
            if (self.fail_err) |err| {
                diag.set("mock background failure");
                return err;
            }
        }
    };
    const call = callSurfaceDCompSetUnderlayVisualBackground;

    var dev = Device{
        .alloc_state = .init,
        .impl = undefined,
    };
    var mock = MockBackend{};
    var err_buf: [256]u8 = @splat(0);
    var diag = Diag.init(&err_buf, err_buf.len);
    // Misaligned for any COM interface pointer: it must reach the backend as a plain address.
    const odd: ?*anyopaque = @ptrFromInt(0x1235);

    // Invalid arguments never reach the backend.
    try std.testing.expectEqual(abi.Status.err_invalid_argument, call(MockBackend, &dev, &mock, 0, odd, 1, 0x00112233, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, call(MockBackend, &dev, &mock, 7, null, 1, 0x00112233, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, call(MockBackend, &dev, &mock, 7, null, 0, 0, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, call(MockBackend, &dev, &mock, 7, odd, 1, 0x01000000, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, call(MockBackend, &dev, &mock, 7, odd, 1, 0x80112233, &diag));
    try std.testing.expectEqual(@as(u32, 0), mock.calls);

    // A color arrives as it is, with the visual's raw address.
    try std.testing.expectEqual(abi.Status.ok, call(MockBackend, &dev, &mock, 7, odd, 1, 0x00112233, &diag));
    try std.testing.expectEqual(@as(u32, 1), mock.calls);
    try std.testing.expectEqual(@as(u64, 7), mock.last_handle);
    try std.testing.expectEqual(@as(usize, 0x1235), mock.last_visual_addr);
    try std.testing.expect(mock.last_has_color);
    try std.testing.expectEqual(@as(u32, 0x00112233), mock.last_rgb);

    // Any nonzero has_color is a color; black is one too.
    try std.testing.expectEqual(abi.Status.ok, call(MockBackend, &dev, &mock, 7, odd, 0x100, 0, &diag));
    try std.testing.expect(mock.last_has_color);
    try std.testing.expectEqual(@as(u32, 0), mock.last_rgb);

    // Without a color, rgb is ignored and the backend gets 0 for it.
    try std.testing.expectEqual(abi.Status.ok, call(MockBackend, &dev, &mock, 7, odd, 0, 0xffffffff, &diag));
    try std.testing.expectEqual(@as(u32, 3), mock.calls);
    try std.testing.expect(!mock.last_has_color);
    try std.testing.expectEqual(@as(u32, 0), mock.last_rgb);

    // A backend error is reported as it is, with the backend's message, and does not lose the device.
    mock.fail_err = error.UnknownHandle;
    try std.testing.expectEqual(abi.Status.err_unknown_handle, call(MockBackend, &dev, &mock, 7, odd, 1, 0, &diag));
    try std.testing.expectEqualStrings("mock background failure", std.mem.sliceTo(&err_buf, 0));
    mock.fail_err = error.Internal;
    try std.testing.expectEqual(abi.Status.err_internal, call(MockBackend, &dev, &mock, 7, odd, 1, 0, &diag));
    try std.testing.expect(!dev.isLost());

    // Any error of a backend that lost its device latches the loss.
    mock.lost = true;
    try std.testing.expectEqual(abi.Status.err_device_lost, call(MockBackend, &dev, &mock, 7, odd, 1, 0, &diag));
    try std.testing.expect(dev.isLost());

    // A lost device is reported before the arguments are checked, and the backend is not called.
    const calls = mock.calls;
    try std.testing.expectEqual(abi.Status.err_device_lost, call(MockBackend, &dev, &mock, 0, null, 1, 0xff000000, &diag));
    try std.testing.expectEqual(abi.Status.err_device_lost, call(MockBackend, &dev, &mock, 7, odd, 1, 0, &diag));
    try std.testing.expectEqual(calls, mock.calls);

    // error.DeviceLost latches the loss even before the backend itself reports it.
    var dev2 = Device{
        .alloc_state = .init,
        .impl = undefined,
    };
    mock.lost = false;
    mock.fail_err = error.DeviceLost;
    try std.testing.expectEqual(abi.Status.err_device_lost, call(MockBackend, &dev2, &mock, 7, odd, 0, 0, &diag));
    try std.testing.expect(dev2.isLost());

    // A backend without the method is unsupported, after the arguments are checked.
    const Bare = struct {
        pub fn isDeviceLost(_: *const @This()) bool {
            return false;
        }
    };
    var bare = Bare{};
    var dev3 = Device{
        .alloc_state = .init,
        .impl = undefined,
    };
    try std.testing.expectEqual(abi.Status.err_invalid_argument, call(Bare, &dev3, &bare, 7, odd, 1, 0x01000000, &diag));
    try std.testing.expectEqual(abi.Status.err_unsupported, call(Bare, &dev3, &bare, 7, odd, 1, 0x00112233, &diag));
    try std.testing.expect(!dev3.isLost());

    // Go calls the export through purego: seven arguments, within the eight it passes in registers.
    try std.testing.expectEqual(
        @as(usize, 7),
        @typeInfo(@TypeOf(ggfx_surface_dcomp_set_underlay_visual_background)).@"fn".param_types.len,
    );
}

test "NV12 exports take eight arguments, the info query six" {
    // Go calls these through purego, which passes at most eight arguments in registers the way
    // darwin/arm64 expects.
    const fn_len = struct {
        fn of(comptime f: anytype) usize {
            return @typeInfo(@TypeOf(f)).@"fn".param_types.len;
        }
    };
    try std.testing.expectEqual(@as(usize, 8), fn_len.of(ggfx_image_import_iosurface_nv12));
    try std.testing.expectEqual(@as(usize, 8), fn_len.of(ggfx_image_import_d3d_texture_nv12));
    try std.testing.expectEqual(@as(usize, 8), fn_len.of(ggfx_image_import_dmabuf_nv12));
    try std.testing.expectEqual(@as(usize, 6), fn_len.of(ggfx_vulkan_drm_nv12_info));
    try std.testing.expectEqual(@as(usize, 8), fn_len.of(ggfx_image_import_iosurface));
    try std.testing.expectEqual(@as(usize, 8), fn_len.of(ggfx_image_import_d3d_texture));
}

test "NV12 external image exports enforce validation, leave out untouched, and are unsupported on the null backend" {
    if (backend.Impl != null_backend.Backend) return;

    const out_size: u32 = @sizeOf(abi.ExternalNV12Out);
    const Probe = struct {
        /// An out as a caller passes it, but with every byte after struct_size a sentinel.
        fn fresh() abi.ExternalNV12Out {
            var out: abi.ExternalNV12Out = undefined;
            @memset(std.mem.asBytes(&out), 0xC3);
            out.struct_size = @sizeOf(abi.ExternalNV12Out);
            return out;
        }

        fn expectUntouched(out: *const abi.ExternalNV12Out, struct_size: u32) !void {
            try std.testing.expectEqual(struct_size, out.struct_size);
            for (std.mem.asBytes(out)[@sizeOf(u32)..]) |b| try std.testing.expectEqual(@as(u8, 0xC3), b);
        }

        fn expectDiag(buf: []const u8, needle: []const u8) !void {
            try std.testing.expect(std.mem.indexOf(u8, std.mem.sliceTo(buf, 0), needle) != null);
        }
    };

    var err_buf: [256]u8 = @splat(0);
    var out = Probe.fresh();

    const io_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = 0x1000 };
    const d3d_desc = abi.D3DTextureDesc{ .struct_size = @sizeOf(abi.D3DTextureDesc), .flags = 0, .handle = 0x2000 };
    var dmabuf_desc: abi.DMABufDesc = std.mem.zeroes(abi.DMABufDesc);
    dmabuf_desc.struct_size = @sizeOf(abi.DMABufDesc);
    dmabuf_desc.width = 64;
    dmabuf_desc.height = 36;
    dmabuf_desc.fourcc = abi.drm_format_nv12;
    dmabuf_desc.sync_file_fd = -1;
    dmabuf_desc.plane_count = 2;

    var mods: [4]u64 = @splat(0x5151_5151_5151_5151);
    var mod_count: u32 = 0xABCD_0123;

    // 1. A null device fails every export and writes nothing.
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(null, 1, 2, &io_desc, 10, &out, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "dev is null");
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(null, 1, 2, &d3d_desc, 10, &out, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(null, 1, 2, &dmabuf_desc, 10, &out, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_vulkan_drm_nv12_info(null, &mods, mods.len, &mod_count, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "dev is null");
    try Probe.expectUntouched(&out, out_size);
    try std.testing.expectEqual(@as(u32, 0xABCD_0123), mod_count);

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

    // 2. A null desc and a null out.
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, null, 1, &out, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "desc is null");
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, null, 1, &out, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "desc is null");
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(dev, 1, 2, null, 1, &out, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "desc is null");
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, &io_desc, 1, null, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "out is null");
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d3d_desc, 1, null, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "out is null");
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(dev, 1, 2, &dmabuf_desc, 1, null, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "out is null");
    try Probe.expectUntouched(&out, out_size);

    // 3. out.struct_size must be the struct's size exactly: nothing is read or written past it.
    for ([_]u32{ 0, 4, out_size - 4, out_size + 4, 0xFFFF_FFFF }) |bad_sz| {
        out = Probe.fresh();
        out.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, &io_desc, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "ExternalNV12Out struct_size mismatch");
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d3d_desc, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "ExternalNV12Out struct_size mismatch");
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(dev, 1, 2, &dmabuf_desc, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "ExternalNV12Out struct_size mismatch");
        try Probe.expectUntouched(&out, bad_sz);
    }
    var tiny_out: u32 align(@alignOf(abi.ExternalNV12Out)) = 4;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, &io_desc, 1, @ptrCast(&tiny_out), &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d3d_desc, 1, @ptrCast(&tiny_out), &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(dev, 1, 2, &dmabuf_desc, 1, @ptrCast(&tiny_out), &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 4), tiny_out);
    out = Probe.fresh();

    // 4. Both IDs non-zero and different.
    const IDs = struct { y: u32, uv: u32, diag: []const u8 };
    for ([_]IDs{
        .{ .y = 0, .uv = 2, .diag = "y_image_id must not be 0" },
        .{ .y = 1, .uv = 0, .diag = "uv_image_id must not be 0" },
        .{ .y = 0, .uv = 0, .diag = "y_image_id must not be 0" },
        .{ .y = 7, .uv = 7, .diag = "must differ" },
    }) |ids| {
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, ids.y, ids.uv, &io_desc, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, ids.diag);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, ids.y, ids.uv, &d3d_desc, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, ids.diag);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(dev, ids.y, ids.uv, &dmabuf_desc, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, ids.diag);
    }
    try Probe.expectUntouched(&out, out_size);

    // 5. desc.struct_size must be exact too, and a short desc is read at offset 0 alone.
    for ([_]u32{ 0, 4, @sizeOf(abi.IOSurfaceDesc) - 8, @sizeOf(abi.IOSurfaceDesc) + 8 }) |bad_sz| {
        var d = io_desc;
        d.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, &d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "IOSurfaceDesc struct_size mismatch");
    }
    for ([_]u32{ 0, 4, @sizeOf(abi.D3DTextureDesc) - 8, @sizeOf(abi.D3DTextureDesc) + 8 }) |bad_sz| {
        var d = d3d_desc;
        d.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "D3DTextureDesc struct_size mismatch");
    }
    for ([_]u32{ 0, 4, @sizeOf(abi.DMABufDesc) - 24, @sizeOf(abi.DMABufDesc) + 24 }) |bad_sz| {
        var d = dmabuf_desc;
        d.struct_size = bad_sz;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(dev, 1, 2, &d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "DMABufDesc struct_size mismatch");
    }
    var tiny_desc: [2]u32 align(8) = .{ 8, 0xFFFF_FFFF };
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, @ptrCast(&tiny_desc), 1, &out, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, @ptrCast(&tiny_desc), 1, &out, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_dmabuf_nv12(dev, 1, 2, @ptrCast(&tiny_desc), 1, &out, &err_buf, err_buf.len));
    try Probe.expectUntouched(&out, out_size);

    // 6. The descriptors' own fields are checked as the single-plane imports check them.
    for ([_]u32{ 2, 3, 1 << 31, 0xFFFF_FFFF }) |bad_flags| {
        var io = io_desc;
        io.flags = bad_flags;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, &io, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "unknown flags");
        var d3d = d3d_desc;
        d3d.flags = bad_flags;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d3d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "unknown flags");
    }
    {
        var d = io_desc;
        d.surface = 0;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_iosurface_nv12(dev, 1, 2, &d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "surface is 0");
    }
    {
        var d = io_desc;
        d.shared_event = 0x5555;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_iosurface_nv12(dev, 1, 2, &d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "shared_event");
        d.shared_event = 0;
        d.shared_event_value = 1;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_iosurface_nv12(dev, 1, 2, &d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "shared_event");
    }
    {
        var d = d3d_desc;
        d.handle = 0;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "handle is 0");
    }
    try Probe.expectUntouched(&out, out_size);

    // 7. What passes every check reaches a backend that has no NV12 import: unsupported, with a
    // message that says so, and out as it was. The opaque flag is no error.
    {
        var io = io_desc;
        io.flags = abi.external_image_flag_opaque;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_iosurface_nv12(dev, 1, 2, &io, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "IOSurface NV12 external image import is not supported by this backend");
        var d3d = d3d_desc;
        d3d.flags = abi.external_image_flag_opaque;
        d3d.fence_value = 42;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d3d, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "Direct3D 12 NV12 external image import is not supported by this backend");
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_dmabuf_nv12(dev, 1, 2, &dmabuf_desc, 1, &out, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "DMA-BUF NV12 external image import is not supported by this backend");
        // A single-plane format goes the same way: the export is for both.
        var rgba = dmabuf_desc;
        rgba.fourcc = abi.drm_format_abgr8888;
        rgba.plane_count = 1;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_dmabuf_nv12(dev, 1, 2, &rgba, 1, &out, &err_buf, err_buf.len));
    }
    try Probe.expectUntouched(&out, out_size);

    // 8. The single-plane DMA-BUF import never takes NV12, and says where it goes.
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_dmabuf(dev, 1, &dmabuf_desc, 1, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "ggfx_image_import_dmabuf_nv12");
    {
        var rgba = dmabuf_desc;
        rgba.fourcc = abi.drm_format_argb8888;
        rgba.plane_count = 1;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_dmabuf(dev, 1, &rgba, 1, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "DMA-BUF external image import is not supported by this backend");
        // A desc of another size is not read for its format.
        var short = dmabuf_desc;
        short.struct_size = 8;
        try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_image_import_dmabuf(dev, 1, &short, 1, &err_buf, err_buf.len));
        try Probe.expectDiag(&err_buf, "DMA-BUF external image import is not supported by this backend");
    }

    // 9. The NV12 modifier query: its own null checks, then unsupported, the count as it was.
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_vulkan_drm_nv12_info(dev, &mods, mods.len, null, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "out_count is null");
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx_vulkan_drm_nv12_info(dev, null, 4, &mod_count, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "out_mods is null with non-zero mod_cap");
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_vulkan_drm_nv12_info(dev, null, 0, &mod_count, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "not supported by this backend");
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx_vulkan_drm_nv12_info(dev, &mods, mods.len, &mod_count, &err_buf, err_buf.len));
    try std.testing.expectEqual(@as(u32, 0xABCD_0123), mod_count);
    for (mods) |m| try std.testing.expectEqual(@as(u64, 0x5151_5151_5151_5151), m);

    // 10. A lost device says so before any other argument is looked at, and writes nothing.
    dev.?.markLost();
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_iosurface_nv12(dev, 0, 0, null, 0, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_iosurface_nv12(dev, 1, 2, &io_desc, 1, &out, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_d3d_texture_nv12(dev, 0, 0, null, 0, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_d3d_texture_nv12(dev, 1, 2, &d3d_desc, 1, &out, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_dmabuf_nv12(dev, 0, 0, null, 0, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_dmabuf_nv12(dev, 1, 2, &dmabuf_desc, 1, &out, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_image_import_dmabuf(dev, 1, &dmabuf_desc, 1, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_vulkan_drm_nv12_info(dev, null, 4, null, &err_buf, err_buf.len));
    try std.testing.expectEqual(abi.Status.err_device_lost, ggfx_vulkan_drm_nv12_info(dev, &mods, mods.len, &mod_count, &err_buf, err_buf.len));
    try Probe.expectDiag(&err_buf, "device is lost");
    try Probe.expectUntouched(&out, out_size);
    try std.testing.expectEqual(@as(u32, 0xABCD_0123), mod_count);

    try std.testing.expectEqual(abi.Status.ok, ggfx_device_destroy(dev, &err_buf, err_buf.len));
}

test "NV12 dispatch publishes out only on success, passes IDs and token through, gates the info flags, and latches device-lost" {
    const MockBackend = struct {
        fail_err: ?Error = null,
        lost: bool = false,
        single_plane: bool = false,
        available: u32 = 1,
        calls: u32 = 0,
        last_y: u32 = 0,
        last_uv: u32 = 0,
        last_token: u64 = 0,
        /// The scratch out as the backend received it.
        seen: abi.ExternalNV12Out = undefined,
        nv12_mods: []const u64 = &.{},
        last_mod_cap: u32 = 0,
        seen_count: u32 = 0xFFFF_FFFF,

        pub fn isDeviceLost(self: *const @This()) bool {
            return self.lost;
        }

        pub fn metalExternalInfo(self: *const @This(), out: *abi.MetalExternalInfo) void {
            out.available = self.available;
            out.format_count = 2;
            out.formats[0] = 0x42475241; // 'BGRA'
            out.formats[1] = 0x52474241; // 'RGBA'
            out.nv12_flags = 0xDEAD_BEEF;
        }

        pub fn dx12ExternalInfo(self: *const @This(), out: *abi.DX12ExternalInfo) void {
            out.available = self.available;
            out.format_count = 3;
            out.formats[0] = 87;
            out.formats[1] = 88;
            out.formats[2] = 28;
            out.nv12_flags = 0xDEAD_BEEF;
        }

        fn import(
            self: *@This(),
            y_id: u32,
            uv_id: u32,
            release_token: u64,
            out: *abi.ExternalNV12Out,
            diag: *Diag,
            w: u32,
            h: u32,
        ) Error!void {
            self.calls += 1;
            self.last_y = y_id;
            self.last_uv = uv_id;
            self.last_token = release_token;
            self.seen = out.*;
            // Whatever comes of it, the backend scribbles over all it was given.
            out.* = .{
                .struct_size = 0xBAD0_BAD0,
                .width = w,
                .height = h,
                .uv_width = if (self.single_plane) 0 else (w + 1) / 2,
                .uv_height = if (self.single_plane) 0 else (h + 1) / 2,
                .yuv_matrix = if (self.single_plane) 0 else abi.yuv_matrix_bt709,
                .yuv_range = if (self.single_plane) 0 else abi.yuv_range_limited,
                .reserved = 0xBAD1_BAD1,
            };
            if (self.fail_err) |err| {
                diag.set("mock nv12 failure");
                return err;
            }
        }

        pub fn importIOSurfaceNV12(
            self: *@This(),
            y_id: u32,
            uv_id: u32,
            _: *const abi.IOSurfaceDesc,
            release_token: u64,
            out: *abi.ExternalNV12Out,
            diag: *Diag,
        ) Error!void {
            return self.import(y_id, uv_id, release_token, out, diag, 17, 9);
        }

        pub fn importD3DTextureNV12(
            self: *@This(),
            y_id: u32,
            uv_id: u32,
            _: *const abi.D3DTextureDesc,
            release_token: u64,
            out: *abi.ExternalNV12Out,
            diag: *Diag,
        ) Error!void {
            return self.import(y_id, uv_id, release_token, out, diag, 1920, 1080);
        }

        pub fn importDMABufNV12(
            self: *@This(),
            y_id: u32,
            uv_id: u32,
            desc: *const abi.DMABufDesc,
            release_token: u64,
            out: *abi.ExternalNV12Out,
            diag: *Diag,
        ) Error!void {
            return self.import(y_id, uv_id, release_token, out, diag, desc.width, desc.height);
        }

        pub fn queryVulkanDRMNV12Info(
            self: *@This(),
            out_mods: ?[*]u64,
            mod_cap: u32,
            out_count: *u32,
            diag: *Diag,
        ) Error!void {
            self.last_mod_cap = mod_cap;
            self.seen_count = out_count.*;
            out_count.* = @intCast(self.nv12_mods.len);
            if (out_mods) |dst| {
                const n = @min(mod_cap, self.nv12_mods.len);
                @memcpy(dst[0..n], self.nv12_mods[0..n]);
            }
            if (self.fail_err) |err| {
                diag.set("mock nv12 info failure");
                return err;
            }
        }
    };

    var dev = Device{ .alloc_state = .init, .impl = undefined };
    var mock = MockBackend{};
    var err_buf: [256]u8 = @splat(0);
    var diag = Diag.init(&err_buf, err_buf.len);

    // The info queries keep the one NV12 flag there is, of a backend that has the import and
    // says it is available, and drop every other bit.
    var m_info = std.mem.zeroes(abi.MetalExternalInfo);
    m_info.struct_size = @sizeOf(abi.MetalExternalInfo);
    try std.testing.expectEqual(abi.Status.ok, callMetalExternalInfo(MockBackend, &dev, &mock, &m_info, &diag));
    try std.testing.expectEqual(abi.external_nv12_flag_supported, m_info.nv12_flags);
    try std.testing.expectEqual(@as(u32, 2), m_info.format_count);
    var d_info = std.mem.zeroes(abi.DX12ExternalInfo);
    d_info.struct_size = @sizeOf(abi.DX12ExternalInfo);
    try std.testing.expectEqual(abi.Status.ok, callDX12ExternalInfo(MockBackend, &dev, &mock, &d_info, &diag));
    try std.testing.expectEqual(abi.external_nv12_flag_supported, d_info.nv12_flags);
    try std.testing.expectEqual(@as(u32, 3), d_info.format_count);
    mock.available = 0;
    try std.testing.expectEqual(abi.Status.ok, callMetalExternalInfo(MockBackend, &dev, &mock, &m_info, &diag));
    try std.testing.expectEqual(@as(u32, 0), m_info.nv12_flags);
    try std.testing.expectEqual(abi.Status.ok, callDX12ExternalInfo(MockBackend, &dev, &mock, &d_info, &diag));
    try std.testing.expectEqual(@as(u32, 0), d_info.nv12_flags);
    mock.available = 1;

    const io_desc = abi.IOSurfaceDesc{ .struct_size = @sizeOf(abi.IOSurfaceDesc), .flags = 0, .surface = 0x1234 };
    const d3d_desc = abi.D3DTextureDesc{ .struct_size = @sizeOf(abi.D3DTextureDesc), .flags = 0, .handle = 0x5678 };
    var dmabuf_desc: abi.DMABufDesc = std.mem.zeroes(abi.DMABufDesc);
    dmabuf_desc.struct_size = @sizeOf(abi.DMABufDesc);
    dmabuf_desc.width = 64;
    dmabuf_desc.height = 36;
    dmabuf_desc.fourcc = abi.drm_format_nv12;
    dmabuf_desc.plane_count = 2;

    const before = abi.ExternalNV12Out{
        .width = 111,
        .height = 222,
        .uv_width = 333,
        .uv_height = 444,
        .yuv_matrix = 555,
        .yuv_range = 666,
        .reserved = 777,
    };
    var out = before;

    // What fails validation never reaches the backend.
    try std.testing.expectEqual(abi.Status.err_invalid_argument, callImportIOSurfaceNV12(MockBackend, &dev, &mock, 5, 5, &io_desc, 1, &out, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, callImportD3DTextureNV12(MockBackend, &dev, &mock, 0, 5, &d3d_desc, 1, &out, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, callImportDMABufNV12(MockBackend, &dev, &mock, 5, 0, &dmabuf_desc, 1, &out, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, callImportDMABufNV12(MockBackend, &dev, &mock, 5, 6, &dmabuf_desc, 1, null, &diag));
    try std.testing.expectEqual(@as(u32, 0), mock.calls);
    try std.testing.expectEqual(before, out);

    // A backend failure leaves out as it was, though the backend wrote to what it was given.
    mock.fail_err = error.Unsupported;
    try std.testing.expectEqual(abi.Status.err_unsupported, callImportIOSurfaceNV12(MockBackend, &dev, &mock, 5, 6, &io_desc, 99, &out, &diag));
    try std.testing.expectEqualStrings("mock nv12 failure", diag.slice());
    try std.testing.expectEqual(before, out);
    mock.fail_err = error.DuplicateHandle;
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, callImportD3DTextureNV12(MockBackend, &dev, &mock, 5, 6, &d3d_desc, 99, &out, &diag));
    try std.testing.expectEqual(before, out);
    mock.fail_err = error.InvalidArgument;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, callImportDMABufNV12(MockBackend, &dev, &mock, 5, 6, &dmabuf_desc, 99, &out, &diag));
    try std.testing.expectEqual(before, out);
    try std.testing.expectEqual(@as(u32, 3), mock.calls);
    try std.testing.expect(!dev.isLost());

    // Success publishes what was imported, with the size and the reserved word set here. The
    // backend is handed an out of its own, with struct_size set and nothing else.
    mock.fail_err = null;
    try std.testing.expectEqual(abi.Status.ok, callImportIOSurfaceNV12(MockBackend, &dev, &mock, 7, 8, &io_desc, 101, &out, &diag));
    try std.testing.expectEqual(abi.ExternalNV12Out{}, mock.seen);
    try std.testing.expectEqual(abi.ExternalNV12Out{
        .width = 17,
        .height = 9,
        .uv_width = 9,
        .uv_height = 5,
        .yuv_matrix = abi.yuv_matrix_bt709,
        .yuv_range = abi.yuv_range_limited,
    }, out);
    try std.testing.expectEqual(@as(u32, 7), mock.last_y);
    try std.testing.expectEqual(@as(u32, 8), mock.last_uv);
    try std.testing.expectEqual(@as(u64, 101), mock.last_token);

    out = before;
    try std.testing.expectEqual(abi.Status.ok, callImportD3DTextureNV12(MockBackend, &dev, &mock, 9, 10, &d3d_desc, 102, &out, &diag));
    try std.testing.expectEqual(abi.ExternalNV12Out{
        .width = 1920,
        .height = 1080,
        .uv_width = 960,
        .uv_height = 540,
        .yuv_matrix = abi.yuv_matrix_bt709,
        .yuv_range = abi.yuv_range_limited,
    }, out);
    try std.testing.expectEqual(@as(u32, 9), mock.last_y);
    try std.testing.expectEqual(@as(u32, 10), mock.last_uv);
    try std.testing.expectEqual(@as(u64, 102), mock.last_token);

    out = before;
    try std.testing.expectEqual(abi.Status.ok, callImportDMABufNV12(MockBackend, &dev, &mock, 11, 12, &dmabuf_desc, 0, &out, &diag));
    try std.testing.expectEqual(abi.ExternalNV12Out{
        .width = 64,
        .height = 36,
        .uv_width = 32,
        .uv_height = 18,
        .yuv_matrix = abi.yuv_matrix_bt709,
        .yuv_range = abi.yuv_range_limited,
    }, out);
    try std.testing.expectEqual(@as(u32, 11), mock.last_y);
    try std.testing.expectEqual(@as(u32, 12), mock.last_uv);
    try std.testing.expectEqual(@as(u64, 0), mock.last_token);

    // A single-plane import is told by a chroma size of 0.
    mock.single_plane = true;
    out = before;
    try std.testing.expectEqual(abi.Status.ok, callImportIOSurfaceNV12(MockBackend, &dev, &mock, 13, 14, &io_desc, 103, &out, &diag));
    try std.testing.expectEqual(abi.ExternalNV12Out{ .width = 17, .height = 9 }, out);
    mock.single_plane = false;

    // The modifier query: the count is of all there are, whatever the room; a failure leaves the
    // caller's count as it was.
    const all_mods = [_]u64{ 0, 0x0100_0000_0000_0002, 0x0100_0000_0000_0004 };
    mock.nv12_mods = &all_mods;
    var mods: [2]u64 = @splat(0xEEEE_EEEE_EEEE_EEEE);
    var count: u32 = 0xABCD;
    try std.testing.expectEqual(abi.Status.ok, callVulkanDRMNV12Info(MockBackend, &dev, &mock, &mods, mods.len, &count, &diag));
    try std.testing.expectEqual(@as(u32, 3), count);
    try std.testing.expectEqual(@as(u32, 0), mock.seen_count);
    try std.testing.expectEqual(@as(u32, 2), mock.last_mod_cap);
    try std.testing.expectEqualSlices(u64, all_mods[0..2], &mods);
    count = 0xABCD;
    try std.testing.expectEqual(abi.Status.ok, callVulkanDRMNV12Info(MockBackend, &dev, &mock, null, 0, &count, &diag));
    try std.testing.expectEqual(@as(u32, 3), count);
    try std.testing.expectEqual(abi.Status.err_invalid_argument, callVulkanDRMNV12Info(MockBackend, &dev, &mock, null, 1, &count, &diag));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, callVulkanDRMNV12Info(MockBackend, &dev, &mock, &mods, mods.len, null, &diag));
    count = 0xABCD;
    mock.fail_err = error.OutOfMemory;
    try std.testing.expectEqual(abi.Status.err_out_of_memory, callVulkanDRMNV12Info(MockBackend, &dev, &mock, &mods, mods.len, &count, &diag));
    try std.testing.expectEqual(@as(u32, 0xABCD), count);
    try std.testing.expect(!dev.isLost());

    // A backend that is lost, or says DeviceLost, latches the device; out stays as it was, and
    // nothing reaches the backend afterwards.
    out = before;
    mock.fail_err = error.OutOfMemory;
    mock.lost = true;
    try std.testing.expectEqual(abi.Status.err_device_lost, callImportD3DTextureNV12(MockBackend, &dev, &mock, 15, 16, &d3d_desc, 104, &out, &diag));
    try std.testing.expect(dev.isLost());
    try std.testing.expectEqual(before, out);
    const calls = mock.calls;
    mock.fail_err = null;
    mock.lost = false;
    try std.testing.expectEqual(abi.Status.err_device_lost, callImportIOSurfaceNV12(MockBackend, &dev, &mock, 17, 18, &io_desc, 105, &out, &diag));
    try std.testing.expectEqual(abi.Status.err_device_lost, callImportDMABufNV12(MockBackend, &dev, &mock, 17, 18, &dmabuf_desc, 105, &out, &diag));
    try std.testing.expectEqual(abi.Status.err_device_lost, callVulkanDRMNV12Info(MockBackend, &dev, &mock, &mods, mods.len, &count, &diag));
    try std.testing.expectEqual(calls, mock.calls);
    try std.testing.expectEqual(before, out);

    var dev2 = Device{ .alloc_state = .init, .impl = undefined };
    mock.fail_err = error.DeviceLost;
    try std.testing.expectEqual(abi.Status.err_device_lost, callImportIOSurfaceNV12(MockBackend, &dev2, &mock, 19, 20, &io_desc, 106, &out, &diag));
    try std.testing.expect(dev2.isLost());
    try std.testing.expectEqual(before, out);

    var dev3 = Device{ .alloc_state = .init, .impl = undefined };
    try std.testing.expectEqual(abi.Status.err_device_lost, callImportDMABufNV12(MockBackend, &dev3, &mock, 19, 20, &dmabuf_desc, 106, &out, &diag));
    try std.testing.expect(dev3.isLost());

    var dev4 = Device{ .alloc_state = .init, .impl = undefined };
    count = 0xABCD;
    try std.testing.expectEqual(abi.Status.err_device_lost, callVulkanDRMNV12Info(MockBackend, &dev4, &mock, &mods, mods.len, &count, &diag));
    try std.testing.expect(dev4.isLost());
    try std.testing.expectEqual(@as(u32, 0xABCD), count);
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

test "rectParts turns an ABI rect into origin and i64 size, zeroing empty rects" {
    const max = std.math.maxInt(i32);
    const min = std.math.minInt(i32);
    try std.testing.expectEqual(RectParts{ .x = 2, .y = 3, .w = 5, .h = 7 }, rectParts(.{ .x0 = 2, .y0 = 3, .x1 = 7, .y1 = 10 }));
    try std.testing.expectEqual(RectParts{ .x = 0, .y = 0, .w = 0, .h = 0 }, rectParts(.{ .x0 = 5, .y0 = 0, .x1 = 5, .y1 = 10 }));
    try std.testing.expectEqual(RectParts{ .x = 0, .y = 0, .w = 0, .h = 0 }, rectParts(.{ .x0 = 9, .y0 = 9, .x1 = 1, .y1 = 1 }));
    try std.testing.expectEqual(RectParts{ .x = min, .y = min, .w = @as(i64, max) - min, .h = @as(i64, max) - min }, rectParts(.{ .x0 = min, .y0 = min, .x1 = max, .y1 = max }));
    try std.testing.expectEqual(RectParts{ .x = min, .y = 0, .w = @as(i64, 1024) - min, .h = 10 }, rectParts(.{ .x0 = min, .y0 = 0, .x1 = 1024, .y1 = 10 }));
}
