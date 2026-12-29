const std = @import("std");
const builtin = @import("builtin");
const time = @import("../time.zig");
const errors = @import("../errors.zig");
const sync = @import("../sync.zig");
const win32 = @import("win32.zig");
const com = @import("com.zig");
const dxgi = @import("dxgi.zig");
const d3d12 = @import("d3d12.zig");
const dcomp = @import("dcomp.zig");
const descriptors = @import("descriptors.zig");
const policy = @import("policy.zig");

const Allocator = std.mem.Allocator;
const Error = errors.Error;
const Diag = errors.Diag;
const max_buffers = descriptors.max_frames_in_flight;

pub const dcomp_buffer_align: u32 = 1024;
/// Flip-discard swap effect for all D3D12 swapchains (`O6`): the driver advertises
/// `cap_needs_clearing_screen`, returns `false` from `surfaceKept()`, and ignores damage rects.
pub const swap_effect: dxgi.DXGI_SWAP_EFFECT = dxgi.DXGI_SWAP_EFFECT_FLIP_DISCARD;

pub inline fn alignSwapChainBufferSize(size: u32) u32 {
    return ((size + dcomp_buffer_align - 1) / dcomp_buffer_align) * dcomp_buffer_align;
}

pub inline fn alphaModeForOpaque(is_opaque: bool) dxgi.DXGI_ALPHA_MODE {
    return if (is_opaque) dxgi.DXGI_ALPHA_MODE_IGNORE else dxgi.DXGI_ALPHA_MODE_PREMULTIPLIED;
}

