const std = @import("std");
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
    is_screen: bool,
    surface_handle: u64,
    vk_image: vk.Image = .null_handle,
    alloc: memory_mod.Allocation = .{},
    sample_view: vk.ImageView = .null_handle,
    rt_view: vk.ImageView = .null_handle, // always identity swizzle; equals sample_view for RGBA8
    framebuffer: vk.Framebuffer = .null_handle,
    layout: vk.ImageLayout = .undefined,
};

const DestroyedImage = struct {
    vk_image: vk.Image,
    alloc: memory_mod.Allocation,
    sample_view: vk.ImageView,
    rt_view: vk.ImageView,
    framebuffer: vk.Framebuffer,
};

const ImgLayoutUndo = struct {
    id: u32,
    old_layout: vk.ImageLayout,
};

const CmdEntry = struct {
    cb: vk.CommandBuffer,
    fence: vk.Fence,
    submitted: bool = false,
};

const max_cached_descriptor_sets: usize = 2048;

const FrameSlot = struct {
    cmd_pool: vk.CommandPool = .null_handle,
    cmd_entries: std.ArrayList(CmdEntry) = .empty,
    cmd_used: usize = 0,
    upload: upload_mod.UploadRing = .{},
    desc_pool: descriptors_mod.DescriptorPoolRing = .{},
    desc_dirty: bool = false,
    deferred_images: std.ArrayList(DestroyedImage) = .empty,
    deferred_shaders: std.ArrayList(pipeline_mod.Shader) = .empty,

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
        errdefer dev.disp.vkDestroyCommandPool(dev.handle, pool, null);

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
        gpa: Allocator,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
        shared_pool: *upload_mod.SharedChunkPool,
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
        self.upload.reset(dev, mem, shared_pool);
        self.drainDeferred(gpa, dev, mem);
    }

    fn drainDeferred(self: *FrameSlot, gpa: Allocator, dev: *const device_mod.Device, mem: *memory_mod.MemoryAllocator) void {
        for (self.deferred_images.items) |img| {
            destroyImageResources(dev, mem, img);
        }
        self.deferred_images.clearRetainingCapacity();

        for (self.deferred_shaders.items) |*sh| {
            sh.deinit(gpa, dev);
        }
        self.deferred_shaders.clearRetainingCapacity();
    }

    /// What `deinit` releases a slot's GPU resources into.
    const Owners = struct {
        mem: *memory_mod.MemoryAllocator,
        shared_pool: *upload_mod.SharedChunkPool,
    };

    /// `owners` is null only when tearing down a slot that never held GPU resources.
    fn deinit(self: *FrameSlot, gpa: Allocator, dev: *const device_mod.Device, owners: ?Owners) void {
        if (owners) |o| {
            self.drainDeferred(gpa, dev, o.mem);
            self.upload.deinit(gpa, dev, o.mem, o.shared_pool);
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
        self.deferred_images.deinit(gpa);
        self.deferred_shaders.deinit(gpa);
    }
};

fn destroyImageResources(dev: *const device_mod.Device, mem: *memory_mod.MemoryAllocator, img: DestroyedImage) void {
    if (img.framebuffer != .null_handle) dev.disp.vkDestroyFramebuffer(dev.handle, img.framebuffer, null);
    if (img.rt_view != .null_handle and img.rt_view != img.sample_view) {
        dev.disp.vkDestroyImageView(dev.handle, img.rt_view, null);
    }
    if (img.sample_view != .null_handle) dev.disp.vkDestroyImageView(dev.handle, img.sample_view, null);
    if (img.vk_image != .null_handle) dev.disp.vkDestroyImage(dev.handle, img.vk_image, null);
    mem.free(img.alloc);
}

/// Argument arrays for vkQueueSubmit, kept across frames so that submitting
/// does not allocate. Stale entries past `items.len` are never read.
const SubmitScratch = struct {
    wait_sems: std.ArrayList(vk.Semaphore) = .empty,
    wait_stages: std.ArrayList(vk.Flags) = .empty,
    pending_surfs: std.ArrayList(*swapchain_mod.Surface) = .empty,

    fn clear(self: *SubmitScratch) void {
        self.wait_sems.clearRetainingCapacity();
        self.wait_stages.clearRetainingCapacity();
        self.pending_surfs.clearRetainingCapacity();
    }

    fn deinit(self: *SubmitScratch, gpa: Allocator) void {
        self.wait_sems.deinit(gpa);
        self.wait_stages.deinit(gpa);
        self.pending_surfs.deinit(gpa);
    }
};

