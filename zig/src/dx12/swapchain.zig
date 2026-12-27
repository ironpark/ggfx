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
///                            ├── underlay_visual[0..N]  (inserted BELOW swapchain_visual)
///                            └── swapchain_visual       (content = IDXGISwapChain3)
///
/// All mutating methods and `commit` MUST be serialized by the caller (under `surfaces_lock`).
pub const DCompTree = struct {
    device: *dcomp.IDCompositionDevice,
    target: *dcomp.IDCompositionTarget,
    root_visual: *dcomp.IDCompositionVisual,
    swapchain_visual: *dcomp.IDCompositionVisual,
    underlay_visuals: std.ArrayList(*dcomp.IDCompositionVisual) = .empty,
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
        for (self.underlay_visuals.items) |vis| {
            _ = vis.release();
        }
        self.underlay_visuals.deinit(gpa);
        _ = self.target.setRoot(null);
        _ = self.device.commit();
        _ = self.swapchain_visual.release();
        _ = self.root_visual.release();
        _ = self.target.release();
        _ = self.device.release();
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
        self.underlay_visuals.appendAssumeCapacity(vis);
        return vis;
    }

    pub fn hasUnderlayVisual(self: *const DCompTree, visual: *dcomp.IDCompositionVisual) bool {
        for (self.underlay_visuals.items) |v| {
            if (v == visual) return true;
        }
        return false;
    }

    pub fn setUnderlayVisualBounds(
        self: *DCompTree,
        visual: *dcomp.IDCompositionVisual,
        bx: i32,
        by: i32,
        bw: i32,
        bh: i32,
        cx: i32,
        cy: i32,
        cw: i32,
        ch: i32,
        visible: bool,
        diag: *Diag,
    ) Error!void {
        if (!self.hasUnderlayVisual(visual)) {
            diag.set("directx: unknown DirectComposition underlay visual");
            return error.UnknownHandle;
        }
        const ox: f32 = @floatFromInt(bx);
        const oy: f32 = @floatFromInt(by);
        const ox_hr = visual.setOffsetX(ox);
        if (win32.failed(ox_hr)) {
            diag.print("directx: IDCompositionVisual::SetOffsetX failed (0x{x:0>8})", .{win32.hrHex(ox_hr)});
            return win32.hrToError(ox_hr);
        }
        const oy_hr = visual.setOffsetY(oy);
        if (win32.failed(oy_hr)) {
            diag.print("directx: IDCompositionVisual::SetOffsetY failed (0x{x:0>8})", .{win32.hrHex(oy_hr)});
            return win32.hrToError(oy_hr);
        }
        const clip = dcomp.computeUnderlayLocalClip(bx, by, bw, bh, cx, cy, cw, ch, visible);
        const cl_hr = visual.setClipRect(&clip);
        if (win32.failed(cl_hr)) {
            diag.print("directx: IDCompositionVisual::SetClip failed (0x{x:0>8})", .{win32.hrHex(cl_hr)});
            return win32.hrToError(cl_hr);
        }
    }

    pub fn removeUnderlayVisual(self: *DCompTree, visual: *dcomp.IDCompositionVisual) void {
        for (self.underlay_visuals.items, 0..) |v, idx| {
            if (v == visual) {
                _ = self.underlay_visuals.swapRemove(idx);
                _ = self.root_visual.removeVisual(visual);
                _ = visual.release();
                return;
            }
        }
    }

    /// Commits for the host, unless its commits are held back.
    pub fn commitForHost(self: *DCompTree, diag: *Diag) Error!void {
        if (self.hold_host_commits) return;
        try self.commit(diag);
    }

    pub fn commit(self: *DCompTree, diag: *Diag) Error!void {
        self.hold_host_commits = false;
        const com_hr = self.device.commit();
        if (win32.failed(com_hr)) {
            diag.print("directx: IDCompositionDevice::Commit failed (0x{x:0>8})", .{win32.hrHex(com_hr)});
            return win32.hrToError(com_hr);
        }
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
