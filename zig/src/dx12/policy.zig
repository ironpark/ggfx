//! Platform-independent policy helpers and state machines for the D3D12 backend.
//!
//! Contains no WinAPI / COM vtable types (`callconv(.winapi)`), so every helper and
//! regression test in this module compiles and executes on every host (including macOS arm64)
//! via `zig build test` (`dx12/ring_space.zig` -> `native_tests.zig`).
const std = @import("std");
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");

const Error = errors.Error;

/// Number of `ID3D12CommandAllocator` instances rotated across submissions so
/// intermediate-only workloads never grow a single allocator without bound while
/// the GPU lags a few submissions behind the CPU.
pub const cmd_allocator_count: usize = 4;

/// Maximum consecutive submissions appended to one command allocator without a reset
/// before the intermediate backstop forces a queue drain (only triggered when every
/// allocator in the pool is simultaneously in flight).
pub const max_submits_per_allocator: u32 = 16;

/// Deferred image + shader disposal threshold for the intermediate-only queue-idle backstop.
pub const deferred_backstop_threshold: usize = 64;

/// Pure state machine tracking `cmd_allocator_count` command allocators against the
/// monotonic GPU completion serial timeline (`B1`).
pub const CmdAllocatorPoolState = struct {
    pub const Entry = struct {
        last_serial: u64 = 0,
        used_since_reset: bool = false,
        submits_since_reset: u32 = 0,

        pub inline fn isIdle(self: Entry, completed_serial: u64) bool {
            return !self.used_since_reset or self.last_serial <= completed_serial;
        }
    };

    pub const Selection = struct {
        index: usize,
        needs_reset: bool,
    };

    entries: [cmd_allocator_count]Entry = @splat(.{}),
    active: usize = 0,

    /// Selects an allocator for opening the command list.
    /// - Reuses the active allocator if it is unused or already GPU-complete (resetting it).
    /// - Otherwise rotates to any idle allocator in the pool (preferring an already-reset one).
    /// - If every allocator is still in flight, appends to the active allocator without blocking.
    pub fn selectForOpen(self: *CmdAllocatorPoolState, completed_serial: u64) Selection {
        const cur = self.active;
        if (!self.entries[cur].used_since_reset) {
            return .{ .index = cur, .needs_reset = false };
        }
        if (self.entries[cur].last_serial <= completed_serial) {
            return .{ .index = cur, .needs_reset = true };
        }

        // First look for an already-reset allocator (zero Reset() cost).
        for (self.entries, 0..) |entry, idx| {
            if (!entry.used_since_reset) {
                self.active = idx;
                return .{ .index = idx, .needs_reset = false };
            }
        }
        // Next look for any GPU-complete allocator we can reset and switch to.
        for (self.entries, 0..) |entry, idx| {
            if (entry.last_serial <= completed_serial) {
                self.active = idx;
                return .{ .index = idx, .needs_reset = true };
            }
        }
        // All allocators are in flight; keep recording on the active allocator for now.
        return .{ .index = cur, .needs_reset = false };
    }

    /// Marks `index` as freshly reset (after `ID3D12CommandAllocator::Reset` succeeds).
    pub fn markReset(self: *CmdAllocatorPoolState, index: usize) void {
        self.entries[index].used_since_reset = false;
        self.entries[index].submits_since_reset = 0;
    }

    /// Marks `index` as containing recorded commands (after `ID3D12GraphicsCommandList::Reset` succeeds).
    pub fn markOpened(self: *CmdAllocatorPoolState, index: usize) void {
        self.entries[index].used_since_reset = true;
    }

    /// Stamps the active allocator with the submission `serial` after `ExecuteCommandLists` + `Signal`.
    pub fn onSubmitted(self: *CmdAllocatorPoolState, serial: u64) void {
        self.entries[self.active].last_serial = serial;
        self.entries[self.active].submits_since_reset +|= 1;
    }

    /// True when no allocator is currently idle and the active allocator has accumulated
    /// `max_submits_per_allocator` submissions without a reset.
    pub fn allBusyAndOverLimit(self: *const CmdAllocatorPoolState, completed_serial: u64) bool {
        for (self.entries) |entry| {
            if (entry.isIdle(completed_serial)) return false;
        }
        return self.entries[self.active].submits_since_reset >= max_submits_per_allocator;
    }
};

/// Serial-fenced lifetime stamp for deferred image and shader disposals (`B1`).
pub const DeferredStamp = struct {
    serial: u64 = 0,
    awaiting_submit: bool = false,

    pub fn isReclaimable(self: DeferredStamp, completed_serial: u64) bool {
        return !self.awaiting_submit and self.serial <= completed_serial;
    }

    pub fn onSubmitted(self: *DeferredStamp, serial: u64) void {
        if (self.awaiting_submit) {
            self.serial = serial;
            self.awaiting_submit = false;
        }
    }

    pub fn onAborted(self: *DeferredStamp) void {
        self.awaiting_submit = false;
    }
};

/// Creates a `DeferredStamp` for a resource disposed at the current command-list state.
/// When a non-empty command list is open, the resource may be referenced by that uncommitted
/// list so `awaiting_submit` is set and will be stamped on submit (or cleared on abort/empty close).
pub fn stampDeferred(cmd_list_open: bool, cmd_list_has_work: bool, last_submitted_serial: u64) DeferredStamp {
    return .{
        .serial = last_submitted_serial,
        .awaiting_submit = cmd_list_open and cmd_list_has_work,
    };
}

/// Outcome of a single `IDXGISwapChain::Present` call (`B2`).
pub const PresentStatus = enum {
    visible,
    occluded,
};

/// Executes DXGI swapchain presentation with un-occlusion recovery (`B2`).
///
/// When `occluded.*` is true, probes visibility with `DXGI_PRESENT_TEST` first:
/// - If still occluded, returns `false` with `attach_ready.* = false` (no real flip occurred).
/// - If `DXGI_PRESENT_TEST` succeeds (`visible`), clears `occluded.*` and immediately issues the
///   real `Present(sync_interval, 0)` so the rendered recovery frame is actually presented and
///   `attach_ready.*` is updated from `attach_pending`.
pub fn executePresent(
    occluded: *bool,
    attach_pending: bool,
    attach_ready: *bool,
    wait_for_vsync: bool,
    driver: anytype,
) Error!bool {
    attach_ready.* = false;
    if (occluded.*) {
        const test_status: PresentStatus = try driver.presentTest();
        if (test_status == .occluded) {
            occluded.* = true;
            return false;
        }
        occluded.* = false;
    }

    const sync_interval: u32 = if (wait_for_vsync) 1 else 0;
    const status: PresentStatus = try driver.presentReal(sync_interval);
    attach_ready.* = attach_pending;
    if (status == .occluded) {
        occluded.* = true;
        return false;
    }
    occluded.* = false;
    return true;
}

/// Updates multi-window VSync `waited` tracking after a swapchain `present` completes (`B2`).
/// A window only consumes the per-frame VSync wait when it actually presented visibly with
/// `wait_for_vsync == true` (an occluded `Present` returns immediately without waiting).
pub inline fn nextVsyncWaited(waited: bool, visible: bool, wait_for_vsync: bool) bool {
    return waited or (visible and wait_for_vsync);
}

/// Validates `ShaderDesc.user_uniform_dwords` against `abi.max_user_uniform_dwords` and
/// returns the 16-byte-aligned HLSL constant buffer size in bytes without `u32` overflow (`B3`).
pub fn validateUserUniformDwords(dwords: u32) Error!u32 {
    if (dwords > abi.max_user_uniform_dwords) return error.InvalidArgument;
    const raw_bytes: u32 = dwords * 4;
    return if (raw_bytes == 0) 0 else ((raw_bytes + 15) & ~@as(u32, 15));
}

/// Validates that a draw call supplies the exact number of user uniform dwords declared by
/// the shader (`B3`), preventing GPU out-of-bounds reads or stale CBV tail data.
pub fn validateDrawUserUniformCount(got_dwords: usize, expected_dwords: u32) Error!void {
    if (got_dwords != expected_dwords) return error.InvalidArgument;
}

/// Reports whether a swapchain's back buffers are incompatible with a screen image of size
/// `img_w x img_h` (used by `rollbackNewImage` to invalidate resized swapchains, `B4`).
/// Plain HWND swapchains require exact dimensions; DirectComposition swapchains can reuse
/// buffers that are at least as large as the image.
pub inline fn swapChainIncompatibleWithSize(
    is_dcomp: bool,
    buf_w: u32,
    buf_h: u32,
    img_w: u32,
    img_h: u32,
) bool {
    if (!is_dcomp) {
        return buf_w != img_w or buf_h != img_h;
    }
    return img_w > buf_w or img_h > buf_h;
}

