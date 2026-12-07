const std = @import("std");
const abi = @import("abi.zig");

pub const Error = error{
    InvalidArgument,
    AbiMismatch,
    BackendUnavailable,
    OutOfMemory,
    DeviceLost,
    UnknownHandle,
    DuplicateHandle,
    ShaderCompile,
    Unsupported,
    MalformedBatch,
    SurfaceLost,
    Internal,
    LeakDetected,
};

pub fn toStatus(err: Error) abi.Status {
    return switch (err) {
        error.InvalidArgument => .err_invalid_argument,
        error.AbiMismatch => .err_abi_mismatch,
        error.BackendUnavailable => .err_backend_unavailable,
        error.OutOfMemory => .err_out_of_memory,
        error.DeviceLost => .err_device_lost,
        error.UnknownHandle => .err_unknown_handle,
        error.DuplicateHandle => .err_duplicate_handle,
        error.ShaderCompile => .err_shader_compile,
        error.Unsupported => .err_unsupported,
        error.MalformedBatch => .err_malformed_batch,
        error.SurfaceLost => .err_surface_lost,
        error.Internal => .err_internal,
        error.LeakDetected => .err_leak_detected,
    };
}

pub fn fromStatus(status: abi.Status) Error!void {
    return switch (status) {
        .ok => {},
        .err_invalid_argument => error.InvalidArgument,
        .err_abi_mismatch => error.AbiMismatch,
        .err_backend_unavailable => error.BackendUnavailable,
        .err_out_of_memory => error.OutOfMemory,
        .err_device_lost => error.DeviceLost,
        .err_unknown_handle => error.UnknownHandle,
        .err_duplicate_handle => error.DuplicateHandle,
        .err_shader_compile => error.ShaderCompile,
        .err_unsupported => error.Unsupported,
        .err_malformed_batch => error.MalformedBatch,
        .err_surface_lost => error.SurfaceLost,
        .err_internal => error.Internal,
        .err_leak_detected => error.LeakDetected,
    };
}

/// Returns the largest prefix length `<= bytes.len` that does not end mid-way
/// through an incomplete multibyte UTF-8 sequence.
fn trimIncompleteUtf8(bytes: []const u8) usize {
    const n = bytes.len;
    if (n == 0) return 0;

    // Walk back over at most 3 UTF-8 continuation bytes (10xxxxxx) to locate the
    // leading byte of the trailing codepoint.
    var start = n - 1;
    var back: usize = 0;
    while (start > 0 and (bytes[start] & 0xC0) == 0x80 and back < 3) {
        start -= 1;
        back += 1;
    }

    const expected = std.unicode.utf8ByteSequenceLength(bytes[start]) catch return n;
    const have = n - start;
    if (have < expected) {
        return start;
    }
    return n;
}

/// Single-pass truncating `std.Io.Writer` writing directly into a caller-provided slice
/// without double formatting or fixed stack-size truncation.
const TruncatingWriter = struct {
    dst: []u8,
    written: usize = 0,
    truncated: bool = false,
    writer: std.Io.Writer,

    fn init(dst: []u8, scratch: []u8) TruncatingWriter {
        return .{
            .dst = dst,
            .writer = .{
                .vtable = &.{
                    .drain = drain,
                },
                .buffer = scratch,
            },
        };
    }

    fn appendBytes(self: *TruncatingWriter, bytes: []const u8) void {
        if (bytes.len == 0) return;
        const rem = self.dst.len - self.written;
        const n = @min(bytes.len, rem);
        if (n > 0) {
            @memcpy(self.dst[self.written .. self.written + n], bytes[0..n]);
            self.written += n;
        }
        if (bytes.len > n) {
            self.truncated = true;
        }
    }

    fn drain(w: *std.Io.Writer, data: []const []const u8, splat: usize) std.Io.Writer.Error!usize {
        const self: *TruncatingWriter = @alignCast(@fieldParentPtr("writer", w));
        self.appendBytes(w.buffer[0..w.end]);
        w.end = 0;

        if (data.len == 0) {
            if (self.truncated) return error.WriteFailed;
            return 0;
        }

        var consumed: usize = 0;
        for (data[0 .. data.len - 1]) |bytes| {
            self.appendBytes(bytes);
            if (self.truncated) return error.WriteFailed;
            consumed += bytes.len;
        }
        const pattern = data[data.len - 1];
        if (pattern.len > 0 and splat > 0) {
            if (pattern.len == 1) {
                const rem = self.dst.len - self.written;
                const n = @min(splat, rem);
                if (n > 0) {
                    @memset(self.dst[self.written .. self.written + n], pattern[0]);
                    self.written += n;
                }
                if (splat > n) self.truncated = true;
            } else {
                for (0..splat) |_| {
                    if (self.written == self.dst.len) {
                        self.truncated = true;
                        break;
                    }
                    self.appendBytes(pattern);
                }
            }
            if (self.truncated) return error.WriteFailed;
            consumed += pattern.len * splat;
        }
        if (self.truncated) return error.WriteFailed;
        return consumed;
    }
};

