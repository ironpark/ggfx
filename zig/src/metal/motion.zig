//! Compositor-driven layers: a spinner, a caret that blinks, a part of an animated picture, shown
//! as Core Animation sublayers over a swap chain's layer and moved by keyframe animations the
//! window server runs. While only such layers move, the app submits nothing to the GPU. Loops
//! (`abi.NativeLoop`) are layers with one track. Matches Go `motion_macos.go`.

const std = @import("std");
const Allocator = std.mem.Allocator;
const abi = @import("../abi.zig");
const dynlib = @import("../dynlib.zig");
const errors = @import("../errors.zig");
const sync = @import("../sync.zig");
const objc = @import("objc.zig");
const cf = @import("cf.zig");
const iosurface = @import("iosurface.zig");

const Error = errors.Error;
const Id = objc.Id;
const Class = objc.Class;
const Sel = objc.Sel;

/// Most keyed sprites (`sprite_id != 0`) whose images a manager keeps for reuse.
pub const max_cached_sprites: usize = 32;
/// Maximum total bytes of cached keyed sprites in `sprite_cache`.
pub const max_cached_sprite_bytes: u64 = 32 * 1024 * 1024;
/// Most keyed flip books (`sprite_id != 0`) whose atlases a manager keeps for reuse.
pub const max_cached_books: usize = 32;
/// Maximum total bytes of cached keyed flip-book atlases in `book_cache`.
pub const max_cached_book_bytes: u64 = 64 * 1024 * 1024;

/// How far apart, in seconds, two starts of the same track may be for the one running to go on.
const begin_tolerance: f64 = 0.004;

/// How long before the end of a pass, as a part of it, a step to the last value is taken. Core
/// Animation works out what a track that holds stays at from a moment just short of the end of
/// its last pass, when a step at the very end has not been taken yet.
const step_end: f64 = 1e-6;

const prop_count: usize = abi.motion_property_count;

const CGPoint = extern struct { x: f64, y: f64 };
const CGRect = extern struct { origin: CGPoint, size: objc.CGSize };

const CGColorRef = ?*anyopaque;

/// The key path each property is animated and set by.
const key_path_names = [prop_count][]const u8{
    "opacity",
    "transform.translation.x",
    "transform.translation.y",
    "transform.scale",
    "transform.scale.x",
    "transform.scale.y",
    "transform.rotation.z",
    // A frame of a flip book is a part of the one image its frames lie in.
    "contentsRect",
};

/// The value each property has with no track: opaque, unmoved, unscaled, unturned, at the first
/// frame.
const rest = [prop_count]f64{ 1, 0, 0, 1, 1, 1, 0, 0 };

/// How the frames of a flip book lie in one image: `count` frames of `w` by `h` pixels in rows
/// of `cols`, each with one pixel around it that repeats its edge, so that a frame shown larger
/// or smaller than it is takes nothing from the frames beside it. No frames is no flip book.
const Grid = struct {
    count: u32 = 0,
    cols: u32 = 0,
    rows: u32 = 0,
    w: u32 = 0,
    h: u32 = 0,

    /// The grid of `n` frames of `w` by `h` pixels: the one of the fewest columns that is no
    /// higher than it is wide, or of fewer rows when that is too high. Null when there is no
    /// frame or more than `abi.motion_max_frames`, a frame has no pixels, or no grid is within
    /// `abi.motion_max_frames_side`.
    fn of(w: u32, h: u32, n: u32) ?Grid {
        const side: u64 = abi.motion_max_frames_side;
        if (w == 0 or h == 0 or n == 0 or n > abi.motion_max_frames) return null;
        const cell_w: u64 = @as(u64, w) + 2;
        const cell_h: u64 = @as(u64, h) + 2;
        if (cell_w > side or cell_h > side) return null;
        const max_cols: u64 = @min(side / cell_w, n);
        var cols: u64 = 1;
        while (cols < max_cols and cols * cell_w < (n + cols - 1) / cols * cell_h) cols += 1;
        var rows: u64 = (n + cols - 1) / cols;
        if (rows * cell_h > side) {
            cols = max_cols;
            rows = (n + cols - 1) / cols;
            if (rows * cell_h > side) return null;
        }
        return .{ .count = n, .cols = @intCast(cols), .rows = @intCast(rows), .w = w, .h = h };
    }

    fn width(self: Grid) u32 {
        return self.cols * (self.w + 2);
    }

    fn height(self: Grid) u32 {
        return self.rows * (self.h + 2);
    }

    /// Where in the image the top left pixel of frame `i` is.
    fn origin(self: Grid, i: u32) struct { x: u32, y: u32 } {
        const at = @min(i, self.count - 1);
        return .{ .x = (at % self.cols) * (self.w + 2) + 1, .y = (at / self.cols) * (self.h + 2) + 1 };
    }

    /// The part frame `i` is of the image, as a layer's `contentsRect` has it: the image is 1
    /// wide and 1 high. No flip book is the whole image.
    fn rect(self: Grid, i: u32) CGRect {
        if (self.count == 0) return .{ .origin = .{ .x = 0, .y = 0 }, .size = .{ .width = 1, .height = 1 } };
        const at = self.origin(i);
        const aw: f64 = @floatFromInt(self.width());
        const ah: f64 = @floatFromInt(self.height());
        return .{
            .origin = .{ .x = @as(f64, @floatFromInt(at.x)) / aw, .y = @as(f64, @floatFromInt(at.y)) / ah },
            .size = .{ .width = @as(f64, @floatFromInt(self.w)) / aw, .height = @as(f64, @floatFromInt(self.h)) / ah },
        };
    }
};

/// The frame a value of a track of `abi.motion_frame` is.
fn frameOf(v: f32) u32 {
    return @intFromFloat(std.math.clamp(@floor(v), 0, @as(f32, @floatFromInt(abi.motion_max_frames))));
}

/// The classes, selectors, functions and strings motion layers need beyond what `objc.zig` loads.
const Runtime = struct {
    CAGradientLayer: Class,
    CAKeyframeAnimation: Class,
    CAMediaTimingFunction: Class,
    NSNumber: Class,
    NSValue: Class,
    NSArray: Class,

    addSublayer: Sel,
    removeFromSuperlayer: Sel,
    setFrame: Sel,
    setBounds: Sel,
    setPosition: Sel,
    setAnchorPoint: Sel,
    setZPosition: Sel,
    setOpacity: Sel,
    setValue_forKeyPath: Sel,
    setGeometryFlipped: Sel,
    setMask: Sel,
    setColors: Sel,
    setLocations: Sel,
    setStartPoint: Sel,
    setEndPoint: Sel,
    setMasksToBounds: Sel,
    setAllowsGroupOpacity: Sel,
    setCornerRadius: Sel,
    setContentsScale: Sel,
    setContentsRect: Sel,
    setBackgroundColor: Sel,
    addAnimation_forKey: Sel,
    removeAnimationForKey: Sel,
    removeAllAnimations: Sel,
    animationForKey: Sel,
    animationWithKeyPath: Sel,
    setValues: Sel,
    setKeyTimes: Sel,
    setTimingFunctions: Sel,
    setCalculationMode: Sel,
    setDuration: Sel,
    setBeginTime: Sel,
    setRepeatCount: Sel,
    setAutoreverses: Sel,
    setFillMode: Sel,
    setRemovedOnCompletion: Sel,
    functionWithName: Sel,
    functionWithControlPoints: Sel,
    numberWithDouble: Sel,
    doubleValue: Sel,
    valueWithRect: Sel,
    arrayWithObjects_count: Sel,
    valueForKeyPath: Sel,

    ca_current_media_time: *const fn () callconv(.c) f64,
    cg_color_create: *const fn (cf.CGColorSpaceRef, [*]const f64) callconv(.c) CGColorRef,
    cg_color_release: *const fn (CGColorRef) callconv(.c) void,

    // NSStrings and a timing function kept for the life of the process.
    key_paths: [prop_count]Id,
    anim_keys: [prop_count]Id,
    key_bounds_width: Id,
    key_bounds_height: Id,
    fill_mode_both: Id,
    fill_mode_removed: Id,
    /// kCAAnimationDiscrete: each value until the next one's time.
    calculation_discrete: Id,
    timing_linear: Id,
};

var runtime: sync.LazyOnce(Runtime, loadRuntime) = .{};

fn loadRuntime() ?Runtime {
    const rt = objc.ensureLoaded() orelse return null;
    if (cf.ensureLoaded() == null) return null;
    var qc = dynlib.DynLib.openZ("/System/Library/Frameworks/QuartzCore.framework/QuartzCore") catch return null;
    var cg = dynlib.DynLib.openZ("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics") catch return null;

    const class = rt.objc_getClass;
    const sel = rt.sel_registerName;
    var r: Runtime = .{
        .CAGradientLayer = class("CAGradientLayer") orelse return null,
        .CAKeyframeAnimation = class("CAKeyframeAnimation") orelse return null,
        .CAMediaTimingFunction = class("CAMediaTimingFunction") orelse return null,
        .NSNumber = class("NSNumber") orelse return null,
        .NSValue = class("NSValue") orelse return null,
        .NSArray = class("NSArray") orelse return null,

        .addSublayer = sel("addSublayer:"),
        .removeFromSuperlayer = sel("removeFromSuperlayer"),
        .setFrame = sel("setFrame:"),
        .setBounds = sel("setBounds:"),
        .setPosition = sel("setPosition:"),
        .setAnchorPoint = sel("setAnchorPoint:"),
        .setZPosition = sel("setZPosition:"),
        .setOpacity = sel("setOpacity:"),
        .setValue_forKeyPath = sel("setValue:forKeyPath:"),
        .setGeometryFlipped = sel("setGeometryFlipped:"),
        .setMask = sel("setMask:"),
        .setColors = sel("setColors:"),
        .setLocations = sel("setLocations:"),
        .setStartPoint = sel("setStartPoint:"),
        .setEndPoint = sel("setEndPoint:"),
        .setMasksToBounds = sel("setMasksToBounds:"),
        .setAllowsGroupOpacity = sel("setAllowsGroupOpacity:"),
        .setCornerRadius = sel("setCornerRadius:"),
        .setContentsScale = sel("setContentsScale:"),
        .setContentsRect = sel("setContentsRect:"),
        .setBackgroundColor = sel("setBackgroundColor:"),
        .addAnimation_forKey = sel("addAnimation:forKey:"),
        .removeAnimationForKey = sel("removeAnimationForKey:"),
        .removeAllAnimations = sel("removeAllAnimations"),
        .animationForKey = sel("animationForKey:"),
        .animationWithKeyPath = sel("animationWithKeyPath:"),
        .setValues = sel("setValues:"),
        .setKeyTimes = sel("setKeyTimes:"),
        .setTimingFunctions = sel("setTimingFunctions:"),
        .setCalculationMode = sel("setCalculationMode:"),
        .setDuration = sel("setDuration:"),
        .setBeginTime = sel("setBeginTime:"),
        .setRepeatCount = sel("setRepeatCount:"),
        .setAutoreverses = sel("setAutoreverses:"),
        .setFillMode = sel("setFillMode:"),
        .setRemovedOnCompletion = sel("setRemovedOnCompletion:"),
        .functionWithName = sel("functionWithName:"),
        .functionWithControlPoints = sel("functionWithControlPoints::::"),
        .numberWithDouble = sel("numberWithDouble:"),
        .doubleValue = sel("doubleValue"),
        .valueWithRect = sel("valueWithRect:"),
        .arrayWithObjects_count = sel("arrayWithObjects:count:"),
        .valueForKeyPath = sel("valueForKeyPath:"),

        .ca_current_media_time = qc.lookup(*const fn () callconv(.c) f64, "CACurrentMediaTime") orelse return null,
        .cg_color_create = cg.lookup(*const fn (cf.CGColorSpaceRef, [*]const f64) callconv(.c) CGColorRef, "CGColorCreate") orelse return null,
        .cg_color_release = cg.lookup(*const fn (CGColorRef) callconv(.c) void, "CGColorRelease") orelse return null,

        .key_paths = undefined,
        .anim_keys = undefined,
        .key_bounds_width = objc.nsStringFromSlice("bounds.size.width"),
        .key_bounds_height = objc.nsStringFromSlice("bounds.size.height"),
        .fill_mode_both = objc.nsStringFromSlice("both"),
        .fill_mode_removed = objc.nsStringFromSlice("removed"),
        .calculation_discrete = objc.nsStringFromSlice("discrete"),
        .timing_linear = null,
    };
    inline for (key_path_names, 0..) |name, p| {
        r.key_paths[p] = objc.nsStringFromSlice(name);
        r.anim_keys[p] = objc.nsStringFromSlice("ggfx.motion." ++ name);
    }
    r.timing_linear = objc.retain(msg(Id, r.CAMediaTimingFunction, r.functionWithName, .{objc.nsStringFromSlice("linear")})) orelse return null;
    return r;
}

/// A sprite's pixels as the manager owns them: tightly packed premultiplied RGBA rows, shared by
/// the pending layers that show the same sprite.
const Sprite = struct {
    /// The sprite's name; `id` 0 is a sprite named by `sum`.
    id: u64,
    version: u64,
    width: u32,
    height: u32,
    /// Content hash of `pix`, of an unnamed sprite alone.
    sum: u64,
    pix: []u8,
    refs: u32,
    /// A flip book's: how its frames lie in the one image of them, `width` by `height`. That
    /// image is `surface`, and `pix` is empty: a book is kept once, as what its layers show.
    grid: Grid = .{},
    /// A flip book's one image, multiplied by `color`. The sprite holds a reference.
    surface: iosurface.IOSurfaceRef = null,
    color: [4]u8 = .{ 0, 0, 0, 0 },

    fn unref(self: *Sprite, gpa: Allocator) void {
        self.refs -= 1;
        if (self.refs != 0) return;
        if (self.surface != null) cf.release(self.surface);
        gpa.free(self.pix);
        gpa.destroy(self);
    }
};

/// What a sprite or a flip book with no color is multiplied by.
const untinted = [4]u8{ 255, 255, 255, 255 };

/// The color that content of `color` is multiplied by: none is white.
fn tintOf(color: [4]u8) [4]u8 {
    return if (std.mem.eql(u8, &color, &.{ 0, 0, 0, 0 })) untinted else color;
}

/// Above this layer/slot count, temporary hash maps replace linear scans in `record` and `apply`.
const linear_lookup_threshold: usize = 8;

/// Converts `src` (tightly packed premultiplied RGBA8, length a multiple of 4) into premultiplied
/// BGRA8 in `dst` (same length), multiplied by unpremultiplied RGBA8 `color`.
fn tintRowRGBAtoBGRA(dst: []u8, src: []const u8, color: [4]u8) void {
    std.debug.assert(dst.len == src.len and (src.len & 3) == 0);
    const tr: u32 = color[0];
    const tg: u32 = color[1];
    const tb: u32 = color[2];
    const ta: u32 = color[3];
    if (ta == 0) {
        @memset(dst, 0);
        return;
    }
    if (tr == 255 and tg == 255 and tb == 255 and ta == 255) {
        var i: usize = 0;
        while (i < src.len) : (i += 4) {
            const sa = src[i + 3];
            if (sa == 0) {
                dst[i..][0..4].* = .{ 0, 0, 0, 0 };
                continue;
            }
            dst[i + 0] = src[i + 2];
            dst[i + 1] = src[i + 1];
            dst[i + 2] = src[i + 0];
            dst[i + 3] = sa;
        }
        return;
    }
    var i: usize = 0;
    while (i < src.len) : (i += 4) {
        const sa: u32 = src[i + 3];
        if (sa == 0) {
            dst[i..][0..4].* = .{ 0, 0, 0, 0 };
            continue;
        }
        const sr: u32 = src[i + 0];
        const sg: u32 = src[i + 1];
        const sb: u32 = src[i + 2];
        dst[i + 0] = @intCast((sb * tb * ta + 32512) / 65025);
        dst[i + 1] = @intCast((sg * tg * ta + 32512) / 65025);
        dst[i + 2] = @intCast((sr * tr * ta + 32512) / 65025);
        dst[i + 3] = @intCast((sa * ta + 127) / 255);
    }
}

/// Packs and tints `frames` directly into a BGRA8 pixel buffer with row pitch `dst_stride` at
/// `grid.origin(i)`, duplicating each frame's already-tinted edge pixels and top/bottom rows into
/// its 1px border. Unused trailing grid cells are left untouched.
fn packTintedFrames(dst_base: [*]u8, dst_stride: usize, grid: Grid, frames: []const abi.MotionFrame, color: [4]u8) void {
    const w: usize = grid.w;
    const h: usize = grid.h;
    const row: usize = w * 4;
    const cell_row: usize = row + 8;
    std.debug.assert(frames.len == grid.count);
    std.debug.assert(dst_stride >= @as(usize, grid.width()) * 4);
    for (frames, 0..) |fr, i| {
        const at = grid.origin(@intCast(i));
        const cell_x: usize = (@as(usize, at.x) - 1) * 4;
        for (0..h) |y| {
            const src_line = fr.pixels.?[y * @as(usize, fr.stride) ..][0..row];
            const out = dst_base[(@as(usize, at.y) + y) * dst_stride + cell_x ..][0..cell_row];
            tintRowRGBAtoBGRA(out[4..][0..row], src_line, color);
            // Repeat the already-tinted first and last pixels into the 1px left/right border.
            out[0..4].* = out[4..][0..4].*;
            out[4 + row ..][0..4].* = out[row..][0..4].*;
        }
        // Repeat the already-tinted first and last rows into the 1px top/bottom border, corners included.
        const first = dst_base[@as(usize, at.y) * dst_stride + cell_x ..][0..cell_row];
        const last = dst_base[(@as(usize, at.y) + h - 1) * dst_stride + cell_x ..][0..cell_row];
        @memcpy(dst_base[(@as(usize, at.y) - 1) * dst_stride + cell_x ..][0..cell_row], first);
        @memcpy(dst_base[(@as(usize, at.y) + h) * dst_stride + cell_x ..][0..cell_row], last);
    }
}

/// Returns a +1 BGRA IOSurface holding `frames` packed into `grid` with 1px clamped borders and
/// multiplied by `color`, without an intermediate RGBA atlas allocation. Unused trailing grid
/// cells remain zero-initialized by the IOSurface backing pages. The caller releases it.
fn tintedFramesSurface(grid: Grid, frames: []const abi.MotionFrame, color: [4]u8, color_space: u32) iosurface.IOSurfaceRef {
    const cff = cf.ensureLoaded() orelse return null;
    const aw = grid.width();
    const ah = grid.height();
    if (aw == 0 or ah == 0 or frames.len != grid.count) return null;
    const surface = iosurface.createBGRA(aw, ah, color_space) orelse return null;
    const px = iosurface.lock(surface) orelse {
        cff.cf_release(surface);
        return null;
    };
    if (px.stride < @as(usize, aw) * 4) {
        iosurface.unlock(surface);
        cff.cf_release(surface);
        return null;
    }
    packTintedFrames(px.base, px.stride, grid, frames, color);
    iosurface.unlock(surface);
    return surface;
}

/// Returns a +1 IOSurface of the `w` by `h` premultiplied RGBA pixels `pix`, in rows of `w`,
/// multiplied by `color`, or null when none can be made. The caller releases it.
///
/// A layer shows an IOSurface as the window server has it, which matches its colors to the
/// display on the GPU. A CGImage it would first draw again in this process, to convert its
/// colors on the CPU, and keep two copies more of.
fn tintedSurface(pix: []const u8, width: u32, height: u32, color: [4]u8, color_space: u32) iosurface.IOSurfaceRef {
    const cff = cf.ensureLoaded() orelse return null;
    const w: usize = width;
    const h: usize = height;
    if (w == 0 or h == 0) return null;
    const surface = iosurface.createBGRA(width, height, color_space) orelse return null;
    const px = iosurface.lock(surface) orelse {
        cff.cf_release(surface);
        return null;
    };
    if (px.stride < w * 4) {
        iosurface.unlock(surface);
        cff.cf_release(surface);
        return null;
    }
    // Premultiplied BGRA of the pixels multiplied by the tint: a white premultiplied mask
    // (r==g==b==a) comes out as the tint by its alpha, and colored pixels keep their own
    // colors.
    for (0..h) |y| {
        tintRowRGBAtoBGRA(px.base[y * px.stride ..][0 .. w * 4], pix[y * w * 4 ..][0 .. w * 4], color);
    }
    iosurface.unlock(surface);
    return surface;
}

/// A track as `setPending` recorded it. Two tracks with the same `shape` are the same motion,
/// whenever each starts.
const Track = struct {
    prop: u8,
    /// One value: no motion.
    values: []f32,
    /// As many as `values`, unless there is one.
    times: []f32,
    /// One fewer than `values`.
    eases: []abi.MotionEase,
    duration: f64,
    repeat: f64,
    alternate: bool,
    hold: bool,
    keep_phase: bool,
    /// When the first pass starts, on the host's clock (CACurrentMediaTime).
    begin: f64,
    /// A hash of every field but `begin`.
    shape: u64,

    fn constant(self: *const Track) bool {
        return self.values.len == 1;
    }
};

/// A layer as `setPending` recorded it.
const Layer = struct {
    id: u64,
    parent: u64,
    frame: abi.Rect,
    clip: abi.Rect,
    clip_radius: f32,
    clip_fade: [4]f32,
    scale: f64,
    anchor_x: f32,
    anchor_y: f32,
    content: u32,
    color: [4]u8,
    corner_radius: f32,
    sprite: ?*Sprite,
    tracks: []Track,
};

const SpriteKey = struct {
    sprite_id: u64 = 0,
    version: u64 = 0,
    width: u32 = 0,
    height: u32 = 0,
    color: [4]u8 = .{ 0, 0, 0, 0 },
    /// How many frames the image holds, for a flip book's; `width` and `height` are then a
    /// frame's.
    frames: u32 = 0,
};

const ContentKey = struct {
    content: u32,
    sprite: SpriteKey = .{},
    /// The sprite's content hash, set only when `sprite_id == 0`: an unkeyed sprite is
    /// identified by its pixels, so new pixels refresh the layer and the same pixels do not.
    sprite_sum: u64 = 0,
    color: [4]u8 = .{ 0, 0, 0, 0 },
    corner_radius: f64 = 0,
    /// The address of a flip book's image, which the layer that shows it holds: a book made
    /// again under its name is another image.
    book: usize = 0,
};

const ResidentKey = struct {
    id: u64,
    version: u64,
};

const RankedSprite = struct {
    sprite: *Sprite,
    rank: u64,
};

const KeyedSpriteKey = struct {
    id: u64,
    version: u64,
    width: u32,
    height: u32,
};

const KeyedSpriteTintedKey = struct {
    id: u64,
    version: u64,
    width: u32,
    height: u32,
    color: [4]u8,
};

const ResidentSpriteTintedKey = struct {
    id: u64,
    version: u64,
    color: [4]u8,
};

const UnkeyedSpriteKey = struct {
    sum: u64,
    width: u32,
    height: u32,
};

const KeyedBookKey = struct {
    id: u64,
    version: u64,
    grid: Grid,
    color: [4]u8,
};

const UnkeyedBookKey = struct {
    sum: u64,
    grid: Grid,
    color: [4]u8,
};

const ResidentBookKey = struct {
    id: u64,
    version: u64,
    color: [4]u8,
};

const ResidentBookCountedKey = struct {
    id: u64,
    version: u64,
    color: [4]u8,
    count: u32,
};

