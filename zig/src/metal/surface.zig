const std = @import("std");
const Allocator = std.mem.Allocator;
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const sync = @import("../sync.zig");
const objc = @import("objc.zig");
const mtl = @import("mtl.zig");
const ca = @import("ca.zig");
const cvdisplaylink = @import("cvdisplaylink.zig");
const buffers = @import("buffers.zig");
const swapchain = @import("swapchain.zig");
const layer_surface = @import("layer_surface.zig");

const Error = errors.Error;
const Diag = errors.Diag;

/// Deferred present work item queued when `live_resizing && main_thread_mode == DEFERRED`.
pub const MainPresentItem = struct {
    surface_handle: u64,
    cb: mtl.CommandBuffer,
    kind: union(enum) {
        swap_chain: struct {
            sc: *swapchain.SwapChain,
            tok: swapchain.PresentToken,
        },
        metal_drawable: struct {
            ls: ?*layer_surface.LayerSurface,
            drawable: ca.MetalDrawable,
        },
    },

    pub fn execute(self: *MainPresentItem) bool {
        return self.executeEx(true);
    }

    pub fn executeEx(self: *MainPresentItem, flush: bool) bool {
        self.cb.waitUntilCompleted();
        const failed = self.cb.hasError();
        self.cb.release();
        switch (self.kind) {
            .swap_chain => |s| s.sc.finishShowEx(s.tok, flush),
            .metal_drawable => |m| {
                if (m.ls) |ls| {
                    if (ls.isDropped()) {
                        if (!m.drawable.isNull()) m.drawable.release();
                        return failed;
                    }
                }
                ca.Transaction.begin();
                ca.Transaction.setDisableActions(true);
                if (m.ls) |ls| ls.applyOpaque();
                if (!m.drawable.isNull()) m.drawable.present();
                ca.Transaction.commit();
                if (flush) ca.Transaction.flush();
                if (!m.drawable.isNull()) m.drawable.release();
            },
        }
        return failed;
    }

    pub fn cancel(self: *MainPresentItem) void {
        self.cb.release();
        switch (self.kind) {
            .swap_chain => |s| swapchain.SwapChain.cancelPresentToken(s.tok),
            .metal_drawable => |m| if (!m.drawable.isNull()) m.drawable.release(),
        }
    }
};

/// Tracks how the currently pending drawable was initialized relative to `last`,
/// matching Go Metal's 3-state `drawableState` machine (`graphics_darwin.go`).
pub const DrawableState = enum {
    /// Drawable started fresh (not kept) or spanned a non-presenting frame boundary.
    fresh,
    /// Drawable started from `last` (copied or covered by full damage) in a single frame.
    from_last,
    /// `Kept()` told the caller it started from `last`, but `startFrom` could not copy `last`
    /// (window hidden or size mismatch); must never be recorded as `last` on present.
    incomplete,
};

/// Optional hook invoked during `Surface.finishDrop` (used by unit tests to observe/synchronize drops).
pub const DropHook = struct {
    ctx: ?*anyopaque = null,
    call: *const fn (?*anyopaque) void,
};

