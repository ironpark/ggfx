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
};

/// The value each property has with no track: opaque, unmoved, unscaled, unturned.
const rest = [prop_count]f64{ 1, 0, 0, 1, 1, 1, 0 };

/// The classes, selectors, functions and strings motion layers need beyond what `objc.zig` loads.
const Runtime = struct {
    CAKeyframeAnimation: Class,
    CAMediaTimingFunction: Class,
    NSNumber: Class,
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
    setMasksToBounds: Sel,
    setAllowsGroupOpacity: Sel,
    setCornerRadius: Sel,
    setContentsScale: Sel,
    setBackgroundColor: Sel,
    addAnimation_forKey: Sel,
    removeAnimationForKey: Sel,
    removeAllAnimations: Sel,
    animationForKey: Sel,
    animationWithKeyPath: Sel,
    setValues: Sel,
    setKeyTimes: Sel,
    setTimingFunctions: Sel,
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
        .CAKeyframeAnimation = class("CAKeyframeAnimation") orelse return null,
        .CAMediaTimingFunction = class("CAMediaTimingFunction") orelse return null,
        .NSNumber = class("NSNumber") orelse return null,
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
        .setMasksToBounds = sel("setMasksToBounds:"),
        .setAllowsGroupOpacity = sel("setAllowsGroupOpacity:"),
        .setCornerRadius = sel("setCornerRadius:"),
        .setContentsScale = sel("setContentsScale:"),
        .setBackgroundColor = sel("setBackgroundColor:"),
        .addAnimation_forKey = sel("addAnimation:forKey:"),
        .removeAnimationForKey = sel("removeAnimationForKey:"),
        .removeAllAnimations = sel("removeAllAnimations"),
        .animationForKey = sel("animationForKey:"),
        .animationWithKeyPath = sel("animationWithKeyPath:"),
        .setValues = sel("setValues:"),
        .setKeyTimes = sel("setKeyTimes:"),
        .setTimingFunctions = sel("setTimingFunctions:"),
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

    fn unref(self: *Sprite, gpa: Allocator) void {
        self.refs -= 1;
        if (self.refs != 0) return;
        gpa.free(self.pix);
        gpa.destroy(self);
    }
};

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
};

const ContentKey = struct {
    content: u32,
    sprite: SpriteKey = .{},
    /// The sprite's content hash, set only when `sprite_id == 0`: an unkeyed sprite is
    /// identified by its pixels, so new pixels refresh the layer and the same pixels do not.
    sprite_sum: u64 = 0,
    color: [4]u8 = .{ 0, 0, 0, 0 },
    corner_radius: f64 = 0,
};

