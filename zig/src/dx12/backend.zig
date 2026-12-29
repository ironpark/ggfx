const std = @import("std");
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const handles = @import("../handles.zig");
const state_cache = @import("../state_cache.zig");
const sync = @import("../sync.zig");
const replayer = @import("../replayer.zig");
const upload_arena = @import("../upload_arena.zig");
const pixel_regions = @import("../pixel_regions.zig");

const win32 = @import("win32.zig");
const com = @import("com.zig");
const dxgi = @import("dxgi.zig");
const d3d12 = @import("d3d12.zig");
const dcomp = @import("dcomp.zig");
const d3dcompiler = @import("d3dcompiler.zig");
const descriptors = @import("descriptors.zig");
const upload = @import("upload.zig");
const swapchain_mod = @import("swapchain.zig");
const time = @import("../time.zig");
const pipeline = @import("pipeline.zig");
const policy = @import("policy.zig");

const Allocator = std.mem.Allocator;
const Error = errors.Error;
const Diag = errors.Diag;
const max_frames = descriptors.max_frames_in_flight;

const Image = struct {
    width: u32,
    height: u32,
    internal_width: u32,
    internal_height: u32,
    format: abi.PixelFormat,
    is_screen: bool,
    is_external: bool = false,
    /// One plane of an external NV12 texture: its Y plane, viewed as `R8_UNORM`, or its chroma
    /// plane, viewed as `R8G8_UNORM`. A plane is sampled, and nothing else: it is not read.
    is_nv12_plane: bool = false,
    ext_dxgi_format: dxgi.DXGI_FORMAT = dxgi.DXGI_FORMAT_R8G8B8A8_UNORM,
    ext_opaque: bool = false,
    /// The backing of an external image, which the two planes of an NV12 texture share. It owns
    /// the resource, its state, the producer's fence and the release token.
    ext: ?*ExternalBacking = null,
    readback_swap_rb: bool = false,
    readback_force_opaque: bool = false,
    surface_handle: u64,
    /// The texture. That of an external image is its backing's, which this does not own.
    resource: ?*d3d12.ID3D12Resource,
    /// The state of `resource`. That of an external image is its backing's instead.
    state: d3d12.D3D12_RESOURCE_STATES,
    cpu_srv: ?descriptors.CpuDescriptorSlot,
    cpu_rtv: ?descriptors.CpuDescriptorSlot,
    depth_resource: ?*d3d12.ID3D12Resource = null,
    cpu_dsv: ?descriptors.CpuDescriptorSlot = null,
    pending_depth_clear: bool = false,
    clear_depth_val: f32 = 1.0,

    fn dxgiFormat(self: *const Image) dxgi.DXGI_FORMAT {
        if (self.is_external) return self.ext_dxgi_format;
        if (self.is_screen) return dxgi.DXGI_FORMAT_B8G8R8A8_UNORM;
        return switch (self.format) {
            .rgba8 => dxgi.DXGI_FORMAT_R8G8B8A8_UNORM,
            .a8 => dxgi.DXGI_FORMAT_R8_UNORM,
        };
    }

    inline fn hasDepth(self: *const Image) bool {
        return !self.is_screen and self.cpu_dsv != null;
    }
};

/// The reference-counted backing of an external image (see `policy.ExternalBacking`).
const ExternalBacking = policy.ExternalBacking(d3d12.ID3D12Resource, d3d12.ID3D12Fence);
const ExternalTracker = policy.ExternalTracker(ExternalBacking);

comptime {
    std.debug.assert(policy.ResourceState == d3d12.D3D12_RESOURCE_STATES);
}

const ImgStateUndo = struct {
    id: u32,
    old_state: d3d12.D3D12_RESOURCE_STATES,
};

const SurfStateUndo = struct {
    handle: u64,
    buf_idx: u32,
    old_state: d3d12.D3D12_RESOURCE_STATES,
    old_drawn: bool,
};

const DeferredImage = struct {
    /// The texture of an image that owns it. An external image has `ext` instead.
    resource: ?*d3d12.ID3D12Resource,
    cpu_srv: ?descriptors.CpuDescriptorSlot,
    cpu_rtv: ?descriptors.CpuDescriptorSlot,
    depth_resource: ?*d3d12.ID3D12Resource = null,
    cpu_dsv: ?descriptors.CpuDescriptorSlot = null,
    /// The backing an external image releases one reference of.
    ext: ?*ExternalBacking = null,
    stamp: policy.DeferredStamp = .{},
};

const DeferredShader = struct {
    shader: pipeline.Shader,
    stamp: policy.DeferredStamp = .{},
};

const FrameSlot = struct {
    index: usize = 0,
    submitted_serial: u64 = 0,
    ready: bool = true,
    upload_ring: upload.UploadRing = .{},
    deferred_images: std.ArrayList(DeferredImage) = .empty,
    deferred_shaders: std.ArrayList(DeferredShader) = .empty,
};

const Surface = struct {
    hwnd: win32.HWND,
    dcomp: ?swapchain_mod.DCompTree = null,
    swapchain: ?swapchain_mod.SwapChain = null,
    screen_image_id: u32 = 0,
    screen_width: u32 = 0,
    screen_height: u32 = 0,
    drawn: bool = false,
    target_opaque: std.atomic.Value(bool) = .init(true),
    /// The host has a hook to run with the next present (`surfaceRequestMainThreadPresent`).
    sync_requested: std.atomic.Value(bool) = .init(false),
    /// The present in progress ends with `finishSyncPresent`, after the host ran its hooks.
    sync_present: bool = false,
    /// The frame of a `sync_present` surface is in a swapchain that the visual might show, as it was
    /// drawn before the hook was requested. `finishSyncPresent` presents it.
    present_after_hooks: bool = false,
    /// The next present shows a frame that the visual might show before a hook requested now has run:
    /// its first draw went to the shown swapchain. Guarded by `surfaces_lock`.
    late: bool = false,
    window_state: std.atomic.Value(u32) = .init(0),
    shrink_check_pending: std.atomic.Value(bool) = .init(false),

    /// Whether the next frame must be drawn to a swapchain that the visual does not show, as a hook
    /// waits for the frame, but the current one is shown.
    ///
    /// While the compositor is stalled, the frames go to the shown swapchain. The compositor might not
    /// have let go of the spare one, and it would keep any new one until it goes on.
    fn detachRequested(self: *Surface) bool {
        const sc = if (self.swapchain) |*sc| sc else return false;
        const tree = if (self.dcomp) |*tree| tree else return false;
        return !self.drawn and !sc.attach_pending and self.sync_requested.load(.acquire) and !tree.compositorStalled();
    }

    fn deinit(self: *Surface, gpa: Allocator) void {
        if (self.dcomp) |*dc| {
            _ = dc.swapchain_visual.setContent(null);
        }
        if (self.swapchain) |*sc| {
            sc.deinit();
            self.swapchain = null;
        }
        if (self.dcomp) |*dc| {
            dc.deinit(gpa);
            self.dcomp = null;
        }
    }
};

const FenceWaitState = enum { done, pending, device_lost };

/// Classifies a fence observation. ID3D12Fence::GetCompletedValue returns UINT64_MAX once the
/// device has been removed, and that value is >= any target, so it must be rejected before the
/// `>= target` comparison; a removed device reported by GetDeviceRemovedReason is likewise
/// terminal even if the fence value looks plausible.
fn classifyFenceWait(completed: u64, target: u64, device_removed: bool) FenceWaitState {
    if (device_removed or completed == std.math.maxInt(u64)) return .device_lost;
    return if (completed >= target) .done else .pending;
}

test "classifyFenceWait rejects device removal wake-ups and re-waits short ones" {
    try std.testing.expectEqual(FenceWaitState.done, classifyFenceWait(10, 10, false));
    try std.testing.expectEqual(FenceWaitState.done, classifyFenceWait(11, 10, false));
    try std.testing.expectEqual(FenceWaitState.pending, classifyFenceWait(9, 10, false));
    try std.testing.expectEqual(FenceWaitState.device_lost, classifyFenceWait(std.math.maxInt(u64), 10, false));
    try std.testing.expectEqual(FenceWaitState.device_lost, classifyFenceWait(10, 10, true));
}

/// Makes the 1x1 swapchains that are the opaque backgrounds of underlay visuals
/// (`Backend.surfaceDCompSetUnderlayVisualBackground`). A background of another color is another
/// swapchain: one that a visual shows is never presented to again, so that the color changes with
/// the commit of the tree, like everything else in it.
///
/// It has a command queue, allocator and list, a fence and an event of its own, and shares nothing
/// with the render thread but the device. The host's thread uses it, serialized by
/// `Backend.bg_lock`, which is never taken together with `surfaces_lock`: painting waits for the
/// GPU.
const DCompSolidPainter = struct {
    /// All of these are created by the first paint, together.
    bg_queue: ?*d3d12.ID3D12CommandQueue = null,
    bg_alloc: ?*d3d12.ID3D12CommandAllocator = null,
    /// Closed between paints.
    bg_cmd_list: ?*d3d12.ID3D12GraphicsCommandList = null,
    /// One view, for the buffer that is being painted.
    bg_rtv_heap: ?*d3d12.ID3D12DescriptorHeap = null,
    bg_rtv: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE = .{ .ptr = 0 },
    bg_fence: ?*d3d12.ID3D12Fence = null,
    /// Auto-reset.
    bg_event: ?win32.HANDLE = null,
    /// The last value that the queue was told to signal the fence with.
    bg_fence_val: u64 = 0,
    /// A paint could not tell whether the GPU was done with its commands. What they use is kept
    /// alive forever, and the painter makes nothing any more: the allocator and the list may
    /// still be in use, and so may the swapchain and its buffer, which are not released either.
    poisoned: bool = false,

    /// Waits for the event instead of `WaitForSingleObject` in tests, if set. Returns whether the
    /// wait succeeded.
    var test_wait: ?*const fn () bool = null;

    const Painted = struct {
        /// A swapchain that no visual shows yet. The caller owns it.
        sc: *dxgi.IDXGISwapChain1,
        /// Its Present told that the window is occluded. The swapchain is good to show, but the
        /// caller paints again the next time the same color is set.
        occluded: bool,
    };

    fn ensureInit(self: *DCompSolidPainter, device: *d3d12.ID3D12Device, diag: *Diag) Error!void {
        if (self.bg_queue != null) {
            // A prior pre-submit CommandList::Close failure releases bg_cmd_list (because D3D12
            // Reset repeats a failed Close permanently); recreate a fresh closed list on retry.
            if (self.bg_cmd_list == null) {
                var list: ?*d3d12.ID3D12GraphicsCommandList = null;
                errdefer com.safeRelease(&list);
                const cl_hr = device.createCommandList(0, d3d12.D3D12_COMMAND_LIST_TYPE_DIRECT, self.bg_alloc.?, null, &list);
                if (win32.failed(cl_hr) or list == null) return failure(device, cl_hr, "CreateCommandList(background)", diag);
                const close_hr = list.?.close();
                if (win32.failed(close_hr)) return failure(device, close_hr, "CommandList::Close(background)", diag);
                self.bg_cmd_list = list;
            }
            return;
        }

        var queue: ?*d3d12.ID3D12CommandQueue = null;
        var alloc: ?*d3d12.ID3D12CommandAllocator = null;
        var list: ?*d3d12.ID3D12GraphicsCommandList = null;
        var heap: ?*d3d12.ID3D12DescriptorHeap = null;
        var fence: ?*d3d12.ID3D12Fence = null;
        // Nothing has been submitted yet, so all of it can go at once.
        errdefer {
            com.safeRelease(&fence);
            com.safeRelease(&heap);
            com.safeRelease(&list);
            com.safeRelease(&alloc);
            com.safeRelease(&queue);
        }

        const queue_desc = d3d12.D3D12_COMMAND_QUEUE_DESC{
            .Type = d3d12.D3D12_COMMAND_LIST_TYPE_DIRECT,
            .Priority = 0,
            .Flags = d3d12.D3D12_COMMAND_QUEUE_FLAG_NONE,
            .NodeMask = 0,
        };
        const q_hr = device.createCommandQueue(&queue_desc, &queue);
        if (win32.failed(q_hr) or queue == null) return failure(device, q_hr, "CreateCommandQueue(background)", diag);
        const ca_hr = device.createCommandAllocator(d3d12.D3D12_COMMAND_LIST_TYPE_DIRECT, &alloc);
        if (win32.failed(ca_hr) or alloc == null) return failure(device, ca_hr, "CreateCommandAllocator(background)", diag);
        const cl_hr = device.createCommandList(0, d3d12.D3D12_COMMAND_LIST_TYPE_DIRECT, alloc.?, null, &list);
        if (win32.failed(cl_hr) or list == null) return failure(device, cl_hr, "CreateCommandList(background)", diag);
        // A new list is open. Each paint resets it.
        const close_hr = list.?.close();
        if (win32.failed(close_hr)) return failure(device, close_hr, "CommandList::Close(background)", diag);

        const heap_desc = d3d12.D3D12_DESCRIPTOR_HEAP_DESC{
            .Type = d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_RTV,
            .NumDescriptors = 1,
            .Flags = d3d12.D3D12_DESCRIPTOR_HEAP_FLAG_NONE,
            .NodeMask = 0,
        };
        const heap_hr = device.createDescriptorHeap(&heap_desc, &heap);
        if (win32.failed(heap_hr) or heap == null) return failure(device, heap_hr, "CreateDescriptorHeap(background RTV)", diag);
        const rtv = heap.?.getCpuHandleStart();
        if (rtv.ptr == 0) {
            diag.set("directx: background RTV heap start handle is 0");
            return error.Internal;
        }
        const fence_hr = device.createFence(0, d3d12.D3D12_FENCE_FLAG_NONE, &fence);
        if (win32.failed(fence_hr) or fence == null) return failure(device, fence_hr, "CreateFence(background)", diag);
        const event = win32.createEvent() orelse {
            diag.set("directx: CreateEventExW(background) failed");
            return error.Internal;
        };

        self.bg_queue = queue;
        self.bg_alloc = alloc;
        self.bg_cmd_list = list;
        self.bg_rtv_heap = heap;
        self.bg_rtv = rtv;
        self.bg_fence = fence;
        self.bg_event = event;
        self.bg_fence_val = 0;
    }

    /// Releases everything, unless a paint left the painter `poisoned`. The caller has released the
    /// swapchains: each paint waited for the GPU, so nothing is in use.
    fn deinit(self: *DCompSolidPainter) void {
        if (self.poisoned) return;
        com.safeRelease(&self.bg_cmd_list);
        com.safeRelease(&self.bg_alloc);
        com.safeRelease(&self.bg_rtv_heap);
        com.safeRelease(&self.bg_fence);
        if (self.bg_event) |event| win32.closeHandle(event);
        self.bg_event = null;
        com.safeRelease(&self.bg_queue);
    }

    /// The error for a call that failed with `hr`: that the device was removed, if it was.
    fn failure(device: *d3d12.ID3D12Device, hr: win32.HRESULT, comptime what: []const u8, diag: *Diag) Error {
        const reason = device.getDeviceRemovedReason();
        if (win32.failed(reason)) {
            diag.print("directx: device removed (0x{x:0>8}) during " ++ what, .{win32.hrHex(reason)});
            return error.DeviceLost;
        }
        diag.print("directx: " ++ what ++ " failed (0x{x:0>8})", .{win32.hrHex(hr)});
        return win32.hrToError(hr);
    }

    /// Gives up on a paint whose commands the GPU may still be executing, and on the painter.
    fn quarantine(self: *DCompSolidPainter, device: *d3d12.ID3D12Device, comptime what: []const u8, diag: *Diag) Error {
        self.poisoned = true;
        const reason = device.getDeviceRemovedReason();
        if (win32.failed(reason)) {
            diag.print("directx: device removed (0x{x:0>8}) during " ++ what, .{win32.hrHex(reason)});
            return error.DeviceLost;
        }
        diag.set("directx: " ++ what ++ " failed; the GPU may not be done with an underlay background");
        return error.Internal;
    }

    /// Makes a 1x1 swapchain of the opaque color `r, g, b`, presents it and waits for the GPU. No
    /// visual shows it yet, so nothing of it is on the screen before the caller's commit.
    ///
    /// error.DeviceLost means that the device was removed. The caller latches it.
    fn createPaintedSwapChain(
        self: *DCompSolidPainter,
        factory4: *dxgi.IDXGIFactory4,
        device: *d3d12.ID3D12Device,
        r: u8,
        g: u8,
        b: u8,
        diag: *Diag,
    ) Error!Painted {
        if (self.poisoned) {
            diag.set("directx: underlay backgrounds are disabled: an earlier wait for the GPU failed");
            return error.Internal;
        }
        try self.ensureInit(device, diag);
        const queue = self.bg_queue.?;
        const list = self.bg_cmd_list.?;
        const fence = self.bg_fence.?;

        const desc = dxgi.DXGI_SWAP_CHAIN_DESC1{
            .Width = 1,
            .Height = 1,
            .Format = dxgi.DXGI_FORMAT_B8G8R8A8_UNORM,
            .Stereo = 0,
            .SampleDesc = .{ .Count = 1, .Quality = 0 },
            .BufferUsage = dxgi.DXGI_USAGE_RENDER_TARGET_OUTPUT,
            .BufferCount = 2,
            .Scaling = dxgi.DXGI_SCALING_STRETCH,
            .SwapEffect = dxgi.DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
            .AlphaMode = dxgi.DXGI_ALPHA_MODE_IGNORE,
            .Flags = 0,
        };
        var sc_opt: ?*dxgi.IDXGISwapChain1 = null;
        const sc_hr = factory4.createSwapChainForComposition(@ptrCast(queue), &desc, null, &sc_opt);
        if (win32.failed(sc_hr) or sc_opt == null) return failure(device, sc_hr, "CreateSwapChainForComposition(background)", diag);
        const sc = sc_opt.?;

        // Until the queue has the list, the GPU uses neither the swapchain nor its buffer.
        const buf = self.recordClear(device, sc, r, g, b, diag) catch |err| {
            _ = sc.release();
            return err;
        };
        queue.executeCommandLists(&.{list});
        const present_hr = sc.present(0, 0);

        // The GPU has commands that use the buffer, the allocator and the list, whatever Present
        // returned. All of them stay until it is known to be done with them.
        self.bg_fence_val += 1;
        const target = self.bg_fence_val;
        const sig_hr = queue.signal(fence, target);
        if (win32.failed(sig_hr)) return self.quarantine(device, "CommandQueue::Signal(background)", diag);
        var removed = false;
        while (true) {
            // A removed device completes every fence, with the largest value.
            switch (classifyFenceWait(fence.getCompletedValue(), target, removed)) {
                .done => break,
                .device_lost => {
                    // The GPU executes nothing any more.
                    _ = buf.release();
                    _ = sc.release();
                    diag.set("directx: device removed while painting an underlay background");
                    return error.DeviceLost;
                },
                .pending => {},
            }
            const ev_hr = fence.setEventOnCompletion(target, self.bg_event.?);
            if (win32.failed(ev_hr)) return self.quarantine(device, "Fence::SetEventOnCompletion(background)", diag);
            if (!self.waitForEvent()) return self.quarantine(device, "WaitForSingleObject(background)", diag);
            removed = win32.failed(device.getDeviceRemovedReason());
        }

        _ = buf.release();
        if (win32.failed(present_hr)) {
            _ = sc.release();
            return failure(device, present_hr, "Present(background)", diag);
        }
        return .{ .sc = sc, .occluded = present_hr == win32.DXGI_STATUS_OCCLUDED };
    }

    fn waitForEvent(self: *DCompSolidPainter) bool {
        if (@import("builtin").is_test) if (test_wait) |f| return f();
        return win32.waitForSingleObject(self.bg_event.?, win32.INFINITE);
    }

    /// Records the clear of the swapchain's first back buffer in the list, and closes it. Returns
    /// the buffer. A new swapchain's back buffer is always buffer 0.
    fn recordClear(
        self: *DCompSolidPainter,
        device: *d3d12.ID3D12Device,
        sc: *dxgi.IDXGISwapChain1,
        r: u8,
        g: u8,
        b: u8,
        diag: *Diag,
    ) Error!*d3d12.ID3D12Resource {
        const alloc = self.bg_alloc.?;
        const list = self.bg_cmd_list.?;

        var raw: ?*anyopaque = null;
        const buf_hr = sc.getBuffer(0, &d3d12.IID_ID3D12Resource, &raw);
        if (win32.failed(buf_hr) or raw == null) return failure(device, buf_hr, "IDXGISwapChain::GetBuffer(background)", diag);
        const buf: *d3d12.ID3D12Resource = @ptrCast(@alignCast(raw.?));
        errdefer _ = buf.release();
        device.createRenderTargetView(buf, null, self.bg_rtv);

        // The paint before waited for the GPU, so the allocator is free.
        const ar_hr = alloc.reset();
        if (win32.failed(ar_hr)) return failure(device, ar_hr, "CommandAllocator::Reset(background)", diag);
        const lr_hr = list.reset(alloc, null);
        if (win32.failed(lr_hr)) return failure(device, lr_hr, "CommandList::Reset(background)", diag);
        list.resourceBarrier(&.{d3d12.D3D12_RESOURCE_BARRIER.transition(buf, d3d12.D3D12_RESOURCE_STATE_PRESENT, d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET)});
        const color = dcomp.solidClearColor(r, g, b);
        list.clearRenderTargetView(self.bg_rtv, &color, &.{});
        list.resourceBarrier(&.{d3d12.D3D12_RESOURCE_BARRIER.transition(buf, d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET, d3d12.D3D12_RESOURCE_STATE_PRESENT)});
        const close_hr = list.close();
        if (win32.failed(close_hr)) {
            // Per D3D12 spec, Reset() permanently repeats a failed Close() result. Because the
            // list was never submitted, release it now so the next paint creates a fresh one.
            com.safeRelease(&self.bg_cmd_list);
            return failure(device, close_hr, "CommandList::Close(background)", diag);
        }
        return buf;
    }
};