/// Owns a surface's DirectComposition visual tree independently of the DXGI swapchain so
/// recreating the swapchain to toggle `DXGI_ALPHA_MODE_IGNORE` <-> `DXGI_ALPHA_MODE_PREMULTIPLIED`
/// preserves the root visual and all underlay child visuals (e.g. WebView2 CompositionController).
///
/// Visual tree layout:
///   IDCompositionTarget -> root_visual
///                            ├── bg_visual of underlay 0   (optional, directly BELOW its underlay)
///                            ├── underlay_visual 0         (inserted BELOW swapchain_visual)
///                            ├── bg_visual of underlay 1   (optional)
///                            ├── underlay_visual 1
///                            └── swapchain_visual          (content = IDXGISwapChain3)
///
/// All mutating methods and `commit` MUST be serialized by the caller (under `surfaces_lock`).
pub const DCompTree = struct {
    /// An underlay visual of the host's, and the opaque background behind it, if it has one.
    pub const UnderlayEntry = struct {
        visual: *dcomp.IDCompositionVisual,
        /// Tells this visual from a later one at the same address (see `next_underlay_gen`).
        gen: u64,
        /// The visual of the background, whose content is `bg_swapchain`, stretched to where the
        /// underlay shows. Both are set, with `has_bg`, or neither is.
        bg_visual: ?*dcomp.IDCompositionVisual = null,
        /// A 1x1 swapchain of the color `bg_rgb`. It is never presented to again: another color
        /// is another swapchain.
        bg_swapchain: ?*dxgi.IDXGISwapChain1 = null,
        has_bg: bool = false,
        /// 0x00RRGGBB.
        bg_rgb: u32 = 0,
        /// The Present of `bg_swapchain` told that the window is occluded, so the same color is
        /// painted again when it is set again.
        bg_dirty: bool = false,
        /// What `setUnderlayVisualBounds` set last, if it has: the bounds, the clip and `visible`.
        has_bounds: bool = false,
        bx: i32 = 0,
        by: i32 = 0,
        bw: i64 = 0,
        bh: i64 = 0,
        cx: i32 = 0,
        cy: i32 = 0,
        cw: i64 = 0,
        ch: i64 = 0,
        visible: bool = false,

        /// Where the underlay shows. Without bounds, its background shows nowhere.
        fn geometry(self: *const UnderlayEntry) dcomp.UnderlayGeometry {
            if (!self.has_bounds) return .hidden;
            return dcomp.computeUnderlayGeometry(self.bx, self.by, self.bw, self.bh, self.cx, self.cy, self.cw, self.ch, self.visible);
        }
    };

    /// A background visual whose `RemoveVisual` failed during `removeUnderlayVisual`. Ownership
    /// stays with the tree and detachment is retried before every subsequent commit.
    pub const PendingBgRemoval = struct {
        visual: *dcomp.IDCompositionVisual,
        swapchain: *dxgi.IDXGISwapChain1,
    };

    device: *dcomp.IDCompositionDevice,
    target: *dcomp.IDCompositionTarget,
    root_visual: *dcomp.IDCompositionVisual,
    swapchain_visual: *dcomp.IDCompositionVisual,
    underlay_visuals: std.ArrayList(UnderlayEntry) = .empty,
    /// The `gen` of the next underlay visual. An address is not enough to tell that a visual is
    /// still the same one: the allocator may give that of a removed visual to a new one.
    next_underlay_gen: u64 = 1,
    /// The background swapchains that the tree stopped using since the last commit. The compositor
    /// may still show them until a commit succeeds, so they are released only then (see
    /// `drainRetiredBg`). It always has room for every `bg_swapchain` in use, so that retiring one
    /// cannot fail (see `attachUnderlayBackground`).
    retired_bg: std.ArrayList(*dxgi.IDXGISwapChain1) = .empty,
    /// Backgrounds whose `removeVisual` failed during `removeUnderlayVisual`; retried before each
    /// commit. Pre-reserved alongside `retired_bg` so `removeUnderlayVisual` cannot OOM.
    pending_bg_removal: std.ArrayList(PendingBgRemoval) = .empty,
    /// Set between a batch with a `sync_present` surface and `finishSyncPresent`, while the host's
    /// hooks run. The host's commits do nothing meanwhile, as the driver commits what the hooks
    /// changed together with the frame.
    hold_host_commits: bool = false,
    /// `waitForCommit` has not waited yet for the last commit that showed a frame, made at
    /// `committed_ns`. The compositor's last frame before it was at `committed_after`, or that is 0 if
    /// unknown. Only the render thread uses these.
    awaiting: bool = false,
    committed_ns: u64 = 0,
    committed_after: i64 = 0,
    /// Set once `waitForCommit` gave up, until the compositor processes a commit promptly (see
    /// `compositorStalled`). `committed_at` is when the last commit that showed a frame was made, and
    /// `pending_since` the first one after the compositor's last frame then, which was at
    /// `pending_after`, in the compositor's time, or 0 if unknown. Only the render thread uses these.
    stalled: bool = false,
    committed_at: i64 = 0,
    pending_since: i64 = 0,
    pending_after: i64 = 0,

    /// The driver's commits that failed since the last one that succeeded. Only the render thread uses
    /// it.
    commit_failures: u32 = 0,

    /// How many failed commits in a row `commitResult` keeps to itself.
    const max_silent_commit_failures = 2;

    /// How far apart two of the compositor's frames may be, with a commit to process between them, for it
    /// not to count as stalled any more. It is what a wait gives up after, as the question is whether one
    /// would. It is longer than two frames of any usual display.
    const prompt_interval_ms = 100;

    /// How long after a commit the time of the next frame may be for the same, however long ago the frame
    /// before is, as the compositor makes none if there is nothing to do. It is at most half of
    /// `prompt_interval_ms`: a slow compositor might just happen to make its frame then.
    const prompt_commit_ms = 50;

    /// How long after a commit a frame's time must be for the frame to surely have it. The compositor
    /// tells the time at which the display is to show the frame, which it makes up to a frame of the
    /// display earlier, so this is longer than one of any usual display. It is not more than
    /// `prompt_commit_ms`, so that a commit with a frame after it is one or the other.
    const processed_commit_ms = 50;

    /// The clock of `waitForCommit` in tests, if they set it.
    pub var test_now: ?*const fn () u64 = null;
    pub var test_sleep: ?*const fn () void = null;

    fn nowNs() u64 {
        if (builtin.is_test) if (test_now) |f| return f();
        return time.monotonicNs();
    }

    /// How long after a commit `waitForCommit` gives up. It is longer than a frame of any usual
    /// display. Tests change it.
    pub var commit_wait_limit_ns: u64 = prompt_interval_ms * std.time.ns_per_ms;

    pub fn init(dcomp_lib: *const dcomp.DCompLib, hwnd: win32.HWND, diag: *Diag) Error!DCompTree {
        var dc_dev: ?*dcomp.IDCompositionDevice = null;
        var dc_target: ?*dcomp.IDCompositionTarget = null;
        var root_vis: ?*dcomp.IDCompositionVisual = null;
        var sc_vis: ?*dcomp.IDCompositionVisual = null;
        errdefer {
            com.safeRelease(&sc_vis);
            com.safeRelease(&root_vis);
            com.safeRelease(&dc_target);
            com.safeRelease(&dc_dev);
        }

        const dc_hr = dcomp_lib.createDevice(null, &dc_dev);
        if (win32.failed(dc_hr) or dc_dev == null) {
            diag.print("directx: DCompositionCreateDevice failed (0x{x:0>8})", .{win32.hrHex(dc_hr)});
            return win32.hrToError(dc_hr);
        }
        const tgt_hr = dc_dev.?.createTargetForHwnd(hwnd, true, &dc_target);
        if (win32.failed(tgt_hr) or dc_target == null) {
            diag.print("directx: IDCompositionDevice::CreateTargetForHwnd failed (0x{x:0>8})", .{win32.hrHex(tgt_hr)});
            return win32.hrToError(tgt_hr);
        }
        const root_hr = dc_dev.?.createVisual(&root_vis);
        if (win32.failed(root_hr) or root_vis == null) {
            diag.print("directx: IDCompositionDevice::CreateVisual(root) failed (0x{x:0>8})", .{win32.hrHex(root_hr)});
            return win32.hrToError(root_hr);
        }
        const sc_hr = dc_dev.?.createVisual(&sc_vis);
        if (win32.failed(sc_hr) or sc_vis == null) {
            diag.print("directx: IDCompositionDevice::CreateVisual(swapchain) failed (0x{x:0>8})", .{win32.hrHex(sc_hr)});
            return win32.hrToError(sc_hr);
        }
        const add_hr = root_vis.?.addVisual(sc_vis.?, false, null);
        if (win32.failed(add_hr)) {
            diag.print("directx: IDCompositionVisual::AddVisual(swapchain) failed (0x{x:0>8})", .{win32.hrHex(add_hr)});
            return win32.hrToError(add_hr);
        }
        const set_root_hr = dc_target.?.setRoot(root_vis.?);
        if (win32.failed(set_root_hr)) {
            diag.print("directx: IDCompositionTarget::SetRoot failed (0x{x:0>8})", .{win32.hrHex(set_root_hr)});
            return win32.hrToError(set_root_hr);
        }
        const com_hr = dc_dev.?.commit();
        if (win32.failed(com_hr)) {
            diag.print("directx: IDCompositionDevice::Commit(init) failed (0x{x:0>8})", .{win32.hrHex(com_hr)});
            return win32.hrToError(com_hr);
        }

        return .{
            .device = dc_dev.?,
            .target = dc_target.?,
            .root_visual = root_vis.?,
            .swapchain_visual = sc_vis.?,
        };
    }

    pub fn deinit(self: *DCompTree, gpa: Allocator) void {
        _ = self.swapchain_visual.setContent(null);
        _ = self.root_visual.removeAllVisuals();
        for (self.underlay_visuals.items) |*entry| {
            if (entry.bg_visual) |bg| {
                _ = bg.setContent(null);
                _ = bg.release();
                entry.bg_visual = null;
            }
            _ = entry.visual.release();
        }
        for (self.pending_bg_removal.items) |pending| {
            _ = pending.visual.setContent(null);
            _ = pending.visual.release();
        }
        _ = self.target.setRoot(null);
        _ = self.device.commit();
        // The compositor has let go of the background swapchains with that commit, or never will.
        for (self.underlay_visuals.items) |entry| {
            if (entry.bg_swapchain) |sc| _ = sc.release();
        }
        for (self.pending_bg_removal.items) |pending| {
            _ = pending.swapchain.release();
        }
        self.underlay_visuals.deinit(gpa);
        self.pending_bg_removal.deinit(gpa);
        self.drainRetiredBg();
        self.retired_bg.deinit(gpa);
        _ = self.swapchain_visual.release();
        _ = self.root_visual.release();
        _ = self.target.release();
        _ = self.device.release();
    }

    /// Releases the background swapchains that the tree stopped using before the last commit. Only
    /// a commit that succeeded may be followed by it: until then, the compositor might show them.
    fn drainRetiredBg(self: *DCompTree) void {
        for (self.retired_bg.items) |sc| _ = sc.release();
        self.retired_bg.clearRetainingCapacity();
    }

    /// Keeps a background swapchain that the tree stopped using until the next commit.
    fn retireBg(self: *DCompTree, sc: *dxgi.IDXGISwapChain1) void {
        // attachUnderlayBackground reserved the room when the swapchain came into use.
        self.retired_bg.appendAssumeCapacity(sc);
    }

    fn liveBgCount(self: *const DCompTree) usize {
        var n: usize = self.pending_bg_removal.items.len;
        for (self.underlay_visuals.items) |entry| {
            if (entry.bg_swapchain != null) n += 1;
        }
        return n;
    }

    /// Retries detaching any background visuals whose `removeVisual` failed during
    /// `removeUnderlayVisual`. Only once detachment succeeds is the visual released and its
    /// swapchain queued for post-commit retirement.
    fn retryPendingBgRemoval(self: *DCompTree) void {
        var idx: usize = 0;
        while (idx < self.pending_bg_removal.items.len) {
            const p = self.pending_bg_removal.items[idx];
            if (win32.failed(self.root_visual.removeVisual(p.visual))) {
                idx += 1;
                continue;
            }
            _ = p.visual.setContent(null);
            _ = p.visual.release();
            self.retireBg(p.swapchain);
            _ = self.pending_bg_removal.swapRemove(idx);
        }
    }

    /// Makes `sc` the content of the swapchain visual and commits. `previous` is the content it
    /// replaces (null if none): if the commit fails, the visual's pending content is set back to
    /// it, so a later successful commit (resize, CommitDComp) cannot put `sc` on screen after the
    /// caller has released it and kept presenting `previous`.
    pub fn bindSwapChain(self: *DCompTree, sc: *dxgi.IDXGISwapChain3, previous: ?*dxgi.IDXGISwapChain3, diag: *Diag) Error!void {
        self.hold_host_commits = false;
        const cnt_hr = self.swapchain_visual.setContent(@ptrCast(sc));
        if (win32.failed(cnt_hr)) {
            diag.print("directx: IDCompositionVisual::SetContent failed (0x{x:0>8})", .{win32.hrHex(cnt_hr)});
            return win32.hrToError(cnt_hr);
        }
        self.commitFrame(diag) catch |err| {
            _ = self.swapchain_visual.setContent(if (previous) |p| @ptrCast(p) else null);
            return err;
        };
    }

    pub fn createUnderlayVisual(self: *DCompTree, gpa: Allocator, diag: *Diag) Error!*dcomp.IDCompositionVisual {
        self.underlay_visuals.ensureUnusedCapacity(gpa, 1) catch return error.OutOfMemory;

        var vis_opt: ?*dcomp.IDCompositionVisual = null;
        const vis_hr = self.device.createVisual(&vis_opt);
        if (win32.failed(vis_hr) or vis_opt == null) {
            diag.print("directx: IDCompositionDevice::CreateVisual(underlay) failed (0x{x:0>8})", .{win32.hrHex(vis_hr)});
            return win32.hrToError(vis_hr);
        }
        const vis = vis_opt.?;
        errdefer _ = vis.release();

        // Insert BELOW swapchain_visual so ggfx renders on top of the underlay visual.
        const add_hr = self.root_visual.addVisual(vis, false, self.swapchain_visual);
        if (win32.failed(add_hr)) {
            diag.print("directx: IDCompositionVisual::AddVisual(underlay) failed (0x{x:0>8})", .{win32.hrHex(add_hr)});
            return win32.hrToError(add_hr);
        }
        self.underlay_visuals.appendAssumeCapacity(.{ .visual = vis, .gen = self.next_underlay_gen });
        self.next_underlay_gen += 1;
        return vis;
    }

    /// The entry of the underlay visual at `visual_addr`, or null if the tree has none there.
    ///
    /// It takes the address as a number and compares it with those of the tree's visuals, so that
    /// what a caller passes is never used as a pointer unless it is one of them. A made-up address
    /// may not even be aligned as a visual is.
    pub fn findUnderlay(self: *DCompTree, visual_addr: usize) ?*UnderlayEntry {
        for (self.underlay_visuals.items) |*entry| {
            if (@intFromPtr(entry.visual) == visual_addr) return entry;
        }
        return null;
    }

    pub fn hasUnderlayVisual(self: *DCompTree, visual_addr: usize) bool {
        return self.findUnderlay(visual_addr) != null;
    }

    /// Sets the offset and the clip of an underlay visual.
    fn applyHostGeometry(visual: *dcomp.IDCompositionVisual, bx: i32, by: i32, clip: ?*const dcomp.D2D_RECT_F, diag: *Diag) Error!void {
        const ox_hr = visual.setOffsetX(@floatFromInt(bx));
        if (win32.failed(ox_hr)) {
            diag.print("directx: IDCompositionVisual::SetOffsetX failed (0x{x:0>8})", .{win32.hrHex(ox_hr)});
            return win32.hrToError(ox_hr);
        }
        const oy_hr = visual.setOffsetY(@floatFromInt(by));
        if (win32.failed(oy_hr)) {
            diag.print("directx: IDCompositionVisual::SetOffsetY failed (0x{x:0>8})", .{win32.hrHex(oy_hr)});
            return win32.hrToError(oy_hr);
        }
        const cl_hr = if (clip) |c| visual.setClipRect(c) else visual.clearClip();
        if (win32.failed(cl_hr)) {
            diag.print("directx: IDCompositionVisual::SetClip failed (0x{x:0>8})", .{win32.hrHex(cl_hr)});
            return win32.hrToError(cl_hr);
        }
    }

    /// Puts an underlay visual back where `entry` says it is, after a change that failed halfway. A
    /// visual that never had bounds has no offset and no clip.
    fn restoreHostGeometry(entry: *const UnderlayEntry) void {
        var scratch = Diag.none();
        if (entry.has_bounds) {
            const clip = entry.geometry().local_clip;
            applyHostGeometry(entry.visual, entry.bx, entry.by, &clip, &scratch) catch {};
        } else {
            applyHostGeometry(entry.visual, 0, 0, null, &scratch) catch {};
        }
    }

    /// Stretches a background visual's pixel to where its underlay shows, or hides it.
    fn applyBgGeometry(bg: *dcomp.IDCompositionVisual, geom: dcomp.UnderlayGeometry, diag: *Diag) Error!void {
        const matrix = geom.backgroundTransform();
        const tr_hr = bg.setTransform(&matrix);
        if (win32.failed(tr_hr)) {
            diag.print("directx: IDCompositionVisual::SetTransform(background) failed (0x{x:0>8})", .{win32.hrHex(tr_hr)});
            return win32.hrToError(tr_hr);
        }
        const clip = geom.backgroundClip();
        const cl_hr = bg.setClipRect(&clip);
        if (win32.failed(cl_hr)) {
            diag.print("directx: IDCompositionVisual::SetClip(background) failed (0x{x:0>8})", .{win32.hrHex(cl_hr)});
            return win32.hrToError(cl_hr);
        }
    }

    /// Moves an underlay visual, and its background with it. If any of it fails, both are where
    /// they were, as far as the tree still takes changes.
    pub fn setUnderlayVisualBounds(
        self: *DCompTree,
        visual_addr: usize,
        bx: i32,
        by: i32,
        bw: i64,
        bh: i64,
        cx: i32,
        cy: i32,
        cw: i64,
        ch: i64,
        visible: bool,
        diag: *Diag,
    ) Error!void {
        const entry = self.findUnderlay(visual_addr) orelse {
            diag.set("directx: unknown DirectComposition underlay visual");
            return error.UnknownHandle;
        };
        const geom = dcomp.computeUnderlayGeometry(bx, by, bw, bh, cx, cy, cw, ch, visible);
        applyHostGeometry(entry.visual, bx, by, &geom.local_clip, diag) catch |err| {
            restoreHostGeometry(entry);
            return err;
        };
        if (entry.bg_visual) |bg| {
            applyBgGeometry(bg, geom, diag) catch |err| {
                var scratch = Diag.none();
                applyBgGeometry(bg, entry.geometry(), &scratch) catch {};
                restoreHostGeometry(entry);
                return err;
            };
        }
        entry.has_bounds = true;
        entry.bx = bx;
        entry.by = by;
        entry.bw = bw;
        entry.bh = bh;
        entry.cx = cx;
        entry.cy = cy;
        entry.cw = cw;
        entry.ch = ch;
        entry.visible = visible;
    }

    /// Removes an underlay visual from the tree, with its background. An address that is not one of
    /// the tree's visuals does nothing. If detaching the background visual fails, ownership stays
    /// in `pending_bg_removal` and detachment is retried before every subsequent commit.
    pub fn removeUnderlayVisual(self: *DCompTree, visual_addr: usize) void {
        for (self.underlay_visuals.items, 0..) |entry, idx| {
            if (@intFromPtr(entry.visual) != visual_addr) continue;
            if (entry.bg_visual) |bg| {
                const sc = entry.bg_swapchain.?;
                if (win32.failed(self.root_visual.removeVisual(bg))) {
                    self.pending_bg_removal.appendAssumeCapacity(.{ .visual = bg, .swapchain = sc });
                } else {
                    _ = bg.setContent(null);
                    _ = bg.release();
                    self.retireBg(sc);
                }
            }
            _ = self.root_visual.removeVisual(entry.visual);
            _ = entry.visual.release();
            _ = self.underlay_visuals.swapRemove(idx);
            return;
        }
    }

    /// Takes the background of an underlay visual out of the tree. A visual without one is left as
    /// it is. The swapchain is released after the next commit that succeeds.
    ///
    /// If the background's visual cannot be removed, nothing has changed: the tree still shows it,
    /// and still owns it.
    pub fn removeUnderlayBackground(self: *DCompTree, visual_addr: usize, diag: *Diag) Error!void {
        const entry = self.findUnderlay(visual_addr) orelse {
            diag.set("directx: unknown DirectComposition underlay visual");
            return error.UnknownHandle;
        };
        if (!entry.has_bg) return;
        const bg = entry.bg_visual.?;
        const rm_hr = self.root_visual.removeVisual(bg);
        if (win32.failed(rm_hr)) {
            diag.print("directx: IDCompositionVisual::RemoveVisual(background) failed (0x{x:0>8})", .{win32.hrHex(rm_hr)});
            return win32.hrToError(rm_hr);
        }
        _ = bg.setContent(null);
        _ = bg.release();
        self.retireBg(entry.bg_swapchain.?);
        entry.bg_visual = null;
        entry.bg_swapchain = null;
        entry.has_bg = false;
        entry.bg_rgb = 0;
        entry.bg_dirty = false;
    }

    /// Shows `sc`, a 1x1 swapchain of the color `rgb` that was presented and that no visual shows
    /// yet, directly behind the underlay visual at `visual_addr`. `occluded` tells that the Present
    /// reported the window as occluded.
    ///
    /// The visual must still be the one that had the generation `expected_gen` when the caller
    /// looked it up: it may have let go of `surfaces_lock` since then to paint. Otherwise this is
    /// error.UnknownHandle.
    ///
    /// The tree takes over the caller's reference to `sc` only if this succeeds. After a failure,
    /// the tree is as before and does not use `sc`, which the caller releases.
    pub fn attachUnderlayBackground(
        self: *DCompTree,
        gpa: Allocator,
        visual_addr: usize,
        expected_gen: u64,
        sc: *dxgi.IDXGISwapChain1,
        rgb: u32,
        occluded: bool,
        diag: *Diag,
    ) Error!void {
        const entry = self.findUnderlay(visual_addr) orelse {
            diag.set("directx: the DirectComposition underlay visual was removed");
            return error.UnknownHandle;
        };
        if (entry.gen != expected_gen) {
            diag.set("directx: the DirectComposition underlay visual was removed");
            return error.UnknownHandle;
        }
        // Room to retire every background swapchain in use, with this one, and the one it replaces
        // (and to hold failed detachments in `pending_bg_removal` for retry): nothing that takes
        // one out of the tree later can fail for lack of memory, and none is released before a commit.
        const needed = self.liveBgCount() + 1;
        self.retired_bg.ensureUnusedCapacity(gpa, needed) catch return error.OutOfMemory;
        self.pending_bg_removal.ensureUnusedCapacity(gpa, needed) catch return error.OutOfMemory;

        if (entry.bg_visual) |bg| {
            const cnt_hr = bg.setContent(@ptrCast(sc));
            if (win32.failed(cnt_hr)) {
                diag.print("directx: IDCompositionVisual::SetContent(background) failed (0x{x:0>8})", .{win32.hrHex(cnt_hr)});
                return win32.hrToError(cnt_hr);
            }
            self.retireBg(entry.bg_swapchain.?);
        } else {
            var bg_opt: ?*dcomp.IDCompositionVisual = null;
            const vis_hr = self.device.createVisual(&bg_opt);
            if (win32.failed(vis_hr) or bg_opt == null) {
                diag.print("directx: IDCompositionDevice::CreateVisual(background) failed (0x{x:0>8})", .{win32.hrHex(vis_hr)});
                return win32.hrToError(vis_hr);
            }
            const bg = bg_opt.?;
            // Until AddVisual, the visual is not in the tree, so that dropping it undoes all of this.
            errdefer {
                _ = bg.setContent(null);
                _ = bg.release();
            }
            // One pixel stretched over the rectangle: no filtering, and hard edges.
            const im_hr = bg.setBitmapInterpolationMode(dcomp.DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR);
            if (win32.failed(im_hr)) {
                diag.print("directx: IDCompositionVisual::SetBitmapInterpolationMode failed (0x{x:0>8})", .{win32.hrHex(im_hr)});
                return win32.hrToError(im_hr);
            }
            const bm_hr = bg.setBorderMode(dcomp.DCOMPOSITION_BORDER_MODE_HARD);
            if (win32.failed(bm_hr)) {
                diag.print("directx: IDCompositionVisual::SetBorderMode failed (0x{x:0>8})", .{win32.hrHex(bm_hr)});
                return win32.hrToError(bm_hr);
            }
            const cnt_hr = bg.setContent(@ptrCast(sc));
            if (win32.failed(cnt_hr)) {
                diag.print("directx: IDCompositionVisual::SetContent(background) failed (0x{x:0>8})", .{win32.hrHex(cnt_hr)});
                return win32.hrToError(cnt_hr);
            }
            try applyBgGeometry(bg, entry.geometry(), diag);
            // Directly below the underlay visual.
            const add_hr = self.root_visual.addVisual(bg, false, entry.visual);
            if (win32.failed(add_hr)) {
                diag.print("directx: IDCompositionVisual::AddVisual(background) failed (0x{x:0>8})", .{win32.hrHex(add_hr)});
                return win32.hrToError(add_hr);
            }
            entry.bg_visual = bg;
        }
        entry.bg_swapchain = sc;
        entry.has_bg = true;
        entry.bg_rgb = rgb;
        entry.bg_dirty = occluded;
    }

    /// Commits for the host, unless its commits are held back.
    pub fn commitForHost(self: *DCompTree, diag: *Diag) Error!void {
        if (self.hold_host_commits) return;
        try self.commit(diag);
    }

    pub fn commit(self: *DCompTree, diag: *Diag) Error!void {
        self.hold_host_commits = false;
        self.retryPendingBgRemoval();
        const com_hr = self.device.commit();
        if (win32.failed(com_hr)) {
            diag.print("directx: IDCompositionDevice::Commit failed (0x{x:0>8})", .{win32.hrHex(com_hr)});
            return win32.hrToError(com_hr);
        }
        self.drainRetiredBg();
    }

    /// Counts the result of one of the driver's commits, and returns the error to report. The first
    /// failures in a row are not: the window keeps showing what it did, and the next present tries
    /// again. A lost device is, as trying again does not help.
    pub fn commitResult(self: *DCompTree, res: Error!void) Error!void {
        res catch |err| {
            if (err != error.DeviceLost and self.commit_failures < max_silent_commit_failures) {
                self.commit_failures += 1;
                return;
            }
            return err;
        };
        self.commit_failures = 0;
    }

    /// `commit` for the next `waitForCommit` to wait for. The caller has presented a frame that shows
    /// with it: after a commit that changes nothing on the screen, the compositor might not make a
    /// frame to wait for.
    pub fn commitFrame(self: *DCompTree, diag: *Diag) Error!void {
        const stats = self.frameStatistics();
        const at = if (stats.lastFrameTime != 0) stats.currentTime else 0;
        try self.commit(diag);
        self.awaiting = true;
        self.committed_ns = nowNs();
        self.committed_after = stats.lastFrameTime;
        self.committed_at = at;
        // compositorStalled might never see this frame: with an app that draws at the pace of the display,
        // the compositor may make each of its frames between the wait and the commit.
        if (self.stalled and self.promptFrame(stats)) self.stalled = false;
        if (at == 0 or self.pending_since == 0 or stats.lastFrameTime > self.pending_after) {
            self.pending_since = at;
            self.pending_after = stats.lastFrameTime;
        }
    }

    /// What the compositor tells of its frames, or zeros if it does not.
    fn frameStatistics(self: *DCompTree) dcomp.DCOMPOSITION_FRAME_STATISTICS {
        var stats: dcomp.DCOMPOSITION_FRAME_STATISTICS = .{};
        return if (win32.failed(self.device.getFrameStatistics(&stats))) .{} else stats;
    }

    /// The time of the compositor's last frame, or 0 if it does not tell.
    pub fn lastFrameTime(self: *DCompTree) i64 {
        return self.frameStatistics().lastFrameTime;
    }

    /// Waits until the compositor has processed the last commit that showed a frame, and returns
    /// whether it has. It gives up `commit_wait_limit_ns` after the commit, as the compositor might
    /// make no frames, such as while the display is off, or only a few per second, as while a remote
    /// session is disconnected. It then does not wait again until the compositor is prompt, for the
    /// frames not to take that long each.
    ///
    /// `waitForCommitCompletion` has no time limit, and as long as it waits, it blocks the calls of
    /// all threads into the device, so that waiting on another thread would not help. It is therefore
    /// only called once the compositor has made a frame since the commit. Then it mostly returns at
    /// once, and otherwise after the next frame. What is left is that it never returns if the
    /// compositor stalls between that frame and the next one, and the last commit was too late for
    /// the former.
    ///
    /// Only the render thread may call it, without `surfaces_lock`. A failure shows as the next
    /// commit's.
    pub fn waitForCommit(self: *DCompTree) bool {
        if (self.compositorStalled()) return false;
        if (!self.awaiting) return true;
        self.awaiting = false;
        if (self.stalled) return true; // compositorStalled has seen that it is processed.
        if (nowNs() -| self.committed_ns >= commit_wait_limit_ns) {
            // A frame since then has the commit. Do not wait for it: the host might have committed
            // since, and the compositor stalled.
            const last = self.lastFrameTime();
            if (last != 0 and self.committed_after != 0 and last != self.committed_after) return true;
        }
        var short_sleep = win32.ShortSleep.init();
        defer short_sleep.deinit();
        while (nowNs() -| self.committed_ns < commit_wait_limit_ns) {
            const last = self.lastFrameTime();
            if (self.committed_after == 0) self.committed_after = last;
            if (last != 0 and last != self.committed_after) {
                return !win32.failed(self.device.waitForCommitCompletion());
            }
            if (builtin.is_test) if (test_sleep) |f| {
                f();
                continue;
            };
            short_sleep.sleep();
        }
        self.stalled = true;
        return false;
    }

    /// Whether `waitForCommit` gave up, and the frames must still do without waiting for the compositor.
    /// A compositor that does not tell counts as stalled. Only the render thread may call it.
    ///
    /// A single frame does not end the stall: a slow compositor makes one now and then, and each would
    /// have the next wait give up again. What does is a prompt one (see `promptFrame`). As that compares
    /// the compositor's own times, it does not matter how often this is called. A frame's time can be later
    /// than a commit made after it, so the frames that the compositor told of at the commit do not count.
    ///
    /// If the frames with hooks are far apart, and the compositor also makes frames for other windows, the
    /// last frame can be long after that commit even so. As it surely has the last commit then, the next
    /// frame does not need to wait, and is not treated as stalled.
    pub fn compositorStalled(self: *DCompTree) bool {
        if (!self.stalled) return false;
        const stats = self.frameStatistics();
        const last = stats.lastFrameTime;
        if (last == 0 or self.committed_at == 0) return true;
        if (self.promptFrame(stats)) {
            self.stalled = false;
            return false;
        }
        const ms = @divTrunc(stats.timeFrequency, 1000);
        return last <= self.committed_after or last - self.committed_at < processed_commit_ms * ms;
    }

    /// Whether the compositor's last frame was soon after the frame before the first commit that it had not
    /// processed yet, or soon after that commit. The former tells how far apart its frames are, and is
    /// what counts for an app that keeps drawing.
    fn promptFrame(self: *const DCompTree, stats: dcomp.DCOMPOSITION_FRAME_STATISTICS) bool {
        const last = stats.lastFrameTime;
        if (self.pending_since == 0 or last <= self.pending_after) return false;
        const ms = @divTrunc(stats.timeFrequency, 1000);
        return last - self.pending_after <= prompt_interval_ms * ms or last - self.pending_since <= prompt_commit_ms * ms;
    }
};

