const std = @import("std");
const builtin = @import("builtin");
const dynlib = @import("../dynlib.zig");
const win32 = @import("win32.zig");
const com = @import("com.zig");

const BOOL = win32.BOOL;
const HRESULT = win32.HRESULT;
const HWND = win32.HWND;
const GUID = com.GUID;
const PlaceholderFn = *const fn () callconv(.winapi) void;

pub const IID_IDCompositionDevice = GUID{
    .Data1 = 0xc37ea93a,
    .Data2 = 0xe7aa,
    .Data3 = 0x450d,
    .Data4 = .{ 0xb1, 0x6f, 0x97, 0x46, 0xcb, 0x04, 0x07, 0xf3 },
};

pub const D2D_RECT_F = extern struct {
    left: f32,
    top: f32,
    right: f32,
    bottom: f32,
};

/// A 3x2 affine matrix, row-major as in d2dbasetypes.h: `x' = x*m11 + y*m21 + m31`,
/// `y' = x*m12 + y*m22 + m32`.
pub const D2D_MATRIX_3X2_F = extern struct {
    m11: f32,
    m12: f32,
    m21: f32,
    m22: f32,
    m31: f32,
    m32: f32,

    pub const identity: D2D_MATRIX_3X2_F = .{ .m11 = 1, .m12 = 0, .m21 = 0, .m22 = 1, .m31 = 0, .m32 = 0 };
};

pub const DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR: u32 = 0;
pub const DCOMPOSITION_BORDER_MODE_HARD: u32 = 1;

/// Where an underlay visual shows, for the visual itself and for the 1x1 background behind it.
/// Both come from one rectangle, the part of the bounds that the clip leaves, so that the
/// background never shows where the visual does not.
pub const UnderlayGeometry = struct {
    /// The clip of the host's visual, in the visual's own space. `{0, 0, 0, 0}` hides the visual
    /// while it stays in the tree, below the swapchain visual.
    local_clip: D2D_RECT_F,
    /// Whether anything shows. If not, the `vis_` fields are 0.
    vis_visible: bool,
    /// The rectangle that shows, in the space of the surface.
    vis_x: f32,
    vis_y: f32,
    vis_w: f32,
    vis_h: f32,

    pub const hidden: UnderlayGeometry = .{
        .local_clip = .{ .left = 0, .top = 0, .right = 0, .bottom = 0 },
        .vis_visible = false,
        .vis_x = 0,
        .vis_y = 0,
        .vis_w = 0,
        .vis_h = 0,
    };

    /// The transform of the background visual, whose content is one pixel: it scales that pixel to
    /// the rectangle that shows. A hidden one gets the identity, as a scale of 0 cannot be inverted.
    pub fn backgroundTransform(self: UnderlayGeometry) D2D_MATRIX_3X2_F {
        if (!self.vis_visible) return .identity;
        return .{ .m11 = self.vis_w, .m12 = 0, .m21 = 0, .m22 = self.vis_h, .m31 = self.vis_x, .m32 = self.vis_y };
    }

    /// The clip of the background visual, in its own space: the pixel, or nothing.
    pub fn backgroundClip(self: UnderlayGeometry) D2D_RECT_F {
        const side: f32 = if (self.vis_visible) 1 else 0;
        return .{ .left = 0, .top = 0, .right = side, .bottom = side };
    }
};

