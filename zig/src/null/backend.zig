const std = @import("std");
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const handles = @import("../handles.zig");
const state_cache = @import("../state_cache.zig");
const sync = @import("../sync.zig");
const replayer = @import("../replayer.zig");
const upload_arena = @import("../upload_arena.zig");
const pixel_regions = @import("../pixel_regions.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

const max_image_size: u32 = 16384;

const Image = struct {
    width: u32,
    height: u32,
    internal_width: u32,
    internal_height: u32,
    format: abi.PixelFormat,
    with_depth: bool,
    is_screen: bool,
    /// This backend imports nothing: a test sets it to have the replayer see an external image.
    is_external: bool = false,
    surface_handle: u64,
    pixels: []u8,
    depth_pixels: []f32,
};

const Shader = struct {
    format: u32,
    texture_count: u32,
    user_uniform_dwords: u32,
    flags: u32,
};

const Surface = struct {
    kind: u32,
    flags: u32,
    handle1: u64,
    handle2: u64,
    screen_image_id: u32 = 0,
    window_state: u32 = 0,
    drawn: bool = false,
    kept: bool = false,
};

/// Reference GPU-less backend for cross-OS testing, ABI validation, and CI.
pub const Backend = struct {
    gpa: Allocator,
    images: handles.HandleTable(Image) = .{},
    shaders: handles.HandleTable(Shader) = .{},
    surfaces: handles.SurfaceTable(Surface) = .{},
    surfaces_lock: sync.Mutex = .{},

    cache: state_cache.BindCache = .{},
    has_drawn: bool = false,

    occluded: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),

    begin_batch_calls: u64 = 0,
    submits: u64 = 0,
    draws: u64 = 0,
    depth_clears: u64 = 0,
    trims: u64 = 0,
    binds_skipped: u64 = 0,
    uploaded_bytes: u64 = 0,
    completed_frames: u64 = 0,

    shared_arena: []align(16) u8 = &.{},
    shared_arena_id: u32 = 0,
    next_arena_id: u32 = 0,
    has_vertices: bool = false,
    has_quads: bool = false,
    device_lost: std.atomic.Value(bool) = .init(false),
    fail_next_end_batch: ?struct { err: Error, mark_lost: bool } = null,
    fail_nth_new_image: ?struct { countdown: u32, err: Error } = null,
    fail_next_rollback: ?Error = null,

    pub fn init(gpa: Allocator, opts: *const abi.DeviceOptions, caps: *abi.DriverCaps, diag: *Diag) Error!*Backend {
        _ = diag;
        const self = gpa.create(Backend) catch return error.OutOfMemory;
        self.* = .{
            .gpa = gpa,
        };

        caps.* = std.mem.zeroes(abi.DriverCaps);
        caps.struct_size = @sizeOf(abi.DriverCaps);
        caps.backend = @backingInt(abi.Backend.null);
        caps.max_image_size = max_image_size;
        caps.flags = abi.cap_supports_a8 |
            abi.cap_kept_surfaces |
            abi.cap_damage_surfaces |
            abi.cap_shared_upload_arena |
            abi.cap_supports_3d |
            abi.cap_instanced_quads;
        caps.shader_format = @backingInt(abi.ShaderFormat.spirv);
        caps.shader_version = 10;
        caps.color_space = opts.color_space;
        caps.frames_in_flight = if (opts.frames_in_flight == 3) 3 else 2;
        const name = "ggfx-null";
        @memcpy(caps.device_name[0..name.len], name);
        caps.device_name[name.len] = 0;
        caps.max_upload_arena_bytes = upload_arena.max_size;
        caps.vertex_alignment = upload_arena.default_vertex_alignment;
        caps.reserved0 = 0;

        return self;
    }

    pub fn deinit(self: *Backend) void {
        const gpa = self.gpa;
        for (self.images.items.items) |*slot| {
            if (slot.*) |img| {
                if (img.pixels.len > 0) gpa.free(img.pixels);
                if (img.depth_pixels.len > 0) gpa.free(img.depth_pixels);
                slot.* = null;
            }
        }
        self.images.deinit(gpa);
        self.shaders.deinit(gpa);

        self.surfaces_lock.lock();
        self.surfaces.deinit(gpa);
        self.surfaces_lock.unlock();
        self.surfaces_lock.deinit();

        if (self.shared_arena.len > 0) {
            gpa.free(self.shared_arena);
            self.shared_arena = &.{};
        }

        gpa.destroy(self);
    }

    pub fn hasImage(self: *const Backend, id: u32) bool {
        return self.images.contains(id);
    }

    pub fn hasShader(self: *const Backend, id: u32) bool {
        return self.shaders.contains(id);
    }

    pub fn hasSurface(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        return self.surfaces.contains(handle);
    }

    pub fn imageMeta(self: *const Backend, id: u32) ?replayer.ImageMeta {
        if (id == 0 or id >= self.images.items.items.len) return null;
        const img = self.images.items.items[id] orelse return null;
        return .{
            .internal_width = img.internal_width,
            .internal_height = img.internal_height,
            .format = img.format,
            .is_screen = img.is_screen,
            .is_external = img.is_external,
            .surface_handle = img.surface_handle,
        };
    }

    pub fn activeSharedArenaInfo(self: *const Backend) upload_arena.SharedArenaInfo {
        if (self.shared_arena.len == 0 or self.shared_arena_id == 0) return .{};
        return .{
            .arena_id = self.shared_arena_id,
            .capacity = self.shared_arena.len,
            .vertex_alignment = upload_arena.default_vertex_alignment,
            .cpu_base = self.shared_arena.ptr,
        };
    }

    pub fn maxImageSize(self: *const Backend) u32 {
        _ = self;
        return max_image_size;
    }

    pub fn surfaceScreenImageId(self: *Backend, handle: u64) u32 {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const surf = self.surfaces.getOpt(handle) orelse return 0;
        return surf.screen_image_id;
    }

    fn clearAllSurfaceDrawn(self: *Backend) void {
        self.surfaces_lock.lock();
        var it = self.surfaces.iterator();
        while (it.next()) |entry| {
            entry.value.drawn = false;
        }
        self.surfaces_lock.unlock();
    }

    pub fn beginBatch(self: *Backend, diag: *Diag) Error!void {
        _ = diag;
        self.begin_batch_calls += 1;
        self.cache.reset();
        self.has_drawn = false;
    }

    pub fn abortBatch(self: *Backend) bool {
        self.cache.reset();
        self.has_drawn = false;
        self.has_vertices = false;
        self.has_quads = false;
        self.clearAllSurfaceDrawn();
        return self.device_lost.load(.acquire);
    }

    pub fn isDeviceLost(self: *const Backend) bool {
        return self.device_lost.load(.acquire);
    }

    pub fn endBatch(self: *Backend, mode: abi.FlushMode, res: *abi.SubmitResult, diag: *Diag) Error!void {
        if (self.fail_next_end_batch) |f| {
            self.fail_next_end_batch = null;
            if (f.mark_lost) self.device_lost.store(true, .release);
            diag.print("null: injected endBatch failure ({s})", .{@errorName(f.err)});
            return f.err;
        }
        self.submits += 1;
        res.* = std.mem.zeroes(abi.SubmitResult);

        switch (mode) {
            .intermediate => {},
            .end_frame => {
                self.clearAllSurfaceDrawn();
                self.completed_frames += 1;
            },
            .present => {
                var presented: u32 = 0;
                self.surfaces_lock.lock();
                var it = self.surfaces.iterator();
                while (it.next()) |entry| {
                    if (entry.value.drawn) {
                        entry.value.drawn = false;
                        entry.value.kept = true;
                        presented += 1;
                    }
                }
                self.surfaces_lock.unlock();
                self.completed_frames += 1;
                res.presented_surfaces = presented;
            },
        }
        res.completed_frames = self.completed_frames;
        if (self.occluded.load(.acquire)) {
            res.flags |= abi.result_occluded;
        }
    }

    pub fn setVertices(self: *Backend, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        _ = diag;
        if (vertices.len == 0 or indices.len == 0) return;
        const vbytes: u64 = @as(u64, vertices.len) * @sizeOf(f32);
        const ibytes: u64 = @as(u64, indices.len) * @sizeOf(u32);
        self.uploaded_bytes += vbytes + ibytes;
        self.cache.vertex_buffer = @intFromPtr(vertices.ptr);
        self.has_vertices = true;
    }

    pub fn setVerticesShared(
        self: *Backend,
        arena_id: u32,
        v_offset: u32,
        v_bytes: u32,
        i_offset: u32,
        i_bytes: u32,
        diag: *Diag,
    ) Error!void {
        if (v_bytes == 0 or i_bytes == 0) return;
        if (self.shared_arena.len == 0 or arena_id == 0 or arena_id != self.shared_arena_id) {
            diag.print("null: invalid or stale shared upload arena_id {d}", .{arena_id});
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(v_offset, v_bytes, upload_arena.default_vertex_alignment, self.shared_arena.len)) {
            diag.set("null: shared vertex slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(i_offset, i_bytes, @alignOf(u32), self.shared_arena.len)) {
            diag.set("null: shared index slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        self.uploaded_bytes += @as(u64, v_bytes) + @as(u64, i_bytes);
        self.cache.vertex_buffer = @intFromPtr(self.shared_arena.ptr) + v_offset;
        self.has_vertices = true;
    }

    pub fn setQuads(self: *Backend, quads: []const abi.QuadInstance, diag: *Diag) Error!void {
        _ = diag;
        if (quads.len == 0) return;
        const qbytes: u64 = @as(u64, quads.len) * @sizeOf(abi.QuadInstance);
        self.uploaded_bytes += qbytes;
        self.cache.vertex_buffer = @intFromPtr(quads.ptr);
        self.has_quads = true;
    }

    pub fn setQuadsShared(
        self: *Backend,
        arena_id: u32,
        offset: u32,
        bytes: u32,
        diag: *Diag,
    ) Error!void {
        if (bytes == 0) return;
        if (self.shared_arena.len == 0 or arena_id == 0 or arena_id != self.shared_arena_id) {
            diag.print("null: invalid or stale shared upload arena_id {d}", .{arena_id});
            return error.InvalidArgument;
        }
        if (!upload_arena.validateSharedRange(offset, bytes, upload_arena.default_vertex_alignment, self.shared_arena.len)) {
            diag.set("null: shared quad slice misaligned or out of arena bounds");
            return error.InvalidArgument;
        }
        self.uploaded_bytes += @as(u64, bytes);
        self.cache.vertex_buffer = @intFromPtr(self.shared_arena.ptr) + offset;
        self.has_quads = true;
    }

    pub fn newImage(
        self: *Backend,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        with_depth: bool,
        diag: *Diag,
    ) Error!void {
        if (self.fail_nth_new_image) |*f| {
            if (f.countdown == 0) {
                const err = f.err;
                self.fail_nth_new_image = null;
                diag.set("null: injected newImage failure");
                return err;
            }
            f.countdown -= 1;
        }
        if (w == 0 or h == 0 or w > max_image_size or h > max_image_size) {
            diag.print("invalid image dimensions {d}x{d}", .{ w, h });
            return error.InvalidArgument;
        }
        const internal_w = if (iw > 0) iw else w;
        const internal_h = if (ih > 0) ih else h;
        if (internal_w > max_image_size or internal_h > max_image_size) {
            diag.print("invalid internal image dimensions {d}x{d}", .{ internal_w, internal_h });
            return error.InvalidArgument;
        }
        const bpp: u64 = fmt.bytesPerPixel();
        const byte_len_u64 = @as(u64, internal_w) * @as(u64, internal_h) * bpp;
        const byte_len = std.math.cast(usize, byte_len_u64) orelse return error.OutOfMemory;

        const pixels = self.gpa.alloc(u8, byte_len) catch return error.OutOfMemory;
        errdefer self.gpa.free(pixels);
        @memset(pixels, 0);

        const depth_pixels: []f32 = if (with_depth) blk: {
            const depth_count_u64 = @as(u64, internal_w) * @as(u64, internal_h);
            const depth_count = std.math.cast(usize, depth_count_u64) orelse return error.OutOfMemory;
            const buf = self.gpa.alloc(f32, depth_count) catch return error.OutOfMemory;
            @memset(buf, 1.0);
            break :blk buf;
        } else &.{};
        errdefer if (depth_pixels.len > 0) self.gpa.free(depth_pixels);

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = internal_w,
            .internal_height = internal_h,
            .format = fmt,
            .with_depth = with_depth,
            .is_screen = false,
            .surface_handle = 0,
            .pixels = pixels,
            .depth_pixels = depth_pixels,
        });
    }

    pub fn newScreenImage(
        self: *Backend,
        id: u32,
        surface_handle: u64,
        w: u32,
        h: u32,
        diag: *Diag,
    ) Error!void {
        if (w == 0 or h == 0 or w > max_image_size or h > max_image_size) {
            diag.print("invalid screen image dimensions {d}x{d}", .{ w, h });
            return error.InvalidArgument;
        }
        self.surfaces_lock.lock();
        const has_surf = self.surfaces.contains(surface_handle);
        self.surfaces_lock.unlock();
        if (!has_surf) {
            diag.print("unknown surface_handle 0x{x}", .{surface_handle});
            return error.UnknownHandle;
        }

        try self.images.put(self.gpa, id, .{
            .width = w,
            .height = h,
            .internal_width = w,
            .internal_height = h,
            .format = .rgba8,
            .with_depth = false,
            .is_screen = true,
            .surface_handle = surface_handle,
            .pixels = &.{},
            .depth_pixels = &.{},
        });
        self.surfaces_lock.lock();
        if (self.surfaces.getOpt(surface_handle)) |surf| {
            surf.screen_image_id = id;
        }
        self.surfaces_lock.unlock();
    }

    pub fn disposeImage(self: *Backend, id: u32) Error!void {
        const img = try self.images.remove(id);
        if (img.is_screen) {
            self.surfaces_lock.lock();
            if (self.surfaces.getOpt(img.surface_handle)) |surf| {
                if (surf.screen_image_id == id) {
                    surf.screen_image_id = 0;
                    surf.drawn = false;
                }
            }
            self.surfaces_lock.unlock();
        }
        if (img.pixels.len > 0) self.gpa.free(img.pixels);
        if (img.depth_pixels.len > 0) self.gpa.free(img.depth_pixels);
        self.cache.reset();
        self.has_drawn = false;
    }

    pub fn rollbackNewImage(
        self: *Backend,
        id: u32,
        surface_handle: u64,
        prev_screen_image_id: u32,
    ) Error!void {
        if (self.fail_next_rollback) |err| {
            self.fail_next_rollback = null;
            return err;
        }
        const img = try self.images.remove(id);
        if (img.is_screen) {
            const target_surf = if (surface_handle != 0) surface_handle else img.surface_handle;
            self.surfaces_lock.lock();
            if (self.surfaces.getOpt(target_surf)) |surf| {
                if (surf.screen_image_id == id) {
                    surf.screen_image_id = if (prev_screen_image_id != 0 and self.images.contains(prev_screen_image_id))
                        prev_screen_image_id
                    else
                        0;
                }
            }
            self.surfaces_lock.unlock();
        }
        if (img.pixels.len > 0) self.gpa.free(img.pixels);
        if (img.depth_pixels.len > 0) self.gpa.free(img.depth_pixels);
        self.cache.reset();
        self.has_drawn = false;
    }

    pub fn disposeShader(self: *Backend, id: u32) Error!void {
        _ = try self.shaders.remove(id);
        self.cache.pipeline = 0;
    }

    pub fn disposeSurface(self: *Backend, handle: u64) Error!void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        _ = try self.surfaces.remove(handle);
    }

    pub fn writePixels(
        self: *Backend,
        id: u32,
        regions: []align(4) const abi.PixelsRegion,
        payload: []const u8,
        row_pitch_align: u32,
        diag: *Diag,
    ) Error!void {
        const img = try self.images.get(id);
        if (img.is_screen) {
            diag.set("null: cannot write pixels to a screen image");
            return error.InvalidArgument;
        }
        const bpp = img.format.bytesPerPixel();
        const summary = try pixel_regions.validateWriteRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            row_pitch_align,
            "null",
            diag,
        );
        if (!summary.has_non_empty) return;

        const img_stride: usize = @as(usize, img.internal_width) * bpp;
        for (regions) |r| {
            const bounds = r.rect.validate(img.internal_width, img.internal_height).?;
            if (bounds.dx == 0 or bounds.dy == 0) continue;
            const src = payload[r.payload_offset .. r.payload_offset + r.payload_len];
            const row_bytes: usize = @as(usize, bounds.dx) * bpp;
            const src_stride: usize = @intCast(pixel_regions.rowPitch(bounds.dx, bpp, row_pitch_align));
            var row: usize = 0;
            while (row < bounds.dy) : (row += 1) {
                const dst_off = (@as(usize, bounds.y0) + row) * img_stride + @as(usize, bounds.x0) * bpp;
                const src_off = row * src_stride;
                @memcpy(img.pixels[dst_off .. dst_off + row_bytes], src[src_off .. src_off + row_bytes]);
            }
            self.uploaded_bytes += r.payload_len;
        }
    }

    pub fn clearDepth(
        self: *Backend,
        id: u32,
        depth: f32,
        rect: abi.Rect,
        diag: *Diag,
    ) Error!void {
        if (!(depth >= 0.0 and depth <= 1.0)) {
            diag.set("null: clearDepth depth must be finite in [0, 1]");
            return error.InvalidArgument;
        }
        const img = try self.images.get(id);
        if (!img.with_depth or img.depth_pixels.len == 0) {
            return;
        }
        const bounds = rect.validate(img.internal_width, img.internal_height) orelse {
            diag.set("null: clearDepth rect out of image bounds");
            return error.InvalidArgument;
        };
        if (bounds.dx == 0 or bounds.dy == 0) return;

        const stride: usize = img.internal_width;
        var row: usize = 0;
        while (row < bounds.dy) : (row += 1) {
            const row_start = (@as(usize, bounds.y0) + row) * stride + bounds.x0;
            @memset(img.depth_pixels[row_start .. row_start + bounds.dx], depth);
        }
        self.depth_clears += 1;
    }

    pub fn drawTriangles(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        return self.drawCommon(dc, false, diag);
    }

    pub fn drawQuads(self: *Backend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        return self.drawCommon(dc, true, diag);
    }

    fn drawCommon(self: *Backend, dc: *const replayer.DrawCall, comptime instanced: bool, diag: *Diag) Error!void {
        const dst = self.images.get(dc.dst) catch {
            diag.print("draw: unknown dst image {d}", .{dc.dst});
            return error.UnknownHandle;
        };
        const shader = self.shaders.get(dc.shader) catch {
            diag.print("draw: unknown shader {d}", .{dc.shader});
            return error.UnknownHandle;
        };
        if (comptime instanced) {
            if ((shader.flags & abi.shader_is_3d) != 0) {
                diag.set("null: drawQuads does not support 3D shaders");
                return error.InvalidArgument;
            }
        }
        const eff_render_state = abi.RenderState{
            .depth_func = if (dst.with_depth) dc.render_state.depth_func else @backingInt(abi.DepthFunc.none),
            .depth_write = if (dst.with_depth) dc.render_state.depth_write else 0,
            .cull_mode = dc.render_state.cull_mode,
        };
        for (dc.srcs) |src_id| {
            if (src_id == 0) continue;
            if (src_id == dc.dst) {
                diag.set("null: destination and source images must be different");
                return error.InvalidArgument;
            }
            const src_img = self.images.get(src_id) catch {
                diag.print("draw: unknown src image {d}", .{src_id});
                return error.UnknownHandle;
            };
            if (src_img.is_screen) {
                diag.set("null: sampling from a screen image is not supported");
                return error.Unsupported;
            }
        }

        var has_draw = false;
        for (dc.regions) |r| {
            if (r.index_count > 0) {
                has_draw = true;
                break;
            }
        }
        if (comptime instanced) {
            if (has_draw and !self.has_quads) {
                diag.set("null: drawQuads called without active quads");
                return error.InvalidArgument;
            }
        } else if (has_draw and !self.has_vertices) {
            diag.set("null: drawTriangles called without active vertices/indices");
            return error.InvalidArgument;
        }

        if (dst.is_screen) {
            self.surfaces_lock.lock();
            if (self.surfaces.getOpt(dst.surface_handle)) |surf| {
                surf.drawn = true;
            }
            self.surfaces_lock.unlock();
        }

        // Track bind cache hits to exercise and verify state caching behavior.
        const pipe_key = packPipelineKey(dc.shader, dc.blend, eff_render_state);
        if (self.cache.pipeline == pipe_key) {
            self.binds_skipped += 1;
        } else {
            self.cache.pipeline = pipe_key;
        }

        const proj = dc.internal[56..72];
        if (self.cache.vertex_internal_set and std.mem.eql(u32, &self.cache.projection, proj)) {
            self.binds_skipped += 1;
        } else {
            @memcpy(&self.cache.projection, proj);
            self.cache.vertex_internal_set = true;
        }

        if ((shader.flags & abi.shader_fragment_reads_internal) != 0) {
            if (self.cache.fragment_internal_version == dc.internal_version) {
                self.binds_skipped += 1;
            } else {
                self.cache.fragment_internal_version = dc.internal_version;
            }
        }

        if (dc.user.len > 0) {
            if (self.cache.user_version == dc.user_version) {
                self.binds_skipped += 1;
            } else {
                self.cache.user_version = dc.user_version;
            }
        }

        for (dc.srcs, 0..) |src_id, i| {
            const h: usize = src_id;
            if (self.has_drawn and self.cache.textures[i] == h) {
                self.binds_skipped += 1;
            } else {
                self.cache.textures[i] = h;
            }
        }

        const max_w: i32 = @intCast(dst.internal_width);
        const max_h: i32 = @intCast(dst.internal_height);
        for (dc.regions) |r| {
            if (r.index_count == 0) continue;
            const x0 = @max(r.rect.x0, 0);
            const y0 = @max(r.rect.y0, 0);
            const x1 = @min(r.rect.x1, max_w);
            const y1 = @min(r.rect.y1, max_h);
            if (x1 <= x0 or y1 <= y0) continue;
            const clamped = abi.Rect{ .x0 = x0, .y0 = y0, .x1 = x1, .y1 = y1 };
            if (self.cache.scissor_valid and self.cache.scissor.eql(clamped)) {
                self.binds_skipped += 1;
            } else {
                self.cache.scissor = clamped;
                self.cache.scissor_valid = true;
            }
            self.draws += 1;
        }
        self.has_drawn = true;
    }

    pub fn setDamage(self: *Backend, surface_handle: u64, rects: ?[]align(4) const abi.Rect) Error!void {
        _ = rects;
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        _ = try self.surfaces.get(surface_handle);
    }

    pub fn createShader(self: *Backend, id: u32, desc: *const abi.ShaderDesc, diag: *Diag) Error!void {
        if (desc.texture_count > abi.max_src_images) {
            diag.print("shader texture_count {d} > {d}", .{ desc.texture_count, abi.max_src_images });
            return error.InvalidArgument;
        }
        if (desc.vertex.code_len == 0 or desc.vertex.code == null) {
            diag.set("shader vertex stage code is empty");
            return error.InvalidArgument;
        }
        if (desc.fragment.code_len == 0 or desc.fragment.code == null) {
            diag.set("shader fragment stage code is empty");
            return error.InvalidArgument;
        }
        if (desc.vertex.entry == null or desc.fragment.entry == null) {
            diag.set("shader stage entry point is null");
            return error.InvalidArgument;
        }

        try self.shaders.put(self.gpa, id, .{
            .format = desc.format,
            .texture_count = desc.texture_count,
            .user_uniform_dwords = desc.user_uniform_dwords,
            .flags = desc.flags,
        });
    }

    pub fn readPixels(
        self: *Backend,
        id: u32,
        regions: []const abi.ReadRegion,
        diag: *Diag,
    ) Error!void {
        const img = try self.images.get(id);
        if (img.is_screen) {
            diag.set("null: cannot read pixels from a screen image");
            return error.InvalidArgument;
        }
        const bpp = img.format.bytesPerPixel();
        const summary = try pixel_regions.validateReadRegions(
            regions,
            img.internal_width,
            img.internal_height,
            bpp,
            "null",
            diag,
        );
        if (!summary.has_non_empty) return;

        const img_stride: usize = @as(usize, img.internal_width) * bpp;
        for (regions) |r| {
            const bounds = r.rect.validate(img.internal_width, img.internal_height).?;
            if (bounds.dx == 0 or bounds.dy == 0) continue;
            const dst = r.dst.?;
            const row_bytes: usize = @as(usize, bounds.dx) * bpp;
            var row: usize = 0;
            while (row < bounds.dy) : (row += 1) {
                const src_off = (@as(usize, bounds.y0) + row) * img_stride + @as(usize, bounds.x0) * bpp;
                const dst_off = row * row_bytes;
                @memcpy(dst[dst_off .. dst_off + row_bytes], img.pixels[src_off .. src_off + row_bytes]);
            }
        }
    }

    pub fn finishForcedFrame(self: *Backend, diag: *Diag) Error!void {
        _ = self;
        _ = diag;
    }

    pub fn presentOnMainThread(self: *Backend, diag: *Diag) Error!void {
        _ = self;
        _ = diag;
    }

    pub fn createSurface(
        self: *Backend,
        desc: *const abi.SurfaceDesc,
        caps: *abi.SurfaceCaps,
        diag: *Diag,
    ) Error!u64 {
        switch (@as(abi.SurfaceKind, @fromBackingInt(@intCast(desc.kind)))) {
            .nsview, .hwnd, .x11, .wayland => {},
            _ => {
                diag.print("unknown surface kind {d}", .{desc.kind});
                return error.InvalidArgument;
            },
        }
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        const handle = try self.surfaces.insert(self.gpa, .{
            .kind = desc.kind,
            .flags = desc.flags,
            .handle1 = desc.handle1,
            .handle2 = desc.handle2,
        });

        caps.* = .{
            .struct_size = @sizeOf(abi.SurfaceCaps),
            .flags = abi.surface_cap_kept | abi.surface_cap_damage | abi.surface_cap_window_state,
            .native_format = @backingInt(abi.NativeFormat.rgba8),
            .reserved = 0,
        };
        return handle;
    }

    pub fn setWindowState(self: *Backend, handle: u64, flags: u32) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |surf| {
            surf.window_state = flags;
            if ((flags & abi.window_hidden) != 0) {
                surf.kept = false;
            }
        }
    }

    pub fn surfaceKept(self: *Backend, handle: u64) bool {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |surf| {
            return surf.kept;
        }
        return false;
    }

    pub fn surfaceResetKept(self: *Backend, handle: u64) void {
        self.surfaces_lock.lock();
        defer self.surfaces_lock.unlock();
        if (self.surfaces.getOpt(handle)) |surf| {
            surf.kept = false;
        }
    }

    pub fn setMainThreadMode(self: *Backend, mode: u32) void {
        _ = self;
        _ = mode;
    }

    pub fn isOccluded(self: *Backend) bool {
        return self.occluded.load(.acquire);
    }

    pub fn stats(self: *Backend, out: *abi.DebugStats) void {
        self.surfaces_lock.lock();
        const live_surfaces: u64 = self.surfaces.liveCount();
        self.surfaces_lock.unlock();

        out.* = .{
            .live_images = self.images.live,
            .live_shaders = self.shaders.live,
            .live_surfaces = live_surfaces,
            .live_pipelines = 0,
            .submits = self.submits,
            .draws = self.draws,
            .binds_skipped = self.binds_skipped,
            .uploaded_bytes = self.uploaded_bytes,
        };
    }

    pub fn acquireUploadArena(
        self: *Backend,
        min_bytes: u64,
        out_arena: *abi.UploadArena,
        diag: *Diag,
    ) Error!void {
        const default_cap: u64 = 256 << 10;
        if (min_bytes > upload_arena.max_size) {
            diag.print("null: acquireUploadArena min_bytes {d} exceeds max {d}", .{ min_bytes, upload_arena.max_size });
            return error.OutOfMemory;
        }
        const raw_want: usize = @intCast(@max(min_bytes, default_cap));
        const want = (raw_want + 15) & ~@as(usize, 15);
        if (self.shared_arena.len < want or (min_bytes == 0 and self.shared_arena.len > want)) {
            const next = self.gpa.alignedAlloc(u8, .@"16", want) catch return error.OutOfMemory;
            if (self.shared_arena.len > 0) self.gpa.free(self.shared_arena);
            self.shared_arena = next;
        }
        self.shared_arena_id = upload_arena.nextId(&self.next_arena_id);
        out_arena.* = .{
            .struct_size = @sizeOf(abi.UploadArena),
            .arena_id = self.shared_arena_id,
            .ptr = self.shared_arena.ptr,
            .capacity = self.shared_arena.len,
            .alignment = 16,
            .flags = abi.arena_flag_coherent,
            .row_pitch_alignment = 0,
            .reserved = 0,
        };
    }

    pub fn trim(self: *Backend, diag: *Diag) Error!void {
        _ = diag;
        self.cache.reset();
        self.has_drawn = false;
        self.has_vertices = false;
        self.has_quads = false;
        if (self.shared_arena.len > 0) {
            self.gpa.free(self.shared_arena);
            self.shared_arena = &.{};
            self.shared_arena_id = 0;
        }
        self.trims += 1;
    }
};