/// Probes whether DirectComposition + CreateSwapChainForComposition work on this system.
pub fn probeDirectComposition(
    factory4: *dxgi.IDXGIFactory4,
    cmd_queue: *d3d12.ID3D12CommandQueue,
    dcomp_lib: *const dcomp.DCompLib,
    allow_tearing: bool,
    buffer_count: u32,
) bool {
    if (!dcomp_lib.isAvailable()) return false;

    var desc = dxgi.DXGI_SWAP_CHAIN_DESC1{
        .Width = 1,
        .Height = 1,
        .Format = dxgi.DXGI_FORMAT_B8G8R8A8_UNORM,
        .Stereo = 0,
        .SampleDesc = .{ .Count = 1, .Quality = 0 },
        .BufferUsage = dxgi.DXGI_USAGE_RENDER_TARGET_OUTPUT,
        .BufferCount = buffer_count,
        .Scaling = dxgi.DXGI_SCALING_STRETCH,
        .SwapEffect = swap_effect,
        .AlphaMode = dxgi.DXGI_ALPHA_MODE_IGNORE,
        .Flags = if (allow_tearing) dxgi.DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING else 0,
    };
    var sc1: ?*dxgi.IDXGISwapChain1 = null;
    const sc_hr = factory4.createSwapChainForComposition(@ptrCast(cmd_queue), &desc, null, &sc1);
    if (win32.failed(sc_hr) or sc1 == null) return false;
    _ = sc1.?.release();

    var dcomp_dev: ?*dcomp.IDCompositionDevice = null;
    const dc_hr = dcomp_lib.createDevice(null, &dcomp_dev);
    if (win32.failed(dc_hr) or dcomp_dev == null) return false;
    _ = dcomp_dev.?.release();

    return true;
}

