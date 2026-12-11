const std = @import("std");
const errors = @import("../errors.zig");
const upload_arena = @import("../upload_arena.zig");
const win32 = @import("win32.zig");
const d3d12 = @import("d3d12.zig");
const dxgi = @import("dxgi.zig");
const ring_space = @import("ring_space.zig");

const Allocator = std.mem.Allocator;
const Error = errors.Error;
const Diag = errors.Diag;

pub const min_ring_size: usize = 256 * 1024;
pub const min_readback_size: u64 = 64 * 1024;
pub const max_readback_size: u64 = 16 * 1024 * 1024; // 16 MiB cap; larger transfers use one-off buffers
pub const vb_ib_alignment: usize = 4;
pub const cbv_alignment: usize = d3d12.D3D12_CONSTANT_BUFFER_DATA_PLACEMENT_ALIGNMENT; // 256
pub const texture_placement_alignment: usize = d3d12.D3D12_TEXTURE_DATA_PLACEMENT_ALIGNMENT; // 512
pub const texture_pitch_alignment: usize = d3d12.D3D12_TEXTURE_DATA_PITCH_ALIGNMENT; // 256

pub fn createBuffer(
    device: *d3d12.ID3D12Device,
    size_bytes: u64,
    heap_type: d3d12.D3D12_HEAP_TYPE,
    diag: *Diag,
) Error!*d3d12.ID3D12Resource {
    const initial_state: d3d12.D3D12_RESOURCE_STATES = if (heap_type == d3d12.D3D12_HEAP_TYPE_READBACK)
        d3d12.D3D12_RESOURCE_STATE_COPY_DEST
    else
        d3d12.D3D12_RESOURCE_STATE_GENERIC_READ;

    const heap_props = d3d12.D3D12_HEAP_PROPERTIES{
        .Type = heap_type,
        .CPUPageProperty = d3d12.D3D12_CPU_PAGE_PROPERTY_UNKNOWN,
        .MemoryPoolPreference = d3d12.D3D12_MEMORY_POOL_UNKNOWN,
        .CreationNodeMask = 1,
        .VisibleNodeMask = 1,
    };
    const desc = d3d12.D3D12_RESOURCE_DESC{
        .Dimension = d3d12.D3D12_RESOURCE_DIMENSION_BUFFER,
        .Alignment = 0,
        .Width = @max(size_bytes, 256),
        .Height = 1,
        .DepthOrArraySize = 1,
        .MipLevels = 1,
        .Format = dxgi.DXGI_FORMAT_UNKNOWN,
        .SampleDesc = .{ .Count = 1, .Quality = 0 },
        .Layout = d3d12.D3D12_TEXTURE_LAYOUT_ROW_MAJOR,
        .Flags = d3d12.D3D12_RESOURCE_FLAG_NONE,
    };

    var res: ?*d3d12.ID3D12Resource = null;
    const hr = device.createCommittedResource(&heap_props, d3d12.D3D12_HEAP_FLAG_NONE, &desc, initial_state, null, &res);
    if (win32.failed(hr) or res == null) {
        diag.print("directx: CreateCommittedResource(buffer {d} B) failed (0x{x:0>8})", .{
            size_bytes,
            win32.hrHex(hr),
        });
        return win32.hrToError(hr);
    }
    return res.?;
}

pub const MappedUploadBuffer = struct {
    resource: *d3d12.ID3D12Resource,
    gpu_base: d3d12.D3D12_GPU_VIRTUAL_ADDRESS,
    cpu_ptr: [*]u8,
    size: u64,
};