/// Temporary O(1) lookup tables used during `Manager.record()` when `layers.len` exceeds
/// `linear_lookup_threshold`, preserving exact `[next, self.pending]` first-match precedence via
/// monotonic ranks. Backed by `record`'s scratch arena so all memory is freed on return.
const RecordIndex = struct {
    const pending_rank_base: u64 = @as(u64, 1) << 63;

    sa: Allocator,
    sprites_seeded: bool = false,
    books_seeded: bool = false,

    keyed_sprite_pix: std.AutoHashMapUnmanaged(KeyedSpriteKey, RankedSprite) = .empty,
    keyed_sprite_surf: std.AutoHashMapUnmanaged(KeyedSpriteTintedKey, RankedSprite) = .empty,
    resident_sprite_pix: std.AutoHashMapUnmanaged(ResidentKey, RankedSprite) = .empty,
    resident_sprite_surf: std.AutoHashMapUnmanaged(ResidentSpriteTintedKey, RankedSprite) = .empty,
    unkeyed_sprite: std.AutoHashMapUnmanaged(UnkeyedSpriteKey, RankedSprite) = .empty,

    keyed_book: std.AutoHashMapUnmanaged(KeyedBookKey, RankedSprite) = .empty,
    unkeyed_book: std.AutoHashMapUnmanaged(UnkeyedBookKey, RankedSprite) = .empty,
    resident_book_any: std.AutoHashMapUnmanaged(ResidentBookKey, RankedSprite) = .empty,
    resident_book_counted: std.AutoHashMapUnmanaged(ResidentBookCountedKey, RankedSprite) = .empty,

    fn putEarlier(map: anytype, alloc: Allocator, key: anytype, sprite: *Sprite, rank: u64) Error!void {
        const gop = map.getOrPut(alloc, key) catch return error.OutOfMemory;
        if (!gop.found_existing or rank < gop.value_ptr.rank) {
            gop.value_ptr.* = .{ .sprite = sprite, .rank = rank };
        }
    }

    fn pickEarlier(a: ?RankedSprite, b: ?RankedSprite) ?*Sprite {
        if (a) |va| {
            if (b) |vb| return if (va.rank <= vb.rank) va.sprite else vb.sprite;
            return va.sprite;
        }
        if (b) |vb| return vb.sprite;
        return null;
    }

    fn indexSprite(self: *RecordIndex, sprite: *Sprite, rank: u64) Error!void {
        if (sprite.grid.count != 0) return;
        if (sprite.id != 0) {
            if (sprite.pix.len > 0) {
                try putEarlier(&self.keyed_sprite_pix, self.sa, KeyedSpriteKey{
                    .id = sprite.id,
                    .version = sprite.version,
                    .width = sprite.width,
                    .height = sprite.height,
                }, sprite, rank);
                try putEarlier(&self.resident_sprite_pix, self.sa, ResidentKey{
                    .id = sprite.id,
                    .version = sprite.version,
                }, sprite, rank);
            } else if (sprite.surface != null) {
                try putEarlier(&self.keyed_sprite_surf, self.sa, KeyedSpriteTintedKey{
                    .id = sprite.id,
                    .version = sprite.version,
                    .width = sprite.width,
                    .height = sprite.height,
                    .color = sprite.color,
                }, sprite, rank);
                try putEarlier(&self.resident_sprite_surf, self.sa, ResidentSpriteTintedKey{
                    .id = sprite.id,
                    .version = sprite.version,
                    .color = sprite.color,
                }, sprite, rank);
            }
        } else if (sprite.pix.len > 0) {
            try putEarlier(&self.unkeyed_sprite, self.sa, UnkeyedSpriteKey{
                .sum = sprite.sum,
                .width = sprite.width,
                .height = sprite.height,
            }, sprite, rank);
        }
    }

    fn indexBook(self: *RecordIndex, sprite: *Sprite, rank: u64) Error!void {
        if (sprite.grid.count == 0) return;
        if (sprite.id != 0) {
            try putEarlier(&self.keyed_book, self.sa, KeyedBookKey{
                .id = sprite.id,
                .version = sprite.version,
                .grid = sprite.grid,
                .color = sprite.color,
            }, sprite, rank);
            try putEarlier(&self.resident_book_any, self.sa, ResidentBookKey{
                .id = sprite.id,
                .version = sprite.version,
                .color = sprite.color,
            }, sprite, rank);
            try putEarlier(&self.resident_book_counted, self.sa, ResidentBookCountedKey{
                .id = sprite.id,
                .version = sprite.version,
                .color = sprite.color,
                .count = sprite.grid.count,
            }, sprite, rank);
        } else {
            try putEarlier(&self.unkeyed_book, self.sa, UnkeyedBookKey{
                .sum = sprite.sum,
                .grid = sprite.grid,
                .color = sprite.color,
            }, sprite, rank);
        }
    }

    fn ensureSprites(self: *RecordIndex, next: []const Layer, pending: []const Layer) Error!void {
        if (self.sprites_seeded) return;
        for (next, 0..) |l, i| {
            const s = l.sprite orelse continue;
            if (s.grid.count == 0) try self.indexSprite(s, @intCast(i));
        }
        for (pending, 0..) |l, i| {
            const s = l.sprite orelse continue;
            if (s.grid.count == 0) try self.indexSprite(s, pending_rank_base | @as(u64, @intCast(i)));
        }
        self.sprites_seeded = true;
    }

    fn ensureBooks(self: *RecordIndex, next: []const Layer, pending: []const Layer) Error!void {
        if (self.books_seeded) return;
        for (next, 0..) |l, i| {
            const s = l.sprite orelse continue;
            if (s.grid.count != 0) try self.indexBook(s, @intCast(i));
        }
        for (pending, 0..) |l, i| {
            const s = l.sprite orelse continue;
            if (s.grid.count != 0) try self.indexBook(s, pending_rank_base | @as(u64, @intCast(i)));
        }
        self.books_seeded = true;
    }

    fn addNext(self: *RecordIndex, sprite: *Sprite, next_idx: usize) Error!void {
        if (sprite.grid.count == 0) {
            if (self.sprites_seeded) try self.indexSprite(sprite, @intCast(next_idx));
        } else {
            if (self.books_seeded) try self.indexBook(sprite, @intCast(next_idx));
        }
    }

    fn findResidentSprite(self: *RecordIndex, next: []const Layer, pending: []const Layer, id: u64, version: u64, tint: [4]u8) Error!?*Sprite {
        try self.ensureSprites(next, pending);
        return pickEarlier(
            self.resident_sprite_pix.get(.{ .id = id, .version = version }),
            self.resident_sprite_surf.get(.{ .id = id, .version = version, .color = tint }),
        );
    }

    fn findSprite(self: *RecordIndex, next: []const Layer, pending: []const Layer, keyed: bool, id: u64, version: u64, sum: u64, w: u32, h: u32, tint: [4]u8) Error!?*Sprite {
        try self.ensureSprites(next, pending);
        if (keyed) {
            return pickEarlier(
                self.keyed_sprite_pix.get(.{ .id = id, .version = version, .width = w, .height = h }),
                self.keyed_sprite_surf.get(.{ .id = id, .version = version, .width = w, .height = h, .color = tint }),
            );
        }
        const found = self.unkeyed_sprite.get(.{ .sum = sum, .width = w, .height = h }) orelse return null;
        return found.sprite;
    }

    fn findResidentFrames(self: *RecordIndex, next: []const Layer, pending: []const Layer, id: u64, version: u64, tint: [4]u8, want_count: u32) Error!?*Sprite {
        try self.ensureBooks(next, pending);
        const found = if (want_count != 0)
            self.resident_book_counted.get(.{ .id = id, .version = version, .color = tint, .count = want_count })
        else
            self.resident_book_any.get(.{ .id = id, .version = version, .color = tint });
        return if (found) |e| e.sprite else null;
    }

    fn findFrames(self: *RecordIndex, next: []const Layer, pending: []const Layer, keyed: bool, id: u64, version: u64, sum: u64, grid: Grid, tint: [4]u8) Error!?*Sprite {
        try self.ensureBooks(next, pending);
        const found = if (keyed)
            self.keyed_book.get(.{ .id = id, .version = version, .grid = grid, .color = tint })
        else
            self.unkeyed_book.get(.{ .sum = sum, .grid = grid, .color = tint });
        return if (found) |e| e.sprite else null;
    }
};

const CachedSprite = struct {
    key: SpriteKey,
    surface: iosurface.IOSurfaceRef,
    bytes: u64,
    used: u64,
};

const CachedBook = struct {
    key: SpriteKey,
    grid: Grid,
    surface: iosurface.IOSurfaceRef,
    bytes: u64,
    used: u64,
};

/// What a slot's content layer has for one property: nothing, a value set on the layer, or an
/// animation.
const Applied = union(enum) {
    at_rest,
    /// The value, in the layer's units.
    constant: f64,
    animated: struct {
        shape: u64,
        begin: f64,
        /// The points per pixel the track's values were scaled by.
        unit: f64,
    },
};

/// The clip and content layers of one layer on the screen: the clip layer stays put and masks,
/// the content layer in it shows and moves, and holds the clip layers of the layers in this one.
const Slot = struct {
    id: u64,
    /// Tells this slot from one made where it was, once it is gone.
    serial: u64,
    clip_layer: Id,
    fade: ?Fade = null,
    content_layer: Id,
    /// The clip layer is in a layer: the content layer of the slot `parent_serial`, or the root
    /// for 0.
    attached: bool = false,
    parent_serial: u64 = 0,
    content: ?ContentKey = null,
    tracks: [prop_count]Applied = @splat(.at_rest),
    /// The grid the frame that `tracks[abi.motion_frame]` says was taken from.
    frame_grid: Grid = .{},
    used: bool = false,

    fn destroy(self: *Slot, gpa: Allocator, r: *const Runtime) void {
        if (self.content_layer != null) {
            msg(void, self.content_layer, r.removeAllAnimations, .{});
            msg(void, self.content_layer, r.removeFromSuperlayer, .{});
            objc.release(self.content_layer);
        }
        if (self.clip_layer != null) {
            msg(void, self.clip_layer, r.removeFromSuperlayer, .{});
            objc.release(self.clip_layer);
        }
        gpa.destroy(self);
    }
};

/// Sends `sel` to `obj` with `args`, through an exact C prototype built from the argument types.
inline fn msg(comptime Ret: type, obj: Id, sel: Sel, args: anytype) Ret {
    const types = @typeInfo(@TypeOf(args)).@"struct".field_types;
    return switch (types.len) {
        0 => objc.send(*const fn (Id, Sel) callconv(.c) Ret)(obj, sel),
        1 => objc.send(*const fn (Id, Sel, types[0]) callconv(.c) Ret)(obj, sel, args[0]),
        2 => objc.send(*const fn (Id, Sel, types[0], types[1]) callconv(.c) Ret)(obj, sel, args[0], args[1]),
        4 => objc.send(*const fn (Id, Sel, types[0], types[1], types[2], types[3]) callconv(.c) Ret)(obj, sel, args[0], args[1], args[2], args[3]),
        else => @compileError("msg: unsupported number of arguments"),
    };
}

fn rectEmpty(r: abi.Rect) bool {
    return r.x1 <= r.x0 or r.y1 <= r.y0;
}

fn finite(v: anytype) bool {
    return !std.math.isNan(v) and !std.math.isInf(v);
}

/// The content hash of `h` rows of `row` bytes, `stride` bytes apart.
fn spriteSum(src: [*]const u8, row: usize, h: u32, stride: usize) u64 {
    var hasher = std.hash.Wyhash.init(0x67676678);
    for (0..h) |y| hasher.update(src[y * stride ..][0..row]);
    return hasher.final();
}

/// Copies `t` out of the caller's memory into `arena`, its times and easings written out, or
/// refuses it. `host_now` is the moment of the call on the host's clock.
fn recordTrack(arena: Allocator, t: *const abi.MotionTrack, host_now: f64) Error!Track {
    const n: usize = t.count;
    const src = t.values orelse return error.InvalidArgument;
    if (n == 0 or n > abi.motion_max_keys or t.property >= abi.motion_property_count) return error.InvalidArgument;
    const values = arena.dupe(f32, src[0..n]) catch return error.OutOfMemory;
    for (values) |v| {
        if (!finite(v)) return error.InvalidArgument;
    }
    var hasher = std.hash.Wyhash.init(0x6d6f7469);
    hasher.update(&.{t.property});
    hasher.update(std.mem.sliceAsBytes(values));
    if (n == 1) {
        return .{
            .prop = t.property,
            .values = values,
            .times = &.{},
            .eases = &.{},
            .duration = 0,
            .repeat = 1,
            .alternate = false,
            .hold = false,
            .keep_phase = false,
            .begin = host_now,
            .shape = hasher.final(),
        };
    }
    if (t.duration_ns == 0 or std.math.isNan(t.repeat) or t.repeat < 0) return error.InvalidArgument;
    // A track of frames jumps from each to the next.
    if (t.property == abi.motion_frame and t.eases != null) return error.InvalidArgument;

    const times = arena.alloc(f32, n) catch return error.OutOfMemory;
    if (t.times) |given| {
        @memcpy(times, given[0..n]);
        if (times[0] != 0 or times[n - 1] != 1) return error.InvalidArgument;
        // A time that is no number is not after the one before it either.
        for (1..n) |k| {
            if (!(times[k] >= times[k - 1])) return error.InvalidArgument;
        }
    } else {
        for (times, 0..) |*at, k| at.* = @as(f32, @floatFromInt(k)) / @as(f32, @floatFromInt(n - 1));
    }

    const eases = arena.alloc(abi.MotionEase, n - 1) catch return error.OutOfMemory;
    for (eases, 0..) |*e, k| {
        e.* = .{ .kind = abi.motion_ease_linear, .x1 = 0, .y1 = 0, .x2 = 0, .y2 = 0 };
        const given = (t.eases orelse continue)[k];
        switch (given.kind) {
            abi.motion_ease_linear, abi.motion_ease_step => e.kind = given.kind,
            abi.motion_ease_bezier => {
                // As in CSS, the curve's times stay within the segment.
                if (!finite(given.x1) or !finite(given.y1) or !finite(given.x2) or !finite(given.y2)) return error.InvalidArgument;
                if (given.x1 < 0 or given.x1 > 1 or given.x2 < 0 or given.x2 > 1) return error.InvalidArgument;
                e.* = given;
            },
            else => return error.InvalidArgument,
        }
    }

    const ns: f64 = std.time.ns_per_s;
    const repeat: f64 = if (t.repeat == 0) 1 else t.repeat;
    const known_flags = abi.motion_track_alternate | abi.motion_track_hold | abi.motion_track_keep_phase;
    const flags = t.flags & known_flags;
    hasher.update(std.mem.sliceAsBytes(times));
    for (eases) |e| hasher.update(std.mem.asBytes(&e));
    hasher.update(std.mem.asBytes(&t.duration_ns));
    hasher.update(std.mem.asBytes(&repeat));
    hasher.update(&.{flags});
    return .{
        .prop = t.property,
        .values = values,
        .times = times,
        .eases = eases,
        .duration = @as(f64, @floatFromInt(t.duration_ns)) / ns,
        .repeat = repeat,
        .alternate = flags & abi.motion_track_alternate != 0,
        .hold = flags & abi.motion_track_hold != 0,
        .keep_phase = flags & abi.motion_track_keep_phase != 0,
        .begin = host_now + @as(f64, @floatFromInt(t.begin_ns)) / ns,
        .shape = hasher.final(),
    };
}

/// Core Animation's easing "easeInEaseOut", which loops pulse and hop with.
const ease_in_ease_out: abi.MotionEase = .{ .kind = abi.motion_ease_bezier, .x1 = 0.42, .y1 = 0, .x2 = 0.58, .y2 = 1 };