pub const SwapChain = struct {
    swapchain: *dxgi.IDXGISwapChain3,
    is_dcomp: bool = false,
    is_opaque: bool = true,

    /// The DirectComposition swapchain is not in the visual tree yet. A new swapchain has no
    /// contents, so binding it at once would show the window without its screen until the first
    /// Present reached the compositor. `commitComposition` binds it after that instead.
    attach_pending: bool = false,
    /// While `attach_pending`: the swapchain's first frame was presented. It stays set if showing it
    /// failed, for the next present to try again.
    attach_ready: bool = false,
    /// The swapchain that the visual still shows while `attach_pending`, which `swapchain`
    /// replaces; null if the visual shows nothing yet.
    previous: ?*dxgi.IDXGISwapChain3 = null,
    /// `previous` has the size and the alpha mode of `swapchain`, so it becomes `spare` once replaced.
    reuse_previous: bool = false,
    /// A swapchain like `swapchain` that no visual shows, for the next frame with a hook (see
    /// `detach`). Null until the second such frame, and after `trim()` or a reallocation. The GPU
    /// does not use its buffers.
    spare: ?*dxgi.IDXGISwapChain3 = null,
    /// The back buffers were resized since the last commit. The commit waits for the Present, so
    /// that it does not show what the host changed in the tree earlier than the frame.
    commit_pending: bool = false,
    /// The last commit failed. The next present tries again, even if it does not present this swapchain.
    retry_commit: bool = false,

    rtv_heap: *d3d12.ID3D12DescriptorHeap,
    rtv_start: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE,
    rtv_stride: u32,

    back_buffers: [max_buffers]?*d3d12.ID3D12Resource = @splat(null),
    states: [max_buffers]d3d12.D3D12_RESOURCE_STATES = @splat(d3d12.D3D12_RESOURCE_STATE_PRESENT),
    buffer_count: u32,
    back_buffer_index: u32 = 0,

    buffer_width: u32,
    buffer_height: u32,
    allow_tearing: bool,
    buffers_valid: bool = false,
    shrink_requested: bool = false,
    occluded: bool = false,

    pub fn create(
        device: *d3d12.ID3D12Device,
        factory4: *dxgi.IDXGIFactory4,
        cmd_queue: *d3d12.ID3D12CommandQueue,
        use_dcomp: bool,
        hwnd: win32.HWND,
        width: u32,
        height: u32,
        buffer_count: u32,
        allow_tearing: bool,
        is_opaque: bool,
        rtv_stride: u32,
        diag: *Diag,
    ) Error!SwapChain {
        const buf_w = if (use_dcomp) alignSwapChainBufferSize(width) else width;
        const buf_h = if (use_dcomp) alignSwapChainBufferSize(height) else height;
        const sc_flags: u32 = if (allow_tearing) dxgi.DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING else 0;

        var sc1: ?*dxgi.IDXGISwapChain1 = null;
        errdefer com.safeRelease(&sc1);

        if (use_dcomp) {
            const desc1 = dxgi.DXGI_SWAP_CHAIN_DESC1{
                .Width = buf_w,
                .Height = buf_h,
                .Format = dxgi.DXGI_FORMAT_B8G8R8A8_UNORM,
                .Stereo = 0,
                .SampleDesc = .{ .Count = 1, .Quality = 0 },
                .BufferUsage = dxgi.DXGI_USAGE_RENDER_TARGET_OUTPUT,
                .BufferCount = buffer_count,
                .Scaling = dxgi.DXGI_SCALING_STRETCH,
                .SwapEffect = swap_effect,
                .AlphaMode = alphaModeForOpaque(is_opaque),
                .Flags = sc_flags,
            };
            const hr = factory4.createSwapChainForComposition(@ptrCast(cmd_queue), &desc1, null, &sc1);
            if (win32.failed(hr) or sc1 == null) {
                diag.print("directx: CreateSwapChainForComposition failed (0x{x:0>8})", .{win32.hrHex(hr)});
                return win32.hrToError(hr);
            }
        } else {
            const desc1 = dxgi.DXGI_SWAP_CHAIN_DESC1{
                .Width = buf_w,
                .Height = buf_h,
                .Format = dxgi.DXGI_FORMAT_B8G8R8A8_UNORM,
                .Stereo = 0,
                .SampleDesc = .{ .Count = 1, .Quality = 0 },
                .BufferUsage = dxgi.DXGI_USAGE_RENDER_TARGET_OUTPUT,
                .BufferCount = buffer_count,
                .Scaling = dxgi.DXGI_SCALING_STRETCH,
                .SwapEffect = swap_effect,
                .AlphaMode = dxgi.DXGI_ALPHA_MODE_UNSPECIFIED,
                .Flags = sc_flags,
            };
            const hr = factory4.createSwapChainForHwnd(@ptrCast(cmd_queue), hwnd, &desc1, null, null, &sc1);
            if (win32.failed(hr) or sc1 == null) {
                diag.print("directx: CreateSwapChainForHwnd failed (0x{x:0>8})", .{win32.hrHex(hr)});
                return win32.hrToError(hr);
            }
            const mwa_hr = factory4.makeWindowAssociation(
                hwnd,
                dxgi.DXGI_MWA_NO_WINDOW_CHANGES | dxgi.DXGI_MWA_NO_ALT_ENTER,
            );
            if (win32.failed(mwa_hr)) {
                diag.print("directx: MakeWindowAssociation failed (0x{x:0>8})", .{win32.hrHex(mwa_hr)});
                return win32.hrToError(mwa_hr);
            }
        }

        const sc3 = com.queryInterface(dxgi.IDXGISwapChain3, sc1.?, &dxgi.IID_IDXGISwapChain3) orelse {
            diag.set("directx: IDXGISwapChain3 is not available");
            return error.Unsupported;
        };
        // IDXGISwapChain3 owns a reference now; drop sc1.
        _ = sc1.?.release();
        sc1 = null;
        errdefer _ = sc3.release();

        // Dedicated per-swapchain RTV descriptor heap.
        const rtv_heap_desc = d3d12.D3D12_DESCRIPTOR_HEAP_DESC{
            .Type = d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_RTV,
            .NumDescriptors = buffer_count,
            .Flags = d3d12.D3D12_DESCRIPTOR_HEAP_FLAG_NONE,
            .NodeMask = 0,
        };
        var rtv_heap_opt: ?*d3d12.ID3D12DescriptorHeap = null;
        const heap_hr = device.createDescriptorHeap(&rtv_heap_desc, &rtv_heap_opt);
        if (win32.failed(heap_hr) or rtv_heap_opt == null) {
            diag.print("directx: CreateDescriptorHeap(swapchain RTV) failed (0x{x:0>8})", .{win32.hrHex(heap_hr)});
            return win32.hrToError(heap_hr);
        }
        const rtv_heap = rtv_heap_opt.?;
        errdefer _ = rtv_heap.release();

        const rtv_start = rtv_heap.getCpuHandleStart();
        if (rtv_start.ptr == 0) {
            diag.set("directx: swapchain RTV heap start handle is 0");
            return error.Internal;
        }

        var self = SwapChain{
            .swapchain = sc3,
            .is_dcomp = use_dcomp,
            .is_opaque = if (use_dcomp) is_opaque else true,
            .attach_pending = use_dcomp,
            .rtv_heap = rtv_heap,
            .rtv_start = rtv_start,
            .rtv_stride = rtv_stride,
            .buffer_count = buffer_count,
            .buffer_width = buf_w,
            .buffer_height = buf_h,
            .allow_tearing = allow_tearing,
        };
        errdefer self.releaseBackBuffers();
        try self.createBackBufferRtvs(device, diag);

        self.back_buffer_index = sc3.getCurrentBackBufferIndex();
        self.buffers_valid = true;
        return self;
    }

    pub fn deinit(self: *SwapChain) void {
        self.releaseBackBuffers();
        _ = self.rtv_heap.release();
        _ = self.swapchain.release();
        com.safeRelease(&self.previous);
        self.releaseSpare();
    }

    pub fn releaseSpare(self: *SwapChain) void {
        com.safeRelease(&self.spare);
    }

    /// Reports whether this DComp swapchain needs to be recreated to match `target_opaque`.
    pub fn needsAlphaModeRecreate(self: *const SwapChain, target_opaque: bool) bool {
        return self.is_dcomp and self.is_opaque != target_opaque;
    }

    /// Recreates the DirectComposition DXGI swapchain with a new alpha mode (`DXGI_ALPHA_MODE_IGNORE`
    /// vs `DXGI_ALPHA_MODE_PREMULTIPLIED`) while keeping the existing `DCompTree` and all underlay
    /// child visuals intact. The visual keeps showing the current swapchain until the new one's
    /// first Present (see `commitComposition`). Caller MUST ensure GPU is completely idle beforehand.
    pub fn recreateForOpaque(
        self: *SwapChain,
        device: *d3d12.ID3D12Device,
        factory4: *dxgi.IDXGIFactory4,
        cmd_queue: *d3d12.ID3D12CommandQueue,
        width: u32,
        height: u32,
        target_opaque: bool,
        diag: *Diag,
    ) Error!void {
        const target = self.targetResizeDimensions(width, height);
        const new_sc3 = try self.createComposition(factory4, cmd_queue, target.w, target.h, target_opaque, diag);

        self.releaseBackBuffers();
        self.releaseSpare();
        self.replaceSwapChain(new_sc3, target_opaque);
        self.buffer_width = target.w;
        self.buffer_height = target.h;
        try self.useBackBuffers(device, diag);
        self.shrink_requested = false;
    }

    /// Makes a swapchain like the current one, but which the visual does not show, the one to draw
    /// to. The visual keeps showing the current one until `commitComposition`. The GPU may still use
    /// the current back buffers, which their swapchain keeps alive. If no other swapchain can be
    /// created, the current one stays in use, with valid buffers.
    pub fn detach(
        self: *SwapChain,
        device: *d3d12.ID3D12Device,
        factory4: *dxgi.IDXGIFactory4,
        cmd_queue: *d3d12.ID3D12CommandQueue,
        diag: *Diag,
    ) Error!void {
        const sc3 = self.spare orelse
            try self.createComposition(factory4, cmd_queue, self.buffer_width, self.buffer_height, self.is_opaque, diag);
        self.spare = null;
        self.releaseBackBuffers();
        self.replaceSwapChain(sc3, self.is_opaque);
        self.reuse_previous = true;
        try self.useBackBuffers(device, diag);
    }

    /// Gets the back buffers of a swapchain that `replaceSwapChain` has just set.
    fn useBackBuffers(self: *SwapChain, device: *d3d12.ID3D12Device, diag: *Diag) Error!void {
        errdefer self.releaseBackBuffers();
        try self.createBackBufferRtvs(device, diag);
        self.back_buffer_index = self.swapchain.getCurrentBackBufferIndex();
        self.buffers_valid = true;
    }

    fn createComposition(
        self: *const SwapChain,
        factory4: *dxgi.IDXGIFactory4,
        cmd_queue: *d3d12.ID3D12CommandQueue,
        width: u32,
        height: u32,
        is_opaque: bool,
        diag: *Diag,
    ) Error!*dxgi.IDXGISwapChain3 {
        const desc1 = dxgi.DXGI_SWAP_CHAIN_DESC1{
            .Width = width,
            .Height = height,
            .Format = dxgi.DXGI_FORMAT_B8G8R8A8_UNORM,
            .Stereo = 0,
            .SampleDesc = .{ .Count = 1, .Quality = 0 },
            .BufferUsage = dxgi.DXGI_USAGE_RENDER_TARGET_OUTPUT,
            .BufferCount = self.buffer_count,
            .Scaling = dxgi.DXGI_SCALING_STRETCH,
            .SwapEffect = swap_effect,
            .AlphaMode = alphaModeForOpaque(is_opaque),
            .Flags = if (self.allow_tearing) dxgi.DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING else 0,
        };
        var sc1: ?*dxgi.IDXGISwapChain1 = null;
        const hr = factory4.createSwapChainForComposition(@ptrCast(cmd_queue), &desc1, null, &sc1);
        if (win32.failed(hr) or sc1 == null) {
            diag.print("directx: CreateSwapChainForComposition(replacement) failed (0x{x:0>8})", .{win32.hrHex(hr)});
            return win32.hrToError(hr);
        }
        defer com.safeRelease(&sc1);

        return com.queryInterface(dxgi.IDXGISwapChain3, sc1.?, &dxgi.IID_IDXGISwapChain3) orelse {
            diag.set("directx: IDXGISwapChain3 is not available");
            return error.Unsupported;
        };
    }

    /// Makes `sc` the swapchain to draw to, taking ownership of it. The visual keeps showing the one
    /// it replaces until `commitComposition`.
    fn replaceSwapChain(self: *SwapChain, sc: *dxgi.IDXGISwapChain3, is_opaque: bool) void {
        if (self.attach_pending) {
            // The current swapchain was never shown. The visual still shows `previous`, if any.
            _ = self.swapchain.release();
        } else {
            self.previous = self.swapchain;
        }
        self.swapchain = sc;
        self.is_opaque = is_opaque;
        self.reuse_previous = false;
        self.attach_pending = true;
        self.attach_ready = false;
        self.commit_pending = false;
        // Whether the replaced swapchain was visible says nothing about the new one, whose first
        // Present must not be a mere test, as it is what makes the new one ready to bind.
        self.occluded = false;
    }

    /// Commits the DirectComposition tree after a Present, if the swapchain needs it: to show a new
    /// swapchain whose first frame was presented, or a resized one. For a new swapchain
    /// (`attach_ready`), the caller MUST wait for the GPU to finish the frame first; otherwise the
    /// compositor might show the visual before the frame is ready. After a failure, the next
    /// present tries again, and the error is returned only if `DCompTree.commitResult` does.
    pub fn commitComposition(self: *SwapChain, tree: *DCompTree, lock: *sync.Mutex, diag: *Diag) Error!void {
        self.retry_commit = false;
        if (self.attach_pending) {
            if (!self.attach_ready) return;
            self.attach_ready = false;
            lock.lock();
            const res = tree.bindSwapChain(self.swapchain, self.previous, diag);
            lock.unlock();
            res catch |err| {
                self.attach_ready = true;
                return self.commitFailed(tree, err);
            };
            tree.commit_failures = 0;
            self.attach_pending = false;
            self.commit_pending = false;
            if (self.reuse_previous) {
                self.reuse_previous = false;
                self.spare = self.previous;
                self.previous = null;
            }
            com.safeRelease(&self.previous);
        } else if (self.commit_pending) {
            lock.lock();
            const res = tree.commit(diag);
            lock.unlock();
            res catch |err| return self.commitFailed(tree, err);
            tree.commit_failures = 0;
            self.commit_pending = false;
        }
    }

    fn commitFailed(self: *SwapChain, tree: *DCompTree, err: Error) Error!void {
        self.retry_commit = true;
        return tree.commitResult(err);
    }

    /// Commits what the host's hooks changed in the tree, together with the swapchain's frame if that is
    /// ready to show, as `commitComposition` does. `presented` tells whether the caller has just
    /// presented a frame to the swapchain that the visual shows.
    pub fn commitWithHooks(self: *SwapChain, tree: *DCompTree, presented: bool, lock: *sync.Mutex, diag: *Diag) Error!void {
        if (self.attach_pending and self.attach_ready) return self.commitComposition(tree, lock, diag);
        self.commit_pending = true;
        self.retry_commit = false;
        lock.lock();
        const res = if (presented) tree.commitFrame(diag) else tree.commit(diag);
        lock.unlock();
        res catch |err| return self.commitFailed(tree, err);
        tree.commit_failures = 0;
        self.commit_pending = false;
    }

    /// Schedules an oversized DirectComposition swapchain to shrink back to the actual window
    /// dimensions on the next render frame (`trim()` never calls `ResizeBuffers` directly).
    pub fn requestShrinkIfOversized(self: *SwapChain, width: u32, height: u32) void {
        if (!self.is_dcomp or width == 0 or height == 0) return;
        if (self.buffer_width > width or self.buffer_height > height) {
            self.shrink_requested = true;
        }
    }

    /// Schedules a shrink when not in a live-resize drag and the DirectComposition back buffer
    /// exceeds the window size by more than a full 1024px alignment bucket.
    pub fn requestShrinkAfterNonLiveResize(self: *SwapChain, width: u32, height: u32) void {
        if (!self.is_dcomp or width == 0 or height == 0) return;
        if (self.buffer_width > alignSwapChainBufferSize(width) or
            self.buffer_height > alignSwapChainBufferSize(height))
        {
            self.shrink_requested = true;
        }
    }

    pub fn canReuseBuffers(self: *const SwapChain, width: u32, height: u32) bool {
        return self.buffers_valid and
            self.is_dcomp and
            !self.shrink_requested and
            width <= self.buffer_width and
            height <= self.buffer_height;
    }

    pub fn targetResizeDimensions(self: *const SwapChain, width: u32, height: u32) struct { w: u32, h: u32 } {
        if (self.is_dcomp and !self.shrink_requested) {
            return .{
                .w = alignSwapChainBufferSize(@max(width, self.buffer_width)),
                .h = alignSwapChainBufferSize(@max(height, self.buffer_height)),
            };
        }
        return .{ .w = width, .h = height };
    }

    /// Resizes swapchain back buffers. Caller MUST ensure GPU is completely idle beforehand.
    pub fn resize(
        self: *SwapChain,
        device: *d3d12.ID3D12Device,
        width: u32,
        height: u32,
        diag: *Diag,
    ) Error!void {
        self.releaseBackBuffers();
        errdefer self.releaseBackBuffers();
        // Neither the spare swapchain nor the shown one fits the new buffers.
        self.releaseSpare();
        self.reuse_previous = false;
        // The buffers have no frame until the next Present, so no other surface's may commit them.
        self.retry_commit = false;

        const target = self.targetResizeDimensions(width, height);
        const new_w = target.w;
        const new_h = target.h;
        const flags: u32 = if (self.allow_tearing) dxgi.DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING else 0;

        const hr = self.swapchain.resizeBuffers(
            self.buffer_count,
            new_w,
            new_h,
            dxgi.DXGI_FORMAT_B8G8R8A8_UNORM,
            flags,
        );
        if (win32.failed(hr)) {
            diag.print("directx: IDXGISwapChain::ResizeBuffers({d}x{d}) failed (0x{x:0>8})", .{
                new_w,
                new_h,
                win32.hrHex(hr),
            });
            return win32.hrToError(hr);
        }
        self.buffer_width = new_w;
        self.buffer_height = new_h;

        // The visual picks up the resized swapchain once it is presented.
        self.commit_pending = self.is_dcomp;

        try self.createBackBufferRtvs(device, diag);
        self.back_buffer_index = self.swapchain.getCurrentBackBufferIndex();
        self.buffers_valid = true;
        self.shrink_requested = false;
    }

    fn createBackBufferRtvs(self: *SwapChain, device: *d3d12.ID3D12Device, diag: *Diag) Error!void {
        var i: u32 = 0;
        while (i < self.buffer_count) : (i += 1) {
            var raw: ?*anyopaque = null;
            const hr = self.swapchain.getBuffer(i, &d3d12.IID_ID3D12Resource, &raw);
            if (win32.failed(hr) or raw == null) {
                diag.print("directx: IDXGISwapChain::GetBuffer({d}) failed (0x{x:0>8})", .{ i, win32.hrHex(hr) });
                return win32.hrToError(hr);
            }
            const res: *d3d12.ID3D12Resource = @ptrCast(@alignCast(raw.?));
            self.back_buffers[i] = res;
            self.states[i] = d3d12.D3D12_RESOURCE_STATE_PRESENT;
            const rtv_handle = self.rtv_start.offset(i, self.rtv_stride);
            device.createRenderTargetView(res, null, rtv_handle);
        }
    }

    pub fn releaseBackBuffers(self: *SwapChain) void {
        self.buffers_valid = false;
        for (&self.back_buffers, &self.states) |*slot, *st| {
            com.safeRelease(slot);
            st.* = d3d12.D3D12_RESOURCE_STATE_PRESENT;
        }
    }

    pub inline fn hasValidBackBuffer(self: *const SwapChain) bool {
        return self.buffers_valid and
            self.back_buffer_index < self.buffer_count and
            self.back_buffer_index < max_buffers;
    }

    pub inline fn currentResource(self: *const SwapChain) Error!*d3d12.ID3D12Resource {
        if (!self.hasValidBackBuffer()) {
            return error.SurfaceLost;
        }
        return self.back_buffers[self.back_buffer_index] orelse error.SurfaceLost;
    }

    pub inline fn currentRtvHandle(self: *const SwapChain) d3d12.D3D12_CPU_DESCRIPTOR_HANDLE {
        std.debug.assert(self.hasValidBackBuffer());
        return self.rtv_start.offset(self.back_buffer_index, self.rtv_stride);
    }

    pub inline fn currentState(self: *const SwapChain) d3d12.D3D12_RESOURCE_STATES {
        if (!self.hasValidBackBuffer()) return d3d12.D3D12_RESOURCE_STATE_PRESENT;
        return self.states[self.back_buffer_index];
    }

    pub inline fn setCurrentState(self: *SwapChain, state: d3d12.D3D12_RESOURCE_STATES) void {
        if (!self.hasValidBackBuffer()) return;
        self.states[self.back_buffer_index] = state;
    }

    /// Presents the swapchain; returns true if visible (not occluded).
    pub fn present(self: *SwapChain, wait_for_vsync: bool, diag: *Diag) Error!bool {
        self.attach_ready = false;
        if (!self.hasValidBackBuffer()) {
            diag.set("directx: IDXGISwapChain::Present called without valid back buffers");
            return error.SurfaceLost;
        }
        const Driver = struct {
            sc: *SwapChain,
            diag: *Diag,

            fn presentCall(d: @This(), sync_interval: u32, flags: u32) Error!policy.PresentStatus {
                const hr = d.sc.swapchain.present(sync_interval, flags);
                // Re-read the back buffer index after every Present, whatever it returned: a flip-model
                // swap chain may have rotated its buffers even when Present reports occlusion or failure,
                // and a stale index would make the next frame record into (and track the state of) the
                // wrong buffer. GetCurrentBackBufferIndex is a plain query valid on any live swap chain.
                d.sc.back_buffer_index = d.sc.swapchain.getCurrentBackBufferIndex();
                if (win32.failed(hr)) {
                    d.diag.print("directx: IDXGISwapChain::Present failed (0x{x:0>8})", .{win32.hrHex(hr)});
                    return win32.hrToError(hr);
                }
                return if (hr == win32.DXGI_STATUS_OCCLUDED) .occluded else .visible;
            }

            pub fn presentTest(d: @This()) Error!policy.PresentStatus {
                return d.presentCall(0, dxgi.DXGI_PRESENT_TEST);
            }

            pub fn presentReal(d: @This(), sync_interval: u32) Error!policy.PresentStatus {
                return d.presentCall(sync_interval, 0);
            }
        };
        return policy.executePresent(
            &self.occluded,
            self.attach_pending,
            &self.attach_ready,
            wait_for_vsync,
            Driver{ .sc = self, .diag = diag },
        );
    }

    /// Reports whether this swapchain's back buffers can still serve a screen image of `width x height`.
    pub inline fn isCompatibleWithSize(self: *const SwapChain, width: u32, height: u32) bool {
        return !policy.swapChainIncompatibleWithSize(self.is_dcomp, self.buffer_width, self.buffer_height, width, height);
    }

    /// Latches a non-device-lost Present failure on this swap chain: its back buffers are no longer
    /// trusted, so nothing records into them until `resize()` (ResizeBuffers) recreates them on the
    /// surface's next screen draw. The resource references are kept until that resize (or
    /// `deinit`) releases them after the GPU is idle, since already-executed work may still target
    /// them.
    pub fn invalidateBackBuffers(self: *SwapChain) void {
        self.buffers_valid = false;
    }
};

test "SwapChain buffers_valid guards reuse and currentResource" {
    var dummy_sc: dxgi.IDXGISwapChain3 = undefined;
    var dummy_heap: d3d12.ID3D12DescriptorHeap = undefined;
    var dummy_res: d3d12.ID3D12Resource = undefined;

    var sc = SwapChain{
        .swapchain = &dummy_sc,
        .is_dcomp = true,
        .rtv_heap = &dummy_heap,
        .rtv_start = .{ .ptr = 0 },
        .rtv_stride = 32,
        .buffer_count = 2,
        .buffer_width = 1024,
        .buffer_height = 1024,
        .allow_tearing = false,
        .buffers_valid = false,
    };

    // Invalid buffers must refuse reuse and return error.SurfaceLost / safe PRESENT state rather than UB.
    try std.testing.expect(!sc.hasValidBackBuffer());
    try std.testing.expect(!sc.canReuseBuffers(800, 600));
    try std.testing.expectError(error.SurfaceLost, sc.currentResource());
    try std.testing.expectEqual(d3d12.D3D12_RESOURCE_STATE_PRESENT, sc.currentState());
    sc.setCurrentState(d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET);
    try std.testing.expectEqual(d3d12.D3D12_RESOURCE_STATE_PRESENT, sc.states[0]);

    // Valid buffers with populated slot succeed; out-of-range index or null slot returns SurfaceLost / safe state.
    sc.back_buffers[0] = &dummy_res;
    sc.buffers_valid = true;
    try std.testing.expect(sc.hasValidBackBuffer());
    try std.testing.expect(sc.canReuseBuffers(800, 600));
    try std.testing.expect(!sc.canReuseBuffers(1025, 600));
    try std.testing.expectEqual(&dummy_res, try sc.currentResource());
    sc.setCurrentState(d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET);
    try std.testing.expectEqual(d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET, sc.currentState());

    sc.back_buffer_index = 1;
    try std.testing.expectError(error.SurfaceLost, sc.currentResource());
    sc.back_buffer_index = 2;
    try std.testing.expect(!sc.hasValidBackBuffer());
    try std.testing.expectError(error.SurfaceLost, sc.currentResource());
    try std.testing.expectEqual(d3d12.D3D12_RESOURCE_STATE_PRESENT, sc.currentState());
    sc.back_buffer_index = 99;
    try std.testing.expectEqual(d3d12.D3D12_RESOURCE_STATE_PRESENT, sc.currentState());
    sc.setCurrentState(d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET);
}

