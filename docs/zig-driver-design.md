# Zig `graphicsdriver` Backend Design (Plan A)

> Status: **Phase 1 + Phase 2 implemented** (opt-in via `GGFX_DRIVER=zig`, `GGFX_DRIVER_LIB`, or `GGFX_GRAPHICS_LIBRARY=zig|vulkan`). Go remains the default driver when unconfigured; browser (`js/wasm`) stays pure-Go WebGL.

## 1. Motivation & Scope

`ggfx` currently implements its GPU backends (`metal`, `directx` 11/12, `opengl`) in Go via `ebitengine/purego` and Win32 syscalls. While this avoids `cgo`, it carries significant complexity:

- Manual ABI workarounds for passing C/ObjC structs by value (e.g. `internal/graphicsdriver/metal/mtl/structarg_darwin_arm64.go`) and COM vtable bindings (`internal/graphicsdriver/directx/`).
- Dozens to hundreds of per-frame `purego` / syscall boundary crossings inside the driver hot path.
- High effort to add modern desktop backends (such as Vulkan on Linux, replacing OpenGL/GLFW quirks) or maintain native `PixelFormatA8` support uniformly.

**Plan A** moves **only the `internal/graphicsdriver` execution layer** into a Zig 0.17.1 C-ABI shared library (`libggfx_driver.{dylib,so,dll}`), loaded from pure Go via `purego`:

| Layer | Language | Responsibility |
|---|---|---|
| `ggfx`, `host`, `vector`, `remote` | Go | Public 2D/3D API, host lifecycle & surfaces, vector tessellation & hardware-scissored tiling, remote stream replay |
| `internal/render`, `internal/atlas`, `internal/graphicscommand` | Go | Frame lifecycle, pixel cache, mipmaps, texture atlas packing, draw-call merging, vertex/index/uniform batching |
| `internal/shader` (`gogpu/naga`) | Go | WGSL 2D/3D parsing, validation, uniform reflection, target codegen (MSL/HLSL/GLSL/SPIR-V) |
| `internal/graphicsdriver/zigdriver` | Go (thin adapter) | Pure-Go `purego` version-first loader, command-buffer & shared-arena encoder, handle lifecycle, sync round-trips |
| `libggfx_driver` (Metal / DX12 / Vulkan / Null) | **Zig 0.17.1** | Two-phase transactional command replay, 2D/3D GPU resource & pipeline management, swap chains & presentation |
| `internal/graphicsdriver/opengl` (WebGL) | Go (`js/wasm`) | Browser target stays pure-Go behind the same `graphicsdriver.Graphics` interface |

Keeping `atlas`, `graphicscommand`, `naga`, and `js/wasm` WebGL in Go lets the Zig backend drop in behind `graphicsdriver.Graphics` incrementally, with zero disruption to public APIs or WebAssembly builds.

---

## 2. Prerequisites (Go-Side Refactoring Before Implementation)

Before introducing the Zig driver, clean up the current `graphicsdriver` boundary:

1. **Consolidate side-channel type assertions** *(done in `internal/graphicsdriver/capabilities.go`)*: Optional `Graphics`, `Surface`, and `Image` capability interfaces (`MainThreadRunner`, `GLContextSetter`, `ESReporter`, `DirectCompositionReporter`, `OcclusionReporter`, `ForcedFrameFinisher`, `ContextCloser`, `FramebufferSizer`, `KeptSurface`, `KeptResetter`, `DamagedSurface`, `WindowStateSurface`, `ReadableSurface`, `UncommittedImage`) are named and documented in `internal/graphicsdriver`.
2. **Promote `Close()`, `Trim()`, and `Capabilities()` onto `Graphics`** *(done in `BC-3`)*: `Close() error`, `Trim() error`, and `Capabilities() DriverCapabilities` (`MaxImageSize`, `FlipsY`, `ClipSpaceDepthZeroToOne`, `NeedsClearingScreen`, `SupportsA8`, `Supports3D`) are required methods on `graphicsdriver.Graphics`. `render.Terminate()` separates render-thread context teardown (`ContextCloser.CloseContext()`, e.g. OpenGL) from caller-thread `driver.Close()` after the render thread stops, satisfying both GL thread-affinity and `ggfx_device_destroy` main-thread contracts.
3. **Shared driver conformance suite** *(done in `internal/graphicsdriver/drivertest`)*: Reusable contract tests verify capabilities, pixel round-trips (RGBA8 and A8), shader drawing, blend modes, scissor clipping, uniform version caching, `Trim()`, and idempotent `Dispose()` against any `graphicsdriver.Graphics`.
4. **Decouple `NewShader` from Go `*naga/ir.Module`** *(done via `graphicsdriver.ShaderDescriptor` + `ShaderSource`)*: `NewShader` accepts backend-ready compiled stage payloads (2D fragment + optional 3D custom vertex stage in MSL/HLSL/GLSL/SPIR-V source or bytecode + reflection metadata: `TextureCount`, `UniformDwordCount`, `FragmentReadsInternalUniforms`, `Is3D`, `VertexReadsUserUniforms`) so `internal/graphicsdriver/zigdriver` has zero dependency on `naga`.
5. **Typed native surface descriptors** *(done via `graphicsdriver.SurfaceDescriptor`)*: `NewSurface` takes a typed descriptor supporting `NSView`, `HWND`, X11 (`Display`, `Window`), Wayland (`Display`, `Surface`), WebGL `Canvas`, and `RemoteTarget`.
6. **Centralize `InternalImageSize` rounding & `InternalUniforms` POD layout** *(POD layout compile-time assertions added in `internal/graphicsdriver/capabilities.go`)*.
7. **Enforce strict thread-confinement contracts** *(driver races on `surfaces`, `damage`, and `Surface.Dispose` fixed in Wave 2)*.

---

## 3. Command Transport: Frame-Slot Ring of Linear Arenas

Instead of a raw byte-stream ring buffer (which suffers from wrap-around splitting of contiguous vertex/pixel arrays and mid-frame overflow/deadlock hazards), use a **2- or 3-slot frame ring where each slot owns growable linear arenas**:

