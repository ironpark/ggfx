const std = @import("std");
const deps = @import("deps.zig");
const abi = deps.abi;
const errors = deps.errors;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const instance_mod = @import("instance.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

const ext_swapchain = "VK_KHR_swapchain";
const ext_external_memory_fd = "VK_KHR_external_memory_fd";
const ext_external_memory_dma_buf = "VK_EXT_external_memory_dma_buf";
const ext_image_drm_format_modifier = "VK_EXT_image_drm_format_modifier";
const ext_external_semaphore_fd = "VK_KHR_external_semaphore_fd";
const ext_queue_family_foreign = "VK_EXT_queue_family_foreign";
const ext_physical_device_drm = "VK_EXT_physical_device_drm";

// VK_EXT_image_drm_format_modifier needs VK_KHR_image_format_list on Vulkan 1.1. Its other
// prerequisites, and those of the external memory and semaphore extensions, are core in 1.1,
// so DMA-BUF import is only offered on Vulkan 1.1 or later.
const ext_image_format_list = "VK_KHR_image_format_list";

pub const FourCCMapping = struct {
    vk_format: vk.Format,
    opaque_alpha: bool,
};

/// Maps a supported Linux DRM FourCC code to its Vulkan format and alpha swizzle rule.
/// DRM FourCC codes are little-endian packed 32-bit pixels (e.g. ARGB8888 has memory bytes B,G,R,A
/// which corresponds to VK_FORMAT_B8G8R8A8_UNORM; XRGB/XBGR force alpha to 1.0 in the ImageView).
pub fn mapFourCC(fourcc: u32) ?FourCCMapping {
    return switch (fourcc) {
        abi.drm_format_argb8888 => .{ .vk_format = .b8g8r8a8_unorm, .opaque_alpha = false },
        abi.drm_format_xrgb8888 => .{ .vk_format = .b8g8r8a8_unorm, .opaque_alpha = true },
        abi.drm_format_abgr8888 => .{ .vk_format = .r8g8b8a8_unorm, .opaque_alpha = false },
        abi.drm_format_xbgr8888 => .{ .vk_format = .r8g8b8a8_unorm, .opaque_alpha = true },
        else => null,
    };
}

pub const supported_drm_fourccs = [_]u32{
    abi.drm_format_argb8888,
    abi.drm_format_xrgb8888,
    abi.drm_format_abgr8888,
    abi.drm_format_xbgr8888,
};

/// A (fourcc, modifier) pair this device can import as a DMA-BUF and sample, as confirmed by
/// vkGetPhysicalDeviceImageFormatProperties2 with the DMA-BUF handle type.
pub const DrmModifierEntry = struct {
    fourcc: u32,
    modifier: u64,
    plane_count: u32,
    /// Largest importable size with SAMPLED usage.
    max_width: u32,
    max_height: u32,
    /// Largest importable size with SAMPLED|TRANSFER_SRC usage (needed for readback); 0 when the
    /// pair cannot be imported with TRANSFER_SRC at all.
    transfer_max_width: u32,
    transfer_max_height: u32,

    /// Whether an import of `width`x`height` can also have TRANSFER_SRC usage.
    pub fn supportsTransferSrc(self: DrmModifierEntry, width: u32, height: u32) bool {
        return width <= self.transfer_max_width and height <= self.transfer_max_height;
    }
};

/// DRM_FORMAT_MOD_LINEAR.
pub const drm_format_mod_linear: u64 = 0;

/// The formats of the two planes of NV12: what the view of each plane has, and what the image of
/// each plane has where the planes are imported as two images.
pub const nv12_plane_formats = [2]vk.Format{ .r8_unorm, .r8g8_unorm };

/// A modifier with which this device imports a DRM_FORMAT_NV12 DMA-BUF as one two-plane image
/// (VK_FORMAT_G8_B8R8_2PLANE_420_UNORM) whose planes are sampled through an R8 and an R8G8 view.
pub const Nv12ModifierEntry = struct {
    modifier: u64,
    /// Memory planes the modifier defines for the format: 2 or more.
    plane_count: u32,
    /// Largest importable luma size with SAMPLED usage.
    max_width: u32,
    max_height: u32,
};

/// How a DRM_FORMAT_NV12 DMA-BUF is imported.
pub const Nv12ImportPath = enum {
    /// One two-plane VkImage over one DMA-BUF object.
    multi_plane,
    /// DRM_FORMAT_MOD_LINEAR only: an R8 VkImage of the Y plane and an R8G8 VkImage of the CbCr
    /// plane, each with dedicated memory of its own, over one DMA-BUF object or two.
    split_linear,
};

/// Chooses how to import an NV12 buffer of `modifier`, or null where the device has no way.
/// `multi_plane` tells whether the device imports the modifier as one image, `split_linear`
/// whether it imports linear R8 and R8G8 images, and `same_buffer` whether all planes are in one
/// DMA-BUF object. One image is preferred; a linear buffer is split where the device has no
/// linear two-plane import or the planes are in separate objects, which one image cannot be
/// bound to. `multi_plane` with `same_buffer` false is for the caller to refuse.
pub fn selectNV12ImportPath(modifier: u64, multi_plane: bool, split_linear: bool, same_buffer: bool) ?Nv12ImportPath {
    if (modifier == drm_format_mod_linear and split_linear and (!multi_plane or !same_buffer)) return .split_linear;
    if (multi_plane) return .multi_plane;
    return null;
}

/// The modifiers NV12 can be imported with through the 2-plane descriptor contract: those of
/// `multi_plane` requiring exactly 2 memory planes, each once, and DRM_FORMAT_MOD_LINEAR where
/// `split_linear` and not among them. Multi-plane modifiers that require auxiliary compression
/// planes (3 or 4 planes) are omitted because the Go DMA-BUF NV12 descriptor only carries 2 planes.
/// The caller owns the result.
pub fn buildNV12Modifiers(gpa: Allocator, multi_plane: []const Nv12ModifierEntry, split_linear: bool) Error![]u64 {
    var list: std.ArrayList(u64) = .empty;
    errdefer list.deinit(gpa);
    list.ensureTotalCapacity(gpa, multi_plane.len + 1) catch return error.OutOfMemory;
    for (multi_plane) |entry| {
        if (entry.plane_count != 2) continue;
        if (std.mem.indexOfScalar(u64, list.items, entry.modifier) == null) list.appendAssumeCapacity(entry.modifier);
    }
    if (split_linear and std.mem.indexOfScalar(u64, list.items, drm_format_mod_linear) == null) {
        list.appendAssumeCapacity(drm_format_mod_linear);
    }
    return list.toOwnedSlice(gpa) catch return error.OutOfMemory;
}

/// The size limits of the split import: the luma size both an R8 image of it and an R8G8 image of
/// half of it fit.
pub fn nv12SplitLinearMax(r8_max: u32, r8g8_max: u32) u32 {
    return @min(r8_max, std.math.mul(u32, r8g8_max, 2) catch std.math.maxInt(u32));
}

/// Whether the device can import a sync_file as a binary semaphore payload.
fn canImportSyncFd(
    get_props: ?vk.PFN_vkGetPhysicalDeviceExternalSemaphoreProperties,
    phys: vk.PhysicalDevice,
) bool {
    const get = get_props orelse return false;
    const info = vk.PhysicalDeviceExternalSemaphoreInfo{
        .handleType = vk.ExternalSemaphoreHandleType.sync_fd_bit,
    };
    var props = vk.ExternalSemaphoreProperties{};
    get(phys, &info, &props);
    return (props.externalSemaphoreFeatures & vk.ExternalSemaphoreFeature.importable_bit) != 0;
}

/// Returns the image format limits for importing a DMA-BUF of `format` with `modifier` and
/// `usage`, or null when that combination cannot be imported.
///
/// `create_flags` are the VkImageCreateFlags of the image. With MUTABLE_FORMAT_BIT `view_formats`
/// lists the formats of its views, as an image with a modifier must tell them; without it
/// `view_formats` is empty.
fn queryDMABufImport(
    get_props: vk.PFN_vkGetPhysicalDeviceImageFormatProperties2,
    phys: vk.PhysicalDevice,
    format: vk.Format,
    modifier: u64,
    usage: vk.Flags,
    create_flags: vk.Flags,
    view_formats: []const vk.Format,
) ?vk.ImageFormatProperties {
    const format_list = vk.ImageFormatListCreateInfo{
        .viewFormatCount = @intCast(view_formats.len),
        .pViewFormats = if (view_formats.len > 0) view_formats.ptr else null,
    };
    const mod_info = vk.PhysicalDeviceImageDrmFormatModifierInfoEXT{
        .pNext = if (view_formats.len > 0) &format_list else null,
        .drmFormatModifier = modifier,
        .sharingMode = .exclusive,
    };
    const ext_info = vk.PhysicalDeviceExternalImageFormatInfo{
        .pNext = &mod_info,
        .handleType = vk.ExternalMemoryHandleType.dma_buf_bit_ext,
    };
    const info = vk.PhysicalDeviceImageFormatInfo2{
        .pNext = &ext_info,
        .format = format,
        .type = .@"2d",
        .tiling = .drm_format_modifier_ext,
        .usage = usage,
        .flags = create_flags,
    };
    var ext_props = vk.ExternalImageFormatProperties{};
    var props = vk.ImageFormatProperties2{ .pNext = &ext_props };
    if (get_props(phys, &info, &props) != .success) return null;
    if ((ext_props.externalMemoryProperties.externalMemoryFeatures & vk.ExternalMemoryFeature.importable_bit) == 0) return null;
    return props.imageFormatProperties;
}

/// Validates a `GgfxDMABufDesc` strictly before issuing any OS/Vulkan calls.
pub fn validateDMABufDesc(desc: *const abi.DMABufDesc, max_image_size: u32, diag: *Diag) Error!FourCCMapping {
    if (desc.struct_size != @sizeOf(abi.DMABufDesc)) {
        diag.print("vulkan: DMABufDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.DMABufDesc),
        });
        return error.InvalidArgument;
    }
    if (desc.width == 0 or desc.height == 0 or desc.width > max_image_size or desc.height > max_image_size) {
        diag.print("vulkan: invalid DMA-BUF dimensions {d}x{d} (max={d})", .{
            desc.width,
            desc.height,
            max_image_size,
        });
        return error.InvalidArgument;
    }
    if (desc.plane_count == 0 or desc.plane_count > abi.dmabuf_max_planes) {
        diag.print("vulkan: invalid DMA-BUF plane_count {d} (must be 1..{d})", .{
            desc.plane_count,
            abi.dmabuf_max_planes,
        });
        return error.InvalidArgument;
    }
    if (desc.sync_file_fd < -1) {
        diag.print("vulkan: invalid DMA-BUF sync_file_fd {d}", .{desc.sync_file_fd});
        return error.InvalidArgument;
    }
    if (desc.fourcc == 0) {
        diag.set("vulkan: DMA-BUF fourcc must not be 0");
        return error.InvalidArgument;
    }
    const mapping = mapFourCC(desc.fourcc) orelse {
        diag.print("vulkan: unsupported DMA-BUF fourcc 0x{x:0>8}", .{desc.fourcc});
        return error.Unsupported;
    };

    const modifier = desc.planes[0].modifier;
    if (modifier == abi.drm_format_mod_invalid) {
        // Without an explicit modifier there is no way to tell Vulkan the producer's layout:
        // offsets and strides would be ignored and OPTIMAL tiling may not match the buffer.
        diag.set("vulkan: DMA-BUF import needs an explicit DRM format modifier, not DRM_FORMAT_MOD_INVALID");
        return error.Unsupported;
    }
    const min_row_bytes: u64 = @as(u64, desc.width) * 4;
    for (desc.planes[0..desc.plane_count], 0..) |p, idx| {
        if (p.fd < 0) {
            diag.print("vulkan: DMA-BUF plane {d} has invalid fd {d}", .{ idx, p.fd });
            return error.InvalidArgument;
        }
        if (p.stride == 0) {
            diag.print("vulkan: DMA-BUF plane {d} has zero stride", .{idx});
            return error.InvalidArgument;
        }
        if (idx == 0 and @as(u64, p.stride) < min_row_bytes) {
            diag.print("vulkan: DMA-BUF plane 0 stride {d} < minimum row bytes {d}", .{ p.stride, min_row_bytes });
            return error.InvalidArgument;
        }
        if (p.modifier != modifier) {
            diag.print("vulkan: DMA-BUF plane {d} modifier 0x{x} mismatches plane 0 modifier 0x{x}", .{
                idx,
                p.modifier,
                modifier,
            });
            return error.InvalidArgument;
        }
    }
    return mapping;
}

