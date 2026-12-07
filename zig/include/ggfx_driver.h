/* ggfx_driver.h — C ABI contract for the ggfx Zig graphics driver (ABI v2).
 *
 * 64-bit little-endian only (amd64 / arm64).
 * All exported functions use pointer and scalar arguments only (purego compatible).
 * The driver never retains Go/caller pointers after an API call returns.
 *
 * =============================================================================
 * Threading Contract
 * =============================================================================
 * Every exported entry point belongs to exactly one of three thread-affinity
 * categories. Violating these rules is undefined behavior.
 *
 * 1. Main / host thread only (platform UI / windowing thread):
 *    - ggfx_device_create
 *    - ggfx_device_destroy          (must be called only after the render thread
 *                                    has drained all pending work and exited;
 *                                    no other API calls may be in flight)
 *    - ggfx_surface_create
 *    - ggfx_present_on_main_thread
 *
 * 2. Any-thread safe (internally synchronized via atomics or mutexes):
 *    - ggfx_abi_version             (pure constant query; lock-free)
 *    - ggfx_device_set_main_thread_mode
 *    - ggfx_device_is_occluded
 *    - ggfx_surface_set_window_state
 *    - ggfx_surface_kept
 *    - ggfx_debug_stats
 *
 * 3. Render thread single-serialized only (caller must serialize all calls
 *    onto the single render thread):
 *    - ggfx_submit
 *    - ggfx_acquire_upload_arena
 *    - ggfx_create_shader
 *    - ggfx_read_pixels
 *    - ggfx_finish_forced_frame
 *
 *    Surface resize (GGFX_OP_NEW_SCREEN_IMAGE) and surface disposal
 *    (GGFX_OP_DISPOSE_SURFACE) are NEVER executed via direct host-thread calls;
 *    they execute exclusively in FIFO order inside the render thread's
 *    ggfx_submit command stream.
 *
 * =============================================================================
 * Failure Taxonomy & State Invariants
 * =============================================================================
 * Driver errors fall into two strictly separated classes:
 *
 * 1. Terminal (Device-Lost — GGFX_ERR_DEVICE_LOST):
 *    - Triggered by physical GPU removal (e.g. DXGI_ERROR_DEVICE_REMOVED /
 *      VK_ERROR_DEVICE_LOST), post-submission GPU fence/idle wait failure, or
 *      any commit error where partial GPU execution is uncertain.
 *    - The driver permanently latches the device into an atomic lost state.
 *    - Once latched, every subsequent status-returning entry point (except
 *      ggfx_device_destroy and ggfx_debug_stats) immediately returns
 *      GGFX_ERR_DEVICE_LOST with no side effects and without mutating output
 *      structs; void/query functions become no-ops or return 0.
 *    - Only ggfx_device_destroy is valid for teardown.
 *
 * 2. Recoverable (Non-Terminal):
 *    - Includes GGFX_ERR_OUT_OF_MEMORY, GGFX_ERR_SURFACE_LOST,
 *      GGFX_ERR_MALFORMED_BATCH, GGFX_ERR_INVALID_ARGUMENT,
 *      GGFX_ERR_UNKNOWN_HANDLE, GGFX_ERR_DUPLICATE_HANDLE,
 *      GGFX_ERR_SHADER_COMPILE, and GGFX_ERR_UNSUPPORTED.
 *    - Does NOT latch device-lost; the device remains usable for subsequent
 *      calls and frames.
 *    - On batch failure, uncommitted GPU command buffers and active vertex
 *      bindings are aborted. Callers must treat handles created in the failed
 *      batch as failed/unusable and must preserve and re-queue any unexecuted
 *      GGFX_OP_DISPOSE_* commands (disposal of an unknown handle is idempotent
 *      in the replayer) to prevent live-device resource leaks.
 *    - GGFX_ERR_SURFACE_LOST indicates a transient swapchain/drawable loss
 *      recoverable by recreating/resizing the screen image on a later frame.
 *    - GGFX_ERR_LEAK_DETECTED is returned exclusively by ggfx_device_destroy
 *      (in Debug/ReleaseSafe builds) when driver-owned heap allocations remain
 *      unfreed at device teardown.
 */