/// Owns the layers asked for and the Core Animation layers that show them. Every method runs with
/// the swap chain's mutex held; those that touch layers run inside a CATransaction with actions
/// disabled.
pub const Manager = struct {
    /// The allocator the first `setPending` came with; null while no layer was ever set.
    gpa: ?Allocator = null,
    root: Id = null,
    pending: []Layer = &.{},
    /// Holds `pending` and its tracks. The sprites are apart, as lists share them.
    pending_arena: ?std.heap.ArenaAllocator = null,
    /// The pending layers differ from what the layers show: the next `apply` rebuilds them.
    dirty: bool = false,
    last_px_w: u32 = 0,
    last_px_h: u32 = 0,
    cg_space: cf.CGColorSpaceRef = null,
    slots: std.ArrayList(*Slot) = .empty,
    slot_serial: u64 = 0,
    /// Images of keyed sprites, kept until evicted least recently used first or cleared.
    sprite_cache: std.ArrayList(CachedSprite) = .empty,
    sprite_cache_bytes: u64 = 0,
    /// Atlases of keyed flip books, bounded by count and total byte budget, evicted LRU.
    book_cache: std.ArrayList(CachedBook) = .empty,
    book_cache_bytes: u64 = 0,
    /// Refcounted O(1) index of keyed `(sprite_id, sprite_version)` (both non-zero) currently
    /// held across `pending`, `sprite_cache`, and `book_cache`.
    resident: std.AutoHashMapUnmanaged(ResidentKey, u32) = .empty,
    sprite_clock: u64 = 0,

    // What the manager did so far, for tests.
    slots_made: u64 = 0,
    contents_set: u64 = 0,
    animations_set: u64 = 0,
    constants_set: u64 = 0,
    sprites_built: u64 = 0,
    sprites_copied: u64 = 0,
    sprites_hashed: u64 = 0,

    /// Whether the classes and functions are there to show layers at all.
    pub fn available() bool {
        return runtime.get() != null;
    }

    /// Records `loops` as the layers the next `apply` shows: each a layer with one track, which
    /// turns, fades or moves it without end. A loop with no bounds, no period or a kind unknown
    /// shows nothing. On an error nothing changes.
    pub fn setLoops(self: *Manager, gpa: Allocator, loops: []const abi.NativeLoop) Error!void {
        var arena = std.heap.ArenaAllocator.init(gpa);
        defer arena.deinit();
        const a = arena.allocator();
        var layers: std.ArrayList(abi.MotionLayer) = .empty;
        layers.ensureTotalCapacity(a, loops.len) catch return error.OutOfMemory;
        for (loops) |*lp| {
            if (rectEmpty(lp.bounds) or lp.period_ns == 0) continue;
            const values: []const f32 = switch (lp.kind) {
                abi.native_loop_rotate => &.{ 0, 2 * std.math.pi },
                abi.native_loop_pulse => blk: {
                    const v = a.alloc(f32, 3) catch return error.OutOfMemory;
                    // An opacity that is no number pulses to nothing.
                    const low: f32 = if (std.math.isNan(lp.min_opacity)) 0 else std.math.clamp(lp.min_opacity, 0, 1);
                    v[0..3].* = .{ 1, low, 1 };
                    break :blk v;
                },
                abi.native_loop_hop => blk: {
                    const v = a.alloc(f32, 3) catch return error.OutOfMemory;
                    v[0..3].* = .{ 0, lp.hop_px, 0 };
                    break :blk v;
                },
                else => continue,
            };
            const track = a.create(abi.MotionTrack) catch return error.OutOfMemory;
            track.* = .{
                .values = values.ptr,
                .times = null,
                .eases = if (lp.kind == abi.native_loop_rotate) null else &[2]abi.MotionEase{ ease_in_ease_out, ease_in_ease_out },
                .count = @intCast(values.len),
                .property = switch (lp.kind) {
                    abi.native_loop_rotate => abi.motion_rotate,
                    abi.native_loop_pulse => abi.motion_opacity,
                    else => abi.motion_translate_y,
                },
                .flags = abi.motion_track_keep_phase,
                .reserved = 0,
                .duration_ns = lp.period_ns,
                .repeat = std.math.inf(f64),
                // A loop is `phase_ns` into its period now.
                .begin_ns = -@as(i64, @intCast(@min(lp.phase_ns, std.math.maxInt(i64)))),
            };
            var layer: abi.MotionLayer = .{
                .id = lp.id,
                .parent = 0,
                .frame = lp.bounds,
                .clip = lp.clip,
                .scale = lp.scale,
                // A loop turns about its middle.
                // The sides are what the caller says they are: as far apart as two i32 can be.
                .anchor_x = @floatCast((f(lp.bounds.x1) - f(lp.bounds.x0)) / 2),
                .anchor_y = @floatCast((f(lp.bounds.y1) - f(lp.bounds.y0)) / 2),
                .clip_radius = lp.clip_radius,
                .corner_radius = lp.corner_radius,
                .color = lp.color,
                .content = abi.motion_content_rect,
                .sprite_id = 0,
                .sprite_version = 0,
                .sprite = null,
                .sprite_width = 0,
                .sprite_height = 0,
                .sprite_stride = 0,
                .track_count = 1,
                .tracks = @ptrCast(track),
            };
            if (lp.sprite) |src| {
                if (lp.sprite_width == 0 or lp.sprite_height == 0 or lp.sprite_stride < @as(u64, lp.sprite_width) * 4) {
                    return error.InvalidArgument;
                }
                // A loop's sprite is always tinted, to nothing by a clear color.
                layer.content = abi.motion_content_none;
                if (lp.color[3] != 0) {
                    layer.content = abi.motion_content_sprite;
                    layer.sprite_id = lp.sprite_id;
                    layer.sprite = src;
                    layer.sprite_width = lp.sprite_width;
                    layer.sprite_height = lp.sprite_height;
                    layer.sprite_stride = lp.sprite_stride;
                }
            }
            layers.appendAssumeCapacity(layer);
        }
        // What a loop may hold that a layer may not is no reason to refuse the loops.
        for (layers.items) |*l| {
            if (!finite(l.scale)) l.scale = 0;
            if (!finite(l.clip_radius)) l.clip_radius = 0;
            if (!finite(l.corner_radius)) l.corner_radius = 0;
            const track: *abi.MotionTrack = @constCast(&l.tracks.?[0]);
            if (!finite(track.values.?[1])) l.track_count = 0;
        }
        // Loops were never held to have IDs of their own.
        return self.record(gpa, layers.items, .loops);
    }

    /// Records `layers` for the next `apply`, copying what is kept of them, so the caller may
    /// reuse its memory at once. A sprite's pixels are copied only when no layer pending or in
    /// `layers` holds the sprite already. A track that a pending layer of the same ID runs
    /// goes on from where it is. `error.InvalidArgument` for layers that are not well formed,
    /// `error.Unsupported` for content the driver does not show; on an error nothing changes.
    pub fn setPending(self: *Manager, gpa: Allocator, layers: []const abi.MotionLayer) Error!void {
        return self.record(gpa, layers, .layers);
    }

    /// Whether `(sprite_id, sprite_version)` (both non-zero) is currently held in `pending`,
    /// `sprite_cache`, or `book_cache`. O(1).
    pub fn hasSprite(self: *const Manager, sprite_id: u64, sprite_version: u64) bool {
        if (sprite_id == 0 or sprite_version == 0) return false;
        return (self.resident.get(.{ .id = sprite_id, .version = sprite_version }) orelse 0) > 0;
    }

    /// Frame count (> 0) of a resident flip book matching `(sprite_id, sprite_version, color)` in
    /// `pending` or `book_cache`, or 0 if none is resident.
    pub fn framesCount(self: *const Manager, sprite_id: u64, sprite_version: u64, color: [4]u8) u32 {
        if (!self.hasSprite(sprite_id, sprite_version)) return 0;
        const tint = tintOf(color);
        for (self.pending) |l| {
            const s = l.sprite orelse continue;
            if (s.grid.count != 0 and s.id == sprite_id and s.version == sprite_version and std.mem.eql(u8, &s.color, &tint)) {
                return s.grid.count;
            }
        }
        var best_used: u64 = 0;
        var best_count: u32 = 0;
        for (self.book_cache.items) |e| {
            if (e.key.sprite_id == sprite_id and e.key.version == sprite_version and std.mem.eql(u8, &e.key.color, &tint)) {
                if (best_count == 0 or e.used > best_used) {
                    best_used = e.used;
                    best_count = e.grid.count;
                }
            }
        }
        return best_count;
    }

    fn addResidentAssumeCapacity(self: *Manager, id: u64, version: u64) void {
        if (id == 0 or version == 0) return;
        const gop = self.resident.getOrPutAssumeCapacity(.{ .id = id, .version = version });
        if (gop.found_existing) {
            gop.value_ptr.* += 1;
        } else {
            gop.value_ptr.* = 1;
        }
    }

    fn addResident(self: *Manager, gpa: Allocator, id: u64, version: u64) bool {
        if (id == 0 or version == 0) return true;
        const gop = self.resident.getOrPut(gpa, .{ .id = id, .version = version }) catch return false;
        if (gop.found_existing) {
            gop.value_ptr.* += 1;
        } else {
            gop.value_ptr.* = 1;
        }
        return true;
    }

    fn removeResident(self: *Manager, id: u64, version: u64) void {
        if (id == 0 or version == 0) return;
        const key: ResidentKey = .{ .id = id, .version = version };
        if (self.resident.getPtr(key)) |cnt| {
            if (cnt.* <= 1) {
                _ = self.resident.remove(key);
            } else {
                cnt.* -= 1;
            }
        }
    }

    fn record(self: *Manager, gpa: Allocator, layers: []const abi.MotionLayer, from: enum { layers, loops }) Error!void {
        const r = runtime.get() orelse return error.Unsupported;
        self.gpa = gpa;
        if (layers.len == 0) {
            if (self.pending.len > 0 or self.slots.items.len > 0) {
                self.releasePending(gpa);
                self.dirty = true;
            }
            return;
        }
        const host_now = r.ca_current_media_time();

        var arena = std.heap.ArenaAllocator.init(gpa);
        errdefer arena.deinit();
        const a = arena.allocator();
        var scratch = std.heap.ArenaAllocator.init(gpa);
        defer scratch.deinit();
        const sa = scratch.allocator();
        const next = a.alloc(Layer, layers.len) catch return error.OutOfMemory;
        var made: usize = 0;
        errdefer for (next[0..made]) |l| {
            if (l.sprite) |s| s.unref(gpa);
        };
        // The IDs seen so far, for a parent to be one of and a layer's own not to be.
        var ids: std.AutoHashMapUnmanaged(u64, void) = .empty;
        ids.ensureTotalCapacity(sa, @intCast(layers.len)) catch return error.OutOfMemory;

        // Index previous pending layers by non-zero ID when both lists exceed the linear threshold.
        var old_by_id: std.AutoHashMapUnmanaged(u64, *const Layer) = .empty;
        const use_old_map = layers.len > linear_lookup_threshold and self.pending.len > linear_lookup_threshold;
        if (use_old_map) {
            old_by_id.ensureTotalCapacity(sa, @intCast(self.pending.len)) catch return error.OutOfMemory;
            for (self.pending) |*p| {
                if (p.id == 0) continue;
                const gop = old_by_id.getOrPutAssumeCapacity(p.id);
                if (!gop.found_existing) gop.value_ptr.* = p;
            }
        }
        var record_index_storage: RecordIndex = .{ .sa = sa };
        const record_index: ?*RecordIndex = if (layers.len > linear_lookup_threshold) &record_index_storage else null;

        for (layers, 0..) |*src, i| {
            if (src.parent != 0 and !ids.contains(src.parent)) return error.InvalidArgument;
            if (src.id != 0) {
                if (from == .layers and ids.contains(src.id)) return error.InvalidArgument;
                ids.putAssumeCapacity(src.id, {});
            }
            if (!finite(src.scale) or !finite(src.anchor_x) or !finite(src.anchor_y) or !finite(src.clip_radius) or !finite(src.corner_radius)) {
                return error.InvalidArgument;
            }
            for (src.clip_fade) |width| {
                if (!finite(width) or width < 0) return error.InvalidArgument;
            }
            if (src.track_count > prop_count or (src.track_count != 0 and src.tracks == null)) return error.InvalidArgument;

            var sprite: ?*Sprite = null;
            var content = src.content;
            switch (content) {
                abi.motion_content_none, abi.motion_content_rect => {},
                abi.motion_content_sprite => {
                    if (src.sprite == null and src.sprite_width == 0 and src.sprite_height == 0 and src.sprite_id != 0 and src.sprite_version != 0) {
                        sprite = try self.ownResidentSprite(gpa, next[0..made], src, record_index);
                    } else if (src.sprite_width == 0 or src.sprite_height == 0) {
                        // A sprite with no pixels shows nothing.
                        content = abi.motion_content_none;
                    } else {
                        sprite = try self.ownSprite(gpa, next[0..made], src, record_index);
                    }
                },
                abi.motion_content_frames => {
                    if (src.sprite == null and src.sprite_width == 0 and src.sprite_height == 0 and src.sprite_id != 0 and src.sprite_version != 0) {
                        if (src.sprite_stride > abi.motion_max_frames) return error.InvalidArgument;
                        sprite = try self.ownResidentFrames(gpa, next[0..made], src, record_index);
                    } else {
                        if (src.sprite_stride == 0 or src.sprite_stride > abi.motion_max_frames) return error.InvalidArgument;
                        if (src.sprite_width == 0 or src.sprite_height == 0) {
                            // Frames with no pixels show nothing.
                            content = abi.motion_content_none;
                        } else {
                            sprite = try self.ownFrames(gpa, next[0..made], src, record_index);
                        }
                    }
                },
                abi.motion_content_image => return error.Unsupported,
                else => return error.InvalidArgument,
            }
            next[i] = .{
                .id = src.id,
                .parent = src.parent,
                .frame = src.frame,
                .clip = src.clip,
                .clip_radius = src.clip_radius,
                .clip_fade = src.clip_fade,
                .scale = src.scale,
                .anchor_x = src.anchor_x,
                .anchor_y = src.anchor_y,
                .content = content,
                .color = src.color,
                .corner_radius = src.corner_radius,
                .sprite = sprite,
                .tracks = &.{},
            };
            made = i + 1;
            if (record_index) |idx| {
                if (sprite) |s| try idx.addNext(s, i);
            }

            // The layer this one was in the list before, whose running tracks it goes on with.
            const old: ?*const Layer = blk: {
                if (src.id != 0) {
                    if (use_old_map) break :blk old_by_id.get(src.id);
                    for (self.pending) |*p| {
                        if (p.id == src.id) break :blk p;
                    }
                } else if (i < self.pending.len and self.pending[i].id == 0) {
                    break :blk &self.pending[i];
                }
                break :blk null;
            };
            const tracks = a.alloc(Track, src.track_count) catch return error.OutOfMemory;
            var kept: usize = 0;
            var seen: [prop_count]bool = @splat(false);
            for (0..src.track_count) |j| {
                const t = &tracks[kept];
                t.* = try recordTrack(a, &src.tracks.?[j], host_now);
                if (seen[t.prop]) return error.InvalidArgument;
                seen[t.prop] = true;
                if (t.prop == abi.motion_frame) {
                    // Only a flip book has frames, and one that shows nothing none to show.
                    if (src.content != abi.motion_content_frames) return error.InvalidArgument;
                    if (content != abi.motion_content_frames) continue;
                }
                kept += 1;
                if (t.constant()) continue;
                for ((old orelse continue).tracks) |*o| {
                    if (o.prop != t.prop or o.constant() or o.shape != t.shape) continue;
                    if (t.keep_phase or @abs(t.begin - o.begin) <= begin_tolerance) t.begin = o.begin;
                    break;
                }
            }
            if (seen[abi.motion_scale] and (seen[abi.motion_scale_x] or seen[abi.motion_scale_y])) return error.InvalidArgument;
            next[i].tracks = tracks[0..kept];
        }

        // Pre-reserve residency & book cache capacity before committing so commit is infallible.
        self.resident.ensureUnusedCapacity(gpa, @intCast(next.len * 2)) catch return error.OutOfMemory;
        self.book_cache.ensureUnusedCapacity(gpa, next.len) catch return error.OutOfMemory;

        for (next) |l| {
            const s = l.sprite orelse continue;
            self.addResidentAssumeCapacity(s.id, s.version);
            if (l.content == abi.motion_content_frames and s.id != 0 and s.surface != null) {
                const key: SpriteKey = .{
                    .sprite_id = s.id,
                    .version = s.version,
                    .width = s.grid.w,
                    .height = s.grid.h,
                    .color = s.color,
                    .frames = s.grid.count,
                };
                self.cacheBookSurfaceAssumeCapacity(key, s.grid, s.surface);
            } else if (l.content == abi.motion_content_sprite and s.id != 0 and s.surface != null) {
                const key: SpriteKey = .{
                    .sprite_id = s.id,
                    .version = s.version,
                    .width = s.width,
                    .height = s.height,
                    .color = s.color,
                };
                self.touchSpriteCache(key);
            }
        }

        self.releasePending(gpa);
        self.pending = next;
        self.pending_arena = arena;
        self.dirty = true;
    }

    /// Resolves a resident keyed `motion_content_sprite` (`sprite == null`, `width == 0`,
    /// `height == 0`) from `sprite_cache` (dropping CPU copies once cached) or pending layers.
    fn ownResidentSprite(self: *Manager, gpa: Allocator, next: []const Layer, src: *const abi.MotionLayer, record_index: ?*RecordIndex) Error!*Sprite {
        const tint = tintOf(src.color);
        var best: ?*const CachedSprite = null;
        for (self.sprite_cache.items) |*e| {
            if (e.key.sprite_id == src.sprite_id and e.key.version == src.sprite_version and e.key.frames == 0 and std.mem.eql(u8, &e.key.color, &tint) and e.surface != null) {
                if (best == null or e.used > best.?.used) best = e;
            }
        }
        if (best) |e| {
            const surf = cf.retain(e.surface) orelse return error.OutOfMemory;
            const s = gpa.create(Sprite) catch {
                cf.release(surf);
                return error.OutOfMemory;
            };
            s.* = .{
                .id = e.key.sprite_id,
                .version = e.key.version,
                .width = e.key.width,
                .height = e.key.height,
                .sum = 0,
                .pix = &.{},
                .refs = 1,
                .surface = surf,
                .color = e.key.color,
            };
            return s;
        }
        if (record_index) |idx| {
            if (try idx.findResidentSprite(next, self.pending, src.sprite_id, src.sprite_version, tint)) |s| {
                s.refs += 1;
                return s;
            }
        } else {
            for ([_][]const Layer{ next, self.pending }) |list| {
                for (list) |l| {
                    const s = l.sprite orelse continue;
                    if (s.grid.count != 0 or s.id != src.sprite_id or s.version != src.sprite_version) continue;
                    if (s.pix.len > 0 or (s.surface != null and std.mem.eql(u8, &s.color, &tint))) {
                        s.refs += 1;
                        return s;
                    }
                }
            }
        }
        return error.UnknownHandle;
    }

    /// Returns a referenced copy of `src`'s sprite, sharing the copy a layer in `next` or one
    /// still pending already holds: of the same name for a keyed sprite, whose pixels are then
    /// not read, or of the same pixels.
    fn ownSprite(self: *Manager, gpa: Allocator, next: []const Layer, src: *const abi.MotionLayer, record_index: ?*RecordIndex) Error!*Sprite {
        const w = src.sprite_width;
        const h = src.sprite_height;
        const keyed = src.sprite_id != 0;
        const tint = tintOf(src.color);
        const row: usize = @as(usize, w) * 4;
        const pixels: ?[*]const u8 = if (src.sprite_stride >= @as(u64, w) * 4) src.sprite else null;
        var sum: u64 = 0;
        if (!keyed) {
            sum = spriteSum(pixels orelse return error.InvalidArgument, row, h, src.sprite_stride);
            self.sprites_hashed += 1;
        }
        if (keyed and pixels == null) {
            for (self.sprite_cache.items) |*e| {
                if (e.key.sprite_id == src.sprite_id and e.key.version == src.sprite_version and e.key.width == w and e.key.height == h and e.key.frames == 0 and std.mem.eql(u8, &e.key.color, &tint) and e.surface != null) {
                    const surf = cf.retain(e.surface) orelse return error.OutOfMemory;
                    const s = gpa.create(Sprite) catch {
                        cf.release(surf);
                        return error.OutOfMemory;
                    };
                    s.* = .{
                        .id = e.key.sprite_id,
                        .version = e.key.version,
                        .width = e.key.width,
                        .height = e.key.height,
                        .sum = 0,
                        .pix = &.{},
                        .refs = 1,
                        .surface = surf,
                        .color = e.key.color,
                    };
                    return s;
                }
            }
        }
        if (record_index) |idx| {
            if (try idx.findSprite(next, self.pending, keyed, src.sprite_id, src.sprite_version, sum, w, h, tint)) |s| {
                s.refs += 1;
                return s;
            }
        } else {
            for ([_][]const Layer{ next, self.pending }) |list| {
                for (list) |l| {
                    const s = l.sprite orelse continue;
                    if (s.grid.count != 0 or s.id != src.sprite_id or s.width != w or s.height != h) continue;
                    if (if (keyed) s.version == src.sprite_version else s.sum == sum) {
                        if (s.pix.len > 0 or (s.surface != null and std.mem.eql(u8, &s.color, &tint))) {
                            s.refs += 1;
                            return s;
                        }
                    }
                }
            }
        }
        const from = pixels orelse return error.InvalidArgument;
        const pix = gpa.alloc(u8, row * h) catch return error.OutOfMemory;
        for (0..h) |y| {
            @memcpy(pix[y * row ..][0..row], from[y * @as(usize, src.sprite_stride) ..][0..row]);
        }
        const s = gpa.create(Sprite) catch {
            gpa.free(pix);
            return error.OutOfMemory;
        };
        s.* = .{ .id = src.sprite_id, .version = src.sprite_version, .width = w, .height = h, .sum = sum, .pix = pix, .refs = 1 };
        self.sprites_copied += 1;
        return s;
    }

    /// Resolves a resident keyed `motion_content_frames` (`sprite == null`, `width == 0`,
    /// `height == 0`) from pending layers or `book_cache`.
    fn ownResidentFrames(self: *Manager, gpa: Allocator, next: []const Layer, src: *const abi.MotionLayer, record_index: ?*RecordIndex) Error!*Sprite {
        const tint = tintOf(src.color);
        const want_count = src.sprite_stride;
        if (record_index) |idx| {
            if (try idx.findResidentFrames(next, self.pending, src.sprite_id, src.sprite_version, tint, want_count)) |s| {
                s.refs += 1;
                return s;
            }
        } else {
            for ([_][]const Layer{ next, self.pending }) |list| {
                for (list) |l| {
                    const s = l.sprite orelse continue;
                    if (s.grid.count == 0 or s.id != src.sprite_id or s.version != src.sprite_version or !std.mem.eql(u8, &s.color, &tint)) continue;
                    if (want_count != 0 and s.grid.count != want_count) continue;
                    s.refs += 1;
                    return s;
                }
            }
        }
        var best: ?*const CachedBook = null;
        for (self.book_cache.items) |*e| {
            if (e.key.sprite_id == src.sprite_id and e.key.version == src.sprite_version and std.mem.eql(u8, &e.key.color, &tint) and e.surface != null) {
                if (want_count != 0 and e.grid.count != want_count) continue;
                if (best == null or e.used > best.?.used) best = e;
            }
        }
        if (best) |e| {
            const surf = cf.retain(e.surface) orelse return error.OutOfMemory;
            const s = gpa.create(Sprite) catch {
                cf.release(surf);
                return error.OutOfMemory;
            };
            s.* = .{
                .id = e.key.sprite_id,
                .version = e.key.version,
                .width = e.grid.width(),
                .height = e.grid.height(),
                .sum = 0,
                .pix = &.{},
                .refs = 1,
                .grid = e.grid,
                .surface = surf,
                .color = e.key.color,
            };
            return s;
        }
        return error.UnknownHandle;
    }

    /// Returns the referenced flip book of `src`'s frames, sharing the one a layer in `next`,
    /// `self.pending`, or `self.book_cache` already holds: of the same name for keyed frames,
    /// whose pixels are then not read, or of the same pixels. A book is the one image of its
    /// frames in the layer's color, as an IOSurface: what its layers show is all that is kept of it.
    fn ownFrames(self: *Manager, gpa: Allocator, next: []const Layer, src: *const abi.MotionLayer, record_index: ?*RecordIndex) Error!*Sprite {
        const w = src.sprite_width;
        const h = src.sprite_height;
        const n = src.sprite_stride;
        const grid = Grid.of(w, h, n) orelse return error.InvalidArgument;
        const keyed = src.sprite_id != 0;
        const tint = tintOf(src.color);
        const row: usize = @as(usize, w) * 4;
        // Every frame has its pixels, in rows wide enough, or none is read.
        const frames: ?[]const abi.MotionFrame = blk: {
            const given: [*]const abi.MotionFrame = @ptrCast(@alignCast(src.sprite orelse break :blk null));
            for (given[0..n]) |fr| {
                if (fr.pixels == null or fr.stride < row) break :blk null;
            }
            break :blk given[0..n];
        };
        var sum: u64 = 0;
        if (!keyed) {
            var hasher = std.hash.Wyhash.init(0x67676678);
            for (frames orelse return error.InvalidArgument) |fr| {
                for (0..h) |y| hasher.update(fr.pixels.?[y * @as(usize, fr.stride) ..][0..row]);
            }
            sum = hasher.final();
            self.sprites_hashed += 1;
        }
        if (record_index) |idx| {
            if (try idx.findFrames(next, self.pending, keyed, src.sprite_id, src.sprite_version, sum, grid, tint)) |s| {
                s.refs += 1;
                return s;
            }
        } else {
            for ([_][]const Layer{ next, self.pending }) |list| {
                for (list) |l| {
                    const s = l.sprite orelse continue;
                    if (s.id != src.sprite_id or !std.meta.eql(s.grid, grid) or !std.mem.eql(u8, &s.color, &tint)) continue;
                    if (if (keyed) s.version == src.sprite_version else s.sum == sum) {
                        s.refs += 1;
                        return s;
                    }
                }
            }
        }
        if (keyed) {
            const key: SpriteKey = .{
                .sprite_id = src.sprite_id,
                .version = src.sprite_version,
                .width = grid.w,
                .height = grid.h,
                .color = tint,
                .frames = grid.count,
            };
            for (self.book_cache.items) |*e| {
                if (!std.meta.eql(e.key, key) or e.surface == null) continue;
                const surf = cf.retain(e.surface) orelse return error.OutOfMemory;
                const s = gpa.create(Sprite) catch {
                    cf.release(surf);
                    return error.OutOfMemory;
                };
                s.* = .{
                    .id = src.sprite_id,
                    .version = src.sprite_version,
                    .width = grid.width(),
                    .height = grid.height(),
                    .sum = 0,
                    .pix = &.{},
                    .refs = 1,
                    .grid = grid,
                    .surface = surf,
                    .color = tint,
                };
                return s;
            }
        }
        const from = frames orelse return error.InvalidArgument;
        // Pack and tint straight into the locked BGRA IOSurface without an intermediate RGBA atlas.
        // The color space is the swap chain's when the book is shown.
        const surface = tintedFramesSurface(grid, from, tint, 1) orelse return error.OutOfMemory;
        const s = gpa.create(Sprite) catch {
            cf.release(surface);
            return error.OutOfMemory;
        };
        s.* = .{
            .id = src.sprite_id,
            .version = src.sprite_version,
            .width = grid.width(),
            .height = grid.height(),
            .sum = sum,
            .pix = &.{},
            .refs = 1,
            .grid = grid,
            .surface = surface,
            .color = tint,
        };
        self.sprites_copied += 1;
        self.sprites_built += 1;
        return s;
    }

    fn releasePending(self: *Manager, gpa: Allocator) void {
        for (self.pending) |l| {
            if (l.sprite) |s| {
                self.removeResident(s.id, s.version);
                s.unref(gpa);
            }
        }
        self.pending = &.{};
        if (self.pending_arena) |*arena| arena.deinit();
        self.pending_arena = null;
    }

    /// Whether layers, cached images or a color space are held.
    pub fn hasLayers(self: *const Manager) bool {
        return self.slots.items.len != 0 or self.root != null or self.sprite_cache.items.len != 0 or self.book_cache.items.len != 0 or self.cg_space != null;
    }

    /// Forgets the pending layers and tears down every layer and cached sprite, for a swap
    /// chain released for good.
    pub fn clear(self: *Manager) void {
        const gpa = self.gpa orelse return;
        self.releasePending(gpa);
        self.dirty = false;
        self.destroyLayers(gpa);
        self.slots.deinit(gpa);
        self.slots = .empty;
        self.sprite_cache.deinit(gpa);
        self.sprite_cache = .empty;
        self.sprite_cache_bytes = 0;
        self.book_cache.deinit(gpa);
        self.book_cache = .empty;
        self.book_cache_bytes = 0;
        self.resident.deinit(gpa);
        self.resident = .empty;
    }

    /// Tears down every layer and cached sprite, for a swap chain whose window is no longer
    /// shown, but keeps the pending layers and marks them dirty: the first present after the
    /// window returns shows them again, as nobody sets again layers that did not change. Their
    /// tracks go on from where they would be then, as their starts are kept.
    pub fn dropLayers(self: *Manager) void {
        const gpa = self.gpa orelse return;
        self.destroyLayers(gpa);
        self.dirty = self.pending.len > 0;
    }

    fn destroyLayers(self: *Manager, gpa: Allocator) void {
        self.last_px_w = 0;
        self.last_px_h = 0;
        if (!self.hasLayers()) return;
        const r = runtime.get() orelse return;
        const pool = objc.autoreleasePoolPush();
        defer objc.autoreleasePoolPop(pool);
        for (self.slots.items) |s| s.destroy(gpa, r);
        self.slots.clearRetainingCapacity();
        if (self.root != null) {
            msg(void, self.root, r.removeFromSuperlayer, .{});
            objc.release(self.root);
            self.root = null;
        }
        for (self.sprite_cache.items) |e| {
            self.removeResident(e.key.sprite_id, e.key.version);
            cf.release(e.surface);
        }
        self.sprite_cache.clearRetainingCapacity();
        self.sprite_cache_bytes = 0;
        for (self.book_cache.items) |e| {
            self.removeResident(e.key.sprite_id, e.key.version);
            cf.release(e.surface);
        }
        self.book_cache.clearRetainingCapacity();
        self.book_cache_bytes = 0;
        if (self.cg_space) |cs| {
            cf.releaseCGColorSpace(cs);
            self.cg_space = null;
        }
    }

    fn touchSpriteCache(self: *Manager, key: SpriteKey) void {
        for (self.sprite_cache.items) |*e| {
            if (!std.meta.eql(e.key, key)) continue;
            self.sprite_clock += 1;
            e.used = self.sprite_clock;
            return;
        }
    }

    fn cacheSpriteSurface(self: *Manager, gpa: Allocator, key: SpriteKey, surface: iosurface.IOSurfaceRef) void {
        if (key.sprite_id == 0 or surface == null) return;
        const cff = cf.ensureLoaded() orelse return;
        for (self.sprite_cache.items) |*e| {
            if (!std.meta.eql(e.key, key)) continue;
            self.sprite_clock += 1;
            e.used = self.sprite_clock;
            return;
        }
        const bytes: u64 = @as(u64, key.width) * @as(u64, key.height) * 4;
        if (bytes > max_cached_sprite_bytes) return;
        while (self.sprite_cache.items.len >= max_cached_sprites or (self.sprite_cache.items.len > 0 and self.sprite_cache_bytes + bytes > max_cached_sprite_bytes)) {
            self.evictLeastRecentlyUsed();
        }
        self.resident.ensureUnusedCapacity(gpa, 1) catch return;
        self.sprite_clock += 1;
        self.sprite_cache.append(gpa, .{ .key = key, .surface = surface, .bytes = bytes, .used = self.sprite_clock }) catch return;
        _ = cff.cf_retain(surface);
        self.sprite_cache_bytes += bytes;
        self.addResidentAssumeCapacity(key.sprite_id, key.version);
    }

    fn cacheBookSurfaceAssumeCapacity(self: *Manager, key: SpriteKey, grid: Grid, surface: iosurface.IOSurfaceRef) void {
        if (key.sprite_id == 0 or surface == null) return;
        const cff = cf.ensureLoaded() orelse return;
        for (self.book_cache.items) |*e| {
            if (!std.meta.eql(e.key, key)) continue;
            self.sprite_clock += 1;
            e.used = self.sprite_clock;
            if (e.surface != surface) {
                _ = cff.cf_retain(surface);
                cf.release(e.surface);
                e.surface = surface;
            }
            return;
        }
        const bytes: u64 = @as(u64, grid.width()) * @as(u64, grid.height()) * 4;
        if (bytes > max_cached_book_bytes) return;
        while (self.book_cache.items.len >= max_cached_books or (self.book_cache.items.len > 0 and self.book_cache_bytes + bytes > max_cached_book_bytes)) {
            self.evictLeastRecentlyUsedBook();
        }
        self.sprite_clock += 1;
        _ = cff.cf_retain(surface);
        self.book_cache.appendAssumeCapacity(.{ .key = key, .grid = grid, .surface = surface, .bytes = bytes, .used = self.sprite_clock });
        self.book_cache_bytes += bytes;
        self.addResidentAssumeCapacity(key.sprite_id, key.version);
    }

    fn cacheBookSurface(self: *Manager, gpa: Allocator, key: SpriteKey, grid: Grid, surface: iosurface.IOSurfaceRef) void {
        if (key.sprite_id == 0 or surface == null) return;
        self.resident.ensureUnusedCapacity(gpa, 1) catch return;
        self.book_cache.ensureUnusedCapacity(gpa, 1) catch return;
        self.cacheBookSurfaceAssumeCapacity(key, grid, surface);
    }

    /// Returns a +1 IOSurface of `sprite` multiplied by `key.color`, from the cache when the
    /// sprite is keyed, or null when none can be made. The caller releases it.
    fn surfaceForSprite(self: *Manager, gpa: Allocator, key: SpriteKey, sprite: *const Sprite, color_space: u32) iosurface.IOSurfaceRef {
        const cff = cf.ensureLoaded() orelse return null;
        if (key.sprite_id != 0) {
            for (self.sprite_cache.items) |*e| {
                if (!std.meta.eql(e.key, key)) continue;
                self.sprite_clock += 1;
                e.used = self.sprite_clock;
                return cff.cf_retain(e.surface);
            }
        }
        const surface = tintedSurface(sprite.pix, sprite.width, sprite.height, key.color, color_space) orelse return null;
        self.sprites_built += 1;
        if (key.sprite_id != 0) {
            const bytes: u64 = @as(u64, key.width) * @as(u64, key.height) * 4;
            if (bytes <= max_cached_sprite_bytes) {
                while (self.sprite_cache.items.len >= max_cached_sprites or (self.sprite_cache.items.len > 0 and self.sprite_cache_bytes + bytes > max_cached_sprite_bytes)) {
                    self.evictLeastRecentlyUsed();
                }
                if (self.resident.ensureUnusedCapacity(gpa, 1)) |_| {
                    self.sprite_clock += 1;
                    if (self.sprite_cache.append(gpa, .{ .key = key, .surface = surface, .bytes = bytes, .used = self.sprite_clock })) |_| {
                        _ = cff.cf_retain(surface);
                        self.sprite_cache_bytes += bytes;
                        self.addResidentAssumeCapacity(key.sprite_id, key.version);
                    } else |_| {}
                } else |_| {}
            }
        }
        return surface;
    }

    /// Releases the least recently used cached sprite. A layer showing it keeps its own
    /// reference.
    fn evictLeastRecentlyUsed(self: *Manager) void {
        if (self.sprite_cache.items.len == 0) return;
        var oldest: usize = 0;
        for (self.sprite_cache.items, 0..) |e, i| {
            if (e.used < self.sprite_cache.items[oldest].used) oldest = i;
        }
        const evicted = self.sprite_cache.items[oldest];
        self.sprite_cache_bytes -= evicted.bytes;
        self.removeResident(evicted.key.sprite_id, evicted.key.version);
        cf.release(evicted.surface);
        _ = self.sprite_cache.swapRemove(oldest);
    }

    /// Releases the least recently used cached flip-book atlas. A layer showing it keeps its own
    /// reference.
    fn evictLeastRecentlyUsedBook(self: *Manager) void {
        if (self.book_cache.items.len == 0) return;
        var oldest: usize = 0;
        for (self.book_cache.items, 0..) |e, i| {
            if (e.used < self.book_cache.items[oldest].used) oldest = i;
        }
        const evicted = self.book_cache.items[oldest];
        self.book_cache_bytes -= evicted.bytes;
        self.removeResident(evicted.key.sprite_id, evicted.key.version);
        cf.release(evicted.surface);
        _ = self.book_cache.swapRemove(oldest);
    }

    fn findSlot(self: *Manager, id: u64) ?*Slot {
        for (self.slots.items) |s| {
            if (s.id == id and !s.used) return s;
        }
        return null;
    }

    /// Makes `host`'s sublayers show the pending layers, inside the caller's CATransaction.
    /// `px_w` x `px_h` is the size in pixels of what `host` shows.
    pub fn apply(self: *Manager, host: Id, px_w: u32, px_h: u32, color_space: u32) void {
        if (!self.dirty and px_w == self.last_px_w and px_h == self.last_px_h) return;
        if (!self.dirty and self.slots.items.len == 0) {
            self.last_px_w = px_w;
            self.last_px_h = px_h;
            return;
        }
        const gpa = self.gpa orelse return;
        const r = runtime.get() orelse return;
        const pool = objc.autoreleasePoolPush();
        defer objc.autoreleasePoolPop(pool);

        if (self.pending.len == 0) {
            self.dirty = false;
            self.last_px_w = px_w;
            self.last_px_h = px_h;
            for (self.slots.items) |s| s.destroy(gpa, r);
            self.slots.clearRetainingCapacity();
            if (self.root != null) {
                msg(void, self.root, r.removeFromSuperlayer, .{});
                objc.release(self.root);
                self.root = null;
            }
            return;
        }

        // Out of memory or of layers, the layers stay dirty and the next present tries again.
        var next: std.ArrayList(*Slot) = .empty;
        next.ensureTotalCapacity(gpa, self.pending.len) catch return;
        if (self.root == null) {
            const root = objc.retain(newLayer()) orelse {
                next.deinit(gpa);
                return;
            };
            msg(void, root, r.setGeometryFlipped, .{@as(u8, 1)});
            msg(void, root, r.setMasksToBounds, .{@as(u8, 1)});
            msg(void, host, r.addSublayer, .{root});
            self.root = root;
        }
        self.dirty = false;
        self.last_px_w = px_w;
        self.last_px_h = px_h;

        if (self.cg_space == null) self.cg_space = cf.createCGColorSpace(color_space);
        const cs = self.cg_space;

        // How pixels map to the host layer's points.
        var scale = self.pending[0].scale;
        if (scale <= 0) scale = 1;
        var bounds: CGRect = .{ .origin = .{ .x = 0, .y = 0 }, .size = .{
            .width = layerNumber(r, host, r.key_bounds_width),
            .height = layerNumber(r, host, r.key_bounds_height),
        } };
        if (bounds.size.width <= 0 or bounds.size.height <= 0) {
            if (px_w > 0 and px_h > 0) {
                bounds.size = .{ .width = @as(f64, @floatFromInt(px_w)) / scale, .height = @as(f64, @floatFromInt(px_h)) / scale };
            }
        }
        var sx: f64 = 1.0 / scale;
        var sy: f64 = 1.0 / scale;
        if (px_w > 0 and px_h > 0 and bounds.size.width > 0 and bounds.size.height > 0) {
            sx = bounds.size.width / @as(f64, @floatFromInt(px_w));
            sy = bounds.size.height / @as(f64, @floatFromInt(px_h));
        }

        msg(void, self.root, r.setFrame, .{bounds});

        // Build temporary O(1) lookup indexes for placed parents and existing slots when counts
        // exceed `linear_lookup_threshold`. On OOM, fall back gracefully to linear scans.
        var placed_by_id: std.AutoHashMapUnmanaged(u64, *Slot) = .empty;
        defer placed_by_id.deinit(gpa);
        var use_placed_map = false;
        if (self.pending.len > linear_lookup_threshold) {
            for (self.pending) |l| {
                if (l.parent != 0) {
                    if (placed_by_id.ensureTotalCapacity(gpa, @intCast(self.pending.len))) |_| {
                        use_placed_map = true;
                    } else |_| {}
                    break;
                }
            }
        }

        const slot_list_end: u32 = std.math.maxInt(u32);
        var slots_by_id: std.AutoHashMapUnmanaged(u64, u32) = .empty;
        defer slots_by_id.deinit(gpa);
        var slot_next: []u32 = &.{};
        defer if (slot_next.len > 0) gpa.free(slot_next);
        var use_slot_map = false;
        if (self.pending.len > linear_lookup_threshold and
            self.slots.items.len > linear_lookup_threshold and
            self.slots.items.len < slot_list_end)
        {
            if (gpa.alloc(u32, self.slots.items.len)) |links| {
                if (slots_by_id.ensureTotalCapacity(gpa, @intCast(self.slots.items.len))) |_| {
                    slot_next = links;
                    var j = self.slots.items.len;
                    while (j > 0) {
                        j -= 1;
                        const id = self.slots.items[j].id;
                        if (id == 0) {
                            slot_next[j] = slot_list_end;
                            continue;
                        }
                        const gop = slots_by_id.getOrPutAssumeCapacity(id);
                        slot_next[j] = if (gop.found_existing) gop.value_ptr.* else slot_list_end;
                        gop.value_ptr.* = @intCast(j);
                    }
                    use_slot_map = true;
                } else |_| {
                    gpa.free(links);
                }
            } else |_| {}
        }

        for (self.slots.items) |s| s.used = false;
        for (self.pending, 0..) |*l, i| {
            // The slot of the layer this one is in, placed earlier in this pass.
            var parent: ?*Slot = null;
            if (l.parent != 0) {
                if (use_placed_map) {
                    parent = placed_by_id.get(l.parent);
                } else {
                    for (next.items) |p| {
                        if (p.id == l.parent) parent = p;
                    }
                }
                if (parent == null) continue;
            }
            // A layer keeps its Core Animation layers, and so its running animations, by its
            // ID; an unnamed one by its place in the list.
            var slot: ?*Slot = null;
            if (l.id != 0) {
                if (use_slot_map) {
                    if (slots_by_id.getPtr(l.id)) |head| {
                        if (head.* != slot_list_end) {
                            const idx = head.*;
                            head.* = slot_next[idx];
                            slot = self.slots.items[idx];
                            std.debug.assert(slot.?.id == l.id and !slot.?.used);
                        }
                    }
                } else {
                    slot = self.findSlot(l.id);
                }
            } else if (i < self.slots.items.len and self.slots.items[i].id == 0 and !self.slots.items[i].used) {
                slot = self.slots.items[i];
            }
            const s = slot orelse blk: {
                const made = gpa.create(Slot) catch continue;
                const clip_layer = objc.retain(newLayer());
                const content_layer = objc.retain(newLayer());
                if (clip_layer == null or content_layer == null) {
                    objc.release(clip_layer);
                    objc.release(content_layer);
                    gpa.destroy(made);
                    continue;
                }
                msg(void, content_layer, r.setAllowsGroupOpacity, .{@as(u8, 1)});
                msg(void, clip_layer, r.addSublayer, .{content_layer});
                self.slot_serial += 1;
                made.* = .{ .id = l.id, .serial = self.slot_serial, .clip_layer = clip_layer, .content_layer = content_layer };
                self.slots_made += 1;
                break :blk made;
            };
            s.id = l.id;
            s.used = true;
            next.appendAssumeCapacity(s);
            if (use_placed_map and s.id != 0) {
                placed_by_id.putAssumeCapacity(s.id, s);
            }

            const parent_serial: u64 = if (parent) |p| p.serial else 0;
            if (!s.attached or s.parent_serial != parent_serial) {
                // addSublayer takes the layer out of the one it was in.
                msg(void, if (parent) |p| p.content_layer else self.root, r.addSublayer, .{s.clip_layer});
                s.attached = true;
                s.parent_serial = parent_serial;
            }
            // Later in the list is nearer the viewer, among the layers of one parent.
            msg(void, s.clip_layer, r.setZPosition, .{@as(f64, @floatFromInt(i))});

            // No clip, radius or fade leaves the layer clipped by what holds it alone (the
            // root masks to the surface), so a hop or a turned corner is never cut to the frame.
            const faded = !std.mem.allEqual(f32, &l.clip_fade, 0);
            const has_clip = !rectEmpty(l.clip) or l.clip_radius > 0 or faded;
            msg(void, s.clip_layer, r.setMasksToBounds, .{@as(u8, @intFromBool(has_clip))});
            var clip_px: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 0, .y1 = 0 };
            var clip_frame: CGRect = .{ .origin = .{ .x = 0, .y = 0 }, .size = .{ .width = 0, .height = 0 } };
            if (has_clip) {
                clip_px = if (rectEmpty(l.clip)) l.frame else l.clip;
                clip_frame = .{
                    .origin = .{ .x = f(clip_px.x0) * sx, .y = f(clip_px.y0) * sy },
                    .size = .{ .width = (f(clip_px.x1) - f(clip_px.x0)) * sx, .height = (f(clip_px.y1) - f(clip_px.y0)) * sy },
                };
            }
            msg(void, s.clip_layer, r.setFrame, .{clip_frame});
            msg(void, s.clip_layer, r.setCornerRadius, .{@as(f64, l.clip_radius) * sx});
            const fade: ?Fade = if (faded and !rectEmpty(clip_px)) .{
                .insets = l.clip_fade,
                .width = f(clip_px.x1) - f(clip_px.x0),
                .height = f(clip_px.y1) - f(clip_px.y0),
                .size = clip_frame.size,
            } else null;
            if (!std.meta.eql(s.fade, fade)) {
                const mask: Id = if (fade) |key| key.mask(r, cs) else null;
                msg(void, s.clip_layer, r.setMask, .{mask});
                s.fade = fade;
            }

            // The content layer is placed by its anchor, the point its transform leaves alone,
            // as a frame means nothing on a layer that is turned or scaled. A layer with no
            // width or height has no anchor to speak of: its own coordinates are moved instead,
            // so that the layers in it still turn about the same point.
            const w = @max(f(l.frame.x1) - f(l.frame.x0), 0) * sx;
            const h = @max(f(l.frame.y1) - f(l.frame.y0), 0) * sy;
            const ax = @as(f64, l.anchor_x) * sx;
            const ay = @as(f64, l.anchor_y) * sy;
            var content_bounds: CGRect = .{ .origin = .{ .x = 0, .y = 0 }, .size = .{ .width = w, .height = h } };
            var anchor: CGPoint = .{ .x = 0, .y = 0 };
            if (w > 0) anchor.x = ax / w else content_bounds.origin.x = ax;
            if (h > 0) anchor.y = ay / h else content_bounds.origin.y = ay;
            msg(void, s.content_layer, r.setBounds, .{content_bounds});
            msg(void, s.content_layer, r.setAnchorPoint, .{anchor});
            msg(void, s.content_layer, r.setPosition, .{CGPoint{
                .x = (f(l.frame.x0) - f(clip_px.x0)) * sx + ax,
                .y = (f(l.frame.y0) - f(clip_px.y0)) * sy + ay,
            }});
            msg(void, s.content_layer, r.setContentsScale, .{if (l.scale > 0) l.scale else scale});

            // The content changes only when what it shows does.
            var ck: ContentKey = .{ .content = l.content };
            switch (l.content) {
                abi.motion_content_rect => {
                    ck.color = l.color;
                    ck.corner_radius = @as(f64, l.corner_radius) * sx;
                },
                abi.motion_content_sprite => {
                    const sp = l.sprite.?;
                    ck.sprite = .{
                        .sprite_id = sp.id,
                        .version = sp.version,
                        .width = sp.width,
                        .height = sp.height,
                        .color = tintOf(l.color),
                    };
                    if (sp.id == 0) ck.sprite_sum = sp.sum;
                },
                abi.motion_content_frames => {
                    const sp = l.sprite.?;
                    ck.sprite = .{
                        .sprite_id = sp.id,
                        .version = sp.version,
                        .width = sp.grid.w,
                        .height = sp.grid.h,
                        .color = sp.color,
                        .frames = sp.grid.count,
                    };
                    if (sp.id == 0) ck.sprite_sum = sp.sum;
                    // The layer shows the book's own image, and holds it while it does.
                    ck.book = @intFromPtr(sp.surface);
                },
                else => {},
            }
            if (s.content == null or !std.meta.eql(s.content.?, ck)) {
                const set_contents = objc.get().sels.setContents;
                switch (l.content) {
                    abi.motion_content_frames => {
                        const sp = l.sprite.?;
                        const surface = sp.surface;
                        iosurface.setColorSpace(surface, color_space);
                        if (sp.id != 0) {
                            self.cacheBookSurface(gpa, ck.sprite, sp.grid, surface);
                        }
                        msg(void, s.content_layer, r.setBackgroundColor, .{@as(CGColorRef, null)});
                        msg(void, s.content_layer, r.setCornerRadius, .{@as(f64, 0)});
                        msg(void, s.content_layer, set_contents, .{@as(?*anyopaque, surface)});
                    },
                    abi.motion_content_sprite => {
                        const sp = l.sprite.?;
                        const surface = if (sp.surface != null) blk: {
                            iosurface.setColorSpace(sp.surface, color_space);
                            self.cacheSpriteSurface(gpa, ck.sprite, sp.surface);
                            break :blk cf.retain(sp.surface);
                        } else self.surfaceForSprite(gpa, ck.sprite, sp, color_space);
                        msg(void, s.content_layer, r.setBackgroundColor, .{@as(CGColorRef, null)});
                        msg(void, s.content_layer, r.setCornerRadius, .{@as(f64, 0)});
                        msg(void, s.content_layer, set_contents, .{@as(?*anyopaque, surface)});
                        if (surface != null) cf.release(surface);
                    },
                    abi.motion_content_rect => {
                        msg(void, s.content_layer, set_contents, .{@as(?*anyopaque, null)});
                        const comps = [4]f64{
                            @as(f64, @floatFromInt(l.color[0])) / 255.0,
                            @as(f64, @floatFromInt(l.color[1])) / 255.0,
                            @as(f64, @floatFromInt(l.color[2])) / 255.0,
                            @as(f64, @floatFromInt(l.color[3])) / 255.0,
                        };
                        const color = r.cg_color_create(cs, &comps);
                        msg(void, s.content_layer, r.setBackgroundColor, .{color});
                        if (color != null) r.cg_color_release(color);
                        msg(void, s.content_layer, r.setCornerRadius, .{ck.corner_radius});
                    },
                    else => {
                        msg(void, s.content_layer, set_contents, .{@as(?*anyopaque, null)});
                        msg(void, s.content_layer, r.setBackgroundColor, .{@as(CGColorRef, null)});
                        msg(void, s.content_layer, r.setCornerRadius, .{@as(f64, 0)});
                    },
                }
                s.content = ck;
                self.contents_set += 1;
            }

            self.applyTracks(gpa, r, s, l, sx, sy);
        }

        for (self.slots.items) |s| {
            if (!s.used) s.destroy(gpa, r);
        }
        self.slots.deinit(gpa);
        self.slots = next;
    }

    /// Makes `s`'s content layer have `l`'s tracks: a property changes only when its track
    /// does, so a layer that moves or is given again keeps its animations where they are.
    fn applyTracks(self: *Manager, gpa: Allocator, r: *const Runtime, s: *Slot, l: *const Layer, sx: f64, sy: f64) void {
        var want: [prop_count]?*const Track = @splat(null);
        for (l.tracks) |*t| want[t.prop] = t;
        self.applyFrame(gpa, r, s, l, want[abi.motion_frame]);
        // Pass 1: remove/reset properties that no longer have a track before applying any
        // new tracks so resetting e.g. transform.scale.x/y back to 1.0 cannot clobber a
        // newly applied uniform transform.scale (or vice versa).
        for (&s.tracks, want, 0..) |*cur, wanted, p| {
            if (p == abi.motion_frame or wanted != null) continue;
            switch (cur.*) {
                .at_rest => continue,
                .animated => msg(void, s.content_layer, r.removeAnimationForKey, .{r.anim_keys[p]}),
                .constant => {},
            }
            setProperty(r, s.content_layer, p, rest[p]);
            cur.* = .at_rest;
        }
        // Pass 2: apply all active constant and animated tracks.
        for (&s.tracks, want, 0..) |*cur, wanted, p| {
            if (p == abi.motion_frame) continue;
            const t = wanted orelse continue;
            // A translation is in pixels, the layer's in points.
            const unit: f64 = switch (p) {
                abi.motion_translate_x => sx,
                abi.motion_translate_y => sy,
                else => 1,
            };
            if (t.constant()) {
                const v = @as(f64, t.values[0]) * unit;
                switch (cur.*) {
                    .constant => |have| if (have == v) continue,
                    .animated => msg(void, s.content_layer, r.removeAnimationForKey, .{r.anim_keys[p]}),
                    .at_rest => {},
                }
                setProperty(r, s.content_layer, p, v);
                cur.* = .{ .constant = v };
                self.constants_set += 1;
                continue;
            }
            switch (cur.*) {
                .animated => |have| if (have.shape == t.shape and have.begin == t.begin and have.unit == unit) continue,
                else => {},
            }
            // Out of memory, the property is tried again when the layers are next set.
            const anim = buildAnimation(gpa, r, t, unit) orelse continue;
            if (cur.* == .constant) setProperty(r, s.content_layer, p, rest[p]);
            // Adding under the same key replaces the animation that was there.
            msg(void, s.content_layer, r.addAnimation_forKey, .{ anim, r.anim_keys[p] });
            cur.* = .{ .animated = .{ .shape = t.shape, .begin = t.begin, .unit = unit } };
            self.animations_set += 1;
        }
    }

    /// Makes `s`'s content layer show the frame of `l`'s flip book that `track` says, or the
    /// first with no track: the part of the one image that the frame is. A layer of anything
    /// else shows the whole of what it has.
    fn applyFrame(self: *Manager, gpa: Allocator, r: *const Runtime, s: *Slot, l: *const Layer, track: ?*const Track) void {
        const p = abi.motion_frame;
        const cur = &s.tracks[p];
        const flips = l.content == abi.motion_content_frames;
        const grid: Grid = if (flips) l.sprite.?.grid else .{};
        const same_grid = std.meta.eql(s.frame_grid, grid);
        if (flips) if (track) |t| if (!t.constant()) {
            switch (cur.*) {
                .animated => |have| if (same_grid and have.shape == t.shape and have.begin == t.begin) return,
                else => {},
            }
            // Out of memory, the frames are tried again when the layers are next set.
            const anim = buildFrameAnimation(gpa, r, t, grid) orelse return;
            // At rest, before a track that does not hold begins and after it ends, the first
            // frame shows.
            msg(void, s.content_layer, r.setContentsRect, .{grid.rect(0)});
            msg(void, s.content_layer, r.addAnimation_forKey, .{ anim, r.anim_keys[p] });
            cur.* = .{ .animated = .{ .shape = t.shape, .begin = t.begin, .unit = 1 } };
            s.frame_grid = grid;
            self.animations_set += 1;
            return;
        };
        const held: ?f64 = if (flips) if (track) |t| @floatFromInt(frameOf(t.values[0])) else null else null;
        switch (cur.*) {
            .at_rest => if (same_grid and held == null) return,
            .constant => |have| if (same_grid and held != null and held.? == have) return,
            .animated => msg(void, s.content_layer, r.removeAnimationForKey, .{r.anim_keys[p]}),
        }
        msg(void, s.content_layer, r.setContentsRect, .{grid.rect(@intFromFloat(held orelse 0))});
        s.frame_grid = grid;
        if (held) |v| {
            cur.* = .{ .constant = v };
            self.constants_set += 1;
        } else {
            cur.* = .at_rest;
        }
    }
};

