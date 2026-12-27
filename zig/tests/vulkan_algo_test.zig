const std = @import("std");
const builtin = @import("builtin");
const ggfx = @import("ggfx");
const vulkan = @import("vulkan");

pub const abi = ggfx.abi;
pub const errors = ggfx.errors;
pub const dynlib = ggfx.dynlib;
pub const sync = ggfx.sync;
pub const upload_arena = ggfx.upload_arena;
pub const vertex_cache = ggfx.vertex_cache;
const Diag = errors.Diag;

const vk = vulkan.vk;
const loader_mod = vulkan.loader;
const instance_mod = vulkan.instance;
const device_mod = vulkan.device;
const memory_mod = vulkan.memory;
const descriptors_mod = vulkan.descriptors;
const renderpass_mod = vulkan.renderpass;
const pipeline_mod = vulkan.pipeline;
const swapchain_mod = vulkan.swapchain;
const upload_mod = vulkan.upload;
const copy_batcher_mod = vulkan.copy_batcher;
const dmabuf_sync = vulkan.dmabuf_sync;
const cmd_ring_mod = vulkan.cmd_ring;
const barrier_mod = vulkan.barrier;

// =============================================================================
// 1. BlockFreeList & MemoryAllocator OOM / Invariant / Reclamation Tests
// =============================================================================

const LiveSlice = struct {
    offset: u64,
    size: u64,
    alignment: u64,
};

fn verifyFreeListInvariants(list: *const memory_mod.BlockFreeList, live: []const LiveSlice) !void {
    try std.testing.expectEqual(live.len, list.live_allocs);
    try std.testing.expect(list.free_regions.items.len <= list.live_allocs + 1);

    // Free regions must be strictly sorted, non-empty, non-overlapping, and non-adjacent.
    var free_sum: u64 = 0;
    for (list.free_regions.items, 0..) |reg, i| {
        try std.testing.expect(reg.size > 0);
        try std.testing.expect(reg.offset + reg.size <= list.size);
        free_sum += reg.size;
        if (i > 0) {
            const prev = list.free_regions.items[i - 1];
            // Strictly less-than proves coalescing never left two adjacent free regions unmerged.
            try std.testing.expect(prev.offset + prev.size < reg.offset);
        }
    }

    // Live allocations must be aligned, in-bounds, pairwise disjoint, and disjoint from free regions.
    var live_sum: u64 = 0;
    for (live, 0..) |a, i| {
        try std.testing.expect(a.size > 0);
        try std.testing.expect(a.offset + a.size <= list.size);
        try std.testing.expectEqual(@as(u64, 0), a.offset % a.alignment);
        live_sum += a.size;

        for (live[i + 1 ..]) |b| {
            const disjoint = (a.offset + a.size <= b.offset) or (b.offset + b.size <= a.offset);
            try std.testing.expect(disjoint);
        }
        for (list.free_regions.items) |reg| {
            const disjoint = (a.offset + a.size <= reg.offset) or (reg.offset + reg.size <= a.offset);
            try std.testing.expect(disjoint);
        }
    }

    // Fundamental conservation law: sum(allocated) + sum(free_regions) == block.size.
    try std.testing.expectEqual(list.size, live_sum + free_sum);

    if (live.len == 0) {
        try std.testing.expectEqual(@as(usize, 1), list.free_regions.items.len);
        try std.testing.expectEqual(@as(u64, 0), list.free_regions.items[0].offset);
        try std.testing.expectEqual(list.size, list.free_regions.items[0].size);
    }
}

fn freeListOomScenario(gpa: std.mem.Allocator) anyerror!void {
    const block_size: u64 = 64 * 1024;
    var list = try memory_mod.BlockFreeList.init(gpa, block_size);
    defer list.deinit(gpa);

    // Keep tracking array outside the failing allocator so every OOM hits `BlockFreeList` itself.
    var live_buf: [64]LiveSlice = undefined;
    var live_len: usize = 0;
    defer {
        // Every free() must be 100% allocation-free and restore full conservation even on early OOM exit.
        while (live_len > 0) {
            live_len -= 1;
            const s = live_buf[live_len];
            list.free(s.offset, s.size);
        }
        std.debug.assert(list.live_allocs == 0);
        std.debug.assert(list.totalFreeBytes() == block_size);
    }

    // 1. Allocate three contiguous blocks A | B | C with no gaps between them.
    const sizes_abc = [_]struct { size: u64, align_val: u64 }{
        .{ .size = 1000, .align_val = 1 }, // A: [0, 1000)
        .{ .size = 2000, .align_val = 1 }, // B: [1000, 3000)
        .{ .size = 1000, .align_val = 1 }, // C: [3000, 4000)
    };
    for (sizes_abc) |req| {
        const off = (try list.alloc(gpa, req.size, req.align_val)).?;
        live_buf[live_len] = .{ .offset = off, .size = req.size, .alignment = req.align_val };
        live_len += 1;
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
    }

    // 2. Force an alignment split (prefix > 0 and suffix > 0):
    // Free region starts at 4000; requesting align=4096 puts allocation at [4096, 5120),
    // leaving prefix [4000, 4096) and suffix [5120, 65536).
    {
        const off = (try list.alloc(gpa, 1024, 4096)).?;
        try std.testing.expectEqual(@as(u64, 4096), off);
        live_buf[live_len] = .{ .offset = off, .size = 1024, .alignment = 4096 };
        live_len += 1;
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
    }

    // 3. Force a second alignment split further into the suffix.
    {
        const off = (try list.alloc(gpa, 512, 8192)).?;
        try std.testing.expectEqual(@as(u64, 8192), off);
        live_buf[live_len] = .{ .offset = off, .size = 512, .alignment = 8192 };
        live_len += 1;
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
    }

    // 4. Isolated middle free: free B ([1000, 3000)) between A and C (neither neighbor is free!).
    // Must succeed without any allocation via insertAssumeCapacity.
    {
        const b = live_buf[1];
        live_buf[1] = live_buf[live_len - 1];
        live_len -= 1;
        list.free(b.offset, b.size);
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
    }

    // 5. Allocate inside the freed middle region with an alignment split inside it.
    {
        const off = (try list.alloc(gpa, 256, 512)).?;
        live_buf[live_len] = .{ .offset = off, .size = 256, .alignment = 512 };
        live_len += 1;
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
    }

    // 6. Push many small splits to grow the ArrayList across multiple reallocations.
    var k: usize = 0;
    while (k < 20) : (k += 1) {
        const align_val: u64 = if ((k & 1) == 0) 256 else 1;
        const req_size: u64 = if ((k & 1) == 0) 113 else 37;
        const off = (try list.alloc(gpa, req_size, align_val)).?;
        live_buf[live_len] = .{ .offset = off, .size = req_size, .alignment = align_val };
        live_len += 1;
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
    }

    // 7. Free every second allocation (creating maximum fragmentation: n + 1 free regions)
    // and then bridge-coalesce by freeing the rest.
    var idx: usize = 0;
    while (idx < live_len) {
        const s = live_buf[idx];
        live_buf[idx] = live_buf[live_len - 1];
        live_len -= 1;
        list.free(s.offset, s.size);
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
        idx += 1;
    }

    while (live_len > 0) {
        live_len -= 1;
        const s = live_buf[live_len];
        list.free(s.offset, s.size);
        try verifyFreeListInvariants(&list, live_buf[0..live_len]);
    }
}

test "BlockFreeList checkAllAllocationFailures preserves byte conservation and zero leaks" {
    try std.testing.checkAllAllocationFailures(
        std.testing.allocator,
        freeListOomScenario,
        .{},
    );
}

test "BlockFreeList randomized alloc/free preserves invariants and free() never allocates" {
    const gpa = std.testing.allocator;
    const block_size: u64 = 4 * 1024 * 1024;
    var list = try memory_mod.BlockFreeList.init(gpa, block_size);
    defer list.deinit(gpa);

    var live: std.ArrayList(LiveSlice) = .empty;
    defer live.deinit(gpa);

    var prng = std.Random.DefaultPrng.init(0x5EED_F4EE_1157_2026);
    const rand = prng.random();
    const alignments = [_]u64{ 1, 4, 16, 64, 256, 1024, 4096, 65536 };

    for (0..1500) |step| {
        const do_alloc = (live.items.len == 0) or (live.items.len < 96 and rand.uintLessThan(u32, 100) < 58);
        if (do_alloc) {
            const align_val = alignments[rand.uintLessThan(usize, alignments.len)];
            const size: u64 = 1 + rand.uintLessThan(u64, 65536);
            if (try list.alloc(gpa, size, align_val)) |off| {
                try live.append(gpa, .{ .offset = off, .size = size, .alignment = align_val });
            }
        } else {
            const victim_idx = rand.uintLessThan(usize, live.items.len);
            const victim = live.swapRemove(victim_idx);
            list.free(victim.offset, victim.size);
        }

        if ((step & 7) == 0) {
            try verifyFreeListInvariants(&list, live.items);
        }
    }

    // Exhaustive drain: verify invariants after every single remaining free.
    while (live.items.len > 0) {
        const victim_idx = rand.uintLessThan(usize, live.items.len);
        const victim = live.swapRemove(victim_idx);
        list.free(victim.offset, victim.size);
        try verifyFreeListInvariants(&list, live.items);
    }
}

// =============================================================================
// 2. writePixels CopyBatcher Reference Pixel Grid Oracle & VUID-12483 Tests
// =============================================================================

const RecordedCopy = struct {
    buf: vk.Buffer,
    regions: []vk.BufferImageCopy,
};

const RecordedEpoch = struct {
    copies: std.ArrayList(RecordedCopy) = .empty,

    fn deinit(self: *RecordedEpoch, gpa: std.mem.Allocator) void {
        for (self.copies.items) |c| gpa.free(c.regions);
        self.copies.deinit(gpa);
    }
};

const RecordingSink = struct {
    gpa: std.mem.Allocator,
    epochs: std.ArrayList(RecordedEpoch) = .empty,
    copy_calls: usize = 0,
    barriers: usize = 0,
    vuid_violation: bool = false,
    epoch_overlap_violation: bool = false,

    fn init(gpa: std.mem.Allocator) !RecordingSink {
        var s = RecordingSink{ .gpa = gpa };
        try s.epochs.append(gpa, .{});
        return s;
    }

    fn deinit(self: *RecordingSink) void {
        for (self.epochs.items) |*e| e.deinit(self.gpa);
        self.epochs.deinit(self.gpa);
    }

    fn regionToRect(r: vk.BufferImageCopy) copy_batcher_mod.CopyRect {
        const x0: u32 = @intCast(r.imageOffset.x);
        const y0: u32 = @intCast(r.imageOffset.y);
        return .{
            .x0 = x0,
            .y0 = y0,
            .x1 = x0 + r.imageExtent.width,
            .y1 = y0 + r.imageExtent.height,
        };
    }

    pub fn emitCopy(self: *RecordingSink, src_buf: vk.Buffer, regions: []const vk.BufferImageCopy) void {
        self.copy_calls += 1;

        // VUID-12483: every pair within a single vkCmdCopyBufferToImage must be disjoint.
        for (regions, 0..) |a, i| {
            const ra = regionToRect(a);
            for (regions[i + 1 ..]) |b| {
                if (ra.overlaps(regionToRect(b))) {
                    self.vuid_violation = true;
                }
            }
        }

        // Cross-copy WAW check: within one barrier epoch, no region may overlap any earlier
        // copy's region even across different source buffers.
        const cur_epoch = &self.epochs.items[self.epochs.items.len - 1];
        for (cur_epoch.copies.items) |prev_copy| {
            for (prev_copy.regions) |prev_r| {
                const rp = regionToRect(prev_r);
                for (regions) |cur_r| {
                    if (rp.overlaps(regionToRect(cur_r))) {
                        self.epoch_overlap_violation = true;
                    }
                }
            }
        }

        const duped = self.gpa.dupe(vk.BufferImageCopy, regions) catch @panic("test OOM");
        cur_epoch.copies.append(self.gpa, .{
            .buf = src_buf,
            .regions = duped,
        }) catch @panic("test OOM");
    }

    pub fn emitBarrier(self: *RecordingSink) void {
        self.barriers += 1;
        self.epochs.append(self.gpa, .{}) catch @panic("test OOM");
    }
};

fn makeCopyRegion(buf_off: u64, row_len_texels: u32, rect: copy_batcher_mod.CopyRect) vk.BufferImageCopy {
    return .{
        .bufferOffset = buf_off,
        .bufferRowLength = row_len_texels,
        .bufferImageHeight = 0,
        .imageSubresource = .{
            .aspectMask = vk.ImageAspect.color_bit,
            .mipLevel = 0,
            .baseArrayLayer = 0,
            .layerCount = 1,
        },
        .imageOffset = .{ .x = @intCast(rect.x0), .y = @intCast(rect.y0), .z = 0 },
        .imageExtent = .{ .width = rect.x1 - rect.x0, .height = rect.y1 - rect.y0, .depth = 1 },
    };
}

fn applyCopyRegionToGrid(
    grid: []u8,
    grid_w: u32,
    bpp: u32,
    src_bytes: []const u8,
    reg: vk.BufferImageCopy,
) void {
    const x0: usize = @intCast(reg.imageOffset.x);
    const y0: usize = @intCast(reg.imageOffset.y);
    const dx: usize = reg.imageExtent.width;
    const dy: usize = reg.imageExtent.height;
    const row_texels: usize = if (reg.bufferRowLength == 0) dx else reg.bufferRowLength;
    const src_stride = row_texels * bpp;
    const dst_stride = @as(usize, grid_w) * bpp;
    const row_bytes = dx * bpp;
    const base: usize = @intCast(reg.bufferOffset);

    for (0..dy) |row| {
        const src_off = base + row * src_stride;
        const dst_off = (y0 + row) * dst_stride + x0 * bpp;
        @memcpy(grid[dst_off .. dst_off + row_bytes], src_bytes[src_off .. src_off + row_bytes]);
    }
}

test "CopyBatcher coalesces disjoint copies, switches buffers without barrier, and guards cross-buffer WAW" {
    const gpa = std.testing.allocator;
    var batcher: copy_batcher_mod.CopyBatcher = .{};
    defer batcher.deinit(gpa);

    const buf_a: vk.Buffer = @fromBackingInt(@intCast(10));
    const buf_b: vk.Buffer = @fromBackingInt(@intCast(20));

    // Case 1: 3 disjoint touching rects from same buffer -> 1 copy call, 0 barriers.
    {
        var sink = try RecordingSink.init(gpa);
        defer sink.deinit();
        try batcher.begin(gpa, 3);
        const r0 = copy_batcher_mod.CopyRect{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 };
        const r1 = copy_batcher_mod.CopyRect{ .x0 = 4, .y0 = 0, .x1 = 8, .y1 = 4 }; // touches x=4, disjoint
        const r2 = copy_batcher_mod.CopyRect{ .x0 = 0, .y0 = 4, .x1 = 8, .y1 = 8 }; // touches y=4, disjoint
        batcher.push(buf_a, r0, makeCopyRegion(0, 0, r0), &sink);
        batcher.push(buf_a, r1, makeCopyRegion(64, 0, r1), &sink);
        batcher.push(buf_a, r2, makeCopyRegion(128, 0, r2), &sink);
        batcher.flush(&sink);

        try std.testing.expect(!sink.vuid_violation);
        try std.testing.expect(!sink.epoch_overlap_violation);
        try std.testing.expectEqual(@as(usize, 1), sink.copy_calls);
        try std.testing.expectEqual(@as(usize, 0), sink.barriers);
        try std.testing.expectEqual(@as(usize, 3), sink.epochs.items[0].copies.items[0].regions.len);
    }

    // Case 2: Cross-buffer disjoint switch -> 2 copy calls, 0 barriers.
    // Then a 3rd rect from buf_b overlaps buf_a's rect -> MUST insert barrier!
    {
        var sink = try RecordingSink.init(gpa);
        defer sink.deinit();
        try batcher.begin(gpa, 3);
        const r0 = copy_batcher_mod.CopyRect{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 };
        const r1 = copy_batcher_mod.CopyRect{ .x0 = 8, .y0 = 0, .x1 = 12, .y1 = 4 };
        const r2 = copy_batcher_mod.CopyRect{ .x0 = 2, .y0 = 0, .x1 = 6, .y1 = 4 }; // overlaps r0 from buf_a!

        batcher.push(buf_a, r0, makeCopyRegion(0, 0, r0), &sink);
        batcher.push(buf_b, r1, makeCopyRegion(0, 0, r1), &sink);
        // Buffer switched with disjoint rect: buf_a flushed without a barrier.
        try std.testing.expectEqual(@as(usize, 1), sink.copy_calls);
        try std.testing.expectEqual(@as(usize, 0), sink.barriers);

        batcher.push(buf_b, r2, makeCopyRegion(64, 0, r2), &sink);
        batcher.flush(&sink);

        try std.testing.expect(!sink.vuid_violation);
        try std.testing.expect(!sink.epoch_overlap_violation);
        try std.testing.expectEqual(@as(usize, 3), sink.copy_calls);
        try std.testing.expectEqual(@as(usize, 1), sink.barriers);
    }
}

test "CopyBatcher matches sequential pixel grid oracle across overlapping, row-padded, multi-buffer sequences" {
    const gpa = std.testing.allocator;
    var batcher: copy_batcher_mod.CopyBatcher = .{};
    defer batcher.deinit(gpa);

    var prng = std.Random.DefaultPrng.init(0xC091_BA7C_4E40_1248);
    const rand = prng.random();

    const grid_w: u32 = 32;
    const grid_h: u32 = 24;
    const num_bufs = 3;

    // Test both RGBA8 (bpp=4) and A8 (bpp=1), with tight and pitched row strides.
    for ([_]u32{ 4, 1 }) |bpp| {
        const grid_bytes = @as(usize, grid_w) * grid_h * bpp;
        const oracle_grid = try gpa.alloc(u8, grid_bytes);
        defer gpa.free(oracle_grid);
        const actual_fwd = try gpa.alloc(u8, grid_bytes);
        defer gpa.free(actual_fwd);
        const actual_rev = try gpa.alloc(u8, grid_bytes);
        defer gpa.free(actual_rev);

        var backing_bufs: [num_bufs]std.ArrayList(u8) = @splat(.empty);
        defer for (&backing_bufs) |*b| b.deinit(gpa);

        for (0..120) |_| {
            // Seed all grids identically with non-zero background pattern.
            for (oracle_grid, 0..) |*byte, i| byte.* = @truncate(i *% 31 +% 7);
            @memcpy(actual_fwd, oracle_grid);
            @memcpy(actual_rev, oracle_grid);

            for (&backing_bufs) |*b| b.clearRetainingCapacity();

            const num_regions = 1 + rand.uintLessThan(usize, 36);
            var sink = try RecordingSink.init(gpa);
            defer sink.deinit();

            try batcher.begin(gpa, num_regions);

            for (0..num_regions) |_| {
                const x0 = rand.uintLessThan(u32, grid_w);
                const y0 = rand.uintLessThan(u32, grid_h);
                const dx = 1 + rand.uintLessThan(u32, @min(@as(u32, 10), grid_w - x0));
                const dy = 1 + rand.uintLessThan(u32, @min(@as(u32, 8), grid_h - y0));
                const rect = copy_batcher_mod.CopyRect{ .x0 = x0, .y0 = y0, .x1 = x0 + dx, .y1 = y0 + dy };

                const buf_idx = rand.uintLessThan(usize, num_bufs);
                const buf_handle: vk.Buffer = @fromBackingInt(@intCast(buf_idx + 1));
                const backing = &backing_bufs[buf_idx];

                // Randomly pick tightly packed (0) or padded row stride (multiple of bpp).
                const extra_texels: u32 = if (rand.boolean()) 0 else 1 + rand.uintLessThan(u32, 7);
                const row_len_texels: u32 = if (extra_texels == 0) 0 else dx + extra_texels;
                const stride_bytes: usize = @as(usize, if (row_len_texels == 0) dx else row_len_texels) * bpp;
                const row_bytes: usize = @as(usize, dx) * bpp;
                // Unpadded last row (matching Vulkan spec 20.4 and ggfx pixel_regions.expectedPayloadLen).
                const payload_len: usize = stride_bytes * (dy - 1) + row_bytes;

                // Align bufferOffset to bpp.
                while ((backing.items.len % bpp) != 0) try backing.append(gpa, 0xCC);
                const buf_off: u64 = backing.items.len;
                const start_len = backing.items.len;
                try backing.resize(gpa, start_len + payload_len);
                rand.bytes(backing.items[start_len..]);

                const copy_reg = makeCopyRegion(buf_off, row_len_texels, rect);

                // Apply sequentially to oracle grid.
                applyCopyRegionToGrid(oracle_grid, grid_w, bpp, backing.items, copy_reg);

                // Feed into CopyBatcher.
                batcher.push(buf_handle, rect, copy_reg, &sink);
            }
            batcher.flush(&sink);

            try std.testing.expect(!sink.vuid_violation);
            try std.testing.expect(!sink.epoch_overlap_violation);

            // Replay recorded barrier epochs onto actual_fwd (forward order within each epoch)
            // and actual_rev (reverse order within each epoch) to prove both exact output and
            // out-of-order GPU execution safety between barriers!
            for (sink.epochs.items) |epoch| {
                for (epoch.copies.items) |copy| {
                    const src = backing_bufs[@backingInt(copy.buf) - 1].items;
                    for (copy.regions) |reg| {
                        applyCopyRegionToGrid(actual_fwd, grid_w, bpp, src, reg);
                    }
                }
                var ci = epoch.copies.items.len;
                while (ci > 0) {
                    ci -= 1;
                    const copy = epoch.copies.items[ci];
                    const src = backing_bufs[@backingInt(copy.buf) - 1].items;
                    var ri = copy.regions.len;
                    while (ri > 0) {
                        ri -= 1;
                        applyCopyRegionToGrid(actual_rev, grid_w, bpp, src, copy.regions[ri]);
                    }
                }
            }

            try std.testing.expectEqualSlices(u8, oracle_grid, actual_fwd);
            try std.testing.expectEqualSlices(u8, oracle_grid, actual_rev);
        }
    }
}

test "CopyBatcher.begin handles host OOM cleanly" {
    const scenario = struct {
        fn run(gpa: std.mem.Allocator) anyerror!void {
            var batcher: copy_batcher_mod.CopyBatcher = .{};
            defer batcher.deinit(gpa);
            try batcher.begin(gpa, 32);
            try batcher.begin(gpa, 64);
        }
    }.run;
    try std.testing.checkAllAllocationFailures(std.testing.allocator, scenario, .{});
}

// =============================================================================
// 3. Mock Vulkan Device / WSI Harness for ensureSwapchain, MemoryAllocator,
//    DescriptorManager (dummy_ubo_buf), and Per-Shader PSO Ownership Tests
// =============================================================================

const HandleState = enum {
    alive,
    retired,
    destroyed,
};

const MemRecord = struct {
    size: u64,
    mem_type: u32,
    mapped: bool = false,
    alive: bool = true,
};

const SwapchainRecord = struct {
    state: HandleState = .alive,
    image_count: u32 = 3,
    live_children: usize = 0,
};