fn packPipelineKey(shader_id: u32, blend: abi.Blend, render_state: abi.RenderState) usize {
    var h: u64 = shader_id;
    h = (h << 8) | blend.src_rgb;
    h = (h << 8) | blend.src_a;
    h = (h << 8) | blend.dst_rgb;
    h = (h << 8) | blend.dst_a;
    h ^= (@as(u64, blend.op_rgb) << 40) | (@as(u64, blend.op_a) << 48);
    h ^= (@as(u64, render_state.depth_func) << 56) |
        (@as(u64, render_state.depth_write) << 60) |
        (@as(u64, render_state.cull_mode) << 62);
    // Reserve 0 for "unbound".
    return if (h == 0) 1 else @intCast(h);
}

test "null backend writePixels and readPixels roundtrip (RGBA8 and A8) plus bind cache" {
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    try std.testing.expectEqual(@as(u32, @backingInt(abi.Backend.null)), caps.backend);
    try std.testing.expect((caps.flags & abi.cap_supports_a8) != 0);
    try std.testing.expect((caps.flags & abi.cap_supports_3d) != 0);
    try std.testing.expectEqual(upload_arena.max_size, caps.max_upload_arena_bytes);
    try std.testing.expectEqual(@as(u32, 16), caps.vertex_alignment);

    // Create RGBA8 4x4 image and A8 4x4 image.
    try be.newImage(1, 4, 4, 16, 16, .rgba8, false, &diag);
    try be.newImage(2, 4, 4, 16, 16, .a8, false, &diag);

    // Write 2x2 subrect at (1, 1) in RGBA8.
    var payload: [32]u8 align(16) = undefined;
    for (&payload, 0..) |*b, i| b.* = @intCast(i + 1);
    const wr = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 1, .y0 = 1, .x1 = 3, .y1 = 3 },
        .payload_offset = 0,
        .payload_len = 16,
    }};
    try be.writePixels(1, &wr, &payload, 0, &diag);

    var read_buf: [16]u8 = @splat(0);
    const rr = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 1, .y0 = 1, .x1 = 3, .y1 = 3 },
        .dst = &read_buf,
        .dst_len = read_buf.len,
    }};
    try be.readPixels(1, &rr, &diag);
    try std.testing.expectEqualSlices(u8, payload[0..16], &read_buf);

    // Also verify write/read within internal_width x internal_height padding (beyond logical 4x4).
    const pad_wr = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 4, .y0 = 4, .x1 = 6, .y1 = 6 },
        .payload_offset = 0,
        .payload_len = 16,
    }};
    try be.writePixels(1, &pad_wr, &payload, 0, &diag);
    var pad_read: [16]u8 = @splat(0);
    const pad_rr = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 4, .y0 = 4, .x1 = 6, .y1 = 6 },
        .dst = &pad_read,
        .dst_len = pad_read.len,
    }};
    try be.readPixels(1, &pad_rr, &diag);
    try std.testing.expectEqualSlices(u8, payload[0..16], &pad_read);

    // Write & read A8 2x2 subrect.
    const a8_wr = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 0, .y0 = 2, .x1 = 2, .y1 = 4 },
        .payload_offset = 16,
        .payload_len = 4,
    }};
    try be.writePixels(2, &a8_wr, &payload, 0, &diag);

    var a8_read: [4]u8 = @splat(0);
    const a8_rr = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 0, .y0 = 2, .x1 = 2, .y1 = 4 },
        .dst = &a8_read,
        .dst_len = a8_read.len,
    }};
    try be.readPixels(2, &a8_rr, &diag);
    try std.testing.expectEqualSlices(u8, payload[16..20], &a8_read);

    // Create shader and perform two identical draws to verify binds_skipped increments.
    const vs_code = "vs";
    const fs_code = "fs";
    const shader_desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 1,
        .user_uniform_dwords = 4,
        .flags = abi.shader_fragment_reads_internal,
        .reserved = 0,
        .vertex = .{ .code = vs_code.ptr, .code_len = vs_code.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = fs_code.ptr, .code_len = fs_code.len, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    try be.createShader(10, &shader_desc, &diag);

    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    internal_u[56] = 0x3f800000;
    const user_u = [_]u32{ 1, 2, 3, 4 };
    const regions = [_]abi.DrawRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
        .index_count = 6,
        .reserved = 0,
    }};
    const dc = replayer.DrawCall{
        .dst = 1,
        .srcs = .{ 2, 0, 0, 0 },
        .shader = 10,
        .index_offset = 0,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 5, .dst_a = 5, .op_rgb = 0, .op_a = 0 },
        .internal = &internal_u,
        .internal_version = 1,
        .user = &user_u,
        .user_version = 1,
        .regions = &regions,
    };

    try be.beginBatch(&diag);
    const verts = [_]f32{ 0, 0, 0, 0, 1, 1, 1, 1 };
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    try be.setVertices(&verts, &indices, &diag);
    try be.drawTriangles(&dc, &diag);
    var st1: abi.DebugStats = undefined;
    be.stats(&st1);
    try std.testing.expectEqual(@as(u64, 0), st1.binds_skipped);

    try be.drawTriangles(&dc, &diag);
    var st2: abi.DebugStats = undefined;
    be.stats(&st2);
    try std.testing.expect(st2.binds_skipped > 0);
    try std.testing.expectEqual(@as(u64, 2), st2.draws);

    try be.disposeImage(1);
    try be.disposeImage(2);
    try be.disposeShader(10);
    be.stats(&st2);
    try std.testing.expectEqual(@as(u64, 0), st2.live_images);
    try std.testing.expectEqual(@as(u64, 0), st2.live_shaders);
}