/// Reports whether at least one draw region has `index_count > 0` and a non-empty scissor
/// rectangle after clamping to `[0, dst_w] x [0, dst_h]` (`X3`, `B5`).
pub fn hasDrawableRegion(regions: []align(4) const abi.DrawRegion, dst_w: u32, dst_h: u32) bool {
    const max_w: i32 = @intCast(@min(dst_w, std.math.maxInt(i32)));
    const max_h: i32 = @intCast(@min(dst_h, std.math.maxInt(i32)));
    for (regions) |r| {
        if (r.index_count == 0) continue;
        const x0 = @max(r.rect.x0, 0);
        const y0 = @max(r.rect.y0, 0);
        const x1 = @min(r.rect.x1, max_w);
        const y1 = @min(r.rect.y1, max_h);
        if (x1 > x0 and y1 > y0) return true;
    }
    return false;
}

/// Validates `DeviceOptions.backend` for the Windows DX12 driver (`B6`).
pub fn validateRequestedBackend(backend_raw: u32) Error!void {
    const req_backend: abi.Backend = @fromBackingInt(backend_raw);
    if (req_backend != .auto and req_backend != .dx12) {
        return error.Unsupported;
    }
}

/// Validates and converts `DeviceOptions.dx_feature_level` (`u32`) into `D3D_FEATURE_LEVEL` (`i32`)
/// without trapping on values `>= 0x8000_0000` (`B6`).
pub fn resolveFeatureLevel(raw: u32) Error!i32 {
    if (raw == 0) return 0xb000; // D3D_FEATURE_LEVEL_11_0
    return std.math.cast(i32, raw) orelse return error.InvalidArgument;
}

/// Human-readable name for a `D3D12_AUTO_BREADCRUMB_OP` value (`B7`).
pub fn dredBreadcrumbOpName(op: i32) []const u8 {
    return switch (op) {
        3 => "DrawInstanced",
        4 => "DrawIndexedInstanced",
        6 => "Dispatch",
        7 => "CopyBufferRegion",
        8 => "CopyTextureRegion",
        9 => "CopyResource",
        12 => "ClearRenderTargetView",
        14 => "ClearDepthStencilView",
        15 => "ResourceBarrier",
        17 => "Present",
        else => "OtherOp",
    };
}

/// Walks the `pNext` linked list of DRED auto-breadcrumb nodes and returns the first incomplete
/// command history op (`completed < node.BreadcrumbCount`), or `null` if every node completed (`B7`).
pub fn findFaultingBreadcrumbOp(head: anytype) ?i32 {
    var cur = head;
    var visited: usize = 0;
    while (cur) |node| : (cur = node.pNext) {
        if (visited >= 1024) break;
        visited += 1;
        const completed = if (node.pLastBreadcrumbValue) |p| p.* else 0;
        if (node.pCommandHistory) |hist| {
            if (completed < node.BreadcrumbCount) {
                return hist[completed];
            }
        }
    }
    return null;
}

/// Number of SRV descriptors per shader-visible SRV table (`t0..t3`).
pub const srv_table_size: u32 = abi.max_src_images;
pub const SrvTableKey = [srv_table_size]usize;

/// Per-frame SRV descriptor table cache with 1-entry MRU and selective eviction (`O2`).
pub const FrameSrvCache = struct {
    used_tables: u32 = 0,
    last_srcs: SrvTableKey = @splat(0),
    last_gpu_ptr: u64 = 0,
    last_valid: bool = false,
    cache: std.AutoHashMapUnmanaged(SrvTableKey, u64) = .empty,

    pub fn deinit(self: *FrameSrvCache, gpa: std.mem.Allocator) void {
        self.cache.deinit(gpa);
    }

    pub fn reset(self: *FrameSrvCache) void {
        self.used_tables = 0;
        self.last_valid = false;
        self.last_srcs = @splat(0);
        self.last_gpu_ptr = 0;
        self.cache.clearRetainingCapacity();
    }

    pub fn contains(self: *const FrameSrvCache, keys: SrvTableKey) bool {
        if (self.last_valid and std.mem.eql(usize, &self.last_srcs, &keys)) return true;
        return self.cache.contains(keys);
    }

    pub fn lookupAndPromote(self: *FrameSrvCache, keys: SrvTableKey) ?u64 {
        if (self.last_valid and std.mem.eql(usize, &self.last_srcs, &keys)) {
            return self.last_gpu_ptr;
        }
        if (self.cache.get(keys)) |cached_gpu| {
            self.last_srcs = keys;
            self.last_gpu_ptr = cached_gpu;
            self.last_valid = true;
            return cached_gpu;
        }
        return null;
    }

    pub fn insert(self: *FrameSrvCache, gpa: std.mem.Allocator, keys: SrvTableKey, gpu_ptr: u64) void {
        self.cache.put(gpa, keys, gpu_ptr) catch {};
        self.last_srcs = keys;
        self.last_gpu_ptr = gpu_ptr;
        self.last_valid = true;
    }

    /// Removes only cached SRV table entries containing `cpu_ptr`, preserving all unrelated
    /// live texture tuples so disposing one image does not flush the entire frame SRV cache (`O2`).
    pub fn invalidateSrcHandle(self: *FrameSrvCache, cpu_ptr: usize) void {
        if (cpu_ptr == 0) return;
        if (self.last_valid and std.mem.indexOfScalar(usize, &self.last_srcs, cpu_ptr) != null) {
            self.last_valid = false;
        }
        if (self.cache.count() == 0) return;
        var it = self.cache.iterator();
        while (it.next()) |entry| {
            if (std.mem.indexOfScalar(usize, entry.key_ptr, cpu_ptr) != null) {
                self.cache.removeByPtr(entry.key_ptr);
            }
        }
    }
};

/// 64-bit packed PSO lookup key (`O3`).
/// All validated blend, depth, cull, and DXGI_FORMAT fields fit in 61 bits (3 bits padding),
/// enabling single-word `u64` equality and hashing without padding bytes.
pub const PsoKey = packed struct(u64) {
    rtv_format: i32 = 0,
    src_rgb: u4 = 0,
    src_a: u4 = 0,
    dst_rgb: u4 = 0,
    dst_a: u4 = 0,
    op_rgb: u3 = 0,
    op_a: u3 = 0,
    has_depth: bool = false,
    depth_func: u3 = 0,
    depth_write: bool = false,
    cull_mode: u2 = 0,
    _pad: u3 = 0,

    comptime {
        std.debug.assert(@bitSizeOf(PsoKey) == 64);
        std.debug.assert(@sizeOf(PsoKey) == 8);
    }

    pub inline fn asU64(self: PsoKey) u64 {
        return @bitCast(self);
    }

    pub inline fn eql(a: PsoKey, b: PsoKey) bool {
        return a.asU64() == b.asU64();
    }

    /// Validates `blend` and `render_state` before packing into narrow bitfields so out-of-range
    /// C-ABI bytes return `error.InvalidArgument` instead of truncating or trapping (`O3`).
    pub fn init(
        blend: abi.Blend,
        rtv_format: i32,
        has_depth: bool,
        render_state: abi.RenderState,
    ) Error!PsoKey {
        if (!blend.isValid()) return error.InvalidArgument;
        if (render_state.cull_mode > @backingInt(abi.CullMode.front)) return error.InvalidArgument;
        const eff_depth_func: u8 = if (has_depth) render_state.depth_func else @backingInt(abi.DepthFunc.none);
        if (eff_depth_func > @backingInt(abi.DepthFunc.always)) return error.InvalidArgument;
        const eff_depth_write: bool = has_depth and (render_state.depth_write != 0);
        return .{
            .rtv_format = rtv_format,
            .src_rgb = @intCast(blend.src_rgb),
            .src_a = @intCast(blend.src_a),
            .dst_rgb = @intCast(blend.dst_rgb),
            .dst_a = @intCast(blend.dst_a),
            .op_rgb = @intCast(blend.op_rgb),
            .op_a = @intCast(blend.op_a),
            .has_depth = has_depth,
            .depth_func = @intCast(eff_depth_func),
            .depth_write = eff_depth_write,
            .cull_mode = @intCast(render_state.cull_mode),
        };
    }

    /// Reports whether this key represents opaque BlendCopy (`src=ONE, dst=ZERO, op=ADD` for
    /// both RGB and alpha), where ROP blending can be disabled (`BlendEnable = 0`) bit-exactly
    /// on UNORM render targets (`O6`).
    pub inline fn isOpaqueBlendCopy(self: PsoKey) bool {
        return self.src_rgb == 1 and
            self.dst_rgb == 0 and
            self.op_rgb == 0 and
            self.src_a == 1 and
            self.dst_a == 0 and
            self.op_a == 0;
    }
};