const ViewRecord = struct {
    owner_sc: vk.SwapchainKHR = .null_handle,
    alive: bool = true,
};

const FbRecord = struct {
    owner_sc: vk.SwapchainKHR = .null_handle,
    alive: bool = true,
};

const SemRecord = struct {
    alive: bool = true,
    signaled: bool = false,
};

const PresentCallRecord = struct {
    wait_sem_count: u32,
    wait_sem: vk.Semaphore,
    swapchain_count: u32,
    swapchain: vk.SwapchainKHR,
    image_index: u32,
    had_results_ptr: bool,
};

const CmdBufRecord = struct {
    pool: vk.CommandPool,
    alive: bool = true,
};

const FenceRecord = struct {
    alive: bool = true,
    status: vk.Result = .not_ready,
};

const MockVk = struct {
    gpa: std.mem.Allocator,
    next_id: u64 = 1,

    // API failure injection (1-based call counter; 0 = disabled).
    api_calls: usize = 0,
    fail_on_call: usize = 0,
    fail_result: vk.Result = .error_out_of_device_memory,

    // Tracking & spec violation counters.
    wait_idle_calls: usize = 0,
    saw_wait_idle_since_last_create: bool = false,
    double_destroy_count: usize = 0,
    vuid_01285_violation: bool = false,
    vuid_01286_violation: bool = false,
    retired_access_violation: bool = false,
    child_order_violation: bool = false,
    missing_wait_idle_violation: bool = false,
    last_old_swapchain_arg: vk.SwapchainKHR = .null_handle,

    // vkAcquireNextImageKHR result injection (.success, .suboptimal_khr, .timeout, .not_ready)
    // and call counter.
    acquire_result: vk.Result = .success,
    acquire_calls: usize = 0,
    create_swapchain_calls: usize = 0,
    surface_current_extent: vk.Extent2D = .{ .width = 0xFFFF_FFFF, .height = 0xFFFF_FFFF },

    // Command pool / CB / fence / present instrumentation.
    cmd_pools: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    cmd_buffers: std.AutoHashMapUnmanaged(u64, CmdBufRecord) = .empty,
    fences: std.AutoHashMapUnmanaged(u64, FenceRecord) = .empty,
    reset_cmd_pool_calls: usize = 0,
    reset_cmd_buf_calls: usize = 0,
    free_cmd_buf_calls: usize = 0,
    wait_fences_calls: usize = 0,
    get_fence_status_calls: usize = 0,
    present_calls: std.ArrayList(PresentCallRecord) = .empty,
    present_results: std.AutoHashMapUnmanaged(u64, vk.Result) = .empty,

    // Per-handle state tables.
    memories: std.AutoHashMapUnmanaged(u64, MemRecord) = .empty,
    buffers: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    buffer_sizes: std.AutoHashMapUnmanaged(u64, u64) = .empty,
    images: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    views: std.AutoHashMapUnmanaged(u64, ViewRecord) = .empty,
    framebuffers: std.AutoHashMapUnmanaged(u64, FbRecord) = .empty,
    semaphores: std.AutoHashMapUnmanaged(u64, SemRecord) = .empty,
    render_passes: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    swapchains: std.AutoHashMapUnmanaged(u64, SwapchainRecord) = .empty,
    sc_image_owner: std.AutoHashMapUnmanaged(u64, vk.SwapchainKHR) = .empty,
    shader_modules: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    pipeline_caches: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    pipelines: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    desc_set_layouts: std.AutoHashMapUnmanaged(u64, bool) = .empty,
    pipeline_layouts: std.AutoHashMapUnmanaged(u64, bool) = .empty,

    // Stats & captured Vulkan create-info state for assertions.
    create_buffer_calls: usize = 0,
    last_buffer_usage: vk.Flags = 0,
    last_buffer_size: u64 = 0,
    last_dsl_bindings: [8]vk.DescriptorSetLayoutBinding = undefined,
    last_dsl_binding_count: u32 = 0,
    last_rp_attachment_count: u32 = 0,
    last_rp_has_depth_ref: bool = false,
    last_rp_depth_format: vk.Format = .undefined,
    last_rp_depth_load_op: vk.AttachmentLoadOp = .dont_care,
    last_fb_attachment_count: u32 = 0,
    create_pipeline_calls: usize = 0,
    last_pipe_cull_mode: vk.Flags = 0,
    last_pipe_front_face: vk.FrontFace = .counter_clockwise,
    last_pipe_has_depth_stencil: bool = false,
    last_pipe_depth_test_enable: vk.Bool32 = vk.FALSE,
    last_pipe_depth_write_enable: vk.Bool32 = vk.FALSE,
    last_pipe_depth_compare_op: vk.CompareOp = .never,
    last_pipe_blend_enable: vk.Bool32 = vk.FALSE,
    host_visible_alloc_sizes: std.ArrayList(u64) = .empty,
    device_local_alloc_sizes: std.ArrayList(u64) = .empty,

    // Scratch memory returned by vkMapMemory.
    map_backing: [4096]u8 = @splat(0),

    fn init(gpa: std.mem.Allocator) MockVk {
        return .{ .gpa = gpa };
    }

    fn deinit(self: *MockVk) void {
        self.memories.deinit(self.gpa);
        self.buffers.deinit(self.gpa);
        self.buffer_sizes.deinit(self.gpa);
        self.images.deinit(self.gpa);
        self.views.deinit(self.gpa);
        self.framebuffers.deinit(self.gpa);
        self.semaphores.deinit(self.gpa);
        self.render_passes.deinit(self.gpa);
        self.swapchains.deinit(self.gpa);
        self.sc_image_owner.deinit(self.gpa);
        self.shader_modules.deinit(self.gpa);
        self.pipeline_caches.deinit(self.gpa);
        self.pipelines.deinit(self.gpa);
        self.desc_set_layouts.deinit(self.gpa);
        self.pipeline_layouts.deinit(self.gpa);
        self.host_visible_alloc_sizes.deinit(self.gpa);
        self.device_local_alloc_sizes.deinit(self.gpa);
        self.cmd_pools.deinit(self.gpa);
        self.cmd_buffers.deinit(self.gpa);
        self.fences.deinit(self.gpa);
        self.present_calls.deinit(self.gpa);
        self.present_results.deinit(self.gpa);
    }

    fn allocId(self: *MockVk) u64 {
        const id = self.next_id;
        self.next_id += 1;
        return id;
    }

    fn maybeFail(self: *MockVk) ?vk.Result {
        self.api_calls += 1;
        if (self.fail_on_call != 0 and self.api_calls == self.fail_on_call) {
            return self.fail_result;
        }
        return null;
    }

    fn countAliveBool(map: *const std.AutoHashMapUnmanaged(u64, bool)) usize {
        var n: usize = 0;
        var it = map.valueIterator();
        while (it.next()) |v| {
            if (v.*) n += 1;
        }
        return n;
    }

    fn liveSwapchainResources(self: *const MockVk) usize {
        var n: usize = 0;
        var sc_it = self.swapchains.valueIterator();
        while (sc_it.next()) |sc| {
            if (sc.state != .destroyed) n += 1;
        }
        var v_it = self.views.valueIterator();
        while (v_it.next()) |v| {
            if (v.alive) n += 1;
        }
        var fb_it = self.framebuffers.valueIterator();
        while (fb_it.next()) |fb| {
            if (fb.alive) n += 1;
        }
        var sem_it = self.semaphores.valueIterator();
        while (sem_it.next()) |sem| {
            if (sem.alive) n += 1;
        }
        return n;
    }

    fn liveMemoryCount(self: *const MockVk) usize {
        var n: usize = 0;
        var it = self.memories.valueIterator();
        while (it.next()) |m| {
            if (m.alive) n += 1;
        }
        return n;
    }

    fn liveCmdBufCount(self: *const MockVk) usize {
        var n: usize = 0;
        var it = self.cmd_buffers.valueIterator();
        while (it.next()) |c| {
            if (c.alive) n += 1;
        }
        return n;
    }

    fn liveFenceCount(self: *const MockVk) usize {
        var n: usize = 0;
        var it = self.fences.valueIterator();
        while (it.next()) |f| {
            if (f.alive) n += 1;
        }
        return n;
    }

    fn fromQueue(q: vk.Queue) *MockVk {
        return @ptrCast(@alignCast(q.?));
    }

    fn fromInst(i: vk.Instance) *MockVk {
        return @ptrCast(@alignCast(i.?));
    }

    fn fromDev(d: vk.Device) *MockVk {
        return @ptrCast(@alignCast(d.?));
    }

    fn fromPhys(p: vk.PhysicalDevice) *MockVk {
        return @ptrCast(@alignCast(p.?));
    }

    // --- Instance callbacks ---
    fn vkGetPhysicalDeviceSurfaceCapabilitiesKHR(
        phys: vk.PhysicalDevice,
        _: vk.SurfaceKHR,
        caps: *vk.SurfaceCapabilitiesKHR,
    ) callconv(.c) vk.Result {
        const self = fromPhys(phys);
        if (self.maybeFail()) |err| return err;
        caps.* = .{
            .minImageCount = 2,
            .maxImageCount = 4,
            .currentExtent = self.surface_current_extent,
            .minImageExtent = .{ .width = 1, .height = 1 },
            .maxImageExtent = .{ .width = 4096, .height = 4096 },
            .maxImageArrayLayers = 1,
            .supportedTransforms = vk.SurfaceTransformKHR.identity_bit_khr,
            .currentTransform = vk.SurfaceTransformKHR.identity_bit_khr,
            .supportedCompositeAlpha = vk.CompositeAlphaKHR.opaque_bit_khr | vk.CompositeAlphaKHR.pre_multiplied_bit_khr,
            .supportedUsageFlags = vk.ImageUsage.color_attachment_bit,
        };
        return .success;
    }

    fn vkGetPhysicalDeviceSurfaceFormatsKHR(
        phys: vk.PhysicalDevice,
        _: vk.SurfaceKHR,
        count: *u32,
        fmts: ?[*]vk.SurfaceFormatKHR,
    ) callconv(.c) vk.Result {
        const self = fromPhys(phys);
        if (self.maybeFail()) |err| return err;
        if (fmts == null) {
            count.* = 1;
            return .success;
        }
        const n = @min(count.*, 1);
        if (n >= 1) {
            fmts.?[0] = .{
                .format = .b8g8r8a8_unorm,
                .colorSpace = .srgb_nonlinear_khr,
            };
        }
        count.* = n;
        return .success;
    }

    fn vkGetPhysicalDeviceSurfacePresentModesKHR(
        _: vk.PhysicalDevice,
        _: vk.SurfaceKHR,
        count: *u32,
        modes: ?[*]vk.PresentModeKHR,
    ) callconv(.c) vk.Result {
        if (modes == null) {
            count.* = 1;
            return .success;
        }
        if (count.* >= 1) modes.?[0] = .fifo_khr;
        count.* = @min(count.*, 1);
        return .success;
    }

    fn vkDestroySurfaceKHR(_: vk.Instance, _: vk.SurfaceKHR, _: ?*const vk.AllocationCallbacks) callconv(.c) void {}

    fn vkCreateXlibSurfaceKHR(
        inst: vk.Instance,
        _: *const vk.XlibSurfaceCreateInfoKHR,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.SurfaceKHR,
    ) callconv(.c) vk.Result {
        const self = fromInst(inst);
        if (self.maybeFail()) |err| return err;
        out.* = @fromBackingInt(@intCast(self.allocId()));
        return .success;
    }

    fn vkGetPhysicalDeviceSurfaceSupportKHR(
        _: vk.PhysicalDevice,
        _: u32,
        _: vk.SurfaceKHR,
        supported: *vk.Bool32,
    ) callconv(.c) vk.Result {
        supported.* = vk.TRUE;
        return .success;
    }

    // --- Device callbacks ---
    fn vkDeviceWaitIdle(d: vk.Device) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        self.wait_idle_calls += 1;
        self.saw_wait_idle_since_last_create = true;
        return .success;
    }

    fn vkCreateSwapchainKHR(
        d: vk.Device,
        ci: *const vk.SwapchainCreateInfoKHR,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.SwapchainKHR,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        self.last_old_swapchain_arg = ci.oldSwapchain;
        if (ci.oldSwapchain != .null_handle) {
            if (!self.saw_wait_idle_since_last_create) {
                self.missing_wait_idle_violation = true;
            }
            if (self.swapchains.getPtr(@backingInt(ci.oldSwapchain))) |rec| {
                // VUID-01285: oldSwapchain must NOT already be retired or destroyed!
                if (rec.state != .alive) {
                    self.vuid_01285_violation = true;
                }
                // Regardless of whether vkCreateSwapchainKHR succeeds or fails, oldSwapchain
                // becomes retired upon call!
                rec.state = .retired;
            } else {
                self.vuid_01285_violation = true;
            }
        }
        self.saw_wait_idle_since_last_create = false;
        self.create_swapchain_calls += 1;

        if (self.maybeFail()) |err| {
            out.* = .null_handle;
            return err;
        }

        const id = self.allocId();
        self.swapchains.put(self.gpa, id, .{ .state = .alive, .image_count = 3 }) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroySwapchainKHR(d: vk.Device, sc: vk.SwapchainKHR, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const rec = self.swapchains.getPtr(@backingInt(sc)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (rec.state == .destroyed) {
            self.double_destroy_count += 1;
            return;
        }
        if (rec.live_children != 0) {
            self.child_order_violation = true;
        }
        rec.state = .destroyed;
    }

    fn vkGetSwapchainImagesKHR(
        d: vk.Device,
        sc: vk.SwapchainKHR,
        count: *u32,
        imgs: ?[*]vk.Image,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        const rec = self.swapchains.getPtr(@backingInt(sc)) orelse {
            self.retired_access_violation = true;
            return .error_out_of_date_khr;
        };
        if (rec.state != .alive) {
            self.retired_access_violation = true;
        }
        if (self.maybeFail()) |err| return err;

        if (imgs == null) {
            count.* = rec.image_count;
            return .success;
        }
        const n = @min(count.*, rec.image_count);
        for (0..n) |i| {
            const img_id = (@backingInt(sc) << 16) + i + 1;
            const img_h: vk.Image = @fromBackingInt(@intCast(img_id));
            imgs.?[i] = img_h;
            self.sc_image_owner.put(self.gpa, img_id, sc) catch @panic("test OOM");
        }
        count.* = n;
        return .success;
    }

    fn vkAcquireNextImageKHR(
        d: vk.Device,
        sc: vk.SwapchainKHR,
        _: u64,
        sem: vk.Semaphore,
        _: vk.Fence,
        out_idx: *u32,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        self.acquire_calls += 1;
        const rec = self.swapchains.getPtr(@backingInt(sc)) orelse {
            self.retired_access_violation = true;
            return .error_out_of_date_khr;
        };
        if (rec.state != .alive) {
            self.retired_access_violation = true;
            return .error_out_of_date_khr;
        }
        switch (self.acquire_result) {
            // VUID-07783: the semaphore is not signaled when no image is acquired.
            .timeout, .not_ready => return self.acquire_result,
            else => {},
        }
        if (sem != .null_handle) {
            if (self.semaphores.getPtr(@backingInt(sem))) |srec| {
                // VUID-01286: semaphore must be alive and unsignaled.
                if (!srec.alive or srec.signaled) {
                    self.vuid_01286_violation = true;
                }
                srec.signaled = true;
            } else {
                self.vuid_01286_violation = true;
            }
        }
        out_idx.* = 0;
        return self.acquire_result;
    }

    /// Simulates a queue submit waiting on (consuming) a signaled binary semaphore.
    fn consumeSemaphore(self: *MockVk, sem: vk.Semaphore) void {
        if (self.semaphores.getPtr(@backingInt(sem))) |rec| rec.signaled = false;
    }

    fn vkCreateImageView(
        d: vk.Device,
        ci: *const vk.ImageViewCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.ImageView,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        const owner = self.sc_image_owner.get(@backingInt(ci.image)) orelse .null_handle;
        if (owner != .null_handle) {
            if (self.swapchains.getPtr(@backingInt(owner))) |sc_rec| {
                sc_rec.live_children += 1;
            }
        }
        self.views.put(self.gpa, id, .{ .owner_sc = owner, .alive = true }) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyImageView(d: vk.Device, view: vk.ImageView, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const rec = self.views.getPtr(@backingInt(view)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!rec.alive) {
            self.double_destroy_count += 1;
            return;
        }
        rec.alive = false;
        if (rec.owner_sc != .null_handle) {
            if (self.swapchains.getPtr(@backingInt(rec.owner_sc))) |sc_rec| {
                sc_rec.live_children -= 1;
            }
        }
    }

    fn vkCreateFramebuffer(
        d: vk.Device,
        ci: *const vk.FramebufferCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.Framebuffer,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        self.last_fb_attachment_count = ci.attachmentCount;
        const id = self.allocId();
        var owner: vk.SwapchainKHR = .null_handle;
        if (ci.attachmentCount > 0) {
            if (self.views.get(@backingInt(ci.pAttachments.?[0]))) |v| {
                owner = v.owner_sc;
            }
        }
        if (owner != .null_handle) {
            if (self.swapchains.getPtr(@backingInt(owner))) |sc_rec| {
                sc_rec.live_children += 1;
            }
        }
        self.framebuffers.put(self.gpa, id, .{ .owner_sc = owner, .alive = true }) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyFramebuffer(d: vk.Device, fb: vk.Framebuffer, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const rec = self.framebuffers.getPtr(@backingInt(fb)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!rec.alive) {
            self.double_destroy_count += 1;
            return;
        }
        rec.alive = false;
        if (rec.owner_sc != .null_handle) {
            if (self.swapchains.getPtr(@backingInt(rec.owner_sc))) |sc_rec| {
                sc_rec.live_children -= 1;
            }
        }
    }

    fn vkCreateSemaphore(
        d: vk.Device,
        _: *const vk.SemaphoreCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.Semaphore,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.semaphores.put(self.gpa, id, .{ .alive = true, .signaled = false }) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroySemaphore(d: vk.Device, sem: vk.Semaphore, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.semaphores.getPtr(@backingInt(sem)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.alive) {
            self.double_destroy_count += 1;
            return;
        }
        ptr.alive = false;
    }

    fn vkCreateRenderPass(
        d: vk.Device,
        ci: *const vk.RenderPassCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.RenderPass,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        self.last_rp_attachment_count = ci.attachmentCount;
        self.last_rp_has_depth_ref = ci.subpassCount > 0 and ci.pSubpasses != null and ci.pSubpasses.?[0].pDepthStencilAttachment != null;
        if (ci.attachmentCount >= 2 and ci.pAttachments != null) {
            self.last_rp_depth_format = ci.pAttachments.?[1].format;
            self.last_rp_depth_load_op = ci.pAttachments.?[1].loadOp;
        } else {
            self.last_rp_depth_format = .undefined;
            self.last_rp_depth_load_op = .dont_care;
        }
        const id = self.allocId();
        self.render_passes.put(self.gpa, id, true) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyRenderPass(d: vk.Device, rp: vk.RenderPass, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.render_passes.getPtr(@backingInt(rp)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) {
            self.double_destroy_count += 1;
            return;
        }
        ptr.* = false;
    }

    fn vkAllocateMemory(
        d: vk.Device,
        ai: *const vk.MemoryAllocateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.DeviceMemory,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.memories.put(self.gpa, id, .{
            .size = ai.allocationSize,
            .mem_type = ai.memoryTypeIndex,
        }) catch @panic("test OOM");
        if (ai.memoryTypeIndex == 0) {
            self.device_local_alloc_sizes.append(self.gpa, ai.allocationSize) catch @panic("test OOM");
        } else if (ai.memoryTypeIndex == 1) {
            self.host_visible_alloc_sizes.append(self.gpa, ai.allocationSize) catch @panic("test OOM");
        }
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkFreeMemory(d: vk.Device, mem: vk.DeviceMemory, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const rec = self.memories.getPtr(@backingInt(mem)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!rec.alive) {
            self.double_destroy_count += 1;
            return;
        }
        if (rec.mapped) {
            self.child_order_violation = true;
        }
        rec.alive = false;
    }

    fn vkMapMemory(
        d: vk.Device,
        mem: vk.DeviceMemory,
        _: vk.DeviceSize,
        _: vk.DeviceSize,
        _: vk.Flags,
        out_ptr: *?*anyopaque,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const rec = self.memories.getPtr(@backingInt(mem)) orelse return .error_memory_map_failed;
        rec.mapped = true;
        out_ptr.* = @ptrCast(&self.map_backing[0]);
        return .success;
    }

    fn vkUnmapMemory(d: vk.Device, mem: vk.DeviceMemory) callconv(.c) void {
        const self = fromDev(d);
        if (self.memories.getPtr(@backingInt(mem))) |rec| {
            rec.mapped = false;
        }
    }

    fn vkCreateBuffer(d: vk.Device, ci: *const vk.BufferCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.Buffer) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        self.create_buffer_calls += 1;
        self.last_buffer_usage = ci.usage;
        self.last_buffer_size = ci.size;
        const id = self.allocId();
        self.buffers.put(self.gpa, id, true) catch @panic("test OOM");
        self.buffer_sizes.put(self.gpa, id, ci.size) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyBuffer(d: vk.Device, b: vk.Buffer, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.buffers.getPtr(@backingInt(b)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
    }

    fn vkGetBufferMemoryRequirements(d: vk.Device, b: vk.Buffer, req: *vk.MemoryRequirements) callconv(.c) void {
        const self = fromDev(d);
        const sz = self.buffer_sizes.get(@backingInt(b)) orelse 256;
        req.* = .{ .size = sz, .alignment = 256, .memoryTypeBits = 0b11 };
    }

    fn vkBindBufferMemory(_: vk.Device, _: vk.Buffer, _: vk.DeviceMemory, _: vk.DeviceSize) callconv(.c) vk.Result {
        return .success;
    }

    fn vkCreateImage(d: vk.Device, _: *const vk.ImageCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.Image) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.images.put(self.gpa, id, true) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyImage(d: vk.Device, img: vk.Image, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.images.getPtr(@backingInt(img)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
    }

    fn vkGetImageMemoryRequirements(_: vk.Device, _: vk.Image, req: *vk.MemoryRequirements) callconv(.c) void {
        req.* = .{ .size = 4096, .alignment = 256, .memoryTypeBits = 0b11 };
    }

    fn vkBindImageMemory(_: vk.Device, _: vk.Image, _: vk.DeviceMemory, _: vk.DeviceSize) callconv(.c) vk.Result {
        return .success;
    }

    fn vkCreateDescriptorSetLayout(d: vk.Device, ci: *const vk.DescriptorSetLayoutCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.DescriptorSetLayout) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const n = @min(ci.bindingCount, @as(u32, self.last_dsl_bindings.len));
        self.last_dsl_binding_count = ci.bindingCount;
        if (ci.pBindings) |bindings| {
            for (0..n) |i| {
                self.last_dsl_bindings[i] = bindings[i];
            }
        }
        const id = self.allocId();
        self.desc_set_layouts.put(self.gpa, id, true) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyDescriptorSetLayout(d: vk.Device, h: vk.DescriptorSetLayout, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.desc_set_layouts.getPtr(@backingInt(h)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
    }

    fn vkCreatePipelineLayout(d: vk.Device, _: *const vk.PipelineLayoutCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.PipelineLayout) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.pipeline_layouts.put(self.gpa, id, true) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyPipelineLayout(d: vk.Device, h: vk.PipelineLayout, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.pipeline_layouts.getPtr(@backingInt(h)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
    }

    fn vkCreateShaderModule(d: vk.Device, _: *const vk.ShaderModuleCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.ShaderModule) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.shader_modules.put(self.gpa, id, true) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyShaderModule(d: vk.Device, h: vk.ShaderModule, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.shader_modules.getPtr(@backingInt(h)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
    }

    fn vkCreatePipelineCache(d: vk.Device, _: *const vk.PipelineCacheCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.PipelineCache) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.pipeline_caches.put(self.gpa, id, true) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyPipelineCache(d: vk.Device, h: vk.PipelineCache, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.pipeline_caches.getPtr(@backingInt(h)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
    }

    fn vkCreateGraphicsPipelines(
        d: vk.Device,
        _: vk.PipelineCache,
        count: u32,
        infos: [*]const vk.GraphicsPipelineCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: [*]vk.Pipeline,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        self.create_pipeline_calls += 1;
        if (self.maybeFail()) |err| return err;
        if (count > 0) {
            const info = infos[0];
            if (info.pRasterizationState) |rs| {
                self.last_pipe_cull_mode = rs.cullMode;
                self.last_pipe_front_face = rs.frontFace;
            }
            if (info.pDepthStencilState) |ds| {
                self.last_pipe_has_depth_stencil = true;
                self.last_pipe_depth_test_enable = ds.depthTestEnable;
                self.last_pipe_depth_write_enable = ds.depthWriteEnable;
                self.last_pipe_depth_compare_op = ds.depthCompareOp;
            } else {
                self.last_pipe_has_depth_stencil = false;
                self.last_pipe_depth_test_enable = vk.FALSE;
                self.last_pipe_depth_write_enable = vk.FALSE;
                self.last_pipe_depth_compare_op = .never;
            }
            if (info.pColorBlendState) |cb| {
                if (cb.attachmentCount > 0 and cb.pAttachments != null) {
                    self.last_pipe_blend_enable = cb.pAttachments.?[0].blendEnable;
                }
            }
        }
        for (0..count) |i| {
            const id = self.allocId();
            self.pipelines.put(self.gpa, id, true) catch @panic("test OOM");
            out[i] = @fromBackingInt(@intCast(id));
        }
        return .success;
    }

    fn vkDestroyPipeline(d: vk.Device, h: vk.Pipeline, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.pipelines.getPtr(@backingInt(h)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
    }

    fn vkCreateCommandPool(
        d: vk.Device,
        _: *const vk.CommandPoolCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.CommandPool,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.cmd_pools.put(self.gpa, id, true) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyCommandPool(d: vk.Device, pool: vk.CommandPool, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const ptr = self.cmd_pools.getPtr(@backingInt(pool)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!ptr.*) self.double_destroy_count += 1;
        ptr.* = false;
        // Destroying a pool implicitly frees all command buffers allocated from it.
        var it = self.cmd_buffers.valueIterator();
        while (it.next()) |rec| {
            if (rec.pool == pool) rec.alive = false;
        }
    }

    fn vkResetCommandPool(d: vk.Device, _: vk.CommandPool, _: vk.Flags) callconv(.c) vk.Result {
        const self = fromDev(d);
        self.reset_cmd_pool_calls += 1;
        if (self.maybeFail()) |err| return err;
        return .success;
    }

    fn vkAllocateCommandBuffers(
        d: vk.Device,
        ai: *const vk.CommandBufferAllocateInfo,
        out: [*]vk.CommandBuffer,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        for (0..ai.commandBufferCount) |i| {
            const id = self.allocId();
            self.cmd_buffers.put(self.gpa, id, .{ .pool = ai.commandPool, .alive = true }) catch @panic("test OOM");
            out[i] = @ptrFromInt(@as(usize, @intCast(id * 8)));
        }
        return .success;
    }

    fn vkFreeCommandBuffers(
        d: vk.Device,
        pool: vk.CommandPool,
        count: u32,
        cbs: [*]const vk.CommandBuffer,
    ) callconv(.c) void {
        const self = fromDev(d);
        for (0..count) |i| {
            self.free_cmd_buf_calls += 1;
            const id: u64 = @intFromPtr(cbs[i].?) / 8;
            const rec = self.cmd_buffers.getPtr(id) orelse {
                self.double_destroy_count += 1;
                return;
            };
            if (!rec.alive or rec.pool != pool) self.double_destroy_count += 1;
            rec.alive = false;
        }
    }

    fn vkResetCommandBuffer(cb: vk.CommandBuffer, _: vk.Flags) callconv(.c) vk.Result {
        _ = cb;
        // Tracked via per-test wrapper when needed; default succeeds.
        return .success;
    }

    fn vkCreateFence(
        d: vk.Device,
        _: *const vk.FenceCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.Fence,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.fences.put(self.gpa, id, .{ .alive = true, .status = .not_ready }) catch @panic("test OOM");
        out.* = @fromBackingInt(@intCast(id));
        return .success;
    }

    fn vkDestroyFence(d: vk.Device, fence: vk.Fence, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        const self = fromDev(d);
        const rec = self.fences.getPtr(@backingInt(fence)) orelse {
            self.double_destroy_count += 1;
            return;
        };
        if (!rec.alive) self.double_destroy_count += 1;
        rec.alive = false;
    }

    fn vkGetFenceStatus(d: vk.Device, fence: vk.Fence) callconv(.c) vk.Result {
        const self = fromDev(d);
        self.get_fence_status_calls += 1;
        const rec = self.fences.get(@backingInt(fence)) orelse return .error_device_lost;
        if (!rec.alive) return .error_device_lost;
        return rec.status;
    }

    fn vkWaitForFences(
        d: vk.Device,
        count: u32,
        fences: [*]const vk.Fence,
        _: vk.Bool32,
        _: u64,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        self.wait_fences_calls += 1;
        if (self.maybeFail()) |err| return err;
        for (0..count) |i| {
            if (self.fences.getPtr(@backingInt(fences[i]))) |rec| {
                rec.status = .success;
            }
        }
        return .success;
    }

    fn vkQueuePresentKHR(q: vk.Queue, pi: *const vk.PresentInfoKHR) callconv(.c) vk.Result {
        const self = fromQueue(q);
        const sc: vk.SwapchainKHR = if (pi.swapchainCount > 0 and pi.pSwapchains != null) pi.pSwapchains.?[0] else .null_handle;
        const sem: vk.Semaphore = if (pi.waitSemaphoreCount > 0 and pi.pWaitSemaphores != null) pi.pWaitSemaphores.?[0] else .null_handle;
        const idx: u32 = if (pi.swapchainCount > 0 and pi.pImageIndices != null) pi.pImageIndices.?[0] else 0;
        self.present_calls.append(self.gpa, .{
            .wait_sem_count = pi.waitSemaphoreCount,
            .wait_sem = sem,
            .swapchain_count = pi.swapchainCount,
            .swapchain = sc,
            .image_index = idx,
            .had_results_ptr = (pi.pResults != null),
        }) catch @panic("test OOM");
        return self.present_results.get(@backingInt(sc)) orelse .success;
    }

    fn makeInstance(self: *MockVk) instance_mod.Instance {
        var disp: loader_mod.InstanceDispatch = undefined;
        disp.vkDestroySurfaceKHR = vkDestroySurfaceKHR;
        disp.vkCreateXlibSurfaceKHR = vkCreateXlibSurfaceKHR;
        disp.vkGetPhysicalDeviceSurfaceSupportKHR = vkGetPhysicalDeviceSurfaceSupportKHR;
        disp.vkGetPhysicalDeviceSurfaceCapabilitiesKHR = vkGetPhysicalDeviceSurfaceCapabilitiesKHR;
        disp.vkGetPhysicalDeviceSurfaceFormatsKHR = vkGetPhysicalDeviceSurfaceFormatsKHR;
        disp.vkGetPhysicalDeviceSurfacePresentModesKHR = vkGetPhysicalDeviceSurfacePresentModesKHR;
        return .{
            .handle = @ptrCast(self),
            .disp = disp,
            .api_version = vk.API_VERSION_1_1,
            .has_surface = true,
            .has_xlib_surface = true,
            .has_wayland_surface = false,
            .has_debug_utils = false,
        };
    }

    fn makeDevice(self: *MockVk) device_mod.Device {
        var disp: loader_mod.DeviceDispatch = undefined;
        disp.vkDeviceWaitIdle = vkDeviceWaitIdle;
        disp.vkAllocateMemory = vkAllocateMemory;
        disp.vkFreeMemory = vkFreeMemory;
        disp.vkMapMemory = vkMapMemory;
        disp.vkUnmapMemory = vkUnmapMemory;
        disp.vkCreateBuffer = vkCreateBuffer;
        disp.vkDestroyBuffer = vkDestroyBuffer;
        disp.vkGetBufferMemoryRequirements = vkGetBufferMemoryRequirements;
        disp.vkBindBufferMemory = vkBindBufferMemory;
        disp.vkCreateImage = vkCreateImage;
        disp.vkDestroyImage = vkDestroyImage;
        disp.vkGetImageMemoryRequirements = vkGetImageMemoryRequirements;
        disp.vkBindImageMemory = vkBindImageMemory;
        disp.vkCreateImageView = vkCreateImageView;
        disp.vkDestroyImageView = vkDestroyImageView;
        disp.vkCreateShaderModule = vkCreateShaderModule;
        disp.vkDestroyShaderModule = vkDestroyShaderModule;
        disp.vkCreatePipelineLayout = vkCreatePipelineLayout;
        disp.vkDestroyPipelineLayout = vkDestroyPipelineLayout;
        disp.vkCreatePipelineCache = vkCreatePipelineCache;
        disp.vkDestroyPipelineCache = vkDestroyPipelineCache;
        disp.vkCreateGraphicsPipelines = vkCreateGraphicsPipelines;
        disp.vkDestroyPipeline = vkDestroyPipeline;
        disp.vkCreateRenderPass = vkCreateRenderPass;
        disp.vkDestroyRenderPass = vkDestroyRenderPass;
        disp.vkCreateFramebuffer = vkCreateFramebuffer;
        disp.vkDestroyFramebuffer = vkDestroyFramebuffer;
        disp.vkCreateDescriptorSetLayout = vkCreateDescriptorSetLayout;
        disp.vkDestroyDescriptorSetLayout = vkDestroyDescriptorSetLayout;
        disp.vkCreateSemaphore = vkCreateSemaphore;
        disp.vkDestroySemaphore = vkDestroySemaphore;
        disp.vkCreateSwapchainKHR = vkCreateSwapchainKHR;
        disp.vkDestroySwapchainKHR = vkDestroySwapchainKHR;
        disp.vkGetSwapchainImagesKHR = vkGetSwapchainImagesKHR;
        disp.vkAcquireNextImageKHR = vkAcquireNextImageKHR;
        disp.vkQueuePresentKHR = vkQueuePresentKHR;
        disp.vkCreateCommandPool = vkCreateCommandPool;
        disp.vkDestroyCommandPool = vkDestroyCommandPool;
        disp.vkResetCommandPool = vkResetCommandPool;
        disp.vkAllocateCommandBuffers = vkAllocateCommandBuffers;
        disp.vkFreeCommandBuffers = vkFreeCommandBuffers;
        disp.vkResetCommandBuffer = vkResetCommandBuffer;
        disp.vkCreateFence = vkCreateFence;
        disp.vkDestroyFence = vkDestroyFence;
        disp.vkGetFenceStatus = vkGetFenceStatus;
        disp.vkWaitForFences = vkWaitForFences;

        var mem_props = std.mem.zeroes(vk.PhysicalDeviceMemoryProperties);
        mem_props.memoryTypeCount = 2;
        mem_props.memoryTypes[0] = .{ .propertyFlags = vk.MemoryProperty.device_local_bit, .heapIndex = 0 };
        mem_props.memoryTypes[1] = .{
            .propertyFlags = vk.MemoryProperty.host_visible_bit | vk.MemoryProperty.host_coherent_bit,
            .heapIndex = 1,
        };
        mem_props.memoryHeapCount = 2;

        return .{
            .phys = @ptrCast(self),
            .handle = @ptrCast(self),
            .disp = disp,
            .graphics_queue_family = 0,
            .graphics_queue = @ptrCast(self),
            .props = std.mem.zeroes(vk.PhysicalDeviceProperties),
            .mem_props = mem_props,
            .has_swapchain = true,
            .supports_a8 = true,
            .supports_3d = true,
            .unified_memory = false,
            .max_image_size = 4096,
        };
    }
};

test "DescriptorManager allocates dummy_ubo_buf as dedicated 256B instead of 64 MiB block" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    var descs = try descriptors_mod.DescriptorManager.init(&dev, &mem, &diag);
    defer descs.deinit(&dev, &mem);

    // Exactly one HOST_VISIBLE allocation of 256B (dedicated), never a 64 MiB suballoc block.
    try std.testing.expectEqual(@as(usize, 1), mock.host_visible_alloc_sizes.items.len);
    try std.testing.expectEqual(descriptors_mod.dummy_user_ubo_size, mock.host_visible_alloc_sizes.items[0]);
    try std.testing.expectEqual(@as(u64, 0), mock.double_destroy_count);
}

test "MemoryAllocator reclaims idle empty 64 MiB blocks after grace period while keeping tombstones" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    const dev_flags = vk.MemoryProperty.device_local_bit;
    const host_flags = vk.MemoryProperty.host_visible_bit | vk.MemoryProperty.host_coherent_bit;

    // Class A (device_local, non-linear, unmapped): keep 1 tiny live alloc in block 0,
    // spill 2x 24 MiB into block 0 and 1x 24 MiB into block 1.
    const tiny = try mem.alloc(.{ .size = 4096, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const a1 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const a2 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const a3 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    try std.testing.expectEqual(@as(usize, 0), tiny.block_index);
    try std.testing.expectEqual(@as(usize, 1), a3.block_index);

    // Class B (host_visible, linear, mapped): allocate 1 block (block 2) and immediately free it.
    const b1 = try mem.alloc(.{ .size = 4096, .alignment = 256, .memoryTypeBits = 0b11 }, host_flags, 0, true, true, false, &diag);
    try std.testing.expectEqual(@as(usize, 2), b1.block_index);

    // Free burst allocs in class A (leaving `tiny` alive in block 0; block 1 becomes empty)
    // and free `b1` (block 2 becomes empty).
    mem.free(a1);
    mem.free(a2);
    mem.free(a3);
    mem.free(b1);

    try std.testing.expectEqual(@as(usize, 3), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 3), mock.liveMemoryCount());

    // Advance 119 frames: within 120-frame grace period -> 0 blocks reclaimed.
    for (0..memory_mod.default_empty_block_grace_frames - 1) |_| {
        try std.testing.expectEqual(@as(usize, 0), mem.onFrameComplete());
    }
    try std.testing.expectEqual(@as(usize, 3), mem.liveBlockCount());

    // Frame 120: class A already has active block 0, so empty block 1 is reclaimed!
    // Class B has only block 2, so keep_one_per_class retains it warm.
    try std.testing.expectEqual(@as(usize, 1), mem.onFrameComplete());
    try std.testing.expectEqual(@as(usize, 2), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 2), mock.liveMemoryCount());

    // Tombstone check: block 0 (`tiny`) and block 2 keep their indices without shifting.
    try std.testing.expect(mem.blocks.items[0] != null);
    try std.testing.expect(mem.blocks.items[1] == null);
    try std.testing.expect(mem.blocks.items[2] != null);

    // Explicit trim reclaims even the last warm empty block (block 2).
    try std.testing.expectEqual(@as(usize, 1), mem.reclaimAllEmptyBlocks());
    try std.testing.expectEqual(@as(usize, 1), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 1), mock.liveMemoryCount());

    // Freeing `tiny` still resolves block_index 0 cleanly, then trim reclaims block 0.
    mem.free(tiny);
    try std.testing.expectEqual(@as(usize, 1), mem.reclaimAllEmptyBlocks());
    try std.testing.expectEqual(@as(usize, 0), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 0), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
    try std.testing.expect(!mock.child_order_violation);
}

test "ensureSwapchain N-th API failure injection obeys VUID-01285 and VUID-01286 with zero leaks" {
    const gpa = std.testing.allocator;

    // Sweep every single API failure point from call 1..30 during a recreate of a live swapchain
    // that has an unconsumed signaled acquire semaphore.
    var fail_at: usize = 1;
    while (fail_at <= 30) : (fail_at += 1) {
        var mock = MockVk.init(gpa);
        defer mock.deinit();

        const inst = mock.makeInstance();
        const dev = mock.makeDevice();
        var rp_cache = renderpass_mod.RenderPassCache{};
        defer rp_cache.deinit(gpa, &dev);

        var surf = try gpa.create(swapchain_mod.Surface);
        surf.* = .{
            .vk_surface = @fromBackingInt(@intCast(999)),
            .transparent = false,
            .is_wayland = false,
        };
        defer surf.deinit(gpa, &inst, &dev);

        // Pre-create per-frame acquire semaphores matching Surface.init.
        const sem_ci = vk.SemaphoreCreateInfo{};
        for (&surf.acquire_sems) |*sem| {
            try std.testing.expectEqual(vk.Result.success, dev.disp.vkCreateSemaphore(dev.handle, &sem_ci, null, sem));
        }

        var diag = Diag.none();

        // Step 1: initial swapchain creation succeeds.
        try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));
        const sc1 = surf.swapchain;
        try std.testing.expect(sc1 != .null_handle);
        try std.testing.expectEqual(@as(usize, 3), surf.images.items.len);
        try std.testing.expectEqual(@as(usize, 3), surf.render_sems.items.len);

        // Acquire image on slot 0 -> signals acquire_sems[0] and sets acquire_wait_pending = true.
        try std.testing.expectEqual(
            swapchain_mod.AcquireResult.newly_acquired,
            try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 0, null, &diag),
        );
        try std.testing.expect(surf.acquire_wait_pending);
        const old_acq_sem = surf.acquire_sems[0];
        try std.testing.expect(mock.semaphores.get(@backingInt(old_acq_sem)).?.signaled);
        surf.needs_recreate = true;

        // Step 2: inject failure at the N-th Vulkan API call during recreate.
        mock.api_calls = 0;
        mock.fail_on_call = fail_at;
        mock.fail_result = .error_out_of_device_memory;

        const recreate_res = surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, null, &diag);
        mock.fail_on_call = 0;

        if (recreate_res) |ok| {
            // Reached past the total number of API calls in ensureSwapchain: recreate succeeded!
            try std.testing.expect(ok);
            try std.testing.expect(surf.swapchain != .null_handle);
            try std.testing.expect(surf.swapchain != sc1);
            try std.testing.expect(!surf.needs_recreate);
            try std.testing.expect(!surf.acquire_wait_pending);
            try std.testing.expect(surf.acquire_sems[0] != old_acq_sem);
            try std.testing.expect(!mock.semaphores.get(@backingInt(surf.acquire_sems[0])).?.signaled);
            try std.testing.expectEqual(@as(usize, 3), surf.images.items.len);
            try std.testing.expectEqual(@as(usize, 3), surf.render_sems.items.len);
            // New swapchain (1 + 3 views + 3 FBs + 3 render sems = 10) + 3 acquire sems = 13.
            try std.testing.expectEqual(@as(usize, 13), mock.liveSwapchainResources());

            // Subsequent acquire on slot 0 must obey VUID-01286 (unsignaled semaphore).
            try std.testing.expectEqual(
                swapchain_mod.AcquireResult.newly_acquired,
                try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 0, null, &diag),
            );
        } else |_| {
            // If vkCreateSwapchainKHR was reached (retiring sc1), active state must be completely detached
            // and ALL old + staged swapchain resources destroyed (only 3 acquire sems remain).
            const sc1_rec = mock.swapchains.get(@backingInt(sc1)).?;
            if (sc1_rec.state != .alive) {
                try std.testing.expectEqual(HandleState.destroyed, sc1_rec.state);
                try std.testing.expectEqual(vk.SwapchainKHR.null_handle, surf.swapchain);
                try std.testing.expect(surf.needs_recreate);
                try std.testing.expectEqual(@as(?u32, null), surf.acquired_index);
                try std.testing.expect(!surf.acquire_wait_pending);
                try std.testing.expect(surf.acquire_sems[0] != old_acq_sem);
                try std.testing.expectEqual(@as(usize, 0), surf.images.items.len);
                try std.testing.expectEqual(@as(usize, 0), surf.render_sems.items.len);
                try std.testing.expectEqual(@as(usize, 3), mock.liveSwapchainResources());

                // Step 3: retry must pass oldSwapchain = .null_handle (never retired sc1) and succeed!
                try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, null, &diag));
                try std.testing.expectEqual(vk.SwapchainKHR.null_handle, mock.last_old_swapchain_arg);
                try std.testing.expect(surf.swapchain != .null_handle);
                try std.testing.expect(!surf.needs_recreate);
                try std.testing.expectEqual(@as(usize, 13), mock.liveSwapchainResources());
                try std.testing.expectEqual(
                    swapchain_mod.AcquireResult.newly_acquired,
                    try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 0, null, &diag),
                );
            } else {
                // Failed before vkCreateSwapchainKHR (get_caps, get_formats, waitIdleChecked,
                // or acquire semaphore recreation): sc1 was never retired and remains intact.
                try std.testing.expectEqual(sc1, surf.swapchain);
                const live_acq: usize = if (surf.acquire_sems[0] == .null_handle) 2 else 3;
                try std.testing.expectEqual(10 + live_acq, mock.liveSwapchainResources());

                // Retry after transient failure must recreate the semaphore & swapchain cleanly.
                try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, null, &diag));
                try std.testing.expect(surf.acquire_sems[0] != .null_handle);
                try std.testing.expect(surf.acquire_sems[0] != old_acq_sem);
                try std.testing.expect(!surf.acquire_wait_pending);
                try std.testing.expectEqual(@as(usize, 13), mock.liveSwapchainResources());
                try std.testing.expectEqual(
                    swapchain_mod.AcquireResult.newly_acquired,
                    try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 0, null, &diag),
                );
            }
        }

        // Verify zero spec violations across the entire failure/retry cycle.
        try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
        try std.testing.expect(!mock.vuid_01285_violation);
        try std.testing.expect(!mock.vuid_01286_violation);
        try std.testing.expect(!mock.retired_access_violation);
        try std.testing.expect(!mock.child_order_violation);
        try std.testing.expect(!mock.missing_wait_idle_violation);
    }
}