/// Creates and persistently maps a D3D12_HEAP_TYPE_UPLOAD buffer for the shared upload arena.
pub fn createMappedUploadBuffer(
    device: *d3d12.ID3D12Device,
    size_bytes: u64,
    diag: *Diag,
) Error!MappedUploadBuffer {
    const buf = try createBuffer(device, size_bytes, d3d12.D3D12_HEAP_TYPE_UPLOAD, diag);
    var mapped_raw: ?*anyopaque = null;
    const read_range = d3d12.D3D12_RANGE{ .Begin = 0, .End = 0 };
    const hr = buf.map(0, &read_range, &mapped_raw);
    if (win32.failed(hr) or mapped_raw == null) {
        _ = buf.release();
        diag.print("directx: ID3D12Resource::Map(shared upload arena) failed (0x{x:0>8})", .{win32.hrHex(hr)});
        return win32.hrToError(hr);
    }
    return .{
        .resource = buf,
        .gpu_base = buf.getGpuVirtualAddress(),
        .cpu_ptr = @ptrCast(mapped_raw.?),
        .size = size_bytes,
    };
}

pub fn destroyMappedUploadBuffer(buf: MappedUploadBuffer) void {
    buf.resource.unmap(0, null);
    _ = buf.resource.release();
}

fn mappedBufSize(buf: MappedUploadBuffer) u64 {
    return buf.size;
}

fn mappedBufGpuBase(buf: MappedUploadBuffer) u64 {
    return buf.gpu_base;
}

fn destroyMappedUploadBufferCtx(_: void, buf: MappedUploadBuffer) void {
    destroyMappedUploadBuffer(buf);
}

/// Idle shared upload arenas, still mapped, kept for reuse across rotations.
pub const SharedArenaPool = upload_arena.Pool(
    MappedUploadBuffer,
    void,
    mappedBufSize,
    destroyMappedUploadBufferCtx,
);

/// Wrapper around a GPU-mapped shared upload chunk that tracks the last monotonic
/// submission serial referencing it and whether the currently open command list references it.
pub fn TrackedChunk(comptime Chunk: type) type {
    return struct {
        buf: Chunk,
        last_used_serial: u64 = 0,
        pending_in_cmd_list: bool = false,
    };
}

/// Device-wide retirement queue for rotated-out shared upload chunks.
/// A retired chunk is returned to `Pool` only when ALL three invariants hold:
///   1. It is not referenced by the currently open command list (`!pending_in_cmd_list`),
///   2. The GPU has completed its last referencing submission (`last_completed_serial >= last_used_serial`),
///   3. None of the currently bound GPU virtual addresses (`bound_addrs`, e.g. active VB/IB across
///      `.intermediate` batches) fall inside `[gpu_base, gpu_base + size)`.
pub fn SharedRetireQueue(
    comptime Chunk: type,
    comptime Pool: type,
    comptime Ctx: type,
    comptime gpuBaseFn: fn (Chunk) u64,
    comptime sizeFn: fn (Chunk) u64,
    comptime destroyFn: fn (Ctx, Chunk) void,
) type {
    return struct {
        const Self = @This();
        pub const Entry = TrackedChunk(Chunk);

        items: std.ArrayList(Entry) = .empty,

        pub fn count(self: *const Self) usize {
            return self.items.items.len;
        }

        pub fn ensureUnusedCapacity(self: *Self, gpa: Allocator, additional: usize) Error!void {
            self.items.ensureUnusedCapacity(gpa, additional) catch return error.OutOfMemory;
        }

        pub fn retireAssumeCapacity(self: *Self, entry: Entry) void {
            self.items.appendAssumeCapacity(entry);
        }

        /// Marks `active` and any retired chunk containing a non-zero address in `addrs`
        /// as referenced by the currently open command list.
        pub fn markPendingForAddrs(
            self: *Self,
            active: ?*Entry,
            addrs: []const u64,
        ) void {
            if (active) |a| {
                if (upload_arena.rangeContainsAny(gpuBaseFn(a.buf), sizeFn(a.buf), addrs)) {
                    a.pending_in_cmd_list = true;
                }
            }
            for (self.items.items) |*item| {
                if (upload_arena.rangeContainsAny(gpuBaseFn(item.buf), sizeFn(item.buf), addrs)) {
                    item.pending_in_cmd_list = true;
                }
            }
        }

        /// Stamps `serial` onto every chunk referenced by the command list that just executed.
        pub fn onCommandListSubmitted(self: *Self, active: ?*Entry, serial: u64) void {
            if (active) |a| {
                if (a.pending_in_cmd_list) {
                    a.last_used_serial = serial;
                    a.pending_in_cmd_list = false;
                }
            }
            for (self.items.items) |*item| {
                if (item.pending_in_cmd_list) {
                    item.last_used_serial = serial;
                    item.pending_in_cmd_list = false;
                }
            }
        }

        /// Clears pending markers after an unexecuted command list is discarded by `abortBatch`.
        pub fn onCommandListAborted(self: *Self, active: ?*Entry) void {
            if (active) |a| {
                a.pending_in_cmd_list = false;
            }
            for (self.items.items) |*item| {
                item.pending_in_cmd_list = false;
            }
        }

        /// Moves every retired chunk that is GPU-complete, not pending in an open command list,
        /// and not referenced by `bound_addrs` back into `pool`.
        pub fn reclaimCompleted(
            self: *Self,
            pool: *Pool,
            ctx: Ctx,
            last_completed_serial: u64,
            bound_addrs: []const u64,
        ) usize {
            var keep_len: usize = 0;
            var reclaimed: usize = 0;
            for (self.items.items) |item| {
                const can_reclaim = !item.pending_in_cmd_list and
                    last_completed_serial >= item.last_used_serial and
                    !upload_arena.rangeContainsAny(gpuBaseFn(item.buf), sizeFn(item.buf), bound_addrs);
                if (can_reclaim) {
                    pool.put(ctx, item.buf);
                    reclaimed += 1;
                } else {
                    self.items.items[keep_len] = item;
                    keep_len += 1;
                }
            }
            self.items.items.len = keep_len;
            return reclaimed;
        }

        pub fn deinit(self: *Self, gpa: Allocator, ctx: Ctx) void {
            for (self.items.items) |item| {
                destroyFn(ctx, item.buf);
            }
            self.items.deinit(gpa);
        }
    };
}

