const std = @import("std");
const ggfx = @import("ggfx");
const abi = ggfx.abi;
const errors = ggfx.errors;
const handles = ggfx.handles;
const replayer = ggfx.replayer;
const Diag = errors.Diag;
const Error = errors.Error;

const legacy_golden_v1_bytes = @embedFile("golden/batch_v1.bin");
const golden_v3_bytes = @embedFile("golden/batch_v3.bin");
const golden_quads_v3_bytes = @embedFile("golden/batch_quads_v3.bin");

const Recorder = struct {
    set_vertices_calls: usize = 0,
    last_verts_len: usize = 0,
    last_indices_len: usize = 0,

    set_vertices_shared_calls: usize = 0,
    last_shared_arena: u32 = 0,
    last_shared_v_off: u32 = 0,
    last_shared_v_bytes: u32 = 0,
    last_shared_i_off: u32 = 0,
    last_shared_i_bytes: u32 = 0,

    new_image_calls: usize = 0,
    new_images: [4]struct {
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        with_depth: bool,
    } = undefined,

    new_screen_image_calls: usize = 0,
    last_screen_img: struct { id: u32, surface_handle: u64, w: u32, h: u32 } = undefined,

    dispose_image_id: u32 = 0,
    dispose_shader_id: u32 = 0,
    dispose_surface_handle: u64 = 0,

    write_pixels_calls: usize = 0,
    wp_image_id: u32 = 0,
    wp_row_pitch_align: u32 = 0,
    wp_region_count: usize = 0,
    wp_r0_rect: abi.Rect = undefined,
    wp_r0_first: u8 = 0,
    wp_r0_last: u8 = 0,
    wp_r1_rect: abi.Rect = undefined,
    wp_r1_first: u8 = 0,
    wp_r1_last: u8 = 0,

    clear_depth_calls: usize = 0,
    cd_image_id: u32 = 0,
    cd_depth: f32 = 0,
    cd_rect: abi.Rect = undefined,

    set_damage_calls: usize = 0,
    dmg0_surface: u64 = 0,
    dmg0_count: usize = 0,
    dmg0_r0: abi.Rect = undefined,
    dmg0_r1: abi.Rect = undefined,
    dmg1_surface: u64 = 0,
    dmg1_is_null: bool = false,

    draw_calls: usize = 0,
    dc_dst: u32 = 0,
    dc_shader: u32 = 0,
    dc_srcs: [4]u32 = .{ 0, 0, 0, 0 },
    dc_index_offset: u32 = 0,
    dc_blend: abi.Blend = undefined,
    dc_render_state: abi.RenderState = .{},
    dc_internal_version: u64 = 0,
    dc_user_version: u64 = 0,
    dc_internal_0: u32 = 0,
    dc_internal_71: u32 = 0,
    dc_user_len: usize = 0,
    dc_user_0: u32 = 0,
    dc_user_3: u32 = 0,
    dc_region_count: usize = 0,
    dc_r0: abi.DrawRegion = undefined,
    dc_r1: abi.DrawRegion = undefined,

    set_quads_calls: usize = 0,
    last_quads_len: usize = 0,
    set_quads_shared_calls: usize = 0,
    last_quads_shared: abi.QuadsShared = undefined,
    draw_quads_calls: usize = 0,

    pub fn setQuads(self: *Recorder, quads: []const abi.QuadInstance, diag: *Diag) Error!void {
        _ = diag;
        self.set_quads_calls += 1;
        self.last_quads_len = quads.len;
    }

    pub fn setQuadsShared(self: *Recorder, arena_id: u32, offset: u32, bytes: u32, diag: *Diag) Error!void {
        _ = diag;
        self.set_quads_shared_calls += 1;
        self.last_quads_shared = .{ .arena_id = arena_id, .offset = offset, .bytes = bytes };
    }

    /// Records into the same dc_* fields as drawTriangles.
    pub fn drawQuads(self: *Recorder, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        self.draw_quads_calls += 1;
        try self.drawTriangles(dc, diag);
    }

    pub fn setVertices(self: *Recorder, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        _ = diag;
        self.set_vertices_calls += 1;
        self.last_verts_len = vertices.len;
        self.last_indices_len = indices.len;
    }

    pub fn setVerticesShared(
        self: *Recorder,
        arena_id: u32,
        v_offset: u32,
        v_bytes: u32,
        i_offset: u32,
        i_bytes: u32,
        diag: *Diag,
    ) Error!void {
        _ = diag;
        self.set_vertices_shared_calls += 1;
        self.last_shared_arena = arena_id;
        self.last_shared_v_off = v_offset;
        self.last_shared_v_bytes = v_bytes;
        self.last_shared_i_off = i_offset;
        self.last_shared_i_bytes = i_bytes;
    }

    pub fn newImage(
        self: *Recorder,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        with_depth: bool,
        diag: *Diag,
    ) Error!void {
        _ = diag;
        self.new_images[self.new_image_calls] = .{
            .id = id,
            .w = w,
            .h = h,
            .iw = iw,
            .ih = ih,
            .fmt = fmt,
            .with_depth = with_depth,
        };
        self.new_image_calls += 1;
    }

    pub fn newScreenImage(self: *Recorder, id: u32, surface_handle: u64, w: u32, h: u32, diag: *Diag) Error!void {
        _ = diag;
        self.new_screen_image_calls += 1;
        self.last_screen_img = .{ .id = id, .surface_handle = surface_handle, .w = w, .h = h };
    }

    pub fn disposeImage(self: *Recorder, id: u32) Error!void {
        self.dispose_image_id = id;
    }

    pub fn disposeShader(self: *Recorder, id: u32) Error!void {
        self.dispose_shader_id = id;
    }

    pub fn disposeSurface(self: *Recorder, surface_handle: u64) Error!void {
        self.dispose_surface_handle = surface_handle;
    }

    pub fn writePixels(
        self: *Recorder,
        id: u32,
        regions: []align(4) const abi.PixelsRegion,
        payload: []const u8,
        row_pitch_align: u32,
        diag: *Diag,
    ) Error!void {
        _ = diag;
        self.write_pixels_calls += 1;
        self.wp_image_id = id;
        self.wp_row_pitch_align = row_pitch_align;
        self.wp_region_count = regions.len;
        if (regions.len >= 2) {
            self.wp_r0_rect = regions[0].rect;
            const s0 = payload[regions[0].payload_offset .. regions[0].payload_offset + regions[0].payload_len];
            self.wp_r0_first = s0[0];
            self.wp_r0_last = s0[s0.len - 1];

            self.wp_r1_rect = regions[1].rect;
            const s1 = payload[regions[1].payload_offset .. regions[1].payload_offset + regions[1].payload_len];
            self.wp_r1_first = s1[0];
            self.wp_r1_last = s1[s1.len - 1];
        }
    }

    pub fn clearDepth(self: *Recorder, id: u32, depth: f32, rect: abi.Rect, diag: *Diag) Error!void {
        _ = diag;
        self.clear_depth_calls += 1;
        self.cd_image_id = id;
        self.cd_depth = depth;
        self.cd_rect = rect;
    }

    pub fn drawTriangles(self: *Recorder, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        _ = diag;
        self.draw_calls += 1;
        self.dc_dst = dc.dst;
        self.dc_shader = dc.shader;
        self.dc_srcs = dc.srcs;
        self.dc_index_offset = dc.index_offset;
        self.dc_blend = dc.blend;
        self.dc_render_state = dc.render_state;
        self.dc_internal_version = dc.internal_version;
        self.dc_user_version = dc.user_version;
        self.dc_internal_0 = dc.internal[0];
        self.dc_internal_71 = dc.internal[71];
        self.dc_user_len = dc.user.len;
        if (dc.user.len >= 4) {
            self.dc_user_0 = dc.user[0];
            self.dc_user_3 = dc.user[3];
        }
        self.dc_region_count = dc.regions.len;
        if (dc.regions.len >= 2) {
            self.dc_r0 = dc.regions[0];
            self.dc_r1 = dc.regions[1];
        }
    }

    pub fn setDamage(self: *Recorder, surface_handle: u64, rects: ?[]align(4) const abi.Rect) Error!void {
        if (self.set_damage_calls == 0) {
            self.dmg0_surface = surface_handle;
            if (rects) |rs| {
                self.dmg0_count = rs.len;
                self.dmg0_r0 = rs[0];
                self.dmg0_r1 = rs[1];
            }
        } else {
            self.dmg1_surface = surface_handle;
            self.dmg1_is_null = (rects == null);
        }
        self.set_damage_calls += 1;
    }
};

/// Zero-allocation backend for raw arbitrary-byte replayer fuzzing.
/// Validates that the replayer never panics, traps on alignment, or invokes UB.
const NoopBackend = struct {
    ops_seen: usize = 0,

    pub fn setVertices(self: *NoopBackend, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        _ = diag;
        if (vertices.len > 0) {
            std.mem.doNotOptimizeAway(vertices[0]);
            std.mem.doNotOptimizeAway(vertices[vertices.len - 1]);
        }
        if (indices.len > 0) {
            std.mem.doNotOptimizeAway(indices[0]);
            std.mem.doNotOptimizeAway(indices[indices.len - 1]);
        }
        self.ops_seen += 1;
    }

    pub fn setVerticesShared(
        self: *NoopBackend,
        arena_id: u32,
        v_offset: u32,
        v_bytes: u32,
        i_offset: u32,
        i_bytes: u32,
        diag: *Diag,
    ) Error!void {
        _ = arena_id;
        _ = v_offset;
        _ = v_bytes;
        _ = i_offset;
        _ = i_bytes;
        _ = diag;
        self.ops_seen += 1;
    }

    pub fn newImage(
        self: *NoopBackend,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        with_depth: bool,
        diag: *Diag,
    ) Error!void {
        _ = id;
        _ = w;
        _ = h;
        _ = iw;
        _ = ih;
        _ = fmt;
        _ = with_depth;
        _ = diag;
        self.ops_seen += 1;
    }

    pub fn newScreenImage(self: *NoopBackend, id: u32, surface_handle: u64, w: u32, h: u32, diag: *Diag) Error!void {
        _ = id;
        _ = surface_handle;
        _ = w;
        _ = h;
        _ = diag;
        self.ops_seen += 1;
    }

    pub fn disposeImage(self: *NoopBackend, id: u32) Error!void {
        _ = id;
        self.ops_seen += 1;
    }

    pub fn disposeShader(self: *NoopBackend, id: u32) Error!void {
        _ = id;
        self.ops_seen += 1;
    }

    pub fn disposeSurface(self: *NoopBackend, surface_handle: u64) Error!void {
        _ = surface_handle;
        self.ops_seen += 1;
    }

    pub fn writePixels(
        self: *NoopBackend,
        id: u32,
        regions: []align(4) const abi.PixelsRegion,
        payload: []const u8,
        row_pitch_align: u32,
        diag: *Diag,
    ) Error!void {
        _ = id;
        _ = row_pitch_align;
        _ = diag;
        for (regions) |r| {
            const start: usize = r.payload_offset;
            const end: usize = start + r.payload_len;
            std.debug.assert(end <= payload.len);
        }
        self.ops_seen += 1;
    }

    pub fn clearDepth(self: *NoopBackend, id: u32, depth: f32, rect: abi.Rect, diag: *Diag) Error!void {
        _ = id;
        _ = depth;
        _ = rect;
        _ = diag;
        self.ops_seen += 1;
    }

    pub fn drawTriangles(self: *NoopBackend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        _ = diag;
        std.mem.doNotOptimizeAway(dc.internal[0]);
        std.mem.doNotOptimizeAway(dc.internal[abi.internal_uniform_dwords - 1]);
        if (dc.user.len > 0) {
            std.mem.doNotOptimizeAway(dc.user[0]);
            std.mem.doNotOptimizeAway(dc.user[dc.user.len - 1]);
        }
        for (dc.regions) |r| {
            std.mem.doNotOptimizeAway(r.index_count);
        }
        self.ops_seen += 1;
    }

    pub fn setDamage(self: *NoopBackend, surface_handle: u64, rects: ?[]align(4) const abi.Rect) Error!void {
        _ = surface_handle;
        if (rects) |rs| {
            for (rs) |r| std.mem.doNotOptimizeAway(r.x0);
        }
        self.ops_seen += 1;
    }
};

/// Dynamic 16-byte aligned ABI v3 batch builder for constructing valid and mutated test batches.
const BatchBuilder = struct {
    gpa: std.mem.Allocator,
    cmds: std.ArrayListAligned(u8, .@"16") = .empty,
    payload: std.ArrayListAligned(u8, .@"16") = .empty,
    cmd_count: u32 = 0,

    fn init(gpa: std.mem.Allocator) BatchBuilder {
        return .{ .gpa = gpa };
    }

    fn deinit(self: *BatchBuilder) void {
        self.cmds.deinit(self.gpa);
        self.payload.deinit(self.gpa);
    }

    fn reset(self: *BatchBuilder) void {
        self.cmds.clearRetainingCapacity();
        self.payload.clearRetainingCapacity();
        self.cmd_count = 0;
    }

    fn appendStruct(self: *BatchBuilder, val: anytype) !void {
        try self.cmds.appendSlice(self.gpa, std.mem.asBytes(&val));
    }

    fn appendPayload(self: *BatchBuilder, bytes: []const u8) !u32 {
        const aligned = (self.payload.items.len + 15) & ~@as(usize, 15);
        if (aligned > self.payload.items.len) {
            try self.payload.appendNTimes(self.gpa, 0, aligned - self.payload.items.len);
        }
        const off: u32 = @intCast(self.payload.items.len);
        try self.payload.appendSlice(self.gpa, bytes);
        return off;
    }

    fn appendSetVertices(self: *BatchBuilder, verts: []const f32, indices: []const u32) !void {
        try self.appendStruct(abi.CmdSetVertices{
            .hdr = .{
                .op = @backingInt(abi.Op.set_vertices),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdSetVertices),
            },
            .vertex_float_count = @intCast(verts.len),
            .index_count = @intCast(indices.len),
            .data = .{ .host = .{
                .vertices = if (verts.len == 0) null else verts.ptr,
                .indices = if (indices.len == 0) null else indices.ptr,
            } },
        });
        self.cmd_count += 1;
    }

    fn appendSetVerticesShared(
        self: *BatchBuilder,
        arena_id: u32,
        v_offset: u32,
        v_floats: u32,
        i_offset: u32,
        i_count: u32,
    ) !void {
        try self.appendStruct(abi.CmdSetVertices{
            .hdr = .{
                .op = @backingInt(abi.Op.set_vertices),
                .flags = abi.vertices_shared_arena,
                .aux = 0,
                .size = @sizeOf(abi.CmdSetVertices),
            },
            .vertex_float_count = v_floats,
            .index_count = i_count,
            .data = .{ .shared = .{
                .arena_id = arena_id,
                .v_offset = v_offset,
                .v_bytes = v_floats * @sizeOf(f32),
                .i_offset = i_offset,
                .i_bytes = i_count * @sizeOf(u32),
            } },
        });
        self.cmd_count += 1;
    }

    fn appendNewImage(
        self: *BatchBuilder,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
    ) !void {
        try self.appendNewImageEx(id, w, h, iw, ih, fmt, false);
    }

    fn appendNewImageEx(
        self: *BatchBuilder,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        with_depth: bool,
    ) !void {
        try self.appendStruct(abi.CmdNewImage{
            .hdr = .{
                .op = @backingInt(abi.Op.new_image),
                .flags = if (with_depth) abi.image_flag_depth else 0,
                .aux = @intCast(@backingInt(fmt)),
                .size = @sizeOf(abi.CmdNewImage),
            },
            .id = id,
            .width = w,
            .height = h,
            .internal_width = iw,
            .internal_height = ih,
            .reserved = 0,
        });
        self.cmd_count += 1;
    }

    fn appendNewScreenImage(self: *BatchBuilder, id: u32, surface_handle: u64, w: u32, h: u32) !void {
        try self.appendStruct(abi.CmdNewScreenImage{
            .hdr = .{
                .op = @backingInt(abi.Op.new_screen_image),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdNewScreenImage),
            },
            .surface_handle = surface_handle,
            .id = id,
            .width = w,
            .height = h,
            .reserved = 0,
        });
        self.cmd_count += 1;
    }

    fn appendWritePixels(
        self: *BatchBuilder,
        image_id: u32,
        row_pitch_align: u16,
        regions: []const abi.PixelsRegion,
    ) !void {
        const total_size: u32 = @intCast(@sizeOf(abi.CmdWritePixels) + regions.len * @sizeOf(abi.PixelsRegion));
        try self.appendStruct(abi.CmdWritePixels{
            .hdr = .{
                .op = @backingInt(abi.Op.write_pixels),
                .flags = 0,
                .aux = row_pitch_align,
                .size = total_size,
            },
            .image_id = image_id,
            .count = @intCast(regions.len),
        });
        for (regions) |r| try self.appendStruct(r);
        self.cmd_count += 1;
    }

    fn appendClearDepth(self: *BatchBuilder, image_id: u32, depth: f32, rect: abi.Rect) !void {
        try self.appendStruct(abi.CmdClearDepth{
            .hdr = .{
                .op = @backingInt(abi.Op.clear_depth),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdClearDepth),
            },
            .image_id = image_id,
            .depth = depth,
            .rect = rect,
        });
        self.cmd_count += 1;
    }

    fn appendDrawTriangles(
        self: *BatchBuilder,
        cmd_in: abi.CmdDrawTriangles,
        regions: []const abi.DrawRegion,
    ) !void {
        var cmd = cmd_in;
        cmd.hdr = .{
            .op = @backingInt(abi.Op.draw_triangles),
            .flags = 0,
            .aux = 0,
            .size = @intCast(@sizeOf(abi.CmdDrawTriangles) + regions.len * @sizeOf(abi.DrawRegion)),
        };
        cmd.region_count = @intCast(regions.len);
        try self.appendStruct(cmd);
        for (regions) |r| try self.appendStruct(r);
        self.cmd_count += 1;
    }

    fn appendSetQuads(self: *BatchBuilder, quads: []const abi.QuadInstance) !void {
        try self.appendStruct(abi.CmdSetQuads{
            .hdr = .{
                .op = @backingInt(abi.Op.set_quads),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdSetQuads),
            },
            .quad_count = @intCast(quads.len),
            .data = .{ .host = .{ .quads = if (quads.len == 0) null else quads.ptr } },
        });
        self.cmd_count += 1;
    }

    /// Appends OP_DRAW_QUADS: `cmd_in.index_offset` is the first quad and each region's
    /// `index_count` its quad count.
    fn appendDrawQuads(
        self: *BatchBuilder,
        cmd_in: abi.CmdDrawQuads,
        regions: []const abi.DrawRegion,
    ) !void {
        var cmd = cmd_in;
        cmd.hdr = .{
            .op = @backingInt(abi.Op.draw_quads),
            .flags = 0,
            .aux = 0,
            .size = @intCast(@sizeOf(abi.CmdDrawQuads) + regions.len * @sizeOf(abi.DrawRegion)),
        };
        cmd.region_count = @intCast(regions.len);
        try self.appendStruct(cmd);
        for (regions) |r| try self.appendStruct(r);
        self.cmd_count += 1;
    }

    fn appendSetDamage(self: *BatchBuilder, surface_handle: u64, rects: ?[]const abi.Rect) !void {
        if (rects) |rs| {
            try self.appendStruct(abi.CmdSetDamage{
                .hdr = .{
                    .op = @backingInt(abi.Op.set_damage),
                    .flags = 0,
                    .aux = 0,
                    .size = @intCast(@sizeOf(abi.CmdSetDamage) + rs.len * @sizeOf(abi.Rect)),
                },
                .surface_handle = surface_handle,
                .count = @intCast(rs.len),
                .reserved = 0,
            });
            for (rs) |r| try self.appendStruct(r);
        } else {
            try self.appendStruct(abi.CmdSetDamage{
                .hdr = .{
                    .op = @backingInt(abi.Op.set_damage),
                    .flags = 0,
                    .aux = 0,
                    .size = @sizeOf(abi.CmdSetDamage),
                },
                .surface_handle = surface_handle,
                .count = abi.damage_full,
                .reserved = 0,
            });
        }
        self.cmd_count += 1;
    }

    fn appendDisposeImage(self: *BatchBuilder, id: u32) !void {
        try self.appendStruct(abi.CmdDisposeImage{
            .hdr = .{
                .op = @backingInt(abi.Op.dispose_image),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdDisposeImage),
            },
            .id = id,
            .reserved = 0,
        });
        self.cmd_count += 1;
    }

    fn appendDisposeShader(self: *BatchBuilder, id: u32) !void {
        try self.appendStruct(abi.CmdDisposeShader{
            .hdr = .{
                .op = @backingInt(abi.Op.dispose_shader),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdDisposeShader),
            },
            .id = id,
            .reserved = 0,
        });
        self.cmd_count += 1;
    }

    fn appendDisposeSurface(self: *BatchBuilder, surface_handle: u64) !void {
        try self.appendStruct(abi.CmdDisposeSurface{
            .hdr = .{
                .op = @backingInt(abi.Op.dispose_surface),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdDisposeSurface),
            },
            .surface_handle = surface_handle,
        });
        self.cmd_count += 1;
    }

    fn asBatch(self: *const BatchBuilder, sequence: u64) abi.Batch {
        return .{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = self.cmd_count,
            .cmds = if (self.cmds.items.len == 0) null else self.cmds.items.ptr,
            .cmds_len = self.cmds.items.len,
            .payload = if (self.payload.items.len == 0) null else self.payload.items.ptr,
            .payload_len = self.payload.items.len,
            .sequence = sequence,
        };
    }
};

