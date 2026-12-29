const std = @import("std");
const dynlib = @import("../dynlib.zig");
const sync = @import("../sync.zig");
const cf = @import("cf.zig");

pub const IOSurfaceRef = ?*anyopaque;

pub const purgeable_non_volatile: u32 = 0;
pub const purgeable_volatile: u32 = 1;
pub const purgeable_empty: u32 = 2;

pub const pixel_format_bgra: u32 = 0x42475241; // 'BGRA'
pub const pixel_format_rgba: u32 = 0x52474241; // 'RGBA'
/// The bi-planar 8-bit 4:2:0 formats, NV12: a plane of Y, then one of interleaved Cb, Cr at half
/// the size.
pub const pixel_format_nv12_limited: u32 = 0x34323076; // '420v' (video range)
pub const pixel_format_nv12_full: u32 = 0x34323066; // '420f' (full range)

pub inline fn isNV12PixelFormat(pixel_format: u32) bool {
    return pixel_format == pixel_format_nv12_limited or pixel_format == pixel_format_nv12_full;
}

const IOSurfaceCreateFn = *const fn (cf.CFMutableDictionaryRef) callconv(.c) IOSurfaceRef;
const IOSurfaceGetTypeIDFn = *const fn () callconv(.c) cf.CFTypeID;
const IOSurfaceIsInUseFn = *const fn (IOSurfaceRef) callconv(.c) u8;
const IOSurfaceSetPurgeableFn = *const fn (IOSurfaceRef, u32, ?*u32) callconv(.c) i32;
const IOSurfaceSetValueFn = *const fn (IOSurfaceRef, cf.CFStringRef, cf.CFStringRef) callconv(.c) void;
const IOSurfaceLockFn = *const fn (IOSurfaceRef, u32, ?*u32) callconv(.c) i32;
const IOSurfaceGetBaseAddressFn = *const fn (IOSurfaceRef) callconv(.c) ?[*]u8;
const IOSurfaceGetSizeFn = *const fn (IOSurfaceRef) callconv(.c) usize;
const IOSurfaceGetSizeOfPlaneFn = *const fn (IOSurfaceRef, usize) callconv(.c) usize;
const IOSurfaceGetBaseAddressOfPlaneFn = *const fn (IOSurfaceRef, usize) callconv(.c) ?[*]u8;
const IOSurfaceCopyValueFn = *const fn (IOSurfaceRef, cf.CFStringRef) callconv(.c) cf.CFTypeRef;
const IOSurfaceGetPixelFormatFn = *const fn (IOSurfaceRef) callconv(.c) u32;
const IOSurfaceUseCountFn = *const fn (IOSurfaceRef) callconv(.c) void;

