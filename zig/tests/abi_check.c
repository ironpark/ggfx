/* abi_check.c — Compile-time verification of every struct size and field offset in ggfx_driver.h. */
#include <stddef.h>
#include "ggfx_driver.h"

#define CHECK_SIZE(T, N) _Static_assert(sizeof(T) == (N), "sizeof(" #T ") != " #N)
#define CHECK_OFF(T, F, K) _Static_assert(offsetof(T, F) == (K), "offsetof(" #T ", " #F ") != " #K)

_Static_assert(sizeof(void*) == 8, "64-bit platform required");
_Static_assert(GGFX_DRIVER_ABI_VERSION == 3u, "GGFX_DRIVER_ABI_VERSION must be 3");
_Static_assert(GGFX_OP_CLEAR_DEPTH == 10, "GGFX_OP_CLEAR_DEPTH must be 10");
_Static_assert(GGFX_CAP_SUPPORTS_3D == (1u << 8), "GGFX_CAP_SUPPORTS_3D must be bit 8");
_Static_assert(GGFX_SHADER_IS_3D == (1u << 1), "GGFX_SHADER_IS_3D must be bit 1");
_Static_assert(GGFX_SHADER_VERTEX_READS_USER == (1u << 2), "GGFX_SHADER_VERTEX_READS_USER must be bit 2");
_Static_assert(GGFX_IMAGE_FLAG_DEPTH == (1u << 0), "GGFX_IMAGE_FLAG_DEPTH must be bit 0");
_Static_assert(GGFX_VERTICES_SHARED_ARENA == (1u << 0), "GGFX_VERTICES_SHARED_ARENA must be bit 0");
_Static_assert(GGFX_QUADS_SHARED_ARENA == (1u << 0), "GGFX_QUADS_SHARED_ARENA must be bit 0");
_Static_assert(GGFX_OP_SET_QUADS == 11, "GGFX_OP_SET_QUADS must be 11");
_Static_assert(GGFX_OP_DRAW_QUADS == 12, "GGFX_OP_DRAW_QUADS must be 12");
_Static_assert(GGFX_CAP_INSTANCED_QUADS == (1u << 9), "GGFX_CAP_INSTANCED_QUADS must be bit 9");
_Static_assert(GGFX_VERTEX_FLOAT_COUNT == 12u, "GGFX_VERTEX_FLOAT_COUNT must be 12");
_Static_assert(GGFX_EXTERNAL_MAX_FORMATS == 8u, "GGFX_EXTERNAL_MAX_FORMATS must be 8");
_Static_assert(GGFX_EXTERNAL_IMAGE_FLAG_OPAQUE == (1u << 0), "GGFX_EXTERNAL_IMAGE_FLAG_OPAQUE must be bit 0");

/* GgfxRect: 16 B */
CHECK_SIZE(GgfxRect, 16);
CHECK_OFF(GgfxRect, x0, 0);
CHECK_OFF(GgfxRect, y0, 4);
CHECK_OFF(GgfxRect, x1, 8);
CHECK_OFF(GgfxRect, y1, 12);

/* GgfxBlend: 6 B */
CHECK_SIZE(GgfxBlend, 6);
CHECK_OFF(GgfxBlend, src_rgb, 0);
CHECK_OFF(GgfxBlend, src_a, 1);
CHECK_OFF(GgfxBlend, dst_rgb, 2);
CHECK_OFF(GgfxBlend, dst_a, 3);
CHECK_OFF(GgfxBlend, op_rgb, 4);
CHECK_OFF(GgfxBlend, op_a, 5);

/* GgfxRenderState: 4 B */
CHECK_SIZE(GgfxRenderState, 4);
CHECK_OFF(GgfxRenderState, depth_func, 0);
CHECK_OFF(GgfxRenderState, depth_write, 1);
CHECK_OFF(GgfxRenderState, cull_mode, 2);
CHECK_OFF(GgfxRenderState, reserved, 3);

/* GgfxDeviceOptions: 48 B */
CHECK_SIZE(GgfxDeviceOptions, 48);
CHECK_OFF(GgfxDeviceOptions, struct_size, 0);
CHECK_OFF(GgfxDeviceOptions, abi_version, 4);
CHECK_OFF(GgfxDeviceOptions, backend, 8);
CHECK_OFF(GgfxDeviceOptions, color_space, 12);
CHECK_OFF(GgfxDeviceOptions, flags, 16);
CHECK_OFF(GgfxDeviceOptions, frames_in_flight, 20);
CHECK_OFF(GgfxDeviceOptions, dx_feature_level, 24);
CHECK_OFF(GgfxDeviceOptions, main_thread_mode, 28);
CHECK_OFF(GgfxDeviceOptions, reserved, 32);