fn buildSeedBatchV3(gpa: std.mem.Allocator, surface_handle: u64) !BatchBuilder {
    var bb = BatchBuilder.init(gpa);
    errdefer bb.deinit();

    // Op 1: SET_VERTICES (empty HOST_PTR + SHARED_ARENA)
    try bb.appendSetVertices(&.{}, &.{});
    try bb.appendSetVerticesShared(1, 0, 0, 0, 0);

    // Op 2: NEW_IMAGE (RGBA8 with depth & A8 without depth)
    try bb.appendNewImageEx(1, 8, 4, 16, 16, .rgba8, true);
    try bb.appendNewImageEx(2, 4, 4, 16, 16, .a8, false);

    // Op 3: NEW_SCREEN_IMAGE
    try bb.appendNewScreenImage(3, surface_handle, 640, 480);

    // Op 10: CLEAR_DEPTH
    try bb.appendClearDepth(1, 0.5, .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 4 });

    // Op 7: WRITE_PIXELS
    var r0_pix: [16]u8 = undefined;
    for (&r0_pix, 0..) |*b, i| b.* = @intCast(0x10 + i);
    var r1_pix: [8]u8 = undefined;
    for (&r1_pix, 0..) |*b, i| b.* = @intCast(0x20 + i);
    const p0_off = try bb.appendPayload(&r0_pix);
    const p1_off = try bb.appendPayload(&r1_pix);
    try bb.appendWritePixels(1, 0, &.{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 }, .payload_offset = p0_off, .payload_len = r0_pix.len },
        .{ .rect = .{ .x0 = 2, .y0 = 1, .x1 = 4, .y1 = 2 }, .payload_offset = p1_off, .payload_len = r1_pix.len },
    });

    // Op 9: SET_DAMAGE (rects and full)
    try bb.appendSetDamage(surface_handle, &.{
        .{ .x0 = 10, .y0 = 20, .x1 = 110, .y1 = 120 },
        .{ .x0 = 200, .y0 = 50, .x1 = 300, .y1 = 150 },
    });
    try bb.appendSetDamage(surface_handle, null);

    // Op 8: DRAW_TRIANGLES with RenderState
    var internal_u: [abi.internal_uniform_dwords]u32 = undefined;
    for (&internal_u, 0..) |*d, i| d.* = @intCast(0x1000_0000 + i);
    const user_u = [_]u32{ 0xDEAD_0001, 0xDEAD_0002, 0xDEAD_0003, 0xDEAD_0004 };
    const int_off = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
    const usr_off = try bb.appendPayload(std.mem.sliceAsBytes(&user_u));
    var dcmd = defaultDrawCmd(3, 7, .{ 1, 2, 0, 0 }, int_off);
    dcmd.index_offset = 6;
    dcmd.internal_version = 101;
    dcmd.user_version = 202;
    dcmd.user_offset = usr_off;
    dcmd.user_dwords = 4;
    dcmd.render_state = .{
        .depth_func = @backingInt(abi.DepthFunc.none),
        .depth_write = 0,
        .cull_mode = @backingInt(abi.CullMode.back),
    };
    try bb.appendDrawTriangles(dcmd, &.{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 320, .y1 = 240 }, .index_count = 6, .reserved = 0 },
        .{ .rect = .{ .x0 = 320, .y0 = 240, .x1 = 640, .y1 = 480 }, .index_count = 12, .reserved = 0 },
    });

    // Ops 4, 5, 6: DISPOSE_*
    try bb.appendDisposeImage(2);
    try bb.appendDisposeShader(7);
    try bb.appendDisposeSurface(surface_handle);

    return bb;
}

/// Helper wrapping the full C ABI lifecycle on the null backend and asserting
/// zero leaks (never GGFX_ERR_LEAK_DETECTED) on destroy.
const NullDeviceFixture = struct {
    dev: ?*ggfx.Device = null,
    err_buf: [256]u8 = @splat(0),

    fn create() !NullDeviceFixture {
        var fix = NullDeviceFixture{};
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
        try std.testing.expectEqual(
            abi.Status.ok,
            ggfx.ggfx_device_create(&opts, &fix.dev, &caps, &fix.err_buf, fix.err_buf.len),
        );
        try std.testing.expect(fix.dev != null);
        return fix;
    }

    fn destroyExpectClean(self: *NullDeviceFixture) !void {
        if (self.dev) |d| {
            self.dev = null;
            const st = ggfx.ggfx_device_destroy(d, &self.err_buf, self.err_buf.len);
            try std.testing.expectEqual(abi.Status.ok, st);
        }
    }

    fn cleanupOnErr(self: *NullDeviceFixture) void {
        if (self.dev) |d| {
            self.dev = null;
            _ = ggfx.ggfx_device_destroy(d, &self.err_buf, self.err_buf.len);
        }
    }

    fn createSurface(self: *NullDeviceFixture) !u64 {
        const desc = abi.SurfaceDesc{
            .struct_size = @sizeOf(abi.SurfaceDesc),
            .kind = @backingInt(abi.SurfaceKind.x11),
            .flags = 0,
            .reserved = 0,
            .handle1 = 1,
            .handle2 = 2,
            .width_hint = 64,
            .height_hint = 64,
        };
        var handle: u64 = 0;
        var caps: abi.SurfaceCaps = undefined;
        const st = ggfx.ggfx_surface_create(self.dev, &desc, &handle, &caps, &self.err_buf, self.err_buf.len);
        try std.testing.expectEqual(abi.Status.ok, st);
        try std.testing.expect(handle != 0);
        return handle;
    }

    fn createShader(self: *NullDeviceFixture, id: u32) abi.Status {
        const vs = "vs";
        const fs = "fs";
        const desc = abi.ShaderDesc{
            .struct_size = @sizeOf(abi.ShaderDesc),
            .format = @backingInt(abi.ShaderFormat.spirv),
            .texture_count = 2,
            .user_uniform_dwords = 4,
            .flags = abi.shader_fragment_reads_internal | abi.shader_is_3d,
            .reserved = 0,
            .vertex = .{ .code = vs.ptr, .code_len = vs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
            .fragment = .{ .code = fs.ptr, .code_len = fs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        };
        return ggfx.ggfx_create_shader(self.dev, id, &desc, &self.err_buf, self.err_buf.len);
    }

    /// Creates a 2D shader (instanced quads are 2D only).
    fn createShader2D(self: *NullDeviceFixture, id: u32) abi.Status {
        const vs = "vs";
        const fs = "fs";
        const desc = abi.ShaderDesc{
            .struct_size = @sizeOf(abi.ShaderDesc),
            .format = @backingInt(abi.ShaderFormat.spirv),
            .texture_count = 1,
            .user_uniform_dwords = 0,
            .flags = abi.shader_fragment_reads_internal,
            .reserved = 0,
            .vertex = .{ .code = vs.ptr, .code_len = vs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
            .fragment = .{ .code = fs.ptr, .code_len = fs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        };
        return ggfx.ggfx_create_shader(self.dev, id, &desc, &self.err_buf, self.err_buf.len);
    }

    fn submit(self: *NullDeviceFixture, batch: *const abi.Batch, mode: abi.FlushMode) abi.Status {
        var res: abi.SubmitResult = undefined;
        return ggfx.ggfx_submit(self.dev, batch, @backingInt(mode), &res, &self.err_buf, self.err_buf.len);
    }

    fn errSlice(self: *const NullDeviceFixture) []const u8 {
        return std.mem.sliceTo(&self.err_buf, 0);
    }

    fn expectSubmitMalformed(
        self: *NullDeviceFixture,
        batch: *const abi.Batch,
        expected_diag_substr: []const u8,
    ) !void {
        const before = self.dev.?.impl.begin_batch_calls;
        try std.testing.expectEqual(abi.Status.err_malformed_batch, self.submit(batch, .intermediate));
        // Pass 1 must reject malformed batches before beginBatch is ever called!
        try std.testing.expectEqual(before, self.dev.?.impl.begin_batch_calls);
        try std.testing.expect(std.mem.indexOf(u8, self.errSlice(), expected_diag_substr) != null);
    }

    fn expectStillAlive(self: *NullDeviceFixture) !void {
        const empty = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 0,
            .cmds = null,
            .cmds_len = 0,
            .payload = null,
            .payload_len = 0,
            .sequence = 9999,
        };
        try std.testing.expectEqual(abi.Status.ok, self.submit(&empty, .intermediate));
    }
};

/// Normalizes reachable `HOST_PTR` `OP_SET_VERTICES` records in a mutated command stream so
/// arbitrary non-null 4-byte-aligned addresses never reach backend memory reads, while
/// preserving zero-count, null+non-zero-count, unaligned pointer, and SHARED_ARENA validation.
fn sanitizeSetVertices(cmds: []u8, safe_verts: []const f32, safe_indices: []const u32) void {
    if (cmds.len == 0 or cmds.len % 8 != 0) return;
    var offset: usize = 0;
    while (offset < cmds.len) {
        const remaining = cmds.len - offset;
        if (remaining < @sizeOf(abi.CmdHeader)) return;
        const op = cmds[offset];
        const flags = cmds[offset + 1];
        const size = std.mem.readInt(u32, cmds[offset + 4 ..][0..4], .little);
        if (size < @sizeOf(abi.CmdHeader) or size % 8 != 0 or size > remaining) return;
        if (op == @backingInt(abi.Op.set_vertices) and size == @sizeOf(abi.CmdSetVertices) and (flags & abi.vertices_shared_arena) == 0) {
            const v_cnt_off = offset + @offsetOf(abi.CmdSetVertices, "vertex_float_count");
            const i_cnt_off = offset + @offsetOf(abi.CmdSetVertices, "index_count");
            const data_off = offset + @offsetOf(abi.CmdSetVertices, "data");
            const v_addr_off = data_off + @offsetOf(abi.VerticesHost, "vertices");
            const i_addr_off = data_off + @offsetOf(abi.VerticesHost, "indices");

            const v_addr = std.mem.readInt(usize, cmds[v_addr_off..][0..@sizeOf(usize)], .little);
            const v_cnt = std.mem.readInt(u32, cmds[v_cnt_off..][0..4], .little);
            if (v_cnt > 0 and v_addr != 0 and v_addr % @alignOf(f32) == 0) {
                std.mem.writeInt(usize, cmds[v_addr_off..][0..@sizeOf(usize)], @intFromPtr(safe_verts.ptr), .little);
                std.mem.writeInt(u32, cmds[v_cnt_off..][0..4], @min(v_cnt, @as(u32, @intCast(safe_verts.len))), .little);
            }

            const i_addr = std.mem.readInt(usize, cmds[i_addr_off..][0..@sizeOf(usize)], .little);
            const i_cnt = std.mem.readInt(u32, cmds[i_cnt_off..][0..4], .little);
            if (i_cnt > 0 and i_addr != 0 and i_addr % @alignOf(u32) == 0) {
                std.mem.writeInt(usize, cmds[i_addr_off..][0..@sizeOf(usize)], @intFromPtr(safe_indices.ptr), .little);
                std.mem.writeInt(u32, cmds[i_cnt_off..][0..4], @min(i_cnt, @as(u32, @intCast(safe_indices.len))), .little);
            }
        }
        offset += size;
    }
}

/// Bounds dense handle IDs and huge valid pixel allocations in randomly bit-flipped
/// batches before submitting them to `NullDeviceFixture`, while leaving invalid ID 0
/// and out-of-range (>16384) dimensions untouched to exercise validation errors.
fn clampNullBackendAllocs(cmds: []u8) void {
    if (cmds.len == 0 or cmds.len % 8 != 0) return;
    const max_dim: u32 = 16384;
    var offset: usize = 0;
    while (offset < cmds.len) {
        const remaining = cmds.len - offset;
        if (remaining < @sizeOf(abi.CmdHeader)) return;
        const op = cmds[offset];
        const size = std.mem.readInt(u32, cmds[offset + 4 ..][0..4], .little);
        if (size < @sizeOf(abi.CmdHeader) or size % 8 != 0 or size > remaining) return;
        if (op == @backingInt(abi.Op.new_image) and size == @sizeOf(abi.CmdNewImage)) {
            const id_off = offset + @offsetOf(abi.CmdNewImage, "id");
            const w_off = offset + @offsetOf(abi.CmdNewImage, "width");
            const h_off = offset + @offsetOf(abi.CmdNewImage, "height");
            const iw_off = offset + @offsetOf(abi.CmdNewImage, "internal_width");
            const ih_off = offset + @offsetOf(abi.CmdNewImage, "internal_height");

            const id = std.mem.readInt(u32, cmds[id_off..][0..4], .little);
            if (id > 64) {
                std.mem.writeInt(u32, cmds[id_off..][0..4], 1 + (id % 63), .little);
            }
            const w = std.mem.readInt(u32, cmds[w_off..][0..4], .little);
            const h = std.mem.readInt(u32, cmds[h_off..][0..4], .little);
            const iw = std.mem.readInt(u32, cmds[iw_off..][0..4], .little);
            const ih = std.mem.readInt(u32, cmds[ih_off..][0..4], .little);
            const eff_w: u64 = if (iw > 0) iw else w;
            const eff_h: u64 = if (ih > 0) ih else h;
            if (w <= max_dim and h <= max_dim and iw <= max_dim and ih <= max_dim and eff_w * eff_h > 65536) {
                if (w > 256) std.mem.writeInt(u32, cmds[w_off..][0..4], 1 + (w % 256), .little);
                if (h > 256) std.mem.writeInt(u32, cmds[h_off..][0..4], 1 + (h % 256), .little);
                if (iw > 256) std.mem.writeInt(u32, cmds[iw_off..][0..4], 1 + (iw % 256), .little);
                if (ih > 256) std.mem.writeInt(u32, cmds[ih_off..][0..4], 1 + (ih % 256), .little);
            }
        } else if (op == @backingInt(abi.Op.new_screen_image) and size == @sizeOf(abi.CmdNewScreenImage)) {
            const id_off = offset + @offsetOf(abi.CmdNewScreenImage, "id");
            const id = std.mem.readInt(u32, cmds[id_off..][0..4], .little);
            if (id > 64) {
                std.mem.writeInt(u32, cmds[id_off..][0..4], 1 + (id % 63), .little);
            }
        }
        offset += size;
    }
}

fn defaultDrawCmd(dst_id: u32, shader_id: u32, src_ids: [4]u32, internal_off: u32) abi.CmdDrawTriangles {
    return .{
        .hdr = .{
            .op = @backingInt(abi.Op.draw_triangles),
            .flags = 0,
            .aux = 0,
            .size = @sizeOf(abi.CmdDrawTriangles),
        },
        .dst_id = dst_id,
        .shader_id = shader_id,
        .src_ids = src_ids,
        .index_offset = 0,
        .region_count = 0,
        .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 5, .dst_a = 5, .op_rgb = 0, .op_a = 0 },
        .reserved0 = 0,
        .internal_version = 1,
        .user_version = 0,
        .internal_offset = internal_off,
        .user_offset = 0,
        .user_dwords = 0,
        .render_state = .{},
    };
}

// =============================================================================
// ABI v3 Decoding, Two-Phase Validation, HandleUndo, & Surface Generation Tests
// =============================================================================

test "ABI v3 decodes all op 1..10 fields accurately" {
    const gpa = std.testing.allocator;
    const surf_handle = handles.packSurfaceHandle(10, 3);
    var bb = try buildSeedBatchV3(gpa, surf_handle);
    defer bb.deinit();
    const batch = bb.asBatch(42);

    var rec = Recorder{};
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    try replayer.replay(gpa, &rec, &batch, &diag);

    // Op 1: SET_VERTICES (HOST_PTR and SHARED_ARENA)
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_calls);
    try std.testing.expectEqual(@as(usize, 0), rec.last_verts_len);
    try std.testing.expectEqual(@as(usize, 0), rec.last_indices_len);
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_shared_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.last_shared_arena);

    // Op 2: NEW_IMAGE (RGBA8 with depth & A8 without depth)
    try std.testing.expectEqual(@as(usize, 2), rec.new_image_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.new_images[0].id);
    try std.testing.expectEqual(@as(u32, 8), rec.new_images[0].w);
    try std.testing.expectEqual(@as(u32, 4), rec.new_images[0].h);
    try std.testing.expectEqual(abi.PixelFormat.rgba8, rec.new_images[0].fmt);
    try std.testing.expect(rec.new_images[0].with_depth);

    try std.testing.expectEqual(@as(u32, 2), rec.new_images[1].id);
    try std.testing.expectEqual(abi.PixelFormat.a8, rec.new_images[1].fmt);
    try std.testing.expect(!rec.new_images[1].with_depth);

    // Op 3: NEW_SCREEN_IMAGE (64-bit generational surface handle)
    try std.testing.expectEqual(@as(usize, 1), rec.new_screen_image_calls);
    try std.testing.expectEqual(@as(u32, 3), rec.last_screen_img.id);
    try std.testing.expectEqual(surf_handle, rec.last_screen_img.surface_handle);
    try std.testing.expectEqual(@as(u32, 640), rec.last_screen_img.w);
    try std.testing.expectEqual(@as(u32, 480), rec.last_screen_img.h);

    // Op 10: CLEAR_DEPTH
    try std.testing.expectEqual(@as(usize, 1), rec.clear_depth_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.cd_image_id);
    try std.testing.expectEqual(@as(f32, 0.5), rec.cd_depth);
    try std.testing.expect(rec.cd_rect.eql(.{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 4 }));

    // Op 7: WRITE_PIXELS
    try std.testing.expectEqual(@as(usize, 1), rec.write_pixels_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.wp_image_id);
    try std.testing.expectEqual(@as(usize, 2), rec.wp_region_count);
    try std.testing.expect(rec.wp_r0_rect.eql(.{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 }));
    try std.testing.expectEqual(@as(u8, 0x10), rec.wp_r0_first);
    try std.testing.expectEqual(@as(u8, 0x1f), rec.wp_r0_last);
    try std.testing.expect(rec.wp_r1_rect.eql(.{ .x0 = 2, .y0 = 1, .x1 = 4, .y1 = 2 }));
    try std.testing.expectEqual(@as(u8, 0x20), rec.wp_r1_first);
    try std.testing.expectEqual(@as(u8, 0x27), rec.wp_r1_last);

    // Op 9: SET_DAMAGE (rects and full)
    try std.testing.expectEqual(@as(usize, 2), rec.set_damage_calls);
    try std.testing.expectEqual(surf_handle, rec.dmg0_surface);
    try std.testing.expectEqual(@as(usize, 2), rec.dmg0_count);
    try std.testing.expect(rec.dmg0_r0.eql(.{ .x0 = 10, .y0 = 20, .x1 = 110, .y1 = 120 }));
    try std.testing.expect(rec.dmg0_r1.eql(.{ .x0 = 200, .y0 = 50, .x1 = 300, .y1 = 150 }));
    try std.testing.expectEqual(surf_handle, rec.dmg1_surface);
    try std.testing.expect(rec.dmg1_is_null);

    // Op 8: DRAW_TRIANGLES with RenderState
    try std.testing.expectEqual(@as(usize, 1), rec.draw_calls);
    try std.testing.expectEqual(@as(u32, 3), rec.dc_dst);
    try std.testing.expectEqual(@as(u32, 7), rec.dc_shader);
    try std.testing.expectEqual([4]u32{ 1, 2, 0, 0 }, rec.dc_srcs);
    try std.testing.expectEqual(@as(u32, 6), rec.dc_index_offset);
    try std.testing.expect(rec.dc_blend.eql(.{ .src_rgb = 1, .src_a = 1, .dst_rgb = 5, .dst_a = 5, .op_rgb = 0, .op_a = 0 }));
    try std.testing.expectEqual(@as(u8, @backingInt(abi.CullMode.back)), rec.dc_render_state.cull_mode);
    try std.testing.expectEqual(@as(u64, 101), rec.dc_internal_version);
    try std.testing.expectEqual(@as(u64, 202), rec.dc_user_version);
    try std.testing.expectEqual(@as(u32, 0x1000_0000), rec.dc_internal_0);
    try std.testing.expectEqual(@as(u32, 0x1000_0000 + 71), rec.dc_internal_71);
    try std.testing.expectEqual(@as(usize, 4), rec.dc_user_len);
    try std.testing.expectEqual(@as(u32, 0xDEAD_0001), rec.dc_user_0);
    try std.testing.expectEqual(@as(u32, 0xDEAD_0004), rec.dc_user_3);
    try std.testing.expectEqual(@as(usize, 2), rec.dc_region_count);

    // Ops 4, 5, 6: DISPOSE_*
    try std.testing.expectEqual(@as(u32, 2), rec.dispose_image_id);
    try std.testing.expectEqual(@as(u32, 7), rec.dispose_shader_id);
    try std.testing.expectEqual(surf_handle, rec.dispose_surface_handle);
}

