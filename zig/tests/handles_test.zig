const std = @import("std");
const ggfx = @import("ggfx");
const handles = ggfx.handles;
const HandleTable = handles.HandleTable;
const SurfaceTable = handles.SurfaceTable;

test "HandleTable rejects id 0, duplicates, and unknown handles" {
    const gpa = std.testing.allocator;
    var tbl: HandleTable(u64) = .{};
    defer tbl.deinit(gpa);

    try std.testing.expectError(error.InvalidArgument, tbl.put(gpa, 0, 123));
    try std.testing.expectError(error.UnknownHandle, tbl.get(0));
    try std.testing.expectError(error.UnknownHandle, tbl.get(1));
    try std.testing.expectEqual(@as(?*u64, null), tbl.getOpt(0));
    try std.testing.expectEqual(@as(?*u64, null), tbl.getOpt(1));
    try std.testing.expect(!tbl.contains(0));
    try std.testing.expect(!tbl.contains(1));
    try std.testing.expectError(error.UnknownHandle, tbl.remove(0));
    try std.testing.expectError(error.UnknownHandle, tbl.remove(1));

    try tbl.put(gpa, 1, 100);
    try tbl.put(gpa, 5, 500);
    try std.testing.expectEqual(@as(u32, 2), tbl.live);
    try std.testing.expect(tbl.contains(1));
    try std.testing.expect(tbl.contains(5));
    try std.testing.expect(!tbl.contains(3));
    try std.testing.expectError(error.DuplicateHandle, tbl.put(gpa, 1, 999));
    try std.testing.expectError(error.DuplicateHandle, tbl.put(gpa, 5, 999));

    const p1 = try tbl.get(1);
    try std.testing.expectEqual(@as(u64, 100), p1.*);
    p1.* = 101;
    try std.testing.expectEqual(@as(u64, 101), (try tbl.get(1)).*);
    try std.testing.expectEqual(@as(?*u64, null), tbl.getOpt(3));
}

test "HandleTable remove and reuse id" {
    const gpa = std.testing.allocator;
    var tbl: HandleTable(u32) = .{};
    defer tbl.deinit(gpa);

    try tbl.put(gpa, 2, 20);
    try tbl.put(gpa, 4, 40);
    try std.testing.expectEqual(@as(u32, 2), tbl.live);

    const removed = try tbl.remove(2);
    try std.testing.expectEqual(@as(u32, 20), removed);
    try std.testing.expectEqual(@as(u32, 1), tbl.live);
    try std.testing.expect(!tbl.contains(2));
    try std.testing.expectError(error.UnknownHandle, tbl.get(2));
    try std.testing.expectError(error.UnknownHandle, tbl.remove(2));

    // Reusing freed id succeeds.
    try tbl.put(gpa, 2, 22);
    try std.testing.expectEqual(@as(u32, 2), tbl.live);
    try std.testing.expect(tbl.contains(2));
    try std.testing.expectEqual(@as(u32, 22), (try tbl.get(2)).*);
}

