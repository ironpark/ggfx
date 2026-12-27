const std = @import("std");
const sync = @import("../sync.zig");
const time = @import("../time.zig");
const mtl = @import("mtl.zig");
const ca = @import("ca.zig");
const cf = @import("cf.zig");
const iosurface = @import("iosurface.zig");
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const motion = @import("motion.zig");

/// How long after the last present before the non-front IOSurface is marked purgeable.
pub const swap_idle_ns: u64 = 250 * std.time.ns_per_ms;

/// Maximum time acquire waits for the window server to finish reading the back IOSurface.
pub const most_in_use_wait_ns: u64 = 20 * std.time.ns_per_ms;
pub const in_use_poll_ns: u64 = 250 * std.time.ns_per_us;

pub const SwapBuffer = struct {
    surface: iosurface.IOSurfaceRef = null,
    tex: mtl.Texture = .{},
    volatile_flag: bool = false,
    shown: bool = false,
};

pub const AcquireResult = struct {
    tex: mtl.Texture = .{},
    previous: bool = false,
};

pub const PresentToken = struct {
    surface: iosurface.IOSurfaceRef,
    tex: mtl.Texture = .{},
    layer: ca.Layer,
    buf_idx: usize,
};

/// Two-buffer IOSurface swapchain matching Go `swapchain_macos.go`.
pub const SwapChain = struct {
    layer: ca.Layer,
    device: mtl.Device,
    color_space: u32,

    mu: sync.Mutex = .{},
    width: u32 = 0,
    height: u32 = 0,
    bufs: [2]SwapBuffer = .{ .{}, .{} },
    front: i32 = -1,
    drawing: i32 = -1,
    dropped: bool = false,
    released: bool = false,
    has_presented: bool = false,
    last_present_ns: u64 = 0,
    /// The compositor-driven layers shown over the layer, changed with a present or at once.
    motion: motion.Manager = .{},
    /// Target opacity applied atomically on the layer in `finishShow`.
    opaque_flag: bool = true,
    /// Whether the layer shows a frame of the chain: from the first present shown until the chain
    /// is dropped.
    on_screen: bool = false,

    pub fn create(device: mtl.Device, color_space: u32, transparent: bool) ?SwapChain {
        if (iosurface.ensureLoaded() == null) return null;
        const layer = ca.Layer.create() orelse return null;
        layer.setOpaque(!transparent);
        return .{
            .layer = layer,
            .device = device,
            .color_space = color_space,
            .opaque_flag = !transparent,
        };
    }

    /// Updates target opacity to apply atomically inside the next present's CATransaction.
    /// Returns true if the opacity changed. Safe to call from any thread.
    pub fn setOpaque(self: *SwapChain, opaque_flag: bool) bool {
        self.mu.lock();
        defer self.mu.unlock();
        if (self.released or self.opaque_flag == opaque_flag) return false;
        self.opaque_flag = opaque_flag;
        return true;
    }

    /// Whether loops set now would be shown. Safe to call from any thread.
    pub fn supportsLoops(self: *SwapChain) bool {
        if (!motion.Manager.available()) return false;
        self.mu.lock();
        defer self.mu.unlock();
        return !self.released;
    }

    /// Records the loops the next present shows, in its CATransaction. Safe to call from any
    /// thread. `error.Unsupported` once released.
    pub fn setLoops(self: *SwapChain, gpa: std.mem.Allocator, loops: []const abi.NativeLoop) errors.Error!void {
        if (!motion.Manager.available()) return error.Unsupported;
        self.mu.lock();
        defer self.mu.unlock();
        if (self.released) return error.Unsupported;
        try self.motion.setLoops(gpa, loops);
    }

    /// Records the layers the chain shows over its buffers, which replace the loops as well.
    /// They show with the next present, in its CATransaction, or with `now` in one of their
    /// own before this returns, unless the chain shows nothing yet, or no more, when they wait
    /// for its next present all the same. Safe to call from any thread. `error.Unsupported`
    /// once released.
    pub fn setMotionLayers(self: *SwapChain, gpa: std.mem.Allocator, layers: []const abi.MotionLayer, now: bool) errors.Error!void {
        if (try self.setMotionLayersNoFlush(gpa, layers, now)) {
            // The calling thread may have no run loop to commit the transaction.
            ca.Transaction.flush();
        }
    }

    /// Like `setMotionLayers`, but returns whether a CATransaction was committed so callers
    /// holding outer locks (such as `Backend.surfaces_lock`) can flush after unlocking.
    pub fn setMotionLayersNoFlush(self: *SwapChain, gpa: std.mem.Allocator, layers: []const abi.MotionLayer, now: bool) errors.Error!bool {
        if (!motion.Manager.available()) return error.Unsupported;
        self.mu.lock();
        if (self.released) {
            self.mu.unlock();
            return error.Unsupported;
        }
        self.motion.setPending(gpa, layers) catch |err| {
            self.mu.unlock();
            return err;
        };
        // A chain whose frame is not on the layer yet, or no more, has nothing to show layers over.
        const shown = now and !self.dropped and self.on_screen and self.front >= 0 and self.layer.id != null;
        if (shown) {
            ca.Transaction.begin();
            ca.Transaction.setDisableActions(true);
            self.motion.apply(self.layer.id, self.width, self.height, self.color_space);
            ca.Transaction.commit();
        }
        self.mu.unlock();
        return shown;
    }

    /// Whether the chain currently holds a GPU-resident sprite or flip book for
    /// `(sprite_id, sprite_version)` in its pending layers or GPU caches. Safe to call from any thread.
    pub fn hasMotionSprite(self: *SwapChain, sprite_id: u64, sprite_version: u64) bool {
        if (sprite_id == 0 or sprite_version == 0) return false;
        self.mu.lock();
        defer self.mu.unlock();
        if (self.released) return false;
        return self.motion.hasSprite(sprite_id, sprite_version);
    }

    /// Frame count (> 0) of a GPU-resident flip book matching `(sprite_id, sprite_version, color)`,
    /// or 0 if none is resident. Safe to call from any thread.
    pub fn motionFramesCount(self: *SwapChain, sprite_id: u64, sprite_version: u64, color: [4]u8) u32 {
        if (sprite_id == 0 or sprite_version == 0) return 0;
        self.mu.lock();
        defer self.mu.unlock();
        if (self.released) return 0;
        return self.motion.framesCount(sprite_id, sprite_version, color);
    }

    fn newBuffer(self: *SwapChain, w: u32, h: u32) ?SwapBuffer {
        const surf = iosurface.createBGRA(w, h, self.color_space) orelse return null;
        const tex = self.device.newTextureWithIOSurface(.{
            .texture_type = .type_2d,
            .pixel_format = .bgra8_unorm,
            .width = w,
            .height = h,
            .storage_mode = self.device.textureStorageMode(),
            .usage = mtl.texture_usage_render_target | mtl.texture_usage_shader_read,
        }, surf, 0);
        if (tex.isNull()) {
            cf.release(surf);
            return null;
        }
        return .{
            .surface = surf,
            .tex = tex,
            .volatile_flag = false,
            .shown = false,
        };
    }

    fn freeLocked(self: *SwapChain, idx: usize) void {
        const b = &self.bufs[idx];
        if (b.surface == null) return;
        b.tex.release();
        cf.release(b.surface);
        b.* = .{};
    }

    pub fn acquire(self: *SwapChain, w: u32, h: u32) AcquireResult {
        self.mu.lock();
        if (self.released or w == 0 or h == 0) {
            self.mu.unlock();
            return .{};
        }
        self.dropped = false;
        if (self.width != w or self.height != h) {
            self.freeLocked(0);
            self.freeLocked(1);
            self.width = w;
            self.height = h;
            self.front = -1;
        }
        const i: usize = if (self.front == 0) 1 else 0;
        const b = &self.bufs[i];
        if (b.surface == null) {
            const nb = self.newBuffer(w, h) orelse {
                self.mu.unlock();
                return .{};
            };
            b.* = nb;
        }
        if (b.volatile_flag) {
            var old_state: u32 = 0;
            _ = iosurface.setPurgeable(b.surface, iosurface.purgeable_non_volatile, &old_state);
            b.volatile_flag = false;
            if (old_state == iosurface.purgeable_empty) {
                b.shown = false;
            }
        }
        const previous = b.shown and self.front >= 0;
        b.shown = false;
        const surf = b.surface;
        const tex = b.tex;
        self.drawing = @intCast(i);
        _ = cf.retain(surf);
        self.mu.unlock();

        // Wait for the window server without holding self.mu so drop() on main thread does not stall.
        const start = time.monotonicNs();
        while (time.monotonicNs() - start < most_in_use_wait_ns) {
            if (!iosurface.isInUse(surf)) break;
            time.sleepNs(in_use_poll_ns);
        }
        cf.release(surf);

        self.mu.lock();
        defer self.mu.unlock();
        if (self.released or self.drawing != @as(i32, @intCast(i)) or self.bufs[i].surface != surf) {
            return .{};
        }
        return .{ .tex = tex, .previous = previous };
    }

    /// Cancels an acquired-but-unpresented drawing buffer (e.g., on resize, screen disposal,
    /// or uncommitted batch abort) so a subsequent acquire takes a fresh buffer and `drop()`
    /// is not blocked by a stale `drawing` slot.
    pub fn discardDrawing(self: *SwapChain) void {
        self.mu.lock();
        self.drawing = -1;
        self.mu.unlock();
    }

    /// Commits buffer ownership transition from `drawing` to `front` and returns a retained token
    /// for showing via CATransaction (either immediately, via dispatch, or deferred to main thread).
    pub fn beginPresent(self: *SwapChain) ?PresentToken {
        self.mu.lock();
        defer self.mu.unlock();
        const i_signed = self.drawing;
        self.drawing = -1;
        if (self.released or i_signed < 0) return null;
        const i: usize = @intCast(i_signed);
        const surf = self.bufs[i].surface;
        if (surf == null) return null;
        const tex = self.bufs[i].tex;

        _ = cf.retain(surf);
        if (!tex.isNull()) tex.retain();
        self.layer.retain();
        self.bufs[i].shown = true;
        self.front = i_signed;
        self.has_presented = true;
        self.last_present_ns = time.monotonicNs();

        return .{
            .surface = surf,
            .tex = tex,
            .layer = self.layer,
            .buf_idx = i,
        };
    }

    /// Presents `tok` on the CALayer inside a disabled-actions CATransaction, then releases `tok`.
    pub fn finishShow(self: *SwapChain, tok: PresentToken) void {
        self.finishShowEx(tok, true);
    }

    /// Presents `tok` on the CALayer inside a disabled-actions CATransaction, optionally flushing
    /// the transaction. Passing `flush = false` lets a main-thread caller nest this inside an
    /// outer CATransaction together with sibling NSView geometry/visibility mutations.
    pub fn finishShowEx(self: *SwapChain, tok: PresentToken, flush: bool) void {
        defer {
            if (!tok.tex.isNull()) tok.tex.release();
            cf.release(tok.surface);
            tok.layer.release();
        }
        self.mu.lock();
        const valid = !self.released and
            !self.dropped and
            self.layer.id == tok.layer.id and
            self.front == @as(i32, @intCast(tok.buf_idx)) and
            self.bufs[tok.buf_idx].surface == tok.surface;
        if (valid) {
            ca.Transaction.begin();
            ca.Transaction.setDisableActions(true);
            tok.layer.setOpaque(self.opaque_flag);
            tok.layer.setContents(tok.surface);
            self.on_screen = true;
            self.motion.apply(tok.layer.id, self.width, self.height, self.color_space);
            ca.Transaction.commit();
        }
        self.mu.unlock();
        if (valid and flush) {
            ca.Transaction.flush();
        }
    }

    /// Releases a PresentToken without presenting (e.g., when surface is disposed before drain).
    pub fn cancelPresentToken(tok: PresentToken) void {
        if (!tok.tex.isNull()) tok.tex.release();
        cf.release(tok.surface);
        tok.layer.release();
    }

    /// Marks the non-front IOSurface purgeable once idle for >= swap_idle_ns.
    /// Returns true if a non-front buffer is still waiting for the idle timeout.
    pub fn tickIdle(self: *SwapChain, now_ns: u64) bool {
        self.mu.lock();
        defer self.mu.unlock();
        if (self.released or !self.has_presented) return false;

        var has_non_volatile = false;
        for (&self.bufs, 0..) |*b, idx| {
            const i: i32 = @intCast(idx);
            if (i == self.front or i == self.drawing or b.surface == null or b.volatile_flag) {
                continue;
            }
            has_non_volatile = true;
            break;
        }
        if (!has_non_volatile) return false;
        if (now_ns < self.last_present_ns or (now_ns - self.last_present_ns) < swap_idle_ns) {
            return true;
        }

        for (&self.bufs, 0..) |*b, idx| {
            const i: i32 = @intCast(idx);
            if (i == self.front or i == self.drawing or b.surface == null or b.volatile_flag) {
                continue;
            }
            var old_state: u32 = 0;
            _ = iosurface.setPurgeable(b.surface, iosurface.purgeable_volatile, &old_state);
            b.volatile_flag = true;
        }
        return false;
    }

    /// Drops both buffers and clears layer contents when the window is hidden.
    pub fn drop(self: *SwapChain) void {
        if (self.dropNoFlush()) {
            // drop may run on the rendering thread, which has no run loop to commit the transaction.
            ca.Transaction.flush();
        }
    }

    /// Like `drop`, but returns whether a CATransaction was committed so callers holding
    /// outer locks (such as `Backend.surfaces_lock`) can flush after unlocking.
    pub fn dropNoFlush(self: *SwapChain) bool {
        self.mu.lock();
        if (self.released or self.drawing >= 0) {
            self.mu.unlock();
            return false;
        }
        self.dropped = true;
        var need_flush = false;
        if (self.layer.id != null) {
            // Always clear contents (and any motion layers) in one transaction without implicit
            // animations. Motion layers stay pending: the first present after the window returns
            // shows them again.
            ca.Transaction.begin();
            ca.Transaction.setDisableActions(true);
            self.layer.setContents(null);
            if (self.motion.hasLayers()) {
                self.motion.dropLayers();
            }
            ca.Transaction.commit();
            need_flush = true;
        }
        self.freeLocked(0);
        self.freeLocked(1);
        self.front = -1;
        self.on_screen = false;
        self.mu.unlock();
        return need_flush;
    }

    pub fn release(self: *SwapChain) void {
        self.mu.lock();
        self.released = true;
        self.freeLocked(0);
        self.freeLocked(1);
        self.front = -1;
        self.drawing = -1;
        const l = self.layer;
        self.layer = .{};
        // The motion layers leave the layer, which the view may still show.
        const had_layers = self.motion.hasLayers();
        if (had_layers) {
            ca.Transaction.begin();
            ca.Transaction.setDisableActions(true);
        }
        self.motion.clear();
        if (had_layers) ca.Transaction.commit();
        self.mu.unlock();

        if (had_layers) ca.Transaction.flush();
        if (l.id != null) {
            l.release();
        }
        self.mu.deinit();
    }
};
