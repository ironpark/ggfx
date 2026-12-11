const std = @import("std");
const Allocator = std.mem.Allocator;
const mtl = @import("mtl.zig");
const errors = @import("../errors.zig");
const Error = errors.Error;

/// Alignment of sub-allocations in the upload staging buffer (16 bytes).
pub const upload_alignment: usize = 16;

/// Minimum offset alignment for constant-address-space uniform buffers on macOS GPUs
/// (256 bytes on Intel/AMD; Apple Silicon accepts smaller).
pub const uniform_buffer_alignment: usize = 256;

/// Minimum staging buffer size for frame uploads (256 KiB).
pub const min_upload_buffer_bytes: usize = 256 << 10;

/// How many frames a pooled buffer may go unused before eviction.
pub const max_idle_buffer_frames: u64 = 120;

/// Maximum total bytes retained across unused pooled buffers (64 MiB).
pub const max_pooled_buffer_bytes: usize = 64 << 20;

/// Maximum number of buffers kept in the pool.
pub const max_pooled_buffers: usize = 256;

/// Maximum factor above requested power-of-two size a reused buffer may have.
pub const max_buffer_waste: usize = 4;

/// Minimum upper bound for reuse matching (64 KiB).
pub const min_reused_buffer_bytes: usize = 64 << 10;

pub inline fn alignUp(n: usize, alignment: usize) usize {
    return (n + alignment - 1) & ~(alignment - 1);
}

pub inline fn alignUploadOffset(n: usize) usize {
    return alignUp(n, upload_alignment);
}

pub inline fn nextPowerOf2(n: usize) usize {
    if (n <= 1) return 1;
    return std.math.ceilPowerOfTwo(usize, n) catch n;
}

/// Number of power-of-two size buckets tracked via a `u64` occupancy bitmask.
pub const num_buckets: usize = 64;

pub inline fn bucketForLength(length: usize) u6 {
    const n: usize = @max(length, 1);
    return @intCast(std.math.log2_int(usize, n));
}

pub inline fn bitRangeMask(lo: u6, hi: u6) u64 {
    if (lo > hi) return 0;
    const hi_mask: u64 = if (hi == 63) std.math.maxInt(u64) else (@as(u64, 1) << (hi + 1)) - 1;
    const lo_mask: u64 = (@as(u64, 1) << lo) - 1;
    return hi_mask & ~lo_mask;
}

pub fn GenericBufferPool(comptime Buf: type) type {
    return struct {
        const Self = @This();

        pub const Entry = struct {
            buf: Buf,
            frame: u64,
        };

        buckets: [num_buckets]std.ArrayList(Entry) = @splat(.empty),
        non_empty_mask: u64 = 0,
        count: usize = 0,
        bytes: usize = 0,

        pub fn deinit(self: *Self, gpa: Allocator) void {
            self.clear(gpa);
        }

        /// Releases every idle pooled buffer and frees bucket storage, leaving the pool ready for reuse.
        pub fn clear(self: *Self, gpa: Allocator) void {
            for (&self.buckets) |*bucket| {
                for (bucket.items) |entry| {
                    entry.buf.release();
                }
                bucket.clearAndFree(gpa);
            }
            self.non_empty_mask = 0;
            self.count = 0;
            self.bytes = 0;
        }

        pub fn put(self: *Self, gpa: Allocator, buf: Buf, frame: u64) void {
            if (buf.isNull()) return;
            if (buf.length == 0) {
                buf.release();
                return;
            }
            const b = bucketForLength(buf.length);
            self.buckets[b].append(gpa, .{ .buf = buf, .frame = frame }) catch {
                // OOM while pooling: release immediately rather than leaking the Metal buffer.
                buf.release();
                return;
            };
            self.non_empty_mask |= (@as(u64, 1) << b);
            self.count += 1;
            self.bytes += buf.length;
        }

        /// O(1) best-fit lookup across 64 power-of-two size buckets using `u64` bitmask + `@ctz`.
        pub fn get(self: *Self, length: usize) ?Buf {
            if (self.non_empty_mask == 0) return null;
            const req = @max(length, 1);
            const scaled = if (std.math.ceilPowerOfTwo(usize, req)) |pow2|
                std.math.mul(usize, pow2, max_buffer_waste) catch std.math.maxInt(usize)
            else |_|
                std.math.maxInt(usize);
            const limit = @max(scaled, min_reused_buffer_bytes);

            // Start from `bucketForLength(req)` so non-power-of-two buffers in the same
            // bucket with `buf.length >= req` are not skipped in favor of a larger bucket.
            const min_b = bucketForLength(req);
            const max_b = bucketForLength(limit);
            var candidates = self.non_empty_mask & bitRangeMask(min_b, max_b);
            while (candidates != 0) {
                const b: u6 = @intCast(@ctz(candidates));
                if (self.popMatchingFromBucket(b, req, limit)) |chosen| {
                    return chosen;
                }
                candidates &= candidates - 1;
            }
            return null;
        }

        pub fn evict(self: *Self, frame: u64) void {
            var newest: u64 = 0;
            var mask = self.non_empty_mask;
            while (mask != 0) : (mask &= mask - 1) {
                const b: u6 = @intCast(@ctz(mask));
                const list = &self.buckets[b];
                var i: usize = 0;
                while (i < list.items.len) {
                    const entry = list.items[i];
                    if (frame > entry.frame and (frame - entry.frame) > max_idle_buffer_frames) {
                        entry.buf.release();
                        self.removeSwapInBucket(b, i);
                        continue;
                    }
                    if (entry.frame > newest) newest = entry.frame;
                    i += 1;
                }
            }

            while (self.bytes > max_pooled_buffer_bytes or self.count > max_pooled_buffers) {
                var victim_bucket: ?u6 = null;
                var victim_idx: usize = 0;
                var victim_frame: u64 = 0;
                var victim_len: usize = 0;

                var m = self.non_empty_mask;
                while (m != 0) : (m &= m - 1) {
                    const b: u6 = @intCast(@ctz(m));
                    for (self.buckets[b].items, 0..) |entry, idx| {
                        if (entry.frame == newest) continue;
                        if (victim_bucket == null or
                            entry.frame < victim_frame or
                            (entry.frame == victim_frame and entry.buf.length > victim_len))
                        {
                            victim_bucket = b;
                            victim_idx = idx;
                            victim_frame = entry.frame;
                            victim_len = entry.buf.length;
                        }
                    }
                }
                const vb = victim_bucket orelse break;
                self.buckets[vb].items[victim_idx].buf.release();
                self.removeSwapInBucket(vb, victim_idx);
            }
        }

        fn popMatchingFromBucket(self: *Self, b: u6, min_len: usize, max_len: usize) ?Buf {
            const list = &self.buckets[b];
            if (list.items.len == 0) return null;
            // Fast path: power-of-two buffers in bucket `b` all share exact length `1 << b`.
            const last_idx = list.items.len - 1;
            const last = list.items[last_idx].buf;
            if (last.length >= min_len and last.length <= max_len) {
                self.removeSwapInBucket(b, last_idx);
                return last;
            }
            // Fallback for non-power-of-two buffers: pick smallest valid entry in this bucket.
            var best: ?usize = null;
            for (list.items, 0..) |entry, i| {
                if (entry.buf.length < min_len or entry.buf.length > max_len) continue;
                if (best == null or entry.buf.length < list.items[best.?].buf.length) {
                    best = i;
                }
            }
            const idx = best orelse return null;
            const chosen = list.items[idx].buf;
            self.removeSwapInBucket(b, idx);
            return chosen;
        }

        fn removeSwapInBucket(self: *Self, b: u6, idx: usize) void {
            const list = &self.buckets[b];
            self.bytes -= list.items[idx].buf.length;
            self.count -= 1;
            _ = list.swapRemove(idx);
            if (list.items.len == 0) {
                self.non_empty_mask &= ~(@as(u64, 1) << b);
            }
        }
    };
}