test "ensureSwapchain host OOM sweep destroys staged and retired resources cleanly" {
    const scenario = struct {
        fn run(gpa: std.mem.Allocator) anyerror!void {
            // Mock bookkeeping uses std.testing.allocator so injected OOM hits production code only.
            var mock = MockVk.init(std.testing.allocator);
            defer mock.deinit();

            const inst = mock.makeInstance();
            const dev = mock.makeDevice();
            var rp_cache = renderpass_mod.RenderPassCache{};
            defer rp_cache.deinit(gpa, &dev);

            var surf = swapchain_mod.Surface{
                .vk_surface = @fromBackingInt(@intCast(777)),
                .transparent = false,
                .is_wayland = false,
            };
            defer {
                for (surf.images.items) |img| {
                    if (img.framebuffer != .null_handle) dev.disp.vkDestroyFramebuffer(dev.handle, img.framebuffer, null);
                    if (img.view != .null_handle) dev.disp.vkDestroyImageView(dev.handle, img.view, null);
                }
                surf.images.deinit(gpa);
                for (surf.render_sems.items) |sem| {
                    if (sem != .null_handle) dev.disp.vkDestroySemaphore(dev.handle, sem, null);
                }
                surf.render_sems.deinit(gpa);
                if (surf.swapchain != .null_handle) {
                    dev.disp.vkDestroySwapchainKHR.?(dev.handle, surf.swapchain, null);
                }
                std.debug.assert(mock.liveSwapchainResources() == 0);
                std.debug.assert(mock.double_destroy_count == 0);
                std.debug.assert(!mock.vuid_01285_violation);
                std.debug.assert(!mock.retired_access_violation);
                std.debug.assert(!mock.child_order_violation);
            }

            var diag = Diag.none();
            _ = try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 320, 240, null, &diag);
            surf.needs_recreate = true;
            _ = try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag);
        }
    }.run;

    try std.testing.checkAllAllocationFailures(std.testing.allocator, scenario, .{});
}