/// Windows Direct3D 12 backend (single unified DIRECT command list, persistently mapped upload rings,
/// root CBVs b0/b1 + 4-SRV descriptor table ring, and HWND/DirectComposition swapchains).
pub const Backend = struct {
    gpa: Allocator,

    // Runtime-loaded system libraries
    user32_lib: win32.User32Lib,
    dcomp_lib: dcomp.DCompLib,
    compiler_lib: d3dcompiler.CompilerLib,
    dxgi_lib: dxgi.DxgiLib,
    d3d12_lib: d3d12.D3D12Lib,

    // Core DXGI / D3D12 COM objects
    debug: ?*d3d12.ID3D12Debug = null,
    dred_enabled: bool = false,
    allow_tearing: bool = false,
    supports_dcomp: bool = false,
    /// The device samples the planes of `DXGI_FORMAT_NV12` textures (see `policy.nv12Supported`).
    supports_nv12: bool = false,
    adapter_luid: win32.LUID = .{ .LowPart = 0, .HighPart = 0 },
    factory4: *dxgi.IDXGIFactory4,
    device: *d3d12.ID3D12Device,
    cmd_queue: *d3d12.ID3D12CommandQueue,

    frames_in_flight: u32,
    frame_index: usize = 0,
    batch_slot_index: usize = 0,
    batch_new_images: usize = 0,
    batch_had_submit: bool = false,
    /// Per-frame-in-flight resources. Operational paths obtain the active slot via `readySlot(diag)`
    /// so deferred fence waits and slot reclamation are never bypassed (except `acquireUploadArena`,
    /// which checks `cur_slot.ready` non-blockingly since an unready slot clears its uniform cache in
    /// `reclaimFrame()` before any draw can touch it).
    slots_unguarded: [max_frames]FrameSlot = @splat(.{}),
    cmd_allocators: [policy.cmd_allocator_count]?*d3d12.ID3D12CommandAllocator = @splat(null),
    cmd_alloc_pool: policy.CmdAllocatorPoolState = .{},
    cmd_list: *d3d12.ID3D12GraphicsCommandList,
    cmd_list_open: bool = false,
    cmd_list_has_work: bool = false,

    // Monotonic GPU submission serial timeline across all command list submissions and slots.
    timeline_fence: *d3d12.ID3D12Fence,
    last_submitted_serial: u64 = 0,
    last_completed_serial: u64 = 0,
    fence_event: win32.HANDLE,

    // Subsystems
    descriptors: descriptors.DescriptorManager,
    pipelines: pipeline.PipelineCache,
    dummy_cbv_buf: *d3d12.ID3D12Resource,
    dummy_cbv_gpu: d3d12.D3D12_GPU_VIRTUAL_ADDRESS,

    // Active GPU-mapped shared upload arena (zero-copy writePixels, CBVs, and shared VB/IB)
    shared_upload: ?upload.TrackedSharedBuffer = null,
    retired_shared: upload.SharedRetireList = .{},
    shared_pool: upload.SharedArenaPool = .{},
    shared_arena_id: u32 = 0,
    next_arena_id: u32 = 0,
    readback: upload.ReadbackBuffer = .{},
    inflight_one_off_readback: ?*d3d12.ID3D12Resource = null,

    // Resource state undo logs for rolling back uncommitted transitions on abortBatch.
    img_state_undo: std.ArrayList(ImgStateUndo) = .empty,
    surf_state_undo: std.ArrayList(SurfStateUndo) = .empty,
    depth_clear_undo: std.ArrayList(u32) = .empty,

    // External D3D shared texture tracking, by backing: a backing outlives its images until the
    // GPU is done with them, so a mid-list disposeImage still gets its COMMON restore barrier and
    // its Queue.Wait, and the two planes of an NV12 texture get one of each.
    ext: ExternalTracker = .{},
    retired_release_tokens: std.ArrayList(u64) = .empty,
    outstanding_release_tokens: usize = 0,
    ext_wait_submitted: bool = false,

    // Resource handle tables
    images: handles.HandleTable(Image) = .{},
    shaders: handles.HandleTable(pipeline.Shader) = .{},
    surfaces: handles.SurfaceTable(*Surface) = .{},
    surfaces_lock: sync.Mutex = .{},
    /// Serializes `bg_painter`. It is never taken while `surfaces_lock` is held, as the painter
    /// waits for the GPU, and the render thread never takes it.
    bg_lock: sync.Mutex = .{},
    /// Paints the backgrounds of underlay visuals, for the host's thread.
    bg_painter: DCompSolidPainter = .{},
    present_snapshot: std.ArrayList(*Surface) = .empty,
    /// The `sync_present` surfaces, drawn or not, that `finishSyncPresent` is still to commit.
    sync_snapshot: std.ArrayList(*Surface) = .empty,
    /// The surfaces that the present in progress does not present, but whose last commit failed.
    retry_snapshot: std.ArrayList(*Surface) = .empty,

    // Active vertex/index buffer views for current batch
    active_vbv: d3d12.D3D12_VERTEX_BUFFER_VIEW = .{},
    active_ibv: d3d12.D3D12_INDEX_BUFFER_VIEW = .{},
    active_buffers_valid: bool = false,
    device_lost: std.atomic.Value(bool) = .init(false),
    readback_in_flight: bool = false,

    // Per-command-list binding state cache (reset on every cmd_list.Reset)
    cache: state_cache.BindCache = .{},
    pso_mru: policy.PsoMru = .{},
    invariants_set: bool = false,
    bound_rtv: usize = 0,
    bound_dsv: usize = 0,
    bound_vbv: d3d12.D3D12_VERTEX_BUFFER_VIEW = .{},
    bound_ibv: d3d12.D3D12_INDEX_BUFFER_VIEW = .{},
    bound_internal_gpu: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = 0,
    bound_user_gpu: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = 0,
    bound_srv_table_gpu: u64 = 0,

    // Cross-thread atomics
    occluded: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),
    /// Whether no swapchain that `endBatch` presented is visible, for `finishSyncPresent` to go on from.
    sync_occluded: bool = false,

    // Debug stats
    live_pipelines: u64 = 0,
    submits: u64 = 0,
    draws: u64 = 0,
    binds_skipped: u64 = 0,
    uploaded_bytes: u64 = 0,
    completed_frames: u64 = 0,

    pub fn init(gpa: Allocator, opts: *const abi.DeviceOptions, caps: *abi.DriverCaps, diag: *Diag) Error!*Backend {
        policy.validateRequestedBackend(opts.backend) catch |err| {
            diag.print("directx: requested backend {d} is not supported on Windows DX12 driver", .{opts.backend});
            return err;
        };
        const feature_level: d3d12.D3D_FEATURE_LEVEL = policy.resolveFeatureLevel(opts.dx_feature_level) catch |err| {
            diag.print("directx: invalid dx_feature_level 0x{x:0>8}", .{opts.dx_feature_level});
            return err;
        };

        const frames_in_flight: u32 = if (opts.frames_in_flight == 3) 3 else 2;
        const use_debug = (opts.flags & abi.device_debug) != 0;
        const use_warp = (opts.flags & abi.device_warp) != 0;
        const use_dred = (opts.flags & abi.device_dred) != 0;
        const low_power = (opts.flags & abi.device_low_power) != 0;
        const allow_dxil = (opts.flags & abi.device_allow_dxil) != 0;

        // 1. Load required & optional DLLs at runtime.
        var compiler_lib = try d3dcompiler.CompilerLib.load(diag);
        errdefer compiler_lib.deinit();

        var d3d12_lib = try d3d12.D3D12Lib.load(diag);
        errdefer d3d12_lib.deinit();

        var dxgi_lib = try dxgi.DxgiLib.load(diag);
        errdefer dxgi_lib.deinit();

        var dcomp_lib = dcomp.DCompLib.loadOptional();
        errdefer dcomp_lib.deinit();

        var user32_lib = win32.User32Lib.load();
        errdefer user32_lib.deinit();

        // 2. Optional D3D12 Debug Layer and DRED (must be enabled prior to device creation).
        var debug_iface: ?*d3d12.ID3D12Debug = null;
        errdefer com.safeRelease(&debug_iface);

        if (use_debug) {
            if (d3d12_lib.get_debug_interface) |get_dbg| {
                var raw: ?*anyopaque = null;
                if (win32.succeeded(get_dbg(&d3d12.IID_ID3D12Debug, &raw)) and raw != null) {
                    const dbg: *d3d12.ID3D12Debug = @ptrCast(@alignCast(raw.?));
                    dbg.enableDebugLayer();
                    debug_iface = dbg;
                }
            }
        }

        var dred_enabled = false;
        if (use_dred) {
            if (d3d12_lib.get_debug_interface) |get_dbg| {
                var raw: ?*anyopaque = null;
                if (win32.succeeded(get_dbg(&d3d12.IID_ID3D12DeviceRemovedExtendedDataSettings, &raw)) and raw != null) {
                    const settings: *d3d12.ID3D12DeviceRemovedExtendedDataSettings = @ptrCast(@alignCast(raw.?));
                    settings.setAutoBreadcrumbsEnablement(d3d12.D3D12_DRED_ENABLEMENT_FORCED_ON);
                    settings.setPageFaultEnablement(d3d12.D3D12_DRED_ENABLEMENT_FORCED_ON);
                    _ = settings.release();
                    dred_enabled = true;
                }
            }
        }

        // 3. Create DXGI Factory4 (try debug flag first when requested, fall back cleanly).
        var factory_raw: ?*anyopaque = null;
        var factory_hr = dxgi_lib.create_factory2(
            if (use_debug) dxgi.DXGI_CREATE_FACTORY_DEBUG else 0,
            &dxgi.IID_IDXGIFactory4,
            &factory_raw,
        );
        if (use_debug and (win32.failed(factory_hr) or factory_raw == null)) {
            factory_raw = null;
            factory_hr = dxgi_lib.create_factory2(0, &dxgi.IID_IDXGIFactory4, &factory_raw);
        }
        if (win32.failed(factory_hr) or factory_raw == null) {
            diag.print("directx: CreateDXGIFactory2 failed (0x{x:0>8})", .{win32.hrHex(factory_hr)});
            return error.BackendUnavailable;
        }
        const factory4: *dxgi.IDXGIFactory4 = @ptrCast(@alignCast(factory_raw.?));
        errdefer _ = factory4.release();

        // Query ALLOW_TEARING via IDXGIFactory5.
        var allow_tearing = false;
        if (com.queryInterface(dxgi.IDXGIFactory5, factory4, &dxgi.IID_IDXGIFactory5)) |f5| {
            defer _ = f5.release();
            var tearing_val: win32.BOOL = 0;
            if (win32.succeeded(f5.checkFeatureSupport(
                dxgi.DXGI_FEATURE_PRESENT_ALLOW_TEARING,
                @ptrCast(&tearing_val),
                @sizeOf(win32.BOOL),
            )) and tearing_val != 0) {
                allow_tearing = true;
            }
        }

        // 4. Select adapter (WARP -> EnumWarpAdapter, else IDXGIFactory6.EnumAdapterByGpuPreference -> fallback EnumAdapters1).
        const adapter = try selectAdapter(factory4, &d3d12_lib, use_warp, low_power, feature_level, diag);
        defer _ = adapter.release();

        var adapter_desc: dxgi.DXGI_ADAPTER_DESC1 = std.mem.zeroes(dxgi.DXGI_ADAPTER_DESC1);
        const has_desc = win32.succeeded(adapter.getDesc1(&adapter_desc));

        // 5. Create ID3D12Device.
        var dev_raw: ?*anyopaque = null;
        const dev_hr = d3d12_lib.create_device(@ptrCast(adapter), feature_level, &d3d12.IID_ID3D12Device, &dev_raw);
        if (win32.failed(dev_hr) or dev_raw == null) {
            diag.print("directx: D3D12CreateDevice failed (0x{x:0>8})", .{win32.hrHex(dev_hr)});
            return error.BackendUnavailable;
        }
        const device: *d3d12.ID3D12Device = @ptrCast(@alignCast(dev_raw.?));
        errdefer _ = device.release();

        // 6. Create single DIRECT command queue, per-frame command allocators, single DIRECT command list, fences & event.
        const queue_desc = d3d12.D3D12_COMMAND_QUEUE_DESC{
            .Type = d3d12.D3D12_COMMAND_LIST_TYPE_DIRECT,
            .Priority = 0,
            .Flags = d3d12.D3D12_COMMAND_QUEUE_FLAG_NONE,
            .NodeMask = 0,
        };
        var cmd_queue_opt: ?*d3d12.ID3D12CommandQueue = null;
        const q_hr = device.createCommandQueue(&queue_desc, &cmd_queue_opt);
        if (win32.failed(q_hr) or cmd_queue_opt == null) {
            diag.print("directx: CreateCommandQueue failed (0x{x:0>8})", .{win32.hrHex(q_hr)});
            return win32.hrToError(q_hr);
        }
        const cmd_queue = cmd_queue_opt.?;
        errdefer _ = cmd_queue.release();

        var slots: [max_frames]FrameSlot = @splat(.{});
        for (&slots, 0..) |*s, idx| {
            s.index = idx;
        }

        var cmd_allocators: [policy.cmd_allocator_count]?*d3d12.ID3D12CommandAllocator = @splat(null);
        errdefer for (&cmd_allocators) |*ca| com.safeRelease(ca);

        for (&cmd_allocators) |*ca| {
            const ca_hr = device.createCommandAllocator(d3d12.D3D12_COMMAND_LIST_TYPE_DIRECT, ca);
            if (win32.failed(ca_hr) or ca.* == null) {
                diag.print("directx: CreateCommandAllocator failed (0x{x:0>8})", .{win32.hrHex(ca_hr)});
                return win32.hrToError(ca_hr);
            }
        }

        var timeline_fence_opt: ?*d3d12.ID3D12Fence = null;
        const fn_hr = device.createFence(0, d3d12.D3D12_FENCE_FLAG_NONE, &timeline_fence_opt);
        if (win32.failed(fn_hr) or timeline_fence_opt == null) {
            diag.print("directx: CreateFence failed (0x{x:0>8})", .{win32.hrHex(fn_hr)});
            return win32.hrToError(fn_hr);
        }
        const timeline_fence = timeline_fence_opt.?;
        errdefer _ = timeline_fence.release();

        const fence_event = win32.createEvent() orelse {
            diag.set("directx: CreateEventExW failed");
            return error.Internal;
        };
        errdefer win32.closeHandle(fence_event);

        var cmd_list_opt: ?*d3d12.ID3D12GraphicsCommandList = null;
        const cl_hr = device.createCommandList(
            0,
            d3d12.D3D12_COMMAND_LIST_TYPE_DIRECT,
            cmd_allocators[0].?,
            null,
            &cmd_list_opt,
        );
        if (win32.failed(cl_hr) or cmd_list_opt == null) {
            diag.print("directx: CreateCommandList failed (0x{x:0>8})", .{win32.hrHex(cl_hr)});
            return win32.hrToError(cl_hr);
        }
        const cmd_list = cmd_list_opt.?;
        errdefer _ = cmd_list.release();

        // Close immediately; opened lazily on first GPU command.
        const close_hr = cmd_list.close();
        if (win32.failed(close_hr)) {
            diag.print("directx: initial CommandList::Close failed (0x{x:0>8})", .{win32.hrHex(close_hr)});
            return win32.hrToError(close_hr);
        }

        // 7. Descriptor manager, root signature / pipeline cache, and 256B zeroed dummy CBV.
        var desc_mgr = try descriptors.DescriptorManager.init(gpa, device, frames_in_flight, diag);
        errdefer desc_mgr.deinit(gpa);

        var pipe_cache = try pipeline.PipelineCache.init(device, &d3d12_lib, allow_dxil, diag);
        errdefer pipe_cache.deinit(gpa);

        const dummy_cbv_buf = try upload.createBuffer(device, 256, d3d12.D3D12_HEAP_TYPE_UPLOAD, diag);
        errdefer _ = dummy_cbv_buf.release();
        {
            var mapped: ?*anyopaque = null;
            const r = d3d12.D3D12_RANGE{ .Begin = 0, .End = 0 };
            if (win32.succeeded(dummy_cbv_buf.map(0, &r, &mapped)) and mapped != null) {
                const bytes: [*]u8 = @ptrCast(mapped.?);
                @memset(bytes[0..256], 0);
                dummy_cbv_buf.unmap(0, null);
            }
        }
        const dummy_cbv_gpu = dummy_cbv_buf.getGpuVirtualAddress();

        // 8. Probe DirectComposition support.
        const supports_dcomp = swapchain_mod.probeDirectComposition(
            factory4,
            cmd_queue,
            &dcomp_lib,
            allow_tearing,
            frames_in_flight,
        );

        // 9. Probe NV12 sampling: the format itself, and those its two planes are viewed with.
        const supports_nv12 = policy.probeNV12Support(device);

        // 10. Populate Backend instance and caps.
        const self = gpa.create(Backend) catch return error.OutOfMemory;
        self.* = .{
            .gpa = gpa,
            .user32_lib = user32_lib,
            .dcomp_lib = dcomp_lib,
            .compiler_lib = compiler_lib,
            .dxgi_lib = dxgi_lib,
            .d3d12_lib = d3d12_lib,
            .debug = debug_iface,
            .dred_enabled = dred_enabled,
            .allow_tearing = allow_tearing,
            .supports_dcomp = supports_dcomp,
            .supports_nv12 = supports_nv12,
            .adapter_luid = if (has_desc) adapter_desc.AdapterLuid else device.getAdapterLuid(),
            .factory4 = factory4,
            .device = device,
            .cmd_queue = cmd_queue,
            .frames_in_flight = frames_in_flight,
            .slots_unguarded = slots,
            .cmd_allocators = cmd_allocators,
            .cmd_list = cmd_list,
            .timeline_fence = timeline_fence,
            .fence_event = fence_event,
            .descriptors = desc_mgr,
            .pipelines = pipe_cache,
            .dummy_cbv_buf = dummy_cbv_buf,
            .dummy_cbv_gpu = dummy_cbv_gpu,
        };

        caps.* = std.mem.zeroes(abi.DriverCaps);
        caps.struct_size = @sizeOf(abi.DriverCaps);
        caps.backend = @backingInt(abi.Backend.dx12);
        caps.max_image_size = d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION;
        caps.flags = abi.cap_flips_y |
            abi.cap_needs_clearing_screen |
            abi.cap_shared_upload_arena |
            abi.cap_supports_a8 |
            abi.cap_supports_3d;
        if (supports_dcomp) {
            caps.flags |= abi.cap_direct_composition;
        }
        caps.shader_format = @backingInt(abi.ShaderFormat.hlsl);
        caps.shader_version = 50;
        caps.color_space = if (opts.color_space != 0) opts.color_space else 1;
        caps.frames_in_flight = frames_in_flight;

        if (has_desc) {
            win32.utf16LeToUtf8Z(&caps.device_name, &adapter_desc.Description);
        }
        if (caps.device_name[0] == 0) {
            const fallback = "Direct3D 12";
            @memcpy(caps.device_name[0..fallback.len], fallback);
            caps.device_name[fallback.len] = 0;
        }
        caps.max_upload_arena_bytes = upload_arena.max_size;
        caps.vertex_alignment = upload_arena.default_vertex_alignment;
        caps.reserved0 = 0;

        return self;
    }

    pub fn deinit(self: *Backend) void {
        const gpa = self.gpa;
        var dummy_diag = Diag.none();

        // Wait for GPU to finish all pending work across all frames before releasing anything.
        if (self.cmd_list_open) {
            if (self.cmd_list_has_work) {
                self.restoreActiveExtBackingsToCommon();
            } else {
                self.ext.abort();
            }
            const close_hr = self.cmd_list.close();
            self.cmd_list_open = false;
            if (win32.failed(close_hr)) {
                self.cmd_list_has_work = false;
                self.ext.abort();
                self.markDeviceLost();
            } else if (self.cmd_list_has_work) {
                if (self.issuePendingExtWaits(&dummy_diag)) |_| {
                    self.cmd_queue.executeCommandLists(&.{self.cmd_list});
                    self.cmd_list_has_work = false;
                    self.ext.onSubmitted();
                } else |_| {
                    self.cmd_list_has_work = false;
                    self.markDeviceLost();
                }
            }
        }
        const close_ext_wait_timeout_ms: win32.DWORD = 2000;
        const wait_err: ?Error = if (self.ext_wait_submitted)
            (if (self.waitForQueueIdleBounded(close_ext_wait_timeout_ms, &dummy_diag)) |_| null else |err| err)
        else
            (if (self.waitForQueueIdle(&dummy_diag)) |_| null else |err| err);
        if (wait_err) |err| {
            if (err != error.DeviceLost and (self.readback_in_flight or self.ext_wait_submitted or self.isDeviceLost())) {
                // GPU work may still be reading or writing device resources and the queue
                // failed to confirm idle without reporting device removal (e.g. an unsignaled
                // external producer fence timed out). Abandon GPU-side teardown entirely
                // rather than releasing a partial dependency set.
                return;
            }
        }

        // Drain all deferred disposal queues across every frame slot.
        for (0..max_frames) |f| {
            self.releaseDeferredForFrame(f);
            self.slots_unguarded[f].deferred_images.deinit(gpa);
            self.slots_unguarded[f].deferred_shaders.deinit(gpa);
        }

        // Release remaining live images.
        for (self.images.items.items) |*slot| {
            if (slot.*) |img| {
                if (!img.is_screen) {
                    if (img.cpu_srv) |s| self.descriptors.freeImageSrv(s);
                    if (img.cpu_rtv) |r| self.descriptors.freeImageRtv(r);
                    if (img.cpu_dsv) |d| self.descriptors.freeImageDsv(d);
                    if (img.depth_resource) |dres| _ = dres.release();
                    if (img.ext) |backing| {
                        // The backing owns the texture: it goes with the last of its planes.
                        self.releaseExternalPlane(backing);
                    } else if (img.resource) |res| {
                        _ = res.release();
                    }
                }
                slot.* = null;
            }
        }
        self.images.deinit(gpa);

        // Release remaining live shaders & PSOs.
        for (self.shaders.items.items) |*slot| {
            if (slot.*) |*sh| {
                sh.deinit(gpa, &self.live_pipelines);
                slot.* = null;
            }
        }
        self.shaders.deinit(gpa);

        // Release remaining live surfaces & swapchains.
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
        // The trees have released the background swapchains, after their last commits.
        self.bg_painter.deinit();
        self.bg_lock.deinit();
        self.present_snapshot.deinit(gpa);
        self.sync_snapshot.deinit(gpa);
        self.retry_snapshot.deinit(gpa);

        // Release shared upload arena, retired shared chunks, upload rings, readback buffer, dummy CBV, pipelines, descriptors.
        self.img_state_undo.deinit(gpa);
        self.surf_state_undo.deinit(gpa);
        self.depth_clear_undo.deinit(gpa);
        self.ext.deinit(gpa);
        self.retired_release_tokens.deinit(gpa);
        self.readback.deinit();
        com.safeRelease(&self.inflight_one_off_readback);
        if (self.shared_upload) |tracked| {
            upload.destroyMappedUploadBuffer(tracked.buf);
            self.shared_upload = null;
        }
        self.retired_shared.deinit(gpa, {});
        for (&self.slots_unguarded) |*slot| {
            slot.upload_ring.deinit(gpa);
        }
        self.shared_pool.deinit({});
        _ = self.dummy_cbv_buf.release();
        self.pipelines.deinit(gpa);
        self.descriptors.deinit(gpa);

        // Release core D3D12/DXGI COM objects in reverse creation order.
        _ = self.cmd_list.release();
        _ = self.timeline_fence.release();
        for (&self.cmd_allocators) |*ca| com.safeRelease(ca);
        win32.closeHandle(self.fence_event);
        _ = self.cmd_queue.release();
        _ = self.device.release();
        _ = self.factory4.release();
        com.safeRelease(&self.debug);

        // Close loaded DLLs.
        self.user32_lib.deinit();
        self.dcomp_lib.deinit();
        self.dxgi_lib.deinit();
        self.d3d12_lib.deinit();
        self.compiler_lib.deinit();

        gpa.destroy(self);
    }

    pub fn beginBatch(self: *Backend, diag: *Diag) Error!void {
        _ = diag;
        self.batch_slot_index = self.frame_index;
        self.batch_new_images = 0;
        self.batch_had_submit = false;
        // Command list is opened lazily on first GPU command so empty batches emit 0 D3D12 calls.
    }

    pub fn abortBatch(self: *Backend) bool {
        // The commands of the open list are discarded: external backings have the states they
        // had before it, and its unsent fence waits are still to be sent. This comes first, while
        // every backing the list used is alive: the wait below may release disposed ones.
        self.ext.abort();

        const active_ptr: ?*upload.TrackedSharedBuffer = if (self.shared_upload != null) &self.shared_upload.? else null;
        self.retired_shared.onCommandListAborted(active_ptr);
        self.onDeferredAborted();

        if (self.cmd_list_open) {
            const close_hr = self.cmd_list.close();
            if (win32.failed(close_hr)) self.markDeviceLost();
            self.cmd_list_open = false;
            self.cmd_list_has_work = false;
            var dummy = Diag.none();
            if (self.waitForQueueIdle(&dummy)) |_| {
                const active_alloc_idx = self.cmd_alloc_pool.active;
                if (self.cmd_allocators[active_alloc_idx]) |alloc| {
                    if (win32.failed(alloc.reset())) {
                        self.markDeviceLost();
                    } else {
                        self.cmd_alloc_pool.markReset(active_alloc_idx);
                    }
                }
            } else |_| {
                self.markDeviceLost();
            }
        }
        // Invalidate active vertex/index geometry so geometry from a rejected batch cannot
        // survive into a later draw; callers must issue OP_SET_VERTICES again.
        self.active_buffers_valid = false;
        self.active_vbv = .{};
        self.active_ibv = .{};
        const cur_slot = &self.slots_unguarded[self.frame_index];
        cur_slot.upload_ring.onAborted();
        if (cur_slot.ready) {
            cur_slot.upload_ring.clearUniformCache();
        }

        // Restore tracked resource/swapchain states and pending depth clears whose commands were
        // discarded.
        var i: usize = self.img_state_undo.items.len;
        while (i > 0) {
            i -= 1;
            const u = self.img_state_undo.items[i];
            if (self.images.getOpt(u.id)) |img| {
                img.state = u.old_state;
            }
        }
        self.img_state_undo.clearRetainingCapacity();

        var k: usize = self.depth_clear_undo.items.len;
        while (k > 0) {
            k -= 1;
            const img_id = self.depth_clear_undo.items[k];
            if (self.images.getOpt(img_id)) |img| {
                img.pending_depth_clear = true;
            }
        }
        self.depth_clear_undo.clearRetainingCapacity();

        if (self.surf_state_undo.items.len > 0) {
            self.surfaces_lock.lock();
            var j: usize = self.surf_state_undo.items.len;
            while (j > 0) {
                j -= 1;
                const u = self.surf_state_undo.items[j];
                if (self.surfaces.getOpt(u.handle)) |slot| {
                    const surf = slot.*;
                    surf.drawn = u.old_drawn;
                    if (surf.swapchain) |*sc| {
                        if (u.buf_idx < sc.buffer_count) {
                            sc.states[u.buf_idx] = u.old_state;
                        }
                    }
                }
            }
            self.surfaces_lock.unlock();
            self.surf_state_undo.clearRetainingCapacity();
        }
        // The frames that only this batch started have not started any more.
        self.surfaces_lock.lock();
        var surf_it = self.surfaces.iterator();
        while (surf_it.next()) |entry| {
            if (!entry.value.*.drawn) entry.value.*.late = false;
        }
        self.surfaces_lock.unlock();
        self.resetCmdListState();
        return self.isDeviceLost();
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

    pub fn dx12ExternalInfo(self: *Backend, out_info: *abi.DX12ExternalInfo) void {
        out_info.available = 1;
        out_info.adapter_luid_low = self.adapter_luid.LowPart;
        out_info.adapter_luid_high = self.adapter_luid.HighPart;
        out_info.supports_fence = 1;
        out_info.supports_opaque_swizzle = 1;
        // The single-plane formats alone: a caller that knows of NV12 reads `nv12_flags`.
        out_info.format_count = 3;
        out_info.formats[0] = @intCast(dxgi.DXGI_FORMAT_B8G8R8A8_UNORM);
        out_info.formats[1] = @intCast(dxgi.DXGI_FORMAT_B8G8R8X8_UNORM);
        out_info.formats[2] = @intCast(dxgi.DXGI_FORMAT_R8G8B8A8_UNORM);
        out_info.nv12_flags = if (self.supports_nv12) abi.external_nv12_flag_supported else 0;
    }

    /// A shared texture opened for import, and the producer's fence if there is one. Both are
    /// released by `release` unless a backing took them over.
    const OpenedD3DTexture = struct {
        tex: *d3d12.ID3D12Resource,
        width: u32,
        height: u32,
        format: dxgi.DXGI_FORMAT,
        wait_fence: ?*d3d12.ID3D12Fence = null,

        fn release(self: *const OpenedD3DTexture) void {
            if (self.wait_fence) |wf| _ = wf.release();
            _ = self.tex.release();
        }
    };

    /// Opens the texture and the fence of `desc` and checks what an external texture must be: a
    /// 2D texture of one sample and one array slice that a shader may read, of a format that is
    /// imported. `allow_nv12` is whether NV12 is one: it is for `importD3DTextureNV12` alone.
    /// The fence is opened last, once the texture is known to be imported.
    fn openD3DTexture(self: *Backend, desc: *const abi.D3DTextureDesc, allow_nv12: bool, diag: *Diag) Error!OpenedD3DTexture {
        if (desc.handle == 0) {
            diag.set("directx: D3D shared texture handle is 0");
            return error.InvalidArgument;
        }
        const handle_usize = std.math.cast(usize, desc.handle) orelse {
            diag.set("directx: D3D shared texture handle overflows pointer width");
            return error.InvalidArgument;
        };
        const nt_handle: win32.HANDLE = @ptrFromInt(handle_usize);

        var raw_res: ?*anyopaque = null;
        const open_hr = self.device.openSharedHandle(nt_handle, &d3d12.IID_ID3D12Resource, &raw_res);
        if (win32.failed(open_hr) or raw_res == null) {
            return self.diagnoseError(open_hr, "OpenSharedHandle(ID3D12Resource)", diag);
        }
        const tex: *d3d12.ID3D12Resource = @ptrCast(@alignCast(raw_res.?));
        errdefer _ = tex.release();

        const res_desc = tex.getDesc();
        if (res_desc.Dimension != d3d12.D3D12_RESOURCE_DIMENSION_TEXTURE2D) {
            diag.print("directx: external resource must be TEXTURE2D, got {d}", .{res_desc.Dimension});
            return error.InvalidArgument;
        }
        if (res_desc.Width == 0 or res_desc.Height == 0 or
            res_desc.Width > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION or
            res_desc.Height > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION)
        {
            diag.print("directx: external texture dimensions {d}x{d} out of range", .{ res_desc.Width, res_desc.Height });
            return error.InvalidArgument;
        }
        if (res_desc.DepthOrArraySize != 1) {
            diag.print("directx: external texture DepthOrArraySize must be 1, got {d}", .{res_desc.DepthOrArraySize});
            return error.InvalidArgument;
        }
        if (res_desc.SampleDesc.Count != 1) {
            diag.print("directx: external texture must be single-sampled, got Count={d}", .{res_desc.SampleDesc.Count});
            return error.InvalidArgument;
        }
        if (res_desc.MipLevels < 1) {
            diag.print("directx: external texture MipLevels must be >= 1, got {d}", .{res_desc.MipLevels});
            return error.InvalidArgument;
        }
        if ((res_desc.Flags & d3d12.D3D12_RESOURCE_FLAG_DENY_SHADER_RESOURCE) != 0) {
            diag.set("directx: external texture has D3D12_RESOURCE_FLAG_DENY_SHADER_RESOURCE");
            return error.Unsupported;
        }
        switch (policy.classifyExternalFormat(res_desc.Format)) {
            .single_plane => {},
            .nv12 => {
                if (!allow_nv12) {
                    diag.set("directx: DXGI_FORMAT_NV12 is not a single-plane format: import it with ggfx_image_import_d3d_texture_nv12");
                    return error.Unsupported;
                }
                if (!self.supports_nv12) {
                    diag.set("directx: the device cannot sample DXGI_FORMAT_NV12 textures");
                    return error.Unsupported;
                }
                if (!policy.validNV12Size(res_desc.Width, res_desc.Height, d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION)) {
                    diag.print("directx: external NV12 texture dimensions {d}x{d} must be even and at least 2x2", .{ res_desc.Width, res_desc.Height });
                    return error.InvalidArgument;
                }
            },
            .unsupported => {
                diag.print("directx: unsupported external texture DXGI_FORMAT {d}", .{res_desc.Format});
                return error.Unsupported;
            },
        }

        var wait_fence: ?*d3d12.ID3D12Fence = null;
        if (desc.fence != 0) {
            const fence_usize = std.math.cast(usize, desc.fence) orelse {
                diag.set("directx: D3D shared fence handle overflows pointer width");
                return error.InvalidArgument;
            };
            const fence_handle: win32.HANDLE = @ptrFromInt(fence_usize);
            var raw_fence: ?*anyopaque = null;
            const fence_hr = self.device.openSharedHandle(fence_handle, &d3d12.IID_ID3D12Fence, &raw_fence);
            if (win32.failed(fence_hr) or raw_fence == null) {
                return self.diagnoseError(fence_hr, "OpenSharedHandle(ID3D12Fence)", diag);
            }
            wait_fence = @ptrCast(@alignCast(raw_fence.?));
        }

        return .{
            .tex = tex,
            .width = @intCast(res_desc.Width),
            .height = res_desc.Height,
            .format = res_desc.Format,
            .wait_fence = wait_fence,
        };
    }

    /// Makes the backing of `opened`, of `plane_refs` images, which takes over its texture and
    /// its fence, and counts `release_token` as outstanding. Nothing is left to undo if it fails.
    fn createExternalBacking(
        self: *Backend,
        opened: *const OpenedD3DTexture,
        desc: *const abi.D3DTextureDesc,
        release_token: u64,
        plane_refs: u32,
    ) Error!*ExternalBacking {
        // Maintain infallible token-retirement capacity invariant:
        // retired_release_tokens.capacity >= retired.items.len + outstanding_nonzero_tokens.
        if (release_token != 0) {
            self.retired_release_tokens.ensureUnusedCapacity(
                self.gpa,
                self.outstanding_release_tokens + 1,
            ) catch return error.OutOfMemory;
        }
        const backing = self.gpa.create(ExternalBacking) catch return error.OutOfMemory;
        backing.* = .{
            .resource = opened.tex,
            .state = d3d12.D3D12_RESOURCE_STATE_COMMON,
            .wait_fence = opened.wait_fence,
            .wait_value = desc.fence_value,
            .wait_pending = opened.wait_fence != null,
            .release_token = release_token,
            .plane_refs = plane_refs,
        };
        if (release_token != 0) {
            self.outstanding_release_tokens += 1;
        }
        return backing;
    }

    /// Undoes `createExternalBacking` for an import that fails after it, leaving the texture and
    /// the fence to their `OpenedD3DTexture`, and the token as if it had never been given.
    fn discardExternalBacking(self: *Backend, backing: *ExternalBacking) void {
        if (backing.release_token != 0) {
            std.debug.assert(self.outstanding_release_tokens > 0);
            self.outstanding_release_tokens -= 1;
        }
        self.gpa.destroy(backing);
    }

    /// Registers `opened`, a texture of one plane of RGBA or BGRA, as image `id`.
    fn registerExternalSinglePlane(
        self: *Backend,
        id: u32,
        opened: *const OpenedD3DTexture,
        desc: *const abi.D3DTextureDesc,
        release_token: u64,
        diag: *Diag,
    ) Error!void {
        const req_opaque = (desc.flags & abi.external_image_flag_opaque) != 0;
        var swap_rb = false;
        var opaque_alpha = req_opaque;
        switch (opened.format) {
            dxgi.DXGI_FORMAT_B8G8R8A8_UNORM => {
                swap_rb = true;
            },
            dxgi.DXGI_FORMAT_B8G8R8X8_UNORM => {
                swap_rb = true;
                opaque_alpha = true;
            },
            dxgi.DXGI_FORMAT_R8G8B8A8_UNORM => {},
            else => {
                diag.print("directx: unsupported external texture DXGI_FORMAT {d}", .{opened.format});
                return error.Unsupported;
            },
        }

        const cpu_srv = try self.descriptors.createImageSrvWithFormat(
            self.gpa,
            self.device,
            opened.tex,
            opened.format,
            opaque_alpha,
            0,
            diag,
        );
        errdefer self.descriptors.freeImageSrv(cpu_srv);

        const backing = try self.createExternalBacking(opened, desc, release_token, 1);
        errdefer self.discardExternalBacking(backing);

        try self.images.put(self.gpa, id, .{
            .width = opened.width,
            .height = opened.height,
            .internal_width = opened.width,
            .internal_height = opened.height,
            .format = .rgba8,
            .is_screen = false,
            .is_external = true,
            .ext_dxgi_format = opened.format,
            .ext_opaque = opaque_alpha,
            .ext = backing,
            .readback_swap_rb = swap_rb,
            .readback_force_opaque = opaque_alpha,
            .surface_handle = 0,
            .resource = opened.tex,
            .state = d3d12.D3D12_RESOURCE_STATE_COMMON,
            .cpu_srv = cpu_srv,
            .cpu_rtv = null,
        });
    }

    /// Imports a texture of one plane. An NV12 texture has two, and is refused: it is imported
    /// with `importD3DTextureNV12`.
    pub fn importD3DTextureImage(
        self: *Backend,
        id: u32,
        desc: *const abi.D3DTextureDesc,
        release_token: u64,
        out_width: *u32,
        out_height: *u32,
        diag: *Diag,
    ) Error!void {
        if (id == 0) {
            diag.set("directx: image_id must not be 0");
            return error.InvalidArgument;
        }
        if (self.images.contains(id)) {
            diag.print("directx: image_id {d} already exists", .{id});
            return error.DuplicateHandle;
        }
        const opened = try self.openD3DTexture(desc, false, diag);
        errdefer opened.release();

        try self.registerExternalSinglePlane(id, &opened, desc, release_token, diag);
        out_width.* = opened.width;
        out_height.* = opened.height;
    }

    /// Imports a texture of one plane as `y_id` alone, or a `DXGI_FORMAT_NV12` one as `y_id`,
    /// its Y plane, and `uv_id`, its chroma plane, over one backing. `out` tells which: the
    /// chroma size is 0 for a texture of one plane. Neither ID nor `release_token` is registered
    /// on an error.
    pub fn importD3DTextureNV12(
        self: *Backend,
        y_id: u32,
        uv_id: u32,
        desc: *const abi.D3DTextureDesc,
        release_token: u64,
        out: *abi.ExternalNV12Out,
        diag: *Diag,
    ) Error!void {
        if (y_id == 0 or uv_id == 0 or y_id == uv_id) {
            diag.set("directx: y_image_id and uv_image_id must be two image IDs, neither 0");
            return error.InvalidArgument;
        }
        // Both must be unused, whatever the texture turns out to be: an image in the way of
        // either stays as it is.
        for ([_]u32{ y_id, uv_id }) |id| {
            if (self.images.contains(id)) {
                diag.print("directx: image_id {d} already exists", .{id});
                return error.DuplicateHandle;
            }
        }
        const opened = try self.openD3DTexture(desc, true, diag);
        errdefer opened.release();

        if (policy.classifyExternalFormat(opened.format) != .nv12) {
            try self.registerExternalSinglePlane(y_id, &opened, desc, release_token, diag);
            out.width = opened.width;
            out.height = opened.height;
            out.uv_width = 0;
            out.uv_height = 0;
            out.yuv_matrix = 0;
            out.yuv_range = 0;
            return;
        }

        // An NV12 texture `openD3DTexture` lets through is one the device samples, of an even size.
        const uv_width = opened.width / 2;
        const uv_height = opened.height / 2;

        // The planes are the plane slices of the resource: 0 is Y, 1 the chroma. NV12 has no
        // alpha, so the opaque flag says nothing of it.
        const y_srv = try self.descriptors.createImageSrvWithFormat(
            self.gpa,
            self.device,
            opened.tex,
            dxgi.DXGI_FORMAT_R8_UNORM,
            false,
            0,
            diag,
        );
        errdefer self.descriptors.freeImageSrv(y_srv);
        const uv_srv = try self.descriptors.createImageSrvWithFormat(
            self.gpa,
            self.device,
            opened.tex,
            dxgi.DXGI_FORMAT_R8G8_UNORM,
            false,
            1,
            diag,
        );
        errdefer self.descriptors.freeImageSrv(uv_srv);

        const backing = try self.createExternalBacking(&opened, desc, release_token, 2);
        errdefer self.discardExternalBacking(backing);

        try self.images.put(self.gpa, y_id, .{
            .width = opened.width,
            .height = opened.height,
            .internal_width = opened.width,
            .internal_height = opened.height,
            .format = .rgba8,
            .is_screen = false,
            .is_external = true,
            .is_nv12_plane = true,
            .ext_dxgi_format = dxgi.DXGI_FORMAT_R8_UNORM,
            .ext = backing,
            .surface_handle = 0,
            .resource = opened.tex,
            .state = d3d12.D3D12_RESOURCE_STATE_COMMON,
            .cpu_srv = y_srv,
            .cpu_rtv = null,
        });
        errdefer _ = self.images.remove(y_id) catch unreachable;
        try self.images.put(self.gpa, uv_id, .{
            .width = uv_width,
            .height = uv_height,
            .internal_width = uv_width,
            .internal_height = uv_height,
            .format = .rgba8,
            .is_screen = false,
            .is_external = true,
            .is_nv12_plane = true,
            .ext_dxgi_format = dxgi.DXGI_FORMAT_R8G8_UNORM,
            .ext = backing,
            .surface_handle = 0,
            .resource = opened.tex,
            .state = d3d12.D3D12_RESOURCE_STATE_COMMON,
            .cpu_srv = uv_srv,
            .cpu_rtv = null,
        });

        // A texture says nothing of its color matrix or range.
        out.width = opened.width;
        out.height = opened.height;
        out.uv_width = uv_width;
        out.uv_height = uv_height;
        out.yuv_matrix = 0;
        out.yuv_range = 0;
    }

    pub fn pollRetiredExternalImages(
        self: *Backend,
        out_tokens: []u64,
        diag: *Diag,
    ) Error!u32 {
        self.pollCompletedSerial();
        if (self.isDeviceLost()) {
            return self.checkDeviceRemovedOr(error.DeviceLost, "pollRetiredExternalImages", diag);
        }
        self.reclaimCompletedDeferred();
        const n = @min(out_tokens.len, self.retired_release_tokens.items.len);
        if (n == 0) return 0;
        const start = self.retired_release_tokens.items.len - n;
        @memcpy(out_tokens[0..n], self.retired_release_tokens.items[start..]);
        self.retired_release_tokens.shrinkRetainingCapacity(start);
        return @intCast(n);
    }

    pub fn submitWouldWait(self: *const Backend) bool {
        const slot = &self.slots_unguarded[self.frame_index];
        if (slot.ready) return false;
        const fresh_completed = self.timeline_fence.getCompletedValue();
        return policy.submitWouldWaitOnSlot(slot.ready, slot.submitted_serial, fresh_completed);
    }

    pub fn activeSharedArenaInfo(self: *const Backend) upload_arena.SharedArenaInfo {
        const tracked = self.shared_upload orelse return .{};
        if (self.shared_arena_id == 0) return .{};
        const cap = std.math.cast(usize, tracked.buf.size) orelse return .{};
        return .{
            .arena_id = self.shared_arena_id,
            .capacity = cap,
            .vertex_alignment = upload_arena.default_vertex_alignment,
        };
    }

    pub fn maxImageSize(self: *const Backend) u32 {
        _ = self;
        return d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION;
    }

    pub fn surfaceScreenImageId(self: *Backend, handle: u64) u32 {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        return if (self.surfaces.getOpt(handle)) |slot| slot.*.screen_image_id else 0;
    }

    pub fn rollbackNewImage(
        self: *Backend,
        id: u32,
        surface_handle: u64,
        prev_screen_image_id: u32,
    ) Error!void {
        const img = try self.images.remove(id);
        if (img.is_screen) {
            const target_surface = if (surface_handle != 0) surface_handle else img.surface_handle;
            self.surfaces_lock.lock();
            if (self.surfaces.getOpt(target_surface)) |surf_slot| {
                const surf = surf_slot.*;
                if (surf.screen_image_id == id) {
                    if (prev_screen_image_id != 0) {
                        if (self.images.getOpt(prev_screen_image_id)) |prev_img| {
                            surf.screen_image_id = prev_screen_image_id;
                            surf.screen_width = prev_img.width;
                            surf.screen_height = prev_img.height;
                            if (surf.swapchain) |*sc| {
                                if (!sc.isCompatibleWithSize(prev_img.width, prev_img.height)) {
                                    sc.invalidateBackBuffers();
                                }
                            }
                        } else {
                            surf.screen_image_id = 0;
                        }
                    } else {
                        surf.screen_image_id = 0;
                    }
                }
            }
            self.surfaces_lock.unlock();
            self.bound_rtv = 0;
            self.bound_dsv = 0;
            return;
        }

        if (img.cpu_rtv) |rtv| {
            if (self.bound_rtv == rtv.handle.ptr) {
                self.bound_rtv = 0;
            }
        }
        if (img.cpu_dsv) |dsv| {
            if (self.bound_dsv == dsv.handle.ptr) {
                self.bound_dsv = 0;
            }
        }
        if (img.cpu_srv) |srv| {
            self.descriptors.invalidateSrcHandle(srv.handle.ptr);
            self.bound_srv_table_gpu = 0;
        }

        if (self.batch_new_images > 0) {
            self.batch_new_images -= 1;
        }

        // Route descriptor recycling through the pre-reserved deferred_images slot so rollback
        // stays zero-allocation and wait-free. When no GPU work was submitted in this batch, COM
        // textures can be released immediately without waiting for frame reclamation.
        // An external image does not own its texture: its backing does, and goes the same way.
        const owned_res = if (img.ext == null) img.resource else null;
        if (!self.batch_had_submit) {
            if (img.depth_resource) |dres| _ = dres.release();
            if (owned_res) |res| _ = res.release();
            self.slots_unguarded[self.batch_slot_index].deferred_images.appendAssumeCapacity(.{
                .resource = null,
                .cpu_srv = img.cpu_srv,
                .cpu_rtv = img.cpu_rtv,
                .depth_resource = null,
                .cpu_dsv = img.cpu_dsv,
                .ext = img.ext,
                .stamp = .{ .serial = 0, .awaiting_submit = false },
            });
        } else {
            self.slots_unguarded[self.batch_slot_index].deferred_images.appendAssumeCapacity(.{
                .resource = owned_res,
                .ext = img.ext,
                .cpu_srv = img.cpu_srv,
                .cpu_rtv = img.cpu_rtv,
                .depth_resource = img.depth_resource,
                .cpu_dsv = img.cpu_dsv,
                .stamp = policy.stampDeferred(self.cmd_list_open, self.cmd_list_has_work, self.last_submitted_serial),
            });
        }
    }

    inline fn markDeviceLost(self: *Backend) void {
        self.device_lost.store(true, .release);
    }

    pub fn endBatch(self: *Backend, mode: abi.FlushMode, res: *abi.SubmitResult, diag: *Diag) Error!void {
        self.submits += 1;
        res.* = std.mem.zeroes(abi.SubmitResult);

        switch (mode) {
            .intermediate => {
                if (self.cmd_list_open) {
                    try self.closeAndExecuteCmdList(diag);
                }
                self.reclaimRetiredShared();
                self.reclaimCompletedDeferred();
                const cur_slot = &self.slots_unguarded[self.frame_index];
                // The upload ring reclaims its own space and retired buffers by completed serial, so
                // its growth is bounded by in-flight data even without frame boundaries; release
                // retired ring buffers whose command lists already finished (non-blocking).
                if (cur_slot.ready) {
                    cur_slot.upload_ring.reclaimRetired(self.last_completed_serial, &self.activeGeometryRanges());
                }
                // Backstop against unbounded retired buffer, deferred-disposal, or command-allocator
                // growth during long intermediate-only sequences.
                const need_backstop = (cur_slot.ready and cur_slot.upload_ring.retiredCount() >= 16) or
                    self.retired_shared.count() >= 16 or
                    self.totalDeferredCount() >= policy.deferred_backstop_threshold or
                    self.cmd_alloc_pool.allBusyAndOverLimit(self.last_completed_serial);
                if (need_backstop) {
                    self.waitForQueueIdle(diag) catch |err| {
                        self.markDeviceLost();
                        return err;
                    };
                    if (cur_slot.ready) {
                        cur_slot.upload_ring.releaseRetiredExcept(&self.activeGeometryRanges());
                    }
                }
            },
            .end_frame => {
                if (self.cmd_list_open) {
                    try self.closeAndExecuteCmdList(diag);
                }
                try self.advanceFrameSlot(diag);
                self.completed_frames += 1;
            },
            .present => {
                // 1. Pre-reserve snapshot capacity before executing the command list so
                // Present() can run without holding surfaces_lock and cannot OOM post-submit.
                var drawn_count: usize = 0;
                self.surfaces_lock.lock();
                var count_it = self.surfaces.iterator();
                while (count_it.next()) |entry| {
                    if (entry.value.*.drawn) drawn_count += 1;
                }
                const surface_count = self.surfaces.liveCount();
                self.surfaces_lock.unlock();

                self.present_snapshot.ensureTotalCapacity(self.gpa, drawn_count) catch return error.OutOfMemory;
                self.present_snapshot.clearRetainingCapacity();
                self.sync_snapshot.ensureTotalCapacity(self.gpa, surface_count) catch return error.OutOfMemory;
                self.sync_snapshot.clearRetainingCapacity();
                self.retry_snapshot.ensureTotalCapacity(self.gpa, surface_count) catch return error.OutOfMemory;
                self.retry_snapshot.clearRetainingCapacity();

                var needs_present_barrier = false;
                self.surfaces_lock.lock();
                var snap_it = self.surfaces.iterator();
                while (snap_it.next()) |entry| {
                    const surf = entry.value.*;
                    // Hooks requested from now on are for the next present.
                    surf.late = false;
                    // A surface created since the count has no hook of this frame; it keeps its
                    // request for the next one.
                    if (surf.dcomp != null and self.sync_snapshot.items.len < self.sync_snapshot.capacity) {
                        if (surf.sync_requested.swap(false, .acq_rel)) surf.sync_present = true;
                        if (surf.sync_present) self.sync_snapshot.appendAssumeCapacity(surf);
                    }
                    if (!surf.drawn) {
                        const retry = if (surf.swapchain) |*sc| sc.retry_commit else false;
                        if (retry and self.retry_snapshot.items.len < self.retry_snapshot.capacity) {
                            self.retry_snapshot.appendAssumeCapacity(surf);
                        }
                        continue;
                    }
                    self.present_snapshot.appendAssumeCapacity(surf);
                    if (surf.swapchain) |*sc| {
                        if (sc.hasValidBackBuffer() and sc.currentState() != d3d12.D3D12_RESOURCE_STATE_PRESENT) {
                            needs_present_barrier = true;
                        }
                    }
                }
                self.surfaces_lock.unlock();

                // Open the command list before mutating any tracked swapchain state so a
                // failed reset cannot leave tracked states ahead of the GPU.
                if (needs_present_barrier) {
                    // Validate every target back buffer before mutating any tracked state.
                    for (self.present_snapshot.items) |surf| {
                        if (surf.swapchain) |*sc| {
                            if (sc.hasValidBackBuffer() and sc.currentState() != d3d12.D3D12_RESOURCE_STATE_PRESENT) {
                                _ = try sc.currentResource();
                            }
                        }
                    }

                    try self.ensureCmdListOpen(diag);

                    var barriers: [16]d3d12.D3D12_RESOURCE_BARRIER = undefined;
                    var barrier_count: usize = 0;

                    for (self.present_snapshot.items) |surf| {
                        if (surf.swapchain) |*sc| {
                            if (!sc.hasValidBackBuffer()) continue;
                            const cur_state = sc.currentState();
                            if (cur_state != d3d12.D3D12_RESOURCE_STATE_PRESENT) {
                                const res_ptr = try sc.currentResource();
                                if (barrier_count == barriers.len) {
                                    self.cmd_list.resourceBarrier(barriers[0..barrier_count]);
                                    self.cmd_list_has_work = true;
                                    barrier_count = 0;
                                }
                                barriers[barrier_count] = d3d12.D3D12_RESOURCE_BARRIER.transition(
                                    res_ptr,
                                    cur_state,
                                    d3d12.D3D12_RESOURCE_STATE_PRESENT,
                                );
                                sc.setCurrentState(d3d12.D3D12_RESOURCE_STATE_PRESENT);
                                barrier_count += 1;
                            }
                        }
                    }

                    if (barrier_count > 0) {
                        self.cmd_list.resourceBarrier(barriers[0..barrier_count]);
                        self.cmd_list_has_work = true;
                    }
                }

                // 2. Close and execute command list.
                if (self.cmd_list_open) {
                    try self.closeAndExecuteCmdList(diag);
                }

                // The command list has executed: this batch is committed from here on. Every
                // image it created and every command it recorded is live on the GPU, so no
                // per-window failure below may be reported as a batch error (the caller would roll
                // back already-committed handles). Only device loss is returned, and it is terminal.

                // 3. Present drawn swapchains with surfaces_lock completely released so blocking
                // DXGI Present() cannot deadlock against window-thread message handling.
                // Continue across remaining windows even if one Present fails. A non-device-lost
                // Present failure is latched on that surface (back buffers invalidated); its next
                // screen draw recreates the buffers via ResizeBuffers, and only that surface reports
                // the error (GGFX_ERR_SURFACE_LOST or the ResizeBuffers failure) if recovery fails.
                var presented: u32 = 0;
                var all_occluded = true;
                self.sync_occluded = true;
                var waited = false;
                var device_lost_err: ?Error = null;
                var scratch_diag = Diag.none();

                for (self.present_snapshot.items) |surf| {
                    surf.drawn = false;
                    if (surf.swapchain) |*sc| {
                        const was_occluded = sc.occluded;
                        const target_diag = if (device_lost_err == null) diag else &scratch_diag;
                        if (surf.sync_present) {
                            // Wait for the compositor to process the last commit, which comes once
                            // per vertical blank, instead of for the vertical blank. By then, it has
                            // also let go of the swapchain that the commit replaced, which this frame
                            // might be in. If the compositor makes no frames, the wait gives up, and
                            // that swapchain might still be shown. As for a frame in the shown one,
                            // finishSyncPresent then presents right before it commits.
                            const processed = surf.dcomp.?.waitForCommit();
                            if (!sc.attach_pending or !processed) {
                                surf.present_after_hooks = true;
                                if (!was_occluded) all_occluded = false;
                                presented += 1;
                                continue;
                            }
                        }
                        const wait_for_vsync = !waited and !surf.sync_present;
                        if (sc.present(wait_for_vsync, target_diag)) |visible| {
                            if (visible) {
                                all_occluded = false;
                                self.sync_occluded = false;
                            }
                            waited = policy.nextVsyncWaited(waited, visible, wait_for_vsync);
                            presented += 1;
                        } else |err| {
                            if (err == error.DeviceLost or win32.failed(self.device.getDeviceRemovedReason())) {
                                if (device_lost_err == null) device_lost_err = error.DeviceLost;
                            } else {
                                sc.invalidateBackBuffers();
                            }
                        }
                    }
                }

                // Show the new and the resized DirectComposition swapchains, now that their frames
                // are presented. A new one needs its frame finished by the GPU first. Like a failed
                // Present, a failed commit is not a batch error: the visual keeps showing the
                // swapchain it had, and the next present tries again, even if it is another surface's.
                // The host gets to know of it with result_composition_failed.
                if (device_lost_err == null) {
                    for (self.present_snapshot.items) |surf| {
                        if (surf.swapchain == null) continue;
                        if (!surf.swapchain.?.attach_ready and !surf.present_after_hooks) continue;
                        self.waitForQueueIdle(diag) catch {
                            device_lost_err = error.DeviceLost;
                        };
                        break;
                    }
                }
                if (device_lost_err == null) {
                    for ([_][]const *Surface{ self.present_snapshot.items, self.retry_snapshot.items }) |surfs| {
                        for (surfs) |surf| {
                            if (surf.dcomp == null or surf.swapchain == null or surf.sync_present) continue;
                            var commit_diag_buf: [256]u8 = undefined;
                            var commit_diag = Diag.init(&commit_diag_buf, commit_diag_buf.len);
                            surf.swapchain.?.commitComposition(&surf.dcomp.?, &self.surfaces_lock, &commit_diag) catch |err| {
                                if (err == error.DeviceLost or win32.failed(self.device.getDeviceRemovedReason())) {
                                    if (device_lost_err == null) diag.set(commit_diag.slice());
                                    device_lost_err = error.DeviceLost;
                                } else if (res.flags & abi.result_composition_failed == 0) {
                                    res.flags |= abi.result_composition_failed;
                                    diag.set(commit_diag.slice());
                                }
                            };
                        }
                    }
                }

                // Leave the commits of the surfaces with hooks to finishSyncPresent. The caller runs
                // the hooks first, on the main thread and without any lock of the driver.
                if (device_lost_err == null and self.sync_snapshot.items.len > 0) {
                    self.surfaces_lock.lock();
                    for (self.sync_snapshot.items) |surf| surf.dcomp.?.hold_host_commits = true;
                    self.surfaces_lock.unlock();
                    res.flags |= abi.result_needs_main_thread_present;
                }

                if (presented > 0) {
                    self.occluded.store(all_occluded, .release);
                } else {
                    self.occluded.store(false, .release);
                }
                res.presented_surfaces = presented;

                // 4. Always signal current frame fence and advance frame slot for the already
                // executed command list, even if one of multiple windows failed Present().
                // advanceFrameSlot() marks the device lost on failure; never let a recoverable
                // Present() error mask a fatal advanceFrameSlot() error.
                var adv_diag_buf: [256]u8 = undefined;
                var adv_diag = Diag.init(&adv_diag_buf, adv_diag_buf.len);
                const adv_res = self.advanceFrameSlot(&adv_diag);
                if (adv_res) |_| {
                    self.completed_frames += 1;
                } else |adv_err| {
                    if (device_lost_err) |p_err| {
                        self.markDeviceLost();
                        return self.checkDeviceRemovedOr(p_err, "Present", diag);
                    }
                    if (adv_diag.len > 0) {
                        diag.set(adv_diag.slice());
                    }
                    return self.checkDeviceRemovedOr(adv_err, "advanceFrameSlot", diag);
                }

                if (device_lost_err) |p_err| {
                    self.markDeviceLost();
                    return self.checkDeviceRemovedOr(p_err, "Present", diag);
                }
            },
        }

        self.batch_new_images = 0;
        self.batch_had_submit = false;
        res.completed_frames = self.completed_frames;
        if (self.occluded.load(.acquire)) {
            res.flags |= abi.result_occluded;
        }
    }

    pub fn setVertices(self: *Backend, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        if (vertices.len == 0 or indices.len == 0) {
            return;
        }
        const v_bytes = std.mem.sliceAsBytes(vertices);
        const i_bytes = std.mem.sliceAsBytes(indices);

        const slot = try self.readySlot(diag);
        // Unpin obsolete active geometry before allocating new buffers so completed chunks
        // and retired upload buffers holding only the previous geometry can be reclaimed
        // immediately instead of triggering an unnecessary ring growth (O5). Open-CL uses are
        // protected by `dirty`/`awaiting_submit`, in-flight GPU work by `serial`, and `v_alloc`
        // dirties its own chunk before `i_alloc` runs.
        self.active_buffers_valid = false;
        self.active_vbv = .{};
        self.active_ibv = .{};

        const ring = &slot.upload_ring;
        const v_alloc = try ring.alloc(self.gpa, self.device, v_bytes.len, upload.vb_ib_alignment, self.ringSync(), diag);
        @memcpy(v_alloc.cpu_ptr[0..v_bytes.len], v_bytes);

        const i_alloc = try ring.alloc(self.gpa, self.device, i_bytes.len, upload.vb_ib_alignment, self.ringSync(), diag);
        @memcpy(i_alloc.cpu_ptr[0..i_bytes.len], i_bytes);

        self.active_vbv = .{
            .BufferLocation = v_alloc.gpu_addr,
            .SizeInBytes = @intCast(v_bytes.len),
            .StrideInBytes = pipeline.vertex_stride_bytes,
        };
        self.active_ibv = .{
            .BufferLocation = i_alloc.gpu_addr,
            .SizeInBytes = @intCast(i_bytes.len),
            .Format = dxgi.DXGI_FORMAT_R32_UINT,
        };
        self.active_buffers_valid = true;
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
        const tracked = self.shared_upload orelse {
            diag.set("directx: no active shared upload arena");
            return error.InvalidArgument;
        };
        if (arena_id == 0 or arena_id != self.shared_arena_id) {
            diag.print("directx: invalid or stale shared upload arena_id {d}", .{arena_id});
            return error.InvalidArgument;
        }
        const cap: usize = @intCast(tracked.buf.size);
        if (!upload_arena.validateSharedRange(v_offset, v_bytes, upload_arena.default_vertex_alignment, cap)) {
            diag.set("directx: shared vertex slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(i_offset, i_bytes, @alignOf(u32), cap)) {
            diag.set("directx: shared index slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        // Ensure the current frame slot is ready (which clears stale active buffers from the
        // prior frame) BEFORE setting the new shared vertex/index buffer views.
        _ = try self.readySlot(diag);

        self.active_vbv = .{
            .BufferLocation = tracked.buf.gpu_base + v_offset,
            .SizeInBytes = v_bytes,
            .StrideInBytes = pipeline.vertex_stride_bytes,
        };
        self.active_ibv = .{
            .BufferLocation = tracked.buf.gpu_base + i_offset,
            .SizeInBytes = i_bytes,
            .Format = dxgi.DXGI_FORMAT_R32_UINT,
        };
        self.active_buffers_valid = true;
        self.uploaded_bytes += @as(u64, v_bytes) + @as(u64, i_bytes);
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
        if (w == 0 or h == 0 or w > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION or h > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION) {
            diag.print("directx: invalid image dimensions {d}x{d}", .{ w, h });
            return error.InvalidArgument;
        }
        const int_w = if (iw > 0) iw else w;
        const int_h = if (ih > 0) ih else h;
        if (int_w > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION or int_h > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION) {
            diag.print("directx: invalid internal image dimensions {d}x{d}", .{ int_w, int_h });
            return error.InvalidArgument;
        }
        const dxgi_fmt: dxgi.DXGI_FORMAT = switch (fmt) {
            .rgba8 => dxgi.DXGI_FORMAT_R8G8B8A8_UNORM,
            .a8 => dxgi.DXGI_FORMAT_R8_UNORM,
        };

        const heap_props = d3d12.D3D12_HEAP_PROPERTIES{
            .Type = d3d12.D3D12_HEAP_TYPE_DEFAULT,
            .CPUPageProperty = d3d12.D3D12_CPU_PAGE_PROPERTY_UNKNOWN,
            .MemoryPoolPreference = d3d12.D3D12_MEMORY_POOL_UNKNOWN,
            .CreationNodeMask = 1,
            .VisibleNodeMask = 1,
        };
        const res_desc = d3d12.D3D12_RESOURCE_DESC{
            .Dimension = d3d12.D3D12_RESOURCE_DIMENSION_TEXTURE2D,
            .Alignment = 0,
            .Width = int_w,
            .Height = int_h,
            .DepthOrArraySize = 1,
            .MipLevels = 1,
            .Format = dxgi_fmt,
            .SampleDesc = .{ .Count = 1, .Quality = 0 },
            .Layout = d3d12.D3D12_TEXTURE_LAYOUT_UNKNOWN,
            .Flags = d3d12.D3D12_RESOURCE_FLAG_ALLOW_RENDER_TARGET,
        };

        const initial_state = d3d12.D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE;
        var tex_opt: ?*d3d12.ID3D12Resource = null;
        const hr = self.device.createCommittedResource(
            &heap_props,
            d3d12.D3D12_HEAP_FLAG_NONE,
            &res_desc,
            initial_state,
            null,
            &tex_opt,
        );
        if (win32.failed(hr) or tex_opt == null) {
            return self.diagnoseError(hr, "CreateCommittedResource(texture2D)", diag);
        }
        const tex = tex_opt.?;
        errdefer _ = tex.release();

        const cpu_srv = try self.descriptors.createImageSrv(self.gpa, self.device, tex, fmt, diag);
        errdefer self.descriptors.freeImageSrv(cpu_srv);

        const cpu_rtv = try self.descriptors.createImageRtv(self.gpa, self.device, tex, diag);
        errdefer self.descriptors.freeImageRtv(cpu_rtv);

        var depth_tex: ?*d3d12.ID3D12Resource = null;
        errdefer if (depth_tex) |dt| {
            _ = dt.release();
        };
        var cpu_dsv: ?descriptors.CpuDescriptorSlot = null;
        errdefer if (cpu_dsv) |dsv| {
            self.descriptors.freeImageDsv(dsv);
        };

        if (with_depth) {
            const depth_desc = d3d12.D3D12_RESOURCE_DESC{
                .Dimension = d3d12.D3D12_RESOURCE_DIMENSION_TEXTURE2D,
                .Alignment = 0,
                .Width = int_w,
                .Height = int_h,
                .DepthOrArraySize = 1,
                .MipLevels = 1,
                .Format = dxgi.DXGI_FORMAT_D32_FLOAT,
                .SampleDesc = .{ .Count = 1, .Quality = 0 },
                .Layout = d3d12.D3D12_TEXTURE_LAYOUT_UNKNOWN,
                .Flags = d3d12.D3D12_RESOURCE_FLAG_ALLOW_DEPTH_STENCIL,
            };
            const clear_val = d3d12.D3D12_CLEAR_VALUE{
                .Format = dxgi.DXGI_FORMAT_D32_FLOAT,
                .u = .{ .DepthStencil = .{ .Depth = 1.0, .Stencil = 0 } },
            };
            var dt_opt: ?*d3d12.ID3D12Resource = null;
            const d_hr = self.device.createCommittedResource(
                &heap_props,
                d3d12.D3D12_HEAP_FLAG_NONE,
                &depth_desc,
                d3d12.D3D12_RESOURCE_STATE_DEPTH_WRITE,
                &clear_val,
                &dt_opt,
            );
            if (win32.failed(d_hr) or dt_opt == null) {
                return self.diagnoseError(d_hr, "CreateCommittedResource(depth D32_FLOAT)", diag);
            }
            depth_tex = dt_opt.?;
            cpu_dsv = try self.descriptors.createImageDsv(self.gpa, self.device, depth_tex.?, diag);
        }

        self.slots_unguarded[self.batch_slot_index].deferred_images.ensureUnusedCapacity(
            self.gpa,
            self.batch_new_images + 1,
        ) catch return error.OutOfMemory;

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = int_w,
            .internal_height = int_h,
            .format = fmt,
            .is_screen = false,
            .surface_handle = 0,
            .resource = tex,
            .state = initial_state,
            .cpu_srv = cpu_srv,
            .cpu_rtv = cpu_rtv,
            .depth_resource = depth_tex,
            .cpu_dsv = cpu_dsv,
            .pending_depth_clear = with_depth,
            .clear_depth_val = 1.0,
        });
        self.batch_new_images += 1;
    }

    pub fn newScreenImage(
        self: *Backend,
        id: u32,
        surface_handle: u64,
        w: u32,
        h: u32,
        diag: *Diag,
    ) Error!void {
        if (w == 0 or h == 0 or w > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION or h > d3d12.D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION) {
            diag.print("directx: invalid screen image dimensions {d}x{d}", .{ w, h });
            return error.InvalidArgument;
        }

        // Look up the heap-pinned *Surface under surfaces_lock, then release the lock before
        // invoking DXGI CreateSwapChain / ResizeBuffers (which may dispatch Win32 messages).
        self.surfaces_lock.lock();
        const surf_opt = self.surfaces.getOpt(surface_handle);
        const surf: *Surface = if (surf_opt) |slot| slot.* else {
            self.surfaces_lock.unlock();
            diag.print("directx: unknown surface_handle 0x{x}", .{surface_handle});
            return error.UnknownHandle;
        };
        self.surfaces_lock.unlock();

        const desired_opaque = surf.target_opaque.load(.acquire);
        if (surf.swapchain == null) {
            const sc = try swapchain_mod.SwapChain.create(
                self.device,
                self.factory4,
                self.cmd_queue,
                surf.dcomp != null,
                surf.hwnd,
                w,
                h,
                self.frames_in_flight,
                self.allow_tearing,
                desired_opaque,
                self.descriptors.rtv_size,
                diag,
            );
            surf.swapchain = sc;
            surf.drawn = false;
        } else {
            const live_resizing = (surf.window_state.load(.acquire) & abi.window_live_resizing) != 0;
            if (!live_resizing) {
                _ = surf.shrink_check_pending.swap(false, .acq_rel);
                surf.swapchain.?.requestShrinkAfterNonLiveResize(w, h);
            }
            const reuse = surf.swapchain.?.canReuseBuffers(w, h);
            if ((surf.dcomp != null and surf.swapchain.?.needsAlphaModeRecreate(desired_opaque)) or
                (!reuse and surf.detachRequested()))
            {
                try self.recreateSurfaceSwapChainForOpaque(surf, w, h, desired_opaque, diag);
            } else if (!reuse) {
                try self.resizeSurfaceSwapChain(surf, w, h, diag);
            }
        }

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = w,
            .internal_height = h,
            .format = .rgba8,
            .is_screen = true,
            .surface_handle = surface_handle,
            .resource = null,
            .state = d3d12.D3D12_RESOURCE_STATE_PRESENT,
            .cpu_srv = null,
            .cpu_rtv = null,
        });

        self.surfaces_lock.lock();
        surf.screen_image_id = id;
        surf.screen_width = w;
        surf.screen_height = h;
        self.surfaces_lock.unlock();
    }

    pub fn disposeImage(self: *Backend, id: u32) Error!void {
        const img_ptr = try self.images.get(id);
        // An external image no command list has used is released at once. The planes of an NV12
        // texture are used together, as far as this goes: by their backing.
        const immediate_ext = if (img_ptr.ext) |backing| !backing.ever_used else false;
        var slot: ?*FrameSlot = null;
        if (!img_ptr.is_screen and !immediate_ext) {
            var dummy = Diag.none();
            const s = try self.readySlot(&dummy);
            s.deferred_images.ensureUnusedCapacity(self.gpa, self.batch_new_images + 1) catch return error.OutOfMemory;
            slot = s;
        }
        const img = try self.images.remove(id);
        if (img.is_screen) {
            self.surfaces_lock.lock();
            if (self.surfaces.getOpt(img.surface_handle)) |surf_slot| {
                const surf = surf_slot.*;
                if (surf.screen_image_id == id) {
                    surf.screen_image_id = 0;
                    surf.drawn = false;
                }
            }
            self.surfaces_lock.unlock();
            self.bound_rtv = 0;
            self.bound_dsv = 0;
            return;
        }

        if (img.cpu_rtv) |rtv| {
            if (self.bound_rtv == rtv.handle.ptr) {
                self.bound_rtv = 0;
            }
        }
        if (img.cpu_dsv) |dsv| {
            if (self.bound_dsv == dsv.handle.ptr) {
                self.bound_dsv = 0;
            }
        }
        if (img.cpu_srv) |srv| {
            self.descriptors.invalidateSrcHandle(srv.handle.ptr);
            self.bound_srv_table_gpu = 0;
        }

        if (immediate_ext) {
            self.releaseDeferredImage(.{
                .resource = null,
                .cpu_srv = img.cpu_srv,
                .cpu_rtv = null,
                .depth_resource = null,
                .cpu_dsv = null,
                .ext = img.ext,
            });
            return;
        }

        // An external image releases one reference of its backing, which owns the texture: the
        // backing goes once the GPU is done with the last of its images.
        slot.?.deferred_images.appendAssumeCapacity(.{
            .resource = if (img.ext == null) img.resource else null,
            .cpu_srv = img.cpu_srv,
            .cpu_rtv = img.cpu_rtv,
            .depth_resource = img.depth_resource,
            .cpu_dsv = img.cpu_dsv,
            .ext = img.ext,
            .stamp = policy.stampDeferred(self.cmd_list_open, self.cmd_list_has_work, self.last_submitted_serial),
        });
    }

    pub fn disposeShader(self: *Backend, id: u32) Error!void {
        _ = try self.shaders.get(id);
        var dummy = Diag.none();
        const slot = try self.readySlot(&dummy);
        slot.deferred_shaders.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        const sh = try self.shaders.remove(id);
        self.cache.pipeline = 0;
        self.pso_mru.reset();
        slot.deferred_shaders.appendAssumeCapacity(.{
            .shader = sh,
            .stamp = policy.stampDeferred(self.cmd_list_open, self.cmd_list_has_work, self.last_submitted_serial),
        });
    }

    pub fn disposeSurface(self: *Backend, handle: u64) Error!void {
        self.surfaces_lock.lock();
        const exists = self.surfaces.contains(handle);
        self.surfaces_lock.unlock();
        if (!exists) return error.UnknownHandle;

        // Flush pending work and wait for the queue to drain while `handle` is still registered;
        // on failure, keep ownership registered and mark device lost rather than destroy in-use state.
        var dummy = Diag.none();
        _ = try self.readySlot(&dummy);
        if (self.cmd_list_open) {
            try self.closeAndExecuteCmdList(&dummy);
        }
        self.waitForQueueIdle(&dummy) catch |err| {
            self.markDeviceLost();
            return err;
        };

        self.surfaces_lock.lock();
        const surf = self.surfaces.remove(handle) catch |err| {
            self.surfaces_lock.unlock();
            return err;
        };
        self.surfaces_lock.unlock();

        surf.deinit(self.gpa);
        self.gpa.destroy(surf);
        self.bound_rtv = 0;
        self.bound_dsv = 0;
    }

    pub fn writePixels(
        self: *Backend,
        id: u32,
        regions: []align(4) const abi.PixelsRegion,
        payload: []const u8,
        row_pitch_align: u32,
        diag: *Diag,
    ) Error!void {
        const img = try self.images.get(id);
        if (img.is_screen) {
            diag.set("directx: writePixels cannot be called on a screen image");
            return error.InvalidArgument;
        }
        if (img.is_external) {
            diag.set("directx: writePixels cannot be called on an external image");
            return error.InvalidArgument;
        }
        const tex = img.resource orelse return error.UnknownHandle;
        const bpp = img.format.bytesPerPixel();

        // Validate every region upfront before recording any GPU commands.
        const summary = try pixel_regions.validateWriteRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            row_pitch_align,
            "directx",
            diag,
        );
        if (!summary.has_non_empty) return;

        const slot = try self.readySlot(diag);
        try self.ensureCmdListOpen(diag);

        // Transition destination texture to COPY_DEST.
        if (img.state != d3d12.D3D12_RESOURCE_STATE_COPY_DEST) {
            try self.recordImgStateUndo(id, img.state);
            const rb = [1]d3d12.D3D12_RESOURCE_BARRIER{
                d3d12.D3D12_RESOURCE_BARRIER.transition(tex, img.state, d3d12.D3D12_RESOURCE_STATE_COPY_DEST),
            };
            self.cmd_list.resourceBarrier(&rb);
            img.state = d3d12.D3D12_RESOURCE_STATE_COPY_DEST;
        }

        const dxgi_fmt = img.dxgiFormat();
        const ring = &slot.upload_ring;

        // Check if payload resides inside the active GPU-mapped shared upload arena.
        var shared_res: ?*d3d12.ID3D12Resource = null;
        var shared_base_off: u64 = 0;
        var shared_size: u64 = 0;
        if (self.shared_upload) |*tracked| {
            if (payload.len > 0) {
                if (upload_arena.offsetWithin(tracked.buf.cpu_ptr, @intCast(tracked.buf.size), payload)) |off| {
                    shared_res = tracked.buf.resource;
                    shared_base_off = off;
                    shared_size = tracked.buf.size;
                }
            }
        }

        for (regions) |r| {
            const bounds = r.rect.validate(img.internal_width, img.internal_height).?;
            if (bounds.dx == 0 or bounds.dy == 0) continue;

            const dst_loc = d3d12.D3D12_TEXTURE_COPY_LOCATION.subresource(tex, 0);
            const src_box = d3d12.D3D12_BOX{
                .left = 0,
                .top = 0,
                .front = 0,
                .right = bounds.dx,
                .bottom = bounds.dy,
                .back = 1,
            };

            const src_row_pitch = pixel_regions.rowPitch(bounds.dx, bpp, row_pitch_align);
            if (shared_res) |sbuf| {
                const placed_off = shared_base_off + @as(u64, r.payload_offset);
                if ((src_row_pitch % upload.texture_pitch_alignment) == 0 and
                    (placed_off % upload.texture_placement_alignment) == 0 and
                    placed_off + r.payload_len <= shared_size)
                {
                    // Zero-copy directly from the persistently-mapped shared upload arena.
                    const src_loc = d3d12.D3D12_TEXTURE_COPY_LOCATION.placedFootprint(sbuf, .{
                        .Offset = placed_off,
                        .Footprint = .{
                            .Format = dxgi_fmt,
                            .Width = bounds.dx,
                            .Height = bounds.dy,
                            .Depth = 1,
                            .RowPitch = @intCast(src_row_pitch),
                        },
                    });
                    self.cmd_list.copyTextureRegion(&dst_loc, bounds.x0, bounds.y0, 0, &src_loc, &src_box);
                    if (self.shared_upload) |*tracked| {
                        tracked.pending_in_cmd_list = true;
                    }
                    self.uploaded_bytes += r.payload_len;
                    continue;
                }
            }

            const fp = upload.computeTextureFootprint(bounds.dx, bounds.dy, bpp);
            const staging = try ring.alloc(
                self.gpa,
                self.device,
                fp.total_bytes,
                upload.texture_placement_alignment,
                self.ringSync(),
                diag,
            );

            const src_pixels = payload[r.payload_offset .. r.payload_offset + r.payload_len];
            upload.packRowsToFootprint(
                staging.cpu_ptr,
                fp.row_pitch,
                src_pixels,
                @intCast(src_row_pitch),
                bounds.dx,
                bounds.dy,
                bpp,
            );

            const src_loc = d3d12.D3D12_TEXTURE_COPY_LOCATION.placedFootprint(staging.resource, .{
                .Offset = staging.offset,
                .Footprint = .{
                    .Format = dxgi_fmt,
                    .Width = bounds.dx,
                    .Height = bounds.dy,
                    .Depth = 1,
                    .RowPitch = fp.row_pitch,
                },
            });
            self.cmd_list.copyTextureRegion(&dst_loc, bounds.x0, bounds.y0, 0, &src_loc, &src_box);
            self.uploaded_bytes += r.payload_len;
        }

        self.cmd_list_has_work = true;
    }

    pub fn setQuads(self: *Backend, quads: []const abi.QuadInstance, diag: *Diag) Error!void {
        _ = self;
        _ = quads;
        diag.set("directx: instanced quads are not supported");
        return error.Unsupported;
    }

    pub fn setQuadsShared(self: *Backend, arena_id: u32, offset: u32, bytes: u32, diag: *Diag) Error!void {
        _ = self;
        _ = arena_id;
        _ = offset;
        _ = bytes;
        diag.set("directx: instanced quads are not supported");
        return error.Unsupported;
    }

    pub fn drawQuads(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        _ = self;
        _ = dc;
        diag.set("directx: instanced quads are not supported");
        return error.Unsupported;
    }

    pub fn drawTriangles(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        const dst = self.images.get(dc.dst) catch {
            diag.print("directx: drawTriangles unknown dst image {d}", .{dc.dst});
            return error.UnknownHandle;
        };
        if (dst.is_external) {
            diag.set("directx: drawTriangles cannot draw to an external image");
            return error.InvalidArgument;
        }
        const shader = self.shaders.get(dc.shader) catch {
            diag.print("directx: drawTriangles unknown shader {d}", .{dc.shader});
            return error.UnknownHandle;
        };

        var src_imgs: [abi.max_src_images]?*Image = @splat(null);
        for (dc.srcs, 0..) |src_id, i| {
            if (src_id == 0) continue;
            if (src_id == dc.dst) {
                diag.set("directx: destination and source images must be different");
                return error.InvalidArgument;
            }
            const src_img = self.images.get(src_id) catch {
                diag.print("directx: drawTriangles unknown src image {d}", .{src_id});
                return error.UnknownHandle;
            };
            if (src_img.is_screen) {
                diag.set("directx: sampling from a screen image is not supported");
                return error.Unsupported;
            }
            src_imgs[i] = src_img;
        }

        policy.validateDrawUserUniformCount(dc.user.len, shader.user_uniform_dwords) catch |err| {
            diag.print("directx: user uniform count ({d} dwords) does not match shader ({d} dwords)", .{
                dc.user.len,
                shader.user_uniform_dwords,
            });
            return err;
        };

        if (!policy.hasDrawableRegion(dc.regions, dst.internal_width, dst.internal_height)) return;

        if (!self.active_buffers_valid) {
            diag.set("directx: drawTriangles called before setVertices");
            return error.InvalidArgument;
        }

        const has_depth = dst.hasDepth();
        const pso_key = pipeline.PsoKey.init(dc.blend, dst.dxgiFormat(), has_depth, dc.render_state) catch |err| {
            diag.set("directx: invalid blend or render state");
            return err;
        };

        const user_cb_aligned: u32 = @max(std.mem.alignForward(u32, shader.user_cb_size, @intCast(upload.cbv_alignment)), @as(u32, @intCast(upload.cbv_alignment)));

        // Collect CPU SRV handles up front so we can check whether the tuple is already cached.
        var src_cpu_handles: [abi.max_src_images]d3d12.D3D12_CPU_DESCRIPTOR_HANDLE = undefined;
        for (src_imgs, 0..) |s_opt, i| {
            if (s_opt) |src| {
                src_cpu_handles[i] = (src.cpu_srv orelse return error.Internal).handle;
            } else {
                src_cpu_handles[i] = self.descriptors.null_srv_slot.handle;
            }
        }

        const slot = try self.readySlot(diag);

        // If the shader-visible SRV descriptor ring for this frame is exhausted and this tuple
        // is not cached, flush + wait GPU and reset the SRV ring (preserving upload_ring so
        // active_vbv/active_ibv stay valid).
        if (!self.descriptors.hasRoom(slot.index) and !self.descriptors.isCached(slot.index, src_cpu_handles)) {
            if (self.cmd_list_open) {
                try self.closeAndExecuteCmdList(diag);
            }
            try self.waitForQueueIdle(diag);
            self.descriptors.resetFrame(slot.index);
        }

        try self.ensureCmdListOpen(diag);

        // Reserve undo-log and external-tracking slots up front before mutating any tracked state.
        self.img_state_undo.ensureUnusedCapacity(self.gpa, 1 + abi.max_src_images) catch return error.OutOfMemory;
        self.ext.ensureUnusedCapacity(self.gpa, abi.max_src_images) catch return error.OutOfMemory;
        if (dst.is_screen) {
            self.surf_state_undo.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        } else if (dst.pending_depth_clear) {
            self.depth_clear_undo.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        }

        // Resolve destination resource, state, and RTV handle.
        var dst_res: *d3d12.ID3D12Resource = undefined;
        var dst_rtv: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE = undefined;
        var barriers: [1 + abi.max_src_images]d3d12.D3D12_RESOURCE_BARRIER = undefined;
        var barrier_count: usize = 0;

        if (dst.is_screen) {
            // Coalesce swapchain shrink/alpha/detach inspection with back-buffer acquisition into
            // a single `surfaces_lock` acquisition on the steady-state fast path (O4).
            self.surfaces_lock.lock();
            var surf_opt = self.surfaces.getOpt(dst.surface_handle);
            if (surf_opt == null or surf_opt.?.*.swapchain == null) {
                self.surfaces_lock.unlock();
                diag.print("directx: screen image surface 0x{x} has no swapchain", .{dst.surface_handle});
                return error.SurfaceLost;
            }
            var surf = surf_opt.?.*;
            var sc = &surf.swapchain.?;
            const live_resizing = (surf.window_state.load(.acquire) & abi.window_live_resizing) != 0;
            if (!live_resizing and surf.shrink_check_pending.swap(false, .acq_rel)) {
                sc.requestShrinkAfterNonLiveResize(dst.width, dst.height);
            }
            const desired_opaque = surf.target_opaque.load(.acquire);
            const need_alpha_recreate = !surf.drawn and surf.dcomp != null and sc.needsAlphaModeRecreate(desired_opaque);
            const need_resize = !need_alpha_recreate and ((!live_resizing and sc.shrink_requested and !surf.drawn) or !sc.buffers_valid);
            const may_detach = !surf.drawn and surf.dcomp != null and !sc.attach_pending and surf.sync_requested.load(.acquire);
            if (need_alpha_recreate or need_resize or may_detach) {
                // Slow path: unlock before DXGI/DComp calls and GPU waits.
                if (!surf.drawn) surf.late = !surf.sync_requested.load(.acquire);
                self.surfaces_lock.unlock();

                try self.applyScreenSwapChainSlowPath(
                    surf,
                    dst.width,
                    dst.height,
                    desired_opaque,
                    need_alpha_recreate,
                    need_resize,
                    may_detach,
                    diag,
                );
                try self.ensureCmdListOpen(diag);

                self.surfaces_lock.lock();
                surf_opt = self.surfaces.getOpt(dst.surface_handle);
                if (surf_opt == null or surf_opt.?.*.swapchain == null) {
                    self.surfaces_lock.unlock();
                    diag.print("directx: screen image surface 0x{x} has no swapchain", .{dst.surface_handle});
                    return error.SurfaceLost;
                }
                surf = surf_opt.?.*;
                sc = &surf.swapchain.?;
                if (!surf.drawn) {
                    surf.late = !sc.attach_pending;
                }
            } else if (!surf.drawn) {
                surf.late = !sc.attach_pending;
            }

            dst_res = sc.currentResource() catch |err| {
                self.surfaces_lock.unlock();
                diag.print("directx: screen image surface 0x{x} has no valid back buffer", .{dst.surface_handle});
                return err;
            };
            const cur_state = sc.currentState();
            const old_drawn = surf.drawn;
            const buf_idx = sc.back_buffer_index;
            if (!old_drawn or cur_state != d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET) {
                self.surf_state_undo.appendAssumeCapacity(.{
                    .handle = dst.surface_handle,
                    .buf_idx = buf_idx,
                    .old_state = cur_state,
                    .old_drawn = old_drawn,
                });
            }
            surf.drawn = true;
            dst_rtv = sc.currentRtvHandle();
            if (cur_state != d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET) {
                barriers[barrier_count] = d3d12.D3D12_RESOURCE_BARRIER.transition(
                    dst_res,
                    cur_state,
                    d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET,
                );
                sc.setCurrentState(d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET);
                barrier_count += 1;
            }
            self.surfaces_lock.unlock();
        } else {
            dst_res = dst.resource orelse return error.UnknownHandle;
            dst_rtv = (dst.cpu_rtv orelse return error.Internal).handle;
            if (dst.state != d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET) {
                self.img_state_undo.appendAssumeCapacity(.{ .id = dc.dst, .old_state = dst.state });
                barriers[barrier_count] = d3d12.D3D12_RESOURCE_BARRIER.transition(
                    dst_res,
                    dst.state,
                    d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET,
                );
                dst.state = d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET;
                barrier_count += 1;
            }
        }

        // Transition source images to PIXEL_SHADER_RESOURCE. An external one is transitioned by
        // its backing, all subresources at once: the two planes of an NV12 texture are one
        // resource, and the second of them finds it transitioned already.
        for (src_imgs, 0..) |s_opt, i| {
            if (s_opt) |src| {
                const s_res = src.resource orelse return error.UnknownHandle;
                if (src.ext) |backing| {
                    if (self.ext.transitionAssumeCapacity(backing, d3d12.D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE)) |old_state| {
                        barriers[barrier_count] = d3d12.D3D12_RESOURCE_BARRIER.transition(
                            backing.resource,
                            old_state,
                            d3d12.D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE,
                        );
                        barrier_count += 1;
                    }
                    self.ext.noteUseAssumeCapacity(backing);
                } else if (src.state != d3d12.D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE) {
                    self.img_state_undo.appendAssumeCapacity(.{ .id = dc.srcs[i], .old_state = src.state });
                    barriers[barrier_count] = d3d12.D3D12_RESOURCE_BARRIER.transition(
                        s_res,
                        src.state,
                        d3d12.D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE,
                    );
                    src.state = d3d12.D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE;
                    barrier_count += 1;
                }
            }
        }

        if (barrier_count > 0) {
            self.cmd_list.resourceBarrier(barriers[0..barrier_count]);
        }

        // Bind invariant graphics pipeline state once per command list reset.
        if (!self.invariants_set) {
            self.cmd_list.setGraphicsRootSignature(self.pipelines.root_signature);
            const heaps = [1]*d3d12.ID3D12DescriptorHeap{self.descriptors.shader_visible_heap};
            self.cmd_list.setDescriptorHeaps(&heaps);
            self.cmd_list.iaSetPrimitiveTopology(d3d12.D3D_PRIMITIVE_TOPOLOGY_TRIANGLELIST);
            self.invariants_set = true;
        }

        // Bind RTV (and optional DSV for depth-enabled offscreen targets).
        const dst_dsv_handle: ?d3d12.D3D12_CPU_DESCRIPTOR_HANDLE = if (has_depth) dst.cpu_dsv.?.handle else null;
        const dst_dsv_ptr: usize = if (dst_dsv_handle) |h| h.ptr else 0;
        if (self.bound_rtv != dst_rtv.ptr or self.bound_dsv != dst_dsv_ptr) {
            const rtvs = [1]d3d12.D3D12_CPU_DESCRIPTOR_HANDLE{dst_rtv};
            const dsv_ptr: ?*const d3d12.D3D12_CPU_DESCRIPTOR_HANDLE = if (dst_dsv_handle) |*h| h else null;
            self.cmd_list.omSetRenderTargets(&rtvs, dsv_ptr);
            self.bound_rtv = dst_rtv.ptr;
            self.bound_dsv = dst_dsv_ptr;
        } else {
            self.binds_skipped += 1;
        }

        // Fulfill deferred initial 1.0 depth clear before the first draw into a new depth image.
        if (has_depth and dst.pending_depth_clear) {
            self.depth_clear_undo.appendAssumeCapacity(dc.dst);
            dst.pending_depth_clear = false;
            self.cmd_list.clearDepthStencilView(
                dst.cpu_dsv.?.handle,
                d3d12.D3D12_CLEAR_FLAG_DEPTH,
                dst.clear_depth_val,
                0,
                &.{},
            );
        }

        // Viewport.
        const vw = dst.internal_width;
        const vh = dst.internal_height;
        if (self.cache.viewport[0] != vw or self.cache.viewport[1] != vh) {
            const vp = [1]d3d12.D3D12_VIEWPORT{.{
                .TopLeftX = 0.0,
                .TopLeftY = 0.0,
                .Width = @floatFromInt(vw),
                .Height = @floatFromInt(vh),
                .MinDepth = d3d12.D3D12_MIN_DEPTH,
                .MaxDepth = d3d12.D3D12_MAX_DEPTH,
            }};
            self.cmd_list.rsSetViewports(&vp);
            self.cache.viewport = .{ vw, vh };
        } else {
            self.binds_skipped += 1;
        }

        // Vertex & Index buffers: only mark referenced shared/upload chunks when binding a view
        // not already bound in the open command list (O4).
        if (!self.bound_vbv.eql(self.active_vbv)) {
            self.markSharedBuffersPendingForAddr(self.active_vbv.BufferLocation);
            slot.upload_ring.markUsed(self.active_vbv.BufferLocation, self.active_vbv.SizeInBytes);
            const vbvs = [1]d3d12.D3D12_VERTEX_BUFFER_VIEW{self.active_vbv};
            self.cmd_list.iaSetVertexBuffers(0, &vbvs);
            self.bound_vbv = self.active_vbv;
        } else {
            self.binds_skipped += 1;
        }
        if (!self.bound_ibv.eql(self.active_ibv)) {
            self.markSharedBuffersPendingForAddr(self.active_ibv.BufferLocation);
            slot.upload_ring.markUsed(self.active_ibv.BufferLocation, self.active_ibv.SizeInBytes);
            self.cmd_list.iaSetIndexBuffer(&self.active_ibv);
            self.bound_ibv = self.active_ibv;
        } else {
            self.binds_skipped += 1;
        }

        // PSO (1-entry MRU fast path skips hash-map lookup on unchanged shader + packed PsoKey, O3).
        if (self.pso_mru.matches(self.cache.pipeline, dc.shader, pso_key)) {
            self.binds_skipped += 1;
        } else {
            const pso = try self.pipelines.getOrCreatePsoByKey(
                self.gpa,
                self.device,
                shader,
                pso_key,
                &self.live_pipelines,
                diag,
            );
            const pso_addr = @intFromPtr(pso);
            if (self.cache.pipeline != pso_addr) {
                self.cmd_list.setPipelineState(pso);
                self.cache.pipeline = pso_addr;
            } else {
                self.binds_skipped += 1;
            }
            self.pso_mru.update(dc.shader, pso_key);
        }

        // Root Parameter [0]: Root CBV b0 (internal uniforms, 512 B = align256(288 B)).
        const ring = &slot.upload_ring;
        const internal_cb_size: usize = comptime std.mem.alignForward(usize, abi.internal_uniform_bytes, upload.cbv_alignment);
        const internal_dedup = dc.internal_version != 0 and ring.last_internal_version == dc.internal_version;
        const internal_gpu: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = if (internal_dedup)
            ring.last_internal_gpu
        else blk: {
            const src_bytes = std.mem.asBytes(dc.internal);
            if (self.sharedCbvAddress(src_bytes, internal_cb_size)) |gpu_addr| {
                ring.last_internal_version = dc.internal_version;
                ring.last_internal_gpu = gpu_addr;
                self.uploaded_bytes += src_bytes.len;
                break :blk gpu_addr;
            }
            const alloc = try ring.alloc(self.gpa, self.device, internal_cb_size, upload.cbv_alignment, self.ringSync(), diag);
            @memcpy(alloc.cpu_ptr[0..src_bytes.len], src_bytes);
            ring.last_internal_version = dc.internal_version;
            ring.last_internal_gpu = alloc.gpu_addr;
            self.uploaded_bytes += src_bytes.len;
            break :blk alloc.gpu_addr;
        };

        if (self.bound_internal_gpu != internal_gpu) {
            if (internal_dedup) {
                self.markSharedBuffersPendingForAddr(internal_gpu);
                ring.markUsed(internal_gpu, internal_cb_size);
            }
            self.cmd_list.setGraphicsRootConstantBufferView(0, internal_gpu);
            self.bound_internal_gpu = internal_gpu;
        } else {
            self.binds_skipped += 1;
        }

        // Root Parameter [1]: Root CBV b1 (user uniforms, max(align256(user_bytes), 256)).
        const user_dedup = dc.user.len != 0 and dc.user_version != 0 and
            ring.last_user_version == dc.user_version and ring.last_user_size == user_cb_aligned;
        const user_gpu: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = if (dc.user.len == 0)
            self.dummy_cbv_gpu
        else if (user_dedup)
            ring.last_user_gpu
        else blk: {
            const src_bytes = std.mem.sliceAsBytes(dc.user);
            if (self.sharedCbvAddress(src_bytes, user_cb_aligned)) |gpu_addr| {
                ring.last_user_version = dc.user_version;
                ring.last_user_gpu = gpu_addr;
                ring.last_user_size = user_cb_aligned;
                self.uploaded_bytes += src_bytes.len;
                break :blk gpu_addr;
            }
            const alloc = try ring.alloc(self.gpa, self.device, user_cb_aligned, upload.cbv_alignment, self.ringSync(), diag);
            @memcpy(alloc.cpu_ptr[0..src_bytes.len], src_bytes);
            if (shader.user_cb_size > src_bytes.len) {
                @memset(alloc.cpu_ptr[src_bytes.len..shader.user_cb_size], 0);
            }
            ring.last_user_version = dc.user_version;
            ring.last_user_gpu = alloc.gpu_addr;
            ring.last_user_size = user_cb_aligned;
            self.uploaded_bytes += src_bytes.len;
            break :blk alloc.gpu_addr;
        };

        if (self.bound_user_gpu != user_gpu) {
            if (user_dedup) {
                self.markSharedBuffersPendingForAddr(user_gpu);
                ring.markUsed(user_gpu, user_cb_aligned);
            }
            self.cmd_list.setGraphicsRootConstantBufferView(1, user_gpu);
            self.bound_user_gpu = user_gpu;
        } else {
            self.binds_skipped += 1;
        }

        // Root Parameter [2]: Descriptor Table SRV t0..t3 (PIXEL).
        const srv_res = self.descriptors.getOrAllocSrvTable(self.gpa, self.device, slot.index, src_cpu_handles);
        if (self.bound_srv_table_gpu != srv_res.gpu.ptr) {
            self.cmd_list.setGraphicsRootDescriptorTable(2, srv_res.gpu);
            self.bound_srv_table_gpu = srv_res.gpu.ptr;
        } else {
            self.binds_skipped += 1;
        }

        // Issue indexed draw calls per scissor region, clamping to the destination bounds.
        const max_w: i32 = @intCast(vw);
        const max_h: i32 = @intCast(vh);
        var idx_off = dc.index_offset;
        for (dc.regions) |r| {
            defer idx_off +%= r.index_count;
            if (r.index_count == 0) continue;

            const x0 = @max(r.rect.x0, 0);
            const y0 = @max(r.rect.y0, 0);
            const x1 = @min(r.rect.x1, max_w);
            const y1 = @min(r.rect.y1, max_h);
            if (x1 <= x0 or y1 <= y0) continue;

            const clamped = abi.Rect{ .x0 = x0, .y0 = y0, .x1 = x1, .y1 = y1 };
            if (!self.cache.scissor_valid or !self.cache.scissor.eql(clamped)) {
                const sc = [1]win32.RECT{.{
                    .left = x0,
                    .top = y0,
                    .right = x1,
                    .bottom = y1,
                }};
                self.cmd_list.rsSetScissorRects(&sc);
                self.cache.scissor = clamped;
                self.cache.scissor_valid = true;
            } else {
                self.binds_skipped += 1;
            }
            self.cmd_list.drawIndexedInstanced(r.index_count, 1, idx_off, 0, 0);
            self.draws += 1;
        }

        self.cmd_list_has_work = true;
    }

    pub fn clearDepth(self: *Backend, id: u32, depth: f32, rect: abi.Rect, diag: *Diag) Error!void {
        if (!(depth >= 0.0 and depth <= 1.0)) {
            diag.set("directx: clearDepth depth must be finite in [0, 1]");
            return error.InvalidArgument;
        }
        const img = self.images.get(id) catch {
            diag.print("directx: clearDepth unknown image {d}", .{id});
            return error.UnknownHandle;
        };
        if (!img.hasDepth()) {
            return;
        }

        const max_w: i32 = @intCast(img.internal_width);
        const max_h: i32 = @intCast(img.internal_height);
        const x0 = @max(rect.x0, 0);
        const y0 = @max(rect.y0, 0);
        const x1 = @min(rect.x1, max_w);
        const y1 = @min(rect.y1, max_h);
        if (x1 <= x0 or y1 <= y0) return;

        if (img.pending_depth_clear) {
            self.depth_clear_undo.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        }
        try self.ensureCmdListOpen(diag);

        const dsv = img.cpu_dsv.?.handle;
        const d3d_rect = [1]win32.RECT{.{
            .left = x0,
            .top = y0,
            .right = x1,
            .bottom = y1,
        }};
        const covers_full = x0 == 0 and y0 == 0 and x1 == max_w and y1 == max_h;
        if (img.pending_depth_clear) {
            self.depth_clear_undo.appendAssumeCapacity(id);
            img.pending_depth_clear = false;
            if (!covers_full) {
                // Initialize outside depth pixels to 1.0 before clearing the sub-rect so
                // pixels outside `d3d_rect` have deterministic initial depth.
                self.cmd_list.clearDepthStencilView(
                    dsv,
                    d3d12.D3D12_CLEAR_FLAG_DEPTH,
                    img.clear_depth_val,
                    0,
                    &.{},
                );
            }
        }
        const clear_rects: []const win32.RECT = if (covers_full) &.{} else &d3d_rect;
        self.cmd_list.clearDepthStencilView(
            dsv,
            d3d12.D3D12_CLEAR_FLAG_DEPTH,
            depth,
            0,
            clear_rects,
        );
        self.cmd_list_has_work = true;
    }

    pub fn setDamage(self: *Backend, surface_handle: u64, rects: ?[]align(4) const abi.Rect) Error!void {
        _ = rects;
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        _ = try self.surfaces.get(surface_handle);
    }

    pub fn createShader(self: *Backend, id: u32, desc: *const abi.ShaderDesc, diag: *Diag) Error!void {
        var shader = try self.pipelines.compileShader(self.gpa, &self.compiler_lib, desc, diag);
        errdefer shader.deinit(self.gpa, &self.live_pipelines);
        try self.shaders.put(self.gpa, id, shader);
    }

    pub fn readPixels(self: *Backend, id: u32, regions: []const abi.ReadRegion, diag: *Diag) Error!void {
        const img = try self.images.get(id);
        if (img.is_screen) {
            diag.set("directx: readPixels cannot be called on a screen image");
            return error.InvalidArgument;
        }
        if (img.is_nv12_plane) {
            diag.set("directx: readPixels cannot be called on a plane of an external NV12 image");
            return error.Unsupported;
        }
        const tex = img.resource orelse return error.UnknownHandle;
        const bpp = img.format.bytesPerPixel();

        const summary = try pixel_regions.validateReadRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            "directx",
            diag,
        );
        if (!summary.has_non_empty) return;

        const union_x0 = summary.union_x0;
        const union_y0 = summary.union_y0;
        const union_x1 = summary.union_x1;
        const union_y1 = summary.union_y1;
        const union_w = union_x1 - union_x0;
        const union_h = union_y1 - union_y0;
        const fp_desc = d3d12.D3D12_RESOURCE_DESC{
            .Dimension = d3d12.D3D12_RESOURCE_DIMENSION_TEXTURE2D,
            .Alignment = 0,
            .Width = union_w,
            .Height = union_h,
            .DepthOrArraySize = 1,
            .MipLevels = 1,
            .Format = img.dxgiFormat(),
            .SampleDesc = .{ .Count = 1, .Quality = 0 },
            .Layout = d3d12.D3D12_TEXTURE_LAYOUT_UNKNOWN,
            .Flags = if (img.is_external) d3d12.D3D12_RESOURCE_FLAG_NONE else d3d12.D3D12_RESOURCE_FLAG_ALLOW_RENDER_TARGET,
        };

        var layout: d3d12.D3D12_PLACED_SUBRESOURCE_FOOTPRINT = .{};
        var num_rows: u32 = 0;
        var row_size: u64 = 0;
        var total_bytes: u64 = 0;
        self.device.getCopyableFootprints(&fp_desc, 0, 1, 0, &layout, &num_rows, &row_size, &total_bytes);
        if (total_bytes == 0 or layout.Footprint.RowPitch == 0) {
            diag.set("directx: GetCopyableFootprints returned invalid layout");
            return error.Internal;
        }

        _ = try self.readySlot(diag);
        const rb_acq = try self.readback.acquire(self.device, total_bytes, diag);
        const readback = rb_acq.resource;
        var release_one_off_on_exit = rb_acq.one_off;
        defer if (release_one_off_on_exit) {
            _ = readback.release();
        };

        if (img.ext != null) {
            self.ext.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        }
        try self.ensureCmdListOpen(diag);

        if (img.ext) |backing| {
            if (self.ext.transitionAssumeCapacity(backing, d3d12.D3D12_RESOURCE_STATE_COPY_SOURCE)) |old_state| {
                const rb = [1]d3d12.D3D12_RESOURCE_BARRIER{
                    d3d12.D3D12_RESOURCE_BARRIER.transition(tex, old_state, d3d12.D3D12_RESOURCE_STATE_COPY_SOURCE),
                };
                self.cmd_list.resourceBarrier(&rb);
            }
            self.ext.noteUseAssumeCapacity(backing);
        } else if (img.state != d3d12.D3D12_RESOURCE_STATE_COPY_SOURCE) {
            try self.recordImgStateUndo(id, img.state);
            const rb = [1]d3d12.D3D12_RESOURCE_BARRIER{
                d3d12.D3D12_RESOURCE_BARRIER.transition(tex, img.state, d3d12.D3D12_RESOURCE_STATE_COPY_SOURCE),
            };
            self.cmd_list.resourceBarrier(&rb);
            img.state = d3d12.D3D12_RESOURCE_STATE_COPY_SOURCE;
        }

        const dst_loc = d3d12.D3D12_TEXTURE_COPY_LOCATION.placedFootprint(readback, layout);
        const src_loc = d3d12.D3D12_TEXTURE_COPY_LOCATION.subresource(tex, 0);
        const src_box = d3d12.D3D12_BOX{
            .left = union_x0,
            .top = union_y0,
            .front = 0,
            .right = union_x1,
            .bottom = union_y1,
            .back = 1,
        };
        self.cmd_list.copyTextureRegion(&dst_loc, 0, 0, 0, &src_loc, &src_box);
        self.cmd_list_has_work = true;

        // Transfer one-off readback ownership and mark readback_in_flight BEFORE calling
        // closeAndExecuteCmdList: if CommandQueue::Signal fails after ExecuteCommandLists,
        // the GPU copy may still be in flight, so the local defer must NOT release `readback`
        // prematurely and Backend retains ownership until deinit confirms idle or DeviceLost.
        if (rb_acq.one_off) {
            std.debug.assert(self.inflight_one_off_readback == null);
            self.inflight_one_off_readback = readback;
            release_one_off_on_exit = false;
        }
        self.readback_in_flight = true;

        try self.closeAndExecuteCmdList(diag);
        self.waitForQueueIdle(diag) catch |err| {
            self.markDeviceLost();
            return err;
        };
        self.readback_in_flight = false;
        if (rb_acq.one_off) {
            self.inflight_one_off_readback = null;
            release_one_off_on_exit = true;
        }

        var mapped_raw: ?*anyopaque = null;
        const read_range = d3d12.D3D12_RANGE{ .Begin = 0, .End = @intCast(total_bytes) };
        const map_hr = readback.map(0, &read_range, &mapped_raw);
        if (win32.failed(map_hr) or mapped_raw == null) {
            return self.diagnoseError(map_hr, "ID3D12Resource::Map(readback)", diag);
        }
        const write_none = d3d12.D3D12_RANGE{ .Begin = 0, .End = 0 };
        defer readback.unmap(0, &write_none);

        const src_ptr: [*]const u8 = @ptrCast(mapped_raw.?);
        const row_pitch: usize = layout.Footprint.RowPitch;
        for (regions) |r| {
            const bounds = r.rect.validate(img.internal_width, img.internal_height).?;
            if (bounds.dx == 0 or bounds.dy == 0) continue;
            upload.unpackRowsFromFootprint(
                r.dst.?,
                src_ptr,
                union_x0,
                union_y0,
                bounds.x0,
                bounds.y0,
                bounds.dx,
                bounds.dy,
                row_pitch,
                bpp,
            );
            if (img.is_external and (img.readback_swap_rb or img.readback_force_opaque)) {
                const byte_len: usize = @as(usize, bounds.dx) * @as(usize, bounds.dy) * @as(usize, bpp);
                policy.fixupExternalReadback(r.dst.?[0..byte_len], img.readback_swap_rb, img.readback_force_opaque);
            }
        }
    }

    pub fn finishForcedFrame(self: *Backend, diag: *Diag) Error!void {
        if (self.cmd_list_open) {
            try self.closeAndExecuteCmdList(diag);
        }
        self.waitForQueueIdle(diag) catch |err| {
            self.markDeviceLost();
            return err;
        };
        _ = try self.readySlot(diag);
    }

    pub fn presentOnMainThread(self: *Backend, diag: *Diag) Error!void {
        _ = self;
        _ = diag;
    }

    /// Ends a present for which `endBatch` returned `result_needs_main_thread_present`: shows the
    /// frames of the surfaces with hooks, in one commit with what the hooks changed. Called on the
    /// render thread. After a failed commit, the next present tries again, without the hooks. Returns
    /// the first failure that `DCompTree.commitResult` does not keep to itself.
    pub fn finishSyncPresent(self: *Backend, diag: *Diag) Error!void {
        var first_err: ?Error = null;
        var scratch_diag = Diag.none();
        // endBatch could only guess whether the frames that are presented here are visible.
        var presented = false;
        defer if (presented) self.occluded.store(self.sync_occluded, .release);
        defer self.sync_snapshot.clearRetainingCapacity();
        for (self.sync_snapshot.items) |surf| {
            const target_diag = if (first_err == null) diag else &scratch_diag;
            const present_now = surf.present_after_hooks;
            surf.present_after_hooks = false;
            surf.sync_present = false;
            const tree = &surf.dcomp.?;
            const res: Error!void = if (surf.swapchain) |*sc| blk: {
                if (present_now) {
                    presented = true;
                    if (sc.present(false, target_diag)) |visible| {
                        if (visible) self.sync_occluded = false;
                    } else |err| {
                        if (err == error.DeviceLost or win32.failed(self.device.getDeviceRemovedReason())) {
                            self.markDeviceLost();
                            return self.checkDeviceRemovedOr(error.DeviceLost, "Present", diag);
                        }
                        // As in endBatch, only the surface's next draw reports it.
                        sc.invalidateBackBuffers();
                    }
                    if (sc.attach_ready) try self.waitForQueueIdle(diag);
                }
                break :blk sc.commitWithHooks(tree, present_now and !sc.attach_pending, &self.surfaces_lock, target_diag);
            } else blk: {
                self.surfaces_lock.lock();
                defer self.surfaces_lock.unlock();
                break :blk tree.commitResult(tree.commit(target_diag));
            };
            res catch |err| {
                if (first_err == null) first_err = err;
            };
        }
        if (first_err) |err| return err;
    }

    pub fn createSurface(
        self: *Backend,
        desc: *const abi.SurfaceDesc,
        caps: *abi.SurfaceCaps,
        diag: *Diag,
    ) Error!u64 {
        const want_transparent = (desc.flags & abi.surface_transparent) != 0;
        const kind: abi.SurfaceKind = @fromBackingInt(@intCast(desc.kind));
        if (kind != .hwnd) {
            diag.print("directx: NewSurface needs SurfaceKindHWND, got {d}", .{desc.kind});
            return error.InvalidArgument;
        }
        if (desc.handle1 == 0) {
            diag.set("directx: HWND handle is null");
            return error.InvalidArgument;
        }
        const hwnd: win32.HWND = @ptrFromInt(@as(usize, @intCast(desc.handle1)));

        const can_dcomp = self.supports_dcomp and self.user32_lib.windowHasNoRedirectionBitmap(hwnd);
        if (want_transparent and !can_dcomp) {
            diag.set("directx: a transparent surface requires DirectComposition and WS_EX_NOREDIRECTIONBITMAP");
            return error.Unsupported;
        }

        var dcomp_tree: ?swapchain_mod.DCompTree = null;
        if (can_dcomp) {
            var dcomp_diag = Diag.none();
            if (swapchain_mod.DCompTree.init(&self.dcomp_lib, hwnd, if (want_transparent) diag else &dcomp_diag)) |tree| {
                dcomp_tree = tree;
            } else |err| {
                if (want_transparent) return err;
                // Opaque surface falls back gracefully to a plain HWND swapchain if DComp init fails.
            }
        }
        errdefer if (dcomp_tree) |*dc| dc.deinit(self.gpa);

        const surf = self.gpa.create(Surface) catch return error.OutOfMemory;
        errdefer self.gpa.destroy(surf);
        surf.* = .{
            .hwnd = hwnd,
            .dcomp = dcomp_tree,
            .target_opaque = .init(!want_transparent),
        };
        // Ownership of `dcomp_tree` moved to `surf`.
        dcomp_tree = null;
        errdefer surf.deinit(self.gpa);

        self.surfaces_lock.lock();
        const handle = self.surfaces.insert(self.gpa, surf) catch |err| {
            self.surfaces_lock.unlock();
            return err;
        };
        self.surfaces_lock.unlock();

        caps.* = .{
            .struct_size = @sizeOf(abi.SurfaceCaps),
            .flags = abi.surface_cap_flips_y | abi.surface_cap_window_state,
            .native_format = @backingInt(abi.NativeFormat.bgra8),
            .reserved = 0,
        };
        return handle;
    }

    pub fn surfaceSupportsUnderlay(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse return false;
        return slot.*.dcomp != null;
    }

    pub fn surfaceSetOpaque(self: *Backend, handle: u64, opaque_flag: bool) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse return;
        const surf = slot.*;
        if (surf.dcomp == null) return;
        surf.target_opaque.store(opaque_flag, .release);
    }

    /// Makes the next present that `endBatch` does end with `finishSyncPresent` for the surface.
    pub fn surfaceRequestMainThreadPresent(self: *Backend, handle: u64) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse return;
        const surf = slot.*;
        if (surf.dcomp == null) return;
        surf.sync_requested.store(true, .release);
    }

    /// `surfaceRequestMainThreadPresent` if the next present's frame can still wait for the hook: it
    /// has not started, or it is in a swapchain that the visual does not show. Returns whether it can.
    pub fn surfaceTrySyncPresent(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse return false;
        const surf = slot.*;
        if (surf.dcomp == null or surf.late) return false;
        surf.sync_requested.store(true, .release);
        return true;
    }

    pub fn surfaceDCompDevice(self: *Backend, handle: u64) ?*anyopaque {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse return null;
        const dc = if (slot.*.dcomp) |*t| t else return null;
        return @ptrCast(dc.device);
    }

    pub fn surfaceDCompCreateUnderlayVisual(
        self: *Backend,
        handle: u64,
        diag: *Diag,
    ) Error!*anyopaque {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse {
            diag.print("directx: unknown surface_handle 0x{x}", .{handle});
            return error.UnknownHandle;
        };
        const dc = if (slot.*.dcomp) |*t| t else {
            diag.set("directx: surface does not use DirectComposition");
            return error.Unsupported;
        };
        const vis = try dc.createUnderlayVisual(self.gpa, diag);
        return @ptrCast(vis);
    }

    pub fn surfaceDCompSetUnderlayVisualBounds(
        self: *Backend,
        handle: u64,
        visual_raw: ?*anyopaque,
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
        const ptr = visual_raw orelse {
            diag.set("directx: underlay visual is null");
            return error.InvalidArgument;
        };

        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const dc = try self.dcompTreeLocked(handle, diag);
        // The tree looks the address up before it uses it as a visual.
        try dc.setUnderlayVisualBounds(@intFromPtr(ptr), bx, by, bw, bh, cx, cy, cw, ch, visible, diag);
    }

    /// The DirectComposition tree of a surface. The caller holds `surfaces_lock`.
    fn dcompTreeLocked(self: *Backend, handle: u64, diag: *Diag) Error!*swapchain_mod.DCompTree {
        const slot = self.surfaces.getOpt(handle) orelse {
            diag.print("directx: unknown surface_handle 0x{x}", .{handle});
            return error.UnknownHandle;
        };
        return if (slot.*.dcomp) |*t| t else {
            diag.set("directx: surface does not use DirectComposition");
            return error.Unsupported;
        };
    }

    /// Puts an opaque background of the color `rgb` (0x00RRGGBB) directly behind an underlay
    /// visual, or takes it away if `has_color` is false. `visual_addr` is what the host passed as
    /// the visual: it is only compared with the surface's visuals, never used as a pointer.
    ///
    /// Like the visual's bounds, the change shows with the next commit of the tree.
    ///
    /// A new color is painted into a new swapchain, which waits for the GPU. That is done without
    /// `surfaces_lock`, for the render thread not to wait for it, so the visual is looked up again
    /// afterwards: the host may have removed it meanwhile.
    pub fn surfaceDCompSetUnderlayVisualBackground(
        self: *Backend,
        handle: u64,
        visual_addr: usize,
        has_color: bool,
        rgb: u32,
        diag: *Diag,
    ) Error!void {
        // 1. Under the lock: look the visual up, and do what needs no painting.
        var gen: u64 = 0;
        {
            self.surfaces_lock.lock();
            defer self.surfaces_lock.unlock();
            const dc = try self.dcompTreeLocked(handle, diag);
            const entry = dc.findUnderlay(visual_addr) orelse {
                diag.set("directx: unknown DirectComposition underlay visual");
                return error.UnknownHandle;
            };
            if (!has_color) return dc.removeUnderlayBackground(visual_addr, diag);
            if (entry.has_bg and entry.bg_rgb == rgb and !entry.bg_dirty) return;
            gen = entry.gen;
        }

        // 2. Without it: paint.
        const channels = dcomp.rgbChannels(rgb);
        const painted = blk: {
            self.bg_lock.lock();
            defer self.bg_lock.unlock();
            break :blk self.bg_painter.createPaintedSwapChain(self.factory4, self.device, channels[0], channels[1], channels[2], diag) catch |err| {
                if (err == error.DeviceLost) self.markDeviceLost();
                return err;
            };
        };

        // 3. Under the lock again: show it, if the visual is still there.
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const dc = self.dcompTreeLocked(handle, diag) catch |err| {
            _ = painted.sc.release();
            return err;
        };
        dc.attachUnderlayBackground(self.gpa, visual_addr, gen, painted.sc, rgb, painted.occluded, diag) catch |err| {
            _ = painted.sc.release();
            return err;
        };
    }

    pub fn surfaceDCompRemoveUnderlayVisual(
        self: *Backend,
        handle: u64,
        visual_raw: ?*anyopaque,
    ) void {
        const ptr = visual_raw orelse return;

        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse return;
        const dc = if (slot.*.dcomp) |*t| t else return;
        dc.removeUnderlayVisual(@intFromPtr(ptr));
    }

    pub fn surfaceDCompCommit(self: *Backend, handle: u64, diag: *Diag) Error!void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const slot = self.surfaces.getOpt(handle) orelse {
            diag.print("directx: unknown surface_handle 0x{x}", .{handle});
            return error.UnknownHandle;
        };
        const dc = if (slot.*.dcomp) |*t| t else {
            diag.set("directx: surface does not use DirectComposition");
            return error.Unsupported;
        };
        try dc.commitForHost(diag);
    }

    pub fn setWindowState(self: *Backend, handle: u64, flags: u32) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |slot| {
            const surf = slot.*;
            const prev = surf.window_state.swap(flags, .acq_rel);
            const was_live = (prev & abi.window_live_resizing) != 0;
            const is_live = (flags & abi.window_live_resizing) != 0;
            if (was_live and !is_live) {
                surf.shrink_check_pending.store(true, .release);
            }
        }
    }

    pub fn surfaceKept(self: *Backend, handle: u64) bool {
        _ = self;
        _ = handle;
        return false;
    }

    pub fn surfaceResetKept(self: *Backend, handle: u64) void {
        _ = self;
        _ = handle;
    }

    pub fn trim(self: *Backend, diag: *Diag) Error!void {
        _ = try self.readySlot(diag);
        if (self.cmd_list_open) {
            try self.closeAndExecuteCmdList(diag);
        }
        self.waitForQueueIdle(diag) catch |err| {
            self.markDeviceLost();
            return err;
        };

        self.active_buffers_valid = false;
        self.active_vbv = .{};
        self.active_ibv = .{};
        self.resetCmdListState();

        for (0..self.frames_in_flight) |i| {
            self.releaseDeferredForFrame(i);
            self.slots_unguarded[i].upload_ring.trim();
            self.descriptors.resetFrame(i);
            self.slots_unguarded[i].ready = true;
        }
        for (self.cmd_allocators, 0..) |ca_opt, idx| {
            if (ca_opt) |alloc| {
                if (self.cmd_alloc_pool.entries[idx].used_since_reset) {
                    const a_hr = alloc.reset();
                    if (win32.failed(a_hr)) {
                        self.markDeviceLost();
                        return self.diagnoseError(a_hr, "CommandAllocator::Reset(trim)", diag);
                    }
                    self.cmd_alloc_pool.markReset(idx);
                }
            }
        }

        // GPU is completely idle and nothing is bound: reclaim all retired shared chunks,
        // release the active shared upload arena, drain the shared chunk pool, and free readback.
        self.reclaimRetiredShared();
        std.debug.assert(self.retired_shared.count() == 0);
        if (self.shared_upload) |tracked| {
            upload.destroyMappedUploadBuffer(tracked.buf);
            self.shared_upload = null;
            self.shared_arena_id = 0;
        }
        self.shared_pool.deinit({});
        self.readback.deinit();

        // Schedule oversized DirectComposition swapchains to shrink on the next render frame
        // (never invoke ResizeBuffers directly from trim() outside a frame).
        self.surfaces_lock.lock();
        var it = self.surfaces.iterator();
        while (it.next()) |entry| {
            const surf = entry.value.*;
            if (surf.swapchain) |*sc| sc.releaseSpare();
            if ((surf.window_state.load(.acquire) & abi.window_live_resizing) != 0) continue;
            if (surf.swapchain) |*sc| {
                if (surf.screen_width > 0 and surf.screen_height > 0) {
                    sc.requestShrinkIfOversized(surf.screen_width, surf.screen_height);
                }
            }
        }
        self.surfaces_lock.unlock();
    }

    pub fn setMainThreadMode(self: *Backend, mode: u32) void {
        _ = self;
        _ = mode;
    }

    pub fn isOccluded(self: *Backend) bool {
        return self.occluded.load(.acquire);
    }

    pub fn acquireUploadArena(
        self: *Backend,
        min_bytes: u64,
        out_arena: *abi.UploadArena,
        diag: *Diag,
    ) Error!void {
        if (min_bytes > upload_arena.max_size) {
            diag.print("directx: requested shared upload arena size ({d} B) exceeds maximum ({d} B)", .{
                min_bytes,
                upload_arena.max_size,
            });
            return error.OutOfMemory;
        }

        // Non-blocking poll + reclaim only: calling `readySlot()` here would stall on a frame
        // fence immediately after frame-boundary submits (O1). When `!cur_slot.ready`,
        // `reclaimFrame()` already clears its upload ring uniform cache before any draw runs.
        self.reclaimRetiredShared();

        const alignment: u32 = @intCast(upload.texture_placement_alignment); // 512
        const target_size: u64 = std.mem.alignForward(u64, @max(min_bytes, upload_arena.default_size), alignment);

        if (self.shared_upload != null) {
            try self.retired_shared.ensureUnusedCapacity(self.gpa, 1);
        }

        const mapped = self.shared_pool.take(target_size) orelse
            try upload.createMappedUploadBuffer(self.device, target_size, diag);
        errdefer upload.destroyMappedUploadBuffer(mapped);

        // The old arena may still be referenced by in-flight GPU work or active VB/IB across
        // `.intermediate` batches: retire it with its tracked `last_used_serial` so it only
        // returns to `shared_pool` once GPU-complete and unbound. Clear cached uniform GPU VAs
        // on the active ready slot so subsequent draws do not reuse addresses inside the retired
        // shared buffer.
        if (self.shared_upload) |old| {
            const cur_slot = &self.slots_unguarded[self.frame_index];
            if (cur_slot.ready) {
                cur_slot.upload_ring.clearUniformCache();
            }
            self.retired_shared.retireAssumeCapacity(old);
            self.reclaimRetiredShared();
        }

        self.shared_upload = .{
            .buf = mapped,
            .last_used_serial = 0,
            .pending_in_cmd_list = false,
        };

        self.shared_arena_id = upload_arena.nextId(&self.next_arena_id);

        out_arena.* = .{
            .struct_size = @sizeOf(abi.UploadArena),
            .arena_id = self.shared_arena_id,
            .ptr = mapped.cpu_ptr,
            .capacity = mapped.size,
            .alignment = alignment,
            .flags = abi.arena_flag_gpu_mapped | abi.arena_flag_coherent,
            .row_pitch_alignment = @intCast(upload.texture_pitch_alignment),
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

    // --- Internal helpers ---

    /// Sole operational accessor for the active frame slot.
    /// Defers blocking fence waits until the slot is first touched in a frame, then reclaims
    /// deferred disposals, upload ring, descriptor ring, and active vertex bindings exactly once.
    fn readySlot(self: *Backend, diag: *Diag) Error!*FrameSlot {
        const idx = self.frame_index;
        const slot = &self.slots_unguarded[idx];
        if (!slot.ready) {
            if (slot.submitted_serial > self.last_completed_serial) {
                self.waitForFence(self.timeline_fence, slot.submitted_serial, "frame fence", diag) catch |err| {
                    self.markDeviceLost();
                    return err;
                };
            }
            self.noteSerialCompleted(slot.submitted_serial);
            self.reclaimFrame(idx);
            slot.ready = true;
        }
        return slot;
    }

    /// Active vertex/index views: later draws (possibly in later command lists) may bind them, so
    /// the upload ring must not reuse their bytes.
    fn activeGeometryRanges(self: *const Backend) [2]upload.GpuRange {
        if (!self.active_buffers_valid) return .{ .{}, .{} };
        return .{
            .{ .addr = self.active_vbv.BufferLocation, .size = self.active_vbv.SizeInBytes },
            .{ .addr = self.active_ibv.BufferLocation, .size = self.active_ibv.SizeInBytes },
        };
    }

    const RingSync = struct {
        backend: *Backend,

        pub fn completedSerial(self: RingSync) u64 {
            self.backend.pollCompletedSerial();
            return self.backend.last_completed_serial;
        }

        pub fn pins(self: RingSync) [2]upload.GpuRange {
            return self.backend.activeGeometryRanges();
        }
    };

    fn ringSync(self: *Backend) RingSync {
        return .{ .backend = self };
    }

    fn activeBoundAddrs(self: *const Backend) [2]d3d12.D3D12_GPU_VIRTUAL_ADDRESS {
        if (!self.active_buffers_valid) return .{ 0, 0 };
        return .{ self.active_vbv.BufferLocation, self.active_ibv.BufferLocation };
    }

    fn markSharedBuffersPendingForAddr(self: *Backend, addr: d3d12.D3D12_GPU_VIRTUAL_ADDRESS) void {
        if (addr == 0) return;
        const addrs = [1]u64{addr};
        const active_ptr: ?*upload.TrackedSharedBuffer = if (self.shared_upload != null) &self.shared_upload.? else null;
        self.retired_shared.markPendingForAddrs(active_ptr, &addrs);
    }

    fn pollCompletedSerial(self: *Backend) void {
        const done = self.timeline_fence.getCompletedValue();
        if (done == std.math.maxInt(u64)) {
            self.markDeviceLost();
            return;
        }
        if (done > self.last_completed_serial) {
            self.last_completed_serial = done;
        }
    }

    fn noteSerialCompleted(self: *Backend, serial: u64) void {
        if (serial > self.last_completed_serial) {
            self.last_completed_serial = serial;
        }
        self.reclaimRetiredShared();
    }

    fn reclaimRetiredShared(self: *Backend) void {
        self.pollCompletedSerial();
        const bound = self.activeBoundAddrs();
        _ = self.retired_shared.reclaimCompleted(&self.shared_pool, {}, self.last_completed_serial, &bound);
    }

    fn sharedCbvAddress(
        self: *Backend,
        slice: []const u8,
        aligned_cb_size: usize,
    ) ?d3d12.D3D12_GPU_VIRTUAL_ADDRESS {
        const tracked = if (self.shared_upload != null) &self.shared_upload.? else return null;
        const off = upload_arena.offsetWithin(tracked.buf.cpu_ptr, @intCast(tracked.buf.size), slice) orelse return null;
        if ((off % upload.cbv_alignment) != 0) return null;
        if (@as(u64, off) + @as(u64, aligned_cb_size) > tracked.buf.size) return null;
        tracked.pending_in_cmd_list = true;
        return tracked.buf.gpu_base + @as(u64, off);
    }

    fn recordImgStateUndo(self: *Backend, id: u32, old_state: d3d12.D3D12_RESOURCE_STATES) Error!void {
        self.img_state_undo.append(self.gpa, .{ .id = id, .old_state = old_state }) catch return error.OutOfMemory;
    }

    fn applyScreenSwapChainSlowPath(
        self: *Backend,
        surf: *Surface,
        w: u32,
        h: u32,
        desired_opaque: bool,
        need_alpha_recreate: bool,
        need_resize: bool,
        may_detach: bool,
        diag: *Diag,
    ) Error!void {
        const detach = if (may_detach) surf.detachRequested() else false;
        if (need_alpha_recreate or (need_resize and detach)) {
            try self.recreateSurfaceSwapChainForOpaque(surf, w, h, desired_opaque, diag);
        } else if (need_resize) {
            try self.resizeSurfaceSwapChain(surf, w, h, diag);
        } else if (detach) {
            const sc = &surf.swapchain.?;
            var scratch_diag = Diag.none();
            sc.detach(self.device, self.factory4, self.cmd_queue, &scratch_diag) catch |err| {
                // If no other swapchain can be created, the frame goes to the shown one all the same,
                // and finishSyncPresent presents it as close to the hooks as possible.
                if (!sc.buffers_valid) return self.checkDeviceRemovedOr(err, "DetachSwapChain", diag);
            };
            // The render target descriptors have the same handles as those of the replaced buffers.
            self.bound_rtv = 0;
        }
    }

    fn maybeShrinkScreenSwapChain(self: *Backend, surface_handle: u64, w: u32, h: u32, diag: *Diag) Error!void {
        self.surfaces_lock.lock();
        const surf_opt = self.surfaces.getOpt(surface_handle);
        const surf: *Surface = if (surf_opt) |slot| slot.* else {
            self.surfaces_lock.unlock();
            return;
        };
        // Without a hook yet, the frame is drawn to the shown swapchain, so that no hook can be requested
        // for it any more. Checking for one and refusing further ones is one step.
        if (!surf.drawn) surf.late = !surf.sync_requested.load(.acquire);
        const live_resizing = (surf.window_state.load(.acquire) & abi.window_live_resizing) != 0;
        const desired_opaque = surf.target_opaque.load(.acquire);
        var need_resize = false;
        var need_alpha_recreate = false;
        var may_detach = false;
        if (surf.swapchain) |*sc| {
            if (!live_resizing and surf.shrink_check_pending.swap(false, .acq_rel)) {
                sc.requestShrinkAfterNonLiveResize(w, h);
            }
            if (!surf.drawn and surf.dcomp != null and sc.needsAlphaModeRecreate(desired_opaque)) {
                need_alpha_recreate = true;
            } else {
                // ResizeBuffers discards the current back buffer, so a shrink must only run before
                // the frame's first draw to this surface (`!surf.drawn`); once the frame has drawn
                // to it, keep `shrink_requested` latched until the next frame's first screen draw
                // instead of losing the draws already recorded this frame.
                need_resize = (!live_resizing and sc.shrink_requested and !surf.drawn) or !sc.buffers_valid;
            }
            may_detach = !surf.drawn and surf.dcomp != null and !sc.attach_pending and surf.sync_requested.load(.acquire);
        }
        self.surfaces_lock.unlock();

        try self.applyScreenSwapChainSlowPath(surf, w, h, desired_opaque, need_alpha_recreate, need_resize, may_detach, diag);

        if (!surf.drawn) {
            // In a swapchain that the visual does not show, the frame can wait for further hooks.
            self.surfaces_lock.lock();
            defer self.surfaces_lock.unlock();
            surf.late = if (surf.swapchain) |*sc| !sc.attach_pending else false;
        }
    }

    fn recreateSurfaceSwapChainForOpaque(
        self: *Backend,
        surf: *Surface,
        w: u32,
        h: u32,
        target_opaque: bool,
        diag: *Diag,
    ) Error!void {
        const slot = try self.readySlot(diag);
        if (self.cmd_list_open) {
            try self.closeAndExecuteCmdList(diag);
        }
        try self.waitForQueueIdle(diag);
        self.releaseDeferredForFrame(slot.index);
        self.descriptors.resetFrame(slot.index);
        self.bound_rtv = 0;
        self.bound_dsv = 0;
        surf.drawn = false;

        surf.swapchain.?.recreateForOpaque(
            self.device,
            self.factory4,
            self.cmd_queue,
            w,
            h,
            target_opaque,
            diag,
        ) catch |err| {
            return self.checkDeviceRemovedOr(err, "RecreateSwapChainForAlphaMode", diag);
        };
    }

    fn resizeSurfaceSwapChain(self: *Backend, surf: *Surface, w: u32, h: u32, diag: *Diag) Error!void {
        // Resize requires GPU idle and all references to back buffers released.
        const slot = try self.readySlot(diag);
        if (self.cmd_list_open) {
            try self.closeAndExecuteCmdList(diag);
        }
        try self.waitForQueueIdle(diag);
        self.releaseDeferredForFrame(slot.index);
        self.descriptors.resetFrame(slot.index);
        self.bound_rtv = 0;
        self.bound_dsv = 0;
        // Clear drawn before resize() because releaseBackBuffers() unconditionally drops
        // existing back buffers; if resize() fails, this surface must not enter
        // present_snapshot with invalid buffers on a subsequent frame.
        surf.drawn = false;

        surf.swapchain.?.resize(self.device, w, h, diag) catch |err| {
            return self.checkDeviceRemovedOr(err, "ResizeBuffers", diag);
        };
    }

    fn advanceFrameSlot(self: *Backend, diag: *Diag) Error!void {
        // Unbind active geometry at frame boundary so retired shared chunks become eligible
        // for pool reuse once GPU completes and the next frame cannot inherit stale VB/IB.
        self.active_buffers_valid = false;
        self.active_vbv = .{};
        self.active_ibv = .{};

        const cur = self.frame_index;
        const cur_slot = &self.slots_unguarded[cur];
        if (cur_slot.ready) {
            self.last_submitted_serial += 1;
            const sig_serial = self.last_submitted_serial;
            const sig_hr = self.cmd_queue.signal(self.timeline_fence, sig_serial);
            if (win32.failed(sig_hr)) {
                self.markDeviceLost();
                return self.diagnoseError(sig_hr, "CommandQueue::Signal", diag);
            }
            cur_slot.submitted_serial = sig_serial;
            cur_slot.ready = false;
        }

        const next = (cur + 1) % @as(usize, self.frames_in_flight);
        self.frame_index = next;
        // Blocking wait on `slots_unguarded[next]` is deferred to `readySlot(diag)`;
        // only perform a non-blocking poll here to reclaim completed shared chunks promptly.
        self.reclaimRetiredShared();
    }

    fn resetCmdListState(self: *Backend) void {
        self.cache.reset();
        self.pso_mru.reset();
        self.invariants_set = false;
        self.bound_rtv = 0;
        self.bound_dsv = 0;
        self.bound_vbv = .{};
        self.bound_ibv = .{};
        self.bound_internal_gpu = 0;
        self.bound_user_gpu = 0;
        self.bound_srv_table_gpu = 0;
    }

    fn ensureCmdListOpen(self: *Backend, diag: *Diag) Error!void {
        if (self.cmd_list_open) return;

        _ = try self.readySlot(diag);
        self.pollCompletedSerial();
        const sel = self.cmd_alloc_pool.selectForOpen(self.last_completed_serial);
        const alloc = self.cmd_allocators[sel.index].?;
        if (sel.needs_reset) {
            const a_hr = alloc.reset();
            if (win32.failed(a_hr)) {
                return self.diagnoseError(a_hr, "CommandAllocator::Reset", diag);
            }
            self.cmd_alloc_pool.markReset(sel.index);
        }

        const cl_hr = self.cmd_list.reset(alloc, null);
        if (win32.failed(cl_hr)) {
            return self.diagnoseError(cl_hr, "CommandList::Reset", diag);
        }
        self.cmd_alloc_pool.markOpened(sel.index);
        self.cmd_list_open = true;
        self.cmd_list_has_work = false;
        self.resetCmdListState();
    }

    /// Records the barriers that put the external backings the open command list used back in
    /// the common state, where their producers expect them: one barrier over all subresources of
    /// each, however many images of it were drawn.
    fn restoreActiveExtBackingsToCommon(self: *Backend) void {
        const Sink = struct {
            cmd_list: *d3d12.ID3D12GraphicsCommandList,
            barriers: [16]d3d12.D3D12_RESOURCE_BARRIER = undefined,
            count: usize = 0,

            pub fn transition(
                sink: *@This(),
                resource: *d3d12.ID3D12Resource,
                before: d3d12.D3D12_RESOURCE_STATES,
                after: d3d12.D3D12_RESOURCE_STATES,
            ) void {
                if (sink.count == sink.barriers.len) sink.flush();
                sink.barriers[sink.count] = d3d12.D3D12_RESOURCE_BARRIER.transition(resource, before, after);
                sink.count += 1;
            }

            fn flush(sink: *@This()) void {
                if (sink.count == 0) return;
                sink.cmd_list.resourceBarrier(sink.barriers[0..sink.count]);
                sink.count = 0;
            }
        };
        if (self.ext.active.items.len == 0) return;
        var sink = Sink{ .cmd_list = self.cmd_list };
        self.ext.restoreToCommon(d3d12.D3D12_RESOURCE_STATE_COMMON, &sink);
        sink.flush();
    }

    /// Has the queue wait for the fence of each external backing the closed command list is the
    /// first to use, once per backing, before the list is executed.
    fn issuePendingExtWaits(self: *Backend, diag: *Diag) Error!void {
        const Queue = struct {
            backend: *Backend,
            diag: *Diag,

            pub fn wait(q: @This(), fence: *d3d12.ID3D12Fence, value: u64) Error!void {
                const w_hr = q.backend.cmd_queue.wait(fence, value);
                if (win32.failed(w_hr)) {
                    return q.backend.diagnoseError(w_hr, "CommandQueue::Wait(external fence)", q.diag);
                }
                q.backend.ext_wait_submitted = true;
            }
        };
        try self.ext.issueWaits(Queue{ .backend = self, .diag = diag });
    }

    fn closeAndExecuteCmdList(self: *Backend, diag: *Diag) Error!void {
        if (!self.cmd_list_open) return;
        if (self.cmd_list_has_work) {
            self.restoreActiveExtBackingsToCommon();
        } else {
            // A list without work is not executed: what it did with external backings is undone.
            self.ext.abort();
        }
        self.cmd_list_open = false;
        const hr = self.cmd_list.close();
        if (win32.failed(hr)) {
            self.cmd_list_has_work = false;
            self.ext.abort();
            self.markDeviceLost();
            return self.diagnoseError(hr, "CommandList::Close", diag);
        }
        const active_ptr: ?*upload.TrackedSharedBuffer = if (self.shared_upload != null) &self.shared_upload.? else null;
        if (self.cmd_list_has_work) {
            self.issuePendingExtWaits(diag) catch |err| {
                self.cmd_list_has_work = false;
                self.markDeviceLost();
                return err;
            };
            self.cmd_queue.executeCommandLists(&.{self.cmd_list});
            self.batch_had_submit = true;
            self.cmd_list_has_work = false;
            self.last_submitted_serial += 1;
            const serial = self.last_submitted_serial;
            const sig_hr = self.cmd_queue.signal(self.timeline_fence, serial);
            if (win32.failed(sig_hr)) {
                self.markDeviceLost();
                return self.diagnoseError(sig_hr, "CommandQueue::Signal", diag);
            }
            self.cmd_alloc_pool.onSubmitted(serial);
            self.onDeferredSubmitted(serial);
            self.retired_shared.onCommandListSubmitted(active_ptr, serial);
            self.slots_unguarded[self.frame_index].upload_ring.onSubmitted(serial);
            self.slots_unguarded[self.frame_index].submitted_serial = serial;
        } else {
            self.onDeferredAborted();
            self.retired_shared.onCommandListAborted(active_ptr);
        }
        self.img_state_undo.clearRetainingCapacity();
        self.surf_state_undo.clearRetainingCapacity();
        self.depth_clear_undo.clearRetainingCapacity();
        self.ext.onSubmitted();
    }

    fn waitForQueueIdleBounded(self: *Backend, timeout_ms: win32.DWORD, diag: *Diag) Error!void {
        self.last_submitted_serial += 1;
        const target = self.last_submitted_serial;

        const sig_hr = self.cmd_queue.signal(self.timeline_fence, target);
        if (win32.failed(sig_hr)) {
            self.markDeviceLost();
            return self.diagnoseError(sig_hr, "CommandQueue::Signal", diag);
        }
        switch (classifyFenceWait(self.timeline_fence.getCompletedValue(), target, false)) {
            .done => {
                self.noteSerialCompleted(target);
                self.reclaimCompletedDeferred();
                return;
            },
            .device_lost => {
                self.markDeviceLost();
                return self.checkDeviceRemovedOr(error.DeviceLost, "fence wait (close)", diag);
            },
            .pending => {},
        }
        const ev_hr = self.timeline_fence.setEventOnCompletion(target, self.fence_event);
        if (win32.failed(ev_hr)) {
            return self.diagnoseError(ev_hr, "Fence::SetEventOnCompletion(close)", diag);
        }
        switch (win32.waitForSingleObjectStatus(self.fence_event, timeout_ms)) {
            .signaled => {
                const removed = win32.failed(self.device.getDeviceRemovedReason());
                switch (classifyFenceWait(self.timeline_fence.getCompletedValue(), target, removed)) {
                    .done => {
                        self.noteSerialCompleted(target);
                        self.reclaimCompletedDeferred();
                        return;
                    },
                    .device_lost => {
                        self.markDeviceLost();
                        return self.checkDeviceRemovedOr(error.DeviceLost, "fence wait (close)", diag);
                    },
                    .pending => return error.Internal,
                }
            },
            .timeout, .failed => {
                if (win32.failed(self.device.getDeviceRemovedReason())) {
                    self.markDeviceLost();
                    return self.checkDeviceRemovedOr(error.DeviceLost, "fence wait (close)", diag);
                }
                return error.Internal;
            },
        }
    }

    fn waitForQueueIdle(self: *Backend, diag: *Diag) Error!void {
        self.last_submitted_serial += 1;
        const target = self.last_submitted_serial;

        const sig_hr = self.cmd_queue.signal(self.timeline_fence, target);
        if (win32.failed(sig_hr)) {
            self.markDeviceLost();
            return self.diagnoseError(sig_hr, "CommandQueue::Signal", diag);
        }
        self.waitForFence(self.timeline_fence, target, "queue idle", diag) catch |err| {
            self.markDeviceLost();
            return err;
        };
        self.noteSerialCompleted(target);
        self.reclaimCompletedDeferred();
    }

    /// Blocks until `fence` has reached `target`. `what` names the wait in diagnostics.
    ///
    /// Device removal also signals fences (their completed value jumps to UINT64_MAX), so waking
    /// up is not proof the GPU work completed: the fence state and the device removed reason are
    /// re-checked after every wake-up, and removal latches the device lost instead of letting
    /// callers such as readPixels consume results the GPU never produced.
    fn waitForFence(
        self: *Backend,
        fence: *d3d12.ID3D12Fence,
        target: u64,
        comptime what: []const u8,
        diag: *Diag,
    ) Error!void {
        var removed = false;
        while (true) {
            switch (classifyFenceWait(fence.getCompletedValue(), target, removed)) {
                .done => return,
                .device_lost => {
                    self.markDeviceLost();
                    // Overwritten with the removal reason / DRED details when the device reports one.
                    diag.set("directx: device removed during fence wait (" ++ what ++ ")");
                    return self.checkDeviceRemovedOr(error.DeviceLost, "fence wait (" ++ what ++ ")", diag);
                },
                .pending => {},
            }

            const ev_hr = fence.setEventOnCompletion(target, self.fence_event);
            if (win32.failed(ev_hr)) {
                return self.diagnoseError(ev_hr, "Fence::SetEventOnCompletion", diag);
            }
            if (!win32.waitForSingleObject(self.fence_event, win32.INFINITE)) {
                diag.set("directx: WaitForSingleObject(" ++ what ++ ") failed");
                return error.Internal;
            }
            removed = win32.failed(self.device.getDeviceRemovedReason());
        }
    }

    fn reclaimFrame(self: *Backend, frame_idx: usize) void {
        self.releaseDeferredForFrame(frame_idx);
        const slot = &self.slots_unguarded[frame_idx];
        slot.upload_ring.reset();
        self.descriptors.resetFrame(frame_idx);
        self.active_buffers_valid = false;
        self.active_vbv = .{};
        self.active_ibv = .{};
    }

    fn releaseDeferredImage(self: *Backend, item: DeferredImage) void {
        if (item.cpu_srv) |s| self.descriptors.freeImageSrv(s);
        if (item.cpu_rtv) |r| self.descriptors.freeImageRtv(r);
        if (item.cpu_dsv) |d| self.descriptors.freeImageDsv(d);
        if (item.depth_resource) |dres| _ = dres.release();
        if (item.resource) |res| _ = res.release();
        if (item.ext) |backing| self.releaseExternalPlane(backing);
    }

    /// Releases one image's reference of `backing`, once the GPU is done with the image. The last
    /// one releases the texture and the producer's fence and retires the release token: once
    /// for a backing, however many planes it had.
    fn releaseExternalPlane(self: *Backend, backing: *ExternalBacking) void {
        if (!backing.releasePlane()) return;
        self.ext.forget(backing);
        _ = backing.resource.release();
        if (backing.wait_fence) |wf| _ = wf.release();
        if (backing.release_token != 0) {
            std.debug.assert(self.outstanding_release_tokens > 0);
            self.outstanding_release_tokens -= 1;
            self.retired_release_tokens.appendAssumeCapacity(backing.release_token);
        }
        self.gpa.destroy(backing);
    }

    fn onDeferredSubmitted(self: *Backend, serial: u64) void {
        for (0..self.frames_in_flight) |f| {
            const slot = &self.slots_unguarded[f];
            for (slot.deferred_images.items) |*item| item.stamp.onSubmitted(serial);
            for (slot.deferred_shaders.items) |*item| item.stamp.onSubmitted(serial);
        }
    }

    fn onDeferredAborted(self: *Backend) void {
        for (0..self.frames_in_flight) |f| {
            const slot = &self.slots_unguarded[f];
            for (slot.deferred_images.items) |*item| item.stamp.onAborted();
            for (slot.deferred_shaders.items) |*item| item.stamp.onAborted();
        }
    }

    fn totalDeferredCount(self: *const Backend) usize {
        var total: usize = 0;
        for (0..self.frames_in_flight) |f| {
            const slot = &self.slots_unguarded[f];
            total += slot.deferred_images.items.len + slot.deferred_shaders.items.len;
        }
        return total;
    }

    fn reclaimCompletedDeferred(self: *Backend) void {
        const completed = self.last_completed_serial;
        for (0..self.frames_in_flight) |f| {
            const slot = &self.slots_unguarded[f];
            var keep_img: usize = 0;
            for (slot.deferred_images.items) |item| {
                if (item.stamp.isReclaimable(completed)) {
                    self.releaseDeferredImage(item);
                } else {
                    slot.deferred_images.items[keep_img] = item;
                    keep_img += 1;
                }
            }
            slot.deferred_images.items.len = keep_img;

            var keep_sh: usize = 0;
            for (slot.deferred_shaders.items, 0..) |*item, idx| {
                if (item.stamp.isReclaimable(completed)) {
                    item.shader.deinit(self.gpa, &self.live_pipelines);
                } else {
                    if (keep_sh != idx) {
                        slot.deferred_shaders.items[keep_sh] = item.*;
                    }
                    keep_sh += 1;
                }
            }
            slot.deferred_shaders.items.len = keep_sh;
        }
    }

    fn releaseDeferredForFrame(self: *Backend, frame_idx: usize) void {
        const slot = &self.slots_unguarded[frame_idx];
        for (slot.deferred_images.items) |item| {
            self.releaseDeferredImage(item);
        }
        slot.deferred_images.clearRetainingCapacity();

        for (slot.deferred_shaders.items) |*item| {
            item.shader.deinit(self.gpa, &self.live_pipelines);
        }
        slot.deferred_shaders.clearRetainingCapacity();
    }

    fn checkDeviceRemovedOr(self: *Backend, err: Error, op_name: []const u8, diag: *Diag) Error {
        const reason = self.device.getDeviceRemovedReason();
        if (win32.failed(reason)) {
            return self.formatDeviceRemoved(reason, op_name, diag);
        }
        return err;
    }

    fn diagnoseError(self: *Backend, hr: win32.HRESULT, op_name: []const u8, diag: *Diag) Error {
        const reason = self.device.getDeviceRemovedReason();
        if (win32.failed(reason)) {
            return self.formatDeviceRemoved(reason, op_name, diag);
        }
        diag.print("directx: {s} failed (0x{x:0>8})", .{ op_name, win32.hrHex(hr) });
        return win32.hrToError(hr);
    }

    fn formatDeviceRemoved(self: *Backend, reason: win32.HRESULT, op_name: []const u8, diag: *Diag) Error {
        self.markDeviceLost();
        if (self.dred_enabled) {
            if (com.queryInterface(d3d12.ID3D12DeviceRemovedExtendedData, self.device, &d3d12.IID_ID3D12DeviceRemovedExtendedData)) |dred| {
                defer _ = dred.release();
                var pf = d3d12.D3D12_DRED_PAGE_FAULT_OUTPUT{};
                const has_pf = win32.succeeded(dred.getPageFaultAllocationOutput(&pf));
                var bc = d3d12.D3D12_DRED_AUTO_BREADCRUMBS_OUTPUT{};
                var last_op: []const u8 = "none";
                if (win32.succeeded(dred.getAutoBreadcrumbsOutput(&bc))) {
                    if (policy.findFaultingBreadcrumbOp(bc.pHeadAutoBreadcrumbNode)) |op| {
                        last_op = policy.dredBreadcrumbOpName(op);
                    }
                }
                diag.print("directx: device lost during {s} (reason=0x{x:0>8}, dred_va=0x{x}, faulting_op={s})", .{
                    op_name,
                    win32.hrHex(reason),
                    if (has_pf) pf.PageFaultVA else @as(u64, 0),
                    last_op,
                });
                return error.DeviceLost;
            }
        }
        diag.print("directx: device lost during {s} (reason=0x{x:0>8})", .{ op_name, win32.hrHex(reason) });
        return error.DeviceLost;
    }
};

fn selectAdapter(
    factory4: *dxgi.IDXGIFactory4,
    d3d12_lib: *const d3d12.D3D12Lib,
    use_warp: bool,
    low_power: bool,
    feature_level: d3d12.D3D_FEATURE_LEVEL,
    diag: *Diag,
) Error!*dxgi.IDXGIAdapter1 {
    if (use_warp) {
        var warp_raw: ?*anyopaque = null;
        const hr = factory4.enumWarpAdapter(&dxgi.IID_IDXGIAdapter1, &warp_raw);
        if (win32.failed(hr) or warp_raw == null) {
            diag.print("directx: EnumWarpAdapter failed (0x{x:0>8})", .{win32.hrHex(hr)});
            return error.BackendUnavailable;
        }
        return @ptrCast(@alignCast(warp_raw.?));
    }

    // Prefer IDXGIFactory6::EnumAdapterByGpuPreference when available.
    if (com.queryInterface(dxgi.IDXGIFactory6, factory4, &dxgi.IID_IDXGIFactory6)) |f6| {
        defer _ = f6.release();
        const pref: dxgi.DXGI_GPU_PREFERENCE = if (low_power)
            dxgi.DXGI_GPU_PREFERENCE_MINIMUM_POWER
        else
            dxgi.DXGI_GPU_PREFERENCE_HIGH_PERFORMANCE;
        var idx: u32 = 0;
        while (true) : (idx += 1) {
            var raw: ?*anyopaque = null;
            const hr = f6.enumAdapterByGpuPreference(idx, pref, &dxgi.IID_IDXGIAdapter1, &raw);
            if (hr == win32.DXGI_ERROR_NOT_FOUND) break;
            if (win32.failed(hr) or raw == null) break;
            const adapter: *dxgi.IDXGIAdapter1 = @ptrCast(@alignCast(raw.?));
            if (isSuitableHardwareAdapter(adapter, d3d12_lib, feature_level)) {
                return adapter;
            }
            _ = adapter.release();
        }
    }

    // Fallback to IDXGIFactory4::EnumAdapters1.
    var idx: u32 = 0;
    while (true) : (idx += 1) {
        var adapter_opt: ?*dxgi.IDXGIAdapter1 = null;
        const hr = factory4.enumAdapters1(idx, &adapter_opt);
        if (hr == win32.DXGI_ERROR_NOT_FOUND) break;
        if (win32.failed(hr) or adapter_opt == null) break;
        const adapter = adapter_opt.?;
        if (isSuitableHardwareAdapter(adapter, d3d12_lib, feature_level)) {
            return adapter;
        }
        _ = adapter.release();
    }

    diag.set("directx: no Direct3D 12 compatible hardware adapter found");
    return error.BackendUnavailable;
}

fn isSuitableHardwareAdapter(
    adapter: *dxgi.IDXGIAdapter1,
    d3d12_lib: *const d3d12.D3D12Lib,
    feature_level: d3d12.D3D_FEATURE_LEVEL,
) bool {
    var desc: dxgi.DXGI_ADAPTER_DESC1 = std.mem.zeroes(dxgi.DXGI_ADAPTER_DESC1);
    if (win32.failed(adapter.getDesc1(&desc))) return false;
    if ((desc.Flags & dxgi.DXGI_ADAPTER_FLAG_SOFTWARE) != 0) return false;
    // Probe D3D12 support without instantiating a device (ppDevice = null -> S_FALSE on success).
    const hr = d3d12_lib.create_device(@ptrCast(adapter), feature_level, &d3d12.IID_ID3D12Device, null);
    return win32.succeeded(hr);
}

test {
    _ = com;
    _ = dxgi;
    _ = d3d12;
    _ = dcomp;
    _ = descriptors;
    _ = upload;
    _ = swapchain_mod;
    _ = pipeline;
    _ = policy;
}

test "B6: Backend.init rejects unsupported backend and overflowing dx_feature_level" {
    var diag_buf: [256]u8 = undefined;
    var diag = Diag.init(&diag_buf, diag_buf.len);
    var caps: abi.DriverCaps = undefined;

    for ([_]u32{
        @backingInt(abi.Backend.vulkan),
        @backingInt(abi.Backend.metal),
        @backingInt(abi.Backend.null),
    }) |bad_backend| {
        var opts = std.mem.zeroes(abi.DeviceOptions);
        opts.backend = bad_backend;
        try std.testing.expectError(error.Unsupported, Backend.init(std.testing.allocator, &opts, &caps, &diag));
    }

    var bad_fl_opts = std.mem.zeroes(abi.DeviceOptions);
    bad_fl_opts.backend = @backingInt(abi.Backend.dx12);
    bad_fl_opts.dx_feature_level = 0x8000_0000;
    try std.testing.expectError(error.InvalidArgument, Backend.init(std.testing.allocator, &bad_fl_opts, &caps, &diag));
}

/// A backend on the software adapter with a DirectComposition surface, for tests of what `endBatch`
/// and `finishSyncPresent` do with it. The surface's COM objects are real, but record the calls that
/// decide the contents of the window, in order.
const SyncPresentTest = struct {
    const dynlib = @import("../dynlib.zig");
    const max_events = 16;
    var events: [max_events][]const u8 = undefined;
    var event_count: usize = 0;
    var fail_commit = false;
    var fail_present = false;
    var fail_content = false;
    var commit_error: win32.HRESULT = win32.E_FAIL;
    var now: i64 = 1;
    var occlude = false;
    /// Presents to this swapchain are visible in spite of `occlude`.
    var visible_chain: ?*dxgi.IDXGISwapChain3 = null;
    var presenting = false;
    var recorded_present: ?*dxgi.IDXGISwapChain3 = null;
    var present_interval: win32.UINT = 0;
    /// The time of the compositor's last frame. It makes one after each commit, for which
    /// `frame_pending` is set, unless it is stalled.
    var frame_time: i64 = 0;
    var frame_pending = false;
    var stalled = false;
    var stats_hr: win32.HRESULT = win32.S_OK;
    var saved_limit: u64 = 0;
    /// While set, the GPU seems to have finished nothing past `gpu_completed` until the backend waits
    /// for it.
    var gpu_busy = false;
    var gpu_completed: u64 = 0;
    var gpu_wait_target: u64 = 0;

    /// The next signal of the queue requests a hook, as another thread may, and puts the result in `tried`.
    var try_in_signal: ?*SyncPresentTest = null;
    var tried: ?bool = null;

    var real_device_vtbl: *const dcomp.IDCompositionDevice.Vtbl = undefined;
    var device_vtbl: VtblCopy(dcomp.IDCompositionDevice.Vtbl) = .{};
    var real_visual_vtbl: *const dcomp.IDCompositionVisual.Vtbl = undefined;
    var visual_vtbl: VtblCopy(dcomp.IDCompositionVisual.Vtbl) = .{};
    var real_chain_vtbl: *const dxgi.IDXGISwapChain3.Vtbl = undefined;
    var chain_vtbl: VtblCopy(dxgi.IDXGISwapChain3.Vtbl) = .{};
    var real_queue_vtbl: *const d3d12.ID3D12CommandQueue.Vtbl = undefined;
    var queue_vtbl: VtblCopy(d3d12.ID3D12CommandQueue.Vtbl) = .{};

    var real_fence_vtbl: *const d3d12.ID3D12Fence.Vtbl = undefined;
    var fence_vtbl: VtblCopy(d3d12.ID3D12Fence.Vtbl) = .{};

    backend: *Backend,
    surf: *Surface,
    handle: u64,
    hwnd: win32.HWND,
    other_hwnd: ?win32.HWND = null,
    user32: dynlib.DynLib,

    /// A copy of an object's virtual table to replace entries in. The object's class has methods past
    /// those of the interface, which its library calls through the same table.
    fn VtblCopy(comptime Vtbl: type) type {
        return struct {
            slots: [96]usize = undefined,

            fn copy(self: *@This(), real: *const Vtbl) void {
                self.slots = @as(*const [96]usize, @ptrCast(real)).*;
            }

            fn get(self: *@This()) *Vtbl {
                return @ptrCast(&self.slots);
            }
        };
    }

    fn record(event: []const u8) void {
        events[event_count] = event;
        event_count += 1;
    }

    fn commit(dev: *dcomp.IDCompositionDevice) callconv(.winapi) win32.HRESULT {
        record("commit");
        frame_pending = true;
        return if (fail_commit) commit_error else real_device_vtbl.Commit(dev);
    }

    fn wait(_: *dcomp.IDCompositionDevice) callconv(.winapi) win32.HRESULT {
        // The real one would never return if the compositor made no frames.
        record(if (frame_pending) "endless wait" else "wait");
        return win32.S_OK;
    }

    fn getFrameStatistics(_: *dcomp.IDCompositionDevice, stats: *dcomp.DCOMPOSITION_FRAME_STATISTICS) callconv(.winapi) win32.HRESULT {
        // The compositor's time advances with each look at it.
        now += 1;
        if (frame_pending and !stalled) {
            frame_pending = false;
            frame_time = now;
        }
        stats.lastFrameTime = frame_time;
        stats.currentTime = now;
        stats.timeFrequency = std.time.us_per_s;
        return stats_hr;
    }

    fn setContent(visual: *dcomp.IDCompositionVisual, content: ?*anyopaque) callconv(.winapi) win32.HRESULT {
        record("content");
        if (fail_content) return win32.E_FAIL;
        return real_visual_vtbl.SetContent(visual, content);
    }

    fn present(sc: *dxgi.IDXGISwapChain3, interval: win32.UINT, flags: win32.UINT) callconv(.winapi) win32.HRESULT {
        record("present");
        recorded_present = sc;
        present_interval = interval;
        if (fail_present) return win32.E_FAIL;
        presenting = true;
        defer presenting = false;
        const hr = real_chain_vtbl.Present(sc, interval, flags);
        // As it is while a remote session is disconnected. The tests tell by themselves.
        if (hr != win32.DXGI_STATUS_OCCLUDED and hr != win32.S_OK) return hr;
        return if (occlude and sc != visible_chain) win32.DXGI_STATUS_OCCLUDED else win32.S_OK;
    }

    fn signal(queue: *d3d12.ID3D12CommandQueue, fence: *d3d12.ID3D12Fence, value: u64) callconv(.winapi) win32.HRESULT {
        // DXGI signals the queue as well.
        if (!presenting) record("signal");
        if (try_in_signal) |t| {
            try_in_signal = null;
            tried = t.trySync();
        }
        return real_queue_vtbl.Signal(queue, fence, value);
    }

    fn getCompletedValue(fence: *d3d12.ID3D12Fence) callconv(.winapi) win32.UINT64 {
        const completed = real_fence_vtbl.GetCompletedValue(fence);
        if (!gpu_busy) return completed;
        if (gpu_wait_target > gpu_completed and completed >= gpu_wait_target) {
            gpu_completed = gpu_wait_target;
            record("gpu done");
        }
        return @min(completed, gpu_completed);
    }

    fn setEventOnCompletion(fence: *d3d12.ID3D12Fence, value: win32.UINT64, event: win32.HANDLE) callconv(.winapi) win32.HRESULT {
        if (gpu_busy) {
            record("gpu wait");
            gpu_wait_target = value;
        }
        return real_fence_vtbl.SetEventOnCompletion(fence, value, event);
    }

    /// Skips the test as something is missing here, or fails it with GGFX_DX12_STRICT=1, as on CI.
    fn unavailable(what: []const u8, reason: []const u8) anyerror {
        const strict = std.testing.environ.getAlloc(std.testing.allocator, "GGFX_DX12_STRICT") catch return error.SkipZigTest;
        defer std.testing.allocator.free(strict);
        if (!std.mem.eql(u8, strict, "1")) return error.SkipZigTest;
        std.debug.print("{s} is not available: {s}\n", .{ what, reason });
        return error.Direct3D12TestUnavailable;
    }

    fn init() !SyncPresentTest {
        if (@import("builtin").os.tag != .windows) return error.SkipZigTest;
        var user32 = dynlib.DynLib.open("user32.dll") catch |err| return unavailable("user32.dll", @errorName(err));
        errdefer user32.close();
        const hwnd = createWindow(&user32) orelse return unavailable("a window", "CreateWindowExA failed");
        errdefer destroyWindow(&user32, hwnd);

        var diag_buf: [256]u8 = undefined;
        var diag = Diag.init(&diag_buf, diag_buf.len);
        var opts = std.mem.zeroes(abi.DeviceOptions);
        opts.flags = abi.device_warp;
        opts.frames_in_flight = 2;
        var caps: abi.DriverCaps = undefined;
        const backend = Backend.init(std.testing.allocator, &opts, &caps, &diag) catch
            return unavailable("a WARP device", diag.slice());
        errdefer backend.deinit();
        if (!backend.supports_dcomp) return unavailable("DirectComposition", "the device does not support it");

        var desc = std.mem.zeroes(abi.SurfaceDesc);
        desc.kind = @backingInt(abi.SurfaceKind.hwnd);
        desc.flags = abi.surface_transparent;
        desc.handle1 = @intFromPtr(hwnd);
        var surface_caps: abi.SurfaceCaps = undefined;
        const handle = try backend.createSurface(&desc, &surface_caps, &diag);
        const surf = backend.surfaces.getOpt(handle).?.*;
        try backend.newScreenImage(1, handle, 320, 240, &diag);

        const tree = &surf.dcomp.?;
        real_device_vtbl = tree.device.vtbl;
        device_vtbl.copy(real_device_vtbl);
        device_vtbl.get().Commit = commit;
        device_vtbl.get().WaitForCommitCompletion = wait;
        device_vtbl.get().GetFrameStatistics = getFrameStatistics;
        tree.device.vtbl = device_vtbl.get();
        real_visual_vtbl = tree.swapchain_visual.vtbl;
        visual_vtbl.copy(real_visual_vtbl);
        visual_vtbl.get().SetContent = setContent;
        tree.swapchain_visual.vtbl = visual_vtbl.get();
        real_chain_vtbl = surf.swapchain.?.swapchain.vtbl;
        chain_vtbl.copy(real_chain_vtbl);
        chain_vtbl.get().Present = present;
        real_queue_vtbl = backend.cmd_queue.vtbl;
        queue_vtbl.copy(real_queue_vtbl);
        queue_vtbl.get().Signal = signal;
        backend.cmd_queue.vtbl = queue_vtbl.get();
        real_fence_vtbl = backend.timeline_fence.vtbl;
        fence_vtbl.copy(real_fence_vtbl);
        fence_vtbl.get().GetCompletedValue = getCompletedValue;
        fence_vtbl.get().SetEventOnCompletion = setEventOnCompletion;
        backend.timeline_fence.vtbl = fence_vtbl.get();
        gpu_busy = false;
        frame_time = 1;
        now = 1;
        occlude = false;
        visible_chain = null;
        frame_pending = false;
        stalled = false;
        stats_hr = win32.S_OK;
        saved_limit = swapchain_mod.DCompTree.commit_wait_limit_ns;
        setLimit(std.time.ns_per_hour); // for a slow machine not to change what the tests see
        event_count = 0;
        fail_commit = false;
        fail_present = false;
        fail_content = false;
        commit_error = win32.E_FAIL;
        try_in_signal = null;
        tried = null;
        return .{ .backend = backend, .surf = surf, .handle = handle, .hwnd = hwnd, .user32 = user32 };
    }

    fn createWindow(user32: *dynlib.DynLib) ?win32.HWND {
        const CreateWindowExA = *const fn (u32, [*:0]const u8, ?[*:0]const u8, u32, i32, i32, i32, i32, ?*anyopaque, ?*anyopaque, ?*anyopaque, ?*anyopaque) callconv(.winapi) ?win32.HWND;
        const create_window = user32.lookup(CreateWindowExA, "CreateWindowExA") orelse return null;
        // WS_EX_NOREDIRECTIONBITMAP, WS_EX_NOACTIVATE and WS_EX_TOOLWINDOW; WS_POPUP. It is not shown.
        return create_window(0x00200000 | 0x08000000 | 0x80, "STATIC", null, 0x80000000, 0, 0, 320, 240, null, null, null, null);
    }

    fn destroyWindow(user32: *dynlib.DynLib, hwnd: win32.HWND) void {
        const DestroyWindow = *const fn (win32.HWND) callconv(.winapi) win32.BOOL;
        if (user32.lookup(DestroyWindow, "DestroyWindow")) |f| _ = f(hwnd);
    }

    fn setLimit(ns: u64) void {
        swapchain_mod.DCompTree.commit_wait_limit_ns = ns;
    }

    fn deinit(self: *SyncPresentTest) void {
        setLimit(saved_limit);
        event_count = 0;
        self.surf.dcomp.?.device.vtbl = real_device_vtbl;
        self.surf.dcomp.?.swapchain_visual.vtbl = real_visual_vtbl;
        self.backend.cmd_queue.vtbl = real_queue_vtbl;
        self.backend.timeline_fence.vtbl = real_fence_vtbl;
        self.backend.deinit();
        destroyWindow(&self.user32, self.hwnd);
        if (self.other_hwnd) |hwnd| destroyWindow(&self.user32, hwnd);
        self.user32.close();
    }

    /// What the frame's first draw to the surface does before it records anything. The end of the
    /// frame then signals the queue once.
    fn draw(self: *SyncPresentTest) !void {
        var diag = Diag.none();
        _ = try self.backend.readySlot(&diag);
        try self.backend.maybeShrinkScreenSwapChain(self.handle, 320, 240, &diag);
        self.surf.drawn = true;
        self.surf.swapchain.?.swapchain.vtbl = chain_vtbl.get();
        event_count = 0; // a resize waits for the GPU
    }

    fn request(self: *SyncPresentTest) void {
        self.backend.surfaceRequestMainThreadPresent(self.handle);
    }

    /// Requests a hook as `ggfx_surface_try_sync_present` does.
    fn trySync(self: *SyncPresentTest) bool {
        return self.backend.surfaceTrySyncPresent(self.handle);
    }

    /// Ends the frame, and reports whether the host is to run hooks and call `finishSyncPresent`.
    fn end(self: *SyncPresentTest) !bool {
        var diag = Diag.none();
        return try self.endFlags(&diag) & abi.result_needs_main_thread_present != 0;
    }

    fn endFlags(self: *SyncPresentTest, diag: *Diag) !u32 {
        var res = std.mem.zeroes(abi.SubmitResult);
        try self.backend.endBatch(.present, &res, diag);
        return res.flags;
    }

    /// Commits as a host's hook does.
    fn hostCommit(self: *SyncPresentTest) !void {
        var diag = Diag.none();
        try self.backend.surfaceDCompCommit(self.handle, &diag);
    }

    fn finish(self: *SyncPresentTest) !void {
        var diag = Diag.none();
        try self.backend.finishSyncPresent(&diag);
    }

    /// Shows a frame without a hook.
    fn showFrame(self: *SyncPresentTest) !void {
        try self.draw();
        try std.testing.expect(!try self.end());
        event_count = 0;
    }

    fn expectEvents(want: []const []const u8) !void {
        defer event_count = 0;
        errdefer for (events[0..event_count]) |e| std.debug.print("event: {s}\n", .{e});
        for (events[0..event_count], 0..) |got, i| {
            if (i >= want.len) break;
            try std.testing.expectEqualStrings(want[i], got);
        }
        try std.testing.expectEqual(want.len, event_count);
    }
};

test "a new swapchain is shown only once the GPU has finished its frame" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    try t.showFrame();

    // Without a hook, as after SetOpaque, and with one.
    for ([_]bool{ false, true }) |hook| {
        if (hook) t.request() else t.backend.surfaceSetOpaque(t.handle, true);
        try t.draw();
        try std.testing.expect(t.surf.swapchain.?.attach_pending);
        SyncPresentTest.gpu_completed = SyncPresentTest.real_fence_vtbl.GetCompletedValue(t.backend.timeline_fence);
        SyncPresentTest.gpu_wait_target = 0;
        SyncPresentTest.gpu_busy = true;
        defer SyncPresentTest.gpu_busy = false;
        try std.testing.expectEqual(hook, try t.end());
        if (hook) {
            try SyncPresentTest.expectEvents(&.{ "wait", "present", "signal", "gpu wait", "gpu done", "signal" });
            try t.finish();
            try SyncPresentTest.expectEvents(&.{ "content", "commit" });
        } else {
            try SyncPresentTest.expectEvents(&.{ "present", "signal", "gpu wait", "gpu done", "content", "commit", "signal" });
        }
    }
}