/// Presentation target bound to an NSView.
/// Always heap-allocated and pinned in memory (CVDisplayLink holds `&self.display_link.fence`).
pub const Surface = struct {
    handle: u64,
    swap_chain: ?swapchain.SwapChain = null,
    layer_surf: ?layer_surface.LayerSurface = null,
    display_link: cvdisplaylink.DisplayLink = .{},

    drawable_width: u32 = 0,
    drawable_height: u32 = 0,

    // Atomic window state written from arbitrary goroutine/thread, snapshotted at beginBatch.
    window_live_resizing: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),
    window_fullscreen: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),
    window_hidden: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),
    live_resizing: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),
    /// One-shot flag armed by `setOpaque` (when changed) or `requestMainThreadPresent`
    /// so the next present runs on the main thread inside a synchronized CATransaction.
    sync_present: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),

    // Current-frame render-thread state.
    screen_image_id: u32 = 0,
    drawable: ca.MetalDrawable = .{},
    drawable_tex: mtl.Texture = .{},
    chained: bool = false,
    cleared: bool = false,
    /// `cleared` state already committed to the GPU via `cb.commit()`.
    committed_cleared: bool = false,
    /// True while the pending drawable/chained slot was acquired in an uncommitted CB.
    batch_acquired: bool = false,
    /// Generation of the command buffer that most recently encoded GPU work targeting this surface.
    encoded_cb_gen: u64 = 0,
    /// Generation of the command buffer that encoded the clear / `startFrom` blit / `coversLocked` draw.
    cleared_cb_gen: u64 = 0,

    // Serializes frame activity, pending drawable ownership, hidden-window drawable reclamation,
    // and surface release (matching Go view_darwin.go). Never held across blocking Metal waits.
    state_mu: sync.Mutex = .{},
    state_cond: sync.Condition = .{},
    in_frame: bool = false,
    has_pending: bool = false,
    pending_after_end_frame: bool = false,
    dropping: bool = false,
    released: bool = false,
    drop_hide_gen: u64 = 0,
    dropped_gen: u64 = 0,
    drawables_dropped: bool = false,
    drop_hook: ?DropHook = null,

    // Kept / damage state protected by `mu` (accessed from frame goroutine and render thread).
    mu: sync.Mutex = .{},
    last: mtl.Texture = .{},
    keep: bool = false,
    pending_state: DrawableState = .fresh,
    hide_gen: u64 = 0,
    pending_hide_gen: u64 = 0,
    damage: std.ArrayList(abi.Rect) = .empty,
    damaged: bool = false,
    last_damage: std.ArrayList(abi.Rect) = .empty,
    has_last_damage: bool = false,

    fn waitNotDroppingLocked(self: *Surface) void {
        while (self.dropping) {
            self.state_cond.wait(&self.state_mu);
        }
    }

    pub fn beginFrame(self: *Surface) void {
        self.state_mu.lock();
        self.waitNotDroppingLocked();
        self.in_frame = true;
        self.pending_after_end_frame = false;
        self.state_mu.unlock();
    }

    pub fn beginPendingDrawable(self: *Surface) bool {
        self.state_mu.lock();
        self.waitNotDroppingLocked();
        if (self.released) {
            self.state_mu.unlock();
            return false;
        }
        self.has_pending = true;
        self.pending_after_end_frame = false;
        self.drawables_dropped = false;
        self.state_mu.unlock();
        return true;
    }

    pub fn clearPendingDrawable(self: *Surface) void {
        self.state_mu.lock();
        self.has_pending = false;
        self.pending_after_end_frame = false;
        self.state_mu.unlock();
    }

    pub fn beginRelease(self: *Surface) bool {
        self.state_mu.lock();
        self.waitNotDroppingLocked();
        if (self.released) {
            self.state_mu.unlock();
            return false;
        }
        self.released = true;
        self.in_frame = false;
        self.has_pending = false;
        self.pending_after_end_frame = false;
        self.state_mu.unlock();
        return true;
    }

    /// Marks the end of a render batch on the rendering thread and, if the window is hidden
    /// and no intermediate-flush drawable remains in flight, runs the deferred drop.
    pub fn endFrameAndDropIfHidden(self: *Surface, end_of_frame: bool) void {
        if (self.endFrameAndDropIfHiddenNoFlush(end_of_frame)) {
            ca.Transaction.flush();
        }
    }

    /// Like `endFrameAndDropIfHidden`, returning whether a CATransaction needs flushing outside
    /// any outer locks.
    pub fn endFrameAndDropIfHiddenNoFlush(self: *Surface, end_of_frame: bool) bool {
        self.state_mu.lock();
        self.in_frame = false;
        if (end_of_frame and self.has_pending) {
            self.pending_after_end_frame = true;
        }
        return self.dropIfHiddenLocked(true, true);
    }

    /// Reclaims drawables when no render batch or unpresented drawable is active and a hide
    /// transition or newly acquired hidden drawable needs reclamation.
    pub fn dropIfHidden(self: *Surface) void {
        if (self.dropIfHiddenNoFlush()) {
            ca.Transaction.flush();
        }
    }

    pub fn dropIfHiddenNoFlush(self: *Surface) bool {
        self.state_mu.lock();
        return self.dropIfHiddenLocked(false, true);
    }

    fn dropIfHiddenLocked(self: *Surface, allow_discard_pending: bool, reset_kept: bool) bool {
        const can_drop_pending = allow_discard_pending and self.has_pending and self.pending_after_end_frame;
        if (self.released or
            self.in_frame or
            (self.has_pending and !can_drop_pending) or
            self.dropping or
            !self.window_hidden.load(.acquire) or
            (self.drop_hide_gen <= self.dropped_gen and self.drawables_dropped))
        {
            self.state_mu.unlock();
            return false;
        }
        const gen = self.drop_hide_gen;
        self.dropping = true;
        if (can_drop_pending) {
            self.has_pending = false;
            self.pending_after_end_frame = false;
        }
        self.state_mu.unlock();

        return self.finishDrop(gen, can_drop_pending, reset_kept);
    }

    fn finishDrop(self: *Surface, gen: u64, discard_pending: bool, reset_kept: bool) bool {
        var need_flush = false;
        defer {
            self.state_mu.lock();
            if (gen > self.dropped_gen) self.dropped_gen = gen;
            self.drawables_dropped = true;
            self.dropping = false;
            self.state_cond.broadcast();
            self.state_mu.unlock();
        }
        if (discard_pending) {
            self.discardPendingResources();
        }
        if (reset_kept) {
            self.resetKeptAndDamage();
        }
        if (self.drop_hook) |hook| {
            hook.call(hook.ctx);
        }
        if (self.swap_chain) |*sc| {
            need_flush = sc.dropNoFlush();
        } else if (self.layer_surf) |*ls| {
            need_flush = ls.dropDrawablesNoFlush();
        }
        return need_flush;
    }

    pub fn resetKeptAndDamage(self: *Surface) void {
        self.mu.lock();
        self.forgetLastLocked();
        self.keep = false;
        self.pending_state = .fresh;
        self.damage.clearRetainingCapacity();
        self.damaged = false;
        self.mu.unlock();
    }

    pub fn init(
        self: *Surface,
        handle: u64,
        device: mtl.Device,
        color_space: u32,
        ns_view: objc.Id,
        transparent: bool,
        no_iosurface: bool,
        diag: *Diag,
    ) Error!void {
        self.* = .{ .handle = handle };

        if (!no_iosurface) {
            if (swapchain.SwapChain.create(device, color_space, transparent)) |sc| {
                self.swap_chain = sc;
            }
        }
        if (self.swap_chain == null) {
            if (layer_surface.LayerSurface.create(device, color_space, transparent)) |ls| {
                self.layer_surf = ls;
            } else {
                diag.set("metal: failed to create CALayer/CAMetalLayer for surface");
                return error.Internal;
            }
        }

        self.display_link.init();

        const layer_id: objc.Id = if (self.swap_chain) |*sc|
            sc.layer.id
        else
            self.layer_surf.?.ml.id;
        ca.attachLayerToNSView(ns_view, layer_id);
    }

    pub fn deinit(self: *Surface, gpa: Allocator) void {
        _ = self.beginRelease();
        self.discardPendingResources();

        self.mu.lock();
        self.forgetLastLocked();
        self.keep = false;
        self.pending_state = .fresh;
        self.damage.deinit(gpa);
        self.last_damage.deinit(gpa);
        self.mu.unlock();
        self.mu.deinit();

        if (self.swap_chain) |*sc| {
            sc.release();
            self.swap_chain = null;
        }
        self.display_link.deinit();
        if (self.layer_surf) |*ls| {
            ls.release();
            self.layer_surf = null;
        }
        self.state_cond.deinit();
        self.state_mu.deinit();
    }

    /// Releases any acquired-but-unpresented drawable or swap-chain slot without updating
    /// `state_mu` lifecycle flags. Callers must serialize via `state_mu` (`dropping` or render thread).
    pub fn discardPendingResources(self: *Surface) void {
        if (self.chained) {
            if (self.swap_chain) |*sc| {
                sc.discardDrawing();
            }
            self.chained = false;
            self.drawable_tex = .{};
        }
        if (!self.drawable.isNull()) {
            self.drawable.release();
            self.drawable = .{};
            self.drawable_tex = .{};
        }
        self.cleared = false;
        self.committed_cleared = false;
        self.batch_acquired = false;
        self.encoded_cb_gen = 0;
        self.cleared_cb_gen = 0;
    }

    /// Drops any acquired-but-unpresented drawable or swap-chain slot (including resetting `sc.drawing`).
    /// Must run on the rendering thread; callers flush any active render encoder targeting this surface first.
    pub fn discardPending(self: *Surface) void {
        if (self.discardPendingNoFlush()) {
            ca.Transaction.flush();
        }
    }

    pub fn discardPendingNoFlush(self: *Surface) bool {
        self.discardPendingResources();
        self.clearPendingDrawable();
        return self.dropIfHiddenNoFlush();
    }

    /// Promotes uncommitted per-CB surface state once the command buffer `committed_gen`
    /// is committed. Only surfaces whose GPU work was actually encoded into `committed_gen`
    /// are promoted so a mid-batch rollover or pre-acquire commit of an earlier CB cannot
    /// prematurely promote a newly acquired surface belonging to the next CB.
    /// Render-thread only; does not acquire `self.mu`.
    pub fn onCommandBufferCommitted(self: *Surface, committed_gen: u64) void {
        if (committed_gen == 0) return;
        if (self.encoded_cb_gen == committed_gen) {
            self.batch_acquired = false;
        }
        if (self.cleared and self.cleared_cb_gen == committed_gen) {
            self.committed_cleared = true;
        }
    }

    /// Closes the batch-scoped rollback window after a batch ended successfully, when every
    /// command buffer it encoded has been committed. `onCommandBufferCommitted` only clears
    /// `batch_acquired` for a surface whose work was encoded into the committed buffer, so a
    /// drawable acquired without encoding anything (sampled as a draw source through the
    /// damage-covers shortcut, or by a draw that had no indices) would otherwise stay
    /// "acquired in this batch" forever, and a later unrelated abort would discard it. Its
    /// `cleared` state is final too, including a `coversLocked` clear that encoded nothing.
    /// Render-thread only.
    pub fn onBatchEnded(self: *Surface) void {
        self.batch_acquired = false;
        self.committed_cleared = self.cleared;
    }

    /// Rolls back mutations from an aborted uncommitted command buffer.
    /// Discards drawables acquired only in the aborted CB; preserves already-committed
    /// drawables and restores `cleared` to `committed_cleared`.
    pub fn rollbackUncommitted(self: *Surface) void {
        if (self.rollbackUncommittedNoFlush()) {
            ca.Transaction.flush();
        }
    }

    pub fn rollbackUncommittedNoFlush(self: *Surface) bool {
        if (self.batch_acquired) {
            const need_flush = self.discardPendingNoFlush();
            self.mu.lock();
            self.pending_state = .fresh;
            self.mu.unlock();
            return need_flush;
        } else {
            self.cleared = self.committed_cleared;
            self.encoded_cb_gen = 0;
            self.cleared_cb_gen = 0;
            return false;
        }
    }

    /// Prepares the surface for a new screen image of size `w x h`.
    /// On resize, immediately discards any pending drawable/swapchain slot and forgets `last`.
    pub fn prepareScreenImage(self: *Surface, w: u32, h: u32, backend_ctx: anytype) void {
        const resized = self.drawable_width != w or self.drawable_height != h;
        if (resized) {
            backend_ctx.onDiscardSurfaceTexture(self.handle, self.drawable_tex);
            self.discardPending();
        }
        self.mu.lock();
        if (resized) {
            self.forgetLastLocked();
            self.pending_state = .fresh;
            self.damage.clearRetainingCapacity();
            self.damaged = false;
        }
        self.keep = false;
        self.mu.unlock();
        self.setDrawableSize(w, h);
    }

    /// Undoes `newScreenImage` for a rolled-back batch: points `screen_image_id` back at the
    /// previous screen image (0 if there is none) and, if creating the new image resized the
    /// surface, resizes it back to the previous image's `prev_w x prev_h` so the restored image's
    /// viewport matches the drawables acquired for it (drawable size, CAMetalLayer size and any
    /// drawable acquired at the new size are all reverted by `prepareScreenImage`). The resize
    /// already forgot `last` and its damage, which cannot be restored, so the surface restarts
    /// un-kept: the next `kept()` reports false and the caller redraws in full.
    pub fn rollbackScreenImage(self: *Surface, prev_id: u32, prev_w: u32, prev_h: u32, backend_ctx: anytype) void {
        self.screen_image_id = prev_id;
        if (prev_id == 0) return;
        if (self.drawable_width != prev_w or self.drawable_height != prev_h) {
            self.prepareScreenImage(prev_w, prev_h, backend_ctx);
        }
    }

    /// Retires any pending drawable and invalidates `last` when a screen image is disposed.
    pub fn onScreenImageDisposed(self: *Surface, backend_ctx: anytype) void {
        self.screen_image_id = 0;
        backend_ctx.onDiscardSurfaceTexture(self.handle, self.drawable_tex);
        self.discardPending();
        self.mu.lock();
        self.forgetLastLocked();
        self.keep = false;
        self.pending_state = .fresh;
        self.damage.clearRetainingCapacity();
        self.damaged = false;
        self.mu.unlock();
    }

    /// Retires damage for any surface that did not present at a final frame end (`.end_frame`,
    /// or `.present` when no drawable was acquired). Downgrades `.from_last` to `.fresh` if a
    /// drawable stays pending across frames so present leaves `has_last_damage = false`.
    /// Note: `keep` is owned by producer-side `kept()`/`resetKept()` calls and must not be
    /// cleared asynchronously here while the next frame's `Screen()` may have already latched it.
    pub fn endFrameWithoutPresent(self: *Surface) void {
        self.mu.lock();
        defer self.mu.unlock();
        if ((self.chained or !self.drawable.isNull()) and self.pending_state == .from_last) {
            self.pending_state = .fresh;
        }
        self.damage.clearRetainingCapacity();
        self.damaged = false;
    }

    pub fn setDrawableSize(self: *Surface, w: u32, h: u32) void {
        self.drawable_width = w;
        self.drawable_height = h;
        if (self.layer_surf) |*ls| {
            ls.setDrawableSize(w, h);
        }
    }

    pub fn updatePresentationState(
        self: *Surface,
        main_thread_mode: u32,
        ring: *buffers.ResourceRing,
    ) void {
        self.live_resizing.store(self.window_live_resizing.load(.acquire), .release);
        if (self.swap_chain != null) return;
        if (self.layer_surf) |*ls| {
            ls.updatePresentationState(self.window_fullscreen.load(.acquire), main_thread_mode, ring);
        }
    }

    pub fn supportsUnderlay(self: *Surface) bool {
        if (self.swap_chain != null) return true;
        if (self.layer_surf) |*ls| return ls.shouldPresentWithTransaction();
        return false;
    }

    pub fn setOpaque(self: *Surface, opaque_flag: bool) void {
        var changed = false;
        if (self.swap_chain) |*sc| {
            changed = sc.setOpaque(opaque_flag);
        } else if (self.layer_surf) |*ls| {
            changed = ls.setOpaque(opaque_flag);
        }
        if (changed) {
            self.sync_present.store(true, .release);
        }
    }

    pub fn requestMainThreadPresent(self: *Surface) void {
        self.sync_present.store(true, .release);
    }

    pub fn setWindowState(self: *Surface, flags: u32) void {
        if (self.setWindowStateNoFlush(flags)) {
            ca.Transaction.flush();
        }
    }

    /// Like `setWindowState`, returning whether a CATransaction was committed so callers
    /// holding `Backend.surfaces_lock` can flush after unlocking.
    pub fn setWindowStateNoFlush(self: *Surface, flags: u32) bool {
        const live_resizing = (flags & abi.window_live_resizing) != 0;
        const fullscreen = (flags & abi.window_fullscreen) != 0;
        const hidden = (flags & abi.window_hidden) != 0;

        self.window_live_resizing.store(live_resizing, .release);
        self.window_fullscreen.store(fullscreen, .release);
        const was_hidden = self.window_hidden.swap(hidden, .acq_rel);

        if (hidden) {
            self.mu.lock();
            self.hide_gen +%= 1;
            self.forgetLastLocked();
            self.mu.unlock();
        }

        if (!hidden or was_hidden) {
            return false;
        }

        self.state_mu.lock();
        self.drop_hide_gen +%= 1;
        const gen = self.drop_hide_gen;
        const can_drop_pending = self.has_pending and self.pending_after_end_frame;
        if (self.released or self.in_frame or (self.has_pending and !can_drop_pending) or self.dropping) {
            self.state_mu.unlock();
            return false;
        }
        self.dropping = true;
        if (can_drop_pending) {
            self.has_pending = false;
            self.pending_after_end_frame = false;
        }
        self.state_mu.unlock();

        return self.finishDrop(gen, can_drop_pending, false);
    }

    pub fn kept(self: *Surface) bool {
        self.mu.lock();
        defer self.mu.unlock();
        self.keep = !self.last.isNull();
        return self.keep;
    }

    pub fn setDamage(self: *Surface, gpa: Allocator, rects: ?[]align(4) const abi.Rect) Error!void {
        self.mu.lock();
        defer self.mu.unlock();
        if (rects) |rs| {
            self.damage.clearRetainingCapacity();
            self.damage.ensureTotalCapacity(gpa, rs.len) catch return error.OutOfMemory;
            for (rs) |r| self.damage.appendAssumeCapacity(r);
            self.damaged = true;
        } else {
            self.damage.clearRetainingCapacity();
            self.damaged = false;
        }
    }

    pub fn coversLocked(self: *const Surface, w: u32, h: u32) bool {
        if (!self.damaged) return false;
        const wi: i32 = @intCast(w);
        const hi: i32 = @intCast(h);
        for (self.damage.items) |r| {
            if (r.x0 <= 0 and r.y0 <= 0 and r.x1 >= wi and r.y1 >= hi) {
                return true;
            }
        }
        return false;
    }

    /// Copies the last presented texture (or only `last_damage` when `previous` is true) into `tex`.
    /// Returns true if `tex` now holds valid kept contents and does NOT need clearing.
    /// Releases `self.mu` before encoding Metal commands to preserve lock order (`surfaces_lock -> mu`).
    pub fn startFrom(self: *Surface, tex: mtl.Texture, previous: bool, backend_ctx: anytype, diag: *Diag) Error!bool {
        var stack_copies: [16]abi.Rect = undefined;
        var heap_copies: std.ArrayList(abi.Rect) = .empty;
        defer heap_copies.deinit(backend_ctx.gpa);
        var copies_len: usize = 0;

        var src_last: mtl.Texture = .{};
        var tex_w: u32 = 0;
        var tex_h: u32 = 0;
        {
            self.mu.lock();
            defer self.mu.unlock();

            if (!self.keep) {
                self.pending_state = .fresh;
                return false;
            }
            if (self.last.isNull()) {
                self.pending_state = .incomplete;
                return false;
            }

            tex_w = tex.width();
            tex_h = tex.height();
            if (self.last.width() != tex_w or self.last.height() != tex_h) {
                self.forgetLastLocked();
                self.pending_state = .incomplete;
                return false;
            }
            if (self.coversLocked(tex_w, tex_h)) {
                self.pending_state = .from_last;
                return true;
            }

            src_last = self.last;
            src_last.retain();

            if (previous and self.has_last_damage) {
                const src_rects = self.last_damage.items;
                if (src_rects.len <= stack_copies.len) {
                    @memcpy(stack_copies[0..src_rects.len], src_rects);
                    copies_len = src_rects.len;
                } else {
                    heap_copies.appendSlice(backend_ctx.gpa, src_rects) catch {
                        stack_copies[0] = .{ .x0 = 0, .y0 = 0, .x1 = @intCast(tex_w), .y1 = @intCast(tex_h) };
                        copies_len = 1;
                    };
                }
            } else {
                stack_copies[0] = .{ .x0 = 0, .y0 = 0, .x1 = @intCast(tex_w), .y1 = @intCast(tex_h) };
                copies_len = 1;
            }
        }
        defer src_last.release();

        const copies: []const abi.Rect = if (heap_copies.items.len > 0)
            heap_copies.items
        else
            stack_copies[0..copies_len];

        if (copies.len > 0) {
            backend_ctx.flushRenderCommandEncoderIfNeeded();
            const cb = try backend_ctx.encoderCommandBuffer(diag);
            try backend_ctx.copyTextureRegions(cb, src_last, tex, tex_w, tex_h, copies, diag);
            self.encoded_cb_gen = backend_ctx.cb_gen;
            self.cleared_cb_gen = backend_ctx.cb_gen;
        }

        self.mu.lock();
        self.pending_state = .from_last;
        self.mu.unlock();
        return true;
    }

    pub fn presented(self: *Surface, gpa: Allocator, tex: mtl.Texture) void {
        self.mu.lock();
        defer self.mu.unlock();
        const state = self.pending_state;
        self.pending_state = .fresh;
        self.keep = false;
        if (state == .incomplete or self.window_hidden.load(.acquire) or self.hide_gen != self.pending_hide_gen) {
            // Drawable was told it started from `last` but could not copy it, or the window was
            // hidden/dropped after the drawable was acquired. Forget `last` so a hidden or
            // dropped texture is never installed as `last` and the next frame redraws whole.
            self.forgetLastLocked();
            self.damage.clearRetainingCapacity();
            self.damaged = false;
            return;
        }

        const valid_diff = state == .from_last and !self.last.isNull();
        tex.retain();
        if (!self.last.isNull()) {
            self.last.release();
        }
        self.last = tex;

        const w = tex.width();
        const h = tex.height();
        if (valid_diff and self.damaged and self.damage.items.len > 0 and !self.coversLocked(w, h)) {
            self.last_damage.clearRetainingCapacity();
            self.last_damage.appendSlice(gpa, self.damage.items) catch {
                self.has_last_damage = false;
                self.damage.clearRetainingCapacity();
                self.damaged = false;
                return;
            };
            self.has_last_damage = true;
        } else {
            self.last_damage.clearRetainingCapacity();
            self.has_last_damage = false;
        }
        self.damage.clearRetainingCapacity();
        self.damaged = false;
    }

    pub fn forgetLastLocked(self: *Surface) void {
        self.last_damage.clearRetainingCapacity();
        self.has_last_damage = false;
        if (!self.last.isNull()) {
            self.last.release();
            self.last = .{};
        }
    }

    pub fn acquireTexture(self: *Surface, main_thread_mode: u32, backend_ctx: anytype, diag: *Diag) Error!mtl.Texture {
        if (!self.drawable_tex.isNull() and
            (self.drawable_tex.width() != self.drawable_width or self.drawable_tex.height() != self.drawable_height))
        {
            backend_ctx.onDiscardSurfaceTexture(self.handle, self.drawable_tex);
            self.discardPending();
            if (self.layer_surf) |*ls| {
                ls.markDrawableSizeDirty();
            }
            self.mu.lock();
            self.forgetLastLocked();
            self.pending_state = .fresh;
            self.mu.unlock();
        }
        if (self.swap_chain) |*sc| {
            if (!self.chained) {
                if (!self.beginPendingDrawable()) return .{};
                errdefer {
                    self.discardPending();
                    self.mu.lock();
                    self.pending_state = .fresh;
                    self.mu.unlock();
                }
                try backend_ctx.commitBeforeAcquire(diag);
                self.display_link.waitForRefresh();
                backend_ctx.armHousekeeping();
                const acq = sc.acquire(self.drawable_width, self.drawable_height);
                if (acq.tex.isNull()) {
                    self.clearPendingDrawable();
                    self.dropIfHidden();
                    return .{};
                }
                self.chained = true;
                self.drawable_tex = acq.tex;
                self.cleared = false;
                self.committed_cleared = false;
                self.encoded_cb_gen = 0;
                self.cleared_cb_gen = 0;
                self.mu.lock();
                self.pending_hide_gen = self.hide_gen;
                self.mu.unlock();
                self.cleared = try self.startFrom(acq.tex, acq.previous, backend_ctx, diag);
                self.batch_acquired = true;
                backend_ctx.gcBuffers();
            }
            return self.drawable_tex;
        }
        if (self.layer_surf) |*ls| {
            if (self.drawable.isNull()) {
                if (!self.beginPendingDrawable()) return .{};
                errdefer {
                    self.discardPending();
                    self.mu.lock();
                    self.pending_state = .fresh;
                    self.mu.unlock();
                }
                ls.applyDrawableSizeIfNeeded(self.live_resizing.load(.acquire), main_thread_mode);
                try backend_ctx.commitBeforeAcquire(diag);
                self.display_link.waitForRefresh();
                backend_ctx.armHousekeeping();
                const d = ls.nextDrawable();
                if (d.isNull()) {
                    self.clearPendingDrawable();
                    self.dropIfHidden();
                    return .{};
                }
                const tex = d.texture();
                if (tex.isNull() or tex.width() != self.drawable_width or tex.height() != self.drawable_height) {
                    // Reject any drawable whose texture size does not match our viewport (e.g., a
                    // stale 1x1 drawable) so drawCommon never encodes an out-of-bounds scissor rect.
                    ls.markDrawableSizeDirty();
                    self.clearPendingDrawable();
                    self.dropIfHidden();
                    return .{};
                }
                // Retain across intermediate flushes that drain the autorelease pool (#3704).
                d.retain();
                self.drawable = d;
                self.drawable_tex = tex;
                self.cleared = false;
                self.committed_cleared = false;
                self.encoded_cb_gen = 0;
                self.cleared_cb_gen = 0;
                self.mu.lock();
                self.pending_hide_gen = self.hide_gen;
                self.mu.unlock();
                self.cleared = try self.startFrom(self.drawable_tex, false, backend_ctx, diag);
                self.batch_acquired = true;
                backend_ctx.gcBuffers();
            }
            return self.drawable_tex;
        }
        return .{};
    }

    /// Returns true if this surface still has an active display link or non-volatile swap buffer.
    pub fn tickHousekeeping(self: *Surface, now_ns: u64) bool {
        var pending = false;
        if (self.swap_chain) |*sc| {
            if (sc.tickIdle(now_ns)) pending = true;
        }
        if (self.display_link.tickIdle(now_ns)) pending = true;
        return pending;
    }
};