/// 64-bucket bitmask power-of-two Metal buffer pool matching Go `bufferpool_darwin.go`.
pub const BufferPool = GenericBufferPool(mtl.Buffer);
pub const PooledBuffer = BufferPool.Entry;

/// Command buffers and transient GPU buffers owned by one submission: the work encoded into a
/// single command buffer, from the moment it opens until it is committed. `epoch` identifies the
/// submission; `frame` is the frame it was sealed in, used to age its buffers in the idle pool.
pub const FrameResources = struct {
    epoch: u64 = 0,
    frame: u64 = 0,
    cbs: std.ArrayList(mtl.CommandBuffer) = .empty,
    buffers: std.ArrayList(mtl.Buffer) = .empty,

    pub fn deinit(self: *FrameResources, gpa: Allocator) void {
        for (self.cbs.items) |cb| cb.release();
        for (self.buffers.items) |b| b.release();
        self.cbs.deinit(gpa);
        self.buffers.deinit(gpa);
    }

    pub fn clearKeepingCapacity(self: *FrameResources) void {
        self.cbs.clearRetainingCapacity();
        self.buffers.clearRetainingCapacity();
    }
};

/// Manages per-submission command buffers, transient buffer pooling, and upload staging.
///
/// Every tracked command buffer and every transient buffer belongs to a submission record.
/// The newest record is open while its command buffer is being encoded; `sealSubmission`
/// closes it when the command buffer is committed, so `gc` can recycle it as soon as it and
/// every earlier record completed on the GPU. Retention is therefore bounded by the work in
/// flight, not by frame boundaries: a headless loop of intermediate submits (ReadPixels,
/// target switches) that never ends a frame reclaims as it goes. Buffers that later commands
/// of the same frame may still read (the upload buffer being sub-allocated, the bound
/// vertex/index/quad buffers) are carried forward into the next open record instead.
pub const ResourceRing = struct {
    device: mtl.Device,
    /// Frame counter: advances on every non-intermediate batch end and on trim. Ages idle
    /// pooled buffers and scopes upload-buffer sub-allocation.
    frame: u64 = 0,
    /// Submission counter: advances each time the open record is sealed.
    epoch: u64 = 0,
    in_flight: std.ArrayList(*FrameResources) = .empty,
    spare_frames: std.ArrayList(*FrameResources) = .empty,
    unused_buffers: BufferPool = .{},

    upload_buffer: mtl.Buffer = .{},
    upload_frame: u64 = 0,
    upload_offset: usize = 0,

    pub fn init(device: mtl.Device) ResourceRing {
        return .{ .device = device };
    }

    pub fn deinit(self: *ResourceRing, gpa: Allocator) void {
        // Wait for all committed in-flight command buffers before releasing resources.
        self.waitAllInFlight();
        for (self.in_flight.items) |r| {
            r.deinit(gpa);
            gpa.destroy(r);
        }
        self.in_flight.deinit(gpa);

        for (self.spare_frames.items) |r| {
            r.deinit(gpa);
            gpa.destroy(r);
        }
        self.spare_frames.deinit(gpa);

        self.unused_buffers.deinit(gpa);
        self.upload_buffer = .{};
        self.upload_offset = 0;
    }

    fn takeSpareRecord(self: *ResourceRing, gpa: Allocator) Error!*FrameResources {
        if (self.spare_frames.pop()) |r| return r;
        const r = gpa.create(FrameResources) catch return error.OutOfMemory;
        r.* = .{};
        return r;
    }

    fn recycleRecord(self: *ResourceRing, gpa: Allocator, rec: *FrameResources) void {
        rec.clearKeepingCapacity();
        self.spare_frames.append(gpa, rec) catch {
            rec.deinit(gpa);
            gpa.destroy(rec);
        };
    }

    /// Returns the open submission record, opening one if the newest record was sealed.
    pub fn openRecord(self: *ResourceRing, gpa: Allocator) Error!*FrameResources {
        const len = self.in_flight.items.len;
        if (len > 0 and self.in_flight.items[len - 1].epoch == self.epoch) {
            return self.in_flight.items[len - 1];
        }
        self.in_flight.ensureUnusedCapacity(gpa, 1) catch return error.OutOfMemory;
        const rec = try self.takeSpareRecord(gpa);
        rec.epoch = self.epoch;
        rec.frame = self.frame;
        self.in_flight.appendAssumeCapacity(rec);
        return rec;
    }

    pub fn trackCommandBuffer(self: *ResourceRing, gpa: Allocator, cb: mtl.CommandBuffer) Error!void {
        const rec = try self.openRecord(gpa);
        rec.cbs.append(gpa, cb) catch return error.OutOfMemory;
        cb.retain();
    }

    fn isLive(self: *const ResourceRing, buf: mtl.Buffer, live: []const mtl.Buffer) bool {
        if (self.upload_frame == self.frame and !self.upload_buffer.isNull() and buf.id == self.upload_buffer.id) {
            return true;
        }
        for (live) |l| {
            if (!l.isNull() and l.id == buf.id) return true;
        }
        return false;
    }

    /// Seals the open submission record once its command buffer has been committed, so `gc`
    /// may recycle it once it completes. Buffers that commands encoded after the commit may
    /// still read — the current frame's upload buffer and the caller's `live` bindings
    /// (vertex/index/quad buffers that survive an intermediate flush) — are carried forward
    /// into a fresh open record. On OOM the record simply stays open (retention grows, never
    /// unsafe).
    pub fn sealSubmission(self: *ResourceRing, gpa: Allocator, live: []const mtl.Buffer) void {
        const len = self.in_flight.items.len;
        if (len == 0) return;
        const open = self.in_flight.items[len - 1];
        if (open.epoch != self.epoch) return;

        var n_live: usize = 0;
        for (open.buffers.items) |b| {
            if (self.isLive(b, live)) n_live += 1;
        }
        if (n_live == 0) {
            open.frame = self.frame;
            self.epoch += 1;
            return;
        }

        self.in_flight.ensureUnusedCapacity(gpa, 1) catch return;
        const next = self.takeSpareRecord(gpa) catch return;
        next.buffers.ensureUnusedCapacity(gpa, n_live) catch {
            self.recycleRecord(gpa, next);
            return;
        };
        var i: usize = 0;
        while (i < open.buffers.items.len) {
            const b = open.buffers.items[i];
            if (self.isLive(b, live)) {
                next.buffers.appendAssumeCapacity(open.buffers.swapRemove(i));
            } else {
                i += 1;
            }
        }
        open.frame = self.frame;
        self.epoch += 1;
        next.epoch = self.epoch;
        next.frame = self.frame;
        self.in_flight.appendAssumeCapacity(next);
    }

    pub fn untrackCommandBuffer(self: *ResourceRing, cb: mtl.CommandBuffer) void {
        if (cb.isNull()) return;
        for (self.in_flight.items) |r| {
            var i: usize = r.cbs.items.len;
            while (i > 0) {
                i -= 1;
                if (r.cbs.items[i].id == cb.id) {
                    const removed = r.cbs.orderedRemove(i);
                    removed.release();
                    return;
                }
            }
        }
    }

    pub fn acquireBuffer(self: *ResourceRing, gpa: Allocator, length: usize) Error!mtl.Buffer {
        const rec = try self.openRecord(gpa);
        rec.buffers.ensureUnusedCapacity(gpa, 1) catch return error.OutOfMemory;
        const req = if (length == 0) 16 else length;
        const buf: mtl.Buffer = self.unused_buffers.get(req) orelse blk: {
            const alloc_len = nextPowerOf2(req);
            const b = self.device.newBufferWithLength(alloc_len, self.device.bufferResourceOptions());
            if (b.isNull()) return error.OutOfMemory;
            break :blk b;
        };
        rec.buffers.appendAssumeCapacity(buf);
        return buf;
    }

    /// Acquires a buffer with standalone ownership (not attached to FrameResources).
    /// Reclaims completed submissions first so recently retired arenas can be reused immediately.
    /// Returns `error.DeviceLost` if a reclaimed command buffer completed with an execution error.
    pub fn acquireStandaloneBuffer(self: *ResourceRing, gpa: Allocator, length: usize) Error!mtl.Buffer {
        try self.gc(gpa);
        const req = if (length == 0) 16 else length;
        if (self.unused_buffers.get(req)) |b| {
            return b;
        }
        const alloc_len = nextPowerOf2(req);
        const b = self.device.newBufferWithLength(alloc_len, self.device.bufferResourceOptions());
        if (b.isNull()) return error.OutOfMemory;
        return b;
    }

    /// Retires a standalone shared upload buffer so it is only returned to the pool after
    /// the most recently submitted command buffer finishes executing on the serial queue.
    /// With `pin_to_open_record` (active VB/IB bindings that survive intermediate flushes) it
    /// joins the open record instead, and `sealSubmission` carries it forward for as long as
    /// the caller reports it live.
    pub fn retireSharedBuffer(self: *ResourceRing, gpa: Allocator, buf: mtl.Buffer, pin_to_open_record: bool) void {
        if (buf.isNull()) return;
        if (pin_to_open_record) {
            if (self.openRecord(gpa)) |cur| {
                cur.buffers.append(gpa, buf) catch {
                    self.waitAllInFlight();
                    buf.release();
                };
                return;
            } else |_| {
                self.waitAllInFlight();
                buf.release();
                return;
            }
        }
        var i: usize = self.in_flight.items.len;
        while (i > 0) {
            i -= 1;
            const r = self.in_flight.items[i];
            if (r.cbs.items.len > 0) {
                r.buffers.append(gpa, buf) catch {
                    self.waitAllInFlight();
                    buf.release();
                };
                return;
            }
        }
        self.unused_buffers.put(gpa, buf, self.frame);
    }

    pub const UploadAlloc = struct {
        buf: mtl.Buffer,
        offset: usize,
    };

    /// Sub-allocates `length` bytes aligned to `alignment` (power of two) from the current frame's upload buffer.
    pub fn uploadSpaceAligned(self: *ResourceRing, gpa: Allocator, length: usize, alignment: usize) Error!UploadAlloc {
        const eff_align = @max(alignment, upload_alignment);
        const aligned_len = alignUploadOffset(length);
        if (!self.upload_buffer.isNull() and self.upload_frame == self.frame) {
            const off = alignUp(self.upload_offset, eff_align);
            if (off >= self.upload_offset and aligned_len <= self.upload_buffer.length and off <= self.upload_buffer.length - aligned_len) {
                self.upload_offset = off + aligned_len;
                return .{ .buf = self.upload_buffer, .offset = off };
            }
        }
        const alloc_len = @max(aligned_len, min_upload_buffer_bytes);
        const buf = try self.acquireBuffer(gpa, alloc_len);
        self.upload_buffer = buf;
        self.upload_frame = self.frame;
        self.upload_offset = aligned_len;
        return .{ .buf = buf, .offset = 0 };
    }

    /// Sub-allocates `length` bytes (16B aligned) from the current frame's upload buffer.
    pub fn uploadSpace(self: *ResourceRing, gpa: Allocator, length: usize) Error!UploadAlloc {
        return self.uploadSpaceAligned(gpa, length, upload_alignment);
    }

    /// Waits for all in-flight command buffers to complete and releases all transient
    /// frame resources and idle pooled buffers, leaving the ring ready for subsequent frames.
    /// Returns true if any in-flight command buffer completed with `.@"error"`.
    pub fn trim(self: *ResourceRing, gpa: Allocator) bool {
        const had_error = self.waitAllInFlightChecked();
        for (self.in_flight.items) |r| {
            r.deinit(gpa);
            gpa.destroy(r);
        }
        self.in_flight.clearAndFree(gpa);
        for (self.spare_frames.items) |r| {
            r.deinit(gpa);
            gpa.destroy(r);
        }
        self.spare_frames.clearAndFree(gpa);
        self.unused_buffers.clear(gpa);
        self.upload_buffer = .{};
        self.upload_offset = 0;
        self.frame += 1;
        self.epoch += 1;
        return had_error;
    }

    pub fn waitAllInFlightChecked(self: *ResourceRing) bool {
        var had_error = false;
        for (self.in_flight.items) |r| {
            for (r.cbs.items) |cb| {
                const st = cb.status();
                const raw = @backingInt(st);
                // Only wait if committed/scheduled (not_enqueued would hang forever).
                if (raw >= @backingInt(mtl.CommandBufferStatus.committed) and
                    raw < @backingInt(mtl.CommandBufferStatus.completed))
                {
                    cb.waitUntilCompleted();
                }
                if (cb.hasError()) {
                    had_error = true;
                }
            }
        }
        return had_error;
    }

    pub fn waitAllInFlight(self: *ResourceRing) void {
        _ = self.waitAllInFlightChecked();
    }

    /// Reclaims the completed FIFO prefix of sealed submissions and evicts old pooled buffers.
    /// Returns `error.DeviceLost` if any reclaimed command buffer completed with `.@"error"`
    /// (GPU execution failure is terminal, matching the Go Metal driver); the reclamation itself
    /// always runs to completion first.
    pub fn gc(self: *ResourceRing, gpa: Allocator) Error!void {
        if (reclaimCompletedPrefix(
            FrameResources,
            BufferPool,
            gpa,
            self.epoch,
            self.frame,
            &self.in_flight,
            &self.spare_frames,
            &self.unused_buffers,
        )) return error.DeviceLost;
    }
};

