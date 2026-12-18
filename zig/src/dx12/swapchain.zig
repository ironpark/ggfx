const std = @import("std");
const errors = @import("../errors.zig");
const sync = @import("../sync.zig");
const win32 = @import("win32.zig");
const com = @import("com.zig");
const dxgi = @import("dxgi.zig");
const d3d12 = @import("d3d12.zig");
const dcomp = @import("dcomp.zig");
const descriptors = @import("descriptors.zig");

const Allocator = std.mem.Allocator;
const Error = errors.Error;
const Diag = errors.Diag;
const max_buffers = descriptors.max_frames_in_flight;

pub const dcomp_buffer_align: u32 = 1024;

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
        const cnt_hr = self.swapchain_visual.setContent(@ptrCast(sc));
        if (win32.failed(cnt_hr)) {
            diag.print("directx: IDCompositionVisual::SetContent failed (0x{x:0>8})", .{win32.hrHex(cnt_hr)});
            return win32.hrToError(cnt_hr);
        }
        self.commit(diag) catch |err| {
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

    pub fn commit(self: *DCompTree, diag: *Diag) Error!void {
        const com_hr = self.device.commit();
        if (win32.failed(com_hr)) {
            diag.print("directx: IDCompositionDevice::Commit failed (0x{x:0>8})", .{win32.hrHex(com_hr)});
            return win32.hrToError(com_hr);
        }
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
        .SwapEffect = dxgi.DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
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
        dcomp_tree: ?*DCompTree,
        dcomp_lock: *sync.Mutex,
        hwnd: win32.HWND,
        width: u32,
        height: u32,
        buffer_count: u32,
        allow_tearing: bool,
        is_opaque: bool,
        rtv_stride: u32,
        diag: *Diag,
    ) Error!SwapChain {
        const use_dcomp = dcomp_tree != null;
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
                .SwapEffect = dxgi.DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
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
                .SwapEffect = dxgi.DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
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

        if (dcomp_tree) |tree| {
            dcomp_lock.lock();
            const bind_res = tree.bindSwapChain(sc3, null, diag);
            dcomp_lock.unlock();
            try bind_res;
        }

        self.back_buffer_index = sc3.getCurrentBackBufferIndex();
        self.buffers_valid = true;
        return self;
    }

    pub fn deinit(self: *SwapChain) void {
        self.releaseBackBuffers();
        _ = self.rtv_heap.release();
        _ = self.swapchain.release();
    }

    /// Reports whether this DComp swapchain needs to be recreated to match `target_opaque`.
    pub fn needsAlphaModeRecreate(self: *const SwapChain, target_opaque: bool) bool {
        return self.is_dcomp and self.is_opaque != target_opaque;
    }

    /// Recreates the DirectComposition DXGI swapchain with a new alpha mode (`DXGI_ALPHA_MODE_IGNORE`
    /// vs `DXGI_ALPHA_MODE_PREMULTIPLIED`) while keeping the existing `DCompTree` and all underlay
    /// child visuals intact. Caller MUST ensure GPU is completely idle beforehand.
    pub fn recreateForOpaque(
        self: *SwapChain,
        device: *d3d12.ID3D12Device,
        factory4: *dxgi.IDXGIFactory4,
        cmd_queue: *d3d12.ID3D12CommandQueue,
        dcomp_tree: *DCompTree,
        dcomp_lock: *sync.Mutex,
        width: u32,
        height: u32,
        target_opaque: bool,
        diag: *Diag,
    ) Error!void {
        const target = self.targetResizeDimensions(width, height);
        const new_w = target.w;
        const new_h = target.h;
        const sc_flags: u32 = if (self.allow_tearing) dxgi.DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING else 0;

        const desc1 = dxgi.DXGI_SWAP_CHAIN_DESC1{
            .Width = new_w,
            .Height = new_h,
            .Format = dxgi.DXGI_FORMAT_B8G8R8A8_UNORM,
            .Stereo = 0,
            .SampleDesc = .{ .Count = 1, .Quality = 0 },
            .BufferUsage = dxgi.DXGI_USAGE_RENDER_TARGET_OUTPUT,
            .BufferCount = self.buffer_count,
            .Scaling = dxgi.DXGI_SCALING_STRETCH,
            .SwapEffect = dxgi.DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
            .AlphaMode = alphaModeForOpaque(target_opaque),
            .Flags = sc_flags,
        };
        var sc1: ?*dxgi.IDXGISwapChain1 = null;
        const hr = factory4.createSwapChainForComposition(@ptrCast(cmd_queue), &desc1, null, &sc1);
        if (win32.failed(hr) or sc1 == null) {
            diag.print("directx: CreateSwapChainForComposition(alpha_mode) failed (0x{x:0>8})", .{win32.hrHex(hr)});
            return win32.hrToError(hr);
        }
        errdefer com.safeRelease(&sc1);

        const new_sc3 = com.queryInterface(dxgi.IDXGISwapChain3, sc1.?, &dxgi.IID_IDXGISwapChain3) orelse {
            diag.set("directx: IDXGISwapChain3 is not available");
            return error.Unsupported;
        };
        _ = sc1.?.release();
        sc1 = null;
        // `new_sc3` is owned locally until it is stored in `self.swapchain`; after that the
        // SwapChain owns it (deinit releases it), so the errdefer must not release it again.
        var new_sc3_owned_locally = true;
        errdefer if (new_sc3_owned_locally) {
            _ = new_sc3.release();
        };

        // Bind new swapchain to the existing swapchain visual and commit before releasing the old
        // swapchain so transient creation/bind errors leave the previous swapchain intact.
        dcomp_lock.lock();
        const bind_res = dcomp_tree.bindSwapChain(new_sc3, self.swapchain, diag);
        dcomp_lock.unlock();
        try bind_res;

        self.releaseBackBuffers();
        const old_sc3 = self.swapchain;
        self.swapchain = new_sc3;
        new_sc3_owned_locally = false;
        _ = old_sc3.release();
        self.buffer_width = new_w;
        self.buffer_height = new_h;
        self.is_opaque = target_opaque;
        self.occluded = false;

        errdefer self.releaseBackBuffers();
        try self.createBackBufferRtvs(device, diag);
        self.back_buffer_index = self.swapchain.getCurrentBackBufferIndex();
        self.buffers_valid = true;
        self.shrink_requested = false;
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
        dcomp_tree: ?*DCompTree,
        dcomp_lock: *sync.Mutex,
        width: u32,
        height: u32,
        diag: *Diag,
    ) Error!void {
        self.releaseBackBuffers();
        errdefer self.releaseBackBuffers();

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

        if (dcomp_tree) |tree| {
            dcomp_lock.lock();
            const com_res = tree.commit(diag);
            dcomp_lock.unlock();
            try com_res;
        }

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
        if (!self.hasValidBackBuffer()) {
            diag.set("directx: IDXGISwapChain::Present called without valid back buffers");
            return error.SurfaceLost;
        }
        var sync_interval: u32 = 0;
        var flags: u32 = 0;
        if (self.occluded) {
            flags |= dxgi.DXGI_PRESENT_TEST;
        } else if (wait_for_vsync) {
            sync_interval = 1;
        }

        const hr = self.swapchain.present(sync_interval, flags);
        // Re-read the back buffer index after every Present, whatever it returned: a flip-model
        // swap chain may have rotated its buffers even when Present reports occlusion or failure,
        // and a stale index would make the next frame record into (and track the state of) the
        // wrong buffer. GetCurrentBackBufferIndex is a plain query valid on any live swap chain.
        self.back_buffer_index = self.swapchain.getCurrentBackBufferIndex();
        if (hr == win32.DXGI_STATUS_OCCLUDED) {
            self.occluded = true;
            return false;
        }
        if (win32.failed(hr)) {
            diag.print("directx: IDXGISwapChain::Present failed (0x{x:0>8})", .{win32.hrHex(hr)});
            return win32.hrToError(hr);
        }
        self.occluded = false;
        return true;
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
