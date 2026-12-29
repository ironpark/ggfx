const std = @import("std");
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const win32 = @import("win32.zig");
const d3d12 = @import("d3d12.zig");
const dxgi = @import("dxgi.zig");
const policy = @import("policy.zig");

const Allocator = std.mem.Allocator;
const Error = errors.Error;
const Diag = errors.Diag;

pub const srv_table_size: u32 = abi.max_src_images; // 4 (t0..t3)
pub const tables_per_frame: u32 = 4096;
pub const max_frames_in_flight: usize = 3;

const cpu_srv_chunk_size: u32 = 1024;
const cpu_rtv_chunk_size: u32 = 256;
const cpu_dsv_chunk_size: u32 = 64;

pub const CpuDescriptorSlot = struct {
    chunk_idx: u32,
    slot_idx: u32,
    handle: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE,
};

const CpuDescriptorChunk = struct {
    heap: *d3d12.ID3D12DescriptorHeap,
    cpu_start: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE,
    used: u32,
    capacity: u32,
};

/// Growable chunked non-shader-visible CPU descriptor pool with free-list recycling.
///
/// `free_list` always has capacity for every slot ever carved from a chunk (`carved`), reserved
/// in `alloc` before a new slot is handed out, so `free` never allocates and can never drop a
/// slot on OOM.
pub const CpuDescriptorPool = struct {
    heap_type: d3d12.D3D12_DESCRIPTOR_HEAP_TYPE,
    chunk_capacity: u32,
    increment_size: u32,
    chunks: std.ArrayList(CpuDescriptorChunk) = .empty,
    free_list: std.ArrayList(CpuDescriptorSlot) = .empty,
    /// Number of slots carved from chunks so far (live + free-listed).
    carved: u32 = 0,

    pub fn init(heap_type: d3d12.D3D12_DESCRIPTOR_HEAP_TYPE, chunk_capacity: u32, increment_size: u32) CpuDescriptorPool {
        return .{
            .heap_type = heap_type,
            .chunk_capacity = chunk_capacity,
            .increment_size = increment_size,
        };
    }

    pub fn deinit(self: *CpuDescriptorPool, gpa: Allocator) void {
        for (self.chunks.items) |chunk| {
            _ = chunk.heap.release();
        }
        self.chunks.deinit(gpa);
        self.free_list.deinit(gpa);
    }

    pub fn alloc(self: *CpuDescriptorPool, gpa: Allocator, device: *d3d12.ID3D12Device, diag: *Diag) Error!CpuDescriptorSlot {
        if (self.free_list.items.len > 0) {
            return self.free_list.pop().?;
        }
        // Reserve the free-list entry this new slot will occupy when freed before creating any
        // heap or carving the slot, so an OOM here leaves the pool unchanged.
        self.free_list.ensureTotalCapacity(gpa, @as(usize, self.carved) + 1) catch return error.OutOfMemory;
        if (self.chunks.items.len == 0 or self.chunks.items[self.chunks.items.len - 1].used >= self.chunks.items[self.chunks.items.len - 1].capacity) {
            const desc = d3d12.D3D12_DESCRIPTOR_HEAP_DESC{
                .Type = self.heap_type,
                .NumDescriptors = self.chunk_capacity,
                .Flags = d3d12.D3D12_DESCRIPTOR_HEAP_FLAG_NONE,
                .NodeMask = 0,
            };
            var heap: ?*d3d12.ID3D12DescriptorHeap = null;
            const hr = device.createDescriptorHeap(&desc, &heap);
            if (win32.failed(hr) or heap == null) {
                diag.print("directx: CreateDescriptorHeap(CPU pool) failed (0x{x:0>8})", .{win32.hrHex(hr)});
                return win32.hrToError(hr);
            }
            const h = heap.?;
            const start = h.getCpuHandleStart();
            if (start.ptr == 0) {
                _ = h.release();
                diag.set("directx: GetCPUDescriptorHandleForHeapStart returned 0");
                return error.Internal;
            }
            self.chunks.append(gpa, .{
                .heap = h,
                .cpu_start = start,
                .used = 0,
                .capacity = self.chunk_capacity,
            }) catch {
                _ = h.release();
                return error.OutOfMemory;
            };
        }
        const chunk_idx: u32 = @intCast(self.chunks.items.len - 1);
        const chunk = &self.chunks.items[chunk_idx];
        const slot_idx = chunk.used;
        chunk.used += 1;
        self.carved += 1;
        return .{
            .chunk_idx = chunk_idx,
            .slot_idx = slot_idx,
            .handle = chunk.cpu_start.offset(slot_idx, self.increment_size),
        };
    }

    /// Returns `slot` to the pool. Never allocates: `alloc` reserved its free-list entry.
    pub fn free(self: *CpuDescriptorPool, slot: CpuDescriptorSlot) void {
        std.debug.assert(self.free_list.items.len < self.carved);
        self.free_list.appendAssumeCapacity(slot);
    }
};

