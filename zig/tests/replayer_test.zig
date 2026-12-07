const std = @import("std");
const ggfx = @import("ggfx");
const abi = ggfx.abi;
const errors = ggfx.errors;
const replayer = ggfx.replayer;
const Diag = errors.Diag;
const Error = errors.Error;

const golden_batch_bytes = @embedFile("golden/batch_v1.bin");

const Recorder = struct {
    set_vertices_calls: usize = 0,
    last_verts_len: usize = 0,
    last_indices_len: usize = 0,

    new_image_calls: usize = 0,
    new_images: [4]struct { id: u32, w: u32, h: u32, iw: u32, ih: u32, fmt: abi.PixelFormat } = undefined,

    new_screen_image_calls: usize = 0,
    last_screen_img: struct { id: u32, surface_id: u32, w: u32, h: u32 } = undefined,

    dispose_image_id: u32 = 0,
    dispose_shader_id: u32 = 0,
    dispose_surface_id: u32 = 0,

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

    set_damage_calls: usize = 0,
    dmg0_surface: u32 = 0,
    dmg0_count: usize = 0,
    dmg0_r0: abi.Rect = undefined,
    dmg0_r1: abi.Rect = undefined,
    dmg1_surface: u32 = 0,
    dmg1_is_null: bool = false,

    draw_calls: usize = 0,
    dc_dst: u32 = 0,
    dc_shader: u32 = 0,
    dc_srcs: [4]u32 = .{ 0, 0, 0, 0 },
    dc_index_offset: u32 = 0,
    dc_blend: abi.Blend = undefined,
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

    pub fn setVertices(self: *Recorder, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        _ = diag;
        self.set_vertices_calls += 1;
        self.last_verts_len = vertices.len;
        self.last_indices_len = indices.len;
    }

    pub fn newImage(
        self: *Recorder,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        diag: *Diag,
    ) Error!void {
        _ = diag;
        self.new_images[self.new_image_calls] = .{ .id = id, .w = w, .h = h, .iw = iw, .ih = ih, .fmt = fmt };
        self.new_image_calls += 1;
    }

    pub fn newScreenImage(self: *Recorder, id: u32, surface_id: u32, w: u32, h: u32, diag: *Diag) Error!void {
        _ = diag;
        self.new_screen_image_calls += 1;
        self.last_screen_img = .{ .id = id, .surface_id = surface_id, .w = w, .h = h };
    }

    pub fn disposeImage(self: *Recorder, id: u32) Error!void {
        self.dispose_image_id = id;
    }

    pub fn disposeShader(self: *Recorder, id: u32) Error!void {
        self.dispose_shader_id = id;
    }

    pub fn disposeSurface(self: *Recorder, id: u32) Error!void {
        self.dispose_surface_id = id;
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

    pub fn drawTriangles(self: *Recorder, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        _ = diag;
        self.draw_calls += 1;
        self.dc_dst = dc.dst;
        self.dc_shader = dc.shader;
        self.dc_srcs = dc.srcs;
        self.dc_index_offset = dc.index_offset;
        self.dc_blend = dc.blend;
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

    pub fn setDamage(self: *Recorder, surface_id: u32, rects: ?[]align(4) const abi.Rect) Error!void {
        if (self.set_damage_calls == 0) {
            self.dmg0_surface = surface_id;
            if (rects) |rs| {
                self.dmg0_count = rs.len;
                self.dmg0_r0 = rs[0];
                self.dmg0_r1 = rs[1];
            }
        } else {
            self.dmg1_surface = surface_id;
            self.dmg1_is_null = (rects == null);
        }
        self.set_damage_calls += 1;
    }
};

test "golden batch_v1.bin decodes all op 1..9 fields accurately" {
    const gpa = std.testing.allocator;
    try std.testing.expect(golden_batch_bytes.len >= 48);
    try std.testing.expectEqualSlices(u8, "GGFXB1\x00\x00", golden_batch_bytes[0..8]);

    const cmd_count = std.mem.readInt(u32, golden_batch_bytes[8..12], .little);
    const cmds_len = std.mem.readInt(u64, golden_batch_bytes[16..24], .little);
    const payload_len = std.mem.readInt(u64, golden_batch_bytes[24..32], .little);
    const sequence = std.mem.readInt(u64, golden_batch_bytes[32..40], .little);

    try std.testing.expectEqual(@as(u32, 11), cmd_count);
    try std.testing.expectEqual(@as(u64, 42), sequence);

    const cmds_aligned = (cmds_len + 15) & ~@as(u64, 15);
    try std.testing.expectEqual(@as(usize, 48 + cmds_aligned + payload_len), golden_batch_bytes.len);

    // Copy into explicitly 16-byte aligned buffers so alignment checks are exercised strictly.
    const cmds_buf = try gpa.alignedAlloc(u8, .@"16", @intCast(cmds_len));
    defer gpa.free(cmds_buf);
    @memcpy(cmds_buf, golden_batch_bytes[48 .. 48 + @as(usize, @intCast(cmds_len))]);

    const payload_buf = try gpa.alignedAlloc(u8, .@"16", @intCast(payload_len));
    defer gpa.free(payload_buf);
    const pay_start: usize = @intCast(48 + cmds_aligned);
    @memcpy(payload_buf, golden_batch_bytes[pay_start .. pay_start + @as(usize, @intCast(payload_len))]);

    const batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = cmd_count,
        .cmds = cmds_buf.ptr,
        .cmds_len = cmds_len,
        .payload = payload_buf.ptr,
        .payload_len = payload_len,
        .sequence = sequence,
    };

    var rec = Recorder{};
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);
    try replayer.replay(&rec, &batch, &diag);

    // Op 1: SET_VERTICES
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_calls);
    try std.testing.expectEqual(@as(usize, 0), rec.last_verts_len);
    try std.testing.expectEqual(@as(usize, 0), rec.last_indices_len);

    // Op 2: NEW_IMAGE (RGBA8 & A8)
    try std.testing.expectEqual(@as(usize, 2), rec.new_image_calls);
    try std.testing.expectEqual(@as(u32, 1), rec.new_images[0].id);
    try std.testing.expectEqual(@as(u32, 8), rec.new_images[0].w);
    try std.testing.expectEqual(@as(u32, 4), rec.new_images[0].h);
    try std.testing.expectEqual(@as(u32, 16), rec.new_images[0].iw);
    try std.testing.expectEqual(@as(u32, 16), rec.new_images[0].ih);
    try std.testing.expectEqual(abi.PixelFormat.rgba8, rec.new_images[0].fmt);

    try std.testing.expectEqual(@as(u32, 2), rec.new_images[1].id);
    try std.testing.expectEqual(@as(u32, 4), rec.new_images[1].w);
    try std.testing.expectEqual(@as(u32, 4), rec.new_images[1].h);
    try std.testing.expectEqual(abi.PixelFormat.a8, rec.new_images[1].fmt);

    // Op 3: NEW_SCREEN_IMAGE
    try std.testing.expectEqual(@as(usize, 1), rec.new_screen_image_calls);
    try std.testing.expectEqual(@as(u32, 3), rec.last_screen_img.id);
    try std.testing.expectEqual(@as(u32, 10), rec.last_screen_img.surface_id);
    try std.testing.expectEqual(@as(u32, 640), rec.last_screen_img.w);
    try std.testing.expectEqual(@as(u32, 480), rec.last_screen_img.h);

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
    try std.testing.expectEqual(@as(u32, 10), rec.dmg0_surface);
    try std.testing.expectEqual(@as(usize, 2), rec.dmg0_count);
    try std.testing.expect(rec.dmg0_r0.eql(.{ .x0 = 10, .y0 = 20, .x1 = 110, .y1 = 120 }));
    try std.testing.expect(rec.dmg0_r1.eql(.{ .x0 = 200, .y0 = 50, .x1 = 300, .y1 = 150 }));
    try std.testing.expectEqual(@as(u32, 10), rec.dmg1_surface);
    try std.testing.expect(rec.dmg1_is_null);

    // Op 8: DRAW_TRIANGLES
    try std.testing.expectEqual(@as(usize, 1), rec.draw_calls);
    try std.testing.expectEqual(@as(u32, 3), rec.dc_dst);
    try std.testing.expectEqual(@as(u32, 7), rec.dc_shader);
    try std.testing.expectEqual([4]u32{ 1, 2, 0, 0 }, rec.dc_srcs);
    try std.testing.expectEqual(@as(u32, 6), rec.dc_index_offset);
    try std.testing.expect(rec.dc_blend.eql(.{ .src_rgb = 1, .src_a = 1, .dst_rgb = 5, .dst_a = 5, .op_rgb = 0, .op_a = 0 }));
    try std.testing.expectEqual(@as(u64, 101), rec.dc_internal_version);
    try std.testing.expectEqual(@as(u64, 202), rec.dc_user_version);
    try std.testing.expectEqual(@as(u32, 0x1000_0000), rec.dc_internal_0);
    try std.testing.expectEqual(@as(u32, 0x1000_0000 + 71), rec.dc_internal_71);
    try std.testing.expectEqual(@as(usize, 4), rec.dc_user_len);
    try std.testing.expectEqual(@as(u32, 0xDEAD_0001), rec.dc_user_0);
    try std.testing.expectEqual(@as(u32, 0xDEAD_0004), rec.dc_user_3);
    try std.testing.expectEqual(@as(usize, 2), rec.dc_region_count);
    try std.testing.expect(rec.dc_r0.rect.eql(.{ .x0 = 0, .y0 = 0, .x1 = 320, .y1 = 240 }));
    try std.testing.expectEqual(@as(u32, 6), rec.dc_r0.index_count);
    try std.testing.expect(rec.dc_r1.rect.eql(.{ .x0 = 320, .y0 = 240, .x1 = 640, .y1 = 480 }));
    try std.testing.expectEqual(@as(u32, 12), rec.dc_r1.index_count);

    // Ops 4, 5, 6: DISPOSE_*
    try std.testing.expectEqual(@as(u32, 2), rec.dispose_image_id);
    try std.testing.expectEqual(@as(u32, 7), rec.dispose_shader_id);
    try std.testing.expectEqual(@as(u32, 10), rec.dispose_surface_id);
}