inline fn f(v: i32) f64 {
    return @floatFromInt(v);
}

/// An autoreleased animation of `t`, a track of `abi.motion_frame` whose values are the frames a
/// pass shows and whose times are when each begins to: an animation that jumps from each part of
/// the image to the next. Null out of memory.
fn buildFrameAnimation(gpa: Allocator, r: *const Runtime, t: *const Track, grid: Grid) ?Id {
    // The last value is the one before it over again, at the end of the pass: Core Animation
    // takes one time more than values for an animation that jumps.
    const n = t.values.len;
    const ids = gpa.alloc(Id, 2 * n) catch return null;
    defer gpa.free(ids);
    const values = ids[0 .. n - 1];
    const times = ids[n..];
    for (values, t.values[0 .. n - 1]) |*v, frame| {
        v.* = msg(Id, r.NSValue, r.valueWithRect, .{grid.rect(frameOf(frame))});
    }
    for (times, t.times) |*at, time| at.* = number(r, time);

    const anim = msg(Id, r.CAKeyframeAnimation, r.animationWithKeyPath, .{r.key_paths[t.prop]});
    if (anim == null) return null;
    msg(void, anim, r.setValues, .{array(r, values)});
    msg(void, anim, r.setKeyTimes, .{array(r, times)});
    msg(void, anim, r.setCalculationMode, .{r.calculation_discrete});
    setTiming(r, anim, t);
    return anim;
}

/// Gives `anim` `t`'s duration, start, passes and what it does before and after them.
fn setTiming(r: *const Runtime, anim: Id, t: *const Track) void {
    msg(void, anim, r.setDuration, .{t.duration});
    msg(void, anim, r.setBeginTime, .{t.begin});
    // With autoreverses, Core Animation counts a pass there and back as one.
    const passes = if (t.alternate) t.repeat / 2 else t.repeat;
    msg(void, anim, r.setAutoreverses, .{@as(u8, @intFromBool(t.alternate))});
    msg(void, anim, r.setRepeatCount, .{@as(f32, @floatCast(@min(passes, @as(f64, std.math.floatMax(f32)))))});
    msg(void, anim, r.setFillMode, .{if (t.hold) r.fill_mode_both else r.fill_mode_removed});
    // An animation that ended stays, to no effect unless it holds: the layer is not told, and
    // would otherwise take the track for one it never had.
    msg(void, anim, r.setRemovedOnCompletion, .{@as(u8, 0)});
}

/// A mask depends on the clip's size in both pixels and points, but not its position.
const Fade = struct {
    insets: [4]f32,
    width: f64,
    height: f64,
    size: objc.CGSize,

    fn mask(self: Fade, r: *const Runtime, cs: cf.CGColorSpaceRef) Id {
        const v = self.gradient(r, cs, self.insets[0], self.insets[1], self.height, .{ .x = 0.5, .y = 0 }, .{ .x = 0.5, .y = 1 });
        const h = self.gradient(r, cs, self.insets[2], self.insets[3], self.width, .{ .x = 0, .y = 0.5 }, .{ .x = 1, .y = 0.5 });
        if (v == null) return h;
        if (h != null) msg(void, v, r.setMask, .{h});
        return v;
    }

    fn smooth(x: f64, width: f64) f64 {
        if (x >= width) return 1;
        const t = x / width;
        return t * t * (3 - 2 * t);
    }

    // Sample each band independently so a narrow fade on a long list still has 16 segments.
    fn gradient(self: Fade, r: *const Runtime, cs: cf.CGColorSpaceRef, first: f64, last: f64, length: f64, start: CGPoint, end: CGPoint) Id {
        if (first == 0 and last == 0) return null;
        const a = @min(first / length, 1);
        const b = @min(last / length, 1);
        const steps = 16;
        var stops: [2 * (steps + 1)]f64 = undefined;
        for (0..steps + 1) |i| {
            const t = @as(f64, @floatFromInt(i)) / steps;
            stops[2 * i] = a * t;
            stops[2 * i + 1] = 1 - b * t;
        }
        std.mem.sort(f64, &stops, {}, std.sort.asc(f64));
        var colors: [stops.len]Id = undefined;
        var locations: [stops.len]Id = undefined;
        var n: usize = 0;
        defer for (colors[0..n]) |color| r.cg_color_release(color);
        for (stops, 0..) |x, i| {
            if (i != 0 and x == stops[i - 1]) continue;
            const alpha = smooth(x, a) * smooth(1 - x, b);
            colors[n] = r.cg_color_create(cs, &.{ 0, 0, 0, alpha }) orelse return null;
            locations[n] = number(r, x);
            n += 1;
        }
        const layer = msg(Id, r.CAGradientLayer, objc.get().sels.layer, .{});
        msg(void, layer, r.setFrame, .{CGRect{ .origin = .{ .x = 0, .y = 0 }, .size = self.size }});
        msg(void, layer, r.setStartPoint, .{start});
        msg(void, layer, r.setEndPoint, .{end});
        msg(void, layer, r.setColors, .{array(r, colors[0..n])});
        msg(void, layer, r.setLocations, .{array(r, locations[0..n])});
        return layer;
    }
};

/// An autoreleased CALayer.
fn newLayer() Id {
    const rt = objc.get();
    return objc.send(*const fn (Class, Sel) callconv(.c) Id)(rt.classes.CALayer, rt.sels.layer);
}

/// A number of `layer` by key path, 0 when it has none. Reading the layer's bounds whole would
/// need `objc_msgSend_stret` on x86_64.
fn layerNumber(r: *const Runtime, layer: Id, key_path: Id) f64 {
    const v = msg(Id, layer, r.valueForKeyPath, .{key_path});
    if (v == null) return 0;
    return msg(f64, v, r.doubleValue, .{});
}

fn number(r: *const Runtime, v: f64) Id {
    return msg(Id, r.NSNumber, r.numberWithDouble, .{v});
}

fn array(r: *const Runtime, items: []const Id) Id {
    return msg(Id, r.NSArray, r.arrayWithObjects_count, .{ items.ptr, items.len });
}

/// Sets the value `layer` has for the property `p` when no animation says otherwise.
fn setProperty(r: *const Runtime, layer: Id, p: usize, v: f64) void {
    if (p == abi.motion_opacity) {
        msg(void, layer, r.setOpacity, .{@as(f32, @floatCast(v))});
        return;
    }
    msg(void, layer, r.setValue_forKeyPath, .{ number(r, v), r.key_paths[p] });
}

/// An autoreleased animation of `t`, its values scaled by `unit`, which starts at `t.begin` on
/// the host's clock whenever it is added. Null out of memory.
fn buildAnimation(gpa: Allocator, r: *const Runtime, t: *const Track, unit: f64) ?Id {
    // A step is two keys at one time, the value held up to it and the value jumped to, and a
    // step to the last value a third: at most three keys a segment.
    const most = 1 + 3 * t.eases.len;
    const ids = gpa.alloc(Id, 3 * most) catch return null;
    defer gpa.free(ids);
    const values = ids[0..most];
    const times = ids[most .. 2 * most];
    const eases = ids[2 * most ..];
    var n: usize = 1;
    var last_value = @as(f64, t.values[0]) * unit;
    var last_time: f64 = t.times[0];
    values[0] = number(r, last_value);
    times[0] = number(r, last_time);
    for (t.eases, 0..) |e, i| {
        const next = @as(f64, t.values[i + 1]) * unit;
        const at: f64 = t.times[i + 1];
        if (e.kind == abi.motion_ease_step) {
            const jump = if (at >= 1) @max(last_time, 1 - step_end) else at;
            values[n] = number(r, last_value);
            values[n + 1] = number(r, next);
            times[n] = number(r, jump);
            times[n + 1] = times[n];
            eases[n - 1] = r.timing_linear;
            eases[n] = r.timing_linear;
            n += 2;
            if (jump < at) {
                values[n] = values[n - 1];
                times[n] = number(r, at);
                eases[n - 1] = r.timing_linear;
                n += 1;
            }
        } else {
            values[n] = number(r, next);
            times[n] = number(r, at);
            eases[n - 1] = if (e.kind == abi.motion_ease_bezier)
                msg(Id, r.CAMediaTimingFunction, r.functionWithControlPoints, .{ e.x1, e.y1, e.x2, e.y2 })
            else
                r.timing_linear;
            n += 1;
        }
        last_value = next;
        last_time = at;
    }

    const anim = msg(Id, r.CAKeyframeAnimation, r.animationWithKeyPath, .{r.key_paths[t.prop]});
    if (anim == null) return null;
    msg(void, anim, r.setValues, .{array(r, values[0..n])});
    msg(void, anim, r.setKeyTimes, .{array(r, times[0..n])});
    msg(void, anim, r.setTimingFunctions, .{array(r, eases[0 .. n - 1])});
    setTiming(r, anim, t);
    return anim;
}

// ---- Tests ----

const ca = @import("ca.zig");

/// A host layer 400x300 points for an 800x600 pixel surface.
fn testHost() ?ca.Layer {
    if (objc.ensureLoaded() == null) return null;
    // As in an app, AppKit is there before any layer is: loaded after Core Animation was first
    // used, it leaves CALayer without what NSView needs of it, for the tests that follow.
    _ = dynlib.DynLib.openZ("/System/Library/Frameworks/AppKit.framework/AppKit") catch return null;
    if (!Manager.available()) return null;
    const host = ca.Layer.create() orelse return null;
    const r = runtime.get().?;
    msg(void, host.id, r.setFrame, .{CGRect{ .origin = .{ .x = 0, .y = 0 }, .size = .{ .width = 400, .height = 300 } }});
    return host;
}

fn testApply(m: *Manager, host: ca.Layer) void {
    ca.Transaction.begin();
    ca.Transaction.setDisableActions(true);
    m.apply(host.id, 800, 600, 1);
    ca.Transaction.commit();
}