test "SwapChain invalidateBackBuffers forces recreation but keeps references until resize" {
    var dummy_sc: dxgi.IDXGISwapChain3 = undefined;
    var dummy_heap: d3d12.ID3D12DescriptorHeap = undefined;
    var dummy_res: d3d12.ID3D12Resource = undefined;

    var sc = SwapChain{
        .swapchain = &dummy_sc,
        .is_dcomp = true,
        .rtv_heap = &dummy_heap,
        .rtv_start = .{ .ptr = 0 },
        .rtv_stride = 32,
        .buffer_count = 2,
        .buffer_width = 1024,
        .buffer_height = 1024,
        .allow_tearing = false,
        .buffers_valid = true,
    };
    sc.back_buffers[0] = &dummy_res;
    sc.back_buffers[1] = &dummy_res;
    try std.testing.expect(sc.canReuseBuffers(800, 600));

    sc.invalidateBackBuffers();
    // No recording into the failed swap chain, and newScreenImage / the next screen draw must
    // take the ResizeBuffers path instead of reusing the buffers.
    try std.testing.expect(!sc.hasValidBackBuffer());
    try std.testing.expect(!sc.canReuseBuffers(800, 600));
    try std.testing.expectError(error.SurfaceLost, sc.currentResource());
    // References stay owned until resize()/deinit() release them after GPU idle.
    try std.testing.expectEqual(@as(?*d3d12.ID3D12Resource, &dummy_res), sc.back_buffers[0]);
    try std.testing.expectEqual(@as(?*d3d12.ID3D12Resource, &dummy_res), sc.back_buffers[1]);
}

test "SwapChain DirectComposition shrink scheduling, alpha mode, and target dimensions" {
    var dummy_sc: dxgi.IDXGISwapChain3 = undefined;
    var dummy_heap: d3d12.ID3D12DescriptorHeap = undefined;
    var dummy_res: d3d12.ID3D12Resource = undefined;

    try std.testing.expectEqual(dxgi.DXGI_ALPHA_MODE_IGNORE, alphaModeForOpaque(true));
    try std.testing.expectEqual(dxgi.DXGI_ALPHA_MODE_PREMULTIPLIED, alphaModeForOpaque(false));

    var sc = SwapChain{
        .swapchain = &dummy_sc,
        .is_dcomp = true,
        .is_opaque = true,
        .rtv_heap = &dummy_heap,
        .rtv_start = .{ .ptr = 0 },
        .rtv_stride = 32,
        .buffer_count = 2,
        .buffer_width = 3072,
        .buffer_height = 2048,
        .allow_tearing = false,
        .buffers_valid = true,
    };
    sc.back_buffers[0] = &dummy_res;

    try std.testing.expect(!sc.needsAlphaModeRecreate(true));
    try std.testing.expect(sc.needsAlphaModeRecreate(false));

    // Normal DComp resize without shrink_requested grows to 1024-aligned high-water mark.
    try std.testing.expect(sc.canReuseBuffers(800, 600));
    const grown = sc.targetResizeDimensions(3200, 600);
    try std.testing.expectEqual(@as(u32, 4096), grown.w);
    try std.testing.expectEqual(@as(u32, 2048), grown.h);

    // Non-live resize within the same 1024px bucket does not thrash.
    sc.requestShrinkAfterNonLiveResize(2500, 1500);
    try std.testing.expect(!sc.shrink_requested);

    // Non-live resize crossing a full 1024px bucket schedules shrink.
    sc.requestShrinkAfterNonLiveResize(800, 600);
    try std.testing.expect(sc.shrink_requested);
    try std.testing.expect(!sc.canReuseBuffers(800, 600));
    const shrunk = sc.targetResizeDimensions(800, 600);
    try std.testing.expectEqual(@as(u32, 800), shrunk.w);
    try std.testing.expectEqual(@as(u32, 600), shrunk.h);

    // trim() requestShrinkIfOversized shrinks even within a 1024px bucket (e.g. 1024 -> 800).
    sc.shrink_requested = false;
    sc.buffer_width = 1024;
    sc.buffer_height = 1024;
    sc.requestShrinkIfOversized(1024, 1024);
    try std.testing.expect(!sc.shrink_requested);
    sc.requestShrinkIfOversized(800, 600);
    try std.testing.expect(sc.shrink_requested);
    try std.testing.expect(!sc.canReuseBuffers(800, 600));

    // Plain HWND swapchain ignores DComp shrink scheduling and alpha mode toggles.
    sc.is_dcomp = false;
    try std.testing.expect(!sc.needsAlphaModeRecreate(false));
    sc.shrink_requested = false;
    sc.requestShrinkIfOversized(800, 600);
    try std.testing.expect(!sc.shrink_requested);
    try std.testing.expect(!sc.canReuseBuffers(800, 600));
    const hwnd_sz = sc.targetResizeDimensions(800, 600);
    try std.testing.expectEqual(@as(u32, 800), hwnd_sz.w);
    try std.testing.expectEqual(@as(u32, 600), hwnd_sz.h);
}

/// Fake COM objects that record, in order, what decides the contents of the window. A swapchain is
/// named by its index in `chains`.
const FakeComposition = struct {
    const max_events = 16;
    var events: [max_events][]const u8 = undefined;
    var event_count: usize = 0;
    var chains: [4]dxgi.IDXGISwapChain3 = undefined;
    var releases: [4]u32 = undefined;
    var present_hr: win32.HRESULT = win32.S_OK;
    var test_present_hr: ?win32.HRESULT = null;
    var last_sync_interval: win32.UINT = 0;
    var commit_hr: win32.HRESULT = win32.S_OK;

    var chain_vtbl: dxgi.IDXGISwapChain3.Vtbl = undefined;
    var visual_vtbl: dcomp.IDCompositionVisual.Vtbl = undefined;
    var device_vtbl: dcomp.IDCompositionDevice.Vtbl = undefined;
    var visual: dcomp.IDCompositionVisual = undefined;
    var device: dcomp.IDCompositionDevice = undefined;
    var target: dcomp.IDCompositionTarget = undefined;
    var heap: d3d12.ID3D12DescriptorHeap = undefined;
    var resource: d3d12.ID3D12Resource = undefined;

    fn record(event: []const u8) void {
        events[event_count] = event;
        event_count += 1;
    }

    fn indexOf(sc: *anyopaque) usize {
        for (&chains, 0..) |*c, i| {
            if (@as(*anyopaque, @ptrCast(c)) == sc) return i;
        }
        unreachable;
    }

    fn release(sc: *dxgi.IDXGISwapChain3) callconv(.winapi) u32 {
        releases[indexOf(sc)] += 1;
        return 0;
    }

    fn present(sc: *dxgi.IDXGISwapChain3, sync_interval: win32.UINT, flags: win32.UINT) callconv(.winapi) win32.HRESULT {
        const is_test = flags & dxgi.DXGI_PRESENT_TEST != 0;
        if (!is_test) last_sync_interval = sync_interval;
        record(if (is_test) ([_][]const u8{ "test 0", "test 1", "test 2", "test 3" })[indexOf(sc)] else ([_][]const u8{ "present 0", "present 1", "present 2", "present 3" })[indexOf(sc)]);
        return if (is_test) (test_present_hr orelse present_hr) else present_hr;
    }

    fn currentIndex(_: *dxgi.IDXGISwapChain3) callconv(.winapi) win32.UINT {
        return 0;
    }

    fn setContent(_: *dcomp.IDCompositionVisual, content: ?*anyopaque) callconv(.winapi) win32.HRESULT {
        record(if (content) |c| ([_][]const u8{ "content 0", "content 1", "content 2", "content 3" })[indexOf(c)] else "content null");
        return win32.S_OK;
    }

    fn commit(_: *dcomp.IDCompositionDevice) callconv(.winapi) win32.HRESULT {
        record("commit");
        committed_at = now;
        if (interval != 0) {
            compose();
            if (!frame_pending) due = firstFrame();
        }
        frame_pending = true;
        return commit_hr;
    }

    // The compositor's time, in microseconds. If `interval` is not 0, it makes its frames only at
    // multiples of that, and all of them if `steady` is set. Otherwise it does not tell.
    var now: i64 = 0;
    var interval: i64 = 0;
    var steady = false;
    /// How much later than a frame is made its time is.
    var ahead: i64 = 0;
    /// How long before a frame is made a commit must be for the frame to have it.
    var cutoff: i64 = 0;
    /// When the next frame for the commits is made. It might not have the last one yet.
    var due: i64 = 0;
    var frame_time: i64 = 0;
    var frame_pending = false;
    var committed_at: i64 = 0;

    fn compose() void {
        while (frame_pending and now >= due) {
            frame_time = @max(frame_time, due + ahead);
            frame_pending = firstFrame() > due;
            due = firstFrame();
        }
        if (steady) frame_time = @max(frame_time, @divTrunc(now, interval) * interval + ahead);
    }

    /// When the compositor makes the first frame that has the last commit.
    fn firstFrame() i64 {
        return (@divTrunc(committed_at + cutoff, interval) + 1) * interval;
    }

    fn getFrameStatistics(_: *dcomp.IDCompositionDevice, stats: *dcomp.DCOMPOSITION_FRAME_STATISTICS) callconv(.winapi) win32.HRESULT {
        if (interval == 0) return win32.E_FAIL;
        compose();
        stats.lastFrameTime = frame_time;
        stats.currentTime = now;
        stats.timeFrequency = std.time.us_per_s;
        return win32.S_OK;
    }

    fn waitForCommitCompletion(_: *dcomp.IDCompositionDevice) callconv(.winapi) win32.HRESULT {
        record("wait");
        if (frame_pending) now = @max(now, firstFrame());
        compose();
        return win32.S_OK;
    }

    fn nowNs() u64 {
        return @intCast(now * std.time.ns_per_us);
    }

    fn sleep() void {
        now += std.time.us_per_ms;
    }

    fn tree() DCompTree {
        event_count = 0;
        releases = @splat(0);
        present_hr = win32.S_OK;
        test_present_hr = null;
        last_sync_interval = 0;
        commit_hr = win32.S_OK;
        chain_vtbl.Release = release;
        chain_vtbl.Present = present;
        chain_vtbl.GetCurrentBackBufferIndex = currentIndex;
        visual_vtbl.SetContent = setContent;
        device_vtbl.Commit = commit;
        device_vtbl.GetFrameStatistics = getFrameStatistics;
        device_vtbl.WaitForCommitCompletion = waitForCommitCompletion;
        interval = 0;
        chains = @splat(.{ .vtbl = &chain_vtbl });
        visual = .{ .vtbl = &visual_vtbl };
        device = .{ .vtbl = &device_vtbl };
        return .{ .device = &device, .target = &target, .root_visual = &visual, .swapchain_visual = &visual };
    }

    /// A swapchain as `SwapChain.create` returns it: with back buffers, and not in the tree.
    fn swapChain() SwapChain {
        return .{
            .swapchain = &chains[0],
            .is_dcomp = true,
            .attach_pending = true,
            .rtv_heap = &heap,
            .rtv_start = .{ .ptr = 0 },
            .rtv_stride = 32,
            .back_buffers = @splat(&resource),
            .buffer_count = 2,
            .buffer_width = 1024,
            .buffer_height = 1024,
            .allow_tearing = false,
            .buffers_valid = true,
        };
    }

    /// What the backend does for a surface at the end of a frame, without the wait for the GPU.
    fn frame(sc: *SwapChain, t: *DCompTree) Error!void {
        var lock: sync.Mutex = .{};
        var diag = Diag.none();
        _ = sc.present(true, &diag) catch |err| {
            try sc.commitComposition(t, &lock, &diag);
            return err;
        };
        try sc.commitComposition(t, &lock, &diag);
    }

    fn expectEvents(want: []const []const u8) !void {
        defer event_count = 0;
        try std.testing.expectEqual(want.len, event_count);
        for (want, events[0..event_count]) |w, got| try std.testing.expectEqualStrings(w, got);
    }
};

test "SwapChain is bound to the visual only after its first Present" {
    const f = FakeComposition;
    var tree = f.tree();
    var sc = f.swapChain();

    try f.frame(&sc, &tree);
    try f.expectEvents(&.{ "present 0", "content 0", "commit" });
    try f.frame(&sc, &tree);
    try f.expectEvents(&.{"present 0"});

    // The visual keeps the replaced swapchain, which must stay alive, until the new one's Present.
    sc.replaceSwapChain(&f.chains[1], false);
    try std.testing.expect(!sc.is_opaque);
    try f.expectEvents(&.{});
    try std.testing.expectEqual(@as(u32, 0), f.releases[0]);

    // A swapchain replaced before its first Present was never shown; the shown one outlives it.
    sc.replaceSwapChain(&f.chains[2], true);
    try std.testing.expectEqual([4]u32{ 0, 1, 0, 0 }, f.releases);

    try f.frame(&sc, &tree);
    try f.expectEvents(&.{ "present 2", "content 2", "commit" });
    try std.testing.expectEqual([4]u32{ 1, 1, 0, 0 }, f.releases);
}

test "SwapChain failed bind restores the shown swapchain and is retried" {
    const f = FakeComposition;
    var tree = f.tree();
    var sc = f.swapChain();
    try f.frame(&sc, &tree);
    sc.replaceSwapChain(&f.chains[1], false);
    f.event_count = 0;

    f.commit_hr = win32.E_FAIL;
    try f.frame(&sc, &tree); // Only the third failure in a row is reported.
    try f.expectEvents(&.{ "present 1", "content 1", "commit", "content 0" });
    try std.testing.expectEqual(@as(u32, 0), f.releases[0]);

    f.commit_hr = win32.S_OK;
    try f.frame(&sc, &tree);
    try f.expectEvents(&.{ "present 1", "content 1", "commit" });
    try std.testing.expectEqual(@as(u32, 1), f.releases[0]);
}

