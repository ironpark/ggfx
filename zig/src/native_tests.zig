//! Test root for native backend unit tests that `zig build test` runs on the host.
//!
//! These modules are only reachable from `root.zig` when the matching OS backend is selected
//! (`null_backend == false`), so the null-backend test binary never analyzes them. This root
//! pulls them in directly: the Metal modules on a macOS host, the whole D3D12 backend on a
//! Windows host, and the D3D12 modules whose tests exercise plain structs and algorithms
//! without calling or linking any Win32/D3D12 API on any host where their COM vtable types
//! (`callconv(.winapi)`) can be compiled.
const builtin = @import("builtin");

/// `callconv(.winapi)` lowers to the target's Windows calling convention: compilable on Windows
/// and on x86_64 (the Microsoft x64 convention), but not for non-Windows AArch64 targets.
const winapi_types_compile = builtin.os.tag == .windows or builtin.cpu.arch == .x86_64;

test {
    if (builtin.os.tag == .macos) {
        _ = @import("metal/buffers.zig");
        _ = @import("metal/pipeline.zig");
        _ = @import("metal/surface.zig");
        _ = @import("metal/motion.zig");
        _ = @import("metal/objc.zig");
        _ = @import("metal/layer_surface.zig");
        _ = @import("metal/backend.zig");
    }
    // Plain chunk bookkeeping with no Windows types: runs on every host.
    _ = @import("dx12/ring_space.zig");
    if (builtin.os.tag == .windows) {
        // Pulls in com/dxgi/d3d12/descriptors/upload/swapchain/pipeline via its test block.
        _ = @import("dx12/backend.zig");
    } else if (winapi_types_compile) {
        _ = @import("dx12/dcomp.zig");
        _ = @import("dx12/descriptors.zig");
        _ = @import("dx12/upload.zig");
        _ = @import("dx12/pipeline.zig");
        _ = @import("dx12/swapchain.zig");
    }
}