/// Computes where an underlay visual at `(bx, by)` of size `(bw, bh)` shows, with the clip
/// `(cx, cy, cw, ch)` in the space of the surface.
///
/// A clip with `cw <= 0` or `ch <= 0` is no clip. That is not the same as a clip that leaves
/// nothing of the bounds, which hides the visual, as do `visible == false` and empty bounds.
///
/// The bounds and the clip are intersected in 64 bits, as an i32 origin plus an i32 size does not
/// fit in 32, and the result is then cut off at the largest i32 coordinate.
pub fn computeUnderlayGeometry(
    bx: i32,
    by: i32,
    bw: i64,
    bh: i64,
    cx: i32,
    cy: i32,
    cw: i64,
    ch: i64,
    visible: bool,
) UnderlayGeometry {
    if (!visible or bw <= 0 or bh <= 0) return .hidden;

    var x0: i64 = bx;
    var y0: i64 = by;
    var x1: i64 = x0 + bw;
    var y1: i64 = y0 + bh;
    if (cw > 0 and ch > 0) {
        x0 = @max(x0, @as(i64, cx));
        y0 = @max(y0, @as(i64, cy));
        x1 = @min(x1, @as(i64, cx) + cw);
        y1 = @min(y1, @as(i64, cy) + ch);
    }
    // x0 and y0 are an i32 already: neither is less than the origin of the bounds.
    const max: i64 = std.math.maxInt(i32);
    x1 = @min(x1, max);
    y1 = @min(y1, max);
    if (x1 <= x0 or y1 <= y0) return .hidden;

    const local_clip = D2D_RECT_F{
        .left = @floatFromInt(x0 - bx),
        .top = @floatFromInt(y0 - by),
        .right = @floatFromInt(x1 - bx),
        .bottom = @floatFromInt(y1 - by),
    };
    // If the host visual's float32 local clip collapses (far from the origin), hide the
    // background too so an opaque fill never appears where the host visual is clipped away.
    if (local_clip.left >= local_clip.right or local_clip.top >= local_clip.bottom) return .hidden;

    return .{
        .local_clip = local_clip,
        .vis_visible = true,
        .vis_x = @floatFromInt(x0),
        .vis_y = @floatFromInt(y0),
        .vis_w = @floatFromInt(x1 - x0),
        .vis_h = @floatFromInt(y1 - y0),
    };
}

/// The clip of an underlay visual in its own space (see `computeUnderlayGeometry`).
pub fn computeUnderlayLocalClip(
    bx: i32,
    by: i32,
    bw: i64,
    bh: i64,
    cx: i32,
    cy: i32,
    cw: i64,
    ch: i64,
    visible: bool,
) D2D_RECT_F {
    return computeUnderlayGeometry(bx, by, bw, bh, cx, cy, cw, ch, visible).local_clip;
}

/// The red, green and blue of a 0x00RRGGBB color.
pub fn rgbChannels(rgb: u32) [3]u8 {
    return .{ @truncate(rgb >> 16), @truncate(rgb >> 8), @truncate(rgb) };
}

/// The color that a background is cleared to. It is opaque: its swapchain ignores alpha.
pub fn solidClearColor(r: u8, g: u8, b: u8) [4]f32 {
    return .{
        @as(f32, @floatFromInt(r)) / 255.0,
        @as(f32, @floatFromInt(g)) / 255.0,
        @as(f32, @floatFromInt(b)) / 255.0,
        1.0,
    };
}

