const std = @import("std");
const deps = @import("deps.zig");
const errors = deps.errors;
const vk = @import("vk.zig");
const Allocator = std.mem.Allocator;
const Error = errors.Error;

pub const CopyRect = struct {
    x0: u32,
    y0: u32,
    x1: u32,
    y1: u32,

    pub inline fn overlaps(a: CopyRect, b: CopyRect) bool {
        return a.x0 < b.x1 and b.x0 < a.x1 and a.y0 < b.y1 and b.y0 < a.y1;
    }
};

/// Coalesces disjoint `vkCmdCopyBufferToImage` regions from the same source `VkBuffer`
/// (Vulkan VUID-12483) and inserts `TRANSFER_WRITE -> TRANSFER_WRITE` barriers only when
/// a new region overlaps a destination rectangle written since the last barrier.
///
/// Key invariants:
/// - `copy_regions` holds the pending single-`vkCmdCopyBufferToImage` batch, all referencing
///   `pending_buf` and pairwise disjoint.
/// - `copy_rects` holds every destination rectangle written in the current barrier epoch
///   (across one or more source buffers). Switching source buffers flushes `copy_regions`
///   without a barrier while preserving `copy_rects`, so a later region overlapping an
///   earlier buffer's write still emits a WAW barrier.
pub const CopyBatcher = struct {
    copy_regions: std.ArrayList(vk.BufferImageCopy) = .empty,
    copy_rects: std.ArrayList(CopyRect) = .empty,
    pending_buf: vk.Buffer = .null_handle,

    pub fn deinit(self: *CopyBatcher, gpa: Allocator) void {
        self.copy_regions.deinit(gpa);
        self.copy_rects.deinit(gpa);
        self.pending_buf = .null_handle;
    }

    /// Clears queued regions, tracked destination rects, and `pending_buf` while retaining
    /// backing slice capacity (no heap allocation).
    pub fn reset(self: *CopyBatcher) void {
        self.copy_regions.clearRetainingCapacity();
        self.copy_rects.clearRetainingCapacity();
        self.pending_buf = .null_handle;
    }

    /// Resets scratch lists and pre-reserves capacity for up to `max_regions` regions so
    /// subsequent `push()` calls are infallible.
    pub fn begin(self: *CopyBatcher, gpa: Allocator, max_regions: usize) Error!void {
        self.reset();
        self.copy_regions.ensureTotalCapacity(gpa, max_regions) catch return error.OutOfMemory;
        self.copy_rects.ensureTotalCapacity(gpa, max_regions) catch return error.OutOfMemory;
    }

    pub fn hasOverlap(self: *const CopyBatcher, rect: CopyRect) bool {
        for (self.copy_rects.items) |prev| {
            if (prev.overlaps(rect)) return true;
        }
        return false;
    }

    /// Pushes one copy region into the batcher, flushing and/or emitting a transfer write
    /// barrier via `sink` (`emitCopy(vk.Buffer, []const vk.BufferImageCopy)` and
    /// `emitBarrier()`) when required.
    pub fn push(
        self: *CopyBatcher,
        src_buf: vk.Buffer,
        rect: CopyRect,
        region: vk.BufferImageCopy,
        sink: anytype,
    ) void {
        if (self.hasOverlap(rect)) {
            self.flush(sink);
            sink.emitBarrier();
            self.copy_rects.clearRetainingCapacity();
        } else if (self.pending_buf != .null_handle and self.pending_buf != src_buf) {
            // Source buffer changed without destination overlap: flush without a barrier
            // and keep `copy_rects` intact for the current barrier epoch.
            self.flush(sink);
        }
        self.pending_buf = src_buf;
        self.copy_regions.appendAssumeCapacity(region);
        self.copy_rects.appendAssumeCapacity(rect);
    }

    /// Emits any remaining queued copy regions for `pending_buf`.
    pub fn flush(self: *CopyBatcher, sink: anytype) void {
        if (self.copy_regions.items.len == 0) return;
        sink.emitCopy(self.pending_buf, self.copy_regions.items);
        self.copy_regions.clearRetainingCapacity();
        self.pending_buf = .null_handle;
    }
};
