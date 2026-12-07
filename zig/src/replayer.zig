const std = @import("std");
const abi = @import("abi.zig");
const errors = @import("errors.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

pub const DrawCall = struct {
    dst: u32,
    srcs: [abi.max_src_images]u32,
    shader: u32,
    index_offset: u32,
    blend: abi.Blend,
    render_state: abi.RenderState = .{},
    internal: *align(4) const [abi.internal_uniform_dwords]u32,
    internal_version: u64,
    user: []align(4) const u32,
    user_version: u64,
    regions: []align(4) const abi.DrawRegion,
};

/// Unchecked wire representation of `abi.CmdSetVertices` with integer address fields so
/// unaligned FFI addresses are validated before constructing aligned typed pointers.
const RawVerticesHost = extern struct {
    vertices_addr: usize,
    indices_addr: usize,
    reserved: u64,
};

const RawVerticesData = extern union {
    host: RawVerticesHost,
    shared: abi.VerticesShared,
};

const RawCmdSetVertices = extern struct {
    hdr: abi.CmdHeader,
    vertex_float_count: u32,
    index_count: u32,
    data: RawVerticesData,
};

comptime {
    std.debug.assert(@sizeOf(RawCmdSetVertices) == @sizeOf(abi.CmdSetVertices));
    std.debug.assert(@offsetOf(RawCmdSetVertices, "vertex_float_count") == @offsetOf(abi.CmdSetVertices, "vertex_float_count"));
    std.debug.assert(@offsetOf(RawCmdSetVertices, "index_count") == @offsetOf(abi.CmdSetVertices, "index_count"));
    std.debug.assert(@offsetOf(RawCmdSetVertices, "data") == @offsetOf(abi.CmdSetVertices, "data"));
    std.debug.assert(@offsetOf(RawVerticesHost, "vertices_addr") == @offsetOf(abi.VerticesHost, "vertices"));
    std.debug.assert(@offsetOf(RawVerticesHost, "indices_addr") == @offsetOf(abi.VerticesHost, "indices"));
}

/// Output of Pass 1 (`validateBatch`) passed directly to Pass 2 (`executeBatch`).
pub const ValidatedBatch = struct {
    cmds: []align(8) const u8,
    payload: []const u8,
    cmd_count: u32,
    new_image_count: usize,
};

/// Pre-reserved undo log for image handles created during Pass 2 (`executeBatch`).
///
/// Typical batches create <= 16 images and stay entirely on the stack without heap
/// allocation; larger batches pre-reserve heap capacity before `beginBatch` so Pass 2
/// recording is infallible and mid-batch rollback cannot fail with OOM.
pub const HandleUndo = struct {
    inline_buf: [16]u32 = undefined,
    inline_len: usize = 0,
    heap: std.ArrayList(u32) = .empty,
    using_heap: bool = false,

    pub fn ensureCapacity(self: *HandleUndo, gpa: Allocator, count: usize) Error!void {
        if (count <= self.inline_buf.len and !self.using_heap) return;
        self.heap.ensureTotalCapacity(gpa, count) catch return error.OutOfMemory;
        if (!self.using_heap) {
            if (self.inline_len > 0) {
                self.heap.appendSliceAssumeCapacity(self.inline_buf[0..self.inline_len]);
            }
            self.using_heap = true;
        }
    }

    pub fn recordNewImageAssumeCapacity(self: *HandleUndo, id: u32) void {
        if (self.using_heap) {
            self.heap.appendAssumeCapacity(id);
        } else {
            std.debug.assert(self.inline_len < self.inline_buf.len);
            self.inline_buf[self.inline_len] = id;
            self.inline_len += 1;
        }
    }

    pub fn items(self: *const HandleUndo) []const u32 {
        return if (self.using_heap) self.heap.items else self.inline_buf[0..self.inline_len];
    }

    /// Disposes all image handles created in this batch in reverse creation order.
    /// Must be called after `abortBatch()` so no active encoder references the images.
    pub fn rollback(self: *HandleUndo, be: anytype) void {
        const list = self.items();
        var i: usize = list.len;
        while (i > 0) {
            i -= 1;
            be.disposeImage(list[i]) catch {};
        }
        self.clear();
    }

    pub fn clear(self: *HandleUndo) void {
        self.inline_len = 0;
        self.heap.clearRetainingCapacity();
    }

    pub fn deinit(self: *HandleUndo, gpa: Allocator) void {
        self.heap.deinit(gpa);
        self.inline_len = 0;
        self.using_heap = false;
    }
};

/// Stack-buffered small map that spills to an AutoHashMapUnmanaged on large batches,
/// keeping Pass 1 handle-transition simulation zero-allocation for typical frames.
fn SmallDeltaMap(comptime K: type, comptime V: type, comptime inline_cap: usize) type {
    return struct {
        const Self = @This();

        keys: [inline_cap]K = undefined,
        vals: [inline_cap]V = undefined,
        len: usize = 0,
        heap: std.AutoHashMapUnmanaged(K, V) = .empty,
        using_heap: bool = false,

        fn get(self: *const Self, key: K) ?V {
            if (self.using_heap) {
                return self.heap.get(key);
            }
            for (self.keys[0..self.len], self.vals[0..self.len]) |k, v| {
                if (k == key) return v;
            }
            return null;
        }

        fn put(self: *Self, gpa: Allocator, key: K, val: V) Error!void {
            if (self.using_heap) {
                self.heap.put(gpa, key, val) catch return error.OutOfMemory;
                return;
            }
            for (self.keys[0..self.len], 0..) |k, i| {
                if (k == key) {
                    self.vals[i] = val;
                    return;
                }
            }
            if (self.len < inline_cap) {
                self.keys[self.len] = key;
                self.vals[self.len] = val;
                self.len += 1;
                return;
            }
            self.heap.ensureTotalCapacity(gpa, @intCast(self.len + 1)) catch return error.OutOfMemory;
            for (self.keys[0..self.len], self.vals[0..self.len]) |k, v| {
                self.heap.putAssumeCapacity(k, v);
            }
            self.heap.putAssumeCapacity(key, val);
            self.using_heap = true;
        }

        fn deinit(self: *Self, gpa: Allocator) void {
            self.heap.deinit(gpa);
            self.len = 0;
            self.using_heap = false;
        }
    };
}

const ImageDelta = enum { created, disposed };

fn hasHandleQueries(comptime BePtr: type) bool {
    const info = @typeInfo(BePtr);
    if (info != .pointer) return false;
    const Be = info.pointer.child;
    return @hasDecl(Be, "hasImage") and @hasDecl(Be, "hasShader") and @hasDecl(Be, "hasSurface");
}

fn isImageLive(be: anytype, delta: *const SmallDeltaMap(u32, ImageDelta, 16), id: u32) bool {
    if (id == 0) return false;
    if (delta.get(id)) |st| {
        return st == .created;
    }
    return be.hasImage(id);
}

fn isShaderLive(be: anytype, disposed: *const SmallDeltaMap(u32, void, 8), id: u32) bool {
    if (id == 0) return false;
    if (disposed.get(id) != null) return false;
    return be.hasShader(id);
}

fn isSurfaceLive(be: anytype, disposed: *const SmallDeltaMap(u64, void, 8), handle: u64) bool {
    if (handle == 0) return false;
    if (disposed.get(handle) != null) return false;
    return be.hasSurface(handle);
}

fn isNonNegativeOrderedRect(r: abi.Rect) bool {
    return r.x0 >= 0 and r.y0 >= 0 and r.x1 >= r.x0 and r.y1 >= r.y0;
}

fn fail(diag: *Diag, cmd_idx: u32, op_name: []const u8, byte_off: usize, msg: []const u8) Error {
    diag.print("op #{d} ({s}) at byte {d}: {s}", .{ cmd_idx, op_name, byte_off, msg });
    return error.MalformedBatch;
}

/// Pass 1 (zero-mutation preflight): validates every record in `batch` before `beginBatch`
/// is ever called, including 8B alignment, record sizes, `cmd_count`, arithmetic overflows,
/// `RenderState` enum bounds, rect ordering, vertex liveness, and simulated handle transitions
/// against the backend's current live handles.
///
/// Runs in all build modes (including ReleaseFast) in O(n) time. On any error, the backend
/// has suffered zero mutations.
pub fn validateBatch(
    gpa: Allocator,
    be: anytype,
    batch: *const abi.Batch,
    vertices_valid_in: ?bool,
    diag: *Diag,
) Error!ValidatedBatch {
    if (batch.struct_size != @sizeOf(abi.Batch)) {
        diag.print("batch struct_size mismatch: got {d}, want {d}", .{
            batch.struct_size,
            @sizeOf(abi.Batch),
        });
        return error.MalformedBatch;
    }

    const cmds_len: usize = std.math.cast(usize, batch.cmds_len) orelse {
        diag.set("batch cmds_len overflows usize");
        return error.MalformedBatch;
    };
    const payload_len: usize = std.math.cast(usize, batch.payload_len) orelse {
        diag.set("batch payload_len overflows usize");
        return error.MalformedBatch;
    };

    const payload: []const u8 = if (payload_len == 0)
        &.{}
    else blk: {
        const ptr = batch.payload orelse {
            diag.set("batch payload is null with non-zero payload_len");
            return error.MalformedBatch;
        };
        if (@intFromPtr(ptr) % 16 != 0) {
            diag.set("batch payload pointer is not 16-byte aligned");
            return error.MalformedBatch;
        }
        break :blk ptr[0..payload_len];
    };

    if (cmds_len == 0) {
        if (batch.cmd_count != 0) {
            diag.print("batch cmd_count is {d} but cmds_len is 0", .{batch.cmd_count});
            return error.MalformedBatch;
        }
        return .{
            .cmds = &.{},
            .payload = payload,
            .cmd_count = 0,
            .new_image_count = 0,
        };
    }

    const cmds_ptr = batch.cmds orelse {
        diag.set("batch cmds is null with non-zero cmds_len");
        return error.MalformedBatch;
    };
    if (@intFromPtr(cmds_ptr) % 8 != 0) {
        diag.set("batch cmds pointer is not 8-byte aligned");
        return error.MalformedBatch;
    }
    if (cmds_len % 8 != 0) {
        diag.print("batch cmds_len ({d}) is not a multiple of 8", .{cmds_len});
        return error.MalformedBatch;
    }
    const cmds: []align(8) const u8 = @alignCast(cmds_ptr[0..cmds_len]);

    const check_handles = comptime hasHandleQueries(@TypeOf(be));
    var image_delta: SmallDeltaMap(u32, ImageDelta, 16) = .{};
    defer image_delta.deinit(gpa);
    var shader_disposed: SmallDeltaMap(u32, void, 8) = .{};
    defer shader_disposed.deinit(gpa);
    var surface_disposed: SmallDeltaMap(u64, void, 8) = .{};
    defer surface_disposed.deinit(gpa);

    var sim_vertices_valid = vertices_valid_in;
    var offset: usize = 0;
    var cmd_idx: u32 = 0;
    var new_image_count: usize = 0;

    while (offset < cmds.len) {
        const remaining = cmds.len - offset;
        if (remaining < @sizeOf(abi.CmdHeader)) {
            return fail(diag, cmd_idx, "HEADER", offset, "truncated command header");
        }

        const rec_ptr: [*]align(8) const u8 = @alignCast(cmds.ptr + offset);
        const hdr: *const abi.CmdHeader = @ptrCast(rec_ptr);
        const op: abi.Op = @fromBackingInt(@intCast(hdr.op));
        const op_name = op.name();

        if (hdr.size < @sizeOf(abi.CmdHeader)) {
            return fail(diag, cmd_idx, op_name, offset, "command size smaller than header");
        }
        if (hdr.size % 8 != 0) {
            return fail(diag, cmd_idx, op_name, offset, "command size is not 8-byte aligned");
        }
        if (hdr.size > remaining) {
            return fail(diag, cmd_idx, op_name, offset, "command size exceeds remaining batch bytes");
        }

        switch (op) {
            .set_vertices => {
                if (hdr.size != @sizeOf(abi.CmdSetVertices)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid SET_VERTICES record size");
                }
                if ((hdr.flags & ~abi.vertices_shared_arena) != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown SET_VERTICES flags");
                }
                const cmd: *const RawCmdSetVertices = @ptrCast(rec_ptr);
                if ((hdr.flags & abi.vertices_shared_arena) == 0) {
                    if (cmd.vertex_float_count > 0) {
                        if (cmd.data.host.vertices_addr == 0) {
                            return fail(diag, cmd_idx, op_name, offset, "null vertices pointer");
                        }
                        if (cmd.data.host.vertices_addr % @alignOf(f32) != 0) {
                            return fail(diag, cmd_idx, op_name, offset, "unaligned vertices pointer");
                        }
                        _ = std.math.mul(usize, cmd.vertex_float_count, @sizeOf(f32)) catch {
                            return fail(diag, cmd_idx, op_name, offset, "vertices byte length overflow");
                        };
                    }
                    if (cmd.index_count > 0) {
                        if (cmd.data.host.indices_addr == 0) {
                            return fail(diag, cmd_idx, op_name, offset, "null indices pointer");
                        }
                        if (cmd.data.host.indices_addr % @alignOf(u32) != 0) {
                            return fail(diag, cmd_idx, op_name, offset, "unaligned indices pointer");
                        }
                        _ = std.math.mul(usize, cmd.index_count, @sizeOf(u32)) catch {
                            return fail(diag, cmd_idx, op_name, offset, "indices byte length overflow");
                        };
                    }
                } else {
                    const sh = cmd.data.shared;
                    const expected_v_bytes: u64 = @as(u64, cmd.vertex_float_count) * @sizeOf(f32);
                    const expected_i_bytes: u64 = @as(u64, cmd.index_count) * @sizeOf(u32);
                    if (sh.v_bytes != expected_v_bytes) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_VERTICES shared v_bytes mismatch");
                    }
                    if (sh.i_bytes != expected_i_bytes) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_VERTICES shared i_bytes mismatch");
                    }
                    _ = std.math.add(u32, sh.v_offset, sh.v_bytes) catch {
                        return fail(diag, cmd_idx, op_name, offset, "SET_VERTICES v_offset + v_bytes overflow");
                    };
                    _ = std.math.add(u32, sh.i_offset, sh.i_bytes) catch {
                        return fail(diag, cmd_idx, op_name, offset, "SET_VERTICES i_offset + i_bytes overflow");
                    };
                    if (sh.v_offset % @alignOf(f32) != 0) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_VERTICES unaligned v_offset");
                    }
                    if (sh.i_offset % @alignOf(u32) != 0) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_VERTICES unaligned i_offset");
                    }
                    if ((cmd.vertex_float_count > 0 or cmd.index_count > 0) and sh.arena_id == 0) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_VERTICES shared arena_id must not be 0");
                    }
                }
                if (cmd.vertex_float_count > 0 and cmd.index_count > 0) {
                    if (sim_vertices_valid != null) sim_vertices_valid = true;
                }
            },
            .new_image => {
                if (hdr.size != @sizeOf(abi.CmdNewImage)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid NEW_IMAGE record size");
                }
                if ((hdr.flags & ~abi.image_flag_depth) != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown NEW_IMAGE flags");
                }
                switch (hdr.aux) {
                    @backingInt(abi.PixelFormat.rgba8), @backingInt(abi.PixelFormat.a8) => {},
                    else => return fail(diag, cmd_idx, op_name, offset, "unknown pixel format"),
                }
                const cmd: *const abi.CmdNewImage = @ptrCast(rec_ptr);
                if (cmd.id == 0) {
                    diag.set("NEW_IMAGE: image id must not be 0");
                    return error.InvalidArgument;
                }
                if (cmd.width == 0 or cmd.height == 0) {
                    diag.print("NEW_IMAGE: invalid dimensions {d}x{d}", .{ cmd.width, cmd.height });
                    return error.InvalidArgument;
                }
                if (check_handles) {
                    if (isImageLive(be, &image_delta, cmd.id)) {
                        diag.print("NEW_IMAGE: duplicate image id {d}", .{cmd.id});
                        return error.DuplicateHandle;
                    }
                    try image_delta.put(gpa, cmd.id, .created);
                }
                new_image_count += 1;
            },
            .new_screen_image => {
                if (hdr.size != @sizeOf(abi.CmdNewScreenImage)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid NEW_SCREEN_IMAGE record size");
                }
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown NEW_SCREEN_IMAGE flags");
                }
                const cmd: *const abi.CmdNewScreenImage = @ptrCast(rec_ptr);
                if (cmd.id == 0) {
                    diag.set("NEW_SCREEN_IMAGE: image id must not be 0");
                    return error.InvalidArgument;
                }
                if (cmd.width == 0 or cmd.height == 0) {
                    diag.print("NEW_SCREEN_IMAGE: invalid dimensions {d}x{d}", .{ cmd.width, cmd.height });
                    return error.InvalidArgument;
                }
                if (check_handles) {
                    if (!isSurfaceLive(be, &surface_disposed, cmd.surface_handle)) {
                        diag.print("NEW_SCREEN_IMAGE: unknown surface handle 0x{x}", .{cmd.surface_handle});
                        return error.UnknownHandle;
                    }
                    if (isImageLive(be, &image_delta, cmd.id)) {
                        diag.print("NEW_SCREEN_IMAGE: duplicate image id {d}", .{cmd.id});
                        return error.DuplicateHandle;
                    }
                    try image_delta.put(gpa, cmd.id, .created);
                }
                new_image_count += 1;
            },
            .dispose_image => {
                if (hdr.size != @sizeOf(abi.CmdDisposeImage)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid DISPOSE_IMAGE record size");
                }
                const cmd: *const abi.CmdDisposeImage = @ptrCast(rec_ptr);
                if (check_handles and cmd.id != 0) {
                    try image_delta.put(gpa, cmd.id, .disposed);
                }
            },
            .dispose_shader => {
                if (hdr.size != @sizeOf(abi.CmdDisposeShader)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid DISPOSE_SHADER record size");
                }
                const cmd: *const abi.CmdDisposeShader = @ptrCast(rec_ptr);
                if (check_handles and cmd.id != 0) {
                    try shader_disposed.put(gpa, cmd.id, {});
                }
            },
            .dispose_surface => {
                if (hdr.size != @sizeOf(abi.CmdDisposeSurface)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid DISPOSE_SURFACE record size");
                }
                const cmd: *const abi.CmdDisposeSurface = @ptrCast(rec_ptr);
                if (check_handles and cmd.surface_handle != 0) {
                    try surface_disposed.put(gpa, cmd.surface_handle, {});
                }
            },
            .write_pixels => {
                if (hdr.size < @sizeOf(abi.CmdWritePixels)) {
                    return fail(diag, cmd_idx, op_name, offset, "truncated WRITE_PIXELS record");
                }
                const cmd: *const abi.CmdWritePixels = @ptrCast(rec_ptr);
                const expected: u64 = @sizeOf(abi.CmdWritePixels) +
                    @as(u64, cmd.count) * @sizeOf(abi.PixelsRegion);
                if (expected != hdr.size) {
                    return fail(diag, cmd_idx, op_name, offset, "WRITE_PIXELS size does not match region count");
                }
                if (hdr.aux != 0 and !std.math.isPowerOfTwo(hdr.aux)) {
                    return fail(diag, cmd_idx, op_name, offset, "WRITE_PIXELS row_pitch_align must be 0 or a power of 2");
                }
                const regions_ptr: [*]align(4) const abi.PixelsRegion = @ptrCast(
                    @as([*]align(4) const u8, @alignCast(rec_ptr + @sizeOf(abi.CmdWritePixels))),
                );
                const regions = regions_ptr[0..cmd.count];
                for (regions) |r| {
                    if (r.payload_offset % 16 != 0) {
                        return fail(diag, cmd_idx, op_name, offset, "WRITE_PIXELS payload_offset not 16-byte aligned");
                    }
                    const end_u32 = std.math.add(u32, r.payload_offset, r.payload_len) catch {
                        return fail(diag, cmd_idx, op_name, offset, "WRITE_PIXELS payload slice out of bounds");
                    };
                    if (@as(u64, end_u32) > payload.len) {
                        return fail(diag, cmd_idx, op_name, offset, "WRITE_PIXELS payload slice out of bounds");
                    }
                    if (!isNonNegativeOrderedRect(r.rect)) {
                        diag.set("WRITE_PIXELS: invalid rect");
                        return error.InvalidArgument;
                    }
                }
                if (check_handles) {
                    if (!isImageLive(be, &image_delta, cmd.image_id)) {
                        diag.print("WRITE_PIXELS: unknown image id {d}", .{cmd.image_id});
                        return error.UnknownHandle;
                    }
                }
            },
            .draw_triangles => {
                if (hdr.size < @sizeOf(abi.CmdDrawTriangles)) {
                    return fail(diag, cmd_idx, op_name, offset, "truncated DRAW_TRIANGLES record");
                }
                const cmd: *const abi.CmdDrawTriangles = @ptrCast(rec_ptr);
                const expected: u64 = @sizeOf(abi.CmdDrawTriangles) +
                    @as(u64, cmd.region_count) * @sizeOf(abi.DrawRegion);
                if (expected != hdr.size) {
                    return fail(diag, cmd_idx, op_name, offset, "DRAW_TRIANGLES size does not match region_count");
                }
                if (cmd.internal_version == 0) {
                    return fail(diag, cmd_idx, op_name, offset, "internal_version must not be 0");
                }
                if (cmd.internal_offset % 16 != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "internal_offset not 16-byte aligned");
                }
                const internal_end = std.math.add(u32, cmd.internal_offset, abi.internal_uniform_bytes) catch {
                    return fail(diag, cmd_idx, op_name, offset, "internal uniform block out of payload bounds");
                };
                if (@as(u64, internal_end) > payload.len) {
                    return fail(diag, cmd_idx, op_name, offset, "internal uniform block out of payload bounds");
                }
                if (cmd.user_dwords > abi.max_user_uniform_dwords) {
                    return fail(diag, cmd_idx, op_name, offset, "user_dwords exceeds limit");
                }
                if (cmd.user_dwords > 0) {
                    if (cmd.user_version == 0) {
                        return fail(diag, cmd_idx, op_name, offset, "user_version must not be 0 when user_dwords > 0");
                    }
                    if (cmd.user_offset % 16 != 0) {
                        return fail(diag, cmd_idx, op_name, offset, "user_offset not 16-byte aligned");
                    }
                    const user_bytes: u32 = cmd.user_dwords * 4;
                    const user_end = std.math.add(u32, cmd.user_offset, user_bytes) catch {
                        return fail(diag, cmd_idx, op_name, offset, "user uniform block out of payload bounds");
                    };
                    if (@as(u64, user_end) > payload.len) {
                        return fail(diag, cmd_idx, op_name, offset, "user uniform block out of payload bounds");
                    }
                }
                if (!cmd.render_state.isValid()) {
                    return fail(diag, cmd_idx, op_name, offset, "DRAW_TRIANGLES invalid render_state");
                }

                const regions_ptr: [*]align(4) const abi.DrawRegion = @ptrCast(
                    @as([*]align(4) const u8, @alignCast(rec_ptr + @sizeOf(abi.CmdDrawTriangles))),
                );
                const regions = regions_ptr[0..cmd.region_count];
                var running_index: u32 = cmd.index_offset;
                var has_indexed_draw = false;
                for (regions) |r| {
                    running_index = std.math.add(u32, running_index, r.index_count) catch {
                        return fail(diag, cmd_idx, op_name, offset, "DRAW_TRIANGLES index_offset + index_count overflow");
                    };
                    if (r.index_count > 0) has_indexed_draw = true;
                }
                if (sim_vertices_valid) |sv| {
                    if (!sv and has_indexed_draw) {
                        diag.set("drawTriangles: no active vertices/indices set");
                        return error.InvalidArgument;
                    }
                }
                for (cmd.src_ids) |src_id| {
                    if (src_id != 0 and src_id == cmd.dst_id) {
                        diag.set("drawTriangles: destination and source images must be different");
                        return error.InvalidArgument;
                    }
                }
                if (check_handles) {
                    if (!isImageLive(be, &image_delta, cmd.dst_id)) {
                        diag.print("drawTriangles: unknown dst image {d}", .{cmd.dst_id});
                        return error.UnknownHandle;
                    }
                    if (!isShaderLive(be, &shader_disposed, cmd.shader_id)) {
                        diag.print("drawTriangles: unknown shader {d}", .{cmd.shader_id});
                        return error.UnknownHandle;
                    }
                    for (cmd.src_ids) |src_id| {
                        if (src_id != 0 and !isImageLive(be, &image_delta, src_id)) {
                            diag.print("drawTriangles: unknown src image {d}", .{src_id});
                            return error.UnknownHandle;
                        }
                    }
                }
            },
            .set_damage => {
                if (hdr.size < @sizeOf(abi.CmdSetDamage)) {
                    return fail(diag, cmd_idx, op_name, offset, "truncated SET_DAMAGE record");
                }
                const cmd: *const abi.CmdSetDamage = @ptrCast(rec_ptr);
                if (cmd.count == abi.damage_full) {
                    if (hdr.size != @sizeOf(abi.CmdSetDamage)) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_DAMAGE with DAMAGE_FULL must have size 24");
                    }
                } else {
                    const expected: u64 = @sizeOf(abi.CmdSetDamage) +
                        @as(u64, cmd.count) * @sizeOf(abi.Rect);
                    if (expected != hdr.size) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_DAMAGE size does not match rect count");
                    }
                    const rects_ptr: [*]align(4) const abi.Rect = @ptrCast(
                        @as([*]align(4) const u8, @alignCast(rec_ptr + @sizeOf(abi.CmdSetDamage))),
                    );
                    for (rects_ptr[0..cmd.count]) |r| {
                        if (!isNonNegativeOrderedRect(r)) {
                            diag.set("SET_DAMAGE: invalid rect");
                            return error.InvalidArgument;
                        }
                    }
                }
                if (check_handles) {
                    if (!isSurfaceLive(be, &surface_disposed, cmd.surface_handle)) {
                        diag.print("SET_DAMAGE: unknown surface handle 0x{x}", .{cmd.surface_handle});
                        return error.UnknownHandle;
                    }
                }
            },
            .clear_depth => {
                if (hdr.size != @sizeOf(abi.CmdClearDepth)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid CLEAR_DEPTH record size");
                }
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown CLEAR_DEPTH flags");
                }
                const cmd: *const abi.CmdClearDepth = @ptrCast(rec_ptr);
                if (!(cmd.depth >= 0.0 and cmd.depth <= 1.0)) {
                    return fail(diag, cmd_idx, op_name, offset, "CLEAR_DEPTH depth must be finite in [0, 1]");
                }
                if (!isNonNegativeOrderedRect(cmd.rect)) {
                    diag.set("CLEAR_DEPTH: invalid rect");
                    return error.InvalidArgument;
                }
                if (check_handles) {
                    if (!isImageLive(be, &image_delta, cmd.image_id)) {
                        diag.print("CLEAR_DEPTH: unknown image id {d}", .{cmd.image_id});
                        return error.UnknownHandle;
                    }
                }
            },
            _ => return fail(diag, cmd_idx, op_name, offset, "unknown command opcode"),
        }

        offset += hdr.size;
        cmd_idx = std.math.add(u32, cmd_idx, 1) catch {
            diag.set("batch command count overflow");
            return error.MalformedBatch;
        };
    }

    if (cmd_idx != batch.cmd_count) {
        diag.print("batch cmd_count mismatch: header says {d}, decoded {d}", .{
            batch.cmd_count,
            cmd_idx,
        });
        return error.MalformedBatch;
    }

    return .{
        .cmds = cmds,
        .payload = payload,
        .cmd_count = cmd_idx,
        .new_image_count = new_image_count,
    };
}