pub const IDCompositionVisual = extern struct {
    vtbl: *const Vtbl,

    pub const Vtbl = extern struct {
        // [0..2] IUnknown
        QueryInterface: *const fn (*IDCompositionVisual, *const GUID, *?*anyopaque) callconv(.winapi) HRESULT,
        AddRef: *const fn (*IDCompositionVisual) callconv(.winapi) u32,
        Release: *const fn (*IDCompositionVisual) callconv(.winapi) u32,
        // [3..19] IDCompositionVisual (dcomp.h order; MSVC reverses consecutive overloads)
        SetOffsetX_Animation: PlaceholderFn,
        SetOffsetX: *const fn (*IDCompositionVisual, f32) callconv(.winapi) HRESULT,
        SetOffsetY_Animation: PlaceholderFn,
        SetOffsetY: *const fn (*IDCompositionVisual, f32) callconv(.winapi) HRESULT,
        SetTransform_Object: PlaceholderFn,
        SetTransform: *const fn (*IDCompositionVisual, *const D2D_MATRIX_3X2_F) callconv(.winapi) HRESULT,
        SetTransformParent: PlaceholderFn,
        SetEffect: PlaceholderFn,
        SetBitmapInterpolationMode: *const fn (*IDCompositionVisual, u32) callconv(.winapi) HRESULT,
        SetBorderMode: *const fn (*IDCompositionVisual, u32) callconv(.winapi) HRESULT,
        SetClip_Object: *const fn (*IDCompositionVisual, ?*anyopaque) callconv(.winapi) HRESULT,
        SetClip: *const fn (*IDCompositionVisual, *const D2D_RECT_F) callconv(.winapi) HRESULT,
        SetContent: *const fn (*IDCompositionVisual, ?*anyopaque) callconv(.winapi) HRESULT,
        AddVisual: *const fn (*IDCompositionVisual, *IDCompositionVisual, BOOL, ?*IDCompositionVisual) callconv(.winapi) HRESULT,
        RemoveVisual: *const fn (*IDCompositionVisual, *IDCompositionVisual) callconv(.winapi) HRESULT,
        RemoveAllVisuals: *const fn (*IDCompositionVisual) callconv(.winapi) HRESULT,
        SetCompositeMode: PlaceholderFn,
    };

    pub inline fn release(self: *IDCompositionVisual) u32 {
        return self.vtbl.Release(self);
    }

    pub inline fn setOffsetX(self: *IDCompositionVisual, offset_x: f32) HRESULT {
        return self.vtbl.SetOffsetX(self, offset_x);
    }

    pub inline fn setOffsetY(self: *IDCompositionVisual, offset_y: f32) HRESULT {
        return self.vtbl.SetOffsetY(self, offset_y);
    }

    pub inline fn setTransform(self: *IDCompositionVisual, matrix: *const D2D_MATRIX_3X2_F) HRESULT {
        return self.vtbl.SetTransform(self, matrix);
    }

    /// `mode` is a DCOMPOSITION_BITMAP_INTERPOLATION_MODE.
    pub inline fn setBitmapInterpolationMode(self: *IDCompositionVisual, mode: u32) HRESULT {
        return self.vtbl.SetBitmapInterpolationMode(self, mode);
    }

    /// `mode` is a DCOMPOSITION_BORDER_MODE.
    pub inline fn setBorderMode(self: *IDCompositionVisual, mode: u32) HRESULT {
        return self.vtbl.SetBorderMode(self, mode);
    }

    pub inline fn setClipRect(self: *IDCompositionVisual, rect: *const D2D_RECT_F) HRESULT {
        return self.vtbl.SetClip(self, rect);
    }

    pub inline fn clearClip(self: *IDCompositionVisual) HRESULT {
        return self.vtbl.SetClip_Object(self, null);
    }

    pub inline fn setContent(self: *IDCompositionVisual, content: ?*anyopaque) HRESULT {
        return self.vtbl.SetContent(self, content);
    }

    pub inline fn addVisual(
        self: *IDCompositionVisual,
        visual: *IDCompositionVisual,
        insert_above: bool,
        reference_visual: ?*IDCompositionVisual,
    ) HRESULT {
        return self.vtbl.AddVisual(self, visual, if (insert_above) 1 else 0, reference_visual);
    }

    pub inline fn removeVisual(self: *IDCompositionVisual, visual: *IDCompositionVisual) HRESULT {
        return self.vtbl.RemoveVisual(self, visual);
    }

    pub inline fn removeAllVisuals(self: *IDCompositionVisual) HRESULT {
        return self.vtbl.RemoveAllVisuals(self);
    }
};

pub const IDCompositionTarget = extern struct {
    vtbl: *const Vtbl,

    pub const Vtbl = extern struct {
        // [0..2] IUnknown
        QueryInterface: *const fn (*IDCompositionTarget, *const GUID, *?*anyopaque) callconv(.winapi) HRESULT,
        AddRef: *const fn (*IDCompositionTarget) callconv(.winapi) u32,
        Release: *const fn (*IDCompositionTarget) callconv(.winapi) u32,
        // [3] IDCompositionTarget
        SetRoot: *const fn (*IDCompositionTarget, ?*IDCompositionVisual) callconv(.winapi) HRESULT,
    };

    pub inline fn release(self: *IDCompositionTarget) u32 {
        return self.vtbl.Release(self);
    }

    pub inline fn setRoot(self: *IDCompositionTarget, visual: ?*IDCompositionVisual) HRESULT {
        return self.vtbl.SetRoot(self, visual);
    }
};

pub const DCOMPOSITION_FRAME_STATISTICS = extern struct {
    lastFrameTime: i64 = 0,
    currentCompositionRate: [2]u32 = .{ 0, 0 },
    currentTime: i64 = 0,
    timeFrequency: i64 = 0,
    nextEstimatedFrameTime: i64 = 0,
};