/* GgfxDriverCaps: 112 B */
CHECK_SIZE(GgfxDriverCaps, 112);
CHECK_OFF(GgfxDriverCaps, struct_size, 0);
CHECK_OFF(GgfxDriverCaps, backend, 4);
CHECK_OFF(GgfxDriverCaps, max_image_size, 8);
CHECK_OFF(GgfxDriverCaps, flags, 12);
CHECK_OFF(GgfxDriverCaps, shader_format, 16);
CHECK_OFF(GgfxDriverCaps, shader_version, 20);
CHECK_OFF(GgfxDriverCaps, color_space, 24);
CHECK_OFF(GgfxDriverCaps, frames_in_flight, 28);
CHECK_OFF(GgfxDriverCaps, device_name, 32);
CHECK_OFF(GgfxDriverCaps, max_upload_arena_bytes, 96);
CHECK_OFF(GgfxDriverCaps, vertex_alignment, 104);
CHECK_OFF(GgfxDriverCaps, reserved0, 108);

/* GgfxCmdHeader: 8 B */
CHECK_SIZE(GgfxCmdHeader, 8);
CHECK_OFF(GgfxCmdHeader, op, 0);
CHECK_OFF(GgfxCmdHeader, flags, 1);
CHECK_OFF(GgfxCmdHeader, aux, 2);
CHECK_OFF(GgfxCmdHeader, size, 4);

/* GgfxBatch: 48 B */
CHECK_SIZE(GgfxBatch, 48);
CHECK_OFF(GgfxBatch, struct_size, 0);
CHECK_OFF(GgfxBatch, cmd_count, 4);
CHECK_OFF(GgfxBatch, cmds, 8);
CHECK_OFF(GgfxBatch, cmds_len, 16);
CHECK_OFF(GgfxBatch, payload, 24);
CHECK_OFF(GgfxBatch, payload_len, 32);
CHECK_OFF(GgfxBatch, sequence, 40);

/* GgfxSubmitResult: 24 B */
CHECK_SIZE(GgfxSubmitResult, 24);
CHECK_OFF(GgfxSubmitResult, flags, 0);
CHECK_OFF(GgfxSubmitResult, presented_surfaces, 4);
CHECK_OFF(GgfxSubmitResult, completed_frames, 8);
CHECK_OFF(GgfxSubmitResult, reserved, 16);

/* GgfxShaderStage: 32 B */
CHECK_SIZE(GgfxShaderStage, 32);
CHECK_OFF(GgfxShaderStage, code, 0);
CHECK_OFF(GgfxShaderStage, code_len, 8);
CHECK_OFF(GgfxShaderStage, entry, 16);
CHECK_OFF(GgfxShaderStage, entry_len, 24);
CHECK_OFF(GgfxShaderStage, reserved, 28);

/* GgfxShaderDesc: 88 B */
CHECK_SIZE(GgfxShaderDesc, 88);
CHECK_OFF(GgfxShaderDesc, struct_size, 0);
CHECK_OFF(GgfxShaderDesc, format, 4);
CHECK_OFF(GgfxShaderDesc, texture_count, 8);
CHECK_OFF(GgfxShaderDesc, user_uniform_dwords, 12);
CHECK_OFF(GgfxShaderDesc, flags, 16);
CHECK_OFF(GgfxShaderDesc, reserved, 20);
CHECK_OFF(GgfxShaderDesc, vertex, 24);
CHECK_OFF(GgfxShaderDesc, fragment, 56);

/* GgfxSurfaceDesc: 40 B */
CHECK_SIZE(GgfxSurfaceDesc, 40);
CHECK_OFF(GgfxSurfaceDesc, struct_size, 0);
CHECK_OFF(GgfxSurfaceDesc, kind, 4);
CHECK_OFF(GgfxSurfaceDesc, flags, 8);
CHECK_OFF(GgfxSurfaceDesc, reserved, 12);
CHECK_OFF(GgfxSurfaceDesc, handle1, 16);
CHECK_OFF(GgfxSurfaceDesc, handle2, 24);
CHECK_OFF(GgfxSurfaceDesc, width_hint, 32);
CHECK_OFF(GgfxSurfaceDesc, height_hint, 36);

/* GgfxSurfaceCaps: 16 B */
CHECK_SIZE(GgfxSurfaceCaps, 16);
CHECK_OFF(GgfxSurfaceCaps, struct_size, 0);
CHECK_OFF(GgfxSurfaceCaps, flags, 4);
CHECK_OFF(GgfxSurfaceCaps, native_format, 8);
CHECK_OFF(GgfxSurfaceCaps, reserved, 12);

/* GgfxReadRegion: 32 B */
CHECK_SIZE(GgfxReadRegion, 32);
CHECK_OFF(GgfxReadRegion, rect, 0);
CHECK_OFF(GgfxReadRegion, dst, 16);
CHECK_OFF(GgfxReadRegion, dst_len, 24);

