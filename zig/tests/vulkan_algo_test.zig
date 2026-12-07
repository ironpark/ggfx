const std = @import("std");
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
const copy_batcher_mod = vulkan.copy_batcher;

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

    // Per-handle state tables.
    memories: std.AutoHashMapUnmanaged(u64, MemRecord) = .empty,
    buffers: std.AutoHashMapUnmanaged(u64, bool) = .empty,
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

    // Stats.
    create_pipeline_calls: usize = 0,
    host_visible_alloc_sizes: std.ArrayList(u64) = .empty,

    // Scratch memory returned by vkMapMemory.
    map_backing: [4096]u8 = @splat(0),

    fn init(gpa: std.mem.Allocator) MockVk {
        return .{ .gpa = gpa };
    }

    fn deinit(self: *MockVk) void {
        self.memories.deinit(self.gpa);
        self.buffers.deinit(self.gpa);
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
            .currentExtent = .{ .width = 0xFFFF_FFFF, .height = 0xFFFF_FFFF },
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
        const rec = self.swapchains.getPtr(@backingInt(sc)) orelse {
            self.retired_access_violation = true;
            return .error_out_of_date_khr;
        };
        if (rec.state != .alive) {
            self.retired_access_violation = true;
            return .error_out_of_date_khr;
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
        return .success;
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
        _: *const vk.RenderPassCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: *vk.RenderPass,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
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
        if (ai.memoryTypeIndex == 1) {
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

    fn vkCreateBuffer(d: vk.Device, _: *const vk.BufferCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.Buffer) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
        const id = self.allocId();
        self.buffers.put(self.gpa, id, true) catch @panic("test OOM");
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

    fn vkGetBufferMemoryRequirements(_: vk.Device, _: vk.Buffer, req: *vk.MemoryRequirements) callconv(.c) void {
        req.* = .{ .size = 256, .alignment = 256, .memoryTypeBits = 0b11 };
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

    fn vkCreateDescriptorSetLayout(d: vk.Device, _: *const vk.DescriptorSetLayoutCreateInfo, _: ?*const vk.AllocationCallbacks, out: *vk.DescriptorSetLayout) callconv(.c) vk.Result {
        const self = fromDev(d);
        if (self.maybeFail()) |err| return err;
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
        _: [*]const vk.GraphicsPipelineCreateInfo,
        _: ?*const vk.AllocationCallbacks,
        out: [*]vk.Pipeline,
    ) callconv(.c) vk.Result {
        const self = fromDev(d);
        self.create_pipeline_calls += 1;
        if (self.maybeFail()) |err| return err;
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

    fn makeInstance(self: *MockVk) instance_mod.Instance {
        var disp: loader_mod.InstanceDispatch = undefined;
        disp.vkDestroySurfaceKHR = vkDestroySurfaceKHR;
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
            .graphics_queue = null,
            .props = std.mem.zeroes(vk.PhysicalDeviceProperties),
            .mem_props = mem_props,
            .has_swapchain = true,
            .supports_a8 = true,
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
        try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, &diag));
        const sc1 = surf.swapchain;
        try std.testing.expect(sc1 != .null_handle);
        try std.testing.expectEqual(@as(usize, 3), surf.images.items.len);
        try std.testing.expectEqual(@as(usize, 3), surf.render_sems.items.len);

        // Acquire image on slot 0 -> signals acquire_sems[0] and sets acquire_wait_pending = true.
        try std.testing.expect(try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, &diag));
        try std.testing.expect(surf.acquire_wait_pending);
        const old_acq_sem = surf.acquire_sems[0];
        try std.testing.expect(mock.semaphores.get(@backingInt(old_acq_sem)).?.signaled);
        surf.needs_recreate = true;

        // Step 2: inject failure at the N-th Vulkan API call during recreate.
        mock.api_calls = 0;
        mock.fail_on_call = fail_at;
        mock.fail_result = .error_out_of_device_memory;

        const recreate_res = surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, &diag);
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
            try std.testing.expect(try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, &diag));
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
                try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, &diag));
                try std.testing.expectEqual(vk.SwapchainKHR.null_handle, mock.last_old_swapchain_arg);
                try std.testing.expect(surf.swapchain != .null_handle);
                try std.testing.expect(!surf.needs_recreate);
                try std.testing.expectEqual(@as(usize, 13), mock.liveSwapchainResources());
                try std.testing.expect(try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, &diag));
            } else {
                // Failed before vkCreateSwapchainKHR (get_caps, get_formats, waitIdleChecked,
                // or acquire semaphore recreation): sc1 was never retired and remains intact.
                try std.testing.expectEqual(sc1, surf.swapchain);
                const live_acq: usize = if (surf.acquire_sems[0] == .null_handle) 2 else 3;
                try std.testing.expectEqual(10 + live_acq, mock.liveSwapchainResources());

                // Retry after transient failure must recreate the semaphore & swapchain cleanly.
                try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, &diag));
                try std.testing.expect(surf.acquire_sems[0] != .null_handle);
                try std.testing.expect(surf.acquire_sems[0] != old_acq_sem);
                try std.testing.expect(!surf.acquire_wait_pending);
                try std.testing.expectEqual(@as(usize, 13), mock.liveSwapchainResources());
                try std.testing.expect(try surf.acquireNextImage(gpa, &inst, &dev, &rp_cache, 0, &diag));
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
            _ = try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 320, 240, &diag);
            surf.needs_recreate = true;
            _ = try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, &diag);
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

    const p1a = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh1, blend_src_over, .r8g8b8a8_unorm, &diag);
    const p1a_hit = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh1, blend_src_over, .r8g8b8a8_unorm, &diag);
    try std.testing.expectEqual(p1a, p1a_hit);
    try std.testing.expectEqual(@as(usize, 1), mock.create_pipeline_calls);

    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh1, blend_copy, .b8g8r8a8_unorm, &diag);
    _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh2, blend_src_over, .r8g8b8a8_unorm, &diag);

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
    try std.testing.expect(try surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 640, 480, &diag));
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
        surf.ensureSwapchain(gpa, &inst, &dev, &rp_cache, 800, 600, &diag),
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

            _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, b1, .r8g8b8a8_unorm, &diag);
            _ = try pcache.getOrCreatePipeline(gpa, &dev, pl, &rp_cache, &sh, b2, .b8g8r8a8_unorm, &diag);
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