test "a frame with a hook shows in one commit with what the hook changed" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const expectEvents = SyncPresentTest.expectEvents;
    const sc = &t.surf.swapchain.?;
    try t.showFrame();

    const shown = sc.swapchain;
    t.request();
    try t.draw();
    const second = sc.swapchain;
    try std.testing.expect(second != shown);
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain3, shown), sc.previous);

    // The backend waits for the GPU, with another signal, before the hook, and nothing changes on screen until after it.
    try std.testing.expect(try t.end());
    try expectEvents(&.{ "wait", "present", "signal", "signal" });
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain3, second), SyncPresentTest.recorded_present);
    try std.testing.expectEqual(@as(win32.UINT, 0), SyncPresentTest.present_interval);
    try t.hostCommit();
    try expectEvents(&.{});
    try t.finish();
    try expectEvents(&.{ "content", "commit" });
    try t.hostCommit();
    try expectEvents(&.{"commit"});

    // Without a hook, the frame goes to the shown swapchain as ever.
    try t.draw();
    try std.testing.expectEqual(second, sc.swapchain);
    try std.testing.expect(!try t.end());
    try expectEvents(&.{ "present", "signal" });
    try std.testing.expectEqual(@as(win32.UINT, 1), SyncPresentTest.present_interval);

    // The next one with a hook goes to the swapchain replaced before.
    t.request();
    try t.draw();
    try std.testing.expectEqual(shown, sc.swapchain);
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain3, null), sc.spare);
    try std.testing.expect(try t.end());
    try t.finish();
    try expectEvents(&.{ "wait", "present", "signal", "signal", "content", "commit" });
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain3, second), sc.spare);
}