pub const Functions = struct {
    create: IOSurfaceCreateFn,
    get_type_id: IOSurfaceGetTypeIDFn,
    is_in_use: IOSurfaceIsInUseFn,
    set_purgeable: IOSurfaceSetPurgeableFn,
    set_value: IOSurfaceSetValueFn,
    lock: IOSurfaceLockFn,
    unlock: IOSurfaceLockFn,
    get_base_address: IOSurfaceGetBaseAddressFn,
    get_bytes_per_row: IOSurfaceGetSizeFn,
    get_width: IOSurfaceGetSizeFn,
    get_height: IOSurfaceGetSizeFn,
    get_pixel_format: IOSurfaceGetPixelFormatFn,
    get_plane_count: IOSurfaceGetSizeFn,
    get_bytes_per_element: IOSurfaceGetSizeFn,
    get_alloc_size: IOSurfaceGetSizeFn,
    get_element_width: IOSurfaceGetSizeFn,
    get_element_height: IOSurfaceGetSizeFn,
    increment_use_count: IOSurfaceUseCountFn,
    decrement_use_count: IOSurfaceUseCountFn,

    // What the import of a bi-planar (NV12) surface reads of its planes.
    get_width_of_plane: IOSurfaceGetSizeOfPlaneFn,
    get_height_of_plane: IOSurfaceGetSizeOfPlaneFn,
    get_bytes_per_element_of_plane: IOSurfaceGetSizeOfPlaneFn,
    get_bytes_per_row_of_plane: IOSurfaceGetSizeOfPlaneFn,
    get_element_width_of_plane: IOSurfaceGetSizeOfPlaneFn,
    get_element_height_of_plane: IOSurfaceGetSizeOfPlaneFn,
    get_base_address_of_plane: IOSurfaceGetBaseAddressOfPlaneFn,

    /// What tells the YCbCr matrix of a surface. Optional: without either, the matrix of a
    /// surface is not known (see `yCbCrMatrix`). The key is the one constant of the matrix that
    /// IOSurface exports: the names of the matrices (kIOSurfaceYCbCrMatrix_ITU_R_*) are no
    /// symbols of it, and are compared as text.
    copy_value: ?IOSurfaceCopyValueFn,
    k_ycbcr_matrix: cf.CFStringRef,

    k_width: cf.CFStringRef,
    k_height: cf.CFStringRef,
    k_bytes_per_element: cf.CFStringRef,
    k_pixel_format: cf.CFStringRef,
    k_color_space: cf.CFStringRef,

    lib_iosurface: dynlib.DynLib,
};

var loader: sync.LazyOnce(Functions, loadInternal) = .{};

pub fn ensureLoaded() ?*const Functions {
    return loader.get();
}