const SrvTableKey = policy.SrvTableKey;
const FrameSrvRingState = policy.FrameSrvCache;

/// The description of the view of an external texture (see `createImageSrvWithFormat`). A plane
/// of an NV12 texture is sampled with its components as they are (0x1688), whatever
/// `opaque_alpha` is: Y as (Y, 0, 0, 1) and the chroma as (Cb, Cr, 0, 1).
pub fn externalSrvDesc(dxgi_fmt: dxgi.DXGI_FORMAT, opaque_alpha: bool, plane_slice: u32) d3d12.D3D12_SHADER_RESOURCE_VIEW_DESC {
    const is_plane = dxgi_fmt == dxgi.DXGI_FORMAT_R8_UNORM or dxgi_fmt == dxgi.DXGI_FORMAT_R8G8_UNORM;
    const mapping: u32 = if (opaque_alpha and !is_plane)
        d3d12.D3D12_SHADER_4_COMPONENT_MAPPING_OPAQUE
    else
        d3d12.D3D12_DEFAULT_SHADER_4_COMPONENT_MAPPING;
    return .{
        .Format = dxgi_fmt,
        .ViewDimension = d3d12.D3D12_SRV_DIMENSION_TEXTURE2D,
        .Shader4ComponentMapping = mapping,
        .u = .{ .Texture2D = .{ .MostDetailedMip = 0, .MipLevels = 1, .PlaneSlice = plane_slice, .ResourceMinLODClamp = 0.0 } },
    };
}

test "externalSrvDesc views the planes of an NV12 texture by plane slice, unswizzled" {
    const rgba = externalSrvDesc(dxgi.DXGI_FORMAT_B8G8R8A8_UNORM, false, 0);
    try std.testing.expectEqual(@as(u32, 0x1688), rgba.Shader4ComponentMapping);
    try std.testing.expectEqual(@as(u32, 0), rgba.u.Texture2D.PlaneSlice);
    const rgb_opaque = externalSrvDesc(dxgi.DXGI_FORMAT_B8G8R8A8_UNORM, true, 0);
    try std.testing.expectEqual(@as(u32, 0x1A88), rgb_opaque.Shader4ComponentMapping);

    for ([_]bool{ false, true }) |opaque_alpha| {
        const y = externalSrvDesc(dxgi.DXGI_FORMAT_R8_UNORM, opaque_alpha, 0);
        try std.testing.expectEqual(dxgi.DXGI_FORMAT_R8_UNORM, y.Format);
        try std.testing.expectEqual(d3d12.D3D12_SRV_DIMENSION_TEXTURE2D, y.ViewDimension);
        try std.testing.expectEqual(@as(u32, 0x1688), y.Shader4ComponentMapping);
        try std.testing.expectEqual(@as(u32, 0), y.u.Texture2D.PlaneSlice);
        try std.testing.expectEqual(@as(u32, 1), y.u.Texture2D.MipLevels);

        const uv = externalSrvDesc(dxgi.DXGI_FORMAT_R8G8_UNORM, opaque_alpha, 1);
        try std.testing.expectEqual(dxgi.DXGI_FORMAT_R8G8_UNORM, uv.Format);
        try std.testing.expectEqual(@as(u32, 0x1688), uv.Shader4ComponentMapping);
        try std.testing.expectEqual(@as(u32, 1), uv.u.Texture2D.PlaneSlice);
        try std.testing.expectEqual(@as(u32, 1), uv.u.Texture2D.MipLevels);
    }
}