```
Go (Producer)                                Zig (Consumer / GPU Driver)
┌──────────────────────────────────┐         ┌──────────────────────────────┐
│ Frame Slot Ring [0..N-1] (N=2|3) │         │                              │
│  Slot k:                         │ 1 FFI   │ ggfx_submit(dev, &batchDesc) │
│   ├─ cmds[]    (aligned opcodes) │ ──────► │   linear walk of cmds[]      │
│   ├─ vertices  ([]float32)       │  call/  │   zero-copy upload to GPU    │
│   ├─ indices   ([]uint32)        │  flush  │   state-cached draw loop     │
│   └─ payload[] (16B-aligned:     │         │   present damaged surfaces   │
│        pixels, uniforms, blobs)  │         │                              │
└──────────────────────────────────┘         └──────────────────────────────┘
```

### Why this layout works best for `ggfx`

- **Zero wrap-around copies**: Every vertex array, index array, uniform block, and `WritePixels` rect is guaranteed contiguous in memory, allowing direct `memcpy` into GPU staging/upload rings.
- **Arbitrary spike sizes**: Large frames (e.g., 4K texture uploads or high-density glyph batches) grow the slot's linear buffer cleanly and shrink back via `recent.Peak` across frames, avoiding fixed-ring overflow deadlocks.
- **1 FFI call per flush**: `commandQueue` already batches commands per frame (`BeginFrame` → record → `Flush`) and `FlushModePresent` is synchronous to prevent vsync latency. While `ggfx_submit` executes synchronously, Go can even pass the `commandQueue`'s existing `vertices` and `indices` pointers directly without copying them into a second buffer!
- **Reuse of `internal/graphicsdriver/remote` vocabulary**: The command stream closely mirrors `remote`'s proven opcodes (`SetVertices`, `NewImage`, `NewScreenImage`, `DisposeImage`, `NewShader`, `DisposeShader`, `WritePixels`, `DrawTriangles`, `SetDamage`, `Present`), minus cross-process untrusted validation overhead and with native-endian fixed-alignment POD structs.

### Wire / Memory Layout Rules (C ABI v3)

- All integers are native little-endian; all structs are Zig `extern struct` verified with comptime `@sizeOf` / `@offsetOf` assertions, C11 `_Static_assert` checks (`zig/tests/abi_check.c`), and matching Go compile-time layout tests (`TestABILayout`, `TestGoldenBatchV3`).
- **Handle model**:
  - **Images & Shaders**: Opaque `u32` IDs (`0` = none/null) managed by Go and recycled from a free list once the batch carrying their `OP_DISPOSE_*` command has been submitted (`idAllocator` in `graphics.go`). If a batch creating an image fails recoverably before commit, Zig rolls back the handle via `HandleUndo` and Go invalidates the uncommitted image (`CreateFailed() == true`) without recycling the ID prematurely. Shaders are not batched: ABI v3 has no `OP_NEW_SHADER`, `NewShader` calls `ggfx_create_shader` synchronously, so a shader is live natively once `NewShader` returns and no batch failure rolls it back (`zigdriver.Shader` has no `CreateFailed`). A shader that does not compile fails that `NewShader` alone; the open batch is untouched.
  - **Surfaces**: **64-bit generational tokens** (`((uint64_t)generation << 32) | (uint64_t)slot_id`, `generation >= 1`, `slot_id >= 1`) allocated by Zig's `SurfaceTable` in `ggfx_surface_create`, preventing stale-handle ABA across concurrent main-thread surface queries and render-thread `OP_DISPOSE_SURFACE`.
  - **No Go pointers are ever retained by Zig across calls.**
- **Shared GPU-mapped upload arena** (`ggfx_acquire_upload_arena`): Backends advertising `GGFX_CAP_SHARED_UPLOAD_ARENA` expose a persistently mapped GPU upload buffer to Go across batches (`arena_id` increases monotonically for the lifetime of the device, even across `ggfx_device_trim`). Go writes `WritePixels`, uniforms, **and `OP_SET_VERTICES` (`GGFX_VERTICES_SHARED_ARENA`, with 0 `runtime.Pinner` calls)** directly into `[batchStart:cursor]` in GPU-accessible memory. When the backend requires row-pitch alignment (e.g., 256 bytes on D3D12), Go lays out rows at `GgfxUploadArena.row_pitch_alignment` and records that alignment in `GgfxCmdWritePixels.hdr.aux`. On rotation, the backend allocates and maps the replacement buffer before retiring the old one; if rotation fails, the active shared arena mapping is preserved non-destructively while the oversized command falls back cleanly to Go-heap payload / `HOST_PTR` + `runtime.Pinner`.
- Command records in `cmds[]` are 8-byte aligned:

```c
typedef struct {
    uint8_t  op;       // GgfxOp enum (1..10)
    uint8_t  flags;    // e.g. GGFX_VERTICES_SHARED_ARENA, GGFX_IMAGE_FLAG_DEPTH
    uint16_t aux;      // e.g. pixel_format or write_pixels row_pitch_align
    uint32_t size;     // total record byte size (multiple of 8)
} GgfxCmdHeader;
```