/// Diagnostic error message formatter writing NUL-terminated UTF-8 into a caller-provided buffer.
pub const Diag = struct {
    buf: ?[*]u8,
    cap: usize,
    len: usize = 0,

    pub fn init(buf: ?[*]u8, cap: usize) Diag {
        if (buf) |b| {
            if (cap > 0) b[0] = 0;
        }
        return .{ .buf = buf, .cap = cap, .len = 0 };
    }

    pub fn none() Diag {
        return .{ .buf = null, .cap = 0, .len = 0 };
    }

    pub fn set(self: *Diag, msg: []const u8) void {
        const b = self.buf orelse return;
        if (self.cap == 0) return;
        const max_copy = self.cap - 1;
        const truncated = msg.len > max_copy;
        var n = @min(msg.len, max_copy);
        if (truncated) {
            n = trimIncompleteUtf8(msg[0..n]);
        }
        if (n > 0) @memcpy(b[0..n], msg[0..n]);
        b[n] = 0;
        self.len = n;
    }

    pub fn print(self: *Diag, comptime fmt: []const u8, args: anytype) void {
        const b = self.buf orelse return;
        if (self.cap == 0) return;
        const max_copy = self.cap - 1;
        if (max_copy == 0) {
            b[0] = 0;
            self.len = 0;
            return;
        }
        var scratch: [128]u8 = undefined;
        var tw = TruncatingWriter.init(b[0..max_copy], &scratch);
        tw.writer.print(fmt, args) catch {};
        if (!tw.truncated) {
            tw.appendBytes(tw.writer.buffered());
        }
        var n = tw.written;
        if (tw.truncated) {
            n = trimIncompleteUtf8(b[0..n]);
        }
        b[n] = 0;
        self.len = n;
    }

    pub fn slice(self: *const Diag) []const u8 {
        const b = self.buf orelse return &.{};
        return b[0..self.len];
    }
};

test "errors roundtrip and diag truncation" {
    inline for (@typeInfo(abi.Status).@"enum".field_values) |v| {
        const st: abi.Status = @fromBackingInt(@intCast(v));
        if (st == .ok) {
            try fromStatus(st);
        } else {
            const err = blk: {
                fromStatus(st) catch |e| break :blk e;
                unreachable;
            };
            try std.testing.expectEqual(st, toStatus(err));
        }
    }

    var buf: [12]u8 = undefined;
    var diag = Diag.init(&buf, buf.len);
    diag.print("error code {d}: {s}", .{ 42, "something long" });
    try std.testing.expectEqual(@as(u8, 0), buf[11]);
    try std.testing.expectEqualStrings("error code ", diag.slice());
}