test "Per-shader PSO cache ownership tracks live_pipelines and destroys cleanly on shader disposal" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);

    var diag = Diag.none();
    var pcache = try pipeline_mod.PipelineCache.init(&dev, &diag);
    defer pcache.deinit(gpa, &dev);

    // Valid minimal 20-byte SPIR-V blobs (magic 0x07230203 + 4 header words).
    const vs_words = [_]u32{ 0x07230203, 0x00010000, 0, 1, 0 };
    const fs1_words = [_]u32{ 0x07230203, 0x00010000, 1, 1, 0 };
    const fs2_words = [_]u32{ 0x07230203, 0x00010000, 2, 1, 0 };

    const vs_bytes = std.mem.sliceAsBytes(&vs_words);
    const fs1_bytes = std.mem.sliceAsBytes(&fs1_words);
    const fs2_bytes = std.mem.sliceAsBytes(&fs2_words);

    const makeDesc = struct {
        fn build(vs: []const u8, fs: []const u8) abi.ShaderDesc {
            return .{
                .struct_size = @sizeOf(abi.ShaderDesc),
                .format = @backingInt(abi.ShaderFormat.spirv),
                .texture_count = 1,
                .user_uniform_dwords = 0,
                .flags = 0,
                .reserved = 0,
                .vertex = .{ .code = vs.ptr, .code_len = vs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
                .fragment = .{ .code = fs.ptr, .code_len = fs.len, .entry = "main", .entry_len = 4, .reserved = 0 },
            };
        }
    }.build;

    const desc1 = makeDesc(vs_bytes, fs1_bytes);
    const desc2 = makeDesc(vs_bytes, fs2_bytes);

    var sh1 = try pcache.createShader(gpa, &dev, &desc1, &diag);
    var sh1_alive = true;
    defer if (sh1_alive) sh1.deinit(gpa, &dev);

    var sh2 = try pcache.createShader(gpa, &dev, &desc2, &diag);
    defer sh2.deinit(gpa, &dev);

    // Both shaders share the cached vertex module.
    try std.testing.expectEqual(sh1.vert_module, sh2.vert_module);
    try std.testing.expect(sh1.frag_module != sh2.frag_module);

    const blend_src_over = abi.Blend{ .src_rgb = 1, .dst_rgb = 5, .op_rgb = 0, .src_a = 1, .dst_a = 5, .op_a = 0 };
    const blend_copy = abi.Blend{ .src_rgb = 1, .dst_rgb = 0, .op_rgb = 0, .src_a = 1, .dst_a = 0, .op_a = 0 };
    const pl: vk.PipelineLayout = @fromBackingInt(@intCast(1));

    const default_rs = abi.RenderState{};
    const p1a = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh1, blend_src_over, .r8g8b8a8_unorm, false, default_rs, &diag);
    const p1a_hit = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh1, blend_src_over, .r8g8b8a8_unorm, false, default_rs, &diag);
    try std.testing.expectEqual(p1a, p1a_hit);
    try std.testing.expectEqual(@as(usize, 1), mock.create_pipeline_calls);

    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh1, blend_copy, .b8g8r8a8_unorm, false, default_rs, &diag);
    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh2, blend_src_over, .r8g8b8a8_unorm, false, default_rs, &diag);

    try std.testing.expectEqual(@as(u64, 3), pcache.liveCount());
    try std.testing.expectEqual(@as(usize, 2), sh1.psos.count());
    try std.testing.expectEqual(@as(usize, 1), sh2.psos.count());

    // Dispose sh1: liveCount drops immediately by sh1.psos.count() (2),
    // deferred sh1.deinit destroys sh1's 2 pipelines + frag_module without touching sh2 or shared VS.
    pcache.onShaderDisposed(&sh1);
    try std.testing.expectEqual(@as(u64, 1), pcache.liveCount());
    sh1.deinit(gpa, &dev);
    sh1_alive = false;

    try std.testing.expectEqual(@as(usize, 1), MockVk.countAliveBool(&mock.pipelines));
    // 1 shared VS + 1 sh2 FS still alive.
    try std.testing.expectEqual(@as(usize, 2), MockVk.countAliveBool(&mock.shader_modules));

    // Dispose sh2 and pipeline cache.
    pcache.onShaderDisposed(&sh2);
    try std.testing.expectEqual(@as(u64, 0), pcache.liveCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "MemoryAllocator checkAllAllocationFailures leaks zero VkDeviceMemory handles" {
    const scenario = struct {
        fn run(gpa: std.mem.Allocator) anyerror!void {
            var mock = MockVk.init(std.testing.allocator);
            defer mock.deinit();

            const dev = mock.makeDevice();
            var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
            defer {
                mem.deinit();
                std.debug.assert(mock.liveMemoryCount() == 0);
                std.debug.assert(mock.double_destroy_count == 0);
                std.debug.assert(!mock.child_order_violation);
            }

            var diag = Diag.none();
            const dev_flags = vk.MemoryProperty.device_local_bit;
            const host_flags = vk.MemoryProperty.host_visible_bit | vk.MemoryProperty.host_coherent_bit;

            var allocs: [10]memory_mod.Allocation = @splat(.{});
            var count: usize = 0;
            defer {
                while (count > 0) {
                    count -= 1;
                    mem.free(allocs[count]);
                }
            }

            // Dedicated host-visible alloc (e.g. dummy UBO).
            allocs[count] = try mem.alloc(.{ .size = 256, .alignment = 256, .memoryTypeBits = 0b11 }, host_flags, 0, true, true, true, &diag);
            count += 1;

            // Multiple device-local suballocations with varying alignments to force prefix/suffix splits.
            const reqs = [_]vk.MemoryRequirements{
                .{ .size = 1000, .alignment = 16, .memoryTypeBits = 0b11 },
                .{ .size = 2000, .alignment = 16, .memoryTypeBits = 0b11 },
                .{ .size = 1000, .alignment = 16, .memoryTypeBits = 0b11 },
                .{ .size = 4096, .alignment = 4096, .memoryTypeBits = 0b11 },
                .{ .size = 512, .alignment = 8192, .memoryTypeBits = 0b11 },
                .{ .size = 256, .alignment = 512, .memoryTypeBits = 0b11 },
            };
            for (reqs) |req| {
                allocs[count] = try mem.alloc(req, dev_flags, 0, false, false, false, &diag);
                count += 1;
            }

            // Free middle isolated allocation (index 2: B between A and C) infallibly!
            mem.free(allocs[2]);
            allocs[2] = .{};

            // Re-allocate inside the freed middle hole with alignment split.
            allocs[count] = try mem.alloc(.{ .size = 128, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
            count += 1;
        }
    }.run;

    try std.testing.checkAllAllocationFailures(std.testing.allocator, scenario, .{});
}

test "ensureSwapchain propagates waitIdleChecked DeviceLost without retiring oldSwapchain" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);

    var surf = try gpa.create(swapchain_mod.Surface);
    surf.* = .{
        .vk_surface = @fromBackingInt(@intCast(555)),
        .transparent = false,
        .is_wayland = false,
    };
    defer surf.deinit(gpa, &inst, &dev);

    var diag = Diag.none();
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));
    const sc1 = surf.swapchain;
    surf.needs_recreate = true;

    // Call sequence during recreate:
    // 1: vkGetPhysicalDeviceSurfaceCapabilitiesKHR
    // 2: vkGetPhysicalDeviceSurfaceFormatsKHR(count)
    // 3: vkGetPhysicalDeviceSurfaceFormatsKHR(data)
    // 4: vkDeviceWaitIdle -> inject VK_ERROR_DEVICE_LOST!
    mock.api_calls = 0;
    mock.fail_on_call = 4;
    mock.fail_result = .error_device_lost;

    try std.testing.expectError(
        error.DeviceLost,
        surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, null, &diag),
    );
    // old_sc must NOT have been passed to vkCreateSwapchainKHR or retired.
    try std.testing.expectEqual(sc1, surf.swapchain);
    try std.testing.expectEqual(HandleState.alive, mock.swapchains.get(@backingInt(sc1)).?.state);
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
    try std.testing.expect(!mock.vuid_01285_violation);
}