#ifndef GGFX_DRIVER_H
#define GGFX_DRIVER_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define GGFX_DRIVER_ABI_VERSION 2u

/* Status codes
 *
 * Terminal:
 *   GGFX_ERR_DEVICE_LOST         — Permanently latches device-lost state; only
 *                                  ggfx_device_destroy (and ggfx_debug_stats)
 *                                  remain valid afterward.
 *
 * Recoverable (device stays alive; uncommitted batch state is aborted):
 *   GGFX_ERR_INVALID_ARGUMENT    — Null/bad arguments or out-of-range parameters.
 *   GGFX_ERR_ABI_MISMATCH        — Caller ABI version != GGFX_DRIVER_ABI_VERSION.
 *   GGFX_ERR_BACKEND_UNAVAILABLE — Requested backend could not be initialized.
 *   GGFX_ERR_OUT_OF_MEMORY       — Host or GPU allocation failure (may also latch
 *                                  device-lost if raised after uncertain submit).
 *   GGFX_ERR_UNKNOWN_HANDLE      — Referenced image/shader/surface ID not live.
 *   GGFX_ERR_DUPLICATE_HANDLE    — Created image/shader/surface ID already live.
 *   GGFX_ERR_SHADER_COMPILE      — Backend shader compilation / pipeline error.
 *   GGFX_ERR_UNSUPPORTED         — Operation unsupported by active backend/target.
 *   GGFX_ERR_MALFORMED_BATCH     — Invalid batch header, alignment, size, or bounds.
 *   GGFX_ERR_SURFACE_LOST        — Swapchain/drawable lost; recreate on next frame.
 *   GGFX_ERR_INTERNAL            — Unexpected internal driver error.
 *
 * Teardown diagnostic:
 *   GGFX_ERR_LEAK_DETECTED       — Returned only by ggfx_device_destroy in
 *                                  Debug/ReleaseSafe builds if allocations leaked.
 */
typedef int32_t GgfxStatus;
enum {
    GGFX_OK                      = 0,
    GGFX_ERR_INVALID_ARGUMENT    = 1,
    GGFX_ERR_ABI_MISMATCH        = 2,
    GGFX_ERR_BACKEND_UNAVAILABLE = 3,
    GGFX_ERR_OUT_OF_MEMORY       = 4,
    GGFX_ERR_DEVICE_LOST         = 5,
    GGFX_ERR_UNKNOWN_HANDLE      = 6,
    GGFX_ERR_DUPLICATE_HANDLE    = 7,
    GGFX_ERR_SHADER_COMPILE      = 8,
    GGFX_ERR_UNSUPPORTED         = 9,
    GGFX_ERR_MALFORMED_BATCH     = 10,
    GGFX_ERR_SURFACE_LOST        = 11,
    GGFX_ERR_INTERNAL            = 12,
    GGFX_ERR_LEAK_DETECTED       = 13
};

/* Backend identifiers */
enum {
    GGFX_BACKEND_AUTO   = 0,
    GGFX_BACKEND_METAL  = 1,
    GGFX_BACKEND_DX12   = 2,
    GGFX_BACKEND_VULKAN = 3,
    GGFX_BACKEND_NULL   = 255
};

/* Flush modes (matches graphicsdriver.FlushMode) */
enum {
    GGFX_FLUSH_INTERMEDIATE = 0,
    GGFX_FLUSH_END_FRAME    = 1,
    GGFX_FLUSH_PRESENT      = 2
};

/* Pixel formats (matches graphicsdriver.PixelFormat) */
enum {
    GGFX_PIXEL_FORMAT_RGBA8 = 0,
    GGFX_PIXEL_FORMAT_A8    = 1
};