pub const TrackedSharedBuffer = TrackedChunk(MappedUploadBuffer);
pub const SharedRetireList = SharedRetireQueue(
    MappedUploadBuffer,
    SharedArenaPool,
    void,
    mappedBufGpuBase,
    mappedBufSize,
    destroyMappedUploadBufferCtx,
);

pub const ReadbackAcquire = struct {
    resource: *d3d12.ID3D12Resource,
    /// True when `needed > max_readback_size`; caller must release after confirmed GPU completion.
    one_off: bool,
};

/// Bounded READBACK heap buffer reused across `readPixels` calls up to `max_readback_size` (16 MiB).
/// Transfers exceeding `max_readback_size` allocate a one-off buffer released immediately after use.
pub const ReadbackBuffer = struct {
    resource: ?*d3d12.ID3D12Resource = null,
    capacity: u64 = 0,

    pub fn isOneOffSize(needed: u64) bool {
        return needed > max_readback_size;
    }

    pub fn nextRetainedCapacity(current: u64, needed: u64) u64 {
        std.debug.assert(needed <= max_readback_size);
        if (current >= needed and current > 0) return current;
        const doubled = current *| 2;
        const grown = @max(@max(doubled, needed), min_readback_size);
        return @min(grown, max_readback_size);
    }

    pub fn acquire(
        self: *ReadbackBuffer,
        device: *d3d12.ID3D12Device,
        needed: u64,
        diag: *Diag,
    ) Error!ReadbackAcquire {
        if (isOneOffSize(needed)) {
            const one_off_res = try createBuffer(device, needed, d3d12.D3D12_HEAP_TYPE_READBACK, diag);
            return .{ .resource = one_off_res, .one_off = true };
        }
        if (self.resource) |res| {
            if (self.capacity >= needed) return .{ .resource = res, .one_off = false };
        }
        const cap = nextRetainedCapacity(self.capacity, needed);
        const new_res = try createBuffer(device, cap, d3d12.D3D12_HEAP_TYPE_READBACK, diag);
        if (self.resource) |old| {
            _ = old.release();
        }
        self.resource = new_res;
        self.capacity = cap;
        return .{ .resource = new_res, .one_off = false };
    }

    pub fn deinit(self: *ReadbackBuffer) void {
        if (self.resource) |res| {
            _ = res.release();
            self.resource = null;
        }
        self.capacity = 0;
    }
};