test "PipelineCache and Shader handle host OOM cleanly with exact liveCount" {
    const scenario = struct {
        fn run(gpa: std.mem.Allocator) anyerror!void {
            var mock = MockVk.init(std.testing.allocator);
            defer mock.deinit();

            const dev = mock.makeDevice();
            var rp_cache = renderpass_mod.RenderPassCache{};
            defer rp_cache.deinit(gpa, &dev);

            var diag = Diag.none();
            var pcache = try pipeline_mod.PipelineCache.init(&dev, &diag);
            defer {
                pcache.deinit(gpa, &dev);
                std.debug.assert(MockVk.countAliveBool(&mock.pipelines) == 0);
                std.debug.assert(MockVk.countAliveBool(&mock.shader_modules) == 0);
                std.debug.assert(MockVk.countAliveBool(&mock.pipeline_caches) == 0);
                std.debug.assert(mock.double_destroy_count == 0);
            }

            const vs_words = [_]u32{ 0x07230203, 0x00010000, 0, 1, 0 };
            const fs_words = [_]u32{ 0x07230203, 0x00010000, 7, 1, 0 };
            const desc = abi.ShaderDesc{
                .struct_size = @sizeOf(abi.ShaderDesc),
                .format = @backingInt(abi.ShaderFormat.spirv),
                .texture_count = 1,
                .user_uniform_dwords = 0,
                .flags = 0,
                .reserved = 0,
                .vertex = .{ .code = std.mem.sliceAsBytes(&vs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
                .fragment = .{ .code = std.mem.sliceAsBytes(&fs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
            };

            var sh = try pcache.createShader(gpa, &dev, &desc, &diag);
            defer {
                pcache.onShaderDisposed(&sh);
                sh.deinit(gpa, &dev);
                std.debug.assert(pcache.liveCount() == 0);
            }

            const b1 = abi.Blend{ .src_rgb = 1, .dst_rgb = 5, .op_rgb = 0, .src_a = 1, .dst_a = 5, .op_a = 0 };
            const b2 = abi.Blend{ .src_rgb = 1, .dst_rgb = 0, .op_rgb = 0, .src_a = 1, .dst_a = 0, .op_a = 0 };
            const pl: vk.PipelineLayout = @fromBackingInt(@intCast(1));

            const default_rs = abi.RenderState{};
            _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, b1, .r8g8b8a8_unorm, false, default_rs, &diag);
            _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, b2, .b8g8r8a8_unorm, false, default_rs, &diag);
            std.debug.assert(pcache.liveCount() == 2);
        }
    }.run;

    try std.testing.checkAllAllocationFailures(std.testing.allocator, scenario, .{});
}

test "CopyBatcher.reset clears stale pending_buf and scratch lists on mid-upload abort" {
    const gpa = std.testing.allocator;
    var batcher: copy_batcher_mod.CopyBatcher = .{};
    defer batcher.deinit(gpa);

    var sink = try RecordingSink.init(gpa);
    defer sink.deinit();

    const buf_a: vk.Buffer = @fromBackingInt(@intCast(42));
    try batcher.begin(gpa, 4);
    const r0 = copy_batcher_mod.CopyRect{ .x0 = 0, .y0 = 0, .x1 = 4, .y1 = 4 };
    batcher.push(buf_a, r0, makeCopyRegion(0, 0, r0), &sink);
    try std.testing.expectEqual(buf_a, batcher.pending_buf);
    try std.testing.expectEqual(@as(usize, 1), batcher.copy_regions.items.len);
    try std.testing.expectEqual(@as(usize, 1), batcher.copy_rects.items.len);

    // Simulate mid-writePixels errdefer / abortBatch cleanup without flushing stale buffer.
    batcher.reset();
    try std.testing.expectEqual(vk.Buffer.null_handle, batcher.pending_buf);
    try std.testing.expectEqual(@as(usize, 0), batcher.copy_regions.items.len);
    try std.testing.expectEqual(@as(usize, 0), batcher.copy_rects.items.len);
    try std.testing.expectEqual(@as(usize, 0), sink.copy_calls);
}

test "MemoryAllocator.free ignores stale double-free against a reused tombstone slot in ReleaseFast" {
    if (std.debug.runtime_safety) return;

    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    const host_flags = vk.MemoryProperty.host_visible_bit | vk.MemoryProperty.host_coherent_bit;

    // Allocate dedicated block at slot 0, free it (leaving tombstone at slot 0),
    // then allocate a new dedicated block which reuses slot 0 with a different VkDeviceMemory handle.
    const old_alloc = try mem.alloc(.{ .size = 256, .alignment = 256, .memoryTypeBits = 0b11 }, host_flags, 0, true, true, true, &diag);
    try std.testing.expectEqual(@as(usize, 0), old_alloc.block_index);
    mem.free(old_alloc);
    try std.testing.expect(mem.blocks.items[0] == null);

    const new_alloc = try mem.alloc(.{ .size = 512, .alignment = 256, .memoryTypeBits = 0b11 }, host_flags, 0, true, true, true, &diag);
    try std.testing.expectEqual(@as(usize, 0), new_alloc.block_index);
    try std.testing.expect(new_alloc.memory != old_alloc.memory);

    // Stale double-free of old_alloc must NOT destroy new_alloc's block!
    mem.free(old_alloc);
    try std.testing.expect(mem.blocks.items[0] != null);
    try std.testing.expectEqual(@as(usize, 1), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 1), mock.liveMemoryCount());

    // Real free of new_alloc cleans up cleanly.
    mem.free(new_alloc);
    try std.testing.expectEqual(@as(usize, 0), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 0), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

// =============================================================================
// 4. Wave 3B Tests: submission_serial Chunk Retention, Readback High-Water Cap,
//    trim() Empty Block Reclamation, and 3D Depth / Cull / Winding / Custom VS
// =============================================================================

test "SharedChunkTracker preserves in-flight and bound VB/IB chunks across empty frame rotations" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    var tracker: upload_mod.SharedChunkTracker = .{};
    defer tracker.deinit(gpa, &dev, &mem);

    // 1. Acquire initial shared arena (C1) and verify VB | IB | UBO | TRANSFER_SRC usage flags.
    const r1 = try tracker.rotate(gpa, &dev, &mem, 4 * 1024 * 1024, &diag);
    try std.testing.expectEqual(@as(u32, 1), r1.arena_id);
    try std.testing.expect(!r1.rotated_old);
    const expected_usage = vk.BufferUsage.transfer_src_bit |
        vk.BufferUsage.uniform_buffer_bit |
        vk.BufferUsage.vertex_buffer_bit |
        vk.BufferUsage.index_buffer_bit;
    try std.testing.expectEqual(expected_usage, mock.last_buffer_usage);
    const c1_buf = r1.chunk.buffer;

    // 2. Frame 0 (slot 0) uses C1 in a CB and submits serial = 1.
    tracker.markBufferUsedInCb(c1_buf);
    tracker.onSubmit(1);
    try std.testing.expectEqual(@as(u64, 1), tracker.activePtr().?.last_used_serial);
    try std.testing.expect(!tracker.activePtr().?.dirty_in_cb);

    // 3. Rotate arena to C2 while serial 1 is STILL in flight on slot 0 (last_completed_serial = 0).
    const r2 = try tracker.rotate(gpa, &dev, &mem, 4 * 1024 * 1024, &diag);
    try std.testing.expectEqual(@as(u32, 2), r2.arena_id);
    try std.testing.expect(r2.rotated_old);
    try std.testing.expectEqual(@as(usize, 1), tracker.retired.items.len);
    try std.testing.expectEqual(@as(u64, 1), tracker.retired.items[0].last_used_serial);

    // 4. Simulate empty Frame 1 (slot 1) and empty Frame 2 (slot 2) rotations:
    //    slot 0's fence has NOT completed, so min_in_flight = 1 => last_completed_serial = 0.
    //    C1 MUST NOT be reclaimed to pool (prevents GPU UAF on empty frame rotations!).
    for (0..4) |_| {
        const rep = tracker.reclaimCompleted(0, &.{}, &dev, &mem);
        try std.testing.expectEqual(@as(usize, 0), rep.reclaimed);
        try std.testing.expectEqual(@as(usize, 1), tracker.retired.items.len);
        try std.testing.expectEqual(@as(usize, 0), tracker.pool.len);
    }

    // 5. Even after serial 1 completes, if C1 is still bound as active VB/IB across an
    //    `.intermediate` batch, C1 MUST remain detached from the pool.
    {
        const bound = [_]vk.Buffer{c1_buf};
        const rep = tracker.reclaimCompleted(1, &bound, &dev, &mem);
        try std.testing.expectEqual(@as(usize, 0), rep.reclaimed);
        try std.testing.expectEqual(@as(usize, 1), tracker.retired.items.len);
        try std.testing.expectEqual(@as(usize, 0), tracker.pool.len);
    }

    // 6. A subsequent `.intermediate` draw reads the still-bound C1 VB/IB and submits serial = 2.
    //    An aborted CB must clear dirty_in_cb without touching last_used_serial.
    tracker.markBufferUsedInCb(c1_buf);
    try std.testing.expect(tracker.retired.items[0].dirty_in_cb);
    tracker.onAbort();
    try std.testing.expect(!tracker.retired.items[0].dirty_in_cb);
    try std.testing.expectEqual(@as(u64, 1), tracker.retired.items[0].last_used_serial);

    tracker.markBufferUsedInCb(c1_buf);
    tracker.onSubmit(2);
    try std.testing.expectEqual(@as(u64, 2), tracker.retired.items[0].last_used_serial);

    // 7. Detach VB/IB, but serial 2 is still in flight (last_completed_serial = 1 < 2): still held!
    {
        const rep = tracker.reclaimCompleted(1, &.{}, &dev, &mem);
        try std.testing.expectEqual(@as(usize, 0), rep.reclaimed);
        try std.testing.expectEqual(@as(usize, 1), tracker.retired.items.len);
    }

    // 8. Once serial 2 completes AND C1 is detached, C1 returns to `pool` for zero-alloc reuse.
    {
        const rep = tracker.reclaimCompleted(2, &.{}, &dev, &mem);
        try std.testing.expectEqual(@as(usize, 1), rep.reclaimed);
        try std.testing.expectEqual(@as(usize, 0), tracker.retired.items.len);
        try std.testing.expectEqual(@as(usize, 1), tracker.pool.len);
    }

    // 9. Next rotate reuses C1 straight from `pool` without creating a 3rd VkBuffer.
    const creates_before = mock.create_buffer_calls;
    const r3 = try tracker.rotate(gpa, &dev, &mem, 4 * 1024 * 1024, &diag);
    try std.testing.expectEqual(creates_before, mock.create_buffer_calls);
    try std.testing.expectEqual(c1_buf, r3.chunk.buffer);
    try std.testing.expectEqual(@as(usize, 0), tracker.pool.len);

    // 10. trim() releases active, retired, and pooled chunks completely while preserving
    //     monotonic `next_arena_id` (Astra M12: never re-issues pre-trim arena_id 1).
    const pre_trim_arena_id = r3.arena_id;
    try std.testing.expect(tracker.trim(&dev, &mem));
    try std.testing.expectEqual(@as(?upload_mod.Chunk, null), tracker.activeChunk());
    try std.testing.expectEqual(@as(u32, 0), tracker.arena_id);
    try std.testing.expectEqual(@as(usize, 0), tracker.retired.items.len);
    try std.testing.expectEqual(@as(usize, 0), tracker.pool.len);
    try std.testing.expectEqual(@as(usize, 0), MockVk.countAliveBool(&mock.buffers));
    try std.testing.expectEqual(@as(usize, 0), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);

    // 11. Re-acquiring after trim() must issue a strictly greater arena_id (no ABA wrap to 1).
    const r4 = try tracker.rotate(gpa, &dev, &mem, 4 * 1024 * 1024, &diag);
    try std.testing.expect(r4.arena_id > pre_trim_arena_id);
    try std.testing.expectEqual(pre_trim_arena_id + 1, r4.arena_id);
    try std.testing.expect(tracker.trim(&dev, &mem));
    try std.testing.expectEqual(@as(usize, 0), MockVk.countAliveBool(&mock.buffers));
    try std.testing.expectEqual(@as(usize, 0), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "ReadbackBuffer retains <= 16 MiB, releases > 16 MiB spikes immediately, and frees on trim" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    var rb: upload_mod.ReadbackBuffer = .{};
    defer rb.deinit(&dev, &mem);

    // 1. Small readback (1 MiB <= 16 MiB) is retained and reused.
    var a1 = try rb.acquire(&dev, &mem, 1 * 1024 * 1024, &diag);
    try std.testing.expect(!a1.transient);
    const retained_buf = a1.buf.buffer;
    rb.release(&a1, &dev, &mem, false);
    try std.testing.expectEqual(retained_buf, rb.buffer);
    try std.testing.expectEqual(@as(usize, 1), MockVk.countAliveBool(&mock.buffers));

    // Reuse without reallocating when <= current retained capacity.
    const creates_before = mock.create_buffer_calls;
    var a2 = try rb.acquire(&dev, &mem, 512 * 1024, &diag);
    try std.testing.expect(!a2.transient);
    try std.testing.expectEqual(retained_buf, a2.buf.buffer);
    try std.testing.expectEqual(creates_before, mock.create_buffer_calls);
    rb.release(&a2, &dev, &mem, false);

    // 2. Spike readback (20 MiB > 16 MiB) allocates a transient one-shot buffer and frees it
    //    immediately on release while leaving the 1 MiB retained buffer intact.
    var spike = try rb.acquire(&dev, &mem, 20 * 1024 * 1024, &diag);
    try std.testing.expect(spike.transient);
    try std.testing.expect(spike.buf.buffer != retained_buf);
    try std.testing.expectEqual(@as(usize, 2), MockVk.countAliveBool(&mock.buffers));
    try std.testing.expectEqual(@as(usize, 2), mock.liveMemoryCount());

    rb.release(&spike, &dev, &mem, false);
    try std.testing.expectEqual(@as(usize, 1), MockVk.countAliveBool(&mock.buffers));
    try std.testing.expectEqual(@as(usize, 1), mock.liveMemoryCount());
    try std.testing.expectEqual(retained_buf, rb.buffer);
    try std.testing.expectEqual(@as(u64, 1 * 1024 * 1024), rb.capacity);

    // 3. Exact 16 MiB boundary is still retained, then freed by trim (`rb.deinit`).
    var boundary = try rb.acquire(&dev, &mem, upload_mod.max_retained_readback_size, &diag);
    try std.testing.expect(!boundary.transient);
    rb.release(&boundary, &dev, &mem, false);
    try std.testing.expectEqual(upload_mod.max_retained_readback_size, rb.capacity);

    rb.deinit(&dev, &mem);
    try std.testing.expectEqual(vk.Buffer.null_handle, rb.buffer);
    try std.testing.expectEqual(@as(u64, 0), rb.capacity);
    try std.testing.expectEqual(@as(usize, 0), MockVk.countAliveBool(&mock.buffers));
    try std.testing.expectEqual(@as(usize, 0), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "trim sequence reclaims all empty 64 MiB blocks, upload rings, readback, and shared chunks" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    const dev_flags = vk.MemoryProperty.device_local_bit;
    const host_flags = vk.MemoryProperty.host_visible_bit | vk.MemoryProperty.host_coherent_bit;

    // Allocate 3 device-local non-dedicated 64 MiB blocks (1 live image in block 0, transient
    // images in blocks 1 & 2) + 1 host-visible non-dedicated block + upload ring + readback + shared chunks.
    const live_img = try mem.alloc(.{ .size = 4096, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const tmp1 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const tmp2 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const tmp3 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const tmp4 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const tmp5 = try mem.alloc(.{ .size = 24 * 1024 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    const host_sub = try mem.alloc(.{ .size = 4096, .alignment = 256, .memoryTypeBits = 0b11 }, host_flags, 0, true, true, false, &diag);

    var upload_ring: upload_mod.UploadRing = .{};
    defer upload_ring.deinit(gpa, &dev, &mem);
    _ = try upload_ring.alloc(gpa, &dev, &mem, 1024, 16, &diag);

    var rb: upload_mod.ReadbackBuffer = .{};
    defer rb.deinit(&dev, &mem);
    try rb.ensure(&dev, &mem, 128 * 1024, &diag);

    var shared: upload_mod.SharedChunkTracker = .{};
    defer shared.deinit(gpa, &dev, &mem);
    _ = try shared.rotate(gpa, &dev, &mem, 4 * 1024 * 1024, &diag);
    _ = try shared.rotate(gpa, &dev, &mem, 4 * 1024 * 1024, &diag);
    _ = shared.reclaimCompleted(0, &.{}, &dev, &mem); // moves first chunk to idle pool

    // Free transient images (blocks 1, 2 and host suballoc block become empty, still within grace period).
    mem.free(tmp1);
    mem.free(tmp2);
    mem.free(tmp3);
    mem.free(tmp4);
    mem.free(tmp5);
    mem.free(host_sub);

    // Execute trim reclamation pipeline (without waiting 120 frames).
    upload_ring.trim(&dev, &mem);
    _ = shared.trim(&dev, &mem);
    rb.deinit(&dev, &mem);
    const reclaimed_with_live = mem.reclaimAllEmptyBlocks();
    try std.testing.expectEqual(@as(usize, 3), reclaimed_with_live);
    // Only block 0 holding `live_img` remains live!
    try std.testing.expectEqual(@as(usize, 1), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 1), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), MockVk.countAliveBool(&mock.buffers));

    // Freeing the last live image and trimming reclaims block 0 as well.
    mem.free(live_img);
    try std.testing.expectEqual(@as(usize, 1), mem.reclaimAllEmptyBlocks());
    try std.testing.expectEqual(@as(usize, 0), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 0), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "3D descriptors, D32_SFLOAT renderpass/framebuffer, depth/cull/winding PSOs, and custom VS ownership" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);

    var diag = Diag.none();

    // 1. DescriptorManager binding 5 (user uniforms) must be visible to VERTEX | FRAGMENT.
    var descs = try descriptors_mod.DescriptorManager.init(&dev, &mem, &diag);
    defer descs.deinit(&dev, &mem);
    var found_user_binding = false;
    for (mock.last_dsl_bindings[0..mock.last_dsl_binding_count]) |b| {
        if (b.binding == descriptors_mod.user_uniform_binding) {
            found_user_binding = true;
            try std.testing.expectEqual(
                vk.ShaderStage.vertex_bit | vk.ShaderStage.fragment_bit,
                b.stageFlags,
            );
        }
    }
    try std.testing.expect(found_user_binding);

    // 2. RenderPassCache & createFramebuffer support both color-only and color+D32_SFLOAT depth.
    const rp_color = try rp_cache.getOrCreate(gpa, &dev, .{
        .format = .r8g8b8a8_unorm,
        .load_op = .load,
        .has_depth = false,
    }, &diag);
    try std.testing.expectEqual(@as(u32, 1), mock.last_rp_attachment_count);
    try std.testing.expect(!mock.last_rp_has_depth_ref);

    const rp_depth = try rp_cache.getOrCreate(gpa, &dev, .{
        .format = .r8g8b8a8_unorm,
        .load_op = .load,
        .has_depth = true,
        .depth_load_op = .clear,
    }, &diag);
    try std.testing.expect(rp_depth != rp_color);
    try std.testing.expectEqual(@as(u32, 2), mock.last_rp_attachment_count);
    try std.testing.expect(mock.last_rp_has_depth_ref);
    try std.testing.expectEqual(vk.Format.d32_sfloat, mock.last_rp_depth_format);
    try std.testing.expectEqual(vk.AttachmentLoadOp.clear, mock.last_rp_depth_load_op);

    const dummy_color_view: vk.ImageView = @fromBackingInt(@intCast(100));
    const dummy_depth_view: vk.ImageView = @fromBackingInt(@intCast(101));
    const fb_depth = try renderpass_mod.createFramebuffer(&dev, rp_depth, dummy_color_view, dummy_depth_view, 64, 64, &diag);
    defer dev.disp.vkDestroyFramebuffer(dev.handle, fb_depth, null);
    try std.testing.expectEqual(@as(u32, 2), mock.last_fb_attachment_count);

    // 3. PipelineCache: 2D shared VS vs 3D shader-owned custom VS, winding, cull, and depth state.
    var pcache = try pipeline_mod.PipelineCache.init(&dev, &diag);
    defer pcache.deinit(gpa, &dev);

    const vs2d_words = [_]u32{ 0x07230203, 0x00010000, 10, 1, 0 };
    const vs3d_words = [_]u32{ 0x07230203, 0x00010000, 11, 1, 0 };
    const fs_words = [_]u32{ 0x07230203, 0x00010000, 12, 1, 0 };
    const desc2d = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 1,
        .user_uniform_dwords = 0,
        .flags = 0,
        .reserved = 0,
        .vertex = .{ .code = std.mem.sliceAsBytes(&vs2d_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = std.mem.sliceAsBytes(&fs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    const desc3d = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 1,
        .user_uniform_dwords = 16,
        .flags = abi.shader_is_3d | abi.shader_vertex_reads_user,
        .reserved = 0,
        .vertex = .{ .code = std.mem.sliceAsBytes(&vs3d_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = std.mem.sliceAsBytes(&fs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
    };

    var sh2d = try pcache.createShader(gpa, &dev, &desc2d, &diag);
    defer {
        pcache.onShaderDisposed(&sh2d);
        sh2d.deinit(gpa, &dev);
    }
    var sh3d_a = try pcache.createShader(gpa, &dev, &desc3d, &diag);
    var sh3d_a_alive = true;
    defer if (sh3d_a_alive) {
        pcache.onShaderDisposed(&sh3d_a);
        sh3d_a.deinit(gpa, &dev);
    };
    var sh3d_b = try pcache.createShader(gpa, &dev, &desc3d, &diag);
    defer {
        pcache.onShaderDisposed(&sh3d_b);
        sh3d_b.deinit(gpa, &dev);
    }

    try std.testing.expect(!sh2d.owns_vert_module);
    try std.testing.expect(sh3d_a.owns_vert_module);
    try std.testing.expect(sh3d_b.owns_vert_module);
    // Each 3D shader owns a distinct custom VS module (not inserted into shared vertex_cache).
    try std.testing.expect(sh3d_a.vert_module != sh3d_b.vert_module);
    // 2D shared VS (1) + sh2d FS (1) + sh3d_a VS+FS (2) + sh3d_b VS+FS (2) = 6 live shader modules.
    try std.testing.expectEqual(@as(usize, 6), MockVk.countAliveBool(&mock.shader_modules));

    const blend = abi.Blend{ .src_rgb = 1, .dst_rgb = 0, .op_rgb = 0, .src_a = 1, .dst_a = 0, .op_a = 0 };

    // 2D on color-only target: frontFace == clockwise, depth stencil == null even if render_state sets depth.
    const p2d_a = try pcache.getOrCreatePipeline(gpa, &dev, descs.pipeline_layout, &rp_cache, &sh2d, blend, .r8g8b8a8_unorm, false, .{
        .depth_func = @backingInt(abi.DepthFunc.less),
        .depth_write = 1,
        .cull_mode = @backingInt(abi.CullMode.back),
    }, &diag);
    try std.testing.expectEqual(vk.FrontFace.clockwise, mock.last_pipe_front_face);
    try std.testing.expectEqual(vk.CullMode.back_bit, mock.last_pipe_cull_mode);
    try std.testing.expect(!mock.last_pipe_has_depth_stencil);

    // Same 2D target with depth_func=none, depth_write=0 must hit the normalized PSO cache!
    const p2d_b = try pcache.getOrCreatePipeline(gpa, &dev, descs.pipeline_layout, &rp_cache, &sh2d, blend, .r8g8b8a8_unorm, false, .{
        .depth_func = @backingInt(abi.DepthFunc.none),
        .depth_write = 0,
        .cull_mode = @backingInt(abi.CullMode.back),
    }, &diag);
    try std.testing.expectEqual(p2d_a, p2d_b);

    // 3D on depth target: frontFace == counter_clockwise, DepthLess + DepthWrite=0 + CullFront.
    const p3d_less = try pcache.getOrCreatePipeline(gpa, &dev, descs.pipeline_layout, &rp_cache, &sh3d_a, blend, .r8g8b8a8_unorm, true, .{
        .depth_func = @backingInt(abi.DepthFunc.less),
        .depth_write = 0,
        .cull_mode = @backingInt(abi.CullMode.front),
    }, &diag);
    try std.testing.expectEqual(vk.FrontFace.counter_clockwise, mock.last_pipe_front_face);
    try std.testing.expectEqual(vk.CullMode.front_bit, mock.last_pipe_cull_mode);
    try std.testing.expect(mock.last_pipe_has_depth_stencil);
    try std.testing.expectEqual(vk.TRUE, mock.last_pipe_depth_test_enable);
    try std.testing.expectEqual(vk.FALSE, mock.last_pipe_depth_write_enable);
    try std.testing.expectEqual(vk.CompareOp.less, mock.last_pipe_depth_compare_op);

    // 3D on depth target: DepthNone + DepthWrite=1 MUST enable depthTestEnable=TRUE with CompareOp.always.
    const p3d_write_only = try pcache.getOrCreatePipeline(gpa, &dev, descs.pipeline_layout, &rp_cache, &sh3d_a, blend, .r8g8b8a8_unorm, true, .{
        .depth_func = @backingInt(abi.DepthFunc.none),
        .depth_write = 1,
        .cull_mode = @backingInt(abi.CullMode.none),
    }, &diag);
    try std.testing.expect(p3d_write_only != p3d_less);
    try std.testing.expect(mock.last_pipe_has_depth_stencil);
    try std.testing.expectEqual(vk.TRUE, mock.last_pipe_depth_test_enable);
    try std.testing.expectEqual(vk.TRUE, mock.last_pipe_depth_write_enable);
    try std.testing.expectEqual(vk.CompareOp.always, mock.last_pipe_depth_compare_op);
    try std.testing.expectEqual(vk.CullMode.none, mock.last_pipe_cull_mode);

    // Disposing sh3d_a destroys BOTH its custom vert_module and frag_module plus its 2 PSOs.
    pcache.onShaderDisposed(&sh3d_a);
    sh3d_a.deinit(gpa, &dev);
    sh3d_a_alive = false;
    try std.testing.expectEqual(@as(usize, 4), MockVk.countAliveBool(&mock.shader_modules));
    try std.testing.expectEqual(@as(u64, 1), pcache.liveCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "ensureSwapchain defers old render_sems and acquireNextImage distinguishes newly vs already acquired" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);

    var surf = try gpa.create(swapchain_mod.Surface);
    surf.* = .{
        .vk_surface = @fromBackingInt(@intCast(888)),
        .transparent = false,
        .is_wayland = false,
    };
    defer surf.deinit(gpa, &inst, &dev);

    const sem_ci = vk.SemaphoreCreateInfo{};
    for (&surf.acquire_sems) |*sem| {
        try std.testing.expectEqual(vk.Result.success, dev.disp.vkCreateSemaphore(dev.handle, &sem_ci, null, sem));
    }

    var deferred_sems: std.ArrayList(vk.Semaphore) = .empty;
    defer {
        for (deferred_sems.items) |sem| {
            dev.disp.vkDestroySemaphore(dev.handle, sem, null);
        }
        deferred_sems.deinit(gpa);
    }

    var diag = Diag.none();
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, &deferred_sems, &diag));
    try std.testing.expectEqual(@as(usize, 0), deferred_sems.items.len);
    const old_render_sems = [_]vk.Semaphore{
        surf.render_sems.items[0],
        surf.render_sems.items[1],
        surf.render_sems.items[2],
    };

    // First acquire returns .newly_acquired; repeated acquire in the same batch returns .already_acquired.
    try std.testing.expectEqual(
        swapchain_mod.AcquireResult.newly_acquired,
        try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 0, &deferred_sems, &diag),
    );
    try std.testing.expectEqual(
        swapchain_mod.AcquireResult.already_acquired,
        try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 0, &deferred_sems, &diag),
    );

    // Recreating swapchain with deferred_sems moves old render_sems into deferred_sems (still alive)
    // instead of destroying them synchronously while the presentation engine may still hold them.
    surf.needs_recreate = true;
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, &deferred_sems, &diag));
    try std.testing.expectEqual(@as(usize, 3), deferred_sems.items.len);
    for (old_render_sems, 0..) |sem, idx| {
        try std.testing.expectEqual(sem, deferred_sems.items[idx]);
        try std.testing.expect(mock.semaphores.get(@backingInt(sem)).?.alive);
    }

    // Draining deferred_sems destroys all 3 old semaphores cleanly.
    for (deferred_sems.items) |sem| {
        dev.disp.vkDestroySemaphore(dev.handle, sem, null);
    }
    deferred_sems.clearRetainingCapacity();
    for (old_render_sems) |sem| {
        try std.testing.expect(!mock.semaphores.get(@backingInt(sem)).?.alive);
    }
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "ReadbackBuffer retains >16 MiB in-flight transient buffer alongside <=16 MiB retained buffer" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    var rb: upload_mod.ReadbackBuffer = .{};

    // 1. Allocate a retained <= 16 MiB buffer first.
    var small = try rb.acquire(&dev, &mem, 1 * 1024 * 1024, &diag);
    try std.testing.expect(!small.transient);
    rb.release(&small, &dev, &mem, false);
    try std.testing.expect(rb.buffer != .null_handle);
    try std.testing.expectEqual(@as(usize, 1), MockVk.countAliveBool(&mock.buffers));

    // 2. Allocate a > 16 MiB transient spike and release with in_flight = true (simulating DeviceLost wait failure).
    var spike = try rb.acquire(&dev, &mem, 20 * 1024 * 1024, &diag);
    try std.testing.expect(spike.transient);
    const spike_buf = spike.buf.buffer;
    try std.testing.expectEqual(@as(usize, 2), MockVk.countAliveBool(&mock.buffers));

    rb.release(&spike, &dev, &mem, true);
    try std.testing.expectEqual(spike_buf, rb.inflight_transient_buffer);
    // Both buffers must remain alive until deinit() so no GPU UAF or leaked handle occurs.
    try std.testing.expectEqual(@as(usize, 2), MockVk.countAliveBool(&mock.buffers));
    try std.testing.expectEqual(@as(usize, 2), mock.liveMemoryCount());

    // 3. deinit() frees BOTH the retained buffer and the inflight_transient buffer cleanly.
    rb.deinit(&dev, &mem);
    try std.testing.expectEqual(vk.Buffer.null_handle, rb.buffer);
    try std.testing.expectEqual(vk.Buffer.null_handle, rb.inflight_transient_buffer);
    try std.testing.expectEqual(@as(usize, 0), MockVk.countAliveBool(&mock.buffers));
    try std.testing.expectEqual(@as(usize, 0), mock.liveMemoryCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

const DescCacheMock = struct {
    var next_id: u64 = 1;
    var live_pools: usize = 0;
    var alloc_calls: usize = 0;
    var update_calls: usize = 0;

    fn reset() void {
        next_id = 1;
        live_pools = 0;
        alloc_calls = 0;
        update_calls = 0;
    }

    fn createPool(_: vk.Device, _: *const vk.DescriptorPoolCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.DescriptorPool) callconv(.c) vk.Result {
        out.* = @fromBackingInt(next_id);
        next_id += 1;
        live_pools += 1;
        return .success;
    }

    fn destroyPool(_: vk.Device, _: vk.DescriptorPool, _: ?*const vk.AllocationCallbacks) callconv(.c) void {
        live_pools -= 1;
    }

    fn resetPool(_: vk.Device, _: vk.DescriptorPool, _: vk.Flags) callconv(.c) vk.Result {
        return .success;
    }

    fn allocateSets(_: vk.Device, ai: *const vk.DescriptorSetAllocateInfo, out: [*]vk.DescriptorSet) callconv(.c) vk.Result {
        for (0..ai.descriptorSetCount) |i| {
            out[i] = @fromBackingInt(next_id);
            next_id += 1;
        }
        alloc_calls += 1;
        return .success;
    }

    fn updateSets(_: vk.Device, _: u32, _: ?[*]const vk.WriteDescriptorSet, _: u32, _: ?*const anyopaque) callconv(.c) void {
        update_calls += 1;
    }
};

test "DescriptorPoolRing.evictImageView drops stale sets so a reused VkImageView handle never hits them" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    DescCacheMock.reset();
    var dev = mock.makeDevice();
    dev.disp.vkCreateDescriptorPool = DescCacheMock.createPool;
    dev.disp.vkDestroyDescriptorPool = DescCacheMock.destroyPool;
    dev.disp.vkResetDescriptorPool = DescCacheMock.resetPool;
    dev.disp.vkAllocateDescriptorSets = DescCacheMock.allocateSets;
    dev.disp.vkUpdateDescriptorSets = DescCacheMock.updateSets;

    var ring: descriptors_mod.DescriptorPoolRing = .{};
    defer ring.deinit(gpa, &dev);

    var diag = Diag.none();
    const layout: vk.DescriptorSetLayout = @fromBackingInt(0xd5);
    const ubo: vk.Buffer = @fromBackingInt(0xb0);
    const view_a: vk.ImageView = @fromBackingInt(0xa11);
    const view_b: vk.ImageView = @fromBackingInt(0xb22);

    const keyWith = struct {
        fn f(u: vk.Buffer, views: [abi.max_src_images]vk.ImageView) descriptors_mod.DescriptorKey {
            return .{ .internal_buf = u, .user_buf = u, .user_range = 256, .views = views };
        }
    }.f;
    const n: vk.ImageView = .null_handle;
    const key_a0 = keyWith(ubo, .{ view_a, n, n, n });
    const key_a3 = keyWith(ubo, .{ view_b, n, n, view_a });
    const key_b = keyWith(ubo, .{ view_b, n, n, n });

    // new_image(A) -> draw(src=A) caches sets keyed by A's view (in any source slot).
    const set_a0 = try ring.getOrCreateSet(gpa, &dev, layout, key_a0, &diag);
    const set_a3 = try ring.getOrCreateSet(gpa, &dev, layout, key_a3, &diag);
    const set_b = try ring.getOrCreateSet(gpa, &dev, layout, key_b, &diag);
    try std.testing.expectEqual(set_a0, try ring.getOrCreateSet(gpa, &dev, layout, key_a0, &diag));
    try std.testing.expectEqual(@as(usize, 3), DescCacheMock.alloc_calls);
    try std.testing.expectEqual(@as(u32, 3), ring.cache.count());

    // rollbackNewImage destroys A immediately: every set sampling A must leave the cache,
    // while unrelated sets stay cached.
    ring.evictImageView(view_a);
    try std.testing.expectEqual(@as(u32, 1), ring.cache.count());
    try std.testing.expect(ring.cache.get(key_a0) == null);
    try std.testing.expect(ring.cache.get(key_a3) == null);
    try std.testing.expectEqual(set_b, ring.cache.get(key_b).?);

    // The driver reuses A's handle value for a new image with the same UBO: the lookup must
    // write a fresh set against the new view instead of returning the stale one.
    const updates_before = DescCacheMock.update_calls;
    const set_reused = try ring.getOrCreateSet(gpa, &dev, layout, key_a0, &diag);
    try std.testing.expect(set_reused != set_a0);
    try std.testing.expect(set_reused != set_a3);
    try std.testing.expectEqual(@as(usize, 4), DescCacheMock.alloc_calls);
    try std.testing.expectEqual(updates_before + 1, DescCacheMock.update_calls);
    try std.testing.expectEqual(set_b, try ring.getOrCreateSet(gpa, &dev, layout, key_b, &diag));

    // Null and absent views are no-ops.
    ring.evictImageView(.null_handle);
    ring.evictImageView(@fromBackingInt(0xdead));
    try std.testing.expectEqual(@as(u32, 2), ring.cache.count());
}

// =============================================================================
// Swapchain acquire / present bookkeeping (Surface decision logic on MockVk)
// =============================================================================

fn createTestSurface(gpa: std.mem.Allocator, dev: *const device_mod.Device) !*swapchain_mod.Surface {
    const surf = try gpa.create(swapchain_mod.Surface);
    surf.* = .{
        .vk_surface = @fromBackingInt(@intCast(777)),
        .transparent = false,
        .is_wayland = false,
    };
    const sem_ci = vk.SemaphoreCreateInfo{};
    for (&surf.acquire_sems) |*sem| {
        try std.testing.expectEqual(vk.Result.success, dev.disp.vkCreateSemaphore(dev.handle, &sem_ci, null, sem));
    }
    return surf;
}

fn expectNoSwapchainViolations(mock: *const MockVk) !void {
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
    try std.testing.expect(!mock.vuid_01285_violation);
    try std.testing.expect(!mock.vuid_01286_violation);
    try std.testing.expect(!mock.retired_access_violation);
    try std.testing.expect(!mock.child_order_violation);
    try std.testing.expect(!mock.missing_wait_idle_violation);
}

test "pickCompositeAlpha only returns a supported bit, preferring opaque, inherit, pre, post" {
    const ca = vk.CompositeAlphaKHR;
    const pick = swapchain_mod.pickCompositeAlpha;
    const all = ca.opaque_bit_khr | ca.pre_multiplied_bit_khr | ca.post_multiplied_bit_khr | ca.inherit_bit_khr;

    try std.testing.expectEqual(@as(?vk.Flags, ca.opaque_bit_khr), pick(all, false));
    try std.testing.expectEqual(@as(?vk.Flags, ca.inherit_bit_khr), pick(ca.inherit_bit_khr | ca.pre_multiplied_bit_khr, false));
    // Compositors exposing only the multiplied modes (VUID-VkSwapchainCreateInfoKHR-compositeAlpha-01280).
    try std.testing.expectEqual(@as(?vk.Flags, ca.pre_multiplied_bit_khr), pick(ca.pre_multiplied_bit_khr | ca.post_multiplied_bit_khr, false));
    try std.testing.expectEqual(@as(?vk.Flags, ca.post_multiplied_bit_khr), pick(ca.post_multiplied_bit_khr, false));
    try std.testing.expectEqual(@as(?vk.Flags, null), pick(0, false));

    // Transparent surfaces need PRE_MULTIPLIED and nothing else.
    try std.testing.expectEqual(@as(?vk.Flags, ca.pre_multiplied_bit_khr), pick(all, true));
    try std.testing.expectEqual(@as(?vk.Flags, null), pick(ca.opaque_bit_khr | ca.post_multiplied_bit_khr | ca.inherit_bit_khr, true));

    // Every non-null result is a single supported bit, for every subset of the four bits.
    var mask: vk.Flags = 0;
    while (mask < 16) : (mask += 1) {
        for ([_]bool{ false, true }) |transparent| {
            if (pick(mask, transparent)) |bit| {
                try std.testing.expect((mask & bit) == bit);
                try std.testing.expectEqual(@as(u32, 1), @popCount(bit));
            } else {
                try std.testing.expect(if (transparent) (mask & ca.pre_multiplied_bit_khr) == 0 else mask == 0);
            }
        }
    }
}

test "isOutdatedFor and mustRebuildFor: rebuild on size or flags, defer a suboptimal rebuild while an image is held" {
    var surf = swapchain_mod.Surface{
        .vk_surface = @fromBackingInt(@intCast(1)),
        .transparent = false,
        .is_wayland = true,
        .swapchain = @fromBackingInt(@intCast(2)),
        .extent = .{ .width = 640, .height = 480 },
        .built_width = 640,
        .built_height = 480,
    };
    try std.testing.expect(!surf.isOutdatedFor(640, 480));
    try std.testing.expect(!surf.mustRebuildFor(640, 480));
    // A new requested size is a rebuild even though Wayland never reports OUT_OF_DATE for it.
    try std.testing.expect(surf.isOutdatedFor(800, 600));
    try std.testing.expect(surf.mustRebuildFor(800, 600));
    // The built size, not the (clamped / compositor-chosen) extent, is the comparison basis.
    surf.extent = .{ .width = 512, .height = 480 };
    try std.testing.expect(!surf.isOutdatedFor(640, 480));
    // An X11 OUT_OF_DATE rebuild adopted currentExtent ahead of the request: no second rebuild.
    surf.extent = .{ .width = 800, .height = 600 };
    try std.testing.expect(!surf.isOutdatedFor(800, 600));
    try std.testing.expect(surf.isOutdatedFor(1024, 768));
    surf.extent = .{ .width = 640, .height = 480 };

    // SUBOPTIMAL with no acquired image: rebuild now.
    surf.suboptimal = true;
    try std.testing.expect(surf.isOutdatedFor(640, 480));
    try std.testing.expect(surf.mustRebuildFor(640, 480));
    // SUBOPTIMAL with an acquired image (drawn this frame): keep it until presented.
    surf.acquired_index = 1;
    surf.drawn = true;
    try std.testing.expect(surf.isOutdatedFor(640, 480));
    try std.testing.expect(!surf.mustRebuildFor(640, 480));
    // A size change or an OUT_OF_DATE flag still rebuilds now.
    try std.testing.expect(surf.mustRebuildFor(800, 600));
    surf.needs_recreate = true;
    try std.testing.expect(surf.mustRebuildFor(640, 480));
    // No swapchain at all is always a (first) build.
    surf.needs_recreate = false;
    surf.swapchain = .null_handle;
    try std.testing.expect(surf.mustRebuildFor(640, 480));
}

test "acquireNextImage latches a skipped acquire for the rest of the frame" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();
    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);
    const surf = try createTestSurface(gpa, &dev);
    defer surf.deinit(gpa, &inst, &dev);
    var diag = Diag.none();

    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));

    // Frame 7: the first acquire times out; later screen draws in the frame must not call
    // vkAcquireNextImageKHR again (each would block up to 50 ms), even once an image would be
    // available, so a partially drawn frame is never presented.
    mock.acquire_result = .timeout;
    try std.testing.expectEqual(swapchain_mod.AcquireResult.skipped, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 7, null, &diag));
    try std.testing.expectEqual(@as(usize, 1), mock.acquire_calls);
    try std.testing.expectEqual(swapchain_mod.AcquireResult.skipped, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 7, null, &diag));
    mock.acquire_result = .success;
    try std.testing.expectEqual(swapchain_mod.AcquireResult.skipped, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 7, null, &diag));
    try std.testing.expectEqual(@as(usize, 1), mock.acquire_calls);
    try std.testing.expectEqual(@as(?u32, null), surf.acquired_index);
    try std.testing.expect(!surf.acquire_wait_pending);

    // Frame 8 acquires again.
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 8, null, &diag));
    try std.testing.expectEqual(@as(usize, 2), mock.acquire_calls);
    try std.testing.expectEqual(swapchain_mod.AcquireResult.already_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 8, null, &diag));
    try std.testing.expectEqual(@as(usize, 2), mock.acquire_calls);

    // A hidden window also skips the whole frame, even if it is shown mid-frame.
    surf.acquired_index = null;
    surf.acquire_wait_pending = false;
    mock.consumeSemaphore(surf.acquire_sems[0]);
    surf.window_state.store(abi.window_hidden, .release);
    try std.testing.expectEqual(swapchain_mod.AcquireResult.skipped, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 9, null, &diag));
    surf.window_state.store(0, .release);
    try std.testing.expectEqual(swapchain_mod.AcquireResult.skipped, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 9, null, &diag));
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 10, null, &diag));
    try expectNoSwapchainViolations(&mock);
}