pub const IDCompositionDevice = extern struct {
    vtbl: *const Vtbl,

    pub const Vtbl = extern struct {
        // [0..2] IUnknown
        QueryInterface: *const fn (*IDCompositionDevice, *const GUID, *?*anyopaque) callconv(.winapi) HRESULT,
        AddRef: *const fn (*IDCompositionDevice) callconv(.winapi) u32,
        Release: *const fn (*IDCompositionDevice) callconv(.winapi) u32,
        // [3..7] IDCompositionDevice (dcomp.h order)
        Commit: *const fn (*IDCompositionDevice) callconv(.winapi) HRESULT,
        WaitForCommitCompletion: *const fn (*IDCompositionDevice) callconv(.winapi) HRESULT,
        GetFrameStatistics: *const fn (*IDCompositionDevice, *DCOMPOSITION_FRAME_STATISTICS) callconv(.winapi) HRESULT,
        CreateTargetForHwnd: *const fn (*IDCompositionDevice, HWND, BOOL, *?*IDCompositionTarget) callconv(.winapi) HRESULT,
        CreateVisual: *const fn (*IDCompositionDevice, *?*IDCompositionVisual) callconv(.winapi) HRESULT,
    };

    /// Gets the times of the compositor's frames. Unlike the other methods, it does not block while
    /// another thread is in `waitForCommitCompletion`.
    pub inline fn getFrameStatistics(self: *IDCompositionDevice, stats: *DCOMPOSITION_FRAME_STATISTICS) HRESULT {
        return self.vtbl.GetFrameStatistics(self, stats);
    }

    /// Waits until the compositor has processed the last commit, without a time limit. Meanwhile, it
    /// blocks the calls of all other threads into the device.
    pub inline fn waitForCommitCompletion(self: *IDCompositionDevice) HRESULT {
        return self.vtbl.WaitForCommitCompletion(self);
    }

    pub inline fn release(self: *IDCompositionDevice) u32 {
        return self.vtbl.Release(self);
    }

    pub inline fn commit(self: *IDCompositionDevice) HRESULT {
        return self.vtbl.Commit(self);
    }

    pub inline fn createTargetForHwnd(
        self: *IDCompositionDevice,
        hwnd: HWND,
        topmost: bool,
        out: *?*IDCompositionTarget,
    ) HRESULT {
        return self.vtbl.CreateTargetForHwnd(self, hwnd, if (topmost) 1 else 0, out);
    }

    pub inline fn createVisual(self: *IDCompositionDevice, out: *?*IDCompositionVisual) HRESULT {
        return self.vtbl.CreateVisual(self, out);
    }
};

pub const DCompositionCreateDeviceFn = *const fn (
    dxgiDevice: ?*anyopaque,
    iid: *const GUID,
    dcompositionDevice: *?*anyopaque,
) callconv(.winapi) HRESULT;

pub const DCompLib = struct {
    dll: ?dynlib.DynLib = null,
    create_device: ?DCompositionCreateDeviceFn = null,

    /// DirectComposition is optional; returns an empty handle if dcomp.dll is absent.
    pub fn loadOptional() DCompLib {
        if (builtin.os.tag != .windows) return .{};
        var dll = dynlib.DynLib.open("dcomp.dll") catch return .{};
        const proc = dll.lookup(DCompositionCreateDeviceFn, "DCompositionCreateDevice") orelse {
            dll.close();
            return .{};
        };
        return .{
            .dll = dll,
            .create_device = proc,
        };
    }

    pub fn deinit(self: *DCompLib) void {
        if (self.dll) |*d| {
            d.close();
            self.dll = null;
        }
        self.create_device = null;
    }

    pub fn isAvailable(self: *const DCompLib) bool {
        return self.create_device != null;
    }

    pub fn createDevice(self: *const DCompLib, dxgi_device: ?*anyopaque, out: *?*IDCompositionDevice) HRESULT {
        const proc = self.create_device orelse return win32.E_NOINTERFACE;
        var raw: ?*anyopaque = null;
        const hr = proc(dxgi_device, &IID_IDCompositionDevice, &raw);
        if (win32.succeeded(hr)) {
            out.* = if (raw) |p| @ptrCast(@alignCast(p)) else null;
        } else {
            out.* = null;
        }
        return hr;
    }
};