/// 1-entry MRU PSO fast-path cache for skipping per-draw PSO hash-map lookups (`O3`).
pub const PsoMru = struct {
    shader_id: u32 = 0,
    key: PsoKey = .{},

    pub inline fn reset(self: *PsoMru) void {
        self.shader_id = 0;
    }

    pub inline fn matches(self: PsoMru, bound_pipeline: usize, shader_id: u32, key: PsoKey) bool {
        return bound_pipeline != 0 and self.shader_id == shader_id and self.key.eql(key);
    }

    pub inline fn update(self: *PsoMru, shader_id: u32, key: PsoKey) void {
        self.shader_id = shader_id;
        self.key = key;
    }
};

const testing = std.testing;

test "B1: CmdAllocatorPoolState rotates and resets allocators during continuous intermediate submits" {
    var pool = CmdAllocatorPoolState{};
    var resets: usize = 0;
    var max_submits_seen: u32 = 0;

    // Simulate 10,000 continuous .intermediate submits with the GPU lagging 2 submits behind.
    var serial: u64 = 1;
    while (serial <= 10_000) : (serial += 1) {
        const completed = serial -| 3; // 2 submits in flight
        const sel = pool.selectForOpen(completed);
        if (sel.needs_reset) {
            pool.markReset(sel.index);
            resets += 1;
        }
        pool.markOpened(sel.index);
        pool.onSubmitted(serial);
        max_submits_seen = @max(max_submits_seen, pool.entries[sel.index].submits_since_reset);
        try testing.expect(!pool.allBusyAndOverLimit(completed));
    }
    // Every allocator rotates cleanly with at most 1 submit before being reset and reused.
    try testing.expectEqual(@as(u32, 1), max_submits_seen);
    try testing.expect(resets >= 9_990);
}

test "B1: CmdAllocatorPoolState resets immediately after queue idle and triggers backstop when all busy" {
    var pool = CmdAllocatorPoolState{};

    // Submit 1 batch, then waitForQueueIdle (completed advances past last_serial).
    const s0 = pool.selectForOpen(0);
    try testing.expectEqual(@as(usize, 0), s0.index);
    try testing.expect(!s0.needs_reset);
    pool.markOpened(s0.index);
    pool.onSubmitted(1);

    // Queue idle completed serial 2 >= 1 -> same allocator is immediately reset on next open.
    const s1 = pool.selectForOpen(2);
    try testing.expectEqual(@as(usize, 0), s1.index);
    try testing.expect(s1.needs_reset);
    pool.markReset(s1.index);
    pool.markOpened(s1.index);
    pool.onSubmitted(3);

    // Now freeze GPU progress (completed stays at 2) and hammer submits until backstop triggers.
    var serial: u64 = 4;
    while (!pool.allBusyAndOverLimit(2)) : (serial += 1) {
        const sel = pool.selectForOpen(2);
        try testing.expect(!sel.needs_reset);
        pool.markOpened(sel.index);
        pool.onSubmitted(serial);
        try testing.expect(serial < 100); // must trigger well before 100
    }
    try testing.expect(pool.allBusyAndOverLimit(2));

    // Once backstop drains the queue (completed = serial), pool is no longer over limit and resets cleanly.
    try testing.expect(!pool.allBusyAndOverLimit(serial));
    const after_drain = pool.selectForOpen(serial);
    try testing.expect(after_drain.needs_reset);
}

test "B1: DeferredStamp tracks open-CL, closed-CL, empty-CL, and aborted disposals accurately" {
    // Disposed while CL is closed after serial 5 -> reclaimable as soon as completed >= 5.
    var s_closed = stampDeferred(false, false, 5);
    try testing.expect(!s_closed.isReclaimable(4));
    try testing.expect(s_closed.isReclaimable(5));

    // Disposed while CL is open with work -> NOT reclaimable even if completed == 5, until submitted as serial 6.
    var s_open = stampDeferred(true, true, 5);
    try testing.expect(!s_open.isReclaimable(5));
    try testing.expect(!s_open.isReclaimable(100));
    s_open.onSubmitted(6);
    try testing.expect(!s_open.isReclaimable(5));
    try testing.expect(s_open.isReclaimable(6));

    // Disposed while CL was open with work, then batch aborted -> falls back to last_submitted_serial (5).
    var s_abort = stampDeferred(true, true, 5);
    try testing.expect(!s_abort.isReclaimable(5));
    s_abort.onAborted();
    try testing.expect(!s_abort.isReclaimable(4));
    try testing.expect(s_abort.isReclaimable(5));

    // Disposed while CL was open WITHOUT work (empty close never increments serial) -> stamped at serial 5 immediately.
    const s_empty = stampDeferred(true, false, 5);
    try testing.expect(s_empty.isReclaimable(5));
}

test "B2: executePresent issues real Present after DXGI_PRESENT_TEST un-occlusion and preserves attach_ready" {
    const FakeDriver = struct {
        test_res: Error!PresentStatus = .visible,
        real_res: Error!PresentStatus = .visible,
        test_calls: u32 = 0,
        real_calls: u32 = 0,
        last_sync_interval: u32 = 99,

        pub fn presentTest(self: *@This()) Error!PresentStatus {
            self.test_calls += 1;
            return self.test_res;
        }

        pub fn presentReal(self: *@This(), sync_interval: u32) Error!PresentStatus {
            self.real_calls += 1;
            self.last_sync_interval = sync_interval;
            return self.real_res;
        }
    };

    // 1. Staying occluded: runs ONLY DXGI_PRESENT_TEST, does not flip, keeps attach_ready false.
    {
        var drv = FakeDriver{ .test_res = .occluded, .real_res = .visible };
        var occluded = true;
        var attach_ready = true;
        const visible = try executePresent(&occluded, true, &attach_ready, true, &drv);
        try testing.expect(!visible);
        try testing.expect(occluded);
        try testing.expect(!attach_ready);
        try testing.expectEqual(@as(u32, 1), drv.test_calls);
        try testing.expectEqual(@as(u32, 0), drv.real_calls);
    }

    // 2. Un-occlusion recovery: DXGI_PRESENT_TEST returns visible -> MUST immediately issue real Present
    //    with sync_interval=1 and mark attach_ready=true so the recovery frame is not swallowed!
    {
        var drv = FakeDriver{ .test_res = .visible, .real_res = .visible };
        var occluded = true;
        var attach_ready = false;
        const visible = try executePresent(&occluded, true, &attach_ready, true, &drv);
        try testing.expect(visible);
        try testing.expect(!occluded);
        try testing.expect(attach_ready);
        try testing.expectEqual(@as(u32, 1), drv.test_calls);
        try testing.expectEqual(@as(u32, 1), drv.real_calls);
        try testing.expectEqual(@as(u32, 1), drv.last_sync_interval);
    }

    // 3. Un-occlusion race: DXGI_PRESENT_TEST returns visible, real Present re-occludes.
    {
        var drv = FakeDriver{ .test_res = .visible, .real_res = .occluded };
        var occluded = true;
        var attach_ready = false;
        const visible = try executePresent(&occluded, true, &attach_ready, false, &drv);
        try testing.expect(!visible);
        try testing.expect(occluded);
        try testing.expect(attach_ready); // real Present ran and put a frame into the swapchain
        try testing.expectEqual(@as(u32, 1), drv.test_calls);
        try testing.expectEqual(@as(u32, 1), drv.real_calls);
        try testing.expectEqual(@as(u32, 0), drv.last_sync_interval);
    }

    // 4. Error on real Present after test passes propagates error and leaves attach_ready false.
    {
        var drv = FakeDriver{ .test_res = .visible, .real_res = error.DeviceLost };
        var occluded = true;
        var attach_ready = false;
        try testing.expectError(error.DeviceLost, executePresent(&occluded, true, &attach_ready, true, &drv));
        try testing.expect(!attach_ready);
        try testing.expectEqual(@as(u32, 1), drv.test_calls);
        try testing.expectEqual(@as(u32, 1), drv.real_calls);
    }
}