test "acquireNextImage rebuilds for a size requested while hidden, once, even when the extent is clamped" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();
    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);
    const surf = try createTestSurface(gpa, &dev);
    defer surf.deinit(gpa, &inst, &dev);
    var diag = Diag.none();

    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));
    try std.testing.expectEqual(@as(usize, 1), mock.create_swapchain_calls);

    // newScreenImage while hidden only records the size (Backend.newScreenImage hidden path).
    surf.window_state.store(abi.window_hidden, .release);
    surf.requested_width = 800;
    surf.requested_height = 600;
    surf.window_state.store(0, .release);

    // Shown again: the first acquire rebuilds at the new size although nothing reported OUT_OF_DATE.
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 1, null, &diag));
    try std.testing.expectEqual(@as(usize, 2), mock.create_swapchain_calls);
    try std.testing.expectEqual(@as(u32, 800), surf.extent.width);
    try std.testing.expectEqual(@as(u32, 600), surf.extent.height);

    // A request above maxImageExtent (4096) yields a clamped extent; that persistent mismatch
    // between extent and request must not rebuild the swapchain on every later acquire.
    surf.acquired_index = null;
    surf.acquire_wait_pending = false;
    mock.consumeSemaphore(surf.acquire_sems[0]);
    surf.requested_width = 5000;
    surf.requested_height = 600;
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 2, null, &diag));
    try std.testing.expectEqual(@as(usize, 3), mock.create_swapchain_calls);
    try std.testing.expectEqual(@as(u32, 4096), surf.extent.width);
    for (3..6) |frame| {
        surf.acquired_index = null;
        surf.acquire_wait_pending = false;
        mock.consumeSemaphore(surf.acquire_sems[0]);
        try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, frame, null, &diag));
    }
    try std.testing.expectEqual(@as(usize, 3), mock.create_swapchain_calls);
    try expectNoSwapchainViolations(&mock);
}

test "endFrameUnpresented keeps a consumed acquire without a rebuild and discards an unconsumed one" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();
    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);
    const surf = try createTestSurface(gpa, &dev);
    defer surf.deinit(gpa, &inst, &dev);
    var diag = Diag.none();

    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 1, null, &diag));
    // Drawn and submitted (the submit waited on the acquire semaphore), then `.end_frame`.
    surf.drawn = true;
    surf.cleared = true;
    surf.images.items[surf.acquired_index.?].layout = .color_attachment_optimal;
    surf.acquire_wait_pending = false;
    mock.consumeSemaphore(surf.acquire_sems[0]);
    const idle_before = mock.wait_idle_calls;
    const sc = surf.swapchain;
    try surf.endFrameUnpresented(&dev, &diag);
    try std.testing.expectEqual(@as(?u32, 0), surf.acquired_index);
    try std.testing.expect(!surf.needs_recreate);
    try std.testing.expect(!surf.drawn);
    try std.testing.expect(!surf.cleared); // The next frame's first draw clears it again.

    // Next frame reuses the image: no idle wait, no rebuild, no new acquire.
    try std.testing.expectEqual(swapchain_mod.AcquireResult.already_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 1, 2, null, &diag));
    try std.testing.expectEqual(idle_before, mock.wait_idle_calls);
    try std.testing.expectEqual(sc, surf.swapchain);
    try std.testing.expectEqual(@as(usize, 1), mock.acquire_calls);

    // A kept image with nothing drawn into it yet is released by a rebuild for a new size.
    surf.requested_width = 800;
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 1, 2, null, &diag));
    try std.testing.expect(surf.swapchain != sc);
    try std.testing.expectEqual(@as(u32, 800), surf.extent.width);
    // ...but one drawn this frame is kept until presented.
    surf.drawn = true;
    surf.requested_width = 1024;
    const sc2 = surf.swapchain;
    try std.testing.expectEqual(swapchain_mod.AcquireResult.already_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 1, 2, null, &diag));
    try std.testing.expectEqual(sc2, surf.swapchain);

    // An acquire that no submit waited on is discarded: idle wait, fresh unsignaled semaphore,
    // and a rebuild before the next acquire.
    try std.testing.expect(surf.acquire_wait_pending);
    const pending_sem = surf.acquire_sems[1];
    try surf.endFrameUnpresented(&dev, &diag);
    try std.testing.expectEqual(@as(?u32, null), surf.acquired_index);
    try std.testing.expect(!surf.acquire_wait_pending);
    try std.testing.expect(surf.needs_recreate);
    try std.testing.expect(surf.acquire_sems[1] != pending_sem);
    try std.testing.expect(!mock.semaphores.get(@backingInt(pending_sem)).?.alive);
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 1, 3, null, &diag));
    try std.testing.expect(surf.swapchain != sc2);
    try expectNoSwapchainViolations(&mock);
}

test "abandonAfterFailedPresent makes the next acquire rebuild instead of re-presenting the image" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();
    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);
    const surf = try createTestSurface(gpa, &dev);
    defer surf.deinit(gpa, &inst, &dev);
    var diag = Diag.none();

    var deferred_sems: std.ArrayList(vk.Semaphore) = .empty;
    defer {
        for (deferred_sems.items) |sem| dev.disp.vkDestroySemaphore(dev.handle, sem, null);
        deferred_sems.deinit(gpa);
    }

    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, &deferred_sems, &diag));
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 1, &deferred_sems, &diag));
    // Submitted with the render semaphore signaled and transitioned to PRESENT_SRC, then
    // vkQueuePresentKHR returned VK_ERROR_OUT_OF_HOST_MEMORY.
    surf.acquire_wait_pending = false;
    mock.consumeSemaphore(surf.acquire_sems[0]);
    const render_sem = surf.currentRenderSemaphore();
    surf.images.items[surf.acquired_index.?].layout = .present_src_khr;
    const sc = surf.swapchain;
    surf.abandonAfterFailedPresent();

    // Next frame: a rebuild (after an idle wait) retires the image and its possibly still
    // signaled render semaphore rather than `.already_acquired` re-signaling it.
    const idle_before = mock.wait_idle_calls;
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 1, 2, &deferred_sems, &diag));
    try std.testing.expect(surf.swapchain != sc);
    try std.testing.expect(mock.wait_idle_calls > idle_before);
    try std.testing.expect(std.mem.indexOfScalar(vk.Semaphore, surf.render_sems.items, render_sem) == null);
    try std.testing.expect(std.mem.indexOfScalar(vk.Semaphore, deferred_sems.items, render_sem) != null);
    try std.testing.expectEqual(vk.ImageLayout.undefined, surf.currentSwapchainImage().?.layout);
    try expectNoSwapchainViolations(&mock);
}

test "snapshotRecorded/restoreRecorded roll back recorded swapchain-image state, never across a rebuild" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();
    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);
    const surf = try createTestSurface(gpa, &dev);
    defer surf.deinit(gpa, &inst, &dev);
    var diag = Diag.none();

    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));
    try std.testing.expectEqual(@as(?swapchain_mod.RecordedState, null), surf.snapshotRecorded());
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 1, null, &diag));

    // First screen draw records UNDEFINED -> COLOR_ATTACHMENT_OPTIMAL and a clear; aborted.
    const before_draw = surf.snapshotRecorded().?;
    surf.currentSwapchainImage().?.layout = .color_attachment_optimal;
    surf.cleared = true;
    surf.drawn = true;
    surf.restoreRecorded(before_draw);
    try std.testing.expectEqual(vk.ImageLayout.undefined, surf.currentSwapchainImage().?.layout);
    try std.testing.expect(!surf.cleared);
    try std.testing.expect(!surf.drawn);

    // Present path records COLOR_ATTACHMENT_OPTIMAL -> PRESENT_SRC, then vkEndCommandBuffer fails.
    surf.currentSwapchainImage().?.layout = .color_attachment_optimal;
    surf.cleared = true;
    surf.drawn = true;
    const before_present = surf.snapshotRecorded().?;
    surf.currentSwapchainImage().?.layout = .present_src_khr;
    surf.restoreRecorded(before_present);
    try std.testing.expectEqual(vk.ImageLayout.color_attachment_optimal, surf.currentSwapchainImage().?.layout);
    try std.testing.expect(surf.cleared and surf.drawn);

    // A snapshot from before a rebuild never touches the new swapchain's images.
    surf.needs_recreate = true;
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));
    mock.consumeSemaphore(surf.acquire_sems[0]);
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 2, null, &diag));
    surf.restoreRecorded(before_present);
    try std.testing.expectEqual(vk.ImageLayout.undefined, surf.currentSwapchainImage().?.layout);
    try std.testing.expect(!surf.cleared and !surf.drawn);
    try expectNoSwapchainViolations(&mock);
}

test "discardAcquired recovers an unconsumed acquire; only a failed idle wait is DeviceLost" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();
    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);
    const surf = try createTestSurface(gpa, &dev);
    defer surf.deinit(gpa, &inst, &dev);
    var diag = Diag.none();

    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));

    // Abort after acquire with semaphore re-creation failing (OOM): not an error; the slot is
    // re-created by the next acquire, which obeys VUID-01286.
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 1, null, &diag));
    mock.api_calls = 0;
    mock.fail_on_call = 2; // 1 = vkDeviceWaitIdle, 2 = vkCreateSemaphore
    try surf.discardAcquired(&dev, &diag);
    mock.fail_on_call = 0;
    try std.testing.expectEqual(vk.Semaphore.null_handle, surf.acquire_sems[0]);
    try std.testing.expect(!surf.acquire_wait_pending);
    try std.testing.expectEqual(@as(?u32, null), surf.acquired_index);
    try std.testing.expect(surf.needs_recreate);
    try std.testing.expectEqual(swapchain_mod.AcquireResult.newly_acquired, try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, 2, null, &diag));
    try std.testing.expect(surf.acquire_sems[0] != .null_handle);

    // A failed idle wait leaves GPU completion unknown: terminal.
    mock.api_calls = 0;
    mock.fail_on_call = 1;
    try std.testing.expectError(error.DeviceLost, surf.discardAcquired(&dev, &diag));
    mock.fail_on_call = 0;
    try expectNoSwapchainViolations(&mock);
}

test "mapFourCC maps supported DRM FourCCs to Vulkan formats and alpha swizzle" {
    const argb = device_mod.mapFourCC(abi.drm_format_argb8888) orelse return error.TestUnexpectedResult;
    try std.testing.expectEqual(vk.Format.b8g8r8a8_unorm, argb.vk_format);
    try std.testing.expect(!argb.opaque_alpha);

    const xrgb = device_mod.mapFourCC(abi.drm_format_xrgb8888) orelse return error.TestUnexpectedResult;
    try std.testing.expectEqual(vk.Format.b8g8r8a8_unorm, xrgb.vk_format);
    try std.testing.expect(xrgb.opaque_alpha);

    const abgr = device_mod.mapFourCC(abi.drm_format_abgr8888) orelse return error.TestUnexpectedResult;
    try std.testing.expectEqual(vk.Format.r8g8b8a8_unorm, abgr.vk_format);
    try std.testing.expect(!abgr.opaque_alpha);

    const xbgr = device_mod.mapFourCC(abi.drm_format_xbgr8888) orelse return error.TestUnexpectedResult;
    try std.testing.expectEqual(vk.Format.r8g8b8a8_unorm, xbgr.vk_format);
    try std.testing.expect(xbgr.opaque_alpha);

    try std.testing.expectEqual(@as(?device_mod.FourCCMapping, null), device_mod.mapFourCC(0));
    try std.testing.expectEqual(@as(?device_mod.FourCCMapping, null), device_mod.mapFourCC(0x3231564E)); // NV12
}

test "validateDMABufDesc enforces strict descriptor invariants" {
    var diag = Diag.none();

    var valid = std.mem.zeroes(abi.DMABufDesc);
    valid.struct_size = @sizeOf(abi.DMABufDesc);
    valid.width = 640;
    valid.height = 480;
    valid.fourcc = abi.drm_format_argb8888;
    valid.sync_file_fd = -1;
    valid.plane_count = 1;
    valid.planes[0] = .{
        .fd = 10,
        .stride = 640 * 4,
        .offset = 0,
        .modifier = 0,
    };

    const mapping = try device_mod.validateDMABufDesc(&valid, 4096, &diag);
    try std.testing.expectEqual(vk.Format.b8g8r8a8_unorm, mapping.vk_format);

    // Multi-plane with matching explicit modifier and valid sync_file_fd succeeds.
    var multi = valid;
    multi.sync_file_fd = 12;
    multi.plane_count = 2;
    multi.planes[0].modifier = 0x0100000000000001;
    multi.planes[1] = .{
        .fd = 11,
        .stride = 64,
        .offset = 640 * 480 * 4,
        .modifier = 0x0100000000000001,
    };
    _ = try device_mod.validateDMABufDesc(&multi, 4096, &diag);

    // Wrong struct_size.
    var bad = valid;
    bad.struct_size = 4;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Zero or oversized dimensions.
    bad = valid;
    bad.width = 0;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));
    bad = valid;
    bad.height = 4097;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Implicit modifier: the producer's layout cannot be described, so it is refused.
    bad = valid;
    bad.planes[0].modifier = abi.drm_format_mod_invalid;
    try std.testing.expectError(error.Unsupported, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Unsupported FourCC.
    bad = valid;
    bad.fourcc = 0x12345678;
    try std.testing.expectError(error.Unsupported, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Invalid plane counts.
    bad = valid;
    bad.plane_count = 0;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));
    bad = valid;
    bad.plane_count = 5;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Invalid FDs.
    bad = valid;
    bad.sync_file_fd = -2;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));
    bad = valid;
    bad.planes[0].fd = -1;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Plane 0 stride smaller than width * 4.
    bad = valid;
    bad.planes[0].stride = 640 * 4 - 1;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Auxiliary plane stride == 0.
    bad = multi;
    bad.planes[1].stride = 0;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));

    // Mismatched modifiers across planes.
    bad = multi;
    bad.planes[1].modifier = 0;
    try std.testing.expectError(error.InvalidArgument, device_mod.validateDMABufDesc(&bad, 4096, &diag));
}

test "exportWriteFence encodes the kernel's ioctl and returns null where it cannot export" {
    // linux/dma-buf.h: struct dma_buf_export_sync_file is { __u32 flags; __s32 fd; }.
    try std.testing.expectEqual(@as(usize, 8), @sizeOf(dmabuf_sync.ExportSyncFile));
    try std.testing.expectEqual(@as(usize, 4), @offsetOf(dmabuf_sync.ExportSyncFile, "fd"));
    try std.testing.expectEqual(@as(u32, 0xC0086202), dmabuf_sync.ioctl_export_sync_file);

    // Neither a descriptor that is not open nor one that is no DMA-BUF fails an import.
    try std.testing.expectEqual(@as(?i32, null), try dmabuf_sync.exportWriteFence(-1));
    if (builtin.os.tag == .linux) {
        const linux = std.os.linux;
        const rc = linux.memfd_create("ggfx-not-a-dmabuf", 0);
        try std.testing.expectEqual(linux.E.SUCCESS, linux.errno(rc));
        const fd: i32 = @intCast(rc);
        defer _ = linux.close(fd);
        try std.testing.expectEqual(@as(?i32, null), try dmabuf_sync.exportWriteFence(fd));
    }
}

// =============================================================================
// 5. Audit Track T8 Bug-Fix Regression Tests (X1-X3, B1-B6)
// =============================================================================

