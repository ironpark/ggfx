const std = @import("std");
const builtin = @import("builtin");

pub const TimedWaitResult = enum {
    signaled,
    timed_out,
};

const is_windows = builtin.os.tag == .windows;
const is_macos = builtin.os.tag == .macos;

/// Maximum relative seconds passed to macOS `pthread_cond_timedwait_relative_np`.
/// Capping at `maxInt(i32)` (~68 years) prevents signed 64-bit nanosecond overflow inside
/// Darwin libpthread/XNU when converting `sec * NSEC_PER_SEC + nsec` to a Mach deadline.
const max_relative_sec: u64 = std.math.maxInt(i32);

const macos = if (is_macos) struct {
    extern "c" fn pthread_cond_timedwait_relative_np(
        cond: *std.c.pthread_cond_t,
        mutex: *std.c.pthread_mutex_t,
        reltime: *const std.c.timespec,
    ) c_int;
} else struct {};

fn timeoutMsWindows(timeout_ns: u64) u32 {
    if (timeout_ns == 0) return 0;
    const ms_u64 = (timeout_ns - 1) / std.time.ns_per_ms + 1;
    // Clamp strictly below INFINITE (0xFFFF_FFFF) so finite waits never become infinite.
    return @intCast(@min(ms_u64, 0xFFFF_FFFE));
}

fn relativeTimespec(timeout_ns: u64) std.c.timespec {
    const sec_u64 = timeout_ns / std.time.ns_per_s;
    if (sec_u64 >= max_relative_sec) {
        return .{
            .sec = @intCast(max_relative_sec),
            .nsec = 0,
        };
    }
    return .{
        .sec = @intCast(sec_u64),
        .nsec = @intCast(timeout_ns % std.time.ns_per_s),
    };
}

fn absoluteTimespec(now: std.c.timespec, timeout_ns: u64) std.c.timespec {
    const add_sec = timeout_ns / std.time.ns_per_s;
    const add_nsec = timeout_ns % std.time.ns_per_s;

    const cur_nsec: u64 = if (now.nsec > 0) @intCast(now.nsec) else 0;
    var total_nsec: u64 = cur_nsec + add_nsec;
    const carry = total_nsec / std.time.ns_per_s;
    total_nsec %= std.time.ns_per_s;

    const SecT = @TypeOf(now.sec);
    const max_sec: SecT = std.math.maxInt(SecT);
    const delta_sec: SecT = std.math.cast(SecT, add_sec + carry) orelse {
        return .{ .sec = max_sec, .nsec = std.time.ns_per_s - 1 };
    };
    const res_sec = std.math.add(SecT, now.sec, delta_sec) catch {
        return .{ .sec = max_sec, .nsec = std.time.ns_per_s - 1 };
    };
    return .{
        .sec = res_sec,
        .nsec = @intCast(total_nsec),
    };
}

const win = if (is_windows) struct {
    const SRWLOCK = extern struct {
        ptr: ?*anyopaque = null,
    };
    const CONDITION_VARIABLE = extern struct {
        ptr: ?*anyopaque = null,
    };

    const ERROR_TIMEOUT: u32 = 1460;
    const INFINITE: u32 = 0xFFFF_FFFF;

    extern "kernel32" fn AcquireSRWLockExclusive(SRWLock: *SRWLOCK) callconv(.winapi) void;
    extern "kernel32" fn ReleaseSRWLockExclusive(SRWLock: *SRWLOCK) callconv(.winapi) void;
    extern "kernel32" fn TryAcquireSRWLockExclusive(SRWLock: *SRWLOCK) callconv(.winapi) u8;
    extern "kernel32" fn SleepConditionVariableSRW(
        ConditionVariable: *CONDITION_VARIABLE,
        SRWLock: *SRWLOCK,
        dwMilliseconds: u32,
        Flags: u32,
    ) callconv(.winapi) c_int;
    extern "kernel32" fn WakeConditionVariable(ConditionVariable: *CONDITION_VARIABLE) callconv(.winapi) void;
    extern "kernel32" fn WakeAllConditionVariable(ConditionVariable: *CONDITION_VARIABLE) callconv(.winapi) void;
    extern "kernel32" fn GetLastError() callconv(.winapi) u32;
} else struct {};

/// Loads a `T` on first use and keeps the outcome: a failed load is remembered
/// and not retried. `get` may be called from any thread.
pub fn LazyOnce(comptime T: type, comptime load: fn () ?T) type {
    return struct {
        const Self = @This();
        const State = enum(u8) { unloaded, loaded, failed };

        mu: Mutex = .{},
        state: std.atomic.Value(State) = .init(.unloaded),
        value: T = undefined,

        pub fn get(self: *Self) ?*const T {
            if (self.peek()) |known| return known;

            self.mu.lock();
            defer self.mu.unlock();
            if (self.peek()) |known| return known;

            if (load()) |v| {
                self.value = v;
                self.state.store(.loaded, .release);
                return &self.value;
            }
            self.state.store(.failed, .release);
            return null;
        }

        /// The settled outcome, or null (outer optional) while still unloaded.
        fn peek(self: *Self) ??*const T {
            return switch (self.state.load(.acquire)) {
                .unloaded => null,
                .loaded => @as(?*const T, &self.value),
                .failed => @as(?*const T, null),
            };
        }
    };
}