/// Argument arrays for vkQueuePresentKHR, kept across frames like `SubmitScratch`.
/// Separate from it because presenting submits while these are still in use.
const PresentScratch = struct {
    signal_sems: std.ArrayList(vk.Semaphore) = .empty,
    present_surfs: std.ArrayList(*swapchain_mod.Surface) = .empty,
    discard_surfs: std.ArrayList(*swapchain_mod.Surface) = .empty,
    swapchains: std.ArrayList(vk.SwapchainKHR) = .empty,
    img_indices: std.ArrayList(u32) = .empty,
    results: std.ArrayList(vk.Result) = .empty,

    fn clear(self: *PresentScratch) void {
        self.signal_sems.clearRetainingCapacity();
        self.present_surfs.clearRetainingCapacity();
        self.discard_surfs.clearRetainingCapacity();
        self.swapchains.clearRetainingCapacity();
        self.img_indices.clearRetainingCapacity();
        self.results.clearRetainingCapacity();
    }

    fn deinit(self: *PresentScratch, gpa: Allocator) void {
        self.signal_sems.deinit(gpa);
        self.present_surfs.deinit(gpa);
        self.discard_surfs.deinit(gpa);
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
    frames: [max_frames_in_flight]FrameSlot = @splat(.{}),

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
    drawn_surfaces: std.ArrayList(u64) = .empty,
    acquired_in_batch: bool = false,
    device_lost: std.atomic.Value(bool) = .init(false),
    img_layout_undo: std.ArrayList(ImgLayoutUndo) = .empty,
    submit_scratch: SubmitScratch = .{},
    present_scratch: PresentScratch = .{},
    copy_batcher: copy_batcher_mod.CopyBatcher = .{},

    // Active GPU-mapped shared upload arena (zero-copy writePixels).
    shared_upload_chunk: ?upload_mod.Chunk = null,
    shared_pool: upload_mod.SharedChunkPool = .{},
    shared_arena_id: u32 = 0,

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
        errdefer dev.deinit();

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
            for (self.frames[0..inited_frames]) |*f| {
                f.deinit(gpa, &self.dev, .{ .mem = &self.mem, .shared_pool = &self.shared_pool });
            }
            self.shared_pool.deinit(.{ .dev = &self.dev, .mem = &self.mem });
        }
        for (0..frames_in_flight) |i| {
            self.frames[i] = try FrameSlot.init(gpa, &self.dev, diag);
            inited_frames += 1;
        }

        // Transition 1x1 dummy texture to SHADER_READ_ONLY_OPTIMAL once at startup.
        try self.descs.initDummyImageLayout(&self.dev, self.frames[0].cmd_pool, diag);
        try loader_mod.check(
            self.dev.disp.vkResetCommandPool(self.dev.handle, self.frames[0].cmd_pool, 0),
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
            if (err != error.DeviceLost and (self.readback_in_flight or self.isDeviceLost())) {
                // GPU work may still be reading or writing device resources and the driver
                // failed to confirm idle without reporting VK_ERROR_DEVICE_LOST. Abandon
                // GPU-side teardown entirely (deliberately leaking the VkDevice and its
                // children rather than freeing a partial dependency set); the process is
                // expected to be exiting or the driver unusable.
                return;
            }
        }

        // Destroy all remaining live offscreen images.
        for (self.images.items.items) |*slot| {
            if (slot.*) |img| {
                if (!img.is_screen) {
                    destroyImageResources(&self.dev, &self.mem, .{
                        .vk_image = img.vk_image,
                        .alloc = img.alloc,
                        .sample_view = img.sample_view,
                        .rt_view = img.rt_view,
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
        self.readback_offsets.deinit(gpa);
        self.submit_scratch.deinit(gpa);
        self.present_scratch.deinit(gpa);
        self.copy_batcher.deinit(gpa);
        self.readback.deinit(&self.dev, &self.mem);
        if (self.shared_upload_chunk) |chunk| {
            upload_mod.destroyChunk(&self.dev, &self.mem, chunk);
            self.shared_upload_chunk = null;
        }

        for (0..self.frames_in_flight) |i| {
            self.frames[i].deinit(gpa, &self.dev, .{ .mem = &self.mem, .shared_pool = &self.shared_pool });
        }
        self.shared_pool.deinit(.{ .dev = &self.dev, .mem = &self.mem });

        self.pipelines.deinit(gpa, &self.dev);
        self.rp_cache.deinit(gpa, &self.dev);
        self.descs.deinit(&self.dev, &self.mem);
        self.mem.deinit();
        self.dev.deinit();
        self.inst.deinit(gpa);
        self.loader.close();
        gpa.destroy(self);
    }

    inline fn markDeviceLost(self: *Backend) void {
        self.device_lost.store(true, .release);
    }

    inline fn currentFrame(self: *Backend) *FrameSlot {
        return &self.frames[self.frame_index];
    }

    fn markAllDescsDirty(self: *Backend) void {
        for (0..self.frames_in_flight) |i| {
            self.frames[i].desc_dirty = true;
        }
    }

    fn recordImgLayoutUndo(self: *Backend, id: u32, old_layout: vk.ImageLayout) Error!void {
        self.img_layout_undo.append(self.gpa, .{ .id = id, .old_layout = old_layout }) catch return error.OutOfMemory;
    }

    fn sharedUniformOffset(self: *const Backend, slice: []const u8, ubo_align: u64) ?struct {
        buf: vk.Buffer,
        off: u32,
    } {
        const chunk = self.shared_upload_chunk orelse return null;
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

    fn ensureRecording(self: *Backend, diag: *Diag) Error!vk.CommandBuffer {
        if (self.active_cb != null) return self.active_cb;
        const frame = self.currentFrame();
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
        const max_waits = self.drawn_surfaces.items.len;
        scratch.wait_sems.ensureTotalCapacity(self.gpa, max_waits) catch return error.OutOfMemory;
        scratch.wait_stages.ensureTotalCapacity(self.gpa, max_waits) catch return error.OutOfMemory;
        scratch.pending_surfs.ensureTotalCapacity(self.gpa, max_waits) catch return error.OutOfMemory;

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
        const wait_sems = scratch.wait_sems.items;
        const wait_stages = scratch.wait_stages.items;

        const frame = self.currentFrame();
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
            .signalSemaphoreCount = @intCast(signal_sems.len),
            .pSignalSemaphores = if (signal_sems.len > 0) signal_sems.ptr else null,
        };
        self.cb_phase.onSubmitAttempt();
        const submit_res = self.dev.disp.vkQueueSubmit(self.dev.graphics_queue, 1, @ptrCast(&submit_info), entry.fence);
        if (submit_res != .success) {
            self.markDeviceLost();
            try loader_mod.check(submit_res, diag, "vkQueueSubmit");
        }
        self.cb_phase.onSubmitted();

        for (scratch.pending_surfs.items) |surf| {
            surf.acquire_wait_pending = false;
        }

        entry.submitted = true;
        frame.cmd_used = @max(frame.cmd_used, self.active_entry_idx + 1);
        self.active_cb = null;
        self.acquired_in_batch = false;
        self.img_layout_undo.clearRetainingCapacity();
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

    fn cmdClearUndefinedImage(self: *Backend, cb: vk.CommandBuffer, img_id: u32, img: *Image) Error!void {
        try self.recordImgLayoutUndo(img_id, img.layout);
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

    fn addDrawnSurface(self: *Backend, surface_handle: u64) Error!void {
        for (self.drawn_surfaces.items) |sh| {
            if (sh == surface_handle) return;
        }
        self.drawn_surfaces.append(self.gpa, surface_handle) catch return error.OutOfMemory;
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

    // -------------------------------------------------------------------------
    // Backend contract methods (§3.3 — 23 required signatures)
    // -------------------------------------------------------------------------

    pub fn beginBatch(self: *Backend, diag: *Diag) Error!void {
        _ = diag;
        self.acquired_in_batch = false;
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
            },
            .leave_pending_and_lose_device => {
                self.markDeviceLost();
                self.active_cb = null;
            },
        }

        // Invalidate active vertex/index geometry so geometry from a rejected batch cannot
        // survive into a later draw; callers must issue OP_SET_VERTICES again.
        self.current_vb = .null_handle;
        self.current_vb_offset = 0;
        self.current_ib = .null_handle;
        self.current_ib_offset = 0;

        // Roll back tracked offscreen image layouts whose uncommitted commands were discarded.
        var i: usize = self.img_layout_undo.items.len;
        while (i > 0) {
            i -= 1;
            const u = self.img_layout_undo.items[i];
            if (self.images.getOpt(u.id)) |img| {
                img.layout = u.old_layout;
            }
        }
        self.img_layout_undo.clearRetainingCapacity();

        // An unconsumed swapchain acquire leaves WSI semaphore state uncertain; offscreen-only
        // aborts recover cleanly via CB reset and undo-log rollback.
        if (self.acquired_in_batch) {
            self.markDeviceLost();
            self.acquired_in_batch = false;
        }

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
                // End active pass and submit current CB; keep frame slot active for subsequent CBs.
                if (self.active_cb != null) {
                    try self.submitActiveCommandBuffer(&.{}, diag);
                }
            },
            .end_frame => {
                if (self.active_cb != null) {
                    try self.submitActiveCommandBuffer(&.{}, diag);
                }
                if (self.drawn_surfaces.items.len == 0) {
                    // Offscreen-only frame: rotate frame slot and wait only on the slot about to
                    // be reused, matching `.present` without touching WSI state.
                    self.frame_index = (self.frame_index + 1) % self.frames_in_flight;
                    self.currentFrame().waitAndReset(self.gpa, &self.dev, &self.mem, &self.shared_pool, diag) catch |err| {
                        self.markDeviceLost();
                        return err;
                    };
                } else {
                    // Preserve HEAD's wait + discard semantics when swapchain images were drawn
                    // without presenting.
                    const frame = self.currentFrame();
                    if (frame.upload.hasRetired()) {
                        for (0..self.frames_in_flight) |i| {
                            if (i == self.frame_index) continue;
                            for (self.frames[i].cmd_entries.items) |*entry| {
                                if (entry.submitted) {
                                    loader_mod.check(
                                        self.dev.disp.vkWaitForFences(self.dev.handle, 1, @ptrCast(&entry.fence), vk.TRUE, std.math.maxInt(u64)),
                                        diag,
                                        "vkWaitForFences(retired)",
                                    ) catch |err| {
                                        self.markDeviceLost();
                                        return err;
                                    };
                                    entry.submitted = false;
                                }
                            }
                        }
                    }
                    frame.waitAndReset(self.gpa, &self.dev, &self.mem, &self.shared_pool, diag) catch |err| {
                        self.markDeviceLost();
                        return err;
                    };
                    for (self.drawn_surfaces.items) |sid| {
                        const surf = self.lookupSurface(sid) orelse continue;
                        if (surf.acquired_index != null) {
                            surf.discardAcquired(&self.dev, diag) catch |err| {
                                self.markDeviceLost();
                                return err;
                            };
                        }
                    }
                    self.drawn_surfaces.clearRetainingCapacity();
                }
                _ = self.mem.onFrameComplete();
                self.resetFrameUploadCache();
                self.current_vb = .null_handle;
                self.current_ib = .null_handle;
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
                scratch.discard_surfs.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.swapchains.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.img_indices.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                scratch.results.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                self.submit_scratch.wait_sems.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                self.submit_scratch.wait_stages.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;
                self.submit_scratch.pending_surfs.ensureTotalCapacity(self.gpa, max_surfs) catch return error.OutOfMemory;

                const signal_sems = &scratch.signal_sems;
                const present_surfs = &scratch.present_surfs;
                const discard_surfs = &scratch.discard_surfs;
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
                        discard_surfs.appendAssumeCapacity(surf);
                        continue;
                    }
                    const sc_img = surf.currentSwapchainImage() orelse continue;
                    const cb = try self.ensureRecording(diag);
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

                for (discard_surfs.items) |surf| {
                    surf.discardAcquired(&self.dev, diag) catch |err| {
                        self.markDeviceLost();
                        return err;
                    };
                }

                var presented: u32 = 0;
                if (swapchains.items.len > 0) {
                    const present_fn = self.dev.disp.vkQueuePresentKHR orelse return error.Unsupported;
                    scratch.results.items.len = swapchains.items.len;
                    const results = scratch.results.items;

                    const pi = vk.PresentInfoKHR{
                        .waitSemaphoreCount = @intCast(signal_sems.items.len),
                        .pWaitSemaphores = signal_sems.items.ptr,
                        .swapchainCount = @intCast(swapchains.items.len),
                        .pSwapchains = swapchains.items.ptr,
                        .pImageIndices = img_indices.items.ptr,
                        .pResults = results.ptr,
                    };
                    const overall = present_fn(self.dev.graphics_queue, &pi);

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
                            .error_out_of_date_khr => {
                                surf.needs_recreate = true;
                            },
                            else => {},
                        }
                    }

                    if (overall != .success and overall != .suboptimal_khr and overall != .error_out_of_date_khr) {
                        try loader_mod.check(overall, diag, "vkQueuePresentKHR");
                    }
                }
                self.drawn_surfaces.clearRetainingCapacity();

                // Advance to next frame slot and wait on its fence before reuse.
                self.frame_index = (self.frame_index + 1) % self.frames_in_flight;
                self.currentFrame().waitAndReset(self.gpa, &self.dev, &self.mem, &self.shared_pool, diag) catch |err| {
                    self.markDeviceLost();
                    return err;
                };
                _ = self.mem.onFrameComplete();
                self.resetFrameUploadCache();
                self.current_vb = .null_handle;
                self.current_ib = .null_handle;

                self.completed_frames += 1;
                res.presented_surfaces = presented;
            },
        }

        res.completed_frames = self.completed_frames;
    }

    pub fn setVertices(self: *Backend, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        if (vertices.len == 0 or indices.len == 0) return;

        const frame = self.currentFrame();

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
        _ = self;
        _ = arena_id;
        _ = v_offset;
        _ = i_offset;
        if (v_bytes == 0 or i_bytes == 0) return;
        diag.set("vulkan: shared-arena vertex binding is not yet implemented");
        return error.Unsupported;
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
        if (with_depth) {
            diag.set("vulkan: depth images are not yet implemented");
            return error.Unsupported;
        }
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

        const compat_rp = try self.rp_cache.getOrCreate(self.gpa, &self.dev, .{
            .format = vk_fmt,
            .load_op = .load,
        }, diag);
        const fb = try renderpass_mod.createFramebuffer(&self.dev, compat_rp, rt_view, actual_iw, actual_ih, diag);
        errdefer self.dev.disp.vkDestroyFramebuffer(self.dev.handle, fb, null);

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = actual_iw,
            .internal_height = actual_ih,
            .format = fmt,
            .vk_format = vk_fmt,
            .is_screen = false,
            .surface_handle = 0,
            .vk_image = vk_img,
            .alloc = allocation,
            .sample_view = sample_view,
            .rt_view = rt_view,
            .framebuffer = fb,
            .layout = .undefined,
        });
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

        // End any open render pass and flush active CB if resizing an existing swapchain.
        if (self.in_render_pass and self.current_dst_is_screen and self.current_dst_surface_handle == surface_handle) {
            self.endRenderPass();
        }
        if (surf.swapchain != .null_handle and (surf.extent.width != w or surf.extent.height != h or surf.needs_recreate or surf.suboptimal)) {
            if (self.active_cb != null) {
                try self.submitActiveCommandBuffer(&.{}, diag);
            }
        }

        // Create (or resize) swapchain on newScreenImage unless window is currently hidden.
        if (!surf.isHidden()) {
            _ = try surf.ensureSwapchain(self.gpa, &self.inst, &self.dev, &self.rp_cache, w, h, diag);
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
        if (!img_ptr.is_screen) {
            // Reserve the deferred-destroy slot before removing ownership so an OOM leaves
            // the image handle intact and never resets descriptor pools used by an open CB.
            self.currentFrame().deferred_images.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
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
            self.currentFrame().deferred_images.appendAssumeCapacity(.{
                .vk_image = img.vk_image,
                .alloc = img.alloc,
                .sample_view = img.sample_view,
                .rt_view = img.rt_view,
                .framebuffer = img.framebuffer,
            });
        }
    }

    pub fn disposeShader(self: *Backend, id: u32) Error!void {
        _ = try self.shaders.get(id);
        const frame = self.currentFrame();
        // Reserve the deferred-destroy slot before removing ownership so an OOM leaves
        // the shader handle intact and transfers the entire Shader (frag module + PSO map)
        // without allocating or leaking VkPipeline handles.
        frame.deferred_shaders.ensureUnusedCapacity(self.gpa, 1) catch return error.OutOfMemory;
        const sh = try self.shaders.remove(id);
        self.cache.pipeline = 0;
        self.pipelines.onShaderDisposed(&sh);
        frame.deferred_shaders.appendAssumeCapacity(sh);
    }

    pub fn disposeSurface(self: *Backend, handle: u64) Error!void {
        if (self.lookupSurface(handle) == null) return error.UnknownHandle;

        if (self.in_render_pass and self.current_dst_is_screen and self.current_dst_surface_handle == handle) {
            self.endRenderPass();
        }
        // Flush any recorded command buffer and wait for the device to become idle while `handle`
        // is still registered; if either fails, keep ownership registered and mark device lost.
        var none_diag = Diag.none();
        if (self.active_cb != null) {
            try self.submitActiveCommandBuffer(&.{}, &none_diag);
        }
        self.dev.waitIdleChecked(&none_diag) catch |err| {
            self.markDeviceLost();
            return err;
        };

        self.surfaces_lock.lock();
        const surf = self.surfaces.remove(handle) catch |err| {
            self.surfaces_lock.unlock();
            return err;
        };
        self.surfaces_lock.unlock();

        // Remove from drawn_surfaces if present.
        var i: usize = 0;
        while (i < self.drawn_surfaces.items.len) {
            if (self.drawn_surfaces.items[i] == handle) {
                _ = self.drawn_surfaces.swapRemove(i);
            } else {
                i += 1;
            }
        }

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
        const cb = try self.ensureRecording(diag);

        if (img.layout == .undefined) {
            if (summary.covers_full_internal) {
                try self.recordImgLayoutUndo(id, img.layout);
                self.cmdTransitionImage(cb, img.vk_image, .undefined, .transfer_dst_optimal, false);
                img.layout = .transfer_dst_optimal;
            } else {
                try self.cmdClearUndefinedImage(cb, id, img);
                self.cmdTransferWriteBarrier(cb, img.vk_image);
            }
        } else if (img.layout != .transfer_dst_optimal) {
            try self.recordImgLayoutUndo(id, img.layout);
            self.cmdTransitionImage(cb, img.vk_image, img.layout, .transfer_dst_optimal, false);
            img.layout = .transfer_dst_optimal;
        } else {
            // Image is already in TRANSFER_DST_OPTIMAL from an earlier upload: order subsequent
            // transfer writes after the prior write to avoid WRITE_AFTER_WRITE hazards.
            self.cmdTransferWriteBarrier(cb, img.vk_image);
        }

        const copy_align = @max(@max(self.dev.props.limits.optimalBufferCopyOffsetAlignment, bpp), 4);
        const frame = self.currentFrame();

        // Check if payload resides inside the active GPU-mapped shared upload arena for zero-copy transfer.
        var shared_buf: vk.Buffer = .null_handle;
        var shared_base_off: u64 = 0;
        var shared_cap: u64 = 0;
        if (self.shared_upload_chunk) |chunk| {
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

    pub fn drawTriangles(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        const dst = self.images.get(dc.dst) catch {
            diag.print("vulkan: drawTriangles unknown dst image {d}", .{dc.dst});
            return error.UnknownHandle;
        };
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
            if (s.layout != .shader_read_only_optimal or (self.in_render_pass and self.current_dst_id == src_id)) {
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

        // Resolve destination target (if screen, lazily acquire swapchain image).
        var target_surf: ?*swapchain_mod.Surface = null;
        if (dst.is_screen) {
            const surf = self.lookupSurface(dst.surface_handle) orelse {
                diag.print("vulkan: drawTriangles unknown surface 0x{x}", .{dst.surface_handle});
                return error.UnknownHandle;
            };
            const ok = try surf.acquireNextImage(
                self.gpa,
                &self.inst,
                &self.dev,
                &self.rp_cache,
                self.frame_index,
                diag,
            );
            if (!ok) {
                // Hidden, minimized, zero-extent, or timed-out acquire: skip draw cleanly.
                return;
            }
            self.acquired_in_batch = true;
            target_surf = surf;
            dst.vk_format = surf.format;
        }

        // End current render pass if destination changed or any source needs a layout barrier.
        if (self.in_render_pass and (self.current_dst_id != dc.dst or need_src_barrier)) {
            self.endRenderPass();
        }

        // Reserve undo-log slots up front before transitioning any source or destination layouts.
        self.img_layout_undo.ensureUnusedCapacity(self.gpa, 2 * abi.max_src_images + 1) catch return error.OutOfMemory;

        const cb = try self.ensureRecording(diag);

        // Transition any source images to SHADER_READ_ONLY_OPTIMAL (includes COLOR_ATTACHMENT_WRITE -> SHADER_READ).
        if (need_src_barrier) {
            for (src_imgs, 0..) |src_opt, i| {
                const s = src_opt orelse continue;
                const src_id = dc.srcs[i];
                if (s.layout == .undefined) {
                    try self.cmdClearUndefinedImage(cb, src_id, s);
                }
                if (s.layout != .shader_read_only_optimal) {
                    try self.recordImgLayoutUndo(src_id, s.layout);
                    self.cmdTransitionImage(cb, s.vk_image, s.layout, .shader_read_only_optimal, false);
                    s.layout = .shader_read_only_optimal;
                }
            }
        }

        // Begin render pass if not already active on `dst`.
        if (!self.in_render_pass) {
            var rp_format: vk.Format = dst.vk_format;
            var rp_fb: vk.Framebuffer = dst.framebuffer;
            var rp_extent = vk.Extent2D{ .width = dst.internal_width, .height = dst.internal_height };
            var load_op: vk.AttachmentLoadOp = .load;

            if (target_surf) |surf| {
                const sc_img = surf.currentSwapchainImage() orelse return;
                rp_format = surf.format;
                rp_fb = sc_img.framebuffer;
                rp_extent = surf.extent;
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
                try self.addDrawnSurface(dst.surface_handle);
            } else {
                if (dst.layout == .undefined) {
                    try self.recordImgLayoutUndo(dc.dst, dst.layout);
                    self.cmdTransitionImage(cb, dst.vk_image, .undefined, .color_attachment_optimal, false);
                    dst.layout = .color_attachment_optimal;
                    load_op = .clear;
                } else if (dst.layout != .color_attachment_optimal) {
                    try self.recordImgLayoutUndo(dc.dst, dst.layout);
                    self.cmdTransitionImage(cb, dst.vk_image, dst.layout, .color_attachment_optimal, false);
                    dst.layout = .color_attachment_optimal;
                }
            }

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
            self.current_dst_is_screen = dst.is_screen;
            self.current_dst_surface_handle = dst.surface_handle;
            self.current_dst_extent = rp_extent;
            self.cache.scissor_valid = false;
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

        // Upload internal & user uniforms only when their versions change; bind straight
        // from the GPU-mapped shared upload arena when the payload already resides there.
        const ubo_align = @max(self.dev.props.limits.minUniformBufferOffsetAlignment, 16);
        const frame = self.currentFrame();

        var internal_buf: vk.Buffer = undefined;
        var internal_off: u32 = undefined;
        if (self.last_uploaded_internal_ver == dc.internal_version and self.last_uploaded_internal_buf != .null_handle) {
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
            if (self.last_uploaded_user_ver == dc.user_version and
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
        _ = self;
        _ = id;
        _ = depth;
        _ = rect;
        diag.set("vulkan: clearDepth is not yet implemented");
        return error.Unsupported;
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
        try self.readback.ensure(&self.dev, &self.mem, total_bytes, diag);

        const cb = try self.ensureRecording(diag);
        if (img.layout == .undefined) {
            try self.cmdClearUndefinedImage(cb, id, img);
        }
        if (img.layout != .transfer_src_optimal) {
            try self.recordImgLayoutUndo(id, img.layout);
            self.cmdTransitionImage(cb, img.vk_image, img.layout, .transfer_src_optimal, false);
            img.layout = .transfer_src_optimal;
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
                self.readback.buffer,
                1,
                @ptrCast(&copy_region),
            );
            cur_off += r.dst_len;
        }

        // Make transfer writes to the readback buffer visible to host reads on discrete GPUs.
        const readback_barrier = vk.BufferMemoryBarrier{
            .srcAccessMask = vk.Access.transfer_write_bit,
            .dstAccessMask = vk.Access.host_read_bit,
            .buffer = self.readback.buffer,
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
        const frame = self.currentFrame();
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
            }
        }
        self.readback_in_flight = false;

        try self.readback.invalidate(&self.dev, total_bytes, diag);
        const mapped = self.readback.alloc.mapped orelse return error.Internal;

        for (regions, 0..) |r, i| {
            if (r.dst_len == 0) continue;
            const dst_ptr = r.dst.?;
            const off: usize = @intCast(offsets[i]);
            const len: usize = @intCast(r.dst_len);
            @memcpy(dst_ptr[0..len], mapped[off .. off + len]);
        }
    }

    pub fn finishForcedFrame(self: *Backend, diag: *Diag) Error!void {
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
        if (self.active_cb != null) {
            try self.submitActiveCommandBuffer(&.{}, diag);
        }
        self.dev.waitIdleChecked(diag) catch |err| {
            self.markDeviceLost();
            return err;
        };
        for (self.frames[0..self.frames_in_flight]) |*f| {
            f.drainDeferred(self.gpa, &self.dev, &self.mem);
            f.upload.reset(&self.dev, &self.mem, &self.shared_pool);
        }
        self.shared_pool.deinit(.{ .dev = &self.dev, .mem = &self.mem });
        if (self.shared_upload_chunk) |chunk| {
            upload_mod.destroyChunk(&self.dev, &self.mem, chunk);
            self.shared_upload_chunk = null;
            self.shared_arena_id = 0;
            self.markAllDescsDirty();
        }
        self.readback.deinit(&self.dev, &self.mem);
        self.current_vb = .null_handle;
        self.current_vb_offset = 0;
        self.current_ib = .null_handle;
        self.current_ib_offset = 0;
        self.vb_bound = false;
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

        const min_align = @max(
            self.dev.props.limits.optimalBufferCopyOffsetAlignment,
            self.dev.props.limits.minUniformBufferOffsetAlignment,
        );
        const raw_align: u32 = @intCast(@min(min_align, @as(u64, 4096)));
        const alignment: u32 = std.math.ceilPowerOfTwoAssert(u32, @max(@as(u32, 16), raw_align));
        const capacity: u64 = memory_mod.alignUp(@max(min_bytes, upload_arena.default_size), 16);

        const new_chunk = self.shared_pool.take(capacity) orelse
            try upload_mod.createSharedChunk(&self.dev, &self.mem, capacity, diag);
        errdefer upload_mod.destroyChunk(&self.dev, &self.mem, new_chunk);

        const mapped_ptr = new_chunk.alloc.mapped orelse {
            diag.set("vulkan: shared upload arena memory is not mapped");
            return error.Internal;
        };

        if (self.shared_upload_chunk) |old_chunk| {
            try self.currentFrame().upload.retireSharedChunk(self.gpa, old_chunk);
            self.markAllDescsDirty();
        }

        self.shared_upload_chunk = new_chunk;

        out_arena.* = .{
            .struct_size = @sizeOf(abi.UploadArena),
            .arena_id = upload_arena.nextId(&self.shared_arena_id),
            .ptr = mapped_ptr,
            .capacity = new_chunk.capacity,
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
};