test "SurfaceTable blocks ABA across slot reuse with 32-bit generation tokens" {
    const gpa = std.testing.allocator;
    var tbl: SurfaceTable(u32) = .{};
    defer tbl.deinit(gpa);

    // Invalid zero / partial handles are always rejected.
    try std.testing.expect(!tbl.contains(0));
    try std.testing.expect(!tbl.contains(handles.packSurfaceHandle(0, 1)));
    try std.testing.expect(!tbl.contains(handles.packSurfaceHandle(1, 0)));
    try std.testing.expectError(error.UnknownHandle, tbl.get(0));
    try std.testing.expectError(error.UnknownHandle, tbl.remove(0));

    const h1 = try tbl.insert(gpa, 111);
    try std.testing.expectEqual(@as(u32, 1), handles.surfaceSlotId(h1));
    try std.testing.expectEqual(@as(u32, 1), handles.surfaceGen(h1));
    try std.testing.expectEqual(@as(u32, 1), tbl.liveCount());
    try std.testing.expect(tbl.contains(h1));
    try std.testing.expectEqual(@as(u32, 111), (try tbl.get(h1)).*);

    // Remove h1; slot 1 becomes free with generation incremented to 2.
    try std.testing.expectEqual(@as(u32, 111), try tbl.remove(h1));
    try std.testing.expectEqual(@as(u32, 0), tbl.liveCount());
    try std.testing.expect(!tbl.contains(h1));
    try std.testing.expectError(error.UnknownHandle, tbl.get(h1));
    try std.testing.expectError(error.UnknownHandle, tbl.remove(h1));

    // Next insert reuses slot 1 with generation 2; stale handle h1 must still be rejected!
    const h2 = try tbl.insert(gpa, 222);
    try std.testing.expectEqual(handles.surfaceSlotId(h1), handles.surfaceSlotId(h2));
    try std.testing.expectEqual(@as(u32, 2), handles.surfaceGen(h2));
    try std.testing.expect(h1 != h2);
    try std.testing.expectEqual(@as(usize, 1), tbl.totalSlots());

    try std.testing.expect(!tbl.contains(h1));
    try std.testing.expectEqual(@as(?*u32, null), tbl.getOpt(h1));
    try std.testing.expectError(error.UnknownHandle, tbl.get(h1));
    try std.testing.expectError(error.UnknownHandle, tbl.remove(h1));

    try std.testing.expect(tbl.contains(h2));
    try std.testing.expectEqual(@as(u32, 222), (try tbl.get(h2)).*);
}

test "SurfaceTable dense active_slots iteration is O(live) after swap-removes" {
    const gpa = std.testing.allocator;
    var tbl: SurfaceTable(u32) = .{};
    defer tbl.deinit(gpa);

    var created: [64]handles.SurfaceHandle = undefined;
    for (0..64) |i| {
        created[i] = try tbl.insert(gpa, @intCast(1000 + i));
    }
    try std.testing.expectEqual(@as(u32, 64), tbl.liveCount());
    try std.testing.expectEqual(@as(usize, 64), tbl.totalSlots());

    // Remove 59 entries across front, middle, and tail, leaving only 5 live handles.
    const keep_indices = [_]usize{ 0, 7, 31, 48, 63 };
    for (0..64) |i| {
        var keep = false;
        for (keep_indices) |ki| {
            if (ki == i) {
                keep = true;
                break;
            }
        }
        if (!keep) {
            const removed = try tbl.remove(created[i]);
            try std.testing.expectEqual(@as(u32, @intCast(1000 + i)), removed);
        }
    }

    try std.testing.expectEqual(@as(u32, keep_indices.len), tbl.liveCount());
    try std.testing.expectEqual(@as(usize, 64), tbl.totalSlots());

    // Iterator must visit ONLY the 5 live entries (not all 64 historical slots).
    var visited: usize = 0;
    var seen_mask: u64 = 0;
    var it = tbl.iterator();
    while (it.next()) |entry| {
        visited += 1;
        const idx = entry.value.* - 1000;
        try std.testing.expectEqual(created[idx], entry.handle);
        seen_mask |= (@as(u64, 1) << @intCast(idx));
        entry.value.* += 1;
    }
    try std.testing.expectEqual(@as(usize, keep_indices.len), visited);

    var expected_mask: u64 = 0;
    for (keep_indices) |ki| {
        expected_mask |= (@as(u64, 1) << @intCast(ki));
        try std.testing.expectEqual(@as(u32, @intCast(1001 + ki)), (try tbl.get(created[ki])).*);
    }
    try std.testing.expectEqual(expected_mask, seen_mask);

    // ConstIterator also yields exact live set.
    var const_visited: usize = 0;
    var cit = tbl.constIterator();
    while (cit.next()) |_| const_visited += 1;
    try std.testing.expectEqual(@as(usize, keep_indices.len), const_visited);
}