fn loadInternal() ?Functions {
    if (cf.ensureLoaded() == null) return null;

    var lib = dynlib.DynLib.openZ("/System/Library/Frameworks/IOSurface.framework/IOSurface") catch return null;
    errdefer lib.close();

    const create_fn = lib.lookup(IOSurfaceCreateFn, "IOSurfaceCreate") orelse return null;
    const get_type_id_fn = lib.lookup(IOSurfaceGetTypeIDFn, "IOSurfaceGetTypeID") orelse return null;
    const is_in_use_fn = lib.lookup(IOSurfaceIsInUseFn, "IOSurfaceIsInUse") orelse return null;
    const set_purgeable_fn = lib.lookup(IOSurfaceSetPurgeableFn, "IOSurfaceSetPurgeable") orelse return null;
    const set_value_fn = lib.lookup(IOSurfaceSetValueFn, "IOSurfaceSetValue") orelse return null;
    const lock_fn = lib.lookup(IOSurfaceLockFn, "IOSurfaceLock") orelse return null;
    const unlock_fn = lib.lookup(IOSurfaceLockFn, "IOSurfaceUnlock") orelse return null;
    const base_fn = lib.lookup(IOSurfaceGetBaseAddressFn, "IOSurfaceGetBaseAddress") orelse return null;
    const row_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetBytesPerRow") orelse return null;
    const width_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetWidth") orelse return null;
    const height_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetHeight") orelse return null;
    const pf_fn = lib.lookup(IOSurfaceGetPixelFormatFn, "IOSurfaceGetPixelFormat") orelse return null;
    const plane_count_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetPlaneCount") orelse return null;
    const bpe_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetBytesPerElement") orelse return null;
    const alloc_size_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetAllocSize") orelse return null;
    const elem_w_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetElementWidth") orelse return null;
    const elem_h_fn = lib.lookup(IOSurfaceGetSizeFn, "IOSurfaceGetElementHeight") orelse return null;
    const inc_use_fn = lib.lookup(IOSurfaceUseCountFn, "IOSurfaceIncrementUseCount") orelse return null;
    const dec_use_fn = lib.lookup(IOSurfaceUseCountFn, "IOSurfaceDecrementUseCount") orelse return null;

    const k_width = (lib.lookup(*const cf.CFStringRef, "kIOSurfaceWidth") orelse return null).*;
    const k_height = (lib.lookup(*const cf.CFStringRef, "kIOSurfaceHeight") orelse return null).*;
    const k_bpe = (lib.lookup(*const cf.CFStringRef, "kIOSurfaceBytesPerElement") orelse return null).*;
    const k_pf = (lib.lookup(*const cf.CFStringRef, "kIOSurfacePixelFormat") orelse return null).*;
    const k_cs = (lib.lookup(*const cf.CFStringRef, "kIOSurfaceColorSpace") orelse return null).*;

    const plane_w_fn = lib.lookup(IOSurfaceGetSizeOfPlaneFn, "IOSurfaceGetWidthOfPlane") orelse return null;
    const plane_h_fn = lib.lookup(IOSurfaceGetSizeOfPlaneFn, "IOSurfaceGetHeightOfPlane") orelse return null;
    const plane_bpe_fn = lib.lookup(IOSurfaceGetSizeOfPlaneFn, "IOSurfaceGetBytesPerElementOfPlane") orelse return null;
    const plane_bpr_fn = lib.lookup(IOSurfaceGetSizeOfPlaneFn, "IOSurfaceGetBytesPerRowOfPlane") orelse return null;
    const plane_elem_w_fn = lib.lookup(IOSurfaceGetSizeOfPlaneFn, "IOSurfaceGetElementWidthOfPlane") orelse return null;
    const plane_elem_h_fn = lib.lookup(IOSurfaceGetSizeOfPlaneFn, "IOSurfaceGetElementHeightOfPlane") orelse return null;
    const plane_base_fn = lib.lookup(IOSurfaceGetBaseAddressOfPlaneFn, "IOSurfaceGetBaseAddressOfPlane") orelse return null;
    // A symbol that is missing is null here, and nothing more.
    const copy_value_fn = lib.lookup(IOSurfaceCopyValueFn, "IOSurfaceCopyValue");
    const k_ycbcr_matrix: cf.CFStringRef = if (lib.lookup(*const cf.CFStringRef, "kIOSurfaceYCbCrMatrix")) |sym| sym.* else null;

    return .{
        .create = create_fn,
        .get_type_id = get_type_id_fn,
        .is_in_use = is_in_use_fn,
        .set_purgeable = set_purgeable_fn,
        .set_value = set_value_fn,
        .lock = lock_fn,
        .unlock = unlock_fn,
        .get_base_address = base_fn,
        .get_bytes_per_row = row_fn,
        .get_width = width_fn,
        .get_height = height_fn,
        .get_pixel_format = pf_fn,
        .get_plane_count = plane_count_fn,
        .get_bytes_per_element = bpe_fn,
        .get_alloc_size = alloc_size_fn,
        .get_element_width = elem_w_fn,
        .get_element_height = elem_h_fn,
        .increment_use_count = inc_use_fn,
        .decrement_use_count = dec_use_fn,
        .get_width_of_plane = plane_w_fn,
        .get_height_of_plane = plane_h_fn,
        .get_bytes_per_element_of_plane = plane_bpe_fn,
        .get_bytes_per_row_of_plane = plane_bpr_fn,
        .get_element_width_of_plane = plane_elem_w_fn,
        .get_element_height_of_plane = plane_elem_h_fn,
        .get_base_address_of_plane = plane_base_fn,
        .copy_value = copy_value_fn,
        .k_ycbcr_matrix = k_ycbcr_matrix,
        .k_width = k_width,
        .k_height = k_height,
        .k_bytes_per_element = k_bpe,
        .k_pixel_format = k_pf,
        .k_color_space = k_cs,
        .lib_iosurface = lib,
    };
}

