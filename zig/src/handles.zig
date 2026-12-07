const std = @import("std");
const builtin = @import("builtin");
const errors = @import("errors.zig");
const Allocator = std.mem.Allocator;
const Error = errors.Error;

/// 64-bit generational surface handle:
///   handle = ((u64)generation << 32) | (u64)slot_id
/// with generation >= 1 and slot_id >= 1 (0 is invalid).
pub const SurfaceHandle = u64;

pub inline fn packSurfaceHandle(slot_id: u32, gen: u32) SurfaceHandle {
    return (@as(u64, gen) << 32) | @as(u64, slot_id);
}

pub inline fn surfaceSlotId(handle: SurfaceHandle) u32 {
    return @truncate(handle);
}

pub inline fn surfaceGen(handle: SurfaceHandle) u32 {
    return @truncate(handle >> 32);
}

/// Dense handle table indexed directly by u32 handle ID (id 0 is reserved as none).
/// Used for single-owner render-serialized resources (images, shaders).
pub fn HandleTable(comptime T: type) type {
    return struct {
        const Self = @This();

        items: std.ArrayList(?T) = .empty,
        live: u32 = 0,

        pub fn put(self: *Self, gpa: Allocator, id: u32, v: T) Error!void {
            if (id == 0) return error.InvalidArgument;
            const idx: usize = id;
            if (idx < self.items.items.len) {
                if (self.items.items[idx] != null) return error.DuplicateHandle;
                self.items.items[idx] = v;
                self.live += 1;
                return;
            }
            const old_len = self.items.items.len;
            const new_len = std.math.add(usize, idx, 1) catch return error.OutOfMemory;
            self.items.resize(gpa, new_len) catch return error.OutOfMemory;
            @memset(self.items.items[old_len..new_len], null);
            self.items.items[idx] = v;
            self.live += 1;
        }

        pub fn get(self: *Self, id: u32) Error!*T {
            if (id == 0) return error.UnknownHandle;
            const idx: usize = id;
            if (idx >= self.items.items.len) return error.UnknownHandle;
            if (self.items.items[idx]) |*slot| {
                return slot;
            }
            return error.UnknownHandle;
        }

        pub fn getOpt(self: *Self, id: u32) ?*T {
            if (id == 0) return null;
            const idx: usize = id;
            if (idx >= self.items.items.len) return null;
            if (self.items.items[idx]) |*slot| {
                return slot;
            }
            return null;
        }

        pub fn contains(self: *const Self, id: u32) bool {
            if (id == 0) return false;
            const idx: usize = id;
            if (idx >= self.items.items.len) return false;
            return self.items.items[idx] != null;
        }

        pub fn remove(self: *Self, id: u32) Error!T {
            if (id == 0) return error.UnknownHandle;
            const idx: usize = id;
            if (idx >= self.items.items.len) return error.UnknownHandle;
            if (self.items.items[idx]) |val| {
                self.items.items[idx] = null;
                self.live -= 1;
                return val;
            }
            return error.UnknownHandle;
        }

        pub fn deinit(self: *Self, gpa: Allocator) void {
            self.items.deinit(gpa);
            self.live = 0;
        }
    };
}