/* Shader formats */
enum {
    GGFX_SHADER_MSL   = 1,
    GGFX_SHADER_HLSL  = 2,
    GGFX_SHADER_DXBC  = 3,
    GGFX_SHADER_DXIL  = 4,
    GGFX_SHADER_SPIRV = 5
};

/* Surface kinds */
enum {
    GGFX_SURFACE_NSVIEW  = 1,
    GGFX_SURFACE_HWND    = 2,
    GGFX_SURFACE_X11     = 3,
    GGFX_SURFACE_WAYLAND = 4
};

/* Main-thread presentation modes */
enum {
    GGFX_MAIN_THREAD_INLINE   = 0,
    GGFX_MAIN_THREAD_DEFERRED = 1,
    GGFX_MAIN_THREAD_DISPATCH = 2
};

/* Native surface pixel formats */
enum {
    GGFX_NATIVE_FORMAT_BGRA8 = 1,
    GGFX_NATIVE_FORMAT_RGBA8 = 2
};

/* Command opcodes */
enum {
    GGFX_OP_SET_VERTICES     = 1,
    GGFX_OP_NEW_IMAGE        = 2,
    GGFX_OP_NEW_SCREEN_IMAGE = 3,
    GGFX_OP_DISPOSE_IMAGE    = 4,
    GGFX_OP_DISPOSE_SHADER   = 5,
    GGFX_OP_DISPOSE_SURFACE  = 6,
    GGFX_OP_WRITE_PIXELS     = 7,
    GGFX_OP_DRAW_TRIANGLES   = 8,
    GGFX_OP_SET_DAMAGE       = 9
};

/* GgfxDeviceOptions.flags */
#define GGFX_DEVICE_DEBUG              (1u << 0)
#define GGFX_DEVICE_WARP               (1u << 1)
#define GGFX_DEVICE_DRED               (1u << 2)
#define GGFX_DEVICE_METAL_NO_IOSURFACE (1u << 3)
#define GGFX_DEVICE_LOW_POWER          (1u << 4)
#define GGFX_DEVICE_ALLOW_DXIL         (1u << 5)

/* GgfxDriverCaps.flags */
#define GGFX_CAP_FLIPS_Y               (1u << 0)
#define GGFX_CAP_SUPPORTS_A8           (1u << 1)
#define GGFX_CAP_NEEDS_CLEARING_SCREEN (1u << 2)
#define GGFX_CAP_DIRECT_COMPOSITION    (1u << 3)
#define GGFX_CAP_UNIFIED_MEMORY        (1u << 4)
#define GGFX_CAP_KEPT_SURFACES         (1u << 5)
#define GGFX_CAP_DAMAGE_SURFACES       (1u << 6)
#define GGFX_CAP_SHARED_UPLOAD_ARENA   (1u << 7)

/* GgfxUploadArena.flags */
#define GGFX_ARENA_FLAG_GPU_MAPPED (1u << 0)
#define GGFX_ARENA_FLAG_COHERENT   (1u << 1)

/* GgfxSubmitResult.flags */
#define GGFX_RESULT_OCCLUDED                  (1u << 0)
#define GGFX_RESULT_NEEDS_MAIN_THREAD_PRESENT (1u << 1)

/* GgfxShaderDesc.flags */
#define GGFX_SHADER_FRAGMENT_READS_INTERNAL (1u << 0)

/* GgfxSurfaceDesc.flags */
#define GGFX_SURFACE_TRANSPARENT (1u << 0)

/* GgfxSurfaceCaps.flags */
#define GGFX_SURFACE_CAP_FLIPS_Y      (1u << 0)
#define GGFX_SURFACE_CAP_READABLE     (1u << 1)
#define GGFX_SURFACE_CAP_KEPT         (1u << 2)
#define GGFX_SURFACE_CAP_DAMAGE       (1u << 3)
#define GGFX_SURFACE_CAP_WINDOW_STATE (1u << 4)