test "SurfaceTable permanently retires slot when 32-bit generation wraps" {
    const gpa = std.testing.allocator;
    var tbl: SurfaceTable(u32) = .{};
    defer tbl.deinit(gpa);

    const h_init = try tbl.insert(gpa, 42);
    const slot1 = handles.surfaceSlotId(h_init);
    try std.testing.expectEqual(@as(u32, 1), slot1);

    // Force generation to maxInt(u32) and remove: slot 1 must permanently retire.
    const h_max = try tbl.forceGenerationForTest(h_init, std.math.maxInt(u32));
    try std.testing.expect(!tbl.contains(h_init));
    try std.testing.expect(tbl.contains(h_max));
    try std.testing.expectEqual(@as(u32, 42), try tbl.remove(h_max));
    try std.testing.expectEqual(@as(u32, 0), tbl.liveCount());

    // Neither maxInt(u32) nor wrapped gen=1 may resolve to the retired slot.
    try std.testing.expect(!tbl.contains(h_max));
    try std.testing.expect(!tbl.contains(handles.packSurfaceHandle(slot1, 1)));
    try std.testing.expect(!tbl.contains(handles.packSurfaceHandle(slot1, 0)));

    // Next insert MUST allocate a brand-new slot (slot 2) rather than reusing retired slot 1.
    const h_next = try tbl.insert(gpa, 99);
    try std.testing.expectEqual(@as(u32, 2), handles.surfaceSlotId(h_next));
    try std.testing.expectEqual(@as(u32, 1), handles.surfaceGen(h_next));
    try std.testing.expectEqual(@as(u32, 1), tbl.liveCount());
    try std.testing.expectEqual(@as(usize, 2), tbl.totalSlots());
    try std.testing.expectEqual(@as(u32, 99), (try tbl.get(h_next)).*);
}

fn runSurfaceTableOomLifecycle(gpa: std.mem.Allocator) anyerror!void {
    var tbl: SurfaceTable(u64) = .{};
    defer tbl.deinit(gpa);

    var live: [24]handles.SurfaceHandle = undefined;
    var live_len: usize = 0;

    // Insert 24 entries (forcing multiple reallocations of slots/active_slots/free_slots).
    for (0..24) |i| {
        const h = try tbl.insert(gpa, @as(u64, i) * 10);
        live[live_len] = h;
        live_len += 1;
    }

    // Remove half (infallible because free_slots capacity was pre-reserved).
    var removed: usize = 0;
    var i: usize = 0;
    while (i < live_len) : (i += 2) {
        const val = try tbl.remove(live[i]);
        try std.testing.expectEqual(@as(u64, i) * 10, val);
        removed += 1;
    }
    try std.testing.expectEqual(@as(u32, @intCast(live_len - removed)), tbl.liveCount());

    // Re-insert 12 entries (infallible slot reuse) + 8 fresh slots (forcing another growth).
    var reused: [12]handles.SurfaceHandle = undefined;
    for (0..12) |k| {
        reused[k] = try tbl.insert(gpa, 5000 + k);
        try std.testing.expectEqual(@as(u32, 2), handles.surfaceGen(reused[k]));
    }
    for (0..8) |k| {
        _ = try tbl.insert(gpa, 9000 + k);
    }
    try std.testing.expectEqual(@as(u32, 32), tbl.liveCount());

    // Verify iterator visits exactly liveCount() elements.
    var count: u32 = 0;
    var it = tbl.iterator();
    while (it.next()) |_| count += 1;
    try std.testing.expectEqual(tbl.liveCount(), count);
}

test "SurfaceTable has zero leaks and invariant integrity under checkAllAllocationFailures" {
    try std.testing.checkAllAllocationFailures(
        std.testing.allocator,
        runSurfaceTableOomLifecycle,
        .{},
    );
}
