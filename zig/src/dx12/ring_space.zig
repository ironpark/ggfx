//! Serial-fenced space bookkeeping for the D3D12 per-frame upload ring (`upload.UploadRing`).
//!
//! The ring buffer is split into `chunk_count` equal chunks. Allocation is linear with wrap-around;
//! the writer may only move into (claim) a chunk that is free:
//!   * not `dirty` — no allocation made since the last submit, and no use of its bytes recorded by
//!     the open command list (`markUsed`) lives in it;
//!   * its `serial` (the last submitted command list that referenced it) has completed on the GPU;
//!   * no pinned range overlaps it (live vertex/index views that later command lists may bind).
//!
//! `onSubmitted(serial)` stamps every dirty chunk with the submitted serial. Data referenced by
//! more than one command list (active geometry reused across `.intermediate` batches, deduped
//! uniforms) is re-stamped by `markUsed` at bind time, so reclamation never depends on allocation
//! order. Growth is therefore bounded by in-flight + pinned data rather than by frame boundaries.
//!
//! Pure bookkeeping: no D3D12 types, so the allocator logic is unit-testable on every host.
const std = @import("std");

pub const chunk_count: usize = 16;

/// Byte range inside the ring buffer (physical offsets, not GPU virtual addresses).
pub const Range = struct {
    offset: u64,
    size: u64,

    fn overlaps(self: Range, lo: u64, hi: u64) bool {
        if (self.size == 0) return false;
        return self.offset < hi and lo < self.offset + self.size;
    }
};

pub const Placement = struct {
    /// Physical offset of the allocation.
    offset: u64,
    /// Byte range of chunks newly claimed by this allocation (empty when it stayed inside the
    /// chunk the writer already owned). Anything cached inside it is about to be overwritten.
    claimed: Range,
};

const Chunk = struct {
    serial: u64 = 0,
    dirty: bool = false,
};