/// GPU virtual address range referenced by a pinned view (active vertex/index buffer).
pub const GpuRange = struct {
    addr: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = 0,
    size: u64 = 0,
};

pub const RetiredBuffer = struct {
    resource: *d3d12.ID3D12Resource,
    gpu_base: d3d12.D3D12_GPU_VIRTUAL_ADDRESS,
    size: usize,
    /// Last submitted command-list serial that referenced this buffer.
    serial: u64 = 0,
    /// Referenced by the open (not yet submitted) command list or by allocations made since the
    /// last submit; stamped with the next submit's serial.
    awaiting_submit: bool = false,

    pub fn contains(self: RetiredBuffer, addr: d3d12.D3D12_GPU_VIRTUAL_ADDRESS) bool {
        return addr >= self.gpu_base and addr - self.gpu_base < self.size;
    }

    pub fn overlapsAny(self: RetiredBuffer, pins: []const GpuRange) bool {
        for (pins) |p| {
            if (p.size == 0) continue;
            if (p.addr < self.gpu_base + self.size and self.gpu_base < p.addr + p.size) return true;
        }
        return false;
    }
};

pub const Allocation = struct {
    resource: *d3d12.ID3D12Resource,
    offset: u64,
    gpu_addr: d3d12.D3D12_GPU_VIRTUAL_ADDRESS,
    cpu_ptr: [*]u8,
    size: usize,
};