test "SwapChain is not bound without a presented frame" {
    const f = FakeComposition;
    var tree = f.tree();
    var sc = f.swapChain();

    // A failed Present, even after one whose frame was not bound, leaves nothing to show.
    var diag = Diag.none();
    _ = try sc.present(true, &diag);
    f.present_hr = win32.E_FAIL;
    try std.testing.expect(std.meta.isError(f.frame(&sc, &tree)));
    try f.expectEvents(&.{ "present 0", "present 0" });

    // While occluded, a Present is only a test. A replacement starts with a real one all the same.
    f.present_hr = win32.DXGI_STATUS_OCCLUDED;
    try f.frame(&sc, &tree);
    try f.frame(&sc, &tree);
    try f.expectEvents(&.{ "present 0", "content 0", "commit", "test 0" });
    sc.replaceSwapChain(&f.chains[1], false);
    try f.frame(&sc, &tree);
    try f.expectEvents(&.{ "present 1", "content 1", "commit" });

    // A failed bind while occluded must not be retried by a test.
    f.present_hr = win32.DXGI_STATUS_OCCLUDED;
    sc.replaceSwapChain(&f.chains[2], false);
    f.commit_hr = win32.E_FAIL;
    try f.frame(&sc, &tree);
    f.event_count = 0;
    f.commit_hr = win32.S_OK;
    try f.frame(&sc, &tree);
    try f.expectEvents(&.{"test 2"});
}

test "failed commits are reported from the third in a row on, and a lost device at once" {
    const f = FakeComposition;
    var tree = f.tree();
    var sc = f.swapChain();
    var lock: sync.Mutex = .{};
    var diag = Diag.none();

    // The kinds of commits share the count: of a new swapchain, with hooks, and after a resize.
    f.commit_hr = win32.E_FAIL;
    try f.frame(&sc, &tree);
    try std.testing.expect(sc.retry_commit and sc.attach_ready);
    try sc.commitWithHooks(&tree, false, &lock, &diag);
    try std.testing.expect(std.meta.isError(sc.commitComposition(&tree, &lock, &diag)));
    try std.testing.expect(std.meta.isError(sc.commitWithHooks(&tree, false, &lock, &diag)));
    f.commit_hr = win32.S_OK;
    try sc.commitComposition(&tree, &lock, &diag);
    try std.testing.expect(!sc.retry_commit and !sc.attach_pending);

    // Success starts the count again, whichever commit it is.
    for ([_]bool{ false, true, false }) |hooked| {
        f.event_count = 0;
        f.commit_hr = win32.E_FAIL;
        try sc.commitWithHooks(&tree, true, &lock, &diag);
        try std.testing.expect(sc.retry_commit and sc.commit_pending);
        try sc.commitComposition(&tree, &lock, &diag);
        try std.testing.expect(sc.retry_commit and sc.commit_pending);
        try std.testing.expect(std.meta.isError(sc.commitComposition(&tree, &lock, &diag)));
        f.commit_hr = win32.S_OK;
        if (hooked) try sc.commitWithHooks(&tree, false, &lock, &diag) else try sc.commitComposition(&tree, &lock, &diag);
        try std.testing.expect(!sc.retry_commit and !sc.commit_pending);
    }

    f.commit_hr = win32.E_FAIL;
    try sc.commitWithHooks(&tree, false, &lock, &diag);
    f.commit_hr = win32.DXGI_ERROR_DEVICE_REMOVED;
    try std.testing.expectError(error.DeviceLost, sc.commitWithHooks(&tree, false, &lock, &diag));
}

/// Frames with hooks and a compositor that makes its frames at multiples of an interval.
const SlowComposition = struct {
    const f = FakeComposition;
    const ms = std.time.us_per_ms;

    tree: DCompTree,

    /// The compositor's frames have a time that is `ahead` of when they are made, and it also makes
    /// frames for other windows if `steady` is set.
    fn init(ahead: i64, steady: bool) SlowComposition {
        const tree = f.tree();
        DCompTree.test_now = f.nowNs;
        DCompTree.test_sleep = f.sleep;
        f.ahead = ahead;
        f.cutoff = 5 * ms;
        f.steady = steady;
        f.now = 10001 * ms;
        f.frame_time = 10000 * ms;
        f.committed_at = 10000 * ms;
        f.frame_pending = false;
        f.due = 0;
        return .{ .tree = tree };
    }

    fn deinit(_: *SlowComposition) void {
        DCompTree.test_now = null;
        DCompTree.test_sleep = null;
    }

    const Result = struct {
        /// How many frames waited longer than `run` was told, and than 90 ms.
        long: usize = 0,
        gave_up: usize = 0,
        /// The last frame that was treated as stalled.
        last_stalled: usize = 0,
        /// `long` and `gave_up` up to the first frame that gave up.
        first_long: usize = 0,
        first_gave_up: usize = 0,
    };

    /// Does what the backend does for the frames with hooks, whose starts are `gap` apart: it looks for a
    /// stall when it draws, waits when it presents, and commits after `work` of the hooks.
    fn run(self: *SlowComposition, interval: i64, total: i64, gap: i64, work: i64, long: i64) !Result {
        const t = &self.tree;
        var r: Result = .{};
        var diag = Diag.none();
        f.interval = interval;
        f.due = @min(f.due, f.firstFrame());
        const end = f.now + total;
        var i: usize = 0;
        var given_up = false;
        while (f.now < end) : (i += 1) {
            const start = f.now;
            f.event_count = 0;
            if (t.compositorStalled()) {
                r.last_stalled = i;
            } else if (t.stalled) {
                // The frame goes to the other swapchain, which the compositor must not show any more.
                try std.testing.expect(!f.frame_pending);
            }
            _ = t.waitForCommit();
            if (t.stalled) try f.expectEvents(&.{});
            const waited = f.now - start;
            if (waited > long) r.long += 1;
            if (waited > 90 * ms) r.gave_up += 1;
            if (t.stalled and !given_up) {
                given_up = true;
                r.first_long = r.long;
                r.first_gave_up = r.gave_up;
            }
            f.now += work;
            try t.commitFrame(&diag);
            f.now = @max(f.now, start + gap);
        }
        return r;
    }
};

// While the compositor makes only a few frames per second, as in a disconnected remote session, the frames
// must not wait for each.
test "a slow compositor is waited for once" {
    const ms = SlowComposition.ms;
    for ([_]i64{ 120 * ms, 150 * ms, 200 * ms, 260 * ms, 10000 * ms }) |interval| {
        for ([_]i64{ 0, 16 * ms, 31 * ms, 42 * ms }) |ahead| {
            for ([_]i64{ 4 * ms, 16 * ms, 40 * ms, 55 * ms, 67 * ms, 100 * ms, 500 * ms }) |gap| {
                for ([_]bool{ false, true }) |steady| {
                    errdefer std.debug.print("every {d} us, {d} us ahead, hooks every {d} us, steady {}\n", .{ interval, ahead, gap, steady });
                    var s = SlowComposition.init(ahead, steady);
                    defer s.deinit();
                    // A compositor that is nearly prompt may have the frames wait for what is left until
                    // its next frame.
                    const r = try s.run(interval, 6000 * ms, gap, 0, @max(200 * ms - interval, 0) + 5 * ms);
                    try std.testing.expect(r.gave_up <= 1);
                    try std.testing.expect(r.long <= 1);
                }
            }
        }
    }
}

// Once the compositor is prompt again, the frames must not be treated as stalled, however far apart they
// are, whether or not other windows have the compositor make frames, and even if the compositor's frames
// have the time at which the display shows them, a frame of the display later.
test "a compositor that is prompt again is waited for" {
    const ms = SlowComposition.ms;
    for ([_]i64{ 7 * ms, 16 * ms, 31 * ms, 42 * ms }) |interval| {
        for ([_]i64{ 0, @divTrunc(interval, 2), interval }) |ahead| {
            for ([_]i64{ 4 * ms, 16 * ms, 40 * ms, 55 * ms, 67 * ms, 100 * ms, 500 * ms }) |gap| {
                for ([_]bool{ false, true }) |steady| {
                    errdefer std.debug.print("every {d} us, {d} us ahead, hooks every {d} us, steady {}\n", .{ interval, ahead, gap, steady });
                    var s = SlowComposition.init(ahead, steady);
                    defer s.deinit();
                    _ = try s.run(100000 * ms, 1000 * ms, gap, 0, 0);
                    s.tree.stalled = true;
                    const r = try s.run(interval, 3000 * ms, gap, 0, interval + 10 * ms);
                    try std.testing.expectEqual(@as(usize, 0), r.long);
                    // The first frames cannot know yet, up to one that is after the compositor's second
                    // frame.
                    try std.testing.expect(r.last_stalled <= @as(usize, @intCast(@divTrunc(2 * interval, gap))) + 2);
                    if (gap <= 16 * ms) try std.testing.expect(!s.tree.stalled);
                }
            }
        }
    }
}

// If a frame's hooks take long, the compositor may make its frame between the wait and the commit. An app
// that draws at the pace of the display has it there each time, and only the commit sees it then.
test "work between the wait and the commit does not hide the compositor's frames" {
    const f = FakeComposition;
    const ms = SlowComposition.ms;
    for ([_]i64{ 2 * ms, 8 * ms, 12 * ms }) |work| {
        for ([_]i64{ 16 * ms, 31 * ms }) |interval| {
            for ([_]i64{ 0, @divTrunc(interval, 2), interval }) |ahead| {
                for ([_]i64{ interval, @divTrunc(interval, 2) }) |gap| {
                    if (gap <= work) continue;
                    var phase: i64 = 0;
                    while (phase < interval) : (phase += ms) {
                        errdefer std.debug.print("{d} us of work, every {d} us, {d} us ahead, hooks every {d} us, phase {d}\n", .{ work, interval, ahead, gap, phase });
                        var s = SlowComposition.init(ahead, false);
                        defer s.deinit();
                        _ = try s.run(100000 * ms, 1000 * ms, gap, work, 0);
                        s.tree.stalled = true;
                        f.now = (@divTrunc(f.now, interval) + 1) * interval + phase;
                        const r = try s.run(interval, 2000 * ms, gap, work, interval + 10 * ms);
                        try std.testing.expectEqual(@as(usize, 0), r.long);
                        try std.testing.expect(r.last_stalled <= @as(usize, @intCast(@divTrunc(2 * interval, gap))) + 2);
                    }
                }
            }
        }
        // It must not end the stall of a slow compositor either.
        for ([_]i64{ 120 * ms, 150 * ms, 200 * ms, 260 * ms }) |interval| {
            for ([_]i64{ 0, 16 * ms, 31 * ms, 42 * ms }) |ahead| {
                for ([_]i64{ 4 * ms, 16 * ms, 31 * ms, 40 * ms, 55 * ms, 67 * ms, 100 * ms }) |hooks| {
                    const gap = @max(hooks, work);
                    var phase: i64 = 0;
                    while (phase < interval) : (phase += 10 * ms) {
                        errdefer std.debug.print("{d} us of work, every {d} us, {d} us ahead, hooks every {d} us, phase {d}\n", .{ work, interval, ahead, gap, phase });
                        var s = SlowComposition.init(ahead, false);
                        defer s.deinit();
                        f.now = (@divTrunc(f.now, interval) + 1) * interval + phase;
                        const r = try s.run(interval, 4000 * ms, gap, work, @max(200 * ms - interval, 0) + 5 * ms);
                        if (!s.tree.stalled and r.first_long == 0) continue; // It never gave up.
                        try std.testing.expectEqual(r.first_gave_up, r.gave_up);
                        try std.testing.expectEqual(r.first_long, r.long);
                    }
                }
            }
        }
    }
}

test "SwapChain resize is committed after the Present" {
    const f = FakeComposition;
    var tree = f.tree();
    var sc = f.swapChain();
    try f.frame(&sc, &tree);
    f.event_count = 0;

    sc.commit_pending = true; // as resize() leaves it
    f.commit_hr = win32.E_FAIL;
    try f.frame(&sc, &tree);
    try f.expectEvents(&.{ "present 0", "commit" });

    f.commit_hr = win32.S_OK;
    try f.frame(&sc, &tree);
    try f.frame(&sc, &tree);
    try f.expectEvents(&.{ "present 0", "commit", "present 0" });
}

test "B2: SwapChain.present presents recovery frame immediately after DXGI_PRESENT_TEST un-occlusion" {
    const f = FakeComposition;
    var tree = f.tree();
    var sc = f.swapChain();
    var diag = Diag.none();

    // First present binds the swapchain and transitions to occluded.
    f.present_hr = win32.DXGI_STATUS_OCCLUDED;
    try f.frame(&sc, &tree);
    try std.testing.expect(sc.occluded);
    try f.expectEvents(&.{ "present 0", "content 0", "commit" });

    // While still occluded, only DXGI_PRESENT_TEST runs.
    try std.testing.expect(!try sc.present(true, &diag));
    try std.testing.expect(sc.occluded);
    try f.expectEvents(&.{"test 0"});

    // On un-occlusion, DXGI_PRESENT_TEST returns S_OK and present() immediately issues
    // the real Present(1, 0) so the recovery frame is not swallowed.
    f.present_hr = win32.S_OK;
    try std.testing.expect(try sc.present(true, &diag));
    try std.testing.expect(!sc.occluded);
    try std.testing.expectEqual(@as(win32.UINT, 1), f.last_sync_interval);
    try f.expectEvents(&.{ "test 0", "present 0" });

    // If the real Present races back to occluded after DXGI_PRESENT_TEST succeeded,
    // occluded is latched again and false is returned.
    sc.occluded = true;
    f.test_present_hr = win32.S_OK;
    f.present_hr = win32.DXGI_STATUS_OCCLUDED;
    try std.testing.expect(!try sc.present(false, &diag));
    try std.testing.expect(sc.occluded);
    try std.testing.expectEqual(@as(win32.UINT, 0), f.last_sync_interval);
    try f.expectEvents(&.{ "test 0", "present 0" });
}

test "B4: SwapChain.isCompatibleWithSize distinguishes HWND exact size from DComp high-water mark" {
    var dummy_sc: dxgi.IDXGISwapChain3 = undefined;
    var dummy_heap: d3d12.ID3D12DescriptorHeap = undefined;

    var sc = SwapChain{
        .swapchain = &dummy_sc,
        .is_dcomp = false,
        .rtv_heap = &dummy_heap,
        .rtv_start = .{ .ptr = 0 },
        .rtv_stride = 32,
        .buffer_count = 2,
        .buffer_width = 1280,
        .buffer_height = 720,
        .allow_tearing = false,
        .buffers_valid = true,
    };
    try std.testing.expect(sc.isCompatibleWithSize(1280, 720));
    try std.testing.expect(!sc.isCompatibleWithSize(800, 600));

    sc.is_dcomp = true;
    try std.testing.expect(sc.isCompatibleWithSize(800, 600));
    try std.testing.expect(!sc.isCompatibleWithSize(1281, 720));
    try std.testing.expect(!sc.isCompatibleWithSize(800, 721));
}

test "O6: swapchain uses DXGI_SWAP_EFFECT_FLIP_DISCARD" {
    try std.testing.expectEqual(dxgi.DXGI_SWAP_EFFECT_FLIP_DISCARD, swap_effect);
}