test "replayer validates malformed batches" {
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
    try std.testing.expectError(error.MalformedBatch, replayer.replay(&rec, &bad_batch, &diag));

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
    try std.testing.expectError(error.MalformedBatch, replayer.replay(&rec, &bad_batch, &diag));

    // Unknown opcode
    var unk_cmd: abi.CmdDisposeImage align(8) = .{
        .hdr = .{ .op = 99, .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdDisposeImage) },
        .id = 1,
        .reserved = 0,
    };
    const unk_bytes: [*]const u8 = @ptrCast(&unk_cmd);
    bad_batch = .{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = unk_bytes,
        .cmds_len = @sizeOf(abi.CmdDisposeImage),
        .payload = null,
        .payload_len = 0,
        .sequence = 2,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(&rec, &bad_batch, &diag));
    try std.testing.expect(std.mem.indexOf(u8, diag.slice(), "op #0 (UNKNOWN) at byte 0") != null);

    // cmd_count mismatch
    var ok_cmd: abi.CmdDisposeImage align(8) = .{
        .hdr = .{ .op = @backingInt(abi.Op.dispose_image), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdDisposeImage) },
        .id = 5,
        .reserved = 0,
    };
    const ok_bytes: [*]const u8 = @ptrCast(&ok_cmd);
    bad_batch = .{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 2,
        .cmds = ok_bytes,
        .cmds_len = @sizeOf(abi.CmdDisposeImage),
        .payload = null,
        .payload_len = 0,
        .sequence = 3,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(&rec, &bad_batch, &diag));
    try std.testing.expect(std.mem.indexOf(u8, diag.slice(), "batch cmd_count mismatch") != null);
}