Supported opcodes in `cmds[]`:
1. `OP_SET_VERTICES` — either `HOST_PTR` (`vertices_ptr`, `indices_ptr`) or `GGFX_VERTICES_SHARED_ARENA` (`arena_id`, `v_offset`, `v_bytes`, `i_offset`, `i_bytes`). Vertices are `GGFX_VERTEX_FLOAT_COUNT` (12) floats each; Pass 1 rejects any index `>= vertex_float_count / 12` with `GGFX_ERR_INVALID_ARGUMENT` instead of letting a Go-side index bug make the GPU fetch outside the vertex buffer. The check is one vectorized max over the indices per binding (draw ranges are already checked against `index_count`); 150k indices scan in about 6 µs. `HOST_PTR` records are always checked. Shared-arena records are checked only when the backend's `activeSharedArenaInfo().cpu_base` is set, i.e. its arena is cheap for the CPU to read: today only the null backend sets it, so on Metal, D3D12 and Vulkan the default shared path is not yet checked. Reading write-combined upload memory in Pass 1 would cost more than the check is worth, so a backend should set `cpu_base` only for CPU-cached arena memory (Metal shared storage; Vulkan `HOST_CACHED`; D3D12 write-back custom heaps).
2. `OP_NEW_IMAGE` — `id`, `width`, `height`, `internal_width`, `internal_height`, `pixel_format` (`aux`), optional `GGFX_IMAGE_FLAG_DEPTH` (`D32F` depth attachment)
3. `OP_NEW_SCREEN_IMAGE` — `surface_handle` (`u64`), `id`, `width`, `height`
4. `OP_DISPOSE_IMAGE` — `id`
5. `OP_DISPOSE_SHADER` — `id`
6. `OP_DISPOSE_SURFACE` — `surface_handle` (`u64`, ordered cleanly after screen image disposal)
7. `OP_WRITE_PIXELS` — `image_id`, `count`, followed by `count × { rect_i32[4], payload_offset, payload_len }`
8. `OP_DRAW_TRIANGLES` — `dst_id`, `shader_id`, `src_ids[4]`, `index_offset`, `region_count`, `blend[6]`, `internal_ver_u64`, `user_ver_u64`, `internal_offset`, `user_offset`, `user_dwords`, `render_state` (`depth_func`, `depth_write`, `cull_mode`), followed by `region_count × { rect_i32[4], index_count }`
9. `OP_SET_DAMAGE` — `surface_handle` (`u64`), `count` (`0xFFFFFFFF` = full), followed by `count × rect_i32[4]`
10. `OP_CLEAR_DEPTH` — `image_id`, `depth` (`f32` in `[0, 1]`), `rect_i32[4]`
11. `OP_SET_QUADS` (`GGFX_CAP_INSTANCED_QUADS`) — `quad_count`, then either `HOST_PTR` (`quads_ptr`) or `GGFX_QUADS_SHARED_ARENA` (`arena_id`, `offset`, `bytes`) of 48-byte `GgfxQuadInstance` records
12. `OP_DRAW_QUADS` (`GGFX_CAP_INSTANCED_QUADS`) — the `OP_DRAW_TRIANGLES` layout (`GgfxCmdDrawQuads`) counted in quads: `quad_offset`, followed by `region_count × { rect_i32[4], quad_count }`; the range must lie within the bound `quad_count`

---

## 4. C ABI v3 (`ggfx_driver.h` / Zig `export fn`)

Lifecycle, submission, and resource-management functions return a `GgfxStatus` (`0 = OK`, non-zero error code) and write human-readable diagnostics into a caller-supplied error buffer (`char* err_buf, size_t err_cap`), so no heap-allocated error strings cross the ABI. Lightweight queries and setters (`ggfx_abi_version`, `ggfx_device_set_main_thread_mode`, `ggfx_device_is_occluded`, `ggfx_surface_set_window_state`, `ggfx_surface_kept`, `ggfx_surface_reset_kept`, and `ggfx_debug_stats`) omit the error buffer.

```c
#define GGFX_DRIVER_ABI_VERSION 3u

uint32_t ggfx_abi_version(void);

// Lifecycle (main thread)
GgfxStatus ggfx_device_create(
    const GgfxDeviceOptions* opts,
    GgfxDevice** out_dev,
    GgfxDriverCaps* out_caps,
    char* err_buf, size_t err_cap);

GgfxStatus ggfx_device_destroy(
    GgfxDevice* dev,
    char* err_buf, size_t err_cap);

void ggfx_device_set_main_thread_mode(
    GgfxDevice* dev,
    uint32_t mode);

// Memory reclamation & hot path (render-serialized)
GgfxStatus ggfx_device_trim(
    GgfxDevice* dev,
    char* err_buf, size_t err_cap);

GgfxStatus ggfx_submit(
    GgfxDevice* dev,
    const GgfxBatch* batch,
    uint32_t flush_mode,             // 0=Intermediate, 1=EndFrame, 2=Present
    GgfxSubmitResult* out_res,
    char* err_buf, size_t err_cap);

GgfxStatus ggfx_acquire_upload_arena(
    GgfxDevice* dev,
    uint64_t min_bytes,
    GgfxUploadArena* out_arena,
    char* err_buf, size_t err_cap);

GgfxStatus ggfx_create_shader(
    GgfxDevice* dev,
    uint32_t shader_id,
    const GgfxShaderDesc* desc,      // 2D fragment + optional 3D vertex stage, flags
    char* err_buf, size_t err_cap);

GgfxStatus ggfx_read_pixels(
    GgfxDevice* dev,
    uint32_t image_id,
    const GgfxReadRegion* regions,
    uint32_t region_count,
    char* err_buf, size_t err_cap);

GgfxStatus ggfx_finish_forced_frame(
    GgfxDevice* dev,
    char* err_buf, size_t err_cap);

GgfxStatus ggfx_present_on_main_thread(
    GgfxDevice* dev,
    char* err_buf, size_t err_cap);

uint32_t ggfx_device_is_occluded(GgfxDevice* dev);

// Surface control (64-bit generational surface_handle)
GgfxStatus ggfx_surface_create(
    GgfxDevice* dev,
    const GgfxSurfaceDesc* desc,
    uint64_t* out_surface_handle,
    GgfxSurfaceCaps* out_caps,
    char* err_buf, size_t err_cap);

void ggfx_surface_set_window_state(
    GgfxDevice* dev,
    uint64_t surface_handle,
    uint32_t state_flags);           // bit0=live_resizing, bit1=fullscreen, bit2=hidden

uint32_t ggfx_surface_kept(
    GgfxDevice* dev,
    uint64_t surface_handle);

void ggfx_surface_reset_kept(
    GgfxDevice* dev,
    uint64_t surface_handle);

GgfxStatus ggfx_debug_stats(
    GgfxDevice* dev,
    GgfxDebugStats* out);
```

### Key ABI Safety Invariants