test "B2: nextVsyncWaited tracks multi-window VSync based on actual visibility" {
    // Window 0 was not occluded, transitions to occluded -> did NOT wait for VSync, so Window 1 MUST wait.
    var waited = false;
    waited = nextVsyncWaited(waited, false, true);
    try testing.expect(!waited);

    // Window 1 presents visibly with wait_for_vsync=true -> now waited becomes true.
    waited = nextVsyncWaited(waited, true, true);
    try testing.expect(waited);

    // Window 0 un-occludes and presents visibly with wait_for_vsync=true -> waited becomes true so Window 1 uses sync_interval=0.
    waited = false;
    waited = nextVsyncWaited(waited, true, true);
    try testing.expect(waited);

    // Sync-present window (wait_for_vsync=false) presenting visibly must NOT mark waited=true.
    waited = false;
    waited = nextVsyncWaited(waited, true, false);
    try testing.expect(!waited);
}

test "B3: user_uniform_dwords bounds check prevents u32 overflow and enforces exact count" {
    try testing.expectEqual(@as(u32, 0), try validateUserUniformDwords(0));
    try testing.expectEqual(@as(u32, 16), try validateUserUniformDwords(1));
    try testing.expectEqual(@as(u32, 16), try validateUserUniformDwords(4));
    try testing.expectEqual(@as(u32, 32), try validateUserUniformDwords(5));
    try testing.expectEqual(@as(u32, 65536), try validateUserUniformDwords(abi.max_user_uniform_dwords));

    // Overflowing values previously wrapped or trapped at +15 / alignForward(256).
    try testing.expectError(error.InvalidArgument, validateUserUniformDwords(abi.max_user_uniform_dwords + 1));
    try testing.expectError(error.InvalidArgument, validateUserUniformDwords(0x3FFF_FFC1));
    try testing.expectError(error.InvalidArgument, validateUserUniformDwords(0x3FFF_FFFD));
    try testing.expectError(error.InvalidArgument, validateUserUniformDwords(0x3FFF_FFFF));
    try testing.expectError(error.InvalidArgument, validateUserUniformDwords(std.math.maxInt(u32)));

    // Exact draw count enforcement.
    try validateDrawUserUniformCount(0, 0);
    try validateDrawUserUniformCount(16, 16);
    try testing.expectError(error.InvalidArgument, validateDrawUserUniformCount(0, 16));
    try testing.expectError(error.InvalidArgument, validateDrawUserUniformCount(8, 16));
    try testing.expectError(error.InvalidArgument, validateDrawUserUniformCount(20, 16));
    try testing.expectError(error.InvalidArgument, validateDrawUserUniformCount(4, 0));
}

test "B4: swapChainIncompatibleWithSize detects mismatched HWND and undersized DComp buffers" {
    // Plain HWND swapchain requires exact size match.
    try testing.expect(!swapChainIncompatibleWithSize(false, 800, 600, 800, 600));
    try testing.expect(swapChainIncompatibleWithSize(false, 1280, 720, 800, 600));
    try testing.expect(swapChainIncompatibleWithSize(false, 640, 480, 800, 600));
    try testing.expect(swapChainIncompatibleWithSize(false, 800, 601, 800, 600));

    // DirectComposition swapchain can serve smaller or equal images, but not larger ones.
    try testing.expect(!swapChainIncompatibleWithSize(true, 1024, 1024, 800, 600));
    try testing.expect(!swapChainIncompatibleWithSize(true, 800, 600, 800, 600));
    try testing.expect(swapChainIncompatibleWithSize(true, 640, 1024, 800, 600));
    try testing.expect(swapChainIncompatibleWithSize(true, 1024, 480, 800, 600));
}

test "X3 and B5: hasDrawableRegion skips empty, zero-index_count, and fully clipped regions" {
    // Empty region list.
    try testing.expect(!hasDrawableRegion(&.{}, 320, 240));

    // Zero index_count with valid scissor -> not drawable (X3).
    const zero_idx = [_]abi.DrawRegion{
        .{ .rect = .{ .x0 = 0, .y0 = 0, .x1 = 100, .y1 = 100 }, .index_count = 0, .reserved = 0 },
        .{ .rect = .{ .x0 = 10, .y0 = 10, .x1 = 50, .y1 = 50 }, .index_count = 0, .reserved = 0 },
    };
    try testing.expect(!hasDrawableRegion(&zero_idx, 320, 240));

    // Non-zero index_count, but all scissors clipped outside dst or inverted/empty -> not drawable (B5).
    const all_clipped = [_]abi.DrawRegion{
        .{ .rect = .{ .x0 = -100, .y0 = -100, .x1 = 0, .y1 = 50 }, .index_count = 6, .reserved = 0 },
        .{ .rect = .{ .x0 = 320, .y0 = 0, .x1 = 400, .y1 = 240 }, .index_count = 6, .reserved = 0 },
        .{ .rect = .{ .x0 = 50, .y0 = 50, .x1 = 50, .y1 = 100 }, .index_count = 6, .reserved = 0 },
        .{ .rect = .{ .x0 = 100, .y0 = 100, .x1 = 50, .y1 = 50 }, .index_count = 6, .reserved = 0 },
    };
    try testing.expect(!hasDrawableRegion(&all_clipped, 320, 240));

    // Partially overlapping region with index_count > 0 -> drawable.
    const partial = [_]abi.DrawRegion{
        .{ .rect = .{ .x0 = 320, .y0 = 0, .x1 = 400, .y1 = 240 }, .index_count = 6, .reserved = 0 },
        .{ .rect = .{ .x0 = -10, .y0 = -10, .x1 = 1, .y1 = 1 }, .index_count = 3, .reserved = 0 },
    };
    try testing.expect(hasDrawableRegion(&partial, 320, 240));
}

test "B6: validateRequestedBackend and resolveFeatureLevel reject invalid selections without trapping" {
    try validateRequestedBackend(@backingInt(abi.Backend.auto));
    try validateRequestedBackend(@backingInt(abi.Backend.dx12));
    try testing.expectError(error.Unsupported, validateRequestedBackend(@backingInt(abi.Backend.vulkan)));
    try testing.expectError(error.Unsupported, validateRequestedBackend(@backingInt(abi.Backend.metal)));
    try testing.expectError(error.Unsupported, validateRequestedBackend(@backingInt(abi.Backend.null)));
    try testing.expectError(error.Unsupported, validateRequestedBackend(999));

    try testing.expectEqual(@as(i32, 0xb000), try resolveFeatureLevel(0));
    try testing.expectEqual(@as(i32, 0xb100), try resolveFeatureLevel(0xb100));
    try testing.expectEqual(@as(i32, 0xc100), try resolveFeatureLevel(0xc100));
    try testing.expectError(error.InvalidArgument, resolveFeatureLevel(0x8000_0000));
    try testing.expectError(error.InvalidArgument, resolveFeatureLevel(0xFFFF_FFFF));
}

test "B7: findFaultingBreadcrumbOp walks pNext past completed head nodes" {
    const FakeNode = struct {
        BreadcrumbCount: u32,
        pLastBreadcrumbValue: ?*const u32,
        pCommandHistory: ?[*]const i32,
        pNext: ?*const @This(),
    };

    const ops0 = [_]i32{ 15, 4 };
    const ops1 = [_]i32{ 15, 8, 4 };
    const done0: u32 = 2; // completed == BreadcrumbCount (finished CL)
    const done1: u32 = 1; // faulted on ops1[1] == 8 (CopyTextureRegion)

    const node1 = FakeNode{
        .BreadcrumbCount = ops1.len,
        .pLastBreadcrumbValue = &done1,
        .pCommandHistory = &ops1,
        .pNext = null,
    };
    const node0 = FakeNode{
        .BreadcrumbCount = ops0.len,
        .pLastBreadcrumbValue = &done0,
        .pCommandHistory = &ops0,
        .pNext = &node1,
    };

    const op = findFaultingBreadcrumbOp(@as(?*const FakeNode, &node0));
    try testing.expectEqual(@as(?i32, 8), op);
    try testing.expectEqualStrings("CopyTextureRegion", dredBreadcrumbOpName(op.?));

    // When all nodes completed, returns null.
    const done1_all: u32 = 3;
    const node1_done = FakeNode{
        .BreadcrumbCount = ops1.len,
        .pLastBreadcrumbValue = &done1_all,
        .pCommandHistory = &ops1,
        .pNext = null,
    };
    const node0_done = FakeNode{
        .BreadcrumbCount = ops0.len,
        .pLastBreadcrumbValue = &done0,
        .pCommandHistory = &ops0,
        .pNext = &node1_done,
    };
    try testing.expectEqual(@as(?i32, null), findFaultingBreadcrumbOp(@as(?*const FakeNode, &node0_done)));
    try testing.expectEqual(@as(?i32, null), findFaultingBreadcrumbOp(@as(?*const FakeNode, null)));
}