comptime {
    std.debug.assert(@sizeOf(D2D_RECT_F) == 16);
    std.debug.assert(@offsetOf(D2D_RECT_F, "left") == 0);
    std.debug.assert(@offsetOf(D2D_RECT_F, "top") == 4);
    std.debug.assert(@offsetOf(D2D_RECT_F, "right") == 8);
    std.debug.assert(@offsetOf(D2D_RECT_F, "bottom") == 12);

    std.debug.assert(@sizeOf(D2D_MATRIX_3X2_F) == 24);
    std.debug.assert(@offsetOf(D2D_MATRIX_3X2_F, "m11") == 0);
    std.debug.assert(@offsetOf(D2D_MATRIX_3X2_F, "m12") == 4);
    std.debug.assert(@offsetOf(D2D_MATRIX_3X2_F, "m21") == 8);
    std.debug.assert(@offsetOf(D2D_MATRIX_3X2_F, "m22") == 12);
    std.debug.assert(@offsetOf(D2D_MATRIX_3X2_F, "m31") == 16);
    std.debug.assert(@offsetOf(D2D_MATRIX_3X2_F, "m32") == 20);

    com.expectVtblSlot(IDCompositionDevice.Vtbl, "Commit", 3);
    com.expectVtblSlot(IDCompositionDevice.Vtbl, "WaitForCommitCompletion", 4);
    com.expectVtblSlot(IDCompositionDevice.Vtbl, "GetFrameStatistics", 5);
    com.expectVtblSlot(IDCompositionDevice.Vtbl, "CreateTargetForHwnd", 6);
    com.expectVtblSlot(IDCompositionDevice.Vtbl, "CreateVisual", 7);

    com.expectVtblSlot(IDCompositionTarget.Vtbl, "SetRoot", 3);

    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetOffsetX_Animation", 3);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetOffsetX", 4);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetOffsetY_Animation", 5);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetOffsetY", 6);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetTransform_Object", 7);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetTransform", 8);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetBitmapInterpolationMode", 11);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetBorderMode", 12);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetClip_Object", 13);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetClip", 14);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetContent", 15);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "AddVisual", 16);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "RemoveVisual", 17);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "RemoveAllVisuals", 18);
    com.expectVtblSlot(IDCompositionVisual.Vtbl, "SetCompositeMode", 19);
}

test "computeUnderlayLocalClip handles visibility, empty clip, partial clip, and disjoint clip" {
    // Hidden -> zero rect regardless of bounds/clip.
    const hidden = computeUnderlayLocalClip(10, 20, 400, 300, 0, 0, 800, 600, false);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 0, .bottom = 0 }, hidden);

    // Empty clip -> clipped to full local bounds (0, 0, bw, bh).
    const unclipped = computeUnderlayLocalClip(100, 50, 800, 600, 0, 0, 0, 0, true);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 800, .bottom = 600 }, unclipped);

    // Partial surface-space clip converted to visual-local space and clamped to bounds.
    const partial = computeUnderlayLocalClip(100, 50, 800, 600, 50, 100, 500, 400, true);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 50, .right = 450, .bottom = 450 }, partial);

    // Disjoint clip -> zero rect.
    const disjoint = computeUnderlayLocalClip(100, 50, 800, 600, 1000, 50, 200, 200, true);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 0, .bottom = 0 }, disjoint);

    // Non-positive bounds -> zero rect.
    const empty_bounds = computeUnderlayLocalClip(10, 20, 0, 100, 0, 0, 500, 500, true);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 0, .bottom = 0 }, empty_bounds);
}