pub const DescriptorManager = struct {
    cbv_srv_uav_size: u32,
    rtv_size: u32,
    dsv_size: u32,
    frames_in_flight: u32,

    cpu_srv_pool: CpuDescriptorPool,
    cpu_rtv_pool: CpuDescriptorPool,
    cpu_dsv_pool: CpuDescriptorPool,
    null_srv_slot: CpuDescriptorSlot,

    shader_visible_heap: *d3d12.ID3D12DescriptorHeap,
    sv_cpu_start: d3d12.D3D12_CPU_DESCRIPTOR_HANDLE,
    sv_gpu_start: d3d12.D3D12_GPU_DESCRIPTOR_HANDLE,
    frames: [max_frames_in_flight]FrameSrvRingState = @splat(.{}),

    pub fn init(gpa: Allocator, device: *d3d12.ID3D12Device, frames_in_flight: u32, diag: *Diag) Error!DescriptorManager {
        const cbv_srv_uav_size = device.getDescriptorHandleIncrementSize(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_CBV_SRV_UAV);
        const rtv_size = device.getDescriptorHandleIncrementSize(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_RTV);
        const dsv_size = device.getDescriptorHandleIncrementSize(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_DSV);

        var cpu_srv_pool = CpuDescriptorPool.init(
            d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_CBV_SRV_UAV,
            cpu_srv_chunk_size,
            cbv_srv_uav_size,
        );
        errdefer cpu_srv_pool.deinit(gpa);

        var cpu_rtv_pool = CpuDescriptorPool.init(
            d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_RTV,
            cpu_rtv_chunk_size,
            rtv_size,
        );
        errdefer cpu_rtv_pool.deinit(gpa);

        var cpu_dsv_pool = CpuDescriptorPool.init(
            d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_DSV,
            cpu_dsv_chunk_size,
            dsv_size,
        );
        errdefer cpu_dsv_pool.deinit(gpa);

        // Allocate and populate the shared null SRV descriptor in the CPU-only heap.
        const null_srv_slot = try cpu_srv_pool.alloc(gpa, device, diag);
        const null_desc = d3d12.D3D12_SHADER_RESOURCE_VIEW_DESC{
            .Format = dxgi.DXGI_FORMAT_R8G8B8A8_UNORM,
            .ViewDimension = d3d12.D3D12_SRV_DIMENSION_TEXTURE2D,
            .Shader4ComponentMapping = d3d12.D3D12_DEFAULT_SHADER_4_COMPONENT_MAPPING,
            .u = .{ .Texture2D = .{ .MostDetailedMip = 0, .MipLevels = 1, .PlaneSlice = 0, .ResourceMinLODClamp = 0.0 } },
        };
        device.createShaderResourceView(null, &null_desc, null_srv_slot.handle);

        // Allocate shader-visible CBV/SRV/UAV ring heap: frames_in_flight * tables_per_frame * 4 SRVs.
        const total_sv_descriptors = frames_in_flight * tables_per_frame * srv_table_size;
        const sv_desc = d3d12.D3D12_DESCRIPTOR_HEAP_DESC{
            .Type = d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_CBV_SRV_UAV,
            .NumDescriptors = total_sv_descriptors,
            .Flags = d3d12.D3D12_DESCRIPTOR_HEAP_FLAG_SHADER_VISIBLE,
            .NodeMask = 0,
        };
        var sv_heap: ?*d3d12.ID3D12DescriptorHeap = null;
        const hr = device.createDescriptorHeap(&sv_desc, &sv_heap);
        if (win32.failed(hr) or sv_heap == null) {
            diag.print("directx: CreateDescriptorHeap(shader-visible SRV ring) failed (0x{x:0>8})", .{win32.hrHex(hr)});
            return win32.hrToError(hr);
        }
        const heap = sv_heap.?;
        errdefer _ = heap.release();

        const sv_cpu_start = heap.getCpuHandleStart();
        const sv_gpu_start = heap.getGpuHandleStart();
        if (sv_cpu_start.ptr == 0 or sv_gpu_start.ptr == 0) {
            diag.set("directx: shader-visible descriptor heap returned null start handle");
            return error.Internal;
        }

        return .{
            .cbv_srv_uav_size = cbv_srv_uav_size,
            .rtv_size = rtv_size,
            .dsv_size = dsv_size,
            .frames_in_flight = frames_in_flight,
            .cpu_srv_pool = cpu_srv_pool,
            .cpu_rtv_pool = cpu_rtv_pool,
            .cpu_dsv_pool = cpu_dsv_pool,
            .null_srv_slot = null_srv_slot,
            .shader_visible_heap = heap,
            .sv_cpu_start = sv_cpu_start,
            .sv_gpu_start = sv_gpu_start,
        };
    }

    pub fn deinit(self: *DescriptorManager, gpa: Allocator) void {
        for (&self.frames) |*f| {
            f.deinit(gpa);
        }
        _ = self.shader_visible_heap.release();
        self.cpu_srv_pool.deinit(gpa);
        self.cpu_rtv_pool.deinit(gpa);
        self.cpu_dsv_pool.deinit(gpa);
    }

    pub fn createImageSrv(
        self: *DescriptorManager,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        resource: *d3d12.ID3D12Resource,
        format: abi.PixelFormat,
        diag: *Diag,
    ) Error!CpuDescriptorSlot {
        const slot = try self.cpu_srv_pool.alloc(gpa, device, diag);
        const dxgi_fmt: dxgi.DXGI_FORMAT = switch (format) {
            .rgba8 => dxgi.DXGI_FORMAT_R8G8B8A8_UNORM,
            .a8 => dxgi.DXGI_FORMAT_R8_UNORM,
        };
        // RGBA8: default identity swizzle 0x1688
        // A8:    R8_UNORM with RRRR swizzle 0x1000 so shader reads (a, a, a, a)
        const mapping: u32 = switch (format) {
            .rgba8 => d3d12.D3D12_DEFAULT_SHADER_4_COMPONENT_MAPPING,
            .a8 => d3d12.D3D12_SHADER_4_COMPONENT_MAPPING_R_R_R_R,
        };
        const srv_desc = d3d12.D3D12_SHADER_RESOURCE_VIEW_DESC{
            .Format = dxgi_fmt,
            .ViewDimension = d3d12.D3D12_SRV_DIMENSION_TEXTURE2D,
            .Shader4ComponentMapping = mapping,
            .u = .{ .Texture2D = .{ .MostDetailedMip = 0, .MipLevels = 1, .PlaneSlice = 0, .ResourceMinLODClamp = 0.0 } },
        };
        device.createShaderResourceView(resource, &srv_desc, slot.handle);
        return slot;
    }

    /// Creates the view of an external texture. `plane_slice` is the plane of a planar format
    /// the view shows: 0 for a single-plane texture and for the Y plane of an NV12 one, viewed
    /// as `R8_UNORM`, and 1 for its chroma plane, viewed as `R8G8_UNORM`. A plane has no alpha
    /// to force: `opaque_alpha` is for single-plane textures.
    pub fn createImageSrvWithFormat(
        self: *DescriptorManager,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        resource: *d3d12.ID3D12Resource,
        dxgi_fmt: dxgi.DXGI_FORMAT,
        opaque_alpha: bool,
        plane_slice: u32,
        diag: *Diag,
    ) Error!CpuDescriptorSlot {
        const slot = try self.cpu_srv_pool.alloc(gpa, device, diag);
        const srv_desc = externalSrvDesc(dxgi_fmt, opaque_alpha, plane_slice);
        device.createShaderResourceView(resource, &srv_desc, slot.handle);
        return slot;
    }

    pub fn createImageRtv(
        self: *DescriptorManager,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        resource: *d3d12.ID3D12Resource,
        diag: *Diag,
    ) Error!CpuDescriptorSlot {
        const slot = try self.cpu_rtv_pool.alloc(gpa, device, diag);
        device.createRenderTargetView(resource, null, slot.handle);
        return slot;
    }

    pub fn createImageDsv(
        self: *DescriptorManager,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        resource: *d3d12.ID3D12Resource,
        diag: *Diag,
    ) Error!CpuDescriptorSlot {
        const slot = try self.cpu_dsv_pool.alloc(gpa, device, diag);
        device.createDepthStencilView(resource, null, slot.handle);
        return slot;
    }

    pub fn freeImageSrv(self: *DescriptorManager, slot: CpuDescriptorSlot) void {
        self.invalidateSrcHandle(slot.handle.ptr);
        self.cpu_srv_pool.free(slot);
    }

    pub fn freeImageRtv(self: *DescriptorManager, slot: CpuDescriptorSlot) void {
        self.cpu_rtv_pool.free(slot);
    }

    pub fn freeImageDsv(self: *DescriptorManager, slot: CpuDescriptorSlot) void {
        self.cpu_dsv_pool.free(slot);
    }

    pub fn invalidateSrcHandle(self: *DescriptorManager, cpu_ptr: usize) void {
        for (&self.frames) |*f| {
            f.invalidateSrcHandle(cpu_ptr);
        }
    }

    pub fn hasRoom(self: *const DescriptorManager, frame_index: usize) bool {
        return self.frames[frame_index].used_tables < tables_per_frame;
    }

    pub fn isCached(
        self: *const DescriptorManager,
        frame_index: usize,
        src_handles: [srv_table_size]d3d12.D3D12_CPU_DESCRIPTOR_HANDLE,
    ) bool {
        var keys: SrvTableKey = undefined;
        for (src_handles, 0..) |h, i| {
            keys[i] = h.ptr;
        }
        return self.frames[frame_index].contains(keys);
    }

    pub fn resetFrame(self: *DescriptorManager, frame_index: usize) void {
        self.frames[frame_index].reset();
    }

    /// Returns a GPU descriptor handle for the 4-SRV table (t0..t3), reusing a
    /// previously allocated table from this frame if the source handle tuple matches.
    /// Caller must ensure `hasRoom(frame_index)` or `isCached(frame_index, src_handles)`.
    pub fn getOrAllocSrvTable(
        self: *DescriptorManager,
        gpa: Allocator,
        device: *d3d12.ID3D12Device,
        frame_index: usize,
        src_handles: [srv_table_size]d3d12.D3D12_CPU_DESCRIPTOR_HANDLE,
    ) struct { gpu: d3d12.D3D12_GPU_DESCRIPTOR_HANDLE, reused: bool } {
        const f = &self.frames[frame_index];
        var keys: SrvTableKey = undefined;
        for (src_handles, 0..) |h, i| {
            keys[i] = h.ptr;
        }
        if (f.lookupAndPromote(keys)) |cached_gpu| {
            return .{ .gpu = .{ .ptr = cached_gpu }, .reused = true };
        }

        const table_idx = f.used_tables;
        std.debug.assert(table_idx < tables_per_frame);
        f.used_tables += 1;

        const base_desc_idx: usize = (frame_index * tables_per_frame + table_idx) * srv_table_size;
        const dst_cpu = [1]d3d12.D3D12_CPU_DESCRIPTOR_HANDLE{
            self.sv_cpu_start.offset(base_desc_idx, self.cbv_srv_uav_size),
        };
        const dst_sizes = [1]u32{srv_table_size};
        device.copyDescriptors(
            &dst_cpu,
            &dst_sizes,
            &src_handles,
            null,
            d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_CBV_SRV_UAV,
        );

        const gpu = self.sv_gpu_start.offset(base_desc_idx, self.cbv_srv_uav_size);
        f.insert(gpa, keys, gpu.ptr);
        return .{ .gpu = gpu, .reused = false };
    }
};

