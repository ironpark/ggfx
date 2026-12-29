//! Makes the Vulkan objects of an imported DMA-BUF: the images over the caller's buffer, their
//! dedicated memory, the views that sample them and the semaphores of the producer's fences, all
//! held by one `ExternalBacking`.
//!
//! It needs a device and nothing else of the backend, so that it runs in tests against a mock
//! one. Which image handles show the backing, and when it is used and destroyed, is the
//! backend's and `external_backing.Tracker`'s to say.

const std = @import("std");
const builtin = @import("builtin");
const deps = @import("deps.zig");
const abi = deps.abi;
const errors = deps.errors;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const device_mod = @import("device.zig");
const memory_mod = @import("memory.zig");
const dmabuf_sync = @import("dmabuf_sync.zig");
const ext_mod = @import("external_backing.zig");
const ExternalBacking = ext_mod.ExternalBacking;
const Diag = errors.Diag;
const Error = errors.Error;

pub fn dupFdCloexec(fd: i32) Error!i32 {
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

pub fn closeFd(fd: i32) void {
    if (builtin.os.tag != .linux or fd < 0) return;
    _ = std.os.linux.close(fd);
}

/// Checks whether two Linux FDs refer to the same underlying DMA-BUF inode.
pub fn fdsShareInode(fd_a: i32, fd_b: i32) bool {
    if (fd_a == fd_b) return true;
    if (builtin.os.tag != .linux) return false;
    var st_a: std.os.linux.Statx = undefined;
    var st_b: std.os.linux.Statx = undefined;
    const mask = std.os.linux.STATX{ .INO = true };
    if (std.os.linux.errno(std.os.linux.statx(fd_a, "", std.os.linux.AT.EMPTY_PATH, mask, &st_a)) != .SUCCESS) return false;
    if (std.os.linux.errno(std.os.linux.statx(fd_b, "", std.os.linux.AT.EMPTY_PATH, mask, &st_b)) != .SUCCESS) return false;
    return st_a.dev_major == st_b.dev_major and st_a.dev_minor == st_b.dev_minor and st_a.ino == st_b.ino;
}

/// Returns a sync_file of the writes pending on a DMA-BUF, which the caller owns, or null where
/// there is none to be had: `dmabuf_sync.exportWriteFence`, or a test's stand-in for it.
pub const FenceExporter = *const fn (fd: i32) Error!?i32;

/// What a single-plane RGBA import made, beyond the backing.
pub const RGBAImport = struct {
    vk_format: vk.Format,
    /// The format has no alpha: the view gives 1, and a readback must force it.
    opaque_alpha: bool,
    /// The image has TRANSFER_SRC usage, so it can be read back.
    supports_transfer_src: bool,
};

/// One VkImage of an external backing, and the DMA-BUF object it is bound to.
const ImageDesc = struct {
    format: vk.Format,
    width: u32,
    height: u32,
    usage: vk.Flags,
    modifier: u64,
    /// The memory planes of `modifier` for `format` as the producer laid them out, all in the
    /// DMA-BUF object of the first one's FD.
    planes: []const abi.DMABufPlane,
    /// With MUTABLE_FORMAT_BIT, `view_formats` are the formats of the image's views.
    create_flags: vk.Flags = 0,
    view_formats: []const vk.Format = &.{},
};

pub const Importer = struct {
    dev: *const device_mod.Device,
    export_fence: FenceExporter = dmabuf_sync.exportWriteFence,

    /// Destroys the views, images, unconsumed fences and memory of a backing. The caller knows
    /// the GPU is done with them.
    pub fn destroyResources(self: Importer, b: *const ExternalBacking) void {
        const dev = self.dev;
        for (b.views[0..b.view_count]) |view| {
            if (view != .null_handle) dev.disp.vkDestroyImageView(dev.handle, view, null);
        }
        for (b.imageSlice()) |vk_img| {
            if (vk_img != .null_handle) dev.disp.vkDestroyImage(dev.handle, vk_img, null);
        }
        for (b.acquireSemaphores()) |sem| {
            if (sem != .null_handle) dev.disp.vkDestroySemaphore(dev.handle, sem, null);
        }
        for (b.memories[0..b.mem_count]) |ext_mem| {
            if (ext_mem != .null_handle) dev.disp.vkFreeMemory(dev.handle, ext_mem, null);
        }
    }

    /// Destroys what a failed import gave `b` so far, and leaves `b` with nothing but its token.
    fn undo(self: Importer, b: *ExternalBacking) void {
        self.destroyResources(b);
        b.* = .{ .release_token = b.release_token };
    }

    /// Creates the next image of `b` with the producer's explicit plane layout, and binds it to
    /// the DMA-BUF of `desc.planes[0].fd`, imported as memory dedicated to that image. The
    /// caller keeps its FD. On failure `b` is as it was.
    fn appendImage(self: Importer, b: *ExternalBacking, desc: ImageDesc, diag: *Diag) Error!void {
        const dev = self.dev;
        std.debug.assert(b.image_count < ext_mod.max_planes and b.mem_count < ext_mod.max_planes);
        std.debug.assert(desc.planes.len >= 1 and desc.planes.len <= abi.dmabuf_max_planes);

        // 1. Create the external VkImage.
        const format_list = vk.ImageFormatListCreateInfo{
            .viewFormatCount = @intCast(desc.view_formats.len),
            .pViewFormats = if (desc.view_formats.len > 0) desc.view_formats.ptr else null,
        };
        const ext_mem_ci = vk.ExternalMemoryImageCreateInfo{
            .pNext = if (desc.view_formats.len > 0) &format_list else null,
            .handleTypes = vk.ExternalMemoryHandleType.dma_buf_bit_ext,
        };
        var plane_layouts: [abi.dmabuf_max_planes]vk.SubresourceLayout = @splat(.{});
        for (desc.planes, 0..) |p, idx| {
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
            .drmFormatModifier = desc.modifier,
            .drmFormatModifierPlaneCount = @intCast(desc.planes.len),
            .pPlaneLayouts = &plane_layouts,
        };
        const img_ci = vk.ImageCreateInfo{
            .pNext = @ptrCast(&drm_mod_ci),
            .flags = desc.create_flags,
            .imageType = .@"2d",
            .format = desc.format,
            .extent = .{ .width = desc.width, .height = desc.height, .depth = 1 },
            .mipLevels = 1,
            .arrayLayers = 1,
            .samples = vk.SampleCount.@"1_bit",
            .tiling = .drm_format_modifier_ext,
            .usage = desc.usage,
            .sharingMode = .exclusive,
            .initialLayout = .undefined,
        };

        var vk_img: vk.Image = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateImage(dev.handle, &img_ci, null, &vk_img),
            diag,
            "vkCreateImage(dmabuf)",
        );
        errdefer dev.disp.vkDestroyImage(dev.handle, vk_img, null);

        // 2. Import the DMA-BUF as one dedicated VkDeviceMemory.
        var req: vk.MemoryRequirements = undefined;
        dev.disp.vkGetImageMemoryRequirements(dev.handle, vk_img, &req);

        const fd = desc.planes[0].fd;
        var fd_props = vk.MemoryFdPropertiesKHR{};
        try loader_mod.check(
            dev.disp.vkGetMemoryFdPropertiesKHR.?(dev.handle, vk.ExternalMemoryHandleType.dma_buf_bit_ext, fd, &fd_props),
            diag,
            "vkGetMemoryFdPropertiesKHR(dmabuf)",
        );

        const type_bits = req.memoryTypeBits & fd_props.memoryTypeBits;
        const mem_type = memory_mod.findMemoryType(
            &dev.mem_props,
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
        const dup_fd = try dupFdCloexec(fd);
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
            dev.disp.vkAllocateMemory(dev.handle, &alloc_info, null, &dev_mem),
            diag,
            "vkAllocateMemory(dmabuf)",
        );
        fd_owned_by_vk = true;
        errdefer dev.disp.vkFreeMemory(dev.handle, dev_mem, null);

        // 3. Bind imported memory to VkImage (plane offsets are part of the explicit layout).
        try loader_mod.check(
            dev.disp.vkBindImageMemory(dev.handle, vk_img, dev_mem, 0),
            diag,
            "vkBindImageMemory(dmabuf)",
        );

        b.images[b.image_count] = vk_img;
        b.image_count += 1;
        b.memories[b.mem_count] = dev_mem;
        b.mem_count += 1;
    }

    /// Creates the next sampled view of `b`: of `vk_img` as a whole, or of one plane of it.
    fn appendView(
        self: Importer,
        b: *ExternalBacking,
        vk_img: vk.Image,
        format: vk.Format,
        aspect: vk.Flags,
        components: vk.ComponentMapping,
        diag: *Diag,
    ) Error!void {
        const dev = self.dev;
        std.debug.assert(b.view_count < ext_mod.max_planes);
        const view_ci = vk.ImageViewCreateInfo{
            .image = vk_img,
            .viewType = .@"2d",
            .format = format,
            .components = components,
            .subresourceRange = .{
                .aspectMask = aspect,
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
            "vkCreateImageView(dmabuf)",
        );
        b.views[b.view_count] = view;
        b.view_count += 1;
    }

    /// Makes the sync_file `sync_fd` the next semaphore the first use of `b` waits for
    /// (VK_KHR_external_semaphore_fd, temporary payload). `sync_fd` is taken in any case.
    fn appendAcquireSemaphore(self: Importer, b: *ExternalBacking, sync_fd: i32, diag: *Diag) Error!void {
        const dev = self.dev;
        std.debug.assert(b.acquire_sem_count < ext_mod.max_planes);
        // Vulkan takes ownership of `sync_fd` ONLY if `vkImportSemaphoreFdKHR` succeeds.
        var sync_fd_owned = false;
        defer if (!sync_fd_owned) closeFd(sync_fd);

        var sem: vk.Semaphore = .null_handle;
        const sem_ci = vk.SemaphoreCreateInfo{};
        try loader_mod.check(
            dev.disp.vkCreateSemaphore(dev.handle, &sem_ci, null, &sem),
            diag,
            "vkCreateSemaphore(sync_file)",
        );
        errdefer dev.disp.vkDestroySemaphore(dev.handle, sem, null);
        const import_sem_info = vk.ImportSemaphoreFdInfoKHR{
            .semaphore = sem,
            .flags = vk.SemaphoreImport.temporary_bit,
            .handleType = vk.ExternalSemaphoreHandleType.sync_fd_bit,
            .fd = sync_fd,
        };
        try loader_mod.check(
            dev.disp.vkImportSemaphoreFdKHR.?(dev.handle, &import_sem_info),
            diag,
            "vkImportSemaphoreFdKHR(sync_file)",
        );
        sync_fd_owned = true;
        b.acquire_semaphores[b.acquire_sem_count] = sem;
        b.acquire_sem_count += 1;
    }

    /// Gives `b` the fences its first use waits for: the caller's sync_file, or else those of
    /// the implicit fences of each DMA-BUF object in `buffer_fds`, which Vulkan does not wait
    /// for. Where the implicit fences cannot be had, the producer must have finished writing,
    /// as documented.
    fn importAcquireFences(
        self: Importer,
        b: *ExternalBacking,
        sync_file_fd: i32,
        buffer_fds: []const i32,
        diag: *Diag,
    ) Error!void {
        if (sync_file_fd >= 0) {
            return self.appendAcquireSemaphore(b, try dupFdCloexec(sync_file_fd), diag);
        }
        if (!self.dev.has_external_semaphore_fd) return;
        for (buffer_fds) |fd| {
            const sync_fd = (try self.export_fence(fd)) orelse continue;
            try self.appendAcquireSemaphore(b, sync_fd, diag);
        }
    }

    /// Imports a single-plane RGBA DMA-BUF into `b`, which comes in with nothing but its token:
    /// one image, one dedicated memory, one view and at most one fence. On failure `b` is as it
    /// came in.
    pub fn importRGBA(self: Importer, b: *ExternalBacking, desc: *const abi.DMABufDesc, diag: *Diag) Error!RGBAImport {
        const dev = self.dev;
        if (!dev.supportsDMABufImport()) {
            diag.set("vulkan: DMA-BUF external memory import extensions are not supported");
            return error.Unsupported;
        }

        const mapping = try device_mod.validateDMABufDesc(desc, dev.max_image_size, diag);
        const plane_count: usize = desc.plane_count;
        const modifier = desc.planes[0].modifier;

        if (desc.sync_file_fd >= 0 and !dev.has_external_semaphore_fd) {
            diag.set("vulkan: VK_KHR_external_semaphore_fd is not supported for sync_file import");
            return error.Unsupported;
        }

        // The modifier must be one this device can import for the format (see Device.init), with
        // the plane count it defines and within its size limits.
        const mod_entry = dev.lookupModifierFeatures(desc.fourcc, modifier) orelse {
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

        errdefer self.undo(b);
        try self.appendImage(b, .{
            .format = mapping.vk_format,
            .width = desc.width,
            .height = desc.height,
            .usage = usage,
            .modifier = modifier,
            .planes = desc.planes[0..plane_count],
        }, diag);

        // Sampled VkImageView (force alpha = 1.0 for XRGB8888 / XBGR8888).
        const components: vk.ComponentMapping = if (mapping.opaque_alpha)
            .{ .r = .r, .g = .g, .b = .b, .a = .one }
        else
            .{};
        try self.appendView(b, b.images[0], mapping.vk_format, vk.ImageAspect.color_bit, components, diag);

        // Optional sync_file: the caller's, or else that of the DMA-BUF's implicit fences. All
        // planes are in one DMA-BUF.
        try self.importAcquireFences(b, desc.sync_file_fd, &.{desc.planes[0].fd}, diag);

        return .{
            .vk_format = mapping.vk_format,
            .opaque_alpha = mapping.opaque_alpha,
            .supports_transfer_src = supports_transfer_src,
        };
    }

    /// Imports a DRM_FORMAT_NV12 DMA-BUF into `b`, which comes in with nothing but its token, and
    /// tells which way. Either way `b.views[0]` is an R8 view of the Y plane (`width` x
    /// `height`) and `b.views[1]` an R8G8 view of the CbCr plane (half the size each way):
    ///
    /// - `multi_plane`: one two-plane image over one DMA-BUF object, with one dedicated memory.
    ///   Its planes are sampled through views of their own formats, which MUTABLE_FORMAT_BIT and
    ///   the format list allow.
    /// - `split_linear`: DRM_FORMAT_MOD_LINEAR as two single-plane images, each bound to memory
    ///   of its own that is dedicated to it: the DMA-BUF of its plane, imported once per image.
    ///   So the planes may be in one DMA-BUF object or in two, and no two images share an
    ///   allocation.
    ///
    /// The fences are the caller's sync_file, or else the implicit ones of the buffer: of both
    /// DMA-BUF objects where the planes are in two. On failure `b` is as it came in.
    pub fn importNV12(self: Importer, b: *ExternalBacking, desc: *const abi.DMABufDesc, diag: *Diag) Error!device_mod.Nv12ImportPath {
        const dev = self.dev;
        if (!dev.supportsDMABufNV12Import()) {
            diag.set("vulkan: DRM_FORMAT_NV12 DMA-BUF import is not supported by this device");
            return error.Unsupported;
        }
        try device_mod.validateDMABufNV12Desc(desc, dev.max_image_size, diag);
        const planes = desc.planes[0..desc.plane_count];
        const modifier = planes[0].modifier;

        if (desc.sync_file_fd >= 0 and !dev.has_external_semaphore_fd) {
            diag.set("vulkan: VK_KHR_external_semaphore_fd is not supported for sync_file import");
            return error.Unsupported;
        }

        var same_buffer = true;
        for (planes[1..]) |p| {
            if (!fdsShareInode(planes[0].fd, p.fd)) same_buffer = false;
        }

        const multi_plane = dev.lookupNV12MultiPlaneModifier(modifier);
        const path = device_mod.selectNV12ImportPath(
            modifier,
            multi_plane != null,
            dev.nv12_split_linear_supported,
            same_buffer,
        ) orelse {
            diag.print("vulkan: DMA-BUF modifier 0x{x} is not importable for DRM_FORMAT_NV12", .{modifier});
            return error.Unsupported;
        };
        const plane_formats = &device_mod.nv12_plane_formats;

        errdefer self.undo(b);
        switch (path) {
            .multi_plane => {
                const entry = multi_plane.?;
                if (!same_buffer) {
                    diag.print("vulkan: NV12 DMA-BUF planes in separate buffer objects (disjoint) are not supported with modifier 0x{x}", .{modifier});
                    return error.Unsupported;
                }
                if (entry.plane_count != desc.plane_count) {
                    diag.print("vulkan: DMA-BUF modifier 0x{x} needs {d} planes for DRM_FORMAT_NV12, got {d}", .{
                        modifier,
                        entry.plane_count,
                        desc.plane_count,
                    });
                    return error.InvalidArgument;
                }
                if (desc.width > entry.max_width or desc.height > entry.max_height) {
                    diag.print("vulkan: NV12 DMA-BUF {d}x{d} exceeds {d}x{d} for modifier 0x{x}", .{
                        desc.width,
                        desc.height,
                        entry.max_width,
                        entry.max_height,
                        modifier,
                    });
                    return error.InvalidArgument;
                }
                try self.appendImage(b, .{
                    .format = .g8_b8r8_2plane_420_unorm,
                    .width = desc.width,
                    .height = desc.height,
                    .usage = vk.ImageUsage.sampled_bit,
                    .modifier = modifier,
                    .planes = planes,
                    .create_flags = vk.ImageCreate.mutable_format_bit,
                    .view_formats = plane_formats,
                }, diag);
                try self.appendView(b, b.images[0], plane_formats[0], vk.ImageAspect.plane_0_bit, .{}, diag);
                try self.appendView(b, b.images[0], plane_formats[1], vk.ImageAspect.plane_1_bit, .{}, diag);
            },
            .split_linear => {
                if (desc.plane_count != 2) {
                    diag.print("vulkan: a linear NV12 DMA-BUF has 2 planes, got {d}", .{desc.plane_count});
                    return error.InvalidArgument;
                }
                if (desc.width > dev.nv12_split_linear_max_w or desc.height > dev.nv12_split_linear_max_h) {
                    diag.print("vulkan: NV12 DMA-BUF {d}x{d} exceeds {d}x{d} for modifier 0x{x}", .{
                        desc.width,
                        desc.height,
                        dev.nv12_split_linear_max_w,
                        dev.nv12_split_linear_max_h,
                        modifier,
                    });
                    return error.InvalidArgument;
                }
                try self.appendImage(b, .{
                    .format = plane_formats[0],
                    .width = desc.width,
                    .height = desc.height,
                    .usage = vk.ImageUsage.sampled_bit,
                    .modifier = modifier,
                    .planes = planes[0..1],
                }, diag);
                try self.appendImage(b, .{
                    .format = plane_formats[1],
                    .width = desc.width / 2,
                    .height = desc.height / 2,
                    .usage = vk.ImageUsage.sampled_bit,
                    .modifier = modifier,
                    .planes = planes[1..2],
                }, diag);
                try self.appendView(b, b.images[0], plane_formats[0], vk.ImageAspect.color_bit, .{}, diag);
                try self.appendView(b, b.images[1], plane_formats[1], vk.ImageAspect.color_bit, .{}, diag);
            },
        }

        const buffer_fds = [2]i32{ planes[0].fd, planes[1].fd };
        try self.importAcquireFences(b, desc.sync_file_fd, buffer_fds[0..if (same_buffer) 1 else 2], diag);
        return path;
    }
};