test "O2: FrameSrvCache.invalidateSrcHandle selectively evicts only matching keys" {
    const gpa = testing.allocator;
    var cache = FrameSrvCache{};
    defer cache.deinit(gpa);

    const k_a = SrvTableKey{ 0x100, 0x999, 0x999, 0x999 };
    const k_ab = SrvTableKey{ 0x200, 0x100, 0x999, 0x999 };
    const k_b = SrvTableKey{ 0x200, 0x999, 0x999, 0x999 };
    const k_cd = SrvTableKey{ 0x300, 0x400, 0x999, 0x999 };

    cache.insert(gpa, k_a, 0xA000);
    cache.insert(gpa, k_ab, 0xAB00);
    cache.insert(gpa, k_b, 0xB000);
    cache.insert(gpa, k_cd, 0xCD00); // last_srcs = k_cd
    try testing.expectEqual(@as(u32, 4), cache.cache.count());

    // Evicting 0x100 removes k_a and k_ab while preserving k_b, k_cd, and last_valid (k_cd).
    cache.invalidateSrcHandle(0x100);
    try testing.expectEqual(@as(u32, 2), cache.cache.count());
    try testing.expect(!cache.contains(k_a));
    try testing.expect(!cache.contains(k_ab));
    try testing.expect(cache.last_valid);
    try testing.expectEqual(@as(?u64, 0xB000), cache.lookupAndPromote(k_b));
    try testing.expectEqual(@as(?u64, 0xCD00), cache.lookupAndPromote(k_cd));

    // Evicting 0x400 removes k_cd and clears last_valid (since last_srcs was k_cd), keeping k_b.
    cache.invalidateSrcHandle(0x400);
    try testing.expectEqual(@as(u32, 1), cache.cache.count());
    try testing.expect(!cache.last_valid);
    try testing.expect(!cache.contains(k_cd));
    try testing.expectEqual(@as(?u64, 0xB000), cache.lookupAndPromote(k_b));
}

test "O3 and O6: packed PsoKey validates fields, detects opaque BlendCopy, and drives PsoMru" {
    const copy_blend = abi.Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 };
    const src_over = abi.Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 5, .dst_a = 5, .op_rgb = 0, .op_a = 0 };
    const sub_blend = abi.Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 1, .op_a = 0 };

    const k_copy = try PsoKey.init(copy_blend, 28, false, .{});
    const k_over = try PsoKey.init(src_over, 28, false, .{});
    const k_sub = try PsoKey.init(sub_blend, 28, false, .{});
    const k_depth = try PsoKey.init(copy_blend, 28, true, .{
        .depth_func = @backingInt(abi.DepthFunc.less),
        .depth_write = 1,
        .cull_mode = @backingInt(abi.CullMode.back),
    });

    try testing.expect(k_copy.isOpaqueBlendCopy());
    try testing.expect(!k_over.isOpaqueBlendCopy());
    try testing.expect(!k_sub.isOpaqueBlendCopy());
    try testing.expect(!k_copy.eql(k_over));
    try testing.expect(!k_copy.eql(k_depth));
    try testing.expectEqual(k_copy.asU64(), (try PsoKey.init(copy_blend, 28, false, .{
        .depth_func = @backingInt(abi.DepthFunc.less),
        .depth_write = 1,
    })).asU64());

    // Out-of-range blend/depth/cull values are rejected cleanly without truncation.
    var bad_blend = copy_blend;
    bad_blend.src_rgb = 16;
    try testing.expectError(error.InvalidArgument, PsoKey.init(bad_blend, 28, false, .{}));
    try testing.expectError(error.InvalidArgument, PsoKey.init(copy_blend, 28, true, .{ .depth_func = 99 }));
    try testing.expectError(error.InvalidArgument, PsoKey.init(copy_blend, 28, false, .{ .cull_mode = 99 }));

    // 1-entry MRU matches only when pipeline is bound and both shader_id and packed key match.
    var mru = PsoMru{};
    try testing.expect(!mru.matches(0x1234, 1, k_copy));
    mru.update(1, k_copy);
    try testing.expect(!mru.matches(0, 1, k_copy));
    try testing.expect(mru.matches(0x1234, 1, k_copy));
    try testing.expect(!mru.matches(0x1234, 2, k_copy));
    try testing.expect(!mru.matches(0x1234, 1, k_over));
    mru.reset();
    try testing.expect(!mru.matches(0x1234, 1, k_copy));
}

/// Converts tightly packed 4-byte-per-pixel readback data from an external D3D texture into
/// premultiplied RGBA8: swaps B and R for B8G8R8A8/B8G8R8X8 and forces alpha to 0xff when
/// `force_opaque` is set (leaving RGB unchanged).
pub fn fixupExternalReadback(px: []u8, swap_rb: bool, force_opaque: bool) void {
    if (!swap_rb and !force_opaque) return;
    var i: usize = 0;
    while (i + 4 <= px.len) : (i += 4) {
        if (swap_rb) std.mem.swap(u8, &px[i], &px[i + 2]);
        if (force_opaque) px[i + 3] = 0xff;
    }
}

/// Reports whether submitting a batch now would block waiting on the current frame slot in
/// `readySlot`. `fresh_completed == maxInt(u64)` indicates device removal, so it returns `false`
/// to let the caller observe `error.DeviceLost` instead of deferring forever.
pub inline fn submitWouldWaitOnSlot(slot_ready: bool, slot_submitted_serial: u64, fresh_completed: u64) bool {
    if (slot_ready) return false;
    if (fresh_completed == std.math.maxInt(u64)) return false;
    return slot_submitted_serial > fresh_completed;
}

/// Pure shader 4-component mapping encoder matching `D3D12_ENCODE_SHADER_4_COMPONENT_MAPPING`
/// in `d3d12.h`, placed here so every host (including macOS arm64) tests the bit encoding.
pub inline fn encodeShader4ComponentMapping(r: u32, g: u32, b: u32, a: u32) u32 {
    return (r & 0x7) | ((g & 0x7) << 3) | ((b & 0x7) << 6) | ((a & 0x7) << 9) | (1 << 12);
}

test "external D3D shader component mapping, submitWouldWaitOnSlot, and readback fixup" {
    // M1: opaque mapping forces alpha to 1.0 (component 5) -> 0x1A88, NOT default 0x1688.
    try testing.expectEqual(@as(u32, 0x1688), encodeShader4ComponentMapping(0, 1, 2, 3));
    try testing.expectEqual(@as(u32, 0x1000), encodeShader4ComponentMapping(0, 0, 0, 0));
    try testing.expectEqual(@as(u32, 0x1A88), encodeShader4ComponentMapping(0, 1, 2, 5));

    // M3/M5: submitWouldWait inspects current slot readiness against fresh completed value.
    try testing.expect(!submitWouldWaitOnSlot(true, 10, 0));
    try testing.expect(submitWouldWaitOnSlot(false, 10, 9));
    try testing.expect(!submitWouldWaitOnSlot(false, 10, 10));
    try testing.expect(!submitWouldWaitOnSlot(false, 10, 11));
    try testing.expect(!submitWouldWaitOnSlot(false, 10, std.math.maxInt(u64)));

    // Readback fixup: BGRA + opaque, BGRA non-opaque, RGBA + opaque, RGBA non-opaque.
    var bgra_opaque = [_]u8{ 17, 34, 51, 0, 1, 2, 3, 128 };
    fixupExternalReadback(&bgra_opaque, true, true);
    try testing.expectEqualSlices(u8, &[_]u8{ 51, 34, 17, 255, 3, 2, 1, 255 }, &bgra_opaque);

    var bgra_alpha = [_]u8{ 17, 34, 51, 99 };
    fixupExternalReadback(&bgra_alpha, true, false);
    try testing.expectEqualSlices(u8, &[_]u8{ 51, 34, 17, 99 }, &bgra_alpha);

    var rgba_opaque = [_]u8{ 51, 34, 17, 0 };
    fixupExternalReadback(&rgba_opaque, false, true);
    try testing.expectEqualSlices(u8, &[_]u8{ 51, 34, 17, 255 }, &rgba_opaque);

    var rgba_alpha = [_]u8{ 51, 34, 17, 42 };
    fixupExternalReadback(&rgba_alpha, false, false);
    try testing.expectEqualSlices(u8, &[_]u8{ 51, 34, 17, 42 }, &rgba_alpha);
}