/// The DRM format modifiers the device lists for `format`, which the caller owns; empty where it
/// lists none.
fn listFormatModifiers(
    gpa: Allocator,
    get_fmt2: vk.PFN_vkGetPhysicalDeviceFormatProperties2,
    phys: vk.PhysicalDevice,
    format: vk.Format,
) Error![]vk.DrmFormatModifierPropertiesEXT {
    var mod_list = vk.DrmFormatModifierPropertiesListEXT{};
    var fmt2 = vk.FormatProperties2{ .pNext = &mod_list };
    get_fmt2(phys, format, &fmt2);
    if (mod_list.drmFormatModifierCount == 0) return &.{};

    const mods = gpa.alloc(vk.DrmFormatModifierPropertiesEXT, mod_list.drmFormatModifierCount) catch return error.OutOfMemory;
    errdefer gpa.free(mods);
    @memset(mods, .{});
    mod_list.pDrmFormatModifierProperties = mods.ptr;
    fmt2 = vk.FormatProperties2{ .pNext = &mod_list };
    get_fmt2(phys, format, &fmt2);
    // The count is that of the entries written, which may be fewer than first told.
    const n = @min(mod_list.drmFormatModifierCount, mods.len);
    if (n == mods.len) return mods;
    if (n == 0) {
        gpa.free(mods);
        return &.{};
    }
    return gpa.realloc(mods, n) catch return error.OutOfMemory;
}