test "CpuDescriptorPool reserves free-list capacity in alloc so free never allocates or drops a slot" {
    const gpa = std.testing.allocator;
    const increment: u32 = 32;
    const base: usize = 0x10000;
    // A fake chunk with room: alloc never touches the device or the heap while it has room.
    const fake_heap: *d3d12.ID3D12DescriptorHeap = @ptrFromInt(0x1000);
    const fake_device: *d3d12.ID3D12Device = @ptrFromInt(0x2000);
    var diag = Diag.none();

    var pool = CpuDescriptorPool.init(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_RTV, 4, increment);
    defer {
        // The fake heap must not be released.
        pool.chunks.clearRetainingCapacity();
        pool.deinit(gpa);
    }
    try pool.chunks.append(gpa, .{ .heap = fake_heap, .cpu_start = .{ .ptr = base }, .used = 0, .capacity = 4 });

    var slots: [4]CpuDescriptorSlot = undefined;
    for (&slots, 0..) |*sl, i| {
        sl.* = try pool.alloc(gpa, fake_device, &diag);
        try std.testing.expectEqual(@as(u32, @intCast(i)), sl.slot_idx);
        try std.testing.expectEqual(base + i * increment, sl.handle.ptr);
        try std.testing.expect(pool.free_list.capacity >= pool.carved);
    }
    try std.testing.expectEqual(@as(u32, 4), pool.carved);

    // free takes no allocator: every slot lands on the free list without allocating.
    const cap_before = pool.free_list.capacity;
    for (slots) |sl| pool.free(sl);
    try std.testing.expectEqual(@as(usize, 4), pool.free_list.items.len);
    try std.testing.expectEqual(cap_before, pool.free_list.capacity);

    // Recycling a freed slot needs no allocation either (even from a failing allocator).
    var failing = std.testing.FailingAllocator.init(gpa, .{ .fail_index = 0 });
    const recycled = try pool.alloc(failing.allocator(), fake_device, &diag);
    try std.testing.expectEqual(slots[3].handle.ptr, recycled.handle.ptr);
    try std.testing.expectEqual(@as(usize, 0), failing.allocations);
    pool.free(recycled);
    try std.testing.expectEqual(@as(usize, 4), pool.free_list.items.len);
}

