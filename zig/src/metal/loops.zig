//! Compositor-driven loops: a spinner, a pulsing placeholder or a hopping mark shown as Core
//! Animation sublayers over a swap chain's layer, which the window server animates. While only
//! loops move, the app submits nothing to the GPU. Matches Go `loops_macos.go`.

const std = @import("std");
const Allocator = std.mem.Allocator;
const abi = @import("../abi.zig");
const dynlib = @import("../dynlib.zig");
const errors = @import("../errors.zig");
const sync = @import("../sync.zig");
const objc = @import("objc.zig");
const cf = @import("cf.zig");

const Error = errors.Error;
const Id = objc.Id;
const Class = objc.Class;
const Sel = objc.Sel;

/// Most keyed sprites (`sprite_id != 0`) whose images a manager keeps for reuse.
pub const max_cached_sprites: usize = 32;

const CGPoint = extern struct { x: f64, y: f64 };
const CGRect = extern struct { origin: CGPoint, size: objc.CGSize };

const cg_image_alpha_premultiplied_last: u32 = 1;
const cg_bitmap_byte_order_32_big: u32 = 4 << 12;

const CGColorRef = ?*anyopaque;
const CGImageRef = ?*anyopaque;
const CGDataProviderRef = ?*anyopaque;
const CFDataRef = ?*anyopaque;

/// The classes, selectors, functions and strings loops need beyond what `objc.zig` loads.
const Runtime = struct {
    CABasicAnimation: Class,
    CAKeyframeAnimation: Class,
    CAMediaTimingFunction: Class,
    NSNumber: Class,
    NSArray: Class,

    addSublayer: Sel,
    removeFromSuperlayer: Sel,
    setFrame: Sel,
    setGeometryFlipped: Sel,
    setMasksToBounds: Sel,
    setCornerRadius: Sel,
    setContentsScale: Sel,
    setBackgroundColor: Sel,
    addAnimation_forKey: Sel,
    removeAnimationForKey: Sel,
    animationForKey: Sel,
    animationWithKeyPath: Sel,
    setFromValue: Sel,
    setToValue: Sel,
    setValues: Sel,
    setKeyTimes: Sel,
    setTimingFunctions: Sel,
    setDuration: Sel,
    setBeginTime: Sel,
    setRepeatCount: Sel,
    setRemovedOnCompletion: Sel,
    functionWithName: Sel,
    numberWithDouble: Sel,
    doubleValue: Sel,
    arrayWithObjects_count: Sel,
    valueForKeyPath: Sel,

    ca_current_media_time: *const fn () callconv(.c) f64,
    cg_color_create: *const fn (cf.CGColorSpaceRef, [*]const f64) callconv(.c) CGColorRef,
    cg_color_release: *const fn (CGColorRef) callconv(.c) void,
    cf_data_create: *const fn (cf.CFAllocatorRef, [*]const u8, isize) callconv(.c) CFDataRef,
    cg_data_provider_create_with_cf_data: *const fn (CFDataRef) callconv(.c) CGDataProviderRef,
    cg_data_provider_release: *const fn (CGDataProviderRef) callconv(.c) void,
    cg_image_create: *const fn (usize, usize, usize, usize, usize, cf.CGColorSpaceRef, u32, CGDataProviderRef, ?*const f64, bool, u32) callconv(.c) CGImageRef,
    cg_image_release: *const fn (CGImageRef) callconv(.c) void,

    // NSStrings kept for the life of the process.
    key_loop_anim: Id,
    key_rotation_z: Id,
    key_opacity: Id,
    key_translation_y: Id,
    key_bounds_width: Id,
    key_bounds_height: Id,
    timing_ease_in_ease_out: Id,
};

var runtime: sync.LazyOnce(Runtime, loadRuntime) = .{};