test "Surface CB commit promotion, abortBatch rollback, and DrawableState transitions" {
    var surf = Surface{ .handle = 1 };
    defer surf.state_cond.deinit();
    defer surf.state_mu.deinit();
    defer surf.mu.deinit();
    defer surf.damage.deinit(std.testing.allocator);
    defer surf.last_damage.deinit(std.testing.allocator);

    // 1. Acquire in uncommitted CB, clear, then abort -> must discard pending drawable & reset state.
    surf.swap_chain = .{
        .layer = .{},
        .device = .{},
        .color_space = 1,
        .drawing = 0,
    };
    defer surf.swap_chain.?.mu.deinit();
    surf.chained = true;
    surf.cleared = true;
    surf.committed_cleared = false;
    surf.batch_acquired = true;
    surf.pending_state = .from_last;

    surf.rollbackUncommitted();
    try std.testing.expect(!surf.chained);
    try std.testing.expect(!surf.cleared);
    try std.testing.expect(!surf.committed_cleared);
    try std.testing.expect(!surf.batch_acquired);
    try std.testing.expectEqual(DrawableState.fresh, surf.pending_state);
    try std.testing.expectEqual(@as(i32, -1), surf.swap_chain.?.drawing);

    // 2. Acquire, clear, commit mid-batch CB, then abort a later uncommitted CB ->
    //    must KEEP the already-committed drawable and preserve committed_cleared = true.
    surf.swap_chain.?.drawing = 1;
    surf.chained = true;
    surf.cleared = true;
    surf.committed_cleared = false;
    surf.batch_acquired = true;
    surf.encoded_cb_gen = 1;
    surf.cleared_cb_gen = 1;
    surf.pending_state = .from_last;

    surf.onCommandBufferCommitted(1);
    try std.testing.expect(surf.committed_cleared);
    try std.testing.expect(!surf.batch_acquired);

    // Subsequent draw on CB gen 2 that aborts must preserve gen 1's committed state.
    surf.encoded_cb_gen = 2;
    surf.rollbackUncommitted();
    try std.testing.expect(surf.chained);
    try std.testing.expect(surf.cleared);
    try std.testing.expect(surf.committed_cleared);
    try std.testing.expectEqual(@as(u64, 0), surf.encoded_cb_gen);
    try std.testing.expectEqual(@as(u64, 0), surf.cleared_cb_gen);
    try std.testing.expectEqual(@as(i32, 1), surf.swap_chain.?.drawing);

    // 3. endFrameWithoutPresent downgrades .from_last -> .fresh when pending, clears damage,
    //    preserves producer-latched keep, and leaves .incomplete intact.
    surf.keep = true;
    try surf.setDamage(std.testing.allocator, &.{.{ .x0 = 0, .y0 = 0, .x1 = 10, .y1 = 10 }});
    try std.testing.expect(surf.damaged);
    surf.endFrameWithoutPresent();
    try std.testing.expectEqual(DrawableState.fresh, surf.pending_state);
    try std.testing.expect(surf.keep);
    try std.testing.expect(!surf.damaged);
    try std.testing.expectEqual(@as(usize, 0), surf.damage.items.len);

    surf.pending_state = .incomplete;
    surf.endFrameWithoutPresent();
    try std.testing.expectEqual(DrawableState.incomplete, surf.pending_state);
}