/// Allocates a 4-byte-per-pixel IOSurface of width x height with the given OSType pixel_format
/// and color_space (2 = DisplayP3, else sRGB). Caller owns the returned IOSurfaceRef (+1) and
/// must release with `cf.release`.
pub fn createWithFormat(width: u32, height: u32, pixel_format: u32, color_space: u32) IOSurfaceRef {
    const f = ensureLoaded() orelse return null;
    const dict = cf.createMutableDictionary() orelse return null;
    defer cf.release(dict);

    const kvs = [_]struct { key: cf.CFStringRef, val: i32 }{
        .{ .key = f.k_width, .val = @intCast(width) },
        .{ .key = f.k_height, .val = @intCast(height) },
        .{ .key = f.k_bytes_per_element, .val = 4 },
        .{ .key = f.k_pixel_format, .val = @bitCast(pixel_format) },
    };
    for (kvs) |kv| {
        const num = cf.createNumberI32(kv.val) orelse return null;
        cf.dictionarySetValue(dict, kv.key, num);
        cf.release(num);
    }

    const surf = f.create(dict) orelse return null;
    const cs_name = cf.colorSpaceName(color_space);
    if (cs_name != null) {
        f.set_value(surf, f.k_color_space, cs_name);
    }
    return surf;
}

/// Allocates a BGRA8 IOSurface of width x height with the given color_space (2 = DisplayP3, else sRGB).
/// Caller owns the returned IOSurfaceRef (+1) and must release with `cf.release`.
pub fn createBGRA(width: u32, height: u32, color_space: u32) IOSurfaceRef {
    return createWithFormat(width, height, pixel_format_bgra, color_space);
}

/// Says that the colors of `surf` are of `color_space` (2 = DisplayP3, else sRGB).
pub fn setColorSpace(surf: IOSurfaceRef, color_space: u32) void {
    if (surf == null) return;
    const f = ensureLoaded() orelse return;
    const name = cf.colorSpaceName(color_space);
    if (name != null) f.set_value(surf, f.k_color_space, name);
}

/// The pixels of a surface locked to be written, `stride` bytes a row.
pub const Pixels = struct { base: [*]u8, stride: usize };

/// Locks `surf` for the CPU to write its pixels. `unlock` must follow.
pub fn lock(surf: IOSurfaceRef) ?Pixels {
    if (surf == null) return null;
    const f = ensureLoaded() orelse return null;
    if (f.lock(surf, 0, null) != 0) return null;
    const base = f.get_base_address(surf) orelse {
        _ = f.unlock(surf, 0, null);
        return null;
    };
    return .{ .base = base, .stride = f.get_bytes_per_row(surf) };
}

pub fn unlock(surf: IOSurfaceRef) void {
    const f = ensureLoaded() orelse return;
    _ = f.unlock(surf, 0, null);
}

pub inline fn isInUse(surf: IOSurfaceRef) bool {
    if (surf == null) return false;
    const f = ensureLoaded() orelse return false;
    return f.is_in_use(surf) != 0;
}

pub inline fn setPurgeable(surf: IOSurfaceRef, new_state: u32, old_state: ?*u32) i32 {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.set_purgeable(surf, new_state, old_state);
}

pub inline fn getTypeID() cf.CFTypeID {
    const f = ensureLoaded() orelse return 0;
    return f.get_type_id();
}

pub inline fn getWidth(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_width(surf);
}

pub inline fn getHeight(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_height(surf);
}

pub inline fn getPixelFormat(surf: IOSurfaceRef) u32 {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_pixel_format(surf);
}

pub inline fn getPlaneCount(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_plane_count(surf);
}

pub inline fn getBytesPerElement(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_bytes_per_element(surf);
}

pub inline fn getBytesPerRow(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_bytes_per_row(surf);
}

pub inline fn getAllocSize(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_alloc_size(surf);
}

pub inline fn getElementWidth(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_element_width(surf);
}

pub inline fn getElementHeight(surf: IOSurfaceRef) usize {
    if (surf == null) return 0;
    const f = ensureLoaded() orelse return 0;
    return f.get_element_height(surf);
}

pub inline fn incrementUseCount(surf: IOSurfaceRef) void {
    if (surf == null) return;
    const f = ensureLoaded() orelse return;
    f.increment_use_count(surf);
}

pub inline fn decrementUseCount(surf: IOSurfaceRef) void {
    if (surf == null) return;
    const f = ensureLoaded() orelse return;
    f.decrement_use_count(surf);
}