test "IDCompositionVisual has SetTransform, SetBitmapInterpolationMode and SetBorderMode at slots 8, 11 and 12" {
    const slot = @sizeOf(usize);
    try std.testing.expectEqual(8 * slot, @offsetOf(IDCompositionVisual.Vtbl, "SetTransform"));
    try std.testing.expectEqual(11 * slot, @offsetOf(IDCompositionVisual.Vtbl, "SetBitmapInterpolationMode"));
    try std.testing.expectEqual(12 * slot, @offsetOf(IDCompositionVisual.Vtbl, "SetBorderMode"));
    try std.testing.expectEqual(20 * slot, @sizeOf(IDCompositionVisual.Vtbl));

    // The wrappers call those slots, with their arguments as they are.
    const Fake = struct {
        var matrix: D2D_MATRIX_3X2_F = undefined;
        var interpolation: u32 = 99;
        var border: u32 = 99;

        fn setTransform(_: *IDCompositionVisual, m: *const D2D_MATRIX_3X2_F) callconv(.winapi) HRESULT {
            matrix = m.*;
            return 8;
        }
        fn setBitmapInterpolationMode(_: *IDCompositionVisual, mode: u32) callconv(.winapi) HRESULT {
            interpolation = mode;
            return 11;
        }
        fn setBorderMode(_: *IDCompositionVisual, mode: u32) callconv(.winapi) HRESULT {
            border = mode;
            return 12;
        }
    };
    var vtbl: IDCompositionVisual.Vtbl = undefined;
    vtbl.SetTransform = Fake.setTransform;
    vtbl.SetBitmapInterpolationMode = Fake.setBitmapInterpolationMode;
    vtbl.SetBorderMode = Fake.setBorderMode;
    var visual = IDCompositionVisual{ .vtbl = &vtbl };
    const m = D2D_MATRIX_3X2_F{ .m11 = 1, .m12 = 2, .m21 = 3, .m22 = 4, .m31 = 5, .m32 = 6 };
    try std.testing.expectEqual(@as(HRESULT, 8), visual.setTransform(&m));
    try std.testing.expectEqual(@as(HRESULT, 11), visual.setBitmapInterpolationMode(DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR));
    try std.testing.expectEqual(@as(HRESULT, 12), visual.setBorderMode(DCOMPOSITION_BORDER_MODE_HARD));
    try std.testing.expectEqual(m, Fake.matrix);
    try std.testing.expectEqual(@as(u32, 0), Fake.interpolation);
    try std.testing.expectEqual(@as(u32, 1), Fake.border);
}

test "D2D_MATRIX_3X2_F is six floats in the order of d2dbasetypes.h" {
    try std.testing.expectEqual(@as(usize, 24), @sizeOf(D2D_MATRIX_3X2_F));
    const m = D2D_MATRIX_3X2_F{ .m11 = 1, .m12 = 2, .m21 = 3, .m22 = 4, .m31 = 5, .m32 = 6 };
    try std.testing.expectEqual([6]f32{ 1, 2, 3, 4, 5, 6 }, @as(*const [6]f32, @ptrCast(&m)).*);
    const identity = D2D_MATRIX_3X2_F.identity;
    try std.testing.expectEqual([6]f32{ 1, 0, 0, 1, 0, 0 }, @as(*const [6]f32, @ptrCast(&identity)).*);
}

test "a background's 0x00RRGGBB becomes an opaque clear color" {
    try std.testing.expectEqual([3]u8{ 0x11, 0x22, 0x33 }, rgbChannels(0x00112233));
    try std.testing.expectEqual([3]u8{ 0xff, 0, 0 }, rgbChannels(0x00ff0000));
    try std.testing.expectEqual([3]u8{ 0, 0xff, 0 }, rgbChannels(0x0000ff00));
    try std.testing.expectEqual([3]u8{ 0, 0, 0xff }, rgbChannels(0x000000ff));
    // The bits above are not a channel.
    try std.testing.expectEqual([3]u8{ 0x11, 0x22, 0x33 }, rgbChannels(0xff112233));

    try std.testing.expectEqual([4]f32{ 1, 0, 0, 1 }, solidClearColor(255, 0, 0));
    try std.testing.expectEqual([4]f32{ 0, 1, 0, 1 }, solidClearColor(0, 255, 0));
    try std.testing.expectEqual([4]f32{ 0, 0, 1, 1 }, solidClearColor(0, 0, 255));
    try std.testing.expectEqual([4]f32{ 0, 0, 0, 1 }, solidClearColor(0, 0, 0));
    try std.testing.expectEqual([4]f32{ 51.0 / 255.0, 102.0 / 255.0, 153.0 / 255.0, 1 }, solidClearColor(0x33, 0x66, 0x99));
}

const zero_rect: D2D_RECT_F = .{ .left = 0, .top = 0, .right = 0, .bottom = 0 };