test "a frame drawn before its hook was requested is presented after the hook" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const expectEvents = SyncPresentTest.expectEvents;
    const sc = &t.surf.swapchain.?;
    try t.showFrame();

    const shown = sc.swapchain;
    try t.draw();
    t.request();
    try t.draw(); // a later draw of the frame
    try std.testing.expectEqual(shown, sc.swapchain);
    try std.testing.expect(try t.end());
    try expectEvents(&.{ "wait", "signal", "signal" });
    try t.finish();
    try expectEvents(&.{ "present", "commit" });
    try std.testing.expectEqual(@as(win32.UINT, 0), SyncPresentTest.present_interval);

    // A failure to present leaves what the hook changed to commit.
    try t.draw();
    t.request();
    try std.testing.expect(try t.end());
    SyncPresentTest.fail_present = true;
    SyncPresentTest.event_count = 0;
    try t.finish();
    try expectEvents(&.{ "present", "commit" });
    try std.testing.expect(!sc.buffers_valid);
}

test "a hook's changes are committed without a frame, and after a failed one" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const expectEvents = SyncPresentTest.expectEvents;
    const sc = &t.surf.swapchain.?;
    try t.showFrame();

    t.request();
    try std.testing.expect(try t.end());
    SyncPresentTest.event_count = 0;
    try t.hostCommit();
    try t.finish();
    try expectEvents(&.{"commit"});
    // The request was for one present.
    try std.testing.expect(!try t.end());

    // The visual keeps the shown swapchain if the frame could not be presented.
    t.request();
    try t.draw();
    SyncPresentTest.fail_present = true;
    try std.testing.expect(try t.end());
    SyncPresentTest.event_count = 0;
    try t.finish();
    try expectEvents(&.{"commit"});
    try std.testing.expect(sc.attach_pending);

    SyncPresentTest.fail_present = false;
    try t.draw();
    try std.testing.expect(!try t.end());
    try std.testing.expect(!sc.attach_pending);
}