/// The entry of `modifier` among `mods` where an image of it can be sampled.
fn sampledModifier(mods: []const vk.DrmFormatModifierPropertiesEXT, modifier: u64) ?vk.DrmFormatModifierPropertiesEXT {
    for (mods) |mp| {
        if (mp.drmFormatModifier != modifier) continue;
        if ((mp.drmFormatModifierTilingFeatures & vk.FormatFeature.sampled_image_bit) == 0) continue;
        return mp;
    }
    return null;
}

/// What the device imports of DRM_FORMAT_NV12, found once at device creation.
pub const Nv12Support = struct {
    multi_plane: []Nv12ModifierEntry = &.{},
    split_linear: bool = false,
    split_linear_max_w: u32 = 0,
    split_linear_max_h: u32 = 0,
};

/// Finds the two ways of importing NV12 (see `Nv12ImportPath`), each on its own. The caller owns
/// `multi_plane` of the result.
pub fn queryNV12Support(
    gpa: Allocator,
    get_fmt2: vk.PFN_vkGetPhysicalDeviceFormatProperties2,
    get_img_fmt2: vk.PFN_vkGetPhysicalDeviceImageFormatProperties2,
    phys: vk.PhysicalDevice,
) Error!Nv12Support {
    const r8_mods = try listFormatModifiers(gpa, get_fmt2, phys, nv12_plane_formats[0]);
    defer if (r8_mods.len > 0) gpa.free(r8_mods);
    const r8g8_mods = try listFormatModifiers(gpa, get_fmt2, phys, nv12_plane_formats[1]);
    defer if (r8g8_mods.len > 0) gpa.free(r8g8_mods);
    const nv12_mods = try listFormatModifiers(gpa, get_fmt2, phys, .g8_b8r8_2plane_420_unorm);
    defer if (nv12_mods.len > 0) gpa.free(nv12_mods);

    // One two-plane image, whose planes are sampled through views of the plane formats: the
    // views take their format features from those formats with the image's modifier, so both
    // must be sampled with it, and the image must be importable with views of them.
    var multi_plane: std.ArrayList(Nv12ModifierEntry) = .empty;
    errdefer multi_plane.deinit(gpa);
    for (nv12_mods) |mp| {
        if ((mp.drmFormatModifierTilingFeatures & vk.FormatFeature.sampled_image_bit) == 0) continue;
        // NV12 has two planes, so a modifier has at least two memory planes for it.
        if (mp.drmFormatModifierPlaneCount < 2 or mp.drmFormatModifierPlaneCount > abi.dmabuf_max_planes) continue;
        if (sampledModifier(r8_mods, mp.drmFormatModifier) == null) continue;
        if (sampledModifier(r8g8_mods, mp.drmFormatModifier) == null) continue;
        var listed = false;
        for (multi_plane.items) |e| listed = listed or e.modifier == mp.drmFormatModifier;
        if (listed) continue;
        const limits = queryDMABufImport(
            get_img_fmt2,
            phys,
            .g8_b8r8_2plane_420_unorm,
            mp.drmFormatModifier,
            vk.ImageUsage.sampled_bit,
            vk.ImageCreate.mutable_format_bit,
            &nv12_plane_formats,
        ) orelse continue;
        multi_plane.append(gpa, .{
            .modifier = mp.drmFormatModifier,
            .plane_count = mp.drmFormatModifierPlaneCount,
            .max_width = limits.maxExtent.width,
            .max_height = limits.maxExtent.height,
        }) catch return error.OutOfMemory;
    }

    // Two linear single-plane images, one per plane.
    var res: Nv12Support = .{};
    split: {
        const r8 = sampledModifier(r8_mods, drm_format_mod_linear) orelse break :split;
        const r8g8 = sampledModifier(r8g8_mods, drm_format_mod_linear) orelse break :split;
        if (r8.drmFormatModifierPlaneCount != 1 or r8g8.drmFormatModifierPlaneCount != 1) break :split;
        const r8_limits = queryDMABufImport(get_img_fmt2, phys, nv12_plane_formats[0], drm_format_mod_linear, vk.ImageUsage.sampled_bit, 0, &.{}) orelse break :split;
        const r8g8_limits = queryDMABufImport(get_img_fmt2, phys, nv12_plane_formats[1], drm_format_mod_linear, vk.ImageUsage.sampled_bit, 0, &.{}) orelse break :split;
        res.split_linear_max_w = nv12SplitLinearMax(r8_limits.maxExtent.width, r8g8_limits.maxExtent.width);
        res.split_linear_max_h = nv12SplitLinearMax(r8_limits.maxExtent.height, r8g8_limits.maxExtent.height);
        res.split_linear = res.split_linear_max_w >= 2 and res.split_linear_max_h >= 2;
    }

    res.multi_plane = multi_plane.toOwnedSlice(gpa) catch return error.OutOfMemory;
    return res;
}