test "replayer SET_VERTICES non-empty slices and full C API roundtrip" {
    const verts = [_]f32{ 0, 0, 1, 0, 0, 1 };
    const indices = [_]u32{ 0, 1, 2 };
    var cmd: abi.CmdSetVertices align(8) = .{
        .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
        .vertices = &verts,
        .indices = &indices,
        .vertex_float_count = verts.len,
        .index_count = indices.len,
    };
    const batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = @ptrCast(&cmd),
        .cmds_len = @sizeOf(abi.CmdSetVertices),
        .payload = null,
        .payload_len = 0,
        .sequence = 1,
    };

    var rec = Recorder{};
    var diag = Diag.none();
    try replayer.replay(&rec, &batch, &diag);
    try std.testing.expectEqual(@as(usize, 1), rec.set_vertices_calls);
    try std.testing.expectEqual(@as(usize, 6), rec.last_verts_len);
    try std.testing.expectEqual(@as(usize, 3), rec.last_indices_len);
}

test "replayer validates writePixels row_pitch_align and draw src != dst" {
    var rec = Recorder{};
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);

    // Non-power-of-two hdr.aux in OP_WRITE_PIXELS must fail with MalformedBatch.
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
    var batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = @ptrCast(&bad_wp),
        .cmds_len = @sizeOf(WriteRec),
        .payload = &payload,
        .payload_len = payload.len,
        .sequence = 10,
    };
    try std.testing.expectError(error.MalformedBatch, replayer.replay(&rec, &batch, &diag));
    try std.testing.expect(std.mem.indexOf(u8, diag.slice(), "row_pitch_align must be 0 or a power of 2") != null);

    // Power-of-two hdr.aux=256 is accepted and forwarded to backend.writePixels.
    bad_wp.cmd.hdr.aux = 256;
    try replayer.replay(&rec, &batch, &diag);
    try std.testing.expectEqual(@as(u32, 256), rec.wp_row_pitch_align);

    // OP_DRAW_TRIANGLES with src == dst must be rejected with InvalidArgument.
    const DrawRec = extern struct {
        cmd: abi.CmdDrawTriangles,
        reg: abi.DrawRegion,
    };
    var uniforms: [abi.internal_uniform_dwords]u32 align(16) = @splat(0);
    var bad_draw: DrawRec align(8) = .{
        .cmd = .{
            .hdr = .{ .op = @backingInt(abi.Op.draw_triangles), .flags = 0, .aux = 0, .size = @sizeOf(DrawRec) },
            .dst_id = 5,
            .shader_id = 7,
            .src_ids = .{ 1, 5, 0, 0 },
            .index_offset = 0,
            .region_count = 1,
            .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 },
            .reserved0 = 0,
            .internal_version = 1,
            .user_version = 0,
            .internal_offset = 0,
            .user_offset = 0,
            .user_dwords = 0,
            .reserved1 = 0,
        },
        .reg = .{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        },
    };
    const draw_batch = abi.Batch{
        .struct_size = @sizeOf(abi.Batch),
        .cmd_count = 1,
        .cmds = @ptrCast(&bad_draw),
        .cmds_len = @sizeOf(DrawRec),
        .payload = std.mem.sliceAsBytes(&uniforms).ptr,
        .payload_len = @sizeOf(@TypeOf(uniforms)),
        .sequence = 11,
    };
    try std.testing.expectError(error.InvalidArgument, replayer.replay(&rec, &draw_batch, &diag));
}

// =============================================================================
// Wave 0: Valid batch builder, deterministic mutation suite, and fuzz harness
// =============================================================================

const GoldenParts = struct {
    cmd_count: u32,
    cmds: []const u8,
    payload: []const u8,
    sequence: u64,
};

fn parseGoldenBatch() GoldenParts {
    const cmd_count = std.mem.readInt(u32, golden_batch_bytes[8..12], .little);
    const cmds_len: usize = @intCast(std.mem.readInt(u64, golden_batch_bytes[16..24], .little));
    const payload_len: usize = @intCast(std.mem.readInt(u64, golden_batch_bytes[24..32], .little));
    const sequence = std.mem.readInt(u64, golden_batch_bytes[32..40], .little);
    const cmds_aligned = (cmds_len + 15) & ~@as(usize, 15);
    const pay_start = 48 + cmds_aligned;
    return .{
        .cmd_count = cmd_count,
        .cmds = golden_batch_bytes[48 .. 48 + cmds_len],
        .payload = golden_batch_bytes[pay_start .. pay_start + payload_len],
        .sequence = sequence,
    };
}