/* GgfxDebugStats: 64 B */
CHECK_SIZE(GgfxDebugStats, 64);
CHECK_OFF(GgfxDebugStats, live_images, 0);
CHECK_OFF(GgfxDebugStats, live_shaders, 8);
CHECK_OFF(GgfxDebugStats, live_surfaces, 16);
CHECK_OFF(GgfxDebugStats, live_pipelines, 24);
CHECK_OFF(GgfxDebugStats, submits, 32);
CHECK_OFF(GgfxDebugStats, draws, 40);
CHECK_OFF(GgfxDebugStats, binds_skipped, 48);
CHECK_OFF(GgfxDebugStats, uploaded_bytes, 56);

/* GgfxUploadArena: 40 B */
CHECK_SIZE(GgfxUploadArena, 40);
CHECK_OFF(GgfxUploadArena, struct_size, 0);
CHECK_OFF(GgfxUploadArena, arena_id, 4);
CHECK_OFF(GgfxUploadArena, ptr, 8);
CHECK_OFF(GgfxUploadArena, capacity, 16);
CHECK_OFF(GgfxUploadArena, alignment, 24);
CHECK_OFF(GgfxUploadArena, flags, 28);
CHECK_OFF(GgfxUploadArena, row_pitch_alignment, 32);
CHECK_OFF(GgfxUploadArena, reserved, 36);

/* Command records */
CHECK_SIZE(GgfxVerticesHost, 24);
CHECK_OFF(GgfxVerticesHost, vertices, 0);
CHECK_OFF(GgfxVerticesHost, indices, 8);
CHECK_OFF(GgfxVerticesHost, reserved, 16);

CHECK_SIZE(GgfxVerticesShared, 24);
CHECK_OFF(GgfxVerticesShared, arena_id, 0);
CHECK_OFF(GgfxVerticesShared, v_offset, 4);
CHECK_OFF(GgfxVerticesShared, v_bytes, 8);
CHECK_OFF(GgfxVerticesShared, i_offset, 12);
CHECK_OFF(GgfxVerticesShared, i_bytes, 16);
CHECK_OFF(GgfxVerticesShared, reserved, 20);

CHECK_SIZE(GgfxCmdSetVertices, 40);
CHECK_OFF(GgfxCmdSetVertices, hdr, 0);
CHECK_OFF(GgfxCmdSetVertices, vertex_float_count, 8);
CHECK_OFF(GgfxCmdSetVertices, index_count, 12);
CHECK_OFF(GgfxCmdSetVertices, data, 16);
CHECK_OFF(GgfxCmdSetVertices, data.host.vertices, 16);
CHECK_OFF(GgfxCmdSetVertices, data.host.indices, 24);
CHECK_OFF(GgfxCmdSetVertices, data.host.reserved, 32);
CHECK_OFF(GgfxCmdSetVertices, data.shared.arena_id, 16);
CHECK_OFF(GgfxCmdSetVertices, data.shared.v_offset, 20);
CHECK_OFF(GgfxCmdSetVertices, data.shared.v_bytes, 24);
CHECK_OFF(GgfxCmdSetVertices, data.shared.i_offset, 28);
CHECK_OFF(GgfxCmdSetVertices, data.shared.i_bytes, 32);
CHECK_OFF(GgfxCmdSetVertices, data.shared.reserved, 36);

CHECK_SIZE(GgfxQuadInstance, 48);
CHECK_OFF(GgfxQuadInstance, dst_x0, 0);
CHECK_OFF(GgfxQuadInstance, src_x0, 16);
CHECK_OFF(GgfxQuadInstance, color_r, 32);

CHECK_SIZE(GgfxQuadsHost, 16);
CHECK_OFF(GgfxQuadsHost, quads, 0);
CHECK_OFF(GgfxQuadsHost, reserved, 8);

CHECK_SIZE(GgfxQuadsShared, 16);
CHECK_OFF(GgfxQuadsShared, arena_id, 0);
CHECK_OFF(GgfxQuadsShared, offset, 4);
CHECK_OFF(GgfxQuadsShared, bytes, 8);
CHECK_OFF(GgfxQuadsShared, reserved, 12);

CHECK_SIZE(GgfxCmdSetQuads, 32);
CHECK_OFF(GgfxCmdSetQuads, hdr, 0);
CHECK_OFF(GgfxCmdSetQuads, quad_count, 8);
CHECK_OFF(GgfxCmdSetQuads, reserved, 12);
CHECK_OFF(GgfxCmdSetQuads, data, 16);
CHECK_OFF(GgfxCmdSetQuads, data.host.quads, 16);
CHECK_OFF(GgfxCmdSetQuads, data.host.reserved, 24);
CHECK_OFF(GgfxCmdSetQuads, data.shared.arena_id, 16);
CHECK_OFF(GgfxCmdSetQuads, data.shared.offset, 20);
CHECK_OFF(GgfxCmdSetQuads, data.shared.bytes, 24);
CHECK_OFF(GgfxCmdSetQuads, data.shared.reserved, 28);