/// What IOSurface tells of one plane of a surface.
pub const Plane = struct {
    width: usize = 0,
    height: usize = 0,
    bytes_per_element: usize = 0,
    bytes_per_row: usize = 0,
    element_width: usize = 0,
    element_height: usize = 0,
};

pub fn getPlane(surf: IOSurfaceRef, index: usize) Plane {
    if (surf == null) return .{};
    const f = ensureLoaded() orelse return .{};
    return .{
        .width = f.get_width_of_plane(surf, index),
        .height = f.get_height_of_plane(surf, index),
        .bytes_per_element = f.get_bytes_per_element_of_plane(surf, index),
        .bytes_per_row = f.get_bytes_per_row_of_plane(surf, index),
        .element_width = f.get_element_width_of_plane(surf, index),
        .element_height = f.get_element_height_of_plane(surf, index),
    };
}

/// What IOSurface tells of a surface that is checked as an NV12 one: `y` and `uv` are its planes
/// 0 and 1, read only if it has exactly those two.
pub const NV12Info = struct {
    plane_count: usize = 0,
    width: usize = 0,
    height: usize = 0,
    alloc_size: usize = 0,
    y: Plane = .{},
    uv: Plane = .{},
};

pub fn getNV12Info(surf: IOSurfaceRef) NV12Info {
    var info: NV12Info = .{
        .plane_count = getPlaneCount(surf),
        .width = getWidth(surf),
        .height = getHeight(surf),
        .alloc_size = getAllocSize(surf),
    };
    if (info.plane_count == 2) {
        info.y = getPlane(surf, 0);
        info.uv = getPlane(surf, 1);
    }
    return info;
}

/// The sizes of the two textures of an NV12 surface: `width` x `height` bytes of Y, and
/// `uv_width` x `uv_height` pairs of Cb, Cr.
pub const NV12Layout = struct {
    width: usize,
    height: usize,
    uv_width: usize,
    uv_height: usize,
};