test "Surface cb_gen prevents rollover/pre-acquire commit from promoting newly acquired surface" {
    var surf = Surface{ .handle = 2 };
    defer surf.state_cond.deinit();
    defer surf.state_mu.deinit();
    defer surf.mu.deinit();
    defer surf.damage.deinit(std.testing.allocator);
    defer surf.last_damage.deinit(std.testing.allocator);

    surf.swap_chain = .{
        .layer = .{},
        .device = .{},
        .color_space = 1,
        .drawing = -1,
    };
    defer surf.swap_chain.?.mu.deinit();

    // Scenario A: 512-encoder rollover or pre-acquire commit commits previous CB (gen 1) after
    // acquiring `surf`, before `beginEncoder` records clear/draw into the new CB (gen 2).
    // Then CB gen 2 hits an error and triggers abortBatch().
    surf.swap_chain.?.drawing = 0;
    surf.chained = true;
    surf.cleared = false;
    surf.committed_cleared = false;
    surf.batch_acquired = true;
    surf.encoded_cb_gen = 0;
    surf.cleared_cb_gen = 0;
    surf.pending_state = .fresh;

    // Previous CB (gen 1) commits during rollover/drawable acquisition: `surf` was not encoded in gen 1!
    surf.onCommandBufferCommitted(1);
    try std.testing.expect(surf.batch_acquired);
    try std.testing.expect(!surf.committed_cleared);

    // New CB (gen 2) begins RCE with load_action = .clear and succeeds.
    surf.encoded_cb_gen = 2;
    surf.cleared = true;
    surf.cleared_cb_gen = 2;

    // Later op in CB gen 2 fails -> abortBatch() rolls back uncommitted gen 2.
    surf.rollbackUncommitted();
    try std.testing.expect(!surf.chained);
    try std.testing.expect(!surf.cleared);
    try std.testing.expect(!surf.committed_cleared);
    try std.testing.expect(!surf.batch_acquired);
    try std.testing.expectEqual(@as(u64, 0), surf.encoded_cb_gen);
    try std.testing.expectEqual(@as(u64, 0), surf.cleared_cb_gen);
    try std.testing.expectEqual(@as(i32, -1), surf.swap_chain.?.drawing);

    // Scenario B: `coversLocked` path sets `cleared = true` without encoding a blit in gen 3.
    // Earlier CB (gen 3) commits due to 512 rollover before gen 4 draws to `surf`, and then
    // gen 4 aborts (either before or after opening RCE on gen 4).
    surf.swap_chain.?.drawing = 1;
    surf.chained = true;
    surf.cleared = true;
    surf.committed_cleared = false;
    surf.batch_acquired = true;
    surf.encoded_cb_gen = 0;
    surf.cleared_cb_gen = 0;
    surf.pending_state = .from_last;

    // Earlier CB (gen 3) commits -> must NOT promote `coversLocked` surface!
    surf.onCommandBufferCommitted(3);
    try std.testing.expect(surf.batch_acquired);
    try std.testing.expect(!surf.committed_cleared);

    // Gen 4 opens RCE on `surf` and records gen 4, then aborts before commit.
    surf.encoded_cb_gen = 4;
    surf.cleared_cb_gen = 4;
    surf.rollbackUncommitted();
    try std.testing.expect(!surf.chained);
    try std.testing.expect(!surf.cleared);
    try std.testing.expect(!surf.committed_cleared);
    try std.testing.expect(!surf.batch_acquired);
    try std.testing.expectEqual(DrawableState.fresh, surf.pending_state);
    try std.testing.expectEqual(@as(i32, -1), surf.swap_chain.?.drawing);

    // Scenario C: `coversLocked` surface encoded in gen 5 and committed -> promoted cleanly,
    // and a subsequent uncommitted gen 6 abort preserves the committed drawable.
    surf.swap_chain.?.drawing = 2;
    surf.chained = true;
    surf.cleared = true;
    surf.committed_cleared = false;
    surf.batch_acquired = true;
    surf.encoded_cb_gen = 5;
    surf.cleared_cb_gen = 5;
    surf.pending_state = .from_last;

    surf.onCommandBufferCommitted(5);
    try std.testing.expect(!surf.batch_acquired);
    try std.testing.expect(surf.committed_cleared);

    // Gen 6 commits without re-clearing `surf` -> must NOT clobber `committed_cleared` to false.
    surf.encoded_cb_gen = 6;
    surf.onCommandBufferCommitted(6);
    try std.testing.expect(!surf.batch_acquired);
    try std.testing.expect(surf.committed_cleared);

    surf.rollbackUncommitted();
    try std.testing.expect(surf.chained);
    try std.testing.expect(surf.cleared);
    try std.testing.expect(surf.committed_cleared);
    try std.testing.expectEqual(@as(i32, 2), surf.swap_chain.?.drawing);
}