CHECK_SIZE(GgfxCmdNewImage, 32);
CHECK_OFF(GgfxCmdNewImage, hdr, 0);
CHECK_OFF(GgfxCmdNewImage, id, 8);
CHECK_OFF(GgfxCmdNewImage, width, 12);
CHECK_OFF(GgfxCmdNewImage, height, 16);
CHECK_OFF(GgfxCmdNewImage, internal_width, 20);
CHECK_OFF(GgfxCmdNewImage, internal_height, 24);
CHECK_OFF(GgfxCmdNewImage, reserved, 28);

CHECK_SIZE(GgfxCmdNewScreenImage, 32);
CHECK_OFF(GgfxCmdNewScreenImage, hdr, 0);
CHECK_OFF(GgfxCmdNewScreenImage, surface_handle, 8);
CHECK_OFF(GgfxCmdNewScreenImage, id, 16);
CHECK_OFF(GgfxCmdNewScreenImage, width, 20);
CHECK_OFF(GgfxCmdNewScreenImage, height, 24);
CHECK_OFF(GgfxCmdNewScreenImage, reserved, 28);

CHECK_SIZE(GgfxCmdDisposeImage, 16);
CHECK_OFF(GgfxCmdDisposeImage, hdr, 0);
CHECK_OFF(GgfxCmdDisposeImage, id, 8);
CHECK_OFF(GgfxCmdDisposeImage, reserved, 12);

CHECK_SIZE(GgfxCmdDisposeShader, 16);
CHECK_OFF(GgfxCmdDisposeShader, hdr, 0);
CHECK_OFF(GgfxCmdDisposeShader, id, 8);
CHECK_OFF(GgfxCmdDisposeShader, reserved, 12);

CHECK_SIZE(GgfxCmdDisposeSurface, 16);
CHECK_OFF(GgfxCmdDisposeSurface, hdr, 0);
CHECK_OFF(GgfxCmdDisposeSurface, surface_handle, 8);

CHECK_SIZE(GgfxPixelsRegion, 24);
CHECK_OFF(GgfxPixelsRegion, rect, 0);
CHECK_OFF(GgfxPixelsRegion, payload_offset, 16);
CHECK_OFF(GgfxPixelsRegion, payload_len, 20);

CHECK_SIZE(GgfxCmdWritePixels, 16);
CHECK_OFF(GgfxCmdWritePixels, hdr, 0);
CHECK_OFF(GgfxCmdWritePixels, image_id, 8);
CHECK_OFF(GgfxCmdWritePixels, count, 12);

CHECK_SIZE(GgfxDrawRegion, 24);
CHECK_OFF(GgfxDrawRegion, rect, 0);
CHECK_OFF(GgfxDrawRegion, index_count, 16);
CHECK_OFF(GgfxDrawRegion, reserved, 20);

CHECK_SIZE(GgfxCmdDrawTriangles, 80);
CHECK_OFF(GgfxCmdDrawTriangles, hdr, 0);
CHECK_OFF(GgfxCmdDrawTriangles, dst_id, 8);
CHECK_OFF(GgfxCmdDrawTriangles, shader_id, 12);
CHECK_OFF(GgfxCmdDrawTriangles, src_ids, 16);
CHECK_OFF(GgfxCmdDrawTriangles, index_offset, 32);
CHECK_OFF(GgfxCmdDrawTriangles, region_count, 36);
CHECK_OFF(GgfxCmdDrawTriangles, blend, 40);
CHECK_OFF(GgfxCmdDrawTriangles, reserved0, 46);
CHECK_OFF(GgfxCmdDrawTriangles, internal_version, 48);
CHECK_OFF(GgfxCmdDrawTriangles, user_version, 56);
CHECK_OFF(GgfxCmdDrawTriangles, internal_offset, 64);
CHECK_OFF(GgfxCmdDrawTriangles, user_offset, 68);
CHECK_OFF(GgfxCmdDrawTriangles, user_dwords, 72);
CHECK_OFF(GgfxCmdDrawTriangles, render_state, 76);

/* GGFX_OP_DRAW_QUADS shares the GGFX_OP_DRAW_TRIANGLES wire layout. */
CHECK_SIZE(GgfxQuadRegion, 24);
CHECK_OFF(GgfxQuadRegion, rect, 0);
CHECK_OFF(GgfxQuadRegion, quad_count, 16);
CHECK_OFF(GgfxQuadRegion, reserved, 20);
_Static_assert(sizeof(GgfxQuadRegion) == sizeof(GgfxDrawRegion), "GgfxQuadRegion must match GgfxDrawRegion");