/* Window state flags */
#define GGFX_WINDOW_LIVE_RESIZING (1u << 0)
#define GGFX_WINDOW_FULLSCREEN    (1u << 1)
#define GGFX_WINDOW_HIDDEN        (1u << 2)

/* Miscellaneous constants */
#define GGFX_DAMAGE_FULL             0xFFFFFFFFu
#define GGFX_INTERNAL_UNIFORM_DWORDS 72u
#define GGFX_MAX_USER_UNIFORM_DWORDS 16384u
#define GGFX_MAX_SRC_IMAGES          4u

/* Opaque device handle */
typedef struct GgfxDevice GgfxDevice;

/* Primitives */
typedef struct GgfxRect {
    int32_t x0;
    int32_t y0;
    int32_t x1;
    int32_t y1;
} GgfxRect;

typedef struct GgfxBlend {
    uint8_t src_rgb;
    uint8_t src_a;
    uint8_t dst_rgb;
    uint8_t dst_a;
    uint8_t op_rgb;
    uint8_t op_a;
} GgfxBlend;

/* API structs */
typedef struct GgfxDeviceOptions {
    uint32_t struct_size;
    uint32_t abi_version;
    uint32_t backend;
    uint32_t color_space;
    uint32_t flags;
    uint32_t frames_in_flight;
    uint32_t dx_feature_level;
    uint32_t main_thread_mode;
    uint64_t reserved[2];
} GgfxDeviceOptions;

typedef struct GgfxDriverCaps {
    uint32_t struct_size;
    uint32_t backend;
    uint32_t max_image_size;
    uint32_t flags;
    uint32_t shader_format;
    uint32_t shader_version;
    uint32_t color_space;
    uint32_t frames_in_flight;
    uint8_t  device_name[64];
} GgfxDriverCaps;

typedef struct GgfxCmdHeader {
    uint8_t  op;
    uint8_t  flags;
    uint16_t aux;
    uint32_t size;
} GgfxCmdHeader;

typedef struct GgfxBatch {
    uint32_t       struct_size;
    uint32_t       cmd_count;
    const uint8_t* cmds;
    uint64_t       cmds_len;
    const uint8_t* payload;
    uint64_t       payload_len;
    uint64_t       sequence;
} GgfxBatch;

typedef struct GgfxSubmitResult {
    uint32_t flags;
    uint32_t presented_surfaces;
    uint64_t completed_frames;
    uint64_t reserved;
} GgfxSubmitResult;

typedef struct GgfxShaderStage {
    const uint8_t* code;
    uint64_t       code_len;
    const char*    entry;
    uint32_t       entry_len;
    uint32_t       reserved;
} GgfxShaderStage;

typedef struct GgfxShaderDesc {
    uint32_t        struct_size;
    uint32_t        format;
    uint32_t        texture_count;
    uint32_t        user_uniform_dwords;
    uint32_t        flags;
    uint32_t        reserved;
    GgfxShaderStage vertex;
    GgfxShaderStage fragment;
} GgfxShaderDesc;

typedef struct GgfxSurfaceDesc {
    uint32_t struct_size;
    uint32_t kind;
    uint32_t flags;
    uint32_t reserved;
    uint64_t handle1;
    uint64_t handle2;
    uint32_t width_hint;
    uint32_t height_hint;
} GgfxSurfaceDesc;

typedef struct GgfxSurfaceCaps {
    uint32_t struct_size;
    uint32_t flags;
    uint32_t native_format;
    uint32_t reserved;
} GgfxSurfaceCaps;

typedef struct GgfxReadRegion {
    GgfxRect rect;
    uint8_t* dst;
    uint64_t dst_len;
} GgfxReadRegion;

typedef struct GgfxDebugStats {
    uint64_t live_images;
    uint64_t live_shaders;
    uint64_t live_surfaces;
    uint64_t live_pipelines;
    uint64_t submits;
    uint64_t draws;
    uint64_t binds_skipped;
    uint64_t uploaded_bytes;
} GgfxDebugStats;