pub const Space = struct {
    capacity: u64 = 0,
    /// Next physical write offset.
    head: u64 = 0,
    /// Chunk the writer owns (holds the most recent allocation); null after init/reset.
    cur: ?usize = null,
    chunks: [chunk_count]Chunk = @splat(.{}),

    /// `capacity` must be a positive multiple of `chunk_count`.
    pub fn init(capacity: u64) Space {
        std.debug.assert(capacity > 0 and capacity % chunk_count == 0);
        return .{ .capacity = capacity };
    }

    pub fn chunkSize(self: *const Space) u64 {
        return self.capacity / chunk_count;
    }

    /// Fast path: places the allocation inside the chunk the writer already owns, which needs no
    /// GPU completion information. Returns null when it would leave that chunk.
    pub fn allocInCurrent(self: *Space, size: u64, alignment: u64) ?u64 {
        const cur = self.cur orelse return null;
        if (size == 0 or size > self.capacity) return null;
        const off = std.mem.alignForward(u64, self.head, alignment);
        const cs = self.chunkSize();
        if (off + size > self.capacity) return null;
        if (off / cs != cur or (off + size - 1) / cs != cur) return null;
        self.head = off + size;
        self.chunks[cur].dirty = true;
        return off;
    }

    /// Places `size` bytes aligned to `alignment`, claiming any chunks it moves into. Returns null
    /// (without mutating anything) when a needed chunk is still in flight, dirty, or pinned; the
    /// caller must then grow into a new buffer.
    pub fn alloc(self: *Space, size: u64, alignment: u64, completed_serial: u64, pins: []const Range) ?Placement {
        if (self.capacity == 0 or size == 0 or size > self.capacity) return null;
        std.debug.assert(self.capacity % alignment == 0);
        if (self.allocInCurrent(size, alignment)) |off| {
            return .{ .offset = off, .claimed = .{ .offset = off, .size = 0 } };
        }

        const cs = self.chunkSize();
        var off = std.mem.alignForward(u64, self.head, alignment);
        if (off + size > self.capacity) off = 0; // wrap
        const first = off / cs;
        const last = (off + size - 1) / cs;
        // The owned chunk's bytes past `head` are unused this lap; only skip it when continuing
        // forward from `head` (never after wrapping, where its bytes before `head` are live).
        const skip: ?usize = if (off >= self.head) self.cur else null;
        const claim_first = if (skip != null and skip.? == first) first + 1 else first;

        var c = claim_first;
        while (c <= last) : (c += 1) {
            if (!self.chunkFree(c, completed_serial, pins)) return null;
        }

        c = first;
        while (c <= last) : (c += 1) self.chunks[c].dirty = true;
        self.head = off + size;
        self.cur = last;
        const claimed: Range = if (claim_first <= last)
            .{ .offset = claim_first * cs, .size = (last + 1 - claim_first) * cs }
        else
            .{ .offset = off, .size = 0 };
        return .{ .offset = off, .claimed = claimed };
    }

    fn chunkFree(self: *const Space, c: usize, completed_serial: u64, pins: []const Range) bool {
        const ch = self.chunks[c];
        if (ch.dirty or ch.serial > completed_serial) return false;
        const cs = self.chunkSize();
        const lo = c * cs;
        for (pins) |p| {
            if (p.overlaps(lo, lo + cs)) return false;
        }
        return true;
    }

    /// Records that the open command list references `range` (e.g. a vertex buffer or deduped
    /// uniform allocated by an earlier command list), so its chunks are stamped on submit.
    pub fn markUsed(self: *Space, range: Range) void {
        if (self.capacity == 0 or range.size == 0 or range.offset >= self.capacity) return;
        const cs = self.chunkSize();
        const end = @min(range.offset + range.size, self.capacity);
        var c = range.offset / cs;
        const last = (end - 1) / cs;
        while (c <= last) : (c += 1) self.chunks[c].dirty = true;
    }

    /// Stamps every dirty chunk with the serial of the command list just submitted.
    pub fn onSubmitted(self: *Space, serial: u64) void {
        for (&self.chunks) |*ch| {
            if (ch.dirty) {
                ch.serial = serial;
                ch.dirty = false;
            }
        }
    }

    /// The open command list was discarded without executing: nothing it recorded reaches the
    /// GPU, so dirty chunks keep only their previously submitted serials.
    pub fn onAborted(self: *Space) void {
        for (&self.chunks) |*ch| ch.dirty = false;
    }

    pub fn anyDirty(self: *const Space) bool {
        for (self.chunks) |ch| {
            if (ch.dirty) return true;
        }
        return false;
    }

    pub fn maxSerial(self: *const Space) u64 {
        var m: u64 = 0;
        for (self.chunks) |ch| m = @max(m, ch.serial);
        return m;
    }

    /// Every command list that referenced the ring has completed (frame fence / queue idle).
    pub fn reset(self: *Space) void {
        self.* = .{ .capacity = self.capacity };
    }
};

const testing = std.testing;

test {
    _ = @import("policy.zig");
}

test "Space allocates linearly within the owned chunk and claims free chunks" {
    var s = Space.init(16 * 1024);
    const cs = s.chunkSize();
    try testing.expectEqual(@as(u64, 1024), cs);

    const a = s.alloc(100, 4, 0, &.{}).?;
    try testing.expectEqual(@as(u64, 0), a.offset);
    try testing.expectEqual(Range{ .offset = 0, .size = cs }, a.claimed);
    // Stays in chunk 0: fast path, nothing claimed.
    const b = s.alloc(256, 256, 0, &.{}).?;
    try testing.expectEqual(@as(u64, 256), b.offset);
    try testing.expectEqual(@as(u64, 0), b.claimed.size);
    // Spans chunks 0..2: claims chunks 1 and 2 only.
    const c = s.alloc(2000, 4, 0, &.{}).?;
    try testing.expectEqual(@as(u64, 512), c.offset);
    try testing.expectEqual(Range{ .offset = cs, .size = 2 * cs }, c.claimed);
    try testing.expectEqual(@as(?usize, 2), s.cur);
    try testing.expect(s.anyDirty());
}

