const std = @import("std");
const ggfx = @import("ggfx");
const alloc = ggfx.alloc;
const abi = ggfx.abi;
const errors = ggfx.errors;
const handles = ggfx.handles;
const replayer = ggfx.replayer;
const null_backend = ggfx.null_backend;
const Diag = errors.Diag;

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

    try std.testing.expectEqual(@as(u32, 3), ggfx.ggfx_abi_version());
    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_device_create(&opts, &dev, &caps, &err_buf, err_buf.len),
    );
    try std.testing.expect(dev != null);
    try std.testing.expectEqual(@as(u32, @sizeOf(abi.DriverCaps)), caps.struct_size);
    try std.testing.expect((caps.flags & abi.cap_supports_3d) != 0);
    try std.testing.expectEqual(ggfx.upload_arena.max_size, caps.max_upload_arena_bytes);
    try std.testing.expectEqual(@as(u32, 16), caps.vertex_alignment);

    var stats: abi.DebugStats = undefined;
    try std.testing.expectEqual(abi.Status.ok, ggfx.ggfx_debug_stats(dev, &stats));
    try std.testing.expectEqual(@as(u64, 0), stats.live_images);

    // The null backend counts no GPU memory; a caller that knows a smaller struct is refused
    // before anything is written.
    var mem = std.mem.zeroInit(abi.MemoryStats, .{ .struct_size = @sizeOf(abi.MemoryStats) });
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx.ggfx_memory_stats(dev, &mem));
    mem.struct_size = @sizeOf(abi.MemoryStats) - 8;
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_memory_stats(dev, &mem));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_memory_stats(null, &mem));

    // The null backend shows no loops; loops of a size the driver does not know are refused.
    const loops = [_]abi.NativeLoop{std.mem.zeroes(abi.NativeLoop)};
    try std.testing.expectEqual(@as(u32, 0), ggfx.ggfx_surface_supports_loops(dev, 1));
    try std.testing.expectEqual(@as(u32, 0), ggfx.ggfx_surface_supports_loops(null, 1));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx.ggfx_surface_set_loops(dev, 1, &loops, 1, @sizeOf(abi.NativeLoop)));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx.ggfx_surface_set_loops(dev, 1, null, 0, @sizeOf(abi.NativeLoop)));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_loops(dev, 1, &loops, 1, @sizeOf(abi.NativeLoop) - 8));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_loops(dev, 1, null, 1, @sizeOf(abi.NativeLoop)));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_loops(null, 1, &loops, 1, @sizeOf(abi.NativeLoop)));

    const layers = [_]abi.MotionLayer{std.mem.zeroes(abi.MotionLayer)};
    const layer_size: u32 = @sizeOf(abi.MotionLayer);
    const track_size: u32 = @sizeOf(abi.MotionTrack);
    try std.testing.expectEqual(@as(u32, 0), ggfx.ggfx_surface_motion_caps(dev, 1));
    try std.testing.expectEqual(@as(u32, 0), ggfx.ggfx_surface_motion_caps(null, 1));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx.ggfx_surface_set_motion_layers(dev, 1, &layers, 1, layer_size, track_size, 0));
    try std.testing.expectEqual(abi.Status.err_unsupported, ggfx.ggfx_surface_set_motion_layers(dev, 1, null, 0, layer_size, track_size, abi.motion_commit_now));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_motion_layers(dev, 1, &layers, 1, layer_size - 8, track_size, 0));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_motion_layers(dev, 1, &layers, 1, layer_size, track_size + 8, 0));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_motion_layers(dev, 1, null, 1, layer_size, track_size, 0));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_motion_layers(dev, 1, &layers, 1, layer_size, track_size, 2));
    try std.testing.expectEqual(abi.Status.err_invalid_argument, ggfx.ggfx_surface_set_motion_layers(null, 1, &layers, 1, layer_size, track_size, 0));

    try std.testing.expectEqual(
        abi.Status.ok,
        ggfx.ggfx_device_trim(dev, &err_buf, err_buf.len),
    );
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
// Deterministic OOM fault injection across ABI v3 null backend + 2-phase replayer
// =============================================================================