CHECK_SIZE(GgfxNativeLoop, 120);
CHECK_OFF(GgfxNativeLoop, id, 0);
CHECK_OFF(GgfxNativeLoop, bounds, 8);
CHECK_OFF(GgfxNativeLoop, clip, 24);
CHECK_OFF(GgfxNativeLoop, scale, 40);
CHECK_OFF(GgfxNativeLoop, sprite_id, 48);
CHECK_OFF(GgfxNativeLoop, sprite, 56);
CHECK_OFF(GgfxNativeLoop, sprite_width, 64);
CHECK_OFF(GgfxNativeLoop, sprite_height, 68);
CHECK_OFF(GgfxNativeLoop, sprite_stride, 72);
CHECK_OFF(GgfxNativeLoop, color, 76);
CHECK_OFF(GgfxNativeLoop, clip_radius, 80);
CHECK_OFF(GgfxNativeLoop, corner_radius, 84);
CHECK_OFF(GgfxNativeLoop, kind, 88);
CHECK_OFF(GgfxNativeLoop, min_opacity, 92);
CHECK_OFF(GgfxNativeLoop, period_ns, 96);
CHECK_OFF(GgfxNativeLoop, phase_ns, 104);
CHECK_OFF(GgfxNativeLoop, hop_px, 112);
_Static_assert(GGFX_NATIVE_LOOP_ROTATE == 0u && GGFX_NATIVE_LOOP_PULSE == 1u && GGFX_NATIVE_LOOP_HOP == 2u, "GGFX_NATIVE_LOOP_* kinds");

CHECK_SIZE(GgfxMotionEase, 20);
CHECK_OFF(GgfxMotionEase, kind, 0);
CHECK_OFF(GgfxMotionEase, x1, 4);
CHECK_OFF(GgfxMotionEase, y2, 16);

CHECK_SIZE(GgfxMotionTrack, 56);
CHECK_OFF(GgfxMotionTrack, values, 0);
CHECK_OFF(GgfxMotionTrack, times, 8);
CHECK_OFF(GgfxMotionTrack, eases, 16);
CHECK_OFF(GgfxMotionTrack, count, 24);
CHECK_OFF(GgfxMotionTrack, property, 28);
CHECK_OFF(GgfxMotionTrack, flags, 29);
CHECK_OFF(GgfxMotionTrack, duration_ns, 32);
CHECK_OFF(GgfxMotionTrack, repeat, 40);
CHECK_OFF(GgfxMotionTrack, begin_ns, 48);

CHECK_SIZE(GgfxMotionLayer, 144);
CHECK_OFF(GgfxMotionLayer, clip_fade, 128);
CHECK_OFF(GgfxMotionLayer, id, 0);
CHECK_OFF(GgfxMotionLayer, parent, 8);
CHECK_OFF(GgfxMotionLayer, frame, 16);
CHECK_OFF(GgfxMotionLayer, clip, 32);
CHECK_OFF(GgfxMotionLayer, scale, 48);
CHECK_OFF(GgfxMotionLayer, anchor_x, 56);
CHECK_OFF(GgfxMotionLayer, anchor_y, 60);
CHECK_OFF(GgfxMotionLayer, clip_radius, 64);
CHECK_OFF(GgfxMotionLayer, corner_radius, 68);
CHECK_OFF(GgfxMotionLayer, color, 72);
CHECK_OFF(GgfxMotionLayer, content, 76);
CHECK_OFF(GgfxMotionLayer, sprite_id, 80);
CHECK_OFF(GgfxMotionLayer, sprite_version, 88);
CHECK_OFF(GgfxMotionLayer, sprite, 96);
CHECK_OFF(GgfxMotionLayer, sprite_width, 104);
CHECK_OFF(GgfxMotionLayer, sprite_height, 108);
CHECK_OFF(GgfxMotionLayer, sprite_stride, 112);
CHECK_OFF(GgfxMotionLayer, track_count, 116);
CHECK_OFF(GgfxMotionLayer, tracks, 120);
_Static_assert(GGFX_MOTION_OPACITY == 0u && GGFX_MOTION_TRANSLATE_X == 1u && GGFX_MOTION_TRANSLATE_Y == 2u && GGFX_MOTION_SCALE == 3u && GGFX_MOTION_SCALE_X == 4u && GGFX_MOTION_SCALE_Y == 5u && GGFX_MOTION_ROTATE == 6u && GGFX_MOTION_FRAME == 7u && GGFX_MOTION_PROPERTY_COUNT == 8u, "GGFX_MOTION_* properties");
CHECK_SIZE(GgfxMotionFrame, 16);
CHECK_OFF(GgfxMotionFrame, pixels, 0);
CHECK_OFF(GgfxMotionFrame, stride, 8);
_Static_assert(GGFX_MOTION_MAX_FRAMES == 4096u && GGFX_MOTION_MAX_FRAMES_SIDE == 8192u, "GGFX_MOTION_MAX_FRAMES*");
_Static_assert(GGFX_MOTION_EASE_LINEAR == 0u && GGFX_MOTION_EASE_STEP == 1u && GGFX_MOTION_EASE_BEZIER == 2u, "GGFX_MOTION_EASE_* kinds");
_Static_assert(GGFX_MOTION_TRACK_ALTERNATE == 1u && GGFX_MOTION_TRACK_HOLD == 2u && GGFX_MOTION_TRACK_KEEP_PHASE == 4u, "GGFX_MOTION_TRACK_* flags");
_Static_assert(GGFX_MOTION_CONTENT_NONE == 0u && GGFX_MOTION_CONTENT_RECT == 1u && GGFX_MOTION_CONTENT_SPRITE == 2u && GGFX_MOTION_CONTENT_IMAGE == 3u && GGFX_MOTION_CONTENT_FRAMES == 4u, "GGFX_MOTION_CONTENT_* kinds");
_Static_assert(GGFX_MOTION_CAPS_TRACKS == 1u && GGFX_MOTION_CAPS_IMAGES == 2u && GGFX_MOTION_CAPS_COMMIT_NOW == 4u && GGFX_MOTION_CAPS_FRAMES == 8u && GGFX_MOTION_CAPS_CLIP_FADE == 16u && GGFX_MOTION_CAPS_RESIDENT_SPRITES == 32u && GGFX_MOTION_COMMIT_NOW == 1u && GGFX_MOTION_MAX_KEYS == 1024u, "GGFX_MOTION_* caps and flags");