test "legacy v1/v2 golden batch_v1.bin is rejected by ABI v3 Pass 1 with zero mutations" {
    const gpa = std.testing.allocator;
    const cmd_count = std.mem.readInt(u32, legacy_golden_v1_bytes[8..12], .little);
    const cmds_len: usize = @intCast(std.mem.readInt(u64, legacy_golden_v1_bytes[16..24], .little));
    const payload_len: usize = @intCast(std.mem.readInt(u64, legacy_golden_v1_bytes[24..32], .little));
    const cmds_aligned = (cmds_len + 15) & ~@as(usize, 15);
    const pay_start = 48 + cmds_aligned;

    const cmds_buf = try gpa.alignedAlloc(u8, .@"16", cmds_len);
    defer gpa.free(cmds_buf);
    @memcpy(cmds_buf, legacy_golden_v1_bytes[48 .. 48 + cmds_len]);

    const payload_buf = try gpa.alignedAlloc(u8, .@"16", payload_len);
    defer gpa.free(payload_buf);
    @memcpy(payload_buf, legacy_golden_v1_bytes[pay_start .. pay_start + payload_len]);

    const batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = cmd_count,
        .cmds = cmds_buf.ptr,
        .cmds_len = cmds_len,
        .payload = payload_buf.ptr,
        .payload_len = payload_len,
        .sequence = 1,
    };

    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    try fix.expectSubmitMalformed(&batch, "invalid SET_VERTICES record size");
    try fix.destroyExpectClean();
}

test "cross-language golden batch_v3.bin decodes byte-exact and replays on NullDeviceFixture" {
    const gpa = std.testing.allocator;
    try std.testing.expect(golden_v3_bytes.len >= 48);
    try std.testing.expectEqualSlices(u8, "GGFXB3\x00\x00", golden_v3_bytes[0..8]);

    const cmd_count = std.mem.readInt(u32, golden_v3_bytes[8..12], .little);
    const cmds_len: usize = @intCast(std.mem.readInt(u64, golden_v3_bytes[16..24], .little));
    const payload_len: usize = @intCast(std.mem.readInt(u64, golden_v3_bytes[24..32], .little));
    const sequence = std.mem.readInt(u64, golden_v3_bytes[32..40], .little);
    const cmds_aligned = (cmds_len + 15) & ~@as(usize, 15);
    const pay_start = 48 + cmds_aligned;

    try std.testing.expectEqual(@as(u32, 13), cmd_count);
    try std.testing.expectEqual(@as(u64, 42), sequence);
    try std.testing.expect(pay_start + payload_len <= golden_v3_bytes.len);

    const cmds_buf = try gpa.alignedAlloc(u8, .@"16", cmds_len);
    defer gpa.free(cmds_buf);
    @memcpy(cmds_buf, golden_v3_bytes[48 .. 48 + cmds_len]);

    const payload_buf = try gpa.alignedAlloc(u8, .@"16", payload_len);
    defer gpa.free(payload_buf);
    @memcpy(payload_buf, golden_v3_bytes[pay_start .. pay_start + payload_len]);

    const raw_batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = cmd_count,
        .cmds = cmds_buf.ptr,
        .cmds_len = cmds_len,
        .payload = payload_buf.ptr,
        .payload_len = payload_len,
        .sequence = sequence,
    };

    // 1. Byte-exact cross-language decode verification via Recorder on unmodified Go bytes.
    var rec = Recorder{};
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    try replayer.replay(gpa, &rec, &raw_batch, &diag);

    const expected_surf = handles.packSurfaceHandle(10, 1);
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_calls);
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_shared_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.last_shared_arena);
    try std.testing.expectEqual(@as(u32, 0), rec.last_shared_v_off);
    try std.testing.expectEqual(@as(u32, 48), rec.last_shared_v_bytes);
    try std.testing.expectEqual(@as(u32, 48), rec.last_shared_i_off);
    try std.testing.expectEqual(@as(u32, 96), rec.last_shared_i_bytes);

    try std.testing.expectEqual(@as(usize, 2), rec.new_image_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.new_images[0].id);
    try std.testing.expectEqual(abi.PixelFormat.rgba8, rec.new_images[0].fmt);
    try std.testing.expect(rec.new_images[0].with_depth);
    try std.testing.expectEqual(@as(u32, 2), rec.new_images[1].id);
    try std.testing.expectEqual(abi.PixelFormat.a8, rec.new_images[1].fmt);
    try std.testing.expect(!rec.new_images[1].with_depth);

    try std.testing.expectEqual(@as(usize, 1), rec.new_screen_image_calls);
    try std.testing.expectEqual(@as(u32, 3), rec.last_screen_img.id);
    try std.testing.expectEqual(expected_surf, rec.last_screen_img.surface_handle);
    try std.testing.expectEqual(@as(u32, 640), rec.last_screen_img.w);
    try std.testing.expectEqual(@as(u32, 480), rec.last_screen_img.h);

    try std.testing.expectEqual(@as(usize, 1), rec.clear_depth_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.cd_image_id);
    try std.testing.expectEqual(@as(f32, 1.0), rec.cd_depth);

    try std.testing.expectEqual(@as(usize, 1), rec.write_pixels_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.wp_image_id);
    try std.testing.expectEqual(@as(usize, 2), rec.wp_region_count);
    try std.testing.expectEqual(@as(u8, 0x10), rec.wp_r0_first);
    try std.testing.expectEqual(@as(u8, 0x1f), rec.wp_r0_last);
    try std.testing.expectEqual(@as(u8, 0x20), rec.wp_r1_first);
    try std.testing.expectEqual(@as(u8, 0x27), rec.wp_r1_last);

    try std.testing.expectEqual(@as(usize, 2), rec.set_damage_calls);
    try std.testing.expectEqual(expected_surf, rec.dmg0_surface);
    try std.testing.expectEqual(@as(usize, 2), rec.dmg0_count);
    try std.testing.expect(rec.dmg1_is_null);

    try std.testing.expectEqual(@as(usize, 1), rec.draw_calls);
    try std.testing.expectEqual(@as(u32, 3), rec.dc_dst);
    try std.testing.expectEqual(@as(u32, 7), rec.dc_shader);
    try std.testing.expectEqual([4]u32{ 1, 2, 0, 0 }, rec.dc_srcs);
    try std.testing.expectEqual(@as(u32, 6), rec.dc_index_offset);
    try std.testing.expectEqual(@as(u8, @backingInt(abi.DepthFunc.less_equal)), rec.dc_render_state.depth_func);
    try std.testing.expectEqual(@as(u8, 1), rec.dc_render_state.depth_write);
    try std.testing.expectEqual(@as(u8, @backingInt(abi.CullMode.back)), rec.dc_render_state.cull_mode);
    try std.testing.expectEqual(@as(u32, 2), rec.dispose_image_id);
    try std.testing.expectEqual(@as(u32, 7), rec.dispose_shader_id);
    try std.testing.expectEqual(expected_surf, rec.dispose_surface_handle);

    // 2. Full C ABI replay on NullDeviceFixture (with 10 surfaces so slot 10 has handle (1<<32)|10,
    //    shader 7, and upload arena 1).
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    var last_surf: u64 = 0;
    for (0..10) |_| {
        last_surf = try fix.createSurface();
    }
    try std.testing.expectEqual(expected_surf, last_surf);
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));
    var arena: abi.UploadArena = undefined;
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &arena, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(@as(u32, 1), arena.arena_id);

    // The golden's shared SET_VERTICES binds 1 vertex and 24 indices at arena offset 48; as Go
    // would, write valid (zero) indices there, since Pass 1 checks shared index values.
    @memset(arena.ptr.?[48 .. 48 + 24 * @sizeOf(u32)], 0);

    // Unmodified golden/batch_v3.bin passes Pass 1 validation and replays end-to-end.
    var res: abi.SubmitResult = undefined;
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_submit(fix.dev, &raw_batch, @backingInt(abi.FlushMode.present), &res, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(@as(u64, 1), res.completed_frames);
    try std.testing.expectEqual(@as(u64, 1), fix.dev.?.impl.depth_clears);

    var st: abi.DebugStats = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_debug_stats(fix.dev, &st));
    try std.testing.expectEqual(@as(u64, 2), st.draws);
    try std.testing.expectEqual(@as(u64, 2), st.live_images); // img 1 + screen img 3 (img 2 disposed)
    try std.testing.expectEqual(@as(u64, 0), st.live_shaders); // shader 7 disposed
    try std.testing.expectEqual(@as(u64, 9), st.live_surfaces); // surface 10 disposed

    // Verify pixels uploaded by OP_WRITE_PIXELS in batch_v3.bin via readPixels.
    var read0: [16]u8 = @splat(0);
    var read1: [8]u8 = @splat(0);
    const rregs = [_]abi.ReadRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 }, .dst = &read0, .dst_len = read0.len },
        .{ .rect = .{ .x0 = 2, .y0 = 1, .x1 = 4, .y1 = 2 }, .dst = &read1, .dst_len = read1.len },
    };
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_read_pixels(fix.dev, 1, &rregs, rregs.len, &fix.err_buf, fix.err_buf.len),
    );
    for (read0, 0..) |b, i| try std.testing.expectEqual(@as(u8, @intCast(0x10 + i)), b);
    for (read1, 0..) |b, i| try std.testing.expectEqual(@as(u8, @intCast(0x20 + i)), b);

    try fix.destroyExpectClean();
}