test "CpuDescriptorPool alloc OOM while reserving the free-list entry carves no slot" {
    const gpa = std.testing.allocator;
    const fake_heap: *d3d12.ID3D12DescriptorHeap = @ptrFromInt(0x1000);
    const fake_device: *d3d12.ID3D12Device = @ptrFromInt(0x2000);
    var diag = Diag.none();

    var pool = CpuDescriptorPool.init(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_RTV, 4, 32);
    defer {
        pool.chunks.clearRetainingCapacity();
        pool.deinit(gpa);
    }
    try pool.chunks.append(gpa, .{ .heap = fake_heap, .cpu_start = .{ .ptr = 0x10000 }, .used = 0, .capacity = 4 });

    var failing = std.testing.FailingAllocator.init(gpa, .{ .fail_index = 0 });
    try std.testing.expectError(error.OutOfMemory, pool.alloc(failing.allocator(), fake_device, &diag));
    try std.testing.expectEqual(@as(u32, 0), pool.carved);
    try std.testing.expectEqual(@as(u32, 0), pool.chunks.items[0].used);

    // A later successful alloc carves slot 0 and reserves its free-list entry.
    const sl = try pool.alloc(gpa, fake_device, &diag);
    try std.testing.expectEqual(@as(u32, 0), sl.slot_idx);
    try std.testing.expectEqual(@as(u32, 1), pool.carved);
    try std.testing.expect(pool.free_list.capacity >= 1);
    pool.free(sl);
}