/// Reclaims the longest completed FIFO prefix of sealed submission records from `in_flight`,
/// returning buffers to `unused_buffers` and moving emptied records to `spare_frames`.
/// Stops at the open record (`open_epoch`) and at the first record with a command buffer that
/// has not completed, so a later record's buffer is never recycled while an earlier one may
/// still be reading it on the GPU. Only `.completed` and `.@"error"` count as done: a sealed
/// record never holds an uncommitted command buffer, and treating one as done would recycle
/// buffers it is about to read.
/// Returns true if any reclaimed command buffer completed with `.@"error"`.
fn reclaimCompletedPrefix(
    comptime FrameRec: type,
    comptime Pool: type,
    gpa: Allocator,
    open_epoch: u64,
    current_frame: u64,
    in_flight: *std.ArrayList(*FrameRec),
    spare_frames: *std.ArrayList(*FrameRec),
    unused_buffers: *Pool,
) bool {
    var had_error = false;
    var reclaimed: usize = 0;
    for (in_flight.items) |r| {
        if (r.epoch == open_epoch) break;
        var all_done = true;
        var rec_error = false;
        for (r.cbs.items) |cb| {
            switch (cb.status()) {
                .completed => {},
                .@"error" => rec_error = true,
                else => {
                    all_done = false;
                    break;
                },
            }
        }
        if (!all_done) break;
        if (rec_error) had_error = true;
        for (r.cbs.items) |cb| cb.release();
        for (r.buffers.items) |b| {
            unused_buffers.put(gpa, b, r.frame);
        }
        r.clearKeepingCapacity();
        spare_frames.append(gpa, r) catch {
            r.deinit(gpa);
            gpa.destroy(r);
        };
        reclaimed += 1;
    }
    if (reclaimed > 0) {
        const rest = in_flight.items.len - reclaimed;
        std.mem.copyForwards(*FrameRec, in_flight.items[0..rest], in_flight.items[reclaimed..]);
        in_flight.items.len = rest;
    }
    unused_buffers.evict(current_frame);
    return had_error;
}