/// Validates a `GgfxDMABufDesc` of DRM_FORMAT_NV12 strictly before issuing any OS/Vulkan calls:
/// an even size of 2 or more each way, a Y plane and a CbCr plane (and whatever further memory
/// planes the modifier defines, which the caller checks against it), one explicit modifier for
/// all of them, and rows of at least `width` bytes in both planes (the CbCr plane has `width / 2`
/// pairs of bytes a row).
pub fn validateDMABufNV12Desc(desc: *const abi.DMABufDesc, max_image_size: u32, diag: *Diag) Error!void {
    if (desc.struct_size != @sizeOf(abi.DMABufDesc)) {
        diag.print("vulkan: DMABufDesc struct_size mismatch: got {d}, want {d}", .{
            desc.struct_size,
            @sizeOf(abi.DMABufDesc),
        });
        return error.InvalidArgument;
    }
    if (desc.fourcc != abi.drm_format_nv12) {
        diag.print("vulkan: DMA-BUF fourcc 0x{x:0>8} is not DRM_FORMAT_NV12", .{desc.fourcc});
        return error.InvalidArgument;
    }
    if (desc.width < 2 or desc.height < 2 or desc.width > max_image_size or desc.height > max_image_size) {
        diag.print("vulkan: invalid NV12 DMA-BUF dimensions {d}x{d} (each 2..{d})", .{
            desc.width,
            desc.height,
            max_image_size,
        });
        return error.InvalidArgument;
    }
    if ((desc.width & 1) != 0 or (desc.height & 1) != 0) {
        diag.print("vulkan: NV12 DMA-BUF dimensions {d}x{d} must be even", .{ desc.width, desc.height });
        return error.InvalidArgument;
    }
    if (desc.plane_count < 2 or desc.plane_count > abi.dmabuf_max_planes) {
        diag.print("vulkan: invalid NV12 DMA-BUF plane_count {d} (must be 2..{d})", .{
            desc.plane_count,
            abi.dmabuf_max_planes,
        });
        return error.InvalidArgument;
    }
    if (desc.sync_file_fd < -1) {
        diag.print("vulkan: invalid DMA-BUF sync_file_fd {d}", .{desc.sync_file_fd});
        return error.InvalidArgument;
    }
    const modifier = desc.planes[0].modifier;
    if (modifier == abi.drm_format_mod_invalid) {
        diag.set("vulkan: DMA-BUF import needs an explicit DRM format modifier, not DRM_FORMAT_MOD_INVALID");
        return error.Unsupported;
    }
    for (desc.planes[0..desc.plane_count], 0..) |p, idx| {
        if (p.fd < 0) {
            diag.print("vulkan: DMA-BUF plane {d} has invalid fd {d}", .{ idx, p.fd });
            return error.InvalidArgument;
        }
        if (p.stride == 0) {
            diag.print("vulkan: DMA-BUF plane {d} has zero stride", .{idx});
            return error.InvalidArgument;
        }
        if (idx < 2 and p.stride < desc.width) {
            diag.print("vulkan: NV12 DMA-BUF plane {d} stride {d} < minimum row bytes {d}", .{ idx, p.stride, desc.width });
            return error.InvalidArgument;
        }
        if (p.modifier != modifier) {
            diag.print("vulkan: DMA-BUF plane {d} modifier 0x{x} mismatches plane 0 modifier 0x{x}", .{
                idx,
                p.modifier,
                modifier,
            });
            return error.InvalidArgument;
        }
    }
}

const required_a8_features: vk.Flags =
    vk.FormatFeature.sampled_image_bit |
    vk.FormatFeature.color_attachment_bit |
    vk.FormatFeature.color_attachment_blend_bit |
    vk.FormatFeature.transfer_src_bit |
    vk.FormatFeature.transfer_dst_bit;

/// Computes `max_image_size` bounded by 2D texture, framebuffer, and viewport limits
/// (capped at 16384; falls back to 4096 only when every reported limit is 0).
pub fn computeMaxImageSize(limits: *const vk.PhysicalDeviceLimits) u32 {
    const candidates = [_]u32{
        limits.maxImageDimension2D,
        limits.maxFramebufferWidth,
        limits.maxFramebufferHeight,
        limits.maxViewportDimensions[0],
        limits.maxViewportDimensions[1],
    };
    var min_nonzero: u32 = 0;
    for (candidates) |val| {
        if (val == 0) continue;
        min_nonzero = if (min_nonzero == 0) val else @min(min_nonzero, val);
    }
    if (min_nonzero == 0) return 4096;
    return @min(min_nonzero, 16384);
}

