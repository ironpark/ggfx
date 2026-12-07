const std = @import("std");
const deps = @import("deps.zig");
const errors = deps.errors;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const device_mod = @import("device.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

pub const default_block_size: u64 = 64 * 1024 * 1024; // 64 MiB
pub const dedicated_threshold: u64 = 32 * 1024 * 1024; // 32 MiB
pub const default_empty_block_grace_frames: u64 = 120;
const fallback_block_min: u64 = 4 * 1024 * 1024;

pub const FreeRegion = struct {
    offset: u64,
    size: u64,
};

pub const BestFit = struct {
    region_idx: usize,
    aligned_offset: u64,
    waste: u64,
};

/// Pure sorted best-fit free-region list for a single suballocation block.
///
/// Capacity invariant:
///   `n` live allocations can divide `[0, size)` into at most `n + 1` coalesced free regions.
///   Reserving `live_allocs + 2` capacity before consuming a free region guarantees:
///   1. Alignment splits (`prefix_size > 0 and suffix_size > 0`) never fail mid-mutation.
///   2. `free()` is 100% allocation-free and infallible on every path (including isolated
///      `A|B|C` middle frees, where at least two boundary slots are absent so
///      `free_regions.items.len <= live_allocs - 1 < capacity`).
pub const BlockFreeList = struct {
    size: u64 = 0,
    live_allocs: usize = 0,
    free_regions: std.ArrayList(FreeRegion) = .empty,

    pub fn init(gpa: Allocator, size: u64) Error!BlockFreeList {
        var free_regions: std.ArrayList(FreeRegion) = .empty;
        errdefer free_regions.deinit(gpa);
        free_regions.ensureTotalCapacity(gpa, 2) catch return error.OutOfMemory;
        if (size > 0) {
            free_regions.appendAssumeCapacity(.{ .offset = 0, .size = size });
        }
        return .{
            .size = size,
            .live_allocs = 0,
            .free_regions = free_regions,
        };
    }

    pub fn deinit(self: *BlockFreeList, gpa: Allocator) void {
        self.free_regions.deinit(gpa);
        self.* = .{};
    }

    pub fn findBestFit(self: *const BlockFreeList, size: u64, alignment: u64) ?BestFit {
        if (size == 0) return null;
        const align_val: u64 = @max(alignment, 1);
        var best: ?BestFit = null;

        for (self.free_regions.items, 0..) |reg, ri| {
            const rem = if (align_val <= 1) 0 else reg.offset % align_val;
            const pad = if (rem == 0) 0 else align_val - rem;
            if (pad > reg.size) continue;
            const avail = reg.size - pad;
            if (size > avail) continue;

            const aligned = reg.offset + pad;
            const waste = reg.size - size;
            if (best == null or waste < best.?.waste) {
                best = .{
                    .region_idx = ri,
                    .aligned_offset = aligned,
                    .waste = waste,
                };
                if (waste == 0) break;
            }
        }
        return best;
    }

    /// Reserves enough free-region capacity for this allocation and every subsequent `free()`,
    /// then consumes `region_idx` infallibly. On OOM the list is completely unchanged.
    pub fn allocFit(self: *BlockFreeList, gpa: Allocator, region_idx: usize, aligned: u64, size: u64) Error!void {
        self.free_regions.ensureTotalCapacity(gpa, self.live_allocs + 2) catch return error.OutOfMemory;
        self.consumeAssumeCapacity(region_idx, aligned, size);
    }

    /// Convenience best-fit allocate returning the aligned offset, or `null` if no region fits.
    pub fn alloc(self: *BlockFreeList, gpa: Allocator, size: u64, alignment: u64) Error!?u64 {
        const fit = self.findBestFit(size, alignment) orelse return null;
        try self.allocFit(gpa, fit.region_idx, fit.aligned_offset, size);
        return fit.aligned_offset;
    }

    pub fn consumeAssumeCapacity(self: *BlockFreeList, region_idx: usize, aligned: u64, size: u64) void {
        const reg = self.free_regions.items[region_idx];
        const prefix_size = aligned - reg.offset;
        const suffix_start = aligned + size;
        const reg_end = reg.offset + reg.size;
        const suffix_size = reg_end - suffix_start;

        if (prefix_size > 0 and suffix_size > 0) {
            self.free_regions.items[region_idx] = .{ .offset = reg.offset, .size = prefix_size };
            self.free_regions.insertAssumeCapacity(region_idx + 1, .{
                .offset = suffix_start,
                .size = suffix_size,
            });
        } else if (prefix_size > 0) {
            self.free_regions.items[region_idx] = .{ .offset = reg.offset, .size = prefix_size };
        } else if (suffix_size > 0) {
            self.free_regions.items[region_idx] = .{ .offset = suffix_start, .size = suffix_size };
        } else {
            _ = self.free_regions.orderedRemove(region_idx);
        }
        self.live_allocs += 1;
    }

    /// Returns `[offset, offset + size)` to the sorted free list, coalescing in-place with
    /// adjacent regions and inserting infallibly without heap allocation when isolated.
    pub fn free(self: *BlockFreeList, offset: u64, size: u64) void {
        std.debug.assert(size > 0);
        std.debug.assert(self.live_allocs > 0);

        const items = self.free_regions.items;
        var insert_at: usize = items.len;
        for (items, 0..) |reg, i| {
            if (offset < reg.offset) {
                insert_at = i;
                break;
            }
        }

        const adj_prev = insert_at > 0 and
            items[insert_at - 1].offset + items[insert_at - 1].size == offset;
        const adj_next = insert_at < items.len and
            offset + size == items[insert_at].offset;

        if (adj_prev and adj_next) {
            items[insert_at - 1].size += size + items[insert_at].size;
            _ = self.free_regions.orderedRemove(insert_at);
        } else if (adj_prev) {
            items[insert_at - 1].size += size;
        } else if (adj_next) {
            items[insert_at].offset = offset;
            items[insert_at].size += size;
        } else {
            // Isolated region: neither neighbor is free, so items.len <= live_allocs - 1,
            // and pre-reserved capacity >= live_allocs + 1 guarantees zero-alloc success.
            self.free_regions.insertAssumeCapacity(insert_at, .{
                .offset = offset,
                .size = size,
            });
        }

        self.live_allocs -= 1;
        if (self.live_allocs == 0) {
            std.debug.assert(self.free_regions.items.len == 1);
            std.debug.assert(self.free_regions.items[0].offset == 0);
            std.debug.assert(self.free_regions.items[0].size == self.size);
        }
    }

    pub fn totalFreeBytes(self: *const BlockFreeList) u64 {
        var total: u64 = 0;
        for (self.free_regions.items) |reg| {
            total += reg.size;
        }
        return total;
    }
};

const Block = struct {
    memory: vk.DeviceMemory,
    memory_type_index: u32,
    size: u64,
    mapped: ?[*]u8,
    linear: bool,
    dedicated: bool,
    coherent: bool,
    free_list: BlockFreeList = .{},
    empty_since_frame: ?u64 = null,
};

pub const Allocation = struct {
    block_index: usize = 0,
    memory: vk.DeviceMemory = .null_handle,
    offset: u64 = 0,
    size: u64 = 0,
    mapped: ?[*]u8 = null,
    coherent: bool = true,
};

pub fn alignUp(value: u64, alignment: u64) u64 {
    if (alignment <= 1) return value;
    const rem = value % alignment;
    if (rem == 0) return value;
    return value + (alignment - rem);
}

pub fn findMemoryType(
    mem_props: *const vk.PhysicalDeviceMemoryProperties,
    type_bits: u32,
    required_flags: vk.Flags,
    preferred_flags: vk.Flags,
) ?u32 {
    const count = @min(mem_props.memoryTypeCount, vk.MAX_MEMORY_TYPES);
    const combined = required_flags | preferred_flags;
    if (preferred_flags != 0) {
        var i: u32 = 0;
        while (i < count) : (i += 1) {
            const bit = @as(u32, 1) << @intCast(i);
            if ((type_bits & bit) != 0 and (mem_props.memoryTypes[i].propertyFlags & combined) == combined) {
                return i;
            }
        }
    }
    var i: u32 = 0;
    while (i < count) : (i += 1) {
        const bit = @as(u32, 1) << @intCast(i);
        if ((type_bits & bit) != 0 and (mem_props.memoryTypes[i].propertyFlags & required_flags) == required_flags) {
            return i;
        }
    }
    return null;
}

/// 64 MiB block-based best-fit suballocator with dedicated fallback for large resources.
pub const MemoryAllocator = struct {
    gpa: Allocator,
    dev: *const device_mod.Device,
    blocks: std.ArrayList(?Block) = .empty,
    current_frame: u64 = 0,

    pub fn init(gpa: Allocator, dev: *const device_mod.Device) MemoryAllocator {
        return .{
            .gpa = gpa,
            .dev = dev,
        };
    }

    pub fn deinit(self: *MemoryAllocator) void {
        for (self.blocks.items) |*slot| {
            if (slot.*) |*blk| {
                self.destroyBlock(blk);
                slot.* = null;
            }
        }
        self.blocks.deinit(self.gpa);
    }

    fn destroyBlock(self: *MemoryAllocator, blk: *Block) void {
        if (blk.mapped != null) {
            self.dev.disp.vkUnmapMemory(self.dev.handle, blk.memory);
        }
        self.dev.disp.vkFreeMemory(self.dev.handle, blk.memory, null);
        blk.free_list.deinit(self.gpa);
    }

    pub fn alloc(
        self: *MemoryAllocator,
        req: vk.MemoryRequirements,
        required_flags: vk.Flags,
        preferred_flags: vk.Flags,
        linear: bool,
        map_memory: bool,
        dedicated_hint: bool,
        diag: *Diag,
    ) Error!Allocation {
        const mem_type = findMemoryType(&self.dev.mem_props, req.memoryTypeBits, required_flags, preferred_flags) orelse {
            diag.print("vulkan: no suitable memory type (bits=0x{x}, req=0x{x})", .{
                req.memoryTypeBits,
                required_flags,
            });
            return error.OutOfMemory;
        };

        const type_flags = self.dev.mem_props.memoryTypes[mem_type].propertyFlags;
        const coherent = (type_flags & vk.MemoryProperty.host_coherent_bit) != 0;
        const alignment: u64 = @max(req.alignment, 1);
        const size: u64 = @max(req.size, 1);

        const use_dedicated = dedicated_hint or size >= dedicated_threshold;
        if (use_dedicated) {
            return self.allocDedicated(size, mem_type, linear, map_memory, coherent, diag);
        }

        // Best-fit search across existing matching non-dedicated blocks.
        var best_block: ?usize = null;
        var best_fit: BestFit = .{ .region_idx = 0, .aligned_offset = 0, .waste = std.math.maxInt(u64) };

        for (self.blocks.items, 0..) |*slot, bi| {
            const blk = &(slot.* orelse continue);
            if (blk.dedicated or blk.memory_type_index != mem_type or blk.linear != linear) continue;
            if ((blk.mapped != null) != map_memory) continue;

            if (blk.free_list.findBestFit(size, alignment)) |fit| {
                if (best_block == null or fit.waste < best_fit.waste) {
                    best_block = bi;
                    best_fit = fit;
                    if (fit.waste == 0) break;
                }
            }
        }

        if (best_block) |bi| {
            const blk = &(self.blocks.items[bi].?);
            try blk.free_list.allocFit(self.gpa, best_fit.region_idx, best_fit.aligned_offset, size);
            blk.empty_since_frame = null;
            return .{
                .block_index = bi,
                .memory = blk.memory,
                .offset = best_fit.aligned_offset,
                .size = size,
                .mapped = if (blk.mapped) |p| p + @as(usize, @intCast(best_fit.aligned_offset)) else null,
                .coherent = blk.coherent,
            };
        }

        // Allocate a new 64 MiB suballocation block (with smaller fallback if OOM).
        const block_idx = try self.allocSuballocBlock(size, mem_type, linear, map_memory, coherent, diag);
        const blk = &(self.blocks.items[block_idx].?);
        // allocSuballocBlock already pre-reserved capacity >= 2 (live_allocs + 2).
        blk.free_list.consumeAssumeCapacity(0, 0, size);
        blk.empty_since_frame = null;
        return .{
            .block_index = block_idx,
            .memory = blk.memory,
            .offset = 0,
            .size = size,
            .mapped = blk.mapped,
            .coherent = blk.coherent,
        };
    }

    fn insertBlock(self: *MemoryAllocator, blk: Block) Error!usize {
        for (self.blocks.items, 0..) |*slot, idx| {
            if (slot.* == null) {
                slot.* = blk;
                return idx;
            }
        }
        const idx = self.blocks.items.len;
        self.blocks.append(self.gpa, blk) catch return error.OutOfMemory;
        return idx;
    }

    fn allocDedicated(
        self: *MemoryAllocator,
        size: u64,
        mem_type: u32,
        linear: bool,
        map_memory: bool,
        coherent: bool,
        diag: *Diag,
    ) Error!Allocation {
        const ai = vk.MemoryAllocateInfo{
            .allocationSize = size,
            .memoryTypeIndex = mem_type,
        };
        var mem: vk.DeviceMemory = .null_handle;
        try loader_mod.check(
            self.dev.disp.vkAllocateMemory(self.dev.handle, &ai, null, &mem),
            diag,
            "vkAllocateMemory(dedicated)",
        );
        errdefer self.dev.disp.vkFreeMemory(self.dev.handle, mem, null);

        var mapped: ?[*]u8 = null;
        if (map_memory) {
            var raw: ?*anyopaque = null;
            try loader_mod.check(
                self.dev.disp.vkMapMemory(self.dev.handle, mem, 0, size, 0, &raw),
                diag,
                "vkMapMemory(dedicated)",
            );
            mapped = @ptrCast(raw orelse return error.OutOfMemory);
        }
        errdefer if (mapped != null) self.dev.disp.vkUnmapMemory(self.dev.handle, mem);

        const idx = try self.insertBlock(.{
            .memory = mem,
            .memory_type_index = mem_type,
            .size = size,
            .mapped = mapped,
            .linear = linear,
            .dedicated = true,
            .coherent = coherent,
        });

        return .{
            .block_index = idx,
            .memory = mem,
            .offset = 0,
            .size = size,
            .mapped = mapped,
            .coherent = coherent,
        };
    }

    fn allocSuballocBlock(
        self: *MemoryAllocator,
        min_size: u64,
        mem_type: u32,
        linear: bool,
        map_memory: bool,
        coherent: bool,
        diag: *Diag,
    ) Error!usize {
        var block_size = @max(default_block_size, min_size);
        var mem: vk.DeviceMemory = .null_handle;
        var res = self.dev.disp.vkAllocateMemory(self.dev.handle, &.{
            .allocationSize = block_size,
            .memoryTypeIndex = mem_type,
        }, null, &mem);
        if (res == .error_out_of_device_memory or res == .error_out_of_host_memory) {
            block_size = @max(min_size, fallback_block_min);
            res = self.dev.disp.vkAllocateMemory(self.dev.handle, &.{
                .allocationSize = block_size,
                .memoryTypeIndex = mem_type,
            }, null, &mem);
        }
        try loader_mod.check(res, diag, "vkAllocateMemory(block)");
        errdefer self.dev.disp.vkFreeMemory(self.dev.handle, mem, null);

        var mapped: ?[*]u8 = null;
        if (map_memory) {
            var raw: ?*anyopaque = null;
            try loader_mod.check(
                self.dev.disp.vkMapMemory(self.dev.handle, mem, 0, block_size, 0, &raw),
                diag,
                "vkMapMemory(block)",
            );
            mapped = @ptrCast(raw orelse return error.OutOfMemory);
        }
        errdefer if (mapped != null) self.dev.disp.vkUnmapMemory(self.dev.handle, mem);

        var free_list = try BlockFreeList.init(self.gpa, block_size);
        errdefer free_list.deinit(self.gpa);

        return self.insertBlock(.{
            .memory = mem,
            .memory_type_index = mem_type,
            .size = block_size,
            .mapped = mapped,
            .linear = linear,
            .dedicated = false,
            .coherent = coherent,
            .free_list = free_list,
        });
    }

    /// Infallible, zero-allocation free. Dedicated blocks are released immediately;
    /// suballocated blocks coalesce free regions in-place and record when they become empty.
    pub fn free(self: *MemoryAllocator, allocation: Allocation) void {
        if (allocation.memory == .null_handle) return;
        if (allocation.block_index >= self.blocks.items.len) return;
        const slot = &self.blocks.items[allocation.block_index];
        const blk = &(slot.* orelse return);
        if (blk.memory != allocation.memory) {
            // Guard assert behind comptime `runtime_safety` so ReleaseFast does not
            // emit `unreachable` and optimize away the protective early return.
            if (std.debug.runtime_safety) {
                std.debug.assert(false);
            }
            return;
        }

        if (blk.dedicated) {
            self.destroyBlock(blk);
            slot.* = null;
            return;
        }

        blk.free_list.free(allocation.offset, allocation.size);
        if (blk.free_list.live_allocs == 0) {
            blk.empty_since_frame = self.current_frame;
        }
    }

    /// Advances the frame counter and reclaims extra idle non-dedicated blocks past the
    /// default grace window (120 frames), keeping at least one block per
    /// `(memory_type_index, linear, mapped != null)` class to avoid frame-to-frame thrashing.
    pub fn onFrameComplete(self: *MemoryAllocator) usize {
        self.current_frame += 1;
        return self.reclaimEmptyBlocks(default_empty_block_grace_frames, true);
    }

    /// Immediately reclaims all completely empty non-dedicated blocks across every class
    /// (for explicit trim/idle memory reclamation).
    pub fn reclaimAllEmptyBlocks(self: *MemoryAllocator) usize {
        return self.reclaimEmptyBlocks(0, false);
    }

    /// Reclaims empty (`live_allocs == 0`) non-dedicated blocks that have been idle for at
    /// least `grace_frames` frames. Tombstone `null` entries are left in `self.blocks` so
    /// live `Allocation.block_index` handles never shift.
    ///
    /// When `keep_one_per_class` is true, at least one non-dedicated block (either active or
    /// warm empty) is preserved for each `(memory_type_index, linear, mapped != null)` class.
    pub fn reclaimEmptyBlocks(self: *MemoryAllocator, grace_frames: u64, keep_one_per_class: bool) usize {
        var reclaimed: usize = 0;
        for (self.blocks.items, 0..) |*slot, i| {
            const blk = &(slot.* orelse continue);
            if (blk.dedicated or blk.free_list.live_allocs != 0) continue;

            const since = blk.empty_since_frame orelse self.current_frame;
            if (self.current_frame -| since < grace_frames) continue;

            if (keep_one_per_class) {
                var has_other_in_class = false;
                for (self.blocks.items, 0..) |other_opt, j| {
                    if (j == i) continue;
                    const other = other_opt orelse continue;
                    if (other.dedicated) continue;
                    if (other.memory_type_index == blk.memory_type_index and
                        other.linear == blk.linear and
                        (other.mapped != null) == (blk.mapped != null))
                    {
                        has_other_in_class = true;
                        break;
                    }
                }
                if (!has_other_in_class) continue;
            }

            self.destroyBlock(blk);
            slot.* = null;
            reclaimed += 1;
        }
        return reclaimed;
    }

    pub fn liveBlockCount(self: *const MemoryAllocator) usize {
        var count: usize = 0;
        for (self.blocks.items) |slot| {
            if (slot != null) count += 1;
        }
        return count;
    }
};