test "null backend pitched writePixels, screen sampling error, src==dst and scissor clipping" {
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    try be.newImage(1, 5, 3, 16, 16, .rgba8, false, &diag);
    defer _ = be.disposeImage(1) catch {};

    // Pitched 5x3 RGBA8 upload with 256B row pitch: 2*256 + 20 = 532 bytes.
    var pitched: [532]u8 align(16) = @splat(0);
    var expected: [60]u8 = undefined;
    for (0..3) |y| {
        for (0..20) |x| {
            const v: u8 = @intCast((y * 20 + x + 1) & 0xff);
            pitched[y * 256 + x] = v;
            expected[y * 20 + x] = v;
        }
    }
    const pwr = [_]abi.PixelsRegion{.{
        .rect = .{ .x0 = 2, .y0 = 1, .x1 = 7, .y1 = 4 },
        .payload_offset = 0,
        .payload_len = pitched.len,
    }};
    try be.writePixels(1, &pwr, &pitched, 256, &diag);

    var read_out: [60]u8 = @splat(0);
    const prr = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 2, .y0 = 1, .x1 = 7, .y1 = 4 },
        .dst = &read_out,
        .dst_len = read_out.len,
    }};
    try be.readPixels(1, &prr, &diag);
    try std.testing.expectEqualSlices(u8, &expected, &read_out);

    // Create a surface and screen image to verify screen sampling returns Unsupported.
    var sdesc = abi.SurfaceDesc{
        .struct_size = @sizeOf(abi.SurfaceDesc),
        .kind = @backingInt(abi.SurfaceKind.x11),
        .flags = 0,
        .reserved = 0,
        .handle1 = 1,
        .handle2 = 2,
        .width_hint = 16,
        .height_hint = 16,
    };
    var scaps: abi.SurfaceCaps = undefined;
    const shandle = try be.createSurface(&sdesc, &scaps, &diag);
    defer _ = be.disposeSurface(shandle) catch {};
    try be.newScreenImage(2, shandle, 16, 16, &diag);
    defer _ = be.disposeImage(2) catch {};

    const vs_code = "vs";
    const fs_code = "fs";
    const shader_desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 1,
        .user_uniform_dwords = 0,
        .flags = 0,
        .reserved = 0,
        .vertex = .{ .code = vs_code.ptr, .code_len = vs_code.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = fs_code.ptr, .code_len = fs_code.len, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    try be.createShader(10, &shader_desc, &diag);
    defer _ = be.disposeShader(10) catch {};

    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const regions = [_]abi.DrawRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
        .index_count = 6,
        .reserved = 0,
    }};
    const screen_src_dc = replayer.DrawCall{
        .dst = 1,
        .srcs = .{ 2, 0, 0, 0 },
        .shader = 10,
        .index_offset = 0,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 },
        .internal = &internal_u,
        .internal_version = 1,
        .user = &.{},
        .user_version = 0,
        .regions = &regions,
    };
    try std.testing.expectError(error.Unsupported, be.drawTriangles(&screen_src_dc, &diag));

    var self_dc = screen_src_dc;
    self_dc.srcs = .{ 1, 0, 0, 0 };
    try std.testing.expectError(error.InvalidArgument, be.drawTriangles(&self_dc, &diag));

    // Out-of-bounds and zero-index regions must be skipped without incrementing draws.
    const empty_regions = [_]abi.DrawRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 }, .index_count = 0, .reserved = 0 },
        .{ .rect = .{ .x0 = 32, .y0 = 32, .x1 = 40, .y1 = 40 }, .index_count = 6, .reserved = 0 },
        .{ .rect = .{ .x0 = -10, .y0 = -10, .x1 = -1, .y1 = -1 }, .index_count = 6, .reserved = 0 },
    };
    var skip_dc = screen_src_dc;
    skip_dc.srcs = .{ 0, 0, 0, 0 };
    skip_dc.regions = &empty_regions;
    const verts = [_]f32{ 0, 0, 0, 0, 1, 1, 1, 1 };
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    try be.setVertices(&verts, &indices, &diag);
    try be.drawTriangles(&skip_dc, &diag);
    var st: abi.DebugStats = undefined;
    be.stats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.draws);
}