typedef struct GgfxUploadArena {
    uint32_t struct_size;
    uint32_t arena_id;
    uint8_t* ptr;
    uint64_t capacity;
    uint32_t alignment;
    uint32_t flags;
    uint32_t row_pitch_alignment;
    uint32_t reserved;
} GgfxUploadArena;

/* Command records (8-byte aligned inside GgfxBatch.cmds) */
typedef struct GgfxCmdSetVertices {
    GgfxCmdHeader   hdr;
    const float*    vertices;
    const uint32_t* indices;
    uint32_t        vertex_float_count;
    uint32_t        index_count;
} GgfxCmdSetVertices;

typedef struct GgfxCmdNewImage {
    GgfxCmdHeader hdr;
    uint32_t      id;
    uint32_t      width;
    uint32_t      height;
    uint32_t      internal_width;
    uint32_t      internal_height;
    uint32_t      reserved;
} GgfxCmdNewImage;

typedef struct GgfxCmdNewScreenImage {
    GgfxCmdHeader hdr;
    uint32_t      id;
    uint32_t      surface_id;
    uint32_t      width;
    uint32_t      height;
} GgfxCmdNewScreenImage;

typedef struct GgfxCmdDisposeImage {
    GgfxCmdHeader hdr;
    uint32_t      id;
    uint32_t      reserved;
} GgfxCmdDisposeImage;

typedef struct GgfxCmdDisposeShader {
    GgfxCmdHeader hdr;
    uint32_t      id;
    uint32_t      reserved;
} GgfxCmdDisposeShader;

typedef struct GgfxCmdDisposeSurface {
    GgfxCmdHeader hdr;
    uint32_t      surface_id;
    uint32_t      reserved;
} GgfxCmdDisposeSurface;

typedef struct GgfxPixelsRegion {
    GgfxRect rect;
    uint32_t payload_offset;
    uint32_t payload_len;
} GgfxPixelsRegion;

typedef struct GgfxCmdWritePixels {
    GgfxCmdHeader hdr;
    uint32_t      image_id;
    uint32_t      count;
    /* Followed by GgfxPixelsRegion[count] */
} GgfxCmdWritePixels;

typedef struct GgfxDrawRegion {
    GgfxRect rect;
    uint32_t index_count;
    uint32_t reserved;
} GgfxDrawRegion;

typedef struct GgfxCmdDrawTriangles {
    GgfxCmdHeader hdr;
    uint32_t      dst_id;
    uint32_t      shader_id;
    uint32_t      src_ids[4];
    uint32_t      index_offset;
    uint32_t      region_count;
    GgfxBlend     blend;
    uint16_t      reserved0;
    uint64_t      internal_version;
    uint64_t      user_version;
    uint32_t      internal_offset;
    uint32_t      user_offset;
    uint32_t      user_dwords;
    uint32_t      reserved1;
    /* Followed by GgfxDrawRegion[region_count] */
} GgfxCmdDrawTriangles;

typedef struct GgfxCmdSetDamage {
    GgfxCmdHeader hdr;
    uint32_t      surface_id;
    uint32_t      count;
    /* Followed by GgfxRect[count] (0 if count == GGFX_DAMAGE_FULL) */
} GgfxCmdSetDamage;

/* Exported functions (15)
 *
 * Thread affinity tags on each declaration below:
 *   [any-thread]    Safe to call concurrently from any thread.
 *   [main-thread]   Must be called on the main / host UI thread.
 *   [render-thread] Must be called on the single serialized render thread.
 */

/* [any-thread] Returns GGFX_DRIVER_ABI_VERSION. Lock-free. */
uint32_t   ggfx_abi_version(void);