test "BufferPool 64-bucket bitmask selection, waste bounds, and eviction" {
    const Tracker = struct {
        var released_count: usize = 0;
        var released_bytes: usize = 0;
    };
    const MockBuf = struct {
        id: usize = 0,
        length: usize = 0,

        pub fn isNull(self: @This()) bool {
            return self.id == 0;
        }

        pub fn release(self: @This()) void {
            Tracker.released_count += 1;
            Tracker.released_bytes += self.length;
        }
    };
    Tracker.released_count = 0;
    Tracker.released_bytes = 0;

    // Bitmask & bucket index helpers.
    try std.testing.expectEqual(@as(u6, 0), bucketForLength(1));
    try std.testing.expectEqual(@as(u6, 4), bucketForLength(16));
    try std.testing.expectEqual(@as(u6, 16), bucketForLength(64 << 10));
    try std.testing.expectEqual(@as(u64, 0), bitRangeMask(10, 9));
    try std.testing.expectEqual(@as(u64, @as(u64, 1) << 63), bitRangeMask(63, 63));
    try std.testing.expectEqual(std.math.maxInt(u64), bitRangeMask(0, 63));

    const TestPool = GenericBufferPool(MockBuf);
    var pool: TestPool = .{};
    defer pool.deinit(std.testing.allocator);

    // Populate several power-of-two buckets.
    pool.put(std.testing.allocator, .{ .id = 1, .length = 4 << 10 }, 1);
    pool.put(std.testing.allocator, .{ .id = 2, .length = 64 << 10 }, 1);
    pool.put(std.testing.allocator, .{ .id = 3, .length = 128 << 10 }, 1);
    pool.put(std.testing.allocator, .{ .id = 4, .length = 512 << 10 }, 1);
    pool.put(std.testing.allocator, .{ .id = 5, .length = 2 << 20 }, 1);
    try std.testing.expectEqual(@as(usize, 5), pool.count);

    // Small request prefers smallest fitting bucket (4 KiB), then falls back up to 64 KiB floor.
    const b1 = pool.get(3000).?;
    try std.testing.expectEqual(@as(usize, 1), b1.id);
    const b2 = pool.get(3000).?;
    try std.testing.expectEqual(@as(usize, 2), b2.id);
    // 128 KiB exceeds min_reused_buffer_bytes (64 KiB) and 4*4KiB waste limit -> must NOT match.
    try std.testing.expect(pool.get(3000) == null);

    // 128 KiB request can reuse 128 KiB, then 512 KiB (4x waste), but NOT 2 MiB (16x waste).
    const b3 = pool.get(128 << 10).?;
    try std.testing.expectEqual(@as(usize, 3), b3.id);
    const b4 = pool.get(128 << 10).?;
    try std.testing.expectEqual(@as(usize, 4), b4.id);
    try std.testing.expect(pool.get(128 << 10) == null);

    // Idle eviction after max_idle_buffer_frames (frame 1 -> evict at frame 122).
    pool.evict(1 + max_idle_buffer_frames);
    try std.testing.expectEqual(@as(usize, 1), pool.count); // still retained at exact boundary
    pool.evict(1 + max_idle_buffer_frames + 1);
    try std.testing.expectEqual(@as(usize, 0), pool.count);
    try std.testing.expectEqual(@as(u64, 0), pool.non_empty_mask);
    try std.testing.expectEqual(@as(usize, 1), Tracker.released_count);
    try std.testing.expectEqual(@as(usize, 2 << 20), Tracker.released_bytes);

    // Budget eviction: exceed 64 MiB across older frame 10 vs newest frame 11.
    pool.put(std.testing.allocator, .{ .id = 10, .length = 32 << 20 }, 10);
    pool.put(std.testing.allocator, .{ .id = 11, .length = 16 << 20 }, 10);
    pool.put(std.testing.allocator, .{ .id = 12, .length = 32 << 20 }, 11);
    pool.evict(12);
    // Largest buffer from oldest frame (32 MiB @ frame 10) should be evicted first, leaving 48 MiB <= 64 MiB.
    try std.testing.expectEqual(@as(usize, 48 << 20), pool.bytes);
    try std.testing.expectEqual(@as(usize, 2), pool.count);

    // Non-PoT reuse: bucket 12 holds [4096..8191]. A 6000B buffer in bucket 12 must satisfy
    // get(5000) before falling back to an 8192B buffer in bucket 13, while 4096B is skipped.
    pool.put(std.testing.allocator, .{ .id = 20, .length = 4096 }, 12);
    pool.put(std.testing.allocator, .{ .id = 21, .length = 6000 }, 12);
    pool.put(std.testing.allocator, .{ .id = 22, .length = 8192 }, 12);
    const non_pot = pool.get(5000).?;
    try std.testing.expectEqual(@as(usize, 21), non_pot.id);
    const pot_fallback = pool.get(5000).?;
    try std.testing.expectEqual(@as(usize, 22), pot_fallback.id);
    // Remaining 4096B in bucket 12 is too small for 5000B.
    try std.testing.expect(pool.get(5000) == null);
    const exact_small = pool.get(4096).?;
    try std.testing.expectEqual(@as(usize, 20), exact_small.id);

    // Overflow-range length (> max power-of-two representable in usize) must not panic and
    // must match a fitting buffer in the top bucket.
    const huge_req: usize = (@as(usize, 1) << (@bitSizeOf(usize) - 1)) + 1;
    pool.put(std.testing.allocator, .{ .id = 23, .length = huge_req + 16 }, 12);
    const huge_hit = pool.get(huge_req).?;
    try std.testing.expectEqual(@as(usize, 23), huge_hit.id);

    // Zero-length non-null buffer passed to put() must be released immediately (no leak).
    const before_rel = Tracker.released_count;
    pool.put(std.testing.allocator, .{ .id = 24, .length = 0 }, 12);
    try std.testing.expectEqual(before_rel + 1, Tracker.released_count);

    // clear() releases every idle pooled buffer and leaves the pool reusable.
    const before_clear_count = pool.count;
    pool.put(std.testing.allocator, .{ .id = 25, .length = 4096 }, 13);
    pool.put(std.testing.allocator, .{ .id = 26, .length = 65536 }, 13);
    try std.testing.expectEqual(before_clear_count + 2, pool.count);
    const before_clear_rel = Tracker.released_count;
    pool.clear(std.testing.allocator);
    try std.testing.expectEqual(@as(usize, 0), pool.count);
    try std.testing.expectEqual(@as(usize, 0), pool.bytes);
    try std.testing.expectEqual(@as(u64, 0), pool.non_empty_mask);
    try std.testing.expectEqual(before_clear_rel + before_clear_count + 2, Tracker.released_count);
    pool.put(std.testing.allocator, .{ .id = 27, .length = 4096 }, 14);
    try std.testing.expectEqual(@as(usize, 27), pool.get(4096).?.id);
}