fn loadRuntime() ?Runtime {
    const rt = objc.ensureLoaded() orelse return null;
    if (cf.ensureLoaded() == null) return null;
    var qc = dynlib.DynLib.openZ("/System/Library/Frameworks/QuartzCore.framework/QuartzCore") catch return null;
    var cg = dynlib.DynLib.openZ("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics") catch return null;
    var cfl = dynlib.DynLib.openZ("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation") catch return null;

    const class = rt.objc_getClass;
    const sel = rt.sel_registerName;
    const r: Runtime = .{
        .CABasicAnimation = class("CABasicAnimation") orelse return null,
        .CAKeyframeAnimation = class("CAKeyframeAnimation") orelse return null,
        .CAMediaTimingFunction = class("CAMediaTimingFunction") orelse return null,
        .NSNumber = class("NSNumber") orelse return null,
        .NSArray = class("NSArray") orelse return null,

        .addSublayer = sel("addSublayer:"),
        .removeFromSuperlayer = sel("removeFromSuperlayer"),
        .setFrame = sel("setFrame:"),
        .setGeometryFlipped = sel("setGeometryFlipped:"),
        .setMasksToBounds = sel("setMasksToBounds:"),
        .setCornerRadius = sel("setCornerRadius:"),
        .setContentsScale = sel("setContentsScale:"),
        .setBackgroundColor = sel("setBackgroundColor:"),
        .addAnimation_forKey = sel("addAnimation:forKey:"),
        .removeAnimationForKey = sel("removeAnimationForKey:"),
        .animationForKey = sel("animationForKey:"),
        .animationWithKeyPath = sel("animationWithKeyPath:"),
        .setFromValue = sel("setFromValue:"),
        .setToValue = sel("setToValue:"),
        .setValues = sel("setValues:"),
        .setKeyTimes = sel("setKeyTimes:"),
        .setTimingFunctions = sel("setTimingFunctions:"),
        .setDuration = sel("setDuration:"),
        .setBeginTime = sel("setBeginTime:"),
        .setRepeatCount = sel("setRepeatCount:"),
        .setRemovedOnCompletion = sel("setRemovedOnCompletion:"),
        .functionWithName = sel("functionWithName:"),
        .numberWithDouble = sel("numberWithDouble:"),
        .doubleValue = sel("doubleValue"),
        .arrayWithObjects_count = sel("arrayWithObjects:count:"),
        .valueForKeyPath = sel("valueForKeyPath:"),

        .ca_current_media_time = qc.lookup(*const fn () callconv(.c) f64, "CACurrentMediaTime") orelse return null,
        .cg_color_create = cg.lookup(*const fn (cf.CGColorSpaceRef, [*]const f64) callconv(.c) CGColorRef, "CGColorCreate") orelse return null,
        .cg_color_release = cg.lookup(*const fn (CGColorRef) callconv(.c) void, "CGColorRelease") orelse return null,
        .cf_data_create = cfl.lookup(*const fn (cf.CFAllocatorRef, [*]const u8, isize) callconv(.c) CFDataRef, "CFDataCreate") orelse return null,
        .cg_data_provider_create_with_cf_data = cg.lookup(*const fn (CFDataRef) callconv(.c) CGDataProviderRef, "CGDataProviderCreateWithCFData") orelse return null,
        .cg_data_provider_release = cg.lookup(*const fn (CGDataProviderRef) callconv(.c) void, "CGDataProviderRelease") orelse return null,
        .cg_image_create = cg.lookup(*const fn (usize, usize, usize, usize, usize, cf.CGColorSpaceRef, u32, CGDataProviderRef, ?*const f64, bool, u32) callconv(.c) CGImageRef, "CGImageCreate") orelse return null,
        .cg_image_release = cg.lookup(*const fn (CGImageRef) callconv(.c) void, "CGImageRelease") orelse return null,

        .key_loop_anim = objc.nsStringFromSlice("ggfx.loop"),
        .key_rotation_z = objc.nsStringFromSlice("transform.rotation.z"),
        .key_opacity = objc.nsStringFromSlice("opacity"),
        .key_translation_y = objc.nsStringFromSlice("transform.translation.y"),
        .key_bounds_width = objc.nsStringFromSlice("bounds.size.width"),
        .key_bounds_height = objc.nsStringFromSlice("bounds.size.height"),
        .timing_ease_in_ease_out = objc.nsStringFromSlice("easeInEaseOut"),
    };
    return r;
}