fn expectHidden(g: UnderlayGeometry) !void {
    try std.testing.expectEqual(UnderlayGeometry.hidden, g);
    try std.testing.expectEqual(D2D_MATRIX_3X2_F.identity, g.backgroundTransform());
    try std.testing.expectEqual(zero_rect, g.backgroundClip());
}

/// Checks that the visual's clip and the background's rectangle are the same pixels of the surface.
fn expectVisible(g: UnderlayGeometry, bx: i32, by: i32, x: f32, y: f32, w: f32, h: f32) !void {
    try std.testing.expect(g.vis_visible);
    try std.testing.expectEqual([4]f32{ x, y, w, h }, [4]f32{ g.vis_x, g.vis_y, g.vis_w, g.vis_h });
    const fbx: f64 = @floatFromInt(bx);
    const fby: f64 = @floatFromInt(by);
    try std.testing.expectEqual(@as(f64, x), fbx + g.local_clip.left);
    try std.testing.expectEqual(@as(f64, y), fby + g.local_clip.top);
    try std.testing.expectEqual(@as(f64, x) + w, fbx + g.local_clip.right);
    try std.testing.expectEqual(@as(f64, y) + h, fby + g.local_clip.bottom);
    try std.testing.expectEqual(D2D_MATRIX_3X2_F{ .m11 = w, .m12 = 0, .m21 = 0, .m22 = h, .m31 = x, .m32 = y }, g.backgroundTransform());
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 1, .bottom = 1 }, g.backgroundClip());
}

test "computeUnderlayGeometry gives the visual and its background the same rectangle" {
    // No clip: the whole bounds.
    const unclipped = computeUnderlayGeometry(100, 50, 800, 600, 0, 0, 0, 0, true);
    try expectVisible(unclipped, 100, 50, 100, 50, 800, 600);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 800, .bottom = 600 }, unclipped.local_clip);

    // A clip with only one side empty is no clip either, whatever its origin.
    try std.testing.expectEqual(unclipped, computeUnderlayGeometry(100, 50, 800, 600, 5000, 5000, 10, 0, true));
    try std.testing.expectEqual(unclipped, computeUnderlayGeometry(100, 50, 800, 600, 5000, 5000, -3, 10, true));

    // A clip that cuts the bounds on the left and at the bottom.
    const partial = computeUnderlayGeometry(100, 50, 800, 600, 50, 100, 500, 400, true);
    try expectVisible(partial, 100, 50, 100, 100, 450, 400);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 50, .right = 450, .bottom = 450 }, partial.local_clip);

    // A clip inside the bounds, and one around them.
    try expectVisible(computeUnderlayGeometry(100, 50, 800, 600, 300, 200, 10, 20, true), 100, 50, 300, 200, 10, 20);
    try expectVisible(computeUnderlayGeometry(100, 50, 800, 600, -10, -10, 5000, 5000, true), 100, 50, 100, 50, 800, 600);

    // Negative origins.
    try expectVisible(computeUnderlayGeometry(-300, -200, 400, 300, -100, -150, 1000, 1000, true), -300, -200, -100, -150, 200, 250);
}

test "computeUnderlayGeometry hides what is invisible, empty, or clipped away" {
    try expectHidden(computeUnderlayGeometry(10, 20, 400, 300, 0, 0, 800, 600, false));
    try expectHidden(computeUnderlayGeometry(10, 20, 400, 300, 0, 0, 0, 0, false));
    try expectHidden(computeUnderlayGeometry(10, 20, 0, 100, 0, 0, 500, 500, true));
    try expectHidden(computeUnderlayGeometry(10, 20, 100, -1, 0, 0, 0, 0, true));

    // A clip that misses the bounds hides the visual. It does not count as no clip.
    try expectHidden(computeUnderlayGeometry(100, 50, 800, 600, 1000, 50, 200, 200, true));
    try expectHidden(computeUnderlayGeometry(100, 50, 800, 600, 100, 700, 200, 200, true));
    // So does one that only touches them.
    try expectHidden(computeUnderlayGeometry(100, 50, 800, 600, 900, 50, 200, 200, true));
    try expectHidden(computeUnderlayGeometry(100, 50, 800, 600, 0, 0, 100, 50, true));
}