test "ResourceRing gc enforces strict FIFO prefix reclamation and reports CB errors" {
    const gpa = std.testing.allocator;
    const MockCBState = struct {
        st: mtl.CommandBufferStatus,
        released: usize = 0,
    };
    const MockCB = struct {
        state: *MockCBState,

        pub fn status(self: @This()) mtl.CommandBufferStatus {
            return self.state.st;
        }

        pub fn release(self: @This()) void {
            self.state.released += 1;
        }
    };
    const MockBuf = struct {
        id: usize = 0,
        length: usize = 0,

        pub fn isNull(self: @This()) bool {
            return self.id == 0;
        }

        pub fn release(self: @This()) void {
            _ = self;
        }
    };
    const MockFrame = struct {
        epoch: u64 = 0,
        frame: u64 = 0,
        cbs: std.ArrayList(MockCB) = .empty,
        buffers: std.ArrayList(MockBuf) = .empty,

        pub fn deinit(self: *@This(), alloc: Allocator) void {
            self.cbs.deinit(alloc);
            self.buffers.deinit(alloc);
        }

        pub fn clearKeepingCapacity(self: *@This()) void {
            self.cbs.clearRetainingCapacity();
            self.buffers.clearRetainingCapacity();
        }
    };
    const MockPool = GenericBufferPool(MockBuf);

    var in_flight: std.ArrayList(*MockFrame) = .empty;
    defer {
        for (in_flight.items) |r| {
            r.deinit(gpa);
            gpa.destroy(r);
        }
        in_flight.deinit(gpa);
    }
    var spare_frames: std.ArrayList(*MockFrame) = .empty;
    defer {
        for (spare_frames.items) |r| {
            r.deinit(gpa);
            gpa.destroy(r);
        }
        spare_frames.deinit(gpa);
    }
    var pool: MockPool = .{};
    defer pool.deinit(gpa);

    var cb0_state = MockCBState{ .st = .scheduled };
    var cb1_state = MockCBState{ .st = .completed };
    var cb2_state = MockCBState{ .st = .@"error" };

    const f0 = try gpa.create(MockFrame);
    f0.* = .{ .epoch = 1, .frame = 1 };
    try in_flight.append(gpa, f0);
    try f0.cbs.append(gpa, .{ .state = &cb0_state });
    try f0.buffers.append(gpa, .{ .id = 100, .length = 4096 });

    const f1 = try gpa.create(MockFrame);
    f1.* = .{ .epoch = 2, .frame = 1 };
    try in_flight.append(gpa, f1);
    try f1.cbs.append(gpa, .{ .state = &cb1_state });
    try f1.buffers.append(gpa, .{ .id = 101, .length = 8192 });

    const f2 = try gpa.create(MockFrame);
    f2.* = .{ .epoch = 3, .frame = 1 };
    try in_flight.append(gpa, f2);
    try f2.cbs.append(gpa, .{ .state = &cb2_state });
    try f2.buffers.append(gpa, .{ .id = 102, .length = 16384 });

    // F0 is still scheduled while F1 is completed: gc must retain BOTH F0 and F1 (and open F2)
    // and must NOT recycle F1's buffer into `pool` prematurely. All three share frame 1: records
    // are reclaimed per submission, not per frame.
    try std.testing.expect(!reclaimCompletedPrefix(MockFrame, MockPool, gpa, 3, 1, &in_flight, &spare_frames, &pool));
    try std.testing.expectEqual(@as(usize, 3), in_flight.items.len);
    try std.testing.expectEqual(@as(usize, 0), pool.count);
    try std.testing.expectEqual(@as(usize, 0), cb0_state.released);
    try std.testing.expectEqual(@as(usize, 0), cb1_state.released);

    // A sealed record whose command buffer is not yet completed (here: never even enqueued)
    // must block reclamation: only `.completed` / `.error` count as done.
    cb0_state.st = .not_enqueued;
    try std.testing.expect(!reclaimCompletedPrefix(MockFrame, MockPool, gpa, 3, 1, &in_flight, &spare_frames, &pool));
    try std.testing.expectEqual(@as(usize, 3), in_flight.items.len);
    try std.testing.expectEqual(@as(usize, 0), pool.count);

    // Once F0 completes, gc reclaims both F0 and F1 within the same frame while retaining open F2.
    cb0_state.st = .completed;
    try std.testing.expect(!reclaimCompletedPrefix(MockFrame, MockPool, gpa, 3, 1, &in_flight, &spare_frames, &pool));
    try std.testing.expectEqual(@as(usize, 1), in_flight.items.len);
    try std.testing.expectEqual(@as(u64, 3), in_flight.items[0].epoch);
    try std.testing.expectEqual(@as(usize, 2), pool.count);
    try std.testing.expectEqual(@as(usize, 2), spare_frames.items.len);
    try std.testing.expectEqual(@as(usize, 1), cb0_state.released);
    try std.testing.expectEqual(@as(usize, 1), cb1_state.released);

    // Once F2 is sealed (the open epoch moves on), gc reclaims it and surfaces its `.@"error"`
    // status even though the frame never advanced.
    try std.testing.expect(reclaimCompletedPrefix(MockFrame, MockPool, gpa, 4, 1, &in_flight, &spare_frames, &pool));
    try std.testing.expectEqual(@as(usize, 0), in_flight.items.len);
    try std.testing.expectEqual(@as(usize, 3), pool.count);
    try std.testing.expectEqual(@as(usize, 1), cb2_state.released);
}