test "Surface batch end closes the rollback window for a drawable acquired without encoding" {
    var surf = Surface{ .handle = 3 };
    defer surf.state_cond.deinit();
    defer surf.state_mu.deinit();
    defer surf.mu.deinit();
    defer surf.damage.deinit(std.testing.allocator);
    defer surf.last_damage.deinit(std.testing.allocator);
    surf.swap_chain = .{
        .layer = .{},
        .device = .{},
        .color_space = 1,
        .drawing = 0,
    };
    defer surf.swap_chain.?.mu.deinit();

    // Batch 1 acquires the screen only as a draw source through the damage-covers shortcut:
    // `cleared` is set but nothing is encoded, so `encoded_cb_gen` stays 0 and the commit of
    // the batch's command buffer (gen 1) cannot promote it.
    surf.chained = true;
    surf.cleared = true;
    surf.committed_cleared = false;
    surf.batch_acquired = true;
    surf.encoded_cb_gen = 0;
    surf.cleared_cb_gen = 0;
    surf.pending_state = .from_last;
    surf.onCommandBufferCommitted(1);
    try std.testing.expect(surf.batch_acquired);

    // Batch 1 ends successfully.
    surf.onBatchEnded();
    try std.testing.expect(!surf.batch_acquired);
    try std.testing.expect(surf.committed_cleared);

    // Batch 2 fails for an unrelated reason: the drawable from batch 1 survives with its state.
    surf.rollbackUncommitted();
    try std.testing.expect(surf.chained);
    try std.testing.expect(surf.cleared);
    try std.testing.expectEqual(DrawableState.from_last, surf.pending_state);
    try std.testing.expectEqual(@as(i32, 0), surf.swap_chain.?.drawing);

    // A surface that was not cleared stays uncleared after the batch ends.
    surf.cleared = false;
    surf.onBatchEnded();
    try std.testing.expect(!surf.committed_cleared);
}

