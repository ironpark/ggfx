const std = @import("std");
const deps = @import("deps.zig");
const abi = deps.abi;
const errors = deps.errors;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const instance_mod = @import("instance.zig");
const device_mod = @import("device.zig");
const renderpass_mod = @import("renderpass.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

pub const SwapchainImage = struct {
    image: vk.Image,
    view: vk.ImageView,
    framebuffer: vk.Framebuffer,
    layout: vk.ImageLayout = .undefined,
};

pub const AcquireResult = enum {
    skipped,
    already_acquired,
    newly_acquired,
};

pub const Surface = struct {
    vk_surface: vk.SurfaceKHR,
    transparent: bool,
    is_wayland: bool,
    window_state: std.atomic.Value(u32) = std.atomic.Value(u32).init(0),

    swapchain: vk.SwapchainKHR = .null_handle,
    format: vk.Format = .undefined,
    extent: vk.Extent2D = .{ .width = 0, .height = 0 },
    images: std.ArrayList(SwapchainImage) = .empty,

    // Acquire semaphores indexed by frame slot (up to 3); render semaphores indexed by swapchain image index.
    acquire_sems: [3]vk.Semaphore = @splat(.null_handle),
    render_sems: std.ArrayList(vk.Semaphore) = .empty,

    acquired_index: ?u32 = null,
    acquired_frame_slot: u32 = 0,
    acquire_wait_pending: bool = false,
    requested_width: u32 = 0,
    requested_height: u32 = 0,
    suboptimal: bool = false,
    needs_recreate: bool = false,
    cleared: bool = false,
    drawn: bool = false,

    pub fn init(
        gpa: Allocator,
        inst: *const instance_mod.Instance,
        dev: *const device_mod.Device,
        desc: *const abi.SurfaceDesc,
        out_caps: *abi.SurfaceCaps,
        diag: *Diag,
    ) Error!*Surface {
        if (!dev.has_swapchain or !inst.has_surface) {
            diag.set("vulkan: surface/swapchain extensions are not available");
            return error.Unsupported;
        }
        const destroy_surface = inst.disp.vkDestroySurfaceKHR orelse {
            diag.set("vulkan: vkDestroySurfaceKHR unavailable");
            return error.Unsupported;
        };
        const get_support = inst.disp.vkGetPhysicalDeviceSurfaceSupportKHR orelse {
            diag.set("vulkan: vkGetPhysicalDeviceSurfaceSupportKHR unavailable");
            return error.Unsupported;
        };

        var vk_surface: vk.SurfaceKHR = .null_handle;
        const kind: abi.SurfaceKind = @fromBackingInt(@intCast(desc.kind));
        switch (kind) {
            .x11 => {
                const create_xlib = inst.disp.vkCreateXlibSurfaceKHR orelse {
                    diag.set("vulkan: VK_KHR_xlib_surface is not available");
                    return error.Unsupported;
                };
                if (!inst.has_xlib_surface) {
                    diag.set("vulkan: VK_KHR_xlib_surface is not enabled");
                    return error.Unsupported;
                }
                if (desc.handle1 == 0 or desc.handle2 == 0) {
                    diag.set("vulkan: X11 surface requires non-zero Display* and Window");
                    return error.InvalidArgument;
                }
                const ci = vk.XlibSurfaceCreateInfoKHR{
                    .dpy = @ptrFromInt(desc.handle1),
                    .window = @intCast(desc.handle2),
                };
                try loader_mod.check(
                    create_xlib(inst.handle, &ci, null, &vk_surface),
                    diag,
                    "vkCreateXlibSurfaceKHR",
                );
            },
            .wayland => {
                const create_wl = inst.disp.vkCreateWaylandSurfaceKHR orelse {
                    diag.set("vulkan: VK_KHR_wayland_surface is not available");
                    return error.Unsupported;
                };
                if (!inst.has_wayland_surface) {
                    diag.set("vulkan: VK_KHR_wayland_surface is not enabled");
                    return error.Unsupported;
                }
                if (desc.handle1 == 0 or desc.handle2 == 0) {
                    diag.set("vulkan: Wayland surface requires non-zero wl_display* and wl_surface*");
                    return error.InvalidArgument;
                }
                const ci = vk.WaylandSurfaceCreateInfoKHR{
                    .display = @ptrFromInt(desc.handle1),
                    .surface = @ptrFromInt(desc.handle2),
                };
                try loader_mod.check(
                    create_wl(inst.handle, &ci, null, &vk_surface),
                    diag,
                    "vkCreateWaylandSurfaceKHR",
                );
            },
            else => {
                diag.print("vulkan: unsupported surface kind {d}", .{desc.kind});
                return error.Unsupported;
            },
        }
        errdefer destroy_surface(inst.handle, vk_surface, null);

        var supported: vk.Bool32 = vk.FALSE;
        try loader_mod.check(
            get_support(dev.phys, dev.graphics_queue_family, vk_surface, &supported),
            diag,
            "vkGetPhysicalDeviceSurfaceSupportKHR",
        );
        if (supported == vk.FALSE) {
            diag.set("vulkan: graphics queue family does not support presentation to this surface");
            return error.Unsupported;
        }

        const transparent = (desc.flags & abi.surface_transparent) != 0;
        const chosen_fmt = try pickSurfaceFormat(gpa, inst, dev, vk_surface, diag);

        // Verify transparent composite alpha support upfront when requested.
        if (transparent) {
            if (inst.disp.vkGetPhysicalDeviceSurfaceCapabilitiesKHR) |get_caps| {
                var scaps: vk.SurfaceCapabilitiesKHR = undefined;
                try loader_mod.check(
                    get_caps(dev.phys, vk_surface, &scaps),
                    diag,
                    "vkGetPhysicalDeviceSurfaceCapabilitiesKHR",
                );
                if ((scaps.supportedCompositeAlpha & vk.CompositeAlphaKHR.pre_multiplied_bit_khr) == 0) {
                    diag.set("vulkan: surface does not support pre-multiplied transparent composite alpha");
                    return error.Unsupported;
                }
            }
        }

        const surf = gpa.create(Surface) catch return error.OutOfMemory;
        errdefer gpa.destroy(surf);
        surf.* = .{
            .vk_surface = vk_surface,
            .transparent = transparent,
            .is_wayland = (kind == .wayland),
            .format = chosen_fmt,
        };

        // Pre-create per-frame acquire semaphores.
        var created_sems: usize = 0;
        errdefer {
            for (surf.acquire_sems[0..created_sems]) |sem| {
                if (sem != .null_handle) dev.disp.vkDestroySemaphore(dev.handle, sem, null);
            }
        }
        const sem_ci = vk.SemaphoreCreateInfo{};
        for (&surf.acquire_sems) |*sem| {
            try loader_mod.check(
                dev.disp.vkCreateSemaphore(dev.handle, &sem_ci, null, sem),
                diag,
                "vkCreateSemaphore(acquire)",
            );
            created_sems += 1;
        }

        out_caps.* = .{
            .struct_size = @sizeOf(abi.SurfaceCaps),
            .flags = 0, // No FLIPS_Y, no Readable, no Kept, no Damage.
            .native_format = if (chosen_fmt == .b8g8r8a8_unorm)
                @backingInt(abi.NativeFormat.bgra8)
            else
                @backingInt(abi.NativeFormat.rgba8),
            .reserved = 0,
        };

        return surf;
    }

    pub fn isHidden(self: *const Surface) bool {
        return (self.window_state.load(.acquire) & abi.window_hidden) != 0;
    }

    pub fn ensureSwapchain(
        self: *Surface,
        gpa: Allocator,
        inst: *const instance_mod.Instance,
        dev: *const device_mod.Device,
        rp_cache: *renderpass_mod.RenderPassCache,
        width: u32,
        height: u32,
        deferred_sems: ?*std.ArrayList(vk.Semaphore),
        diag: *Diag,
    ) Error!bool {
        self.requested_width = width;
        self.requested_height = height;

        if (width == 0 or height == 0) return false;
        if (self.swapchain != .null_handle and
            !self.needs_recreate and
            !self.suboptimal and
            self.extent.width == width and
            self.extent.height == height)
        {
            return true;
        }

        const get_caps = inst.disp.vkGetPhysicalDeviceSurfaceCapabilitiesKHR orelse return error.Unsupported;
        const create_sc = dev.disp.vkCreateSwapchainKHR orelse return error.Unsupported;
        const destroy_sc = dev.disp.vkDestroySwapchainKHR orelse return error.Unsupported;
        const get_sc_images = dev.disp.vkGetSwapchainImagesKHR orelse return error.Unsupported;

        var scaps: vk.SurfaceCapabilitiesKHR = undefined;
        try loader_mod.check(
            get_caps(dev.phys, self.vk_surface, &scaps),
            diag,
            "vkGetPhysicalDeviceSurfaceCapabilitiesKHR",
        );

        // Wayland reports currentExtent = 0xFFFFFFFF; clamp requested dimensions to min..max.
        const extent: vk.Extent2D = if (scaps.currentExtent.width != 0xFFFF_FFFF and scaps.currentExtent.height != 0xFFFF_FFFF)
            scaps.currentExtent
        else
            .{
                .width = std.math.clamp(width, scaps.minImageExtent.width, scaps.maxImageExtent.width),
                .height = std.math.clamp(height, scaps.minImageExtent.height, scaps.maxImageExtent.height),
            };
        if (extent.width == 0 or extent.height == 0) {
            return false;
        }

        const fmt = try pickSurfaceFormat(gpa, inst, dev, self.vk_surface, diag);
        const present_mode = pickPresentMode(gpa, inst, dev, self.vk_surface, self.is_wayland);

        var min_img_count = @max(scaps.minImageCount, if (present_mode == .mailbox_khr) @as(u32, 3) else @as(u32, 2));
        if (scaps.maxImageCount > 0) {
            min_img_count = @min(min_img_count, scaps.maxImageCount);
        }

        const composite_alpha: vk.Flags = if (self.transparent) blk: {
            if ((scaps.supportedCompositeAlpha & vk.CompositeAlphaKHR.pre_multiplied_bit_khr) == 0) {
                diag.set("vulkan: PRE_MULTIPLIED composite alpha unsupported for transparent surface");
                return error.Unsupported;
            }
            break :blk vk.CompositeAlphaKHR.pre_multiplied_bit_khr;
        } else if ((scaps.supportedCompositeAlpha & vk.CompositeAlphaKHR.opaque_bit_khr) != 0)
            vk.CompositeAlphaKHR.opaque_bit_khr
        else if ((scaps.supportedCompositeAlpha & vk.CompositeAlphaKHR.inherit_bit_khr) != 0)
            vk.CompositeAlphaKHR.inherit_bit_khr
        else
            vk.CompositeAlphaKHR.opaque_bit_khr;

        const pre_transform: vk.Flags = if ((scaps.supportedTransforms & vk.SurfaceTransformKHR.identity_bit_khr) != 0)
            vk.SurfaceTransformKHR.identity_bit_khr
        else
            scaps.currentTransform;

        if (deferred_sems) |ds| {
            if (self.render_sems.items.len > 0) {
                ds.ensureUnusedCapacity(gpa, self.render_sems.items.len) catch return error.OutOfMemory;
            }
        }

        const old_sc = self.swapchain;
        if (old_sc != .null_handle or self.acquire_wait_pending) {
            try dev.waitIdleChecked(diag);
        }
        // Per Vulkan VUID-01286, an acquire semaphore signaled by a prior unconsumed
        // vkAcquireNextImageKHR must be recreated in an unsignaled state before reuse.
        if (self.acquire_wait_pending) {
            try self.recreateAcquireSemaphore(dev, diag);
        }

        const sc_ci = vk.SwapchainCreateInfoKHR{
            .surface = self.vk_surface,
            .minImageCount = min_img_count,
            .imageFormat = fmt,
            .imageColorSpace = .srgb_nonlinear_khr,
            .imageExtent = extent,
            .imageArrayLayers = 1,
            .imageUsage = vk.ImageUsage.color_attachment_bit,
            .imageSharingMode = .exclusive,
            .preTransform = pre_transform,
            .compositeAlpha = composite_alpha,
            .presentMode = present_mode,
            .clipped = vk.TRUE,
            .oldSwapchain = old_sc,
        };

        // Per Vulkan VUID-01285, passing `old_sc` to vkCreateSwapchainKHR retires it
        // unconditionally whether creation succeeds or fails. Detach it and its child
        // resources from active state immediately so a retired handle is never re-acquired
        // or passed as oldSwapchain a second time.
        var old_images = self.images;
        self.images = .empty;
        var old_render_sems = self.render_sems;
        self.render_sems = .empty;
        self.swapchain = .null_handle;
        self.extent = .{ .width = 0, .height = 0 };
        self.needs_recreate = true;
        self.suboptimal = false;
        self.acquired_index = null;
        self.acquire_wait_pending = false;
        self.cleared = false;
        self.drawn = false;

        var new_sc: vk.SwapchainKHR = .null_handle;
        {
            // Destroy old views/framebuffers and retired old_sc exactly once whether
            // vkCreateSwapchainKHR succeeds or fails. When `deferred_sems` is provided,
            // move `old_render_sems` to deferred destruction instead of destroying them
            // immediately.
            defer {
                if (deferred_sems) |ds| {
                    destroySwapchainImages(gpa, dev, &old_images);
                    ds.appendSliceAssumeCapacity(old_render_sems.items);
                    old_render_sems.deinit(gpa);
                    old_render_sems = .empty;
                } else {
                    destroySwapchainResourceLists(gpa, dev, &old_images, &old_render_sems);
                }
                if (old_sc != .null_handle) {
                    destroy_sc(dev.handle, old_sc, null);
                }
            }
            try loader_mod.check(
                create_sc(dev.handle, &sc_ci, null, &new_sc),
                diag,
                "vkCreateSwapchainKHR",
            );
        }

        // Unified single-ownership staging errdefer: destroys all partially staged resources
        // and `new_sc` exactly once if any subsequent query/allocation/creation fails.
        var staged_images: std.ArrayList(SwapchainImage) = .empty;
        var staged_sems: std.ArrayList(vk.Semaphore) = .empty;
        errdefer {
            destroySwapchainResourceLists(gpa, dev, &staged_images, &staged_sems);
            if (new_sc != .null_handle) {
                destroy_sc(dev.handle, new_sc, null);
            }
        }

        var img_count: u32 = 0;
        try loader_mod.check(
            get_sc_images(dev.handle, new_sc, &img_count, null),
            diag,
            "vkGetSwapchainImagesKHR(count)",
        );

        staged_images.ensureTotalCapacity(gpa, img_count) catch return error.OutOfMemory;
        staged_sems.ensureTotalCapacity(gpa, img_count) catch return error.OutOfMemory;

        const raw_imgs = gpa.alloc(vk.Image, img_count) catch return error.OutOfMemory;
        defer gpa.free(raw_imgs);
        if (img_count > 0) {
            try loader_mod.check(
                get_sc_images(dev.handle, new_sc, &img_count, raw_imgs.ptr),
                diag,
                "vkGetSwapchainImagesKHR",
            );
        }
        const actual_count: usize = @min(@as(usize, img_count), raw_imgs.len);

        const compat_rp = try rp_cache.getOrCreate(gpa, dev, .{
            .format = fmt,
            .load_op = .load,
        }, diag);

        const sem_ci = vk.SemaphoreCreateInfo{};
        for (raw_imgs[0..actual_count]) |vk_img| {
            const view_ci = vk.ImageViewCreateInfo{
                .image = vk_img,
                .viewType = .@"2d",
                .format = fmt,
                .components = .{}, // Identity swizzle required for framebuffer attachments.
                .subresourceRange = .{
                    .aspectMask = vk.ImageAspect.color_bit,
                    .baseMipLevel = 0,
                    .levelCount = 1,
                    .baseArrayLayer = 0,
                    .layerCount = 1,
                },
            };
            var view: vk.ImageView = .null_handle;
            try loader_mod.check(
                dev.disp.vkCreateImageView(dev.handle, &view_ci, null, &view),
                diag,
                "vkCreateImageView(swapchain)",
            );
            staged_images.appendAssumeCapacity(.{
                .image = vk_img,
                .view = view,
                .framebuffer = .null_handle,
                .layout = .undefined,
            });

            const fb = try renderpass_mod.createFramebuffer(dev, compat_rp, view, .null_handle, extent.width, extent.height, diag);
            staged_images.items[staged_images.items.len - 1].framebuffer = fb;

            var rsem: vk.Semaphore = .null_handle;
            try loader_mod.check(
                dev.disp.vkCreateSemaphore(dev.handle, &sem_ci, null, &rsem),
                diag,
                "vkCreateSemaphore(render_finished)",
            );
            staged_sems.appendAssumeCapacity(rsem);
        }

        // Atomically publish the fully constructed swapchain and staged resources.
        self.swapchain = new_sc;
        self.images = staged_images;
        self.render_sems = staged_sems;
        self.format = fmt;
        self.extent = extent;
        self.needs_recreate = false;
        self.suboptimal = false;
        return true;
    }

    /// Lazily acquires the next swapchain image for drawing. Returns `.skipped` when hidden,
    /// zero-extent, or acquire times out / is not ready; `.already_acquired` when an image
    /// was already acquired; `.newly_acquired` when `vkAcquireNextImageKHR` succeeds.
    pub fn acquireNextImage(
        self: *Surface,
        gpa: Allocator,
        inst: *const instance_mod.Instance,
        dev: *const device_mod.Device,
        rp_cache: *renderpass_mod.RenderPassCache,
        frame_slot: u32,
        deferred_sems: ?*std.ArrayList(vk.Semaphore),
        diag: *Diag,
    ) Error!AcquireResult {
        if (self.isHidden()) return .skipped;
        if (self.acquired_index != null) return .already_acquired;

        const w = if (self.requested_width > 0) self.requested_width else self.extent.width;
        const h = if (self.requested_height > 0) self.requested_height else self.extent.height;
        if (self.swapchain == .null_handle or self.needs_recreate or self.suboptimal) {
            const ok = try self.ensureSwapchain(gpa, inst, dev, rp_cache, w, h, deferred_sems, diag);
            if (!ok) return .skipped;
        }

        const acquire_fn = dev.disp.vkAcquireNextImageKHR orelse return error.Unsupported;
        const acquire_timeout_ns: u64 = 50 * std.time.ns_per_ms;

        var attempt: u32 = 0;
        while (attempt < 2) : (attempt += 1) {
            const sem = self.acquire_sems[frame_slot];
            var img_idx: u32 = 0;
            const res = acquire_fn(dev.handle, self.swapchain, acquire_timeout_ns, sem, .null_handle, &img_idx);
            switch (res) {
                .success => {
                    self.acquired_index = img_idx;
                    self.acquired_frame_slot = frame_slot;
                    self.acquire_wait_pending = true;
                    return .newly_acquired;
                },
                .suboptimal_khr => {
                    self.acquired_index = img_idx;
                    self.acquired_frame_slot = frame_slot;
                    self.acquire_wait_pending = true;
                    self.suboptimal = true;
                    return .newly_acquired;
                },
                .timeout, .not_ready => {
                    // Per Vulkan VUID-07783, sem is not signaled on timeout/not_ready.
                    // Leave acquired_index and acquire_wait_pending untouched and skip drawing.
                    return .skipped;
                },
                .error_out_of_date_khr => {
                    if (attempt == 0) {
                        self.needs_recreate = true;
                        const ok = try self.ensureSwapchain(gpa, inst, dev, rp_cache, w, h, deferred_sems, diag);
                        if (!ok) return .skipped;
                        continue;
                    }
                    diag.set("vulkan: swapchain out of date after recreate retry");
                    return error.SurfaceLost;
                },
                else => {
                    try loader_mod.check(res, diag, "vkAcquireNextImageKHR");
                    unreachable;
                },
            }
        }
        return error.SurfaceLost;
    }

    pub fn currentSwapchainImage(self: *Surface) ?*SwapchainImage {
        const idx = self.acquired_index orelse return null;
        if (idx >= self.images.items.len) return null;
        return &self.images.items[idx];
    }

    pub fn currentAcquireSemaphore(self: *const Surface) vk.Semaphore {
        return self.acquire_sems[self.acquired_frame_slot];
    }

    pub fn currentRenderSemaphore(self: *const Surface) vk.Semaphore {
        const idx = self.acquired_index orelse return .null_handle;
        if (idx >= self.render_sems.items.len) return .null_handle;
        return self.render_sems.items[idx];
    }

    /// Recreates the signaled acquire semaphore for `acquired_frame_slot` in an unsignaled
    /// state (Vulkan VUID-01286). Caller MUST ensure the device is idle first.
    fn recreateAcquireSemaphore(self: *Surface, dev: *const device_mod.Device, diag: *Diag) Error!void {
        const slot = self.acquired_frame_slot;
        if (self.acquire_sems[slot] != .null_handle) {
            dev.disp.vkDestroySemaphore(dev.handle, self.acquire_sems[slot], null);
            self.acquire_sems[slot] = .null_handle;
        }
        const sem_ci = vk.SemaphoreCreateInfo{};
        try loader_mod.check(
            dev.disp.vkCreateSemaphore(dev.handle, &sem_ci, null, &self.acquire_sems[slot]),
            diag,
            "vkCreateSemaphore(acquire_recreate)",
        );
        self.acquire_wait_pending = false;
    }

    /// Discards an acquired-but-unpresented swapchain image cleanly:
    /// if the acquire semaphore was never consumed by a queue submit, waits for device idle
    /// and recreates that semaphore in an unsignaled state; always marks the swapchain for
    /// recreation so acquired image slots are never exhausted.
    pub fn discardAcquired(self: *Surface, dev: *const device_mod.Device, diag: *Diag) Error!void {
        self.needs_recreate = true;
        if (self.acquire_wait_pending) {
            try dev.waitIdleChecked(diag);
            try self.recreateAcquireSemaphore(dev, diag);
        }
        self.acquired_index = null;
        self.drawn = false;
        self.cleared = false;
    }

    fn destroySwapchainImages(
        gpa: Allocator,
        dev: *const device_mod.Device,
        images: *std.ArrayList(SwapchainImage),
    ) void {
        for (images.items) |img| {
            if (img.framebuffer != .null_handle) dev.disp.vkDestroyFramebuffer(dev.handle, img.framebuffer, null);
            if (img.view != .null_handle) dev.disp.vkDestroyImageView(dev.handle, img.view, null);
        }
        images.deinit(gpa);
        images.* = .empty;
    }

    fn destroySwapchainResourceLists(
        gpa: Allocator,
        dev: *const device_mod.Device,
        images: *std.ArrayList(SwapchainImage),
        render_sems: *std.ArrayList(vk.Semaphore),
    ) void {
        destroySwapchainImages(gpa, dev, images);

        for (render_sems.items) |sem| {
            if (sem != .null_handle) dev.disp.vkDestroySemaphore(dev.handle, sem, null);
        }
        render_sems.deinit(gpa);
        render_sems.* = .empty;
    }

    pub fn deinit(self: *Surface, gpa: Allocator, inst: *const instance_mod.Instance, dev: *const device_mod.Device) void {
        destroySwapchainResourceLists(gpa, dev, &self.images, &self.render_sems);

        if (self.swapchain != .null_handle) {
            if (dev.disp.vkDestroySwapchainKHR) |destroy_sc| {
                destroy_sc(dev.handle, self.swapchain, null);
            }
            self.swapchain = .null_handle;
        }
        for (&self.acquire_sems) |*sem| {
            if (sem.* != .null_handle) {
                dev.disp.vkDestroySemaphore(dev.handle, sem.*, null);
                sem.* = .null_handle;
            }
        }
        if (self.vk_surface != .null_handle) {
            if (inst.disp.vkDestroySurfaceKHR) |destroy_surf| {
                destroy_surf(inst.handle, self.vk_surface, null);
            }
            self.vk_surface = .null_handle;
        }
        gpa.destroy(self);
    }
};

fn pickPresentMode(
    gpa: Allocator,
    inst: *const instance_mod.Instance,
    dev: *const device_mod.Device,
    vk_surface: vk.SurfaceKHR,
    is_wayland: bool,
) vk.PresentModeKHR {
    if (!is_wayland) return .fifo_khr;
    const get_modes = inst.disp.vkGetPhysicalDeviceSurfacePresentModesKHR orelse return .fifo_khr;
    var count: u32 = 0;
    if (get_modes(dev.phys, vk_surface, &count, null) != .success or count == 0) {
        return .fifo_khr;
    }
    const modes = gpa.alloc(vk.PresentModeKHR, count) catch return .fifo_khr;
    defer gpa.free(modes);
    if (get_modes(dev.phys, vk_surface, &count, modes.ptr) != .success) {
        return .fifo_khr;
    }
    for (modes[0..count]) |mode| {
        if (mode == .mailbox_khr) return .mailbox_khr;
    }
    return .fifo_khr;
}

fn pickSurfaceFormat(
    gpa: Allocator,
    inst: *const instance_mod.Instance,
    dev: *const device_mod.Device,
    vk_surface: vk.SurfaceKHR,
    diag: *Diag,
) Error!vk.Format {
    const get_fmts = inst.disp.vkGetPhysicalDeviceSurfaceFormatsKHR orelse return error.Unsupported;
    var count: u32 = 0;
    try loader_mod.check(
        get_fmts(dev.phys, vk_surface, &count, null),
        diag,
        "vkGetPhysicalDeviceSurfaceFormatsKHR(count)",
    );
    if (count == 0) {
        diag.set("vulkan: surface reports 0 supported formats");
        return error.Unsupported;
    }
    const fmts = gpa.alloc(vk.SurfaceFormatKHR, count) catch return error.OutOfMemory;
    defer gpa.free(fmts);
    try loader_mod.check(
        get_fmts(dev.phys, vk_surface, &count, fmts.ptr),
        diag,
        "vkGetPhysicalDeviceSurfaceFormatsKHR",
    );

    // Prefer B8G8R8A8_UNORM + SRGB_NONLINEAR, fallback R8G8B8A8_UNORM + SRGB_NONLINEAR.
    var has_rgba = false;
    for (fmts[0..count]) |sf| {
        if (sf.format == .undefined) {
            return .b8g8r8a8_unorm;
        }
        if (sf.colorSpace == .srgb_nonlinear_khr) {
            if (sf.format == .b8g8r8a8_unorm) return .b8g8r8a8_unorm;
            if (sf.format == .r8g8b8a8_unorm) has_rgba = true;
        }
    }
    if (has_rgba) return .r8g8b8a8_unorm;

    diag.set("vulkan: surface supports neither B8G8R8A8_UNORM nor R8G8B8A8_UNORM with SRGB_NONLINEAR");
    return error.Unsupported;
}
