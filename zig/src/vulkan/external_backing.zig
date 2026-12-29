//! The state an imported external (DMA-BUF) buffer has once, however many image handles show it.
//!
//! An RGBA buffer is one image handle over one `ExternalBacking`. An NV12 buffer is two, its Y
//! plane and its CbCr plane, over one backing that both count in `plane_refs`: its queue family
//! ownership, its layout, the producer's fences and its release token belong to the buffer, not
//! to a plane, so that drawing with both planes bound acquires, waits and releases once.
//!
//! `Tracker` is what a backend keeps of them: which backings the open command buffer uses, which
//! of the producer's fences its submission waits for, and which backings wait for the GPU before
//! they are destroyed. It records no Vulkan command itself: barriers go through an `emitter` and
//! destruction through a `destroyer`, so that it runs in tests without a device.
//!
//! Depends on `vk.zig` and `std` alone.

const std = @import("std");
const vk = @import("vk.zig");
const Allocator = std.mem.Allocator;

/// The VkImages, and the image handles, one backing has at most: the two planes of NV12.
pub const max_planes: usize = 2;

pub const OwnershipTransfer = enum { acquire, release };

pub const ExternalBacking = struct {
    /// One image, of one plane or of both, or one image per plane.
    images: [max_planes]vk.Image = @splat(.null_handle),
    image_count: u8 = 0,
    /// The dedicated memory of each of `images`.
    memories: [max_planes]vk.DeviceMemory = @splat(.null_handle),
    mem_count: u8 = 0,
    /// The view of each plane, which the image handle of that plane samples.
    views: [max_planes]vk.ImageView = @splat(.null_handle),
    view_count: u8 = 0,
    /// The producer's fences, as semaphores that the first submission using the backing waits
    /// for. They stay here until that submission is made: `Tracker.submitted` takes them.
    acquire_semaphores: [max_planes]vk.Semaphore = @splat(.null_handle),
    acquire_sem_count: u8 = 0,
    /// Told to the caller once, after the GPU is done with the backing; 0 for none.
    release_token: u64 = 0,
    /// Image handles that still show the backing: 1 for RGBA, 2 for NV12, 0 once it is retired.
    plane_refs: u8 = 0,
    /// The graphics queue family owns `images`, in `layout`. It does so within a command buffer
    /// only: between command buffers VK_QUEUE_FAMILY_FOREIGN_EXT owns them, in GENERAL.
    in_graphics_queue: bool = false,
    /// The open command buffer uses the backing: it is in `Tracker.pending_ext_releases`.
    used_in_active_cb: bool = false,
    /// The backing is in `Tracker.pending_ext_waits`.
    wait_queued: bool = false,
    /// No image handle shows the backing: it is in `Tracker.retired`.
    retired: bool = false,
    layout: vk.ImageLayout = .general,
    /// The last submission that used the backing.
    last_used_serial: u64 = 0,

    pub fn imageSlice(self: *const ExternalBacking) []const vk.Image {
        return self.images[0..self.image_count];
    }

    pub fn acquireSemaphores(self: *const ExternalBacking) []const vk.Semaphore {
        return self.acquire_semaphores[0..self.acquire_sem_count];
    }

    /// Whether the open command buffer can read the backing in `layout` as it is.
    pub fn readableIn(self: *const ExternalBacking, layout: vk.ImageLayout) bool {
        return self.used_in_active_cb and self.in_graphics_queue and self.layout == layout;
    }
};

