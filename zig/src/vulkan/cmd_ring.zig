const std = @import("std");
const deps = @import("deps.zig");
const errors = deps.errors;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const device_mod = @import("device.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

pub const CmdEntry = struct {
    cb: vk.CommandBuffer,
    fence: vk.Fence,
    submitted: bool = false,
    needs_reset: bool = false,
    submission_serial: u64 = 0,
};

/// Per-frame-slot command pool and reusable `(VkCommandBuffer, VkFence)` ring.
///
/// Created with `VK_COMMAND_POOL_CREATE_RESET_COMMAND_BUFFER_BIT`, so individual completed
/// entries can be reset and reused during `.intermediate` workloads without waiting for
/// full-pool reset or growing `entries` unboundedly.
pub const CmdPoolRing = struct {
    pool: vk.CommandPool = .null_handle,
    entries: std.ArrayList(CmdEntry) = .empty,
    cmd_used: usize = 0,

    pub fn init(gpa: Allocator, dev: *const device_mod.Device, diag: *Diag) Error!CmdPoolRing {
        const pool_ci = vk.CommandPoolCreateInfo{
            .flags = vk.CommandPoolCreate.transient_bit | vk.CommandPoolCreate.reset_command_buffer_bit,
            .queueFamilyIndex = dev.graphics_queue_family,
        };
        var pool: vk.CommandPool = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateCommandPool(dev.handle, &pool_ci, null, &pool),
            diag,
            "vkCreateCommandPool",
        );
        var ring = CmdPoolRing{ .pool = pool };
        errdefer ring.deinit(gpa, dev);
        _ = try ring.acquireEntry(gpa, dev, diag);
        ring.cmd_used = 0;
        return ring;
    }

    /// Returns the index of an idle `(VkCommandBuffer, VkFence)` entry, resetting an already-used
    /// completed command buffer if needed, or allocating a new pair when every existing entry is
    /// still in flight on the GPU.
    pub fn acquireEntry(
        self: *CmdPoolRing,
        gpa: Allocator,
        dev: *const device_mod.Device,
        diag: *Diag,
    ) Error!usize {
        for (self.entries.items, 0..) |*entry, idx| {
            if (!entry.submitted) {
                if (entry.needs_reset) {
                    try loader_mod.check(
                        dev.disp.vkResetCommandBuffer(entry.cb, 0),
                        diag,
                        "vkResetCommandBuffer(reuse)",
                    );
                    entry.needs_reset = false;
                }
                return idx;
            }
        }

        const cb_ai = vk.CommandBufferAllocateInfo{
            .commandPool = self.pool,
            .level = .primary,
            .commandBufferCount = 1,
        };
        var cb: vk.CommandBuffer = null;
        try loader_mod.check(
            dev.disp.vkAllocateCommandBuffers(dev.handle, &cb_ai, @ptrCast(&cb)),
            diag,
            "vkAllocateCommandBuffers",
        );
        errdefer dev.disp.vkFreeCommandBuffers(dev.handle, self.pool, 1, @ptrCast(&cb));

        const fence_ci = vk.FenceCreateInfo{};
        var fence: vk.Fence = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateFence(dev.handle, &fence_ci, null, &fence),
            diag,
            "vkCreateFence",
        );
        errdefer dev.disp.vkDestroyFence(dev.handle, fence, null);

        self.entries.append(gpa, .{
            .cb = cb,
            .fence = fence,
            .submitted = false,
            .needs_reset = false,
            .submission_serial = 0,
        }) catch return error.OutOfMemory;
        return self.entries.items.len - 1;
    }

    pub fn markRecording(self: *CmdPoolRing, idx: usize) void {
        self.entries.items[idx].needs_reset = true;
    }

    pub fn markAbortedReset(self: *CmdPoolRing, idx: usize) void {
        self.entries.items[idx].needs_reset = false;
    }

    pub fn markSubmitted(self: *CmdPoolRing, idx: usize, serial: u64) void {
        const entry = &self.entries.items[idx];
        entry.submitted = true;
        entry.needs_reset = true;
        entry.submission_serial = serial;
        self.cmd_used = @max(self.cmd_used, idx + 1);
    }

    /// Non-blockingly polls all submitted fences in this ring via `vkGetFenceStatus`.
    /// Returns `true` if at least one submission transitioned to completed.
    pub fn pollCompleted(self: *CmdPoolRing, dev: *const device_mod.Device, diag: *Diag) Error!bool {
        var any_completed = false;
        for (self.entries.items) |*entry| {
            if (!entry.submitted) continue;
            const st = dev.disp.vkGetFenceStatus(dev.handle, entry.fence);
            if (st == .success) {
                entry.submitted = false;
                entry.submission_serial = 0;
                any_completed = true;
            } else if (st != .not_ready) {
                try loader_mod.check(st, diag, "vkGetFenceStatus");
            }
        }
        return any_completed;
    }

    /// Blocks until every submitted fence in this ring has signaled.
    pub fn waitAll(
        self: *CmdPoolRing,
        dev: *const device_mod.Device,
        diag: *Diag,
        ctx: []const u8,
    ) Error!void {
        for (self.entries.items) |*entry| {
            if (!entry.submitted) continue;
            try loader_mod.check(
                dev.disp.vkWaitForFences(dev.handle, 1, @ptrCast(&entry.fence), vk.TRUE, std.math.maxInt(u64)),
                diag,
                ctx,
            );
            entry.submitted = false;
            entry.submission_serial = 0;
        }
    }

    /// Resets the command pool when any command buffer was submitted since the last reset.
    /// Caller must ensure no entry in this ring is in flight or recording.
    pub fn resetPool(
        self: *CmdPoolRing,
        dev: *const device_mod.Device,
        diag: *Diag,
        ctx: []const u8,
    ) Error!void {
        if (self.cmd_used == 0) return;
        try loader_mod.check(
            dev.disp.vkResetCommandPool(dev.handle, self.pool, 0),
            diag,
            ctx,
        );
        self.cmd_used = 0;
        for (self.entries.items) |*entry| {
            entry.needs_reset = false;
        }
    }

    /// Frees excess command buffers and fences beyond `entries[0]` (called during idle `trim()`).
    /// Caller must ensure no entry in this ring is in flight or recording.
    pub fn trimExcess(self: *CmdPoolRing, dev: *const device_mod.Device) void {
        if (self.entries.items.len <= 1) return;
        for (self.entries.items[1..]) |entry| {
            if (entry.cb != null and self.pool != .null_handle) {
                var cb = entry.cb;
                dev.disp.vkFreeCommandBuffers(dev.handle, self.pool, 1, @ptrCast(&cb));
            }
            if (entry.fence != .null_handle) {
                dev.disp.vkDestroyFence(dev.handle, entry.fence, null);
            }
        }
        self.entries.shrinkRetainingCapacity(1);
        self.cmd_used = @min(self.cmd_used, self.entries.items.len);
    }

    pub fn markAllCompleted(self: *CmdPoolRing) void {
        for (self.entries.items) |*entry| {
            entry.submitted = false;
            entry.submission_serial = 0;
        }
    }

    pub fn hasInFlight(self: *const CmdPoolRing) bool {
        return self.inFlightCount() > 0;
    }

    pub fn inFlightCount(self: *const CmdPoolRing) usize {
        var count: usize = 0;
        for (self.entries.items) |entry| {
            if (entry.submitted) count += 1;
        }
        return count;
    }

    pub fn anyFenceNotReady(self: *const CmdPoolRing, dev: *const device_mod.Device) bool {
        for (self.entries.items) |entry| {
            if (entry.submitted and dev.disp.vkGetFenceStatus(dev.handle, entry.fence) == .not_ready) {
                return true;
            }
        }
        return false;
    }

    pub fn minInFlightSerial(self: *const CmdPoolRing) ?u64 {
        var min_serial: ?u64 = null;
        for (self.entries.items) |entry| {
            if (entry.submitted and entry.submission_serial != 0) {
                min_serial = if (min_serial) |cur| @min(cur, entry.submission_serial) else entry.submission_serial;
            }
        }
        return min_serial;
    }

    pub fn deinit(self: *CmdPoolRing, gpa: Allocator, dev: *const device_mod.Device) void {
        for (self.entries.items) |entry| {
            if (entry.fence != .null_handle) {
                dev.disp.vkDestroyFence(dev.handle, entry.fence, null);
            }
        }
        self.entries.deinit(gpa);
        if (self.pool != .null_handle) {
            dev.disp.vkDestroyCommandPool(dev.handle, self.pool, null);
            self.pool = .null_handle;
        }
        self.cmd_used = 0;
    }
};