/// Checks every bit of the layout of a '420v' or '420f' surface that a texture of one of its
/// planes relies on, and returns the sizes of the two textures, or null with `reason` set to what
/// is wrong, in `reason_buf`: Metal aborts the process, rather than fail, on a surface whose
/// planes are not what the textures' formats and sizes say. `max_size` is the largest width and
/// height of a texture.
pub fn nv12Layout(info: NV12Info, max_size: usize, reason_buf: []u8, reason: *[]const u8) ?NV12Layout {
    const fail = struct {
        fn f(buf: []u8, out: *[]const u8, comptime fmt: []const u8, args: anytype) ?NV12Layout {
            out.* = std.fmt.bufPrint(buf, fmt, args) catch "NV12 IOSurface layout is invalid";
            return null;
        }
    }.f;
    if (info.plane_count != 2) {
        return fail(reason_buf, reason, "NV12 IOSurface planeCount {d} must be 2", .{info.plane_count});
    }
    const w = info.width;
    const h = info.height;
    if (w == 0 or h == 0 or w > max_size or h > max_size) {
        return fail(reason_buf, reason, "NV12 IOSurface dimensions {d}x{d} out of range [1, {d}]", .{ w, h, max_size });
    }
    // The chroma plane covers a last odd column and row: a surface that drops them, with a plane
    // of w/2 x h/2, has no chroma there to sample. Neither sum wraps: w and h are within max_size.
    const uv_w = w / 2 + w % 2;
    const uv_h = h / 2 + h % 2;

    const y = info.y;
    if (y.width != w or y.height != h) {
        return fail(reason_buf, reason, "NV12 IOSurface Y plane {d}x{d} must be {d}x{d}", .{ y.width, y.height, w, h });
    }
    if (y.element_width != 1 or y.element_height != 1) {
        return fail(reason_buf, reason, "NV12 IOSurface Y plane element size {d}x{d} must be 1x1", .{ y.element_width, y.element_height });
    }
    if (y.bytes_per_element != 1) {
        return fail(reason_buf, reason, "NV12 IOSurface Y plane bytesPerElement {d} must be 1", .{y.bytes_per_element});
    }
    if (y.bytes_per_row < w) {
        return fail(reason_buf, reason, "NV12 IOSurface Y plane bytesPerRow {d} < width ({d})", .{ y.bytes_per_row, w });
    }

    const uv = info.uv;
    if (uv.width != uv_w or uv.height != uv_h) {
        return fail(reason_buf, reason, "NV12 IOSurface CbCr plane {d}x{d} must be {d}x{d} for a {d}x{d} surface", .{ uv.width, uv.height, uv_w, uv_h, w, h });
    }
    if (uv.element_width != 1 or uv.element_height != 1) {
        return fail(reason_buf, reason, "NV12 IOSurface CbCr plane element size {d}x{d} must be 1x1", .{ uv.element_width, uv.element_height });
    }
    if (uv.bytes_per_element != 2) {
        return fail(reason_buf, reason, "NV12 IOSurface CbCr plane bytesPerElement {d} must be 2", .{uv.bytes_per_element});
    }
    // uv_w is within max_size, so that twice it does not wrap.
    if (uv.bytes_per_row / 2 < uv_w) {
        return fail(reason_buf, reason, "NV12 IOSurface CbCr plane bytesPerRow {d} < width*2 ({d})", .{ uv.bytes_per_row, uv_w * 2 });
    }

    // The allocation holds both planes. Neither product nor their sum may wrap.
    const min_alloc: ?usize = blk: {
        const y_bytes = std.math.mul(usize, y.bytes_per_row, y.height) catch break :blk null;
        const uv_bytes = std.math.mul(usize, uv.bytes_per_row, uv.height) catch break :blk null;
        break :blk std.math.add(usize, y_bytes, uv_bytes) catch null;
    };
    if (min_alloc == null or info.alloc_size < min_alloc.?) {
        return fail(reason_buf, reason, "NV12 IOSurface allocSize {d} < the bytes of its planes ({d}*{d} + {d}*{d})", .{ info.alloc_size, y.bytes_per_row, y.height, uv.bytes_per_row, uv.height });
    }

    return .{ .width = w, .height = h, .uv_width = uv_w, .uv_height = uv_h };
}

/// The YCbCr matrices a surface names that ggfx knows.
pub const YCbCrMatrix = enum { unknown, bt601, bt709, bt2020 };

/// Returns the matrix of the name `text`, as a CVPixelBuffer's kCVImageBufferYCbCrMatrixKey
/// attachment gives it, or `.unknown` for any other.
pub fn yCbCrMatrixFromName(text: []const u8) YCbCrMatrix {
    if (std.mem.eql(u8, text, "ITU_R_601_4")) return .bt601;
    if (std.mem.eql(u8, text, "ITU_R_709_2")) return .bt709;
    if (std.mem.eql(u8, text, "ITU_R_2020")) return .bt2020;
    return .unknown;
}

/// Returns the YCbCr matrix `surf` names in its "IOSurfaceYCbCrMatrix" value, or `.unknown` when
/// it names none, or one ggfx does not know, or when the value cannot be read.
///
/// The value is a CFString that is compared as text: IOSurface exports the key and no constant
/// of the matrices.
pub fn yCbCrMatrix(surf: IOSurfaceRef) YCbCrMatrix {
    if (surf == null) return .unknown;
    const f = ensureLoaded() orelse return .unknown;
    const copy_value = f.copy_value orelse return .unknown;
    if (f.k_ycbcr_matrix == null) return .unknown;
    const value = copy_value(surf, f.k_ycbcr_matrix) orelse return .unknown;
    defer cf.release(value);
    // A name that does not fit is none of those ggfx knows.
    var buf: [32]u8 = undefined;
    const text = cf.stringText(value, &buf) orelse return .unknown;
    return yCbCrMatrixFromName(text);
}
