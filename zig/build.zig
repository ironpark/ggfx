const std = @import("std");

const BackendOpt = enum {
    auto,
    null,
};

const cross_targets = [_]std.Target.Query{
    .{ .cpu_arch = .aarch64, .os_tag = .macos },
    .{ .cpu_arch = .x86_64, .os_tag = .macos },
    .{ .cpu_arch = .x86_64, .os_tag = .windows, .abi = .gnu },
    .{ .cpu_arch = .aarch64, .os_tag = .windows, .abi = .gnu },
    .{ .cpu_arch = .x86_64, .os_tag = .linux, .abi = .gnu },
    .{ .cpu_arch = .aarch64, .os_tag = .linux, .abi = .gnu },
};

fn addDriverLibrary(
    b: *std.Build,
    target: std.Build.ResolvedTarget,
    optimize: std.builtin.OptimizeMode,
    null_backend: bool,
    alloc_trace_frames: usize,
    strip: ?bool,
) *std.Build.Step.Compile {
    const os = target.result.os.tag;
    const opts = b.addOptions();
    opts.addOption(bool, "null_backend", null_backend);
    opts.addOption(usize, "alloc_trace_frames", alloc_trace_frames);

    const mod = b.createModule(.{
        .root_source_file = b.path("src/root.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = (os == .macos or os == .linux),
        .pic = true,
        .strip = strip,
    });
    mod.addOptions("build_options", opts);

    return b.addLibrary(.{
        .linkage = .dynamic,
        .name = "ggfx_driver",
        .root_module = mod,
        .use_llvm = true,
    });
}

pub fn build(b: *std.Build) void {
    const target = b.standardTargetOptions(.{});
    const optimize = b.standardOptimizeOption(.{});
    const backend_opt = b.option(
        BackendOpt,
        "backend",
        "auto = OS native, null = test backend",
    ) orelse .auto;
    const alloc_trace_frames = b.option(
        usize,
        "alloc-trace-frames",
        "Stack frames the debug allocator records per allocation in Debug and ReleaseSafe builds; 0 records none (default: 8)",
    ) orelse 8;
    const strip = b.option(
        bool,
        "strip",
        "Omit debug information from the driver library (default: the optimize mode's)",
    );

    const lib = addDriverLibrary(b, target, optimize, backend_opt == .null, alloc_trace_frames, strip);
    b.installArtifact(lib);

    // Test step: always uses null backend + runs C ABI static assertions.
    const test_step = b.step("test", "Run Zig unit tests (null backend, host-native backend units) and C ABI header check");

    const test_opts = b.addOptions();
    test_opts.addOption(bool, "null_backend", true);
    test_opts.addOption(usize, "alloc_trace_frames", alloc_trace_frames);

    const host_os = target.result.os.tag;
    const link_libc_host = (host_os == .macos or host_os == .linux);

    const src_mod = b.createModule(.{
        .root_source_file = b.path("src/root.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = link_libc_host,
    });
    src_mod.addOptions("build_options", test_opts);

    const root_tests = b.addTest(.{
        .root_module = src_mod,
        .use_llvm = true,
    });
    test_step.dependOn(&b.addRunArtifact(root_tests).step);

    const test_files = [_][]const u8{
        "tests/replayer_test.zig",
        "tests/handles_test.zig",
        "tests/alloc_test.zig",
    };
    for (test_files) |tf| {
        const tm = b.createModule(.{
            .root_source_file = b.path(tf),
            .target = target,
            .optimize = optimize,
            .link_libc = link_libc_host,
        });
        tm.addOptions("build_options", test_opts);
        tm.addImport("ggfx", src_mod);

        const unit_test = b.addTest(.{
            .root_module = tm,
            .use_llvm = true,
        });
        test_step.dependOn(&b.addRunArtifact(unit_test).step);
    }

    // Native backend unit tests (Metal on macOS, D3D12 on Windows, and platform-independent
    // D3D12 descriptor/upload/pipeline/swap-chain struct tests on every host). These modules are
    // only reachable from `root.zig` with `null_backend == false`, so they get their own root.
    const native_test_opts = b.addOptions();
    native_test_opts.addOption(bool, "null_backend", false);
    native_test_opts.addOption(usize, "alloc_trace_frames", alloc_trace_frames);
    const native_mod = b.createModule(.{
        .root_source_file = b.path("src/native_tests.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = link_libc_host,
    });
    native_mod.addOptions("build_options", native_test_opts);
    const native_tests = b.addTest(.{
        .root_module = native_mod,
        .use_llvm = true,
    });
    const run_native_tests = b.addRunArtifact(native_tests);
    // Whether these tests can run, and whether they may be skipped (GGFX_DX12_STRICT), depends on more than
    // the files, so a cached result says nothing.
    run_native_tests.has_side_effects = true;
    test_step.dependOn(&run_native_tests.step);

    // Vulkan pure algorithm, OOM, reference-grid, and mock WSI failure-injection tests.
    // Runs on every host (macOS/Linux/Windows) without requiring libvulkan.
    // Shared leaf headers are projected into an isolated module so `vulkan_mod` can test
    // `src/vulkan/*` directly without colliding with `src/backend.zig` in `src_mod`.
    const vulkan_test_opts = b.addOptions();
    vulkan_test_opts.addOption(bool, "null_backend", true);
    vulkan_test_opts.addOption(usize, "alloc_trace_frames", alloc_trace_frames);
    vulkan_test_opts.addOption(bool, "vulkan_standalone", true);

    const vk_shared_wf = b.addWriteFiles();
    _ = vk_shared_wf.addCopyFile(b.path("src/abi.zig"), "abi.zig");
    _ = vk_shared_wf.addCopyFile(b.path("src/errors.zig"), "errors.zig");
    _ = vk_shared_wf.addCopyFile(b.path("src/vertex_cache.zig"), "vertex_cache.zig");
    _ = vk_shared_wf.addCopyFile(b.path("src/dynlib.zig"), "dynlib.zig");
    _ = vk_shared_wf.addCopyFile(b.path("src/sync.zig"), "sync.zig");
    _ = vk_shared_wf.addCopyFile(b.path("src/upload_arena.zig"), "upload_arena.zig");
    const vk_shared_root = vk_shared_wf.add("shared.zig",
        \\pub const abi = @import("abi.zig");
        \\pub const errors = @import("errors.zig");
        \\pub const vertex_cache = @import("vertex_cache.zig");
        \\pub const dynlib = @import("dynlib.zig");
        \\pub const sync = @import("sync.zig");
        \\pub const upload_arena = @import("upload_arena.zig");
        \\
    );

    const vk_shared_mod = b.createModule(.{
        .root_source_file = vk_shared_root,
        .target = target,
        .optimize = optimize,
        .link_libc = link_libc_host,
    });

    const vulkan_mod = b.createModule(.{
        .root_source_file = b.path("src/vulkan/test_exports.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = link_libc_host,
    });
    vulkan_mod.addOptions("build_options", vulkan_test_opts);
    vulkan_mod.addImport("ggfx", vk_shared_mod);

    const vulkan_algo_mod = b.createModule(.{
        .root_source_file = b.path("tests/vulkan_algo_test.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = link_libc_host,
    });
    vulkan_algo_mod.addOptions("build_options", vulkan_test_opts);
    vulkan_algo_mod.addImport("ggfx", vk_shared_mod);
    vulkan_algo_mod.addImport("vulkan", vulkan_mod);

    const vulkan_algo_test = b.addTest(.{
        .root_module = vulkan_algo_mod,
        .use_llvm = true,
    });
    test_step.dependOn(&b.addRunArtifact(vulkan_algo_test).step);

    // C header _Static_assert verification via `zig cc`.
    const c_abi_check = b.addSystemCommand(&.{
        b.graph.zig_exe,
        "cc",
        "-std=c11",
        "-Wall",
        "-Wextra",
        "-Werror",
        "-c",
        "-Iinclude",
    });
    c_abi_check.addFileInput(b.path("include/ggfx_driver.h"));
    c_abi_check.addFileArg(b.path("tests/abi_check.c"));
    c_abi_check.addArg("-o");
    _ = c_abi_check.addOutputFileArg("abi_check.o");
    test_step.dependOn(&c_abi_check.step);

    // Cross-compilation verification step across all 6 desktop targets.
    const cross_step = b.step("cross", "Build dynamic library for all 6 desktop targets");
    for (cross_targets) |query| {
        const resolved = b.resolveTargetQuery(query);
        const cross_lib = addDriverLibrary(b, resolved, optimize, backend_opt == .null, alloc_trace_frames, strip);
        const triple = query.zigTriple(b.allocator) catch @panic("OOM");
        const install = b.addInstallArtifact(cross_lib, .{
            .dest_dir = .{
                .override = .{
                    .custom = b.fmt("cross/{s}", .{triple}),
                },
            },
        });
        cross_step.dependOn(&install.step);
    }
}
