const std = @import("std");
const Allocator = std.mem.Allocator;
const abi = @import("../abi.zig");
const errors = @import("../errors.zig");
const vertex_cache = @import("../vertex_cache.zig");
const mtl = @import("mtl.zig");

const Diag = errors.Diag;
const Error = errors.Error;

pub const VertexStage = struct {
    lib: mtl.Library,
    func: mtl.Function,
};

fn releaseVertexStage(_: void, vs: *VertexStage) void {
    vs.func.release();
    vs.lib.release();
}

/// Caches compiled MSL vertex libraries/functions keyed by exact (code, entry) bytes.
pub const VertexStageCache = struct {
    cache: vertex_cache.VertexStageCache(VertexStage) = .{},

    pub fn deinit(self: *VertexStageCache, gpa: Allocator) void {
        self.cache.deinit(gpa, {}, releaseVertexStage);
    }

    pub fn getOrCompile(
        self: *VertexStageCache,
        gpa: Allocator,
        device: mtl.Device,
        code: []const u8,
        entry: []const u8,
        diag: *Diag,
    ) Error!mtl.Function {
        if (self.cache.get(code, entry, 0)) |cached| {
            return cached.func;
        }

        const lib = try device.newLibraryWithSource(code, diag);
        errdefer lib.release();
        const func = try lib.newFunctionWithName(entry, diag);
        errdefer func.release();

        try self.cache.put(gpa, code, entry, 0, .{ .lib = lib, .func = func });
        return func;
    }
};

pub const RpsKey = struct {
    pix: mtl.PixelFormat,
    has_depth: bool,
    instanced: bool = false,
    src_rgb: u8,
    src_a: u8,
    dst_rgb: u8,
    dst_a: u8,
    op_rgb: u8,
    op_a: u8,

    pub fn init(pix: mtl.PixelFormat, has_depth: bool, instanced: bool, b: abi.Blend) RpsKey {
        return .{
            .pix = pix,
            .has_depth = has_depth,
            .instanced = instanced,
            .src_rgb = b.src_rgb,
            .src_a = b.src_a,
            .dst_rgb = b.dst_rgb,
            .dst_a = b.dst_a,
            .op_rgb = b.op_rgb,
            .op_a = b.op_a,
        };
    }
};

pub const Shader = struct {
    lib: mtl.Library,
    fs: mtl.Function,
    /// Borrowed from Backend's VertexStageCache when `!owns_vs`; owned by Shader when `owns_vs` (3D).
    vs: mtl.Function,
    vs_lib: mtl.Library = .{},
    owns_vs: bool = false,
    rpss: std.AutoHashMapUnmanaged(RpsKey, mtl.RenderPipelineState) = .{},
    texture_count: u32,
    user_uniform_dwords: u32,
    fragment_reads_internal: bool,
    is_3d: bool = false,
    vertex_reads_user: bool = false,

    pub fn deinit(self: *Shader, gpa: Allocator) u64 {
        const released_pipelines: u64 = self.rpss.count();
        var it = self.rpss.valueIterator();
        while (it.next()) |rps| {
            rps.release();
        }
        self.rpss.deinit(gpa);
        self.fs.release();
        self.lib.release();
        if (self.owns_vs) {
            self.vs.release();
            self.vs_lib.release();
            self.owns_vs = false;
        }
        self.vs = .{};
        self.vs_lib = .{};
        return released_pipelines;
    }

    pub const PipelineLookup = struct {
        rps: mtl.RenderPipelineState,
        created_new: bool,
    };

    pub fn getOrCreatePipeline(
        self: *Shader,
        gpa: Allocator,
        device: mtl.Device,
        pix: mtl.PixelFormat,
        has_depth: bool,
        blend: abi.Blend,
        diag: *Diag,
    ) Error!PipelineLookup {
        return self.getOrCreatePipelineWithVS(gpa, device, self.vs, true, pix, has_depth, false, blend, diag);
    }

    pub fn getOrCreateInstancedQuadPipeline(
        self: *Shader,
        gpa: Allocator,
        device: mtl.Device,
        quad_vs: mtl.Function,
        pix: mtl.PixelFormat,
        has_depth: bool,
        blend: abi.Blend,
        diag: *Diag,
    ) Error!PipelineLookup {
        return self.getOrCreatePipelineWithVS(gpa, device, quad_vs, false, pix, has_depth, true, blend, diag);
    }

    fn getOrCreatePipelineWithVS(
        self: *Shader,
        gpa: Allocator,
        device: mtl.Device,
        vs: mtl.Function,
        use_vertex_descriptor: bool,
        pix: mtl.PixelFormat,
        has_depth: bool,
        instanced: bool,
        blend: abi.Blend,
        diag: *Diag,
    ) Error!PipelineLookup {
        const key = RpsKey.init(pix, has_depth, instanced, blend);
        if (self.rpss.get(key)) |rps| {
            return .{ .rps = rps, .created_new = false };
        }

        const src_rgb = blendFactorToMetal(blend.src_rgb) catch {
            diag.print("metal: invalid blend src_rgb factor {d}", .{blend.src_rgb});
            return error.InvalidArgument;
        };
        const src_a = blendFactorToMetal(blend.src_a) catch {
            diag.print("metal: invalid blend src_a factor {d}", .{blend.src_a});
            return error.InvalidArgument;
        };
        const dst_rgb = blendFactorToMetal(blend.dst_rgb) catch {
            diag.print("metal: invalid blend dst_rgb factor {d}", .{blend.dst_rgb});
            return error.InvalidArgument;
        };
        const dst_a = blendFactorToMetal(blend.dst_a) catch {
            diag.print("metal: invalid blend dst_a factor {d}", .{blend.dst_a});
            return error.InvalidArgument;
        };
        const op_rgb = blendOperationToMetal(blend.op_rgb) catch {
            diag.print("metal: invalid blend op_rgb {d}", .{blend.op_rgb});
            return error.InvalidArgument;
        };
        const op_a = blendOperationToMetal(blend.op_a) catch {
            diag.print("metal: invalid blend op_a {d}", .{blend.op_a});
            return error.InvalidArgument;
        };

        const depth_pix: mtl.PixelFormat = if (has_depth) .depth32_float else .invalid;
        const rps = try device.newRenderPipelineState(
            vs,
            self.fs,
            pix,
            depth_pix,
            src_rgb,
            src_a,
            dst_rgb,
            dst_a,
            op_rgb,
            op_a,
            use_vertex_descriptor,
            diag,
        );
        errdefer rps.release();

        self.rpss.put(gpa, key, rps) catch return error.OutOfMemory;
        return .{ .rps = rps, .created_new = true };
    }
};

