const std = @import("std");
const abi = @import("abi.zig");
const errors = @import("errors.zig");
const upload_arena = @import("upload_arena.zig");
const pixel_regions = @import("pixel_regions.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

/// Read-only image metadata queried by Pass 1 preflight validation.
pub const ImageMeta = struct {
    internal_width: u32,
    internal_height: u32,
    format: abi.PixelFormat,
    is_screen: bool,
    surface_handle: u64 = 0,
    /// An imported DMA-BUF: read-only, so never a write or draw destination.
    is_external: bool = false,
};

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

const RawQuadsHost = extern struct {
    quads_addr: usize,
    reserved: u64,
};

const RawQuadsData = extern union {
    host: RawQuadsHost,
    shared: abi.QuadsShared,
};

const RawCmdSetQuads = extern struct {
    hdr: abi.CmdHeader,
    quad_count: u32,
    reserved: u32,
    data: RawQuadsData,
};

comptime {
    std.debug.assert(@sizeOf(RawCmdSetVertices) == @sizeOf(abi.CmdSetVertices));
    std.debug.assert(@offsetOf(RawCmdSetVertices, "vertex_float_count") == @offsetOf(abi.CmdSetVertices, "vertex_float_count"));
    std.debug.assert(@offsetOf(RawCmdSetVertices, "index_count") == @offsetOf(abi.CmdSetVertices, "index_count"));
    std.debug.assert(@offsetOf(RawCmdSetVertices, "data") == @offsetOf(abi.CmdSetVertices, "data"));
    std.debug.assert(@offsetOf(RawVerticesHost, "vertices_addr") == @offsetOf(abi.VerticesHost, "vertices"));
    std.debug.assert(@offsetOf(RawVerticesHost, "indices_addr") == @offsetOf(abi.VerticesHost, "indices"));

    std.debug.assert(@sizeOf(RawCmdSetQuads) == @sizeOf(abi.CmdSetQuads));
    std.debug.assert(@offsetOf(RawCmdSetQuads, "quad_count") == @offsetOf(abi.CmdSetQuads, "quad_count"));
    std.debug.assert(@offsetOf(RawCmdSetQuads, "data") == @offsetOf(abi.CmdSetQuads, "data"));
    std.debug.assert(@offsetOf(RawQuadsHost, "quads_addr") == @offsetOf(abi.QuadsHost, "quads"));
}

/// Output of Pass 1 (`validateBatch`) passed directly to Pass 2 (`executeBatch`).
pub const ValidatedBatch = struct {
    cmds: []align(8) const u8,
    payload: []const u8,
    cmd_count: u32,
    new_image_count: usize,
};

pub const HandleUndoEntry = struct {
    id: u32,
    surface_handle: u64 = 0,
    prev_screen_image_id: u32 = 0,
};

/// Pre-reserved undo log for image handles created during Pass 2 (`executeBatch`).
///
/// Typical batches create <= 16 images and stay entirely on the stack without heap
/// allocation; larger batches pre-reserve heap capacity before `beginBatch` so Pass 2
/// recording is infallible and mid-batch rollback cannot fail with OOM.
pub const HandleUndo = struct {
    inline_buf: [16]HandleUndoEntry = undefined,
    inline_len: usize = 0,
    heap: std.ArrayList(HandleUndoEntry) = .empty,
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

    fn recordEntryAssumeCapacity(self: *HandleUndo, entry: HandleUndoEntry) void {
        if (self.using_heap) {
            self.heap.appendAssumeCapacity(entry);
        } else {
            std.debug.assert(self.inline_len < self.inline_buf.len);
            self.inline_buf[self.inline_len] = entry;
            self.inline_len += 1;
        }
    }

    pub fn recordNewImageAssumeCapacity(self: *HandleUndo, id: u32) void {
        self.recordEntryAssumeCapacity(.{ .id = id });
    }

    pub fn recordNewScreenImageAssumeCapacity(
        self: *HandleUndo,
        id: u32,
        surface_handle: u64,
        prev_screen_image_id: u32,
    ) void {
        self.recordEntryAssumeCapacity(.{
            .id = id,
            .surface_handle = surface_handle,
            .prev_screen_image_id = prev_screen_image_id,
        });
    }

    pub fn items(self: *const HandleUndo) []const HandleUndoEntry {
        return if (self.using_heap) self.heap.items else self.inline_buf[0..self.inline_len];
    }

    /// Rolls back all image handles created in this batch in reverse creation order.
    /// Must be called after `abortBatch()` so no active encoder references the images.
    /// Returns `false` if any non-`UnknownHandle` error occurred or the backend reports
    /// `isDeviceLost()`, signaling that the caller must latch terminal device-lost state.
    pub fn rollback(self: *HandleUndo, be: anytype) bool {
        const Be = @typeInfo(@TypeOf(be)).pointer.child;
        const has_rollback = comptime @hasDecl(Be, "rollbackNewImage");
        const has_is_lost = comptime @hasDecl(Be, "isDeviceLost");
        var ok = true;
        const list = self.items();
        var i: usize = list.len;
        while (i > 0) {
            i -= 1;
            const entry = list[i];
            const res: Error!void = if (has_rollback)
                be.rollbackNewImage(entry.id, entry.surface_handle, entry.prev_screen_image_id)
            else
                be.disposeImage(entry.id);
            res catch |err| {
                if (err != error.UnknownHandle) {
                    ok = false;
                }
            };
        }
        self.clear();
        if (has_is_lost and be.isDeviceLost()) {
            ok = false;
        }
        return ok;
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

const ImageDelta = union(enum) {
    created: ImageMeta,
    disposed: void,
};

fn hasHandleQueries(comptime BePtr: type) bool {
    const info = @typeInfo(BePtr);
    if (info != .pointer) return false;
    const Be = info.pointer.child;
    return @hasDecl(Be, "hasImage") and @hasDecl(Be, "hasShader") and @hasDecl(Be, "hasSurface");
}

fn hasImageMeta(comptime BePtr: type) bool {
    const info = @typeInfo(BePtr);
    if (info != .pointer) return false;
    return @hasDecl(info.pointer.child, "imageMeta");
}

fn hasSharedArenaQuery(comptime BePtr: type) bool {
    const info = @typeInfo(BePtr);
    if (info != .pointer) return false;
    return @hasDecl(info.pointer.child, "activeSharedArenaInfo");
}

fn hasMaxImageSize(comptime BePtr: type) bool {
    const info = @typeInfo(BePtr);
    if (info != .pointer) return false;
    return @hasDecl(info.pointer.child, "maxImageSize");
}

const SurfaceState = enum { live, disposed };

/// Caches live and disposed surface handles across a single Pass 1 validation so
/// `be.hasSurface` (which acquires `surfaces_lock`) is called at most once per distinct
/// surface per batch. Sound because `OP_DISPOSE_SURFACE` is strictly render-serialized
/// and surfaces are never created inside a batch.
const SurfaceCache = struct {
    last_live: u64 = 0,
    map: SmallDeltaMap(u64, SurfaceState, 8) = .{},

    fn isLive(self: *SurfaceCache, gpa: Allocator, be: anytype, handle: u64) Error!bool {
        if (handle == 0) return false;
        if (handle == self.last_live) return true;
        if (self.map.get(handle)) |st| {
            if (st == .live) {
                self.last_live = handle;
                return true;
            }
            return false;
        }
        if (!be.hasSurface(handle)) return false;
        try self.map.put(gpa, handle, .live);
        self.last_live = handle;
        return true;
    }

    fn markDisposed(self: *SurfaceCache, gpa: Allocator, handle: u64) Error!void {
        if (handle == 0) return;
        if (self.last_live == handle) self.last_live = 0;
        try self.map.put(gpa, handle, .disposed);
    }

    fn deinit(self: *SurfaceCache, gpa: Allocator) void {
        self.map.deinit(gpa);
        self.last_live = 0;
    }
};

const LiveImage = union(enum) {
    missing,
    live_no_meta,
    live: ImageMeta,
};

fn isImageLive(be: anytype, delta: *const SmallDeltaMap(u32, ImageDelta, 16), id: u32) bool {
    if (id == 0) return false;
    if (delta.get(id)) |st| {
        return st == .created;
    }
    return be.hasImage(id);
}

fn lookupLiveImage(be: anytype, delta: *const SmallDeltaMap(u32, ImageDelta, 16), id: u32) LiveImage {
    if (id == 0) return .missing;
    if (delta.get(id)) |st| {
        return switch (st) {
            .created => |meta| .{ .live = meta },
            .disposed => .missing,
        };
    }
    if (comptime hasImageMeta(@TypeOf(be))) {
        if (be.imageMeta(id)) |meta| return .{ .live = meta };
        return .missing;
    }
    return if (be.hasImage(id)) .live_no_meta else .missing;
}

fn isShaderLive(be: anytype, disposed: *const SmallDeltaMap(u32, void, 8), id: u32) bool {
    if (id == 0) return false;
    if (disposed.get(id) != null) return false;
    return be.hasShader(id);
}

fn isNonNegativeOrderedRect(r: abi.Rect) bool {
    return r.x0 >= 0 and r.y0 >= 0 and r.x1 >= r.x0 and r.y1 >= r.y0;
}

/// Returns the largest of `indices` (0 if empty). Vectorized: it runs once per vertex binding
/// over data the backend is about to copy or read anyway.
pub fn maxIndex(indices: []const u32) u32 {
    const lanes = 16;
    var acc: @Vector(lanes, u32) = @splat(0);
    var i: usize = 0;
    while (i + lanes <= indices.len) : (i += lanes) {
        const v: @Vector(lanes, u32) = indices[i..][0..lanes].*;
        acc = @max(acc, v);
    }
    var max = @reduce(.Max, acc);
    for (indices[i..]) |x| max = @max(max, x);
    return max;
}

test maxIndex {
    try std.testing.expectEqual(@as(u32, 0), maxIndex(&.{}));
    try std.testing.expectEqual(@as(u32, 7), maxIndex(&.{ 3, 7, 1 }));
    var big: [37]u32 = undefined;
    for (&big, 0..) |*x, i| x.* = @intCast(i);
    try std.testing.expectEqual(@as(u32, 36), maxIndex(&big));
    big[5] = 1000;
    try std.testing.expectEqual(@as(u32, 1000), maxIndex(&big));
    big[36] = 0xFFFF_FFFF;
    try std.testing.expectEqual(@as(u32, 0xFFFF_FFFF), maxIndex(&big));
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
    active_index_count_in: ?u32,
    diag: *Diag,
) Error!ValidatedBatch {
    return validateBatchEx(gpa, be, batch, active_index_count_in, null, diag);
}

pub fn validateBatchEx(
    gpa: Allocator,
    be: anytype,
    batch: *const abi.Batch,
    active_index_count_in: ?u32,
    active_quad_count_in: ?u32,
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
    const check_shared_arena = comptime hasSharedArenaQuery(@TypeOf(be));
    const check_max_image = comptime hasMaxImageSize(@TypeOf(be));
    var image_delta: SmallDeltaMap(u32, ImageDelta, 16) = .{};
    defer image_delta.deinit(gpa);
    var shader_disposed: SmallDeltaMap(u32, void, 8) = .{};
    defer shader_disposed.deinit(gpa);
    var surface_cache: SurfaceCache = .{};
    defer surface_cache.deinit(gpa);

    var sim_index_count = active_index_count_in;
    var sim_quad_count = active_quad_count_in;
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
                // The indices to check against the vertex count, when the CPU can read them.
                var indices: ?[]const u32 = null;
                if ((hdr.flags & abi.vertices_shared_arena) == 0) {
                    if (cmd.vertex_float_count > 0) {
                        if (cmd.data.host.vertices_addr == 0) {
                            return fail(diag, cmd_idx, op_name, offset, "null vertices pointer");
                        }
                        if (cmd.data.host.vertices_addr % @alignOf(f32) != 0) {
                            return fail(diag, cmd_idx, op_name, offset, "unaligned vertices pointer");
                        }
                        const v_bytes = std.math.mul(u32, cmd.vertex_float_count, @sizeOf(f32)) catch {
                            return fail(diag, cmd_idx, op_name, offset, "vertices byte length overflow");
                        };
                        _ = std.math.add(usize, cmd.data.host.vertices_addr, v_bytes) catch {
                            return fail(diag, cmd_idx, op_name, offset, "vertices pointer address overflow");
                        };
                    }
                    if (cmd.index_count > 0) {
                        if (cmd.data.host.indices_addr == 0) {
                            return fail(diag, cmd_idx, op_name, offset, "null indices pointer");
                        }
                        if (cmd.data.host.indices_addr % @alignOf(u32) != 0) {
                            return fail(diag, cmd_idx, op_name, offset, "unaligned indices pointer");
                        }
                        const i_bytes = std.math.mul(u32, cmd.index_count, @sizeOf(u32)) catch {
                            return fail(diag, cmd_idx, op_name, offset, "indices byte length overflow");
                        };
                        _ = std.math.add(usize, cmd.data.host.indices_addr, i_bytes) catch {
                            return fail(diag, cmd_idx, op_name, offset, "indices pointer address overflow");
                        };
                        const p: [*]const u32 = @ptrFromInt(cmd.data.host.indices_addr);
                        indices = p[0..cmd.index_count];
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
                    if (check_shared_arena and sh.v_bytes > 0 and sh.i_bytes > 0) {
                        const arena = be.activeSharedArenaInfo();
                        if (arena.arena_id == 0 or arena.capacity == 0 or sh.arena_id != arena.arena_id) {
                            diag.print("SET_VERTICES: invalid or stale shared upload arena_id {d}", .{sh.arena_id});
                            return error.InvalidArgument;
                        }
                        const v_align = @max(upload_arena.default_vertex_alignment, arena.vertex_alignment);
                        if (!upload_arena.validateSharedRange(sh.v_offset, sh.v_bytes, v_align, arena.capacity)) {
                            diag.set("SET_VERTICES: shared vertex slice misaligned or out of arena bounds");
                            return error.InvalidArgument;
                        }
                        if (!upload_arena.validateSharedRange(sh.i_offset, sh.i_bytes, @alignOf(u32), arena.capacity)) {
                            diag.set("SET_VERTICES: shared index slice misaligned or out of arena bounds");
                            return error.InvalidArgument;
                        }
                        if (arena.cpu_base) |base| {
                            if (@intFromPtr(base) % @alignOf(u32) == 0) {
                                const p: [*]const u32 = @ptrCast(@alignCast(base + sh.i_offset));
                                indices = p[0..cmd.index_count];
                            }
                        }
                    }
                }
                if (cmd.vertex_float_count > 0 and cmd.index_count > 0) {
                    // Draw ranges are checked against index_count, so every index a draw can
                    // reach is checked here, once per binding: an index past the last vertex
                    // would make the GPU fetch outside the vertex buffer.
                    if (indices) |idx| {
                        const vertex_count = cmd.vertex_float_count / abi.vertex_floats;
                        const max = maxIndex(idx);
                        if (max >= vertex_count) {
                            diag.print("SET_VERTICES: index {d} out of range for {d} vertices", .{ max, vertex_count });
                            return error.InvalidArgument;
                        }
                    }
                    if (sim_index_count != null) sim_index_count = cmd.index_count;
                }
            },
            .new_image => {
                if (hdr.size != @sizeOf(abi.CmdNewImage)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid NEW_IMAGE record size");
                }
                if ((hdr.flags & ~abi.image_flag_depth) != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown NEW_IMAGE flags");
                }
                const fmt: abi.PixelFormat = switch (hdr.aux) {
                    @backingInt(abi.PixelFormat.rgba8) => .rgba8,
                    @backingInt(abi.PixelFormat.a8) => .a8,
                    else => return fail(diag, cmd_idx, op_name, offset, "unknown pixel format"),
                };
                const cmd: *const abi.CmdNewImage = @ptrCast(rec_ptr);
                if (cmd.id == 0) {
                    diag.set("NEW_IMAGE: image id must not be 0");
                    return error.InvalidArgument;
                }
                if (cmd.width == 0 or cmd.height == 0) {
                    diag.print("NEW_IMAGE: invalid dimensions {d}x{d}", .{ cmd.width, cmd.height });
                    return error.InvalidArgument;
                }
                const eff_iw = if (cmd.internal_width > 0) cmd.internal_width else cmd.width;
                const eff_ih = if (cmd.internal_height > 0) cmd.internal_height else cmd.height;
                if (eff_iw < cmd.width or eff_ih < cmd.height) {
                    diag.print("NEW_IMAGE: internal dimensions {d}x{d} smaller than logical {d}x{d}", .{
                        eff_iw, eff_ih, cmd.width, cmd.height,
                    });
                    return error.InvalidArgument;
                }
                if (check_max_image) {
                    const max_dim = be.maxImageSize();
                    if (cmd.width > max_dim or cmd.height > max_dim or eff_iw > max_dim or eff_ih > max_dim) {
                        diag.print("NEW_IMAGE: dimensions {d}x{d} (internal {d}x{d}) exceed max {d}", .{
                            cmd.width, cmd.height, eff_iw, eff_ih, max_dim,
                        });
                        return error.InvalidArgument;
                    }
                }
                if (check_handles) {
                    if (isImageLive(be, &image_delta, cmd.id)) {
                        diag.print("NEW_IMAGE: duplicate image id {d}", .{cmd.id});
                        return error.DuplicateHandle;
                    }
                    try image_delta.put(gpa, cmd.id, .{ .created = .{
                        .internal_width = eff_iw,
                        .internal_height = eff_ih,
                        .format = fmt,
                        .is_screen = false,
                        .surface_handle = 0,
                    } });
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
                if (check_max_image) {
                    const max_dim = be.maxImageSize();
                    if (cmd.width > max_dim or cmd.height > max_dim) {
                        diag.print("NEW_SCREEN_IMAGE: dimensions {d}x{d} exceed max {d}", .{
                            cmd.width, cmd.height, max_dim,
                        });
                        return error.InvalidArgument;
                    }
                }
                if (check_handles) {
                    if (!try surface_cache.isLive(gpa, be, cmd.surface_handle)) {
                        diag.print("NEW_SCREEN_IMAGE: unknown surface handle 0x{x}", .{cmd.surface_handle});
                        return error.UnknownHandle;
                    }
                    if (isImageLive(be, &image_delta, cmd.id)) {
                        diag.print("NEW_SCREEN_IMAGE: duplicate image id {d}", .{cmd.id});
                        return error.DuplicateHandle;
                    }
                    try image_delta.put(gpa, cmd.id, .{ .created = .{
                        .internal_width = cmd.width,
                        .internal_height = cmd.height,
                        .format = .rgba8,
                        .is_screen = true,
                        .surface_handle = cmd.surface_handle,
                    } });
                }
                new_image_count += 1;
            },
            .dispose_image => {
                if (hdr.size != @sizeOf(abi.CmdDisposeImage)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid DISPOSE_IMAGE record size");
                }
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown DISPOSE_IMAGE flags");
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
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown DISPOSE_SHADER flags");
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
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown DISPOSE_SURFACE flags");
                }
                const cmd: *const abi.CmdDisposeSurface = @ptrCast(rec_ptr);
                if (check_handles and cmd.surface_handle != 0) {
                    try surface_cache.markDisposed(gpa, cmd.surface_handle);
                }
            },
            .write_pixels => {
                if (hdr.size < @sizeOf(abi.CmdWritePixels)) {
                    return fail(diag, cmd_idx, op_name, offset, "truncated WRITE_PIXELS record");
                }
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown WRITE_PIXELS flags");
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
                    switch (lookupLiveImage(be, &image_delta, cmd.image_id)) {
                        .missing => {
                            diag.print("WRITE_PIXELS: unknown image id {d}", .{cmd.image_id});
                            return error.UnknownHandle;
                        },
                        .live_no_meta => {},
                        .live => |meta| {
                            if (meta.is_screen) {
                                diag.set("WRITE_PIXELS: cannot write pixels to a screen image");
                                return error.InvalidArgument;
                            }
                            if (meta.is_external) {
                                diag.set("WRITE_PIXELS: cannot write pixels to a read-only external image");
                                return error.InvalidArgument;
                            }
                            _ = try pixel_regions.validateWriteRegions(
                                regions,
                                meta.internal_width,
                                meta.internal_height,
                                meta.format.bytesPerPixel(),
                                hdr.aux,
                                "replayer",
                                diag,
                            );
                        },
                    }
                }
            },
            .draw_triangles, .draw_quads => {
                const is_quads = (op == .draw_quads);
                if (hdr.size < @sizeOf(abi.CmdDrawTriangles)) {
                    return fail(diag, cmd_idx, op_name, offset, if (is_quads) "truncated DRAW_QUADS record" else "truncated DRAW_TRIANGLES record");
                }
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, if (is_quads) "unknown DRAW_QUADS flags" else "unknown DRAW_TRIANGLES flags");
                }
                const cmd: *const abi.CmdDrawTriangles = @ptrCast(rec_ptr);
                const expected: u64 = @sizeOf(abi.CmdDrawTriangles) +
                    @as(u64, cmd.region_count) * @sizeOf(abi.DrawRegion);
                if (expected != hdr.size) {
                    return fail(diag, cmd_idx, op_name, offset, if (is_quads) "DRAW_QUADS size does not match region_count" else "DRAW_TRIANGLES size does not match region_count");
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
                if (!cmd.blend.isValid()) {
                    return fail(diag, cmd_idx, op_name, offset, if (is_quads) "DRAW_QUADS invalid blend" else "DRAW_TRIANGLES invalid blend");
                }
                if (!cmd.render_state.isValid()) {
                    return fail(diag, cmd_idx, op_name, offset, if (is_quads) "DRAW_QUADS invalid render_state" else "DRAW_TRIANGLES invalid render_state");
                }

                const regions_ptr: [*]align(4) const abi.DrawRegion = @ptrCast(
                    @as([*]align(4) const u8, @alignCast(rec_ptr + @sizeOf(abi.CmdDrawTriangles))),
                );
                const regions = regions_ptr[0..cmd.region_count];
                var running_count: u32 = cmd.index_offset;
                var has_draw = false;
                for (regions) |r| {
                    running_count = std.math.add(u32, running_count, r.index_count) catch {
                        return fail(diag, cmd_idx, op_name, offset, if (is_quads) "DRAW_QUADS quad_offset + quad_count overflow" else "DRAW_TRIANGLES index_offset + index_count overflow");
                    };
                    if (r.index_count > 0) has_draw = true;
                }
                if (is_quads) {
                    if (sim_quad_count) |active_count| {
                        if (has_draw) {
                            if (active_count == 0) {
                                diag.set("drawQuads: no active quads set");
                                return error.InvalidArgument;
                            }
                            if (running_count > active_count) {
                                diag.print("drawQuads: quad range {d} exceeds active quad count {d}", .{
                                    running_count,
                                    active_count,
                                });
                                return error.InvalidArgument;
                            }
                        }
                    }
                } else if (sim_index_count) |active_count| {
                    if (has_draw) {
                        if (active_count == 0) {
                            diag.set("drawTriangles: no active vertices/indices set");
                            return error.InvalidArgument;
                        }
                        if (running_count > active_count) {
                            diag.print("drawTriangles: index range {d} exceeds active index count {d}", .{
                                running_count,
                                active_count,
                            });
                            return error.InvalidArgument;
                        }
                    }
                }
                for (cmd.src_ids) |src_id| {
                    if (src_id != 0 and src_id == cmd.dst_id) {
                        diag.set("draw: destination and source images must be different");
                        return error.InvalidArgument;
                    }
                }
                if (check_handles) {
                    switch (lookupLiveImage(be, &image_delta, cmd.dst_id)) {
                        .missing => {
                            diag.print("draw: unknown dst image {d}", .{cmd.dst_id});
                            return error.UnknownHandle;
                        },
                        .live_no_meta => {},
                        .live => |dst_meta| {
                            if (dst_meta.is_external) {
                                diag.print("draw: dst image {d} is a read-only external image", .{cmd.dst_id});
                                return error.InvalidArgument;
                            }
                            if (dst_meta.is_screen and !try surface_cache.isLive(gpa, be, dst_meta.surface_handle)) {
                                diag.print("draw: dst screen image {d} references disposed surface 0x{x}", .{
                                    cmd.dst_id,
                                    dst_meta.surface_handle,
                                });
                                return error.UnknownHandle;
                            }
                        },
                    }
                    if (!isShaderLive(be, &shader_disposed, cmd.shader_id)) {
                        diag.print("draw: unknown shader {d}", .{cmd.shader_id});
                        return error.UnknownHandle;
                    }
                    for (cmd.src_ids) |src_id| {
                        if (src_id == 0) continue;
                        switch (lookupLiveImage(be, &image_delta, src_id)) {
                            .missing => {
                                diag.print("draw: unknown src image {d}", .{src_id});
                                return error.UnknownHandle;
                            },
                            .live_no_meta => {},
                            .live => |src_meta| {
                                if (src_meta.is_screen and !try surface_cache.isLive(gpa, be, src_meta.surface_handle)) {
                                    diag.print("draw: src screen image {d} references disposed surface 0x{x}", .{
                                        src_id,
                                        src_meta.surface_handle,
                                    });
                                    return error.UnknownHandle;
                                }
                            },
                        }
                    }
                }
            },
            .set_quads => {
                if (hdr.size != @sizeOf(abi.CmdSetQuads)) {
                    return fail(diag, cmd_idx, op_name, offset, "invalid SET_QUADS record size");
                }
                if ((hdr.flags & ~abi.quads_shared_arena) != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown SET_QUADS flags");
                }
                const cmd: *const RawCmdSetQuads = @ptrCast(rec_ptr);
                if ((hdr.flags & abi.quads_shared_arena) == 0) {
                    if (cmd.quad_count > 0) {
                        if (cmd.data.host.quads_addr == 0) {
                            return fail(diag, cmd_idx, op_name, offset, "null quads pointer");
                        }
                        if (cmd.data.host.quads_addr % @alignOf(abi.QuadInstance) != 0) {
                            return fail(diag, cmd_idx, op_name, offset, "unaligned quads pointer");
                        }
                        const q_bytes = std.math.mul(u32, cmd.quad_count, @sizeOf(abi.QuadInstance)) catch {
                            return fail(diag, cmd_idx, op_name, offset, "quads byte length overflow");
                        };
                        _ = std.math.add(usize, cmd.data.host.quads_addr, q_bytes) catch {
                            return fail(diag, cmd_idx, op_name, offset, "quads pointer address overflow");
                        };
                    }
                } else {
                    const sh = cmd.data.shared;
                    const expected_bytes: u64 = @as(u64, cmd.quad_count) * @sizeOf(abi.QuadInstance);
                    if (sh.bytes != expected_bytes) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_QUADS shared bytes mismatch");
                    }
                    _ = std.math.add(u32, sh.offset, sh.bytes) catch {
                        return fail(diag, cmd_idx, op_name, offset, "SET_QUADS offset + bytes overflow");
                    };
                    if (sh.offset % @alignOf(abi.QuadInstance) != 0) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_QUADS unaligned offset");
                    }
                    if (cmd.quad_count > 0 and sh.arena_id == 0) {
                        return fail(diag, cmd_idx, op_name, offset, "SET_QUADS shared arena_id must not be 0");
                    }
                    if (check_shared_arena and sh.bytes > 0) {
                        const arena = be.activeSharedArenaInfo();
                        if (arena.arena_id == 0 or arena.capacity == 0 or sh.arena_id != arena.arena_id) {
                            diag.print("SET_QUADS: invalid or stale shared upload arena_id {d}", .{sh.arena_id});
                            return error.InvalidArgument;
                        }
                        const q_align = @max(upload_arena.default_vertex_alignment, arena.vertex_alignment);
                        if (!upload_arena.validateSharedRange(sh.offset, sh.bytes, q_align, arena.capacity)) {
                            diag.set("SET_QUADS: shared quad slice misaligned or out of arena bounds");
                            return error.InvalidArgument;
                        }
                    }
                }
                if (cmd.quad_count > 0) {
                    if (sim_quad_count != null) sim_quad_count = cmd.quad_count;
                }
            },
            .set_damage => {
                if (hdr.size < @sizeOf(abi.CmdSetDamage)) {
                    return fail(diag, cmd_idx, op_name, offset, "truncated SET_DAMAGE record");
                }
                if (hdr.flags != 0) {
                    return fail(diag, cmd_idx, op_name, offset, "unknown SET_DAMAGE flags");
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
                    if (!try surface_cache.isLive(gpa, be, cmd.surface_handle)) {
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
    active_index_count: ?*u32,
    undo: ?*HandleUndo,
    diag: *Diag,
) Error!void {
    return executeBatchEx(be, validated, active_index_count, null, undo, diag);
}

pub fn executeBatchEx(
    be: anytype,
    validated: *const ValidatedBatch,
    active_index_count: ?*u32,
    active_quad_count: ?*u32,
    undo: ?*HandleUndo,
    diag: *Diag,
) Error!void {
    const Be = @typeInfo(@TypeOf(be)).pointer.child;
    const has_surface_screen_id = comptime @hasDecl(Be, "surfaceScreenImageId");
    const has_quads = comptime @hasDecl(Be, "setQuads") and @hasDecl(Be, "setQuadsShared") and @hasDecl(Be, "drawQuads");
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
                        if (active_index_count) |cnt| cnt.* = cmd.index_count;
                    }
                } else {
                    const sh = cmd.data.shared;
                    try be.setVerticesShared(sh.arena_id, sh.v_offset, sh.v_bytes, sh.i_offset, sh.i_bytes, diag);
                    if (sh.v_bytes > 0 and sh.i_bytes > 0) {
                        if (active_index_count) |cnt| cnt.* = cmd.index_count;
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
                const prev_screen_id: u32 = if (has_surface_screen_id)
                    be.surfaceScreenImageId(cmd.surface_handle)
                else
                    0;
                try be.newScreenImage(cmd.id, cmd.surface_handle, cmd.width, cmd.height, diag);
                if (undo) |u| u.recordNewScreenImageAssumeCapacity(cmd.id, cmd.surface_handle, prev_screen_id);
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
            .draw_triangles, .draw_quads => {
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
                if (op == .draw_quads) {
                    if (comptime has_quads) {
                        try be.drawQuads(&dc, diag);
                    } else {
                        diag.set("drawQuads unsupported by backend");
                        return error.Unsupported;
                    }
                } else {
                    try be.drawTriangles(&dc, diag);
                }
            },
            .set_quads => {
                const cmd: *const RawCmdSetQuads = @ptrCast(rec_ptr);
                if (comptime !has_quads) {
                    diag.set("setQuads unsupported by backend");
                    return error.Unsupported;
                } else if ((hdr.flags & abi.quads_shared_arena) == 0) {
                    const quads: []const abi.QuadInstance = if (cmd.quad_count == 0)
                        &.{}
                    else blk: {
                        const p: [*]const abi.QuadInstance = @ptrFromInt(cmd.data.host.quads_addr);
                        break :blk p[0..cmd.quad_count];
                    };
                    try be.setQuads(quads, diag);
                    if (quads.len > 0) {
                        if (active_quad_count) |cnt| cnt.* = cmd.quad_count;
                    }
                } else {
                    const sh = cmd.data.shared;
                    try be.setQuadsShared(sh.arena_id, sh.offset, sh.bytes, diag);
                    if (sh.bytes > 0) {
                        if (active_quad_count) |cnt| cnt.* = cmd.quad_count;
                    }
                }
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

/// Validates (Pass 1) and replays (Pass 2) `batch` into `be`, tracking `active_index_count` and
/// rolling back newly created image handles if Pass 2 fails.
pub fn replayWithState(
    gpa: Allocator,
    be: anytype,
    batch: *const abi.Batch,
    active_index_count: ?*u32,
    diag: *Diag,
) Error!void {
    const cnt_in: ?u32 = if (active_index_count) |cnt| cnt.* else null;
    const validated = try validateBatch(gpa, be, batch, cnt_in, diag);
    var undo: HandleUndo = .{};
    defer undo.deinit(gpa);
    try undo.ensureCapacity(gpa, validated.new_image_count);
    executeBatch(be, &validated, active_index_count, &undo, diag) catch |err| {
        if (active_index_count) |cnt| cnt.* = 0;
        _ = undo.rollback(be);
        return err;
    };
}
