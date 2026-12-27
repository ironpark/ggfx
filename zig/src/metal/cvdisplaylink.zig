const std = @import("std");
const dynlib = @import("../dynlib.zig");
const sync = @import("../sync.zig");
const time = @import("../time.zig");

pub const CVDisplayLinkRef = ?*anyopaque;
pub const CVReturn = i32;
pub const kCVReturnSuccess: CVReturn = 0;

/// How long the display link runs with no frame waiting for it before housekeeping stops it.
pub const link_idle_ns: u64 = 500 * std.time.ns_per_ms;

const CVDisplayLinkOutputCallbackFn = *const fn (
    display_link: CVDisplayLinkRef,
    in_now: ?*const anyopaque,
    in_output_time: ?*const anyopaque,
    flags_in: u64,
    flags_out: ?*u64,
    display_link_context: ?*anyopaque,
) callconv(.c) CVReturn;

const CreateWithActiveCGDisplaysFn = *const fn (*CVDisplayLinkRef) callconv(.c) CVReturn;
const SetOutputCallbackFn = *const fn (CVDisplayLinkRef, CVDisplayLinkOutputCallbackFn, ?*anyopaque) callconv(.c) CVReturn;
const StartFn = *const fn (CVDisplayLinkRef) callconv(.c) CVReturn;
const StopFn = *const fn (CVDisplayLinkRef) callconv(.c) CVReturn;
const ReleaseFn = *const fn (CVDisplayLinkRef) callconv(.c) void;

const Functions = struct {
    create: CreateWithActiveCGDisplaysFn,
    set_callback: SetOutputCallbackFn,
    start: StartFn,
    stop: StopFn,
    release: ReleaseFn,
    lib_cv: dynlib.DynLib,
};

var loader: sync.LazyOnce(Functions, loadInternal) = .{};

pub fn ensureLoaded() ?*const Functions {
    return loader.get();
}

fn loadInternal() ?Functions {
    var lib = dynlib.DynLib.openZ("/System/Library/Frameworks/CoreVideo.framework/CoreVideo") catch return null;
    errdefer lib.close();

    const create = lib.lookup(CreateWithActiveCGDisplaysFn, "CVDisplayLinkCreateWithActiveCGDisplays") orelse return null;
    const set_cb = lib.lookup(SetOutputCallbackFn, "CVDisplayLinkSetOutputCallback") orelse return null;
    const start = lib.lookup(StartFn, "CVDisplayLinkStart") orelse return null;
    const stop = lib.lookup(StopFn, "CVDisplayLinkStop") orelse return null;
    const release = lib.lookup(ReleaseFn, "CVDisplayLinkRelease") orelse return null;

    return .{
        .create = create,
        .set_callback = set_cb,
        .start = start,
        .stop = stop,
        .release = release,
        .lib_cv = lib,
    };
}

pub const Fence = struct {
    mu: sync.Mutex = .{},
    cv: sync.Condition = .{},
    value: u64 = 0,
    last_value: u64 = 0,
    closed: bool = false,

    pub fn deinit(self: *Fence) void {
        self.cv.deinit();
        self.mu.deinit();
    }

    pub fn wait(self: *Fence) void {
        self.mu.lock();
        defer self.mu.unlock();
        while (!self.closed and self.last_value >= self.value) {
            // Bounded wait so a display reconfiguration or headless VM cannot hang forever.
            const res = self.cv.timedWaitNs(&self.mu, 50 * std.time.ns_per_ms);
            if (res == .timed_out) break;
        }
        self.last_value = self.value;
    }

    pub fn advance(self: *Fence) void {
        self.mu.lock();
        defer self.mu.unlock();
        self.value +%= 1;
        self.cv.broadcast();
    }

    pub fn close(self: *Fence) void {
        self.mu.lock();
        defer self.mu.unlock();
        self.closed = true;
        self.cv.broadcast();
    }
};

fn outputCallback(
    display_link: CVDisplayLinkRef,
    in_now: ?*const anyopaque,
    in_output_time: ?*const anyopaque,
    flags_in: u64,
    flags_out: ?*u64,
    display_link_context: ?*anyopaque,
) callconv(.c) CVReturn {
    _ = display_link;
    _ = in_now;
    _ = in_output_time;
    _ = flags_in;
    _ = flags_out;
    if (display_link_context) |ctx| {
        const fence: *Fence = @ptrCast(@alignCast(ctx));
        fence.advance();
    }
    return kCVReturnSuccess;
}

