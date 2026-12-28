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

const IOSurfaceCreateFn = *const fn (cf.CFMutableDictionaryRef) callconv(.c) IOSurfaceRef;
const IOSurfaceGetTypeIDFn = *const fn () callconv(.c) cf.CFTypeID;
const IOSurfaceIsInUseFn = *const fn (IOSurfaceRef) callconv(.c) u8;
const IOSurfaceSetPurgeableFn = *const fn (IOSurfaceRef, u32, ?*u32) callconv(.c) i32;
const IOSurfaceSetValueFn = *const fn (IOSurfaceRef, cf.CFStringRef, cf.CFStringRef) callconv(.c) void;
const IOSurfaceLockFn = *const fn (IOSurfaceRef, u32, ?*u32) callconv(.c) i32;
const IOSurfaceGetBaseAddressFn = *const fn (IOSurfaceRef) callconv(.c) ?[*]u8;
const IOSurfaceGetSizeFn = *const fn (IOSurfaceRef) callconv(.c) usize;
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
