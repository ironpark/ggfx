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

/// Computes the visual-local clip rectangle for an underlay visual positioned at
/// `(bx, by)` with size `(bw, bh)` and optional surface-space clip `(cx, cy, cw, ch)`.
/// When `visible` is false or the effective region is empty, returns a zero-area clip
/// `{0, 0, 0, 0}` so DirectComposition hides the visual cleanly while keeping it attached
/// in the visual tree below the swapchain visual.
pub fn computeUnderlayLocalClip(
    bx: i32,
    by: i32,
    bw: i32,
    bh: i32,
    cx: i32,
    cy: i32,
    cw: i32,
    ch: i32,
    visible: bool,
) D2D_RECT_F {
    if (!visible or bw <= 0 or bh <= 0) {
        return .{ .left = 0, .top = 0, .right = 0, .bottom = 0 };
    }
    const fbw: f32 = @floatFromInt(bw);
    const fbh: f32 = @floatFromInt(bh);
    if (cw <= 0 or ch <= 0) {
        return .{ .left = 0, .top = 0, .right = fbw, .bottom = fbh };
    }
    // Use i64 arithmetic to avoid signed 32-bit overflow on large/negative coordinates.
    const rel_x0: i64 = @as(i64, cx) - @as(i64, bx);
    const rel_y0: i64 = @as(i64, cy) - @as(i64, by);
    const rel_x1: i64 = rel_x0 + @as(i64, cw);
    const rel_y1: i64 = rel_y0 + @as(i64, ch);

    const cl_x0 = @max(@as(i64, 0), rel_x0);
    const cl_y0 = @max(@as(i64, 0), rel_y0);
    const cl_x1 = @min(@as(i64, bw), rel_x1);
    const cl_y1 = @min(@as(i64, bh), rel_y1);

    if (cl_x1 <= cl_x0 or cl_y1 <= cl_y0) {
        return .{ .left = 0, .top = 0, .right = 0, .bottom = 0 };
    }
    return .{
        .left = @floatFromInt(cl_x0),
        .top = @floatFromInt(cl_y0),
        .right = @floatFromInt(cl_x1),
        .bottom = @floatFromInt(cl_y1),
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
        SetTransform: PlaceholderFn,
        SetTransformParent: PlaceholderFn,
        SetEffect: PlaceholderFn,
        SetBitmapInterpolationMode: PlaceholderFn,
        SetBorderMode: PlaceholderFn,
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