test "Pass 1 hardening: HOST_PTR overflow, SHARED_ARENA bounds, Blend, dims, WRITE_PIXELS, DISPOSE_SURFACE, index bounds, and flags" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    const sh = try fix.createSurface();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const verts: [4 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };

    // 1. HOST_PTR SET_VERTICES u32 byte-length overflow and usize addr + bytes overflow.
    {
        const RawSV = extern struct {
            hdr: abi.CmdHeader,
            vertex_float_count: u32,
            index_count: u32,
            vertices_addr: usize,
            indices_addr: usize,
            reserved: u64 = 0,
        };
        var ov_len: RawSV align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
            .vertex_float_count = 0x4000_0001, // * 4 overflows u32
            .index_count = 0,
            .vertices_addr = @intFromPtr(&verts),
            .indices_addr = 0,
        };
        const b1 = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&ov_len),
            .cmds_len = @sizeOf(abi.CmdSetVertices),
            .payload = null,
            .payload_len = 0,
            .sequence = 1,
        };
        try fix.expectSubmitMalformed(&b1, "vertices byte length overflow");

        var ov_addr: RawSV align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
            .vertex_float_count = 4,
            .index_count = 0,
            .vertices_addr = std.math.maxInt(usize) - 3, // 4B aligned; + 16 overflows usize
            .indices_addr = 0,
        };
        const b2 = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&ov_addr),
            .cmds_len = @sizeOf(abi.CmdSetVertices),
            .payload = null,
            .payload_len = 0,
            .sequence = 2,
        };
        try fix.expectSubmitMalformed(&b2, "vertices pointer address overflow");
    }

    // 2. SHARED_ARENA SET_VERTICES Pass 1 checks (no arena, wrong id, misaligned v_offset, out-of-bounds).
    {
        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendSetVerticesShared(1, 0, 8, 32, 6);
        const b_no_arena = bb.asBatch(3);
        const before = fix.dev.?.impl.begin_batch_calls;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_no_arena, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));

        var arena: abi.UploadArena = undefined;
        try std.testing.expectEqual(
            abi.Status.ok,
            ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &arena, &fix.err_buf, fix.err_buf.len),
        );

        // Wrong arena_id
        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendSetVerticesShared(arena.arena_id + 1, 0, 8, 32, 6);
        const b_bad_id = bb.asBatch(4);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_bad_id, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);

        // Misaligned v_offset (4 is 4B-aligned, NOT 16B vertex-aligned)
        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendSetVerticesShared(arena.arena_id, 4, 8, 64, 6);
        const b_misalign = bb.asBatch(5);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_misalign, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);

        // Out-of-bounds i_offset + i_bytes > capacity
        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendSetVerticesShared(arena.arena_id, 0, 8, @intCast(arena.capacity - 4), 6);
        const b_oob = bb.asBatch(6);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_oob, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
    }

    // 3. Invalid Blend caught in Pass 1 with zero mutations.
    {
        bb.reset();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendSetVertices(&verts, &indices);
        var dcmd = defaultDrawCmd(10, 7, .{ 0, 0, 0, 0 }, ioff);
        dcmd.blend.src_rgb = 11;
        try bb.appendDrawTriangles(dcmd, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 3,
            .reserved = 0,
        }});
        const b = bb.asBatch(7);
        try fix.expectSubmitMalformed(&b, "DRAW_TRIANGLES invalid blend");
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));
    }

    // 4. OP_NEW_IMAGE internal < logical and > max_image_size caught in Pass 1.
    {
        const before = fix.dev.?.impl.begin_batch_calls;
        bb.reset();
        try bb.appendNewImage(10, 16, 16, 8, 16, .rgba8);
        const b_small_iw = bb.asBatch(8);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_small_iw, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);

        bb.reset();
        try bb.appendNewImage(10, 16, 16, 20000, 16, .rgba8);
        const b_huge = bb.asBatch(9);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_huge, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
    }

    // 5. OP_WRITE_PIXELS to screen image & mismatched payload_len caught in Pass 1.
    {
        const before = fix.dev.?.impl.begin_batch_calls;
        const pix16: [16]u8 = @splat(0x42);

        bb.reset();
        const off = try bb.appendPayload(&pix16);
        try bb.appendNewScreenImage(20, sh, 16, 16);
        try bb.appendWritePixels(20, 0, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
            .payload_offset = off,
            .payload_len = 16,
        }});
        const b_scr_wp = bb.asBatch(10);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_scr_wp, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(!fix.dev.?.impl.hasImage(20));

        bb.reset();
        const off2 = try bb.appendPayload(&pix16);
        try bb.appendNewImage(21, 4, 4, 8, 8, .rgba8);
        try bb.appendWritePixels(21, 0, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
            .payload_offset = off2,
            .payload_len = 12, // want 16
        }});
        const b_bad_len = bb.asBatch(11);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_bad_len, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(!fix.dev.?.impl.hasImage(21));
    }

    // 6. OP_DISPOSE_SURFACE followed by DRAW_TRIANGLES targeting that surface's screen image caught in Pass 1!
    {
        const before = fix.dev.?.impl.begin_batch_calls;
        bb.reset();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendSetVertices(&verts, &indices);
        try bb.appendNewScreenImage(22, sh, 16, 16);
        try bb.appendDisposeSurface(sh);
        try bb.appendDrawTriangles(defaultDrawCmd(22, 7, .{ 0, 0, 0, 0 }, ioff), &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 16, .y1 = 16 },
            .index_count = 3,
            .reserved = 0,
        }});
        const b = bb.asBatch(12);
        try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(fix.dev.?.impl.hasSurface(sh));
    }

    // 7. Cross-batch active_index_count boundary verified in Pass 1!
    {
        bb.reset();
        try bb.appendNewImage(30, 8, 8, 8, 8, .rgba8);
        try bb.appendSetVertices(&verts, &indices); // 6 indices
        const b_setup = bb.asBatch(13);
        try std.testing.expectEqual(abi.Status.ok, fix.submit(&b_setup, .intermediate));
        try std.testing.expectEqual(@as(u32, 6), fix.dev.?.active_index_count);

        const before = fix.dev.?.impl.begin_batch_calls;
        bb.reset();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        var dcmd = defaultDrawCmd(30, 7, .{ 0, 0, 0, 0 }, ioff);
        dcmd.index_offset = 3;
        try bb.appendDrawTriangles(dcmd, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 },
            .index_count = 4, // 3 + 4 = 7 > 6
            .reserved = 0,
        }});
        const b_oob_idx = bb.asBatch(14);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_oob_idx, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
    }

    // 8. Non-zero hdr.flags on flagless opcodes rejected as MalformedBatch in Pass 1.
    {
        var d_img: abi.CmdDisposeImage align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.dispose_image), .flags = 1, .aux = 0, .size = @sizeOf(abi.CmdDisposeImage) },
            .id = 30,
            .reserved = 0,
        };
        const b_di = abi.Batch{ .struct_size = @sizeOf(abi.Batch), .cmd_count = 1, .cmds = @ptrCast(&d_img), .cmds_len = @sizeOf(abi.CmdDisposeImage), .payload = null, .payload_len = 0, .sequence = 15 };
        try fix.expectSubmitMalformed(&b_di, "unknown DISPOSE_IMAGE flags");

        var d_sh: abi.CmdDisposeShader align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.dispose_shader), .flags = 2, .aux = 0, .size = @sizeOf(abi.CmdDisposeShader) },
            .id = 7,
            .reserved = 0,
        };
        const b_ds = abi.Batch{ .struct_size = @sizeOf(abi.Batch), .cmd_count = 1, .cmds = @ptrCast(&d_sh), .cmds_len = @sizeOf(abi.CmdDisposeShader), .payload = null, .payload_len = 0, .sequence = 16 };
        try fix.expectSubmitMalformed(&b_ds, "unknown DISPOSE_SHADER flags");

        var d_sf: abi.CmdDisposeSurface align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.dispose_surface), .flags = 4, .aux = 0, .size = @sizeOf(abi.CmdDisposeSurface) },
            .surface_handle = sh,
        };
        const b_dsf = abi.Batch{ .struct_size = @sizeOf(abi.Batch), .cmd_count = 1, .cmds = @ptrCast(&d_sf), .cmds_len = @sizeOf(abi.CmdDisposeSurface), .payload = null, .payload_len = 0, .sequence = 17 };
        try fix.expectSubmitMalformed(&b_dsf, "unknown DISPOSE_SURFACE flags");

        var wp: abi.CmdWritePixels align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.write_pixels), .flags = 1, .aux = 0, .size = @sizeOf(abi.CmdWritePixels) },
            .image_id = 30,
            .count = 0,
        };
        const b_wp = abi.Batch{ .struct_size = @sizeOf(abi.Batch), .cmd_count = 1, .cmds = @ptrCast(&wp), .cmds_len = @sizeOf(abi.CmdWritePixels), .payload = null, .payload_len = 0, .sequence = 18 };
        try fix.expectSubmitMalformed(&b_wp, "unknown WRITE_PIXELS flags");

        var dt = defaultDrawCmd(30, 7, .{ 0, 0, 0, 0 }, 0);
        dt.hdr.flags = 1;
        var pay: [abi.internal_uniform_bytes]u8 align(16) = @splat(0);
        const b_dt = abi.Batch{ .struct_size = @sizeOf(abi.Batch), .cmd_count = 1, .cmds = @ptrCast(&dt), .cmds_len = @sizeOf(abi.CmdDrawTriangles), .payload = &pay, .payload_len = pay.len, .sequence = 19 };
        try fix.expectSubmitMalformed(&b_dt, "unknown DRAW_TRIANGLES flags");

        var dmg: abi.CmdSetDamage align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.set_damage), .flags = 1, .aux = 0, .size = @sizeOf(abi.CmdSetDamage) },
            .surface_handle = sh,
            .count = abi.damage_full,
            .reserved = 0,
        };
        const b_dmg = abi.Batch{ .struct_size = @sizeOf(abi.Batch), .cmd_count = 1, .cmds = @ptrCast(&dmg), .cmds_len = @sizeOf(abi.CmdSetDamage), .payload = null, .payload_len = 0, .sequence = 20 };
        try fix.expectSubmitMalformed(&b_dmg, "unknown SET_DAMAGE flags");
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "HandleUndo restores prev_screen_image_id, rollback error latches device_lost, and null clears drawn on abort/end_frame" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    const sh = try fix.createSurface();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(1));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    const verts: [3 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2 };
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);

    // 1. Establish live screen image 10 on surface `sh`.
    try bb.appendNewScreenImage(10, sh, 32, 32);
    var b = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));
    try std.testing.expectEqual(@as(u32, 10), fix.dev.?.impl.surfaceScreenImageId(sh));

    // 2. Draw to screen image 10, then end_frame -> drawn must be cleared so subsequent present presents 0 surfaces.
    bb.reset();
    const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
    try bb.appendSetVertices(&verts, &indices);
    try bb.appendDrawTriangles(defaultDrawCmd(10, 1, .{ 0, 0, 0, 0 }, ioff), &.{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 32, .y1 = 32 },
        .index_count = 3,
        .reserved = 0,
    }});
    b = bb.asBatch(2);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .end_frame));

    var pres_res: abi.SubmitResult = undefined;
    const empty = abi.Batch{ .struct_size = @sizeOf(abi.Batch), .cmd_count = 0, .cmds = null, .cmds_len = 0, .payload = null, .payload_len = 0, .sequence = 3 };
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_submit(fix.dev, &empty, @backingInt(abi.FlushMode.present), &pres_res, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(@as(u32, 0), pres_res.presented_surfaces);

    // 3. Batch replaces screen image with 20, draws to it, then fails with recoverable SurfaceLost ->
    //    HandleUndo removes 20, restores surf.screen_image_id to 10, and abortBatch clears drawn!
    bb.reset();
    const ioff2 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
    try bb.appendNewScreenImage(20, sh, 64, 64);
    try bb.appendSetVertices(&verts, &indices);
    try bb.appendDrawTriangles(defaultDrawCmd(20, 1, .{ 0, 0, 0, 0 }, ioff2), &.{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 64, .y1 = 64 },
        .index_count = 3,
        .reserved = 0,
    }});
    b = bb.asBatch(4);
    fix.dev.?.impl.fail_next_end_batch = .{ .err = error.SurfaceLost, .mark_lost = false };
    try std.testing.expectEqual(abi.Status.err_surface_lost, fix.submit(&b, .present));
    try std.testing.expect(!fix.dev.?.isLost());
    try std.testing.expect(!fix.dev.?.impl.hasImage(20));
    try std.testing.expect(fix.dev.?.impl.hasImage(10));
    try std.testing.expectEqual(@as(u32, 10), fix.dev.?.impl.surfaceScreenImageId(sh));
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_submit(fix.dev, &empty, @backingInt(abi.FlushMode.present), &pres_res, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(@as(u32, 0), pres_res.presented_surfaces);

    // 4. Trim preserves monotonic arena_id (no ABA re-issue of id 1).
    var a1: abi.UploadArena = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &a1, &fix.err_buf, fix.err_buf.len));
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_device_trim(fix.dev, &fix.err_buf, fix.err_buf.len));
    var a2: abi.UploadArena = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &a2, &fix.err_buf, fix.err_buf.len));
    try std.testing.expect(a2.arena_id > a1.arena_id);

    // Stale arena_id from before trim is rejected by Pass 1 even after new arena allocation!
    bb.reset();
    try bb.appendSetVerticesShared(a1.arena_id, 0, 6, 32, 3);
    b = bb.asBatch(5);
    const before = fix.dev.?.impl.begin_batch_calls;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));
    try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);

    // 5. Non-UnknownHandle error during HandleUndo.rollback immediately latches device-lost
    //    and returns Status.err_device_lost on the triggering call (Astra C1 + M5).
    bb.reset();
    try bb.appendNewImage(30, 4, 4, 4, 4, .rgba8);
    try bb.appendNewImage(31, 4, 4, 4, 4, .rgba8);
    b = bb.asBatch(6);
    fix.dev.?.impl.fail_nth_new_image = .{ .countdown = 1, .err = error.OutOfMemory };
    fix.dev.?.impl.fail_next_rollback = error.Internal;
    try std.testing.expectEqual(abi.Status.err_device_lost, fix.submit(&b, .intermediate));
    try std.testing.expect(fix.dev.?.isLost());
    try std.testing.expect(std.mem.indexOf(u8, fix.errSlice(), "newImage") != null);

    try fix.destroyExpectClean();
}

test "replayer validates malformed batches" {
    const gpa = std.testing.allocator;
    var rec = Recorder{};
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);

    // Bad struct_size
    var bad_batch = abi.Batch{
        .struct_size = 12,
        .cmd_count = 0,
        .cmds = null,
        .cmds_len = 0,
        .payload = null,
        .payload_len = 0,
        .sequence = 0,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(gpa, &rec, &bad_batch, &diag));

    // Unaligned cmds pointer
    var raw_cmds: [32]u8 align(16) = @splat(0);
    bad_batch = .{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = raw_cmds[1..].ptr,
        .cmds_len = 16,
        .payload = null,
        .payload_len = 0,
        .sequence = 1,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(gpa, &rec, &bad_batch, &diag));

    // Unknown opcode
    var unk_cmd: abi.CmdDisposeImage align(8) = .{
        .hdr = .{ .op = 99, .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdDisposeImage) },
        .id = 1,
        .reserved = 0,
    };
    bad_batch = .{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = @ptrCast(&unk_cmd),
        .cmds_len = @sizeOf(abi.CmdDisposeImage),
        .payload = null,
        .payload_len = 0,
        .sequence = 2,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(gpa, &rec, &bad_batch, &diag));
    try std.testing.expect(std.mem.indexOf(u8, diag.slice(), "op #0 (UNKNOWN) at byte 0") != null);

    // cmd_count mismatch
    var ok_cmd: abi.CmdDisposeImage align(8) = .{
        .hdr = .{ .op = @backingInt(abi.Op.dispose_image), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdDisposeImage) },
        .id = 5,
        .reserved = 0,
    };
    bad_batch = .{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 2,
        .cmds = @ptrCast(&ok_cmd),
        .cmds_len = @sizeOf(abi.CmdDisposeImage),
        .payload = null,
        .payload_len = 0,
        .sequence = 3,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(gpa, &rec, &bad_batch, &diag));
    try std.testing.expect(std.mem.indexOf(u8, diag.slice(), "batch cmd_count mismatch") != null);
}

test "replayer SET_VERTICES non-empty HOST_PTR and SHARED_ARENA slices" {
    const gpa = std.testing.allocator;
    const verts: [3 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2 };
    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    try bb.appendSetVertices(&verts, &indices);
    try bb.appendSetVerticesShared(7, 64, 6, 128, 3);
    const batch = bb.asBatch(1);

    var rec = Recorder{};
    var diag = Diag.none();
    try replayer.replay(gpa, &rec, &batch, &diag);
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_calls);
    try std.testing.expectEqual(verts.len, rec.last_verts_len);
    try std.testing.expectEqual(@as(usize, 3), rec.last_indices_len);
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_shared_calls);
    try std.testing.expectEqual(@as(u32, 7), rec.last_shared_arena);
    try std.testing.expectEqual(@as(u32, 64), rec.last_shared_v_off);
    try std.testing.expectEqual(@as(u32, 24), rec.last_shared_v_bytes);
    try std.testing.expectEqual(@as(u32, 128), rec.last_shared_i_off);
    try std.testing.expectEqual(@as(u32, 12), rec.last_shared_i_bytes);
}