pub const Mutex = struct {
    raw: if (is_windows) win.SRWLOCK else std.c.pthread_mutex_t =
        if (is_windows) .{} else std.c.PTHREAD_MUTEX_INITIALIZER,

    pub fn lock(self: *Mutex) void {
        if (is_windows) {
            win.AcquireSRWLockExclusive(&self.raw);
        } else {
            const rc = std.c.pthread_mutex_lock(&self.raw);
            std.debug.assert(rc == .SUCCESS);
        }
    }

    pub fn tryLock(self: *Mutex) bool {
        if (is_windows) {
            return win.TryAcquireSRWLockExclusive(&self.raw) != 0;
        } else {
            return std.c.pthread_mutex_trylock(&self.raw) == .SUCCESS;
        }
    }

    pub fn unlock(self: *Mutex) void {
        if (is_windows) {
            win.ReleaseSRWLockExclusive(&self.raw);
        } else {
            const rc = std.c.pthread_mutex_unlock(&self.raw);
            std.debug.assert(rc == .SUCCESS);
        }
    }

    pub fn deinit(self: *Mutex) void {
        if (!is_windows) {
            _ = std.c.pthread_mutex_destroy(&self.raw);
        }
    }
};

pub const Condition = struct {
    raw: if (is_windows) win.CONDITION_VARIABLE else std.c.pthread_cond_t =
        if (is_windows) .{} else std.c.PTHREAD_COND_INITIALIZER,

    pub fn wait(self: *Condition, mutex: *Mutex) void {
        if (is_windows) {
            _ = win.SleepConditionVariableSRW(&self.raw, &mutex.raw, win.INFINITE, 0);
        } else {
            const rc = std.c.pthread_cond_wait(&self.raw, &mutex.raw);
            std.debug.assert(rc == .SUCCESS);
        }
    }

    pub fn timedWaitNs(self: *Condition, mutex: *Mutex, timeout_ns: u64) TimedWaitResult {
        if (is_windows) {
            const ms = timeoutMsWindows(timeout_ns);
            const ok = win.SleepConditionVariableSRW(&self.raw, &mutex.raw, ms, 0);
            if (ok != 0) return .signaled;
            if (win.GetLastError() == win.ERROR_TIMEOUT) return .timed_out;
            return .signaled;
        } else if (is_macos) {
            const rel = relativeTimespec(timeout_ns);
            const rc = macos.pthread_cond_timedwait_relative_np(&self.raw, &mutex.raw, &rel);
            if (rc == @backingInt(std.c.E.TIMEDOUT)) return .timed_out;
            std.debug.assert(rc == 0 or rc == @backingInt(std.c.E.INTR));
            return .signaled;
        } else {
            var now: std.c.timespec = undefined;
            _ = std.c.clock_gettime(std.c.CLOCK.REALTIME, &now);

            const abs = absoluteTimespec(now, timeout_ns);
            const rc = std.c.pthread_cond_timedwait(&self.raw, &mutex.raw, &abs);
            if (rc == .TIMEDOUT) return .timed_out;
            return .signaled;
        }
    }

    pub fn signal(self: *Condition) void {
        if (is_windows) {
            win.WakeConditionVariable(&self.raw);
        } else {
            const rc = std.c.pthread_cond_signal(&self.raw);
            std.debug.assert(rc == .SUCCESS);
        }
    }

    pub fn broadcast(self: *Condition) void {
        if (is_windows) {
            win.WakeAllConditionVariable(&self.raw);
        } else {
            const rc = std.c.pthread_cond_broadcast(&self.raw);
            std.debug.assert(rc == .SUCCESS);
        }
    }

    pub fn deinit(self: *Condition) void {
        if (!is_windows) {
            _ = std.c.pthread_cond_destroy(&self.raw);
        }
    }
};

test "mutex and condition timedWaitNs" {
    var mu: Mutex = .{};
    defer mu.deinit();
    var cv: Condition = .{};
    defer cv.deinit();

    try std.testing.expect(mu.tryLock());
    mu.unlock();

    // Zero timeout expires immediately.
    mu.lock();
    const res0 = cv.timedWaitNs(&mu, 0);
    mu.unlock();
    try std.testing.expectEqual(TimedWaitResult.timed_out, res0);

    // Short positive timeout expires cleanly.
    mu.lock();
    const res = cv.timedWaitNs(&mu, 2 * std.time.ns_per_ms);
    mu.unlock();
    try std.testing.expectEqual(TimedWaitResult.timed_out, res);
}