test "a failed commit after a hook is tried again" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const expectEvents = SyncPresentTest.expectEvents;
    const sc = &t.surf.swapchain.?;
    try t.showFrame();

    for ([_]bool{ true, false }) |detached| {
        if (detached) t.request();
        try t.draw();
        t.request();
        try std.testing.expect(try t.end());
        SyncPresentTest.fail_commit = true;
        try t.finish(); // Only the third failure in a row is reported.
        SyncPresentTest.fail_commit = false;
        try std.testing.expectEqual(detached, sc.attach_pending);
        try std.testing.expect(!t.backend.isDeviceLost());

        // The host may commit again, and the next present does.
        SyncPresentTest.event_count = 0;
        try t.hostCommit();
        try expectEvents(&.{"commit"});
        try t.draw();
        try std.testing.expect(!try t.end());
        if (detached) {
            try expectEvents(&.{ "present", "signal", "content", "commit", "signal" });
        } else {
            try expectEvents(&.{ "present", "commit", "signal" });
        }
        try std.testing.expect(!sc.attach_pending and !sc.commit_pending);
    }
}

test "the host learns of the third failed commit in a row, with hooks or without" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const S = SyncPresentTest;
    const attach = [_][]const u8{ "content", "commit", "content" };
    try t.showFrame();

    const Step = struct { hook: bool = false, draw: bool = false, fail: bool = true, told: bool = false, want: []const []const u8 };
    for ([_]Step{
        // A frame in another swapchain, with a hook. Then only another surface is presented, if any.
        .{ .hook = true, .draw = true, .want = &([_][]const u8{ "wait", "present", "signal", "signal" } ++ attach) },
        .{ .want = &attach },
        .{ .told = true, .want = &attach },
        .{ .hook = true, .told = true, .want = &attach },
        .{ .draw = true, .told = true, .want = &([_][]const u8{ "present", "signal" } ++ attach ++ [_][]const u8{"signal"}) },
        .{ .fail = false, .want = &.{ "content", "commit" } },
        .{ .fail = false, .want = &.{} },
        // Without a frame, and in the shown swapchain.
        .{ .hook = true, .want = &.{"commit"} },
        .{ .want = &.{"commit"} },
        .{ .draw = true, .told = true, .want = &.{ "present", "commit", "signal" } },
        .{ .hook = true, .fail = false, .want = &.{"commit"} },
        .{ .fail = false, .want = &.{} },
    }, 0..) |step, i| {
        errdefer std.debug.print("step {d}\n", .{i});
        if (step.hook) t.request();
        if (step.draw) try t.draw();
        S.fail_commit = step.fail;
        var buf: [128]u8 = undefined;
        var diag = Diag.init(&buf, buf.len);
        const flags = try t.endFlags(&diag);
        try std.testing.expectEqual(step.hook, flags & abi.result_needs_main_thread_present != 0);
        if (step.hook) {
            try std.testing.expectEqual(step.told, std.meta.isError(t.backend.finishSyncPresent(&diag)));
        }
        try std.testing.expectEqual(step.told and !step.hook, flags & abi.result_composition_failed != 0);
        if (step.told) try std.testing.expect(std.mem.indexOf(u8, diag.slice(), "Commit") != null);
        if (!step.hook and !step.told) try std.testing.expectEqualStrings("", diag.slice());
        try S.expectEvents(step.want);
    }

    // A resize leaves nothing to show until the next frame.
    t.request();
    S.fail_commit = true;
    try std.testing.expect(try t.end());
    try t.finish();
    var diag = Diag.none();
    try t.backend.newScreenImage(2, t.handle, 1100, 240, &diag);
    S.event_count = 0;
    try std.testing.expect(!try t.end());
    try S.expectEvents(&.{"signal"});

    // A lost device is an error at once.
    S.commit_error = win32.DXGI_ERROR_DEVICE_REMOVED;
    try t.draw();
    try std.testing.expectError(error.DeviceLost, t.end());
    try std.testing.expect(t.backend.isDeviceLost());
}