test "replayer validates writePixels row_pitch_align and draw src != dst" {
    const gpa = std.testing.allocator;
    var rec = Recorder{};
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);

    const WriteRec = extern struct {
        cmd: abi.CmdWritePixels,
        reg: abi.PixelsRegion,
    };
    var payload: [64]u8 align(16) = @splat(0x55);
    var bad_wp: WriteRec align(8) = .{
        .cmd = .{
            .hdr = .{ .op = @backingInt(abi.Op.write_pixels), .flags = 0, .aux = 300, .size = @sizeOf(WriteRec) },
            .image_id = 1,
            .count = 1,
        },
        .reg = .{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
            .payload_offset = 0,
            .payload_len = 16,
        },
    };
    const batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = @ptrCast(&bad_wp),
        .cmds_len = @sizeOf(WriteRec),
        .payload = &payload,
        .payload_len = payload.len,
        .sequence = 10,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(gpa, &rec, &batch, &diag));
    try std.testing.expect(std.mem.indexOf(u8, diag.slice(), "row_pitch_align must be 0 or a power of 2") != null);

    bad_wp.cmd.hdr.aux = 256;
    try replayer.replay(gpa, &rec, &batch, &diag);
    try std.testing.expectEqual(@as(u32, 256), rec.wp_row_pitch_align);

    const DrawRec = extern struct {
        cmd: abi.CmdDrawTriangles,
        reg: abi.DrawRegion,
    };
    var uniforms: [abi.internal_uniform_dwords]u32 align(16) = @splat(0);
    var bad_draw: DrawRec align(8) = .{
        .cmd = defaultDrawCmd(5, 7, .{ 1, 5, 0, 0 }, 0),
        .reg = .{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        },
    };
    bad_draw.cmd.hdr.size = @sizeOf(DrawRec);
    bad_draw.cmd.region_count = 1;
    const draw_batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = @ptrCast(&bad_draw),
        .cmds_len = @sizeOf(DrawRec),
        .payload = std.mem.sliceAsBytes(&uniforms).ptr,
        .payload_len = @sizeOf(@TypeOf(uniforms)),
        .sequence = 11,
    };
    try std.testing.expectError(error.InvalidArgument, replayer.replay(gpa, &rec, &draw_batch, &diag));
}

test "Pass 1 zero-mutation validation rejects bad suffix before beginBatch" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    const sh = try fix.createSurface();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const verts: [3 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2 };

    // 1. Valid prefix NEW_IMAGE(10) + invalid RenderState in suffix -> zero beginBatch calls, image 10 not created!
    {
        bb.reset();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendSetVertices(&verts, &indices);
        var dcmd = defaultDrawCmd(10, 7, .{ 0, 0, 0, 0 }, ioff);
        dcmd.render_state = .{ .depth_func = 9, .depth_write = 0, .cull_mode = 0 };
        try bb.appendDrawTriangles(dcmd, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 3,
            .reserved = 0,
        }});
        const b = bb.asBatch(1);
        try fix.expectSubmitMalformed(&b, "DRAW_TRIANGLES invalid render_state");
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));
    }

    // 2. Valid prefix NEW_IMAGE(10) + index_offset + index_count u32 overflow in suffix.
    {
        bb.reset();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendSetVertices(&verts, &indices);
        var dcmd = defaultDrawCmd(10, 7, .{ 0, 0, 0, 0 }, ioff);
        dcmd.index_offset = 0xFFFF_FFFC;
        try bb.appendDrawTriangles(dcmd, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        }});
        const b = bb.asBatch(2);
        try fix.expectSubmitMalformed(&b, "index_offset + index_count overflow");
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));
    }

    // 3. Valid prefix NEW_IMAGE(10) + SHARED_ARENA v_offset + v_bytes u32 overflow and i_offset + i_bytes overflow.
    {
        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendStruct(abi.CmdSetVertices{
            .hdr = .{
                .op = @backingInt(abi.Op.set_vertices),
                .flags = abi.vertices_shared_arena,
                .aux = 0,
                .size = @sizeOf(abi.CmdSetVertices),
            },
            .vertex_float_count = 8,
            .index_count = 0,
            .data = .{ .shared = .{
                .arena_id = 1,
                .v_offset = 0xFFFF_FFF0,
                .v_bytes = 32,
                .i_offset = 0,
                .i_bytes = 0,
            } },
        });
        bb.cmd_count += 1;
        const b = bb.asBatch(3);
        try fix.expectSubmitMalformed(&b, "v_offset + v_bytes overflow");
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));

        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendStruct(abi.CmdSetVertices{
            .hdr = .{
                .op = @backingInt(abi.Op.set_vertices),
                .flags = abi.vertices_shared_arena,
                .aux = 0,
                .size = @sizeOf(abi.CmdSetVertices),
            },
            .vertex_float_count = 0,
            .index_count = 8,
            .data = .{ .shared = .{
                .arena_id = 1,
                .v_offset = 0,
                .v_bytes = 0,
                .i_offset = 0xFFFF_FFF0,
                .i_bytes = 32,
            } },
        });
        bb.cmd_count += 1;
        const b2 = bb.asBatch(4);
        try fix.expectSubmitMalformed(&b2, "i_offset + i_bytes overflow");
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));
    }

    // 4. Valid prefix NEW_IMAGE(10) + CLEAR_DEPTH with NaN / >1.0 / inverted rect.
    {
        bb.reset();
        try bb.appendNewImageEx(10, 4, 4, 8, 8, .rgba8, true);
        try bb.appendClearDepth(10, std.math.nan(f32), .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 });
        const b_nan = bb.asBatch(5);
        try fix.expectSubmitMalformed(&b_nan, "CLEAR_DEPTH depth must be finite in [0, 1]");
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));

        bb.reset();
        try bb.appendNewImageEx(10, 4, 4, 8, 8, .rgba8, true);
        try bb.appendClearDepth(10, 1.5, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 });
        const b_hi = bb.asBatch(6);
        try fix.expectSubmitMalformed(&b_hi, "CLEAR_DEPTH depth must be finite in [0, 1]");
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));

        bb.reset();
        try bb.appendNewImageEx(10, 4, 4, 8, 8, .rgba8, true);
        try bb.appendClearDepth(10, 0.5, .{ .x0 = 4, .y0 = 0, .x1 = 2, .y1 = 4 });
        const b_inv = bb.asBatch(7);
        const before = fix.dev.?.impl.begin_batch_calls;
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b_inv, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));
    }

    // 5. Intra-batch duplicate NEW_IMAGE and intra-batch DISPOSE-then-USE are caught in Pass 1!
    {
        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        const b_dup = bb.asBatch(8);
        const before = fix.dev.?.impl.begin_batch_calls;
        try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.submit(&b_dup, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));

        bb.reset();
        try bb.appendNewImage(10, 4, 4, 8, 8, .rgba8);
        try bb.appendDisposeImage(10);
        try bb.appendClearDepth(10, 1.0, .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 });
        const b_use_after_dispose = bb.asBatch(9);
        const before2 = fix.dev.?.impl.begin_batch_calls;
        try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b_use_after_dispose, .intermediate));
        try std.testing.expectEqual(before2, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(!fix.dev.?.impl.hasImage(10));

        // Intra-batch DISPOSE_SURFACE followed by NEW_SCREEN_IMAGE on same surface is caught in Pass 1!
        bb.reset();
        try bb.appendDisposeSurface(sh);
        try bb.appendNewScreenImage(20, sh, 16, 16);
        const b_surf_dead = bb.asBatch(10);
        const before3 = fix.dev.?.impl.begin_batch_calls;
        try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b_surf_dead, .intermediate));
        try std.testing.expectEqual(before3, fix.dev.?.impl.begin_batch_calls);
        try std.testing.expect(fix.dev.?.impl.hasSurface(sh)); // Still alive because Pass 1 never ran Pass 2!
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "Pass 2 HandleUndo rolls back newly created images on mid-batch and endBatch failures (including >16 spill)" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    const sh = try fix.createSurface();

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();

    // Create baseline image 1 that must survive all subsequent failed batches.
    try bb.appendNewImage(1, 4, 4, 8, 8, .rgba8);
    var b = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));
    try std.testing.expect(fix.dev.?.impl.hasImage(1));

    // 1. Mid-batch backend error after creating 20 images (spills HandleUndo past 16 inline slots!):
    //    fail on the 21st newImage with OutOfMemory.
    bb.reset();
    for (10..31) |id| {
        try bb.appendNewImageEx(@intCast(id), 4, 4, 8, 8, .rgba8, (id % 2) == 0);
    }
    b = bb.asBatch(2);
    fix.dev.?.impl.fail_nth_new_image = .{ .countdown = 20, .err = error.OutOfMemory };
    try std.testing.expectEqual(abi.Status.err_out_of_memory, fix.submit(&b, .intermediate));
    try std.testing.expect(!fix.dev.?.isLost());

    // Atomic non-creation invariant: ONLY image 1 exists; all 20 images 10..29 were rolled back!
    var st: abi.DebugStats = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_debug_stats(fix.dev, &st));
    try std.testing.expectEqual(@as(u64, 1), st.live_images);
    try std.testing.expect(fix.dev.?.impl.hasImage(1));
    for (10..31) |id| {
        try std.testing.expect(!fix.dev.?.impl.hasImage(@intCast(id)));
    }

    // 2. Recoverable endBatch error (SurfaceLost) after creating offscreen + screen image must ALSO roll back!
    bb.reset();
    try bb.appendNewImageEx(50, 4, 4, 8, 8, .rgba8, true);
    try bb.appendNewScreenImage(51, sh, 32, 32);
    b = bb.asBatch(3);
    fix.dev.?.impl.fail_next_end_batch = .{ .err = error.SurfaceLost, .mark_lost = false };
    try std.testing.expectEqual(abi.Status.err_surface_lost, fix.submit(&b, .present));
    try std.testing.expect(!fix.dev.?.isLost());
    try std.testing.expect(!fix.dev.?.impl.hasImage(50));
    try std.testing.expect(!fix.dev.?.impl.hasImage(51));
    try std.testing.expect(fix.dev.?.impl.hasImage(1));

    // Re-creating IDs 50 & 51 in a subsequent batch succeeds cleanly!
    b = bb.asBatch(4);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .end_frame));
    try std.testing.expect(fix.dev.?.impl.hasImage(50));
    try std.testing.expect(fix.dev.?.impl.hasImage(51));

    try fix.destroyExpectClean();
}

test "64-bit generational surface handle ABA protection, kept/reset_kept, and trim via C ABI" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(1));

    const h1 = try fix.createSurface();
    try std.testing.expectEqual(@as(u32, 1), handles.surfaceSlotId(h1));
    try std.testing.expectEqual(@as(u32, 1), handles.surfaceGen(h1));
    try std.testing.expectEqual(@as(u32, 0), ggfx.ggfx_surface_kept(fix.dev, h1));

    // Draw & present onto h1 -> surface becomes kept; reset_kept clears it.
    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    const verts: [3 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2 };
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
    try bb.appendSetVertices(&verts, &indices);
    try bb.appendNewScreenImage(10, h1, 16, 16);
    try bb.appendDrawTriangles(defaultDrawCmd(10, 1, .{ 0, 0, 0, 0 }, ioff), &.{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 16, .y1 = 16 },
        .index_count = 3,
        .reserved = 0,
    }});
    var b = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .present));
    try std.testing.expectEqual(@as(u32, 1), ggfx.ggfx_surface_kept(fix.dev, h1));

    ggfx.ggfx_surface_reset_kept(fix.dev, h1);
    try std.testing.expectEqual(@as(u32, 0), ggfx.ggfx_surface_kept(fix.dev, h1));

    // Dispose h1 via batch, then create h2 -> reuses slot 1 with gen 2!
    bb.reset();
    try bb.appendDisposeImage(10);
    try bb.appendDisposeSurface(h1);
    b = bb.asBatch(2);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .end_frame));

    const h2 = try fix.createSurface();
    try std.testing.expectEqual(handles.surfaceSlotId(h1), handles.surfaceSlotId(h2));
    try std.testing.expectEqual(@as(u32, 2), handles.surfaceGen(h2));

    // Stale handle h1 must be rejected by Pass 1 before beginBatch and ignored by any-thread surface calls!
    bb.reset();
    try bb.appendNewScreenImage(11, h1, 16, 16);
    b = bb.asBatch(3);
    const before = fix.dev.?.impl.begin_batch_calls;
    try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b, .intermediate));
    try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);

    ggfx.ggfx_surface_set_window_state(fix.dev, h1, abi.window_hidden);
    ggfx.ggfx_surface_reset_kept(fix.dev, h1);
    try std.testing.expectEqual(@as(u32, 0), ggfx.ggfx_surface_kept(fix.dev, h1));

    // Acquire shared arena, submit shared-arena vertices, then trim and verify trim succeeds.
    var arena: abi.UploadArena = undefined;
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &arena, &fix.err_buf, fix.err_buf.len),
    );
    bb.reset();
    // 3 vertices at 0, indices {0, 0, 0} (zeroed) at 160.
    @memset(arena.ptr.?[160..172], 0);
    try bb.appendSetVerticesShared(arena.arena_id, 0, 3 * abi.vertex_floats, 160, 3);
    b = bb.asBatch(4);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));
    try std.testing.expect(fix.dev.?.vertices_valid);

    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_device_trim(fix.dev, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expect(!fix.dev.?.vertices_valid);
    try std.testing.expectEqual(@as(u64, 1), fix.dev.?.impl.trims);

    try fix.destroyExpectClean();
}

// =============================================================================
// Deterministic Mutation & Fuzz Suite (ABI v3)
// =============================================================================