fn scoreDeviceType(dev_type: vk.PhysicalDeviceType, low_power: bool) u32 {
    if (low_power) {
        return switch (dev_type) {
            .integrated_gpu => 400,
            .discrete_gpu => 300,
            .virtual_gpu => 200,
            .cpu => 100,
            else => 50,
        };
    }
    return switch (dev_type) {
        .discrete_gpu => 400,
        .integrated_gpu => 300,
        .virtual_gpu => 200,
        .cpu => 100,
        else => 50,
    };
}

fn isBetterPhysicalDevice(
    has_best: bool,
    best_has_swapchain: bool,
    best_score: u32,
    cand_has_swapchain: bool,
    cand_score: u32,
) bool {
    if (!has_best) return true;
    if (cand_has_swapchain != best_has_swapchain) return cand_has_swapchain;
    return cand_score > best_score;
}

fn findGraphicsQueueFamily(
    gpa: Allocator,
    inst: *const instance_mod.Instance,
    phys: vk.PhysicalDevice,
) Error!?u32 {
    var count: u32 = 0;
    inst.disp.vkGetPhysicalDeviceQueueFamilyProperties(phys, &count, null);
    if (count == 0) return null;

    const props = gpa.alloc(vk.QueueFamilyProperties, count) catch return error.OutOfMemory;
    defer gpa.free(props);
    inst.disp.vkGetPhysicalDeviceQueueFamilyProperties(phys, &count, props.ptr);

    for (props[0..count], 0..) |*qf, idx| {
        if (qf.queueCount > 0 and (qf.queueFlags & vk.QueueFlags.graphics_bit) != 0) {
            return @intCast(idx);
        }
    }
    return null;
}

fn enumerateDeviceExtensions(
    gpa: Allocator,
    inst: *const instance_mod.Instance,
    phys: vk.PhysicalDevice,
) Error![]vk.ExtensionProperties {
    var count: u32 = 0;
    if (inst.disp.vkEnumerateDeviceExtensionProperties(phys, null, &count, null) != .success or count == 0) {
        return &.{};
    }
    const exts = gpa.alloc(vk.ExtensionProperties, count) catch return error.OutOfMemory;
    if (inst.disp.vkEnumerateDeviceExtensionProperties(phys, null, &count, exts.ptr) != .success) {
        gpa.free(exts);
        return &.{};
    }
    return exts;
}

fn containsExtension(exts: []const vk.ExtensionProperties, ext_name: []const u8) bool {
    for (exts) |*e| {
        if (std.mem.eql(u8, std.mem.sliceTo(&e.extensionName, 0), ext_name)) return true;
    }
    return false;
}

fn hasDeviceExtension(
    gpa: Allocator,
    inst: *const instance_mod.Instance,
    phys: vk.PhysicalDevice,
    ext_name: []const u8,
) Error!bool {
    const exts = try enumerateDeviceExtensions(gpa, inst, phys);
    defer if (exts.len > 0) gpa.free(exts);
    return containsExtension(exts, ext_name);
}