test "computeUnderlayGeometry does not overflow at the ends of i32" {
    const min = std.math.minInt(i32);
    const max = std.math.maxInt(i32);
    const fmax: f32 = @floatFromInt(max);

    // The far edges are past the largest i32. They are cut off there.
    const far = computeUnderlayGeometry(max - 10, max - 20, 100, 100, 0, 0, 0, 0, true);
    try std.testing.expect(far.vis_visible);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 10, .bottom = 20 }, far.local_clip);
    try std.testing.expectEqual([2]f32{ 10, 20 }, [2]f32{ far.vis_w, far.vis_h });

    // Nothing is left of bounds that start at the largest i32.
    try expectHidden(computeUnderlayGeometry(max, 0, 100, 100, 0, 0, 0, 0, true));
    try expectHidden(computeUnderlayGeometry(0, max, 100, 100, 0, 0, 0, 0, true));

    // The largest bounds, at either end.
    const low = computeUnderlayGeometry(min, min, max, max, 0, 0, 0, 0, true);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = fmax, .bottom = fmax }, low.local_clip);
    try std.testing.expectEqual([4]f32{ @floatFromInt(min), @floatFromInt(min), fmax, fmax }, [4]f32{ low.vis_x, low.vis_y, low.vis_w, low.vis_h });
    const high = computeUnderlayGeometry(0, 0, max, max, 0, 0, 0, 0, true);
    try std.testing.expectEqual([4]f32{ 0, 0, fmax, fmax }, [4]f32{ high.vis_x, high.vis_y, high.vis_w, high.vis_h });

    // A clip whose far edge is past the largest i32, and whose origin is far from the bounds'.
    const wide = computeUnderlayGeometry(min, min, max, max, max - 5, max - 5, max, max, true);
    try expectHidden(wide);
    const across = computeUnderlayGeometry(min, 0, max, 10, -100, 5, max, max, true);
    try std.testing.expect(across.vis_visible);
    // min + max is -1: the bounds end there, and the clip starts at -100.
    try std.testing.expectEqual([4]f32{ -100, 5, 99, 5 }, [4]f32{ across.vis_x, across.vis_y, across.vis_w, across.vis_h });
    try std.testing.expectEqual(@as(f32, 5), across.local_clip.top);
    try std.testing.expectEqual(@as(f32, 10), across.local_clip.bottom);
    // Both edges are about 2^31 from the bounds' origin, where a float has steps of 128.
    try std.testing.expect(across.local_clip.left < across.local_clip.right);
    try std.testing.expectEqual(@as(f32, 2147483648.0), across.local_clip.right);

    // A clip at the lowest corner, where the difference of the origins does not fit in 32 bits.
    try expectHidden(computeUnderlayGeometry(max - 100, max - 100, 50, 50, min, min, 10, 10, true));
    try expectHidden(computeUnderlayGeometry(min, min, 50, 50, max - 1, max - 1, max, max, true));
    const corner = computeUnderlayGeometry(min, min, 50, 50, min, min, 10, 10, true);
    try std.testing.expectEqual(D2D_RECT_F{ .left = 0, .top = 0, .right = 10, .bottom = 10 }, corner.local_clip);
    try std.testing.expectEqual([2]f32{ 10, 10 }, [2]f32{ corner.vis_w, corner.vis_h });

    // Wide bounds spanning more than maxInt(i32) (i64 extent) intersected with a valid clip.
    const wide_span = computeUnderlayGeometry(min, 0, @as(i64, 1024) - min, 10, 0, 0, 512, 10, true);
    try std.testing.expect(wide_span.vis_visible);
    try std.testing.expectEqual([4]f32{ 0, 0, 512, 10 }, [4]f32{ wide_span.vis_x, wide_span.vis_y, wide_span.vis_w, wide_span.vis_h });

    // Float32 local-clip collapse (origin > 2^24 away from a 1px clip): both axes hide the
    // background too, matching Go's computeUnderlayGeometry.
    try expectHidden(computeUnderlayGeometry(-16_777_216, 0, 16_777_224, 10, 0, 0, 1, 10, true));
    try expectHidden(computeUnderlayGeometry(0, -16_777_216, 10, 16_777_224, 0, 0, 10, 1, true));
}