CHECK_SIZE(GgfxCmdDrawQuads, 80);
CHECK_OFF(GgfxCmdDrawQuads, hdr, 0);
CHECK_OFF(GgfxCmdDrawQuads, dst_id, 8);
CHECK_OFF(GgfxCmdDrawQuads, shader_id, 12);
CHECK_OFF(GgfxCmdDrawQuads, src_ids, 16);
CHECK_OFF(GgfxCmdDrawQuads, quad_offset, 32);
CHECK_OFF(GgfxCmdDrawQuads, region_count, 36);
CHECK_OFF(GgfxCmdDrawQuads, blend, 40);
CHECK_OFF(GgfxCmdDrawQuads, reserved0, 46);
CHECK_OFF(GgfxCmdDrawQuads, internal_version, 48);
CHECK_OFF(GgfxCmdDrawQuads, user_version, 56);
CHECK_OFF(GgfxCmdDrawQuads, internal_offset, 64);
CHECK_OFF(GgfxCmdDrawQuads, user_offset, 68);
CHECK_OFF(GgfxCmdDrawQuads, user_dwords, 72);
CHECK_OFF(GgfxCmdDrawQuads, render_state, 76);
_Static_assert(sizeof(GgfxCmdDrawQuads) == sizeof(GgfxCmdDrawTriangles), "GgfxCmdDrawQuads must match GgfxCmdDrawTriangles");

CHECK_SIZE(GgfxCmdSetDamage, 24);
CHECK_OFF(GgfxCmdSetDamage, hdr, 0);
CHECK_OFF(GgfxCmdSetDamage, surface_handle, 8);
CHECK_OFF(GgfxCmdSetDamage, count, 16);
CHECK_OFF(GgfxCmdSetDamage, reserved, 20);

CHECK_SIZE(GgfxCmdClearDepth, 32);
CHECK_OFF(GgfxCmdClearDepth, hdr, 0);
CHECK_OFF(GgfxCmdClearDepth, image_id, 8);
CHECK_OFF(GgfxCmdClearDepth, depth, 12);
CHECK_OFF(GgfxCmdClearDepth, rect, 16);

CHECK_SIZE(GgfxDMABufPlane, 24);
CHECK_OFF(GgfxDMABufPlane, fd, 0);
CHECK_OFF(GgfxDMABufPlane, stride, 4);
CHECK_OFF(GgfxDMABufPlane, offset, 8);
CHECK_OFF(GgfxDMABufPlane, reserved, 12);
CHECK_OFF(GgfxDMABufPlane, modifier, 16);

CHECK_SIZE(GgfxDMABufDesc, 120);
CHECK_OFF(GgfxDMABufDesc, struct_size, 0);
CHECK_OFF(GgfxDMABufDesc, width, 4);
CHECK_OFF(GgfxDMABufDesc, height, 8);
CHECK_OFF(GgfxDMABufDesc, fourcc, 12);
CHECK_OFF(GgfxDMABufDesc, sync_file_fd, 16);
CHECK_OFF(GgfxDMABufDesc, plane_count, 20);
CHECK_OFF(GgfxDMABufDesc, planes, 24);