test "a hook is refused once its frame has started in the shown swapchain" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const S = SyncPresentTest;
    const sc = &t.surf.swapchain.?;
    var diag = Diag.none();
    try t.showFrame();

    // A refused request leaves the frame, and the next one, as without a hook.
    try t.draw();
    try std.testing.expect(!t.trySync());
    try t.draw();
    try std.testing.expect(!t.trySync());
    try std.testing.expect(!try t.end());
    try std.testing.expect(!try t.end());

    // The frame of an accepted one can wait for more.
    try std.testing.expect(t.trySync());
    try t.draw();
    try std.testing.expect(sc.attach_pending and t.trySync());
    try std.testing.expect(try t.end());
    // From here on, they are for the next present.
    try std.testing.expect(t.trySync());
    try t.finish();
    try std.testing.expect(try t.end());
    try t.finish();

    // So can a frame that is in a new swapchain for another reason.
    t.backend.surfaceSetOpaque(t.handle, true);
    try t.draw();
    try std.testing.expect(sc.attach_pending and t.trySync());
    try std.testing.expect(try t.end());
    try t.finish();

    // An accepted hook whose frame cannot go to another swapchain is the last one.
    try std.testing.expect(t.trySync());
    t.surf.dcomp.?.stalled = true;
    S.stalled = true;
    try t.draw();
    try std.testing.expect(!sc.attach_pending and !t.trySync());
    try std.testing.expect(try t.end());
    try t.finish();
    S.stalled = false;
    t.surf.dcomp.?.stalled = false;

    // The first draw refuses hooks before it has chosen the swapchain, here while it waits for the GPU.
    sc.shrink_requested = true;
    S.try_in_signal = &t;
    try t.draw();
    try std.testing.expectEqual(@as(?bool, false), S.tried);
    try std.testing.expect(!try t.end());

    // The draws of a rejected batch have not started the frame.
    _ = try t.backend.readySlot(&diag);
    try t.backend.maybeShrinkScreenSwapChain(t.handle, 320, 240, &diag);
    try std.testing.expect(!t.trySync());
    _ = t.backend.abortBatch();
    try std.testing.expect(t.trySync());
    try std.testing.expect(try t.end());
    try t.finish();

    try std.testing.expect(!t.backend.surfaceTrySyncPresent(t.handle + 1000));
}