test "deterministic mutation: seed batch truncation and pointer/alignment violations" {
    const gpa = std.testing.allocator;

    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    const sh = try fix.createSurface();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));

    var seed = try buildSeedBatchV3(gpa, sh);
    defer seed.deinit();

    // Truncate cmds at every possible byte length in 1..cmds.len-1.
    for (1..seed.cmds.items.len) |trunc_len| {
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = seed.cmd_count,
            .cmds = seed.cmds.items.ptr,
            .cmds_len = trunc_len,
            .payload = seed.payload.items.ptr,
            .payload_len = seed.payload.items.len,
            .sequence = trunc_len,
        };
        var noop = NoopBackend{};
        var err_buf: [256]u8 = undefined;
        var diag = Diag.init(&err_buf, err_buf.len);
        try std.testing.expectError(error.MalformedBatch, replayer.replay(gpa, &noop, &batch, &diag));
        try std.testing.expectEqual(@as(usize, 0), noop.ops_seen);
        try std.testing.expect(diag.slice().len > 0);
    }

    // Truncate payload across boundaries and verify MalformedBatch both directly and via C ABI.
    const pay_cuts = [_]usize{ 0, 1, 7, 16, 32, seed.payload.items.len - 16, seed.payload.items.len - 1 };
    for (pay_cuts) |cut| {
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = seed.cmd_count,
            .cmds = seed.cmds.items.ptr,
            .cmds_len = seed.cmds.items.len,
            .payload = if (cut == 0) null else seed.payload.items.ptr,
            .payload_len = cut,
            .sequence = 100 + cut,
        };
        var noop = NoopBackend{};
        var diag = Diag.none();
        try std.testing.expectError(error.MalformedBatch, replayer.replay(gpa, &noop, &batch, &diag));
        try std.testing.expectEqual(@as(usize, 0), noop.ops_seen);

        // Pass 1 guarantees zero mutations so we can reuse the same fixture cleanly!
        const before = fix.dev.?.impl.begin_batch_calls;
        try std.testing.expectEqual(abi.Status.err_malformed_batch, fix.submit(&batch, .intermediate));
        try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
    }

    // Null/unaligned cmds and payload pointers.
    var dispose_cmd: abi.CmdDisposeImage align(8) = .{
        .hdr = .{
            .op = @backingInt(abi.Op.dispose_image),
            .flags = 0,
            .aux = 0,
            .size = @sizeOf(abi.CmdDisposeImage),
        },
        .id = 999,
        .reserved = 0,
    };
    const bad_batches = [_]struct { batch: abi.Batch, diag_substr: []const u8 }{
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 1,
                .cmds = null,
                .cmds_len = 16,
                .payload = null,
                .payload_len = 0,
                .sequence = 1,
            },
            .diag_substr = "batch cmds is null with non-zero cmds_len",
        },
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 0,
                .cmds = null,
                .cmds_len = 0,
                .payload = null,
                .payload_len = 16,
                .sequence = 2,
            },
            .diag_substr = "batch payload is null with non-zero payload_len",
        },
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 0,
                .cmds = null,
                .cmds_len = 0,
                .payload = seed.payload.items[8..].ptr,
                .payload_len = 16,
                .sequence = 3,
            },
            .diag_substr = "batch payload pointer is not 16-byte aligned",
        },
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 1,
                .cmds = seed.cmds.items[4..].ptr,
                .cmds_len = 16,
                .payload = null,
                .payload_len = 0,
                .sequence = 4,
            },
            .diag_substr = "batch cmds pointer is not 8-byte aligned",
        },
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 1,
                .cmds = seed.cmds.items.ptr,
                .cmds_len = 12,
                .payload = null,
                .payload_len = 0,
                .sequence = 5,
            },
            .diag_substr = "is not a multiple of 8",
        },
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 1,
                .cmds = null,
                .cmds_len = 0,
                .payload = null,
                .payload_len = 0,
                .sequence = 6,
            },
            .diag_substr = "cmds_len is 0",
        },
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 0,
                .cmds = @ptrCast(&dispose_cmd),
                .cmds_len = @sizeOf(abi.CmdDisposeImage),
                .payload = null,
                .payload_len = 0,
                .sequence = 7,
            },
            .diag_substr = "batch cmd_count mismatch",
        },
    };
    for (&bad_batches) |*tc| {
        try fix.expectSubmitMalformed(&tc.batch, tc.diag_substr);
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "deterministic mutation: unaligned hdr.size, wrong record sizes, and cmd_count mismatch" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();

    const bad_sizes = [_]struct { sz: u32, diag_substr: []const u8 }{
        .{ .sz = 0, .diag_substr = "command size smaller than header" },
        .{ .sz = 4, .diag_substr = "command size smaller than header" },
        .{ .sz = 7, .diag_substr = "command size smaller than header" },
        .{ .sz = 12, .diag_substr = "command size is not 8-byte aligned" },
        .{ .sz = 15, .diag_substr = "command size is not 8-byte aligned" },
        .{ .sz = 24, .diag_substr = "command size exceeds remaining batch bytes" },
        .{ .sz = 0xFFFF_FFF8, .diag_substr = "command size exceeds remaining batch bytes" },
        .{ .sz = 0xFFFF_FFFF, .diag_substr = "command size is not 8-byte aligned" },
    };
    for (bad_sizes) |tc| {
        var cmd: abi.CmdDisposeImage align(8) = .{
            .hdr = .{
                .op = @backingInt(abi.Op.dispose_image),
                .flags = 0,
                .aux = 0,
                .size = tc.sz,
            },
            .id = 1,
            .reserved = 0,
        };
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&cmd),
            .cmds_len = @sizeOf(abi.CmdDisposeImage),
            .payload = null,
            .payload_len = 0,
            .sequence = tc.sz,
        };
        try fix.expectSubmitMalformed(&batch, tc.diag_substr);
    }

    var padded: [64]u8 align(16) = @splat(0);
    const fixed_ops = [_]abi.Op{
        .set_vertices,
        .new_image,
        .new_screen_image,
        .dispose_image,
        .dispose_shader,
        .dispose_surface,
        .clear_depth,
    };
    for (fixed_ops) |op| {
        @memset(&padded, 0);
        const hdr: *abi.CmdHeader = @ptrCast(&padded);
        hdr.* = .{ .op = @backingInt(op), .flags = 0, .aux = 0, .size = 8 };
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = &padded,
            .cmds_len = 8,
            .payload = null,
            .payload_len = 0,
            .sequence = @backingInt(op),
        };
        try fix.expectSubmitMalformed(&batch, "record size");
    }

    // SET_DAMAGE with DAMAGE_FULL must have size == 24.
    {
        const BadFullDamage = extern struct {
            cmd: abi.CmdSetDamage,
            extra: abi.Rect,
        };
        var dmg: BadFullDamage align(8) = .{
            .cmd = .{
                .hdr = .{ .op = @backingInt(abi.Op.set_damage), .flags = 0, .aux = 0, .size = @sizeOf(BadFullDamage) },
                .surface_handle = handles.packSurfaceHandle(1, 1),
                .count = abi.damage_full,
                .reserved = 0,
            },
            .extra = .{ .x0 = 0, .y0 = 0, .x1 = 1, .y1 = 1 },
        };
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&dmg),
            .cmds_len = @sizeOf(BadFullDamage),
            .payload = null,
            .payload_len = 0,
            .sequence = 50,
        };
        try fix.expectSubmitMalformed(&batch, "SET_DAMAGE with DAMAGE_FULL must have size 24");
    }

    // Unknown pixel format in NEW_IMAGE.
    {
        var cmd: abi.CmdNewImage align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.new_image), .flags = 0, .aux = 99, .size = @sizeOf(abi.CmdNewImage) },
            .id = 1,
            .width = 4,
            .height = 4,
            .internal_width = 4,
            .internal_height = 4,
            .reserved = 0,
        };
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&cmd),
            .cmds_len = @sizeOf(abi.CmdNewImage),
            .payload = null,
            .payload_len = 0,
            .sequence = 51,
        };
        try fix.expectSubmitMalformed(&batch, "unknown pixel format");
    }

    // cmd_count mismatch on a multi-command batch.
    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    try bb.appendDisposeImage(100);
    try bb.appendDisposeShader(100);
    var batch_low = bb.asBatch(52);
    batch_low.cmd_count = 1;
    try fix.expectSubmitMalformed(&batch_low, "batch cmd_count mismatch");

    var batch_high = bb.asBatch(53);
    batch_high.cmd_count = 3;
    try fix.expectSubmitMalformed(&batch_high, "batch cmd_count mismatch");

    // SET_VERTICES null / unaligned pointers with non-zero counts.
    {
        const RawSetVertices = extern struct {
            hdr: abi.CmdHeader,
            vertex_float_count: u32,
            index_count: u32,
            vertices_addr: usize,
            indices_addr: usize,
            reserved: u64 = 0,
        };
        comptime std.debug.assert(@sizeOf(RawSetVertices) == @sizeOf(abi.CmdSetVertices));

        var unaligned_bytes: [16]u8 align(16) = @splat(0);
        const real_verts = [_]f32{ 0, 0, 1, 1 };
        const bad_verts = [_]struct { cmd: RawSetVertices, diag_substr: []const u8 }{
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertex_float_count = 4,
                    .index_count = 0,
                    .vertices_addr = 0,
                    .indices_addr = 0,
                },
                .diag_substr = "null vertices pointer",
            },
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertex_float_count = real_verts.len,
                    .index_count = 3,
                    .vertices_addr = @intFromPtr(&real_verts),
                    .indices_addr = 0,
                },
                .diag_substr = "null indices pointer",
            },
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertex_float_count = 1,
                    .index_count = 0,
                    .vertices_addr = @intFromPtr(&unaligned_bytes) + 1,
                    .indices_addr = 0,
                },
                .diag_substr = "unaligned vertices pointer",
            },
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertex_float_count = real_verts.len,
                    .index_count = 1,
                    .vertices_addr = @intFromPtr(&real_verts),
                    .indices_addr = @intFromPtr(&unaligned_bytes) + 2,
                },
                .diag_substr = "unaligned indices pointer",
            },
        };
        for (&bad_verts, 0..) |*tc, idx| {
            var vcmd: RawSetVertices align(8) = tc.cmd;
            const batch = abi.Batch{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 1,
                .cmds = @ptrCast(&vcmd),
                .cmds_len = @sizeOf(abi.CmdSetVertices),
                .payload = null,
                .payload_len = 0,
                .sequence = 60 + idx,
            };
            try fix.expectSubmitMalformed(&batch, tc.diag_substr);
        }
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "deterministic mutation: payload_offset + payload_len u32/u64 and count arithmetic overflow" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    const sh = try fix.createSurface();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(1));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    try bb.appendNewImage(1, 4, 4, 16, 16, .rgba8);
    const setup_batch = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&setup_batch, .intermediate));

    var payload: [512]u8 align(16) = @splat(0x33);

    // 1. WRITE_PIXELS: payload_offset + payload_len wraps u32.
    const WriteRec = extern struct {
        cmd: abi.CmdWritePixels,
        reg: abi.PixelsRegion,
    };
    const wp_overflow_cases = [_]struct { off: u32, len: u32, diag_substr: []const u8 }{
        .{ .off = 0xFFFF_FFF0, .len = 0x20, .diag_substr = "WRITE_PIXELS payload slice out of bounds" },
        .{ .off = 0xFFFF_FFF0, .len = 0xFFFF_FFFF, .diag_substr = "WRITE_PIXELS payload slice out of bounds" },
        .{ .off = 0x8000_0000, .len = 0x8000_0010, .diag_substr = "WRITE_PIXELS payload slice out of bounds" },
        .{ .off = 0, .len = 0xFFFF_FFFF, .diag_substr = "WRITE_PIXELS payload slice out of bounds" },
        .{ .off = 8, .len = 16, .diag_substr = "WRITE_PIXELS payload_offset not 16-byte aligned" },
    };
    for (wp_overflow_cases, 0..) |tc, idx| {
        var rec: WriteRec align(8) = .{
            .cmd = .{
                .hdr = .{ .op = @backingInt(abi.Op.write_pixels), .flags = 0, .aux = 0, .size = @sizeOf(WriteRec) },
                .image_id = 1,
                .count = 1,
            },
            .reg = .{
                .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
                .payload_offset = tc.off,
                .payload_len = tc.len,
            },
        };
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&rec),
            .cmds_len = @sizeOf(WriteRec),
            .payload = &payload,
            .payload_len = payload.len,
            .sequence = 10 + idx,
        };
        try fix.expectSubmitMalformed(&batch, tc.diag_substr);
    }

    // 2. DRAW_TRIANGLES: internal_offset / user_offset + bytes u32 overflow and bad versions/alignment.
    const DrawRec = extern struct {
        cmd: abi.CmdDrawTriangles,
        reg: abi.DrawRegion,
    };
    const draw_overflow_cases = [_]struct {
        int_off: u32,
        int_ver: u64,
        usr_off: u32,
        usr_dwords: u32,
        usr_ver: u64,
        diag_substr: []const u8,
    }{
        .{ .int_off = 0xFFFF_FFF0, .int_ver = 1, .usr_off = 0, .usr_dwords = 0, .usr_ver = 0, .diag_substr = "internal uniform block out of payload bounds" },
        .{ .int_off = 4, .int_ver = 1, .usr_off = 0, .usr_dwords = 0, .usr_ver = 0, .diag_substr = "internal_offset not 16-byte aligned" },
        .{ .int_off = 0, .int_ver = 0, .usr_off = 0, .usr_dwords = 0, .usr_ver = 0, .diag_substr = "internal_version must not be 0" },
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0xFFFF_FFF0, .usr_dwords = 16, .usr_ver = 1, .diag_substr = "user uniform block out of payload bounds" },
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0xFFFF_0000, .usr_dwords = abi.max_user_uniform_dwords, .usr_ver = 1, .diag_substr = "user uniform block out of payload bounds" },
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0, .usr_dwords = abi.max_user_uniform_dwords + 1, .usr_ver = 1, .diag_substr = "user_dwords exceeds limit" },
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0, .usr_dwords = 4, .usr_ver = 0, .diag_substr = "user_version must not be 0" },
        .{ .int_off = 0, .int_ver = 1, .usr_off = 8, .usr_dwords = 4, .usr_ver = 1, .diag_substr = "user_offset not 16-byte aligned" },
    };
    for (draw_overflow_cases, 0..) |tc, idx| {
        var rec: DrawRec align(8) = .{
            .cmd = defaultDrawCmd(1, 1, .{ 0, 0, 0, 0 }, tc.int_off),
            .reg = .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 }, .index_count = 0, .reserved = 0 },
        };
        rec.cmd.hdr.size = @sizeOf(DrawRec);
        rec.cmd.region_count = 1;
        rec.cmd.internal_version = tc.int_ver;
        rec.cmd.user_offset = tc.usr_off;
        rec.cmd.user_dwords = tc.usr_dwords;
        rec.cmd.user_version = tc.usr_ver;
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&rec),
            .cmds_len = @sizeOf(DrawRec),
            .payload = &payload,
            .payload_len = payload.len,
            .sequence = 30 + idx,
        };
        try fix.expectSubmitMalformed(&batch, tc.diag_substr);
    }

    // 3. Variable-length record count multiplication overflow.
    {
        var dmg: abi.CmdSetDamage align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.set_damage), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetDamage) },
            .surface_handle = sh,
            .count = 0x1000_0000,
            .reserved = 0,
        };
        const b1 = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&dmg),
            .cmds_len = @sizeOf(abi.CmdSetDamage),
            .payload = null,
            .payload_len = 0,
            .sequence = 50,
        };
        try fix.expectSubmitMalformed(&b1, "SET_DAMAGE size does not match rect count");

        var wp: abi.CmdWritePixels align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.write_pixels), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdWritePixels) },
            .image_id = 1,
            .count = 0x2000_0000,
        };
        const b2 = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&wp),
            .cmds_len = @sizeOf(abi.CmdWritePixels),
            .payload = null,
            .payload_len = 0,
            .sequence = 51,
        };
        try fix.expectSubmitMalformed(&b2, "WRITE_PIXELS size does not match region count");

        var dt: abi.CmdDrawTriangles align(8) = defaultDrawCmd(1, 1, .{ 0, 0, 0, 0 }, 0);
        dt.region_count = 0x2000_0000;
        const b3 = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = 1,
            .cmds = @ptrCast(&dt),
            .cmds_len = @sizeOf(abi.CmdDrawTriangles),
            .payload = &payload,
            .payload_len = payload.len,
            .sequence = 52,
        };
        try fix.expectSubmitMalformed(&b3, "DRAW_TRIANGLES size does not match region_count");
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "deterministic mutation: inverted/negative GgfxRect, handle errors, and missing SetVertices" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    const sh = try fix.createSurface();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));

    // Duplicate shader creation fails with DuplicateHandle; id==0 fails with InvalidArgument.
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.createShader(7));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.createShader(0));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();

    // Create image 1 (8x8, internal 16x16) and screen image 2.
    try bb.appendNewImage(1, 8, 8, 16, 16, .rgba8);
    try bb.appendNewScreenImage(2, sh, 32, 32);
    var b = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));

    // Duplicate handle creation via batch commands (caught in Pass 1!).
    bb.reset();
    try bb.appendNewImage(1, 4, 4, 4, 4, .rgba8);
    b = bb.asBatch(2);
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.submit(&b, .intermediate));

    bb.reset();
    try bb.appendNewScreenImage(2, sh, 32, 32);
    b = bb.asBatch(3);
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.submit(&b, .intermediate));

    // Zero handle creation fails with InvalidArgument.
    bb.reset();
    try bb.appendNewImage(0, 4, 4, 4, 4, .rgba8);
    b = bb.asBatch(4);
    try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));

    // Unregistered handle references (caught in Pass 1!).
    const fake_surf = handles.packSurfaceHandle(999, 1);
    bb.reset();
    try bb.appendNewScreenImage(50, fake_surf, 16, 16);
    b = bb.asBatch(5);
    try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b, .intermediate));

    bb.reset();
    try bb.appendSetDamage(fake_surf, null);
    b = bb.asBatch(6);
    try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b, .intermediate));

    bb.reset();
    const pix16: [16]u8 = @splat(0xAA);
    const pix_off = try bb.appendPayload(&pix16);
    try bb.appendWritePixels(999, 0, &.{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
        .payload_offset = pix_off,
        .payload_len = 16,
    }});
    b = bb.asBatch(7);
    try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b, .intermediate));

    // Inverted / negative / out-of-bounds GgfxRect in WRITE_PIXELS and readPixels.
    const bad_rects = [_]abi.Rect{
        .{ .x0 = -1, .y0 = 0, .x1 = 2, .y1 = 2 },
        .{ .x0 = 0, .y0 = -1, .x1 = 2, .y1 = 2 },
        .{ .x0 = std.math.minInt(i32), .y0 = 0, .x1 = 1, .y1 = 1 },
        .{ .x0 = 4, .y0 = 0, .x1 = 2, .y1 = 2 },
        .{ .x0 = 0, .y0 = 5, .x1 = 2, .y1 = 1 },
        .{ .x0 = 0, .y0 = 0, .x1 = 17, .y1 = 1 },
        .{ .x0 = 0, .y0 = 0, .x1 = 1, .y1 = 17 },
        .{ .x0 = 0, .y0 = 0, .x1 = std.math.maxInt(i32), .y1 = 1 },
    };
    var read_dst: [64]u8 = @splat(0);
    for (bad_rects, 0..) |rect, idx| {
        bb.reset();
        const off = try bb.appendPayload(&pix16);
        try bb.appendWritePixels(1, 0, &.{.{
            .rect = rect,
            .payload_offset = off,
            .payload_len = 16,
        }});
        b = bb.asBatch(20 + idx);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));

        const rreg = [_]abi.ReadRegion{.{
            .rect = rect,
            .dst = &read_dst,
            .dst_len = read_dst.len,
        }};
        try std.testing.expectEqual(
            abi.Status.err_invalid_argument,
            ggfx.ggfx_read_pixels(fix.dev, 1, &rreg, 1, &fix.err_buf, fix.err_buf.len),
        );
    }

    // Read pixels on unknown handle & screen image.
    const ok_rreg = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
        .dst = &read_dst,
        .dst_len = 16,
    }};
    try std.testing.expectEqual(
        abi.Status.err_unknown_handle,
        ggfx.ggfx_read_pixels(fix.dev, 999, &ok_rreg, 1, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(
        abi.Status.err_invalid_argument,
        ggfx.ggfx_read_pixels(fix.dev, 2, &ok_rreg, 1, &fix.err_buf, fix.err_buf.len),
    );

    // Indexed draw without prior SetVertices must fail with InvalidArgument.
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const verts: [4 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    {
        bb.reset();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendDrawTriangles(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff), &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        }});
        b = bb.asBatch(40);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));

        // Empty SetVertices still does not satisfy indexed draw.
        bb.reset();
        const ioff2 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendSetVertices(&.{}, &.{});
        try bb.appendDrawTriangles(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff2), &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        }});
        b = bb.asBatch(41);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));

        // Valid SetVertices in intermediate batch persists to next intermediate draw.
        bb.reset();
        try bb.appendSetVertices(&verts, &indices);
        b = bb.asBatch(42);
        try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));

        bb.reset();
        const ioff3 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendDrawTriangles(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff3), &.{
            .{ .rect = .{ .x0 = -10, .y0 = -10, .x1 = -1, .y1 = -1 }, .index_count = 2, .reserved = 0 },
            .{ .rect = .{ .x0 = 8, .y0 = 8, .x1 = 2, .y1 = 2 }, .index_count = 2, .reserved = 0 },
            .{ .rect = .{ .x0 = std.math.minInt(i32), .y0 = std.math.minInt(i32), .x1 = std.math.maxInt(i32), .y1 = std.math.maxInt(i32) }, .index_count = 2, .reserved = 0 },
        });
        b = bb.asBatch(43);
        try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .end_frame));

        // end_frame resets vertices_valid.
        bb.reset();
        const ioff4 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendDrawTriangles(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff4), &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        }});
        b = bb.asBatch(44);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));

        // Unknown dst / shader / src in DrawTriangles, plus screen sampling -> Unsupported.
        const unknown_draws = [_]struct { dst: u32, shader: u32, srcs: [4]u32, want: abi.Status }{
            .{ .dst = 999, .shader = 7, .srcs = .{ 0, 0, 0, 0 }, .want = .err_unknown_handle },
            .{ .dst = 1, .shader = 999, .srcs = .{ 0, 0, 0, 0 }, .want = .err_unknown_handle },
            .{ .dst = 1, .shader = 7, .srcs = .{ 999, 0, 0, 0 }, .want = .err_unknown_handle },
            .{ .dst = 1, .shader = 7, .srcs = .{ 2, 0, 0, 0 }, .want = .err_unsupported },
        };
        for (unknown_draws, 0..) |ud, idx| {
            bb.reset();
            const ioff5 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
            try bb.appendSetVertices(&verts, &indices);
            try bb.appendDrawTriangles(defaultDrawCmd(ud.dst, ud.shader, ud.srcs, ioff5), &.{.{
                .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
                .index_count = 6,
                .reserved = 0,
            }});
            b = bb.asBatch(50 + idx);
            try std.testing.expectEqual(ud.want, fix.submit(&b, .intermediate));
        }

        // Valid prefix (creates image 3) + failing suffix (screen sampling Unsupported in Pass 2)
        // must roll back image 3 via HandleUndo and leave zero persistent handles!
        bb.reset();
        const ioff6 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendNewImage(3, 4, 4, 8, 8, .a8);
        try bb.appendSetVertices(&verts, &indices);
        try bb.appendDrawTriangles(defaultDrawCmd(1, 7, .{ 2, 0, 0, 0 }, ioff6), &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        }});
        b = bb.asBatch(60);
        try std.testing.expectEqual(abi.Status.err_unsupported, fix.submit(&b, .intermediate));
        try std.testing.expect(!fix.dev.?.impl.hasImage(3));
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "deterministic PRNG mutation campaign on ABI v3 seed leaves zero leaks" {
    const gpa = std.testing.allocator;
    const base_surf = handles.packSurfaceHandle(1, 1);
    var seed = try buildSeedBatchV3(gpa, base_surf);
    defer seed.deinit();

    var prng = std.Random.DefaultPrng.init(0x6675_7A7A_3230_3236);
    const rng = prng.random();

    const safe_verts: [4 * abi.vertex_floats]f32 = @splat(0);
    const safe_indices = [_]u32{ 0, 1, 2, 0, 2, 3 };

    const cmds_work = try gpa.alignedAlloc(u8, .@"16", seed.cmds.items.len);
    defer gpa.free(cmds_work);
    const cmds_dev = try gpa.alignedAlloc(u8, .@"16", seed.cmds.items.len);
    defer gpa.free(cmds_dev);
    const payload_work = try gpa.alignedAlloc(u8, .@"16", seed.payload.items.len);
    defer gpa.free(payload_work);

    for (0..256) |iter| {
        @memcpy(cmds_work, seed.cmds.items);
        @memcpy(payload_work, seed.payload.items);

        const flips = 1 + rng.uintLessThan(usize, 4);
        for (0..flips) |_| {
            if (rng.boolean()) {
                const pos = rng.uintLessThan(usize, cmds_work.len);
                cmds_work[pos] ^= @as(u8, 1) << rng.int(u3);
            } else {
                const pos = rng.uintLessThan(usize, payload_work.len);
                payload_work[pos] = rng.int(u8);
            }
        }

        const cmd_len = if (rng.uintLessThan(u8, 4) == 0)
            rng.uintLessThan(usize, cmds_work.len + 1)
        else
            cmds_work.len;
        const pay_len = if (rng.uintLessThan(u8, 4) == 0)
            rng.uintLessThan(usize, payload_work.len + 1)
        else
            payload_work.len;
        const cmd_count = if (rng.uintLessThan(u8, 4) == 0)
            rng.uintLessThan(u32, seed.cmd_count + 4)
        else
            seed.cmd_count;

        sanitizeSetVertices(cmds_work[0..cmd_len], &safe_verts, &safe_indices);

        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = cmd_count,
            .cmds = if (cmd_len == 0) null else cmds_work.ptr,
            .cmds_len = cmd_len,
            .payload = if (pay_len == 0) null else payload_work.ptr,
            .payload_len = pay_len,
            .sequence = iter,
        };

        var noop = NoopBackend{};
        var active_cnt: u32 = 0;
        var err_buf: [256]u8 = undefined;
        var diag = Diag.init(&err_buf, err_buf.len);
        _ = replayer.replayWithState(gpa, &noop, &batch, &active_cnt, &diag) catch {};

        @memcpy(cmds_dev[0..cmd_len], cmds_work[0..cmd_len]);
        clampNullBackendAllocs(cmds_dev[0..cmd_len]);
        const dev_batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = cmd_count,
            .cmds = if (cmd_len == 0) null else cmds_dev.ptr,
            .cmds_len = cmd_len,
            .payload = if (pay_len == 0) null else payload_work.ptr,
            .payload_len = pay_len,
            .sequence = iter,
        };

        var fix = try NullDeviceFixture.create();
        errdefer fix.cleanupOnErr();
        _ = try fix.createSurface();
        try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));
        const mode: abi.FlushMode = switch (iter % 3) {
            0 => .intermediate,
            1 => .end_frame,
            else => .present,
        };
        const st = fix.submit(&dev_batch, mode);
        try std.testing.expect(st != abi.Status.err_device_lost);
        try std.testing.expect(st != abi.Status.err_leak_detected);
        try fix.expectStillAlive();
        try fix.destroyExpectClean();
    }
}