pub const Tracker = struct {
    /// Backings the open command buffer uses, each once: those it acquired from
    /// VK_QUEUE_FAMILY_FOREIGN_EXT and hands back before it is submitted.
    pending_ext_releases: std.ArrayList(*ExternalBacking) = .empty,
    /// Those of them whose `acquire_semaphores` the submission of that command buffer waits for,
    /// each once.
    pending_ext_waits: std.ArrayList(*ExternalBacking) = .empty,
    /// Backings no image handle shows, until the GPU is done with them. Room for every live
    /// backing is kept here, so that retiring one never allocates.
    retired: std.ArrayList(*ExternalBacking) = .empty,
    /// Backings with an image handle.
    live: usize = 0,

    pub fn deinit(self: *Tracker, gpa: Allocator) void {
        self.pending_ext_releases.deinit(gpa);
        self.pending_ext_waits.deinit(gpa);
        self.retired.deinit(gpa);
        self.* = .{};
    }

    /// Whether the open command buffer acquires a backing, and so releases it as well.
    pub fn acquiresForeign(self: *const Tracker) bool {
        return self.pending_ext_releases.items.len > 0;
    }

    /// Makes room for `n` calls of `use`.
    pub fn reserveUses(self: *Tracker, gpa: Allocator, n: usize) error{OutOfMemory}!void {
        try self.pending_ext_releases.ensureUnusedCapacity(gpa, n);
        try self.pending_ext_waits.ensureUnusedCapacity(gpa, n);
    }

    /// Makes the backing readable in `layout` by the command buffer `emitter` records to. Its
    /// first use in a command buffer acquires all its images from the foreign queue family, by
    /// one call of `emitter.ownership`, and queues its fences; later uses, by whichever plane,
    /// do nothing unless the layout changes. The caller has reserved the use.
    pub fn use(self: *Tracker, b: *ExternalBacking, layout: vk.ImageLayout, emitter: anytype) void {
        std.debug.assert(!b.retired);
        if (!b.used_in_active_cb) {
            b.used_in_active_cb = true;
            self.pending_ext_releases.appendAssumeCapacity(b);
        }
        if (!b.in_graphics_queue) {
            emitter.ownership(b.imageSlice(), layout, OwnershipTransfer.acquire);
            b.in_graphics_queue = true;
        } else if (b.layout != layout) {
            emitter.transition(b.imageSlice(), b.layout, layout);
        }
        b.layout = layout;
        if (b.acquire_sem_count > 0 and !b.wait_queued) {
            b.wait_queued = true;
            self.pending_ext_waits.appendAssumeCapacity(b);
        }
    }

    /// Records the release of every backing the command buffer acquired, back to the foreign
    /// queue family in GENERAL: once per backing, and also for one retired meanwhile, whose
    /// images outlive the command buffer. Called before the command buffer is ended.
    pub fn recordReleases(self: *Tracker, emitter: anytype) void {
        for (self.pending_ext_releases.items) |b| {
            if (!b.in_graphics_queue) continue;
            emitter.ownership(b.imageSlice(), b.layout, OwnershipTransfer.release);
            b.layout = .general;
            b.in_graphics_queue = false;
        }
    }

    /// How many semaphores the submission of the open command buffer waits for.
    pub fn waitSemaphoreCount(self: *const Tracker) usize {
        var n: usize = 0;
        for (self.pending_ext_waits.items) |b| n += b.acquire_sem_count;
        return n;
    }

    /// The command buffer was submitted, as `serial`. The semaphores it waits for are consumed:
    /// they go to `spent`, which has room for `waitSemaphoreCount` of them, to be destroyed once
    /// the submission is done, and their backings wait for nothing any more.
    pub fn submitted(self: *Tracker, serial: u64, spent: *std.ArrayList(vk.Semaphore)) void {
        for (self.pending_ext_waits.items) |b| {
            spent.appendSliceAssumeCapacity(b.acquireSemaphores());
            b.acquire_semaphores = @splat(.null_handle);
            b.acquire_sem_count = 0;
            b.wait_queued = false;
        }
        self.pending_ext_waits.clearRetainingCapacity();
        for (self.pending_ext_releases.items) |b| {
            std.debug.assert(!b.in_graphics_queue);
            b.last_used_serial = serial;
            b.used_in_active_cb = false;
        }
        self.pending_ext_releases.clearRetainingCapacity();
    }

    /// The command buffer was discarded. It acquired nothing, so every backing it used is where
    /// it was: owned by the foreign queue family in GENERAL, its fences not waited for and still
    /// its own, for the next command buffer that uses it.
    pub fn aborted(self: *Tracker) void {
        for (self.pending_ext_waits.items) |b| b.wait_queued = false;
        self.pending_ext_waits.clearRetainingCapacity();
        for (self.pending_ext_releases.items) |b| {
            b.used_in_active_cb = false;
            b.in_graphics_queue = false;
            b.layout = .general;
        }
        self.pending_ext_releases.clearRetainingCapacity();
    }

    /// Makes room to retire one more backing than are live. Called before a backing is adopted.
    pub fn reserveBacking(self: *Tracker, gpa: Allocator) error{OutOfMemory}!void {
        try self.retired.ensureUnusedCapacity(gpa, self.live + 1);
    }

    /// Takes a backing whose `plane_refs` image handles are registered. `reserveBacking` was
    /// called since the last backing was adopted.
    pub fn adopt(self: *Tracker, b: *ExternalBacking) void {
        std.debug.assert(b.plane_refs > 0 and !b.retired);
        std.debug.assert(self.retired.capacity - self.retired.items.len > self.live);
        self.live += 1;
    }

    /// One image handle of the backing was disposed of. With the last one the backing is
    /// retired, which is reported: nothing can use it any more, and `reclaim` destroys it once
    /// the GPU is done with it. Never allocates.
    pub fn dropPlane(self: *Tracker, b: *ExternalBacking) bool {
        std.debug.assert(b.plane_refs > 0 and !b.retired);
        b.plane_refs -= 1;
        if (b.plane_refs > 0) return false;
        b.retired = true;
        self.live -= 1;
        self.retired.appendAssumeCapacity(b);
        return true;
    }

    /// Whether the GPU is done with a retired backing: no open command buffer uses it and the
    /// last submission that did is complete.
    fn reclaimable(b: *const ExternalBacking, completed_serial: u64) bool {
        return !b.used_in_active_cb and b.last_used_serial <= completed_serial;
    }

    /// Hands every retired backing the GPU is done with to `destroyer.destroyBacking`, once.
    pub fn reclaim(self: *Tracker, completed_serial: u64, destroyer: anytype) void {
        var i: usize = 0;
        while (i < self.retired.items.len) {
            const b = self.retired.items[i];
            if (reclaimable(b, completed_serial)) {
                _ = self.retired.swapRemove(i);
                destroyer.destroyBacking(b);
            } else {
                i += 1;
            }
        }
    }

    /// Hands every retired backing to `destroyer.destroyBacking`, whatever uses it. For a device
    /// that is idle and is being torn down: the command buffer that used them is gone.
    pub fn drain(self: *Tracker, destroyer: anytype) void {
        self.pending_ext_waits.clearRetainingCapacity();
        self.pending_ext_releases.clearRetainingCapacity();
        for (self.retired.items) |b| destroyer.destroyBacking(b);
        self.retired.clearRetainingCapacity();
    }
};