// --- NV12 external textures ---
//
// What the backend needs to know of `ID3D12Device::CheckFeatureSupport`, and the bookkeeping of
// an external texture's backing, are here rather than with the COM types so that every host
// tests them.

/// `D3D12_FEATURE_FORMAT_SUPPORT` of the `D3D12_FEATURE` enumeration (d3d12.h), which starts
/// `D3D12_OPTIONS` (0), `ARCHITECTURE` (1), `FEATURE_LEVELS` (2), `FORMAT_SUPPORT` (3).
pub const d3d12_feature_format_support: i32 = 3;
/// `D3D12_FORMAT_SUPPORT1_TEXTURE2D`.
pub const format_support1_texture2d: u32 = 0x20;
/// `D3D12_FORMAT_SUPPORT1_SHADER_LOAD`.
pub const format_support1_shader_load: u32 = 0x100;

pub const dxgi_format_r8g8_unorm: i32 = 49;
pub const dxgi_format_r8_unorm: i32 = 61;
pub const dxgi_format_nv12: i32 = 103;

/// `D3D12_FEATURE_DATA_FORMAT_SUPPORT`: the caller sets `Format`, the device the two others.
pub const FormatSupportData = extern struct {
    Format: i32,
    Support1: u32 = 0,
    Support2: u32 = 0,
};

/// Whether a device can sample the two planes of a `DXGI_FORMAT_NV12` texture, from the
/// `Support1` bits of the format itself and of the formats its planes are viewed with: the Y
/// plane as `R8_UNORM` and the chroma plane as `R8G8_UNORM`.
pub fn nv12Supported(nv12_support1: u32, r8_support1: u32, r8g8_support1: u32) bool {
    return (nv12_support1 & format_support1_texture2d) != 0 and
        (r8_support1 & format_support1_shader_load) != 0 and
        (r8g8_support1 & format_support1_shader_load) != 0;
}

/// Asks `device` for the three formats `nv12Supported` needs. `device.formatSupport1(format)`
/// returns the `Support1` bits of a `DXGI_FORMAT`, and 0 for one the device does not know.
pub fn probeNV12Support(device: anytype) bool {
    return nv12Supported(
        device.formatSupport1(dxgi_format_nv12),
        device.formatSupport1(dxgi_format_r8_unorm),
        device.formatSupport1(dxgi_format_r8g8_unorm),
    );
}

/// How an external D3D texture of a `DXGI_FORMAT` is imported.
pub const ExternalFormatClass = enum {
    /// One plane of RGBA or BGRA, by either import.
    single_plane,
    /// The two planes of NV12, by the NV12 import alone: the single-plane import refuses it.
    nv12,
    unsupported,
};

pub fn classifyExternalFormat(dxgi_format: i32) ExternalFormatClass {
    return switch (dxgi_format) {
        28, 87, 88 => .single_plane, // R8G8B8A8_UNORM, B8G8R8A8_UNORM, B8G8R8X8_UNORM
        dxgi_format_nv12 => .nv12,
        else => .unsupported,
    };
}

/// A size an NV12 texture may have: even, as its chroma plane is half of each, and at least 2.
pub fn validNV12Size(width: u64, height: u64, max_size: u64) bool {
    return width >= 2 and height >= 2 and width <= max_size and height <= max_size and
        width % 2 == 0 and height % 2 == 0;
}

/// `D3D12_RESOURCE_STATES`.
pub const ResourceState = i32;

/// The backing of an external D3D texture: the resource, the state of all of its subresources,
/// the producer's fence and the token to retire.
///
/// An image of one plane is the only reference to its backing. The two planes of an NV12 texture
/// are two images over one backing, so that one barrier over all subresources transitions both,
/// the fence is waited for once, whichever plane is used first, and the resource is released and
/// the token retired once, after both are disposed and the GPU is done with them.
pub fn ExternalBacking(comptime Resource: type, comptime Fence: type) type {
    return struct {
        const Self = @This();

        resource: *Resource,
        /// The state of every subresource of `resource`.
        state: ResourceState = 0,
        wait_fence: ?*Fence = null,
        wait_value: u64 = 0,
        /// The fence is still to be waited for, before the first command list that uses the
        /// resource is executed.
        wait_pending: bool = false,
        release_token: u64 = 0,
        /// How many images of the backing are not released yet: 1, or 2 for NV12.
        plane_refs: u32 = 1,
        /// The open command list uses the resource: it is in `ExternalTracker.active`.
        used_in_cmd_list: bool = false,
        /// Some command list has used the resource, so that the GPU might still do.
        ever_used: bool = false,
        /// The last image is released: the resource and the token are to go, once.
        retired: bool = false,

        /// Releases one image of the backing. Reports whether it was the last, which is when the
        /// caller releases the resource and the fence and retires the token.
        pub fn releasePlane(self: *Self) bool {
            std.debug.assert(!self.retired and self.plane_refs > 0);
            self.plane_refs -= 1;
            if (self.plane_refs != 0) return false;
            self.retired = true;
            return true;
        }
    };
}

/// What the open command list does with external backings: which ones it uses, which fences it
/// must wait for before it is executed, and which states to restore if it is discarded.
///
/// All of it is by backing, never by image: the two planes of an NV12 texture bound to one draw
/// make one entry of each list.
pub fn ExternalTracker(comptime Backing: type) type {
    return struct {
        const Self = @This();

        pub const StateUndo = struct {
            backing: *Backing,
            old_state: ResourceState,
        };

        /// The backings the open command list uses, to be back in the common state when it closes.
        active: std.ArrayList(*Backing) = .empty,
        /// The backings whose fence the queue waits for before it executes the open command list.
        pending_waits: std.ArrayList(*Backing) = .empty,
        /// The states the open command list changed, oldest first.
        state_undo: std.ArrayList(StateUndo) = .empty,

        pub fn deinit(self: *Self, gpa: std.mem.Allocator) void {
            self.active.deinit(gpa);
            self.pending_waits.deinit(gpa);
            self.state_undo.deinit(gpa);
        }

        /// Makes room for `n` uses, each with a transition, so that they cannot fail.
        pub fn ensureUnusedCapacity(self: *Self, gpa: std.mem.Allocator, n: usize) std.mem.Allocator.Error!void {
            try self.active.ensureUnusedCapacity(gpa, n);
            try self.pending_waits.ensureUnusedCapacity(gpa, n);
            try self.state_undo.ensureUnusedCapacity(gpa, n);
        }

        /// Sets the state of `backing`. Returns the state it had if that is another one, for which
        /// the caller records one barrier over all subresources, and null if it is there already.
        pub fn transitionAssumeCapacity(self: *Self, backing: *Backing, new_state: ResourceState) ?ResourceState {
            const old = backing.state;
            if (old == new_state) return null;
            self.state_undo.appendAssumeCapacity(.{ .backing = backing, .old_state = old });
            backing.state = new_state;
            return old;
        }

        /// Notes that the open command list uses `backing`.
        pub fn noteUseAssumeCapacity(self: *Self, backing: *Backing) void {
            backing.ever_used = true;
            if (!backing.used_in_cmd_list) {
                backing.used_in_cmd_list = true;
                self.active.appendAssumeCapacity(backing);
            }
            if (backing.wait_fence != null and backing.wait_pending) {
                backing.wait_pending = false;
                self.pending_waits.appendAssumeCapacity(backing);
            }
        }

        /// Before the command list closes: has `sink.transition(resource, before, after)` record
        /// the barrier of each used backing that is not in `common`, which the producer expects.
        pub fn restoreToCommon(self: *Self, common: ResourceState, sink: anytype) void {
            for (self.active.items) |backing| {
                backing.used_in_cmd_list = false;
                if (backing.state != common) {
                    sink.transition(backing.resource, backing.state, common);
                    backing.state = common;
                }
            }
            self.active.clearRetainingCapacity();
        }

        /// Before the command list is executed: has `queue.wait(fence, value)` wait for each fence,
        /// once. A wait that fails loses the device, and the others are not tried.
        pub fn issueWaits(self: *Self, queue: anytype) !void {
            defer self.pending_waits.clearRetainingCapacity();
            for (self.pending_waits.items) |backing| {
                try queue.wait(backing.wait_fence.?, backing.wait_value);
            }
        }

        /// The command list was executed: its transitions are done.
        pub fn onSubmitted(self: *Self) void {
            self.state_undo.clearRetainingCapacity();
        }

        /// The command list was discarded, executed or not: the backings have the states they had
        /// before it, and the fences it did not wait for are still to be waited for.
        pub fn abort(self: *Self) void {
            for (self.pending_waits.items) |backing| backing.wait_pending = true;
            self.pending_waits.clearRetainingCapacity();
            for (self.active.items) |backing| backing.used_in_cmd_list = false;
            self.active.clearRetainingCapacity();
            var i: usize = self.state_undo.items.len;
            while (i > 0) {
                i -= 1;
                const u = self.state_undo.items[i];
                u.backing.state = u.old_state;
            }
            self.state_undo.clearRetainingCapacity();
        }

        /// `backing` is about to be destroyed: nothing refers to it any more.
        pub fn forget(self: *Self, backing: *Backing) void {
            removeAll(*Backing, &self.active, backing);
            removeAll(*Backing, &self.pending_waits, backing);
            var keep: usize = 0;
            for (self.state_undo.items) |u| {
                if (u.backing == backing) continue;
                self.state_undo.items[keep] = u;
                keep += 1;
            }
            self.state_undo.items.len = keep;
            backing.used_in_cmd_list = false;
        }

        fn removeAll(comptime T: type, list: *std.ArrayList(T), value: T) void {
            var keep: usize = 0;
            for (list.items) |item| {
                if (item == value) continue;
                list.items[keep] = item;
                keep += 1;
            }
            list.items.len = keep;
        }
    };
}