test "Diag cap=0 and cap=1 safety" {
    var sentinel = [_]u8{ 0xAA, 0xBB };
    var d0 = Diag.init(&sentinel, 0);
    d0.set("hello");
    try std.testing.expectEqual(@as(usize, 0), d0.len);
    try std.testing.expectEqual(@as(u8, 0xAA), sentinel[0]);
    d0.print("hello {d}", .{123});
    try std.testing.expectEqual(@as(usize, 0), d0.len);
    try std.testing.expectEqual(@as(u8, 0xAA), sentinel[0]);

    var d_null = Diag.init(null, 64);
    d_null.set("hello");
    d_null.print("hello {d}", .{123});
    try std.testing.expectEqual(@as(usize, 0), d_null.slice().len);

    var one = [_]u8{ 0xAA, 0xBB };
    var d1 = Diag.init(&one, 1);
    try std.testing.expectEqual(@as(u8, 0), one[0]);
    try std.testing.expectEqual(@as(u8, 0xBB), one[1]);
    d1.set("hello");
    try std.testing.expectEqual(@as(u8, 0), one[0]);
    try std.testing.expectEqual(@as(u8, 0xBB), one[1]);
    try std.testing.expectEqualStrings("", d1.slice());
    d1.print("hello {d}", .{999});
    try std.testing.expectEqual(@as(u8, 0), one[0]);
    try std.testing.expectEqual(@as(u8, 0xBB), one[1]);
    try std.testing.expectEqualStrings("", d1.slice());
}

test "Diag.print writes beyond 1024 bytes without artificial stack cap" {
    const chunk = "0123456789abcdef"; // 16 bytes
    var long_msg: [2048]u8 = undefined;
    for (0..128) |i| {
        @memcpy(long_msg[i * 16 .. (i + 1) * 16], chunk);
    }

    // Full fit > 1024B.
    var large_buf: [2100]u8 = undefined;
    var diag = Diag.init(&large_buf, large_buf.len);
    diag.print("prefix:{s}:end", .{&long_msg});
    try std.testing.expectEqual(@as(usize, 7 + 2048 + 4), diag.len);
    try std.testing.expectEqual(@as(u8, 0), large_buf[diag.len]);
    try std.testing.expect(std.mem.startsWith(u8, diag.slice(), "prefix:0123456789abcdef"));
    try std.testing.expect(std.mem.endsWith(u8, diag.slice(), "0123456789abcdef:end"));

    // Truncated at 1500 bytes (still well above old 1024B scratch limit).
    var mid_buf: [1501]u8 = undefined;
    var diag_mid = Diag.init(&mid_buf, mid_buf.len);
    diag_mid.print("{s}", .{&long_msg});
    try std.testing.expectEqual(@as(usize, 1500), diag_mid.len);
    try std.testing.expectEqual(@as(u8, 0), mid_buf[1500]);
    try std.testing.expectEqualSlices(u8, long_msg[0..1500], diag_mid.slice());
}