/// Per-frame persistently mapped UPLOAD heap ring buffer.
///
/// Space inside the active buffer is reclaimed by GPU completion serial (see `ring_space.Space`),
/// not only at frame boundaries, so a long `.intermediate`-only workload wraps around instead of
/// growing. The buffer grows (the old one is retired) only when the bytes still referenced by
/// in-flight command lists, the open command list, or pinned views do not leave room.
///
/// Callers keep the bookkeeping exact by calling `markUsed` whenever a command list binds data
/// allocated earlier (active geometry, deduped uniforms), `onSubmitted` after every
/// ExecuteCommandLists, and `onAborted` when an open command list is discarded.
pub const UploadRing = struct {
    buffer: ?*d3d12.ID3D12Resource = null,
    gpu_base: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = 0,
    cpu_base: ?[*]u8 = null,
    size: usize = 0,
    space: ring_space.Space = .{},
    retired: std.ArrayList(RetiredBuffer) = .empty,

    // Uniform version dedupe cache. Entries are dropped whenever the bytes they point at may be
    // reused: when the ring claims the chunk holding them, or when a retired buffer is released.
    last_internal_version: u64 = 0,
    last_internal_gpu: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = 0,
    last_user_version: u64 = 0,
    last_user_gpu: d3d12.D3D12_GPU_VIRTUAL_ADDRESS = 0,
    last_user_size: u32 = 0,

    /// `sync` supplies `completedSerial() u64` (polls the GPU timeline; only called on the slow
    /// path when the allocation leaves the chunk the writer owns) and `pins() [2]GpuRange`
    /// (views that later command lists may still bind).
    pub fn alloc(
        self: *UploadRing,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        byte_size: usize,
        alignment: usize,
        sync: anytype,
        diag: *Diag,
    ) Error!Allocation {
        const req_size = @max(byte_size, 1);

        if (self.buffer != null) {
            if (self.space.allocInCurrent(req_size, alignment)) |off| {
                return self.allocationAt(off, req_size);
            }
            const completed = sync.completedSerial();
            const gpu_pins = sync.pins();
            var pins: [gpu_pins.len]ring_space.Range = undefined;
            for (gpu_pins, &pins) |g, *p| p.* = self.physicalRange(g);
            if (self.space.alloc(req_size, alignment, completed, &pins)) |placement| {
                self.dropCacheIn(placement.claimed);
                return self.allocationAt(placement.offset, req_size);
            }
            self.reclaimRetired(completed, &gpu_pins);
        }

        // Grow: in-flight + pinned data does not leave room in the active buffer.
        self.retired.ensureUnusedCapacity(gpa, 1) catch return error.OutOfMemory;
        const doubled = std.math.mul(usize, self.size, 2) catch self.size;
        const target_size = @max(@max(doubled, std.mem.alignForward(usize, req_size, 65536)), min_ring_size);

        const new_buf = try createBuffer(device, @intCast(target_size), d3d12.D3D12_HEAP_TYPE_UPLOAD, diag);
        var mapped_raw: ?*anyopaque = null;
        const read_range = d3d12.D3D12_RANGE{ .Begin = 0, .End = 0 };
        const hr = new_buf.map(0, &read_range, &mapped_raw);
        if (win32.failed(hr) or mapped_raw == null) {
            _ = new_buf.release();
            diag.print("directx: ID3D12Resource::Map(upload ring) failed (0x{x:0>8})", .{win32.hrHex(hr)});
            return win32.hrToError(hr);
        }

        if (self.buffer) |old_buf| {
            self.retired.appendAssumeCapacity(.{
                .resource = old_buf,
                .gpu_base = self.gpu_base,
                .size = self.size,
                .serial = self.space.maxSerial(),
                .awaiting_submit = self.space.anyDirty(),
            });
        }
        self.buffer = new_buf;
        self.gpu_base = new_buf.getGpuVirtualAddress();
        self.cpu_base = @ptrCast(mapped_raw.?);
        self.size = target_size;
        self.space = ring_space.Space.init(target_size);

        const placement = self.space.alloc(req_size, alignment, 0, &.{}).?;
        return self.allocationAt(placement.offset, req_size);
    }

    fn allocationAt(self: *const UploadRing, off: u64, req_size: usize) Allocation {
        return .{
            .resource = self.buffer.?,
            .offset = off,
            .gpu_addr = self.gpu_base + off,
            .cpu_ptr = self.cpu_base.? + @as(usize, @intCast(off)),
            .size = req_size,
        };
    }

    /// Maps a GPU range onto the active buffer (empty when it lies elsewhere).
    fn physicalRange(self: *const UploadRing, g: GpuRange) ring_space.Range {
        if (self.buffer == null or g.size == 0) return .{ .offset = 0, .size = 0 };
        if (g.addr < self.gpu_base or g.addr - self.gpu_base >= self.size) return .{ .offset = 0, .size = 0 };
        return .{ .offset = g.addr - self.gpu_base, .size = g.size };
    }

    fn dropCacheIn(self: *UploadRing, claimed: ring_space.Range) void {
        if (claimed.size == 0) return;
        const lo = self.gpu_base + claimed.offset;
        const hi = lo + claimed.size;
        if (self.last_internal_gpu >= lo and self.last_internal_gpu < hi) {
            self.last_internal_version = 0;
            self.last_internal_gpu = 0;
        }
        if (self.last_user_gpu >= lo and self.last_user_gpu < hi) {
            self.last_user_version = 0;
            self.last_user_gpu = 0;
            self.last_user_size = 0;
        }
    }

    /// Records that the open command list references `[addr, addr+size)`, which may have been
    /// allocated by an earlier command list. Addresses outside this ring are ignored.
    pub fn markUsed(self: *UploadRing, addr: d3d12.D3D12_GPU_VIRTUAL_ADDRESS, size: u64) void {
        if (addr == 0 or size == 0) return;
        const phys = self.physicalRange(.{ .addr = addr, .size = size });
        if (phys.size != 0) {
            self.space.markUsed(phys);
            return;
        }
        for (self.retired.items) |*rb| {
            if (rb.contains(addr)) rb.awaiting_submit = true;
        }
    }

    /// Stamps everything referenced since the previous submit with `serial`.
    pub fn onSubmitted(self: *UploadRing, serial: u64) void {
        self.space.onSubmitted(serial);
        for (self.retired.items) |*rb| {
            if (rb.awaiting_submit) {
                rb.serial = serial;
                rb.awaiting_submit = false;
            }
        }
    }

    /// The open command list was discarded without executing.
    pub fn onAborted(self: *UploadRing) void {
        self.space.onAborted();
        for (self.retired.items) |*rb| rb.awaiting_submit = false;
    }

    pub fn retiredCount(self: *const UploadRing) usize {
        return self.retired.items.len;
    }

    pub fn clearUniformCache(self: *UploadRing) void {
        self.last_internal_version = 0;
        self.last_internal_gpu = 0;
        self.last_user_version = 0;
        self.last_user_gpu = 0;
        self.last_user_size = 0;
    }

    /// Releases retired buffers whose last referencing command list has completed and that no
    /// pinned view still points into. Non-blocking.
    pub fn reclaimRetired(self: *UploadRing, completed_serial: u64, pins: []const GpuRange) void {
        var keep_len: usize = 0;
        var released = false;
        for (self.retired.items) |rb| {
            if (rb.awaiting_submit or rb.serial > completed_serial or rb.overlapsAny(pins)) {
                self.retired.items[keep_len] = rb;
                keep_len += 1;
            } else {
                rb.resource.unmap(0, null);
                _ = rb.resource.release();
                released = true;
            }
        }
        self.retired.items.len = keep_len;
        if (released) self.clearUniformCache();
    }

    /// Releases retired ring buffers that no pinned view points into, regardless of serials.
    /// The GPU must have finished every command that reads the released buffers.
    pub fn releaseRetiredExcept(self: *UploadRing, pins: []const GpuRange) void {
        self.clearUniformCache();
        var keep_len: usize = 0;
        for (self.retired.items) |rb| {
            if (rb.overlapsAny(pins)) {
                self.retired.items[keep_len] = rb;
                keep_len += 1;
            } else {
                rb.resource.unmap(0, null);
                _ = rb.resource.release();
            }
        }
        self.retired.items.len = keep_len;
    }

    /// Releases all retired ring buffers.
    /// The GPU must have finished every command that reads them.
    pub fn releaseRetired(self: *UploadRing) void {
        self.releaseRetiredExcept(&.{});
    }

    /// Reclaims retired buffers and the whole active buffer after the GPU completed every
    /// command list of this frame slot (frame fence) with no view left bound.
    pub fn reset(self: *UploadRing) void {
        self.releaseRetired();
        self.space.reset();
    }

    /// Releases retired buffers AND the active ring buffer itself (called on `trim()` after GPU idle).
    pub fn trim(self: *UploadRing) void {
        self.reset();
        if (self.buffer) |buf| {
            buf.unmap(0, null);
            _ = buf.release();
            self.buffer = null;
        }
        self.cpu_base = null;
        self.gpu_base = 0;
        self.size = 0;
        self.space = .{};
    }

    pub fn deinit(self: *UploadRing, gpa: Allocator) void {
        self.trim();
        self.retired.deinit(gpa);
    }
};

