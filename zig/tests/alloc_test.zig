const std = @import("std");
const ggfx = @import("ggfx");
const alloc = ggfx.alloc;
const abi = ggfx.abi;
const errors = ggfx.errors;
const replayer = ggfx.replayer;
const null_backend = ggfx.null_backend;
const Diag = errors.Diag;

const golden_batch_bytes = @embedFile("golden/batch_v1.bin");

test "AllocatorState clean lifecycle reports ok" {
    var state: alloc.AllocatorState = .init;
    const gpa = state.allocator();

    const buf = try gpa.alloc(u8, 256);
    @memset(buf, 0xAB);
    gpa.free(buf);

    try std.testing.expectEqual(alloc.CheckResult.ok, state.deinit());
}

test "AllocatorState tracks active allocations in Debug/ReleaseSafe" {
    if (!alloc.uses_debug_allocator) return;

    var state: alloc.AllocatorState = .init;
    const gpa = state.allocator();

    // Large allocation is tracked in DebugAllocator.large_allocations until freed.
    const big = try gpa.alloc(u8, 64 * 1024);
    try std.testing.expectEqual(@as(usize, 1), state.inner.large_allocations.count());
    gpa.free(big);
    try std.testing.expectEqual(@as(usize, 0), state.inner.large_allocations.count());

    try std.testing.expectEqual(alloc.CheckResult.ok, state.deinit());
}

test "C ABI device create/destroy lifecycle has zero leaks" {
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
    var dev: ?*ggfx.Device = null;
    var caps: abi.DriverCaps = undefined;
    var err_buf: [256]u8 = undefined;

    try std.testing.expectEqual(@as(u32, 2), ggfx.ggfx_abi_version());
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_device_create(&opts, &dev, &caps, &err_buf, err_buf.len),
    );
    try std.testing.expect(dev != null);
    try std.testing.expectEqual(@as(u32, @sizeOf(abi.DriverCaps)), caps.struct_size);

    var stats: abi.DebugStats = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_debug_stats(dev, &stats));
    try std.testing.expectEqual(@as(u64, 0), stats.live_images);

    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_device_destroy(dev, &err_buf, err_buf.len),
    );
}

test "C ABI device create rejects ABI mismatch" {
    const opts = abi.DeviceOptions{
        .struct_size = @sizeOf(abi.DeviceOptions),
        .abi_version = 999,
        .backend = @backingInt(abi.Backend.null),
        .color_space = 0,
        .flags = 0,
        .frames_in_flight = 2,
        .dx_feature_level = 0,
        .main_thread_mode = 0,
        .reserved = .{ 0, 0 },
    };
    var dev: ?*ggfx.Device = null;
    var caps: abi.DriverCaps = undefined;
    var err_buf: [256]u8 = undefined;

    try std.testing.expectEqual(
        abi.Status.err_abi_mismatch,
        ggfx.ggfx_device_create(&opts, &dev, &caps, &err_buf, err_buf.len),
    );
    try std.testing.expect(dev == null);
}

// =============================================================================
// Wave 0 (§4.2.2): Deterministic OOM fault injection across null backend + replayer
// =============================================================================