test "Diag UTF-8 boundary preservation for 2-byte, Korean 3-byte, and Emoji 4-byte sequences" {
    // 3-byte Korean: "한" (3B), "글" (3B), "!" (1B) => total 7 bytes
    const ko = "한글!";
    try std.testing.expectEqual(@as(usize, 7), ko.len);
    const ko_expected = [_][]const u8{
        "", // cap 1 (max 0)
        "", // cap 2 (max 1 -> mid "한")
        "", // cap 3 (max 2 -> mid "한")
        "한", // cap 4 (max 3 -> full "한")
        "한", // cap 5 (max 4 -> mid "글")
        "한", // cap 6 (max 5 -> mid "글")
        "한글", // cap 7 (max 6 -> full "한글")
        "한글!", // cap 8 (max 7 -> full)
    };
    for (ko_expected, 1..) |want, cap| {
        var b1: [16]u8 = @splat(0xCC);
        var d_set = Diag.init(&b1, cap);
        d_set.set(ko);
        try std.testing.expectEqualStrings(want, d_set.slice());
        try std.testing.expectEqual(@as(u8, 0), b1[d_set.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d_set.slice()));

        var b2: [16]u8 = @splat(0xCC);
        var d_print = Diag.init(&b2, cap);
        d_print.print("{s}", .{ko});
        try std.testing.expectEqualStrings(want, d_print.slice());
        try std.testing.expectEqual(@as(u8, 0), b2[d_print.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d_print.slice()));
    }

    // 4-byte Emoji with ASCII prefix: "a" (1B) + "😀" (4B) + "🚀" (4B) => total 9 bytes
    const emoji = "a😀🚀";
    try std.testing.expectEqual(@as(usize, 9), emoji.len);
    const emoji_expected = [_][]const u8{
        "", // cap 1 (max 0)
        "a", // cap 2 (max 1)
        "a", // cap 3 (max 2 -> 1/4 of 😀)
        "a", // cap 4 (max 3 -> 2/4 of 😀)
        "a", // cap 5 (max 4 -> 3/4 of 😀)
        "a😀", // cap 6 (max 5 -> full 😀)
        "a😀", // cap 7 (max 6 -> 1/4 of 🚀)
        "a😀", // cap 8 (max 7 -> 2/4 of 🚀)
        "a😀", // cap 9 (max 8 -> 3/4 of 🚀)
        "a😀🚀", // cap 10 (max 9 -> full)
    };
    for (emoji_expected, 1..) |want, cap| {
        var b1: [16]u8 = @splat(0xDD);
        var d_set = Diag.init(&b1, cap);
        d_set.set(emoji);
        try std.testing.expectEqualStrings(want, d_set.slice());
        try std.testing.expectEqual(@as(u8, 0), b1[d_set.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d_set.slice()));

        var b2: [16]u8 = @splat(0xDD);
        var d_print = Diag.init(&b2, cap);
        d_print.print("a{s}", .{"😀🚀"});
        try std.testing.expectEqualStrings(want, d_print.slice());
        try std.testing.expectEqual(@as(u8, 0), b2[d_print.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d_print.slice()));
    }

    // 2-byte UTF-8: "é" (2B) + "é" (2B)
    var b3: [4]u8 = undefined;
    var d_two = Diag.init(&b3, 4); // max 3 bytes -> drops trailing half of 2nd "é"
    d_two.print("{s}{s}", .{ "é", "é" });
    try std.testing.expectEqualStrings("é", d_two.slice());
    try std.testing.expectEqual(@as(u8, 0), b3[d_two.len]);
    try std.testing.expect(std.unicode.utf8ValidateSlice(d_two.slice()));
}