pub const TextureFootprint = struct {
    row_pitch: u32,
    total_bytes: usize,
};

/// Computes 256-byte aligned row pitch and total staging footprint size (unpadded last row).
pub fn computeTextureFootprint(width: u32, height: u32, bpp: u32) TextureFootprint {
    if (width == 0 or height == 0) {
        return .{ .row_pitch = 0, .total_bytes = 0 };
    }
    const row_bytes: usize = @as(usize, width) * @as(usize, bpp);
    const row_pitch: usize = std.mem.alignForward(usize, row_bytes, texture_pitch_alignment);
    const total_bytes: usize = row_pitch * @as(usize, height - 1) + row_bytes;
    return .{
        .row_pitch = @intCast(row_pitch),
        .total_bytes = total_bytes,
    };
}

/// Repacks pixel rows (with source stride `src_row_pitch`) into a 256-byte RowPitch-aligned upload staging buffer.
pub fn packRowsToFootprint(
    dst: [*]u8,
    dst_row_pitch: usize,
    src: []const u8,
    src_row_pitch: usize,
    width: u32,
    height: u32,
    bpp: u32,
) void {
    const row_bytes: usize = @as(usize, width) * @as(usize, bpp);
    if (row_bytes == 0 or height == 0) return;
    if (dst_row_pitch == src_row_pitch) {
        const total = dst_row_pitch * @as(usize, height - 1) + row_bytes;
        @memcpy(dst[0..total], src[0..total]);
        return;
    }
    var row: usize = 0;
    while (row < height) : (row += 1) {
        const dst_off = row * dst_row_pitch;
        const src_off = row * src_row_pitch;
        @memcpy(dst[dst_off .. dst_off + row_bytes], src[src_off .. src_off + row_bytes]);
    }
}