test "X1: CmdPoolRing polls fences non-blockingly and resets/reuses completed CBs in intermediate loops" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const ResetCbTracker = struct {
        var count: usize = 0;
        var last_cb: vk.CommandBuffer = null;

        fn reset(cb: vk.CommandBuffer, _: vk.Flags) callconv(.c) vk.Result {
            count += 1;
            last_cb = cb;
            return .success;
        }
    };
    ResetCbTracker.count = 0;
    ResetCbTracker.last_cb = null;

    var dev = mock.makeDevice();
    dev.disp.vkResetCommandBuffer = ResetCbTracker.reset;

    var diag = Diag.none();
    var ring = try cmd_ring_mod.CmdPoolRing.init(gpa, &dev, &diag);
    defer ring.deinit(gpa, &dev);

    try std.testing.expectEqual(@as(usize, 1), ring.entries.items.len);
    try std.testing.expectEqual(@as(usize, 1), mock.liveCmdBufCount());
    try std.testing.expectEqual(@as(usize, 1), mock.liveFenceCount());

    // Simulate 20 pipelined intermediate submissions with depth 2:
    // entry 0 completes before step 2, entry 1 completes before step 3, etc.
    // Neither VkCommandBuffer nor VkFence counts may grow beyond 2!
    var serial: u64 = 0;
    var prev_idx: ?usize = null;
    for (0..20) |step| {
        if (prev_idx) |pi| {
            // Mark the older in-flight entry's fence signaled, leaving the newer one in flight.
            if (step >= 2) {
                const older = 1 - pi;
                mock.fences.getPtr(@backingInt(ring.entries.items[older].fence)).?.status = .success;
                try std.testing.expect(try ring.pollCompleted(&dev, &diag));
                try std.testing.expect(!ring.entries.items[older].submitted);
                try std.testing.expectEqual(@as(u64, 0), ring.entries.items[older].submission_serial);
                try std.testing.expectEqual(@as(?u64, serial), ring.minInFlightSerial());
            }
        }

        const idx = try ring.acquireEntry(gpa, &dev, &diag);
        if (step == 0) try std.testing.expectEqual(@as(usize, 0), idx);
        if (step == 1) try std.testing.expectEqual(@as(usize, 1), idx);
        if (step >= 2) {
            // Reused a completed entry instead of allocating a 3rd entry.
            try std.testing.expect(idx < 2);
            try std.testing.expectEqual(ring.entries.items[idx].cb, ResetCbTracker.last_cb);
        }

        serial += 1;
        mock.fences.getPtr(@backingInt(ring.entries.items[idx].fence)).?.status = .not_ready;
        ring.markSubmitted(idx, serial);
        prev_idx = idx;
    }

    try std.testing.expectEqual(@as(usize, 2), ring.entries.items.len);
    try std.testing.expectEqual(@as(usize, 2), ring.inFlightCount());
    try std.testing.expectEqual(@as(usize, 2), mock.liveCmdBufCount());
    try std.testing.expectEqual(@as(usize, 2), mock.liveFenceCount());
    // Steps 2..19 (18 steps) each reused a previously submitted entry via vkResetCommandBuffer.
    try std.testing.expectEqual(@as(usize, 18), ResetCbTracker.count);

    // VK_ERROR_DEVICE_LOST on fence poll propagates error.DeviceLost.
    mock.fences.getPtr(@backingInt(ring.entries.items[prev_idx.?].fence)).?.status = .error_device_lost;
    try std.testing.expectError(error.DeviceLost, ring.pollCompleted(&dev, &diag));
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "X1: UploadRing reclaims completed retired chunks, respects bound/in-flight guards, and resets idle active offset" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    var ring: upload_mod.UploadRing = .{};
    defer ring.deinit(gpa, &dev, &mem);

    // 1. Allocate into active chunk C1 (2 MiB), mark used in CB, submit serial 1.
    const s1 = try ring.alloc(gpa, &dev, &mem, 1024 * 1024, 16, &diag);
    const c1_buf = s1.buffer;
    ring.markBufferUsedInCb(c1_buf);
    ring.onSubmit(1);
    try std.testing.expectEqual(@as(u64, 1), ring.active.?.last_used_serial);
    try std.testing.expect(!ring.active.?.dirty_in_cb);

    // 2. Overflow C1 -> C1 moves to `retired`, C2 (4 MiB) becomes `active`.
    const s2 = try ring.alloc(gpa, &dev, &mem, 1536 * 1024, 16, &diag);
    const c2_buf = s2.buffer;
    try std.testing.expect(c2_buf != c1_buf);
    try std.testing.expectEqual(@as(usize, 1), ring.retired.items.len);
    try std.testing.expectEqual(@as(u64, 1), ring.retired.items[0].last_used_serial);

    // 3. While serial 1 is still in flight (completed = 0), C1 MUST NOT be reclaimed.
    {
        const rep = ring.reclaimCompleted(0, &.{}, &dev, &mem);
        try std.testing.expectEqual(@as(usize, 0), rep.reclaimed);
        try std.testing.expectEqual(@as(usize, 1), ring.retired.items.len);
    }

    // 4. Even after serial 1 completes, if C1 is still bound (e.g. VB/IB across .intermediate),
    //    C1 MUST stay alive; and an aborted CB clears dirty_in_cb without touching last_used_serial.
    ring.markBufferUsedInCb(c1_buf);
    try std.testing.expect(ring.retired.items[0].dirty_in_cb);
    ring.onAbort();
    try std.testing.expect(!ring.retired.items[0].dirty_in_cb);
    {
        const bound = [_]vk.Buffer{c1_buf};
        const rep = ring.reclaimCompleted(1, &bound, &dev, &mem);
        try std.testing.expectEqual(@as(usize, 0), rep.reclaimed);
        try std.testing.expectEqual(@as(usize, 1), ring.retired.items.len);
    }

    // 5. Detach C1 and reclaim at completed = 1: C1 is destroyed and reported for desc eviction!
    //    C2 (never submitted, unbound) resets offset = 0 in place!
    {
        const rep = ring.reclaimCompleted(1, &.{}, &dev, &mem);
        try std.testing.expectEqual(@as(usize, 1), rep.reclaimed);
        try std.testing.expect(rep.anyDestroyed());
        try std.testing.expectEqual(@as(usize, 1), rep.destroyed_len);
        try std.testing.expectEqual(c1_buf, rep.destroyed_buffers[0]);
        try std.testing.expectEqual(@as(usize, 0), ring.retired.items.len);
        try std.testing.expectEqual(@as(u64, 0), ring.active.?.offset);
        try std.testing.expectEqual(@as(usize, 1), MockVk.countAliveBool(&mock.buffers));
    }

    // 6. Sustained intermediate streaming loop (30x 1 MiB uploads) reuses C2 at offset 0
    //    with zero additional buffer allocations once each submit completes.
    const creates_before = mock.create_buffer_calls;
    for (2..32) |ser| {
        const sl = try ring.alloc(gpa, &dev, &mem, 1024 * 1024, 16, &diag);
        try std.testing.expectEqual(c2_buf, sl.buffer);
        try std.testing.expectEqual(@as(u64, 0), sl.offset);
        ring.markBufferUsedInCb(sl.buffer);
        ring.onSubmit(ser);
        _ = ring.reclaimCompleted(ser, &.{}, &dev, &mem);
    }
    try std.testing.expectEqual(creates_before, mock.create_buffer_calls);
    try std.testing.expectEqual(@as(usize, 0), ring.retired.items.len);
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "B1: presentSurfaces isolates per-surface render semaphores and present errors" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);

    var diag = Diag.none();
    var surfs: [3]*swapchain_mod.Surface = undefined;
    for (&surfs) |*sp| {
        sp.* = try createTestSurface(gpa, &dev);
        try std.testing.expect(try sp.*.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, null, &diag));
    }
    defer for (surfs) |s| s.deinit(gpa, &inst, &dev);

    const prepAll = struct {
        fn run(
            g: std.mem.Allocator,
            in_inst: *const instance_mod.Instance,
            in_dev: *const device_mod.Device,
            rp: *renderpass_mod.RenderPassCache,
            list: []*swapchain_mod.Surface,
            m: *MockVk,
            frame: u64,
            d: *Diag,
        ) !struct { scs: [3]vk.SwapchainKHR, idxs: [3]u32, sems: [3]vk.Semaphore } {
            var scs: [3]vk.SwapchainKHR = undefined;
            var idxs: [3]u32 = undefined;
            var sems: [3]vk.Semaphore = undefined;
            for (list, 0..) |s, i| {
                _ = try s.acquireNextImage(g, in_inst, in_dev, rp, 0, frame, null, d);
                s.acquire_wait_pending = false;
                m.consumeSemaphore(s.acquire_sems[0]);
                s.drawn = true;
                s.cleared = true;
                scs[i] = s.swapchain;
                idxs[i] = s.acquired_index.?;
                sems[i] = s.currentRenderSemaphore();
            }
            return .{ .scs = scs, .idxs = idxs, .sems = sems };
        }
    }.run;

    // Case 1: 3 healthy surfaces -> 3 separate vkQueuePresentKHR calls, each with 1 wait sem,
    // 1 swapchain, pResults = null, waiting ONLY on its own render semaphore.
    {
        const p = try prepAll(gpa, &inst, &dev, &rp_cache, &surfs, &mock, 1, &diag);
        mock.present_calls.clearRetainingCapacity();
        mock.present_results.clearRetainingCapacity();

        const out = swapchain_mod.presentSurfaces(&dev, &surfs, &p.scs, &p.idxs, &p.sems, &diag);
        try std.testing.expectEqual(@as(u32, 3), out.presented);
        try std.testing.expectEqual(@as(?errors.Error, null), out.err);
        try std.testing.expect(!out.device_lost);
        try std.testing.expectEqual(@as(usize, 3), mock.present_calls.items.len);
        for (mock.present_calls.items, 0..) |rec, i| {
            try std.testing.expectEqual(@as(u32, 1), rec.wait_sem_count);
            try std.testing.expectEqual(@as(u32, 1), rec.swapchain_count);
            try std.testing.expect(!rec.had_results_ptr);
            try std.testing.expectEqual(p.sems[i], rec.wait_sem);
            try std.testing.expectEqual(p.scs[i], rec.swapchain);
            try std.testing.expectEqual(p.idxs[i], rec.image_index);
            try std.testing.expectEqual(@as(?u32, null), surfs[i].acquired_index);
            try std.testing.expect(!surfs[i].needs_recreate);
            try std.testing.expect(!surfs[i].suboptimal);
        }
    }

    // Case 2: S0 returns OUT_OF_DEVICE_MEMORY, S1 returns SUBOPTIMAL, S2 returns SUCCESS.
    // ONLY S0 is abandoned (needs_recreate = true); S1 and S2 still present independently!
    {
        const p = try prepAll(gpa, &inst, &dev, &rp_cache, &surfs, &mock, 2, &diag);
        mock.present_calls.clearRetainingCapacity();
        mock.present_results.clearRetainingCapacity();
        try mock.present_results.put(gpa, @backingInt(p.scs[0]), .error_out_of_device_memory);
        try mock.present_results.put(gpa, @backingInt(p.scs[1]), .suboptimal_khr);
        try mock.present_results.put(gpa, @backingInt(p.scs[2]), .success);

        const out = swapchain_mod.presentSurfaces(&dev, &surfs, &p.scs, &p.idxs, &p.sems, &diag);
        try std.testing.expectEqual(@as(u32, 2), out.presented);
        try std.testing.expectEqual(@as(?errors.Error, error.OutOfMemory), out.err);
        try std.testing.expect(!out.device_lost);
        try std.testing.expectEqual(@as(usize, 3), mock.present_calls.items.len);
        try std.testing.expect(surfs[0].needs_recreate);
        try std.testing.expect(!surfs[1].needs_recreate);
        try std.testing.expect(surfs[1].suboptimal);
        try std.testing.expect(!surfs[2].needs_recreate);
        try std.testing.expect(!surfs[2].suboptimal);
    }

    // Case 3: S0 OUT_OF_DATE_KHR + S1 SURFACE_LOST_KHR + S2 SUCCESS.
    {
        const p = try prepAll(gpa, &inst, &dev, &rp_cache, &surfs, &mock, 3, &diag);
        mock.present_calls.clearRetainingCapacity();
        mock.present_results.clearRetainingCapacity();
        try mock.present_results.put(gpa, @backingInt(p.scs[0]), .error_out_of_date_khr);
        try mock.present_results.put(gpa, @backingInt(p.scs[1]), .error_surface_lost_khr);
        try mock.present_results.put(gpa, @backingInt(p.scs[2]), .success);

        const out = swapchain_mod.presentSurfaces(&dev, &surfs, &p.scs, &p.idxs, &p.sems, &diag);
        try std.testing.expectEqual(@as(u32, 1), out.presented);
        try std.testing.expectEqual(@as(?errors.Error, error.SurfaceLost), out.err);
        try std.testing.expect(!out.device_lost);
        try std.testing.expect(surfs[0].needs_recreate);
        try std.testing.expect(surfs[1].needs_recreate);
        try std.testing.expect(!surfs[2].needs_recreate);
    }

    // Case 4: S0 OUT_OF_DATE_KHR + S1 SUCCESS -> no error reported, S0 flagged recreate.
    {
        const p = try prepAll(gpa, &inst, &dev, &rp_cache, &surfs, &mock, 4, &diag);
        mock.present_calls.clearRetainingCapacity();
        mock.present_results.clearRetainingCapacity();
        try mock.present_results.put(gpa, @backingInt(p.scs[0]), .error_out_of_date_khr);
        try mock.present_results.put(gpa, @backingInt(p.scs[1]), .success);
        try mock.present_results.put(gpa, @backingInt(p.scs[2]), .success);

        const out = swapchain_mod.presentSurfaces(&dev, &surfs, &p.scs, &p.idxs, &p.sems, &diag);
        try std.testing.expectEqual(@as(u32, 2), out.presented);
        try std.testing.expectEqual(@as(?errors.Error, null), out.err);
        try std.testing.expect(surfs[0].needs_recreate);
    }

    // Case 5: S0 OUT_OF_DEVICE_MEMORY + S1 SURFACE_LOST_KHR preserves S0's diag message (matching
    // outcome.err == error.OutOfMemory), while S2 DEVICE_LOST overwrites both outcome.err and diag.
    {
        const p = try prepAll(gpa, &inst, &dev, &rp_cache, &surfs, &mock, 5, &diag);
        mock.present_calls.clearRetainingCapacity();
        mock.present_results.clearRetainingCapacity();
        try mock.present_results.put(gpa, @backingInt(p.scs[0]), .error_out_of_device_memory);
        try mock.present_results.put(gpa, @backingInt(p.scs[1]), .error_surface_lost_khr);
        try mock.present_results.put(gpa, @backingInt(p.scs[2]), .success);

        var err_buf: [256]u8 = undefined;
        var err_diag = Diag.init(&err_buf, err_buf.len);
        const out = swapchain_mod.presentSurfaces(&dev, &surfs, &p.scs, &p.idxs, &p.sems, &err_diag);
        try std.testing.expectEqual(@as(u32, 1), out.presented);
        try std.testing.expectEqual(@as(?errors.Error, error.OutOfMemory), out.err);
        try std.testing.expect(!out.device_lost);
        // VK_ERROR_OUT_OF_DEVICE_MEMORY = -2, NOT VK_ERROR_SURFACE_LOST_KHR (-1000000000).
        try std.testing.expect(std.mem.indexOf(u8, err_diag.slice(), "-2") != null);
    }

    // Case 6: S0 OUT_OF_DEVICE_MEMORY + S1 DEVICE_LOST aborts S2, abandons remaining surfaces,
    // and lets DEVICE_LOST overwrite both outcome.err and diag.
    {
        const p = try prepAll(gpa, &inst, &dev, &rp_cache, &surfs, &mock, 6, &diag);
        mock.present_calls.clearRetainingCapacity();
        mock.present_results.clearRetainingCapacity();
        try mock.present_results.put(gpa, @backingInt(p.scs[0]), .error_out_of_device_memory);
        try mock.present_results.put(gpa, @backingInt(p.scs[1]), .error_device_lost);

        var err_buf: [256]u8 = undefined;
        var err_diag = Diag.init(&err_buf, err_buf.len);
        const out = swapchain_mod.presentSurfaces(&dev, &surfs, &p.scs, &p.idxs, &p.sems, &err_diag);
        try std.testing.expectEqual(@as(u32, 0), out.presented);
        try std.testing.expectEqual(@as(?errors.Error, error.DeviceLost), out.err);
        try std.testing.expect(out.device_lost);
        try std.testing.expectEqual(@as(usize, 2), mock.present_calls.items.len);
        // VK_ERROR_DEVICE_LOST = -4 overwrites the earlier -2 diagnostic.
        try std.testing.expect(std.mem.indexOf(u8, err_diag.slice(), "-4") != null);
        for (surfs) |s| {
            try std.testing.expectEqual(@as(?u32, null), s.acquired_index);
            try std.testing.expect(s.needs_recreate);
        }
    }
    try expectNoSwapchainViolations(&mock);
}

test "B2: CmdPoolRing.resetPool prevents CB/fence leaks in readPixels/finishForcedFrame and trim frees excess entries and descriptor pools" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    var dev = mock.makeDevice();
    var diag = Diag.none();

    // Part A: 50 repeated readPixels/finishForcedFrame cycles stay pinned at 1 CB + 1 fence.
    var ring = try cmd_ring_mod.CmdPoolRing.init(gpa, &dev, &diag);
    defer ring.deinit(gpa, &dev);

    for (1..51) |iter| {
        const idx = try ring.acquireEntry(gpa, &dev, &diag);
        try std.testing.expectEqual(@as(usize, 0), idx);
        ring.markSubmitted(idx, iter);
        try ring.waitAll(&dev, &diag, "vkWaitForFences(readPixels)");
        try ring.resetPool(&dev, &diag, "vkResetCommandPool(readPixels)");
        try std.testing.expectEqual(@as(usize, 0), ring.cmd_used);
        try std.testing.expect(!ring.entries.items[0].needs_reset);
    }
    try std.testing.expectEqual(@as(usize, 1), ring.entries.items.len);
    try std.testing.expectEqual(@as(usize, 1), mock.liveCmdBufCount());
    try std.testing.expectEqual(@as(usize, 1), mock.liveFenceCount());
    try std.testing.expectEqual(@as(usize, 50), mock.reset_cmd_pool_calls);

    // Part B: Burst of 4 concurrent in-flight CBs followed by idle trim frees entries[1..].
    for (0..4) |i| {
        const idx = try ring.acquireEntry(gpa, &dev, &diag);
        try std.testing.expectEqual(i, idx);
        ring.markSubmitted(idx, 100 + i);
    }
    try std.testing.expectEqual(@as(usize, 4), ring.entries.items.len);
    try std.testing.expectEqual(@as(usize, 4), mock.liveCmdBufCount());
    try std.testing.expectEqual(@as(usize, 4), mock.liveFenceCount());

    ring.markAllCompleted();
    try ring.resetPool(&dev, &diag, "vkResetCommandPool(trim)");
    ring.trimExcess(&dev);

    try std.testing.expectEqual(@as(usize, 1), ring.entries.items.len);
    try std.testing.expectEqual(@as(usize, 1), mock.liveCmdBufCount());
    try std.testing.expectEqual(@as(usize, 1), mock.liveFenceCount());
    try std.testing.expectEqual(@as(usize, 3), mock.free_cmd_buf_calls);

    // Part C: DescriptorPoolRing.trim destroys excess pools[1..] and resets next_max_sets.
    DescCacheMock.reset();
    dev.disp.vkCreateDescriptorPool = DescCacheMock.createPool;
    dev.disp.vkDestroyDescriptorPool = DescCacheMock.destroyPool;
    dev.disp.vkResetDescriptorPool = DescCacheMock.resetPool;
    dev.disp.vkAllocateDescriptorSets = DescCacheMock.allocateSets;
    dev.disp.vkUpdateDescriptorSets = DescCacheMock.updateSets;

    var desc_ring: descriptors_mod.DescriptorPoolRing = .{};
    defer desc_ring.deinit(gpa, &dev);

    const layout: vk.DescriptorSetLayout = @fromBackingInt(1);
    const ubo: vk.Buffer = @fromBackingInt(2);
    // 256 + 512 + 5 = 773 distinct keys -> allocates 3 pools (caps 256, 512, 1024).
    for (1..774) |k| {
        const key = descriptors_mod.DescriptorKey{
            .internal_buf = ubo,
            .user_buf = ubo,
            .user_range = 256,
            .views = .{ @fromBackingInt(k), .null_handle, .null_handle, .null_handle },
        };
        _ = try desc_ring.getOrCreateSet(gpa, &dev, layout, key, &diag);
    }
    try std.testing.expectEqual(@as(usize, 3), desc_ring.pools.items.len);
    try std.testing.expectEqual(@as(usize, 3), DescCacheMock.live_pools);
    try std.testing.expectEqual(@as(u32, 2048), desc_ring.next_max_sets);

    desc_ring.trim(&dev);
    try std.testing.expectEqual(@as(usize, 1), desc_ring.pools.items.len);
    try std.testing.expectEqual(@as(usize, 1), DescCacheMock.live_pools);
    try std.testing.expectEqual(@as(u32, 0), desc_ring.pools.items[0].used);
    try std.testing.expectEqual(@as(u32, 256), desc_ring.pools.items[0].cap);
    try std.testing.expectEqual(@as(u32, 512), desc_ring.next_max_sets);
    try std.testing.expectEqual(@as(u32, 0), desc_ring.cache.count());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "X2: createShader validates user_uniform_dwords upper bound and draw validation enforces exact match" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var diag = Diag.none();
    var pcache = try pipeline_mod.PipelineCache.init(&dev, &diag);
    defer pcache.deinit(gpa, &dev);

    const vs_words = [_]u32{ 0x07230203, 0x00010000, 0, 1, 0 };
    const fs_words = [_]u32{ 0x07230203, 0x00010000, 1, 1, 0 };

    var desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 1,
        .user_uniform_dwords = abi.max_user_uniform_dwords + 1,
        .flags = 0,
        .reserved = 0,
        .vertex = .{ .code = std.mem.sliceAsBytes(&vs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = std.mem.sliceAsBytes(&fs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    try std.testing.expectError(error.InvalidArgument, pcache.createShader(gpa, &dev, &desc, &diag));
    desc.user_uniform_dwords = std.math.maxInt(u32);
    try std.testing.expectError(error.InvalidArgument, pcache.createShader(gpa, &dev, &desc, &diag));
    // Zero shader modules leaked on rejected descriptors.
    try std.testing.expectEqual(@as(usize, 0), MockVk.countAliveBool(&mock.shader_modules));

    // Exact upper bound succeeds.
    desc.user_uniform_dwords = abi.max_user_uniform_dwords;
    var sh = try pcache.createShader(gpa, &dev, &desc, &diag);
    defer sh.deinit(gpa, &dev);
    try std.testing.expectEqual(abi.max_user_uniform_dwords, sh.user_uniform_dwords);

    // Exact-size draw validation accepts exact matches and rejects undersized/empty/oversized UBOs.
    try pipeline_mod.validateUserUniformDwords(0, 0, &diag);
    try pipeline_mod.validateUserUniformDwords(16, 16, &diag);
    try std.testing.expectError(error.InvalidArgument, pipeline_mod.validateUserUniformDwords(0, 16, &diag));
    try std.testing.expectError(error.InvalidArgument, pipeline_mod.validateUserUniformDwords(8, 16, &diag));
    try std.testing.expectError(error.InvalidArgument, pipeline_mod.validateUserUniformDwords(20, 16, &diag));
    try std.testing.expectError(error.InvalidArgument, pipeline_mod.validateUserUniformDwords(4, 0, &diag));
}

test "X3: hasActiveDrawRegions skips empty and all-zero-index_count draws" {
    const empty: []align(4) const abi.DrawRegion = &.{};
    try std.testing.expect(!pipeline_mod.hasActiveDrawRegions(empty));

    const zeros = [_]abi.DrawRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 10, .y1 = 10 }, .index_count = 0, .reserved = 0 },
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 20, .y1 = 20 }, .index_count = 0, .reserved = 0 },
    };
    try std.testing.expect(!pipeline_mod.hasActiveDrawRegions(&zeros));

    const mixed = [_]abi.DrawRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 10, .y1 = 10 }, .index_count = 0, .reserved = 0 },
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 20, .y1 = 20 }, .index_count = 6, .reserved = 0 },
    };
    try std.testing.expect(pipeline_mod.hasActiveDrawRegions(&mixed));
}