- **Version-first loader handshake**: Immediately after `dlopen` / `LoadLibrary`, Go resolves and invokes `ggfx_abi_version()` **before looking up any other symbol**. If the returned version differs from `GGFX_DRIVER_ABI_VERSION` (`3`), Go closes the library handle immediately without caching it and returns `ErrABIMismatch`. On the native side, `ggfx_device_create` also validates `opts->abi_version` before inspecting `struct_size` or touching `out_dev`/`out_caps`.
- **Two-phase transactional replay (`replayer.zig`)**: `ggfx_submit` first runs Pass 1 (`validateBatch`) across the entire command stream with zero backend mutations (verifying record alignment/sizes, handle liveness, `SHARED_ARENA` IDs/alignment/bounds, `HOST_PTR` overflow, image dimensions against `max_image_size`, blend/render-state enums, pixel region bounds, and active index counts) and pre-reserves `HandleUndo` capacity before Pass 2 begins. If Pass 2 encounters a recoverable error before GPU submission, `abortBatch()` and `HandleUndo.rollback()` destroy any uncommitted images created earlier in the batch and restore `prev_screen_image_id` infallibly (latching `GGFX_ERR_DEVICE_LOST` if rollback itself cannot complete cleanly).
- **Terminal device-lost state & teardown**: Whenever `root.zig` latches `device_lost` (physical GPU loss, uncertain post-submit/fence failure, or rollback failure), it preserves the underlying diagnostic message in `err_buf` and returns `GGFX_ERR_DEVICE_LOST` consistently so Go's `commandQueueManager` latches its permanent terminal state via `IsDeviceLost()`. If `ggfx_device_destroy` runs while GPU completion is uncertain and its checked idle wait fails with a non-device-lost error, teardown returns without destroying live GPU handles so in-flight GPU work never suffers use-after-free.
- **Rolled-back submissions (`BatchRolledBack`)**: A failed `ggfx_submit` loses all of its batch's draws, copies, pixel writes and image creations: Pass 1 rejects before any mutation, and a Pass 2 or `endBatch` failure discards the uncommitted command buffer (`abortBatch`) and destroys the batch's new images (`HandleUndo`). Only disposals Pass 2 already executed stay done, which is harmless as Go re-queues them idempotently. Its Go error (`submitError` in `errors.go`) reports `BatchRolledBack() == true` unless it is `GGFX_ERR_DEVICE_LOST`, which reports `IsDeviceLost()` instead. That holds for an early submission a command makes mid-flush (a payload split in `DrawTriangles` / `DrawQuads` / `WritePixels`) as for `End`, so graphicscommand invalidates the images written or copied by every command it had given the driver in the flush, not only those whose creation was rolled back. The flush `ReadPixels` makes before reading returns such an error too, but graphicscommand runs `ReadPixels` as a borrowed body whose error it does not settle yet, so a rolled-back write there is only caught if End also fails. Errors of other calls (`create_shader`, `read_pixels`, `present_on_main_thread` after a committed batch) report false; every `endBatch` commits its command buffer, so a failed `read_pixels` cannot discard a batch already acknowledged.
- **Known limitation: pipeline creation fails the batch**: Shader compilation is isolated (see above), but render pipeline state objects are created lazily during Pass 2, at the draw, keyed by shader, blend, target format and render state (Metal `getOrCreatePipeline` / `newRenderPipelineState`, DX12 `getOrCreatePso`, Vulkan `getOrCreatePipeline`). A shader that compiles but whose pipeline cannot be built (e.g. a vertex/fragment interface the backend rejects at link time) fails Pass 2, which rolls back the whole batch (Metal reports `GGFX_ERR_SHADER_COMPILE`; DX12 and Vulkan map the API result), every frame that draws with it, together with everything else in that batch. It cannot be moved out of the batch from Go, as the pipeline key is only known per draw; prevalidating at `NewShader` would need a native link check against a representative key.
- **Post-abort vertex rebinding & deferred disposals**: Any aborted batch (a failed `ggfx_submit` or `ggfx_read_pixels`), non-intermediate flush or `ggfx_device_trim` invalidates the active vertex/index and quad bindings (`Device.resetBatchBindings` in `root.zig`, the one place that clears them), so a subsequent draw must issue `OP_SET_VERTICES` / `OP_SET_QUADS` again or fail in Pass 1 with `GGFX_ERR_INVALID_ARGUMENT`. A submission Pass 1 rejects changes nothing, so it keeps the binding an earlier batch committed, though its own `OP_SET_VERTICES` never took effect; a draw after it, meant for the discarded vertices, would validate against the older ones. The Go adapter therefore enforces the rebind itself: after any failed `ggfx_submit`, `DrawTriangles` / `DrawQuads` fail with `ErrInvalidArgument` until `SetVertices` / `SetQuadInstances` is called again (`Graphics.verticesLost` / `quadsLost`), so such a draw fails alone instead of drawing the wrong geometry or failing the next batch. On the Go side, `Image.Dispose`, `Shader.Dispose`, and `Surface.Dispose` keep their native disposals pending until the carrying batch succeeds; on recoverable batch failure, Go re-queues those lifecycle disposals idempotently at the front of the next batch and withholds handle ID recycling until a batch carrying them succeeds.
- **Go GC pinning**: All Go-owned pointers in `GgfxBatch`, `GgfxCmdSetVertices`, `GgfxShaderDesc`, and `GgfxReadRegion` are valid only for the duration of the synchronous FFI call. Go pins `OP_SET_VERTICES` vertex/index backing arrays on the slot with `runtime.Pinner` (unpinned on slot reset after `ggfx_submit` returns) and keeps `GgfxBatch` / `GgfxReadRegion` / `GgfxShaderDesc` backing slices alive across `purego.SyscallN`. Zig never stores any pointer received from Go past function return.
- **Shared upload arena ownership**: For `ggfx_acquire_upload_arena`, ownership is reversed — the native backend owns the GPU-mapped memory and keeps it valid until the next successful `ggfx_acquire_upload_arena` rotation, `ggfx_device_trim`, or `ggfx_device_destroy`. Failed rotation preserves the existing shared mapping; `Trim()` clears Go's mapping before `ggfx_device_trim` and lazily re-acquires a fresh arena (with a strictly larger `arena_id`) on the next `Begin()` or `.intermediate` flush.
- **Upload memory bounds (Metal)**: After any successful submit, an arena grown past the default size by a large upload is rotated back to the default, so one spike does not pin a large arena. The Metal buffer pool rounds requests up to a power of two up to 4 MiB; larger requests are rounded to 1 MiB, reused only by requests of nearly the same size and kept at most 250 ms idle, and a large staging upload or readback gets a transient buffer released when its command buffer completes. Every pooled buffer also expires after 2 s idle by wall clock (the housekeeping thread evicts it even when no frames are drawn), on top of the 120-frame rule and the 64 MiB cap.
- **Command buffers per frame (Metal)**: Passes to different destinations, a screen's or offscreen images', share one command buffer; switching destinations commits nothing. A batch commits when a surface takes its drawable, if anything was encoded before it (that work runs on the GPU while the acquire waits for the display link), at its end, for a `readPixels`, for an upload arena rotation and every 512 encoders. A single-window frame therefore commits at most twice, however often it alternates between offscreen images and the screen.
- **Memory report (Metal)**: `ggfx_memory_stats` (any thread; an optional export a host looks up, absent from older libraries) fills `GgfxMemoryStats`: `MTLDevice.currentAllocatedSize`, the textures of live offscreen images, the textures of disposed images that a submission not yet reclaimed may still hold (an upper bound), the idle buffer pool, the buffers of submissions not yet reclaimed, the shared upload arena, the readback buffer, and the number of command buffers committed since the device was created (a batch that encodes nothing and has no drawable to present commits none). The render thread publishes the counts through atomics as images come and go and after each submission's reclamation, so the in-flight numbers are as of the last submission. Go surfaces it as `DebugInfo.Driver`. Two things it shows: submissions are reclaimed only by a later submission on the render thread, so the buffers of a frame's last submission and the record that carries its upload buffer past the last commit stay in flight while an app that stopped drawing stays visible, until it draws again or the host trims (measured 6 to 11 MiB after a heavy UI frame); and none of these counts include the OS GPU driver's own working pool. On Apple silicon that pool is some 17 blocks of 16 MiB (about 270 MB of "Owned physical footprint (unmapped) (graphics)" in `footprint`), appears with a process's first render pass, even an empty one into a 16x16 texture with no ggfx involved, is absent from `currentAllocatedSize`, and is given back one to two seconds after the last GPU work.
- **Compositor motion layers (Metal)**: a surface on the IOSurface swap chain shows `MotionLayer`s as Core Animation sublayers that the window server animates, so a window in which only they move submits nothing to the GPU. A layer is a rounded rectangle, a sprite (CPU pixels, tinted, named by ID and version so that they are read once), a flip book (frames of CPU pixels shown one at a time) or nothing, which is a group; it has a frame in physical pixels (in its parent's coordinates when it has one), an anchor in pixels from the frame's corner, a clip, and up to one `MotionTrack` for each of opacity, translate x/y, scale (both ways or each), rotate and, for a flip book, the frame that shows. A track is keyframes with times and per-segment easing (linear, step, cubic bezier), a duration, a repeat count (infinite included), alternate and hold; a track of one value is no animation but the layer's own value. The transform is scale, then rotation about the anchor (clockwise on the screen), then translation in the parent's axes. The list is the whole state and the z order; a parent comes before its children. A track's start is fixed when it is set: set again with the same shape and a start within 4 ms it goes on, so the caller may give the whole list every time. `ggfx_surface_motion_caps` and `ggfx_surface_set_motion_layers` (any thread; optional exports, as `ggfx_memory_stats` is, so the ABI version stays 3 and an older library shows none) take `GgfxMotionLayer`s with their `GgfxMotionTrack`s; the driver copies what it keeps before returning. With `GGFX_MOTION_COMMIT_NOW` the layers change at once in a CATransaction of their own, with no frame presented, which is how a value that follows a pointer is moved; otherwise they change in the CATransaction of the surface's next present, together with the frame under them. Content of the kind image (a ggfx image shown without a copy) is reserved and refused. The layer tree is the Go Metal driver's (`motion_macos.go`): a geometry-flipped root over the swap chain's layer, and per layer a clip layer and in it a content layer, kept by the layer's ID; a child's clip layer is in its parent's content layer. Animations are `CAKeyframeAnimation`s on `opacity` and the `transform.*` key paths, one per moving track, rebuilt only when the track's shape or start changes; a step is two keys at one time, and a step at the very end is taken a millionth short of it, because a held animation is evaluated just short of its end. Sprites are tinted into BGRA IOSurfaces of the swap chain's color space, which a layer shows as they are (keyed ones are cached, 32 of them, least recently used out first; unkeyed ones are known by a hash of their pixels). They were CGImages before: Core Animation draws a CGImage again in the app's process to convert its colors on the CPU and keeps that copy beside the image's own, which for a 1024x1024 sprite was 12 MB in the process where the surface is 4 MB, and their colors came out up to 3/255 from those of the same pixels drawn in a frame. A flip book (`MotionFrames`, `GGFX_MOTION_CONTENT_FRAMES`, capability `Frames`) is for what no transform moves, such as dashes that run along a path: up to 4096 frames of one size, which the driver lays in one image, a grid of the fewest columns that is no higher than wide and at most 8192 pixels a side, each frame with a pixel around it that repeats its edge so that a frame shown larger or smaller takes nothing from the frames beside it. The layer shows the part of the image that a frame is through `contentsRect`, counted from the top, and a track of the frame property (`MotionFrame`, `GGFX_MOTION_FRAME`) is a `CAKeyframeAnimation` on `contentsRect` whose calculation mode is discrete: the frame is the whole part of the track's value, so a track from 0 to the number of frames shows each for as long as the others, with times, steps, alternate, hold and repeat as any track has and no bezier. Go turns the track into the frames a pass shows and when (`MotionFrameKeys`), at most 1024 of them, and both drivers take that; the native one is handed the frames one by one (`GgfxMotionFrame`) and lays them out itself, by the same integer arithmetic. A book is kept once, as the tinted IOSurface its layers show, held by the pending layers that show it and found again by name (or by a hash of its pixels) in the last list set; it is not in the sprite cache, so a book that leaves the list is let go. Measured as above with six books of 100 frames of 130x50 pixels, each run through in 3.4 s while it fades: no command buffer after the last drawn frame, the GPU driver's pool down to 2.6 MB within two and a half seconds, and 16.5 MB of IOSurfaces for the six images of 924x780 pixels, with which the process is 21 to 25 MB larger than with nothing shown. A hidden window's swap chain lets the layers go with its buffers and shows them again, where they would be by then, with its first frame back. The earlier `NativeLoop`s (`ggfx_surface_supports_loops`, `ggfx_surface_set_loops`: a spinner, a pulsing placeholder, a hopping mark) are motion layers of one track that keeps its phase however late it is set again, and replace, and are replaced by, the list of motion layers. `zig/src/metal/motion.zig` holds it; Go reaches it through `graphicsdriver.MotionSurface` and `LoopedSurface`, and `internal/rendertest/motion_darwin_test.go` checks both drivers by the pixels a `CARenderer` draws of the layers at chosen times. Measured on Apple silicon with a 400x300 point window: after the last drawn frame the device commits no command buffer while a swaying group, a turning sprite, two blinking eyes and a blinking caret move and a dot is moved from the app ten times a second, and the OS GPU driver's pool goes from 291 MB to 2.6 MB within two and a half seconds, as it does for a window that shows nothing moving; a spinner drawn by the app every frame keeps the 291 MB.
- **Motion clip fades (Metal)** use a stationary `CAGradientLayer` mask on the clip layer. The content and its children move together through the mask. Each edge samples smoothstep over its inset in physical pixels. Opposite edges share a gradient, and the horizontal gradient masks the vertical one when both axes fade. The driver reuses the mask while the insets and clip size in pixels and points stay the same. `GGFX_MOTION_CAPS_CLIP_FADE` signals support for the 144-byte `GgfxMotionLayer` with four trailing floats in top, bottom, left, right order. The driver also accepts the original 128-byte stride with zero fades. Go uses that stride with older drivers and refuses requests for fades on them.
- **No Zig → Go callbacks on the hot path**: Avoid `purego.NewCallback` re-entrancy into Go during rendering. On macOS, Zig uses `dispatch_sync_f(dispatch_get_main_queue(), ...)` directly when Metal needs a main-thread layer update during live resize, or performs main-thread surface operations during explicit `ggfx_surface_*` calls from Go's main thread.

---

## 5. Backend Strategy in Zig 0.17.1

| Platform | Primary Zig Backend | Notes |
|---|---|---|
| macOS (`arm64`, `amd64`) | **Metal** | Direct ObjC runtime / Metal bindings; `MTLStorageModeShared` on unified memory, `MTLStorageModeManaged` on discrete GPUs; native `R8Unorm` + `RRRR` swizzle for `PixelFormatA8`; full 3D (`Depth32Float`, `clearDepth`, `MTLDepthStencilState` cache, 3D CCW / 2D CW winding & cull); FIFO `ResourceRing` buffer pool & `trim()`; lock-safe `IOSurface` swap chain. |
| Windows (`amd64`, `arm64`) | **Direct3D 12** | Single `DIRECT` command list with `readySlot()` + monotonic `timeline_fence` retirement, 256-byte row-pitched shared upload arena (with VB/IB support), root CBVs (`b0`/`b1` `VISIBILITY_ALL`), native `DXGI_FORMAT_R8_UNORM` A8, full 3D (`D32_FLOAT` DSV pool, `ClearDepthStencilView` HiZ fast-clear, PSO depth/cull/winding), `trim()`, DirectComposition/HWND swap chains. |
| Linux (`amd64`, `arm64`) | **Vulkan** | First-class native backend using X11/Wayland surface descriptors from `ggwd`; `readySlot()` + monotonic `submission_serial` tracking for shared chunks and deferred destructions; native `VK_FORMAT_R8_UNORM` A8; full 3D (`VK_FORMAT_D32_SFLOAT` probed at init, `vkCmdClearAttachments`, PSO depth/cull/winding); `CopyBatcher` & `trim()`. |
| Browser (`js/wasm`) | **Go WebGL** (unchanged) | Stays in Go (`internal/graphicsdriver/opengl`) — no shared library in browsers. |

---

## 6. Build, `purego` Loading & Distribution

### Building with Zig 0.17.1

Pin Zig `0.17.1` in CI and local build scripts (`zig/` directory or companion module):

```sh
zig build -Dtarget=aarch64-macos       -Doptimize=ReleaseFast
zig build -Dtarget=x86_64-macos        -Doptimize=ReleaseFast
zig build -Dtarget=x86_64-windows-gnu  -Doptimize=ReleaseFast
zig build -Dtarget=aarch64-windows-gnu -Doptimize=ReleaseFast
zig build -Dtarget=x86_64-linux-gnu    -Doptimize=ReleaseFast
zig build -Dtarget=aarch64-linux-gnu   -Doptimize=ReleaseFast
# Or build all six desktop targets at once:
zig build cross -Doptimize=ReleaseFast
```

Development and CI test builds should also run `-Doptimize=Debug` / `-Doptimize=ReleaseSafe` with Zig's leak-detecting allocator checked in `ggfx_device_destroy`.

### Library Discovery Order in Go (`internal/graphicsdriver/zigdriver`)

1. An exact path: the `GGFX_DRIVER_LIB` environment variable (useful for `go test` and local dev), else the path linked into `zigdriver.LibraryPath` (a relative one is taken from the executable's directory). A failure here is terminal.
2. The library embedded by the `ggfxzig` build tag, written to the user's cache directory.
3. Next to the running executable / macOS `.app/Contents/Frameworks/libggfx_driver.dylib` (recommended for production desktop apps such as `ggui`).
4. System library search path, by file name:
   - macOS: `dlopen("libggfx_driver.dylib")`. A leaf name is also searched for in the current working directory, and a library's constructors run before `ggfx_abi_version` can be checked, so a library planted in the directory a program is started from would run code in it. A hash pin (below) closes this: with a pin, this step is skipped.
   - Linux: `dlopen("libggfx_driver.so")` through the ld.so search path. ld.so does not search the current directory for a bare name unless `LD_LIBRARY_PATH` contains an empty or `.` entry.
   - Windows: `LoadLibraryEx("ggfx_driver.dll")` limited to the application directory and System32 (`LOAD_LIBRARY_SEARCH_APPLICATION_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32`).

#### Library hash pin

A program that loads the library from a file (`ggfxnoembed`, `GGFX_DRIVER_LIB`, or the search) can pin it to a SHA-256 digest at link time:

```sh
go build -tags ggfxzig,ggfxnoembed -ldflags "\
  -X github.com/ironpark/ggfx/internal/graphicsdriver/zigdriver.LibraryPath=lib/libggfx_driver.so \
  -X github.com/ironpark/ggfx/internal/graphicsdriver/zigdriver.LibrarySHA256=$(sha256sum lib/libggfx_driver.so | cut -d' ' -f1)"
```

Without a linked pin, `GGFX_DRIVER_LIB_SHA256` sets one; the linked pin always wins, so the environment cannot replace it. With a pin:

- Every candidate except the embedded library must be a file path (a bare name resolved through the loader's search path could load a different file than the one hashed, so it is skipped). Relative paths are made absolute once, and that same string is hashed and opened.
- The file is read and hashed **before** `dlopen` / `LoadLibraryEx`; a mismatch fails with `ErrLibraryHashMismatch` and the library is never opened, so none of its code runs. A malformed pin (not 64 hex digits) fails every load.
- The embedded library is exempt: it is part of the program, and the extracted file is compared byte for byte with the embedded copy before use.

Limitations: hashing and opening are two steps on the same path, so a process that can write the file or its directory between them can swap the library (TOCTOU); keep it in a directory only its owner can write. Hashing an open descriptor and loading `/proc/self/fd/N` would only stop a rename, not an in-place rewrite of the same file, so it is not done. On macOS `DYLD_LIBRARY_PATH` can redirect even a full path to a same-named file elsewhere; the pin, like every other check here, assumes a trusted environment (the Hardened Runtime strips `DYLD_*` variables).

### Build Tags and the Embedded Library

| Build | Default driver | Where the library comes from |
|---|---|---|
| no tag | Go | Not used, unless the environment selects the Zig driver; then steps 1, 3 and 4 above. |
| `-tags ggfxzig` | Zig | Embedded in the program (step 2), unless step 1 names another. |
| `-tags ggfxzig,ggfxnoembed` | Zig | Steps 1, 3 and 4: the program ships the library itself. |

`GGFX_DRIVER=go` chooses the Go driver whatever the tags, and a Zig driver that fails to start still falls back to the Go driver unless `GGFX_DRIVER_STRICT=1`.

The embedded library is the ReleaseFast, stripped build, gzip-compressed: ~80–125 KB per platform. It is embedded for the platform being built only. On first use it is written to `<user cache dir>/ggfx/driver-<hash of the library>/` and loaded from there; a file already there with the same bytes is reused, and a temporary directory stands in when the cache directory cannot be written.

A release has the libraries for all six platforms. They are not committed on `main`: in a checkout, build them with Zig 0.17.1, or `-tags ggfxzig` fails to compile for want of the file.

```sh
./scripts/build-zig-prebuilt.sh                 # the host platform
./scripts/build-zig-prebuilt.sh --all           # every platform
go generate ./internal/graphicsdriver/zigdriver # the same as the first
```

With `ggfxnoembed`, the path can be fixed when the program is linked instead of left to the search. A relative path is taken from the directory of the executable:

```sh
go build -tags ggfxzig,ggfxnoembed \
  -ldflags "-X github.com/ironpark/ggfx/internal/graphicsdriver/zigdriver.LibraryPath=lib/libggfx_driver.so"
```

> **Packaging note**: Embedding suits development and unsigned tools. A signed production build should use `ggfxnoembed` and ship the library in its bundle: loading a library written to the cache directory is refused under macOS's Hardened Runtime library validation and can draw Windows Defender false positives.

### Releasing

The `Release` workflow (`.github/workflows/release.yml`) is started by hand with a version. It builds the libraries for every platform from the commit it runs on, commits them on top of that commit, tags the result and publishes a GitHub release with the libraries attached. The commit with the libraries is reachable from the tag only, so `main` carries no binaries while `go get github.com/ironpark/ggfx@<version>` has them.

Verify `ggfx_abi_version() == GGFX_DRIVER_ABI_VERSION` immediately after loading; fail cleanly with a clear error (or fall back to a Go driver when configured) on mismatch.

---

## 7. Implemented Architecture & Usage

### Summary of Implementation

- **C ABI v3 (`zig/include/ggfx_driver.h`)**: 17 exported flat-C functions (`ggfx_abi_version`, `ggfx_device_create`, `ggfx_device_destroy`, `ggfx_device_set_main_thread_mode`, `ggfx_device_trim`, `ggfx_submit`, `ggfx_acquire_upload_arena`, `ggfx_create_shader`, `ggfx_read_pixels`, `ggfx_finish_forced_frame`, `ggfx_present_on_main_thread`, `ggfx_device_is_occluded`, `ggfx_surface_create`, `ggfx_surface_set_window_state`, `ggfx_surface_kept`, `ggfx_surface_reset_kept`, `ggfx_debug_stats`) verified by Zig comptime layout checks, `zig cc -std=c11` `_Static_assert` checks (`zig/tests/abi_check.c`), Go `TestABILayout` / `TestGoldenBatchV3`, and Zig's cross-language `@embedFile("golden/batch_v3.bin")` replay test.
- **Zero-allocation Go FFI (`internal/graphicsdriver/zigdriver`)**: Resolves `ggfx_abi_version` first, then the remaining 16 ABI v3 symbols via `purego.Dlsym` (Unix) / `windows.GetProcAddress` (Windows), and invokes them directly with `purego.SyscallN`. With `GGFX_VERTICES_SHARED_ARENA`, steady-state `Begin`/`SetVertices`/`DrawTriangles`/`End` runs at **0 allocs/op and 0 `runtime.Pinner` calls**.
- **Zig Backends (`zig/src/`)**: Two-phase transactional replayer (`Pass 1` preflight + `Pass 2` `HandleUndo`), 64-bit generational `SurfaceTable`, dense handle tables, and pipeline/uniform-version state cache driving:
  - **Metal** (macOS `arm64`/`amd64`): native `R8Unorm` A8 swizzle, unified-memory shared textures, full 3D (`Depth32Float`, `clearDepth`, depth/cull/winding), FIFO `ResourceRing` 64-bucket `BufferPool` & `trim()`, IOSurface swap chain, and configurable main-thread presentation (`inline`, `deferred` via `MainThreadRunner`, or `dispatch` via `GGFX_ZIG_METAL_DISPATCH=1`).
  - **Direct3D 12** (Windows `amd64`/`arm64`): single `DIRECT` command list with `readySlot()` + monotonic `timeline_fence`, persistently mapped upload ring & shared vertex/pixel arena, WARP software fallback (`GGFX_DIRECTX=warp`), native `R8_UNORM` A8, full 3D (`D32_FLOAT` DSV pool, HiZ fast-clear, root CBVs), `trim()`, and DirectComposition/HWND swap chains.
  - **Vulkan** (Linux `amd64`/`arm64`): X11 and Wayland swap chains, `readySlot()` + monotonic `submission_serial` tracking, native `VK_FORMAT_R8_UNORM` A8, full 3D (`VK_FORMAT_D32_SFLOAT`, `vkCmdClearAttachments`), infallible pre-reserved `MemoryAllocator.free`, `CopyBatcher`, `trim()`, and software testing via Mesa `lavapipe`.
    - **Swap chain contract** (`zig/src/vulkan/swapchain.zig`): the first screen draw of a frame acquires lazily. A skipped acquire (hidden, zero extent, or a 50 ms acquire timeout) is latched per frame (`completed_frames`), so later screen draws of that frame skip without acquiring again and no partially drawn frame is presented. The swapchain is rebuilt when it is missing, flagged `OUT_OF_DATE`/`SUBOPTIMAL`, or the requested size differs from the size it was *built for* (not the clamped/compositor extent, so Wayland resizes and sizes requested while hidden take effect without a rebuild every frame). An image acquired and drawn this frame is never dropped by a mid-frame rebuild for a merely suboptimal swapchain; that rebuild happens at the next acquire after present. Composite alpha is always a supported bit (transparent: `PRE_MULTIPLIED` only; opaque: `OPAQUE` > `INHERIT` > `PRE_MULTIPLIED` > `POST_MULTIPLIED`).
    - **Unpresented images**: on `.end_frame` (and for surfaces hidden at present) an image whose acquire semaphore a submit already waited on stays acquired for the next frame, which clears it again; no idle wait or rebuild. If `vkQueuePresentKHR` fails with out-of-memory, the image is dropped and the next acquire rebuilds the swapchain after an idle wait, retiring its possibly still signaled render semaphores.
    - **Abort after acquire is recoverable** (§0.1 of `docs/multilayer-remediation-plan.md`): swapchain-image bookkeeping changed by recording (image layout, `cleared`, `drawn`) goes through an undo log (`sc_undo`) next to the offscreen layout log and is restored by `abortBatch`. An acquire that no submit waited on is discarded (`vkDeviceWaitIdle`, acquire semaphore recreated unsignaled per VUID-01286, swapchain rebuilt on the next acquire). Only a failed idle wait, or a failed/uncertain `vkQueueSubmit`, latches device lost.
  - **Null** (`-Dbackend=null` / `zig build test`): deterministic software replayer (2D + 3D/Depth + `trim()`), OOM fault-injection target, and allocator leak checker used in unit, fuzz, and conformance testing.

### Opt-in Runtime Configuration

| Environment Variable | Effect |
|---|---|
| `GGFX_DRIVER=zig` | Opt in to the Zig driver (falls back to Go driver on failure unless `GGFX_DRIVER_STRICT=1`). Set `GGFX_DRIVER=go` to force Go even if `GGFX_DRIVER_LIB` is set or the program is built with `-tags ggfxzig`. |
| `GGFX_DRIVER_LIB=/path/to/lib` | Explicit shared-library path override; enables the Zig driver automatically unless `GGFX_DRIVER=go`. |
| `GGFX_DRIVER_STRICT=1` | Fail with an error instead of falling back to the Go driver when Zig initialization fails. |
| `GGFX_GRAPHICS_LIBRARY=zig\|vulkan` | Select the Zig driver (or specifically the Linux Vulkan backend via Zig). |
| `GGFX_DRIVER_DEBUG=1` | Enable backend validation/debug layers (Metal/D3D12/Vulkan). |
| `GGFX_DRIVER_SLOTS=2\|3` | Configure command arena ring slot count (default: `2`). |

### Benchmarking

Build the ReleaseFast shared library and compare Go vs. Zig driver latency and allocations (`internal/graphicsdriver/zigdriver` and `internal/rendertest`, printing `benchstat` diffs when installed):

```sh
./scripts/bench-zig.sh        # default -count=5
./scripts/bench-zig.sh 10     # custom iteration count
```

### Testing the Vulkan Backend Without a Linux Host

Cross-compile the driver and the `zigdriver` tests and run them on Mesa's lavapipe (software Vulkan) in a Linux container. Presenting to a surface is not covered, as the container has no window system:

```sh
./scripts/test-zig-vulkan-docker.sh               # all zigdriver tests
./scripts/test-zig-vulkan-docker.sh --validate    # enable VK_LAYER_KHRONOS_validation + sync validation
./scripts/test-zig-vulkan-docker.sh -test.v -test.run TestDriverConformance
```

The script builds with `-Dalloc-trace-frames=0`, which stops the debug allocator from recording allocation stack traces. Zig 0.17.1's unwinder panics and then hangs in sandboxed container runtimes whose vDSO has a wrapping load address; leak detection and safety checks stay on.

### Rollout Status

1. **Phase 0 — Go Refactoring**: Complete (`capabilities.go`, `BC-3` `Graphics` lifecycle/capabilities, `drivertest`, `ShaderDescriptor`, `SurfaceDescriptor`, thread-confinement fixes).
2. **Phase 1 — ABI & macOS Metal**: Complete (`zig/include/ggfx_driver.h`, `internal/graphicsdriver/zigdriver`, Metal backend, 0-alloc `purego.SyscallN` hot path).
3. **Phase 2 — Windows DX12 & Linux Vulkan**: Complete (shared Zig replayer with DX12, Vulkan, and Null backends; CI coverage in `.github/workflows/test.yml`).
4. **Phase 3 — C ABI v3, Full 3D/Depth, Shared Vertex Arena & End-to-End `Trim()` (`v0.6.0`)**: Complete (`GGFX_DRIVER_ABI_VERSION = 3u`, 2-phase transactional replayer + `HandleUndo`, 64-bit generational `SurfaceTable`, 0-`Pinner` `SHARED_ARENA` vertices, first-class 3D/Depth across Metal/DX12/Vulkan, and end-to-end `Trim()`).
5. **Phase 4 — Re-evaluate Plan B**: Deferred until real `ggui` workload profiling indicates Go CPU/GC overhead in `graphicscommand`, `atlas`, or `vector` is a primary bottleneck.