test "Surface screen image rollback reverts the resize made by the rolled-back image" {
    var surf = Surface{ .handle = 4 };
    defer surf.state_cond.deinit();
    defer surf.state_mu.deinit();
    defer surf.mu.deinit();
    defer surf.damage.deinit(std.testing.allocator);
    defer surf.last_damage.deinit(std.testing.allocator);
    surf.layer_surf = .{ .ml = .{} };
    defer surf.layer_surf.?.mu.deinit();

    const Ctx = struct {
        discards: usize = 0,
        pub fn onDiscardSurfaceTexture(self: *@This(), handle: u64, tex: mtl.Texture) void {
            _ = handle;
            _ = tex;
            self.discards += 1;
        }
    };
    var ctx: Ctx = .{};

    // Screen image 1 at 100x50.
    surf.prepareScreenImage(100, 50, &ctx);
    surf.screen_image_id = 1;
    surf.layer_surf.?.drawable_size_dirty = false;

    // A batch creates screen image 2 at 200x80 (resizing the surface), then fails.
    surf.prepareScreenImage(200, 80, &ctx);
    surf.screen_image_id = 2;
    surf.layer_surf.?.drawable_size_dirty = false;
    const discards_before = ctx.discards;

    surf.rollbackScreenImage(1, 100, 50, &ctx);
    try std.testing.expectEqual(@as(u32, 1), surf.screen_image_id);
    try std.testing.expectEqual(@as(u32, 100), surf.drawable_width);
    try std.testing.expectEqual(@as(u32, 50), surf.drawable_height);
    try std.testing.expectEqual(@as(u32, 100), surf.layer_surf.?.drawable_width);
    try std.testing.expectEqual(@as(u32, 50), surf.layer_surf.?.drawable_height);
    try std.testing.expect(surf.layer_surf.?.drawable_size_dirty);
    // The drawable acquired at the rolled-back size is discarded; the surface restarts un-kept.
    try std.testing.expectEqual(discards_before + 1, ctx.discards);
    try std.testing.expect(!surf.keep);
    try std.testing.expect(!surf.kept());

    // Same-size rollback changes only the screen image id.
    surf.screen_image_id = 3;
    surf.layer_surf.?.drawable_size_dirty = false;
    surf.rollbackScreenImage(1, 100, 50, &ctx);
    try std.testing.expectEqual(@as(u32, 1), surf.screen_image_id);
    try std.testing.expect(!surf.layer_surf.?.drawable_size_dirty);
    try std.testing.expectEqual(discards_before + 1, ctx.discards);

    // No previous screen image: the id is cleared and the size is left for the next one.
    surf.screen_image_id = 4;
    surf.rollbackScreenImage(0, 0, 0, &ctx);
    try std.testing.expectEqual(@as(u32, 0), surf.screen_image_id);
    try std.testing.expectEqual(@as(u32, 100), surf.drawable_width);
}