/// Zero-allocation backend for raw arbitrary-byte replayer fuzzing.
/// Validates that the replayer never panics, traps on alignment, or invokes UB.
const NoopBackend = struct {
    ops_seen: usize = 0,

    pub fn setVertices(self: *NoopBackend, vertices: []const f32, indices: []const u32, diag: *Diag) Error!void {
        _ = diag;
        // Touch first/last elements to prove no forged non-null aligned pointers ever reach backends.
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

    pub fn newImage(
        self: *NoopBackend,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        diag: *Diag,
    ) Error!void {
        _ = id;
        _ = w;
        _ = h;
        _ = iw;
        _ = ih;
        _ = fmt;
        _ = diag;
        self.ops_seen += 1;
    }

    pub fn newScreenImage(self: *NoopBackend, id: u32, surface_id: u32, w: u32, h: u32, diag: *Diag) Error!void {
        _ = id;
        _ = surface_id;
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

    pub fn disposeSurface(self: *NoopBackend, id: u32) Error!void {
        _ = id;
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
        // Touch the validated bounds to verify replayer never passes out-of-range slices.
        for (regions) |r| {
            const start: usize = r.payload_offset;
            const end: usize = start + r.payload_len;
            std.debug.assert(end <= payload.len);
        }
        self.ops_seen += 1;
    }

    pub fn drawTriangles(self: *NoopBackend, dc: *const replayer.DrawCall, diag: *Diag) Error!void {
        _ = diag;
        // Touch first/last dwords of internal and user uniforms to verify alignment & bounds.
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

    pub fn setDamage(self: *NoopBackend, surface_id: u32, rects: ?[]align(4) const abi.Rect) Error!void {
        _ = surface_id;
        if (rects) |rs| {
            for (rs) |r| std.mem.doNotOptimizeAway(r.x0);
        }
        self.ops_seen += 1;
    }
};

/// Dynamic 16-byte aligned batch builder for constructing valid and mutated test batches.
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
            .vertices = if (verts.len == 0) null else verts.ptr,
            .indices = if (indices.len == 0) null else indices.ptr,
            .vertex_float_count = @intCast(verts.len),
            .index_count = @intCast(indices.len),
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
        try self.appendStruct(abi.CmdNewImage{
            .hdr = .{
                .op = @backingInt(abi.Op.new_image),
                .flags = 0,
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

    fn appendNewScreenImage(self: *BatchBuilder, id: u32, surface_id: u32, w: u32, h: u32) !void {
        try self.appendStruct(abi.CmdNewScreenImage{
            .hdr = .{
                .op = @backingInt(abi.Op.new_screen_image),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdNewScreenImage),
            },
            .id = id,
            .surface_id = surface_id,
            .width = w,
            .height = h,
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

    fn appendSetDamage(self: *BatchBuilder, surface_id: u32, rects: ?[]const abi.Rect) !void {
        if (rects) |rs| {
            try self.appendStruct(abi.CmdSetDamage{
                .hdr = .{
                    .op = @backingInt(abi.Op.set_damage),
                    .flags = 0,
                    .aux = 0,
                    .size = @intCast(@sizeOf(abi.CmdSetDamage) + rs.len * @sizeOf(abi.Rect)),
                },
                .surface_id = surface_id,
                .count = @intCast(rs.len),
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
                .surface_id = surface_id,
                .count = abi.damage_full,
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

    fn appendDisposeSurface(self: *BatchBuilder, id: u32) !void {
        try self.appendStruct(abi.CmdDisposeSurface{
            .hdr = .{
                .op = @backingInt(abi.Op.dispose_surface),
                .flags = 0,
                .aux = 0,
                .size = @sizeOf(abi.CmdDisposeSurface),
            },
            .surface_id = id,
            .reserved = 0,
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

    fn createSurface(self: *NullDeviceFixture, id: u32) abi.Status {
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
        var caps: abi.SurfaceCaps = undefined;
        return ggfx.ggfx_surface_create(self.dev, id, &desc, &caps, &self.err_buf, self.err_buf.len);
    }

    fn createShader(self: *NullDeviceFixture, id: u32) abi.Status {
        const vs = "vs";
        const fs = "fs";
        const desc = abi.ShaderDesc{
            .struct_size = @sizeOf(abi.ShaderDesc),
            .format = @backingInt(abi.ShaderFormat.spirv),
            .texture_count = 2,
            .user_uniform_dwords = 4,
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
        try std.testing.expectEqual(abi.Status.err_malformed_batch, self.submit(batch, .intermediate));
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

/// Normalizes reachable `OP_SET_VERTICES` records in a mutated command stream so
/// arbitrary non-null 4-byte-aligned addresses never reach backend memory reads, while
/// preserving zero-count, null+non-zero-count, and unaligned pointer validation cases.
fn sanitizeSetVertices(cmds: []u8, safe_verts: []const f32, safe_indices: []const u32) void {
    if (cmds.len == 0 or cmds.len % 8 != 0) return;
    var offset: usize = 0;
    while (offset < cmds.len) {
        const remaining = cmds.len - offset;
        if (remaining < @sizeOf(abi.CmdHeader)) return;
        const op = cmds[offset];
        const size = std.mem.readInt(u32, cmds[offset + 4 ..][0..4], .little);
        if (size < @sizeOf(abi.CmdHeader) or size % 8 != 0 or size > remaining) return;
        if (op == @backingInt(abi.Op.set_vertices) and size == @sizeOf(abi.CmdSetVertices)) {
            const v_addr_off = offset + @offsetOf(abi.CmdSetVertices, "vertices");
            const i_addr_off = offset + @offsetOf(abi.CmdSetVertices, "indices");
            const v_cnt_off = offset + @offsetOf(abi.CmdSetVertices, "vertex_float_count");
            const i_cnt_off = offset + @offsetOf(abi.CmdSetVertices, "index_count");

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
        .reserved1 = 0,
    };
}

test "deterministic mutation: golden batch truncation and pointer/alignment violations" {
    const gpa = std.testing.allocator;
    const parts = parseGoldenBatch();

    const cmds_buf = try gpa.alignedAlloc(u8, .@"16", parts.cmds.len);
    defer gpa.free(cmds_buf);
    @memcpy(cmds_buf, parts.cmds);

    const payload_buf = try gpa.alignedAlloc(u8, .@"16", parts.payload.len);
    defer gpa.free(payload_buf);
    @memcpy(payload_buf, parts.payload);

    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();
    try std.testing.expectEqual(abi.Status.ok, fix.createSurface(10));
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));

    // Truncate cmds at every possible byte length in 1..cmds.len-1.
    for (1..cmds_buf.len) |trunc_len| {
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = parts.cmd_count,
            .cmds = cmds_buf.ptr,
            .cmds_len = trunc_len,
            .payload = payload_buf.ptr,
            .payload_len = payload_buf.len,
            .sequence = trunc_len,
        };
        var noop = NoopBackend{};
        var err_buf: [256]u8 = undefined;
        var diag = Diag.init(&err_buf, err_buf.len);
        try std.testing.expectError(error.MalformedBatch, replayer.replay(&noop, &batch, &diag));
        try std.testing.expect(diag.slice().len > 0);
    }

    // Truncate payload across boundaries and verify MalformedBatch both directly and via C ABI.
    const pay_cuts = [_]usize{ 0, 1, 7, 16, 32, parts.payload.len - 16, parts.payload.len - 1 };
    for (pay_cuts) |cut| {
        const batch = abi.Batch{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = parts.cmd_count,
            .cmds = cmds_buf.ptr,
            .cmds_len = cmds_buf.len,
            .payload = if (cut == 0) null else payload_buf.ptr,
            .payload_len = cut,
            .sequence = 100 + cut,
        };
        var noop = NoopBackend{};
        var diag = Diag.none();
        try std.testing.expectError(error.MalformedBatch, replayer.replay(&noop, &batch, &diag));

        // Submit through C ABI on a fresh device so earlier valid NEW_IMAGE ops don't linger across cases.
        var cfix = try NullDeviceFixture.create();
        errdefer cfix.cleanupOnErr();
        try std.testing.expectEqual(abi.Status.ok, cfix.createSurface(10));
        try std.testing.expectEqual(abi.Status.ok, cfix.createShader(7));
        const st = cfix.submit(&batch, .intermediate);
        try std.testing.expectEqual(abi.Status.err_malformed_batch, st);
        try cfix.expectStillAlive();
        try cfix.destroyExpectClean();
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
        // Null cmds with non-zero cmds_len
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
        // Null payload with non-zero payload_len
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
        // Unaligned payload pointer (+8 fails 16-byte alignment requirement)
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 0,
                .cmds = null,
                .cmds_len = 0,
                .payload = payload_buf[8..].ptr,
                .payload_len = 16,
                .sequence = 3,
            },
            .diag_substr = "batch payload pointer is not 16-byte aligned",
        },
        // Unaligned cmds pointer (+4 fails 8-byte alignment requirement)
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 1,
                .cmds = cmds_buf[4..].ptr,
                .cmds_len = 16,
                .payload = null,
                .payload_len = 0,
                .sequence = 4,
            },
            .diag_substr = "batch cmds pointer is not 8-byte aligned",
        },
        // cmds_len not a multiple of 8
        .{
            .batch = .{
                .struct_size = @sizeOf(abi.Batch),
                .cmd_count = 1,
                .cmds = cmds_buf.ptr,
                .cmds_len = 12,
                .payload = null,
                .payload_len = 0,
                .sequence = 5,
            },
            .diag_substr = "is not a multiple of 8",
        },
        // Non-zero cmd_count with empty cmds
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
        // Zero cmd_count with non-empty valid cmds (single no-op dispose reaches cmd_count check)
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

    // Unaligned and too-small/too-large hdr.size values.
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

    // Wrong exact sizes for every fixed-size opcode (padded with 8 extra trailing bytes so hdr.size <= remaining).
    var padded: [64]u8 align(16) = @splat(0);
    const fixed_ops = [_]abi.Op{
        .set_vertices,
        .new_image,
        .new_screen_image,
        .dispose_image,
        .dispose_shader,
        .dispose_surface,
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

    // SET_DAMAGE with DAMAGE_FULL must have size == 16 (extra trailing rect bytes must fail).
    {
        const BadFullDamage = extern struct {
            cmd: abi.CmdSetDamage,
            extra: abi.Rect,
        };
        var dmg: BadFullDamage align(8) = .{
            .cmd = .{
                .hdr = .{ .op = @backingInt(abi.Op.set_damage), .flags = 0, .aux = 0, .size = @sizeOf(BadFullDamage) },
                .surface_id = 1,
                .count = abi.damage_full,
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
        try fix.expectSubmitMalformed(&batch, "SET_DAMAGE with DAMAGE_FULL must have size 16");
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

    // cmd_count mismatch (both under-reported and over-reported) on a multi-command batch.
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
    // Note: unaligned pointers are written into raw bytes (as an FFI caller would) to avoid
    // Zig's debug-mode @ptrFromInt alignment check on the test side; only real stack slices,
    // null, or unaligned addresses are used so backend memory reads never see forged addresses.
    {
        const RawSetVertices = extern struct {
            hdr: abi.CmdHeader,
            vertices_addr: usize,
            indices_addr: usize,
            vertex_float_count: u32,
            index_count: u32,
        };
        comptime std.debug.assert(@sizeOf(RawSetVertices) == @sizeOf(abi.CmdSetVertices));

        var unaligned_bytes: [16]u8 align(16) = @splat(0);
        const real_verts = [_]f32{ 0, 0, 1, 1 };
        const bad_verts = [_]struct { cmd: RawSetVertices, diag_substr: []const u8 }{
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertices_addr = 0,
                    .indices_addr = 0,
                    .vertex_float_count = 4,
                    .index_count = 0,
                },
                .diag_substr = "null vertices pointer",
            },
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertices_addr = @intFromPtr(&real_verts),
                    .indices_addr = 0,
                    .vertex_float_count = real_verts.len,
                    .index_count = 3,
                },
                .diag_substr = "null indices pointer",
            },
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertices_addr = @intFromPtr(&unaligned_bytes) + 1,
                    .indices_addr = 0,
                    .vertex_float_count = 1,
                    .index_count = 0,
                },
                .diag_substr = "unaligned vertices pointer",
            },
            .{
                .cmd = .{
                    .hdr = .{ .op = @backingInt(abi.Op.set_vertices), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetVertices) },
                    .vertices_addr = @intFromPtr(&real_verts),
                    .indices_addr = @intFromPtr(&unaligned_bytes) + 2,
                    .vertex_float_count = real_verts.len,
                    .index_count = 1,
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
    try std.testing.expectEqual(abi.Status.ok, fix.createSurface(1));
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(1));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();
    try bb.appendNewImage(1, 4, 4, 16, 16, .rgba8);
    const setup_batch = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&setup_batch, .intermediate));

    var payload: [512]u8 align(16) = @splat(0x33);

    // 1. WRITE_PIXELS: payload_offset + payload_len wraps u32 (0xFFFF_FFF0 + 0x20 == 0x10 in u32).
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
        // internal_offset + 288 wraps u32 to 0x110 (which is < payload.len = 512!)
        .{ .int_off = 0xFFFF_FFF0, .int_ver = 1, .usr_off = 0, .usr_dwords = 0, .usr_ver = 0, .diag_substr = "internal uniform block out of payload bounds" },
        // internal_offset unaligned
        .{ .int_off = 4, .int_ver = 1, .usr_off = 0, .usr_dwords = 0, .usr_ver = 0, .diag_substr = "internal_offset not 16-byte aligned" },
        // internal_version == 0
        .{ .int_off = 0, .int_ver = 0, .usr_off = 0, .usr_dwords = 0, .usr_ver = 0, .diag_substr = "internal_version must not be 0" },
        // user_offset + user_dwords*4 wraps u32 to 0x30 (< payload.len!)
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0xFFFF_FFF0, .usr_dwords = 16, .usr_ver = 1, .diag_substr = "user uniform block out of payload bounds" },
        // user_offset + max_user_uniform_dwords*4 wraps u32 to 0
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0xFFFF_0000, .usr_dwords = abi.max_user_uniform_dwords, .usr_ver = 1, .diag_substr = "user uniform block out of payload bounds" },
        // user_dwords exceeds max_user_uniform_dwords
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0, .usr_dwords = abi.max_user_uniform_dwords + 1, .usr_ver = 1, .diag_substr = "user_dwords exceeds limit" },
        // user_dwords > 0 with user_version == 0
        .{ .int_off = 0, .int_ver = 1, .usr_off = 0, .usr_dwords = 4, .usr_ver = 0, .diag_substr = "user_version must not be 0" },
        // user_offset unaligned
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

    // 3. Variable-length record count multiplication overflow (if computed in u32 instead of u64,
    //    count * sizeof(Elem) would wrap back to 0 and falsely match hdr.size == @sizeOf(Cmd)!).
    {
        // 0x1000_0000 * 16 == 0 mod 2^32
        var dmg: abi.CmdSetDamage align(8) = .{
            .hdr = .{ .op = @backingInt(abi.Op.set_damage), .flags = 0, .aux = 0, .size = @sizeOf(abi.CmdSetDamage) },
            .surface_id = 1,
            .count = 0x1000_0000,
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

        // 0x2000_0000 * 24 == 0 mod 2^32 (WritePixels)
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

        // 0x2000_0000 * 24 == 0 mod 2^32 (DrawTriangles)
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
    try std.testing.expectEqual(abi.Status.ok, fix.createSurface(10));
    try std.testing.expectEqual(abi.Status.ok, fix.createShader(7));

    // Duplicate surface & shader creation fail with DuplicateHandle; id==0 fails with InvalidArgument.
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.createSurface(10));
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.createShader(7));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.createSurface(0));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.createShader(0));

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();

    // Create image 1 (8x8, internal 16x16) and screen image 2 (surface 10).
    try bb.appendNewImage(1, 8, 8, 16, 16, .rgba8);
    try bb.appendNewScreenImage(2, 10, 32, 32);
    var b = bb.asBatch(1);
    try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));

    // Duplicate handle creation via batch commands.
    bb.reset();
    try bb.appendNewImage(1, 4, 4, 4, 4, .rgba8);
    b = bb.asBatch(2);
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.submit(&b, .intermediate));

    bb.reset();
    try bb.appendNewScreenImage(2, 10, 32, 32);
    b = bb.asBatch(3);
    try std.testing.expectEqual(abi.Status.err_duplicate_handle, fix.submit(&b, .intermediate));

    // Zero handle creation fails with InvalidArgument.
    bb.reset();
    try bb.appendNewImage(0, 4, 4, 4, 4, .rgba8);
    b = bb.asBatch(4);
    try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));

    // Unregistered handle references.
    bb.reset();
    try bb.appendNewScreenImage(50, 999, 16, 16);
    b = bb.asBatch(5);
    try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b, .intermediate));

    bb.reset();
    try bb.appendSetDamage(999, null);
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
        .{ .x0 = 4, .y0 = 0, .x1 = 2, .y1 = 2 }, // inverted X
        .{ .x0 = 0, .y0 = 5, .x1 = 2, .y1 = 1 }, // inverted Y
        .{ .x0 = 0, .y0 = 0, .x1 = 17, .y1 = 1 }, // exceeds internal_width=16
        .{ .x0 = 0, .y0 = 0, .x1 = 1, .y1 = 17 }, // exceeds internal_height=16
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
            ggfx.ggfx_read_pixels(fix.dev, null, 1, &rreg, 1, &fix.err_buf, fix.err_buf.len),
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
        ggfx.ggfx_read_pixels(fix.dev, null, 999, &ok_rreg, 1, &fix.err_buf, fix.err_buf.len),
    );
    try std.testing.expectEqual(
        abi.Status.err_invalid_argument,
        ggfx.ggfx_read_pixels(fix.dev, null, 2, &ok_rreg, 1, &fix.err_buf, fix.err_buf.len),
    );

    // Indexed draw without prior SetVertices must fail with InvalidArgument.
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const verts = [_]f32{ 0, 0, 1, 0, 0, 1, 1, 1 };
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

        // Valid SetVertices in intermediate batch persists to next intermediate draw,
        // including inverted/negative scissor rects (safely clipped/skipped) and unknown handle checks.
        bb.reset();
        try bb.appendSetVertices(&verts, &indices);
        b = bb.asBatch(42);
        try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .intermediate));

        bb.reset();
        const ioff3 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendDrawTriangles(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff3), &.{
            .{ .rect = .{ .x0 = -10, .y0 = -10, .x1 = -1, .y1 = -1 }, .index_count = 6, .reserved = 0 },
            .{ .rect = .{ .x0 = 8, .y0 = 8, .x1 = 2, .y1 = 2 }, .index_count = 6, .reserved = 0 },
            .{ .rect = .{ .x0 = std.math.minInt(i32), .y0 = std.math.minInt(i32), .x1 = std.math.maxInt(i32), .y1 = std.math.maxInt(i32) }, .index_count = 6, .reserved = 0 },
        });
        b = bb.asBatch(43);
        try std.testing.expectEqual(abi.Status.ok, fix.submit(&b, .end_frame));

        // end_frame resets vertices_valid, so another indexed draw without SetVertices fails.
        bb.reset();
        const ioff4 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendDrawTriangles(defaultDrawCmd(1, 7, .{ 0, 0, 0, 0 }, ioff4), &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        }});
        b = bb.asBatch(44);
        try std.testing.expectEqual(abi.Status.err_invalid_argument, fix.submit(&b, .intermediate));

        // Unknown dst / shader / src in DrawTriangles (with valid vertices active).
        const unknown_draws = [_]struct { dst: u32, shader: u32, srcs: [4]u32, want: abi.Status }{
            .{ .dst = 999, .shader = 7, .srcs = .{ 0, 0, 0, 0 }, .want = .err_unknown_handle },
            .{ .dst = 1, .shader = 999, .srcs = .{ 0, 0, 0, 0 }, .want = .err_unknown_handle },
            .{ .dst = 1, .shader = 7, .srcs = .{ 999, 0, 0, 0 }, .want = .err_unknown_handle },
            .{ .dst = 1, .shader = 7, .srcs = .{ 2, 0, 0, 0 }, .want = .err_unsupported }, // screen sampling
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

        // Valid prefix (creates image 3) + failing suffix (unknown handle draw) must abort cleanly
        // without latching device-lost and without leaking memory on device destroy.
        bb.reset();
        const ioff6 = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
        try bb.appendNewImage(3, 4, 4, 8, 8, .a8);
        try bb.appendSetVertices(&verts, &indices);
        try bb.appendDrawTriangles(defaultDrawCmd(999, 7, .{ 0, 0, 0, 0 }, ioff6), &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 },
            .index_count = 6,
            .reserved = 0,
        }});
        b = bb.asBatch(60);
        try std.testing.expectEqual(abi.Status.err_unknown_handle, fix.submit(&b, .intermediate));
    }

    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "deterministic PRNG mutation campaign on golden seed leaves zero leaks" {
    const gpa = std.testing.allocator;
    const parts = parseGoldenBatch();

    var prng = std.Random.DefaultPrng.init(0x6675_7A7A_3230_3236);
    const rng = prng.random();

    const safe_verts = [_]f32{ 0, 0, 1, 0, 0, 1, 1, 1 };
    const safe_indices = [_]u32{ 0, 1, 2, 0, 2, 3 };

    const cmds_work = try gpa.alignedAlloc(u8, .@"16", parts.cmds.len);
    defer gpa.free(cmds_work);
    const cmds_dev = try gpa.alignedAlloc(u8, .@"16", parts.cmds.len);
    defer gpa.free(cmds_dev);
    const payload_work = try gpa.alignedAlloc(u8, .@"16", parts.payload.len);
    defer gpa.free(payload_work);

    for (0..256) |iter| {
        @memcpy(cmds_work, parts.cmds);
        @memcpy(payload_work, parts.payload);

        // Apply 1..4 random byte/field mutations to cmds and/or payload.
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
            rng.uintLessThan(u32, parts.cmd_count + 4)
        else
            parts.cmd_count;

        // Normalize reachable OP_SET_VERTICES pointers so no forged non-null aligned address
        // can be dereferenced while null/unaligned pointer error paths remain intact.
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

        // Raw decoder check on NoopBackend must never panic or trap.
        var noop = NoopBackend{};
        var vv = false;
        var err_buf: [256]u8 = undefined;
        var diag = Diag.init(&err_buf, err_buf.len);
        _ = replayer.replayWithState(&noop, &batch, &vv, &diag) catch {};

        // Submit through the real C ABI NullDeviceFixture and assert zero leaks on teardown.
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
        try std.testing.expectEqual(abi.Status.ok, fix.createSurface(10));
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
    const parts = parseGoldenBatch();
    const safe_verts = [_]f32{ 0, 0, 1, 0, 0, 1, 1, 1 };
    const safe_indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    var cmds_storage: [1024]u8 align(16) = @splat(0);
    var payload_storage: [1024]u8 align(16) = @splat(0);

    const use_golden_seed = smith.value(bool);
    var cmds_len: usize = 0;
    var payload_len: usize = 0;
    var cmd_count: u32 = 0;

    if (use_golden_seed) {
        cmds_len = @min(parts.cmds.len, cmds_storage.len);
        @memcpy(cmds_storage[0..cmds_len], parts.cmds[0..cmds_len]);
        payload_len = @min(parts.payload.len, payload_storage.len);
        @memcpy(payload_storage[0..payload_len], parts.payload[0..payload_len]);
        cmd_count = parts.cmd_count;

        // Mutate 0..6 bytes in cmds/payload and optionally tweak lengths/count.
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

    // Keep >90% of inputs validly aligned with valid struct_size and 8-byte-multiple cmds_len
    // so fuzzing concentrates inside the command decoding loop rather than early header rejects.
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
    var vv = smith.value(bool);
    var err_buf: [256]u8 = @splat(0);
    var diag = Diag.init(&err_buf, err_buf.len);
    _ = replayer.replayWithState(&noop, &batch, &vv, &diag) catch {};
}

fn fuzzStructuredDeviceOne(_: void, smith: *std.testing.Smith) anyerror!void {
    const gpa = std.testing.allocator;
    var fix = try NullDeviceFixture.create();
    errdefer fix.cleanupOnErr();

    // Optionally pre-create a small set of surfaces and shaders.
    if (smith.value(bool)) _ = fix.createSurface(1);
    if (smith.value(bool)) _ = fix.createSurface(2);
    if (smith.value(bool)) _ = fix.createShader(1);
    if (smith.value(bool)) _ = fix.createShader(2);

    var bb = BatchBuilder.init(gpa);
    defer bb.deinit();

    const verts = [_]f32{ 0, 0, 1, 0, 0, 1, 1, 1 };
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    const user_u = [_]u32{ 1, 2, 3, 4 };
    var pix_src: [256]u8 = @splat(0x7E);

    const num_batches = smith.valueRangeAtMost(u8, 1, 3);
    for (0..num_batches) |batch_idx| {
        bb.reset();
        const op_count = smith.valueRangeAtMost(u8, 0, 8);
        for (0..op_count) |_| {
            const kind = smith.valueRangeAtMost(u8, 0, 9);
            switch (kind) {
                0 => {
                    // SET_VERTICES (valid or empty)
                    if (smith.value(bool)) {
                        try bb.appendSetVertices(&verts, &indices);
                    } else {
                        try bb.appendSetVertices(&.{}, &.{});
                    }
                },
                1 => {
                    // NEW_IMAGE (bounded IDs and dims, plus out-of-range dims to hit InvalidArgument)
                    const id = smith.valueRangeAtMost(u32, 0, 8);
                    const w: u32 = if (smith.value(bool)) smith.valueRangeAtMost(u32, 0, 16) else 20000;
                    const h: u32 = if (smith.value(bool)) smith.valueRangeAtMost(u32, 0, 16) else 20000;
                    const fmt: abi.PixelFormat = if (smith.value(bool)) .rgba8 else .a8;
                    try bb.appendNewImage(id, w, h, w, h, fmt);
                },
                2 => {
                    // NEW_SCREEN_IMAGE
                    const id = smith.valueRangeAtMost(u32, 0, 8);
                    const sid = smith.valueRangeAtMost(u32, 0, 3);
                    const w = smith.valueRangeAtMost(u32, 0, 32);
                    const h = smith.valueRangeAtMost(u32, 0, 32);
                    try bb.appendNewScreenImage(id, sid, w, h);
                },
                3 => {
                    // WRITE_PIXELS (valid, negative/inverted rect, or overflowing offset/len)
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
                        else => 300, // invalid non-power-of-two
                    };
                    try bb.appendWritePixels(id, pitch, &.{r});
                },
                4 => {
                    // DRAW_TRIANGLES
                    const ioff = try bb.appendPayload(std.mem.sliceAsBytes(&internal_u));
                    const uoff = try bb.appendPayload(std.mem.sliceAsBytes(&user_u));
                    var dcmd = defaultDrawCmd(
                        smith.valueRangeAtMost(u32, 0, 8),
                        smith.valueRangeAtMost(u32, 0, 3),
                        .{ smith.valueRangeAtMost(u32, 0, 8), 0, 0, 0 },
                        if (smith.value(bool)) ioff else 0xFFFF_FFF0,
                    );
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
                    // SET_DAMAGE
                    const sid = smith.valueRangeAtMost(u32, 0, 3);
                    if (smith.value(bool)) {
                        try bb.appendSetDamage(sid, null);
                    } else {
                        const rect = abi.Rect{
                            .x0 = smith.valueRangeAtMost(i32, -4, 16),
                            .y0 = smith.valueRangeAtMost(i32, -4, 16),
                            .x1 = smith.valueRangeAtMost(i32, -4, 24),
                            .y1 = smith.valueRangeAtMost(i32, -4, 24),
                        };
                        try bb.appendSetDamage(sid, &.{rect});
                    }
                },
                6 => try bb.appendDisposeImage(smith.valueRangeAtMost(u32, 0, 8)),
                7 => try bb.appendDisposeShader(smith.valueRangeAtMost(u32, 0, 3)),
                8 => try bb.appendDisposeSurface(smith.valueRangeAtMost(u32, 0, 3)),
                else => {
                    // Intentionally malformed header record: exclude OP_SET_VERTICES (1) so
                    // adjacent record bytes can never be reinterpreted as forged vertex/index
                    // host pointers.
                    var raw_op = smith.value(u8);
                    if (raw_op == @intFromEnum(abi.Op.set_vertices)) raw_op = 0;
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
            // Optional truncation or cmd_count mismatch mutation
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
        // None of the recoverable errors may latch device-lost.
        try std.testing.expect(st != abi.Status.err_device_lost);
        try std.testing.expect(st != abi.Status.err_leak_detected);
    }

    // Device must still be alive and destroy cleanly with zero leaks (GGFX_OK, never GGFX_ERR_LEAK_DETECTED).
    try fix.expectStillAlive();
    try fix.destroyExpectClean();
}

test "fuzz replayer raw decoder with golden seed" {
    try std.testing.fuzz({}, fuzzRawReplayerOne, .{
        .corpus = &.{
            golden_batch_bytes,
            "\x01\x00\x00\x00\x00\x00\x00\x00",
            "\x00\x00\x00\x00\x00\x00\x00\x00\x10\x00\x00\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10",
        },
    });
}

test "fuzz C ABI device submit lifecycle has zero leaks" {
    try std.testing.fuzz({}, fuzzStructuredDeviceOne, .{
        .corpus = &.{
            golden_batch_bytes,
            "\x01\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00",
        },
    });
}
