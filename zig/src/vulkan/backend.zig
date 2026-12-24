const std = @import("std");
const builtin = @import("builtin");
const deps = @import("deps.zig");
const abi = deps.abi;
const errors = deps.errors;
const handles = deps.handles;
const state_cache = deps.state_cache;
const sync = deps.sync;
const replayer = deps.replayer;
const upload_arena = deps.upload_arena;
const pixel_regions = deps.pixel_regions;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const instance_mod = @import("instance.zig");
const device_mod = @import("device.zig");
const memory_mod = @import("memory.zig");
const descriptors_mod = @import("descriptors.zig");
const renderpass_mod = @import("renderpass.zig");
const pipeline_mod = @import("pipeline.zig");
const swapchain_mod = @import("swapchain.zig");
const upload_mod = @import("upload.zig");
const copy_batcher_mod = @import("copy_batcher.zig");
const dmabuf_sync = @import("dmabuf_sync.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

const max_frames_in_flight: usize = 3;

const Image = struct {
    width: u32,
    height: u32,
    internal_width: u32,
    internal_height: u32,
    format: abi.PixelFormat,
    vk_format: vk.Format,
    has_depth: bool = false,
    is_screen: bool,
    is_external: bool = false,
    supports_transfer_src: bool = true,
    /// External image stored as B8G8R8A8 (ARGB8888/XRGB8888) but reported as RGBA8:
    /// readback must swap R and B.
    readback_swap_rb: bool = false,
    /// External XRGB/XBGR image whose X byte is undefined: readback must force alpha to 0xff.
    readback_force_opaque: bool = false,
    /// External images only: true while VK_QUEUE_FAMILY_FOREIGN_EXT owns the image (in GENERAL),
    /// which is always the case at command-buffer boundaries. See `useExternalImage`.
    needs_foreign_acquire: bool = false,
    used_in_active_cb: bool = false,
    last_used_serial: u64 = 0,
    release_token: u64 = 0,
    surface_handle: u64,
    vk_image: vk.Image = .null_handle,
    alloc: memory_mod.Allocation = .{},
    ext_memories: [abi.dmabuf_max_planes]vk.DeviceMemory = @splat(.null_handle),
    ext_memory_count: u8 = 0,
    acquire_semaphore: vk.Semaphore = .null_handle,
    sample_view: vk.ImageView = .null_handle,
    rt_view: vk.ImageView = .null_handle, // always identity swizzle; equals sample_view for RGBA8
    depth_image: vk.Image = .null_handle,
    depth_alloc: memory_mod.Allocation = .{},
    depth_view: vk.ImageView = .null_handle,
    framebuffer: vk.Framebuffer = .null_handle,
    layout: vk.ImageLayout = .undefined,
    depth_layout: vk.ImageLayout = .undefined,
};

const DestroyedImage = struct {
    vk_image: vk.Image,
    alloc: memory_mod.Allocation,
    ext_memories: [abi.dmabuf_max_planes]vk.DeviceMemory = @splat(.null_handle),
    ext_memory_count: u8 = 0,
    acquire_semaphore: vk.Semaphore = .null_handle,
    release_token: u64 = 0,
    sample_view: vk.ImageView,
    rt_view: vk.ImageView,
    depth_image: vk.Image = .null_handle,
    depth_alloc: memory_mod.Allocation = .{},
    depth_view: vk.ImageView = .null_handle,
    framebuffer: vk.Framebuffer,
};

/// Converts tightly packed 4-byte texels read back from an external image to RGBA8: swaps
/// B and R for B8G8R8A8-backed formats and forces alpha to 0xff for X formats.
pub fn fixupExternalReadback(px: []u8, swap_rb: bool, force_opaque: bool) void {
    var i: usize = 0;
    while (i + 4 <= px.len) : (i += 4) {
        if (swap_rb) std.mem.swap(u8, &px[i], &px[i + 2]);
        if (force_opaque) px[i + 3] = 0xff;
    }
}

const DeferredImage = struct {
    img: DestroyedImage,
    retire_serial: u64,
};

const DeferredShader = struct {
    shader: pipeline_mod.Shader,
    retire_serial: u64,
};

const ImgLayoutUndo = struct {
    id: u32,
    old_layout: vk.ImageLayout,
    is_depth: bool = false,
};

/// Undo-log entry for the swapchain-image bookkeeping of surface `handle` (see
/// `swapchain_mod.RecordedState`), restored by `abortBatch`.
const SwapchainUndo = struct {
    handle: u64,
    state: swapchain_mod.RecordedState,
};

const CmdEntry = struct {
    cb: vk.CommandBuffer,
    fence: vk.Fence,
    submitted: bool = false,
    submission_serial: u64 = 0,
};

const max_cached_descriptor_sets: usize = 2048;

const FrameSlot = struct {
    cmd_pool: vk.CommandPool = .null_handle,
    cmd_entries: std.ArrayList(CmdEntry) = .empty,
    cmd_used: usize = 0,
    upload: upload_mod.UploadRing = .{},
    desc_pool: descriptors_mod.DescriptorPoolRing = .{},
    desc_dirty: bool = false,
    deferred_semaphores: std.ArrayList(vk.Semaphore) = .empty,

    fn init(gpa: Allocator, dev: *const device_mod.Device, diag: *Diag) Error!FrameSlot {
        const pool_ci = vk.CommandPoolCreateInfo{
            .flags = vk.CommandPoolCreate.transient_bit | vk.CommandPoolCreate.reset_command_buffer_bit,
            .queueFamilyIndex = dev.graphics_queue_family,
        };
        var pool: vk.CommandPool = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateCommandPool(dev.handle, &pool_ci, null, &pool),
            diag,
            "vkCreateCommandPool",
        );
        // `slot` owns `pool` from here on; its single errdefer destroys the pool exactly once.
        var slot = FrameSlot{ .cmd_pool = pool };
        errdefer slot.deinit(gpa, dev, null);
        _ = try slot.acquireCmdEntry(gpa, dev, diag);
        slot.cmd_used = 0;
        return slot;
    }

    fn acquireCmdEntry(self: *FrameSlot, gpa: Allocator, dev: *const device_mod.Device, diag: *Diag) Error!*CmdEntry {
        if (self.cmd_used < self.cmd_entries.items.len) {
            return &self.cmd_entries.items[self.cmd_used];
        }
        const cb_ai = vk.CommandBufferAllocateInfo{
            .commandPool = self.cmd_pool,
            .level = .primary,
            .commandBufferCount = 1,
        };
        var cb: vk.CommandBuffer = null;
        try loader_mod.check(
            dev.disp.vkAllocateCommandBuffers(dev.handle, &cb_ai, @ptrCast(&cb)),
            diag,
            "vkAllocateCommandBuffers",
        );

        const fence_ci = vk.FenceCreateInfo{};
        var fence: vk.Fence = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateFence(dev.handle, &fence_ci, null, &fence),
            diag,
            "vkCreateFence",
        );
        errdefer dev.disp.vkDestroyFence(dev.handle, fence, null);

        self.cmd_entries.append(gpa, .{
            .cb = cb,
            .fence = fence,
            .submitted = false,
        }) catch return error.OutOfMemory;
        return &self.cmd_entries.items[self.cmd_entries.items.len - 1];
    }

    fn waitAndReset(
        self: *FrameSlot,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
        diag: *Diag,
    ) Error!void {
        // Wait for every submitted command buffer in this frame slot.
        for (self.cmd_entries.items) |*entry| {
            if (entry.submitted) {
                try loader_mod.check(
                    dev.disp.vkWaitForFences(dev.handle, 1, @ptrCast(&entry.fence), vk.TRUE, std.math.maxInt(u64)),
                    diag,
                    "vkWaitForFences",
                );
                entry.submitted = false;
                entry.submission_serial = 0;
            }
        }
        if (self.cmd_used > 0) {
            try loader_mod.check(
                dev.disp.vkResetCommandPool(dev.handle, self.cmd_pool, 0),
                diag,
                "vkResetCommandPool",
            );
            self.cmd_used = 0;
        }
        // Reset descriptor pool before destroying retired upload chunks or deferred images,
        // keeping cached sets alive across steady-state frames when no referenced handles changed.
        if (self.desc_dirty or self.upload.hasRetired() or self.desc_pool.cache.count() > max_cached_descriptor_sets) {
            self.desc_pool.reset(dev);
            self.desc_dirty = false;
        }
        self.upload.reset(dev, mem);
        self.drainDeferred(dev);
    }

    fn drainDeferred(self: *FrameSlot, dev: *const device_mod.Device) void {
        for (self.deferred_semaphores.items) |sem| {
            if (sem != .null_handle) dev.disp.vkDestroySemaphore(dev.handle, sem, null);
        }
        self.deferred_semaphores.clearRetainingCapacity();
    }

    /// `mem` is null only when tearing down a slot that never held GPU resources.
    fn deinit(self: *FrameSlot, gpa: Allocator, dev: *const device_mod.Device, mem: ?*memory_mod.MemoryAllocator) void {
        self.drainDeferred(dev);
        if (mem) |m| {
            self.upload.deinit(gpa, dev, m);
        }
        self.desc_pool.deinit(gpa, dev);
        for (self.cmd_entries.items) |entry| {
            if (entry.fence != .null_handle) dev.disp.vkDestroyFence(dev.handle, entry.fence, null);
        }
        self.cmd_entries.deinit(gpa);
        if (self.cmd_pool != .null_handle) {
            dev.disp.vkDestroyCommandPool(dev.handle, self.cmd_pool, null);
            self.cmd_pool = .null_handle;
        }
        self.deferred_semaphores.deinit(gpa);
    }
};

fn destroyImageResources(dev: *const device_mod.Device, mem: *memory_mod.MemoryAllocator, img: DestroyedImage) void {
    if (img.framebuffer != .null_handle) dev.disp.vkDestroyFramebuffer(dev.handle, img.framebuffer, null);
    if (img.depth_view != .null_handle) dev.disp.vkDestroyImageView(dev.handle, img.depth_view, null);
    if (img.depth_image != .null_handle) dev.disp.vkDestroyImage(dev.handle, img.depth_image, null);
    if (img.depth_alloc.memory != .null_handle) mem.free(img.depth_alloc);
    if (img.rt_view != .null_handle and img.rt_view != img.sample_view) {
        dev.disp.vkDestroyImageView(dev.handle, img.rt_view, null);
    }
    if (img.sample_view != .null_handle) dev.disp.vkDestroyImageView(dev.handle, img.sample_view, null);
    if (img.vk_image != .null_handle) dev.disp.vkDestroyImage(dev.handle, img.vk_image, null);
    if (img.acquire_semaphore != .null_handle) {
        dev.disp.vkDestroySemaphore(dev.handle, img.acquire_semaphore, null);
    }
    if (img.ext_memory_count > 0) {
        for (img.ext_memories[0..img.ext_memory_count]) |ext_mem| {
            if (ext_mem != .null_handle) {
                dev.disp.vkFreeMemory(dev.handle, ext_mem, null);
            }
        }
    }
    mem.free(img.alloc);
}

fn dupFdCloexec(fd: i32) Error!i32 {
    if (builtin.os.tag != .linux) return error.Unsupported;
    const F_DUPFD_CLOEXEC: i32 = 1030;
    const rc = std.os.linux.fcntl(fd, F_DUPFD_CLOEXEC, @as(usize, 0));
    const err = std.os.linux.errno(rc);
    if (err != .SUCCESS) {
        return switch (err) {
            .BADF, .INVAL => error.InvalidArgument,
            .MFILE, .NFILE, .NOMEM => error.OutOfMemory,
            else => error.Internal,
        };
    }
    return @intCast(rc);
}

fn closeFd(fd: i32) void {
    if (builtin.os.tag != .linux or fd < 0) return;
    _ = std.os.linux.close(fd);
}

/// Checks whether two Linux FDs refer to the same underlying DMA-BUF inode.
fn fdsShareInode(fd_a: i32, fd_b: i32) bool {
    if (fd_a == fd_b) return true;
    if (builtin.os.tag != .linux) return false;
    var st_a: std.os.linux.Statx = undefined;
    var st_b: std.os.linux.Statx = undefined;
    const mask = std.os.linux.STATX{ .INO = true };
    if (std.os.linux.errno(std.os.linux.statx(fd_a, "", std.os.linux.AT.EMPTY_PATH, mask, &st_a)) != .SUCCESS) return false;
    if (std.os.linux.errno(std.os.linux.statx(fd_b, "", std.os.linux.AT.EMPTY_PATH, mask, &st_b)) != .SUCCESS) return false;
    return st_a.dev_major == st_b.dev_major and st_a.dev_minor == st_b.dev_minor and st_a.ino == st_b.ino;
}

/// Argument arrays for vkQueueSubmit, kept across frames so that submitting
/// does not allocate. Stale entries past `items.len` are never read.
const SubmitScratch = struct {
    wait_sems: std.ArrayList(vk.Semaphore) = .empty,
    wait_stages: std.ArrayList(vk.Flags) = .empty,
    signal_sems: std.ArrayList(vk.Semaphore) = .empty,
    pending_surfs: std.ArrayList(*swapchain_mod.Surface) = .empty,

    fn clear(self: *SubmitScratch) void {
        self.wait_sems.clearRetainingCapacity();
        self.wait_stages.clearRetainingCapacity();
        self.signal_sems.clearRetainingCapacity();
        self.pending_surfs.clearRetainingCapacity();
    }

    fn deinit(self: *SubmitScratch, gpa: Allocator) void {
        self.wait_sems.deinit(gpa);
        self.wait_stages.deinit(gpa);
        self.signal_sems.deinit(gpa);
        self.pending_surfs.deinit(gpa);
    }
};

/// Argument arrays for vkQueuePresentKHR, kept across frames like `SubmitScratch`.
/// Separate from it because presenting submits while these are still in use.
const PresentScratch = struct {
    signal_sems: std.ArrayList(vk.Semaphore) = .empty,
    present_surfs: std.ArrayList(*swapchain_mod.Surface) = .empty,
    unpresented_surfs: std.ArrayList(*swapchain_mod.Surface) = .empty,
    swapchains: std.ArrayList(vk.SwapchainKHR) = .empty,
    img_indices: std.ArrayList(u32) = .empty,
    results: std.ArrayList(vk.Result) = .empty,

    fn clear(self: *PresentScratch) void {
        self.signal_sems.clearRetainingCapacity();
        self.present_surfs.clearRetainingCapacity();
        self.unpresented_surfs.clearRetainingCapacity();
        self.swapchains.clearRetainingCapacity();
        self.img_indices.clearRetainingCapacity();
        self.results.clearRetainingCapacity();
    }

    fn deinit(self: *PresentScratch, gpa: Allocator) void {
        self.signal_sems.deinit(gpa);
        self.present_surfs.deinit(gpa);
        self.unpresented_surfs.deinit(gpa);
        self.swapchains.deinit(gpa);
        self.img_indices.deinit(gpa);
        self.results.deinit(gpa);
    }
};