const FixedBatchBuf = struct {
    cmds: [4096]u8 align(16) = @splat(0),
    cmds_len: usize = 0,
    payload: [2048]u8 align(16) = @splat(0),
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
        self: *FixedBatchBuf,
        arena_id: u32,
        v_offset: u32,
        v_floats: u32,
        i_offset: u32,
        i_count: u32,
    ) void {
        self.appendStruct(abi.CmdSetVertices{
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
        self: *FixedBatchBuf,
        id: u32,
        w: u32,
        h: u32,
        iw: u32,
        ih: u32,
        fmt: abi.PixelFormat,
        with_depth: bool,
    ) void {
        self.appendStruct(abi.CmdNewImage{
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

    fn appendNewScreenImage(self: *FixedBatchBuf, id: u32, surface_handle: u64, w: u32, h: u32) void {
        self.appendStruct(abi.CmdNewScreenImage{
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

    fn appendClearDepth(self: *FixedBatchBuf, image_id: u32, depth: f32, rect: abi.Rect) void {
        self.appendStruct(abi.CmdClearDepth{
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

    fn appendSetDamage(self: *FixedBatchBuf, surface_handle: u64, rects: ?[]const abi.Rect) void {
        if (rects) |rs| {
            self.appendStruct(abi.CmdSetDamage{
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
            for (rs) |r| self.appendStruct(r);
        } else {
            self.appendStruct(abi.CmdSetDamage{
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

    fn appendDrawTriangles(
        self: *FixedBatchBuf,
        dst_id: u32,
        shader_id: u32,
        src_ids: [4]u32,
        internal_off: u32,
        user_off: u32,
        user_dwords: u32,
        render_state: abi.RenderState,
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
            .render_state = render_state,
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

    fn appendDisposeSurface(self: *FixedBatchBuf, surface_handle: u64) void {
        self.appendStruct(abi.CmdDisposeSurface{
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

fn runNullBackendReplayerLifecycle(gpa: std.mem.Allocator) anyerror!void {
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

    // Create two surfaces and two shaders.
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
    const sh1 = try be.createSurface(&surf_desc, &surf_caps, &diag);
    const sh2 = try be.createSurface(&surf_desc, &surf_caps, &diag);

    const vs = "vs";
    const fs = "fs";
    const shader_desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 2,
        .user_uniform_dwords = 4,
        .flags = abi.shader_fragment_reads_internal | abi.shader_is_3d | abi.shader_vertex_reads_user,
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

    var expected_rgba: [16]u8 = undefined;
    for (&expected_rgba, 0..) |*b, i| b.* = @intCast(0x30 + i);
    const a8_pix = [_]u8{ 0xA1, 0xA2, 0xA3, 0xA4 };
    var internal_u: [abi.internal_uniform_dwords]u32 = @splat(0);
    internal_u[56] = 0x3f80_0000;
    const user_u = [_]u32{ 11, 22, 33, 44 };
    const verts: [4 * abi.vertex_floats]f32 = @splat(0);
    const indices = [_]u32{ 0, 1, 2, 0, 2, 3 };

    // Batch 1: exercises all ABI v3 ops 1..10 (including SHARED_ARENA vertices, depth image,
    // CLEAR_DEPTH, RenderState, 64-bit surface handles, present).
    var b1 = FixedBatchBuf{};
    b1.appendSetVertices(&verts, &indices);
    // Shared indices live in the arena, where Pass 1 checks them against the vertex count.
    const shared_i_off: u32 = verts.len * @sizeOf(f32);
    const arena_indices: [*]u32 = @ptrCast(@alignCast(arena.ptr.? + shared_i_off));
    @memcpy(arena_indices[0..indices.len], &indices);
    b1.appendSetVerticesShared(arena.arena_id, 0, verts.len, shared_i_off, indices.len);
    b1.appendNewImage(1, 8, 8, 16, 16, .rgba8, true);
    b1.appendNewImage(5, 4, 4, 16, 16, .a8, false);
    b1.appendNewScreenImage(12, sh2, 64, 64);
    b1.appendClearDepth(1, 0.75, .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 });

    const rgba_off = b1.appendPayload(&expected_rgba);
    const a8_off = b1.appendPayload(&a8_pix);
    b1.appendWritePixels(1, &.{.{
        .rect = .{ .x0 = 1, .y0 = 1, .x1 = 3, .y1 = 3 },
        .payload_offset = rgba_off,
        .payload_len = expected_rgba.len,
    }});
    b1.appendWritePixels(5, &.{.{
        .rect = .{ .x0 = 0, .y0 = 0, .x1 = 2, .y1 = 2 },
        .payload_offset = a8_off,
        .payload_len = a8_pix.len,
    }});

    b1.appendSetDamage(sh2, &.{.{ .x0 = 0, .y0 = 0, .x1 = 32, .y1 = 32 }});
    b1.appendSetDamage(sh2, null);

    const int_off = b1.appendPayload(std.mem.sliceAsBytes(&internal_u));
    const usr_off = b1.appendPayload(std.mem.sliceAsBytes(&user_u));
    b1.appendDrawTriangles(
        1,
        6,
        .{ 5, 0, 0, 0 },
        int_off,
        usr_off,
        user_u.len,
        .{ .depth_func = @backingInt(abi.DepthFunc.less), .depth_write = 1, .cull_mode = @backingInt(abi.CullMode.back) },
        &.{
            .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 8, .y1 = 8 }, .index_count = 6, .reserved = 0 },
        },
    );
    b1.appendDrawTriangles(
        12,
        6,
        .{ 1, 5, 0, 0 },
        int_off,
        usr_off,
        user_u.len,
        .{},
        &.{
            .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 32, .y1 = 32 }, .index_count = 3, .reserved = 0 },
            .{ .rect = .{ .x0 = 32, .y0 = 32, .x1 = 64, .y1 = 64 }, .index_count = 3, .reserved = 0 },
        },
    );

    var active_index_count: u32 = 0;
    var submit_res: abi.SubmitResult = undefined;
    const batch1 = b1.asBatch(1);
    const v1 = try replayer.validateBatch(gpa, be, &batch1, active_index_count, &diag);
    var undo1: replayer.HandleUndo = .{};
    defer undo1.deinit(gpa);
    try undo1.ensureCapacity(gpa, v1.new_image_count);
    try be.beginBatch(&diag);
    replayer.executeBatch(be, &v1, &active_index_count, &undo1, &diag) catch |err| {
        _ = be.abortBatch();
        _ = undo1.rollback(be);
        return err;
    };
    be.endBatch(.present, &submit_res, &diag) catch |err| {
        _ = be.abortBatch();
        _ = undo1.rollback(be);
        return err;
    };
    active_index_count = 0;
    try std.testing.expectEqual(@as(u32, 1), submit_res.presented_surfaces);
    try std.testing.expectEqual(@as(u64, 1), submit_res.completed_frames);
    try std.testing.expect(be.surfaceKept(sh2));
    be.surfaceResetKept(sh2);
    try std.testing.expect(!be.surfaceKept(sh2));

    // Verify uploaded pixels via readPixels.
    var read_out: [16]u8 = @splat(0);
    const rr = [_]abi.ReadRegion{.{
        .rect = .{ .x0 = 1, .y0 = 1, .x1 = 3, .y1 = 3 },
        .dst = &read_out,
        .dst_len = read_out.len,
    }};
    try be.readPixels(1, &rr, &diag);
    try std.testing.expectEqualSlices(u8, &expected_rgba, &read_out);

    // Batch 2: create >16 images (spills HandleUndo to heap!) + dispose everything + trim.
    var b2 = FixedBatchBuf{};
    for (20..40) |id| {
        b2.appendNewImage(@intCast(id), 4, 4, 8, 8, .rgba8, (id % 2) == 0);
    }
    for (20..40) |id| {
        b2.appendDisposeImage(@intCast(id));
    }
    b2.appendDisposeImage(1);
    b2.appendDisposeImage(5);
    b2.appendDisposeImage(12);
    b2.appendDisposeShader(1);
    b2.appendDisposeShader(6);
    b2.appendDisposeSurface(sh1);
    b2.appendDisposeSurface(sh2);

    const batch2 = b2.asBatch(2);
    const v2 = try replayer.validateBatch(gpa, be, &batch2, active_index_count, &diag);
    var undo2: replayer.HandleUndo = .{};
    defer undo2.deinit(gpa);
    try undo2.ensureCapacity(gpa, v2.new_image_count);
    try be.beginBatch(&diag);
    replayer.executeBatch(be, &v2, &active_index_count, &undo2, &diag) catch |err| {
        _ = be.abortBatch();
        _ = undo2.rollback(be);
        return err;
    };
    be.endBatch(.end_frame, &submit_res, &diag) catch |err| {
        _ = be.abortBatch();
        _ = undo2.rollback(be);
        return err;
    };

    try be.trim(&diag);

    var st: abi.DebugStats = undefined;
    be.stats(&st);
    try std.testing.expectEqual(@as(u64, 0), st.live_images);
    try std.testing.expectEqual(@as(u64, 0), st.live_shaders);
    try std.testing.expectEqual(@as(u64, 0), st.live_surfaces);
    try std.testing.expectEqual(@as(u64, 3), st.draws);
    try std.testing.expectEqual(@as(u64, 1), be.depth_clears);
    try std.testing.expectEqual(@as(u64, 1), be.trims);
}

test "null backend + 2-phase replayer ABI v3 lifecycle has zero leaks under checkAllAllocationFailures" {
    try std.testing.checkAllAllocationFailures(
        std.testing.allocator,
        runNullBackendReplayerLifecycle,
        .{},
    );
}

test "Pass 2 HandleUndo rolls back all newly created images on mid-batch OOM with zero leaks" {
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

        // Pre-existing live image 1 must survive any failed batch untouched.
        try be.newImage(1, 4, 4, 8, 8, .rgba8, false, &diag);

        // Arm OOM at `fail_offset` allocations during a multi-image batch (creates 10, 11, 20 with depth).
        failing.fail_index = failing.alloc_index + fail_offset;
        failing.resize_fail_index = failing.resize_index;

        var bb = FixedBatchBuf{};
        bb.appendNewImage(10, 4, 4, 8, 8, .rgba8, false);
        bb.appendNewImage(11, 4, 4, 8, 8, .a8, true);
        bb.appendNewImage(20, 8, 8, 16, 16, .rgba8, true);
        const oom_batch = bb.asBatch(1);
        var active_cnt: u32 = 0;

        const replay_res: errors.Error!void = blk: {
            const validated = replayer.validateBatch(gpa, be, &oom_batch, active_cnt, &diag) catch |e| break :blk e;
            var undo: replayer.HandleUndo = .{};
            defer undo.deinit(gpa);
            undo.ensureCapacity(gpa, validated.new_image_count) catch |e| break :blk e;
            be.beginBatch(&diag) catch |e| break :blk e;
            replayer.executeBatch(be, &validated, &active_cnt, &undo, &diag) catch |e| {
                _ = be.abortBatch();
                _ = undo.rollback(be);
                break :blk e;
            };
            var res: abi.SubmitResult = undefined;
            be.endBatch(.end_frame, &res, &diag) catch |e| {
                _ = be.abortBatch();
                _ = undo.rollback(be);
                break :blk e;
            };
        };

        // Restore allocator before assertions, recovery, and teardown.
        failing.fail_index = std.math.maxInt(usize);
        failing.resize_fail_index = std.math.maxInt(usize);

        if (replay_res) |_| {
            var st: abi.DebugStats = undefined;
            be.stats(&st);
            try std.testing.expectEqual(@as(u64, 4), st.live_images);

            var dispose_bb = FixedBatchBuf{};
            dispose_bb.appendDisposeImage(1);
            dispose_bb.appendDisposeImage(10);
            dispose_bb.appendDisposeImage(11);
            dispose_bb.appendDisposeImage(20);
            const dispose_batch = dispose_bb.asBatch(2);
            try be.beginBatch(&diag);
            try replayer.replayWithState(gpa, be, &dispose_batch, &active_cnt, &diag);
            var res: abi.SubmitResult = undefined;
            try be.endBatch(.end_frame, &res, &diag);

            be.stats(&st);
            try std.testing.expectEqual(@as(u64, 0), st.live_images);

            be.deinit();
            try std.testing.expectEqual(failing.allocated_bytes, failing.freed_bytes);
            try std.testing.expectEqual(failing.allocations, failing.deallocations);
            break;
        } else |err| {
            try std.testing.expectEqual(error.OutOfMemory, err);
            oom_points_tested += 1;

            try std.testing.expect(!be.isDeviceLost());

            // Atomic non-creation invariant: ONLY pre-existing image 1 may be live;
            // images 10, 11, and 20 MUST all be rolled back!
            var st_mid: abi.DebugStats = undefined;
            be.stats(&st_mid);
            try std.testing.expectEqual(@as(u64, 1), st_mid.live_images);
            try std.testing.expect(be.hasImage(1));
            try std.testing.expect(!be.hasImage(10));
            try std.testing.expect(!be.hasImage(11));
            try std.testing.expect(!be.hasImage(20));

            // Recovery: retry the exact same IDs (10, 11, 20) cleanly and dispose all.
            var retry_bb = FixedBatchBuf{};
            retry_bb.appendNewImage(10, 4, 4, 8, 8, .rgba8, false);
            retry_bb.appendNewImage(11, 4, 4, 8, 8, .a8, true);
            retry_bb.appendNewImage(20, 8, 8, 16, 16, .rgba8, true);
            retry_bb.appendDisposeImage(1);
            retry_bb.appendDisposeImage(10);
            retry_bb.appendDisposeImage(11);
            retry_bb.appendDisposeImage(20);
            const retry_batch = retry_bb.asBatch(2);
            var res: abi.SubmitResult = undefined;
            try be.beginBatch(&diag);
            try replayer.replayWithState(gpa, be, &retry_batch, &active_cnt, &diag);
            try be.endBatch(.end_frame, &res, &diag);

            var st: abi.DebugStats = undefined;
            be.stats(&st);
            try std.testing.expectEqual(@as(u64, 0), st.live_images);

            be.deinit();
            try std.testing.expectEqual(failing.allocated_bytes, failing.freed_bytes);
            try std.testing.expectEqual(failing.allocations, failing.deallocations);
        }
    }

    // Multiple allocation sites across images 10, 11 (pixels + depth), and 20 (pixels + depth + table growth).
    try std.testing.expect(oom_points_tested >= 5);
}