fn testLoop(id: u64, x: i32, kind: u32) abi.NativeLoop {
    return std.mem.zeroInit(abi.NativeLoop, .{
        .id = id,
        .bounds = abi.Rect{ .x0 = x, .y0 = 20, .x1 = x + 32, .y1 = 52 },
        .scale = 2,
        .color = [4]u8{ 255, 128, 0, 255 },
        .corner_radius = 4,
        .kind = kind,
        .period_ns = std.time.ns_per_s,
        .min_opacity = 0.4,
        .hop_px = 6,
    });
}

fn sublayerCount(layer: Id) usize {
    const rt = objc.get();
    const subs = objc.send(*const fn (Id, Sel) callconv(.c) Id)(layer, rt.sel_registerName("sublayers"));
    if (subs == null) return 0;
    return objc.send(*const fn (Id, Sel) callconv(.c) usize)(subs, rt.sel_registerName("count"));
}

test "loops keep their layers and animations by ID and leave with their loop" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);
    const r = runtime.get().?;

    var m: Manager = .{};
    defer m.clear();

    // Nothing pending: nothing is made.
    testApply(&m, host);
    try std.testing.expect(m.root == null);

    try m.setLoops(gpa, &.{ testLoop(7, 10, abi.native_loop_rotate), testLoop(9, 100, abi.native_loop_pulse), testLoop(11, 200, abi.native_loop_hop) });
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 3), m.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(host.id));
    try std.testing.expectEqual(@as(usize, 3), sublayerCount(m.root));
    try std.testing.expectEqual(@as(u64, 3), m.animations_set);
    // Each loop is one animation of the property it moves.
    for (m.slots.items, [_]u8{ abi.motion_rotate, abi.motion_opacity, abi.motion_translate_y }) |s, prop| {
        try std.testing.expect(msg(Id, s.content_layer, r.animationForKey, .{r.anim_keys[prop]}) != null);
    }
    // 800 pixels across 400 points: the loop at x=100..132 pixels lies at 50..66 points.
    try std.testing.expectEqual(@as(f64, 16), layerNumber(r, m.slots.items[1].content_layer, r.key_bounds_width));
    const pulse_layer = m.slots.items[1].content_layer;

    // The same loops moved and reordered keep their layers and their animations' phase.
    try m.setLoops(gpa, &.{ testLoop(9, 140, abi.native_loop_pulse), testLoop(7, 10, abi.native_loop_rotate), testLoop(11, 200, abi.native_loop_hop) });
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.slots_made);
    try std.testing.expectEqual(@as(u64, 3), m.animations_set);
    try std.testing.expectEqual(@as(u64, 3), m.contents_set);
    try std.testing.expectEqual(pulse_layer, m.slots.items[0].content_layer);

    // A changed motion rebuilds that loop's animation alone; a changed color its content alone.
    var faster = testLoop(9, 140, abi.native_loop_pulse);
    faster.period_ns = std.time.ns_per_s / 2;
    var recolored = testLoop(7, 10, abi.native_loop_rotate);
    recolored.color = .{ 0, 0, 255, 255 };
    try m.setLoops(gpa, &.{ faster, recolored, testLoop(11, 200, abi.native_loop_hop) });
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 4), m.animations_set);
    try std.testing.expectEqual(@as(u64, 4), m.contents_set);
    try std.testing.expectEqual(@as(u64, 3), m.slots_made);

    // A loop that goes takes its layers; an empty one or one with no period shows nothing.
    var still = testLoop(13, 300, abi.native_loop_rotate);
    still.period_ns = 0;
    try m.setLoops(gpa, &.{ testLoop(11, 200, abi.native_loop_hop), still });
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 1), m.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(m.root));

    // No loops: the root leaves the host too.
    try m.setLoops(gpa, &.{});
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 0), m.slots.items.len);
    try std.testing.expect(m.root == null);
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(host.id));
}

test "loops are applied once, again when the surface's size changes" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var m: Manager = .{};
    defer m.clear();
    try m.setLoops(gpa, &.{testLoop(1, 10, abi.native_loop_rotate)});
    testApply(&m, host);
    try std.testing.expect(!m.dirty);
    const root = m.root;

    // A present with nothing new touches no layer.
    msg(void, m.root, runtime.get().?.removeFromSuperlayer, .{});
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(host.id));
    msg(void, host.id, runtime.get().?.addSublayer, .{root});

    // A new size lays the loops out again, on the layers they have.
    ca.Transaction.begin();
    m.apply(host.id, 1600, 1200, 1);
    ca.Transaction.commit();
    try std.testing.expectEqual(@as(u64, 1), m.slots_made);
    try std.testing.expectEqual(@as(f64, 8), layerNumber(runtime.get().?, m.slots.items[0].content_layer, runtime.get().?.key_bounds_width));
}

test "loops set once come back after their layers were dropped" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var m: Manager = .{};
    defer m.clear();
    try m.setLoops(gpa, &.{ testLoop(1, 10, abi.native_loop_rotate), testLoop(2, 100, abi.native_loop_pulse) });
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 2), m.slots.items.len);

    // The window hides: the layers go, the loops stay asked for.
    m.dropLayers();
    try std.testing.expect(!m.hasLayers());
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(host.id));
    try std.testing.expect(m.dirty);

    // Its first present after it returns shows them again, with no setPending in between.
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 2), m.slots.items.len);
    try std.testing.expectEqual(@as(usize, 2), sublayerCount(m.root));

    // Released for good, nothing is left, pending or shown.
    m.clear();
    try std.testing.expect(!m.hasLayers());
    try std.testing.expectEqual(@as(usize, 0), m.pending.len);
    testApply(&m, host);
    try std.testing.expect(m.root == null);
}

test "a sprite's pixels are copied, and an unkeyed sprite is known by them" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    // 4x2 pixels in rows 20 bytes apart: the last 4 bytes of a row are not the sprite's.
    var pix: [40]u8 = @splat(200);
    var lp = testLoop(1, 10, abi.native_loop_rotate);
    lp.sprite = &pix;
    lp.sprite_width = 4;
    lp.sprite_height = 2;
    lp.sprite_stride = 20;

    var m: Manager = .{};
    defer m.clear();
    try m.setLoops(gpa, &.{ lp, lp });
    try std.testing.expectEqual(@as(u64, 1), m.sprites_copied);
    // Both loops share one copy, 4x2 pixels tight.
    const owned = m.pending[0].sprite.?;
    try std.testing.expectEqual(owned, m.pending[1].sprite.?);
    try std.testing.expectEqual(@as(usize, 32), owned.pix.len);
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 2), m.sprites_built);

    // The caller reuses its buffer: nothing pending changes.
    @memset(&pix, 10);
    try std.testing.expectEqual(@as(u8, 200), owned.pix[0]);

    // The reused buffer set again holds new pixels: the layers show them anew.
    try m.setLoops(gpa, &.{lp});
    try std.testing.expectEqual(@as(u8, 10), m.pending[0].sprite.?.pix[0]);
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.sprites_built);

    // The same pixels from another buffer are the same sprite: the copy is kept, nothing rebuilt.
    var other: [32]u8 = @splat(10);
    const kept = m.pending[0].sprite.?;
    lp.sprite = &other;
    lp.sprite_stride = 16;
    try m.setLoops(gpa, &.{lp});
    try std.testing.expectEqual(kept, m.pending[0].sprite.?);
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.sprites_built);

    // Pixels that do not fit their rows are refused, and what was pending stays.
    lp.sprite_stride = 8;
    try std.testing.expectError(error.InvalidArgument, m.setLoops(gpa, &.{lp}));
    try std.testing.expectEqual(kept, m.pending[0].sprite.?);

    // A sprite tinted with a clear color shows nothing, and is not kept.
    lp.sprite_stride = 16;
    lp.color = .{ 255, 0, 0, 0 };
    try m.setLoops(gpa, &.{lp});
    try std.testing.expect(m.pending[0].sprite == null);
    try std.testing.expectEqual(abi.motion_content_none, m.pending[0].content);
}

/// What `layer` has for the property `p`, animations apart.
fn layerProperty(r: *const Runtime, layer: Id, p: usize) f64 {
    return layerNumber(r, layer, r.key_paths[p]);
}

fn animationBegin(r: *const Runtime, s: *const Slot, p: usize) ?f64 {
    const anim = msg(Id, s.content_layer, r.animationForKey, .{r.anim_keys[p]});
    if (anim == null) return null;
    return msg(f64, anim, objc.get().sel_registerName("beginTime"), .{});
}

fn testTrack(prop: u8, values: []const f32) abi.MotionTrack {
    return std.mem.zeroInit(abi.MotionTrack, .{
        .values = values.ptr,
        .count = @as(u32, @intCast(values.len)),
        .property = prop,
        .duration_ns = std.time.ns_per_s,
        .repeat = std.math.inf(f64),
    });
}

fn testLayer(id: u64, parent: u64, frame: abi.Rect, tracks: []const abi.MotionTrack) abi.MotionLayer {
    return std.mem.zeroInit(abi.MotionLayer, .{
        .id = id,
        .parent = parent,
        .frame = frame,
        .scale = 2,
        .color = [4]u8{ 255, 0, 0, 255 },
        .content = abi.motion_content_rect,
        .track_count = @as(u32, @intCast(tracks.len)),
        .tracks = if (tracks.len == 0) null else tracks.ptr,
    });
}

test "motion layers are placed in their parents, in the order of the list, with their values" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);
    const r = runtime.get().?;
    const superlayer = objc.get().sel_registerName("superlayer");
    const z_position = objc.nsStringFromSlice("zPosition");

    var m: Manager = .{};
    defer m.clear();

    // A group with no size, turned and moved, a child in it squashed and half clear, and a
    // layer over both.
    var group = testLayer(1, 0, .{ .x0 = 100, .y0 = 100, .x1 = 100, .y1 = 100 }, &.{
        testTrack(abi.motion_rotate, &.{0.5}),
        testTrack(abi.motion_translate_x, &.{30}),
    });
    group.content = abi.motion_content_none;
    group.anchor_x = 20;
    group.anchor_y = 10;
    var child = testLayer(2, 1, .{ .x0 = 0, .y0 = 0, .x1 = 40, .y1 = 20 }, &.{
        testTrack(abi.motion_scale_y, &.{0.1}),
        testTrack(abi.motion_opacity, &.{0.25}),
    });
    child.anchor_x = 20;
    child.anchor_y = 10;
    const top = testLayer(3, 0, .{ .x0 = 0, .y0 = 0, .x1 = 10, .y1 = 10 }, &.{});
    try m.setPending(gpa, &.{ group, child, top });
    testApply(&m, host);

    try std.testing.expectEqual(@as(usize, 3), m.slots.items.len);
    const group_slot = m.slots.items[0];
    const child_slot = m.slots.items[1];
    const top_slot = m.slots.items[2];
    try std.testing.expectEqual(group_slot.content_layer, msg(Id, child_slot.clip_layer, superlayer, .{}));
    try std.testing.expectEqual(m.root, msg(Id, top_slot.clip_layer, superlayer, .{}));
    try std.testing.expectEqual(m.root, msg(Id, group_slot.clip_layer, superlayer, .{}));
    for (m.slots.items, 0..) |s, i| {
        try std.testing.expectEqual(@as(f64, @floatFromInt(i)), layerNumber(r, s.clip_layer, z_position));
    }
    // Values with no motion are the layer's own, with no animation.
    try std.testing.expectEqual(@as(u64, 0), m.animations_set);
    try std.testing.expectEqual(@as(u64, 4), m.constants_set);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, group_slot.content_layer, abi.motion_rotate), 1e-6);
    // 30 pixels are 15 points.
    try std.testing.expectApproxEqAbs(@as(f64, 15), layerProperty(r, group_slot.content_layer, abi.motion_translate_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.1), layerProperty(r, child_slot.content_layer, abi.motion_scale_y), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1), layerProperty(r, child_slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.25), layerProperty(r, child_slot.content_layer, abi.motion_opacity), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1), layerProperty(r, top_slot.content_layer, abi.motion_opacity), 1e-6);
    // The group has no size: its own coordinates start at its anchor, (20, 10) pixels.
    try std.testing.expectApproxEqAbs(@as(f64, 10), layerNumber(r, group_slot.content_layer, objc.nsStringFromSlice("bounds.origin.x")), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 60), layerNumber(r, group_slot.content_layer, objc.nsStringFromSlice("position.x")), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerNumber(r, child_slot.content_layer, objc.nsStringFromSlice("anchorPoint.x")), 1e-6);

    // One value changes, as when a pointer is followed: nothing else is touched.
    group.tracks = &[_]abi.MotionTrack{
        testTrack(abi.motion_rotate, &.{0.5}),
        testTrack(abi.motion_translate_x, &.{50}),
    };
    try m.setPending(gpa, &.{ group, child, top });
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.slots_made);
    try std.testing.expectEqual(@as(u64, 3), m.contents_set);
    try std.testing.expectEqual(@as(u64, 5), m.constants_set);
    try std.testing.expectApproxEqAbs(@as(f64, 25), layerProperty(r, group_slot.content_layer, abi.motion_translate_x), 1e-6);

    // The order changes, and the child leaves its parent: the same layers, placed anew, and a
    // property whose track is gone is at rest.
    child.parent = 0;
    child.track_count = 0;
    try m.setPending(gpa, &.{ top, group, child });
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.slots_made);
    try std.testing.expectEqual(top_slot, m.slots.items[0]);
    try std.testing.expectEqual(child_slot, m.slots.items[2]);
    try std.testing.expectEqual(m.root, msg(Id, child_slot.clip_layer, superlayer, .{}));
    try std.testing.expectEqual(@as(f64, 0), layerNumber(r, top_slot.clip_layer, z_position));
    try std.testing.expectApproxEqAbs(@as(f64, 1), layerProperty(r, child_slot.content_layer, abi.motion_scale_y), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1), layerProperty(r, child_slot.content_layer, abi.motion_opacity), 1e-6);

    // A parent that goes takes the layers in it, and one made where it was is another parent.
    child.parent = 1;
    try m.setPending(gpa, &.{ group, child });
    testApply(&m, host);
    try std.testing.expectEqual(group_slot.content_layer, msg(Id, child_slot.clip_layer, superlayer, .{}));
    group.id = 5;
    child.parent = 5;
    try m.setPending(gpa, &.{ group, child });
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 4), m.slots_made);
    try std.testing.expectEqual(m.slots.items[0].content_layer, msg(Id, m.slots.items[1].clip_layer, superlayer, .{}));
}

test "a track given again goes on, and starts anew when its start or its shape changed" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);
    const r = runtime.get().?;
    const ms = std.time.ns_per_ms;

    var m: Manager = .{};
    defer m.clear();

    const steps = [_]abi.MotionEase{.{ .kind = abi.motion_ease_step, .x1 = 0, .y1 = 0, .x2 = 0, .y2 = 0 }};
    var blink = testTrack(abi.motion_opacity, &.{ 1, 0 });
    blink.eases = &steps;
    blink.repeat = 10;
    blink.flags = abi.motion_track_hold;
    blink.begin_ns = -500 * ms;
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{blink})});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 1), m.animations_set);
    const slot = m.slots.items[0];
    const begin = animationBegin(r, slot, abi.motion_opacity).?;
    // It began half a second before the call.
    try std.testing.expectApproxEqAbs(r.ca_current_media_time() - 0.5, begin, 0.05);
    const anim = msg(Id, slot.content_layer, r.animationForKey, .{r.anim_keys[abi.motion_opacity]});
    const sel = objc.get().sel_registerName;
    try std.testing.expectEqual(@as(f32, 10), msg(f32, anim, sel("repeatCount"), .{}));
    try std.testing.expectEqual(@as(f64, 1), msg(f64, anim, sel("duration"), .{}));
    // A step is two keys at one time, and a third when it is the last, taken just short of the
    // end.
    try std.testing.expectEqual(@as(usize, 4), msg(usize, msg(Id, anim, sel("values"), .{}), sel("count"), .{}));

    // The same track 2 ms on: the start it names is the same to 2 ms, and it goes on.
    @import("../time.zig").sleepNs(2 * ms);
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{blink})});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 1), m.animations_set);
    try std.testing.expectEqual(begin, animationBegin(r, slot, abi.motion_opacity).?);

    // 300 ms on, the start it names has moved by as much: it starts anew.
    @import("../time.zig").sleepNs(300 * ms);
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{blink})});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 2), m.animations_set);
    const later = animationBegin(r, slot, abi.motion_opacity).?;
    try std.testing.expect(later - begin > 0.25);

    // A track that keeps its phase, as a loop's does, goes on whatever start it names.
    blink.flags |= abi.motion_track_keep_phase;
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{blink})});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.animations_set);
    const kept = animationBegin(r, slot, abi.motion_opacity).?;
    @import("../time.zig").sleepNs(50 * ms);
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{blink})});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.animations_set);
    try std.testing.expectEqual(kept, animationBegin(r, slot, abi.motion_opacity).?);

    // Another shape starts anew; then one value and no motion; then no track at all.
    blink.duration_ns = 2 * std.time.ns_per_s;
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{blink})});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 4), m.animations_set);
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{testTrack(abi.motion_opacity, &.{0.5})})});
    testApply(&m, host);
    try std.testing.expect(animationBegin(r, slot, abi.motion_opacity) == null);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_opacity), 1e-6);
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{})});
    testApply(&m, host);
    try std.testing.expectApproxEqAbs(@as(f64, 1), layerProperty(r, slot.content_layer, abi.motion_opacity), 1e-6);
    try std.testing.expectEqual(@as(u64, 1), m.slots_made);

    // The layers dropped and made again, a track is where it would be: its start is kept.
    try m.setPending(gpa, &.{testLayer(7, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 40 }, &.{blink})});
    testApply(&m, host);
    const before = animationBegin(r, m.slots.items[0], abi.motion_opacity).?;
    m.dropLayers();
    @import("../time.zig").sleepNs(20 * ms);
    testApply(&m, host);
    try std.testing.expectEqual(before, animationBegin(r, m.slots.items[0], abi.motion_opacity).?);
}

test "a sprite is shown as an IOSurface of its pixels, tinted, in the swap chain's color space" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);
    const io = iosurface.ensureLoaded() orelse return error.SkipZigTest;
    const cff = cf.ensureLoaded().?;
    var io_lib = io.lib_iosurface;
    var cf_lib = dynlib.DynLib.openZ("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation") catch return error.SkipZigTest;
    const surfaceTypeID = io_lib.lookup(*const fn () callconv(.c) usize, "IOSurfaceGetTypeID").?;
    const copyValue = io_lib.lookup(*const fn (iosurface.IOSurfaceRef, cf.CFStringRef) callconv(.c) ?*anyopaque, "IOSurfaceCopyValue").?;
    const widthOf = io_lib.lookup(*const fn (iosurface.IOSurfaceRef) callconv(.c) usize, "IOSurfaceGetWidth").?;
    const heightOf = io_lib.lookup(*const fn (iosurface.IOSurfaceRef) callconv(.c) usize, "IOSurfaceGetHeight").?;
    const typeIDOf = cf_lib.lookup(*const fn (?*anyopaque) callconv(.c) usize, "CFGetTypeID").?;
    const equal = cf_lib.lookup(*const fn (?*const anyopaque, ?*const anyopaque) callconv(.c) u8, "CFEqual").?;

    // 3x2 pixels in rows 16 bytes apart: the last 4 bytes of a row are not the sprite's. The
    // second row is half clear, and its last pixel wholly.
    const pix = [32]u8{
        200, 40, 10, 255, 170, 90, 30, 255, 140, 140, 50, 255, 0x99, 0x99, 0x99, 0x99,
        128, 64, 0,  128, 100, 64, 10, 128, 0,   0,   0,  0,   0x99, 0x99, 0x99, 0x99,
    };
    const tint = [4]u8{ 255, 128, 64, 128 };
    var layer = testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 6, .y1 = 4 }, &.{});
    layer.content = abi.motion_content_sprite;
    layer.color = tint;
    layer.sprite = &pix;
    layer.sprite_width = 3;
    layer.sprite_height = 2;
    layer.sprite_stride = 16;

    // A swap chain of sRGB (1), then one of Display P3 (2).
    for ([_]u32{ 1, 2 }) |color_space| {
        var m: Manager = .{};
        defer m.clear();
        try m.setPending(gpa, &.{layer});
        ca.Transaction.begin();
        ca.Transaction.setDisableActions(true);
        m.apply(host.id, 800, 600, color_space);
        ca.Transaction.commit();
        try std.testing.expectEqual(@as(usize, 1), m.slots.items.len);

        const contents = msg(?*anyopaque, m.slots.items[0].content_layer, objc.get().sel_registerName("contents"), .{});
        try std.testing.expect(contents != null);
        // Not a CGImage: Core Animation draws one again in this process to convert its colors.
        try std.testing.expectEqual(surfaceTypeID(), typeIDOf(contents));
        try std.testing.expectEqual(@as(usize, 3), widthOf(contents));
        try std.testing.expectEqual(@as(usize, 2), heightOf(contents));
        const name = copyValue(contents, io.k_color_space);
        try std.testing.expect(name != null);
        defer cff.cf_release(name);
        try std.testing.expect(equal(name, cf.colorSpaceName(color_space)) != 0);
        try std.testing.expect((equal(name, cf.colorSpaceName(1)) != 0) == (color_space == 1));

        const px = iosurface.lock(contents) orelse return error.TestUnexpectedResult;
        defer iosurface.unlock(contents);
        for (0..2) |y| {
            for (0..3) |x| {
                const s = pix[y * 16 + x * 4 ..][0..4];
                var want: [4]u8 = undefined;
                for ([_]usize{ 2, 1, 0 }, 0..) |from, to| {
                    want[to] = @intCast((@as(u32, s[from]) * tint[from] * tint[3] + 32512) / 65025);
                }
                want[3] = @intCast((@as(u32, s[3]) * tint[3] + 127) / 255);
                try std.testing.expectEqualSlices(u8, &want, px.base[y * px.stride + x * 4 ..][0..4]);
            }
        }
    }
}

test "the frames of a flip book lie in the squarest grid that is not higher than wide" {
    const cases = [_]struct { w: u32, h: u32, n: u32, cols: u32 = 0, rows: u32 = 0 }{
        .{ .w = 2, .h = 2, .n = 1, .cols = 1, .rows = 1 },
        // 100 frames of 130 by 50: 7 columns of 132 are 924 wide, 15 rows of 52 are 780 high.
        .{ .w = 130, .h = 50, .n = 100, .cols = 7, .rows = 15 },
        .{ .w = 1, .h = 98, .n = 5, .cols = 5, .rows = 1 },
        .{ .w = 98, .h = 1, .n = 5, .cols = 1, .rows = 5 },
        .{ .w = 3, .h = 2, .n = 5, .cols = 3, .rows = 2 },
        // Too high in the squarest grid, they take the columns there are.
        .{ .w = 4094, .h = 1022, .n = 16, .cols = 2, .rows = 8 },
        .{ .w = 4094, .h = 1022, .n = 17 },
        .{ .w = abi.motion_max_frames_side - 1, .h = 1, .n = 1 },
        .{ .w = 1, .h = abi.motion_max_frames_side - 1, .n = 1 },
        .{ .w = 0, .h = 4, .n = 1 },
        .{ .w = 4, .h = 4, .n = 0 },
        .{ .w = 1, .h = 1, .n = abi.motion_max_frames + 1 },
        .{ .w = std.math.maxInt(u32), .h = std.math.maxInt(u32), .n = abi.motion_max_frames },
    };
    for (cases) |c| {
        const g = Grid.of(c.w, c.h, c.n) orelse {
            try std.testing.expectEqual(@as(u32, 0), c.cols);
            continue;
        };
        try std.testing.expectEqual(c.cols, g.cols);
        try std.testing.expectEqual(c.rows, g.rows);
        try std.testing.expectEqual(c.cols * (c.w + 2), g.width());
        try std.testing.expectEqual(c.rows * (c.h + 2), g.height());
        // A frame after the last is the last.
        const last = g.origin(c.n - 1);
        try std.testing.expectEqual(((c.n - 1) % c.cols) * (c.w + 2) + 1, last.x);
        try std.testing.expectEqual(((c.n - 1) / c.cols) * (c.h + 2) + 1, last.y);
        try std.testing.expectEqual(last, g.origin(c.n + 3));
    }
    // No flip book shows the whole of what the layer has.
    const whole = (Grid{}).rect(0);
    try std.testing.expectEqual(@as(f64, 0), whole.origin.x);
    try std.testing.expectEqual(@as(f64, 1), whole.size.width);
    try std.testing.expectEqual(@as(f64, 1), whole.size.height);
}

/// The parts of `layer`'s `contentsRect`, read one by one: reading it whole would need
/// `objc_msgSend_stret` on x86_64.
fn contentsRectOf(r: *const Runtime, layer: Id) [4]f64 {
    return .{
        layerNumber(r, layer, objc.nsStringFromSlice("contentsRect.origin.x")),
        layerNumber(r, layer, objc.nsStringFromSlice("contentsRect.origin.y")),
        layerNumber(r, layer, objc.nsStringFromSlice("contentsRect.size.width")),
        layerNumber(r, layer, objc.nsStringFromSlice("contentsRect.size.height")),
    };
}

fn expectRect(want: CGRect, got: [4]f64) !void {
    try std.testing.expectApproxEqAbs(want.origin.x, got[0], 1e-9);
    try std.testing.expectApproxEqAbs(want.origin.y, got[1], 1e-9);
    try std.testing.expectApproxEqAbs(want.size.width, got[2], 1e-9);
    try std.testing.expectApproxEqAbs(want.size.height, got[3], 1e-9);
}