/// Unpacks a sub-rectangle from a 256-byte RowPitch-aligned readback footprint into tightly-packed dst.
pub fn unpackRowsFromFootprint(
    dst: [*]u8,
    src: [*]const u8,
    origin_x: u32,
    origin_y: u32,
    rect_x0: u32,
    rect_y0: u32,
    rect_dx: u32,
    rect_dy: u32,
    row_pitch: usize,
    bpp: u32,
) void {
    const row_bytes: usize = @as(usize, rect_dx) * @as(usize, bpp);
    if (row_bytes == 0 or rect_dy == 0) return;
    const base_off: usize = @as(usize, rect_x0 - origin_x) * @as(usize, bpp) +
        @as(usize, rect_y0 - origin_y) * row_pitch;
    if (base_off == 0 and row_pitch == row_bytes) {
        const total = row_bytes * @as(usize, rect_dy);
        @memcpy(dst[0..total], src[0..total]);
        return;
    }
    var row: usize = 0;
    while (row < rect_dy) : (row += 1) {
        const src_off = base_off + row * row_pitch;
        const dst_off = row * row_bytes;
        @memcpy(dst[dst_off .. dst_off + row_bytes], src[src_off .. src_off + row_bytes]);
    }
}

test {
    _ = ring_space;
}

test "ReadbackBuffer enforces 16 MiB retained cap and one-off threshold" {
    try std.testing.expect(!ReadbackBuffer.isOneOffSize(0));
    try std.testing.expect(!ReadbackBuffer.isOneOffSize(min_readback_size));
    try std.testing.expect(!ReadbackBuffer.isOneOffSize(max_readback_size));
    try std.testing.expect(ReadbackBuffer.isOneOffSize(max_readback_size + 1));

    try std.testing.expectEqual(min_readback_size, ReadbackBuffer.nextRetainedCapacity(0, 1024));
    try std.testing.expectEqual(@as(u64, 128 * 1024), ReadbackBuffer.nextRetainedCapacity(min_readback_size, 100 * 1024));
    try std.testing.expectEqual(max_readback_size, ReadbackBuffer.nextRetainedCapacity(12 * 1024 * 1024, 15 * 1024 * 1024));
    try std.testing.expectEqual(@as(u64, 256 * 1024), ReadbackBuffer.nextRetainedCapacity(256 * 1024, 64 * 1024));
}