/// A sprite's pixels as the manager owns them: tightly packed premultiplied RGBA rows, shared by
/// the pending loops that show the same pixels.
const Sprite = struct {
    width: u32,
    height: u32,
    /// Content hash of `pix`.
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

/// A loop as `setPending` recorded it.
const Loop = struct {
    id: u64,
    bounds: abi.Rect,
    clip: abi.Rect,
    scale: f64,
    sprite_id: u64,
    sprite: ?*Sprite,
    color: [4]u8,
    clip_radius: f32,
    corner_radius: f32,
    kind: u32,
    min_opacity: f32,
    period_ns: u64,
    phase_ns: u64,
    hop_px: f32,
};

const AnimKey = struct {
    kind: u32,
    period_ns: u64,
    min_opacity: f32,
    hop_pt: f64,
};

const SpriteKey = struct {
    sprite_id: u64 = 0,
    width: u32 = 0,
    height: u32 = 0,
    color: [4]u8 = .{ 0, 0, 0, 0 },
};

const ContentKey = struct {
    has_sprite: bool,
    sprite: SpriteKey = .{},
    /// The sprite's content hash, set only when `sprite_id == 0`: an unkeyed sprite is
    /// identified by its pixels, so new pixels refresh the layer and the same pixels do not.
    sprite_sum: u64 = 0,
    color: [4]u8,
    corner_radius: f64,
};

const CachedSprite = struct {
    key: SpriteKey,
    img: CGImageRef,
    used: u64,
};

/// The clip and content layers of one loop on the screen.
const Slot = struct {
    id: u64,
    clip_layer: Id,
    content_layer: Id,
    anim: ?AnimKey = null,
    content: ?ContentKey = null,
    used: bool = false,

    fn destroy(self: *Slot, gpa: Allocator, r: *const Runtime) void {
        if (self.content_layer != null) {
            msg(void, self.content_layer, r.removeAnimationForKey, .{r.key_loop_anim});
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
        else => @compileError("msg: too many arguments"),
    };
}

fn rectEmpty(r: abi.Rect) bool {
    return r.x1 <= r.x0 or r.y1 <= r.y0;
}

/// The content hash of `h` rows of `row` bytes, `stride` bytes apart.
fn spriteSum(src: [*]const u8, row: usize, h: u32, stride: usize) u64 {
    var hasher = std.hash.Wyhash.init(0x67676678);
    for (0..h) |y| hasher.update(src[y * stride ..][0..row]);
    return hasher.final();
}

/// Owns the loops asked for and the layers that show them. Every method runs with the swap
/// chain's mutex held; those that touch layers run inside a CATransaction with actions disabled.
pub const Manager = struct {
    /// The allocator the first `setPending` came with; null while no loop was ever set.
    gpa: ?Allocator = null,
    root: Id = null,
    pending: std.ArrayList(Loop) = .empty,
    /// The pending loops differ from what the layers show: the next `apply` rebuilds them.
    dirty: bool = false,
    last_px_w: u32 = 0,
    last_px_h: u32 = 0,
    cg_space: cf.CGColorSpaceRef = null,
    slots: std.ArrayList(*Slot) = .empty,
    /// Images of keyed sprites, kept until evicted least recently used first or cleared.
    sprite_cache: std.ArrayList(CachedSprite) = .empty,
    sprite_clock: u64 = 0,

    // What `apply` did so far, for tests.
    slots_made: u64 = 0,
    contents_set: u64 = 0,
    animations_set: u64 = 0,
    sprites_built: u64 = 0,

    /// Whether the loops' classes and functions are there to show loops at all.
    pub fn available() bool {
        return runtime.get() != null;
    }

    /// Records `loops` for the next `apply`, copying each sprite's pixels (a copy already
    /// pending for the same pixels is shared), so the caller may reuse its buffers at once.
    /// On an error nothing changes.
    pub fn setPending(self: *Manager, gpa: Allocator, loops: []const abi.NativeLoop) Error!void {
        self.gpa = gpa;
        if (loops.len == 0) {
            if (self.pending.items.len > 0 or self.slots.items.len > 0) {
                self.releasePending(gpa);
                self.dirty = true;
            }
            return;
        }
        var next: std.ArrayList(Loop) = .empty;
        errdefer {
            for (next.items) |l| {
                if (l.sprite) |s| s.unref(gpa);
            }
            next.deinit(gpa);
        }
        next.ensureTotalCapacity(gpa, loops.len) catch return error.OutOfMemory;
        for (loops) |*lp| {
            var sprite: ?*Sprite = null;
            if (lp.sprite) |src| {
                if (lp.sprite_width == 0 or lp.sprite_height == 0 or lp.sprite_stride < lp.sprite_width * 4) {
                    return error.InvalidArgument;
                }
                sprite = try self.ownSprite(gpa, next.items, src, lp.sprite_width, lp.sprite_height, lp.sprite_stride);
            }
            next.appendAssumeCapacity(.{
                .id = lp.id,
                .bounds = lp.bounds,
                .clip = lp.clip,
                .scale = lp.scale,
                .sprite_id = lp.sprite_id,
                .sprite = sprite,
                .color = lp.color,
                .clip_radius = lp.clip_radius,
                .corner_radius = lp.corner_radius,
                .kind = lp.kind,
                .min_opacity = lp.min_opacity,
                .period_ns = lp.period_ns,
                .phase_ns = lp.phase_ns,
                .hop_px = lp.hop_px,
            });
        }
        self.releasePending(gpa);
        self.pending.deinit(gpa);
        self.pending = next;
        self.dirty = true;
    }

    /// Returns a referenced copy of the `w`x`h` pixels at `src`, sharing the copy a loop
    /// in `next` or one still pending already holds for the same pixels.
    fn ownSprite(self: *Manager, gpa: Allocator, next: []const Loop, src: [*]const u8, w: u32, h: u32, stride: u32) Error!*Sprite {
        const row: usize = @as(usize, w) * 4;
        const sum = spriteSum(src, row, h, stride);
        for ([_][]const Loop{ next, self.pending.items }) |list| {
            for (list) |l| {
                const s = l.sprite orelse continue;
                if (s.sum == sum and s.width == w and s.height == h) {
                    s.refs += 1;
                    return s;
                }
            }
        }
        const pix = gpa.alloc(u8, row * h) catch return error.OutOfMemory;
        for (0..h) |y| {
            @memcpy(pix[y * row ..][0..row], src[y * @as(usize, stride) ..][0..row]);
        }
        const s = gpa.create(Sprite) catch {
            gpa.free(pix);
            return error.OutOfMemory;
        };
        s.* = .{ .width = w, .height = h, .sum = sum, .pix = pix, .refs = 1 };
        return s;
    }

    fn releasePending(self: *Manager, gpa: Allocator) void {
        for (self.pending.items) |l| {
            if (l.sprite) |s| s.unref(gpa);
        }
        self.pending.clearRetainingCapacity();
    }

    /// Whether layers, cached images or a color space are held.
    pub fn hasLayers(self: *const Manager) bool {
        return self.slots.items.len != 0 or self.root != null or self.sprite_cache.items.len != 0 or self.cg_space != null;
    }

    /// Forgets the pending loops and tears down every layer and cached sprite, for a swap chain
    /// released for good.
    pub fn clear(self: *Manager) void {
        const gpa = self.gpa orelse return;
        self.releasePending(gpa);
        self.pending.deinit(gpa);
        self.pending = .empty;
        self.dirty = false;
        self.destroyLayers(gpa);
        self.slots.deinit(gpa);
        self.slots = .empty;
        self.sprite_cache.deinit(gpa);
        self.sprite_cache = .empty;
    }

    /// Tears down every layer and cached sprite, for a swap chain whose window is no longer
    /// shown, but keeps the pending loops and marks them dirty: the first present after the
    /// window returns shows them again, as nobody sets loops again that did not change.
    pub fn dropLayers(self: *Manager) void {
        const gpa = self.gpa orelse return;
        self.destroyLayers(gpa);
        self.dirty = self.pending.items.len > 0;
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
        for (self.sprite_cache.items) |e| r.cg_image_release(e.img);
        self.sprite_cache.clearRetainingCapacity();
        if (self.cg_space) |cs| {
            cf.releaseCGColorSpace(cs);
            self.cg_space = null;
        }
    }

    /// Returns a +1 image of `sprite` tinted with `key.color`, from the cache when the sprite is
    /// keyed. The caller releases it.
    fn imageForSprite(self: *Manager, gpa: Allocator, r: *const Runtime, key: SpriteKey, sprite: *const Sprite, cs: cf.CGColorSpaceRef) CGImageRef {
        const cff = cf.ensureLoaded() orelse return null;
        if (key.sprite_id != 0) {
            for (self.sprite_cache.items) |*e| {
                if (!std.meta.eql(e.key, key)) continue;
                self.sprite_clock += 1;
                e.used = self.sprite_clock;
                return cff.cf_retain(e.img);
            }
        }
        // Premultiplied RGBA multiplied by the tint: a white premultiplied mask (r==g==b==a)
        // comes out as the tint by its alpha, and a colored sprite keeps its own colors.
        const buf = gpa.alloc(u8, sprite.pix.len) catch return null;
        defer gpa.free(buf);
        @memset(buf, 0);
        const tr: u32 = key.color[0];
        const tg: u32 = key.color[1];
        const tb: u32 = key.color[2];
        const ta: u32 = key.color[3];
        var i: usize = 0;
        while (i < sprite.pix.len) : (i += 4) {
            const sa: u32 = sprite.pix[i + 3];
            if (sa == 0 or ta == 0) continue;
            const sr: u32 = sprite.pix[i + 0];
            const sg: u32 = sprite.pix[i + 1];
            const sb: u32 = sprite.pix[i + 2];
            buf[i + 0] = @intCast((sr * tr * ta + 32512) / 65025);
            buf[i + 1] = @intCast((sg * tg * ta + 32512) / 65025);
            buf[i + 2] = @intCast((sb * tb * ta + 32512) / 65025);
            buf[i + 3] = @intCast((sa * ta + 127) / 255);
        }
        const data = r.cf_data_create(null, buf.ptr, @intCast(buf.len)) orelse return null;
        const provider = r.cg_data_provider_create_with_cf_data(data);
        cff.cf_release(data);
        if (provider == null) return null;
        const img = r.cg_image_create(
            sprite.width,
            sprite.height,
            8,
            32,
            @as(usize, sprite.width) * 4,
            cs,
            cg_bitmap_byte_order_32_big | cg_image_alpha_premultiplied_last,
            provider,
            null,
            true,
            0,
        );
        r.cg_data_provider_release(provider);
        if (img == null) return null;
        self.sprites_built += 1;
        if (key.sprite_id != 0) {
            if (self.sprite_cache.items.len >= max_cached_sprites) self.evictLeastRecentlyUsed(r);
            self.sprite_clock += 1;
            if (self.sprite_cache.append(gpa, .{ .key = key, .img = img, .used = self.sprite_clock })) |_| {
                _ = cff.cf_retain(img);
            } else |_| {}
        }
        return img;
    }

    /// Releases the least recently used cached sprite. A layer showing it keeps its own
    /// reference.
    fn evictLeastRecentlyUsed(self: *Manager, r: *const Runtime) void {
        if (self.sprite_cache.items.len == 0) return;
        var oldest: usize = 0;
        for (self.sprite_cache.items, 0..) |e, i| {
            if (e.used < self.sprite_cache.items[oldest].used) oldest = i;
        }
        r.cg_image_release(self.sprite_cache.items[oldest].img);
        _ = self.sprite_cache.swapRemove(oldest);
    }

    fn findSlot(self: *Manager, id: u64) ?*Slot {
        for (self.slots.items) |s| {
            if (s.id == id and !s.used) return s;
        }
        return null;
    }

    /// Makes `host`'s sublayers show the pending loops, inside the caller's CATransaction.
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

        if (self.pending.items.len == 0) {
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

        // Out of memory or of layers, the loops stay dirty and the next present tries again.
        var next: std.ArrayList(*Slot) = .empty;
        next.ensureTotalCapacity(gpa, self.pending.items.len) catch return;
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
        var scale = self.pending.items[0].scale;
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
        for (self.pending.items, 0..) |*lp, i| {
            if (rectEmpty(lp.bounds) or lp.period_ns == 0) continue;
            // A loop keeps its layers, and so its animation's phase, by its ID; an unnamed one
            // by its place in the list.
            var slot: ?*Slot = null;
            if (lp.id != 0) {
                slot = self.findSlot(lp.id);
            } else if (i < self.slots.items.len and !self.slots.items[i].used) {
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
                msg(void, clip_layer, r.addSublayer, .{content_layer});
                msg(void, self.root, r.addSublayer, .{clip_layer});
                made.* = .{ .id = lp.id, .clip_layer = clip_layer, .content_layer = content_layer };
                self.slots_made += 1;
                break :blk made;
            };
            s.id = lp.id;
            s.used = true;
            next.appendAssumeCapacity(s);

            // No clip and no clip radius means clipped to the surface alone, which the root
            // already does: a hop or a rotated corner is never cut to the loop's bounds.
            const has_clip = !rectEmpty(lp.clip) or lp.clip_radius > 0;
            msg(void, s.clip_layer, r.setMasksToBounds, .{@as(u8, @intFromBool(has_clip))});
            var clip_px: abi.Rect = .{ .x0 = 0, .y0 = 0, .x1 = 0, .y1 = 0 };
            var clip_frame = bounds;
            if (has_clip) {
                clip_px = if (rectEmpty(lp.clip)) lp.bounds else lp.clip;
                clip_frame = .{
                    .origin = .{ .x = f(clip_px.x0) * sx, .y = f(clip_px.y0) * sy },
                    .size = .{ .width = f(clip_px.x1 - clip_px.x0) * sx, .height = f(clip_px.y1 - clip_px.y0) * sy },
                };
            }
            msg(void, s.clip_layer, r.setFrame, .{clip_frame});
            msg(void, s.clip_layer, r.setCornerRadius, .{@as(f64, lp.clip_radius) * sx});

            const content_frame: CGRect = .{
                .origin = .{ .x = f(lp.bounds.x0 - clip_px.x0) * sx, .y = f(lp.bounds.y0 - clip_px.y0) * sy },
                .size = .{ .width = f(lp.bounds.x1 - lp.bounds.x0) * sx, .height = f(lp.bounds.y1 - lp.bounds.y0) * sy },
            };
            msg(void, s.content_layer, r.setFrame, .{content_frame});
            msg(void, s.content_layer, r.setContentsScale, .{if (lp.scale > 0) lp.scale else scale});

            // The content changes only when what it shows does.
            var ck: ContentKey = .{
                .has_sprite = lp.sprite != null,
                .color = lp.color,
                .corner_radius = @as(f64, lp.corner_radius) * sx,
            };
            if (lp.sprite) |sp| {
                ck.sprite = .{ .sprite_id = lp.sprite_id, .width = sp.width, .height = sp.height, .color = lp.color };
                if (lp.sprite_id == 0) ck.sprite_sum = sp.sum;
            }
            if (s.content == null or !std.meta.eql(s.content.?, ck)) {
                if (lp.sprite) |sp| {
                    const img = self.imageForSprite(gpa, r, ck.sprite, sp, cs);
                    msg(void, s.content_layer, r.setBackgroundColor, .{@as(CGColorRef, null)});
                    msg(void, s.content_layer, r.setCornerRadius, .{@as(f64, 0)});
                    msg(void, s.content_layer, objc.get().sels.setContents, .{@as(?*anyopaque, img)});
                    if (img != null) r.cg_image_release(img);
                } else {
                    msg(void, s.content_layer, objc.get().sels.setContents, .{@as(?*anyopaque, null)});
                    const comps = [4]f64{
                        @as(f64, @floatFromInt(lp.color[0])) / 255.0,
                        @as(f64, @floatFromInt(lp.color[1])) / 255.0,
                        @as(f64, @floatFromInt(lp.color[2])) / 255.0,
                        @as(f64, @floatFromInt(lp.color[3])) / 255.0,
                    };
                    const color = r.cg_color_create(cs, &comps);
                    msg(void, s.content_layer, r.setBackgroundColor, .{color});
                    if (color != null) r.cg_color_release(color);
                    msg(void, s.content_layer, r.setCornerRadius, .{ck.corner_radius});
                }
                s.content = ck;
                self.contents_set += 1;
            }

            // The animation changes only when the motion does, so a loop that moves or resizes
            // keeps its phase.
            const ak: AnimKey = .{
                .kind = lp.kind,
                .period_ns = lp.period_ns,
                .min_opacity = lp.min_opacity,
                .hop_pt = @as(f64, lp.hop_px) * sy,
            };
            if (s.anim == null or !std.meta.eql(s.anim.?, ak)) {
                if (buildAnimation(r, lp, ak)) |anim| {
                    msg(void, s.content_layer, r.addAnimation_forKey, .{ anim, r.key_loop_anim });
                    self.animations_set += 1;
                }
                s.anim = ak;
            }
        }

        for (self.slots.items) |s| {
            if (!s.used) s.destroy(gpa, r);
        }
        self.slots.deinit(gpa);
        self.slots = next;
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

/// An autoreleased animation for `lp`, repeating forever from its phase, or null for a kind
/// this driver does not know.
fn buildAnimation(r: *const Runtime, lp: *const Loop, ak: AnimKey) ?Id {
    const ns: f64 = std.time.ns_per_s;
    const duration = @as(f64, @floatFromInt(lp.period_ns)) / ns;
    if (duration <= 0) return null;
    const begin = r.ca_current_media_time() - @as(f64, @floatFromInt(lp.phase_ns)) / ns;

    var anim: Id = null;
    switch (lp.kind) {
        abi.native_loop_rotate => {
            anim = msg(Id, r.CABasicAnimation, r.animationWithKeyPath, .{r.key_rotation_z});
            msg(void, anim, r.setFromValue, .{number(r, 0)});
            msg(void, anim, r.setToValue, .{number(r, 2 * std.math.pi)});
        },
        abi.native_loop_pulse, abi.native_loop_hop => {
            const pulse = lp.kind == abi.native_loop_pulse;
            const rest: f64 = if (pulse) 1 else 0;
            const peak: f64 = if (pulse) std.math.clamp(@as(f64, lp.min_opacity), 0, 1) else ak.hop_pt;
            anim = msg(Id, r.CAKeyframeAnimation, r.animationWithKeyPath, .{if (pulse) r.key_opacity else r.key_translation_y});
            msg(void, anim, r.setValues, .{array(r, &.{ number(r, rest), number(r, peak), number(r, rest) })});
            msg(void, anim, r.setKeyTimes, .{array(r, &.{ number(r, 0), number(r, 0.5), number(r, 1) })});
            const ease = msg(Id, r.CAMediaTimingFunction, r.functionWithName, .{r.timing_ease_in_ease_out});
            msg(void, anim, r.setTimingFunctions, .{array(r, &.{ ease, ease })});
        },
        else => return null,
    }
    if (anim == null) return null;
    msg(void, anim, r.setDuration, .{duration});
    msg(void, anim, r.setBeginTime, .{begin});
    msg(void, anim, r.setRepeatCount, .{std.math.floatMax(f32)});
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

    try m.setPending(gpa, &.{ testLoop(7, 10, abi.native_loop_rotate), testLoop(9, 100, abi.native_loop_pulse), testLoop(11, 200, abi.native_loop_hop) });
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 3), m.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(host.id));
    try std.testing.expectEqual(@as(usize, 3), sublayerCount(m.root));
    try std.testing.expectEqual(@as(u64, 3), m.animations_set);
    for (m.slots.items) |s| {
        try std.testing.expect(msg(Id, s.content_layer, r.animationForKey, .{r.key_loop_anim}) != null);
    }
    // 800 pixels across 400 points: the loop at x=100..132 pixels lies at 50..66 points.
    try std.testing.expectEqual(@as(f64, 16), layerNumber(r, m.slots.items[1].content_layer, r.key_bounds_width));
    const pulse_layer = m.slots.items[1].content_layer;

    // The same loops moved and reordered keep their layers and their animations' phase.
    try m.setPending(gpa, &.{ testLoop(9, 140, abi.native_loop_pulse), testLoop(7, 10, abi.native_loop_rotate), testLoop(11, 200, abi.native_loop_hop) });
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
    try m.setPending(gpa, &.{ faster, recolored, testLoop(11, 200, abi.native_loop_hop) });
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 4), m.animations_set);
    try std.testing.expectEqual(@as(u64, 4), m.contents_set);
    try std.testing.expectEqual(@as(u64, 3), m.slots_made);

    // A loop that goes takes its layers; an empty one or one with no period shows nothing.
    var still = testLoop(13, 300, abi.native_loop_rotate);
    still.period_ns = 0;
    try m.setPending(gpa, &.{ testLoop(11, 200, abi.native_loop_hop), still });
    testApply(&m, host);
    try std.testing.expectEqual(@as(usize, 1), m.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(m.root));

    // No loops: the root leaves the host too.
    try m.setPending(gpa, &.{});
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
    try m.setPending(gpa, &.{testLoop(1, 10, abi.native_loop_rotate)});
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
    try m.setPending(gpa, &.{ testLoop(1, 10, abi.native_loop_rotate), testLoop(2, 100, abi.native_loop_pulse) });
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
    try std.testing.expectEqual(@as(usize, 0), m.pending.items.len);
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
    try m.setPending(gpa, &.{ lp, lp });
    // Both loops share one copy, 4x2 pixels tight.
    const owned = m.pending.items[0].sprite.?;
    try std.testing.expectEqual(owned, m.pending.items[1].sprite.?);
    try std.testing.expectEqual(@as(usize, 32), owned.pix.len);
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 2), m.sprites_built);

    // The caller reuses its buffer: nothing pending changes.
    @memset(&pix, 10);
    try std.testing.expectEqual(@as(u8, 200), owned.pix[0]);

    // The reused buffer set again holds new pixels: the layers show them anew.
    try m.setPending(gpa, &.{lp});
    try std.testing.expectEqual(@as(u8, 10), m.pending.items[0].sprite.?.pix[0]);
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.sprites_built);

    // The same pixels from another buffer are the same sprite: the copy is kept, nothing rebuilt.
    var other: [32]u8 = @splat(10);
    const kept = m.pending.items[0].sprite.?;
    lp.sprite = &other;
    lp.sprite_stride = 16;
    try m.setPending(gpa, &.{lp});
    try std.testing.expectEqual(kept, m.pending.items[0].sprite.?);
    testApply(&m, host);
    try std.testing.expectEqual(@as(u64, 3), m.sprites_built);

    // Pixels that do not fit their rows are refused, and what was pending stays.
    lp.sprite_stride = 8;
    try std.testing.expectError(error.InvalidArgument, m.setPending(gpa, &.{lp}));
    try std.testing.expectEqual(kept, m.pending.items[0].sprite.?);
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
            try mgr.setPending(a, &.{lp});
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
    try std.testing.expectEqual(@as(usize, 2), sc.loops.slots.items.len);
    try std.testing.expectEqual(@as(usize, 1), sublayerCount(sc.layer.id));

    // A present with the same loops makes nothing anew.
    try testPresent(&sc);
    try std.testing.expectEqual(@as(u64, 2), sc.loops.slots_made);
    try std.testing.expectEqual(@as(u64, 2), sc.loops.animations_set);

    // The window hides: the layers go with the buffers.
    sc.drop();
    try std.testing.expect(!sc.loops.hasLayers());
    try std.testing.expectEqual(@as(usize, 0), sublayerCount(sc.layer.id));

    // Its first frame back shows the loops again, though nobody set them again.
    try testPresent(&sc);
    try std.testing.expectEqual(@as(usize, 2), sc.loops.slots.items.len);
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
        try std.testing.expect(!be.surfaceSupportsLoops(surface + 1));
        try std.testing.expectError(error.Unsupported, be.surfaceSetLoops(surface + 1, &loops));

        try be.disposeSurface(surface);
        try std.testing.expect(!be.surfaceSupportsLoops(surface));
        try std.testing.expectError(error.Unsupported, be.surfaceSetLoops(surface, &loops));
    }
}