const TestResource = struct { id: u32 };
const TestFence = struct { id: u32 };
const TestBacking = ExternalBacking(TestResource, TestFence);
const TestTracker = ExternalTracker(TestBacking);

const test_state_common: ResourceState = 0;
const test_state_psr: ResourceState = 0x80;
const test_state_copy_source: ResourceState = 0x800;

/// Records the barriers and the waits of a tracker, as the command list and the queue would.
const TestGpu = struct {
    const Barrier = struct { resource: *TestResource, before: ResourceState, after: ResourceState };
    const Wait = struct { fence: *TestFence, value: u64 };

    barriers: [8]Barrier = undefined,
    barrier_count: usize = 0,
    waits: [8]Wait = undefined,
    wait_count: usize = 0,
    fail_wait: bool = false,

    pub fn transition(self: *TestGpu, resource: *TestResource, before: ResourceState, after: ResourceState) void {
        self.barriers[self.barrier_count] = .{ .resource = resource, .before = before, .after = after };
        self.barrier_count += 1;
    }

    pub fn wait(self: *TestGpu, fence: *TestFence, value: u64) Error!void {
        if (self.fail_wait) return error.DeviceLost;
        self.waits[self.wait_count] = .{ .fence = fence, .value = value };
        self.wait_count += 1;
    }

    /// Binds `backing` as a draw's source, as `drawTriangles` does for each source image.
    fn bind(self: *TestGpu, tracker: *TestTracker, backing: *TestBacking, state: ResourceState) void {
        if (tracker.transitionAssumeCapacity(backing, state)) |old| {
            self.transition(backing.resource, old, state);
        }
        tracker.noteUseAssumeCapacity(backing);
    }
};

test "NV12: D3D12_FEATURE_DATA_FORMAT_SUPPORT layout and the support bits" {
    // DXGI_FORMAT Format; D3D12_FORMAT_SUPPORT1 Support1; D3D12_FORMAT_SUPPORT2 Support2.
    try testing.expectEqual(@as(usize, 12), @sizeOf(FormatSupportData));
    try testing.expectEqual(@as(usize, 4), @alignOf(FormatSupportData));
    try testing.expectEqual(@as(usize, 0), @offsetOf(FormatSupportData, "Format"));
    try testing.expectEqual(@as(usize, 4), @offsetOf(FormatSupportData, "Support1"));
    try testing.expectEqual(@as(usize, 8), @offsetOf(FormatSupportData, "Support2"));

    try testing.expectEqual(@as(i32, 3), d3d12_feature_format_support);
    try testing.expectEqual(@as(u32, 0x20), format_support1_texture2d);
    try testing.expectEqual(@as(u32, 0x100), format_support1_shader_load);
    try testing.expectEqual(@as(i32, 103), dxgi_format_nv12);
    try testing.expectEqual(@as(i32, 61), dxgi_format_r8_unorm);
    try testing.expectEqual(@as(i32, 49), dxgi_format_r8g8_unorm);

    // All three are needed, and other bits do not stand in for them.
    try testing.expect(nv12Supported(0x20, 0x100, 0x100));
    try testing.expect(nv12Supported(0xffff_ffff, 0xffff_ffff, 0xffff_ffff));
    try testing.expect(!nv12Supported(0, 0x100, 0x100));
    try testing.expect(!nv12Supported(0x20, 0, 0x100));
    try testing.expect(!nv12Supported(0x20, 0x100, 0));
    try testing.expect(!nv12Supported(0x100, 0x20, 0x20));
    try testing.expect(!nv12Supported(0, 0, 0));
}

test "NV12: probeNV12Support asks the device for NV12, R8 and R8G8" {
    const FakeDevice = struct {
        nv12: u32,
        r8: u32,
        r8g8: u32,
        asked: [3]i32 = @splat(0),
        calls: usize = 0,

        pub fn formatSupport1(self: *@This(), format: i32) u32 {
            self.asked[self.calls] = format;
            self.calls += 1;
            return switch (format) {
                dxgi_format_nv12 => self.nv12,
                dxgi_format_r8_unorm => self.r8,
                dxgi_format_r8g8_unorm => self.r8g8,
                else => 0,
            };
        }
    };

    var all = FakeDevice{ .nv12 = 0x20, .r8 = 0x300, .r8g8 = 0x300 };
    try testing.expect(probeNV12Support(&all));
    try testing.expectEqual(@as(usize, 3), all.calls);
    try testing.expectEqualSlices(i32, &.{ 103, 61, 49 }, &all.asked);

    // A device that does not know NV12 at all reports no bits for it.
    var no_nv12 = FakeDevice{ .nv12 = 0, .r8 = 0x300, .r8g8 = 0x300 };
    try testing.expect(!probeNV12Support(&no_nv12));
    var no_r8g8 = FakeDevice{ .nv12 = 0x20, .r8 = 0x300, .r8g8 = 0x20 };
    try testing.expect(!probeNV12Support(&no_r8g8));
}

test "NV12: the single-plane import refuses NV12, and an NV12 size is even" {
    try testing.expectEqual(ExternalFormatClass.single_plane, classifyExternalFormat(28));
    try testing.expectEqual(ExternalFormatClass.single_plane, classifyExternalFormat(87));
    try testing.expectEqual(ExternalFormatClass.single_plane, classifyExternalFormat(88));
    try testing.expectEqual(ExternalFormatClass.nv12, classifyExternalFormat(dxgi_format_nv12));
    // The formats of the planes are views, not textures to import.
    try testing.expectEqual(ExternalFormatClass.unsupported, classifyExternalFormat(dxgi_format_r8_unorm));
    try testing.expectEqual(ExternalFormatClass.unsupported, classifyExternalFormat(dxgi_format_r8g8_unorm));
    try testing.expectEqual(ExternalFormatClass.unsupported, classifyExternalFormat(104)); // P010
    try testing.expectEqual(ExternalFormatClass.unsupported, classifyExternalFormat(0));

    try testing.expect(validNV12Size(2, 2, 16384));
    try testing.expect(validNV12Size(1920, 1080, 16384));
    try testing.expect(validNV12Size(16384, 16384, 16384));
    try testing.expect(!validNV12Size(0, 2, 16384));
    try testing.expect(!validNV12Size(2, 0, 16384));
    try testing.expect(!validNV12Size(17, 10, 16384));
    try testing.expect(!validNV12Size(16, 9, 16384));
    try testing.expect(!validNV12Size(16386, 2, 16384));
    try testing.expect(!validNV12Size(2, 16386, 16384));
}

test "NV12: ExternalBacking retires once, with the last of its planes" {
    var res = TestResource{ .id = 1 };

    var single = TestBacking{ .resource = &res, .release_token = 7 };
    try testing.expectEqual(@as(u32, 1), single.plane_refs);
    try testing.expect(single.releasePlane());
    try testing.expect(single.retired);

    var nv12 = TestBacking{ .resource = &res, .release_token = 8, .plane_refs = 2 };
    try testing.expect(!nv12.releasePlane());
    try testing.expect(!nv12.retired);
    try testing.expectEqual(@as(u32, 1), nv12.plane_refs);
    try testing.expect(nv12.releasePlane());
    try testing.expect(nv12.retired);
    try testing.expectEqual(@as(u32, 0), nv12.plane_refs);
}