/// Pass 2: executes a batch already validated by `validateBatch`.
/// Records every created image handle in `undo` (capacity must already be pre-reserved for
/// `validated.new_image_count`) so callers can roll back on mid-batch recoverable failures.
pub fn executeBatch(
    be: anytype,
    validated: *const ValidatedBatch,
    vertices_valid: ?*bool,
    undo: ?*HandleUndo,
    diag: *Diag,
) Error!void {
    const cmds = validated.cmds;
    const payload = validated.payload;
    var offset: usize = 0;

    while (offset < cmds.len) {
        const rec_ptr: [*]align(8) const u8 = @alignCast(cmds.ptr + offset);
        const hdr: *const abi.CmdHeader = @ptrCast(rec_ptr);
        const op: abi.Op = @fromBackingInt(@intCast(hdr.op));

        switch (op) {
            .set_vertices => {
                const cmd: *const RawCmdSetVertices = @ptrCast(rec_ptr);
                if ((hdr.flags & abi.vertices_shared_arena) == 0) {
                    const verts: []const f32 = if (cmd.vertex_float_count == 0)
                        &.{}
                    else blk: {
                        const p: [*]const f32 = @ptrFromInt(cmd.data.host.vertices_addr);
                        break :blk p[0..cmd.vertex_float_count];
                    };
                    const idxs: []const u32 = if (cmd.index_count == 0)
                        &.{}
                    else blk: {
                        const p: [*]const u32 = @ptrFromInt(cmd.data.host.indices_addr);
                        break :blk p[0..cmd.index_count];
                    };
                    try be.setVertices(verts, idxs, diag);
                    if (verts.len > 0 and idxs.len > 0) {
                        if (vertices_valid) |vv| vv.* = true;
                    }
                } else {
                    const sh = cmd.data.shared;
                    try be.setVerticesShared(sh.arena_id, sh.v_offset, sh.v_bytes, sh.i_offset, sh.i_bytes, diag);
                    if (sh.v_bytes > 0 and sh.i_bytes > 0) {
                        if (vertices_valid) |vv| vv.* = true;
                    }
                }
            },
            .new_image => {
                const cmd: *const abi.CmdNewImage = @ptrCast(rec_ptr);
                const fmt: abi.PixelFormat = switch (hdr.aux) {
                    @backingInt(abi.PixelFormat.rgba8) => .rgba8,
                    @backingInt(abi.PixelFormat.a8) => .a8,
                    else => unreachable,
                };
                const with_depth = (hdr.flags & abi.image_flag_depth) != 0;
                try be.newImage(cmd.id, cmd.width, cmd.height, cmd.internal_width, cmd.internal_height, fmt, with_depth, diag);
                if (undo) |u| u.recordNewImageAssumeCapacity(cmd.id);
            },
            .new_screen_image => {
                const cmd: *const abi.CmdNewScreenImage = @ptrCast(rec_ptr);
                try be.newScreenImage(cmd.id, cmd.surface_handle, cmd.width, cmd.height, diag);
                if (undo) |u| u.recordNewImageAssumeCapacity(cmd.id);
            },
            .dispose_image => {
                const cmd: *const abi.CmdDisposeImage = @ptrCast(rec_ptr);
                // Re-queued disposals after a failed batch are idempotent.
                be.disposeImage(cmd.id) catch |err| if (err != error.UnknownHandle) return err;
            },
            .dispose_shader => {
                const cmd: *const abi.CmdDisposeShader = @ptrCast(rec_ptr);
                be.disposeShader(cmd.id) catch |err| if (err != error.UnknownHandle) return err;
            },
            .dispose_surface => {
                const cmd: *const abi.CmdDisposeSurface = @ptrCast(rec_ptr);
                be.disposeSurface(cmd.surface_handle) catch |err| if (err != error.UnknownHandle) return err;
            },
            .write_pixels => {
                const cmd: *const abi.CmdWritePixels = @ptrCast(rec_ptr);
                const regions_ptr: [*]align(4) const abi.PixelsRegion = @ptrCast(
                    @as([*]align(4) const u8, @alignCast(rec_ptr + @sizeOf(abi.CmdWritePixels))),
                );
                try be.writePixels(cmd.image_id, regions_ptr[0..cmd.count], payload, hdr.aux, diag);
            },
            .draw_triangles => {
                const cmd: *const abi.CmdDrawTriangles = @ptrCast(rec_ptr);
                const user_slice: []align(4) const u32 = if (cmd.user_dwords == 0)
                    &.{}
                else blk: {
                    const up: [*]align(4) const u32 = @ptrCast(@alignCast(payload.ptr + cmd.user_offset));
                    break :blk up[0..cmd.user_dwords];
                };
                const internal_ptr: *align(4) const [abi.internal_uniform_dwords]u32 = @ptrCast(
                    @alignCast(payload.ptr + cmd.internal_offset),
                );
                const regions_ptr: [*]align(4) const abi.DrawRegion = @ptrCast(
                    @as([*]align(4) const u8, @alignCast(rec_ptr + @sizeOf(abi.CmdDrawTriangles))),
                );
                const dc = DrawCall{
                    .dst = cmd.dst_id,
                    .srcs = cmd.src_ids,
                    .shader = cmd.shader_id,
                    .index_offset = cmd.index_offset,
                    .blend = cmd.blend,
                    .render_state = cmd.render_state,
                    .internal = internal_ptr,
                    .internal_version = cmd.internal_version,
                    .user = user_slice,
                    .user_version = cmd.user_version,
                    .regions = regions_ptr[0..cmd.region_count],
                };
                try be.drawTriangles(&dc, diag);
            },
            .set_damage => {
                const cmd: *const abi.CmdSetDamage = @ptrCast(rec_ptr);
                if (cmd.count == abi.damage_full) {
                    try be.setDamage(cmd.surface_handle, null);
                } else {
                    const rects_ptr: [*]align(4) const abi.Rect = @ptrCast(
                        @as([*]align(4) const u8, @alignCast(rec_ptr + @sizeOf(abi.CmdSetDamage))),
                    );
                    try be.setDamage(cmd.surface_handle, rects_ptr[0..cmd.count]);
                }
            },
            .clear_depth => {
                const cmd: *const abi.CmdClearDepth = @ptrCast(rec_ptr);
                try be.clearDepth(cmd.image_id, cmd.depth, cmd.rect, diag);
            },
            _ => unreachable,
        }

        offset += hdr.size;
    }
}

/// Validates (Pass 1) and replays (Pass 2) `batch` into `be` without external begin/end lifecycle.
/// Convenience helper for standalone unit tests; production submissions go through `root.runBatch`.
pub fn replay(gpa: Allocator, be: anytype, batch: *const abi.Batch, diag: *Diag) Error!void {
    return replayWithState(gpa, be, batch, null, diag);
}

/// Validates (Pass 1) and replays (Pass 2) `batch` into `be`, tracking `vertices_valid` and
/// rolling back newly created image handles if Pass 2 fails.
pub fn replayWithState(
    gpa: Allocator,
    be: anytype,
    batch: *const abi.Batch,
    vertices_valid: ?*bool,
    diag: *Diag,
) Error!void {
    const vv_in: ?bool = if (vertices_valid) |vv| vv.* else null;
    const validated = try validateBatch(gpa, be, batch, vv_in, diag);
    var undo: HandleUndo = .{};
    defer undo.deinit(gpa);
    try undo.ensureCapacity(gpa, validated.new_image_count);
    executeBatch(be, &validated, vertices_valid, &undo, diag) catch |err| {
        if (vertices_valid) |vv| vv.* = false;
        undo.rollback(be);
        return err;
    };
}