test "Diag.print 128B drain boundary UTF-8 truncation for 3-byte and 4-byte sequences" {
    const prefix126: [126]u8 = @splat('a');
    const prefix127: [127]u8 = @splat('b');

    // 3-byte Korean straddling 128B scratch drain boundary:
    // prefix126 (126B) + "한" ([126..129)) + "글" ([129..132)) + "!" (132)
    const ko_lens = [_]usize{
        126, // cap 127 (max 126)
        126, // cap 128 (max 127 -> 1/3 of "한")
        126, // cap 129 (max 128 -> 2/3 of "한", right at 128B drain boundary)
        129, // cap 130 (max 129 -> full "한")
        129, // cap 131 (max 130 -> 1/3 of "글")
        129, // cap 132 (max 131 -> 2/3 of "글")
        132, // cap 133 (max 132 -> full "한글")
        133, // cap 134 (max 133 -> full "한글!")
    };
    const ko_full = prefix126 ++ "한글!".*;
    for (ko_lens, 127..) |want_len, cap| {
        var buf: [160]u8 = @splat(0xEE);
        var d = Diag.init(&buf, cap);
        d.print("{s}{s}", .{ &prefix126, "한글!" });
        try std.testing.expectEqual(want_len, d.len);
        try std.testing.expectEqualStrings(ko_full[0..want_len], d.slice());
        try std.testing.expectEqual(@as(u8, 0), buf[d.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d.slice()));
    }

    // 3-byte Korean starting at byte 127: [127, 128, 129]
    const ko127_full = prefix127 ++ "한!".*;
    const ko127_lens = [_]usize{
        127, // cap 128 (max 127)
        127, // cap 129 (max 128 -> 1/3 of "한")
        127, // cap 130 (max 129 -> 2/3 of "한")
        130, // cap 131 (max 130 -> full "한")
        131, // cap 132 (max 131 -> full "한!")
    };
    for (ko127_lens, 128..) |want_len, cap| {
        var buf: [160]u8 = @splat(0xEE);
        var d = Diag.init(&buf, cap);
        d.print("{s}{s}", .{ &prefix127, "한!" });
        try std.testing.expectEqual(want_len, d.len);
        try std.testing.expectEqualStrings(ko127_full[0..want_len], d.slice());
        try std.testing.expectEqual(@as(u8, 0), buf[d.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d.slice()));
    }

    // 4-byte Emoji straddling 128B scratch drain boundary:
    // prefix126 (126B) + "😀" ([126..130)) + "🚀" ([130..134))
    const emoji_full = prefix126 ++ "😀🚀".*;
    const emoji_lens = [_]usize{
        126, // cap 127 (max 126)
        126, // cap 128 (max 127 -> 1/4 of 😀)
        126, // cap 129 (max 128 -> 2/4 of 😀, right at 128B drain boundary)
        126, // cap 130 (max 129 -> 3/4 of 😀)
        130, // cap 131 (max 130 -> full 😀)
        130, // cap 132 (max 131 -> 1/4 of 🚀)
        130, // cap 133 (max 132 -> 2/4 of 🚀)
        130, // cap 134 (max 133 -> 3/4 of 🚀)
        134, // cap 135 (max 134 -> full 😀🚀)
    };
    for (emoji_lens, 127..) |want_len, cap| {
        var buf: [160]u8 = @splat(0xEE);
        var d = Diag.init(&buf, cap);
        d.print("{s}{s}", .{ &prefix126, "😀🚀" });
        try std.testing.expectEqual(want_len, d.len);
        try std.testing.expectEqualStrings(emoji_full[0..want_len], d.slice());
        try std.testing.expectEqual(@as(u8, 0), buf[d.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d.slice()));
    }

    // 4-byte Emoji starting at byte 127: [127, 128, 129, 130]
    const emoji127_full = prefix127 ++ "😀!".*;
    const emoji127_lens = [_]usize{
        127, // cap 128 (max 127)
        127, // cap 129 (max 128 -> 1/4 of 😀)
        127, // cap 130 (max 129 -> 2/4 of 😀)
        127, // cap 131 (max 130 -> 3/4 of 😀)
        131, // cap 132 (max 131 -> full 😀)
        132, // cap 133 (max 132 -> full 😀!)
    };
    for (emoji127_lens, 128..) |want_len, cap| {
        var buf: [160]u8 = @splat(0xEE);
        var d = Diag.init(&buf, cap);
        d.print("{s}{s}", .{ &prefix127, "😀!" });
        try std.testing.expectEqual(want_len, d.len);
        try std.testing.expectEqualStrings(emoji127_full[0..want_len], d.slice());
        try std.testing.expectEqual(@as(u8, 0), buf[d.len]);
        try std.testing.expect(std.unicode.utf8ValidateSlice(d.slice()));
    }

    // TruncatingWriter.drain huge splat overflow safety: must return error.WriteFailed
    // before evaluating `pattern.len * splat`.
    var dst: [8]u8 = undefined;
    var scratch: [16]u8 = undefined;
    var tw = TruncatingWriter.init(&dst, &scratch);
    const huge_splat: usize = (std.math.maxInt(usize) / 2) + 1;
    try std.testing.expectError(error.WriteFailed, TruncatingWriter.drain(&tw.writer, &.{"abcd"}, huge_splat));
    try std.testing.expect(tw.truncated);
    try std.testing.expectEqual(@as(usize, 8), tw.written);
    try std.testing.expectEqualStrings("abcdabcd", dst[0..8]);
}