const CachedSprite = struct {
    key: SpriteKey,
    surface: iosurface.IOSurfaceRef,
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
    content_layer: Id,
    /// The clip layer is in a layer: the content layer of the slot `parent_serial`, or the root
    /// for 0.
    attached: bool = false,
    parent_serial: u64 = 0,
    content: ?ContentKey = null,
    tracks: [prop_count]Applied = @splat(.at_rest),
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
        const next = a.alloc(Layer, layers.len) catch return error.OutOfMemory;
        var made: usize = 0;
        errdefer for (next[0..made]) |l| {
            if (l.sprite) |s| s.unref(gpa);
        };
        // The IDs seen so far, for a parent to be one of and a layer's own not to be.
        var ids: std.AutoHashMapUnmanaged(u64, void) = .empty;
        ids.ensureTotalCapacity(a, @intCast(layers.len)) catch return error.OutOfMemory;

        for (layers, 0..) |*src, i| {
            if (src.parent != 0 and !ids.contains(src.parent)) return error.InvalidArgument;
            if (src.id != 0) {
                if (from == .layers and ids.contains(src.id)) return error.InvalidArgument;
                ids.putAssumeCapacity(src.id, {});
            }
            if (!finite(src.scale) or !finite(src.anchor_x) or !finite(src.anchor_y) or !finite(src.clip_radius) or !finite(src.corner_radius)) {
                return error.InvalidArgument;
            }
            if (src.track_count > prop_count or (src.track_count != 0 and src.tracks == null)) return error.InvalidArgument;

            var sprite: ?*Sprite = null;
            var content = src.content;
            switch (content) {
                abi.motion_content_none, abi.motion_content_rect => {},
                abi.motion_content_sprite => {
                    if (src.sprite_width == 0 or src.sprite_height == 0) {
                        // A sprite with no pixels shows nothing.
                        content = abi.motion_content_none;
                    } else {
                        sprite = try self.ownSprite(gpa, next[0..made], src);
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

            // The layer this one was in the list before, whose running tracks it goes on with.
            const old: ?*const Layer = blk: {
                if (src.id != 0) {
                    for (self.pending) |*p| {
                        if (p.id == src.id) break :blk p;
                    }
                } else if (i < self.pending.len and self.pending[i].id == 0) {
                    break :blk &self.pending[i];
                }
                break :blk null;
            };
            const tracks = a.alloc(Track, src.track_count) catch return error.OutOfMemory;
            var seen: [prop_count]bool = @splat(false);
            for (tracks, 0..) |*t, j| {
                t.* = try recordTrack(a, &src.tracks.?[j], host_now);
                if (seen[t.prop]) return error.InvalidArgument;
                seen[t.prop] = true;
                if (t.constant()) continue;
                for ((old orelse continue).tracks) |*o| {
                    if (o.prop != t.prop or o.constant() or o.shape != t.shape) continue;
                    if (t.keep_phase or @abs(t.begin - o.begin) <= begin_tolerance) t.begin = o.begin;
                    break;
                }
            }
            if (seen[abi.motion_scale] and (seen[abi.motion_scale_x] or seen[abi.motion_scale_y])) return error.InvalidArgument;
            next[i].tracks = tracks;
        }

        self.releasePending(gpa);
        self.pending = next;
        self.pending_arena = arena;
        self.dirty = true;
    }

    /// Returns a referenced copy of `src`'s sprite, sharing the copy a layer in `next` or one
    /// still pending already holds: of the same name for a keyed sprite, whose pixels are then
    /// not read, or of the same pixels.
    fn ownSprite(self: *Manager, gpa: Allocator, next: []const Layer, src: *const abi.MotionLayer) Error!*Sprite {
        const w = src.sprite_width;
        const h = src.sprite_height;
        const keyed = src.sprite_id != 0;
        const row: usize = @as(usize, w) * 4;
        const pixels: ?[*]const u8 = if (src.sprite_stride >= @as(u64, w) * 4) src.sprite else null;
        var sum: u64 = 0;
        if (!keyed) {
            sum = spriteSum(pixels orelse return error.InvalidArgument, row, h, src.sprite_stride);
            self.sprites_hashed += 1;
        }
        for ([_][]const Layer{ next, self.pending }) |list| {
            for (list) |l| {
                const s = l.sprite orelse continue;
                if (s.id != src.sprite_id or s.width != w or s.height != h) continue;
                if (if (keyed) s.version == src.sprite_version else s.sum == sum) {
                    s.refs += 1;
                    return s;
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

    fn releasePending(self: *Manager, gpa: Allocator) void {
        for (self.pending) |l| {
            if (l.sprite) |s| s.unref(gpa);
        }
        self.pending = &.{};
        if (self.pending_arena) |*arena| arena.deinit();
        self.pending_arena = null;
    }

    /// Whether layers, cached images or a color space are held.
    pub fn hasLayers(self: *const Manager) bool {
        return self.slots.items.len != 0 or self.root != null or self.sprite_cache.items.len != 0 or self.cg_space != null;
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
        for (self.sprite_cache.items) |e| cf.release(e.surface);
        self.sprite_cache.clearRetainingCapacity();
        if (self.cg_space) |cs| {
            cf.releaseCGColorSpace(cs);
            self.cg_space = null;
        }
    }

    /// Returns a +1 IOSurface of `sprite` multiplied by `key.color`, from the cache when the
    /// sprite is keyed, or null when none can be made. The caller releases it.
    ///
    /// A layer shows an IOSurface as the window server has it, which matches its colors to the
    /// display on the GPU. A CGImage it would first draw again in this process, to convert its
    /// colors on the CPU, and keep two copies more of.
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
        const w: usize = sprite.width;
        const h: usize = sprite.height;
        if (w == 0 or h == 0) return null;
        const surface = iosurface.createBGRA(sprite.width, sprite.height, color_space) orelse return null;
        const px = iosurface.lock(surface) orelse {
            cff.cf_release(surface);
            return null;
        };
        if (px.stride < w * 4) {
            iosurface.unlock(surface);
            cff.cf_release(surface);
            return null;
        }
        // Premultiplied BGRA of the sprite multiplied by the tint: a white premultiplied mask
        // (r==g==b==a) comes out as the tint by its alpha, and a colored sprite keeps its own
        // colors.
        const tr: u32 = key.color[0];
        const tg: u32 = key.color[1];
        const tb: u32 = key.color[2];
        const ta: u32 = key.color[3];
        for (0..h) |y| {
            const src = sprite.pix[y * w * 4 ..][0 .. w * 4];
            const dst = px.base[y * px.stride ..][0 .. w * 4];
            var i: usize = 0;
            while (i < w * 4) : (i += 4) {
                const sa: u32 = src[i + 3];
                if (sa == 0 or ta == 0) {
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
        iosurface.unlock(surface);
        self.sprites_built += 1;
        if (key.sprite_id != 0) {
            if (self.sprite_cache.items.len >= max_cached_sprites) self.evictLeastRecentlyUsed();
            self.sprite_clock += 1;
            if (self.sprite_cache.append(gpa, .{ .key = key, .surface = surface, .used = self.sprite_clock })) |_| {
                _ = cff.cf_retain(surface);
            } else |_| {}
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
        cf.release(self.sprite_cache.items[oldest].surface);
        _ = self.sprite_cache.swapRemove(oldest);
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

        for (self.slots.items) |s| s.used = false;
        for (self.pending, 0..) |*l, i| {
            // The slot of the layer this one is in, placed earlier in this pass.
            var parent: ?*Slot = null;
            if (l.parent != 0) {
                for (next.items) |p| {
                    if (p.id == l.parent) parent = p;
                }
                if (parent == null) continue;
            }
            // A layer keeps its Core Animation layers, and so its running animations, by its
            // ID; an unnamed one by its place in the list.
            var slot: ?*Slot = null;
            if (l.id != 0) {
                slot = self.findSlot(l.id);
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

            const parent_serial: u64 = if (parent) |p| p.serial else 0;
            if (!s.attached or s.parent_serial != parent_serial) {
                // addSublayer takes the layer out of the one it was in.
                msg(void, if (parent) |p| p.content_layer else self.root, r.addSublayer, .{s.clip_layer});
                s.attached = true;
                s.parent_serial = parent_serial;
            }
            // Later in the list is nearer the viewer, among the layers of one parent.
            msg(void, s.clip_layer, r.setZPosition, .{@as(f64, @floatFromInt(i))});

            // No clip and no clip radius leaves the layer clipped by what holds it alone (the
            // root masks to the surface), so a hop or a turned corner is never cut to the frame.
            const has_clip = !rectEmpty(l.clip) or l.clip_radius > 0;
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
                    const untinted = std.mem.eql(u8, &l.color, &.{ 0, 0, 0, 0 });
                    ck.sprite = .{
                        .sprite_id = sp.id,
                        .version = sp.version,
                        .width = sp.width,
                        .height = sp.height,
                        .color = if (untinted) .{ 255, 255, 255, 255 } else l.color,
                    };
                    if (sp.id == 0) ck.sprite_sum = sp.sum;
                },
                else => {},
            }
            if (s.content == null or !std.meta.eql(s.content.?, ck)) {
                const set_contents = objc.get().sels.setContents;
                switch (l.content) {
                    abi.motion_content_sprite => {
                        const surface = self.surfaceForSprite(gpa, ck.sprite, l.sprite.?, color_space);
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
        for (&s.tracks, want, 0..) |*cur, wanted, p| {
            // A translation is in pixels, the layer's in points.
            const unit: f64 = switch (p) {
                abi.motion_translate_x => sx,
                abi.motion_translate_y => sy,
                else => 1,
            };
            const t = wanted orelse {
                switch (cur.*) {
                    .at_rest => continue,
                    .animated => msg(void, s.content_layer, r.removeAnimationForKey, .{r.anim_keys[p]}),
                    .constant => {},
                }
                setProperty(r, s.content_layer, p, rest[p]);
                cur.* = .at_rest;
                continue;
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
                .constant => setProperty(r, s.content_layer, p, rest[p]),
                .at_rest => {},
            }
            // Out of memory, the property is tried again when the layers are next set.
            const anim = buildAnimation(gpa, r, t, unit) orelse continue;
            // Adding under the same key replaces the animation that was there.
            msg(void, s.content_layer, r.addAnimation_forKey, .{ anim, r.anim_keys[p] });
            cur.* = .{ .animated = .{ .shape = t.shape, .begin = t.begin, .unit = unit } };
            self.animations_set += 1;
        }
    }
};

inline fn f(v: i32) f64 {
    return @floatFromInt(v);
}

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
        try std.testing.expectEqual(if (chained) abi.motion_caps_tracks | abi.motion_caps_commit_now else @as(u32, 0), be.surfaceMotionCaps(surface));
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

        try be.disposeSurface(surface);
        try std.testing.expect(!be.surfaceSupportsLoops(surface));
        try std.testing.expectError(error.Unsupported, be.surfaceSetLoops(surface, &loops));
        try std.testing.expectEqual(@as(u32, 0), be.surfaceMotionCaps(surface));
        try std.testing.expectError(error.Unsupported, be.surfaceSetMotionLayers(surface, &layers, true));
    }
}