test "SwapChain PresentToken retains MTLTexture across concurrent drop and skips stale last on hide" {
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    // Load AppKit before creating any CALayer so later NSView tests see AppKit's CALayer category.
    const dynlib = @import("../dynlib.zig");
    _ = dynlib.DynLib.openZ("/System/Library/Frameworks/AppKit.framework/AppKit") catch return error.SkipZigTest;
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const dev = mtl.createSystemDefaultDevice() orelse return error.SkipZigTest;
    defer dev.release();

    var surf = Surface{ .handle = 5 };
    defer surf.state_cond.deinit();
    defer surf.state_mu.deinit();
    defer surf.mu.deinit();
    defer surf.damage.deinit(std.testing.allocator);
    defer surf.last_damage.deinit(std.testing.allocator);

    surf.swap_chain = swapchain.SwapChain.create(dev, 1, false) orelse return error.SkipZigTest;
    defer {
        surf.mu.lock();
        surf.forgetLastLocked();
        surf.mu.unlock();
        if (surf.swap_chain) |*sc| sc.release();
    }

    // 1. Acquire a real SwapChain buffer, call beginPresent(), then simulate concurrent
    //    setWindowState(window_hidden) -> sc.drop() BEFORE presented() runs.
    const sc = &(surf.swap_chain.?);
    const acq = sc.acquire(16, 16);
    try std.testing.expect(!acq.tex.isNull());
    surf.mu.lock();
    surf.pending_hide_gen = surf.hide_gen;
    surf.mu.unlock();

    const tok = sc.beginPresent() orelse return error.TestUnexpectedResult;
    try std.testing.expect(!tok.tex.isNull());

    // Concurrent hide drops both swapchain buffers (releasing bufs[i].tex).
    surf.setWindowState(abi.window_hidden);
    try std.testing.expect(sc.dropped);
    // tok.tex must still be alive (retained by PresentToken) — no UAF.
    try std.testing.expectEqual(@as(u32, 16), tok.tex.width());
    try std.testing.expectEqual(@as(u32, 16), tok.tex.height());

    // Even if the window is immediately un-hidden before presented() runs, hide_gen advanced
    // so presented() must not install the dropped texture into surf.last.
    surf.setWindowState(0);
    surf.presented(std.testing.allocator, tok.tex);
    try std.testing.expect(surf.last.isNull());
    try std.testing.expect(!surf.kept());
    sc.finishShow(tok);

    // 2. Normal present without hide installs surf.last and kept() reports true.
    const acq2 = sc.acquire(16, 16);
    try std.testing.expect(!acq2.tex.isNull());
    surf.mu.lock();
    surf.pending_hide_gen = surf.hide_gen;
    surf.mu.unlock();
    const tok2 = sc.beginPresent() orelse return error.TestUnexpectedResult;
    surf.presented(std.testing.allocator, tok2.tex);
    try std.testing.expect(!surf.last.isNull());
    try std.testing.expect(surf.kept());
    swapchain.SwapChain.cancelPresentToken(tok2);
}

test {
    _ = cvdisplaylink;
    _ = swapchain;
}

test "Surface serializes concurrent dropDrawables against beginFrame and acquire (B2)" {
    var surf = Surface{ .handle = 6 };
    defer surf.state_cond.deinit();
    defer surf.state_mu.deinit();
    defer surf.mu.deinit();
    defer surf.damage.deinit(std.testing.allocator);
    defer surf.last_damage.deinit(std.testing.allocator);
    surf.layer_surf = .{ .ml = .{} };
    defer surf.layer_surf.?.mu.deinit();
    surf.setDrawableSize(100, 60);
    surf.layer_surf.?.applyDrawableSizeIfNeeded(false, 0);

    // Part 1: While a frame & pending drawable are active, setWindowState(hidden) defers drop
    // instead of racing with acquireTexture() / nextDrawable().
    const Counter = struct {
        drops: std.atomic.Value(usize) = .init(0),
        fn onDrop(raw: ?*anyopaque) void {
            const self: *@This() = @ptrCast(@alignCast(raw.?));
            _ = self.drops.fetchAdd(1, .acq_rel);
        }
    };
    var counter = Counter{};
    surf.drop_hook = .{ .ctx = &counter, .call = Counter.onDrop };

    surf.beginFrame();
    try std.testing.expect(surf.beginPendingDrawable());
    surf.setWindowState(abi.window_hidden);
    try std.testing.expectEqual(@as(usize, 0), counter.drops.load(.acquire));
    try std.testing.expect(!surf.layer_surf.?.isDropped());
    try std.testing.expect(!surf.layer_surf.?.drawable_size_dirty);

    // Clearing pending + ending the frame runs the deferred drop and marks drawable_size_dirty.
    surf.clearPendingDrawable();
    surf.endFrameAndDropIfHidden(true);
    try std.testing.expectEqual(@as(usize, 1), counter.drops.load(.acquire));
    try std.testing.expect(surf.layer_surf.?.isDropped());
    try std.testing.expect(surf.layer_surf.?.drawable_size_dirty);

    // Part 2: When dropDrawables is actively running on another thread, beginFrame() blocks
    // until dropping finishes so applyDrawableSizeIfNeeded() always sees drawable_size_dirty.
    surf.setWindowState(0);
    surf.layer_surf.?.applyDrawableSizeIfNeeded(false, 0);
    const Gate = struct {
        mu: sync.Mutex = .{},
        cv: sync.Condition = .{},
        entered: bool = false,
        release: bool = false,
        frame_entered: std.atomic.Value(bool) = .init(false),
        fn onDrop(raw: ?*anyopaque) void {
            const g: *@This() = @ptrCast(@alignCast(raw.?));
            g.mu.lock();
            g.entered = true;
            g.cv.broadcast();
            while (!g.release) {
                g.cv.wait(&g.mu);
            }
            g.mu.unlock();
        }
        fn runHide(s: *Surface) void {
            s.setWindowState(abi.window_hidden);
        }
        fn runBeginFrame(s: *Surface, g: *@This()) void {
            s.beginFrame();
            g.frame_entered.store(true, .release);
        }
    };
    var gate = Gate{};
    defer gate.cv.deinit();
    defer gate.mu.deinit();
    surf.drop_hook = .{ .ctx = &gate, .call = Gate.onDrop };

    const hide_thread = try std.Thread.spawn(.{}, Gate.runHide, .{&surf});
    gate.mu.lock();
    while (!gate.entered) gate.cv.wait(&gate.mu);
    gate.mu.unlock();

    const frame_thread = try std.Thread.spawn(.{}, Gate.runBeginFrame, .{ &surf, &gate });
    // Give frame_thread a moment to reach waitNotDroppingLocked; it must NOT pass while dropping.
    @import("../time.zig").sleepNs(10 * std.time.ns_per_ms);
    try std.testing.expect(!gate.frame_entered.load(.acquire));

    gate.mu.lock();
    gate.release = true;
    gate.cv.broadcast();
    gate.mu.unlock();

    hide_thread.join();
    frame_thread.join();
    try std.testing.expect(gate.frame_entered.load(.acquire));
    try std.testing.expect(surf.layer_surf.?.drawable_size_dirty);
    surf.drop_hook = null;
    surf.endFrameAndDropIfHidden(true);
}