test "O2: DescriptorManager.invalidateSrcHandle evicts matching keys across frames without flushing live entries" {
    const gpa = std.testing.allocator;
    var mgr = DescriptorManager{
        .cbv_srv_uav_size = 32,
        .rtv_size = 32,
        .dsv_size = 32,
        .frames_in_flight = 2,
        .cpu_srv_pool = CpuDescriptorPool.init(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_CBV_SRV_UAV, 4, 32),
        .cpu_rtv_pool = CpuDescriptorPool.init(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_RTV, 4, 32),
        .cpu_dsv_pool = CpuDescriptorPool.init(d3d12.D3D12_DESCRIPTOR_HEAP_TYPE_DSV, 4, 32),
        .null_srv_slot = .{ .chunk_idx = 0, .slot_idx = 0, .handle = .{ .ptr = 0x999 } },
        .shader_visible_heap = @ptrFromInt(0x1000),
        .sv_cpu_start = .{ .ptr = 0x10000 },
        .sv_gpu_start = .{ .ptr = 0x20000 },
    };
    defer {
        for (&mgr.frames) |*f| f.deinit(gpa);
    }

    const h_dead = [srv_table_size]d3d12.D3D12_CPU_DESCRIPTOR_HANDLE{
        .{ .ptr = 0x100 }, .{ .ptr = 0x999 }, .{ .ptr = 0x999 }, .{ .ptr = 0x999 },
    };
    const h_live = [srv_table_size]d3d12.D3D12_CPU_DESCRIPTOR_HANDLE{
        .{ .ptr = 0x200 }, .{ .ptr = 0x999 }, .{ .ptr = 0x999 }, .{ .ptr = 0x999 },
    };
    mgr.frames[0].insert(gpa, .{ 0x100, 0x999, 0x999, 0x999 }, 0xA000);
    mgr.frames[0].insert(gpa, .{ 0x200, 0x999, 0x999, 0x999 }, 0xB000);
    mgr.frames[1].insert(gpa, .{ 0x200, 0x100, 0x999, 0x999 }, 0xC000);
    mgr.frames[1].insert(gpa, .{ 0x200, 0x999, 0x999, 0x999 }, 0xD000);

    mgr.invalidateSrcHandle(0x100);
    try std.testing.expect(!mgr.isCached(0, h_dead));
    try std.testing.expect(mgr.isCached(0, h_live));
    try std.testing.expect(mgr.isCached(1, h_live));
    try std.testing.expectEqual(@as(u32, 1), mgr.frames[0].cache.count());
    try std.testing.expectEqual(@as(u32, 1), mgr.frames[1].cache.count());
}