test "B3: DescriptorPoolRing tracks pool capacity proactively for Vulkan 1.0 drivers" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    // Strict Vulkan 1.0 mock: has NO VK_ERROR_OUT_OF_POOL_MEMORY; exceeding maxSets returns
    // VK_ERROR_OUT_OF_DEVICE_MEMORY (which would fail without proactive capacity tracking!).
    const Vk10PoolMock = struct {
        const Rec = struct { cap: u32, used: u32 };
        var next_pool_id: u64 = 1;
        var next_set_id: u64 = 1;
        var pools: [16]Rec = @splat(.{ .cap = 0, .used = 0 });
        var fail_fragmented_once: bool = false;
        var failed_alloc_calls: usize = 0;

        fn resetState() void {
            next_pool_id = 1;
            next_set_id = 1;
            pools = @splat(.{ .cap = 0, .used = 0 });
            fail_fragmented_once = false;
            failed_alloc_calls = 0;
        }

        fn createPool(_: vk.Device, ci: *const vk.DescriptorPoolCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.DescriptorPool) callconv(.c) vk.Result {
            const id = next_pool_id;
            next_pool_id += 1;
            pools[@intCast(id)] = .{ .cap = ci.maxSets, .used = 0 };
            out.* = @fromBackingInt(id);
            return .success;
        }

        fn destroyPool(_: vk.Device, _: vk.DescriptorPool, _: ?*const vk.AllocationCallbacks) callconv(.c) void {}

        fn resetPool(_: vk.Device, p: vk.DescriptorPool, _: vk.Flags) callconv(.c) vk.Result {
            pools[@intCast(@backingInt(p))].used = 0;
            return .success;
        }

        fn allocateSets(_: vk.Device, ai: *const vk.DescriptorSetAllocateInfo, out: [*]vk.DescriptorSet) callconv(.c) vk.Result {
            if (fail_fragmented_once) {
                fail_fragmented_once = false;
                failed_alloc_calls += 1;
                return .error_fragmented_pool;
            }
            const rec = &pools[@intCast(@backingInt(ai.descriptorPool))];
            if (rec.used + ai.descriptorSetCount > rec.cap) {
                failed_alloc_calls += 1;
                return .error_out_of_device_memory;
            }
            rec.used += ai.descriptorSetCount;
            out[0] = @fromBackingInt(next_set_id);
            next_set_id += 1;
            return .success;
        }

        fn updateSets(_: vk.Device, _: u32, _: ?[*]const vk.WriteDescriptorSet, _: u32, _: ?*const anyopaque) callconv(.c) void {}
    };
    Vk10PoolMock.resetState();

    var dev = mock.makeDevice();
    dev.disp.vkCreateDescriptorPool = Vk10PoolMock.createPool;
    dev.disp.vkDestroyDescriptorPool = Vk10PoolMock.destroyPool;
    dev.disp.vkResetDescriptorPool = Vk10PoolMock.resetPool;
    dev.disp.vkAllocateDescriptorSets = Vk10PoolMock.allocateSets;
    dev.disp.vkUpdateDescriptorSets = Vk10PoolMock.updateSets;

    var ring: descriptors_mod.DescriptorPoolRing = .{};
    defer ring.deinit(gpa, &dev);

    var diag = Diag.none();
    const layout: vk.DescriptorSetLayout = @fromBackingInt(1);
    const ubo: vk.Buffer = @fromBackingInt(2);

    // Allocate 800 sets across pool caps 256 -> 512 -> 1024 without a single failed alloc!
    for (1..801) |k| {
        const key = descriptors_mod.DescriptorKey{
            .internal_buf = ubo,
            .user_buf = ubo,
            .user_range = 256,
            .views = .{ @fromBackingInt(k), .null_handle, .null_handle, .null_handle },
        };
        _ = try ring.getOrCreateSet(gpa, &dev, layout, key, &diag);
    }
    try std.testing.expectEqual(@as(usize, 0), Vk10PoolMock.failed_alloc_calls);
    try std.testing.expectEqual(@as(usize, 3), ring.pools.items.len);
    try std.testing.expectEqual(@as(u32, 256), ring.pools.items[0].used);
    try std.testing.expectEqual(@as(u32, 512), ring.pools.items[1].used);
    try std.testing.expectEqual(@as(u32, 32), ring.pools.items[2].used);

    // reset() resets used counts to 0 and reuses existing 3 pools without growing to 4.
    ring.reset(&dev);
    for (ring.pools.items) |p| try std.testing.expectEqual(@as(u32, 0), p.used);
    for (1..770) |k| {
        const key = descriptors_mod.DescriptorKey{
            .internal_buf = ubo,
            .user_buf = ubo,
            .user_range = 256,
            .views = .{ @fromBackingInt(k + 10000), .null_handle, .null_handle, .null_handle },
        };
        _ = try ring.getOrCreateSet(gpa, &dev, layout, key, &diag);
    }
    try std.testing.expectEqual(@as(usize, 3), ring.pools.items.len);
    try std.testing.expectEqual(@as(usize, 0), Vk10PoolMock.failed_alloc_calls);

    // Retained fallback: if a driver reports VK_ERROR_FRAGMENTED_POOL early, ring saturates the
    // pool and grows to a fresh pool cleanly.
    Vk10PoolMock.fail_fragmented_once = true;
    const frag_key = descriptors_mod.DescriptorKey{
        .internal_buf = ubo,
        .user_buf = ubo,
        .user_range = 256,
        .views = .{ @fromBackingInt(99999), .null_handle, .null_handle, .null_handle },
    };
    _ = try ring.getOrCreateSet(gpa, &dev, layout, frag_key, &diag);
    try std.testing.expectEqual(@as(usize, 4), ring.pools.items.len);
    try std.testing.expectEqual(ring.pools.items[2].cap, ring.pools.items[2].used);
    try std.testing.expectEqual(@as(u32, 1), ring.pools.items[3].used);
}

test "B4: computeMaxImageSize clamps by maxFramebufferWidth/Height and maxViewportDimensions" {
    var limits = std.mem.zeroes(vk.PhysicalDeviceLimits);
    // All zeros -> 4096 fallback.
    try std.testing.expectEqual(@as(u32, 4096), device_mod.computeMaxImageSize(&limits));

    // Large limits -> clamped to 16384.
    limits.maxImageDimension2D = 32768;
    limits.maxFramebufferWidth = 32768;
    limits.maxFramebufferHeight = 32768;
    limits.maxViewportDimensions = .{ 32768, 32768 };
    try std.testing.expectEqual(@as(u32, 16384), device_mod.computeMaxImageSize(&limits));

    // Smaller maxFramebufferWidth wins.
    limits.maxFramebufferWidth = 8192;
    try std.testing.expectEqual(@as(u32, 8192), device_mod.computeMaxImageSize(&limits));

    // Smaller maxFramebufferHeight wins.
    limits.maxFramebufferHeight = 4096;
    try std.testing.expectEqual(@as(u32, 4096), device_mod.computeMaxImageSize(&limits));

    // Smaller maxViewportDimensions[0] / [1] wins.
    limits.maxViewportDimensions = .{ 3072, 4096 };
    try std.testing.expectEqual(@as(u32, 3072), device_mod.computeMaxImageSize(&limits));
    limits.maxViewportDimensions = .{ 3072, 2048 };
    try std.testing.expectEqual(@as(u32, 2048), device_mod.computeMaxImageSize(&limits));

    // Zero entries are ignored when other limits are non-zero.
    limits = std.mem.zeroes(vk.PhysicalDeviceLimits);
    limits.maxImageDimension2D = 16384;
    limits.maxFramebufferHeight = 6144;
    try std.testing.expectEqual(@as(u32, 6144), device_mod.computeMaxImageSize(&limits));
}

test "B5: Surface.init advertises abi.surface_cap_window_state in SurfaceCaps.flags" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var diag = Diag.none();

    const desc = abi.SurfaceDesc{
        .struct_size = @sizeOf(abi.SurfaceDesc),
        .kind = @backingInt(abi.SurfaceKind.x11),
        .flags = 0,
        .reserved = 0,
        .handle1 = 0x1234,
        .handle2 = 0x5678,
        .width_hint = 640,
        .height_hint = 480,
    };
    var caps = std.mem.zeroes(abi.SurfaceCaps);
    const surf = try swapchain_mod.Surface.init(gpa, &inst, &dev, &desc, &caps, &diag);
    defer surf.deinit(gpa, &inst, &dev);

    try std.testing.expectEqual(abi.surface_cap_window_state, caps.flags);
    try std.testing.expectEqual(@sizeOf(abi.SurfaceCaps), caps.struct_size);
    try std.testing.expectEqual(@backingInt(abi.NativeFormat.bgra8), caps.native_format);
}

test "B6: Surface.noteRequestedSize syncs built_width/height after X11 currentExtent override so resizing back triggers rebuild" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const inst = mock.makeInstance();
    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);
    const surf = try createTestSurface(gpa, &dev);
    defer surf.deinit(gpa, &inst, &dev);
    var diag = Diag.none();

    // 1. Build initial swapchain at 800x600.
    mock.surface_current_extent = .{ .width = 800, .height = 600 };
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, null, &diag));
    try std.testing.expectEqual(@as(u32, 800), surf.extent.width);
    try std.testing.expectEqual(@as(u32, 800), surf.built_width);

    // 2. X11 window resizes to 900x600 -> OUT_OF_DATE rebuild runs while requested size is still 800x600.
    //    extent becomes 900x600 while built_width remains 800.
    mock.surface_current_extent = .{ .width = 900, .height = 600 };
    surf.needs_recreate = true;
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, null, &diag));
    try std.testing.expectEqual(@as(u32, 900), surf.extent.width);
    try std.testing.expectEqual(@as(u32, 800), surf.built_width);

    // 3. newScreenImage(900, 600) arrives: mustRebuildFor is false (extent matches 900x600),
    //    so backend calls noteRequestedSize(900, 600) which syncs built_width/height to 900x600.
    try std.testing.expect(!surf.mustRebuildFor(900, 600));
    surf.noteRequestedSize(900, 600);
    try std.testing.expectEqual(@as(u32, 900), surf.built_width);
    try std.testing.expectEqual(@as(u32, 600), surf.built_height);

    // 4. Window resizes BACK to 800x600: must NOT match stale built_width == 800!
    try std.testing.expect(surf.isOutdatedFor(800, 600));
    try std.testing.expect(surf.mustRebuildFor(800, 600));

    mock.surface_current_extent = .{ .width = 800, .height = 600 };
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, null, &diag));
    try std.testing.expectEqual(@as(u32, 800), surf.extent.width);
    try std.testing.expectEqual(@as(u32, 800), surf.built_width);
    try expectNoSwapchainViolations(&mock);
}

test "X1/B2: CmdPoolRing.init and acquireEntry handle host OOM without leaking CBs or fences" {
    const scenario = struct {
        fn run(gpa: std.mem.Allocator) anyerror!void {
            var mock = MockVk.init(std.testing.allocator);
            defer mock.deinit();

            const dev = mock.makeDevice();
            var diag = Diag.none();

            var ring = try cmd_ring_mod.CmdPoolRing.init(gpa, &dev, &diag);
            defer {
                ring.deinit(gpa, &dev);
                std.debug.assert(mock.liveCmdBufCount() == 0);
                std.debug.assert(mock.liveFenceCount() == 0);
                std.debug.assert(mock.double_destroy_count == 0);
            }

            ring.markSubmitted(0, 1);
            const idx1 = try ring.acquireEntry(gpa, &dev, &diag);
            ring.markSubmitted(idx1, 2);
            const idx2 = try ring.acquireEntry(gpa, &dev, &diag);
            ring.markSubmitted(idx2, 3);
            ring.markAllCompleted();
            try ring.resetPool(&dev, &diag, "vkResetCommandPool");
            ring.trimExcess(&dev);
        }
    }.run;

    try std.testing.checkAllAllocationFailures(std.testing.allocator, scenario, .{});
}

// =============================================================================
// 6. Audit Track T8 Optimization Tests (O1, O3, O5, O7)
// =============================================================================

test "O1: DescriptorManager allocates persistent 1x1 dummy_image as dedicated instead of pinning a 64 MiB VRAM block" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var mem = memory_mod.MemoryAllocator.init(gpa, &dev);
    defer mem.deinit();

    var diag = Diag.none();
    var descs = try descriptors_mod.DescriptorManager.init(&dev, &mem, &diag);
    defer descs.deinit(&dev, &mem);

    // dummy_image uses a small dedicated DEVICE_LOCAL allocation (4096 B), NEVER a 64 MiB suballoc block.
    try std.testing.expectEqual(@as(usize, 1), mock.device_local_alloc_sizes.items.len);
    try std.testing.expectEqual(@as(u64, 4096), mock.device_local_alloc_sizes.items[0]);
    try std.testing.expectEqual(@as(usize, 1), mock.host_visible_alloc_sizes.items.len);
    try std.testing.expectEqual(descriptors_mod.dummy_user_ubo_size, mock.host_visible_alloc_sizes.items[0]);

    // A temporary non-dedicated texture allocates a 64 MiB block and trim reclaims it completely
    // while DescriptorManager stays alive (proving dummy_image does not pin any 64 MiB block).
    const dev_flags = vk.MemoryProperty.device_local_bit;
    const tmp = try mem.alloc(.{ .size = 64 * 1024, .alignment = 256, .memoryTypeBits = 0b11 }, dev_flags, 0, false, false, false, &diag);
    try std.testing.expectEqual(@as(usize, 3), mem.liveBlockCount());
    mem.free(tmp);
    try std.testing.expectEqual(@as(usize, 1), mem.reclaimAllEmptyBlocks());
    try std.testing.expectEqual(@as(usize, 2), mem.liveBlockCount());
    try std.testing.expectEqual(@as(usize, 0), mock.double_destroy_count);
}

test "O3: colorTransition uses COLOR_ATTACHMENT_OUTPUT for swapchain acquire UNDEFINED and PRESENT_SRC_KHR" {
    const img: vk.Image = @fromBackingInt(42);

    // Cleared swapchain image: UNDEFINED with is_swapchain_acquire=true uses COLOR_ATTACHMENT_OUTPUT.
    const t_clear = barrier_mod.colorTransition(img, .undefined, .color_attachment_optimal, true);
    try std.testing.expectEqual(vk.PipelineStage.color_attachment_output_bit, t_clear.src_stage);
    try std.testing.expectEqual(vk.PipelineStage.color_attachment_output_bit, t_clear.dst_stage);
    try std.testing.expectEqual(@as(vk.Flags, 0), t_clear.barrier.srcAccessMask);
    try std.testing.expectEqual(vk.ImageLayout.undefined, t_clear.barrier.oldLayout);
    try std.testing.expectEqual(vk.ImageLayout.color_attachment_optimal, t_clear.barrier.newLayout);

    // Preserved swapchain image: PRESENT_SRC_KHR also uses COLOR_ATTACHMENT_OUTPUT (not BOTTOM_OF_PIPE).
    const t_pres = barrier_mod.colorTransition(img, .present_src_khr, .color_attachment_optimal, false);
    try std.testing.expectEqual(vk.PipelineStage.color_attachment_output_bit, t_pres.src_stage);
    try std.testing.expectEqual(vk.PipelineStage.color_attachment_output_bit, t_pres.dst_stage);
    try std.testing.expectEqual(@as(vk.Flags, 0), t_pres.barrier.srcAccessMask);

    // Offscreen UNDEFINED transition still uses TOP_OF_PIPE.
    const t_off = barrier_mod.colorTransition(img, .undefined, .color_attachment_optimal, false);
    try std.testing.expectEqual(vk.PipelineStage.top_of_pipe_bit, t_off.src_stage);
}

test "O5: PipelineCache disables blendEnable (VK_FALSE) only for opaque BlendCopy pipelines" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const dev = mock.makeDevice();
    var rp_cache = renderpass_mod.RenderPassCache{};
    defer rp_cache.deinit(gpa, &dev);

    var diag = Diag.none();
    var pcache = try pipeline_mod.PipelineCache.init(&dev, &diag);
    defer pcache.deinit(gpa, &dev);

    const vs_words = [_]u32{ 0x07230203, 0x00010000, 0, 1, 0 };
    const fs_words = [_]u32{ 0x07230203, 0x00010000, 1, 1, 0 };
    const desc = abi.ShaderDesc{
        .struct_size = @sizeOf(abi.ShaderDesc),
        .format = @backingInt(abi.ShaderFormat.spirv),
        .texture_count = 1,
        .user_uniform_dwords = 0,
        .flags = 0,
        .reserved = 0,
        .vertex = .{ .code = std.mem.sliceAsBytes(&vs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
        .fragment = .{ .code = std.mem.sliceAsBytes(&fs_words).ptr, .code_len = 20, .entry = "main", .entry_len = 4, .reserved = 0 },
    };
    var sh = try pcache.createShader(gpa, &dev, &desc, &diag);
    defer {
        pcache.onShaderDisposed(&sh);
        sh.deinit(gpa, &dev);
    }

    const pl: vk.PipelineLayout = @fromBackingInt(1);
    const rs = abi.RenderState{};

    // Opaque BlendCopy: src=ONE(1), dst=ZERO(0), op=ADD(0) for RGB & A -> blendEnable = VK_FALSE.
    const blend_copy = abi.Blend{ .src_rgb = 1, .dst_rgb = 0, .op_rgb = 0, .src_a = 1, .dst_a = 0, .op_a = 0 };
    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, blend_copy, .r8g8b8a8_unorm, false, rs, &diag);
    try std.testing.expectEqual(vk.FALSE, mock.last_pipe_blend_enable);

    // BlendSourceOver -> blendEnable = VK_TRUE.
    const blend_over = abi.Blend{ .src_rgb = 1, .dst_rgb = 5, .op_rgb = 0, .src_a = 1, .dst_a = 5, .op_a = 0 };
    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, blend_over, .r8g8b8a8_unorm, false, rs, &diag);
    try std.testing.expectEqual(vk.TRUE, mock.last_pipe_blend_enable);

    // Non-ADD op (subtract=1) with src=ONE, dst=ZERO -> blendEnable = VK_TRUE.
    const blend_sub = abi.Blend{ .src_rgb = 1, .dst_rgb = 0, .op_rgb = 1, .src_a = 1, .dst_a = 0, .op_a = 0 };
    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, blend_sub, .r8g8b8a8_unorm, false, rs, &diag);
    try std.testing.expectEqual(vk.TRUE, mock.last_pipe_blend_enable);

    // RGB Copy but Alpha SourceOver -> blendEnable = VK_TRUE.
    const blend_mixed = abi.Blend{ .src_rgb = 1, .dst_rgb = 0, .op_rgb = 0, .src_a = 1, .dst_a = 5, .op_a = 0 };
    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, blend_mixed, .r8g8b8a8_unorm, false, rs, &diag);
    try std.testing.expectEqual(vk.TRUE, mock.last_pipe_blend_enable);
}

test "O7: ImageBarrierBatch coalesces multi-image color and depth transitions into one vkCmdPipelineBarrier" {
    const gpa = std.testing.allocator;
    var mock = MockVk.init(gpa);
    defer mock.deinit();

    const BarrierRecorder = struct {
        var calls: usize = 0;
        var last_src_stage: vk.Flags = 0;
        var last_dst_stage: vk.Flags = 0;
        var last_img_count: u32 = 0;
        var last_barriers: [8]vk.ImageMemoryBarrier = undefined;

        fn reset() void {
            calls = 0;
            last_src_stage = 0;
            last_dst_stage = 0;
            last_img_count = 0;
        }

        fn record(
            _: vk.CommandBuffer,
            src_stage: vk.Flags,
            dst_stage: vk.Flags,
            _: vk.Flags,
            _: u32,
            _: ?*const anyopaque,
            _: u32,
            _: ?*const anyopaque,
            img_count: u32,
            img_barriers: ?[*]const vk.ImageMemoryBarrier,
        ) callconv(.c) void {
            calls += 1;
            last_src_stage = src_stage;
            last_dst_stage = dst_stage;
            last_img_count = img_count;
            if (img_barriers) |ptr| {
                const n = @min(img_count, @as(u32, last_barriers.len));
                for (0..n) |i| last_barriers[i] = ptr[i];
            }
        }
    };
    BarrierRecorder.reset();

    var dev = mock.makeDevice();
    dev.disp.vkCmdPipelineBarrier = BarrierRecorder.record;
    const cb: vk.CommandBuffer = @ptrFromInt(0x1000);

    // Empty flush emits zero pipeline barriers.
    var empty_batch: barrier_mod.ImageBarrierBatch(4) = .{};
    empty_batch.flush(&dev, cb);
    try std.testing.expectEqual(@as(usize, 0), BarrierRecorder.calls);

    // 4 source images from mixed layouts -> 1 vkCmdPipelineBarrier with unioned stage masks.
    var src_batch: barrier_mod.ImageBarrierBatch(abi.max_src_images) = .{};
    src_batch.push(barrier_mod.colorTransition(@fromBackingInt(1), .color_attachment_optimal, .shader_read_only_optimal, false));
    src_batch.push(barrier_mod.colorTransition(@fromBackingInt(2), .transfer_dst_optimal, .shader_read_only_optimal, false));
    src_batch.push(barrier_mod.colorTransition(@fromBackingInt(3), .color_attachment_optimal, .shader_read_only_optimal, false));
    src_batch.push(barrier_mod.colorTransition(@fromBackingInt(4), .transfer_src_optimal, .shader_read_only_optimal, false));
    src_batch.flush(&dev, cb);

    try std.testing.expectEqual(@as(usize, 1), BarrierRecorder.calls);
    try std.testing.expectEqual(@as(u32, 4), BarrierRecorder.last_img_count);
    try std.testing.expectEqual(
        vk.PipelineStage.color_attachment_output_bit | vk.PipelineStage.transfer_bit,
        BarrierRecorder.last_src_stage,
    );
    try std.testing.expectEqual(vk.PipelineStage.fragment_shader_bit, BarrierRecorder.last_dst_stage);
    try std.testing.expectEqual(@as(usize, 0), src_batch.len);

    // Offscreen color + depth transitions -> 1 vkCmdPipelineBarrier with 2 barriers.
    var off_batch: barrier_mod.ImageBarrierBatch(2) = .{};
    off_batch.push(barrier_mod.colorTransition(@fromBackingInt(10), .undefined, .color_attachment_optimal, false));
    off_batch.push(barrier_mod.depthTransition(@fromBackingInt(11), .undefined, .depth_stencil_attachment_optimal));
    off_batch.flush(&dev, cb);

    try std.testing.expectEqual(@as(usize, 2), BarrierRecorder.calls);
    try std.testing.expectEqual(@as(u32, 2), BarrierRecorder.last_img_count);
    try std.testing.expectEqual(vk.PipelineStage.top_of_pipe_bit, BarrierRecorder.last_src_stage);
    try std.testing.expectEqual(
        vk.PipelineStage.color_attachment_output_bit |
            vk.PipelineStage.early_fragment_tests_bit |
            vk.PipelineStage.late_fragment_tests_bit,
        BarrierRecorder.last_dst_stage,
    );
    try std.testing.expectEqual(vk.ImageAspect.color_bit, BarrierRecorder.last_barriers[0].subresourceRange.aspectMask);
    try std.testing.expectEqual(vk.ImageAspect.depth_bit, BarrierRecorder.last_barriers[1].subresourceRange.aspectMask);
}
