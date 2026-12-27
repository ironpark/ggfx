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