test "a flip book's frames are kept in one image, and its layer shows the part a track says" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);
    const r = runtime.get().?;
    const sel = objc.get().sel_registerName;

    // Five frames of 3 by 2 pixels in rows 16 bytes apart, of which the last 4 are not the
    // frame's. Each pixel says its frame and where in it it is.
    const w = 3;
    const h = 2;
    const n = 5;
    var pixels: [n][h * 16]u8 = undefined;
    var frames: [n]abi.MotionFrame = undefined;
    for (&pixels, &frames, 0..) |*px, *fr, i| {
        @memset(px, 0x99);
        for (0..h) |y| {
            for (0..w) |x| {
                px[y * 16 + x * 4 ..][0..4].* = .{ @intCast(40 * (i + 1)), @intCast(10 * x), @intCast(10 * y), 255 };
            }
        }
        fr.* = .{ .pixels = px, .stride = 16, .reserved = 0 };
    }
    const flip_values = [_]f32{ 0, 1, 2, 3, 4, 4 };
    const flip_times = [_]f32{ 0, 0.2, 0.4, 0.6, 0.8, 1 };
    var flip = testTrack(abi.motion_frame, &flip_values);
    flip.times = &flip_times;
    const turn = testTrack(abi.motion_rotate, &.{ 0, 1 });
    var layer = testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 30, .y1 = 20 }, &.{ flip, turn });
    layer.content = abi.motion_content_frames;
    layer.color = .{ 0, 0, 0, 0 };
    layer.sprite_id = 4;
    layer.sprite_version = 1;
    layer.sprite = @ptrCast(&frames);
    layer.sprite_width = w;
    layer.sprite_height = h;
    layer.sprite_stride = n;

    var m: Manager = .{};
    defer m.clear();
    try m.setPending(gpa, &.{layer});
    try std.testing.expectEqual(@as(u64, 1), m.sprites_copied);
    try std.testing.expectEqual(@as(u64, 0), m.sprites_hashed);

    // The one image: three frames by two, every frame where the grid says with its edge again
    // around it, and nothing where no frame is. It is kept as what the layer will show, an
    // IOSurface of BGRA, and nowhere else.
    const book = m.pending[0].sprite.?;
    const grid = book.grid;
    try std.testing.expectEqual(Grid{ .count = n, .cols = 3, .rows = 2, .w = w, .h = h }, grid);
    try std.testing.expectEqual(@as(u32, 15), book.width);
    try std.testing.expectEqual(@as(u32, 8), book.height);
    try std.testing.expectEqual(@as(usize, 0), book.pix.len);
    try std.testing.expect(book.surface != null);
    const book_px = iosurface.lock(book.surface).?;
    for (0..n) |i| {
        const at = grid.origin(@intCast(i));
        var y: i32 = -1;
        while (y <= h) : (y += 1) {
            var x: i32 = -1;
            while (x <= w) : (x += 1) {
                const px: usize = @intCast(@as(i32, @intCast(at.x)) + x);
                const py: usize = @intCast(@as(i32, @intCast(at.y)) + y);
                const want = [4]u8{ @intCast(10 * std.math.clamp(y, 0, h - 1)), @intCast(10 * std.math.clamp(x, 0, w - 1)), @intCast(40 * (i + 1)), 255 };
                try std.testing.expectEqualSlices(u8, &want, book_px.base[py * book_px.stride + px * 4 ..][0..4]);
            }
        }
    }
    try std.testing.expectEqualSlices(u8, &.{ 0, 0, 0, 0 }, book_px.base[5 * book_px.stride + 11 * 4 ..][0..4]);
    iosurface.unlock(book.surface);

    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 1), m.sprites_built);
    const s = m.slots.items[0];
    // The layer shows the book's own image, in the swap chain's color space.
    try std.testing.expect(msg(?*anyopaque, s.content_layer, sel("contents"), .{}) == book.surface);
    // Under the animation the layer's own value is the first frame, for a track that does not
    // hold to show before and after.
    try expectRect(grid.rect(0), contentsRectOf(r, s.content_layer));
    const anim = msg(Id, s.content_layer, r.animationForKey, .{r.anim_keys[abi.motion_frame]});
    try std.testing.expect(anim != null);
    const mode = msg(Id, anim, sel("calculationMode"), .{});
    try std.testing.expect(msg(u8, mode, sel("isEqualToString:"), .{r.calculation_discrete}) != 0);
    // One time more than frames: the last is the end of the pass.
    try std.testing.expectEqual(@as(usize, n), msg(usize, msg(Id, anim, sel("values"), .{}), sel("count"), .{}));
    try std.testing.expectEqual(@as(usize, n + 1), msg(usize, msg(Id, anim, sel("keyTimes"), .{}), sel("count"), .{}));
    try std.testing.expect(msg(Id, s.content_layer, r.animationForKey, .{r.anim_keys[abi.motion_rotate]}) != null);

    // Given again under the same name, its pixels need not be there: nothing is read, copied
    // or made again.
    const animated = m.animations_set;
    const contents = m.contents_set;
    var again = layer;
    again.sprite = null;
    again.frame.x0 += 7;
    again.frame.x1 += 7;
    try m.setPending(gpa, &.{again});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 1), m.sprites_copied);
    try std.testing.expectEqual(@as(u64, 1), m.sprites_built);
    try std.testing.expectEqual(animated, m.animations_set);
    try std.testing.expectEqual(contents, m.contents_set);
    // A name not given before has to come with its pixels.
    again.sprite_version = 2;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{again}));
    again.sprite = @ptrCast(&frames);
    try m.setPending(gpa, &.{again});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 2), m.sprites_copied);
    try std.testing.expectEqual(@as(u64, 2), m.sprites_built);
    try std.testing.expectEqual(animated, m.animations_set);

    // A track of one frame is no animation: the layer shows that part. A frame beyond the last
    // is the last.
    for ([_]f32{ 3, 3.7, 99 }, [_]u32{ 3, 3, 4 }) |value, frame| {
        var held = layer;
        const one = testTrack(abi.motion_frame, &.{value});
        held.tracks = @ptrCast(&one);
        held.track_count = 1;
        try m.setPending(gpa, &.{held});
        testApply(&m, host);
        try expectRect(grid.rect(frame), contentsRectOf(r, m.slots.items[0].content_layer));
        try std.testing.expect(msg(Id, m.slots.items[0].content_layer, r.animationForKey, .{r.anim_keys[abi.motion_frame]}) == null);
    }
    // With no track the first frame shows.
    var still = layer;
    still.track_count = 0;
    try m.setPending(gpa, &.{still});
    testApply(&m, host);
    try expectRect(grid.rect(0), contentsRectOf(r, m.slots.items[0].content_layer));

    // A sprite on the layer that showed a flip book shows whole.
    try m.setPending(gpa, &.{layer});
    testApply(&m, host);
    var sprite = layer;
    sprite.track_count = 0;
    sprite.content = abi.motion_content_sprite;
    sprite.sprite = &pixels[0];
    sprite.sprite_stride = 16;
    try m.setPending(gpa, &.{sprite});
    testApply(&m, host);
    try expectRect((Grid{}).rect(0), contentsRectOf(r, m.slots.items[0].content_layer));
    try std.testing.expect(msg(Id, m.slots.items[0].content_layer, r.animationForKey, .{r.anim_keys[abi.motion_frame]}) == null);
    // A sprite named as a flip book, and as large as the book's one image, is not that image.
    try m.setPending(gpa, &.{layer});
    var named_alike = sprite;
    var image_sized: [8 * 60]u8 = @splat(0x55);
    named_alike.sprite = &image_sized;
    named_alike.sprite_width = 15;
    named_alike.sprite_height = 8;
    named_alike.sprite_stride = 60;
    const copied_before = m.sprites_copied;
    try m.setPending(gpa, &.{named_alike});
    try std.testing.expectEqual(copied_before + 1, m.sprites_copied);
    try std.testing.expect(m.pending[0].sprite.?.grid.count == 0);
    // The previously cached flip book is reused from book_cache when it returns.
    try m.setPending(gpa, &.{layer});
    try std.testing.expectEqual(copied_before + 1, m.sprites_copied);
    try std.testing.expect(m.pending[0].sprite.?.grid.count == n);
    // And a flip book named as a sprite that was never uploaded as a book is not the sprite.
    var sprite_only = named_alike;
    sprite_only.sprite_version = 99;
    try m.setPending(gpa, &.{sprite_only});
    const copied_sprite_only = m.sprites_copied;
    var book_named_as_sprite = layer;
    book_named_as_sprite.sprite_version = 99;
    try m.setPending(gpa, &.{book_named_as_sprite});
    try std.testing.expectEqual(copied_sprite_only + 1, m.sprites_copied);
    try std.testing.expect(m.pending[0].sprite.?.grid.count == n);

    // Frames of another size lie otherwise in their image: the same track is then another
    // animation, and one frame held another part.
    testApply(&m, host);
    var wide_pixels: [h * 24]u8 = @splat(0x33);
    var wide_frames: [n]abi.MotionFrame = @splat(.{ .pixels = &wide_pixels, .stride = 24, .reserved = 0 });
    var wider = layer;
    wider.sprite_version = 3;
    wider.sprite = @ptrCast(&wide_frames);
    wider.sprite_width = 2 * w;
    const wide_grid = Grid.of(2 * w, h, n).?;
    const animated_before = m.animations_set;
    try m.setPending(gpa, &.{wider});
    testApply(&m, host);
    try std.testing.expectEqual(animated_before + 1, m.animations_set);
    wider.track_count = 0;
    try m.setPending(gpa, &.{wider});
    testApply(&m, host);
    try expectRect(wide_grid.rect(0), contentsRectOf(r, m.slots.items[0].content_layer));
    try m.setPending(gpa, &.{still});
    testApply(&m, host);
    try expectRect(grid.rect(0), contentsRectOf(r, m.slots.items[0].content_layer));

    // With no name the pixels name the frames: the same from other memory are the same book.
    var unnamed = layer;
    unnamed.sprite_id = 0;
    unnamed.sprite_version = 0;
    try m.setPending(gpa, &.{unnamed});
    const copied = m.sprites_copied;
    var other_pixels = pixels;
    var other: [n]abi.MotionFrame = undefined;
    for (&other, &other_pixels) |*fr, *px| fr.* = .{ .pixels = px, .stride = 16, .reserved = 0 };
    unnamed.sprite = @ptrCast(&other);
    try m.setPending(gpa, &.{unnamed});
    try std.testing.expectEqual(copied, m.sprites_copied);
    // What is between a frame's rows is not the frame's.
    other_pixels[4][12] ^= 0xff;
    try m.setPending(gpa, &.{unnamed});
    try std.testing.expectEqual(copied, m.sprites_copied);
    other_pixels[4][5] ^= 0xff;
    try m.setPending(gpa, &.{unnamed});
    try std.testing.expectEqual(copied + 1, m.sprites_copied);

    // In another color a book is another image, the frames' pixels by the color, and in one
    // color one image. With no color it is as it was given.
    try m.setPending(gpa, &.{layer});
    const plain = m.pending[0].sprite.?;
    const colored_before = m.sprites_copied;
    var red = layer;
    red.color = .{ 255, 0, 0, 128 };
    var red_too = red;
    red_too.id = 2;
    var white = layer;
    white.id = 3;
    white.color = .{ 255, 255, 255, 255 };
    try m.setPending(gpa, &.{ red, red_too, white });
    try std.testing.expectEqual(colored_before + 1, m.sprites_copied);
    try std.testing.expect(m.pending[0].sprite.? == m.pending[1].sprite.?);
    try std.testing.expect(m.pending[0].sprite.? != m.pending[2].sprite.?);
    try std.testing.expect(m.pending[2].sprite.? == plain);
    {
        const red_book = m.pending[0].sprite.?;
        const red_px = iosurface.lock(red_book.surface).?;
        defer iosurface.unlock(red_book.surface);
        // The second pixel of the first frame is (40, 10, 0, 255): BGRA by red at half.
        const at = grid.origin(0);
        try std.testing.expectEqualSlices(u8, &.{ 0, 0, 20, 128 }, red_px.base[at.y * red_px.stride + (at.x + 1) * 4 ..][0..4]);
    }
    // The layer shows the image of its color, and each is tagged with the swap chain's color
    // space when it is shown: Display P3 here.
    {
        const io = iosurface.ensureLoaded().?;
        var io_lib = io.lib_iosurface;
        var cf_lib = dynlib.DynLib.openZ("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation") catch return error.SkipZigTest;
        const copyValue = io_lib.lookup(*const fn (iosurface.IOSurfaceRef, cf.CFStringRef) callconv(.c) ?*anyopaque, "IOSurfaceCopyValue").?;
        const equal = cf_lib.lookup(*const fn (?*const anyopaque, ?*const anyopaque) callconv(.c) u8, "CFEqual").?;
        ca.Transaction.begin();
        ca.Transaction.setDisableActions(true);
        m.apply(host.id, 800, 600, 2);
        ca.Transaction.commit();
        for (m.slots.items, m.pending) |slot, l| {
            const shown = msg(?*anyopaque, slot.content_layer, sel("contents"), .{});
            try std.testing.expect(shown == l.sprite.?.surface);
            const name = copyValue(shown, io.k_color_space);
            try std.testing.expect(name != null);
            defer cf.release(name);
            try std.testing.expect(equal(name, cf.colorSpaceName(2)) != 0);
            try std.testing.expect(equal(name, cf.colorSpaceName(1)) == 0);
        }
    }

    // A book that left the list and comes back under its name is made again, and the layer
    // shows the one that is kept: the one it showed before is not held on to.
    try m.setPending(gpa, &.{still});
    testApply(&m, host);
    const shown_before = msg(?*anyopaque, m.slots.items[0].content_layer, sel("contents"), .{});
    try std.testing.expect(shown_before == m.pending[0].sprite.?.surface);
    var gone = still;
    gone.content = abi.motion_content_none;
    try m.setPending(gpa, &.{gone});
    try m.setPending(gpa, &.{still});
    testApply(&m, host);
    try std.testing.expect(msg(?*anyopaque, m.slots.items[0].content_layer, sel("contents"), .{}) == m.pending[0].sprite.?.surface);

    // Frames of another size under a name are not the book that has it.
    {
        try m.setPending(gpa, &.{still});
        const named = m.pending[0].sprite.?;
        var tall_pixels: [2 * h * 16]u8 = @splat(0x44);
        var tall_frames: [n]abi.MotionFrame = @splat(.{ .pixels = &tall_pixels, .stride = 16, .reserved = 0 });
        var taller = still;
        taller.sprite = @ptrCast(&tall_frames);
        taller.sprite_height = 2 * h;
        const before = m.sprites_copied;
        try m.setPending(gpa, &.{taller});
        try std.testing.expectEqual(before + 1, m.sprites_copied);
        try std.testing.expect(m.pending[0].sprite.? != named);
        try std.testing.expectEqual(@as(u32, 2 * h), m.pending[0].sprite.?.grid.h);
    }

    // A keyed book is held by its pending Sprite plus once by book_cache until dropped or
    // cleared; an unkeyed book is never cached and is released with its last pending layer.
    {
        var cf_lib = dynlib.DynLib.openZ("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation") catch return error.SkipZigTest;
        const retainCount = cf_lib.lookup(*const fn (?*const anyopaque) callconv(.c) isize, "CFGetRetainCount").?;
        var fresh: Manager = .{};
        defer fresh.clear();
        var second = layer;
        second.id = 2;
        try fresh.setPending(gpa, &.{ layer, second });
        const held = fresh.pending[0].sprite.?;
        try std.testing.expect(fresh.pending[1].sprite.? == held);
        try std.testing.expectEqual(@as(u32, 2), held.refs);
        const surface = held.surface;
        // 1 held by `Sprite` + 1 held by `book_cache` = 2.
        try std.testing.expectEqual(@as(isize, 2), retainCount(surface));
        // Another reference keeps the image to look at when the layers are gone.
        _ = cf.ensureLoaded().?.cf_retain(surface);
        defer cf.release(surface);
        try fresh.setPending(gpa, &.{layer});
        try std.testing.expectEqual(@as(isize, 3), retainCount(surface));
        try fresh.setPending(gpa, &.{});
        try std.testing.expectEqual(@as(isize, 2), retainCount(surface));
        try std.testing.expect(fresh.hasSprite(layer.sprite_id, layer.sprite_version));
        fresh.dropLayers();
        try std.testing.expectEqual(@as(isize, 1), retainCount(surface));
        try std.testing.expect(!fresh.hasSprite(layer.sprite_id, layer.sprite_version));

        // Unkeyed books are not cached in book_cache.
        var unkeyed1 = layer;
        unkeyed1.sprite_id = 0;
        unkeyed1.sprite_version = 0;
        var unkeyed2 = unkeyed1;
        unkeyed2.id = 2;
        try fresh.setPending(gpa, &.{ unkeyed1, unkeyed2 });
        const usurf = fresh.pending[0].sprite.?.surface;
        try std.testing.expectEqual(@as(isize, 1), retainCount(usurf));
        _ = cf.ensureLoaded().?.cf_retain(usurf);
        defer cf.release(usurf);
        try fresh.setPending(gpa, &.{});
        try std.testing.expectEqual(@as(isize, 1), retainCount(usurf));
    }

    // Frames of no size show nothing, and their track is not kept: the turn is.
    var none = layer;
    none.sprite_width = 0;
    try m.setPending(gpa, &.{none});
    try std.testing.expectEqual(abi.motion_content_none, m.pending[0].content);
    try std.testing.expect(m.pending[0].sprite == null);
    try std.testing.expectEqual(@as(usize, 1), m.pending[0].tracks.len);
    try std.testing.expectEqual(abi.motion_rotate, m.pending[0].tracks[0].prop);

    // What is not a flip book is refused, and what was pending stays.
    var bad = layer;
    bad.sprite_stride = 0;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    bad.sprite_stride = abi.motion_max_frames + 1;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    // Not even of frames that have no size.
    bad.sprite_height = 0;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    bad.sprite_stride = 0;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    // Frames too large for one image.
    bad = layer;
    bad.sprite_version = 9;
    bad.sprite_width = abi.motion_max_frames_side;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    // A frame without pixels, or with rows too narrow.
    var broken = frames;
    broken[3].pixels = null;
    bad = layer;
    bad.sprite_version = 9;
    bad.sprite = @ptrCast(&broken);
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    broken = frames;
    broken[1].stride = 8;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    // A track of frames with an easing: it jumps.
    var eased = flip;
    const eases: [5]abi.MotionEase = @splat(.{ .kind = abi.motion_ease_linear, .x1 = 0, .y1 = 0, .x2 = 0, .y2 = 0 });
    eased.eases = &eases;
    bad = layer;
    bad.tracks = @ptrCast(&eased);
    bad.track_count = 1;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    // A track of frames on what has none.
    bad = sprite;
    bad.tracks = @ptrCast(&flip);
    bad.track_count = 1;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{bad}));
    var rect = testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 30, .y1 = 20 }, &.{flip});
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{rect}));
    rect.track_count = 0;
    try std.testing.expectEqual(abi.motion_content_none, m.pending[0].content);
}

test "a keyed sprite's pixels are read once for a name" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var pix: [16]u8 = @splat(255);
    var layer = testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 }, &.{});
    layer.content = abi.motion_content_sprite;
    layer.color = .{ 0, 0, 0, 0 };
    layer.sprite_id = 9;
    layer.sprite_version = 1;
    layer.sprite = &pix;
    layer.sprite_width = 2;
    layer.sprite_height = 2;
    layer.sprite_stride = 8;

    var m: Manager = .{};
    defer m.clear();
    try m.setPending(gpa, &.{layer});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 1), m.sprites_copied);
    try std.testing.expectEqual(@as(u64, 0), m.sprites_hashed);
    try std.testing.expectEqual(@as(u64, 1), m.sprites_built);
    try std.testing.expectEqual(@as(u8, 255), m.pending[0].sprite.?.pix[0]);

    // The same name: its pixels are not read, so that they need not even be there.
    layer.sprite = null;
    try m.setPending(gpa, &.{layer});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 1), m.sprites_copied);
    try std.testing.expectEqual(@as(u64, 1), m.sprites_built);
    try std.testing.expectEqual(@as(u64, 1), m.contents_set);

    // A new version with no pixels is refused; with them it is copied and shown.
    layer.sprite_version = 2;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{layer}));
    @memset(&pix, 16);
    layer.sprite = &pix;
    try m.setPending(gpa, &.{layer});
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 2), m.sprites_copied);
    try std.testing.expectEqual(@as(u64, 2), m.sprites_built);
    try std.testing.expectEqual(@as(u64, 2), m.contents_set);
    try std.testing.expectEqual(@as(u8, 16), m.pending[0].sprite.?.pix[0]);

    // A sprite with no size shows nothing.
    layer.sprite_width = 0;
    try m.setPending(gpa, &.{layer});
    try std.testing.expect(m.pending[0].sprite == null);
}

test "layers that are not well formed are refused, and what was set stays" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var m: Manager = .{};
    defer m.clear();
    const frame: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 };
    const good = testLayer(1, 0, frame, &.{testTrack(abi.motion_rotate, &.{ 0, 1 })});
    try m.setPending(gpa, &.{good});
    const pending = m.pending.ptr;

    const nan = std.math.nan(f32);
    const Bad = struct { err: Error, layers: []const abi.MotionLayer };
    var image = good;
    image.content = abi.motion_content_image;
    var unknown = good;
    unknown.content = 9;
    var no_anchor = good;
    no_anchor.anchor_x = nan;
    var no_tracks = good;
    no_tracks.tracks = null;
    var too_many = good;
    too_many.track_count = 8;

    const track = struct {
        fn with(comptime change: fn (*abi.MotionTrack) void) abi.MotionTrack {
            var t = testTrack(abi.motion_opacity, &.{ 1, 0, 1 });
            change(&t);
            return t;
        }
    }.with;
    const C = struct {
        fn noValues(t: *abi.MotionTrack) void {
            t.count = 0;
        }
        fn nullValues(t: *abi.MotionTrack) void {
            t.values = null;
        }
        fn tooManyValues(t: *abi.MotionTrack) void {
            t.count = abi.motion_max_keys + 1;
        }
        fn property(t: *abi.MotionTrack) void {
            t.property = abi.motion_property_count;
        }
        fn noDuration(t: *abi.MotionTrack) void {
            t.duration_ns = 0;
        }
        fn repeatBefore(t: *abi.MotionTrack) void {
            t.repeat = -1;
        }
        fn repeatNoNumber(t: *abi.MotionTrack) void {
            t.repeat = std.math.nan(f64);
        }
        fn valueNoNumber(t: *abi.MotionTrack) void {
            t.values = &[_]f32{ 1, std.math.nan(f32), 1 };
        }
        fn timesBack(t: *abi.MotionTrack) void {
            t.times = &[_]f32{ 0, 0.6, 0.5 };
        }
        fn timesNotFrom0(t: *abi.MotionTrack) void {
            t.times = &[_]f32{ 0.1, 0.5, 1 };
        }
        fn timesNotTo1(t: *abi.MotionTrack) void {
            t.times = &[_]f32{ 0, 0.5, 0.9 };
        }
        fn timeNoNumber(t: *abi.MotionTrack) void {
            t.times = &[_]f32{ 0, std.math.nan(f32), 1 };
        }
        fn easeUnknown(t: *abi.MotionTrack) void {
            t.eases = &[_]abi.MotionEase{ .{ .kind = 7, .x1 = 0, .y1 = 0, .x2 = 0, .y2 = 0 }, ease_in_ease_out };
        }
        fn bezierBack(t: *abi.MotionTrack) void {
            t.eases = &[_]abi.MotionEase{ .{ .kind = abi.motion_ease_bezier, .x1 = 1.2, .y1 = 0, .x2 = 0.5, .y2 = 1 }, ease_in_ease_out };
        }
        fn bezierNoNumber(t: *abi.MotionTrack) void {
            t.eases = &[_]abi.MotionEase{ .{ .kind = abi.motion_ease_bezier, .x1 = 0, .y1 = std.math.nan(f32), .x2 = 0.5, .y2 = 1 }, ease_in_ease_out };
        }
    };
    const bad_tracks = [_]abi.MotionTrack{
        track(C.noValues),    track(C.nullValues),    track(C.tooManyValues),  track(C.property),
        track(C.noDuration),  track(C.repeatBefore),  track(C.repeatNoNumber), track(C.valueNoNumber),
        track(C.timesBack),   track(C.timesNotFrom0), track(C.timesNotTo1),    track(C.timeNoNumber),
        track(C.easeUnknown), track(C.bezierBack),    track(C.bezierNoNumber),
    };
    for (&bad_tracks) |*t| {
        try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{testLayer(1, 0, frame, t[0..1])}));
    }

    const twice = [_]abi.MotionTrack{ testTrack(abi.motion_rotate, &.{1}), testTrack(abi.motion_rotate, &.{2}) };
    const both_scales = [_]abi.MotionTrack{ testTrack(abi.motion_scale, &.{1}), testTrack(abi.motion_scale_y, &.{2}) };
    const bad = [_]Bad{
        .{ .err = error.Unsupported, .layers = &.{image} },
        .{ .err = error.InvalidArgument, .layers = &.{unknown} },
        .{ .err = error.InvalidArgument, .layers = &.{no_anchor} },
        .{ .err = error.InvalidArgument, .layers = &.{no_tracks} },
        .{ .err = error.InvalidArgument, .layers = &.{too_many} },
        // An ID twice, a parent after its child, a parent not there, its own parent.
        .{ .err = error.InvalidArgument, .layers = &.{ good, good } },
        .{ .err = error.InvalidArgument, .layers = &.{ testLayer(2, 3, frame, &.{}), testLayer(3, 0, frame, &.{}) } },
        .{ .err = error.InvalidArgument, .layers = &.{testLayer(2, 3, frame, &.{})} },
        .{ .err = error.InvalidArgument, .layers = &.{testLayer(2, 2, frame, &.{})} },
        .{ .err = error.InvalidArgument, .layers = &.{testLayer(1, 0, frame, &twice)} },
        .{ .err = error.InvalidArgument, .layers = &.{testLayer(1, 0, frame, &both_scales)} },
    };
    for (bad) |b| {
        try std.testing.expectError(b.err, m.setPending(gpa, b.layers));
    }
    // Nothing of what was pending changed, and what is well formed is taken.
    try std.testing.expectEqual(pending, m.pending.ptr);
    const each_way = [_]abi.MotionTrack{ testTrack(abi.motion_scale_x, &.{1}), testTrack(abi.motion_scale_y, &.{2}) };
    try m.setPending(gpa, &.{
        testLayer(0, 0, frame, &each_way),
        testLayer(0, 0, frame, &.{}),
        testLayer(4, 0, frame, &.{}),
        testLayer(0, 4, frame, &.{}),
    });
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 4), m.slots.items.len);
}