test "Space wraps only once the chunks at the start completed on the GPU" {
    var s = Space.init(16 * 1024);
    const cs = s.chunkSize();
    // Fill the whole ring in command list #1.
    var i: usize = 0;
    while (i < chunk_count) : (i += 1) {
        _ = s.alloc(cs, 4, 0, &.{}).?;
    }
    try testing.expectEqual(s.capacity, s.head);
    s.onSubmitted(1);
    try testing.expect(!s.anyDirty());
    try testing.expectEqual(@as(u64, 1), s.maxSerial());

    // GPU has not completed #1: wrapping must fail without mutating state.
    const before = s;
    try testing.expectEqual(@as(?Placement, null), s.alloc(64, 4, 0, &.{}));
    try testing.expectEqual(before.head, s.head);
    try testing.expectEqual(before.cur, s.cur);
    try testing.expect(!s.anyDirty());

    // Once #1 completed, the ring wraps to offset 0 and reuses chunk 0.
    const p = s.alloc(64, 4, 1, &.{}).?;
    try testing.expectEqual(@as(u64, 0), p.offset);
    try testing.expectEqual(Range{ .offset = 0, .size = cs }, p.claimed);
}

test "Space never reclaims pinned, dirty, or re-stamped chunks" {
    var s = Space.init(16 * 1024);
    const cs = s.chunkSize();

    // Vertex buffer in chunk 0 used by command list #1.
    const vb = s.alloc(cs, 4, 0, &.{}).?;
    const vb_range = Range{ .offset = vb.offset, .size = cs };
    s.onSubmitted(1);
    var i: usize = 1;
    while (i < chunk_count) : (i += 1) _ = s.alloc(cs, 4, 1, &.{}).?;
    s.onSubmitted(2);

    // Active geometry pins chunk 0 even though every serial completed.
    try testing.expectEqual(@as(?Placement, null), s.alloc(64, 4, 2, &.{vb_range}));

    // Command list #3 re-binds the vertex buffer: chunk 0 is dirty, then stamped with #3.
    s.markUsed(vb_range);
    try testing.expectEqual(@as(?Placement, null), s.alloc(64, 4, 2, &.{}));
    s.onSubmitted(3);
    try testing.expectEqual(@as(?Placement, null), s.alloc(64, 4, 2, &.{}));
    try testing.expect(s.alloc(64, 4, 3, &.{}) != null);
}

test "Space onAborted drops dirty marks but keeps submitted serials" {
    var s = Space.init(16 * 1024);
    _ = s.alloc(64, 4, 0, &.{}).?;
    s.onSubmitted(5);
    s.markUsed(.{ .offset = 0, .size = 64 });
    try testing.expect(s.anyDirty());
    s.onAborted();
    try testing.expect(!s.anyDirty());
    try testing.expectEqual(@as(u64, 5), s.maxSerial());
    s.reset();
    try testing.expectEqual(@as(u64, 0), s.maxSerial());
    try testing.expectEqual(@as(?usize, null), s.cur);
    try testing.expectEqual(@as(u64, 0), s.head);
}

test "Space wrap must not overwrite live bytes before head in the owned chunk" {
    var s = Space.init(16 * 1024);
    const cs = s.chunkSize();
    // Head sits mid-way through the last chunk; everything earlier completed.
    _ = s.alloc(s.capacity - cs / 2, 4, 0, &.{}).?;
    s.onSubmitted(1);
    // A whole-buffer request after wrapping would overlap the owned (last) chunk.
    try testing.expectEqual(@as(?Placement, null), s.alloc(s.capacity, 4, 0, &.{}));
    // Once completed, a wrapping allocation covering the owned chunk is allowed.
    const p = s.alloc(s.capacity, 4, 1, &.{}).?;
    try testing.expectEqual(@as(u64, 0), p.offset);
}

test "Space stays bounded for an intermediate-only workload with the GPU lagging behind" {
    // Regression: the previous ring only reset its write offset at frame boundaries
    // (reset()/trim()), so a long sequence of `.intermediate` submits kept retiring and doubling
    // the buffer. With serial-based reclaim, a fixed capacity serves this workload forever.
    var s = Space.init(256 * 1024);
    const per_submit: u64 = 40 * 1024;
    var serial: u64 = 1;
    while (serial <= 10_000) : (serial += 1) {
        const completed = serial -| 2; // GPU lags two command lists behind the CPU
        var bytes: u64 = 0;
        while (bytes < per_submit) : (bytes += 4096) {
            const p = s.alloc(4096, 256, completed, &.{});
            try testing.expect(p != null);
        }
        s.onSubmitted(serial);
    }
}