test "frames with hooks tell whether the window is occluded" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const S = SyncPresentTest;
    try t.showFrame();

    for ([_]bool{ true, true, false, false, true, false }) |occluded| {
        S.occlude = occluded;
        // In another swapchain, and in the shown one, which is only presented after the hook.
        for ([_]bool{ true, false }) |detached| {
            if (detached) t.request();
            try t.draw();
            t.request();
            try std.testing.expect(try t.end());
            try t.finish();
            try std.testing.expectEqual(occluded, t.backend.isOccluded());
        }
    }

    // endBatch cannot know yet that a frame which is presented after the hook is not visible any more.
    S.occlude = true;
    try t.draw();
    t.request();
    try std.testing.expect(try t.end());
    try t.finish();
    try std.testing.expect(t.backend.isOccluded());

    // One visible window is enough, presented before the hooks or after them.
    t.other_hwnd = S.createWindow(&t.user32) orelse return S.unavailable("a window", "CreateWindowExA failed");
    var desc = std.mem.zeroes(abi.SurfaceDesc);
    desc.kind = @backingInt(abi.SurfaceKind.hwnd);
    desc.flags = abi.surface_transparent;
    desc.handle1 = @intFromPtr(t.other_hwnd.?);
    var caps: abi.SurfaceCaps = undefined;
    var diag = Diag.none();
    const other = try t.backend.createSurface(&desc, &caps, &diag);
    try t.backend.newScreenImage(2, other, 320, 240, &diag);
    const other_surf = t.backend.surfaces.getOpt(other).?.*;
    for ([_]bool{ true, false }) |other_visible| {
        try t.draw();
        t.request();
        try t.backend.maybeShrinkScreenSwapChain(other, 320, 240, &diag);
        other_surf.drawn = true;
        const chain = other_surf.swapchain.?.swapchain;
        chain.vtbl = S.chain_vtbl.get();
        S.visible_chain = if (other_visible) chain else t.surf.swapchain.?.swapchain;
        try std.testing.expect(try t.end());
        try t.finish();
        try std.testing.expect(!t.backend.isOccluded());
    }
}

test "each frame waits for the commit of the one before" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const expectEvents = SyncPresentTest.expectEvents;
    try t.showFrame();

    // Wherever the frame is drawn,
    for (0..2) |_| {
        try t.draw();
        t.request();
        try std.testing.expect(try t.end());
        try t.finish();
        try expectEvents(&.{ "wait", "signal", "signal", "present", "commit" });
    }
    // but only once, and not for commits without a frame, after which the compositor might make none.
    try std.testing.expect(t.surf.dcomp.?.waitForCommit());
    try expectEvents(&.{"wait"});
    try std.testing.expect(t.surf.dcomp.?.waitForCommit());
    t.request();
    try std.testing.expect(try t.end());
    try t.finish();
    try t.hostCommit();
    SyncPresentTest.event_count = 0;
    try t.draw();
    t.request();
    try std.testing.expect(try t.end());
    try expectEvents(&.{ "signal", "signal" });
    try t.finish();
}

test "frames with hooks go on while the compositor makes no frames" {
    for ([_]win32.HRESULT{ win32.S_OK, win32.E_FAIL }) |stats_hr| {
        var t = try SyncPresentTest.init();
        defer t.deinit();
        const expectEvents = SyncPresentTest.expectEvents;
        const limit = 50 * std.time.ns_per_ms;
        try t.showFrame();
        const sc = &t.surf.swapchain.?;
        const shown = sc.swapchain;
        SyncPresentTest.frame_pending = true;
        SyncPresentTest.stalled = true;
        SyncPresentTest.stats_hr = stats_hr;
        SyncPresentTest.setLimit(limit);
        const start = time.monotonicNs();
        var diag = Diag.none();
        try t.surf.dcomp.?.commitFrame(&diag);
        SyncPresentTest.event_count = 0;

        // The wait gives up only once the frame is in another swapchain, which the visual might still
        // show.
        t.request();
        try t.draw();
        const other = sc.swapchain;
        try std.testing.expect(other != shown);
        try std.testing.expect(try t.end());
        try std.testing.expect(time.monotonicNs() - start >= limit);
        try expectEvents(&.{ "signal", "signal" });
        try t.hostCommit();
        try t.finish();
        try expectEvents(&.{ "present", "signal", "content", "commit" });

        // The next ones do not wait at all, and leave the spare swapchain alone.
        SyncPresentTest.setLimit(std.time.ns_per_hour);
        for (0..3) |_| {
            t.request();
            try t.draw();
            try std.testing.expect(sc.swapchain == other and sc.spare == shown);
            try std.testing.expect(try t.end());
            try t.finish();
            try expectEvents(&.{ "signal", "signal", "present", "commit" });
        }
        try t.hostCommit();
        try expectEvents(&.{"commit"});

        // The first frame that the compositor tells might be from before the stall, and one that it
        // does not tell ends no stall.
        for ([_]win32.HRESULT{ if (stats_hr == win32.S_OK) win32.E_FAIL else win32.S_OK, win32.S_OK }) |hr| {
            SyncPresentTest.stats_hr = hr;
            t.request();
            try t.draw();
            try std.testing.expect(try t.end());
            try t.finish();
            try expectEvents(&.{ "signal", "signal", "present", "commit" });
        }

        // The frames wait for the compositor again once it goes on, and until it stalls again.
        SyncPresentTest.stalled = false;
        for (0..2) |_| {
            t.request();
            try t.draw();
            try std.testing.expect(try t.end());
            try expectEvents(&.{ "wait", "present", "signal", "signal" });
            try t.finish();
            try expectEvents(&.{ "content", "commit" });
        }
        SyncPresentTest.stalled = true;
        SyncPresentTest.setLimit(limit);
        t.request();
        try t.draw();
        try std.testing.expect(try t.end());
        try t.finish();
        try expectEvents(&.{ "signal", "signal", "present", "signal", "content", "commit" });
    }
}

test "a commit waits for a frame after the first one that the compositor tells" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    try t.showFrame();
    var diag = Diag.none();
    SyncPresentTest.stats_hr = win32.E_FAIL;
    try t.surf.dcomp.?.commitFrame(&diag);
    SyncPresentTest.event_count = 0;
    SyncPresentTest.stats_hr = win32.S_OK;
    SyncPresentTest.stalled = true;
    SyncPresentTest.setLimit(50 * std.time.ns_per_ms);
    try std.testing.expect(!t.surf.dcomp.?.waitForCommit());
    try SyncPresentTest.expectEvents(&.{});
}

test "a commit long ago needs no wait" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    try t.showFrame();
    _ = t.surf.dcomp.?.lastFrameTime(); // the compositor processes the first frame
    SyncPresentTest.setLimit(0);
    SyncPresentTest.stalled = true;
    try t.hostCommit();
    t.request();
    try t.draw();
    try std.testing.expect(try t.end());
    try SyncPresentTest.expectEvents(&.{ "present", "signal", "signal" });
    try t.finish();
}

test "a failed SetContent after a hook lets the host commit again" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const sc = &t.surf.swapchain.?;
    try t.showFrame();

    t.request();
    try t.draw();
    try std.testing.expect(try t.end());
    SyncPresentTest.fail_content = true;
    try t.finish();
    SyncPresentTest.fail_content = false;
    SyncPresentTest.event_count = 0;
    try t.hostCommit();
    try SyncPresentTest.expectEvents(&.{"commit"});
    try std.testing.expect(sc.attach_pending);
    try t.showFrame();
    try std.testing.expect(!sc.attach_pending);
}

test "a swapchain of another alpha mode is not kept as the spare one" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const sc = &t.surf.swapchain.?;
    try t.showFrame();

    // The detached swapchain is replaced before it was shown.
    t.request();
    try t.draw();
    SyncPresentTest.fail_present = true;
    try std.testing.expect(try t.end());
    try t.finish();
    SyncPresentTest.fail_present = false;
    try std.testing.expect(sc.attach_pending and sc.reuse_previous);

    t.backend.surfaceSetOpaque(t.handle, true);
    t.request();
    try t.draw();
    try std.testing.expect(sc.is_opaque);
    try std.testing.expect(try t.end());
    try t.finish();
    try std.testing.expect(!sc.attach_pending);
    try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain3, null), sc.spare);
}