/// Cross-thread-safe generational surface table with O(live) dense iteration.
///
/// External callers hold a 64-bit `SurfaceHandle` encoding `(gen << 32) | slot_id`
/// (`gen >= 1`, `slot_id >= 1`). Freed slots increment their 32-bit generation counter
/// before reuse so stale handles from other threads are reliably rejected (ABA-safe).
/// If a slot's generation reaches `maxInt(u32)` on removal, the slot is permanently
/// retired rather than wrapping back to 1.
///
/// Capacity for `active_slots` and `free_slots` is pre-reserved during `insert` before
/// mutating state, guaranteeing that `remove` and slot-reuse `insert` are infallible.
pub fn SurfaceTable(comptime T: type) type {
    return struct {
        const Self = @This();

        const Slot = struct {
            value: ?T = null,
            gen: u32 = 1,
            dense_pos: u32 = 0,
            retired: bool = false,
        };

        pub const Entry = struct {
            handle: SurfaceHandle,
            value: *T,
        };

        pub const ConstEntry = struct {
            handle: SurfaceHandle,
            value: *const T,
        };

        pub const Iterator = struct {
            table: *Self,
            index: usize = 0,

            pub fn next(it: *Iterator) ?Entry {
                if (it.index >= it.table.active_slots.items.len) return null;
                const slot_idx = it.table.active_slots.items[it.index];
                it.index += 1;
                const slot = &it.table.slots.items[slot_idx];
                return .{
                    .handle = packSurfaceHandle(slot_idx + 1, slot.gen),
                    .value = &slot.value.?,
                };
            }
        };

        pub const ConstIterator = struct {
            table: *const Self,
            index: usize = 0,

            pub fn next(it: *ConstIterator) ?ConstEntry {
                if (it.index >= it.table.active_slots.items.len) return null;
                const slot_idx = it.table.active_slots.items[it.index];
                it.index += 1;
                const slot = &it.table.slots.items[slot_idx];
                return .{
                    .handle = packSurfaceHandle(slot_idx + 1, slot.gen),
                    .value = &slot.value.?,
                };
            }
        };

        slots: std.ArrayList(Slot) = .empty,
        active_slots: std.ArrayList(u32) = .empty,
        free_slots: std.ArrayList(u32) = .empty,

        pub fn liveCount(self: *const Self) u32 {
            return @intCast(self.active_slots.items.len);
        }

        pub fn totalSlots(self: *const Self) usize {
            return self.slots.items.len;
        }

        pub fn insert(self: *Self, gpa: Allocator, v: T) Error!SurfaceHandle {
            if (self.free_slots.pop()) |idx| {
                const slot = &self.slots.items[idx];
                std.debug.assert(slot.value == null and !slot.retired and slot.gen >= 1);
                slot.value = v;
                slot.dense_pos = @intCast(self.active_slots.items.len);
                self.active_slots.appendAssumeCapacity(idx);
                return packSurfaceHandle(idx + 1, slot.gen);
            }

            if (self.slots.items.len >= std.math.maxInt(u32)) return error.OutOfMemory;
            const new_total = self.slots.items.len + 1;

            // Pre-reserve all backing buffers before any mutation so OOM leaves the table unchanged
            // and subsequent remove()/reuse operations are guaranteed infallible.
            self.slots.ensureUnusedCapacity(gpa, 1) catch return error.OutOfMemory;
            self.active_slots.ensureTotalCapacity(gpa, new_total) catch return error.OutOfMemory;
            self.free_slots.ensureTotalCapacity(gpa, new_total) catch return error.OutOfMemory;

            const idx: u32 = @intCast(self.slots.items.len);
            const dense_pos: u32 = @intCast(self.active_slots.items.len);
            self.slots.appendAssumeCapacity(.{
                .value = v,
                .gen = 1,
                .dense_pos = dense_pos,
                .retired = false,
            });
            self.active_slots.appendAssumeCapacity(idx);
            return packSurfaceHandle(idx + 1, 1);
        }

        fn resolveSlotIndex(self: *const Self, handle: SurfaceHandle) ?u32 {
            const slot_id = surfaceSlotId(handle);
            const gen = surfaceGen(handle);
            if (slot_id == 0 or gen == 0) return null;
            const idx: usize = slot_id - 1;
            if (idx >= self.slots.items.len) return null;
            const slot = &self.slots.items[idx];
            if (slot.value == null or slot.retired or slot.gen != gen) return null;
            return @intCast(idx);
        }

        pub fn get(self: *Self, handle: SurfaceHandle) Error!*T {
            const idx = self.resolveSlotIndex(handle) orelse return error.UnknownHandle;
            return &self.slots.items[idx].value.?;
        }

        pub fn getOpt(self: *Self, handle: SurfaceHandle) ?*T {
            const idx = self.resolveSlotIndex(handle) orelse return null;
            return &self.slots.items[idx].value.?;
        }

        pub fn contains(self: *const Self, handle: SurfaceHandle) bool {
            return self.resolveSlotIndex(handle) != null;
        }

        pub fn remove(self: *Self, handle: SurfaceHandle) Error!T {
            const idx = self.resolveSlotIndex(handle) orelse return error.UnknownHandle;
            const slot = &self.slots.items[idx];
            const val = slot.value.?;
            slot.value = null;

            const pos = slot.dense_pos;
            const last_pos = self.active_slots.items.len - 1;
            if (pos != last_pos) {
                const moved_idx = self.active_slots.items[last_pos];
                self.active_slots.items[pos] = moved_idx;
                self.slots.items[moved_idx].dense_pos = pos;
            }
            _ = self.active_slots.pop();
            slot.dense_pos = 0;

            if (slot.gen == std.math.maxInt(u32)) {
                slot.retired = true;
            } else {
                slot.gen += 1;
                self.free_slots.appendAssumeCapacity(idx);
            }
            return val;
        }

        pub fn iterator(self: *Self) Iterator {
            return .{ .table = self };
        }

        pub fn constIterator(self: *const Self) ConstIterator {
            return .{ .table = self };
        }

        pub fn deinit(self: *Self, gpa: Allocator) void {
            self.slots.deinit(gpa);
            self.active_slots.deinit(gpa);
            self.free_slots.deinit(gpa);
        }

        /// Test-only helper to advance a live slot's generation near `maxInt(u32)` so
        /// generation-wrap retirement can be verified without 2^32 iterations.
        pub fn forceGenerationForTest(self: *Self, handle: SurfaceHandle, new_gen: u32) Error!SurfaceHandle {
            if (!builtin.is_test) @compileError("forceGenerationForTest is only available in tests");
            if (new_gen == 0) return error.InvalidArgument;
            const idx = self.resolveSlotIndex(handle) orelse return error.UnknownHandle;
            self.slots.items[idx].gen = new_gen;
            return packSurfaceHandle(idx + 1, new_gen);
        }
    };
}