test "condition timedWaitNs wakes on signal even with maxInt(u64) timeout" {
    const Ctx = struct {
        mu: Mutex = .{},
        cv: Condition = .{},
        ready: bool = false,
        signaled: bool = false,

        fn worker(self: *@This()) void {
            self.mu.lock();
            while (!self.ready) {
                self.cv.wait(&self.mu);
            }
            self.signaled = true;
            self.cv.signal();
            self.mu.unlock();
        }
    };

    var ctx: Ctx = .{};
    defer ctx.cv.deinit();
    defer ctx.mu.deinit();

    const th = try std.Thread.spawn(.{}, Ctx.worker, .{&ctx});
    defer th.join();

    ctx.mu.lock();
    ctx.ready = true;
    ctx.cv.signal();
    while (!ctx.signaled) {
        const res = ctx.cv.timedWaitNs(&ctx.mu, std.math.maxInt(u64));
        try std.testing.expectEqual(TimedWaitResult.signaled, res);
    }
    ctx.mu.unlock();
}

test "timedWaitNs arithmetic overflow defense" {
    // Windows ms rounding without u64 overflow.
    try std.testing.expectEqual(@as(u32, 0), timeoutMsWindows(0));
    try std.testing.expectEqual(@as(u32, 1), timeoutMsWindows(1));
    try std.testing.expectEqual(@as(u32, 1), timeoutMsWindows(std.time.ns_per_ms));
    try std.testing.expectEqual(@as(u32, 2), timeoutMsWindows(std.time.ns_per_ms + 1));
    try std.testing.expectEqual(@as(u32, 0xFFFF_FFFE), timeoutMsWindows(std.math.maxInt(u64)));

    if (!is_windows) {
        // Relative timespec (macOS path).
        const r0 = relativeTimespec(0);
        try std.testing.expectEqual(@as(@TypeOf(r0.sec), 0), r0.sec);
        try std.testing.expectEqual(@as(@TypeOf(r0.nsec), 0), r0.nsec);

        const r1 = relativeTimespec(2 * std.time.ns_per_s + 123_456_789);
        try std.testing.expectEqual(@as(@TypeOf(r1.sec), 2), r1.sec);
        try std.testing.expectEqual(@as(@TypeOf(r1.nsec), 123_456_789), r1.nsec);

        const r_max = relativeTimespec(std.math.maxInt(u64));
        try std.testing.expectEqual(@as(@TypeOf(r_max.sec), @intCast(max_relative_sec)), r_max.sec);
        try std.testing.expectEqual(@as(@TypeOf(r_max.nsec), 0), r_max.nsec);

        // Absolute timespec (Linux/POSIX fallback path): carry, negative sec, and maxInt saturation.
        const a_carry = absoluteTimespec(.{ .sec = 10, .nsec = std.time.ns_per_s - 500 }, 1500);
        try std.testing.expectEqual(@as(@TypeOf(a_carry.sec), 11), a_carry.sec);
        try std.testing.expectEqual(@as(@TypeOf(a_carry.nsec), 1000), a_carry.nsec);

        const a_neg = absoluteTimespec(.{ .sec = -5, .nsec = 0 }, 2 * std.time.ns_per_s);
        try std.testing.expectEqual(@as(@TypeOf(a_neg.sec), -3), a_neg.sec);
        try std.testing.expectEqual(@as(@TypeOf(a_neg.nsec), 0), a_neg.nsec);

        const max_sec = std.math.maxInt(@TypeOf(a_carry.sec));
        const a_sat = absoluteTimespec(.{ .sec = max_sec - 1, .nsec = std.time.ns_per_s - 1 }, std.math.maxInt(u64));
        try std.testing.expectEqual(max_sec, a_sat.sec);
        try std.testing.expectEqual(@as(@TypeOf(a_sat.nsec), std.time.ns_per_s - 1), a_sat.nsec);
    }
}

test "LazyOnce loads once and remembers failure" {
    const Counted = struct {
        var ok_calls: u32 = 0;
        var fail_calls: u32 = 0;
        fn ok() ?u32 {
            ok_calls += 1;
            return 7;
        }
        fn fail() ?u32 {
            fail_calls += 1;
            return null;
        }
    };

    var good: LazyOnce(u32, Counted.ok) = .{};
    try std.testing.expectEqual(@as(u32, 7), good.get().?.*);
    try std.testing.expectEqual(@as(u32, 7), good.get().?.*);
    try std.testing.expectEqual(@as(u32, 1), Counted.ok_calls);

    var bad: LazyOnce(u32, Counted.fail) = .{};
    try std.testing.expect(bad.get() == null);
    try std.testing.expect(bad.get() == null);
    try std.testing.expectEqual(@as(u32, 1), Counted.fail_calls);
}