test "keyed sprites are cached and evicted least recently used first" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var pix: [16]u8 = @splat(255);
    var m: Manager = .{};
    defer m.clear();

    const show = struct {
        fn one(mgr: *Manager, a: Allocator, h: ca.Layer, p: *[16]u8, sprite_id: u64) !void {
            var lp = testLoop(1, 10, abi.native_loop_rotate);
            lp.sprite = p;
            lp.sprite_id = sprite_id;
            lp.sprite_width = 2;
            lp.sprite_height = 2;
            lp.sprite_stride = 8;
            try mgr.setLoops(a, &.{lp});
            testApply(mgr, h);
        }
    }.one;

    // Fill the cache with sprites 1..max.
    for (1..max_cached_sprites + 1) |id| try show(&m, gpa, host, &pix, id);
    try std.testing.expectEqual(max_cached_sprites, m.sprite_cache.items.len);
    try std.testing.expectEqual(@as(u64, max_cached_sprites), m.sprites_built);

    // Sprite 1 shown again comes from the cache and becomes the most recently used.
    try show(&m, gpa, host, &pix, 1);
    try std.testing.expectEqual(@as(u64, max_cached_sprites), m.sprites_built);

    // One more evicts sprite 2, the least recently used, not sprite 1.
    try show(&m, gpa, host, &pix, 1000);
    try std.testing.expectEqual(max_cached_sprites, m.sprite_cache.items.len);
    var has_1 = false;
    var has_2 = false;
    for (m.sprite_cache.items) |e| {
        if (e.key.sprite_id == 1) has_1 = true;
        if (e.key.sprite_id == 2) has_2 = true;
    }
    try std.testing.expect(has_1 and !has_2);
}

const mtl = @import("mtl.zig");
const swapchain = @import("swapchain.zig");
const Backend = @import("backend.zig").Backend;

test "layers and loops as wide as their numbers go are placed without overflow" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const lo = std.math.minInt(i32);
    const hi = std.math.maxInt(i32);
    var m: Manager = .{};
    defer m.clear();
    var wide = testLayer(1, 0, .{ .x0 = lo, .y0 = lo, .x1 = hi, .y1 = hi }, &.{});
    wide.clip = .{ .x0 = lo, .y0 = lo, .x1 = hi, .y1 = hi };
    // No clip but a radius: the frame is what is clipped to, whichever way it goes.
    var rounded = testLayer(2, 0, .{ .x0 = lo, .y0 = lo, .x1 = hi, .y1 = hi }, &.{});
    rounded.clip_radius = 4;
    var inverted = testLayer(3, 0, .{ .x0 = hi, .y0 = hi, .x1 = lo, .y1 = lo }, &.{});
    inverted.clip_radius = 4;
    var far = testLayer(4, 0, .{ .x0 = hi - 8, .y0 = hi - 8, .x1 = hi, .y1 = hi }, &.{});
    far.clip = .{ .x0 = lo, .y0 = lo, .x1 = lo + 8, .y1 = lo + 8 };
    try m.setPending(gpa, &.{ wide, rounded, inverted, far });
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 4), m.slots.items.len);

    var lp = testLoop(1, 0, abi.native_loop_rotate);
    lp.bounds = .{ .x0 = lo, .y0 = lo, .x1 = hi, .y1 = hi };
    lp.clip = lp.bounds;
    try m.setLoops(gpa, &.{lp});
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 1), m.slots.items.len);
    try std.testing.expectApproxEqAbs(@as(f32, 2147483647.5), m.pending[0].anchor_x, 256);
}

fn testPresent(sc: *swapchain.SwapChain) !void {
    const acq = sc.acquire(800, 600);
    try std.testing.expect(!acq.tex.isNull());
    const tok = sc.beginPresent() orelse return error.TestUnexpectedResult;
    sc.finishShow(tok);
}

test "a swap chain shows its loops with a present, lets them go hidden and shows them again (real Metal)" {
    const gpa = std.testing.allocator;
    const probe = testHost() orelse return error.SkipZigTest;
    probe.release();
    const dev = mtl.createSystemDefaultDevice() orelse return error.SkipZigTest;
    defer dev.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var sc = swapchain.SwapChain.create(dev, 1, false) orelse return error.SkipZigTest;
    defer sc.release();
    const r = runtime.get().?;
    msg(void, sc.layer.id, r.setFrame, .{CGRect{ .origin = .{ .x = 0, .y = 0 }, .size = .{ .width = 400, .height = 300 } }});

    try std.testing.expect(sc.supportsLoops());
    try sc.setLoops(gpa, &.{ testLoop(1, 10, abi.native_loop_rotate), testLoop(2, 100, abi.native_loop_pulse) });
    // Loops change with a present, in its transaction: none shows before one.
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(sc.layer.id));

    try testPresent(&sc);
    try std.testing.expectEqual(@as(usize, 2), sc.motion.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(sc.layer.id));

    // A present with the same loops makes nothing anew.
    try testPresent(&sc);
    try std.testing.expectEqual(@as(u64, 2), sc.motion.slots_made);
    try std.testing.expectEqual(@as(u64, 2), sc.motion.animations_set);

    // Layers set to show now do, with no present; those set for the next present wait for it.
    const frame: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 };
    try sc.setMotionLayers(gpa, &.{ testLayer(1, 0, frame, &.{}), testLayer(5, 0, frame, &.{}), testLayer(6, 5, frame, &.{}) }, true);
    try std.testing.expectEqual(@as(usize, 3), sc.motion.slots.items.len);
    try sc.setMotionLayers(gpa, &.{}, false);
    try std.testing.expectEqual(@as(usize, 3), sc.motion.slots.items.len);
    try testPresent(&sc);
    try std.testing.expectEqual(@as(usize, 0), sc.motion.slots.items.len);
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(sc.layer.id));
    // Refused layers change nothing.
    try sc.setLoops(gpa, &.{ testLoop(1, 10, abi.native_loop_rotate), testLoop(2, 100, abi.native_loop_pulse) });
    try std.testing.expectError(error.InvalidArgument, sc.setMotionLayers(gpa, &.{ testLayer(1, 0, frame, &.{}), testLayer(1, 0, frame, &.{}) }, true));
    try testPresent(&sc);
    try std.testing.expectEqual(@as(usize, 2), sc.motion.slots.items.len);

    // The window hides: the layers go with the buffers.
    sc.drop();
    try std.testing.expect(!sc.motion.hasLayers());
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(sc.layer.id));

    // Hidden, the chain shows nothing: layers set to show now wait for its first frame back.
    try sc.setMotionLayers(gpa, &.{testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 }, &.{})}, true);
    try std.testing.expect(!sc.motion.hasLayers());
    try testPresent(&sc);
    try std.testing.expectEqual(@as(usize, 1), sc.motion.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(sc.layer.id));
}

test "a swap chain shows nothing before its first present, and its loops again after hiding (real Metal)" {
    const gpa = std.testing.allocator;
    const probe = testHost() orelse return error.SkipZigTest;
    probe.release();
    const dev = mtl.createSystemDefaultDevice() orelse return error.SkipZigTest;
    defer dev.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var sc = swapchain.SwapChain.create(dev, 1, false) orelse return error.SkipZigTest;
    defer sc.release();
    // Nothing is on the screen to put layers over: they wait for the first present.
    try sc.setMotionLayers(gpa, &.{testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 }, &.{})}, true);
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(sc.layer.id));
    // Nor while the first frame is presented but not yet on the layer.
    {
        const acq = sc.acquire(800, 600);
        try std.testing.expect(!acq.tex.isNull());
        const tok = sc.beginPresent() orelse return error.TestUnexpectedResult;
        try sc.setMotionLayers(gpa, &.{testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 }, &.{})}, true);
        try std.testing.expectEqual(@as(usize, 0), sublayerCount(sc.layer.id));
        sc.finishShow(tok);
        try std.testing.expectEqual(@as(usize, 1), sc.motion.slots.items.len);
    }
    try testPresent(&sc);
    try std.testing.expectEqual(@as(usize, 1), sc.motion.slots.items.len);

    try sc.setLoops(gpa, &.{ testLoop(1, 10, abi.native_loop_rotate), testLoop(2, 100, abi.native_loop_pulse) });
    try testPresent(&sc);
    sc.drop();
    try std.testing.expect(!sc.motion.hasLayers());
    // Its first frame back shows the loops again, though nobody set them again.
    try testPresent(&sc);
    try std.testing.expectEqual(@as(usize, 2), sc.motion.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(sc.layer.id));
}

test "a surface on the swap chain takes loops, one on a CAMetalLayer or disposed does not (real Metal)" {
    const gpa = std.testing.allocator;
    const probe = testHost() orelse return error.SkipZigTest;
    probe.release();
    if (mtl.createSystemDefaultDevice()) |d| d.release() else return error.SkipZigTest;
    const rt = objc.get();
    const view_class = rt.objc_getClass("NSView") orelse return error.SkipZigTest;
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const loops = [_]abi.NativeLoop{testLoop(1, 10, abi.native_loop_rotate)};
    for ([_]u32{ 0, abi.device_metal_no_iosurface }) |flags| {
        const view = objc.send(*const fn (objc.Class, objc.Sel) callconv(.c) objc.Id)(view_class, rt.sels.new);
        if (view == null) return error.SkipZigTest;
        defer objc.release(view);

        var err_buf: [256]u8 = undefined;
        var diag = errors.Diag.init(&err_buf, err_buf.len);
        const opts = std.mem.zeroInit(abi.DeviceOptions, .{ .struct_size = @sizeOf(abi.DeviceOptions), .flags = flags });
        var caps: abi.DriverCaps = undefined;
        const be = try Backend.init(gpa, &opts, &caps, &diag);
        defer be.deinit();

        const desc = std.mem.zeroInit(abi.SurfaceDesc, .{
            .struct_size = @sizeOf(abi.SurfaceDesc),
            .kind = @backingInt(abi.SurfaceKind.nsview),
            .handle1 = @as(u64, @intFromPtr(view)),
        });
        var surf_caps: abi.SurfaceCaps = undefined;
        const surface = try be.createSurface(&desc, &surf_caps, &diag);

        const chained = flags == 0;
        try std.testing.expectEqual(chained, be.surfaceSupportsLoops(surface));
        if (chained) {
            try be.surfaceSetLoops(surface, &loops);
        } else {
            try std.testing.expectError(error.Unsupported, be.surfaceSetLoops(surface, &loops));
        }
        const layers = [_]abi.MotionLayer{testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 }, &.{})};
        try std.testing.expectEqual(if (chained) abi.motion_caps_tracks | abi.motion_caps_commit_now | abi.motion_caps_frames | abi.motion_caps_clip_fade | abi.motion_caps_resident_sprites else @as(u32, 0), be.surfaceMotionCaps(surface));
        if (chained) {
            try be.surfaceSetMotionLayers(surface, &layers, true);
            try be.surfaceSetMotionLayers(surface, &layers, false);
        } else {
            try std.testing.expectError(error.Unsupported, be.surfaceSetMotionLayers(surface, &layers, false));
        }
        try std.testing.expect(!be.surfaceSupportsLoops(surface + 1));
        try std.testing.expectError(error.Unsupported, be.surfaceSetLoops(surface + 1, &loops));
        try std.testing.expectEqual(@as(u32, 0), be.surfaceMotionCaps(surface + 1));
        try std.testing.expectError(error.Unsupported, be.surfaceSetMotionLayers(surface + 1, &layers, true));
        try std.testing.expect(!be.surfaceHasMotionSprite(surface, 1, 1));
        try std.testing.expectEqual(@as(u32, 0), be.surfaceMotionFramesCount(surface, 1, 1, .{ 0, 0, 0, 0 }));

        try be.disposeSurface(surface);
        try std.testing.expect(!be.surfaceSupportsLoops(surface));
        try std.testing.expectError(error.Unsupported, be.surfaceSetLoops(surface, &loops));
        try std.testing.expectEqual(@as(u32, 0), be.surfaceMotionCaps(surface));
        try std.testing.expectError(error.Unsupported, be.surfaceSetMotionLayers(surface, &layers, true));
        try std.testing.expect(!be.surfaceHasMotionSprite(surface, 1, 1));
    }
}

test "resident sprites and flip books work without CPU pixels and track LRU eviction and drop" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var m: Manager = .{};
    defer m.clear();

    try std.testing.expect(!m.hasSprite(0, 0));
    try std.testing.expect(!m.hasSprite(10, 0));
    try std.testing.expect(!m.hasSprite(0, 1));
    try std.testing.expect(!m.hasSprite(10, 1));

    var pix: [64]u8 = @splat(255);
    var frame_pix: [4][16]u8 = undefined;
    var frames: [4]abi.MotionFrame = undefined;
    for (&frame_pix, &frames, 0..) |*fp, *fr, i| {
        @memset(fp, @intCast(50 * (i + 1)));
        fr.* = .{ .pixels = fp, .stride = 8, .reserved = 0 };
    }

    var sprite_ref = testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 }, &.{});
    sprite_ref.content = abi.motion_content_sprite;
    sprite_ref.color = .{ 0, 0, 0, 0 };
    sprite_ref.sprite_id = 10;
    sprite_ref.sprite_version = 1;

    var book_ref = testLayer(2, 0, .{ .x0 = 10, .y0 = 0, .x1 = 18, .y1 = 8 }, &.{});
    book_ref.content = abi.motion_content_frames;
    book_ref.color = .{ 0, 0, 0, 0 };
    book_ref.sprite_id = 20;
    book_ref.sprite_version = 1;

    // Missing resident refs fail cleanly.
    try std.testing.expectError(error.UnknownHandle, m.setPending(gpa, &.{sprite_ref}));
    try std.testing.expectError(error.UnknownHandle, m.setPending(gpa, &.{book_ref}));

    // Upload both with pixels.
    var sprite_upload = sprite_ref;
    sprite_upload.sprite = &pix;
    sprite_upload.sprite_width = 4;
    sprite_upload.sprite_height = 4;
    sprite_upload.sprite_stride = 16;

    var book_upload = book_ref;
    book_upload.sprite = @ptrCast(&frames);
    book_upload.sprite_width = 2;
    book_upload.sprite_height = 2;
    book_upload.sprite_stride = 4;

    try m.setPending(gpa, &.{ sprite_upload, book_upload });
    try std.testing.expect(m.hasSprite(10, 1));
    try std.testing.expect(m.hasSprite(20, 1));
    try std.testing.expectEqual(@as(u32, 4), m.framesCount(20, 1, .{ 0, 0, 0, 0 }));
    try std.testing.expectEqual(@as(u32, 4), m.framesCount(20, 1, .{ 255, 255, 255, 255 }));
    try std.testing.expectEqual(@as(u32, 0), m.framesCount(20, 1, .{ 255, 0, 0, 255 }));
    testApply(&m, host);
    const copied = m.sprites_copied;
    const built = m.sprites_built;

    // Clear layers -> both stay resident in sprite_cache / book_cache.
    try m.setPending(gpa, &.{});
    testApply(&m, host);
    try std.testing.expect(m.hasSprite(10, 1));
    try std.testing.expect(m.hasSprite(20, 1));
    try std.testing.expectEqual(@as(u32, 4), m.framesCount(20, 1, .{ 0, 0, 0, 0 }));

    // Re-show using resident refs only (sprite == null, width == 0, height == 0).
    var book_ref_checked = book_ref;
    book_ref_checked.sprite_stride = 4;
    try m.setPending(gpa, &.{ sprite_ref, book_ref_checked });
    try std.testing.expectEqual(@as(usize, 0), m.pending[0].sprite.?.pix.len);
    try std.testing.expect(m.pending[0].sprite.?.surface != null);
    testApply(&m, host);
    try std.testing.expectEqual(copied, m.sprites_copied);
    try std.testing.expectEqual(built, m.sprites_built);

    // Wrong expected frame count or mismatched tint is rejected atomically.
    var bad_count = book_ref;
    bad_count.sprite_stride = 5;
    try std.testing.expectError(error.UnknownHandle, m.setPending(gpa, &.{bad_count}));
    var bad_tint = sprite_ref;
    bad_tint.color = .{ 255, 0, 0, 255 };
    try std.testing.expectError(error.UnknownHandle, m.setPending(gpa, &.{bad_tint}));
    try std.testing.expectEqual(@as(usize, 2), m.pending.len);

    // Clear pending and dropLayers -> caches cleared, residency becomes false.
    try m.setPending(gpa, &.{});
    m.dropLayers();
    try std.testing.expect(!m.hasSprite(10, 1));
    try std.testing.expect(!m.hasSprite(20, 1));
    try std.testing.expectEqual(@as(u32, 0), m.framesCount(20, 1, .{ 0, 0, 0, 0 }));
    try std.testing.expectEqual(@as(u32, 0), m.resident.count());

    // Book LRU eviction by count keeps residency strictly exact.
    for (1..max_cached_books + 1) |id| {
        var b = book_upload;
        b.sprite_id = 1000 + id;
        b.sprite_version = 1;
        try m.setPending(gpa, &.{b});
    }
    var touch = book_ref;
    touch.sprite_id = 1001;
    touch.sprite_version = 1;
    try m.setPending(gpa, &.{touch});
    var extra = book_upload;
    extra.sprite_id = 1000 + max_cached_books + 1;
    extra.sprite_version = 1;
    try m.setPending(gpa, &.{extra});
    try m.setPending(gpa, &.{});
    try std.testing.expectEqual(max_cached_books, m.book_cache.items.len);
    try std.testing.expect(m.hasSprite(1001, 1));
    try std.testing.expect(!m.hasSprite(1002, 1));
    var evicted = book_ref;
    evicted.sprite_id = 1002;
    evicted.sprite_version = 1;
    try std.testing.expectError(error.UnknownHandle, m.setPending(gpa, &.{evicted}));

    // Book LRU byte-budget eviction: 1-frame 2046x4094 -> 2048x4096 atlas = 32 MiB exact.
    // Two fit in 64 MiB; a third must evict the first and keep total bytes <= budget.
    m.dropLayers();
    const big_w: u32 = 2046;
    const big_h: u32 = 4094;
    const big_pix = try gpa.alloc(u8, @as(usize, big_w) * @as(usize, big_h) * 4);
    defer gpa.free(big_pix);
    @memset(big_pix, 0x20);
    const big_frames = [_]abi.MotionFrame{.{ .pixels = big_pix.ptr, .stride = big_w * 4, .reserved = 0 }};
    for (2001..2004) |id| {
        var b = book_upload;
        b.sprite_id = id;
        b.sprite_version = 1;
        b.sprite = @ptrCast(&big_frames);
        b.sprite_width = big_w;
        b.sprite_height = big_h;
        b.sprite_stride = 1;
        try m.setPending(gpa, &.{b});
    }
    try m.setPending(gpa, &.{});
    try std.testing.expect(m.book_cache_bytes <= max_cached_book_bytes);
    try std.testing.expectEqual(@as(usize, 2), m.book_cache.items.len);
    try std.testing.expect(!m.hasSprite(2001, 1));
    try std.testing.expect(m.hasSprite(2002, 1));
    try std.testing.expect(m.hasSprite(2003, 1));
}

test "transitioning between scale_x/scale_y and uniform scale does not clobber CALayer transform" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);
    const r = runtime.get().?;

    var m: Manager = .{};
    defer m.clear();
    const frame: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 40, .y1 = 40 };

    // 1. Start with constant scale_x and scale_y, plus unrelated rotation/translation.
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale_x, &.{2.0}),
        testTrack(abi.motion_scale_y, &.{3.0}),
        testTrack(abi.motion_rotate, &.{0.5}),
        testTrack(abi.motion_translate_x, &.{20.0}),
    })});
    testApply(&m, host);
    const slot = m.slots.items[0];
    try std.testing.expectApproxEqAbs(@as(f64, 2.0), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 3.0), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    // 2. Transition from scale_x + scale_y -> constant uniform motion_scale.
    // Previously, applying transform.scale at index 3 followed by resetting transform.scale.x/y
    // at indices 4/5 clobbered the uniform scale back to 1.0.
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale, &.{0.5}),
        testTrack(abi.motion_rotate, &.{0.5}),
        testTrack(abi.motion_translate_x, &.{20.0}),
    })});
    testApply(&m, host);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_scale), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_rotate), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 10.0), layerProperty(r, slot.content_layer, abi.motion_translate_x), 1e-6);

    // Re-applying the same constant uniform scale keeps it intact without rewriting constants.
    const constants_after = m.constants_set;
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale, &.{0.5}),
        testTrack(abi.motion_rotate, &.{0.5}),
        testTrack(abi.motion_translate_x, &.{20.0}),
    })});
    testApply(&m, host);
    try std.testing.expectEqual(constants_after, m.constants_set);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_scale), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.5), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    // 3. Vice versa: constant uniform scale (0.5) -> constant scale_x alone (2.5); scale_y must return to 1.0.
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale_x, &.{2.5}),
    })});
    testApply(&m, host);
    try std.testing.expectApproxEqAbs(@as(f64, 2.5), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1.0), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    // 4. Single-axis scale_x -> constant uniform scale (0.25).
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale, &.{0.25}),
    })});
    testApply(&m, host);
    try std.testing.expectApproxEqAbs(@as(f64, 0.25), layerProperty(r, slot.content_layer, abi.motion_scale), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.25), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.25), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    // 5. Constant uniform scale -> single-axis scale_y (0.4) -> constant uniform scale (1.75).
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale_y, &.{0.4}),
    })});
    testApply(&m, host);
    try std.testing.expectApproxEqAbs(@as(f64, 1.0), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.4), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale, &.{1.75}),
    })});
    testApply(&m, host);
    try std.testing.expectApproxEqAbs(@as(f64, 1.75), layerProperty(r, slot.content_layer, abi.motion_scale), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1.75), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1.75), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    // 6. Animated scale_x + constant scale_y -> constant uniform scale (0.6).
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale_x, &.{ 0.5, 2.0 }),
        testTrack(abi.motion_scale_y, &.{3.0}),
    })});
    testApply(&m, host);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale_x) != null);
    try std.testing.expectApproxEqAbs(@as(f64, 3.0), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale, &.{0.6}),
    })});
    testApply(&m, host);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale_x) == null);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale_y) == null);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale) == null);
    try std.testing.expectApproxEqAbs(@as(f64, 0.6), layerProperty(r, slot.content_layer, abi.motion_scale), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.6), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 0.6), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    // 7. Constant scale_x + constant scale_y -> animated uniform scale -> constant scale_x + animated scale_y.
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale_x, &.{2.0}),
        testTrack(abi.motion_scale_y, &.{3.0}),
    })});
    testApply(&m, host);
    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale, &.{ 0.5, 1.5 }),
    })});
    testApply(&m, host);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale) != null);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale_x) == null);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale_y) == null);
    try std.testing.expectApproxEqAbs(@as(f64, 1.0), layerProperty(r, slot.content_layer, abi.motion_scale), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1.0), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1.0), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    try m.setPending(gpa, &.{testLayer(1, 0, frame, &.{
        testTrack(abi.motion_scale_x, &.{0.75}),
        testTrack(abi.motion_scale_y, &.{ 1.0, 2.0 }),
    })});
    testApply(&m, host);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale) == null);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale_x) == null);
    try std.testing.expect(animationBegin(r, slot, abi.motion_scale_y) != null);
    try std.testing.expectApproxEqAbs(@as(f64, 0.75), layerProperty(r, slot.content_layer, abi.motion_scale_x), 1e-6);
    try std.testing.expectApproxEqAbs(@as(f64, 1.0), layerProperty(r, slot.content_layer, abi.motion_scale_y), 1e-6);

    try std.testing.expectEqual(@as(u64, 1), m.slots_made);
}