/// A fake DirectComposition tree for the underlay visuals and their backgrounds. It keeps what the
/// tree would show: the root's children from the bottom to the top, and each visual's offset,
/// clip, transform and content.
const FakeUnderlays = struct {
    const max_visuals = 12;
    const max_chains = 6;
    const root_index = 0;
    const swapchain_index = 1;

    const Op = enum {
        create_visual,
        set_offset_x,
        set_offset_y,
        set_transform,
        set_interpolation,
        set_border,
        set_clip,
        clear_clip,
        set_content,
        add_visual,
        remove_visual,
    };

    const Visual = struct {
        com: dcomp.IDCompositionVisual,
        live: bool = false,
        releases: u32 = 0,
        offset_x: f32 = 0,
        offset_y: f32 = 0,
        clip: ?dcomp.D2D_RECT_F = null,
        transform: ?dcomp.D2D_MATRIX_3X2_F = null,
        interpolation: ?u32 = null,
        border: ?u32 = null,
        content: ?*anyopaque = null,
    };

    var visual_vtbl: dcomp.IDCompositionVisual.Vtbl = undefined;
    var device_vtbl: dcomp.IDCompositionDevice.Vtbl = undefined;
    var target_vtbl: dcomp.IDCompositionTarget.Vtbl = undefined;
    var chain_vtbl: dxgi.IDXGISwapChain1.Vtbl = undefined;
    var device: dcomp.IDCompositionDevice = undefined;
    var target: dcomp.IDCompositionTarget = undefined;
    var visuals: [max_visuals]Visual = undefined;
    var chains: [max_chains]dxgi.IDXGISwapChain1 = undefined;

    /// The root's children, from the bottom to the top.
    var children: [max_visuals]usize = undefined;
    var child_count: usize = 0;

    var chain_releases: [max_chains]u32 = undefined;
    /// How many commits had succeeded when each swapchain was released.
    var chain_released_after: [max_chains]u32 = undefined;
    var commits: u32 = 0;
    var commit_hr: win32.HRESULT = win32.S_OK;
    /// The call that fails, for all visuals or for one.
    var fail_op: ?Op = null;
    var fail_visual: ?usize = null;
    var created: u32 = 0;

    fn indexOf(v: *dcomp.IDCompositionVisual) usize {
        for (&visuals, 0..) |*fake, i| {
            if (&fake.com == v) return i;
        }
        unreachable;
    }

    fn chainIndex(sc: *anyopaque) usize {
        for (&chains, 0..) |*c, i| {
            if (@as(*anyopaque, @ptrCast(c)) == sc) return i;
        }
        unreachable;
    }

    fn result(op: Op, v: *dcomp.IDCompositionVisual) win32.HRESULT {
        if (fail_op != op) return win32.S_OK;
        if (fail_visual) |i| if (i != indexOf(v)) return win32.S_OK;
        return win32.E_FAIL;
    }

    fn visualRelease(v: *dcomp.IDCompositionVisual) callconv(.winapi) u32 {
        const fake = &visuals[indexOf(v)];
        fake.releases += 1;
        fake.live = false;
        return 0;
    }

    fn setOffsetX(v: *dcomp.IDCompositionVisual, x: f32) callconv(.winapi) win32.HRESULT {
        const hr = result(.set_offset_x, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].offset_x = x;
        return hr;
    }

    fn setOffsetY(v: *dcomp.IDCompositionVisual, y: f32) callconv(.winapi) win32.HRESULT {
        const hr = result(.set_offset_y, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].offset_y = y;
        return hr;
    }

    fn setTransform(v: *dcomp.IDCompositionVisual, m: *const dcomp.D2D_MATRIX_3X2_F) callconv(.winapi) win32.HRESULT {
        const hr = result(.set_transform, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].transform = m.*;
        return hr;
    }

    fn setInterpolation(v: *dcomp.IDCompositionVisual, mode: u32) callconv(.winapi) win32.HRESULT {
        const hr = result(.set_interpolation, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].interpolation = mode;
        return hr;
    }

    fn setBorder(v: *dcomp.IDCompositionVisual, mode: u32) callconv(.winapi) win32.HRESULT {
        const hr = result(.set_border, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].border = mode;
        return hr;
    }

    fn setClip(v: *dcomp.IDCompositionVisual, rect: *const dcomp.D2D_RECT_F) callconv(.winapi) win32.HRESULT {
        const hr = result(.set_clip, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].clip = rect.*;
        return hr;
    }

    fn setClipObject(v: *dcomp.IDCompositionVisual, clip: ?*anyopaque) callconv(.winapi) win32.HRESULT {
        std.debug.assert(clip == null);
        const hr = result(.clear_clip, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].clip = null;
        return hr;
    }

    fn setContent(v: *dcomp.IDCompositionVisual, content: ?*anyopaque) callconv(.winapi) win32.HRESULT {
        const hr = result(.set_content, v);
        if (win32.succeeded(hr)) visuals[indexOf(v)].content = content;
        return hr;
    }

    fn childPos(i: usize) ?usize {
        return std.mem.indexOfScalar(usize, children[0..child_count], i);
    }

    fn addVisual(parent: *dcomp.IDCompositionVisual, child: *dcomp.IDCompositionVisual, above: win32.BOOL, reference: ?*dcomp.IDCompositionVisual) callconv(.winapi) win32.HRESULT {
        std.debug.assert(indexOf(parent) == root_index);
        const hr = result(.add_visual, child);
        if (win32.failed(hr)) return hr;
        const i = indexOf(child);
        if (childPos(i) != null) return win32.E_INVALIDARG;
        var at: usize = if (above != 0) child_count else 0;
        if (reference) |r| {
            const pos = childPos(indexOf(r)) orelse return win32.E_INVALIDARG;
            at = if (above != 0) pos + 1 else pos;
        }
        std.mem.copyBackwards(usize, children[at + 1 .. child_count + 1], children[at..child_count]);
        children[at] = i;
        child_count += 1;
        return win32.S_OK;
    }

    fn removeVisual(parent: *dcomp.IDCompositionVisual, child: *dcomp.IDCompositionVisual) callconv(.winapi) win32.HRESULT {
        std.debug.assert(indexOf(parent) == root_index);
        const hr = result(.remove_visual, child);
        if (win32.failed(hr)) return hr;
        const pos = childPos(indexOf(child)) orelse return win32.E_INVALIDARG;
        std.mem.copyForwards(usize, children[pos .. child_count - 1], children[pos + 1 .. child_count]);
        child_count -= 1;
        return win32.S_OK;
    }

    fn removeAllVisuals(parent: *dcomp.IDCompositionVisual) callconv(.winapi) win32.HRESULT {
        std.debug.assert(indexOf(parent) == root_index);
        child_count = 0;
        return win32.S_OK;
    }

    fn createVisual(_: *dcomp.IDCompositionDevice, out: *?*dcomp.IDCompositionVisual) callconv(.winapi) win32.HRESULT {
        if (fail_op == .create_visual) return win32.E_FAIL;
        // The lowest free one, as an allocator may give the address of a released visual again.
        for (visuals[swapchain_index + 1 ..]) |*fake| {
            if (fake.live) continue;
            fake.* = .{ .com = .{ .vtbl = &visual_vtbl }, .live = true };
            created += 1;
            out.* = &fake.com;
            return win32.S_OK;
        }
        unreachable;
    }

    fn commit(_: *dcomp.IDCompositionDevice) callconv(.winapi) win32.HRESULT {
        if (win32.succeeded(commit_hr)) commits += 1;
        return commit_hr;
    }

    /// The compositor does not tell of its frames.
    fn getFrameStatistics(_: *dcomp.IDCompositionDevice, _: *dcomp.DCOMPOSITION_FRAME_STATISTICS) callconv(.winapi) win32.HRESULT {
        return win32.E_FAIL;
    }

    fn deviceRelease(_: *dcomp.IDCompositionDevice) callconv(.winapi) u32 {
        return 0;
    }

    fn setRoot(_: *dcomp.IDCompositionTarget, _: ?*dcomp.IDCompositionVisual) callconv(.winapi) win32.HRESULT {
        return win32.S_OK;
    }

    fn targetRelease(_: *dcomp.IDCompositionTarget) callconv(.winapi) u32 {
        return 0;
    }

    fn chainRelease(sc: *dxgi.IDXGISwapChain1) callconv(.winapi) u32 {
        const i = chainIndex(sc);
        chain_releases[i] += 1;
        chain_released_after[i] = commits;
        return 0;
    }

    /// A tree with its swapchain visual, and nothing else.
    fn tree() DCompTree {
        visual_vtbl.Release = visualRelease;
        visual_vtbl.SetOffsetX = setOffsetX;
        visual_vtbl.SetOffsetY = setOffsetY;
        visual_vtbl.SetTransform = setTransform;
        visual_vtbl.SetBitmapInterpolationMode = setInterpolation;
        visual_vtbl.SetBorderMode = setBorder;
        visual_vtbl.SetClip = setClip;
        visual_vtbl.SetClip_Object = setClipObject;
        visual_vtbl.SetContent = setContent;
        visual_vtbl.AddVisual = addVisual;
        visual_vtbl.RemoveVisual = removeVisual;
        visual_vtbl.RemoveAllVisuals = removeAllVisuals;
        device_vtbl.CreateVisual = createVisual;
        device_vtbl.Commit = commit;
        device_vtbl.GetFrameStatistics = getFrameStatistics;
        device_vtbl.Release = deviceRelease;
        target_vtbl.SetRoot = setRoot;
        target_vtbl.Release = targetRelease;
        chain_vtbl.Release = chainRelease;
        device = .{ .vtbl = &device_vtbl };
        target = .{ .vtbl = &target_vtbl };
        visuals = @splat(.{ .com = .{ .vtbl = &visual_vtbl } });
        visuals[root_index].live = true;
        visuals[swapchain_index].live = true;
        chains = @splat(.{ .vtbl = &chain_vtbl });
        children[0] = swapchain_index;
        child_count = 1;
        chain_releases = @splat(0);
        chain_released_after = @splat(0);
        commits = 0;
        commit_hr = win32.S_OK;
        fail_op = null;
        fail_visual = null;
        created = 0;
        return .{
            .device = &device,
            .target = &target,
            .root_visual = &visuals[root_index].com,
            .swapchain_visual = &visuals[swapchain_index].com,
        };
    }

    fn failing(op: Op, visual: ?*dcomp.IDCompositionVisual) void {
        fail_op = op;
        fail_visual = if (visual) |v| indexOf(v) else null;
    }

    fn failNothing() void {
        fail_op = null;
        fail_visual = null;
    }

    fn state(v: *dcomp.IDCompositionVisual) *Visual {
        return &visuals[indexOf(v)];
    }

    fn expectChildren(want: []const *dcomp.IDCompositionVisual) !void {
        try std.testing.expectEqual(want.len, child_count);
        for (want, children[0..child_count]) |w, got| try std.testing.expectEqual(indexOf(w), got);
    }

    /// What a visual with no bounds has: no offset and no clip.
    fn expectHost(v: *dcomp.IDCompositionVisual, x: f32, y: f32, clip: ?dcomp.D2D_RECT_F) !void {
        try std.testing.expectEqual([2]f32{ x, y }, [2]f32{ state(v).offset_x, state(v).offset_y });
        try std.testing.expectEqual(clip, state(v).clip);
    }

    /// The background covers `x, y, w, h` of the surface, or nothing if `w` is 0.
    fn expectBackground(bg: *dcomp.IDCompositionVisual, x: f32, y: f32, w: f32, h: f32) !void {
        const side: f32 = if (w == 0) 0 else 1;
        const matrix: dcomp.D2D_MATRIX_3X2_F = if (w == 0) .identity else .{ .m11 = w, .m12 = 0, .m21 = 0, .m22 = h, .m31 = x, .m32 = y };
        try std.testing.expectEqual(@as(?dcomp.D2D_MATRIX_3X2_F, matrix), state(bg).transform);
        try std.testing.expectEqual(@as(?dcomp.D2D_RECT_F, .{ .left = 0, .top = 0, .right = side, .bottom = side }), state(bg).clip);
    }

    fn attach(t: *DCompTree, visual: *dcomp.IDCompositionVisual, chain: usize, rgb: u32) Error!void {
        var diag = Diag.none();
        const gen = t.findUnderlay(@intFromPtr(visual)).?.gen;
        try t.attachUnderlayBackground(std.testing.allocator, @intFromPtr(visual), gen, &chains[chain], rgb, false, &diag);
    }

    fn bounds(t: *DCompTree, visual: *dcomp.IDCompositionVisual, r: [4]i32, clip: [4]i32, visible: bool) Error!void {
        var diag = Diag.none();
        try t.setUnderlayVisualBounds(@intFromPtr(visual), r[0], r[1], r[2], r[3], clip[0], clip[1], clip[2], clip[3], visible, &diag);
    }
};

test "an underlay's background is directly below it, and follows its bounds" {
    const f = FakeUnderlays;
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var tree = f.tree();
    defer tree.deinit(gpa);
    const sc_visual = tree.swapchain_visual;

    const first = try tree.createUnderlayVisual(gpa, &diag);
    const second = try tree.createUnderlayVisual(gpa, &diag);
    try f.expectChildren(&.{ first, second, sc_visual });
    try std.testing.expectEqual(@as(u64, 1), tree.findUnderlay(@intFromPtr(first)).?.gen);
    try std.testing.expectEqual(@as(u64, 2), tree.findUnderlay(@intFromPtr(second)).?.gen);

    // A background set before any bounds shows nowhere.
    try f.attach(&tree, second, 0, 0x112233);
    const e1 = tree.findUnderlay(@intFromPtr(second)).?;
    const bg1 = e1.bg_visual.?;
    try f.expectChildren(&.{ first, bg1, second, sc_visual });
    try std.testing.expectEqual(@as(?u32, dcomp.DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR), f.state(bg1).interpolation);
    try std.testing.expectEqual(@as(?u32, dcomp.DCOMPOSITION_BORDER_MODE_HARD), f.state(bg1).border);
    try std.testing.expectEqual(@as(?*anyopaque, @ptrCast(&f.chains[0])), f.state(bg1).content);
    try f.expectBackground(bg1, 0, 0, 0, 0);
    try std.testing.expect(e1.has_bg and !e1.bg_dirty);
    try std.testing.expectEqual(@as(u32, 0x112233), e1.bg_rgb);
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain1, &f.chains[0]), e1.bg_swapchain);

    // The bounds move both, to the same pixels.
    try f.bounds(&tree, second, .{ 100, 50, 800, 600 }, .{ 50, 100, 500, 400 }, true);
    try f.expectHost(second, 100, 50, .{ .left = 0, .top = 50, .right = 450, .bottom = 450 });
    try f.expectBackground(bg1, 100, 100, 450, 400);
    try f.bounds(&tree, second, .{ 10, 20, 30, 40 }, .{ 0, 0, 0, 0 }, true);
    try f.expectHost(second, 10, 20, .{ .left = 0, .top = 0, .right = 30, .bottom = 40 });
    try f.expectBackground(bg1, 10, 20, 30, 40);

    // A background set after the bounds is there at once.
    try f.bounds(&tree, first, .{ 1, 2, 3, 4 }, .{ 0, 0, 0, 0 }, true);
    try f.attach(&tree, first, 1, 0x445566);
    const bg0 = tree.findUnderlay(@intFromPtr(first)).?.bg_visual.?;
    try f.expectChildren(&.{ bg0, first, bg1, second, sc_visual });
    try f.expectBackground(bg0, 1, 2, 3, 4);

    // Hidden, or clipped away: both show nothing.
    try f.bounds(&tree, second, .{ 10, 20, 30, 40 }, .{ 0, 0, 0, 0 }, false);
    try f.expectHost(second, 10, 20, .{ .left = 0, .top = 0, .right = 0, .bottom = 0 });
    try f.expectBackground(bg1, 0, 0, 0, 0);
    try f.bounds(&tree, second, .{ 10, 20, 30, 40 }, .{ 500, 500, 10, 10 }, true);
    try f.expectHost(second, 10, 20, .{ .left = 0, .top = 0, .right = 0, .bottom = 0 });
    try f.expectBackground(bg1, 0, 0, 0, 0);
    try f.expectBackground(bg0, 1, 2, 3, 4);
}