fn fuzzRawReplayerOne(_: void, smith: *std.testing.Smith) anyerror!void {
    const gpa = std.testing.allocator;
    var seed = try buildSeedBatchV3(gpa, handles.packSurfaceHandle(1, 1));
    defer seed.deinit();

    const safe_verts: [4 * abi.vertex_floats]f32 = @splat(0);
    const safe_indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    var cmds_storage: [1024]u8 align(16) = @splat(0);
    var payload_storage: [1024]u8 align(16) = @splat(0);

    const use_seed = smith.value(bool);
    var cmds_len: usize = 0;
    var payload_len: usize = 0;
    var cmd_count: u32 = 0;

    if (use_seed) {
        cmds_len = @min(seed.cmds.items.len, cmds_storage.len);
        @memcpy(cmds_storage[0..cmds_len], seed.cmds.items[0..cmds_len]);
        payload_len = @min(seed.payload.items.len, payload_storage.len);
        @memcpy(payload_storage[0..payload_len], seed.payload.items[0..payload_len]);
        cmd_count = seed.cmd_count;

        const muts = smith.valueRangeAtMost(u8, 0, 6);
        for (0..muts) |_| {
            if (smith.value(bool) and cmds_len > 0) {
                const pos = smith.index(cmds_len);
                cmds_storage[pos] = smith.value(u8);
            } else if (payload_len > 0) {
                const pos = smith.index(payload_len);
                payload_storage[pos] = smith.value(u8);
            }
        }
        if (smith.valueRangeAtMost(u8, 0, 7) == 0) {
            cmds_len = smith.valueRangeAtMost(u32, 0, @intCast(cmds_len));
        }
        if (smith.valueRangeAtMost(u8, 0, 7) == 0) {
            payload_len = smith.valueRangeAtMost(u32, 0, @intCast(payload_len));
        }
        if (smith.valueRangeAtMost(u8, 0, 7) == 0) {
            cmd_count = smith.valueRangeAtMost(u32, 0, 24);
        }
    } else {
        cmds_len = smith.slice(&cmds_storage);
        payload_len = smith.slice(&payload_storage);
        cmd_count = smith.valueRangeAtMost(u32, 0, 32);
    }

    const bad_struct_size = smith.valueRangeAtMost(u8, 0, 99) < 2;
    const cmds_align_off: usize = if (smith.valueRangeAtMost(u8, 0, 99) < 2)
        smith.valueRangeAtMost(u8, 1, 7)
    else
        0;
    const pay_align_off: usize = if (smith.valueRangeAtMost(u8, 0, 99) < 2)
        smith.valueRangeAtMost(u8, 1, 15)
    else
        0;
    if (smith.valueRangeAtMost(u8, 0, 99) >= 2) {
        cmds_len &= ~@as(usize, 7);
    }

    const effective_cmds_align_off: usize = if (cmds_align_off < cmds_storage.len and cmds_len <= cmds_storage.len - cmds_align_off)
        cmds_align_off
    else
        0;
    const cmds_ptr: ?[*]const u8 = if (cmds_len == 0 and smith.value(bool))
        null
    else
        cmds_storage[effective_cmds_align_off..].ptr;

    if (cmds_ptr != null and effective_cmds_align_off == 0) {
        sanitizeSetVertices(cmds_storage[0..cmds_len], &safe_verts, &safe_indices);
    }

    const pay_ptr: ?[*]const u8 = if (payload_len == 0 and smith.value(bool))
        null
    else if (pay_align_off < payload_storage.len and payload_len <= payload_storage.len - pay_align_off)
        payload_storage[pay_align_off..].ptr
    else
        &payload_storage;

    const batch = abi.Batch{
        .struct_size = if (bad_struct_size) smith.value(u32) else @sizeOf(abi.Batch),
        .cmd_count = cmd_count,
        .cmds = cmds_ptr,
        .cmds_len = cmds_len,
        .payload = pay_ptr,
        .payload_len = payload_len,
        .sequence = smith.value(u64),
    };

    var noop = NoopBackend{};
    var active_cnt: u32 = if (smith.value(bool)) 6 else 0;
    var err_buf: [256]u8 = @splat(0);
    var diag = Diag.init(&err_buf, err_buf.len);
    _ = replayer.replayWithState(gpa, &noop, &batch, &active_cnt, &diag) catch {};
}

fn fuzzStructuredDeviceOne(_: void, smith: *std.testing.Smith) anyerror!void {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();

    var surfs: [2]u64 = .{ 0, 0 };
    if (smith.value(bool)) surfs[0] = try fix.createSurface();
    if (smith.value(bool)) surfs[1] = try fix.createSurface();
    if (smith.value(bool)) _ = fix.createShader(1);
    if (smith.value(bool)) _ = fix.createShader(2);

    var arena: abi.UploadArena = std.mem.zeroes(abi.UploadArena);
    if (smith.value(bool)) {
        _ = ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &arena, &fix.err_buf, fix.err_buf.len);
    }

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();

    const verts: [4 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const user_u = [_]u32{ 1, 2, 3, 4 };
    var pix_src: [256]u8 = @splat(0x7E);

    const num_batches = smith.valueRangeAtMost(u8, 1, 3);
    for (0..num_batches) |batch_idx| {
        bb.reset();
        const op_count = smith.valueRangeAtMost(u8, 0, 8);
        for (0..op_count) |_| {
            const kind = smith.valueRangeAtMost(u8, 0, 10);
            switch (kind) {
                0 => {
                    if (smith.value(bool)) {
                        try bb.appendSetVertices(&verts, &indices);
                    } else if (arena.arena_id != 0 and smith.value(bool)) {
                        try bb.appendSetVerticesShared(arena.arena_id, 0, 8, 32, 6);
                    } else {
                        try bb.appendSetVertices(&.{}, &.{});
                    }
                },
                1 => {
                    const id = smith.valueRangeAtMost(u32, 0, 8);
                    const w: u32 = if (smith.value(bool)) smith.valueRangeAtMost(u32, 0, 16) else 20000;
                    const h: u32 = if (smith.value(bool)) smith.valueRangeAtMost(u32, 0, 16) else 20000;
                    const fmt: abi.PixelFormat = if (smith.value(bool)) .rgba8 else .a8;
                    const with_depth = smith.value(bool);
                    try bb.appendNewImageEx(id, w, h, w, h, fmt, with_depth);
                },
                2 => {
                    const id = smith.valueRangeAtMost(u32, 0, 8);
                    const sidx = smith.valueRangeAtMost(u8, 0, 2);
                    const sh: u64 = if (sidx < 2) surfs[sidx] else handles.packSurfaceHandle(99, 1);
                    const w = smith.valueRangeAtMost(u32, 0, 32);
                    const h = smith.valueRangeAtMost(u32, 0, 32);
                    try bb.appendNewScreenImage(id, sh, w, h);
                },
                3 => {
                    const id = smith.valueRangeAtMost(u32, 0, 8);
                    const off = try bb.appendPayload(pix_src[0..64]);
                    const r = abi.PixelsRegion{
                        .rect = .{
                            .x0 = smith.valueRangeAtMost(i32, -4, 16),
                            .y0 = smith.valueRangeAtMost(i32, -4, 16),
                            .x1 = smith.valueRangeAtMost(i32, -4, 20),
                            .y1 = smith.valueRangeAtMost(i32, -4, 20),
                        },
                        .payload_offset = if (smith.value(bool)) off else 0xFFFF_FFF0,
                        .payload_len = if (smith.value(bool)) smith.valueRangeAtMost(u32, 0, 64) else 0x20,
                    };
                    const pitch: u16 = switch (smith.valueRangeAtMost(u8, 0, 3)) {
                        0 => 0,
                        1 => 16,
                        2 => 256,
                        else => 300,
                    };
                    try bb.appendWritePixels(id, pitch, &.{r});
                },
                4 => {
                    const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
                    const uoff = try bb.appendPayload(std.mem.sliceAsBytes(&user_u));
                    var dcmd = defaultDrawCmd(
                        smith.valueRangeAtMost(u32, 0, 8),
                        smith.valueRangeAtMost(u32, 0, 3),
                        .{ smith.valueRangeAtMost(u32, 0, 8), 0, 0, 0 },
                        if (smith.value(bool)) ioff else 0xFFFF_FFF0,
                    );
                    dcmd.render_state = .{
                        .depth_func = smith.valueRangeAtMost(u8, 0, 8),
                        .depth_write = smith.valueRangeAtMost(u8, 0, 2),
                        .cull_mode = smith.valueRangeAtMost(u8, 0, 3),
                    };
                    if (smith.value(bool)) {
                        dcmd.user_offset = uoff;
                        dcmd.user_dwords = 4;
                        dcmd.user_version = 1;
                    }
                    const dreg = abi.DrawRegion{
                        .rect = .{
                            .x0 = smith.valueRangeAtMost(i32, -8, 16),
                            .y0 = smith.valueRangeAtMost(i32, -8, 16),
                            .x1 = smith.valueRangeAtMost(i32, -8, 24),
                            .y1 = smith.valueRangeAtMost(i32, -8, 24),
                        },
                        .index_count = if (smith.value(bool)) 6 else 0,
                        .reserved = 0,
                    };
                    try bb.appendDrawTriangles(dcmd, &.{dreg});
                },
                5 => {
                    const sidx = smith.valueRangeAtMost(u8, 0, 2);
                    const sh: u64 = if (sidx < 2) surfs[sidx] else handles.packSurfaceHandle(99, 1);
                    if (smith.value(bool)) {
                        try bb.appendSetDamage(sh, null);
                    } else {
                        const rect = abi.Rect{
                            .x0 = smith.valueRangeAtMost(i32, -4, 16),
                            .y0 = smith.valueRangeAtMost(i32, -4, 16),
                            .x1 = smith.valueRangeAtMost(i32, -4, 24),
                            .y1 = smith.valueRangeAtMost(i32, -4, 24),
                        };
                        try bb.appendSetDamage(sh, &.{rect});
                    }
                },
                6 => try bb.appendDisposeImage(smith.valueRangeAtMost(u32, 0, 8)),
                7 => try bb.appendDisposeShader(smith.valueRangeAtMost(u32, 0, 3)),
                8 => {
                    const sidx = smith.valueRangeAtMost(u8, 0, 2);
                    const sh: u64 = if (sidx < 2) surfs[sidx] else handles.packSurfaceHandle(99, 1);
                    try bb.appendDisposeSurface(sh);
                },
                9 => {
                    const id = smith.valueRangeAtMost(u32, 0, 8);
                    const depth: f32 = switch (smith.valueRangeAtMost(u8, 0, 3)) {
                        0 => 0.0,
                        1 => 1.0,
                        2 => 0.5,
                        else => 2.0,
                    };
                    try bb.appendClearDepth(id, depth, .{
                        .x0 = smith.valueRangeAtMost(i32, -2, 8),
                        .y0 = smith.valueRangeAtMost(i32, -2, 8),
                        .x1 = smith.valueRangeAtMost(i32, -2, 16),
                        .y1 = smith.valueRangeAtMost(i32, -2, 16),
                    });
                },
                else => {
                    var raw_op = smith.value(u8);
                    if (raw_op == @backingInt(abi.Op.set_vertices)) raw_op = 0;
                    try bb.appendStruct(abi.CmdDisposeImage{
                        .hdr = .{
                            .op = raw_op,
                            .flags = 0,
                            .aux = smith.value(u16),
                            .size = smith.valueRangeAtMost(u32, 0, 32),
                        },
                        .id = 1,
                        .reserved = 0,
                    });
                    bb.cmd_count += 1;
                },
            }
        }

        var batch = bb.asBatch(batch_idx);
        if (smith.value(bool) and batch.cmds_len > 0) {
            if (smith.value(bool)) {
                batch.cmds_len = smith.valueRangeAtMost(u64, 0, batch.cmds_len);
            } else {
                batch.cmd_count = smith.valueRangeAtMost(u32, 0, batch.cmd_count + 3);
            }
        }
        if (batch.cmds != null and batch.cmds_len > 0) {
            sanitizeSetVertices(bb.cmds.items[0..@intCast(batch.cmds_len)], &verts, &indices);
        }

        const mode: abi.FlushMode = switch (smith.valueRangeAtMost(u8, 0, 2)) {
            0 => .intermediate,
            1 => .end_frame,
            else => .present,
        };
        const st = fix.submit(&batch, mode);
        try std.testing.expect(st != abi.Status.err_device_lost);
        try std.testing.expect(st != abi.Status.err_leak_detected);
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "fuzz replayer raw decoder with ABI v3 seed" {
    try std.testing.fuzz({}, fuzzRawReplayerOne, .{
        .corpus = &.{
            golden_v3_bytes,
            legacy_golden_v1_bytes,
            "\x01\x00\x00\x00\x00\x00\x00\x00",
            "\x00\x00\x00\x00\x00\x00\x00\x00\x10\x00\x00\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10",
        },
    });
}

test "fuzz C ABI device submit lifecycle has zero leaks" {
    try std.testing.fuzz({}, fuzzStructuredDeviceOne, .{
        .corpus = &.{
            golden_v3_bytes,
            legacy_golden_v1_bytes,
            "\x01\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00",
        },
    });
}

test "failed read_pixels clears the quad binding: DRAW_QUADS without SET_QUADS is rejected in Pass 1" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader2D(7));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const quads: [2]abi.QuadInstance = @splat(std.mem.zeroes(abi.QuadInstance));
    const region = [_]abi.DrawRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 16, .y1 = 16 },
        .index_count = 2,
        .reserved = 0,
    }};

    // An intermediate batch leaves 2 quads bound for the next batch.
    const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
    try bb.appendNewImage(1, 16, 16, 16, 16, .rgba8);
    try bb.appendSetQuads(&quads);
    try bb.appendDrawQuads(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff), &region);
    var b = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));
    try std.testing.expectEqual(@as(u32, 2), fix.dev.?.active_quad_count);

    // A failed read_pixels aborts the batch, and with it the backend's quad binding.
    var dst_buf: [16]u8 = @splat(0);
    const read = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
        .dst = &dst_buf,
        .dst_len = dst_buf.len,
    }};
    try std.testing.expectEqual(
        abi.Status.err_unknown_handle,
        ggfx.ggfx_read_pixels(fix.dev, 999, &read, read.len, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(@as(u32, 0), fix.dev.?.active_quad_count);
    try std.testing.expectEqual(@as(u32, 0), fix.dev.?.active_index_count);
    try std.testing.expect(!fix.dev.?.vertices_valid);

    // Drawing the stale quads must fail in Pass 1, before beginBatch.
    bb.reset();
    const ioff2 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
    try bb.appendDrawQuads(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff2), &region);
    b = bb.asBatch(2);
    const before = fix.dev.?.impl.begin_batch_calls;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));
    try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
    try std.testing.expect(std.mem.indexOf(u8, fix.errSlice(), "no active quads set") != null);

    // The failure is recoverable: binding quads again draws.
    bb.reset();
    const ioff3 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
    try bb.appendSetQuads(&quads);
    try bb.appendDrawQuads(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff3), &region);
    b = bb.asBatch(3);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .end_frame));
    try fix.destroyExpectClean();
}