/* [main-thread] Creates a driver device; validates ABI version before writing outputs. */
GgfxStatus ggfx_device_create(const GgfxDeviceOptions* opts, GgfxDevice** out_dev, GgfxDriverCaps* out_caps, char* err, size_t cap);

/* [main-thread] Destroys a device after the render thread has drained and exited.
 * Valid even after GGFX_ERR_DEVICE_LOST; returns GGFX_ERR_LEAK_DETECTED on leaks. */
GgfxStatus ggfx_device_destroy(GgfxDevice* dev, char* err, size_t cap);

/* [any-thread] Configures main-thread presentation mode (atomic/synchronized). No-op if lost. */
void       ggfx_device_set_main_thread_mode(GgfxDevice* dev, uint32_t mode);

/* [render-thread] Validates and replays a command batch, then flushes per flush_mode.
 * Surface resize (GGFX_OP_NEW_SCREEN_IMAGE) and disposal (GGFX_OP_DISPOSE_SURFACE)
 * execute strictly through this render-thread stream.
 * Recoverable errors abort uncommitted batch state without latching device-lost;
 * terminal errors latch GGFX_ERR_DEVICE_LOST. */
GgfxStatus ggfx_submit(GgfxDevice* dev, const GgfxBatch* batch, uint32_t flush_mode, GgfxSubmitResult* out_res, char* err, size_t cap);

/* [render-thread] Compiles and registers a shader under shader_id.
 * Recoverable errors (e.g. GGFX_ERR_SHADER_COMPILE, GGFX_ERR_OUT_OF_MEMORY) leave device alive. */
GgfxStatus ggfx_create_shader(GgfxDevice* dev, uint32_t shader_id, const GgfxShaderDesc* desc, char* err, size_t cap);

/* [render-thread] Optionally submits pending (intermediate) and reads image pixels into regions. */
GgfxStatus ggfx_read_pixels(GgfxDevice* dev, const GgfxBatch* pending, uint32_t image_id,
                            const GgfxReadRegion* regions, uint32_t region_count, char* err, size_t cap);

/* [render-thread] Completes a forced/synchronous frame (e.g. live-resize presentation barrier). */
GgfxStatus ggfx_finish_forced_frame(GgfxDevice* dev, char* err, size_t cap);

/* [main-thread] Performs deferred presentation on the main/host thread when requested by submit. */
GgfxStatus ggfx_present_on_main_thread(GgfxDevice* dev, char* err, size_t cap);

/* [any-thread] Returns 1 if the device/window is currently occluded, 0 otherwise (or if lost). */
uint32_t   ggfx_device_is_occluded(GgfxDevice* dev);

/* [main-thread] Registers a native window surface under surface_id.
 * Subsequent resize/dispose of this surface occurs via ggfx_submit on the render thread. */
GgfxStatus ggfx_surface_create(GgfxDevice* dev, uint32_t surface_id, const GgfxSurfaceDesc* desc, GgfxSurfaceCaps* out_caps, char* err, size_t cap);

/* [any-thread] Updates host window state flags (GGFX_WINDOW_*) for surface_id. No-op if lost. */
void       ggfx_surface_set_window_state(GgfxDevice* dev, uint32_t surface_id, uint32_t state_flags);

/* [any-thread] Returns 1 if surface_id's last presented backbuffer contents were preserved, 0 otherwise. */
uint32_t   ggfx_surface_kept(GgfxDevice* dev, uint32_t surface_id);

/* [any-thread] Snapshots diagnostic counters into out. Remains safe to call after device-lost. */
GgfxStatus ggfx_debug_stats(GgfxDevice* dev, GgfxDebugStats* out);

/* [render-thread] Acquires or grows the shared upload arena for the current render-thread frame. */
GgfxStatus ggfx_acquire_upload_arena(GgfxDevice* dev, uint64_t min_bytes, GgfxUploadArena* out_arena, char* err, size_t cap);

#ifdef __cplusplus
}
#endif

#endif /* GGFX_DRIVER_H */