test "direct flip-book packing matches reference RGBA atlas + tint bit-for-bit across sizes, strides, tints, and borders" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    const refPack = struct {
        fn build(alloc: Allocator, grid: Grid, frames: []const abi.MotionFrame, color: [4]u8) ![]u8 {
            const w: usize = grid.w;
            const h: usize = grid.h;
            const aw: usize = grid.width();
            const ah: usize = grid.height();
            const row = w * 4;
            const cell_row = row + 8;
            const rgba = try alloc.alloc(u8, aw * ah * 4);
            defer alloc.free(rgba);
            @memset(rgba, 0);
            for (frames, 0..) |fr, i| {
                const at = grid.origin(@intCast(i));
                for (0..h) |y| {
                    const line = fr.pixels.?[y * @as(usize, fr.stride) ..][0..row];
                    const out = rgba[((at.y + y) * aw + at.x - 1) * 4 ..][0..cell_row];
                    @memcpy(out[4..][0..row], line);
                    @memcpy(out[0..4], line[0..4]);
                    @memcpy(out[4 + row ..][0..4], line[row - 4 ..][0..4]);
                }
                const first = (at.y * aw + at.x - 1) * 4;
                const last = ((at.y + h - 1) * aw + at.x - 1) * 4;
                @memcpy(rgba[first - aw * 4 ..][0..cell_row], rgba[first..][0..cell_row]);
                @memcpy(rgba[last + aw * 4 ..][0..cell_row], rgba[last..][0..cell_row]);
            }
            const bgra = try alloc.alloc(u8, aw * ah * 4);
            const tr: u32 = color[0];
            const tg: u32 = color[1];
            const tb: u32 = color[2];
            const ta: u32 = color[3];
            var i: usize = 0;
            while (i < rgba.len) : (i += 4) {
                const sa: u32 = rgba[i + 3];
                if (sa == 0 or ta == 0) {
                    bgra[i..][0..4].* = .{ 0, 0, 0, 0 };
                    continue;
                }
                const sr: u32 = rgba[i + 0];
                const sg: u32 = rgba[i + 1];
                const sb: u32 = rgba[i + 2];
                bgra[i + 0] = @intCast((sb * tb * ta + 32512) / 65025);
                bgra[i + 1] = @intCast((sg * tg * ta + 32512) / 65025);
                bgra[i + 2] = @intCast((sr * tr * ta + 32512) / 65025);
                bgra[i + 3] = @intCast((sa * ta + 127) / 255);
            }
            return bgra;
        }
    }.build;

    const Case = struct { w: u32, h: u32, n: u32, src_pad: usize, dst_pad: usize };
    const cases = [_]Case{
        .{ .w = 1, .h = 1, .n = 1, .src_pad = 0, .dst_pad = 0 },
        .{ .w = 1, .h = 1, .n = 3, .src_pad = 12, .dst_pad = 20 },
        .{ .w = 3, .h = 2, .n = 5, .src_pad = 4, .dst_pad = 28 },
        .{ .w = 5, .h = 3, .n = 7, .src_pad = 16, .dst_pad = 32 },
    };
    const tints = [_][4]u8{
        untinted,
        .{ 255, 128, 64, 128 },
        .{ 17, 203, 91, 1 },
        .{ 200, 150, 100, 255 },
        .{ 255, 128, 64, 0 },
    };

    for (cases) |c| {
        const grid = Grid.of(c.w, c.h, c.n).?;
        const aw: usize = grid.width();
        const ah: usize = grid.height();
        const src_stride: usize = @as(usize, c.w) * 4 + c.src_pad;
        const frame_bytes = src_stride * c.h;
        const storage = try gpa.alloc(u8, frame_bytes * c.n);
        defer gpa.free(storage);
        @memset(storage, 0xA5);

        const frames = try gpa.alloc(abi.MotionFrame, c.n);
        defer gpa.free(frames);
        for (0..c.n) |fi| {
            const base = storage[fi * frame_bytes ..][0..frame_bytes];
            for (0..c.h) |y| {
                for (0..c.w) |x| {
                    const idx = fi * 97 + y * 31 + x * 13;
                    // Cover alpha=0 (even with non-zero RGB), partial alpha, and full alpha.
                    const a: u8 = switch (idx % 5) {
                        0 => 0,
                        1 => 1,
                        2 => 127,
                        3 => 128,
                        else => 255,
                    };
                    const r_val: u8 = if (a == 0) 99 else @intCast((idx * 17 + 5) % (@as(usize, a) + 1));
                    const g_val: u8 = if (a == 0) 77 else @intCast((idx * 29 + 11) % (@as(usize, a) + 1));
                    const b_val: u8 = if (a == 0) 55 else @intCast((idx * 43 + 19) % (@as(usize, a) + 1));
                    base[y * src_stride + x * 4 ..][0..4].* = .{ r_val, g_val, b_val, a };
                }
            }
            frames[fi] = .{ .pixels = base.ptr, .stride = @intCast(src_stride), .reserved = 0 };
        }

        const dst_stride: usize = aw * 4 + c.dst_pad;
        const dst_buf = try gpa.alloc(u8, dst_stride * ah);
        defer gpa.free(dst_buf);

        for (tints) |tint| {
            const want = try refPack(gpa, grid, frames, tint);
            defer gpa.free(want);

            // Zero active atlas area (matching zero-initialized IOSurface pages) and mark
            // row padding with sentinel 0x5A to ensure packTintedFrames respects dst_stride.
            @memset(dst_buf, 0x5A);
            for (0..ah) |y| {
                @memset(dst_buf[y * dst_stride ..][0 .. aw * 4], 0);
            }
            packTintedFrames(dst_buf.ptr, dst_stride, grid, frames, tint);
            for (0..ah) |y| {
                try std.testing.expectEqualSlices(u8, want[y * aw * 4 ..][0 .. aw * 4], dst_buf[y * dst_stride ..][0 .. aw * 4]);
                for (dst_buf[y * dst_stride + aw * 4 ..][0..c.dst_pad]) |pad| {
                    try std.testing.expectEqual(@as(u8, 0x5A), pad);
                }
            }

            // Also verify end-to-end on a real IOSurface via tintedFramesSurface (including
            // zero-initialized unused trailing cells).
            const surf = tintedFramesSurface(grid, frames, tint, 1) orelse return error.TestUnexpectedResult;
            defer cf.release(surf);
            const px = iosurface.lock(surf) orelse return error.TestUnexpectedResult;
            defer iosurface.unlock(surf);
            for (0..ah) |y| {
                try std.testing.expectEqualSlices(u8, want[y * aw * 4 ..][0 .. aw * 4], px.base[y * px.stride ..][0 .. aw * 4]);
            }
        }
    }
}

test "ownFrames packs flip books directly into IOSurface without a temporary RGBA atlas allocation" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    // Track the largest single heap allocation made by Manager.setPending().
    // A 16-frame 64x64 flip book has a 4x4 grid of 66x66 cells = 264x264x4 = 278,784 bytes.
    // Direct IOSurface packing must not allocate anywhere near that on the heap.
    const TrackingAllocator = struct {
        child: Allocator,
        max_alloc: usize = 0,
        limit: usize,

        fn allocator(self: *@This()) Allocator {
            return .{ .ptr = self, .vtable = &vtable };
        }
        const vtable: Allocator.VTable = .{
            .alloc = allocFn,
            .resize = resizeFn,
            .remap = remapFn,
            .free = freeFn,
        };
        fn allocFn(ctx: *anyopaque, len: usize, alignment: std.mem.Alignment, ret_addr: usize) ?[*]u8 {
            const self: *@This() = @ptrCast(@alignCast(ctx));
            if (len > self.limit) return null;
            if (len > self.max_alloc) self.max_alloc = len;
            return self.child.rawAlloc(len, alignment, ret_addr);
        }
        fn resizeFn(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, new_len: usize, ret_addr: usize) bool {
            const self: *@This() = @ptrCast(@alignCast(ctx));
            if (new_len > self.limit) return false;
            if (new_len > self.max_alloc) self.max_alloc = new_len;
            return self.child.rawResize(memory, alignment, new_len, ret_addr);
        }
        fn remapFn(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, new_len: usize, ret_addr: usize) ?[*]u8 {
            const self: *@This() = @ptrCast(@alignCast(ctx));
            if (new_len > self.limit) return null;
            if (new_len > self.max_alloc) self.max_alloc = new_len;
            return self.child.rawRemap(memory, alignment, new_len, ret_addr);
        }
        fn freeFn(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, ret_addr: usize) void {
            const self: *@This() = @ptrCast(@alignCast(ctx));
            self.child.rawFree(memory, alignment, ret_addr);
        }
    };

    const w: u32 = 64;
    const h: u32 = 64;
    const n: u32 = 15; // 4x4 grid with 1 unused trailing cell
    const frame_bytes: usize = w * h * 4;
    const pix = try gpa.alloc(u8, frame_bytes);
    defer gpa.free(pix);
    for (0..h) |y| {
        for (0..w) |x| {
            pix[(y * w + x) * 4 ..][0..4].* = .{ @intCast(x * 3), @intCast(y * 3), 120, 255 };
        }
    }
    var frames: [n]abi.MotionFrame = @splat(.{ .pixels = pix.ptr, .stride = w * 4, .reserved = 0 });

    var layer = testLayer(1, 0, .{ .x0 = 0, .y0 = 0, .x1 = 64, .y1 = 64 }, &.{});
    layer.content = abi.motion_content_frames;
    layer.color = .{ 255, 128, 64, 255 };
    layer.sprite_id = 77;
    layer.sprite_version = 1;
    layer.sprite = @ptrCast(&frames);
    layer.sprite_width = w;
    layer.sprite_height = h;
    layer.sprite_stride = n;

    var tracker: TrackingAllocator = .{ .child = gpa, .limit = 16 * 1024 };
    var m: Manager = .{};
    defer m.clear();

    try m.setPending(tracker.allocator(), &.{layer});
    try std.testing.expect(tracker.max_alloc < 16 * 1024);

    // Spot-check frame 0 corner border and unused trailing cell (col 3, row 3) in the IOSurface.
    const book = m.pending[0].sprite.?;
    const grid = book.grid;
    try std.testing.expectEqual(@as(u32, 4), grid.cols);
    try std.testing.expectEqual(@as(u32, 4), grid.rows);
    const surf_px = iosurface.lock(book.surface) orelse return error.TestUnexpectedResult;
    defer iosurface.unlock(book.surface);
    // Top-left border corner (0, 0) equals tinted pixel (0, 0) = RGBA(0, 0, 120, 255) * (255, 128, 64, 255).
    const want_b: u8 = @intCast((@as(u32, 120) * 64 * 255 + 32512) / 65025);
    try std.testing.expectEqualSlices(u8, &.{ want_b, 0, 0, 255 }, surf_px.base[0..4]);
    // Unused trailing cell at (col=3, row=3) starts at x=3*66=198, y=3*66=198 and must be zero.
    const trailing_y: usize = 3 * (h + 2) + 10;
    const trailing_x: usize = 3 * (w + 2) + 10;
    try std.testing.expectEqualSlices(u8, &.{ 0, 0, 0, 0 }, surf_px.base[trailing_y * surf_px.stride + trailing_x * 4 ..][0..4]);
}

test "large layer hierarchy (> 8) reuses slots, preserves phases, reparents, and removes without leaks" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);
    const r = runtime.get().?;
    const superlayer = objc.get().sel_registerName("superlayer");
    const z_position = objc.nsStringFromSlice("zPosition");

    var m: Manager = .{};
    defer m.clear();
    const frame: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 20, .y1 = 20 };

    var rot = testTrack(abi.motion_rotate, &.{ 0, 1 });
    rot.flags = abi.motion_track_keep_phase;
    const alpha = testTrack(abi.motion_opacity, &.{0.75});

    // Build 36 layers (> linear_lookup_threshold = 8):
    // 4 root groups (ids 1..4), 16 children (ids 101..116), 12 grandchildren (ids 201..212),
    // plus 4 unnamed root layers (id 0).
    var batch1: [36]abi.MotionLayer = undefined;
    var idx: usize = 0;
    for (1..5) |gid| {
        batch1[idx] = testLayer(gid, 0, frame, &.{rot});
        idx += 1;
    }
    for (0..16) |ci| {
        batch1[idx] = testLayer(101 + ci, 1 + (ci % 4), frame, &.{ rot, alpha });
        idx += 1;
    }
    for (0..12) |gi| {
        batch1[idx] = testLayer(201 + gi, 101 + gi, frame, &.{alpha});
        idx += 1;
    }
    for (0..4) |_| {
        batch1[idx] = testLayer(0, 0, frame, &.{alpha});
        idx += 1;
    }
    try std.testing.expectEqual(@as(usize, 36), idx);

    try m.setPending(gpa, &batch1);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 36), m.slots.items.len);
    try std.testing.expectEqual(@as(u64, 36), m.slots_made);

    // Verify hierarchy and record surviving slot pointers + keep_phase animation begin times.
    var slot_by_id = std.AutoHashMap(u64, *Slot).init(gpa);
    defer slot_by_id.deinit();
    var begin_by_id = std.AutoHashMap(u64, f64).init(gpa);
    defer begin_by_id.deinit();
    for (m.slots.items, batch1, 0..) |s, l, i| {
        try std.testing.expectEqual(@as(f64, @floatFromInt(i)), layerNumber(r, s.clip_layer, z_position));
        if (l.id != 0) {
            try slot_by_id.put(l.id, s);
            if (animationBegin(r, s, abi.motion_rotate)) |bt| try begin_by_id.put(l.id, bt);
        }
        const expected_super = if (l.parent == 0) m.root else slot_by_id.get(l.parent).?.content_layer;
        try std.testing.expectEqual(expected_super, msg(Id, s.clip_layer, superlayer, .{}));
    }

    // Sleep slightly so non-preserved tracks would visibly shift beginTime.
    @import("../time.zig").sleepNs(20 * std.time.ns_per_ms);

    // Second batch (32 layers > 8): reverse root order, reparent children to a different group,
    // drop 12 layers (4 children + 6 grandchildren + 2 unnamed), add 8 brand-new layers (ids 301..308).
    var batch2: [32]abi.MotionLayer = undefined;
    idx = 0;
    // Roots in reversed order: 4, 3, 2, 1.
    for ([_]u64{ 4, 3, 2, 1 }) |gid| {
        batch2[idx] = testLayer(gid, 0, frame, &.{rot});
        idx += 1;
    }
    // 12 surviving children (ids 101..112), reparented to ((ci + 1) % 4) + 1.
    for (0..12) |ci| {
        batch2[idx] = testLayer(101 + ci, 1 + ((ci + 1) % 4), frame, &.{ rot, alpha });
        idx += 1;
    }
    // 6 surviving grandchildren (ids 201..206), reparented to child 112 - gi.
    for (0..6) |gi| {
        batch2[idx] = testLayer(201 + gi, 112 - gi, frame, &.{alpha});
        idx += 1;
    }
    // 8 brand-new layers under group 2 and child 105.
    for (0..8) |ni| {
        const parent: u64 = if (ni < 4) 2 else 105;
        batch2[idx] = testLayer(301 + ni, parent, frame, &.{rot});
        idx += 1;
    }
    // 2 unnamed layers at the tail.
    for (0..2) |_| {
        batch2[idx] = testLayer(0, 0, frame, &.{alpha});
        idx += 1;
    }
    try std.testing.expectEqual(@as(usize, 32), idx);

    const anims_before = m.animations_set;
    try m.setPending(gpa, &batch2);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 32), m.slots.items.len);
    // 22 surviving keyed slots reused; 8 new keyed + 2 unnamed (moved to indices 30, 31 where
    // old slots 30, 31 were keyed id=211, 212) made fresh = 10 new slots.
    try std.testing.expectEqual(@as(u64, 36 + 10), m.slots_made);
    // Only the 8 new keyed layers added rotate animations; all 16 surviving rotate tracks kept phase.
    try std.testing.expectEqual(anims_before + 8, m.animations_set);

    var slot2_by_id = std.AutoHashMap(u64, *Slot).init(gpa);
    defer slot2_by_id.deinit();
    for (m.slots.items, batch2, 0..) |s, l, i| {
        try std.testing.expectEqual(@as(f64, @floatFromInt(i)), layerNumber(r, s.clip_layer, z_position));
        if (l.id != 0) {
            try slot2_by_id.put(l.id, s);
            if (slot_by_id.get(l.id)) |prev| {
                try std.testing.expectEqual(prev, s);
            }
            if (begin_by_id.get(l.id)) |prev_begin| {
                try std.testing.expectEqual(prev_begin, animationBegin(r, s, abi.motion_rotate).?);
            }
        }
        const expected_super = if (l.parent == 0) m.root else slot2_by_id.get(l.parent).?.content_layer;
        try std.testing.expectEqual(expected_super, msg(Id, s.clip_layer, superlayer, .{}));
    }

    // Clear all layers cleanly.
    try m.setPending(gpa, &.{});
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 0), m.slots.items.len);
    try std.testing.expect(m.root == null);
}

test "large sprite and flip-book batches (> 8) deduplicate via RecordIndex and roll back cleanly on error" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var m: Manager = .{};
    defer m.clear();
    const frame: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 16, .y1 = 16 };

    // Two distinct 2x2 sprites + a duplicate buffer with identical pixels to sprite A.
    const sp_a = [16]u8{ 255, 0, 0, 255, 0, 255, 0, 255, 0, 0, 255, 255, 255, 255, 255, 255 };
    const sp_a_copy = sp_a;
    const sp_b = [16]u8{ 128, 64, 32, 255, 32, 64, 128, 255, 10, 20, 30, 255, 40, 50, 60, 255 };

    // Flip-book frames (3 frames of 2x2) + duplicate buffer.
    var fb_pix: [3][16]u8 = undefined;
    var fb_frames: [3]abi.MotionFrame = undefined;
    var fb_pix_copy: [3][16]u8 = undefined;
    var fb_frames_copy: [3]abi.MotionFrame = undefined;
    for (0..3) |fi| {
        @memset(&fb_pix[fi], @intCast(60 * (fi + 1)));
        fb_pix_copy[fi] = fb_pix[fi];
        fb_frames[fi] = .{ .pixels = &fb_pix[fi], .stride = 8, .reserved = 0 };
        fb_frames_copy[fi] = .{ .pixels = &fb_pix_copy[fi], .stride = 8, .reserved = 0 };
    }

    // Build a 24-layer batch (> linear_lookup_threshold = 8) exercising every RecordIndex table:
    //  0..3:   keyed sprite (id=10, v=1): 0 uploads pixels, 1 reuses via pixels=null, 2..3 reuse via resident ref (different tints)
    //  4..7:   unkeyed sprite: 4..5 share sp_a / sp_a_copy, 6..7 share sp_b
    //  8..11:  keyed flip-book (id=20, v=1): 8 uploads, 9 reuses via sprite=null, 10 resident ref (count=0), 11 resident ref (count=3)
    // 12..15:  unkeyed flip-book: 12..13 share fb_frames / fb_frames_copy (untinted), 14..15 share fb_frames (red tint)
    // 16..23:  rects (mixed content)
    var layers: [24]abi.MotionLayer = undefined;
    for (0..24) |i| layers[i] = testLayer(i + 1, 0, frame, &.{});

    // Keyed sprite group (0..3)
    for (0..4) |i| {
        layers[i].content = abi.motion_content_sprite;
        layers[i].sprite_id = 10;
        layers[i].sprite_version = 1;
        layers[i].color = if (i == 3) .{ 255, 0, 0, 255 } else .{ 0, 0, 0, 0 };
    }
    layers[0].sprite = &sp_a;
    layers[0].sprite_width = 2;
    layers[0].sprite_height = 2;
    layers[0].sprite_stride = 8;
    layers[1].sprite = null;
    layers[1].sprite_width = 2;
    layers[1].sprite_height = 2;
    layers[1].sprite_stride = 8;
    // 2 & 3 are resident refs (sprite=null, width=0, height=0)

    // Unkeyed sprite group (4..7)
    for (4..8) |i| {
        layers[i].content = abi.motion_content_sprite;
        layers[i].sprite_width = 2;
        layers[i].sprite_height = 2;
        layers[i].sprite_stride = 8;
    }
    layers[4].sprite = &sp_a;
    layers[5].sprite = &sp_a_copy;
    layers[6].sprite = &sp_b;
    layers[7].sprite = &sp_b;

    // Keyed flip-book group (8..11)
    for (8..12) |i| {
        layers[i].content = abi.motion_content_frames;
        layers[i].sprite_id = 20;
        layers[i].sprite_version = 1;
        layers[i].color = .{ 0, 0, 0, 0 };
    }
    layers[8].sprite = @ptrCast(&fb_frames);
    layers[8].sprite_width = 2;
    layers[8].sprite_height = 2;
    layers[8].sprite_stride = 3;
    layers[9].sprite = null;
    layers[9].sprite_width = 2;
    layers[9].sprite_height = 2;
    layers[9].sprite_stride = 3;
    layers[10].sprite_stride = 0; // resident ref accepting any frame count
    layers[11].sprite_stride = 3; // resident ref checking exact frame count

    // Unkeyed flip-book group (12..15)
    for (12..16) |i| {
        layers[i].content = abi.motion_content_frames;
        layers[i].sprite_width = 2;
        layers[i].sprite_height = 2;
        layers[i].sprite_stride = 3;
        layers[i].color = if (i >= 14) .{ 255, 0, 0, 255 } else .{ 0, 0, 0, 0 };
    }
    layers[12].sprite = @ptrCast(&fb_frames);
    layers[13].sprite = @ptrCast(&fb_frames_copy);
    layers[14].sprite = @ptrCast(&fb_frames);
    layers[15].sprite = @ptrCast(&fb_frames_copy);

    try m.setPending(gpa, &layers);
    // Expected unique copies: 1 keyed sprite + 2 unkeyed sprites + 1 keyed book + 2 unkeyed books = 6.
    try std.testing.expectEqual(@as(u64, 6), m.sprites_copied);
    // Pointer-level sharing checks across RecordIndex.
    try std.testing.expectEqual(m.pending[0].sprite.?, m.pending[1].sprite.?);
    try std.testing.expectEqual(m.pending[0].sprite.?, m.pending[2].sprite.?);
    try std.testing.expectEqual(m.pending[0].sprite.?, m.pending[3].sprite.?);
    try std.testing.expectEqual(m.pending[4].sprite.?, m.pending[5].sprite.?);
    try std.testing.expectEqual(m.pending[6].sprite.?, m.pending[7].sprite.?);
    try std.testing.expect(m.pending[4].sprite.? != m.pending[6].sprite.?);
    try std.testing.expectEqual(m.pending[8].sprite.?, m.pending[9].sprite.?);
    try std.testing.expectEqual(m.pending[8].sprite.?, m.pending[10].sprite.?);
    try std.testing.expectEqual(m.pending[8].sprite.?, m.pending[11].sprite.?);
    try std.testing.expectEqual(m.pending[12].sprite.?, m.pending[13].sprite.?);
    try std.testing.expectEqual(m.pending[14].sprite.?, m.pending[15].sprite.?);
    try std.testing.expect(m.pending[12].sprite.? != m.pending[14].sprite.?);

    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 24), m.slots.items.len);

    // Re-submit all 24 layers with resident/pixel-less refs first (reordering so resolution hits
    // self.pending and sprite_cache/book_cache): zero new copies!
    var layers2 = layers;
    layers2[0].sprite = null;
    layers2[8].sprite = null;
    try m.setPending(gpa, &layers2);
    try std.testing.expectEqual(@as(u64, 6), m.sprites_copied);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 24), m.slots.items.len);

    // Atomic rollback on error late in a > 8 layer batch: layer 20 duplicates layer 1's ID after
    // 20 layers (including sprites and flip books) have been owned and indexed in RecordIndex.
    var bad = layers;
    bad[20].id = bad[0].id;
    const prev_pending = m.pending.ptr;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &bad));
    try std.testing.expectEqual(prev_pending, m.pending.ptr);
}

test "large duplicate-ID loop sets (> 8) reuse all slots and handle OOM fallback in apply" {
    const gpa = std.testing.allocator;
    const host = testHost() orelse return error.SkipZigTest;
    defer host.release();
    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    var m: Manager = .{};
    defer m.clear();

    // 20 loops with repeated non-zero IDs (5x id=10, 5x id=20, 5x id=30, 5x id=0).
    var loops1: [20]abi.NativeLoop = undefined;
    for (0..20) |i| {
        const id: u64 = switch (i / 5) {
            0 => 10,
            1 => 20,
            2 => 30,
            else => 0,
        };
        loops1[i] = testLoop(id, @intCast(i * 10), abi.native_loop_rotate);
    }
    try m.setLoops(gpa, &loops1);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 20), m.slots.items.len);
    try std.testing.expectEqual(@as(u64, 20), m.slots_made);

    var saved: [20]*Slot = undefined;
    @memcpy(&saved, m.slots.items[0..20]);

    // Re-submit same 20 loops: every duplicate-ID slot must be reused in exact order.
    try m.setLoops(gpa, &loops1);
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 20), m.slots_made);
    for (0..20) |i| try std.testing.expectEqual(saved[i], m.slots.items[i]);

    // Grow to 24 loops (add 4 more with id=10): the first 5 id=10 slots reuse saved[0..5],
    // and only the 4 extra create new slots.
    var loops2: [24]abi.NativeLoop = undefined;
    @memcpy(loops2[0..20], &loops1);
    for (20..24) |i| loops2[i] = testLoop(10, @intCast(i * 10), abi.native_loop_pulse);
    try m.setLoops(gpa, &loops2);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 24), m.slots.items.len);
    try std.testing.expectEqual(@as(u64, 24), m.slots_made);
    for (0..20) |i| try std.testing.expectEqual(saved[i], m.slots.items[i]);

    // Shrink to 14 loops (3x id=10, 3x id=20, 4x id=30, 4x id=0): excess keyed slots are
    // destroyed cleanly; the 10 surviving keyed duplicate-ID loops reuse saved[0..3],
    // saved[5..8], and saved[10..14], while the 4 unnamed loops moved from indices 15..19 to
    // 10..13 (where prior slots had id=30) and therefore allocate 4 new slots (24 + 4 = 28).
    var loops3: [14]abi.NativeLoop = undefined;
    var k: usize = 0;
    for (0..3) |i| {
        loops3[k] = testLoop(10, @intCast(i * 10), abi.native_loop_rotate);
        k += 1;
    }
    for (0..3) |i| {
        loops3[k] = testLoop(20, @intCast(i * 10), abi.native_loop_rotate);
        k += 1;
    }
    for (0..4) |i| {
        loops3[k] = testLoop(30, @intCast(i * 10), abi.native_loop_rotate);
        k += 1;
    }
    for (0..4) |i| {
        loops3[k] = testLoop(0, @intCast(i * 10), abi.native_loop_rotate);
        k += 1;
    }
    try m.setLoops(gpa, &loops3);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 14), m.slots.items.len);
    try std.testing.expectEqual(@as(u64, 28), m.slots_made);
    for (0..3) |i| try std.testing.expectEqual(saved[i], m.slots.items[i]);
    for (0..3) |i| try std.testing.expectEqual(saved[5 + i], m.slots.items[3 + i]);
    for (0..4) |i| try std.testing.expectEqual(saved[10 + i], m.slots.items[6 + i]);

    // Shrink again keeping only keyed duplicate-ID loops (10 loops > 8): zero new slots made!
    try m.setLoops(gpa, loops3[0..10]);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 10), m.slots.items.len);
    try std.testing.expectEqual(@as(u64, 28), m.slots_made);
    for (0..3) |i| try std.testing.expectEqual(saved[i], m.slots.items[i]);
    for (0..3) |i| try std.testing.expectEqual(saved[5 + i], m.slots.items[3 + i]);
    for (0..4) |i| try std.testing.expectEqual(saved[10 + i], m.slots.items[6 + i]);

    // Verify apply() falls back gracefully to linear scan without leaking when temporary
    // hash-map allocations fail under OOM.
    const frame: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 10, .y1 = 10 };
    var tree: [12]abi.MotionLayer = undefined;
    tree[0] = testLayer(1, 0, frame, &.{});
    for (1..12) |i| tree[i] = testLayer(i + 1, 1, frame, &.{});
    try m.setPending(gpa, &tree);
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 12), m.slots.items.len);

    // Inject OOM at the 2nd, 3rd, and 4th allocations inside apply() (hitting placed_by_id,
    // slot_next, and slots_by_id after `next` succeeds). Every attempt must still succeed
    // cleanly via linear fallback with zero leaks!
    for ([_]usize{ 1, 2, 3 }) |fail_at| {
        try m.setPending(gpa, &tree);
        var failing = std.testing.FailingAllocator.init(gpa, .{ .fail_index = fail_at });
        m.gpa = failing.allocator();
        testApply(&m, host);
        m.gpa = gpa;
        try std.testing.expectEqual(@as(usize, 12), m.slots.items.len);
    }
}