/// Loads the Objective-C runtime and the system default Metal device for real-device tests,
/// or skips the test where there is none.
fn testDevice() !mtl.Device {
    if (@import("objc.zig").ensureLoaded() == null) return error.SkipZigTest;
    return mtl.createSystemDefaultDevice() orelse error.SkipZigTest;
}

fn ringRetainedCommandBuffers(ring: *const ResourceRing) usize {
    var n: usize = 0;
    for (ring.in_flight.items) |r| n += r.cbs.items.len;
    return n;
}

fn ringHoldsBuffer(ring: *const ResourceRing, buf: mtl.Buffer) bool {
    for (ring.in_flight.items) |r| {
        for (r.buffers.items) |b| {
            if (b.id == buf.id) return true;
        }
    }
    return false;
}

test "ResourceRing reclaims completed intermediate submits without a frame boundary (real Metal)" {
    const objc = @import("objc.zig");
    const gpa = std.testing.allocator;
    const dev = try testDevice();
    defer dev.release();
    // Same cap as the backend's queue.
    const cq = dev.newCommandQueueWithMaxCommandBufferCount(16);
    defer cq.release();

    var ring = ResourceRing.init(dev);
    defer ring.deinit(gpa);

    // A headless loop of intermediate submits (ReadPixels / target switches) never ends a frame.
    // Each submit uploads more than the minimum upload buffer, so each takes a fresh buffer.
    const submits = 48;
    const upload_len = min_upload_buffer_bytes + 1;
    var max_retained: usize = 0;
    var allocated = std.AutoHashMapUnmanaged(usize, void).empty;
    defer allocated.deinit(gpa);
    for (0..submits) |_| {
        const pool = objc.autoreleasePoolPush();
        defer objc.autoreleasePoolPop(pool);
        const cb = cq.commandBuffer();
        try std.testing.expect(!cb.isNull());
        try ring.trackCommandBuffer(gpa, cb);
        const alloc = try ring.uploadSpace(gpa, upload_len);
        try allocated.put(gpa, @intFromPtr(alloc.buf.id), {});
        cb.commit();
        ring.sealSubmission(gpa, &.{});
        cb.waitUntilCompleted();
        try ring.gc(gpa);
        max_retained = @max(max_retained, ringRetainedCommandBuffers(&ring));
    }
    try std.testing.expectEqual(@as(u64, 0), ring.frame);
    // Before per-submission records every one of the 48 command buffers stayed retained, and
    // every upload buffer stayed pinned, until a frame boundary or trim.
    try std.testing.expect(max_retained <= 1);
    try std.testing.expect(allocated.count() <= 2);
    try std.testing.expectEqual(@as(usize, 0), ringRetainedCommandBuffers(&ring));
}