test "a replaced or removed background swapchain is released only after a commit that succeeded" {
    const f = FakeUnderlays;
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var tree = f.tree();
    defer tree.deinit(gpa);

    const first = try tree.createUnderlayVisual(gpa, &diag);
    try f.attach(&tree, first, 0, 0x112233);
    const entry = tree.findUnderlay(@intFromPtr(first)).?;
    const bg = entry.bg_visual.?;
    try tree.commit(&diag);

    // Another color is another swapchain in the same visual.
    try tree.attachUnderlayBackground(gpa, @intFromPtr(first), entry.gen, &f.chains[1], 0x445566, true, &diag);
    try std.testing.expectEqual(bg, entry.bg_visual.?);
    try std.testing.expectEqual(@as(u32, 2), f.created); // the underlay and one background; none for the color
    try std.testing.expectEqual(@as(?*anyopaque, @ptrCast(&f.chains[1])), f.state(bg).content);
    try std.testing.expectEqual(@as(u32, 0x445566), entry.bg_rgb);
    try std.testing.expect(entry.bg_dirty); // its Present told of an occluded window
    try std.testing.expectEqual([_]u32{ 0, 0, 0, 0, 0, 0 }, f.chain_releases);

    // The compositor still shows the first one while commits fail.
    f.commit_hr = win32.E_FAIL;
    try std.testing.expectError(error.Internal, tree.commit(&diag));
    try f.attach(&tree, first, 2, 0x778899);
    try std.testing.expect(!entry.bg_dirty);
    try std.testing.expectError(error.Internal, tree.commit(&diag));
    try std.testing.expectEqual([_]u32{ 0, 0, 0, 0, 0, 0 }, f.chain_releases);
    try std.testing.expectEqual(@as(usize, 2), tree.retired_bg.items.len);

    // The host's held commits do not count either.
    tree.hold_host_commits = true;
    f.commit_hr = win32.S_OK;
    try tree.commitForHost(&diag);
    try std.testing.expectEqual([_]u32{ 0, 0, 0, 0, 0, 0 }, f.chain_releases);

    try tree.commit(&diag);
    try std.testing.expectEqual([_]u32{ 1, 1, 0, 0, 0, 0 }, f.chain_releases);
    try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);

    // Without a color: the visual goes at once, the swapchain with the commit.
    try tree.removeUnderlayBackground(@intFromPtr(first), &diag);
    try f.expectChildren(&.{ first, tree.swapchain_visual });
    try std.testing.expectEqual(@as(u32, 1), f.state(bg).releases);
    try std.testing.expectEqual(@as(?*anyopaque, null), f.state(bg).content);
    try std.testing.expect(!entry.has_bg and entry.bg_visual == null and entry.bg_swapchain == null);
    try std.testing.expectEqual(@as(u32, 0), f.chain_releases[2]);
    // Again, it does nothing.
    try tree.removeUnderlayBackground(@intFromPtr(first), &diag);
    try std.testing.expectEqual(@as(usize, 1), tree.retired_bg.items.len);
    try tree.commitFrame(&diag);
    try std.testing.expectEqual([_]u32{ 1, 1, 1, 0, 0, 0 }, f.chain_releases);

    // A visual removed with its background.
    try f.attach(&tree, first, 3, 0xaabbcc);
    const bg2 = entry.bg_visual.?;
    tree.removeUnderlayVisual(@intFromPtr(first));
    try f.expectChildren(&.{tree.swapchain_visual});
    try std.testing.expectEqual(@as(u32, 1), f.state(first).releases);
    try std.testing.expect(!f.state(bg2).live);
    try std.testing.expectEqual(@as(usize, 0), tree.underlay_visuals.items.len);
    try std.testing.expectEqual(@as(u32, 0), f.chain_releases[3]);
    try tree.commit(&diag);
    try std.testing.expectEqual([_]u32{ 1, 1, 1, 1, 0, 0 }, f.chain_releases);
}

test "a background that cannot be removed stays the tree's" {
    const f = FakeUnderlays;
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var tree = f.tree();
    defer tree.deinit(gpa);

    const first = try tree.createUnderlayVisual(gpa, &diag);
    try f.attach(&tree, first, 0, 0x112233);
    const entry = tree.findUnderlay(@intFromPtr(first)).?;
    const bg = entry.bg_visual.?;

    f.failing(.remove_visual, bg);
    try std.testing.expectError(error.Internal, tree.removeUnderlayBackground(@intFromPtr(first), &diag));
    try f.expectChildren(&.{ bg, first, tree.swapchain_visual });
    try std.testing.expect(f.state(bg).live);
    try std.testing.expectEqual(@as(?*anyopaque, @ptrCast(&f.chains[0])), f.state(bg).content);
    try std.testing.expect(entry.has_bg and entry.bg_visual == bg and entry.bg_swapchain == &f.chains[0]);
    try std.testing.expectEqual(@as(u32, 0x112233), entry.bg_rgb);
    try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);

    f.failNothing();
    try tree.removeUnderlayBackground(@intFromPtr(first), &diag);
    try std.testing.expect(!entry.has_bg);
}

test "a background that cannot be shown leaves the tree as it was, and the swapchain the caller's" {
    const f = FakeUnderlays;
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var tree = f.tree();
    defer tree.deinit(gpa);

    const first = try tree.createUnderlayVisual(gpa, &diag);
    try f.bounds(&tree, first, .{ 1, 2, 3, 4 }, .{ 0, 0, 0, 0 }, true);
    const entry = tree.findUnderlay(@intFromPtr(first)).?;

    // The first one: its visual is dropped again.
    for ([_]f.Op{ .create_visual, .set_interpolation, .set_border, .set_content, .set_transform, .set_clip, .add_visual }) |op| {
        const before = f.created;
        // The host's own visual is not what fails.
        f.fail_op = op;
        f.fail_visual = 3;
        if (op == .create_visual) f.fail_visual = null;
        try std.testing.expectError(error.Internal, f.attach(&tree, first, 0, 0x112233));
        f.failNothing();
        try f.expectChildren(&.{ first, tree.swapchain_visual });
        try std.testing.expect(!entry.has_bg and entry.bg_visual == null and entry.bg_swapchain == null);
        if (op != .create_visual) {
            try std.testing.expectEqual(before + 1, f.created);
            try std.testing.expect(!f.visuals[3].live);
            try std.testing.expectEqual(@as(u32, 1), f.visuals[3].releases);
            try std.testing.expectEqual(@as(?*anyopaque, null), f.visuals[3].content);
        }
        try std.testing.expectEqual(@as(u32, 0), f.chain_releases[0]);
        try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);
    }

    // Another color: the visual keeps the one it has.
    try f.attach(&tree, first, 0, 0x112233);
    const bg = entry.bg_visual.?;
    f.failing(.set_content, bg);
    try std.testing.expectError(error.Internal, f.attach(&tree, first, 1, 0x445566));
    f.failNothing();
    try std.testing.expectEqual(@as(?*anyopaque, @ptrCast(&f.chains[0])), f.state(bg).content);
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain1, &f.chains[0]), entry.bg_swapchain);
    try std.testing.expectEqual(@as(u32, 0x112233), entry.bg_rgb);
    try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);
    try std.testing.expectEqual([_]u32{ 0, 0, 0, 0, 0, 0 }, f.chain_releases);

    // No memory to keep a replaced swapchain until the commit: nothing is replaced.
    var failing_allocator = std.testing.FailingAllocator.init(gpa, .{ .fail_index = 0 });
    tree.retired_bg.clearAndFree(gpa);
    try std.testing.expectError(error.OutOfMemory, tree.attachUnderlayBackground(failing_allocator.allocator(), @intFromPtr(first), entry.gen, &f.chains[1], 0x445566, false, &diag));
    try std.testing.expectEqual(@as(?*anyopaque, @ptrCast(&f.chains[0])), f.state(bg).content);
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain1, &f.chains[0]), entry.bg_swapchain);
    // What takes a swapchain out of the tree needs none: the room is there since it came in.
    try f.attach(&tree, first, 1, 0x445566);
    try std.testing.expect(tree.retired_bg.capacity - tree.retired_bg.items.len >= 1);
    tree.removeUnderlayVisual(@intFromPtr(first));
    try std.testing.expectEqual(@as(usize, 2), tree.retired_bg.items.len);
}

test "bounds that fail halfway leave the underlay and its background where they were" {
    const f = FakeUnderlays;
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var tree = f.tree();
    defer tree.deinit(gpa);

    const first = try tree.createUnderlayVisual(gpa, &diag);
    const entry = tree.findUnderlay(@intFromPtr(first)).?;

    // A visual that never had bounds goes back to no offset and no clip.
    for ([_]f.Op{ .set_offset_x, .set_offset_y, .set_clip }) |op| {
        f.failing(op, first);
        try std.testing.expectError(error.Internal, f.bounds(&tree, first, .{ 10, 20, 30, 40 }, .{ 0, 0, 0, 0 }, true));
        f.failNothing();
        try f.expectHost(first, 0, 0, null);
        try std.testing.expect(!entry.has_bounds);
    }

    try f.attach(&tree, first, 0, 0x112233);
    const bg = entry.bg_visual.?;
    for ([_]f.Op{ .set_transform, .set_clip }) |op| {
        f.failing(op, bg);
        try std.testing.expectError(error.Internal, f.bounds(&tree, first, .{ 10, 20, 30, 40 }, .{ 0, 0, 0, 0 }, true));
        f.failNothing();
        try f.expectHost(first, 0, 0, null);
        try f.expectBackground(bg, 0, 0, 0, 0);
        try std.testing.expect(!entry.has_bounds);
    }

    // One that had bounds goes back to them.
    try f.bounds(&tree, first, .{ 100, 50, 800, 600 }, .{ 50, 100, 500, 400 }, true);
    const fails = [_]struct { op: f.Op, bg: bool }{
        .{ .op = .set_offset_x, .bg = false },
        .{ .op = .set_offset_y, .bg = false },
        .{ .op = .set_clip, .bg = false },
        .{ .op = .set_transform, .bg = true },
        .{ .op = .set_clip, .bg = true },
    };
    for (fails) |fail| {
        f.failing(fail.op, if (fail.bg) bg else first);
        try std.testing.expectError(error.Internal, f.bounds(&tree, first, .{ 10, 20, 30, 40 }, .{ 0, 0, 0, 0 }, false));
        f.failNothing();
        try f.expectHost(first, 100, 50, .{ .left = 0, .top = 50, .right = 450, .bottom = 450 });
        try f.expectBackground(bg, 100, 100, 450, 400);
        try std.testing.expect(entry.has_bounds and entry.visible);
        try std.testing.expectEqual([4]i64{ 100, 50, 800, 600 }, [4]i64{ entry.bx, entry.by, entry.bw, entry.bh });
        try std.testing.expectEqual([4]i64{ 50, 100, 500, 400 }, [4]i64{ entry.cx, entry.cy, entry.cw, entry.ch });
    }
}

test "an address that is not an underlay visual of the tree is refused before it is used" {
    const f = FakeUnderlays;
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var tree = f.tree();
    defer tree.deinit(gpa);

    const first = try tree.createUnderlayVisual(gpa, &diag);
    try f.attach(&tree, first, 0, 0x112233);
    const addr = @intFromPtr(first);
    const gen = tree.findUnderlay(addr).?.gen;

    // Misaligned ones, the tree's own visuals, and a background's visual.
    const bg_addr = @intFromPtr(tree.findUnderlay(addr).?.bg_visual.?);
    for ([_]usize{ 1, 0x1001, addr + 1, addr - 1, std.math.maxInt(usize), @intFromPtr(tree.root_visual), @intFromPtr(tree.swapchain_visual), bg_addr }) |bad| {
        try std.testing.expect(!tree.hasUnderlayVisual(bad));
        try std.testing.expectError(error.UnknownHandle, tree.setUnderlayVisualBounds(bad, 0, 0, 1, 1, 0, 0, 0, 0, true, &diag));
        try std.testing.expectError(error.UnknownHandle, tree.removeUnderlayBackground(bad, &diag));
        try std.testing.expectError(error.UnknownHandle, tree.attachUnderlayBackground(gpa, bad, gen, &f.chains[1], 0, false, &diag));
        tree.removeUnderlayVisual(bad);
    }
    try std.testing.expect(tree.hasUnderlayVisual(addr));
    try std.testing.expectEqual(@as(usize, 1), tree.underlay_visuals.items.len);
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain1, &f.chains[0]), tree.findUnderlay(addr).?.bg_swapchain);
    try std.testing.expectEqual([_]u32{ 0, 0, 0, 0, 0, 0 }, f.chain_releases);

    // The same address is another visual once the first one is removed.
    tree.removeUnderlayVisual(addr);
    try std.testing.expectError(error.UnknownHandle, tree.attachUnderlayBackground(gpa, addr, gen, &f.chains[1], 0, false, &diag));
    const second = try tree.createUnderlayVisual(gpa, &diag);
    try std.testing.expectEqual(addr, @intFromPtr(second));
    try std.testing.expectError(error.UnknownHandle, tree.attachUnderlayBackground(gpa, addr, gen, &f.chains[1], 0, false, &diag));
    try std.testing.expect(!tree.findUnderlay(addr).?.has_bg);
    try std.testing.expectEqual(@as(u32, 0), f.chain_releases[1]);
    try tree.attachUnderlayBackground(gpa, addr, tree.findUnderlay(addr).?.gen, &f.chains[1], 0, false, &diag);
}

test "DCompTree.deinit releases the background swapchains after its commit" {
    const f = FakeUnderlays;
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var tree = f.tree();

    const first = try tree.createUnderlayVisual(gpa, &diag);
    const second = try tree.createUnderlayVisual(gpa, &diag);
    try f.attach(&tree, first, 0, 0x112233);
    try f.attach(&tree, first, 1, 0x445566); // 0 waits for a commit
    try f.attach(&tree, second, 2, 0x778899);
    const bg0 = tree.findUnderlay(@intFromPtr(first)).?.bg_visual.?;
    const bg1 = tree.findUnderlay(@intFromPtr(second)).?.bg_visual.?;
    try std.testing.expectEqual(@as(u32, 0), f.commits);

    tree.deinit(gpa);
    try std.testing.expectEqual(@as(u32, 1), f.commits);
    try std.testing.expectEqual([_]u32{ 1, 1, 1, 0, 0, 0 }, f.chain_releases);
    try std.testing.expectEqual([_]u32{ 1, 1, 1, 0, 0, 0 }, f.chain_released_after);
    for ([_]*dcomp.IDCompositionVisual{ first, second, bg0, bg1 }) |v| {
        try std.testing.expectEqual(@as(u32, 1), f.state(v).releases);
    }
    try std.testing.expectEqual(@as(?*anyopaque, null), f.state(bg0).content);
    try std.testing.expectEqual(@as(?*anyopaque, null), f.state(bg1).content);
}