/// Manages a CVDisplayLink pinned in memory (must not move once initialized).
pub const DisplayLink = struct {
    mu: sync.Mutex = .{},
    ref: CVDisplayLinkRef = null,
    stopped: bool = true,
    last_wait_ns: u64 = 0,
    fence: Fence = .{},

    pub fn init(self: *DisplayLink) void {
        self.* = .{};
        const f = ensureLoaded() orelse return;
        self.initWith(f.create, f.set_callback, f.release);
    }

    fn initWith(
        self: *DisplayLink,
        create_fn: CreateWithActiveCGDisplaysFn,
        set_callback_fn: SetOutputCallbackFn,
        release_fn: ReleaseFn,
    ) void {
        var dl: CVDisplayLinkRef = null;
        if (create_fn(&dl) != kCVReturnSuccess or dl == null) {
            return;
        }
        if (set_callback_fn(dl, outputCallback, &self.fence) != kCVReturnSuccess) {
            release_fn(dl);
            return;
        }
        self.mu.lock();
        self.ref = dl;
        self.stopped = true;
        self.mu.unlock();
    }

    pub fn waitForRefresh(self: *DisplayLink) void {
        const f = ensureLoaded() orelse return;
        self.waitForRefreshWith(f.start);
    }

    fn waitForRefreshWith(self: *DisplayLink, start_fn: StartFn) void {
        self.mu.lock();
        if (self.ref == null) {
            self.mu.unlock();
            return;
        }
        if (self.stopped) {
            if (start_fn(self.ref) != kCVReturnSuccess) {
                self.mu.unlock();
                return;
            }
            self.stopped = false;
        }
        self.last_wait_ns = time.monotonicNs();
        self.mu.unlock();

        self.fence.wait();
    }

    /// Called periodically by the backend's housekeeping thread.
    /// Returns true while the display link is still running and waiting for its idle timeout.
    pub fn tickIdle(self: *DisplayLink, now_ns: u64) bool {
        const f = ensureLoaded() orelse return false;
        self.mu.lock();
        defer self.mu.unlock();
        if (self.ref == null or self.stopped) return false;
        if (now_ns >= self.last_wait_ns and (now_ns - self.last_wait_ns) >= link_idle_ns) {
            _ = f.stop(self.ref);
            self.stopped = true;
            return false;
        }
        return true;
    }

    pub fn deinit(self: *DisplayLink) void {
        const f = ensureLoaded();
        self.mu.lock();
        const dl = self.ref;
        self.ref = null;
        self.stopped = true;
        self.mu.unlock();

        self.fence.close();

        if (dl != null) {
            if (f) |fns| {
                // CVDisplayLinkStop blocks until any in-progress output callback finishes,
                // guaranteeing `self.fence` is no longer accessed after this call.
                _ = fns.stop(dl);
                fns.release(dl);
            }
        }
        self.fence.deinit();
        self.mu.deinit();
    }
};

test "DisplayLink.init releases handle and stays null when set_callback fails (B7)" {
    const Mock = struct {
        var released: usize = 0;
        var dummy: u8 = 0;
        fn createOk(out: *CVDisplayLinkRef) callconv(.c) CVReturn {
            out.* = &dummy;
            return kCVReturnSuccess;
        }
        fn setCallbackFail(_: CVDisplayLinkRef, _: CVDisplayLinkOutputCallbackFn, _: ?*anyopaque) callconv(.c) CVReturn {
            return -6660; // kCVReturnError
        }
        fn releaseCount(ref: CVDisplayLinkRef) callconv(.c) void {
            if (ref == @as(CVDisplayLinkRef, &dummy)) released += 1;
        }
    };
    Mock.released = 0;

    var dl: DisplayLink = .{};
    defer dl.fence.deinit();
    defer dl.mu.deinit();
    dl.initWith(Mock.createOk, Mock.setCallbackFail, Mock.releaseCount);

    try std.testing.expectEqual(@as(usize, 1), Mock.released);
    try std.testing.expect(dl.ref == null);
    try std.testing.expect(dl.stopped);
}

test "DisplayLink.waitForRefresh returns immediately on start error and retries next call (B7)" {
    const Mock = struct {
        var dummy: u8 = 0;
        var start_calls: usize = 0;
        var fail_start: bool = true;
        fn startFn(_: CVDisplayLinkRef) callconv(.c) CVReturn {
            start_calls += 1;
            return if (fail_start) -6660 else kCVReturnSuccess;
        }
    };
    Mock.start_calls = 0;
    Mock.fail_start = true;

    var dl: DisplayLink = .{};
    defer dl.fence.deinit();
    defer dl.mu.deinit();
    dl.ref = &Mock.dummy;
    dl.stopped = true;

    // Failing start must NOT enter the 50ms fence.wait() and must keep stopped = true.
    const t0 = time.monotonicNs();
    dl.waitForRefreshWith(Mock.startFn);
    const elapsed_ms = (time.monotonicNs() - t0) / std.time.ns_per_ms;
    try std.testing.expectEqual(@as(usize, 1), Mock.start_calls);
    try std.testing.expect(dl.stopped);
    try std.testing.expect(elapsed_ms < 25);

    // Subsequent call retries start; when it succeeds, stopped becomes false and fence wakes it.
    Mock.fail_start = false;
    dl.fence.advance();
    dl.waitForRefreshWith(Mock.startFn);
    try std.testing.expectEqual(@as(usize, 2), Mock.start_calls);
    try std.testing.expect(!dl.stopped);
}