test "ResourceRing carries live upload and vertex buffers across a sealed submission (real Metal)" {
    const objc = @import("objc.zig");
    const gpa = std.testing.allocator;
    const dev = try testDevice();
    defer dev.release();
    const cq = dev.newCommandQueue();
    defer cq.release();

    var ring = ResourceRing.init(dev);
    defer ring.deinit(gpa);

    const pool = objc.autoreleasePoolPush();
    defer objc.autoreleasePoolPop(pool);

    // Submission 1: vertices go to the upload buffer; a second, standalone buffer stays bound
    // as the vertex buffer across the intermediate flush; a third is used only by this submit.
    const cb1 = cq.commandBuffer();
    try ring.trackCommandBuffer(gpa, cb1);
    const upload = try ring.uploadSpace(gpa, 64);
    const bound = try ring.acquireBuffer(gpa, 4096);
    const transient = try ring.acquireBuffer(gpa, 8192);
    cb1.commit();
    ring.sealSubmission(gpa, &.{ bound, .{} });
    cb1.waitUntilCompleted();
    try ring.gc(gpa);

    // Submission 1 completed and was reclaimed, but only its transient buffer returned to the
    // pool: the upload buffer (still being sub-allocated this frame) and the bound vertex
    // buffer were carried into the open record.
    try std.testing.expect(ringHoldsBuffer(&ring, upload.buf));
    try std.testing.expect(ringHoldsBuffer(&ring, bound));
    try std.testing.expect(!ringHoldsBuffer(&ring, transient));
    try std.testing.expectEqual(@as(usize, 1), ring.unused_buffers.count);

    // Sub-allocation continues in the same upload buffer after the flush.
    const cb2 = cq.commandBuffer();
    try ring.trackCommandBuffer(gpa, cb2);
    const upload2 = try ring.uploadSpace(gpa, 64);
    try std.testing.expectEqual(upload.buf.id, upload2.buf.id);
    try std.testing.expect(upload2.offset > upload.offset);

    // A shared arena rotated while still bound (as quads) is pinned to the open record and
    // carried for as long as it stays bound, even after the submission that read it completed.
    const arena = try ring.acquireStandaloneBuffer(gpa, 1 << 20);
    ring.retireSharedBuffer(gpa, arena, true);
    cb2.commit();
    ring.sealSubmission(gpa, &.{ bound, arena });
    cb2.waitUntilCompleted();
    try ring.gc(gpa);
    try std.testing.expect(ringHoldsBuffer(&ring, arena));
    try std.testing.expect(ringHoldsBuffer(&ring, bound));

    // The frame ends and the bindings go away: the next seal leaves every buffer in the sealed
    // record, which returns them to the pool once it completes.
    ring.frame += 1;
    const cb3 = cq.commandBuffer();
    try ring.trackCommandBuffer(gpa, cb3);
    cb3.commit();
    ring.sealSubmission(gpa, &.{});
    cb3.waitUntilCompleted();
    try ring.gc(gpa);
    try std.testing.expect(!ringHoldsBuffer(&ring, upload.buf));
    try std.testing.expect(!ringHoldsBuffer(&ring, bound));
    try std.testing.expect(!ringHoldsBuffer(&ring, arena));
    try std.testing.expectEqual(@as(usize, 4), ring.unused_buffers.count);
    try std.testing.expectEqual(@as(usize, 0), ringRetainedCommandBuffers(&ring));
}