test "null backend ABI v3 depth image, clearDepth, RenderState, shared arena vertices, trim, and surfaceResetKept" {
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    // Depth-enabled image vs non-depth image.
    try be.newImage(1, 4, 4, 8, 8, .rgba8, true, &diag);
    try be.newImage(2, 4, 4, 8, 8, .rgba8, false, &diag);

    // clearDepth succeeds on depth image and fails on non-depth image.
    try be.clearDepth(1, 0.5, .{ .x0 = 1, .y0 = 1, .x1 = 3, .y1 = 3 }, &diag);
    try std.testing.expectEqual(@as(u64, 1), be.depth_clears);
    const img1 = try be.images.get(1);
    try std.testing.expectEqual(@as(f32, 1.0), img1.depth_pixels[0]);
    try std.testing.expectEqual(@as(f32, 0.5), img1.depth_pixels[1 * 8 + 1]);
    try std.testing.expectEqual(@as(f32, 0.5), img1.depth_pixels[2 * 8 + 2]);
    try std.testing.expectEqual(@as(f32, 1.0), img1.depth_pixels[3 * 8 + 3]);

    // clearDepth on non-depth image is a no-op (matches Metal/DX12/Vulkan).
    try be.clearDepth(2, 1.0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 }, &diag);
    try std.testing.expectEqual(@as(u64, 1), be.depth_clears);

    // Acquire shared arena and bind vertices from it.
    var arena: abi.UploadArena = undefined;
    try be.acquireUploadArena(4096, &arena, &diag);
    try be.setVerticesShared(arena.arena_id, 0, 32, 32, 24, &diag);
    try std.testing.expect(be.has_vertices);
    try std.testing.expectError(
        error.InvalidArgument,
        be.setVerticesShared(arena.arena_id + 99, 0, 32, 32, 24, &diag),
    );

    // Create 3D shader and verify RenderState validation against image depth capability.
    const vs = "vs";
    const fs = "fs";
    const sdesc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 0,
        .user_uniform_dwords = 4,
        .flags = abi.shader_is_3d | abi.shader_vertex_reads_user,
        .reserved = 0,
        .vertex = .{ .code = vs.ptr, .code_len = vs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = fs.ptr, .code_len = fs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    try be.createShader(10, &sdesc, &diag);

    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const user_u = [_]u32{ 1, 2, 3, 4 };
    const regions = [_]abi.DrawRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
        .index_count = 6,
        .reserved = 0,
    }};
    var dc = replayer.DrawCall{
        .dst = 1,
        .srcs = .{ 0, 0, 0, 0 },
        .shader = 10,
        .index_offset = 0,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 },
        .render_state = .{
            .depth_func = @backingInt(abi.DepthFunc.less_equal),
            .depth_write = 1,
            .cull_mode = @backingInt(abi.CullMode.back),
        },
        .internal = &internal_u,
        .internal_version = 1,
        .user = &user_u,
        .user_version = 1,
        .regions = &regions,
    };
    try be.beginBatch(&diag);
    try be.drawTriangles(&dc, &diag);

    // Depth-enabled RenderState onto non-depth image 2 is normalized (ignored), matching Metal/Vulkan/DX12.
    dc.dst = 2;
    try be.drawTriangles(&dc, &diag);

    // Surface kept -> present -> surfaceResetKept + stale handle rejection.
    const surf_desc = abi.SurfaceDesc{
        .struct_size = @sizeOf(abi.SurfaceDesc),
        .kind = @backingInt(abi.SurfaceKind.x11),
        .flags = 0,
        .reserved = 0,
        .handle1 = 1,
        .handle2 = 2,
        .width_hint = 16,
        .height_hint = 16,
    };
    var surf_caps: abi.SurfaceCaps = undefined;
    const h1 = try be.createSurface(&surf_desc, &surf_caps, &diag);
    try std.testing.expect(!be.surfaceKept(h1));
    try be.newScreenImage(3, h1, 16, 16, &diag);
    var scr_dc = dc;
    scr_dc.dst = 3;
    scr_dc.render_state = .{};
    try be.drawTriangles(&scr_dc, &diag);
    var res: abi.SubmitResult = undefined;
    try be.endBatch(.present, &res, &diag);
    try std.testing.expectEqual(@as(u32, 1), res.presented_surfaces);
    try std.testing.expect(be.surfaceKept(h1));

    be.surfaceResetKept(h1);
    try std.testing.expect(!be.surfaceKept(h1));

    // Dispose and reuse surface slot; old handle must be rejected.
    try be.disposeImage(3);
    try be.disposeSurface(h1);
    const h2 = try be.createSurface(&surf_desc, &surf_caps, &diag);
    try std.testing.expectEqual(handles.surfaceSlotId(h1), handles.surfaceSlotId(h2));
    try std.testing.expect(handles.surfaceGen(h2) > handles.surfaceGen(h1));
    try std.testing.expect(!be.hasSurface(h1));
    try std.testing.expect(be.hasSurface(h2));

    // Trim frees shared upload arena, invalidates old arena_id, and keeps next_arena_id monotonic.
    const old_arena_id = arena.arena_id;
    try be.trim(&diag);
    try std.testing.expectEqual(@as(u64, 1), be.trims);
    try std.testing.expectEqual(@as(usize, 0), be.shared_arena.len);
    try std.testing.expectError(
        error.InvalidArgument,
        be.setVerticesShared(old_arena_id, 0, 32, 32, 24, &diag),
    );
    var arena2: abi.UploadArena = undefined;
    try be.acquireUploadArena(4096, &arena2, &diag);
    try std.testing.expect(arena2.arena_id != old_arena_id);
    try std.testing.expectEqual(old_arena_id + 1, arena2.arena_id);
    try std.testing.expectError(
        error.InvalidArgument,
        be.setVerticesShared(old_arena_id, 0, 32, 32, 24, &diag),
    );
}