pub const Backend = struct {
    gpa: Allocator,
    loader: loader_mod.Loader,
    inst: instance_mod.Instance,
    dev: device_mod.Device,
    mem: memory_mod.MemoryAllocator,
    descs: descriptors_mod.DescriptorManager,
    rp_cache: renderpass_mod.RenderPassCache = .{},
    pipelines: pipeline_mod.PipelineCache,

    frames_in_flight: u32,
    frame_index: u32 = 0,
    // Private frame-slot storage: every render-thread slot access MUST go through `readySlot(diag)`.
    slot_store: [max_frames_in_flight]FrameSlot = @splat(.{}),
    slot_ready: [max_frames_in_flight]bool = @splat(true),
    last_submitted_serial: u64 = 0,
    last_completed_serial: u64 = 0,

    // Active command recording & render pass state.
    active_cb: vk.CommandBuffer = null,
    cb_phase: state_cache.CmdBufferPhase = .idle,
    active_entry_idx: usize = 0,
    in_render_pass: bool = false,
    current_dst_id: u32 = 0,
    current_dst_is_screen: bool = false,
    current_dst_surface_handle: u64 = 0,
    current_dst_extent: vk.Extent2D = .{ .width = 0, .height = 0 },

    // Vertex / index upload state.
    current_vb: vk.Buffer = .null_handle,
    current_vb_offset: u64 = 0,
    current_ib: vk.Buffer = .null_handle,
    current_ib_offset: u64 = 0,
    vb_bound: bool = false,

    // Binding & uniform version caches.
    cache: state_cache.BindCache = .{},
    bound_desc_set: vk.DescriptorSet = .null_handle,
    bound_internal_buf: vk.Buffer = .null_handle,
    bound_user_buf: vk.Buffer = .null_handle,
    bound_user_range: u64 = 0,
    bound_internal_offset: u32 = 0,
    bound_user_offset: u32 = 0,
    bound_src_views: [abi.max_src_images]vk.ImageView = @splat(.null_handle),
    has_bound_desc: bool = false,

    // Cached last uploaded uniform slices (within current frame slot).
    last_uploaded_internal_ver: u64 = 0,
    last_uploaded_internal_buf: vk.Buffer = .null_handle,
    last_uploaded_internal_off: u32 = 0,
    last_uploaded_user_ver: u64 = 0,
    last_uploaded_user_buf: vk.Buffer = .null_handle,
    last_uploaded_user_off: u32 = 0,
    last_uploaded_user_range: u64 = 0,

    // Resource handle tables.
    images: handles.HandleTable(Image) = .{},
    shaders: handles.HandleTable(pipeline_mod.Shader) = .{},
    surfaces: handles.SurfaceTable(*swapchain_mod.Surface) = .{},
    surfaces_lock: sync.Mutex = .{},

    readback: upload_mod.ReadbackBuffer = .{},
    readback_in_flight: bool = false,
    readback_offsets: std.ArrayList(u64) = .empty,
    /// Surfaces holding an acquired swapchain image this frame, in acquisition order. Entries
    /// past `drawn_surfaces_committed` were added after the last submit and are dropped on abort.
    drawn_surfaces: std.ArrayList(u64) = .empty,
    drawn_surfaces_committed: usize = 0,
    batch_new_images: usize = 0,
    batch_had_submit: bool = false,
    deferred_images: std.ArrayList(DeferredImage) = .empty,
    deferred_shaders: std.ArrayList(DeferredShader) = .empty,
    retired_release_tokens: std.ArrayList(u64) = .empty,
    /// Release tokens owned by live or deferred-destroy external images that have not reached
    /// `retired_release_tokens` yet. Invariant:
    /// `retired_release_tokens.capacity >= retired_release_tokens.items.len + outstanding_release_tokens`,
    /// so retiring a token is always infallible.
    outstanding_release_tokens: usize = 0,
    /// External image IDs sampled in the currently recording command buffer; stamped with the
    /// submission serial on `submitActiveCommandBuffer` and cleared on `abortBatch`.
    active_cb_ext_images: std.ArrayList(u32) = .empty,
    /// External images disposed after the open CB acquired them: their release back to
    /// VK_QUEUE_FAMILY_FOREIGN_EXT is recorded when that CB is submitted (their VkImage outlives
    /// the CB, see `deferred_images`).
    pending_ext_releases: std.ArrayList(struct { vk_image: vk.Image, layout: vk.ImageLayout }) = .empty,
    /// One-shot external sync_file semaphores waiting to be attached to the next `vkQueueSubmit`.
    pending_ext_waits: std.ArrayList(struct { id: u32, sem: vk.Semaphore }) = .empty,
    /// The open CB acquires at least one external image from VK_QUEUE_FAMILY_FOREIGN_EXT (and so
    /// also releases it back before it is submitted).
    active_cb_acquires_foreign: bool = false,
    /// Signaled by the last submission that released external images to the foreign queue
    /// family, and not yet waited on. The next submission that acquires one waits on it: the
    /// release's second synchronization scope and the acquire's first one do not apply, so
    /// without it nothing orders a re-acquire after the previous release on this queue.
    ext_release_sem: vk.Semaphore = .null_handle,
    device_lost: std.atomic.Value(bool) = .init(false),
    img_layout_undo: std.ArrayList(ImgLayoutUndo) = .empty,
    sc_undo: std.ArrayList(SwapchainUndo) = .empty,
    submit_scratch: SubmitScratch = .{},
    present_scratch: PresentScratch = .{},
    copy_batcher: copy_batcher_mod.CopyBatcher = .{},

    // Device-global GPU-mapped shared upload arena tracker (serial-gated retirement).
    shared: upload_mod.SharedChunkTracker = .{},

    submits: u64 = 0,
    draws: u64 = 0,
    binds_skipped: u64 = 0,
    uploaded_bytes: u64 = 0,
    completed_frames: u64 = 0,

    pub fn init(gpa: Allocator, opts: *const abi.DeviceOptions, caps: *abi.DriverCaps, diag: *Diag) Error!*Backend {
        const req_backend: abi.Backend = @fromBackingInt(@intCast(opts.backend));
        if (req_backend != .auto and req_backend != .vulkan) {
            diag.print("vulkan: requested backend {d} is not supported on Linux Vulkan driver", .{opts.backend});
            return error.Unsupported;
        }

        const self = gpa.create(Backend) catch return error.OutOfMemory;
        errdefer gpa.destroy(self);

        var loader = try loader_mod.Loader.open(diag);
        errdefer loader.close();

        const debug_enabled = (opts.flags & abi.device_debug) != 0;
        var inst = try instance_mod.Instance.init(gpa, &loader, debug_enabled, diag);
        errdefer inst.deinit(gpa);

        var dev = try device_mod.Device.init(gpa, &loader, &inst, opts, caps, diag);
        errdefer dev.deinit(gpa);

        const frames_in_flight = caps.frames_in_flight;

        self.* = .{
            .gpa = gpa,
            .loader = loader,
            .inst = inst,
            .dev = dev,
            .mem = undefined,
            .descs = undefined,
            .pipelines = undefined,
            .frames_in_flight = frames_in_flight,
        };
        // Point MemoryAllocator at the pinned self.dev address.
        self.mem = memory_mod.MemoryAllocator.init(gpa, &self.dev);
        errdefer self.mem.deinit();

        self.descs = try descriptors_mod.DescriptorManager.init(&self.dev, &self.mem, diag);
        errdefer self.descs.deinit(&self.dev, &self.mem);

        self.pipelines = try pipeline_mod.PipelineCache.init(&self.dev, diag);
        errdefer self.pipelines.deinit(gpa, &self.dev);

        var inited_frames: usize = 0;
        errdefer {
            for (self.slot_store[0..inited_frames]) |*f| {
                f.deinit(gpa, &self.dev, &self.mem);
            }
            self.shared.deinit(gpa, &self.dev, &self.mem);
        }
        for (0..frames_in_flight) |i| {
            self.slot_store[i] = try FrameSlot.init(gpa, &self.dev, diag);
            self.slot_ready[i] = true;
            inited_frames += 1;
        }

        // Transition 1x1 dummy texture to SHADER_READ_ONLY_OPTIMAL once at startup.
        try self.descs.initDummyImageLayout(&self.dev, self.slot_store[0].cmd_pool, diag);
        try loader_mod.check(
            self.dev.disp.vkResetCommandPool(self.dev.handle, self.slot_store[0].cmd_pool, 0),
            diag,
            "vkResetCommandPool(init)",
        );

        caps.flags |= abi.cap_shared_upload_arena;
        caps.max_upload_arena_bytes = upload_arena.max_size;
        caps.vertex_alignment = upload_arena.default_vertex_alignment;
        caps.reserved0 = 0;
        return self;
    }

    pub fn deinit(self: *Backend) void {
        const gpa = self.gpa;
        var dummy_diag = Diag.none();
        const wait_err: ?Error = if (self.dev.waitIdleChecked(&dummy_diag)) |_| null else |err| err;
        if (wait_err) |err| {
            if (err != error.DeviceLost) {
                // GPU work may still be reading or writing device resources and the driver
                // failed to confirm idle without reporting VK_ERROR_DEVICE_LOST. Abandon
                // GPU-side teardown entirely (deliberately leaking the VkDevice and its
                // children rather than freeing a partial dependency set); the process is
                // expected to be exiting or the driver unusable.
                return;
            }
        }

        // Destroy sync_file semaphores queued for a submit that never happened, unless a live
        // image still owns them (destroyed with it below).
        for (self.pending_ext_waits.items) |pw| {
            const owned_by_live = if (self.images.getOpt(pw.id)) |img| img.acquire_semaphore == pw.sem else false;
            if (!owned_by_live and pw.sem != .null_handle) {
                self.dev.disp.vkDestroySemaphore(self.dev.handle, pw.sem, null);
            }
        }
        self.pending_ext_waits.clearRetainingCapacity();
        if (self.ext_release_sem != .null_handle) {
            self.dev.disp.vkDestroySemaphore(self.dev.handle, self.ext_release_sem, null);
            self.ext_release_sem = .null_handle;
        }

        // Destroy all remaining live offscreen images.
        for (self.images.items.items) |*slot| {
            if (slot.*) |img| {
                if (!img.is_screen) {
                    destroyImageResources(&self.dev, &self.mem, .{
                        .vk_image = img.vk_image,
                        .alloc = img.alloc,
                        .ext_memories = img.ext_memories,
                        .ext_memory_count = img.ext_memory_count,
                        .acquire_semaphore = img.acquire_semaphore,
                        .release_token = img.release_token,
                        .sample_view = img.sample_view,
                        .rt_view = img.rt_view,
                        .depth_image = img.depth_image,
                        .depth_alloc = img.depth_alloc,
                        .depth_view = img.depth_view,
                        .framebuffer = img.framebuffer,
                    });
                }
                slot.* = null;
            }
        }
        self.images.deinit(gpa);

        // Destroy all remaining live shaders (including their owned PSOs).
        for (self.shaders.items.items) |*slot| {
            if (slot.*) |*sh| {
                sh.deinit(gpa, &self.dev);
                slot.* = null;
            }
        }
        self.shaders.deinit(gpa);

        // Destroy all remaining live surfaces.
        self.surfaces_lock.lock();
        var surf_it = self.surfaces.iterator();
        while (surf_it.next()) |entry| {
            entry.value.*.deinit(gpa, &self.inst, &self.dev);
        }
        self.surfaces.deinit(gpa);
        self.surfaces_lock.unlock();
        self.surfaces_lock.deinit();

        self.drawn_surfaces.deinit(gpa);
        self.img_layout_undo.deinit(gpa);
        self.sc_undo.deinit(gpa);
        self.readback_offsets.deinit(gpa);
        self.submit_scratch.deinit(gpa);
        self.present_scratch.deinit(gpa);
        self.copy_batcher.deinit(gpa);
        self.readback.deinit(&self.dev, &self.mem);
        self.shared.deinit(gpa, &self.dev, &self.mem);
        self.drainAllDeferred();
        self.deferred_images.deinit(gpa);
        self.deferred_shaders.deinit(gpa);
        self.retired_release_tokens.deinit(gpa);
        self.active_cb_ext_images.deinit(gpa);
        self.pending_ext_waits.deinit(gpa);
        self.pending_ext_releases.deinit(gpa);

        for (0..self.frames_in_flight) |i| {
            self.slot_store[i].deinit(gpa, &self.dev, &self.mem);
        }

        self.pipelines.deinit(gpa, &self.dev);
        self.rp_cache.deinit(gpa, &self.dev);
        self.descs.deinit(&self.dev, &self.mem);
        self.mem.deinit();
        self.dev.deinit(gpa);
        self.inst.deinit(gpa);
        self.loader.close();
        gpa.destroy(self);
    }

    inline fn markDeviceLost(self: *Backend) void {
        self.device_lost.store(true, .release);
    }

    /// Single guarded accessor for the active frame slot.
    /// When `slot_ready[frame_index]` is false (first touch after frame rotation), waits on
    /// that slot's fences, updates monotonic `last_completed_serial`, resets command/descriptor/
    /// upload pools, drains deferred destructions, reclaims completed retired shared chunks, and
    /// resets per-frame upload/VB/IB caches exactly once (never on `.intermediate` batches).
    fn readySlot(self: *Backend, diag: *Diag) Error!*FrameSlot {
        const idx = self.frame_index;
        if (!self.slot_ready[idx]) {
            self.resetFrameBindings();
            try self.waitAndResetSlot(idx, diag);
        }
        return &self.slot_store[idx];
    }

    /// Reports whether `readySlot` would wait for the GPU. An error of a fence is left for the wait
    /// to report.
    pub fn submitWouldWait(self: *const Backend) bool {
        if (self.slot_ready[self.frame_index]) return false;
        for (self.slot_store[self.frame_index].cmd_entries.items) |entry| {
            if (entry.submitted and self.dev.disp.vkGetFenceStatus(self.dev.handle, entry.fence) == .not_ready) return true;
        }
        return false;
    }

    fn waitAndResetSlot(self: *Backend, idx: u32, diag: *Diag) Error!void {
        self.slot_store[idx].waitAndReset(&self.dev, &self.mem, diag) catch |err| {
            self.markDeviceLost();
            return err;
        };
        self.slot_ready[idx] = true;
        self.refreshCompletedSerial();
        self.reclaimCompletedSharedChunks();
        self.reclaimCompletedDeferred();
    }

    /// Recomputes monotonic `last_completed_serial` as `min(in_flight_serial) - 1`, or
    /// `last_submitted_serial` when no submitted command buffers remain in flight.
    fn refreshCompletedSerial(self: *Backend) void {
        var min_in_flight: ?u64 = null;
        for (self.slot_store[0..self.frames_in_flight]) |*slot| {
            for (slot.cmd_entries.items) |entry| {
                if (entry.submitted and entry.submission_serial != 0) {
                    min_in_flight = if (min_in_flight) |cur|
                        @min(cur, entry.submission_serial)
                    else
                        entry.submission_serial;
                }
            }
        }
        const completed: u64 = if (min_in_flight) |m| m - 1 else self.last_submitted_serial;
        if (completed > self.last_completed_serial) {
            self.last_completed_serial = completed;
        }
    }

    /// Called only after `vkDeviceWaitIdle` or `vkQueueWaitIdle` confirms all submitted GPU work completed.
    fn markAllSubmissionsCompleted(self: *Backend) void {
        for (self.slot_store[0..self.frames_in_flight]) |*slot| {
            for (slot.cmd_entries.items) |*entry| {
                entry.submitted = false;
                entry.submission_serial = 0;
            }
        }
        self.last_completed_serial = self.last_submitted_serial;
    }

    fn activeBoundBuffers(self: *const Backend) [6]vk.Buffer {
        return .{
            self.current_vb,
            self.current_ib,
            self.last_uploaded_internal_buf,
            self.last_uploaded_user_buf,
            self.bound_internal_buf,
            self.bound_user_buf,
        };
    }

    fn reclaimCompletedSharedChunks(self: *Backend) void {
        const bound = self.activeBoundBuffers();
        const report = self.shared.reclaimCompleted(
            self.last_completed_serial,
            &bound,
            &self.dev,
            &self.mem,
        );
        if (report.anyDestroyed()) {
            self.markAllDescsDirty();
            if (self.slot_ready[self.frame_index]) {
                if (report.destroyed_overflow) {
                    self.slot_store[self.frame_index].desc_pool.cache.clearRetainingCapacity();
                } else {
                    for (report.destroyed_buffers[0..report.destroyed_len]) |buf| {
                        self.slot_store[self.frame_index].desc_pool.evictBuffer(buf);
                    }
                }
            }
        }
    }

    /// Resources disposed while the now-discarded CB was open were given that CB's serial
    /// (`last_submitted_serial + 1`), which no submit will ever reach. Only earlier submits can
    /// still use them, so retire them with the last submitted serial instead: otherwise they (and
    /// an external image's release callback) would wait for an unrelated later submit.
    fn clampUnsubmittedRetireSerials(self: *Backend) void {
        for (self.deferred_images.items) |*entry| {
            entry.retire_serial = @min(entry.retire_serial, self.last_submitted_serial);
        }
        for (self.deferred_shaders.items) |*entry| {
            entry.retire_serial = @min(entry.retire_serial, self.last_submitted_serial);
        }
    }

    fn currentRetireSerial(self: *const Backend) u64 {
        return if (self.active_cb != null) self.last_submitted_serial + 1 else self.last_submitted_serial;
    }

    /// Non-blockingly polls all submitted command buffer fences via `vkGetFenceStatus`, advances
    /// `last_completed_serial`, and reclaims deferred resources whose GPU work has retired.
    fn pollCompletedSubmissions(self: *Backend, diag: *Diag) Error!void {
        var any_completed = false;
        for (self.slot_store[0..self.frames_in_flight]) |*slot| {
            for (slot.cmd_entries.items) |*entry| {
                if (!entry.submitted) continue;
                const st = self.dev.disp.vkGetFenceStatus(self.dev.handle, entry.fence);
                if (st == .success) {
                    entry.submitted = false;
                    entry.submission_serial = 0;
                    any_completed = true;
                } else if (st == .error_device_lost) {
                    self.markDeviceLost();
                    return loader_mod.check(st, diag, "vkGetFenceStatus");
                }
            }
        }
        if (any_completed) {
            self.refreshCompletedSerial();
            self.reclaimCompletedSharedChunks();
        }
        self.reclaimCompletedDeferred();
    }

    fn reclaimCompletedDeferred(self: *Backend) void {
        var i: usize = 0;
        while (i < self.deferred_images.items.len) {
            const entry = self.deferred_images.items[i];
            if (entry.retire_serial <= self.last_completed_serial) {
                _ = self.deferred_images.swapRemove(i);
                self.evictImageViewFromReadySlots(entry.img.sample_view);
                destroyImageResources(&self.dev, &self.mem, entry.img);
                self.retireReleaseToken(entry.img.release_token);
            } else {
                i += 1;
            }
        }

        var j: usize = 0;
        while (j < self.deferred_shaders.items.len) {
            if (self.deferred_shaders.items[j].retire_serial <= self.last_completed_serial) {
                var entry = self.deferred_shaders.swapRemove(j);
                entry.shader.deinit(self.gpa, &self.dev);
            } else {
                j += 1;
            }
        }
    }

    /// Moves an outstanding release token to `retired_release_tokens`. Capacity for every
    /// outstanding token is reserved at import time, so this never allocates.
    fn retireReleaseToken(self: *Backend, token: u64) void {
        if (token == 0) return;
        std.debug.assert(self.outstanding_release_tokens > 0);
        self.outstanding_release_tokens -= 1;
        self.retired_release_tokens.appendAssumeCapacity(token);
    }

    fn drainAllDeferred(self: *Backend) void {
        for (self.deferred_images.items) |entry| {
            destroyImageResources(&self.dev, &self.mem, entry.img);
            self.retireReleaseToken(entry.img.release_token);
        }
        self.deferred_images.clearRetainingCapacity();

        for (self.deferred_shaders.items) |*entry| {
            entry.shader.deinit(self.gpa, &self.dev);
        }
        self.deferred_shaders.clearRetainingCapacity();
    }

    /// Drops cached descriptor sets sampling `view` from every slot whose cache can be hit
    /// before its next `waitAndReset` (`slot_ready[i] == true`), so a destroyed view's handle
    /// value reused by the driver can never alias a stale set. Non-ready slots reset their
    /// whole descriptor cache in `waitAndReset` via `desc_dirty` before any lookup.
    fn evictImageViewFromReadySlots(self: *Backend, view: vk.ImageView) void {
        if (view == .null_handle) return;
        for (0..self.frames_in_flight) |i| {
            if (self.slot_ready[i]) {
                self.slot_store[i].desc_pool.evictImageView(view);
            }
        }
    }

    fn markAllDescsDirty(self: *Backend) void {
        for (0..self.frames_in_flight) |i| {
            self.slot_store[i].desc_dirty = true;
        }
    }

    fn recordImgLayoutUndo(self: *Backend, id: u32, old_layout: vk.ImageLayout, is_depth: bool) Error!void {
        self.img_layout_undo.append(self.gpa, .{
            .id = id,
            .old_layout = old_layout,
            .is_depth = is_depth,
        }) catch return error.OutOfMemory;
    }

    fn sharedUniformOffset(self: *const Backend, slice: []const u8, ubo_align: u64) ?struct {
        buf: vk.Buffer,
        off: u32,
    } {
        const chunk = self.shared.activeChunk() orelse return null;
        const off = upload_arena.offsetWithin(chunk.alloc.mapped, @intCast(chunk.capacity), slice) orelse return null;
        if ((off % ubo_align) != 0) return null;
        const off_u32 = std.math.cast(u32, off) orelse return null;
        return .{ .buf = chunk.buffer, .off = off_u32 };
    }

    fn resetBindState(self: *Backend) void {
        self.cache.reset();
        self.vb_bound = false;
        self.bound_desc_set = .null_handle;
        self.bound_internal_buf = .null_handle;
        self.bound_user_buf = .null_handle;
        self.bound_user_range = 0;
        self.bound_internal_offset = 0;
        self.bound_user_offset = 0;
        self.bound_src_views = @splat(.null_handle);
        self.has_bound_desc = false;
    }

    fn resetFrameUploadCache(self: *Backend) void {
        self.last_uploaded_internal_ver = 0;
        self.last_uploaded_internal_buf = .null_handle;
        self.last_uploaded_internal_off = 0;
        self.last_uploaded_user_ver = 0;
        self.last_uploaded_user_buf = .null_handle;
        self.last_uploaded_user_off = 0;
        self.last_uploaded_user_range = 0;
    }

    fn resetFrameBindings(self: *Backend) void {
        self.resetFrameUploadCache();
        self.current_vb = .null_handle;
        self.current_vb_offset = 0;
        self.current_ib = .null_handle;
        self.current_ib_offset = 0;
        self.vb_bound = false;
    }

    fn ensureRecording(self: *Backend, diag: *Diag) Error!vk.CommandBuffer {
        if (self.active_cb != null) return self.active_cb;
        const frame = try self.readySlot(diag);
        const entry = try frame.acquireCmdEntry(self.gpa, &self.dev, diag);
        const entry_idx = frame.cmd_used;

        const begin_ci = vk.CommandBufferBeginInfo{
            .flags = vk.CommandBufferUsage.one_time_submit_bit,
        };
        try loader_mod.check(
            self.dev.disp.vkBeginCommandBuffer(entry.cb, &begin_ci),
            diag,
            "vkBeginCommandBuffer",
        );

        self.active_cb = entry.cb;
        self.cb_phase.onBegin();
        self.active_entry_idx = entry_idx;
        self.in_render_pass = false;
        self.current_dst_id = 0;
        self.current_dst_is_screen = false;
        self.current_dst_surface_handle = 0;
        self.resetBindState();
        return entry.cb;
    }

    fn endRenderPass(self: *Backend) void {
        if (!self.in_render_pass) return;
        if (self.active_cb) |cb| {
            self.dev.disp.vkCmdEndRenderPass(cb);
        }
        self.in_render_pass = false;
        self.current_dst_id = 0;
        self.current_dst_is_screen = false;
        self.current_dst_surface_handle = 0;
        // Vulkan graphics pipeline and descriptor-set bindings remain valid across render
        // passes within the same command buffer; invalidation is handled on CB begin/submit,
        // abortBatch, and resource disposal.
    }

    fn submitActiveCommandBuffer(
        self: *Backend,
        signal_sems: []const vk.Semaphore,
        diag: *Diag,
    ) Error!void {
        self.endRenderPass();
        const cb = self.active_cb orelse return;

        // Preallocate submit scratch before ending the command buffer so no fallible allocation
        // occurs between ending the CB and submitting it to the queue.
        const scratch = &self.submit_scratch;
        scratch.clear();
        const ext_wait_count = self.pending_ext_waits.items.len;
        // A CB that acquires external images waits for the previous release of them and
        // signals its own release (see `ext_release_sem`). Every CB that releases also acquired,
        // so an unwaited release semaphore is always consumed before a new one replaces it.
        const acquires_foreign = self.active_cb_acquires_foreign;
        const wait_release = acquires_foreign and self.ext_release_sem != .null_handle;
        const max_waits = self.drawn_surfaces.items.len + ext_wait_count + @intFromBool(wait_release);
        scratch.wait_sems.ensureTotalCapacity(self.gpa, max_waits) catch return error.OutOfMemory;
        scratch.wait_stages.ensureTotalCapacity(self.gpa, max_waits) catch return error.OutOfMemory;
        scratch.signal_sems.ensureTotalCapacity(self.gpa, signal_sems.len + 1) catch return error.OutOfMemory;
        scratch.pending_surfs.ensureTotalCapacity(self.gpa, self.drawn_surfaces.items.len) catch return error.OutOfMemory;

        std.debug.assert(self.slot_ready[self.frame_index]);
        const frame = &self.slot_store[self.frame_index];
        const deferred_sems = ext_wait_count + @intFromBool(wait_release);
        if (deferred_sems > 0) {
            frame.deferred_semaphores.ensureUnusedCapacity(self.gpa, deferred_sems) catch return error.OutOfMemory;
        }

        var release_sem: vk.Semaphore = .null_handle;
        if (acquires_foreign) {
            const sem_ci = vk.SemaphoreCreateInfo{};
            try loader_mod.check(
                self.dev.disp.vkCreateSemaphore(self.dev.handle, &sem_ci, null, &release_sem),
                diag,
                "vkCreateSemaphore(external release)",
            );
        }
        errdefer if (release_sem != .null_handle) self.dev.disp.vkDestroySemaphore(self.dev.handle, release_sem, null);
        scratch.signal_sems.appendSliceAssumeCapacity(signal_sems);
        if (release_sem != .null_handle) scratch.signal_sems.appendAssumeCapacity(release_sem);

        self.releaseExternalImages(cb);

        const end_res = self.dev.disp.vkEndCommandBuffer(cb);
        self.cb_phase.onEndResult(end_res == .success);
        try loader_mod.check(end_res, diag, "vkEndCommandBuffer");

        // Wait on any pending swapchain acquire semaphores before the GPU executes draws to them.
        for (self.drawn_surfaces.items) |sid| {
            const surf = self.lookupSurface(sid) orelse continue;
            if (surf.acquire_wait_pending) {
                scratch.wait_sems.appendAssumeCapacity(surf.currentAcquireSemaphore());
                scratch.wait_stages.appendAssumeCapacity(vk.PipelineStage.color_attachment_output_bit);
                scratch.pending_surfs.appendAssumeCapacity(surf);
            }
        }
        // Wait on any pending external DMA-BUF sync_file semaphores. The wait must block
        // ALL_COMMANDS: the first synchronization scope of a pipeline barrier does not apply to
        // the acquire from the foreign queue family it records, so only an all-stage wait orders
        // that acquire (and its layout transition) after the producer's writes.
        for (self.pending_ext_waits.items) |pw| {
            if (pw.sem != .null_handle) {
                scratch.wait_sems.appendAssumeCapacity(pw.sem);
                scratch.wait_stages.appendAssumeCapacity(vk.PipelineStage.all_commands_bit);
            }
        }
        // Order this CB's acquires after the previous submission's releases, for the same reason.
        if (wait_release) {
            scratch.wait_sems.appendAssumeCapacity(self.ext_release_sem);
            scratch.wait_stages.appendAssumeCapacity(vk.PipelineStage.all_commands_bit);
        }
        const wait_sems = scratch.wait_sems.items;
        const all_signal_sems = scratch.signal_sems.items;
        const wait_stages = scratch.wait_stages.items;

        const entry = &frame.cmd_entries.items[self.active_entry_idx];
        try loader_mod.check(
            self.dev.disp.vkResetFences(self.dev.handle, 1, @ptrCast(&entry.fence)),
            diag,
            "vkResetFences",
        );

        const submit_info = vk.SubmitInfo{
            .waitSemaphoreCount = @intCast(wait_sems.len),
            .pWaitSemaphores = if (wait_sems.len > 0) wait_sems.ptr else null,
            .pWaitDstStageMask = if (wait_stages.len > 0) wait_stages.ptr else null,
            .commandBufferCount = 1,
            .pCommandBuffers = @ptrCast(&cb),
            .signalSemaphoreCount = @intCast(all_signal_sems.len),
            .pSignalSemaphores = if (all_signal_sems.len > 0) all_signal_sems.ptr else null,
        };
        self.cb_phase.onSubmitAttempt();
        const submit_res = self.dev.disp.vkQueueSubmit(self.dev.graphics_queue, 1, @ptrCast(&submit_info), entry.fence);
        if (submit_res != .success) {
            self.markDeviceLost();
            try loader_mod.check(submit_res, diag, "vkQueueSubmit");
        }
        self.cb_phase.onSubmitted();
        self.batch_had_submit = true;

        for (scratch.pending_surfs.items) |surf| {
            surf.acquire_wait_pending = false;
        }

        // Now that vkQueueSubmit succeeded, move waited external sync semaphores to frame-deferred
        // destruction and detach them from any still-live external images.
        for (self.pending_ext_waits.items) |pw| {
            if (pw.sem != .null_handle) {
                frame.deferred_semaphores.appendAssumeCapacity(pw.sem);
            }
            if (self.images.getOpt(pw.id)) |img| {
                if (img.acquire_semaphore == pw.sem) {
                    img.acquire_semaphore = .null_handle;
                }
            }
        }
        self.pending_ext_waits.clearRetainingCapacity();
        if (wait_release) {
            frame.deferred_semaphores.appendAssumeCapacity(self.ext_release_sem);
            self.ext_release_sem = .null_handle;
        }
        if (release_sem != .null_handle) {
            std.debug.assert(self.ext_release_sem == .null_handle);
            self.ext_release_sem = release_sem;
        }
        self.active_cb_acquires_foreign = false;

        self.last_submitted_serial += 1;
        const serial = self.last_submitted_serial;
        for (self.active_cb_ext_images.items) |ext_id| {
            if (self.images.getOpt(ext_id)) |img| {
                img.last_used_serial = serial;
                img.used_in_active_cb = false;
            }
        }
        self.active_cb_ext_images.clearRetainingCapacity();
        entry.submitted = true;
        entry.submission_serial = serial;
        frame.cmd_used = @max(frame.cmd_used, self.active_entry_idx + 1);
        self.shared.onSubmit(serial);
        self.active_cb = null;
        self.img_layout_undo.clearRetainingCapacity();
        self.sc_undo.clearRetainingCapacity();
        self.drawn_surfaces_committed = self.drawn_surfaces.items.len;
        self.resetBindState();
    }

    fn cmdTransitionImage(
        self: *Backend,
        cb: vk.CommandBuffer,
        vk_img: vk.Image,
        old_layout: vk.ImageLayout,
        new_layout: vk.ImageLayout,
        is_swapchain_acquire: bool,
    ) void {
        if (old_layout == new_layout) return;

        const src: struct { stage: vk.Flags, access: vk.Flags } = switch (old_layout) {
            .undefined => .{
                .stage = if (is_swapchain_acquire)
                    vk.PipelineStage.color_attachment_output_bit
                else
                    vk.PipelineStage.top_of_pipe_bit,
                .access = 0,
            },
            .transfer_dst_optimal => .{
                .stage = vk.PipelineStage.transfer_bit,
                .access = vk.Access.transfer_write_bit,
            },
            .transfer_src_optimal => .{
                .stage = vk.PipelineStage.transfer_bit,
                .access = vk.Access.transfer_read_bit,
            },
            .shader_read_only_optimal => .{
                .stage = vk.PipelineStage.fragment_shader_bit,
                .access = vk.Access.shader_read_bit,
            },
            .color_attachment_optimal => .{
                .stage = vk.PipelineStage.color_attachment_output_bit,
                .access = vk.Access.color_attachment_write_bit,
            },
            .present_src_khr => .{
                .stage = vk.PipelineStage.bottom_of_pipe_bit,
                .access = 0,
            },
            else => .{
                .stage = vk.PipelineStage.all_commands_bit,
                .access = vk.Access.memory_write_bit,
            },
        };

        const dst: struct { stage: vk.Flags, access: vk.Flags } = switch (new_layout) {
            .transfer_dst_optimal => .{
                .stage = vk.PipelineStage.transfer_bit,
                .access = vk.Access.transfer_write_bit,
            },
            .transfer_src_optimal => .{
                .stage = vk.PipelineStage.transfer_bit,
                .access = vk.Access.transfer_read_bit,
            },
            .shader_read_only_optimal => .{
                .stage = vk.PipelineStage.fragment_shader_bit,
                .access = vk.Access.shader_read_bit,
            },
            .color_attachment_optimal => .{
                .stage = vk.PipelineStage.color_attachment_output_bit,
                .access = vk.Access.color_attachment_read_bit | vk.Access.color_attachment_write_bit,
            },
            .present_src_khr => .{
                .stage = vk.PipelineStage.bottom_of_pipe_bit,
                .access = 0,
            },
            else => .{
                .stage = vk.PipelineStage.all_commands_bit,
                .access = vk.Access.memory_read_bit | vk.Access.memory_write_bit,
            },
        };

        const barrier = vk.ImageMemoryBarrier{
            .srcAccessMask = src.access,
            .dstAccessMask = dst.access,
            .oldLayout = old_layout,
            .newLayout = new_layout,
            .image = vk_img,
            .subresourceRange = .{
                .aspectMask = vk.ImageAspect.color_bit,
                .baseMipLevel = 0,
                .levelCount = 1,
                .baseArrayLayer = 0,
                .layerCount = 1,
            },
        };
        self.dev.disp.vkCmdPipelineBarrier(
            cb,
            src.stage,
            dst.stage,
            0,
            0,
            null,
            0,
            null,
            1,
            @ptrCast(&barrier),
        );
    }

    const ExtOwnershipTransfer = enum { acquire, release };

    fn readStage(layout: vk.ImageLayout) vk.Flags {
        return switch (layout) {
            .shader_read_only_optimal => vk.PipelineStage.fragment_shader_bit,
            .transfer_src_optimal => vk.PipelineStage.transfer_bit,
            else => vk.PipelineStage.all_commands_bit,
        };
    }

    fn readAccess(layout: vk.ImageLayout) vk.Flags {
        return switch (layout) {
            .shader_read_only_optimal => vk.Access.shader_read_bit,
            .transfer_src_optimal => vk.Access.transfer_read_bit,
            else => vk.Access.memory_read_bit,
        };
    }

    /// Records a queue family ownership transfer of an external image between
    /// VK_QUEUE_FAMILY_FOREIGN_EXT (in GENERAL) and the graphics queue family (in a read layout).
    /// The barrier's first synchronization scope does not apply to an acquire, nor its second
    /// scope to a release, so those stage masks are ALL_COMMANDS. An acquire is ordered by
    /// semaphore waits at ALL_COMMANDS instead: the producer's sync_file and the previous
    /// submission's release (`ext_release_sem`).
    fn cmdExternalOwnershipBarrier(
        self: *Backend,
        cb: vk.CommandBuffer,
        vk_img: vk.Image,
        read_layout: vk.ImageLayout,
        transfer: ExtOwnershipTransfer,
    ) void {
        const foreign = vk.QUEUE_FAMILY_FOREIGN_EXT;
        const graphics = self.dev.graphics_queue_family;
        const acquire = transfer == .acquire;
        const barrier = vk.ImageMemoryBarrier{
            .srcAccessMask = 0,
            .dstAccessMask = if (acquire) readAccess(read_layout) else 0,
            .oldLayout = if (acquire) .general else read_layout,
            .newLayout = if (acquire) read_layout else .general,
            .srcQueueFamilyIndex = if (acquire) foreign else graphics,
            .dstQueueFamilyIndex = if (acquire) graphics else foreign,
            .image = vk_img,
            .subresourceRange = .{
                .aspectMask = vk.ImageAspect.color_bit,
                .baseMipLevel = 0,
                .levelCount = 1,
                .baseArrayLayer = 0,
                .layerCount = 1,
            },
        };
        self.dev.disp.vkCmdPipelineBarrier(
            cb,
            if (acquire) vk.PipelineStage.all_commands_bit else readStage(read_layout),
            if (acquire) readStage(read_layout) else vk.PipelineStage.all_commands_bit,
            0,
            0,
            null,
            0,
            null,
            1,
            @ptrCast(&barrier),
        );
    }

    /// Makes external image `id` readable in `layout` by the recording command buffer `cb`.
    ///
    /// At command-buffer boundaries an external image is owned by VK_QUEUE_FAMILY_FOREIGN_EXT in
    /// GENERAL, the layout producers and consumers of DMA-BUFs share. Its first use in a CB
    /// acquires it from there, later uses in the same CB transition between read layouts, and
    /// `releaseExternalImages` hands it back before the CB is submitted, so an aborted CB leaves
    /// nothing to undo. The caller reserves one slot in `active_cb_ext_images` and
    /// `pending_ext_waits`.
    fn useExternalImage(self: *Backend, cb: vk.CommandBuffer, id: u32, img: *Image, layout: vk.ImageLayout) void {
        std.debug.assert(img.is_external);
        if (!img.used_in_active_cb) {
            img.used_in_active_cb = true;
            self.active_cb_ext_images.appendAssumeCapacity(id);
        }
        if (img.needs_foreign_acquire) {
            self.cmdExternalOwnershipBarrier(cb, img.vk_image, layout, .acquire);
            img.needs_foreign_acquire = false;
            self.active_cb_acquires_foreign = true;
        } else if (img.layout != layout) {
            self.cmdTransitionImage(cb, img.vk_image, img.layout, layout, false);
        }
        img.layout = layout;

        // The producer's sync_file is waited on (once) by the submit of this CB.
        if (img.acquire_semaphore != .null_handle) {
            for (self.pending_ext_waits.items) |pw| {
                if (pw.sem == img.acquire_semaphore) return;
            }
            self.pending_ext_waits.appendAssumeCapacity(.{ .id = id, .sem = img.acquire_semaphore });
        }
    }

    /// Records the release of every external image the recording CB acquired back to
    /// VK_QUEUE_FAMILY_FOREIGN_EXT in GENERAL, so the producer gets it back in the layout it
    /// expects whatever happens next.
    fn releaseExternalImages(self: *Backend, cb: vk.CommandBuffer) void {
        for (self.active_cb_ext_images.items) |ext_id| {
            const img = self.images.getOpt(ext_id) orelse continue;
            if (!img.is_external or img.needs_foreign_acquire) continue;
            self.cmdExternalOwnershipBarrier(cb, img.vk_image, img.layout, .release);
            img.layout = .general;
            img.needs_foreign_acquire = true;
        }
        for (self.pending_ext_releases.items) |r| {
            self.cmdExternalOwnershipBarrier(cb, r.vk_image, r.layout, .release);
        }
        self.pending_ext_releases.clearRetainingCapacity();
    }

    fn cmdTransferWriteBarrier(self: *Backend, cb: vk.CommandBuffer, vk_img: vk.Image) void {
        const barrier = vk.ImageMemoryBarrier{
            .srcAccessMask = vk.Access.transfer_write_bit,
            .dstAccessMask = vk.Access.transfer_write_bit,
            .oldLayout = .transfer_dst_optimal,
            .newLayout = .transfer_dst_optimal,
            .image = vk_img,
            .subresourceRange = .{
                .aspectMask = vk.ImageAspect.color_bit,
                .baseMipLevel = 0,
                .levelCount = 1,
                .baseArrayLayer = 0,
                .layerCount = 1,
            },
        };
        self.dev.disp.vkCmdPipelineBarrier(
            cb,
            vk.PipelineStage.transfer_bit,
            vk.PipelineStage.transfer_bit,
            0,
            0,
            null,
            0,
            null,
            1,
            @ptrCast(&barrier),
        );
    }

    fn cmdTransitionDepthImage(
        self: *Backend,
        cb: vk.CommandBuffer,
        vk_img: vk.Image,
        old_layout: vk.ImageLayout,
        new_layout: vk.ImageLayout,
    ) void {
        if (old_layout == new_layout) return;
        const barrier = vk.ImageMemoryBarrier{
            .srcAccessMask = 0,
            .dstAccessMask = vk.Access.depth_stencil_attachment_read_bit | vk.Access.depth_stencil_attachment_write_bit,
            .oldLayout = old_layout,
            .newLayout = new_layout,
            .image = vk_img,
            .subresourceRange = .{
                .aspectMask = vk.ImageAspect.depth_bit,
                .baseMipLevel = 0,
                .levelCount = 1,
                .baseArrayLayer = 0,
                .layerCount = 1,
            },
        };
        self.dev.disp.vkCmdPipelineBarrier(
            cb,
            vk.PipelineStage.top_of_pipe_bit,
            vk.PipelineStage.early_fragment_tests_bit | vk.PipelineStage.late_fragment_tests_bit,
            0,
            0,
            null,
            0,
            null,
            1,
            @ptrCast(&barrier),
        );
    }

    fn cmdClearUndefinedImage(self: *Backend, cb: vk.CommandBuffer, img_id: u32, img: *Image) Error!void {
        try self.recordImgLayoutUndo(img_id, img.layout, false);
        self.cmdTransitionImage(cb, img.vk_image, .undefined, .transfer_dst_optimal, false);
        const zero = vk.ClearColorValue{ .float32 = .{ 0, 0, 0, 0 } };
        const range = vk.ImageSubresourceRange{
            .aspectMask = vk.ImageAspect.color_bit,
            .baseMipLevel = 0,
            .levelCount = 1,
            .baseArrayLayer = 0,
            .layerCount = 1,
        };
        self.dev.disp.vkCmdClearColorImage(cb, img.vk_image, .transfer_dst_optimal, &zero, 1, @ptrCast(&range));
        img.layout = .transfer_dst_optimal;
    }

    /// Transitions an offscreen image (and its optional D32_SFLOAT depth attachment) and begins
    /// a graphics render pass targeting it, setting the full-extent dynamic viewport.
    fn beginOffscreenRenderPass(
        self: *Backend,
        cb: vk.CommandBuffer,
        dst_id: u32,
        dst: *Image,
        diag: *Diag,
    ) Error!void {
        var color_load_op: vk.AttachmentLoadOp = .load;
        if (dst.layout == .undefined) {
            try self.recordImgLayoutUndo(dst_id, dst.layout, false);
            self.cmdTransitionImage(cb, dst.vk_image, .undefined, .color_attachment_optimal, false);
            dst.layout = .color_attachment_optimal;
            color_load_op = .clear;
        } else if (dst.layout != .color_attachment_optimal) {
            try self.recordImgLayoutUndo(dst_id, dst.layout, false);
            self.cmdTransitionImage(cb, dst.vk_image, dst.layout, .color_attachment_optimal, false);
            dst.layout = .color_attachment_optimal;
        }

        var depth_load_op: vk.AttachmentLoadOp = .load;
        if (dst.has_depth and dst.depth_layout == .undefined) {
            try self.recordImgLayoutUndo(dst_id, dst.depth_layout, true);
            self.cmdTransitionDepthImage(cb, dst.depth_image, .undefined, .depth_stencil_attachment_optimal);
            dst.depth_layout = .depth_stencil_attachment_optimal;
            depth_load_op = .clear;
        }

        const rp = try self.rp_cache.getOrCreate(self.gpa, &self.dev, .{
            .format = dst.vk_format,
            .load_op = color_load_op,
            .has_depth = dst.has_depth,
            .depth_load_op = depth_load_op,
        }, diag);

        const clear_vals = [_]vk.ClearValue{
            .{ .color = .{ .float32 = .{ 0, 0, 0, 0 } } },
            .{ .depthStencil = .{ .depth = 1.0, .stencil = 0 } },
        };
        const clear_count: u32 = if (dst.has_depth and depth_load_op == .clear)
            2
        else if (color_load_op == .clear)
            1
        else
            0;

        const rp_extent = vk.Extent2D{ .width = dst.internal_width, .height = dst.internal_height };
        const rp_begin = vk.RenderPassBeginInfo{
            .renderPass = rp,
            .framebuffer = dst.framebuffer,
            .renderArea = .{
                .offset = .{ .x = 0, .y = 0 },
                .extent = rp_extent,
            },
            .clearValueCount = clear_count,
            .pClearValues = if (clear_count > 0) &clear_vals else null,
        };
        self.dev.disp.vkCmdBeginRenderPass(cb, &rp_begin, .@"inline");

        const vp = vk.Viewport{
            .x = 0,
            .y = 0,
            .width = @floatFromInt(rp_extent.width),
            .height = @floatFromInt(rp_extent.height),
            .minDepth = 0,
            .maxDepth = 1,
        };
        self.dev.disp.vkCmdSetViewport(cb, 0, 1, @ptrCast(&vp));

        self.in_render_pass = true;
        self.current_dst_id = dst_id;
        self.current_dst_is_screen = false;
        self.current_dst_surface_handle = 0;
        self.current_dst_extent = rp_extent;
        self.cache.scissor_valid = false;
    }

    /// Caller reserves one `drawn_surfaces` slot first.
    fn addDrawnSurfaceAssumeCapacity(self: *Backend, surface_handle: u64) void {
        for (self.drawn_surfaces.items) |sh| {
            if (sh == surface_handle) return;
        }
        self.drawn_surfaces.appendAssumeCapacity(surface_handle);
    }

    fn clearDrawnSurfaces(self: *Backend) void {
        self.drawn_surfaces.clearRetainingCapacity();
        self.drawn_surfaces_committed = 0;
    }

    /// Records the acquired image's bookkeeping of `surf` before recording changes it.
    /// Caller reserves one `sc_undo` slot first.
    fn recordSwapchainUndoAssumeCapacity(self: *Backend, handle: u64, surf: *const swapchain_mod.Surface) void {
        const state = surf.snapshotRecorded() orelse return;
        self.sc_undo.appendAssumeCapacity(.{ .handle = handle, .state = state });
    }

    fn lookupSurface(self: *Backend, surface_handle: u64) ?*swapchain_mod.Surface {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const ptr = self.surfaces.getOpt(surface_handle) orelse return null;
        return ptr.*;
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

    pub fn activeSharedArenaInfo(self: *const Backend) upload_arena.SharedArenaInfo {
        const chunk = self.shared.activeChunk() orelse return .{};
        if (self.shared.arena_id == 0) return .{};
        const cap = std.math.cast(usize, chunk.capacity) orelse return .{};
        return .{
            .arena_id = self.shared.arena_id,
            .capacity = cap,
            .vertex_alignment = upload_arena.default_vertex_alignment,
        };
    }

    pub fn maxImageSize(self: *const Backend) u32 {
        return self.dev.max_image_size;
    }

    pub fn surfaceScreenImageId(self: *Backend, handle: u64) u32 {
        _ = self;
        _ = handle;
        return 0;
    }

    pub fn rollbackNewImage(self: *Backend, id: u32, surface_handle: u64, prev_screen_image_id: u32) Error!void {
        _ = surface_handle;
        _ = prev_screen_image_id;
        if (self.in_render_pass and self.current_dst_id == id) {
            self.endRenderPass();
        }
        const img = try self.images.remove(id);
        if (img.is_screen) return;

        for (self.bound_src_views) |v| {
            if (v == img.sample_view) {
                self.has_bound_desc = false;
                self.bound_desc_set = .null_handle;
                break;
            }
        }
        self.markAllDescsDirty();

        const destroyed = DestroyedImage{
            .vk_image = img.vk_image,
            .alloc = img.alloc,
            .sample_view = img.sample_view,
            .rt_view = img.rt_view,
            .depth_image = img.depth_image,
            .depth_alloc = img.depth_alloc,
            .depth_view = img.depth_view,
            .framebuffer = img.framebuffer,
        };
        if (!self.batch_had_submit) {
            // `desc_dirty` is only consumed when a slot rotates through `waitAndReset`; the
            // current slot's cache may be hit again by the next batch before that, so evict
            // sets keyed by this view now, before the handle value can be reused.
            self.evictImageViewFromReadySlots(destroyed.sample_view);
            destroyImageResources(&self.dev, &self.mem, destroyed);
        } else {
            self.deferred_images.appendAssumeCapacity(.{
                .img = destroyed,
                .retire_serial = self.last_submitted_serial,
            });
        }
    }

    // -------------------------------------------------------------------------
    // Backend contract methods (§3.3)
    // -------------------------------------------------------------------------

    pub fn beginBatch(self: *Backend, diag: *Diag) Error!void {
        _ = try self.readySlot(diag);
        self.batch_new_images = 0;
        self.batch_had_submit = false;
        self.resetBindState();
    }

    pub fn abortBatch(self: *Backend) bool {
        // Clear render-pass tracking without recording vkCmdEndRenderPass; vkResetCommandBuffer
        // directly resets any recording, ended, or invalid CB without risking a duplicate End.
        self.in_render_pass = false;
        self.current_dst_id = 0;
        self.current_dst_is_screen = false;
        self.current_dst_surface_handle = 0;

        switch (self.cb_phase.onAbort()) {
            .none => {},
            .reset_only => {
                if (self.active_cb) |cb| {
                    if (self.dev.disp.vkResetCommandBuffer(cb, 0) != .success) {
                        self.markDeviceLost();
                    }
                    self.active_cb = null;
                }
                self.clampUnsubmittedRetireSerials();
            },
            .leave_pending_and_lose_device => {
                self.markDeviceLost();
                self.active_cb = null;
            },
        }

        // Invalidate active vertex/index geometry and per-frame uniform upload cache so state
        // from a rejected batch cannot survive into a later draw.
        self.resetFrameBindings();
        self.shared.onAbort();

        // Roll back tracked offscreen image (color and depth) layouts whose uncommitted commands
        // were discarded.
        var i: usize = self.img_layout_undo.items.len;
        while (i > 0) {
            i -= 1;
            const u = self.img_layout_undo.items[i];
            if (self.images.getOpt(u.id)) |img| {
                if (u.is_depth) {
                    img.depth_layout = u.old_layout;
                } else {
                    img.layout = u.old_layout;
                }
            }
        }
        self.img_layout_undo.clearRetainingCapacity();

        // The discarded CB never acquired anything, so external images it used are still owned
        // by the foreign queue family in GENERAL. Release any orphaned wait semaphores
        // (still-live external images retain their `acquire_semaphore`).
        for (self.active_cb_ext_images.items) |ext_id| {
            if (self.images.getOpt(ext_id)) |img| {
                if (!img.is_external) continue;
                img.used_in_active_cb = false;
                img.layout = .general;
                img.needs_foreign_acquire = true;
            }
        }
        self.active_cb_ext_images.clearRetainingCapacity();
        self.pending_ext_releases.clearRetainingCapacity();
        self.active_cb_acquires_foreign = false;
        for (self.pending_ext_waits.items) |pw| {
            const owned_by_live = if (self.images.getOpt(pw.id)) |img| img.acquire_semaphore == pw.sem else false;
            if (!owned_by_live and pw.sem != .null_handle) {
                self.dev.disp.vkDestroySemaphore(self.dev.handle, pw.sem, null);
            }
        }
        self.pending_ext_waits.clearRetainingCapacity();

        // Roll back swapchain-image bookkeeping (layout, cleared, drawn) changed by the
        // discarded commands.
        var j: usize = self.sc_undo.items.len;
        while (j > 0) {
            j -= 1;
            const u = self.sc_undo.items[j];
            if (self.lookupSurface(u.handle)) |surf| surf.restoreRecorded(u.state);
        }
        self.sc_undo.clearRetainingCapacity();

        // A swapchain image whose acquire semaphore no submit has waited on (acquired in the
        // aborted batch) is discarded: idle wait, acquire semaphore recreated unsignaled, and the
        // swapchain rebuilt by the next acquire. That is a recoverable rejection; only a failed
        // idle wait is terminal. Images whose acquire an earlier submit consumed stay acquired,
        // with their bookkeeping restored above.
        if (!self.isDeviceLost()) {
            for (self.drawn_surfaces.items) |sid| {
                const surf = self.lookupSurface(sid) orelse continue;
                if (surf.acquired_index == null or !surf.acquire_wait_pending) continue;
                var none_diag = Diag.none();
                surf.discardAcquired(&self.dev, &none_diag) catch {
                    self.markDeviceLost();
                    break;
                };
            }
        }
        self.drawn_surfaces.shrinkRetainingCapacity(@min(self.drawn_surfaces_committed, self.drawn_surfaces.items.len));

        self.copy_batcher.reset();
        self.resetBindState();
        return self.isDeviceLost();
    }

    pub fn isDeviceLost(self: *const Backend) bool {
        return self.device_lost.load(.acquire);
    }

    pub fn endBatch(self: *Backend, mode: abi.FlushMode, res: *abi.SubmitResult, diag: *Diag) Error!void {
        self.submits += 1;
        res.* = std.mem.zeroes(abi.SubmitResult);

        switch (mode) {
            .intermediate => {
                // End active pass and submit current CB; keep frame slot active (and VB/IB/upload
                // caches intact) for subsequent `.intermediate` batches in this frame.
                if (self.active_cb != null) {
                    try self.submitActiveCommandBuffer(&.{}, diag);
                }
            },
            .end_frame => {
                if (self.active_cb != null) {
                    try self.submitActiveCommandBuffer(&.{}, diag);
                }
                self.resetFrameBindings();
                // Swapchain images drawn without presenting stay acquired for the next frame
                // (the submit above waited on their acquire semaphores), so no swapchain rebuild
                // or idle wait is forced. `endFrameUnpresented` fails only on a failed idle wait.
                for (self.drawn_surfaces.items) |sid| {
                    const surf = self.lookupSurface(sid) orelse continue;
                    surf.endFrameUnpresented(&self.dev, diag) catch |err| {
                        self.markDeviceLost();
                        return err;
                    };
                }
                self.clearDrawnSurfaces();
                // Advance to the next slot and defer its fence wait until it is next touched via
                // `readySlot(diag)` (non-blocking frame rotation).
                self.frame_index = (self.frame_index + 1) % self.frames_in_flight;
                self.slot_ready[self.frame_index] = false;
                self.reclaimCompletedSharedChunks();
                self.reclaimCompletedDeferred();
                _ = self.mem.onFrameComplete();
                self.completed_frames += 1;
            },
            .present => {
                self.endRenderPass();

                // Preallocate all present and submit scratch buffers before recording any
                // PRESENT layout transitions or signalling render semaphores so no allocation
                // can fail between recording state changes and presenting.
                const scratch = &self.present_scratch;
                scratch.clear();
                const max_surfs = self.drawn_surfaces.items.len;
                scratch.signal_sems.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.present_surfs.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.unpresented_surfs.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.swapchains.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.img_indices.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.results.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                self.submit_scratch.wait_sems.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                self.submit_scratch.wait_stages.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                self.submit_scratch.pending_surfs.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                self.sc_undo.ensureUnusedCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;

                const signal_sems = &scratch.signal_sems;
                const present_surfs = &scratch.present_surfs;
                const unpresented_surfs = &scratch.unpresented_surfs;
                const swapchains = &scratch.swapchains;
                const img_indices = &scratch.img_indices;

                for (self.drawn_surfaces.items) |sid| {
                    const surf = self.lookupSurface(sid) orelse continue;
                    const idx = surf.acquired_index orelse {
                        surf.drawn = false;
                        surf.cleared = false;
                        continue;
                    };
                    if (surf.isHidden() or surf.swapchain == .null_handle) {
                        unpresented_surfs.appendAssumeCapacity(surf);
                        continue;
                    }
                    const sc_img = surf.currentSwapchainImage() orelse continue;
                    const cb = try self.ensureRecording(diag);
                    // Undo entry so a failed vkEndCommandBuffer / vkResetFences restores the
                    // layout the GPU actually leaves the image in.
                    self.recordSwapchainUndoAssumeCapacity(sid, surf);
                    self.cmdTransitionImage(cb, sc_img.image, sc_img.layout, .present_src_khr, false);
                    sc_img.layout = .present_src_khr;

                    signal_sems.appendAssumeCapacity(surf.currentRenderSemaphore());
                    present_surfs.appendAssumeCapacity(surf);
                    swapchains.appendAssumeCapacity(surf.swapchain);
                    img_indices.appendAssumeCapacity(idx);
                }

                if (self.active_cb != null) {
                    try self.submitActiveCommandBuffer(signal_sems.items, diag);
                }

                for (unpresented_surfs.items) |surf| {
                    surf.endFrameUnpresented(&self.dev, diag) catch |err| {
                        self.markDeviceLost();
                        return err;
                    };
                }

                var presented: u32 = 0;
                var present_err: ?Error = null;
                if (swapchains.items.len > 0) {
                    if (self.dev.disp.vkQueuePresentKHR) |present_fn| {
                        scratch.results.items.len = swapchains.items.len;
                        const results = scratch.results.items;
                        @memset(results, .success);

                        const pi = vk.PresentInfoKHR{
                            .waitSemaphoreCount = @intCast(signal_sems.items.len),
                            .pWaitSemaphores = signal_sems.items.ptr,
                            .swapchainCount = @intCast(swapchains.items.len),
                            .pSwapchains = swapchains.items.ptr,
                            .pImageIndices = img_indices.items.ptr,
                            .pResults = results.ptr,
                        };
                        const overall = present_fn(self.dev.graphics_queue, &pi);

                        if (overall == .error_out_of_host_memory or overall == .error_out_of_device_memory) {
                            for (present_surfs.items) |surf| surf.abandonAfterFailedPresent();
                        } else {
                            for (present_surfs.items, results) |surf, r| {
                                surf.acquired_index = null;
                                surf.drawn = false;
                                surf.cleared = false;
                                switch (r) {
                                    .success => presented += 1,
                                    .suboptimal_khr => {
                                        surf.suboptimal = true;
                                        presented += 1;
                                    },
                                    .error_out_of_date_khr, .error_surface_lost_khr => {
                                        surf.needs_recreate = true;
                                    },
                                    else => {
                                        surf.needs_recreate = true;
                                    },
                                }
                            }
                        }

                        if (overall != .success and overall != .suboptimal_khr and overall != .error_out_of_date_khr) {
                            if (overall == .error_device_lost) self.markDeviceLost();
                            if (loader_mod.check(overall, diag, "vkQueuePresentKHR")) |_| {} else |err| {
                                present_err = err;
                            }
                        }
                    } else {
                        present_err = error.Unsupported;
                    }
                }
                self.clearDrawnSurfaces();

                // Detach active frame bindings and advance to the next slot unconditionally
                // (even when vkQueuePresentKHR failed after submission); `readySlot(diag)`
                // will wait on the next slot's fence when it is first accessed.
                self.resetFrameBindings();
                self.frame_index = (self.frame_index + 1) % self.frames_in_flight;
                self.slot_ready[self.frame_index] = false;
                self.reclaimCompletedSharedChunks();
                self.reclaimCompletedDeferred();
                _ = self.mem.onFrameComplete();

                self.completed_frames += 1;
                res.presented_surfaces = presented;
                res.completed_frames = self.completed_frames;
                if (present_err) |err| return err;
            },
        }

        res.completed_frames = self.completed_frames;
        self.batch_new_images = 0;
        self.batch_had_submit = false;
    }

    pub fn setVertices(self: *Backend, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        if (vertices.len == 0 or indices.len == 0) return;

        const frame = try self.readySlot(diag);

        if (vertices.len > 0) {
            const vbytes: u64 = @as(u64, vertices.len) * @sizeOf(f32);
            const vslice = try frame.upload.alloc(self.gpa, &self.dev, &self.mem, vbytes, 16, diag);
            @memcpy(vslice.ptr[0..@intCast(vbytes)], std.mem.sliceAsBytes(vertices));
            self.current_vb = vslice.buffer;
            self.current_vb_offset = vslice.offset;
            self.uploaded_bytes += vbytes;
        }

        if (indices.len > 0) {
            const ibytes: u64 = @as(u64, indices.len) * @sizeOf(u32);
            const islice = try frame.upload.alloc(self.gpa, &self.dev, &self.mem, ibytes, 4, diag);
            @memcpy(islice.ptr[0..@intCast(ibytes)], std.mem.sliceAsBytes(indices));
            self.current_ib = islice.buffer;
            self.current_ib_offset = islice.offset;
            self.uploaded_bytes += ibytes;
        }

        self.vb_bound = false;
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
        _ = try self.readySlot(diag);

        const active = self.shared.activePtr() orelse {
            diag.print("vulkan: no active shared upload arena for arena_id {d}", .{arena_id});
            return error.InvalidArgument;
        };
        if (arena_id == 0 or arena_id != self.shared.arena_id) {
            diag.print("vulkan: invalid or stale shared upload arena_id {d} (active={d})", .{
                arena_id,
                self.shared.arena_id,
            });
            return error.InvalidArgument;
        }
        const cap: usize = std.math.cast(usize, active.chunk.capacity) orelse return error.InvalidArgument;
        if (!upload_arena.validateSharedRange(v_offset, v_bytes, upload_arena.default_vertex_alignment, cap)) {
            diag.set("vulkan: shared vertex slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(i_offset, i_bytes, @alignOf(u32), cap)) {
            diag.set("vulkan: shared index slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }

        self.current_vb = active.chunk.buffer;
        self.current_vb_offset = v_offset;
        self.current_ib = active.chunk.buffer;
        self.current_ib_offset = i_offset;
        self.vb_bound = false;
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
        if (w == 0 or h == 0 or w > self.dev.max_image_size or h > self.dev.max_image_size) {
            diag.print("vulkan: invalid image dimensions {d}x{d}", .{ w, h });
            return error.InvalidArgument;
        }
        const actual_iw = if (iw > 0) iw else w;
        const actual_ih = if (ih > 0) ih else h;
        if (actual_iw > self.dev.max_image_size or actual_ih > self.dev.max_image_size) {
            diag.print("vulkan: internal image dimensions {d}x{d} exceed max {d}", .{
                actual_iw,
                actual_ih,
                self.dev.max_image_size,
            });
            return error.InvalidArgument;
        }
        if (fmt == .a8 and !self.dev.supports_a8) {
            diag.set("vulkan: A8 (R8_UNORM) pixel format is not supported by this device");
            return error.Unsupported;
        }
        if (with_depth and !self.dev.supports_3d) {
            diag.set("vulkan: depth buffer (D32_SFLOAT) is not supported by this device");
            return error.Unsupported;
        }

        const vk_fmt: vk.Format = switch (fmt) {
            .rgba8 => .r8g8b8a8_unorm,
            .a8 => .r8_unorm,
        };

        const img_ci = vk.ImageCreateInfo{
            .imageType = .@"2d",
            .format = vk_fmt,
            .extent = .{ .width = actual_iw, .height = actual_ih, .depth = 1 },
            .mipLevels = 1,
            .arrayLayers = 1,
            .samples = vk.SampleCount.@"1_bit",
            .tiling = .optimal,
            .usage = vk.ImageUsage.sampled_bit |
                vk.ImageUsage.color_attachment_bit |
                vk.ImageUsage.transfer_src_bit |
                vk.ImageUsage.transfer_dst_bit,
            .sharingMode = .exclusive,
            .initialLayout = .undefined,
        };

        var vk_img: vk.Image = .null_handle;
        try loader_mod.check(
            self.dev.disp.vkCreateImage(self.dev.handle, &img_ci, null, &vk_img),
            diag,
            "vkCreateImage",
        );
        errdefer self.dev.disp.vkDestroyImage(self.dev.handle, vk_img, null);

        var req: vk.MemoryRequirements = undefined;
        self.dev.disp.vkGetImageMemoryRequirements(self.dev.handle, vk_img, &req);
        const allocation = try self.mem.alloc(
            req,
            vk.MemoryProperty.device_local_bit,
            0,
            false,
            false,
            false,
            diag,
        );
        errdefer self.mem.free(allocation);

        try loader_mod.check(
            self.dev.disp.vkBindImageMemory(self.dev.handle, vk_img, allocation.memory, allocation.offset),
            diag,
            "vkBindImageMemory",
        );

        const subrange = vk.ImageSubresourceRange{
            .aspectMask = vk.ImageAspect.color_bit,
            .baseMipLevel = 0,
            .levelCount = 1,
            .baseArrayLayer = 0,
            .layerCount = 1,
        };

        // Sample view: A8 uses (R, R, R, R) swizzle; RGBA8 uses identity.
        const sample_view_ci = vk.ImageViewCreateInfo{
            .image = vk_img,
            .viewType = .@"2d",
            .format = vk_fmt,
            .components = if (fmt == .a8)
                .{ .r = .r, .g = .r, .b = .r, .a = .r }
            else
                .{},
            .subresourceRange = subrange,
        };
        var sample_view: vk.ImageView = .null_handle;
        try loader_mod.check(
            self.dev.disp.vkCreateImageView(self.dev.handle, &sample_view_ci, null, &sample_view),
            diag,
            "vkCreateImageView(sample)",
        );
        errdefer self.dev.disp.vkDestroyImageView(self.dev.handle, sample_view, null);

        // Render-target view MUST always have identity component mapping (framebuffer swizzle is forbidden!).
        var rt_view: vk.ImageView = sample_view;
        if (fmt == .a8) {
            const rt_view_ci = vk.ImageViewCreateInfo{
                .image = vk_img,
                .viewType = .@"2d",
                .format = vk_fmt,
                .components = .{},
                .subresourceRange = subrange,
            };
            try loader_mod.check(
                self.dev.disp.vkCreateImageView(self.dev.handle, &rt_view_ci, null, &rt_view),
                diag,
                "vkCreateImageView(rt)",
            );
        }
        errdefer if (rt_view != sample_view) self.dev.disp.vkDestroyImageView(self.dev.handle, rt_view, null);

        var depth_image: vk.Image = .null_handle;
        var depth_alloc: memory_mod.Allocation = .{};
        var depth_view: vk.ImageView = .null_handle;
        errdefer {
            if (depth_view != .null_handle) self.dev.disp.vkDestroyImageView(self.dev.handle, depth_view, null);
            if (depth_image != .null_handle) self.dev.disp.vkDestroyImage(self.dev.handle, depth_image, null);
            if (depth_alloc.memory != .null_handle) self.mem.free(depth_alloc);
        }
        if (with_depth) {
            const depth_ci = vk.ImageCreateInfo{
                .imageType = .@"2d",
                .format = .d32_sfloat,
                .extent = .{ .width = actual_iw, .height = actual_ih, .depth = 1 },
                .mipLevels = 1,
                .arrayLayers = 1,
                .samples = vk.SampleCount.@"1_bit",
                .tiling = .optimal,
                .usage = vk.ImageUsage.depth_stencil_attachment_bit,
                .sharingMode = .exclusive,
                .initialLayout = .undefined,
            };
            try loader_mod.check(
                self.dev.disp.vkCreateImage(self.dev.handle, &depth_ci, null, &depth_image),
                diag,
                "vkCreateImage(depth)",
            );

            var depth_req: vk.MemoryRequirements = undefined;
            self.dev.disp.vkGetImageMemoryRequirements(self.dev.handle, depth_image, &depth_req);
            depth_alloc = try self.mem.alloc(
                depth_req,
                vk.MemoryProperty.device_local_bit,
                0,
                false,
                false,
                false,
                diag,
            );
            try loader_mod.check(
                self.dev.disp.vkBindImageMemory(self.dev.handle, depth_image, depth_alloc.memory, depth_alloc.offset),
                diag,
                "vkBindImageMemory(depth)",
            );

            const depth_view_ci = vk.ImageViewCreateInfo{
                .image = depth_image,
                .viewType = .@"2d",
                .format = .d32_sfloat,
                .components = .{},
                .subresourceRange = .{
                    .aspectMask = vk.ImageAspect.depth_bit,
                    .baseMipLevel = 0,
                    .levelCount = 1,
                    .baseArrayLayer = 0,
                    .layerCount = 1,
                },
            };
            try loader_mod.check(
                self.dev.disp.vkCreateImageView(self.dev.handle, &depth_view_ci, null, &depth_view),
                diag,
                "vkCreateImageView(depth)",
            );
        }

        const compat_rp = try self.rp_cache.getOrCreate(self.gpa, &self.dev, .{
            .format = vk_fmt,
            .load_op = .load,
            .has_depth = with_depth,
            .depth_load_op = .load,
        }, diag);
        const fb = try renderpass_mod.createFramebuffer(&self.dev, compat_rp, rt_view, depth_view, actual_iw, actual_ih, diag);
        errdefer self.dev.disp.vkDestroyFramebuffer(self.dev.handle, fb, null);

        self.deferred_images.ensureUnusedCapacity(
            self.gpa,
            self.batch_new_images + 1,
        ) catch return error.OutOfMemory;

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = actual_iw,
            .internal_height = actual_ih,
            .format = fmt,
            .vk_format = vk_fmt,
            .has_depth = with_depth,
            .is_screen = false,
            .surface_handle = 0,
            .vk_image = vk_img,
            .alloc = allocation,
            .sample_view = sample_view,
            .rt_view = rt_view,
            .depth_image = depth_image,
            .depth_alloc = depth_alloc,
            .depth_view = depth_view,
            .framebuffer = fb,
            .layout = .undefined,
            .depth_layout = .undefined,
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
        if (w == 0 or h == 0 or w > self.dev.max_image_size or h > self.dev.max_image_size) {
            diag.print("vulkan: invalid screen image dimensions {d}x{d}", .{ w, h });
            return error.InvalidArgument;
        }
        const surf = self.lookupSurface(surface_handle) orelse {
            diag.print("vulkan: unknown surface_handle 0x{x}", .{surface_handle});
            return error.UnknownHandle;
        };

        const frame = try self.readySlot(diag);

        // End any open render pass and flush active CB if resizing an existing swapchain.
        if (self.in_render_pass and self.current_dst_is_screen and self.current_dst_surface_handle == surface_handle) {
            self.endRenderPass();
        }
        // Create (or resize) the swapchain now unless the window is hidden or an acquired image
        // is only waiting on a suboptimal-swapchain rebuild (`mustRebuildFor`): rebuilding
        // releases the acquired image and with it this frame's draws, so that rebuild waits for
        // the next acquire after present. Otherwise only the requested size is stored and
        // `acquireNextImage` rebuilds when it differs from the built size.
        const rebuild = !surf.isHidden() and surf.mustRebuildFor(w, h);
        if (rebuild and surf.swapchain != .null_handle and self.active_cb != null) {
            try self.submitActiveCommandBuffer(&.{}, diag);
        }
        if (rebuild) {
            _ = try surf.ensureSwapchain(
                self.gpa,
                &self.inst,
                &self.dev,
                &self.rp_cache,
                w,
                h,
                &frame.deferred_semaphores,
                diag,
            );
        } else {
            surf.requested_width = w;
            surf.requested_height = h;
        }

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = w,
            .internal_height = h,
            .format = .rgba8,
            .vk_format = surf.format,
            .is_screen = true,
            .surface_handle = surface_handle,
        });
    }

    pub fn disposeImage(self: *Backend, id: u32) Error!void {
        const img_ptr = try self.images.get(id);
        var none_diag = Diag.none();
        _ = try self.readySlot(&none_diag);
        if (!img_ptr.is_screen) {
            // Reserve the deferred-destroy slot (preserving capacity reserved for batch-created
            // images in case of rollback) before removing ownership so an OOM leaves the image
            // handle intact and never resets descriptor pools used by an open CB.
            self.deferred_images.ensureUnusedCapacity(self.gpa, self.batch_new_images + 1) catch return error.OutOfMemory;
            // Release-token capacity was reserved when the external image was imported
            // (see `outstanding_release_tokens`).
            if (img_ptr.is_external and img_ptr.used_in_active_cb and !img_ptr.needs_foreign_acquire) {
                self.pending_ext_releases.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
            }
        }
        if (self.in_render_pass and self.current_dst_id == id) {
            self.endRenderPass();
        }
        const img = try self.images.remove(id);
        if (!img.is_screen) {
            for (self.bound_src_views) |v| {
                if (v == img.sample_view) {
                    self.has_bound_desc = false;
                    self.bound_desc_set = .null_handle;
                    break;
                }
            }
            self.markAllDescsDirty();

            // If this external image's acquire_semaphore is already queued for the open CB's
            // upcoming vkQueueSubmit, ownership of that semaphore stays with `pending_ext_waits`
            // so `destroyImageResources` does not double-destroy it.
            var sem_to_destroy = img.acquire_semaphore;
            if (sem_to_destroy != .null_handle) {
                for (self.pending_ext_waits.items) |pw| {
                    if (pw.id == id and pw.sem == sem_to_destroy) {
                        sem_to_destroy = .null_handle;
                        break;
                    }
                }
            }

            // The open CB acquired this image: record its release back to the producer when the
            // CB is submitted (the VkImage stays alive until then, see `deferred_images`).
            if (img.is_external and img.used_in_active_cb and !img.needs_foreign_acquire) {
                self.pending_ext_releases.appendAssumeCapacity(.{ .vk_image = img.vk_image, .layout = img.layout });
            }
            // Its id may be reused before that submit (the C ABI allows it within a batch), so
            // the open CB must stop tracking it by id.
            if (img.is_external and img.used_in_active_cb) {
                for (self.active_cb_ext_images.items, 0..) |ext_id, idx| {
                    if (ext_id == id) {
                        _ = self.active_cb_ext_images.swapRemove(idx);
                        break;
                    }
                }
            }

            const retire_serial: u64 = if (img.is_external)
                (if (img.used_in_active_cb) self.last_submitted_serial + 1 else img.last_used_serial)
            else
                self.currentRetireSerial();

            self.deferred_images.appendAssumeCapacity(.{
                .img = .{
                    .vk_image = img.vk_image,
                    .alloc = img.alloc,
                    .ext_memories = img.ext_memories,
                    .ext_memory_count = img.ext_memory_count,
                    .acquire_semaphore = sem_to_destroy,
                    .release_token = img.release_token,
                    .sample_view = img.sample_view,
                    .rt_view = img.rt_view,
                    .depth_image = img.depth_image,
                    .depth_alloc = img.depth_alloc,
                    .depth_view = img.depth_view,
                    .framebuffer = img.framebuffer,
                },
                .retire_serial = retire_serial,
            });
        }
    }

    pub fn disposeShader(self: *Backend, id: u32) Error!void {
        _ = try self.shaders.get(id);
        var none_diag = Diag.none();
        _ = try self.readySlot(&none_diag);
        // Reserve the deferred-destroy slot before removing ownership so an OOM leaves
        // the shader handle intact and transfers the entire Shader (frag module + custom 3D VS + PSO map)
        // without allocating or leaking VkPipeline handles.
        self.deferred_shaders.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        const sh = try self.shaders.remove(id);
        self.cache.pipeline = 0;
        self.pipelines.onShaderDisposed(&sh);
        self.deferred_shaders.appendAssumeCapacity(.{
            .shader = sh,
            .retire_serial = self.currentRetireSerial(),
        });
    }

    pub fn disposeSurface(self: *Backend, handle: u64) Error!void {
        if (self.lookupSurface(handle) == null) return error.UnknownHandle;

        if (self.in_render_pass and self.current_dst_is_screen and self.current_dst_surface_handle == handle) {
            self.endRenderPass();
        }
        // Flush any recorded command buffer and wait for the device to become idle while `handle`
        // is still registered; if either fails, keep ownership registered and mark device lost.
        var none_diag = Diag.none();
        _ = try self.readySlot(&none_diag);
        if (self.active_cb != null) {
            try self.submitActiveCommandBuffer(&.{}, &none_diag);
        }
        self.dev.waitIdleChecked(&none_diag) catch |err| {
            self.markDeviceLost();
            return err;
        };
        self.markAllSubmissionsCompleted();
        self.reclaimCompletedSharedChunks();
        self.reclaimCompletedDeferred();

        self.surfaces_lock.lock();
        const surf = self.surfaces.remove(handle) catch |err| {
            self.surfaces_lock.unlock();
            return err;
        };
        self.surfaces_lock.unlock();

        // Remove from drawn_surfaces if present (all entries are committed after the submit).
        var i: usize = 0;
        while (i < self.drawn_surfaces.items.len) {
            if (self.drawn_surfaces.items[i] == handle) {
                _ = self.drawn_surfaces.swapRemove(i);
            } else {
                i += 1;
            }
        }
        self.drawn_surfaces_committed = @min(self.drawn_surfaces_committed, self.drawn_surfaces.items.len);

        surf.deinit(self.gpa, &self.inst, &self.dev);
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
            diag.set("vulkan: cannot writePixels to a screen image");
            return error.InvalidArgument;
        }
        if (img.is_external) {
            diag.set("vulkan: cannot writePixels to a read-only external DMA-BUF image");
            return error.InvalidArgument;
        }
        const bpp: u32 = img.format.bytesPerPixel();

        // Validate all regions up front.
        const summary = try pixel_regions.validateWriteRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            row_pitch_align,
            "vulkan",
            diag,
        );
        if (!summary.has_non_empty) return;

        try self.copy_batcher.begin(self.gpa, regions.len);
        errdefer self.copy_batcher.reset();

        self.endRenderPass();
        const frame = try self.readySlot(diag);
        const cb = try self.ensureRecording(diag);

        if (img.layout == .undefined) {
            if (summary.covers_full_internal) {
                try self.recordImgLayoutUndo(id, img.layout, false);
                self.cmdTransitionImage(cb, img.vk_image, .undefined, .transfer_dst_optimal, false);
                img.layout = .transfer_dst_optimal;
            } else {
                try self.cmdClearUndefinedImage(cb, id, img);
                self.cmdTransferWriteBarrier(cb, img.vk_image);
            }
        } else if (img.layout != .transfer_dst_optimal) {
            try self.recordImgLayoutUndo(id, img.layout, false);
            self.cmdTransitionImage(cb, img.vk_image, img.layout, .transfer_dst_optimal, false);
            img.layout = .transfer_dst_optimal;
        } else {
            // Image is already in TRANSFER_DST_OPTIMAL from an earlier upload: order subsequent
            // transfer writes after the prior write to avoid WRITE_AFTER_WRITE hazards.
            self.cmdTransferWriteBarrier(cb, img.vk_image);
        }

        const copy_align = @max(@max(self.dev.props.limits.optimalBufferCopyOffsetAlignment, bpp), 4);

        // Check if payload resides inside the active GPU-mapped shared upload arena for zero-copy transfer.
        var shared_buf: vk.Buffer = .null_handle;
        var shared_base_off: u64 = 0;
        var shared_cap: u64 = 0;
        if (self.shared.activeChunk()) |chunk| {
            if (payload.len > 0) {
                if (upload_arena.offsetWithin(chunk.alloc.mapped, @intCast(chunk.capacity), payload)) |off| {
                    shared_buf = chunk.buffer;
                    shared_base_off = off;
                    shared_cap = chunk.capacity;
                }
            }
        }

        const CopySink = struct {
            backend: *Backend,
            cb: vk.CommandBuffer,
            vk_image: vk.Image,

            pub fn emitCopy(sink: @This(), src_buf: vk.Buffer, copy_regions: []const vk.BufferImageCopy) void {
                sink.backend.dev.disp.vkCmdCopyBufferToImage(
                    sink.cb,
                    src_buf,
                    sink.vk_image,
                    .transfer_dst_optimal,
                    @intCast(copy_regions.len),
                    copy_regions.ptr,
                );
            }

            pub fn emitBarrier(sink: @This()) void {
                sink.backend.cmdTransferWriteBarrier(sink.cb, sink.vk_image);
            }
        };
        const sink = CopySink{ .backend = self, .cb = cb, .vk_image = img.vk_image };

        for (regions) |r| {
            const bounds = r.rect.validate(img.internal_width, img.internal_height).?;
            if (bounds.dx == 0 or bounds.dy == 0 or r.payload_len == 0) continue;

            const src_row_pitch = pixel_regions.rowPitch(bounds.dx, bpp, row_pitch_align);
            const row_bytes: u64 = @as(u64, bounds.dx) * bpp;
            const buf_row_length: u32 = if (src_row_pitch == row_bytes)
                0
            else if ((src_row_pitch % bpp) == 0)
                @intCast(src_row_pitch / bpp)
            else
                0;
            const can_copy_pitched = (src_row_pitch == row_bytes) or ((src_row_pitch % bpp) == 0);

            const copy_rect = copy_batcher_mod.CopyRect{
                .x0 = bounds.x0,
                .y0 = bounds.y0,
                .x1 = bounds.x0 + bounds.dx,
                .y1 = bounds.y0 + bounds.dy,
            };

            if (shared_buf != .null_handle and can_copy_pitched) {
                const buf_off = shared_base_off + @as(u64, r.payload_offset);
                if ((buf_off % bpp) == 0 and buf_off + r.payload_len <= shared_cap) {
                    const copy_region = vk.BufferImageCopy{
                        .bufferOffset = buf_off,
                        .bufferRowLength = buf_row_length,
                        .bufferImageHeight = 0,
                        .imageSubresource = .{
                            .aspectMask = vk.ImageAspect.color_bit,
                            .mipLevel = 0,
                            .baseArrayLayer = 0,
                            .layerCount = 1,
                        },
                        .imageOffset = .{ .x = @intCast(bounds.x0), .y = @intCast(bounds.y0), .z = 0 },
                        .imageExtent = .{ .width = bounds.dx, .height = bounds.dy, .depth = 1 },
                    };
                    self.copy_batcher.push(shared_buf, copy_rect, copy_region, sink);
                    self.shared.markActiveUsedInCb();
                    self.uploaded_bytes += r.payload_len;
                    continue;
                }
            }

            const tight_len = row_bytes * bounds.dy;
            const slice = try frame.upload.alloc(self.gpa, &self.dev, &self.mem, tight_len, copy_align, diag);
            const src_slice = payload[r.payload_offset .. r.payload_offset + r.payload_len];
            if (src_row_pitch == row_bytes) {
                @memcpy(slice.ptr[0..@intCast(tight_len)], src_slice);
            } else {
                const stride: usize = @intCast(src_row_pitch);
                const rb: usize = @intCast(row_bytes);
                var row: usize = 0;
                while (row < bounds.dy) : (row += 1) {
                    @memcpy(
                        slice.ptr[row * rb .. row * rb + rb],
                        src_slice[row * stride .. row * stride + rb],
                    );
                }
            }

            const copy_region = vk.BufferImageCopy{
                .bufferOffset = slice.offset,
                .bufferRowLength = 0, // tightly packed
                .bufferImageHeight = 0,
                .imageSubresource = .{
                    .aspectMask = vk.ImageAspect.color_bit,
                    .mipLevel = 0,
                    .baseArrayLayer = 0,
                    .layerCount = 1,
                },
                .imageOffset = .{ .x = @intCast(bounds.x0), .y = @intCast(bounds.y0), .z = 0 },
                .imageExtent = .{ .width = bounds.dx, .height = bounds.dy, .depth = 1 },
            };
            self.copy_batcher.push(slice.buffer, copy_rect, copy_region, sink);
            self.uploaded_bytes += r.payload_len;
        }
        self.copy_batcher.flush(sink);
    }

    pub fn setQuads(self: *Backend, quads: []const abi.QuadInstance, diag: *Diag) Error!void {
        _ = self;
        _ = quads;
        diag.set("vulkan: instanced quads are not supported");
        return error.Unsupported;
    }

    pub fn setQuadsShared(self: *Backend, arena_id: u32, offset: u32, bytes: u32, diag: *Diag) Error!void {
        _ = self;
        _ = arena_id;
        _ = offset;
        _ = bytes;
        diag.set("vulkan: instanced quads are not supported");
        return error.Unsupported;
    }

    pub fn drawQuads(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        _ = self;
        _ = dc;
        diag.set("vulkan: instanced quads are not supported");
        return error.Unsupported;
    }

    pub fn drawTriangles(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        const dst = self.images.get(dc.dst) catch {
            diag.print("vulkan: drawTriangles unknown dst image {d}", .{dc.dst});
            return error.UnknownHandle;
        };
        if (dst.is_external) {
            diag.set("vulkan: cannot draw into a read-only external DMA-BUF image");
            return error.InvalidArgument;
        }
        const shader = self.shaders.get(dc.shader) catch {
            diag.print("vulkan: drawTriangles unknown shader {d}", .{dc.shader});
            return error.UnknownHandle;
        };

        var src_imgs: [abi.max_src_images]?*Image = @splat(null);
        var src_views: [abi.max_src_images]vk.ImageView = @splat(self.descs.dummy_view);
        var need_src_barrier = false;

        for (dc.srcs, 0..) |src_id, i| {
            if (src_id == 0) continue;
            if (src_id == dc.dst) {
                diag.set("vulkan: destination and source images must be different");
                return error.InvalidArgument;
            }
            const s = self.images.get(src_id) catch {
                diag.print("vulkan: drawTriangles unknown src image {d}", .{src_id});
                return error.UnknownHandle;
            };
            if (s.is_screen) {
                diag.set("vulkan: sampling from a screen image is not supported");
                return error.Unsupported;
            }
            src_imgs[i] = s;
            src_views[i] = s.sample_view;
            if (s.layout != .shader_read_only_optimal or s.needs_foreign_acquire or (self.in_render_pass and self.current_dst_id == src_id)) {
                need_src_barrier = true;
            }
        }

        if (dc.regions.len == 0) return;

        // Validate uniform buffer ranges against device limits before recording GPU commands.
        const max_ubo_range: u64 = self.dev.props.limits.maxUniformBufferRange;
        if (abi.internal_uniform_bytes > max_ubo_range) {
            diag.print("vulkan: internal uniform block ({d} B) exceeds maxUniformBufferRange ({d} B)", .{
                abi.internal_uniform_bytes,
                max_ubo_range,
            });
            return error.InvalidArgument;
        }
        const user_bytes_total: u64 = @as(u64, dc.user.len) * @sizeOf(u32);
        if (user_bytes_total > max_ubo_range) {
            diag.print("vulkan: user uniform block ({d} B) exceeds maxUniformBufferRange ({d} B)", .{
                user_bytes_total,
                max_ubo_range,
            });
            return error.InvalidArgument;
        }

        // Ensure the active frame slot's previous GPU work (including its acquire semaphore)
        // has completed before acquiring a swapchain image or allocating upload memory.
        const frame = try self.readySlot(diag);

        // Reserve undo-log, external-image tracking, and drawn-surface slots before acquiring or transitioning anything
        // (up to 2 per source image + 1 destination color + 1 destination depth; 1 swapchain image).
        self.img_layout_undo.ensureUnusedCapacity(self.gpa, 2 * abi.max_src_images + 2) catch return error.OutOfMemory;
        self.active_cb_ext_images.ensureUnusedCapacity(self.gpa, abi.max_src_images) catch return error.OutOfMemory;
        self.pending_ext_waits.ensureUnusedCapacity(self.gpa, abi.max_src_images) catch return error.OutOfMemory;
        self.sc_undo.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        self.drawn_surfaces.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;

        // Resolve destination target (if screen, lazily acquire swapchain image).
        var target_surf: ?*swapchain_mod.Surface = null;
        if (dst.is_screen) {
            const surf = self.lookupSurface(dst.surface_handle) orelse {
                diag.print("vulkan: drawTriangles unknown surface 0x{x}", .{dst.surface_handle});
                return error.UnknownHandle;
            };
            const acq = try surf.acquireNextImage(
                self.gpa,
                &self.inst,
                &self.dev,
                &self.rp_cache,
                self.frame_index,
                self.completed_frames,
                &frame.deferred_semaphores,
                diag,
            );
            // Hidden, minimized, zero-extent, or timed-out acquire: skip the draw (and, via the
            // surface's per-frame latch, every later screen draw of this frame).
            if (acq == .skipped) return;
            // Track the surface as soon as it holds an image so `abortBatch` finds an acquire
            // that a later failure in this call leaves unconsumed.
            self.addDrawnSurfaceAssumeCapacity(dst.surface_handle);
            target_surf = surf;
            dst.vk_format = surf.format;
        }

        // End current render pass if destination changed or any source needs a layout barrier.
        if (self.in_render_pass and (self.current_dst_id != dc.dst or need_src_barrier)) {
            self.endRenderPass();
        }

        const cb = try self.ensureRecording(diag);

        // Transition any source images to SHADER_READ_ONLY_OPTIMAL (includes COLOR_ATTACHMENT_WRITE -> SHADER_READ).
        if (need_src_barrier) {
            for (src_imgs, 0..) |src_opt, i| {
                const s = src_opt orelse continue;
                const src_id = dc.srcs[i];
                if (s.is_external) continue; // see below

                if (s.layout == .undefined) {
                    try self.cmdClearUndefinedImage(cb, src_id, s);
                }
                if (s.layout != .shader_read_only_optimal) {
                    try self.recordImgLayoutUndo(src_id, s.layout, false);
                    self.cmdTransitionImage(cb, s.vk_image, s.layout, .shader_read_only_optimal, false);
                    s.layout = .shader_read_only_optimal;
                }
            }
        }

        // Acquire or transition external source images and track them in this CB, so their
        // GPU-completion serial, release, and any one-shot sync_file wait are bound to
        // `submitActiveCommandBuffer`. Outside a render pass: `need_src_barrier` ended it.
        for (src_imgs, 0..) |src_opt, i| {
            const s = src_opt orelse continue;
            if (!s.is_external) continue;
            if (s.used_in_active_cb and !s.needs_foreign_acquire and s.layout == .shader_read_only_optimal) continue;
            self.useExternalImage(cb, dc.srcs[i], s, .shader_read_only_optimal);
        }

        // Begin render pass if not already active on `dst`.
        if (!self.in_render_pass) {
            if (target_surf) |surf| {
                const sc_img = surf.currentSwapchainImage() orelse return;
                const rp_format = surf.format;
                const rp_fb = sc_img.framebuffer;
                const rp_extent = surf.extent;
                var load_op: vk.AttachmentLoadOp = .load;
                self.recordSwapchainUndoAssumeCapacity(dst.surface_handle, surf);
                if (sc_img.layout != .color_attachment_optimal) {
                    const is_acquire = (sc_img.layout == .undefined);
                    self.cmdTransitionImage(cb, sc_img.image, sc_img.layout, .color_attachment_optimal, is_acquire);
                    sc_img.layout = .color_attachment_optimal;
                }
                if (!surf.cleared) {
                    load_op = .clear;
                    surf.cleared = true;
                }
                surf.drawn = true;

                const rp = try self.rp_cache.getOrCreate(self.gpa, &self.dev, .{
                    .format = rp_format,
                    .load_op = load_op,
                }, diag);

                const clear_val = vk.ClearValue{ .color = .{ .float32 = .{ 0, 0, 0, 0 } } };
                const rp_begin = vk.RenderPassBeginInfo{
                    .renderPass = rp,
                    .framebuffer = rp_fb,
                    .renderArea = .{
                        .offset = .{ .x = 0, .y = 0 },
                        .extent = rp_extent,
                    },
                    .clearValueCount = if (load_op == .clear) 1 else 0,
                    .pClearValues = if (load_op == .clear) @ptrCast(&clear_val) else null,
                };
                self.dev.disp.vkCmdBeginRenderPass(cb, &rp_begin, .@"inline");

                // Dynamic viewport with positive height (Vulkan FlipsY=false).
                const vp = vk.Viewport{
                    .x = 0,
                    .y = 0,
                    .width = @floatFromInt(rp_extent.width),
                    .height = @floatFromInt(rp_extent.height),
                    .minDepth = 0,
                    .maxDepth = 1,
                };
                self.dev.disp.vkCmdSetViewport(cb, 0, 1, @ptrCast(&vp));

                self.in_render_pass = true;
                self.current_dst_id = dc.dst;
                self.current_dst_is_screen = true;
                self.current_dst_surface_handle = dst.surface_handle;
                self.current_dst_extent = rp_extent;
                self.cache.scissor_valid = false;
            } else {
                try self.beginOffscreenRenderPass(cb, dc.dst, dst, diag);
            }
        }

        // Bind graphics pipeline (skip if unchanged).
        const pipe = try self.pipelines.getOrCreatePipeline(
            self.gpa,
            &self.dev,
            self.descs.pipeline_layout,
            &self.rp_cache,
            shader,
            dc.blend,
            dst.vk_format,
            dst.has_depth,
            dc.render_state,
            diag,
        );
        const pipe_handle: usize = @intCast(@backingInt(pipe));
        if (self.cache.pipeline == pipe_handle) {
            self.binds_skipped += 1;
        } else {
            self.dev.disp.vkCmdBindPipeline(cb, .graphics, pipe);
            self.cache.pipeline = pipe_handle;
        }

        // Bind vertex & index buffers if not already bound.
        if (self.current_vb == .null_handle or self.current_ib == .null_handle) {
            diag.set("vulkan: drawTriangles called before setVertices");
            return error.InvalidArgument;
        }
        if (self.vb_bound) {
            self.binds_skipped += 1;
        } else {
            self.dev.disp.vkCmdBindVertexBuffers(cb, 0, 1, @ptrCast(&self.current_vb), @ptrCast(&self.current_vb_offset));
            self.dev.disp.vkCmdBindIndexBuffer(cb, self.current_ib, self.current_ib_offset, .uint32);
            self.vb_bound = true;
        }
        self.shared.markBufferUsedInCb(self.current_vb);
        if (self.current_ib != self.current_vb) {
            self.shared.markBufferUsedInCb(self.current_ib);
        }

        // Upload internal & user uniforms only when their versions change; bind straight
        // from the GPU-mapped shared upload arena when the payload already resides there.
        const ubo_align = @max(self.dev.props.limits.minUniformBufferOffsetAlignment, 16);

        var internal_buf: vk.Buffer = undefined;
        var internal_off: u32 = undefined;
        if (dc.internal_version != 0 and
            self.last_uploaded_internal_ver == dc.internal_version and
            self.last_uploaded_internal_buf != .null_handle)
        {
            internal_buf = self.last_uploaded_internal_buf;
            internal_off = self.last_uploaded_internal_off;
        } else if (self.sharedUniformOffset(std.mem.sliceAsBytes(dc.internal), ubo_align)) |su| {
            internal_buf = su.buf;
            internal_off = su.off;
            self.last_uploaded_internal_ver = dc.internal_version;
            self.last_uploaded_internal_buf = internal_buf;
            self.last_uploaded_internal_off = internal_off;
            self.uploaded_bytes += abi.internal_uniform_bytes;
        } else {
            const slice = try frame.upload.alloc(
                self.gpa,
                &self.dev,
                &self.mem,
                abi.internal_uniform_bytes,
                ubo_align,
                diag,
            );
            @memcpy(slice.ptr[0..abi.internal_uniform_bytes], std.mem.sliceAsBytes(dc.internal));
            internal_buf = slice.buffer;
            internal_off = std.math.cast(u32, slice.offset) orelse return error.OutOfMemory;
            self.last_uploaded_internal_ver = dc.internal_version;
            self.last_uploaded_internal_buf = internal_buf;
            self.last_uploaded_internal_off = internal_off;
            self.uploaded_bytes += abi.internal_uniform_bytes;
        }

        var user_buf: vk.Buffer = self.descs.dummy_ubo_buf;
        var user_off: u32 = 0;
        var user_range: u64 = descriptors_mod.dummy_user_ubo_size;
        if (dc.user.len > 0) {
            const user_bytes: u64 = @as(u64, dc.user.len) * @sizeOf(u32);
            if (dc.user_version != 0 and
                self.last_uploaded_user_ver == dc.user_version and
                self.last_uploaded_user_buf != .null_handle and
                self.last_uploaded_user_range == user_bytes)
            {
                user_buf = self.last_uploaded_user_buf;
                user_off = self.last_uploaded_user_off;
                user_range = user_bytes;
            } else if (self.sharedUniformOffset(std.mem.sliceAsBytes(dc.user), ubo_align)) |su| {
                user_buf = su.buf;
                user_off = su.off;
                user_range = user_bytes;
                self.last_uploaded_user_ver = dc.user_version;
                self.last_uploaded_user_buf = user_buf;
                self.last_uploaded_user_off = user_off;
                self.last_uploaded_user_range = user_range;
                self.uploaded_bytes += user_bytes;
            } else {
                const slice = try frame.upload.alloc(
                    self.gpa,
                    &self.dev,
                    &self.mem,
                    user_bytes,
                    ubo_align,
                    diag,
                );
                @memcpy(slice.ptr[0..@intCast(user_bytes)], std.mem.sliceAsBytes(dc.user));
                user_buf = slice.buffer;
                user_off = std.math.cast(u32, slice.offset) orelse return error.OutOfMemory;
                user_range = user_bytes;
                self.last_uploaded_user_ver = dc.user_version;
                self.last_uploaded_user_buf = user_buf;
                self.last_uploaded_user_off = user_off;
                self.last_uploaded_user_range = user_range;
                self.uploaded_bytes += user_bytes;
            }
        }

        // Bind descriptor set (set 0) with dynamic offsets; skip completely if tuple & versions match.
        const same_views = std.mem.eql(vk.ImageView, &self.bound_src_views, &src_views);
        const same_bufs = (self.bound_internal_buf == internal_buf and
            self.bound_user_buf == user_buf and
            self.bound_user_range == user_range);
        const same_offsets = (self.bound_internal_offset == internal_off and
            self.bound_user_offset == user_off);

        if (self.has_bound_desc and same_views and same_bufs and same_offsets) {
            self.binds_skipped += 1;
        } else {
            const desc_set: vk.DescriptorSet = if (self.has_bound_desc and same_views and same_bufs)
                self.bound_desc_set
            else
                try frame.desc_pool.getOrCreateSet(self.gpa, &self.dev, self.descs.set_layout, .{
                    .internal_buf = internal_buf,
                    .user_buf = user_buf,
                    .user_range = user_range,
                    .views = src_views,
                }, diag);

            const dyn_offsets = [_]u32{ internal_off, user_off };
            self.dev.disp.vkCmdBindDescriptorSets(
                cb,
                .graphics,
                self.descs.pipeline_layout,
                descriptors_mod.descriptor_set_index,
                1,
                @ptrCast(&desc_set),
                dyn_offsets.len,
                &dyn_offsets,
            );

            self.bound_desc_set = desc_set;
            self.bound_internal_buf = internal_buf;
            self.bound_user_buf = user_buf;
            self.bound_user_range = user_range;
            self.bound_internal_offset = internal_off;
            self.bound_user_offset = user_off;
            self.bound_src_views = src_views;
            self.has_bound_desc = true;
        }
        self.shared.markBufferUsedInCb(internal_buf);
        if (user_buf != internal_buf and user_buf != self.descs.dummy_ubo_buf) {
            self.shared.markBufferUsedInCb(user_buf);
        }

        // Emit indexed draws per scissor region.
        const max_w: i32 = @intCast(self.current_dst_extent.width);
        const max_h: i32 = @intCast(self.current_dst_extent.height);
        var idx_off: u32 = dc.index_offset;

        for (dc.regions) |r| {
            defer idx_off +%= r.index_count;
            if (r.index_count == 0) continue;

            const x0 = @max(r.rect.x0, 0);
            const y0 = @max(r.rect.y0, 0);
            const x1 = @min(r.rect.x1, max_w);
            const y1 = @min(r.rect.y1, max_h);
            if (x1 <= x0 or y1 <= y0) continue;

            const clamped = abi.Rect{ .x0 = x0, .y0 = y0, .x1 = x1, .y1 = y1 };
            if (self.cache.scissor_valid and self.cache.scissor.eql(clamped)) {
                self.binds_skipped += 1;
            } else {
                const scissor = vk.Rect2D{
                    .offset = .{ .x = x0, .y = y0 },
                    .extent = .{ .width = @intCast(x1 - x0), .height = @intCast(y1 - y0) },
                };
                self.dev.disp.vkCmdSetScissor(cb, 0, 1, @ptrCast(&scissor));
                self.cache.scissor = clamped;
                self.cache.scissor_valid = true;
            }

            self.dev.disp.vkCmdDrawIndexed(cb, r.index_count, 1, idx_off, 0, 0);
            self.draws += 1;
        }
    }

    pub fn clearDepth(self: *Backend, id: u32, depth: f32, rect: abi.Rect, diag: *Diag) Error!void {
        if (!(depth >= 0.0 and depth <= 1.0)) {
            diag.set("vulkan: clearDepth depth must be finite in [0, 1]");
            return error.InvalidArgument;
        }
        const img = self.images.get(id) catch {
            diag.print("vulkan: clearDepth unknown image {d}", .{id});
            return error.UnknownHandle;
        };
        if (!img.has_depth or img.is_screen) {
            return;
        }

        const max_w: i32 = @intCast(img.internal_width);
        const max_h: i32 = @intCast(img.internal_height);
        const x0 = @max(rect.x0, 0);
        const y0 = @max(rect.y0, 0);
        const x1 = @min(rect.x1, max_w);
        const y1 = @min(rect.y1, max_h);
        if (x1 <= x0 or y1 <= y0) return;

        _ = try self.readySlot(diag);

        if (self.in_render_pass and self.current_dst_id != id) {
            self.endRenderPass();
        }

        // Reserve undo slots for initial color/depth layout transitions before recording.
        self.img_layout_undo.ensureUnusedCapacity(self.gpa, 2) catch return error.OutOfMemory;

        const cb = try self.ensureRecording(diag);
        if (!self.in_render_pass) {
            try self.beginOffscreenRenderPass(cb, id, img, diag);
        }

        const clear_att = vk.ClearAttachment{
            .aspectMask = vk.ImageAspect.depth_bit,
            .colorAttachment = 0,
            .clearValue = .{ .depthStencil = .{ .depth = depth, .stencil = 0 } },
        };
        const clear_rect = vk.ClearRect{
            .rect = .{
                .offset = .{ .x = x0, .y = y0 },
                .extent = .{ .width = @intCast(x1 - x0), .height = @intCast(y1 - y0) },
            },
            .baseArrayLayer = 0,
            .layerCount = 1,
        };
        self.dev.disp.vkCmdClearAttachments(cb, 1, @ptrCast(&clear_att), 1, @ptrCast(&clear_rect));
    }

    pub fn setDamage(self: *Backend, surface_handle: u64, rects: ?[]align(4) const abi.Rect) Error!void {
        _ = rects;
        if (self.lookupSurface(surface_handle) == null) return error.UnknownHandle;
    }

    pub fn createShader(self: *Backend, id: u32, desc: *const abi.ShaderDesc, diag: *Diag) Error!void {
        if (id == 0) {
            diag.set("vulkan: shader id must not be 0");
            return error.InvalidArgument;
        }
        if (self.shaders.getOpt(id) != null) {
            diag.print("vulkan: duplicate shader id {d}", .{id});
            return error.DuplicateHandle;
        }

        var sh = try self.pipelines.createShader(self.gpa, &self.dev, desc, diag);
        errdefer sh.deinit(self.gpa, &self.dev);

        try self.shaders.put(self.gpa, id, sh);
    }

    pub fn readPixels(
        self: *Backend,
        id: u32,
        regions: []const abi.ReadRegion,
        diag: *Diag,
    ) Error!void {
        const img = try self.images.get(id);
        if (img.is_screen) {
            diag.set("vulkan: cannot readPixels from a screen image");
            return error.InvalidArgument;
        }
        if (img.is_external and !img.supports_transfer_src) {
            diag.set("vulkan: external DMA-BUF image does not support TRANSFER_SRC readback");
            return error.Unsupported;
        }
        // vkCmdCopyImageToBuffer copies raw texel bytes; the view swizzle that fixes BGRA order
        // and X-byte alpha for sampling does not apply, so fix those up on the CPU below.
        const fix_swap_rb = img.readback_swap_rb;
        const fix_force_opaque = img.readback_force_opaque;
        const bpp: u32 = img.format.bytesPerPixel();
        const copy_align = @max(@max(self.dev.props.limits.optimalBufferCopyOffsetAlignment, bpp), 4);

        const summary = try pixel_regions.validateReadRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            "vulkan",
            diag,
        );
        if (!summary.has_non_empty) return;

        var total_bytes: u64 = 0;
        for (regions) |r| {
            if (r.dst_len > 0) {
                total_bytes = memory_mod.alignUp(total_bytes, copy_align) + r.dst_len;
            }
        }

        self.endRenderPass();
        const frame = try self.readySlot(diag);

        var rb = try self.readback.acquire(&self.dev, &self.mem, total_bytes, diag);
        defer self.readback.release(&rb, &self.dev, &self.mem, self.readback_in_flight);

        const cb = try self.ensureRecording(diag);
        if (img.is_external) {
            self.active_cb_ext_images.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
            self.pending_ext_waits.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
            self.useExternalImage(cb, id, img, .transfer_src_optimal);
        } else {
            if (img.layout == .undefined) {
                try self.cmdClearUndefinedImage(cb, id, img);
            }
            if (img.layout != .transfer_src_optimal) {
                try self.recordImgLayoutUndo(id, img.layout, false);
                self.cmdTransitionImage(cb, img.vk_image, img.layout, .transfer_src_optimal, false);
                img.layout = .transfer_src_optimal;
            }
        }

        self.readback_offsets.resize(self.gpa, regions.len) catch return error.OutOfMemory;
        const offsets = self.readback_offsets.items;

        var cur_off: u64 = 0;
        for (regions, 0..) |r, i| {
            const bounds = r.rect.validate(img.internal_width, img.internal_height).?;
            if (bounds.dx == 0 or bounds.dy == 0 or r.dst_len == 0) {
                offsets[i] = 0;
                continue;
            }
            cur_off = memory_mod.alignUp(cur_off, copy_align);
            offsets[i] = cur_off;

            const copy_region = vk.BufferImageCopy{
                .bufferOffset = cur_off,
                .bufferRowLength = 0,
                .bufferImageHeight = 0,
                .imageSubresource = .{
                    .aspectMask = vk.ImageAspect.color_bit,
                    .mipLevel = 0,
                    .baseArrayLayer = 0,
                    .layerCount = 1,
                },
                .imageOffset = .{ .x = @intCast(bounds.x0), .y = @intCast(bounds.y0), .z = 0 },
                .imageExtent = .{ .width = bounds.dx, .height = bounds.dy, .depth = 1 },
            };
            self.dev.disp.vkCmdCopyImageToBuffer(
                cb,
                img.vk_image,
                .transfer_src_optimal,
                rb.buf.buffer,
                1,
                @ptrCast(&copy_region),
            );
            cur_off += r.dst_len;
        }

        // Make transfer writes to the readback buffer visible to host reads on discrete GPUs.
        const readback_barrier = vk.BufferMemoryBarrier{
            .srcAccessMask = vk.Access.transfer_write_bit,
            .dstAccessMask = vk.Access.host_read_bit,
            .buffer = rb.buf.buffer,
            .offset = 0,
            .size = vk.WHOLE_SIZE,
        };
        self.dev.disp.vkCmdPipelineBarrier(
            cb,
            vk.PipelineStage.transfer_bit,
            vk.PipelineStage.host_bit,
            0,
            0,
            null,
            1,
            @ptrCast(&readback_barrier),
            0,
            null,
        );

        try self.submitActiveCommandBuffer(&.{}, diag);
        self.readback_in_flight = true;

        // Wait for all submitted work in the current frame slot to finish before reading back.
        // A failed post-submit wait leaves the readback buffer potentially in flight on the GPU,
        // so latch device-lost and keep `readback_in_flight` set for safe teardown.
        for (frame.cmd_entries.items) |*entry| {
            if (entry.submitted) {
                loader_mod.check(
                    self.dev.disp.vkWaitForFences(self.dev.handle, 1, @ptrCast(&entry.fence), vk.TRUE, std.math.maxInt(u64)),
                    diag,
                    "vkWaitForFences(readPixels)",
                ) catch |err| {
                    self.markDeviceLost();
                    return err;
                };
                entry.submitted = false;
                entry.submission_serial = 0;
            }
        }
        self.readback_in_flight = false;
        self.refreshCompletedSerial();
        self.reclaimCompletedSharedChunks();
        self.reclaimCompletedDeferred();

        try rb.buf.invalidate(&self.dev, total_bytes, diag);
        const mapped = rb.buf.alloc.mapped orelse return error.Internal;

        for (regions, 0..) |r, i| {
            if (r.dst_len == 0) continue;
            const dst_ptr = r.dst.?;
            const off: usize = @intCast(offsets[i]);
            const len: usize = @intCast(r.dst_len);
            @memcpy(dst_ptr[0..len], mapped[off .. off + len]);
            if (fix_swap_rb or fix_force_opaque) {
                fixupExternalReadback(dst_ptr[0..len], fix_swap_rb, fix_force_opaque);
            }
        }
    }

    pub fn finishForcedFrame(self: *Backend, diag: *Diag) Error!void {
        _ = try self.readySlot(diag);
        if (self.active_cb != null) {
            try self.submitActiveCommandBuffer(&.{}, diag);
        }
        loader_mod.check(
            self.dev.disp.vkQueueWaitIdle(self.dev.graphics_queue),
            diag,
            "vkQueueWaitIdle(finishForcedFrame)",
        ) catch |err| {
            self.markDeviceLost();
            return err;
        };
        self.markAllSubmissionsCompleted();
        self.reclaimCompletedSharedChunks();
        self.reclaimCompletedDeferred();
    }

    pub fn presentOnMainThread(self: *Backend, diag: *Diag) Error!void {
        _ = self;
        _ = diag;
    }

    pub fn createSurface(
        self: *Backend,
        desc: *const abi.SurfaceDesc,
        caps: *abi.SurfaceCaps,
        diag: *Diag,
    ) Error!u64 {
        const surf = try swapchain_mod.Surface.init(self.gpa, &self.inst, &self.dev, desc, caps, diag);
        errdefer surf.deinit(self.gpa, &self.inst, &self.dev);

        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        return try self.surfaces.insert(self.gpa, surf);
    }

    pub fn setWindowState(self: *Backend, handle: u64, flags: u32) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |slot| {
            slot.*.window_state.store(flags, .release);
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
        if (self.active_cb != null) {
            try self.submitActiveCommandBuffer(&.{}, diag);
        }
        self.dev.waitIdleChecked(diag) catch |err| {
            self.markDeviceLost();
            return err;
        };
        self.markAllSubmissionsCompleted();
        self.resetFrameBindings();
        self.resetBindState();

        for (0..self.frames_in_flight) |i| {
            const f = &self.slot_store[i];
            if (f.cmd_used > 0) {
                loader_mod.check(
                    self.dev.disp.vkResetCommandPool(self.dev.handle, f.cmd_pool, 0),
                    diag,
                    "vkResetCommandPool(trim)",
                ) catch |err| {
                    self.markDeviceLost();
                    return err;
                };
                f.cmd_used = 0;
            }
            f.desc_pool.reset(&self.dev);
            f.desc_dirty = false;
            f.upload.trim(&self.dev, &self.mem);
            f.drainDeferred(&self.dev);
            self.slot_ready[i] = true;
        }

        self.drainAllDeferred();
        _ = self.shared.trim(&self.dev, &self.mem);
        self.readback.deinit(&self.dev, &self.mem);
        _ = self.mem.reclaimAllEmptyBlocks();
    }

    pub fn setMainThreadMode(self: *Backend, mode: u32) void {
        _ = self;
        _ = mode;
    }

    pub fn isOccluded(self: *Backend) bool {
        _ = self;
        return false;
    }

    pub fn acquireUploadArena(
        self: *Backend,
        min_bytes: u64,
        out_arena: *abi.UploadArena,
        diag: *Diag,
    ) Error!void {
        if (min_bytes > upload_arena.max_size) {
            diag.print("vulkan: requested shared upload arena size ({d} B) exceeds maximum ({d} B)", .{
                min_bytes,
                upload_arena.max_size,
            });
            return error.OutOfMemory;
        }

        _ = try self.readySlot(diag);
        self.reclaimCompletedSharedChunks();

        const min_align = @max(
            self.dev.props.limits.optimalBufferCopyOffsetAlignment,
            self.dev.props.limits.minUniformBufferOffsetAlignment,
        );
        const raw_align: u32 = @intCast(@min(min_align, @as(u64, 4096)));
        const alignment: u32 = std.math.ceilPowerOfTwoAssert(u32, @max(@as(u32, 16), raw_align));
        const capacity: u64 = memory_mod.alignUp(@max(min_bytes, upload_arena.default_size), 16);

        const res = try self.shared.rotate(self.gpa, &self.dev, &self.mem, capacity, diag);
        if (res.rotated_old) {
            self.markAllDescsDirty();
        }

        out_arena.* = .{
            .struct_size = @sizeOf(abi.UploadArena),
            .arena_id = res.arena_id,
            .ptr = res.chunk.alloc.mapped.?,
            .capacity = res.chunk.capacity,
            .alignment = alignment,
            .flags = abi.arena_flag_gpu_mapped | abi.arena_flag_coherent,
            .row_pitch_alignment = 0,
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
            .live_pipelines = self.pipelines.liveCount(),
            .submits = self.submits,
            .draws = self.draws,
            .binds_skipped = self.binds_skipped,
            .uploaded_bytes = self.uploaded_bytes,
        };
    }

    pub fn vulkanDRMInfo(
        self: *const Backend,
        out_info: *abi.VulkanDRMInfo,
        out_mods: ?[]abi.VulkanDRMModifier,
    ) void {
        const available = self.dev.supportsDMABufImport();
        out_info.* = .{
            .struct_size = @sizeOf(abi.VulkanDRMInfo),
            .available = @intFromBool(available),
            .has_render = @intFromBool(self.dev.drm_has_render),
            .modifier_count = @intCast(self.dev.drm_modifiers.len),
            .render_major = self.dev.drm_render_major,
            .render_minor = self.dev.drm_render_minor,
        };
        if (out_mods) |dst| {
            const n = @min(dst.len, self.dev.drm_modifiers.len);
            for (self.dev.drm_modifiers[0..n], 0..) |m, idx| {
                dst[idx] = .{
                    .fourcc = m.fourcc,
                    .reserved = 0,
                    .modifier = m.modifier,
                };
            }
        }
    }

    pub fn importDMABufImage(
        self: *Backend,
        id: u32,
        desc: *const abi.DMABufDesc,
        release_token: u64,
        diag: *Diag,
    ) Error!void {
        if (id == 0) {
            diag.set("vulkan: image id must not be 0");
            return error.InvalidArgument;
        }
        if (self.images.contains(id)) {
            diag.print("vulkan: duplicate image id {d}", .{id});
            return error.DuplicateHandle;
        }
        if (!self.dev.supportsDMABufImport()) {
            diag.set("vulkan: DMA-BUF external memory import extensions are not supported");
            return error.Unsupported;
        }

        const mapping = try device_mod.validateDMABufDesc(desc, self.dev.max_image_size, diag);
        const plane_count: usize = desc.plane_count;
        const modifier = desc.planes[0].modifier;

        if (desc.sync_file_fd >= 0 and !self.dev.has_external_semaphore_fd) {
            diag.set("vulkan: VK_KHR_external_semaphore_fd is not supported for sync_file import");
            return error.Unsupported;
        }

        // The modifier must be one this device can import for the format (see Device.init), with
        // the plane count it defines and within its size limits.
        const mod_entry = self.dev.lookupModifierFeatures(desc.fourcc, modifier) orelse {
            diag.print("vulkan: DMA-BUF modifier 0x{x} is not importable for fourcc 0x{x:0>8}", .{
                modifier,
                desc.fourcc,
            });
            return error.Unsupported;
        };
        if (mod_entry.plane_count != desc.plane_count) {
            diag.print("vulkan: DMA-BUF modifier 0x{x} needs {d} planes, got {d}", .{
                modifier,
                mod_entry.plane_count,
                desc.plane_count,
            });
            return error.InvalidArgument;
        }
        if (desc.width > mod_entry.max_width or desc.height > mod_entry.max_height) {
            diag.print("vulkan: DMA-BUF {d}x{d} exceeds {d}x{d} for modifier 0x{x}", .{
                desc.width,
                desc.height,
                mod_entry.max_width,
                mod_entry.max_height,
                modifier,
            });
            return error.InvalidArgument;
        }

        // All planes must live in one DMA-BUF object. The supported fourccs are single-plane
        // formats, so extra memory planes are modifier planes (e.g. compression metadata), which
        // cannot be bound as disjoint format planes.
        for (desc.planes[1..plane_count]) |p| {
            if (!fdsShareInode(desc.planes[0].fd, p.fd)) {
                diag.set("vulkan: DMA-BUF planes in separate buffer objects (disjoint) are not supported");
                return error.Unsupported;
            }
        }

        // Readback (TRANSFER_SRC) is only added where the device allows it at this size.
        const supports_transfer_src = mod_entry.supportsTransferSrc(desc.width, desc.height);
        var usage: vk.Flags = vk.ImageUsage.sampled_bit;
        if (supports_transfer_src) {
            usage |= vk.ImageUsage.transfer_src_bit;
        }

        // 1. Create external VkImage with the producer's explicit plane layout.
        const ext_mem_ci = vk.ExternalMemoryImageCreateInfo{
            .handleTypes = vk.ExternalMemoryHandleType.dma_buf_bit_ext,
        };
        var plane_layouts: [abi.dmabuf_max_planes]vk.SubresourceLayout = @splat(.{});
        for (desc.planes[0..plane_count], 0..) |p, idx| {
            plane_layouts[idx] = .{
                .offset = p.offset,
                .size = 0,
                .rowPitch = p.stride,
                .arrayPitch = 0,
                .depthPitch = 0,
            };
        }
        const drm_mod_ci = vk.ImageDrmFormatModifierExplicitCreateInfoEXT{
            .pNext = &ext_mem_ci,
            .drmFormatModifier = modifier,
            .drmFormatModifierPlaneCount = desc.plane_count,
            .pPlaneLayouts = &plane_layouts,
        };
        const img_ci = vk.ImageCreateInfo{
            .pNext = @ptrCast(&drm_mod_ci),
            .flags = 0,
            .imageType = .@"2d",
            .format = mapping.vk_format,
            .extent = .{ .width = desc.width, .height = desc.height, .depth = 1 },
            .mipLevels = 1,
            .arrayLayers = 1,
            .samples = vk.SampleCount.@"1_bit",
            .tiling = .drm_format_modifier_ext,
            .usage = usage,
            .sharingMode = .exclusive,
            .initialLayout = .undefined,
        };

        var vk_img: vk.Image = .null_handle;
        try loader_mod.check(
            self.dev.disp.vkCreateImage(self.dev.handle, &img_ci, null, &vk_img),
            diag,
            "vkCreateImage(dmabuf)",
        );
        errdefer self.dev.disp.vkDestroyImage(self.dev.handle, vk_img, null);

        // 2. Import the DMA-BUF as one dedicated VkDeviceMemory.
        var req: vk.MemoryRequirements = undefined;
        self.dev.disp.vkGetImageMemoryRequirements(self.dev.handle, vk_img, &req);

        var fd_props = vk.MemoryFdPropertiesKHR{};
        try loader_mod.check(
            self.dev.disp.vkGetMemoryFdPropertiesKHR.?(self.dev.handle, vk.ExternalMemoryHandleType.dma_buf_bit_ext, desc.planes[0].fd, &fd_props),
            diag,
            "vkGetMemoryFdPropertiesKHR(dmabuf)",
        );

        const type_bits = req.memoryTypeBits & fd_props.memoryTypeBits;
        const mem_type = memory_mod.findMemoryType(
            &self.dev.mem_props,
            type_bits,
            0,
            vk.MemoryProperty.device_local_bit,
        ) orelse {
            diag.print("vulkan: no compatible memory type for DMA-BUF (img=0x{x}, fd=0x{x})", .{
                req.memoryTypeBits,
                fd_props.memoryTypeBits,
            });
            return error.Unsupported;
        };

        // Duplicate caller's FD so caller retains ownership of its FD; Vulkan takes ownership
        // of `dup_fd` ONLY if `vkAllocateMemory` returns VK_SUCCESS.
        const dup_fd = try dupFdCloexec(desc.planes[0].fd);
        var fd_owned_by_vk = false;
        errdefer if (!fd_owned_by_vk) closeFd(dup_fd);

        const dedicated = vk.MemoryDedicatedAllocateInfo{ .image = vk_img };
        const import_fd = vk.ImportMemoryFdInfoKHR{
            .pNext = @ptrCast(&dedicated),
            .handleType = vk.ExternalMemoryHandleType.dma_buf_bit_ext,
            .fd = dup_fd,
        };
        const alloc_info = vk.MemoryAllocateInfo{
            .pNext = @ptrCast(&import_fd),
            .allocationSize = req.size,
            .memoryTypeIndex = mem_type,
        };

        var dev_mem: vk.DeviceMemory = .null_handle;
        try loader_mod.check(
            self.dev.disp.vkAllocateMemory(self.dev.handle, &alloc_info, null, &dev_mem),
            diag,
            "vkAllocateMemory(dmabuf)",
        );
        fd_owned_by_vk = true;
        errdefer self.dev.disp.vkFreeMemory(self.dev.handle, dev_mem, null);
        var ext_memories: [abi.dmabuf_max_planes]vk.DeviceMemory = @splat(.null_handle);
        ext_memories[0] = dev_mem;
        const mem_count: usize = 1;

        // 3. Bind imported memory to VkImage (plane offsets are part of the explicit layout).
        try loader_mod.check(
            self.dev.disp.vkBindImageMemory(self.dev.handle, vk_img, dev_mem, 0),
            diag,
            "vkBindImageMemory(dmabuf)",
        );

        // 4. Create sampled VkImageView (force alpha = 1.0 for XRGB8888 / XBGR8888).
        const sample_view_ci = vk.ImageViewCreateInfo{
            .image = vk_img,
            .viewType = .@"2d",
            .format = mapping.vk_format,
            .components = if (mapping.opaque_alpha)
                .{ .r = .r, .g = .g, .b = .b, .a = .one }
            else
                .{},
            .subresourceRange = .{
                .aspectMask = vk.ImageAspect.color_bit,
                .baseMipLevel = 0,
                .levelCount = 1,
                .baseArrayLayer = 0,
                .layerCount = 1,
            },
        };
        var sample_view: vk.ImageView = .null_handle;
        try loader_mod.check(
            self.dev.disp.vkCreateImageView(self.dev.handle, &sample_view_ci, null, &sample_view),
            diag,
            "vkCreateImageView(dmabuf)",
        );
        errdefer self.dev.disp.vkDestroyImageView(self.dev.handle, sample_view, null);

        // 5. Optional sync_file import via VK_KHR_external_semaphore_fd (temporary payload): the
        // caller's, or else that of the DMA-BUF's implicit fences, which Vulkan does not wait for.
        // All planes are in one DMA-BUF. Where the implicit fences cannot be had, the producer
        // must have finished writing, as documented.
        var acquire_sem: vk.Semaphore = .null_handle;
        errdefer if (acquire_sem != .null_handle) self.dev.disp.vkDestroySemaphore(self.dev.handle, acquire_sem, null);

        const wait_fd: ?i32 = if (desc.sync_file_fd >= 0)
            try dupFdCloexec(desc.sync_file_fd)
        else if (self.dev.has_external_semaphore_fd)
            try dmabuf_sync.exportWriteFence(desc.planes[0].fd)
        else
            null;
        if (wait_fd) |sync_fd| {
            // Vulkan takes ownership of `sync_fd` ONLY if `vkImportSemaphoreFdKHR` succeeds.
            var sync_fd_owned = false;
            errdefer if (!sync_fd_owned) closeFd(sync_fd);

            const sem_ci = vk.SemaphoreCreateInfo{};
            try loader_mod.check(
                self.dev.disp.vkCreateSemaphore(self.dev.handle, &sem_ci, null, &acquire_sem),
                diag,
                "vkCreateSemaphore(sync_file)",
            );
            const import_sem_info = vk.ImportSemaphoreFdInfoKHR{
                .semaphore = acquire_sem,
                .flags = vk.SemaphoreImport.temporary_bit,
                .handleType = vk.ExternalSemaphoreHandleType.sync_fd_bit,
                .fd = sync_fd,
            };
            try loader_mod.check(
                self.dev.disp.vkImportSemaphoreFdKHR.?(self.dev.handle, &import_sem_info),
                diag,
                "vkImportSemaphoreFdKHR(sync_file)",
            );
            sync_fd_owned = true;
        }

        // Pre-reserve deferred destruction capacity so disposal is infallible, and room in
        // `retired_release_tokens` for every outstanding token plus this one so retiring is too.
        self.deferred_images.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        if (release_token != 0) {
            self.retired_release_tokens.ensureUnusedCapacity(self.gpa, self.outstanding_release_tokens + 1) catch return error.OutOfMemory;
        }

        try self.images.put(self.gpa, id, .{
            .width = desc.width,
            .height = desc.height,
            .internal_width = desc.width,
            .internal_height = desc.height,
            .format = .rgba8,
            .vk_format = mapping.vk_format,
            .has_depth = false,
            .is_screen = false,
            .is_external = true,
            .supports_transfer_src = supports_transfer_src,
            .readback_swap_rb = mapping.vk_format == .b8g8r8a8_unorm,
            .readback_force_opaque = mapping.opaque_alpha,
            .needs_foreign_acquire = true,
            .used_in_active_cb = false,
            .last_used_serial = 0,
            .release_token = release_token,
            .surface_handle = 0,
            .vk_image = vk_img,
            .ext_memories = ext_memories,
            .ext_memory_count = @intCast(mem_count),
            .acquire_semaphore = acquire_sem,
            .sample_view = sample_view,
            .rt_view = sample_view,
            // Owned by the producer's (foreign) queue family in GENERAL until a CB acquires it;
            // see `useExternalImage`.
            .layout = .general,
            .depth_layout = .undefined,
        });
        if (release_token != 0) self.outstanding_release_tokens += 1;
    }

    pub fn pollRetiredExternalImages(
        self: *Backend,
        out_tokens: []u64,
        diag: *Diag,
    ) Error!u32 {
        try self.pollCompletedSubmissions(diag);
        const n = @min(out_tokens.len, self.retired_release_tokens.items.len);
        if (n == 0) return 0;
        const start = self.retired_release_tokens.items.len - n;
        @memcpy(out_tokens[0..n], self.retired_release_tokens.items[start..]);
        self.retired_release_tokens.shrinkRetainingCapacity(start);
        return @intCast(n);
    }
};