pub const Device = struct {
    phys: vk.PhysicalDevice,
    handle: vk.Device,
    disp: loader_mod.DeviceDispatch,
    graphics_queue_family: u32,
    graphics_queue: vk.Queue,
    props: vk.PhysicalDeviceProperties,
    mem_props: vk.PhysicalDeviceMemoryProperties,
    has_swapchain: bool,
    supports_a8: bool,
    supports_3d: bool = false,
    unified_memory: bool,
    max_image_size: u32,

    // Optional Linux DMA-BUF / DRM capabilities.
    has_external_memory_fd: bool = false,
    has_external_memory_dma_buf: bool = false,
    has_drm_format_modifier: bool = false,
    has_external_semaphore_fd: bool = false,
    has_queue_family_foreign: bool = false,
    has_physical_device_drm: bool = false,
    drm_has_render: bool = false,
    drm_render_major: i64 = 0,
    drm_render_minor: i64 = 0,
    /// The single-plane RGBA (fourcc, modifier) pairs: what `ggfx_vulkan_drm_info` lists. NV12 is
    /// never among them, so that a caller that knows nothing of NV12 is not told of it.
    drm_modifiers: []DrmModifierEntry = &.{},

    // DRM_FORMAT_NV12 import, of which `ggfx_vulkan_drm_nv12_info` tells. All of it is written
    // at device creation and never after, so any thread may read it.
    /// Modifiers imported as one two-plane image.
    nv12_multi_plane_modifiers: []Nv12ModifierEntry = &.{},
    /// DRM_FORMAT_MOD_LINEAR can be imported as an R8 image and an R8G8 image, up to this luma size.
    nv12_split_linear_supported: bool = false,
    nv12_split_linear_max_w: u32 = 0,
    nv12_split_linear_max_h: u32 = 0,
    /// Every modifier NV12 can be imported with, each once (see `buildNV12Modifiers`).
    nv12_modifiers: []u64 = &.{},

    /// DMA-BUF import needs explicit DRM format modifiers (so the producer's layout can be
    /// described) and VK_EXT_queue_family_foreign (so ownership and layout can be acquired from
    /// the producer without discarding its contents).
    fn hasDMABufImportExtensions(self: *const Device) bool {
        return self.has_external_memory_fd and
            self.has_external_memory_dma_buf and
            self.has_drm_format_modifier and
            self.has_queue_family_foreign and
            self.disp.vkGetMemoryFdPropertiesKHR != null;
    }

    /// Whether single-plane RGBA DMA-BUFs can be imported: the extensions and at least one
    /// (fourcc, modifier) pair the device can import (see `drm_modifiers`).
    pub fn supportsDMABufImport(self: *const Device) bool {
        return self.hasDMABufImportExtensions() and self.drm_modifiers.len > 0;
    }

    /// Whether DRM_FORMAT_NV12 DMA-BUFs can be imported: the extensions and at least one
    /// modifier the device can import them with (see `nv12_modifiers`).
    pub fn supportsDMABufNV12Import(self: *const Device) bool {
        return self.hasDMABufImportExtensions() and self.nv12_modifiers.len > 0;
    }

    pub fn lookupNV12MultiPlaneModifier(self: *const Device, modifier: u64) ?Nv12ModifierEntry {
        for (self.nv12_multi_plane_modifiers) |entry| {
            if (entry.modifier == modifier) return entry;
        }
        return null;
    }

    pub fn lookupModifierFeatures(self: *const Device, fourcc: u32, modifier: u64) ?DrmModifierEntry {
        for (self.drm_modifiers) |entry| {
            if (entry.fourcc == fourcc and entry.modifier == modifier) {
                return entry;
            }
        }
        return null;
    }

    pub fn init(
        gpa: Allocator,
        loader: *const loader_mod.Loader,
        inst: *const instance_mod.Instance,
        opts: *const abi.DeviceOptions,
        caps: *abi.DriverCaps,
        diag: *Diag,
    ) Error!Device {
        var dev_count: u32 = 0;
        try loader_mod.check(
            inst.disp.vkEnumeratePhysicalDevices(inst.handle, &dev_count, null),
            diag,
            "vkEnumeratePhysicalDevices(count)",
        );
        if (dev_count == 0) {
            diag.set("vulkan: no physical devices found");
            return error.BackendUnavailable;
        }

        const phys_devs = gpa.alloc(vk.PhysicalDevice, dev_count) catch return error.OutOfMemory;
        defer gpa.free(phys_devs);
        try loader_mod.check(
            inst.disp.vkEnumeratePhysicalDevices(inst.handle, &dev_count, phys_devs.ptr),
            diag,
            "vkEnumeratePhysicalDevices",
        );

        const low_power = (opts.flags & abi.device_low_power) != 0;

        var best_phys: vk.PhysicalDevice = null;
        var best_qf: u32 = 0;
        var best_score: u32 = 0;
        var best_props: vk.PhysicalDeviceProperties = undefined;
        var best_has_swapchain: bool = false;

        for (phys_devs[0..dev_count]) |phys| {
            const qf = (try findGraphicsQueueFamily(gpa, inst, phys)) orelse continue;
            var props: vk.PhysicalDeviceProperties = undefined;
            inst.disp.vkGetPhysicalDeviceProperties(phys, &props);
            const cand_has_swapchain = try hasDeviceExtension(gpa, inst, phys, ext_swapchain);
            const score = scoreDeviceType(props.deviceType, low_power);
            if (isBetterPhysicalDevice(best_phys != null, best_has_swapchain, best_score, cand_has_swapchain, score)) {
                best_phys = phys;
                best_qf = qf;
                best_score = score;
                best_props = props;
                best_has_swapchain = cand_has_swapchain;
            }
        }

        if (best_phys == null) {
            diag.set("vulkan: no physical device with a graphics queue family");
            return error.BackendUnavailable;
        }

        const has_swapchain = best_has_swapchain;
        const avail_dev_exts = try enumerateDeviceExtensions(gpa, inst, best_phys);
        defer if (avail_dev_exts.len > 0) gpa.free(avail_dev_exts);

        var enabled_exts: [16][*:0]const u8 = undefined;
        var enabled_ext_count: u32 = 0;
        const addExt = struct {
            fn push(buf: *[16][*:0]const u8, count: *u32, name: [*:0]const u8) void {
                // A full buffer would drop an extension while its has_* flag stays true.
                std.debug.assert(count.* < buf.len);
                if (count.* < buf.len) {
                    buf[count.*] = name;
                    count.* += 1;
                }
            }
        }.push;

        if (has_swapchain) {
            addExt(&enabled_exts, &enabled_ext_count, ext_swapchain);
        }

        // The DMA-BUF extensions are only enabled on Vulkan 1.1, where their prerequisites
        // (external memory and semaphores, dedicated allocation, physical device properties2,
        // bind_memory2, get_memory_requirements2, sampler_ycbcr_conversion, maintenance1) are
        // core, so a 1.0 device never gets an extension without its dependencies.
        const is_vk11 = inst.api_version >= vk.API_VERSION_1_1 and best_props.apiVersion >= vk.API_VERSION_1_1;

        const has_ext_mem_fd = is_vk11 and containsExtension(avail_dev_exts, ext_external_memory_fd);
        if (has_ext_mem_fd) addExt(&enabled_exts, &enabled_ext_count, ext_external_memory_fd);

        const has_ext_mem_dmabuf = has_ext_mem_fd and containsExtension(avail_dev_exts, ext_external_memory_dma_buf);
        if (has_ext_mem_dmabuf) addExt(&enabled_exts, &enabled_ext_count, ext_external_memory_dma_buf);

        const can_drm_mod = is_vk11 and containsExtension(avail_dev_exts, ext_image_format_list) and
            containsExtension(avail_dev_exts, ext_image_drm_format_modifier);
        if (can_drm_mod) {
            addExt(&enabled_exts, &enabled_ext_count, ext_image_format_list);
            addExt(&enabled_exts, &enabled_ext_count, ext_image_drm_format_modifier);
        }

        const has_ext_sem_fd = is_vk11 and containsExtension(avail_dev_exts, ext_external_semaphore_fd);
        if (has_ext_sem_fd) addExt(&enabled_exts, &enabled_ext_count, ext_external_semaphore_fd);

        const has_qf_foreign = is_vk11 and containsExtension(avail_dev_exts, ext_queue_family_foreign);
        if (has_qf_foreign) addExt(&enabled_exts, &enabled_ext_count, ext_queue_family_foreign);

        const has_phys_drm = is_vk11 and containsExtension(avail_dev_exts, ext_physical_device_drm);
        if (has_phys_drm) addExt(&enabled_exts, &enabled_ext_count, ext_physical_device_drm);

        const queue_priority: f32 = 1.0;
        const queue_ci = vk.DeviceQueueCreateInfo{
            .queueFamilyIndex = best_qf,
            .queueCount = 1,
            .pQueuePriorities = @ptrCast(&queue_priority),
        };

        const dev_ci = vk.DeviceCreateInfo{
            .queueCreateInfoCount = 1,
            .pQueueCreateInfos = @ptrCast(&queue_ci),
            .enabledExtensionCount = enabled_ext_count,
            .ppEnabledExtensionNames = if (enabled_ext_count > 0) &enabled_exts else null,
            .pEnabledFeatures = null,
        };

        var dev_handle: vk.Device = null;
        try loader_mod.check(
            inst.disp.vkCreateDevice(best_phys, &dev_ci, null, &dev_handle),
            diag,
            "vkCreateDevice",
        );

        const dev_disp = loader.loadDeviceDispatch(inst.handle, &inst.disp, dev_handle, diag) catch |err| {
            if (inst.disp.vkGetDeviceProcAddr(dev_handle, "vkDestroyDevice")) |raw| {
                const destroy_fn: vk.PFN_vkDestroyDevice = @ptrCast(raw);
                destroy_fn(dev_handle, null);
            }
            return err;
        };
        errdefer dev_disp.vkDestroyDevice(dev_handle, null);

        // Query DRM render node properties (VK_EXT_physical_device_drm).
        var drm_has_render = false;
        var drm_render_major: i64 = 0;
        var drm_render_minor: i64 = 0;
        if (has_phys_drm) {
            if (inst.disp.vkGetPhysicalDeviceProperties2) |get_props2| {
                var drm_props = vk.PhysicalDeviceDrmPropertiesEXT{};
                var props2 = vk.PhysicalDeviceProperties2{
                    .pNext = &drm_props,
                };
                get_props2(best_phys, &props2);
                if (drm_props.hasRender != vk.FALSE) {
                    drm_has_render = true;
                    drm_render_major = drm_props.renderMajor;
                    drm_render_minor = drm_props.renderMinor;
                }
            }
        }

        // Query supported DRM formats & modifiers when DMA-BUF import is available.
        var drm_mod_list: std.ArrayList(DrmModifierEntry) = .empty;
        errdefer drm_mod_list.deinit(gpa);

        // Only modifiers that can actually be imported are listed; see `supportsDMABufImport`.
        const get_img_fmt2 = inst.disp.vkGetPhysicalDeviceImageFormatProperties2;
        const can_import_dmabuf = has_ext_mem_dmabuf and can_drm_mod and has_qf_foreign and
            dev_disp.vkGetMemoryFdPropertiesKHR != null and
            inst.disp.vkGetPhysicalDeviceFormatProperties2 != null and get_img_fmt2 != null;
        if (can_import_dmabuf) {
            const get_fmt2 = inst.disp.vkGetPhysicalDeviceFormatProperties2.?;
            for (supported_drm_fourccs) |fourcc| {
                const mapping = mapFourCC(fourcc).?;
                const tmp = try listFormatModifiers(gpa, get_fmt2, best_phys, mapping.vk_format);
                defer if (tmp.len > 0) gpa.free(tmp);

                for (tmp) |mp| {
                    if ((mp.drmFormatModifierTilingFeatures & vk.FormatFeature.sampled_image_bit) == 0) continue;
                    if (mp.drmFormatModifierPlaneCount == 0 or mp.drmFormatModifierPlaneCount > abi.dmabuf_max_planes) continue;
                    const limits = queryDMABufImport(get_img_fmt2.?, best_phys, mapping.vk_format, mp.drmFormatModifier, vk.ImageUsage.sampled_bit, 0, &.{}) orelse continue;
                    // Adding TRANSFER_SRC can shrink the limits, so they are kept separately.
                    const transfer_limits: ?vk.ImageFormatProperties = if ((mp.drmFormatModifierTilingFeatures & vk.FormatFeature.transfer_src_bit) != 0)
                        queryDMABufImport(get_img_fmt2.?, best_phys, mapping.vk_format, mp.drmFormatModifier, vk.ImageUsage.sampled_bit | vk.ImageUsage.transfer_src_bit, 0, &.{})
                    else
                        null;
                    drm_mod_list.append(gpa, .{
                        .fourcc = fourcc,
                        .modifier = mp.drmFormatModifier,
                        .plane_count = mp.drmFormatModifierPlaneCount,
                        .max_width = limits.maxExtent.width,
                        .max_height = limits.maxExtent.height,
                        .transfer_max_width = if (transfer_limits) |t| t.maxExtent.width else 0,
                        .transfer_max_height = if (transfer_limits) |t| t.maxExtent.height else 0,
                    }) catch return error.OutOfMemory;
                }
            }
        }
        const drm_modifiers = drm_mod_list.toOwnedSlice(gpa) catch return error.OutOfMemory;
        errdefer if (drm_modifiers.len > 0) gpa.free(drm_modifiers);

        // DRM_FORMAT_NV12 is found apart from the formats above and listed apart from them.
        const nv12: Nv12Support = if (can_import_dmabuf)
            try queryNV12Support(gpa, inst.disp.vkGetPhysicalDeviceFormatProperties2.?, get_img_fmt2.?, best_phys)
        else
            .{};
        errdefer if (nv12.multi_plane.len > 0) gpa.free(nv12.multi_plane);
        const nv12_modifiers = try buildNV12Modifiers(gpa, nv12.multi_plane, nv12.split_linear);
        errdefer if (nv12_modifiers.len > 0) gpa.free(nv12_modifiers);

        var graphics_queue: vk.Queue = null;
        dev_disp.vkGetDeviceQueue(dev_handle, best_qf, 0, &graphics_queue);

        var mem_props: vk.PhysicalDeviceMemoryProperties = undefined;
        inst.disp.vkGetPhysicalDeviceMemoryProperties(best_phys, &mem_props);

        // Query A8 (R8_UNORM) capability.
        var r8_fmt_props: vk.FormatProperties = undefined;
        inst.disp.vkGetPhysicalDeviceFormatProperties(best_phys, .r8_unorm, &r8_fmt_props);
        const supports_a8 = (r8_fmt_props.optimalTilingFeatures & required_a8_features) == required_a8_features;

        // Query 3D depth attachment (D32_SFLOAT) capability.
        var d32_fmt_props: vk.FormatProperties = undefined;
        inst.disp.vkGetPhysicalDeviceFormatProperties(best_phys, .d32_sfloat, &d32_fmt_props);
        const supports_3d = (d32_fmt_props.optimalTilingFeatures & vk.FormatFeature.depth_stencil_attachment_bit) != 0;

        // Detect unified memory (device-local + host-visible memory type).
        var unified_memory = false;
        const mt_count = @min(mem_props.memoryTypeCount, vk.MAX_MEMORY_TYPES);
        for (mem_props.memoryTypes[0..mt_count]) |mt| {
            const both = vk.MemoryProperty.device_local_bit | vk.MemoryProperty.host_visible_bit;
            if ((mt.propertyFlags & both) == both) {
                unified_memory = true;
                break;
            }
        }

        const max_image_size: u32 = computeMaxImageSize(&best_props.limits);
        const frames_in_flight: u32 = if (opts.frames_in_flight == 3) 3 else 2;

        // Populate DriverCaps (note: NO FLIPS_Y for Vulkan!).
        caps.* = std.mem.zeroes(abi.DriverCaps);
        caps.struct_size = @sizeOf(abi.DriverCaps);
        caps.backend = @backingInt(abi.Backend.vulkan);
        caps.max_image_size = max_image_size;
        caps.flags = abi.cap_needs_clearing_screen;
        if (supports_a8) caps.flags |= abi.cap_supports_a8;
        if (supports_3d) caps.flags |= abi.cap_supports_3d;
        if (unified_memory) caps.flags |= abi.cap_unified_memory;
        caps.shader_format = @backingInt(abi.ShaderFormat.spirv);
        caps.shader_version = 10;
        caps.color_space = opts.color_space;
        caps.frames_in_flight = frames_in_flight;

        const name_slice = std.mem.sliceTo(&best_props.deviceName, 0);
        const copy_len = @min(name_slice.len, caps.device_name.len - 1);
        if (copy_len > 0) @memcpy(caps.device_name[0..copy_len], name_slice[0..copy_len]);
        caps.device_name[copy_len] = 0;

        return .{
            .phys = best_phys,
            .handle = dev_handle,
            .disp = dev_disp,
            .graphics_queue_family = best_qf,
            .graphics_queue = graphics_queue,
            .props = best_props,
            .mem_props = mem_props,
            .has_swapchain = has_swapchain and dev_disp.vkCreateSwapchainKHR != null,
            .supports_a8 = supports_a8,
            .supports_3d = supports_3d,
            .unified_memory = unified_memory,
            .max_image_size = max_image_size,
            .has_external_memory_fd = has_ext_mem_fd,
            .has_external_memory_dma_buf = has_ext_mem_dmabuf,
            .has_drm_format_modifier = can_drm_mod,
            .has_external_semaphore_fd = has_ext_sem_fd and dev_disp.vkImportSemaphoreFdKHR != null and
                canImportSyncFd(inst.disp.vkGetPhysicalDeviceExternalSemaphoreProperties, best_phys),
            .has_queue_family_foreign = has_qf_foreign,
            .has_physical_device_drm = has_phys_drm,
            .drm_has_render = drm_has_render,
            .drm_render_major = drm_render_major,
            .drm_render_minor = drm_render_minor,
            .drm_modifiers = drm_modifiers,
            .nv12_multi_plane_modifiers = nv12.multi_plane,
            .nv12_split_linear_supported = nv12.split_linear,
            .nv12_split_linear_max_w = nv12.split_linear_max_w,
            .nv12_split_linear_max_h = nv12.split_linear_max_h,
            .nv12_modifiers = nv12_modifiers,
        };
    }

    pub fn waitIdle(self: *const Device) void {
        if (self.handle != null) {
            _ = self.disp.vkDeviceWaitIdle(self.handle);
        }
    }

    pub fn waitIdleChecked(self: *const Device, diag: *Diag) Error!void {
        if (self.handle == null) return;
        try loader_mod.check(
            self.disp.vkDeviceWaitIdle(self.handle),
            diag,
            "vkDeviceWaitIdle",
        );
    }

    pub fn deinit(self: *Device, gpa: Allocator) void {
        if (self.drm_modifiers.len > 0) {
            gpa.free(self.drm_modifiers);
            self.drm_modifiers = &.{};
        }
        if (self.nv12_multi_plane_modifiers.len > 0) {
            gpa.free(self.nv12_multi_plane_modifiers);
            self.nv12_multi_plane_modifiers = &.{};
        }
        if (self.nv12_modifiers.len > 0) {
            gpa.free(self.nv12_modifiers);
            self.nv12_modifiers = &.{};
        }
        if (self.handle != null) {
            self.disp.vkDestroyDevice(self.handle, null);
            self.handle = null;
        }
    }
};

test "isBetterPhysicalDevice prefers swapchain-capable devices with headless fallback" {
    const testing = std.testing;
    // First candidate always wins.
    try testing.expect(isBetterPhysicalDevice(false, false, 0, false, 100));
    // Swapchain-capable lower-score device beats non-swapchain higher-score device.
    try testing.expect(isBetterPhysicalDevice(true, false, 400, true, 100));
    // Non-swapchain higher-score device does NOT beat swapchain-capable lower-score device.
    try testing.expect(!isBetterPhysicalDevice(true, true, 100, false, 400));
    // When both support swapchain, higher score wins.
    try testing.expect(isBetterPhysicalDevice(true, true, 300, true, 400));
    try testing.expect(!isBetterPhysicalDevice(true, true, 400, true, 300));
    // When neither supports swapchain (headless fallback), higher score wins.
    try testing.expect(isBetterPhysicalDevice(true, false, 100, false, 400));
}