test "the spare swapchain goes with trim and with another size" {
    var t = try SyncPresentTest.init();
    defer t.deinit();
    const sc = &t.surf.swapchain.?;
    var diag = Diag.none();
    try t.showFrame();

    for ([_]bool{ true, false }) |trim| {
        t.request();
        try t.draw();
        try std.testing.expect(try t.end());
        try t.finish();
        try std.testing.expect(sc.spare != null);
        if (trim) {
            try t.backend.trim(&diag);
            sc.shrink_requested = false;
        } else {
            try t.backend.newScreenImage(2, t.handle, 1100, 240, &diag);
            // Without a hook waiting, the shown swapchain is resized.
            try std.testing.expect(!sc.attach_pending);
        }
        try std.testing.expectEqual(@as(?*dxgi.IDXGISwapChain3, null), sc.spare);
        try t.showFrame();
    }

    // With one, a swapchain of the new size replaces it, as a resize would change the shown frame.
    t.request();
    try t.backend.newScreenImage(3, t.handle, 2100, 240, &diag);
    try std.testing.expect(sc.attach_pending and sc.previous != null and !sc.reuse_previous);
    try std.testing.expectEqual(@as(u32, 3072), sc.buffer_width);
    try t.draw();
    try std.testing.expect(try t.end());
    try t.finish();
    try std.testing.expect(!sc.attach_pending and sc.spare == null);

    // The same goes for a resize at the frame's first draw.
    sc.shrink_requested = true;
    t.request();
    try t.draw();
    try std.testing.expect(sc.attach_pending);
    try std.testing.expectEqual(@as(u32, 320), sc.buffer_width);
    try std.testing.expect(try t.end());
    try t.finish();
}

/// Fake COM objects for `DCompSolidPainter`, which record what it does with them, in order.
const FakePaint = struct {
    const max_events = 32;
    var events: [max_events][]const u8 = undefined;
    var event_count: usize = 0;

    var factory_vtbl: dxgi.IDXGIFactory4.Vtbl = undefined;
    var chain_vtbl: dxgi.IDXGISwapChain1.Vtbl = undefined;
    var buffer_vtbl: d3d12.ID3D12Resource.Vtbl = undefined;
    var device_vtbl: d3d12.ID3D12Device.Vtbl = undefined;
    var alloc_vtbl: d3d12.ID3D12CommandAllocator.Vtbl = undefined;
    var list_vtbl: d3d12.ID3D12GraphicsCommandList.Vtbl = undefined;
    var queue_vtbl: d3d12.ID3D12CommandQueue.Vtbl = undefined;
    var fence_vtbl: d3d12.ID3D12Fence.Vtbl = undefined;
    var heap_vtbl: d3d12.ID3D12DescriptorHeap.Vtbl = undefined;
    var factory: dxgi.IDXGIFactory4 = undefined;
    var chain: dxgi.IDXGISwapChain1 = undefined;
    var buffer: d3d12.ID3D12Resource = undefined;
    var device: d3d12.ID3D12Device = undefined;
    var alloc: d3d12.ID3D12CommandAllocator = undefined;
    var list: d3d12.ID3D12GraphicsCommandList = undefined;
    var queue: d3d12.ID3D12CommandQueue = undefined;
    var fence: d3d12.ID3D12Fence = undefined;
    var heap: d3d12.ID3D12DescriptorHeap = undefined;

    /// The call that fails, by the name of its event.
    var failing: ?[]const u8 = null;
    var present_hr: win32.HRESULT = win32.S_OK;
    var removed_reason: win32.HRESULT = win32.S_OK;
    /// What the fence tells, and what the queue was last told to signal it with.
    var completed: u64 = 0;
    var signaled: u64 = 0;
    /// What the GPU has done by the time the queue's signal returns.
    var at_signal: enum { done, busy, removed } = .done;
    /// What a wait for the event does. The first `early_wakes` return before the GPU is done.
    var at_wait: enum { done, removed, removed_fence, fails } = .done;
    var early_wakes: u32 = 0;
    /// What the painter passed.
    var desc: dxgi.DXGI_SWAP_CHAIN_DESC1 = undefined;
    var chain_queue: ?*anyopaque = null;
    var color: [4]f32 = undefined;
    var rtv: usize = 0;
    var painter_releases: u32 = 0;

    fn record(event: []const u8) void {
        events[event_count] = event;
        event_count += 1;
    }

    fn hr(event: []const u8) win32.HRESULT {
        record(event);
        if (failing) |f| if (std.mem.eql(u8, f, event)) return win32.E_FAIL;
        return win32.S_OK;
    }

    fn createSwapChain(_: *dxgi.IDXGIFactory4, q: *anyopaque, d: *const dxgi.DXGI_SWAP_CHAIN_DESC1, _: ?*dxgi.IDXGIOutput, out: *?*dxgi.IDXGISwapChain1) callconv(.winapi) win32.HRESULT {
        const res = hr("create");
        if (win32.failed(res)) return res;
        chain_queue = q;
        desc = d.*;
        out.* = &chain;
        return res;
    }

    fn getBuffer(_: *dxgi.IDXGISwapChain1, index: win32.UINT, _: *const com.GUID, out: *?*anyopaque) callconv(.winapi) win32.HRESULT {
        const res = hr(if (index == 0) "buffer" else "another buffer");
        if (win32.succeeded(res)) out.* = &buffer;
        return res;
    }

    fn present(_: *dxgi.IDXGISwapChain1, interval: win32.UINT, flags: win32.UINT) callconv(.winapi) win32.HRESULT {
        record(if (interval == 0 and flags == 0) "present" else "present with arguments");
        return present_hr;
    }

    fn chainRelease(_: *dxgi.IDXGISwapChain1) callconv(.winapi) u32 {
        record("release chain");
        return 0;
    }

    fn bufferRelease(_: *d3d12.ID3D12Resource) callconv(.winapi) u32 {
        record("release buffer");
        return 0;
    }

    fn createRtv(_: *d3d12.ID3D12Device, res: ?*d3d12.ID3D12Resource, _: ?*const d3d12.D3D12_RENDER_TARGET_VIEW_DESC, dst: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE) callconv(.winapi) void {
        record(if (res == &buffer) "rtv" else "rtv of something else");
        rtv = dst.ptr;
    }

    fn getDeviceRemovedReason(_: *d3d12.ID3D12Device) callconv(.winapi) win32.HRESULT {
        return removed_reason;
    }

    fn allocReset(_: *d3d12.ID3D12CommandAllocator) callconv(.winapi) win32.HRESULT {
        return hr("alloc reset");
    }

    fn listReset(_: *d3d12.ID3D12GraphicsCommandList, a: *d3d12.ID3D12CommandAllocator, _: ?*d3d12.ID3D12PipelineState) callconv(.winapi) win32.HRESULT {
        std.debug.assert(a == &alloc);
        return hr("list reset");
    }

    fn barrier(_: *d3d12.ID3D12GraphicsCommandList, n: win32.UINT, barriers: [*]const d3d12.D3D12_RESOURCE_BARRIER) callconv(.winapi) void {
        const t = barriers[0].u.Transition;
        const present_state = d3d12.D3D12_RESOURCE_STATE_PRESENT;
        const target_state = d3d12.D3D12_RESOURCE_STATE_RENDER_TARGET;
        if (n != 1 or t.pResource != &buffer) {
            record("bad barrier");
        } else if (t.StateBefore == present_state and t.StateAfter == target_state) {
            record("to target");
        } else if (t.StateBefore == target_state and t.StateAfter == present_state) {
            record("to present");
        } else {
            record("bad barrier");
        }
    }

    fn clear(_: *d3d12.ID3D12GraphicsCommandList, view: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE, c: *const [4]f32, n: win32.UINT, _: ?[*]const win32.RECT) callconv(.winapi) void {
        record(if (view.ptr == rtv and n == 0) "clear" else "clear of something else");
        color = c.*;
    }

    fn close(_: *d3d12.ID3D12GraphicsCommandList) callconv(.winapi) win32.HRESULT {
        return hr("close");
    }

    fn execute(_: *d3d12.ID3D12CommandQueue, n: win32.UINT, lists: [*]const *d3d12.ID3D12GraphicsCommandList) callconv(.winapi) void {
        record(if (n == 1 and lists[0] == &list) "execute" else "execute something else");
    }

    fn signal(_: *d3d12.ID3D12CommandQueue, f: *d3d12.ID3D12Fence, value: u64) callconv(.winapi) win32.HRESULT {
        std.debug.assert(f == &fence);
        const res = hr("signal");
        if (win32.failed(res)) return res;
        signaled = value;
        switch (at_signal) {
            .done => completed = value,
            .busy => {},
            .removed => completed = std.math.maxInt(u64),
        }
        return res;
    }

    fn getCompletedValue(_: *d3d12.ID3D12Fence) callconv(.winapi) u64 {
        return completed;
    }

    fn setEventOnCompletion(_: *d3d12.ID3D12Fence, value: u64, _: win32.HANDLE) callconv(.winapi) win32.HRESULT {
        return hr(if (value == signaled) "event" else "event for another value");
    }

    fn wait() bool {
        record("wait");
        if (early_wakes > 0) {
            early_wakes -= 1;
            return true;
        }
        switch (at_wait) {
            .done => completed = signaled,
            // The device tells that it is removed, or only its fence does.
            .removed => removed_reason = win32.DXGI_ERROR_DEVICE_REMOVED,
            .removed_fence => completed = std.math.maxInt(u64),
            .fails => return false,
        }
        return true;
    }

    fn painterRelease(_: *anyopaque) callconv(.winapi) u32 {
        painter_releases += 1;
        return 0;
    }

    /// A painter that has made its objects, and the state of a GPU that is done at once.
    fn createCommandList(
        _: *d3d12.ID3D12Device,
        _: u32,
        _: d3d12.D3D12_COMMAND_LIST_TYPE,
        _: *d3d12.ID3D12CommandAllocator,
        _: ?*d3d12.ID3D12PipelineState,
        _: *const com.GUID,
        out: *?*anyopaque,
    ) callconv(.winapi) win32.HRESULT {
        const res = hr("create list");
        if (win32.failed(res)) return res;
        out.* = @ptrCast(&list);
        return win32.S_OK;
    }

    fn painter() DCompSolidPainter {
        factory_vtbl.CreateSwapChainForComposition = createSwapChain;
        chain_vtbl.GetBuffer = getBuffer;
        chain_vtbl.Present = present;
        chain_vtbl.Release = chainRelease;
        buffer_vtbl.Release = bufferRelease;
        device_vtbl.CreateRenderTargetView = createRtv;
        device_vtbl.GetDeviceRemovedReason = getDeviceRemovedReason;
        device_vtbl.CreateCommandList = createCommandList;
        alloc_vtbl.Reset = allocReset;
        alloc_vtbl.Release = @ptrCast(&painterRelease);
        list_vtbl.Reset = listReset;
        list_vtbl.ResourceBarrier = barrier;
        list_vtbl.ClearRenderTargetView = clear;
        list_vtbl.Close = close;
        list_vtbl.Release = @ptrCast(&painterRelease);
        queue_vtbl.ExecuteCommandLists = execute;
        queue_vtbl.Signal = signal;
        queue_vtbl.Release = @ptrCast(&painterRelease);
        fence_vtbl.GetCompletedValue = getCompletedValue;
        fence_vtbl.SetEventOnCompletion = setEventOnCompletion;
        fence_vtbl.Release = @ptrCast(&painterRelease);
        heap_vtbl.Release = @ptrCast(&painterRelease);
        factory = .{ .vtbl = &factory_vtbl };
        chain = .{ .vtbl = &chain_vtbl };
        buffer = .{ .vtbl = &buffer_vtbl };
        device = .{ .vtbl = &device_vtbl };
        alloc = .{ .vtbl = &alloc_vtbl };
        list = .{ .vtbl = &list_vtbl };
        queue = .{ .vtbl = &queue_vtbl };
        fence = .{ .vtbl = &fence_vtbl };
        heap = .{ .vtbl = &heap_vtbl };
        event_count = 0;
        failing = null;
        present_hr = win32.S_OK;
        removed_reason = win32.S_OK;
        completed = 0;
        signaled = 0;
        at_signal = .done;
        at_wait = .done;
        early_wakes = 0;
        chain_queue = null;
        rtv = 0;
        painter_releases = 0;
        DCompSolidPainter.test_wait = wait;
        return .{
            .bg_queue = &queue,
            .bg_alloc = &alloc,
            .bg_cmd_list = &list,
            .bg_rtv_heap = &heap,
            .bg_rtv = .{ .ptr = 0x1000 },
            .bg_fence = &fence,
            // Never waited for: `wait` stands in.
            .bg_event = @ptrFromInt(0x10),
        };
    }

    fn done() void {
        DCompSolidPainter.test_wait = null;
    }

    fn paint(p: *DCompSolidPainter) Error!DCompSolidPainter.Painted {
        var diag = Diag.none();
        return p.createPaintedSwapChain(&factory, &device, 0x11, 0x22, 0x33, &diag);
    }

    fn expectEvents(want: []const []const u8) !void {
        defer event_count = 0;
        errdefer for (events[0..event_count]) |e| std.debug.print("event: {s}\n", .{e});
        try std.testing.expectEqual(want.len, event_count);
        for (want, events[0..event_count]) |w, got| try std.testing.expectEqualStrings(w, got);
    }

    /// What every paint does until the queue has its commands and the swapchain is presented.
    const submitted = [_][]const u8{ "create", "buffer", "rtv", "alloc reset", "list reset", "to target", "clear", "to present", "close", "execute", "present", "signal" };

    fn expectSubmittedThen(then: []const []const u8) !void {
        var want: [max_events][]const u8 = undefined;
        @memcpy(want[0..submitted.len], &submitted);
        @memcpy(want[submitted.len..][0..then.len], then);
        try expectEvents(want[0 .. submitted.len + then.len]);
    }
};

test "a background is one opaque pixel in a swapchain of its own, presented once the GPU is done" {
    const f = FakePaint;
    var painter = f.painter();
    defer f.done();

    const painted = try f.paint(&painter);
    try f.expectSubmittedThen(&.{"release buffer"});
    try std.testing.expectEqual(&f.chain, painted.sc);
    try std.testing.expect(!painted.occluded);
    try std.testing.expect(!painter.poisoned);
    try std.testing.expectEqual(@as(u64, 1), painter.bg_fence_val);

    // The swapchain is the queue's own, not the render thread's.
    try std.testing.expectEqual(@as(?*anyopaque, @ptrCast(&f.queue)), f.chain_queue);
    try std.testing.expectEqual(@as(usize, 0x1000), f.rtv);
    try std.testing.expectEqual([4]f32{ 17.0 / 255.0, 34.0 / 255.0, 51.0 / 255.0, 1 }, f.color);
    try std.testing.expectEqual([2]u32{ 1, 1 }, [2]u32{ f.desc.Width, f.desc.Height });
    try std.testing.expectEqual(dxgi.DXGI_FORMAT_B8G8R8A8_UNORM, f.desc.Format);
    try std.testing.expectEqual(@as(win32.BOOL, 0), f.desc.Stereo);
    try std.testing.expectEqual([2]u32{ 1, 0 }, [2]u32{ f.desc.SampleDesc.Count, f.desc.SampleDesc.Quality });
    try std.testing.expectEqual(dxgi.DXGI_USAGE_RENDER_TARGET_OUTPUT, f.desc.BufferUsage);
    try std.testing.expectEqual(@as(u32, 2), f.desc.BufferCount);
    try std.testing.expectEqual(dxgi.DXGI_SCALING_STRETCH, f.desc.Scaling);
    try std.testing.expectEqual(dxgi.DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL, f.desc.SwapEffect);
    try std.testing.expectEqual(dxgi.DXGI_ALPHA_MODE_IGNORE, f.desc.AlphaMode);
    try std.testing.expectEqual(@as(u32, 0), f.desc.Flags);

    // A GPU that is not done yet is waited for, also if it wakes the wait too early.
    f.at_signal = .busy;
    _ = try f.paint(&painter);
    try f.expectSubmittedThen(&.{ "event", "wait", "release buffer" });
    try std.testing.expectEqual(@as(u64, 2), painter.bg_fence_val);
    f.early_wakes = 2;
    _ = try f.paint(&painter);
    try f.expectSubmittedThen(&.{ "event", "wait", "event", "wait", "event", "wait", "release buffer" });

    // An occluded window is not a failure. The caller is told.
    f.present_hr = win32.DXGI_STATUS_OCCLUDED;
    const occluded = try f.paint(&painter);
    try f.expectSubmittedThen(&.{ "event", "wait", "release buffer" });
    try std.testing.expect(occluded.occluded);
    try std.testing.expect(!painter.poisoned);
}

test "a failed Present still waits for the GPU before the swapchain is released" {
    const f = FakePaint;
    var painter = f.painter();
    defer f.done();

    f.at_signal = .busy;
    f.present_hr = win32.E_FAIL;
    try std.testing.expectError(error.Internal, f.paint(&painter));
    try f.expectSubmittedThen(&.{ "event", "wait", "release buffer", "release chain" });
    try std.testing.expect(!painter.poisoned);

    f.present_hr = win32.DXGI_ERROR_DEVICE_REMOVED;
    try std.testing.expectError(error.DeviceLost, f.paint(&painter));
    try f.expectSubmittedThen(&.{ "event", "wait", "release buffer", "release chain" });
    try std.testing.expect(!painter.poisoned);

    // The painter still works.
    f.present_hr = win32.S_OK;
    _ = try f.paint(&painter);
    try f.expectSubmittedThen(&.{ "event", "wait", "release buffer" });
}

test "a paint that fails before its commands are submitted releases what it made" {
    const f = FakePaint;
    var painter = f.painter();
    defer f.done();

    const cases = [_]struct { fail: []const u8, events: []const []const u8 }{
        .{ .fail = "create", .events = &.{"create"} },
        .{ .fail = "buffer", .events = &.{ "create", "buffer", "release chain" } },
        .{ .fail = "alloc reset", .events = &.{ "create", "buffer", "rtv", "alloc reset", "release buffer", "release chain" } },
        .{ .fail = "list reset", .events = &.{ "create", "buffer", "rtv", "alloc reset", "list reset", "release buffer", "release chain" } },
        .{ .fail = "close", .events = &.{ "create", "buffer", "rtv", "alloc reset", "list reset", "to target", "clear", "to present", "close", "release buffer", "release chain" } },
    };
    for (cases) |case| {
        f.failing = case.fail;
        try std.testing.expectError(error.Internal, f.paint(&painter));
        try f.expectEvents(case.events);
        try std.testing.expect(!painter.poisoned);
        try std.testing.expectEqual(@as(u64, 0), painter.bg_fence_val);
    }
    // After the pre-submit Close failure above, bg_cmd_list was discarded so the next paint
    // creates a fresh closed command list instead of hitting D3D12's permanent Reset failure.
    try std.testing.expect(painter.bg_cmd_list == null);
    // A removed device is what failed (recreating the list succeeds, then Close fails again).
    f.removed_reason = win32.DXGI_ERROR_DEVICE_REMOVED;
    f.failing = "close";
    // Note: ensureInit closes the freshly created list; fail on the recording close via a counter
    // isn't needed if we pre-set bg_cmd_list = &f.list to isolate the removed-device path, then
    // test clean recovery after a failed recording Close below.
    painter.bg_cmd_list = &f.list;
    try std.testing.expectError(error.DeviceLost, f.paint(&painter));
    try f.expectEvents(&.{ "create", "buffer", "rtv", "alloc reset", "list reset", "to target", "clear", "to present", "close", "release buffer", "release chain" });
    try std.testing.expect(painter.bg_cmd_list == null);

    // Recovery after a failed pre-submit Close: ensureInit recreates a fresh closed list and
    // painting succeeds cleanly.
    f.removed_reason = win32.S_OK;
    f.failing = null;
    _ = try f.paint(&painter);
    try f.expectEvents(&.{
        "create list", "close",
        "create", "buffer", "rtv", "alloc reset", "list reset", "to target", "clear", "to present", "close", "execute", "present", "signal", "release buffer",
    });
}

test "a paint that cannot tell whether the GPU is done releases nothing, and is the painter's last" {
    const f = FakePaint;
    const Case = struct { fail: ?[]const u8, events: []const []const u8 };
    const cases = [_]Case{
        .{ .fail = "signal", .events = &.{} },
        .{ .fail = "event", .events = &.{"event"} },
        .{ .fail = null, .events = &.{ "event", "wait" } }, // the wait fails
    };
    for (cases) |case| {
        for ([_]bool{ false, true }) |removed| {
            var painter = f.painter();
            defer f.done();
            f.at_signal = .busy;
            f.failing = case.fail;
            if (case.fail == null) f.at_wait = .fails;
            if (removed) f.removed_reason = win32.DXGI_ERROR_DEVICE_REMOVED;
            // Present failed as well: the swapchain is kept even so.
            f.present_hr = win32.E_FAIL;

            try std.testing.expectError(if (removed) error.DeviceLost else error.Internal, f.paint(&painter));
            try f.expectSubmittedThen(case.events);
            try std.testing.expect(painter.poisoned);

            // Nothing more is made, and nothing is released with the backend.
            f.failing = null;
            f.at_wait = .done;
            f.removed_reason = win32.S_OK;
            f.present_hr = win32.S_OK;
            try std.testing.expectError(error.Internal, f.paint(&painter));
            try f.expectEvents(&.{});
            painter.deinit();
            try std.testing.expectEqual(@as(u32, 0), f.painter_releases);
            try std.testing.expect(painter.bg_queue != null and painter.bg_event != null);
        }
    }
}

test "a device removed during a paint is told as lost, with nothing left in use" {
    const f = FakePaint;
    var painter = f.painter();
    defer f.done();

    // The fence of a removed device has the largest value, which is not a completed paint.
    f.at_signal = .removed;
    try std.testing.expectError(error.DeviceLost, f.paint(&painter));
    try f.expectSubmittedThen(&.{ "release buffer", "release chain" });
    try std.testing.expect(!painter.poisoned);

    // Removed while the paint waits, which ends the wait.
    for ([_]@TypeOf(f.at_wait){ .removed, .removed_fence }) |at_wait| {
        f.completed = 0;
        f.removed_reason = win32.S_OK;
        f.at_signal = .busy;
        f.at_wait = at_wait;
        try std.testing.expectError(error.DeviceLost, f.paint(&painter));
        try f.expectSubmittedThen(&.{ "event", "wait", "release buffer", "release chain" });
        try std.testing.expect(!painter.poisoned);
    }
}

test "DCompSolidPainter.deinit releases its objects once" {
    const f = FakePaint;
    var painter = f.painter();
    defer f.done();
    painter.bg_event = null; // not a real event to close
    _ = try f.paint(&painter);

    painter.deinit();
    try std.testing.expectEqual(@as(u32, 5), f.painter_releases); // queue, allocator, list, heap and fence
    try std.testing.expect(painter.bg_queue == null and painter.bg_alloc == null and painter.bg_cmd_list == null);
    try std.testing.expect(painter.bg_rtv_heap == null and painter.bg_fence == null);
    painter.deinit();
    try std.testing.expectEqual(@as(u32, 5), f.painter_releases);
}

test "an underlay visual gets, changes and loses its background with the real Direct3D and DirectComposition" {
    const T = SyncPresentTest;
    if (@import("builtin").os.tag != .windows) return error.SkipZigTest;
    var user32 = T.dynlib.DynLib.open("user32.dll") catch |err| return T.unavailable("user32.dll", @errorName(err));
    defer user32.close();
    const hwnd = T.createWindow(&user32) orelse return T.unavailable("a window", "CreateWindowExA failed");
    defer T.destroyWindow(&user32, hwnd);

    var diag_buf: [256]u8 = undefined;
    var diag = Diag.init(&diag_buf, diag_buf.len);
    errdefer std.debug.print("diag: {s}\n", .{diag.slice()});
    var opts = std.mem.zeroes(abi.DeviceOptions);
    opts.flags = abi.device_warp;
    opts.frames_in_flight = 2;
    var caps: abi.DriverCaps = undefined;
    const backend = Backend.init(std.testing.allocator, &opts, &caps, &diag) catch
        return T.unavailable("a WARP device", diag.slice());
    // A background that is still shown goes with the backend.
    defer backend.deinit();
    if (!backend.supports_dcomp) return T.unavailable("DirectComposition", "the device does not support it");

    var desc = std.mem.zeroes(abi.SurfaceDesc);
    desc.kind = @backingInt(abi.SurfaceKind.hwnd);
    desc.handle1 = @intFromPtr(hwnd);
    var surface_caps: abi.SurfaceCaps = undefined;
    const handle = try backend.createSurface(&desc, &surface_caps, &diag);
    const surf = backend.surfaces.getOpt(handle).?.*;
    if (surf.dcomp == null) return T.unavailable("DirectComposition", "the surface does not use it");
    const tree = &surf.dcomp.?;
    const painter = &backend.bg_painter;

    const visual = try backend.surfaceDCompCreateUnderlayVisual(handle, &diag);
    const addr = @intFromPtr(visual);
    const entry = tree.findUnderlay(addr).?;

    // No background yet: taking it away does nothing, and makes no painter.
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, false, 0, &diag);
    try std.testing.expect(!entry.has_bg);
    try std.testing.expect(painter.bg_queue == null);

    // The first color, before the visual has bounds.
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, true, 0x112233, &diag);
    try std.testing.expect(entry.has_bg and entry.bg_visual != null and entry.bg_swapchain != null);
    try std.testing.expectEqual(@as(u32, 0x112233), entry.bg_rgb);
    try std.testing.expectEqual(@as(u64, 1), painter.bg_fence_val);
    try std.testing.expectEqual(@as(u64, 1), painter.bg_fence.?.getCompletedValue());
    try std.testing.expect(!painter.poisoned);
    try std.testing.expect(painter.bg_queue.? != backend.cmd_queue);
    try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);
    try backend.surfaceDCompSetUnderlayVisualBounds(handle, visual, 10, 20, 200, 100, 0, 0, 0, 0, true, &diag);
    try backend.surfaceDCompCommit(handle, &diag);

    // The same color again paints nothing, unless the Present told of an occluded window.
    const first = entry.bg_swapchain.?;
    if (!entry.bg_dirty) {
        try backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, true, 0x112233, &diag);
        try std.testing.expectEqual(first, entry.bg_swapchain.?);
        try std.testing.expectEqual(@as(u64, 1), painter.bg_fence_val);
    }

    // Another color is another swapchain. The first one is released with the commit.
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, true, 0x445566, &diag);
    try std.testing.expect(entry.bg_swapchain.? != first);
    try std.testing.expectEqual(@as(u32, 0x445566), entry.bg_rgb);
    try std.testing.expectEqual(@as(u64, 2), painter.bg_fence_val);
    try std.testing.expectEqual(@as(usize, 1), tree.retired_bg.items.len);
    try std.testing.expectEqual(first, tree.retired_bg.items[0]);
    try backend.surfaceDCompSetUnderlayVisualBounds(handle, visual, 30, 40, 50, 60, 35, 45, 10, 10, true, &diag);
    try backend.surfaceDCompSetUnderlayVisualBounds(handle, visual, 30, 40, 50, 60, 0, 0, 0, 0, false, &diag);
    try backend.surfaceDCompCommit(handle, &diag);
    try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);

    // Without a color. Again, it does nothing.
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, false, 0, &diag);
    try std.testing.expect(!entry.has_bg and entry.bg_visual == null and entry.bg_swapchain == null);
    try std.testing.expectEqual(@as(usize, 1), tree.retired_bg.items.len);
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, false, 0, &diag);
    try std.testing.expectEqual(@as(usize, 1), tree.retired_bg.items.len);
    try backend.surfaceDCompCommit(handle, &diag);
    try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);

    // What is not an underlay visual of the surface is refused before it is used as a pointer:
    // misaligned addresses, the address of something else, and another surface.
    const paints = painter.bg_fence_val;
    for ([_]usize{ 1, 0x1001, addr + 1, addr + @sizeOf(usize), @intFromPtr(tree.root_visual), @intFromPtr(tree.swapchain_visual) }) |bad| {
        try std.testing.expectError(error.UnknownHandle, backend.surfaceDCompSetUnderlayVisualBackground(handle, bad, true, 0x112233, &diag));
        try std.testing.expectError(error.UnknownHandle, backend.surfaceDCompSetUnderlayVisualBackground(handle, bad, false, 0, &diag));
        try std.testing.expectError(error.UnknownHandle, backend.surfaceDCompSetUnderlayVisualBounds(handle, @ptrFromInt(bad), 0, 0, 1, 1, 0, 0, 0, 0, true, &diag));
        backend.surfaceDCompRemoveUnderlayVisual(handle, @ptrFromInt(bad));
    }
    try std.testing.expectError(error.UnknownHandle, backend.surfaceDCompSetUnderlayVisualBackground(handle +% 1, addr, true, 0x112233, &diag));
    try std.testing.expectEqual(paints, painter.bg_fence_val);
    try std.testing.expectEqual(@as(usize, 1), tree.underlay_visuals.items.len);
    try std.testing.expect(!backend.isDeviceLost());

    // A visual removed with its background, and then unknown.
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, true, 0x778899, &diag);
    backend.surfaceDCompRemoveUnderlayVisual(handle, visual);
    try std.testing.expectEqual(@as(usize, 0), tree.underlay_visuals.items.len);
    try std.testing.expectEqual(@as(usize, 1), tree.retired_bg.items.len);
    try std.testing.expectError(error.UnknownHandle, backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, true, 0x778899, &diag));
    try std.testing.expectError(error.UnknownHandle, backend.surfaceDCompSetUnderlayVisualBackground(handle, addr, false, 0, &diag));
    try backend.surfaceDCompCommit(handle, &diag);
    try std.testing.expectEqual(@as(usize, 0), tree.retired_bg.items.len);

    // Two visuals with backgrounds, one of them replaced without a commit, are left to deinit.
    const second = try backend.surfaceDCompCreateUnderlayVisual(handle, &diag);
    const third = try backend.surfaceDCompCreateUnderlayVisual(handle, &diag);
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, @intFromPtr(second), true, 0x000000, &diag);
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, @intFromPtr(third), true, 0xffffff, &diag);
    try backend.surfaceDCompSetUnderlayVisualBackground(handle, @intFromPtr(third), true, 0xff0000, &diag);
    try std.testing.expect(!painter.poisoned);
    try std.testing.expect(!backend.isDeviceLost());
}