test "Pass 1 rejects SET_VERTICES indices past the last vertex, HOST_PTR and SHARED_ARENA" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    const verts: [3 * abi.vertex_floats]f32 = @splat(0);

    const Case = struct { vertex_floats: usize, indices: []const u32, ok: bool };
    const cases = [_]Case{
        .{ .vertex_floats = verts.len, .indices = &.{ 0, 1, 2 }, .ok = true },
        .{ .vertex_floats = verts.len, .indices = &.{ 0, 1, 3 }, .ok = false },
        .{ .vertex_floats = verts.len, .indices = &.{ 0xFFFF_FFFF, 0, 0 }, .ok = false },
        // A partial trailing vertex is not a vertex: 2 * 12 - 1 floats hold 1 vertex.
        .{ .vertex_floats = 2 * abi.vertex_floats - 1, .indices = &.{ 0, 0, 1 }, .ok = false },
        .{ .vertex_floats = 2 * abi.vertex_floats - 1, .indices = &.{ 0, 0, 0 }, .ok = true },
        // The vectorized scan must see an offender in its tail too.
        .{ .vertex_floats = verts.len, .indices = &(@as([17]u32, @splat(2)) ++ [_]u32{ 0, 0, 3 }), .ok = false },
    };

    var arena: abi.UploadArena = undefined;
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &arena, &fix.err_buf, fix.err_buf.len),
    );
    const i_off: u32 = 256;
    const arena_indices: [*]u32 = @ptrCast(@alignCast(arena.ptr.? + i_off));

    var seq: u64 = 1;
    for (cases) |c| {
        for ([_]bool{ false, true }) |shared| {
            bb.reset();
            if (shared) {
                @memcpy(arena_indices[0..c.indices.len], c.indices);
                try bb.appendSetVerticesShared(arena.arena_id, 0, @intCast(c.vertex_floats), i_off, @intCast(c.indices.len));
            } else {
                try bb.appendSetVertices(verts[0..c.vertex_floats], c.indices);
            }
            const b = bb.asBatch(seq);
            seq += 1;
            const before = fix.dev.?.impl.begin_batch_calls;
            if (c.ok) {
                try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));
                try std.testing.expectEqual(@as(u32, @intCast(c.indices.len)), fix.dev.?.active_index_count);
            } else {
                try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));
                try std.testing.expectEqual(before, fix.dev.?.impl.begin_batch_calls);
                try std.testing.expect(std.mem.indexOf(u8, fix.errSlice(), "out of range for") != null);
                try std.testing.expect(!fix.dev.?.isLost());
            }
        }
    }
    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "cross-language golden batch_quads_v3.bin decodes byte-exact and replays on NullDeviceFixture" {
    const gpa = std.testing.allocator;
    const bytes = golden_quads_v3_bytes;
    try std.testing.expect(bytes.len >= 48);
    try std.testing.expectEqualSlices(u8, "GGFXB3\x00\x00", bytes[0..8]);

    const cmd_count = std.mem.readInt(u32, bytes[8..12], .little);
    const cmds_len: usize = @intCast(std.mem.readInt(u64, bytes[16..24], .little));
    const payload_len: usize = @intCast(std.mem.readInt(u64, bytes[24..32], .little));
    const cmds_aligned = (cmds_len + 15) & ~@as(usize, 15);
    const pay_start = 48 + cmds_aligned;
    try std.testing.expectEqual(@as(u32, 4), cmd_count);
    try std.testing.expect(pay_start + payload_len <= bytes.len);

    const cmds_buf = try gpa.alignedAlloc(u8, .@"16", cmds_len);
    defer gpa.free(cmds_buf);
    @memcpy(cmds_buf, bytes[48 .. 48 + cmds_len]);
    const payload_buf = try gpa.alignedAlloc(u8, .@"16", payload_len);
    defer gpa.free(payload_buf);
    @memcpy(payload_buf, bytes[pay_start .. pay_start + payload_len]);

    const raw_batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = cmd_count,
        .cmds = cmds_buf.ptr,
        .cmds_len = cmds_len,
        .payload = payload_buf.ptr,
        .payload_len = payload_len,
        .sequence = std.mem.readInt(u64, bytes[32..40], .little),
    };

    // 1. Byte-exact decode of the Go-encoded records.
    var rec = Recorder{};
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    try replayer.replay(gpa, &rec, &raw_batch, &diag);

    try std.testing.expectEqual(@as(usize, 1), rec.new_image_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.new_images[0].id);
    try std.testing.expectEqual(@as(usize, 1), rec.set_quads_calls);
    try std.testing.expectEqual(@as(usize, 0), rec.last_quads_len);
    try std.testing.expectEqual(@as(usize, 1), rec.set_quads_shared_calls);
    try std.testing.expectEqual(abi.QuadsShared{ .arena_id = 1, .offset = 64, .bytes = 3 * @sizeOf(abi.QuadInstance) }, rec.last_quads_shared);
    try std.testing.expectEqual(@as(usize, 1), rec.draw_quads_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.dc_dst);
    try std.testing.expectEqual(@as(u32, 7), rec.dc_shader);
    try std.testing.expectEqual(@as(u32, 1), rec.dc_index_offset); // quad_offset
    try std.testing.expectEqual(@as(u64, 303), rec.dc_internal_version);
    try std.testing.expectEqual(@as(u32, 0x10000000), rec.dc_internal_0);
    try std.testing.expectEqual(@as(u32, 0x10000000 + 71), rec.dc_internal_71);
    try std.testing.expectEqual(@as(usize, 2), rec.dc_region_count);
    try std.testing.expectEqual(abi.Rect{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 16 }, rec.dc_r0.rect);
    try std.testing.expectEqual(@as(u32, 1), rec.dc_r0.index_count); // quad_count
    try std.testing.expectEqual(abi.Rect{ .x0 = 8, .y0 = 0, .x1 = 16, .y1 = 16 }, rec.dc_r1.rect);

    // 2. Full C ABI replay on the null backend with shader 7 (2D) and shared arena 1.
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader2D(7));
    var arena: abi.UploadArena = undefined;
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_acquire_upload_arena(fix.dev, 4096, &arena, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(@as(u32, 1), arena.arena_id);

    var res: abi.SubmitResult = undefined;
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_submit(fix.dev, &raw_batch, @backingInt(abi.FlushMode.intermediate), &res, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(@as(u32, 3), fix.dev.?.active_quad_count);
    var st: abi.DebugStats = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_debug_stats(fix.dev, &st));
    try std.testing.expectEqual(@as(u64, 2), st.draws);
    try fix.destroyExpectClean();
}

test "Pass 1 rejects writing pixels and drawing into an external image, but not drawing from it" {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    try std.testing.expectEqual(abi.Status.ok, fix.createShader2D(7));

    const external_id = 1;
    const plain_id = 2;
    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    try bb.appendNewImage(external_id, 16, 16, 16, 16, .rgba8);
    try bb.appendNewImage(plain_id, 16, 16, 16, 16, .rgba8);
    var b = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .end_frame));
    const impl = fix.dev.?.impl;
    (try impl.images.get(external_id)).is_external = true;

    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const verts: [3 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2 };
    const quads: [1]abi.QuadInstance = @splat(std.mem.zeroes(abi.QuadInstance));
    const pixels: [16]u8 = @splat(0xff);
    const rect = abi.Rect{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 };

    const Op = enum { write_pixels, draw_triangles, draw_quads };
    var sequence: u64 = 2;
    for ([_]Op{ .write_pixels, .draw_triangles, .draw_quads }) |op| {
        for ([_]u32{ external_id, plain_id }) |dst_id| {
            bb.reset();
            const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
            const src_id: u32 = if (dst_id == plain_id) external_id else plain_id;
            const draw = defaultDrawCmd(dst_id, 7, .{ src_id, 0, 0, 0 }, ioff);
            switch (op) {
                .write_pixels => {
                    const poff = try bb.appendPayload(&pixels);
                    try bb.appendWritePixels(dst_id, 0, &.{
                        .{ .rect = rect, .payload_offset = poff, .payload_len = pixels.len },
                    });
                },
                .draw_triangles => {
                    try bb.appendSetVertices(&verts, &indices);
                    try bb.appendDrawTriangles(draw, &.{.{ .rect = rect, .index_count = 3, .reserved = 0 }});
                },
                .draw_quads => {
                    try bb.appendSetQuads(&quads);
                    try bb.appendDrawQuads(draw, &.{.{ .rect = rect, .index_count = 1, .reserved = 0 }});
                },
            }
            b = bb.asBatch(sequence);
            sequence += 1;

            const before = impl.begin_batch_calls;
            const st = fix.submit(&b, .end_frame);
            if (dst_id == plain_id) {
                try std.testing.expectEqual(abi.Status.ok, st);
                continue;
            }
            try std.testing.expectEqual(abi.Status.err_invalid_argument, st);
            try std.testing.expectEqual(before, impl.begin_batch_calls);
            try std.testing.expect(std.mem.indexOf(u8, fix.errSlice(), "read-only external image") != null);
        }
    }
    try fix.destroyExpectClean();
}

test "Pass 1 validateBatchEx caches live surfaces and merges imageMeta lookups (O1)" {
    const CountingBackend = struct {
        has_surface_calls: usize = 0,
        has_image_calls: usize = 0,
        image_meta_calls: usize = 0,
        live_surfaces: [3]u64 = .{ 0x101, 0x202, 0x303 },

        pub fn hasSurface(self: *@This(), handle: u64) bool {
            self.has_surface_calls += 1;
            for (self.live_surfaces) |h| {
                if (h == handle) return true;
            }
            return false;
        }

        pub fn hasImage(self: *@This(), id: u32) bool {
            self.has_image_calls += 1;
            return id >= 1 and id <= 4;
        }

        pub fn hasShader(self: *const @This(), id: u32) bool {
            _ = self;
            return id == 7;
        }

        pub fn imageMeta(self: *@This(), id: u32) ?replayer.ImageMeta {
            self.image_meta_calls += 1;
            return switch (id) {
                1 => .{ .internal_width = 64, .internal_height = 64, .format = .rgba8, .is_screen = true, .surface_handle = 0x101 },
                2 => .{ .internal_width = 64, .internal_height = 64, .format = .rgba8, .is_screen = true, .surface_handle = 0x202 },
                3 => .{ .internal_width = 64, .internal_height = 64, .format = .rgba8, .is_screen = true, .surface_handle = 0x303 },
                4 => .{ .internal_width = 64, .internal_height = 64, .format = .rgba8, .is_screen = false, .surface_handle = 0 },
                else => null,
            };
        }
    };

    const gpa = std.testing.allocator;
    var diag = Diag.none();
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const verts: [3 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2 };
    const quads: [1]abi.QuadInstance = @splat(std.mem.zeroes(abi.QuadInstance));
    const pixels: [16]u8 = @splat(0xaa);
    const rect = abi.Rect{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 };

    // 1. 100 screen-targeting draws to a single surface + write_pixels + draw_quads:
    //    hasSurface must be called ONCE, hasImage ZERO times, imageMeta ONCE per image lookup.
    {
        var bb = BatchBuilder.init(gpa);
        defer bb.deinit();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        const poff = try bb.appendPayload(&pixels);
        try bb.appendSetVertices(&verts, &indices);
        try bb.appendSetQuads(&quads);
        try bb.appendWritePixels(4, 0, &.{
            .{ .rect = rect, .payload_offset = poff, .payload_len = pixels.len },
        });
        for (0..50) |_| {
            try bb.appendDrawTriangles(
                defaultDrawCmd(1, 7, .{ 4, 0, 0, 0 }, ioff),
                &.{.{ .rect = rect, .index_count = 3, .reserved = 0 }},
            );
            try bb.appendDrawQuads(
                defaultDrawCmd(1, 7, .{ 4, 0, 0, 0 }, ioff),
                &.{.{ .rect = rect, .index_count = 1, .reserved = 0 }},
            );
        }
        const batch = bb.asBatch(1);
        var be = CountingBackend{};
        _ = try replayer.validateBatchEx(gpa, &be, &batch, 0, 0, &diag);

        try std.testing.expectEqual(@as(usize, 1), be.has_surface_calls);
        try std.testing.expectEqual(@as(usize, 0), be.has_image_calls);
        // 1 write_pixels + 100 draws * (1 dst + 1 src) = 201 single imageMeta lookups.
        try std.testing.expectEqual(@as(usize, 201), be.image_meta_calls);
    }

    // 2. Interleaved draws across 3 distinct surfaces call hasSurface at most once per surface.
    {
        var bb = BatchBuilder.init(gpa);
        defer bb.deinit();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendSetVertices(&verts, &indices);
        for (0..12) |i| {
            const dst_id: u32 = @intCast((i % 3) + 1);
            try bb.appendDrawTriangles(
                defaultDrawCmd(dst_id, 7, .{ 4, 0, 0, 0 }, ioff),
                &.{.{ .rect = rect, .index_count = 3, .reserved = 0 }},
            );
        }
        const batch = bb.asBatch(2);
        var be = CountingBackend{};
        _ = try replayer.validateBatchEx(gpa, &be, &batch, 0, 0, &diag);
        try std.testing.expectEqual(@as(usize, 3), be.has_surface_calls);
    }

    // 3. OP_DISPOSE_SURFACE invalidates both last_live and the surface cache map mid-batch.
    {
        var bb = BatchBuilder.init(gpa);
        defer bb.deinit();
        const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendSetVertices(&verts, &indices);
        // First draw caches surface 0x101 as live (and last_live = 0x101).
        try bb.appendDrawTriangles(
            defaultDrawCmd(1, 7, .{ 4, 0, 0, 0 }, ioff),
            &.{.{ .rect = rect, .index_count = 3, .reserved = 0 }},
        );
        try bb.appendDisposeSurface(0x101);
        // Subsequent draw targeting surface 0x101 must fail with UnknownHandle.
        try bb.appendDrawTriangles(
            defaultDrawCmd(1, 7, .{ 4, 0, 0, 0 }, ioff),
            &.{.{ .rect = rect, .index_count = 3, .reserved = 0 }},
        );
        const batch = bb.asBatch(3);
        var be = CountingBackend{};
        try std.testing.expectError(error.UnknownHandle, replayer.validateBatchEx(gpa, &be, &batch, 0, 0, &diag));
        try std.testing.expectEqual(@as(usize, 1), be.has_surface_calls);
    }
}
