const std = @import("std");
const abi = @import("../abi.zig");
const sync = @import("../sync.zig");
const objc = @import("objc.zig");
const mtl = @import("mtl.zig");
const ca = @import("ca.zig");
const buffers = @import("buffers.zig");

pub const maximum_drawable_count: usize = 2;

/// CAMetalLayer fallback surface used when GGFX_DEVICE_METAL_NO_IOSURFACE is set
/// or when IOSurface swapchain creation fails.
pub const LayerSurface = struct {
    ml: ca.MetalLayer,
    mu: sync.Mutex = .{},
    drawable_width: u32 = 0,
    drawable_height: u32 = 0,
    drawable_size_dirty: bool = false,
    dropped: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),
    opaque_flag: std.atomic.Value(bool) = std.atomic.Value(bool).init(true),
    applied_opaque: std.atomic.Value(bool) = std.atomic.Value(bool).init(true),
    presents_with_transaction: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),

    pub fn create(device: mtl.Device, color_space: u32, transparent: bool) ?LayerSurface {
        const ml = ca.MetalLayer.create(color_space) orelse return null;
        ml.setDevice(device);
        ml.setPixelFormat(.bgra8_unorm);
        ml.setDisplaySyncEnabled(true);
        ml.setFramebufferOnly(false);
        ml.setPresentsWithTransaction(false);
        ml.setMaximumDrawableCount(maximum_drawable_count);
        ml.setOpaque(!transparent);
        return .{
            .ml = ml,
            .opaque_flag = std.atomic.Value(bool).init(!transparent),
            .applied_opaque = std.atomic.Value(bool).init(!transparent),
        };
    }

    pub fn setOpaque(self: *LayerSurface, opaque_flag: bool) bool {
        return self.opaque_flag.swap(opaque_flag, .acq_rel) != opaque_flag;
    }

    pub fn hasPendingOpaqueChange(self: *const LayerSurface) bool {
        return self.opaque_flag.load(.acquire) != self.applied_opaque.load(.acquire);
    }

    pub fn applyOpaque(self: *LayerSurface) void {
        if (self.ml.id == null) return;
        const want = self.opaque_flag.load(.acquire);
        if (self.applied_opaque.swap(want, .acq_rel) != want) {
            self.ml.setOpaque(want);
        }
    }

    pub fn isDropped(self: *const LayerSurface) bool {
        return self.dropped.load(.acquire);
    }

    pub fn release(self: *LayerSurface) void {
        self.ml.release();
        self.ml = .{};
        self.mu.deinit();
    }

    pub fn setDrawableSize(self: *LayerSurface, w: u32, h: u32) void {
        self.mu.lock();
        defer self.mu.unlock();
        if (self.drawable_width == w and self.drawable_height == h) return;
        self.drawable_width = w;
        self.drawable_height = h;
        self.drawable_size_dirty = true;
    }

    pub fn markDrawableSizeDirty(self: *LayerSurface) void {
        self.mu.lock();
        defer self.mu.unlock();
        self.drawable_size_dirty = true;
    }

    /// Shrinks the CAMetalLayer to 1x1 inside a disabled-actions CATransaction so Core Animation
    /// releases all cached drawables, then flushes the transaction. Marks `drawable_size_dirty`
    /// so the next acquire restores the real drawable size. Callers must serialize this against
    /// `applyDrawableSizeIfNeeded` / `nextDrawable` / `release` via `Surface.state_mu`.
    pub fn dropDrawables(self: *LayerSurface) void {
        if (self.dropDrawablesNoFlush()) {
            ca.Transaction.flush();
        }
    }

    /// Like `dropDrawables`, but returns whether a CATransaction was committed so callers holding
    /// outer locks (such as `Backend.surfaces_lock`) can flush after unlocking.
    pub fn dropDrawablesNoFlush(self: *LayerSurface) bool {
        var need_flush = false;
        if (self.ml.id != null) {
            ca.Transaction.begin();
            ca.Transaction.setDisableActions(true);
            self.ml.setDrawableSize(1, 1);
            ca.Transaction.commit();
            need_flush = true;
        }
        self.dropped.store(true, .release);
        self.mu.lock();
        if (self.drawable_width > 0 and self.drawable_height > 0) {
            self.drawable_size_dirty = true;
        }
        self.mu.unlock();
        return need_flush;
    }

    const SetTxCtx = struct {
        ml: ca.MetalLayer,
        enabled: bool,
    };

    fn setTxOnMain(raw: ?*anyopaque) callconv(.c) void {
        const ctx: *SetTxCtx = @ptrCast(@alignCast(raw.?));
        ctx.ml.setPresentsWithTransaction(ctx.enabled);
    }

    pub fn updatePresentationState(
        self: *LayerSurface,
        fullscreen: bool,
        main_thread_mode: u32,
        ring: *buffers.ResourceRing,
    ) void {
        const want = !fullscreen or !self.opaque_flag.load(.acquire);
        if (self.presents_with_transaction.load(.acquire) == want) return;

        if (want) {
            // Wait for any in-flight command buffers before switching to presentsWithTransaction=true.
            ring.waitAllInFlight();
        }

        if (self.ml.id != null) {
            if (main_thread_mode == @backingInt(abi.MainThreadMode.dispatch)) {
                var ctx = SetTxCtx{ .ml = self.ml, .enabled = want };
                objc.dispatchSyncMain(&ctx, setTxOnMain);
            } else {
                // In DEFERRED or INLINE mode, never call GCD dispatch_sync_f to avoid deadlock.
                self.ml.setPresentsWithTransaction(want);
            }
        }
        self.presents_with_transaction.store(want, .release);
    }

    const SetSizeCtx = struct {
        ml: ca.MetalLayer,
        w: u32,
        h: u32,
    };

    fn setSizeOnMain(raw: ?*anyopaque) callconv(.c) void {
        const ctx: *SetSizeCtx = @ptrCast(@alignCast(raw.?));
        ctx.ml.setDrawableSize(ctx.w, ctx.h);
    }

    pub fn applyDrawableSizeIfNeeded(self: *LayerSurface, live_resizing: bool, main_thread_mode: u32) void {
        self.mu.lock();
        if (!self.drawable_size_dirty or self.drawable_width == 0 or self.drawable_height == 0) {
            self.drawable_size_dirty = false;
            self.mu.unlock();
            return;
        }
        const w = self.drawable_width;
        const h = self.drawable_height;
        self.drawable_size_dirty = false;
        self.mu.unlock();

        self.dropped.store(false, .release);
        if (self.ml.id == null) return;

        if (live_resizing and main_thread_mode == @backingInt(abi.MainThreadMode.dispatch)) {
            var ctx = SetSizeCtx{
                .ml = self.ml,
                .w = w,
                .h = h,
            };
            objc.dispatchSyncMain(&ctx, setSizeOnMain);
        } else {
            // Do not call ca.Transaction.flush() before drawing in DEFERRED mode (prevents #3478 blanking).
            self.ml.setDrawableSize(w, h);
        }
    }

    pub fn shouldPresentWithTransaction(self: *const LayerSurface) bool {
        return self.presents_with_transaction.load(.acquire);
    }

    pub fn nextDrawable(self: *LayerSurface) ca.MetalDrawable {
        return self.ml.nextDrawable();
    }
};

test "LayerSurface dropDrawables marks dirty and dropped, applyDrawableSizeIfNeeded clears both (B2/B6)" {
    var ls = LayerSurface{ .ml = .{} };
    defer ls.mu.deinit();

    ls.setDrawableSize(120, 80);
    try std.testing.expect(ls.drawable_size_dirty);
    ls.applyDrawableSizeIfNeeded(false, 0);
    try std.testing.expect(!ls.drawable_size_dirty);
    try std.testing.expect(!ls.isDropped());

    ls.dropDrawables();
    try std.testing.expect(ls.isDropped());
    try std.testing.expect(ls.drawable_size_dirty);

    ls.applyDrawableSizeIfNeeded(false, 0);
    try std.testing.expect(!ls.isDropped());
    try std.testing.expect(!ls.drawable_size_dirty);

    // Opaque change detection helper.
    try std.testing.expect(!ls.hasPendingOpaqueChange());
    try std.testing.expect(ls.setOpaque(false));
    try std.testing.expect(ls.hasPendingOpaqueChange());
}