test "SharedRetireQueue holds chunks until GPU serial completes and VB/IB unbinds" {
    const FakeChunk = struct {
        id: u32,
        gpu_base: u64,
        size: u64,
    };
    const Ctx = struct {
        destroyed: *u32,
    };
    const H = struct {
        fn gpuBase(c: FakeChunk) u64 {
            return c.gpu_base;
        }
        fn sizeOf(c: FakeChunk) u64 {
            return c.size;
        }
        fn destroy(ctx: Ctx, _: FakeChunk) void {
            ctx.destroyed.* += 1;
        }
    };
    const FakePool = upload_arena.Pool(FakeChunk, Ctx, H.sizeOf, H.destroy);
    const Queue = SharedRetireQueue(FakeChunk, FakePool, Ctx, H.gpuBase, H.sizeOf, H.destroy);

    const gpa = std.testing.allocator;
    var destroyed: u32 = 0;
    const ctx = Ctx{ .destroyed = &destroyed };
    var pool: FakePool = .{};
    defer pool.deinit(ctx);
    var queue: Queue = .{};
    defer queue.deinit(gpa, ctx);

    // 1. Active chunk A used in submission #1 via shared VB/IB.
    var active: ?Queue.Entry = .{
        .buf = .{ .id = 1, .gpu_base = 0x1000_0000, .size = 4 << 20 },
    };
    const vb_addr: u64 = 0x1000_0040;
    const ib_addr: u64 = 0x1000_0400;
    queue.markPendingForAddrs(&active.?, &.{ vb_addr, ib_addr });
    try std.testing.expect(active.?.pending_in_cmd_list);

    queue.onCommandListSubmitted(&active.?, 1);
    try std.testing.expect(!active.?.pending_in_cmd_list);
    try std.testing.expectEqual(@as(u64, 1), active.?.last_used_serial);

    // 2. Rotate chunk A out into retired queue (e.g. after empty frame or mid-frame arena growth)
    //    while VB/IB still points into chunk A across an `.intermediate` batch.
    try queue.ensureUnusedCapacity(gpa, 1);
    queue.retireAssumeCapacity(active.?);
    active = .{
        .buf = .{ .id = 2, .gpu_base = 0x2000_0000, .size = 4 << 20 },
    };

    // Serial 1 not completed yet -> cannot reclaim even if unbound.
    try std.testing.expectEqual(@as(usize, 0), queue.reclaimCompleted(&pool, ctx, 0, &.{}));
    try std.testing.expectEqual(@as(usize, 1), queue.count());

    // Serial 1 completed, BUT VB/IB still points into chunk A -> MUST NOT reclaim!
    try std.testing.expectEqual(@as(usize, 0), queue.reclaimCompleted(&pool, ctx, 1, &.{ vb_addr, ib_addr }));
    try std.testing.expectEqual(@as(usize, 1), queue.count());

    // 3. Second `.intermediate` draw still uses retired chunk A's VB/IB -> stamps serial #2.
    queue.markPendingForAddrs(&active.?, &.{ vb_addr, ib_addr });
    try std.testing.expect(!active.?.pending_in_cmd_list);
    try std.testing.expect(queue.items.items[0].pending_in_cmd_list);

    // Aborting an uncommitted command list clears pending_in_cmd_list without advancing serial.
    queue.onCommandListAborted(&active.?);
    try std.testing.expect(!queue.items.items[0].pending_in_cmd_list);
    try std.testing.expectEqual(@as(u64, 1), queue.items.items[0].last_used_serial);

    // Re-record and actually submit serial #2.
    queue.markPendingForAddrs(&active.?, &.{ vb_addr, ib_addr });
    queue.onCommandListSubmitted(&active.?, 2);
    try std.testing.expectEqual(@as(u64, 2), queue.items.items[0].last_used_serial);

    // Now VB/IB is unbound at frame end, but GPU only completed serial 1 -> still MUST NOT reclaim!
    try std.testing.expectEqual(@as(usize, 0), queue.reclaimCompleted(&pool, ctx, 1, &.{}));
    try std.testing.expectEqual(@as(usize, 1), queue.count());

    // GPU completes serial 2 and VB/IB is unbound -> chunk A safely returns to pool!
    try std.testing.expectEqual(@as(usize, 1), queue.reclaimCompleted(&pool, ctx, 2, &.{}));
    try std.testing.expectEqual(@as(usize, 0), queue.count());
    const reused = pool.take(4 << 20).?;
    try std.testing.expectEqual(@as(u32, 1), reused.id);
}