test "NV12: both planes in one draw make one barrier, one wait and one restore" {
    const gpa = testing.allocator;
    var res = TestResource{ .id = 1 };
    var fence = TestFence{ .id = 2 };
    var backing = TestBacking{
        .resource = &res,
        .wait_fence = &fence,
        .wait_value = 42,
        .wait_pending = true,
        .plane_refs = 2,
    };
    var tracker = TestTracker{};
    defer tracker.deinit(gpa);
    var gpu = TestGpu{};

    // One draw with the Y plane in slot 0 and the chroma plane in slot 1, then another.
    for (0..2) |_| {
        try tracker.ensureUnusedCapacity(gpa, 2);
        gpu.bind(&tracker, &backing, test_state_psr);
        gpu.bind(&tracker, &backing, test_state_psr);
    }
    try testing.expectEqual(@as(usize, 1), gpu.barrier_count);
    try testing.expectEqual(test_state_common, gpu.barriers[0].before);
    try testing.expectEqual(test_state_psr, gpu.barriers[0].after);
    try testing.expectEqual(@as(usize, 1), tracker.active.items.len);
    try testing.expectEqual(@as(usize, 1), tracker.pending_waits.items.len);
    try testing.expectEqual(@as(usize, 1), tracker.state_undo.items.len);
    try testing.expect(backing.used_in_cmd_list and backing.ever_used and !backing.wait_pending);

    // Close: one barrier back to common. Execute: one wait.
    tracker.restoreToCommon(test_state_common, &gpu);
    try testing.expectEqual(@as(usize, 2), gpu.barrier_count);
    try testing.expectEqual(&res, gpu.barriers[1].resource);
    try testing.expectEqual(test_state_psr, gpu.barriers[1].before);
    try testing.expectEqual(test_state_common, gpu.barriers[1].after);
    try testing.expectEqual(test_state_common, backing.state);
    try testing.expect(!backing.used_in_cmd_list);
    try tracker.issueWaits(&gpu);
    tracker.onSubmitted();
    try testing.expectEqual(@as(usize, 1), gpu.wait_count);
    try testing.expectEqual(&fence, gpu.waits[0].fence);
    try testing.expectEqual(@as(u64, 42), gpu.waits[0].value);
    try testing.expectEqual(@as(usize, 0), tracker.active.items.len + tracker.pending_waits.items.len + tracker.state_undo.items.len);

    // The next command list transitions again, but does not wait again.
    try tracker.ensureUnusedCapacity(gpa, 2);
    gpu.bind(&tracker, &backing, test_state_psr);
    gpu.bind(&tracker, &backing, test_state_psr);
    tracker.restoreToCommon(test_state_common, &gpu);
    try tracker.issueWaits(&gpu);
    tracker.onSubmitted();
    try testing.expectEqual(@as(usize, 4), gpu.barrier_count);
    try testing.expectEqual(@as(usize, 1), gpu.wait_count);
}

test "NV12: two backings in one draw are tracked apart" {
    const gpa = testing.allocator;
    var res_a = TestResource{ .id = 1 };
    var res_b = TestResource{ .id = 2 };
    var fence_b = TestFence{ .id = 3 };
    var a = TestBacking{ .resource = &res_a, .plane_refs = 2 };
    var b = TestBacking{ .resource = &res_b, .wait_fence = &fence_b, .wait_value = 5, .wait_pending = true };
    var tracker = TestTracker{};
    defer tracker.deinit(gpa);
    var gpu = TestGpu{};

    try tracker.ensureUnusedCapacity(gpa, 3);
    gpu.bind(&tracker, &a, test_state_psr);
    gpu.bind(&tracker, &a, test_state_psr);
    gpu.bind(&tracker, &b, test_state_psr);
    try testing.expectEqual(@as(usize, 2), gpu.barrier_count);
    try testing.expectEqual(@as(usize, 2), tracker.active.items.len);
    try testing.expectEqual(@as(usize, 1), tracker.pending_waits.items.len);

    // A read of the other one in the same command list is another transition of it alone.
    try tracker.ensureUnusedCapacity(gpa, 1);
    gpu.bind(&tracker, &b, test_state_copy_source);
    try testing.expectEqual(@as(usize, 3), gpu.barrier_count);
    try testing.expectEqual(&res_b, gpu.barriers[2].resource);
    try testing.expectEqual(test_state_psr, gpu.barriers[2].before);
    try testing.expectEqual(@as(usize, 2), tracker.active.items.len);

    tracker.restoreToCommon(test_state_common, &gpu);
    try testing.expectEqual(@as(usize, 5), gpu.barrier_count);
    try testing.expectEqual(test_state_copy_source, gpu.barriers[4].before);
    try tracker.issueWaits(&gpu);
    tracker.onSubmitted();
    try testing.expectEqual(@as(usize, 1), gpu.wait_count);
}

test "NV12: an aborted command list restores the state and the wait of a backing" {
    const gpa = testing.allocator;
    var res = TestResource{ .id = 1 };
    var fence = TestFence{ .id = 2 };
    var backing = TestBacking{
        .resource = &res,
        .wait_fence = &fence,
        .wait_value = 9,
        .wait_pending = true,
        .plane_refs = 2,
    };
    var tracker = TestTracker{};
    defer tracker.deinit(gpa);
    var gpu = TestGpu{};

    try tracker.ensureUnusedCapacity(gpa, 3);
    gpu.bind(&tracker, &backing, test_state_psr);
    gpu.bind(&tracker, &backing, test_state_psr);
    gpu.bind(&tracker, &backing, test_state_copy_source);
    try testing.expectEqual(@as(usize, 2), tracker.state_undo.items.len);

    tracker.abort();
    try testing.expectEqual(test_state_common, backing.state);
    try testing.expect(backing.wait_pending);
    try testing.expect(!backing.used_in_cmd_list);
    // It was used all the same: its release waits for the GPU.
    try testing.expect(backing.ever_used);
    try testing.expectEqual(@as(usize, 0), tracker.active.items.len + tracker.pending_waits.items.len + tracker.state_undo.items.len);

    // The wait is issued with the next command list that uses the backing, and once.
    try tracker.ensureUnusedCapacity(gpa, 2);
    gpu.bind(&tracker, &backing, test_state_psr);
    gpu.bind(&tracker, &backing, test_state_psr);
    tracker.restoreToCommon(test_state_common, &gpu);
    try tracker.issueWaits(&gpu);
    tracker.onSubmitted();
    try testing.expectEqual(@as(usize, 1), gpu.wait_count);

    // A wait that fails is not left to be tried again: the device is lost.
    var other = TestBacking{ .resource = &res, .wait_fence = &fence, .wait_value = 10, .wait_pending = true };
    try tracker.ensureUnusedCapacity(gpa, 1);
    gpu.bind(&tracker, &other, test_state_psr);
    tracker.restoreToCommon(test_state_common, &gpu);
    gpu.fail_wait = true;
    try testing.expectError(error.DeviceLost, tracker.issueWaits(&gpu));
    try testing.expectEqual(@as(usize, 0), tracker.pending_waits.items.len);
}

test "NV12: a backing that is destroyed is in no list of the tracker" {
    const gpa = testing.allocator;
    var res_a = TestResource{ .id = 1 };
    var res_b = TestResource{ .id = 2 };
    var fence = TestFence{ .id = 3 };
    var a = TestBacking{ .resource = &res_a, .wait_fence = &fence, .wait_value = 1, .wait_pending = true, .plane_refs = 2 };
    var b = TestBacking{ .resource = &res_b };
    var tracker = TestTracker{};
    defer tracker.deinit(gpa);
    var gpu = TestGpu{};

    try tracker.ensureUnusedCapacity(gpa, 3);
    gpu.bind(&tracker, &a, test_state_psr);
    gpu.bind(&tracker, &b, test_state_psr);
    gpu.bind(&tracker, &a, test_state_copy_source);

    // Both planes of `a` are released, and so `a` is: only `b` is left to restore and to undo.
    try testing.expect(!a.releasePlane());
    try testing.expect(a.releasePlane());
    tracker.forget(&a);
    try testing.expectEqual(@as(usize, 1), tracker.active.items.len);
    try testing.expectEqual(&b, tracker.active.items[0]);
    try testing.expectEqual(@as(usize, 0), tracker.pending_waits.items.len);
    try testing.expectEqual(@as(usize, 1), tracker.state_undo.items.len);
    try testing.expectEqual(&b, tracker.state_undo.items[0].backing);

    tracker.abort();
    try testing.expectEqual(test_state_common, b.state);
}