const FixedBatchBuf = struct {
    cmds: [2048]u8 align(16) = @splat(0),
    cmds_len: usize = 0,
    payload: [1024]u8 align(16) = @splat(0),
    payload_len: usize = 0,
    cmd_count: u32 = 0,

    fn appendStruct(self: *FixedBatchBuf, val: anytype) void {
        const bytes = std.mem.asBytes(&val);
        @memcpy(self.cmds[self.cmds_len .. self.cmds_len + bytes.len], bytes);
        self.cmds_len += bytes.len;
    }

    fn appendPayload(self: *FixedBatchBuf, bytes: []const u8) u32 {
        const aligned = (self.payload_len + 15) & ~@as(usize, 15);
        @memset(self.payload[self.payload_len..aligned], 0);
        self.payload_len = aligned;
        const off: u32 = @intCast(self.payload_len);
        @memcpy(self.payload[self.payload_len .. self.payload_len + bytes.len], bytes);
        self.payload_len += bytes.len;
        return off;
    }

    fn appendSetVertices(self: *FixedBatchBuf, verts: []const f32, indices: []const u32) void {
        self.appendStruct(abi.CmdSetVertices{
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
        self: *FixedBatchBuf,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
    ) void {
        self.appendStruct(abi.CmdNewImage{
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

    fn appendNewScreenImage(self: *FixedBatchBuf, id: u32, surface_id: u32, w: u32, h: u32) void {
        self.appendStruct(abi.CmdNewScreenImage{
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

    fn appendWritePixels(self: *FixedBatchBuf, image_id: u32, regions: []const abi.PixelsRegion) void {
        self.appendStruct(abi.CmdWritePixels{
            .hdr = .{
                .op = @backingInt(abi.Op.write_pixels),
                .flags = 0,
                .aux = 0,
                .size = @intCast(@sizeOf(abi.CmdWritePixels) + regions.len * @sizeOf(abi.PixelsRegion)),
            },
            .image_id = image_id,
            .count = @intCast(regions.len),
        });
        for (regions) |r| self.appendStruct(r);
        self.cmd_count += 1;
    }

    fn appendSetDamage(self: *FixedBatchBuf, surface_id: u32, rects: ?[]const abi.Rect) void {
        if (rects) |rs| {
            self.appendStruct(abi.CmdSetDamage{
                .hdr = .{
                    .op = @backingInt(abi.Op.set_damage),
                    .flags = 0,
                    .aux = 0,
                    .size = @intCast(@sizeOf(abi.CmdSetDamage) + rs.len * @sizeOf(abi.Rect)),
                },
                .surface_id = surface_id,
                .count = @intCast(rs.len),
            });
            for (rs) |r| self.appendStruct(r);
        } else {
            self.appendStruct(abi.CmdSetDamage{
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

    fn appendDrawTriangles(
        self: *FixedBatchBuf,
        dst_id: u32,
        shader_id: u32,
        src_ids: [4]u32,
        internal_off: u32,
        user_off: u32,
        user_dwords: u32,
        regions: []const abi.DrawRegion,
    ) void {
        self.appendStruct(abi.CmdDrawTriangles{
            .hdr = .{
                .op = @backingInt(abi.Op.draw_triangles),
                .flags = 0,
                .aux = 0,
                .size = @intCast(@sizeOf(abi.CmdDrawTriangles) + regions.len * @sizeOf(abi.DrawRegion)),
            },
            .dst_id = dst_id,
            .shader_id = shader_id,
            .src_ids = src_ids,
            .index_offset = 0,
            .region_count = @intCast(regions.len),
            .blend = .{ .src_rgb = 1, .src_a = 1, .dst_rgb = 5, .dst_a = 5, .op_rgb = 0, .op_a = 0 },
            .reserved0 = 0,
            .internal_version = 1,
            .user_version = if (user_dwords > 0) 1 else 0,
            .internal_offset = internal_off,
            .user_offset = user_off,
            .user_dwords = user_dwords,
            .reserved1 = 0,
        });
        for (regions) |r| self.appendStruct(r);
        self.cmd_count += 1;
    }

    fn appendDisposeImage(self: *FixedBatchBuf, id: u32) void {
        self.appendStruct(abi.CmdDisposeImage{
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

    fn appendDisposeShader(self: *FixedBatchBuf, id: u32) void {
        self.appendStruct(abi.CmdDisposeShader{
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

    fn appendDisposeSurface(self: *FixedBatchBuf, id: u32) void {
        self.appendStruct(abi.CmdDisposeSurface{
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

    fn asBatch(self: *const FixedBatchBuf, sequence: u64) abi.Batch {
        return .{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = self.cmd_count,
            .cmds = if (self.cmds_len == 0) null else &self.cmds,
            .cmds_len = self.cmds_len,
            .payload = if (self.payload_len == 0) null else &self.payload,
            .payload_len = self.payload_len,
            .sequence = sequence,
        };
    }
};

const LifecycleFixture = struct {
    verts: [8]f32 = .{ 0, 0, 1, 0, 0, 1, 1, 1 },
    indices: [6]u32 = .{ 0, 1, 2, 0, 2, 3 },
    expected_rgba: [16]u8 = undefined,
    b1: FixedBatchBuf = .{},
    b2: FixedBatchBuf = .{},

    fn init(self: *LifecycleFixture) void {
        for (&self.expected_rgba, 0..) |*b, i| b.* = @intCast(0x30 + i);
        const a8_pix = [_]u8{ 0xA1, 0xA2, 0xA3, 0xA4 };
        var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
        internal_u[56] = 0x3f80_0000;
        const user_u = [_]u32{ 11, 22, 33, 44 };

        // Batch 1: setVertices -> newImage (RGBA8 & A8) -> newScreenImage -> writePixels ->
        // setDamage (rects & full) -> drawTriangles -> present.
        self.b1 = .{};
        self.b1.appendSetVertices(&self.verts, &self.indices);
        self.b1.appendNewImage(1, 8, 8, 16, 16, .rgba8);
        self.b1.appendNewImage(5, 4, 4, 16, 16, .a8);
        self.b1.appendNewScreenImage(12, 8, 64, 64);

        const rgba_off = self.b1.appendPayload(&self.expected_rgba);
        const a8_off = self.b1.appendPayload(&a8_pix);
        self.b1.appendWritePixels(1, &.{.{
            .rect = .{ .x0 = 1, .y0 = 1, .x1 = 3, .y1 = 3 },
            .payload_offset = rgba_off,
            .payload_len = self.expected_rgba.len,
        }});
        self.b1.appendWritePixels(5, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
            .payload_offset = a8_off,
            .payload_len = a8_pix.len,
        }});

        self.b1.appendSetDamage(8, &.{.{ .x0 = 0, .y0 = 0, .x1 = 32, .y1 = 32 }});
        self.b1.appendSetDamage(8, null);

        const int_off = self.b1.appendPayload(std.mem.sliceAsBytes(&internal_u));
        const usr_off = self.b1.appendPayload(std.mem.sliceAsBytes(&user_u));
        self.b1.appendDrawTriangles(
            12,
            6,
            .{ 1, 5, 0, 0 },
            int_off,
            usr_off,
            user_u.len,
            &.{
                .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 32, .y1 = 32 }, .index_count = 6, .reserved = 0 },
                .{ .rect = .{ .x0 = 32, .y0 = 32, .x1 = 64, .y1 = 64 }, .index_count = 6, .reserved = 0 },
            },
        );

        // Batch 2: grow image handle table again with a higher ID -> writePixels -> dispose all.
        self.b2 = .{};
        self.b2.appendNewImage(24, 4, 4, 8, 8, .rgba8);
        const rgba2_off = self.b2.appendPayload(&self.expected_rgba);
        self.b2.appendWritePixels(24, &.{.{
            .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
            .payload_offset = rgba2_off,
            .payload_len = self.expected_rgba.len,
        }});
        self.b2.appendDisposeImage(1);
        self.b2.appendDisposeImage(5);
        self.b2.appendDisposeImage(12);
        self.b2.appendDisposeImage(24);
        self.b2.appendDisposeShader(1);
        self.b2.appendDisposeShader(6);
        self.b2.appendDisposeSurface(1);
        self.b2.appendDisposeSurface(8);
    }
};

fn runNullBackendReplayerLifecycle(gpa: std.mem.Allocator, fx: *const LifecycleFixture) anyerror!void {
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
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);

    const be = try null_backend.Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    // Create two surfaces and two shaders at spaced IDs to force HandleTable allocation & growth.
    const surf_desc = abi.SurfaceDesc{
        .struct_size = @sizeOf(abi.SurfaceDesc),
        .kind = @backingInt(abi.SurfaceKind.x11),
        .flags = 0,
        .reserved = 0,
        .handle1 = 1,
        .handle2 = 2,
        .width_hint = 64,
        .height_hint = 64,
    };
    var surf_caps: abi.SurfaceCaps = undefined;
    try be.createSurface(1, &surf_desc, &surf_caps, &diag);
    try be.createSurface(8, &surf_desc, &surf_caps, &diag);

    const vs = "vs";
    const fs = "fs";
    const shader_desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 2,
        .user_uniform_dwords = 4,
        .flags = abi.shader_fragment_reads_internal,
        .reserved = 0,
        .vertex = .{ .code = vs.ptr, .code_len = vs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = fs.ptr, .code_len = fs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    try be.createShader(1, &shader_desc, &diag);
    try be.createShader(6, &shader_desc, &diag);

    // Exercise initial shared upload arena allocation AND growth (reallocation while old buffer is live).
    var arena: abi.UploadArena = undefined;
    try be.acquireUploadArena(4096, &arena, &diag);
    try be.acquireUploadArena(300 * 1024, &arena, &diag);

    // Replay Batch 1 (create images/screen, writePixels, setDamage, drawTriangles, present).
    var vertices_valid = false;
    var submit_res: abi.SubmitResult = undefined;
    const batch1 = fx.b1.asBatch(1);
    try be.beginBatch(&diag);
    replayer.replayWithState(be, &batch1, &vertices_valid, &diag) catch |err| {
        _ = be.abortBatch();
        return err;
    };
    be.endBatch(.present, &submit_res, &diag) catch |err| {
        _ = be.abortBatch();
        return err;
    };
    vertices_valid = false;
    try std.testing.expectEqual(@as(u32, 1), submit_res.presented_surfaces);
    try std.testing.expectEqual(@as(u64, 1), submit_res.completed_frames);

    // Verify uploaded pixels via readPixels.
    var read_out: [16]u8 = @splat(0);
    const rr = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 1, .y0 = 1, .x1 = 3, .y1 = 3 },
        .dst = &read_out,
        .dst_len = read_out.len,
    }};
    try be.readPixels(1, &rr, &diag);
    try std.testing.expectEqualSlices(u8, &fx.expected_rgba, &read_out);

    // Replay Batch 2 (additional image creation/write + full disposal of every resource).
    const batch2 = fx.b2.asBatch(2);
    try be.beginBatch(&diag);
    replayer.replayWithState(be, &batch2, &vertices_valid, &diag) catch |err| {
        _ = be.abortBatch();
        return err;
    };
    be.endBatch(.end_frame, &submit_res, &diag) catch |err| {
        _ = be.abortBatch();
        return err;
    };

    var st: abi.DebugStats = undefined;
    be.stats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.live_images);
    try std.testing.expectEqual(@as(u64, 0), st.live_shaders);
    try std.testing.expectEqual(@as(u64, 0), st.live_surfaces);
    try std.testing.expectEqual(@as(u64, 2), st.draws);
}

test "null backend + replayer multi-command sequence has zero leaks under checkAllAllocationFailures" {
    var fx = LifecycleFixture{};
    fx.init();

    try std.testing.checkAllAllocationFailures(
        std.testing.allocator,
        runNullBackendReplayerLifecycle,
        .{&fx},
    );
}

const GoldenReplayFixture = struct {
    cmds: []align(16) const u8,
    payload: []align(16) const u8,
    batch: abi.Batch,
};

fn runGoldenReplayOom(gpa: std.mem.Allocator, fx: *const GoldenReplayFixture) anyerror!void {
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
    var err_buf: [256]u8 = undefined;
    var diag = Diag.init(&err_buf, err_buf.len);

    const be = try null_backend.Backend.init(gpa, &opts, &caps, &diag);
    defer be.deinit();

    const surf_desc = abi.SurfaceDesc{
        .struct_size = @sizeOf(abi.SurfaceDesc),
        .kind = @backingInt(abi.SurfaceKind.x11),
        .flags = 0,
        .reserved = 0,
        .handle1 = 1,
        .handle2 = 2,
        .width_hint = 640,
        .height_hint = 480,
    };
    var surf_caps: abi.SurfaceCaps = undefined;
    try be.createSurface(10, &surf_desc, &surf_caps, &diag);

    const vs = "vs";
    const fs = "fs";
    const shader_desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 2,
        .user_uniform_dwords = 4,
        .flags = abi.shader_fragment_reads_internal,
        .reserved = 0,
        .vertex = .{ .code = vs.ptr, .code_len = vs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = fs.ptr, .code_len = fs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    try be.createShader(7, &shader_desc, &diag);

    // Pre-bind active vertices so the golden batch's indexed DRAW_TRIANGLES executes end-to-end.
    const verts = [_]f32{ 0, 0, 1, 0, 0, 1, 1, 1 };
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };
    try be.beginBatch(&diag);
    try be.setVertices(&verts, &indices, &diag);
    replayer.replay(be, &fx.batch, &diag) catch |err| {
        _ = be.abortBatch();
        return err;
    };
    var res: abi.SubmitResult = undefined;
    try be.endBatch(.present, &res, &diag);
    try std.testing.expectEqual(@as(u64, 2), be.draws);
}

test "golden batch_v1.bin replay on null backend has zero leaks under checkAllAllocationFailures" {
    const gpa = std.testing.allocator;
    const cmd_count = std.mem.readInt(u32, golden_batch_bytes[8..12], .little);
    const cmds_len: usize = @intCast(std.mem.readInt(u64, golden_batch_bytes[16..24], .little));
    const payload_len: usize = @intCast(std.mem.readInt(u64, golden_batch_bytes[24..32], .little));
    const sequence = std.mem.readInt(u64, golden_batch_bytes[32..40], .little);
    const cmds_aligned = (cmds_len + 15) & ~@as(usize, 15);
    const pay_start = 48 + cmds_aligned;

    const cmds_buf = try gpa.alignedAlloc(u8, .@"16", cmds_len);
    defer gpa.free(cmds_buf);
    @memcpy(cmds_buf, golden_batch_bytes[48 .. 48 + cmds_len]);

    const payload_buf = try gpa.alignedAlloc(u8, .@"16", payload_len);
    defer gpa.free(payload_buf);
    @memcpy(payload_buf, golden_batch_bytes[pay_start .. pay_start + payload_len]);

    const fx = GoldenReplayFixture{
        .cmds = cmds_buf,
        .payload = payload_buf,
        .batch = .{
            .struct_size = @sizeOf(abi.Batch),
            .cmd_count = cmd_count,
            .cmds = cmds_buf.ptr,
            .cmds_len = cmds_len,
            .payload = payload_buf.ptr,
            .payload_len = payload_len,
            .sequence = sequence,
        },
    };

    try std.testing.checkAllAllocationFailures(
        std.testing.allocator,
        runGoldenReplayOom,
        .{&fx},
    );
}

test "null backend remains usable after recoverable mid-batch OOM and frees all memory" {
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

    var oom_points_tested: usize = 0;
    var fail_offset: usize = 0;
    while (true) : (fail_offset += 1) {
        var failing = std.testing.FailingAllocator.init(std.testing.allocator, .{});
        const gpa = failing.allocator();
        var caps: abi.DriverCaps = undefined;
        var diag = Diag.none();

        const be = try null_backend.Backend.init(gpa, &opts, &caps, &diag);
        errdefer be.deinit();

        // Create image 1 cleanly before arming OOM.
        try be.newImage(1, 4, 4, 8, 8, .rgba8, &diag);

        // Arm OOM at `fail_offset` allocations into newImage(20, ...) and disable in-place
        // resize/remap so HandleTable growth always hits alloc and both pixels + images.put
        // failure points are deterministically exercised.
        failing.fail_index = failing.alloc_index + fail_offset;
        failing.resize_fail_index = failing.resize_index;

        var bb = FixedBatchBuf{};
        bb.appendNewImage(20, 8, 8, 16, 16, .rgba8);
        const oom_batch = bb.asBatch(1);
        var vv = false;
        try be.beginBatch(&diag);
        const replay_res = replayer.replayWithState(be, &oom_batch, &vv, &diag);

        // Restore both alloc and resize failure indices before recovery and teardown.
        failing.fail_index = std.math.maxInt(usize);
        failing.resize_fail_index = std.math.maxInt(usize);

        if (replay_res) |_| {
            var res: abi.SubmitResult = undefined;
            try be.endBatch(.end_frame, &res, &diag);

            var dispose_bb = FixedBatchBuf{};
            dispose_bb.appendDisposeImage(1);
            dispose_bb.appendDisposeImage(20);
            const dispose_batch = dispose_bb.asBatch(2);
            try be.beginBatch(&diag);
            try replayer.replayWithState(be, &dispose_batch, &vv, &diag);
            try be.endBatch(.end_frame, &res, &diag);

            var st: abi.DebugStats = undefined;
            be.stats(&st);
            try std.testing.expectEqual(@as(u64, 0), st.live_images);

            be.deinit();
            try std.testing.expectEqual(failing.allocated_bytes, failing.freed_bytes);
            try std.testing.expectEqual(failing.allocations, failing.deallocations);
            break;
        } else |err| {
            try std.testing.expectEqual(error.OutOfMemory, err);
            oom_points_tested += 1;

            // Recoverable OOM during replay must NOT latch device-lost.
            try std.testing.expect(!be.abortBatch());
            try std.testing.expect(!be.isDeviceLost());

            // Existing live image 1 must remain intact and image 20 must not be registered.
            var st_mid: abi.DebugStats = undefined;
            be.stats(&st_mid);
            try std.testing.expectEqual(@as(u64, 1), st_mid.live_images);

            // Recovery: retry creating image 20 and dispose all live images cleanly.
            var retry_bb = FixedBatchBuf{};
            retry_bb.appendNewImage(20, 8, 8, 16, 16, .rgba8);
            retry_bb.appendDisposeImage(1);
            retry_bb.appendDisposeImage(20);
            const retry_batch = retry_bb.asBatch(2);
            var res: abi.SubmitResult = undefined;
            try be.beginBatch(&diag);
            try replayer.replayWithState(be, &retry_batch, &vv, &diag);
            try be.endBatch(.end_frame, &res, &diag);

            var st: abi.DebugStats = undefined;
            be.stats(&st);
            try std.testing.expectEqual(@as(u64, 0), st.live_images);

            be.deinit();
            try std.testing.expectEqual(failing.allocated_bytes, failing.freed_bytes);
            try std.testing.expectEqual(failing.allocations, failing.deallocations);
        }
    }

    // Both allocation sites inside newImage (pixels + images.put table growth) must be exercised.
    try std.testing.expect(oom_points_tested >= 2);
}