pub fn depthFuncToMetal(f: u8) Error!mtl.CompareFunction {
    return switch (f) {
        @backingInt(abi.DepthFunc.none), @backingInt(abi.DepthFunc.always) => .always,
        @backingInt(abi.DepthFunc.less) => .less,
        @backingInt(abi.DepthFunc.less_equal) => .less_equal,
        @backingInt(abi.DepthFunc.greater) => .greater,
        @backingInt(abi.DepthFunc.greater_equal) => .greater_equal,
        @backingInt(abi.DepthFunc.equal) => .equal,
        else => error.InvalidArgument,
    };
}

pub fn cullModeToMetal(c: u8) Error!mtl.CullMode {
    return switch (c) {
        @backingInt(abi.CullMode.none) => .none,
        @backingInt(abi.CullMode.back) => .back,
        @backingInt(abi.CullMode.front) => .front,
        else => error.InvalidArgument,
    };
}

pub fn blendFactorToMetal(c: u8) Error!mtl.BlendFactor {
    return switch (c) {
        0 => .zero,
        1 => .one,
        2 => .source_color,
        3 => .one_minus_source_color,
        4 => .source_alpha,
        5 => .one_minus_source_alpha,
        6 => .destination_color,
        7 => .one_minus_destination_color,
        8 => .destination_alpha,
        9 => .one_minus_destination_alpha,
        10 => .source_alpha_saturated,
        else => error.InvalidArgument,
    };
}

pub fn blendOperationToMetal(o: u8) Error!mtl.BlendOperation {
    return switch (o) {
        0 => .add,
        1 => .subtract,
        2 => .reverse_subtract,
        3 => .min,
        4 => .max,
        else => error.InvalidArgument,
    };
}

test "depthFuncToMetal, cullModeToMetal, and RpsKey depth differentiation" {
    try std.testing.expectEqual(mtl.CompareFunction.always, try depthFuncToMetal(@backingInt(abi.DepthFunc.none)));
    try std.testing.expectEqual(mtl.CompareFunction.less, try depthFuncToMetal(@backingInt(abi.DepthFunc.less)));
    try std.testing.expectEqual(mtl.CompareFunction.less_equal, try depthFuncToMetal(@backingInt(abi.DepthFunc.less_equal)));
    try std.testing.expectEqual(mtl.CompareFunction.greater, try depthFuncToMetal(@backingInt(abi.DepthFunc.greater)));
    try std.testing.expectEqual(mtl.CompareFunction.greater_equal, try depthFuncToMetal(@backingInt(abi.DepthFunc.greater_equal)));
    try std.testing.expectEqual(mtl.CompareFunction.equal, try depthFuncToMetal(@backingInt(abi.DepthFunc.equal)));
    try std.testing.expectEqual(mtl.CompareFunction.always, try depthFuncToMetal(@backingInt(abi.DepthFunc.always)));
    try std.testing.expectError(error.InvalidArgument, depthFuncToMetal(7));

    // abi.CullMode has back=1, front=2; MTLCullMode has front=1, back=2.
    try std.testing.expectEqual(mtl.CullMode.none, try cullModeToMetal(@backingInt(abi.CullMode.none)));
    try std.testing.expectEqual(mtl.CullMode.back, try cullModeToMetal(@backingInt(abi.CullMode.back)));
    try std.testing.expectEqual(mtl.CullMode.front, try cullModeToMetal(@backingInt(abi.CullMode.front)));
    try std.testing.expectError(error.InvalidArgument, cullModeToMetal(3));

    const b = abi.Blend{ .src_rgb = 1, .src_a = 1, .dst_rgb = 0, .dst_a = 0, .op_rgb = 0, .op_a = 0 };
    const k_no_depth = RpsKey.init(.rgba8_unorm, false, false, b);
    const k_depth = RpsKey.init(.rgba8_unorm, true, false, b);
    const k_instanced = RpsKey.init(.rgba8_unorm, false, true, b);
    try std.testing.expect(!std.meta.eql(k_no_depth, k_depth));
    try std.testing.expect(!std.meta.eql(k_no_depth, k_instanced));
}