CHECK_SIZE(GgfxVulkanDRMModifier, 16);
CHECK_OFF(GgfxVulkanDRMModifier, fourcc, 0);
CHECK_OFF(GgfxVulkanDRMModifier, reserved, 4);
CHECK_OFF(GgfxVulkanDRMModifier, modifier, 8);

CHECK_SIZE(GgfxVulkanDRMInfo, 32);
CHECK_OFF(GgfxVulkanDRMInfo, struct_size, 0);
CHECK_OFF(GgfxVulkanDRMInfo, available, 4);
CHECK_OFF(GgfxVulkanDRMInfo, has_render, 8);
CHECK_OFF(GgfxVulkanDRMInfo, modifier_count, 12);
CHECK_OFF(GgfxVulkanDRMInfo, render_major, 16);
CHECK_OFF(GgfxVulkanDRMInfo, render_minor, 24);

/* GgfxMetalExternalInfo: 56 B, align 4 */
CHECK_SIZE(GgfxMetalExternalInfo, 56);
_Static_assert(_Alignof(GgfxMetalExternalInfo) == 4, "alignof(GgfxMetalExternalInfo) != 4");
CHECK_OFF(GgfxMetalExternalInfo, struct_size, 0);
CHECK_OFF(GgfxMetalExternalInfo, available, 4);
CHECK_OFF(GgfxMetalExternalInfo, supports_opaque, 8);
CHECK_OFF(GgfxMetalExternalInfo, supports_shared_event, 12);
CHECK_OFF(GgfxMetalExternalInfo, format_count, 16);
CHECK_OFF(GgfxMetalExternalInfo, formats, 20);
/* nv12_flags is the trailing word that was reserved: the same offset, the same size. */
CHECK_OFF(GgfxMetalExternalInfo, nv12_flags, 52);
_Static_assert(sizeof(((GgfxMetalExternalInfo*)0)->nv12_flags) == 4, "GgfxMetalExternalInfo.nv12_flags must be 4 bytes");
_Static_assert(offsetof(GgfxMetalExternalInfo, nv12_flags) + 4 == sizeof(GgfxMetalExternalInfo), "GgfxMetalExternalInfo.nv12_flags must be the last field");

/* GgfxIOSurfaceDesc: 32 B, align 8 */
CHECK_SIZE(GgfxIOSurfaceDesc, 32);
_Static_assert(_Alignof(GgfxIOSurfaceDesc) == 8, "alignof(GgfxIOSurfaceDesc) != 8");
CHECK_OFF(GgfxIOSurfaceDesc, struct_size, 0);
CHECK_OFF(GgfxIOSurfaceDesc, flags, 4);
CHECK_OFF(GgfxIOSurfaceDesc, surface, 8);
CHECK_OFF(GgfxIOSurfaceDesc, shared_event, 16);
CHECK_OFF(GgfxIOSurfaceDesc, shared_event_value, 24);

/* GgfxDX12ExternalInfo: 64 B, align 4 */
CHECK_SIZE(GgfxDX12ExternalInfo, 64);
_Static_assert(_Alignof(GgfxDX12ExternalInfo) == 4, "alignof(GgfxDX12ExternalInfo) != 4");
CHECK_OFF(GgfxDX12ExternalInfo, struct_size, 0);
CHECK_OFF(GgfxDX12ExternalInfo, available, 4);
CHECK_OFF(GgfxDX12ExternalInfo, adapter_luid_low, 8);
CHECK_OFF(GgfxDX12ExternalInfo, adapter_luid_high, 12);
CHECK_OFF(GgfxDX12ExternalInfo, supports_fence, 16);
CHECK_OFF(GgfxDX12ExternalInfo, supports_opaque_swizzle, 20);
CHECK_OFF(GgfxDX12ExternalInfo, format_count, 24);
CHECK_OFF(GgfxDX12ExternalInfo, formats, 28);
CHECK_OFF(GgfxDX12ExternalInfo, nv12_flags, 60);
_Static_assert(sizeof(((GgfxDX12ExternalInfo*)0)->nv12_flags) == 4, "GgfxDX12ExternalInfo.nv12_flags must be 4 bytes");
_Static_assert(offsetof(GgfxDX12ExternalInfo, nv12_flags) + 4 == sizeof(GgfxDX12ExternalInfo), "GgfxDX12ExternalInfo.nv12_flags must be the last field");

/* GgfxD3DTextureDesc: 32 B, align 8 */
CHECK_SIZE(GgfxD3DTextureDesc, 32);
_Static_assert(_Alignof(GgfxD3DTextureDesc) == 8, "alignof(GgfxD3DTextureDesc) != 8");
CHECK_OFF(GgfxD3DTextureDesc, struct_size, 0);
CHECK_OFF(GgfxD3DTextureDesc, flags, 4);
CHECK_OFF(GgfxD3DTextureDesc, handle, 8);
CHECK_OFF(GgfxD3DTextureDesc, fence, 16);
CHECK_OFF(GgfxD3DTextureDesc, fence_value, 24);