test "null backend acquireUploadArena shrinks back to default capacity on min_bytes == 0" {
    const gpa = std.testing.allocator;
    var diag = Diag.none();
    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = abi.driver_abi_version,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 1,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var caps: abi.DriverCaps = undefined;
    const be = try Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    var def_arena: abi.UploadArena = undefined;
    try be.acquireUploadArena(0, &def_arena, &diag);
    try std.testing.expectEqual(@as(u64, 256 << 10), def_arena.capacity);

    // Spike acquisition grows the arena.
    var spike_arena: abi.UploadArena = undefined;
    try be.acquireUploadArena(1 << 20, &spike_arena, &diag);
    try std.testing.expectEqual(@as(u64, 1 << 20), spike_arena.capacity);
    try std.testing.expect(spike_arena.arena_id != def_arena.arena_id);

    // Requesting a default arena (min_bytes == 0) shrinks back to default_cap (256 KiB).
    var shrunk_arena: abi.UploadArena = undefined;
    try be.acquireUploadArena(0, &shrunk_arena, &diag);
    try std.testing.expectEqual(@as(u64, 256 << 10), shrunk_arena.capacity);
    try std.testing.expectEqual(@as(usize, 256 << 10), be.shared_arena.len);
    try std.testing.expect(shrunk_arena.arena_id != spike_arena.arena_id);
}