test "LayerSurface acquireTexture rejects mismatched 1x1 drawable and restores real size (B2, real Metal)" {
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    const dynlib = @import("../dynlib.zig");
    _ = dynlib.DynLib.openZ("/System/Library/Frameworks/AppKit.framework/AppKit") catch return error.SkipZigTest;
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const dev = mtl.createSystemDefaultDevice() orelse return error.SkipZigTest;
    defer dev.release();

    var surf = Surface{ .handle = 7 };
    defer surf.deinit(std.testing.allocator);
    surf.layer_surf = layer_surface.LayerSurface.create(dev, 1, false) orelse return error.SkipZigTest;
    surf.setDrawableSize(64, 48);
    // Simulate a stale 1x1 layer size with dirty cleared so nextDrawable returns a 1x1 drawable.
    surf.layer_surf.?.ml.setDrawableSize(1, 1);
    surf.layer_surf.?.drawable_size_dirty = false;

    const DummyCtx = struct {
        gpa: Allocator,
        cb_gen: u64 = 0,
        pub fn onDiscardSurfaceTexture(_: *@This(), _: u64, _: mtl.Texture) void {}
        pub fn commitBeforeAcquire(_: *@This(), _: *Diag) Error!void {}
        pub fn armHousekeeping(_: *@This()) void {}
        pub fn gcBuffers(_: *@This()) void {}
        pub fn flushRenderCommandEncoderIfNeeded(_: *@This()) void {}
        pub fn encoderCommandBuffer(_: *@This(), _: *Diag) Error!mtl.CommandBuffer {
            return .{};
        }
        pub fn copyTextureRegions(_: *@This(), _: mtl.CommandBuffer, _: mtl.Texture, _: mtl.Texture, _: u32, _: u32, _: []const abi.Rect, _: *Diag) Error!void {}
    };
    var ctx = DummyCtx{ .gpa = std.testing.allocator };
    var diag = Diag.none();

    surf.beginFrame();
    const rejected = try surf.acquireTexture(0, &ctx, &diag);
    try std.testing.expect(rejected.isNull());
    try std.testing.expect(surf.drawable.isNull());
    try std.testing.expect(!surf.has_pending);
    try std.testing.expect(surf.layer_surf.?.drawable_size_dirty);

    // Next acquire restores 64x48 and yields a full-size drawable.
    const ok_tex = try surf.acquireTexture(0, &ctx, &diag);
    if (!ok_tex.isNull()) {
        try std.testing.expectEqual(@as(u32, 64), ok_tex.width());
        try std.testing.expectEqual(@as(u32, 48), ok_tex.height());
    }
    surf.discardPending();
    surf.endFrameAndDropIfHidden(true);
}

test "SwapChain mid-frame hide defers drop to endFrameAndDropIfHidden and drops on quiescent hide after EndFrame (B3, real Metal)" {
    if (objc.ensureLoaded() == null) return error.SkipZigTest;
    const dynlib = @import("../dynlib.zig");
    _ = dynlib.DynLib.openZ("/System/Library/Frameworks/AppKit.framework/AppKit") catch return error.SkipZigTest;
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const dev = mtl.createSystemDefaultDevice() orelse return error.SkipZigTest;
    defer dev.release();

    var surf = Surface{ .handle = 8 };
    defer surf.deinit(std.testing.allocator);
    surf.swap_chain = swapchain.SwapChain.create(dev, 1, false) orelse return error.SkipZigTest;
    surf.setDrawableSize(32, 24);

    const DummyCtx = struct {
        gpa: Allocator,
        cb_gen: u64 = 0,
        pub fn onDiscardSurfaceTexture(_: *@This(), _: u64, _: mtl.Texture) void {}
        pub fn commitBeforeAcquire(_: *@This(), _: *Diag) Error!void {}
        pub fn armHousekeeping(_: *@This()) void {}
        pub fn gcBuffers(_: *@This()) void {}
        pub fn flushRenderCommandEncoderIfNeeded(_: *@This()) void {}
        pub fn encoderCommandBuffer(_: *@This(), _: *Diag) Error!mtl.CommandBuffer {
            return .{};
        }
        pub fn copyTextureRegions(_: *@This(), _: mtl.CommandBuffer, _: mtl.Texture, _: mtl.Texture, _: u32, _: u32, _: []const abi.Rect, _: *Diag) Error!void {}
    };
    var ctx = DummyCtx{ .gpa = std.testing.allocator };
    var diag = Diag.none();
    const sc = &(surf.swap_chain.?);

    // Case 1: Hide mid-frame, then present + endFrameAndDropIfHidden(true) -> SwapChain MUST drop.
    surf.beginFrame();
    const tex1 = try surf.acquireTexture(0, &ctx, &diag);
    try std.testing.expect(!tex1.isNull());
    surf.setWindowState(abi.window_hidden);
    // Deferred during active frame: drawing slot is still active and buffers still allocated.
    try std.testing.expect(!sc.dropped);
    try std.testing.expect(sc.drawing >= 0);

    const tok = sc.beginPresent() orelse return error.TestUnexpectedResult;
    surf.chained = false;
    surf.drawable_tex = .{};
    surf.clearPendingDrawable();
    surf.presented(std.testing.allocator, tok.tex);
    sc.finishShow(tok);
    surf.endFrameAndDropIfHidden(true);

    try std.testing.expect(sc.dropped);
    try std.testing.expectEqual(@as(i32, -1), sc.front);
    try std.testing.expect(!sc.on_screen);
    try std.testing.expect(sc.bufs[0].surface == null);
    try std.testing.expect(sc.bufs[1].surface == null);
    try std.testing.expect(surf.last.isNull());

    // Case 2: Un-hide, acquire, end frame WITHOUT present (FlushModeEndFrame), then hide while quiescent ->
    // pending drawing slot is discarded and SwapChain drops immediately.
    surf.setWindowState(0);
    surf.beginFrame();
    const tex2 = try surf.acquireTexture(0, &ctx, &diag);
    try std.testing.expect(!tex2.isNull());
    try std.testing.expect(surf.chained);
    surf.endFrameWithoutPresent();
    surf.endFrameAndDropIfHidden(true);
    try std.testing.expect(surf.has_pending);
    try std.testing.expect(surf.pending_after_end_frame);

    surf.setWindowState(abi.window_hidden);
    try std.testing.expect(!surf.chained);
    try std.testing.expect(!surf.has_pending);
    try std.testing.expect(sc.dropped);
    try std.testing.expectEqual(@as(i32, -1), sc.drawing);
    try std.testing.expect(sc.bufs[0].surface == null);
    try std.testing.expect(sc.bufs[1].surface == null);
}

test "LayerSurface supportsUnderlay tracks presentsWithTransaction across fullscreen and opacity (B6)" {
    var surf = Surface{ .handle = 9 };
    defer surf.state_cond.deinit();
    defer surf.state_mu.deinit();
    defer surf.mu.deinit();
    defer surf.damage.deinit(std.testing.allocator);
    defer surf.last_damage.deinit(std.testing.allocator);
    surf.layer_surf = .{ .ml = .{} };
    defer surf.layer_surf.?.mu.deinit();

    var ring = buffers.ResourceRing.init(.{});
    defer ring.deinit(std.testing.allocator);

    // Initially false until updatePresentationState runs.
    try std.testing.expect(!surf.supportsUnderlay());

    // Windowed opaque -> presents_with_transaction = true -> supportsUnderlay = true.
    surf.setWindowState(0);
    surf.updatePresentationState(0, &ring);
    try std.testing.expect(surf.supportsUnderlay());

    // Fullscreen opaque -> presents_with_transaction = false -> supportsUnderlay = false.
    surf.setWindowState(abi.window_fullscreen);
    surf.updatePresentationState(0, &ring);
    try std.testing.expect(!surf.supportsUnderlay());

    // Fullscreen non-opaque -> presents_with_transaction = true -> supportsUnderlay = true.
    surf.setOpaque(false);
    surf.updatePresentationState(0, &ring);
    try std.testing.expect(surf.supportsUnderlay());
}