/* NV12 external images: constants */
_Static_assert(GGFX_YUV_MATRIX_DEFAULT == 0u && GGFX_YUV_MATRIX_BT601 == 1u && GGFX_YUV_MATRIX_BT709 == 2u && GGFX_YUV_MATRIX_BT2020 == 3u, "GGFX_YUV_MATRIX_* values");
_Static_assert(GGFX_YUV_RANGE_DEFAULT == 0u && GGFX_YUV_RANGE_LIMITED == 1u && GGFX_YUV_RANGE_FULL == 2u, "GGFX_YUV_RANGE_* values");
_Static_assert(GGFX_DRM_FORMAT_NV12 == 0x3231564eu, "GGFX_DRM_FORMAT_NV12 must be 'NV12'");
_Static_assert(GGFX_DRM_FORMAT_NV12 == ((uint32_t)'N' | ((uint32_t)'V' << 8) | ((uint32_t)'1' << 16) | ((uint32_t)'2' << 24)), "GGFX_DRM_FORMAT_NV12 must be the little-endian fourcc");
_Static_assert(GGFX_EXTERNAL_NV12_FLAG_SUPPORTED == (1u << 0), "GGFX_EXTERNAL_NV12_FLAG_SUPPORTED must be bit 0");
/* The NV12 additions change neither the ABI version nor the pixel formats. */
_Static_assert(GGFX_PIXEL_FORMAT_RGBA8 == 0 && GGFX_PIXEL_FORMAT_A8 == 1, "GGFX_PIXEL_FORMAT_* values");

/* GgfxExternalNV12Out: 32 B, align 4 */
CHECK_SIZE(GgfxExternalNV12Out, 32);
_Static_assert(_Alignof(GgfxExternalNV12Out) == 4, "alignof(GgfxExternalNV12Out) != 4");
CHECK_OFF(GgfxExternalNV12Out, struct_size, 0);
CHECK_OFF(GgfxExternalNV12Out, width, 4);
CHECK_OFF(GgfxExternalNV12Out, height, 8);
CHECK_OFF(GgfxExternalNV12Out, uv_width, 12);
CHECK_OFF(GgfxExternalNV12Out, uv_height, 16);
CHECK_OFF(GgfxExternalNV12Out, yuv_matrix, 20);
CHECK_OFF(GgfxExternalNV12Out, yuv_range, 24);
CHECK_OFF(GgfxExternalNV12Out, reserved, 28);

/* The NV12 exports' signatures: eight arguments each for the imports, six for the query. An
 * initializer of another type is an error under -Werror. */
static GgfxStatus (*const check_import_iosurface_nv12)(
    GgfxDevice*, uint32_t, uint32_t, const GgfxIOSurfaceDesc*, uint64_t,
    GgfxExternalNV12Out*, char*, size_t) = ggfx_image_import_iosurface_nv12;
static GgfxStatus (*const check_import_d3d_texture_nv12)(
    GgfxDevice*, uint32_t, uint32_t, const GgfxD3DTextureDesc*, uint64_t,
    GgfxExternalNV12Out*, char*, size_t) = ggfx_image_import_d3d_texture_nv12;
static GgfxStatus (*const check_import_dmabuf_nv12)(
    GgfxDevice*, uint32_t, uint32_t, const GgfxDMABufDesc*, uint64_t,
    GgfxExternalNV12Out*, char*, size_t) = ggfx_image_import_dmabuf_nv12;
static GgfxStatus (*const check_vulkan_drm_nv12_info)(
    GgfxDevice*, uint64_t*, uint32_t, uint32_t*, char*, size_t) = ggfx_vulkan_drm_nv12_info;

/* Keeps the checks above from being unused; never called. */
const void* ggfx_abi_check_nv12_exports(int i);
const void* ggfx_abi_check_nv12_exports(int i) {
    switch (i) {
    case 0: return (const void*)&check_import_iosurface_nv12;
    case 1: return (const void*)&check_import_d3d_texture_nv12;
    case 2: return (const void*)&check_import_dmabuf_nv12;
    default: return (const void*)&check_vulkan_drm_nv12_info;
    }
}

/* The DirectComposition underlay background export's signature: seven arguments, none wider than
 * a register. An initializer of another type is an error under -Werror. */
static GgfxStatus (*const check_dcomp_set_underlay_visual_background)(
    GgfxDevice*, uint64_t, void*, uint32_t, uint32_t, char*, size_t) =
    ggfx_surface_dcomp_set_underlay_visual_background;

/* Keeps the check above from being unused; never called. */
const void* ggfx_abi_check_dcomp_exports(void);
const void* ggfx_abi_check_dcomp_exports(void) {
    return (const void*)&check_dcomp_set_underlay_visual_background;
}
