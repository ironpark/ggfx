const std = @import("std");
const deps = @import("deps.zig");
const errors = deps.errors;
const upload_arena = deps.upload_arena;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const device_mod = @import("device.zig");
const memory_mod = @import("memory.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

const initial_chunk_size: u64 = 2 * 1024 * 1024; // 2 MiB
const max_chunk_size: u64 = 256 * 1024 * 1024; // 256 MiB (keeps dynamic UBO offsets well inside u32)
const min_readback_size: u64 = 64 * 1024; // 64 KiB
pub const max_retained_readback_size: u64 = 16 * 1024 * 1024; // 16 MiB

pub const UploadSlice = struct {
    buffer: vk.Buffer,
    offset: u64,
    ptr: [*]u8,
};

pub const Chunk = struct {
    buffer: vk.Buffer,
    alloc: memory_mod.Allocation,
    capacity: u64,
    offset: u64,
    /// True when commands recorded in the currently open (unsubmitted) CB reference this chunk.
    dirty_in_cb: bool = false,
    /// Highest device `submission_serial` of any submitted CB that may still read this chunk.
    last_used_serial: u64 = 0,
};

/// Per-frame growing HOST_VISIBLE | HOST_COHERENT upload ring for VB/IB, UBO, and staging data.
pub const UploadRing = struct {
    active: ?Chunk = null,
    retired: std.ArrayList(Chunk) = .empty,

    pub fn alloc(
        self: *UploadRing,
        gpa: Allocator,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
        size: u64,
        alignment: u64,
        diag: *Diag,
    ) Error!UploadSlice {
        const alloc_size = @max(size, 1);
        const align_val = @max(alignment, 1);

        // Oversized single request (> 256 MiB): allocate a dedicated chunk at offset 0 and track in
        // `retired` so `active` chunks never exceed `max_chunk_size`.
        if (alloc_size > max_chunk_size) {
            const dedicated = try createUploadChunk(dev, mem, alloc_size, diag);
            errdefer destroyChunk(dev, mem, dedicated);
            const base = dedicated.alloc.mapped orelse return error.Internal;
            self.retired.append(gpa, dedicated) catch return error.OutOfMemory;
            return .{
                .buffer = dedicated.buffer,
                .offset = 0,
                .ptr = base,
            };
        }

        if (self.active) |*chunk| {
            const aligned = memory_mod.alignUp(chunk.offset, align_val);
            if (aligned <= chunk.capacity and alloc_size <= chunk.capacity - aligned) {
                chunk.offset = aligned + alloc_size;
                const base = chunk.alloc.mapped orelse return error.Internal;
                return .{
                    .buffer = chunk.buffer,
                    .offset = aligned,
                    .ptr = base + @as(usize, @intCast(aligned)),
                };
            }
            // Active chunk is full: retire it until frame fence completes.
            const prev_cap = chunk.capacity;
            self.retired.append(gpa, chunk.*) catch return error.OutOfMemory;
            self.active = null;
            const grown = @min(prev_cap *| 2, max_chunk_size);
            const new_cap = @max(@max(grown, alloc_size), initial_chunk_size);
            self.active = try createUploadChunk(dev, mem, new_cap, diag);
        } else {
            const new_cap = @max(alloc_size, initial_chunk_size);
            self.active = try createUploadChunk(dev, mem, new_cap, diag);
        }

        const chunk = &(self.active.?);
        chunk.offset = alloc_size;
        const base = chunk.alloc.mapped orelse return error.Internal;
        return .{
            .buffer = chunk.buffer,
            .offset = 0,
            .ptr = base,
        };
    }

    /// Marks the chunk owning `buf` as referenced by commands in the currently open CB.
    pub fn markBufferUsedInCb(self: *UploadRing, buf: vk.Buffer) void {
        if (buf == .null_handle) return;
        if (self.active) |*chunk| {
            if (chunk.buffer == buf) {
                chunk.dirty_in_cb = true;
                return;
            }
        }
        for (self.retired.items) |*chunk| {
            if (chunk.buffer == buf) {
                chunk.dirty_in_cb = true;
                return;
            }
        }
    }

    /// Stamps `submission_serial` onto every upload chunk referenced by the just-submitted CB.
    pub fn onSubmit(self: *UploadRing, submission_serial: u64) void {
        if (self.active) |*chunk| {
            if (chunk.dirty_in_cb) {
                chunk.last_used_serial = @max(chunk.last_used_serial, submission_serial);
                chunk.dirty_in_cb = false;
            }
        }
        for (self.retired.items) |*chunk| {
            if (chunk.dirty_in_cb) {
                chunk.last_used_serial = @max(chunk.last_used_serial, submission_serial);
                chunk.dirty_in_cb = false;
            }
        }
    }

    /// Clears uncommitted CB-dirty markers when a command buffer is aborted without submission.
    /// Previously committed `last_used_serial` values remain intact.
    pub fn onAbort(self: *UploadRing) void {
        if (self.active) |*chunk| {
            chunk.dirty_in_cb = false;
        }
        for (self.retired.items) |*chunk| {
            chunk.dirty_in_cb = false;
        }
    }

    /// Destroys retired chunks whose GPU work has completed and that are no longer referenced
    /// by an open CB or active bindings (`bound_buffers`). Also resets `active.offset = 0` in
    /// place when `active` is completely idle and unbound, preventing unbounded chunk growth in
    /// intermediate-only workloads.
    pub fn reclaimCompleted(
        self: *UploadRing,
        last_completed_serial: u64,
        bound_buffers: []const vk.Buffer,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
    ) ReclaimReport {
        var report: ReclaimReport = .{};
        var i: usize = 0;
        while (i < self.retired.items.len) {
            const chunk = self.retired.items[i];
            if (chunk.dirty_in_cb or
                isBufferIn(chunk.buffer, bound_buffers) or
                last_completed_serial < chunk.last_used_serial)
            {
                i += 1;
                continue;
            }
            _ = self.retired.swapRemove(i);
            report.recordDestroyed(chunk.buffer);
            destroyChunk(dev, mem, chunk);
            report.reclaimed += 1;
        }
        if (self.active) |*chunk| {
            if (chunk.offset > 0 and
                !chunk.dirty_in_cb and
                !isBufferIn(chunk.buffer, bound_buffers) and
                last_completed_serial >= chunk.last_used_serial)
            {
                chunk.offset = 0;
                chunk.last_used_serial = 0;
            }
        }
        return report;
    }

    /// Whether `reset` has retired chunks to destroy (their descriptor sets must be reset).
    pub fn hasRetired(self: *const UploadRing) bool {
        return self.retired.items.len > 0;
    }

    /// Resets active offset and frees retired chunks (must only be called after frame fence signals).
    pub fn reset(
        self: *UploadRing,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
    ) void {
        for (self.retired.items) |chunk| {
            destroyChunk(dev, mem, chunk);
        }
        self.retired.clearRetainingCapacity();
        if (self.active) |*chunk| {
            chunk.offset = 0;
            chunk.dirty_in_cb = false;
            chunk.last_used_serial = 0;
        }
    }

    /// Releases both retired chunks and the active upload chunk (called during idle `trim()`).
    pub fn trim(
        self: *UploadRing,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
    ) void {
        self.reset(dev, mem);
        if (self.active) |chunk| {
            destroyChunk(dev, mem, chunk);
            self.active = null;
        }
    }

    pub fn deinit(
        self: *UploadRing,
        gpa: Allocator,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
    ) void {
        self.trim(dev, mem);
        self.retired.deinit(gpa);
    }
};

pub const DestroyCtx = struct {
    dev: *const device_mod.Device,
    mem: *memory_mod.MemoryAllocator,
    destroyed_flag: ?*bool = null,
};

fn chunkCapacity(chunk: Chunk) u64 {
    return chunk.capacity;
}

fn destroyChunkCtx(ctx: DestroyCtx, chunk: Chunk) void {
    if (ctx.destroyed_flag) |flag| flag.* = true;
    destroyChunk(ctx.dev, ctx.mem, chunk);
}

/// Idle shared upload arenas kept for reuse across rotations.
pub const SharedChunkPool = upload_arena.Pool(
    Chunk,
    DestroyCtx,
    chunkCapacity,
    destroyChunkCtx,
);

/// Shared upload chunk annotated with command-buffer recording and monotonic submission tracking.
pub const TrackedSharedChunk = struct {
    chunk: Chunk,
    /// True when commands recorded in the currently open (unsubmitted) CB reference this chunk.
    dirty_in_cb: bool = false,
    /// Highest device `submission_serial` of any submitted CB that may still read this chunk.
    /// 0 means the chunk was never submitted to the GPU.
    last_used_serial: u64 = 0,
};

pub const ReclaimReport = struct {
    reclaimed: usize = 0,
    destroyed_buffers: [8]vk.Buffer = @splat(.null_handle),
    destroyed_len: usize = 0,
    destroyed_overflow: bool = false,

    pub fn anyDestroyed(self: *const ReclaimReport) bool {
        return self.destroyed_len > 0 or self.destroyed_overflow;
    }

    fn recordDestroyed(self: *ReclaimReport, buf: vk.Buffer) void {
        if (self.destroyed_len < self.destroyed_buffers.len) {
            self.destroyed_buffers[self.destroyed_len] = buf;
            self.destroyed_len += 1;
        } else {
            self.destroyed_overflow = true;
        }
    }
};

fn isBufferIn(target: vk.Buffer, list: []const vk.Buffer) bool {
    if (target == .null_handle) return false;
    for (list) |b| {
        if (b == target) return true;
    }
    return false;
}

/// Device-global lifetime manager for GPU-mapped shared upload arenas.
///
/// Retired shared chunks are NEVER tied to a single frame slot's reset cycle; instead, each
/// chunk records the monotonic `last_used_serial` of the last submitted CB that referenced it
/// (including active VB/IB bindings carried across `.intermediate` batches). A retired chunk
/// returns to `pool` ONLY once it is detached from every active binding, has no uncommitted CB
/// references, and `last_completed_serial >= chunk.last_used_serial`.
pub const SharedChunkTracker = struct {
    active: ?TrackedSharedChunk = null,
    retired: std.ArrayList(TrackedSharedChunk) = .empty,
    pool: SharedChunkPool = .{},
    arena_id: u32 = 0,
    next_arena_id: u32 = 0,

    pub fn activePtr(self: *SharedChunkTracker) ?*TrackedSharedChunk {
        if (self.active) |*c| return c;
        return null;
    }

    pub fn activeChunk(self: *const SharedChunkTracker) ?Chunk {
        if (self.active) |c| return c.chunk;
        return null;
    }

    pub fn markActiveUsedInCb(self: *SharedChunkTracker) void {
        if (self.active) |*c| {
            c.dirty_in_cb = true;
        }
    }

    pub fn markBufferUsedInCb(self: *SharedChunkTracker, buf: vk.Buffer) void {
        if (buf == .null_handle) return;
        if (self.active) |*c| {
            if (c.chunk.buffer == buf) {
                c.dirty_in_cb = true;
                return;
            }
        }
        for (self.retired.items) |*c| {
            if (c.chunk.buffer == buf) {
                c.dirty_in_cb = true;
                return;
            }
        }
    }

    /// Stamps `submission_serial` onto every shared chunk referenced by the just-submitted CB.
    pub fn onSubmit(self: *SharedChunkTracker, submission_serial: u64) void {
        if (self.active) |*c| {
            if (c.dirty_in_cb) {
                c.last_used_serial = @max(c.last_used_serial, submission_serial);
                c.dirty_in_cb = false;
            }
        }
        for (self.retired.items) |*c| {
            if (c.dirty_in_cb) {
                c.last_used_serial = @max(c.last_used_serial, submission_serial);
                c.dirty_in_cb = false;
            }
        }
    }

    /// Clears uncommitted CB-dirty markers when a command buffer is aborted without submission.
    /// Previously committed `last_used_serial` values remain intact.
    pub fn onAbort(self: *SharedChunkTracker) void {
        if (self.active) |*c| {
            c.dirty_in_cb = false;
        }
        for (self.retired.items) |*c| {
            c.dirty_in_cb = false;
        }
    }

    /// Acquires or grows the active shared chunk, retiring any previous active chunk into
    /// `retired` without losing its `dirty_in_cb` or `last_used_serial` state.
    /// On failure, the previously active chunk and `arena_id` remain completely intact.
    pub fn rotate(
        self: *SharedChunkTracker,
        gpa: Allocator,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
        capacity: u64,
        diag: *Diag,
    ) Error!struct { chunk: Chunk, arena_id: u32, rotated_old: bool } {
        if (self.active != null) {
            self.retired.ensureUnusedCapacity(gpa, 1) catch return error.OutOfMemory;
        }

        const new_chunk = self.pool.take(capacity) orelse
            try createSharedChunk(dev, mem, capacity, diag);
        if (new_chunk.alloc.mapped == null) {
            destroyChunk(dev, mem, new_chunk);
            diag.set("vulkan: shared upload arena memory is not mapped");
            return error.Internal;
        }

        var rotated_old = false;
        if (self.active) |old| {
            self.retired.appendAssumeCapacity(old);
            rotated_old = true;
        }
        self.active = .{
            .chunk = new_chunk,
            .dirty_in_cb = false,
            .last_used_serial = 0,
        };
        const id = upload_arena.nextId(&self.next_arena_id);
        self.arena_id = id;
        return .{
            .chunk = new_chunk,
            .arena_id = id,
            .rotated_old = rotated_old,
        };
    }

    /// Returns retired shared chunks to `pool` ONLY when they have no pending CB references,
    /// are detached from `bound_buffers`, and `last_completed_serial >= chunk.last_used_serial`.
    pub fn reclaimCompleted(
        self: *SharedChunkTracker,
        last_completed_serial: u64,
        bound_buffers: []const vk.Buffer,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
    ) ReclaimReport {
        var report: ReclaimReport = .{};
        var i: usize = 0;
        while (i < self.retired.items.len) {
            const entry = self.retired.items[i];
            if (entry.dirty_in_cb or
                isBufferIn(entry.chunk.buffer, bound_buffers) or
                last_completed_serial < entry.last_used_serial)
            {
                i += 1;
                continue;
            }
            _ = self.retired.swapRemove(i);
            var was_destroyed = false;
            self.pool.put(.{
                .dev = dev,
                .mem = mem,
                .destroyed_flag = &was_destroyed,
            }, entry.chunk);
            if (was_destroyed) {
                report.recordDestroyed(entry.chunk.buffer);
            }
            report.reclaimed += 1;
        }
        return report;
    }

    /// Destroys all active, retired, and pooled shared chunks (caller must ensure GPU idle
    /// and all active buffer bindings cleared).
    pub fn trim(
        self: *SharedChunkTracker,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
    ) bool {
        var any = false;
        for (self.retired.items) |entry| {
            destroyChunk(dev, mem, entry.chunk);
            any = true;
        }
        self.retired.clearRetainingCapacity();

        if (self.pool.len > 0) {
            any = true;
        }
        self.pool.deinit(.{ .dev = dev, .mem = mem });

        if (self.active) |entry| {
            destroyChunk(dev, mem, entry.chunk);
            self.active = null;
            self.arena_id = 0;
            any = true;
        }
        return any;
    }

    pub fn deinit(
        self: *SharedChunkTracker,
        gpa: Allocator,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
    ) void {
        _ = self.trim(dev, mem);
        self.retired.deinit(gpa);
    }
};

fn createChunkWithUsage(
    dev: *const device_mod.Device,
    mem: *memory_mod.MemoryAllocator,
    capacity: u64,
    usage: vk.Flags,
    label: []const u8,
    diag: *Diag,
) Error!Chunk {
    const bci = vk.BufferCreateInfo{
        .size = capacity,
        .usage = usage,
        .sharingMode = .exclusive,
    };
    var buf: vk.Buffer = .null_handle;
    try loader_mod.check(
        dev.disp.vkCreateBuffer(dev.handle, &bci, null, &buf),
        diag,
        label,
    );
    errdefer dev.disp.vkDestroyBuffer(dev.handle, buf, null);

    var req: vk.MemoryRequirements = undefined;
    dev.disp.vkGetBufferMemoryRequirements(dev.handle, buf, &req);

    const allocation = try mem.alloc(
        req,
        vk.MemoryProperty.host_visible_bit | vk.MemoryProperty.host_coherent_bit,
        0,
        true,
        true,
        true,
        diag,
    );
    errdefer mem.free(allocation);

    try loader_mod.check(
        dev.disp.vkBindBufferMemory(dev.handle, buf, allocation.memory, allocation.offset),
        diag,
        "vkBindBufferMemory(upload)",
    );

    return .{
        .buffer = buf,
        .alloc = allocation,
        .capacity = capacity,
        .offset = 0,
    };
}

fn createUploadChunk(
    dev: *const device_mod.Device,
    mem: *memory_mod.MemoryAllocator,
    capacity: u64,
    diag: *Diag,
) Error!Chunk {
    return createChunkWithUsage(
        dev,
        mem,
        capacity,
        vk.BufferUsage.vertex_buffer_bit |
            vk.BufferUsage.index_buffer_bit |
            vk.BufferUsage.uniform_buffer_bit |
            vk.BufferUsage.transfer_src_bit,
        "vkCreateBuffer(upload)",
        diag,
    );
}

/// Creates a HOST_VISIBLE | HOST_COHERENT persistently-mapped VkBuffer for the shared upload arena
/// (supports zero-copy writePixels, uniform reads, and shared vertex/index buffer binding).
pub fn createSharedChunk(
    dev: *const device_mod.Device,
    mem: *memory_mod.MemoryAllocator,
    capacity: u64,
    diag: *Diag,
) Error!Chunk {
    return createChunkWithUsage(
        dev,
        mem,
        capacity,
        vk.BufferUsage.transfer_src_bit |
            vk.BufferUsage.uniform_buffer_bit |
            vk.BufferUsage.vertex_buffer_bit |
            vk.BufferUsage.index_buffer_bit,
        "vkCreateBuffer(shared_upload)",
        diag,
    );
}

pub fn destroyChunk(dev: *const device_mod.Device, mem: *memory_mod.MemoryAllocator, chunk: Chunk) void {
    if (chunk.buffer != .null_handle) {
        dev.disp.vkDestroyBuffer(dev.handle, chunk.buffer, null);
    }
    mem.free(chunk.alloc);
}

/// Reusable host-visible (prefers cached) readback staging buffer for readPixels,
/// with a 16 MiB retention high-water cap (larger spikes use one-shot buffers freed immediately).
pub const ReadbackBuffer = struct {
    buffer: vk.Buffer = .null_handle,
    alloc: memory_mod.Allocation = .{},
    capacity: u64 = 0,
    inflight_transient_buffer: vk.Buffer = .null_handle,
    inflight_transient_alloc: memory_mod.Allocation = .{},

    pub const Acquired = struct {
        buf: ReadbackBuffer,
        transient: bool,
    };

    /// Acquires a readback buffer holding at least `needed` bytes.
    /// Requests `<= max_retained_readback_size` (16 MiB) grow and reuse `self`;
    /// larger spikes allocate a one-shot transient buffer freed immediately on `release`.
    pub fn acquire(
        self: *ReadbackBuffer,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
        needed: u64,
        diag: *Diag,
    ) Error!Acquired {
        if (needed > max_retained_readback_size) {
            var tmp: ReadbackBuffer = .{};
            try tmp.ensure(dev, mem, needed, diag);
            return .{ .buf = tmp, .transient = true };
        }
        try self.ensure(dev, mem, needed, diag);
        return .{
            .buf = .{
                .buffer = self.buffer,
                .alloc = self.alloc,
                .capacity = self.capacity,
            },
            .transient = false,
        };
    }

    /// Releases an acquired readback handle. Transient spike buffers are destroyed immediately
    /// unless GPU completion failed (`in_flight == true`), in which case ownership is always
    /// retained in `inflight_transient_*` so `deinit()` destroys them safely without leaking
    /// even when a `<= 16 MiB` retained buffer is already allocated.
    pub fn release(
        self: *ReadbackBuffer,
        acquired: *Acquired,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
        in_flight: bool,
    ) void {
        if (!acquired.transient) return;
        if (!in_flight) {
            acquired.buf.deinit(dev, mem);
            return;
        }
        if (self.inflight_transient_buffer == .null_handle) {
            self.inflight_transient_buffer = acquired.buf.buffer;
            self.inflight_transient_alloc = acquired.buf.alloc;
            acquired.buf = .{};
        }
    }

    fn destroyRetained(self: *ReadbackBuffer, dev: *const device_mod.Device, mem: *memory_mod.MemoryAllocator) void {
        if (self.buffer != .null_handle) {
            dev.disp.vkDestroyBuffer(dev.handle, self.buffer, null);
            self.buffer = .null_handle;
        }
        mem.free(self.alloc);
        self.alloc = .{};
        self.capacity = 0;
    }

    pub fn ensure(
        self: *ReadbackBuffer,
        dev: *const device_mod.Device,
        mem: *memory_mod.MemoryAllocator,
        needed: u64,
        diag: *Diag,
    ) Error!void {
        if (self.buffer != .null_handle and self.capacity >= needed) return;

        self.destroyRetained(dev, mem);

        const cap = @max(needed, min_readback_size);
        const bci = vk.BufferCreateInfo{
            .size = cap,
            .usage = vk.BufferUsage.transfer_dst_bit,
            .sharingMode = .exclusive,
        };
        var buf: vk.Buffer = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateBuffer(dev.handle, &bci, null, &buf),
            diag,
            "vkCreateBuffer(readback)",
        );
        errdefer dev.disp.vkDestroyBuffer(dev.handle, buf, null);

        var req: vk.MemoryRequirements = undefined;
        dev.disp.vkGetBufferMemoryRequirements(dev.handle, buf, &req);

        const allocation = try mem.alloc(
            req,
            vk.MemoryProperty.host_visible_bit,
            vk.MemoryProperty.host_cached_bit,
            true,
            true,
            true,
            diag,
        );
        errdefer mem.free(allocation);

        try loader_mod.check(
            dev.disp.vkBindBufferMemory(dev.handle, buf, allocation.memory, allocation.offset),
            diag,
            "vkBindBufferMemory(readback)",
        );

        self.buffer = buf;
        self.alloc = allocation;
        self.capacity = cap;
    }

    pub fn invalidate(
        self: *const ReadbackBuffer,
        dev: *const device_mod.Device,
        size: u64,
        diag: *Diag,
    ) Error!void {
        if (self.alloc.coherent or self.alloc.memory == .null_handle) return;
        const atom = @max(dev.props.limits.nonCoherentAtomSize, 1);
        const aligned_size = @min(memory_mod.alignUp(size, atom), self.alloc.size);
        const range = vk.MappedMemoryRange{
            .memory = self.alloc.memory,
            .offset = self.alloc.offset,
            .size = if (aligned_size == self.alloc.size) vk.WHOLE_SIZE else aligned_size,
        };
        try loader_mod.check(
            dev.disp.vkInvalidateMappedMemoryRanges(dev.handle, 1, @ptrCast(&range)),
            diag,
            "vkInvalidateMappedMemoryRanges",
        );
    }

    pub fn deinit(self: *ReadbackBuffer, dev: *const device_mod.Device, mem: *memory_mod.MemoryAllocator) void {
        self.destroyRetained(dev, mem);
        if (self.inflight_transient_buffer != .null_handle) {
            dev.disp.vkDestroyBuffer(dev.handle, self.inflight_transient_buffer, null);
            self.inflight_transient_buffer = .null_handle;
        }
        mem.free(self.inflight_transient_alloc);
        self.inflight_transient_alloc = .{};
    }
};
