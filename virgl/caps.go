// Copyright 2026 The ggfx Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package virgl

import (
	"encoding/binary"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggfx/virgl/proto"
)

// rendererField is the size of the renderer field of virgl_caps_v2, in bytes.
// A name keeps at most rendererField-1 bytes, so that a zero byte ends it.
const rendererField = 64

// bsetBlendEqSep is the bset bit blend_eq_sep of virgl_caps_bool_set1.
// The bit fragment_coord_conventions (bit 15) stays 0. Mesa still writes the properties
// FS_COORD_ORIGIN LOWER_LEFT and FS_COORD_PIXEL_CENTER HALF_INTEGER for gl_FragCoord, as the
// recording limited/kill.stream shows.
const bsetBlendEqSep = 1 << 7

// primMask is prim_mask: one bit for each mode of DRAW_VBO that topologyOf accepts. Mesa converts a
// strip, a fan, or a loop to one of the listed modes, as the recording limited/lines.stream shows. A mask
// without points and lines stopped the guest program at the first draw of a line. No recording shows that stop.
const primMask = 1<<drawPoints | 1<<drawLines | 1<<drawTriangles

// capsWriter appends little-endian words in the order of the header.
type capsWriter struct{ b []byte }

// word appends one 32-bit word.
func (w *capsWriter) word(v uint32) { w.b = binary.LittleEndian.AppendUint32(w.b, v) }

// float appends one float32 by its bit pattern.
func (w *capsWriter) float(v float32) { w.word(math.Float32bits(v)) }

// zeros appends n zero words.
func (w *capsWriter) zeros(n int) { w.b = append(w.b, make([]byte, 4*n)...) }

// bytes appends raw bytes.
func (w *capsWriter) bytes(p []byte) { w.b = append(w.b, p...) }

// mask appends a supported format mask of 16 words. Each format sets bit format%32 of word format/32.
func (w *capsWriter) mask(formats ...uint32) {
	var m [16]uint32
	for _, f := range formats {
		m[f/32] |= 1 << (f % 32)
	}
	for _, v := range m {
		w.word(v)
	}
}

// Caps returns the capability sets 1 and 2 of a server on the adapter.
func Caps(adapter string) (v1, v2 []byte) {
	var w capsWriter

	// virgl_caps_v1
	w.word(1) // max_version
	color := []uint32{proto.FormatB8G8R8A8Unorm, proto.FormatB8G8R8X8Unorm, proto.FormatR8G8B8A8Unorm, proto.FormatR8G8B8X8Unorm}
	// The decoder backs one depth format. Mesa picks it for each depth and stencil renderbuffer and for
	// each depth texture, so the sampler mask also holds it.
	depth := []uint32{proto.FormatS8UintZ24Unorm}
	sampled := append(slices.Clone(color), proto.FormatR8Unorm, proto.FormatR16G16B16A16Float, proto.FormatS8UintZ24Unorm)
	w.mask(sampled...)                                                                                                                          // sampler
	w.mask(color...)                                                                                                                            // render
	w.mask(depth...)                                                                                                                            // depthstencil
	w.mask(proto.FormatR32Float, proto.FormatR32G32Float, proto.FormatR32G32B32Float, proto.FormatR32G32B32A32Float, proto.FormatR8G8B8A8Unorm) // vertexbuffer
	w.word(bsetBlendEqSep)                                                                                                                      // bset
	w.word(130)                                                                                                                                 // glsl_level
	w.word(1)                                                                                                                                   // max_texture_array_layers
	w.word(0)                                                                                                                                   // max_streamout_buffers
	w.word(0)                                                                                                                                   // max_dual_source_render_targets
	w.word(1)                                                                                                                                   // max_render_targets
	w.word(0)                                                                                                                                   // max_samples
	w.word(primMask)                                                                                                                            // prim_mask
	w.word(0)                                                                                                                                   // max_tbo_size
	w.word(0)                                                                                                                                   // max_uniform_blocks
	w.word(1)                                                                                                                                   // max_viewports
	w.word(0)                                                                                                                                   // max_texture_gather_components
	v1 = slices.Clone(w.b)

	// virgl_caps_v2 continues after the 308 bytes of set 1.
	w.float(1)   // min_aliased_point_size
	w.float(1)   // max_aliased_point_size
	w.float(1)   // min_smooth_point_size
	w.float(1)   // max_smooth_point_size
	w.float(1)   // min_aliased_line_width
	w.float(1)   // max_aliased_line_width
	w.float(1)   // min_smooth_line_width
	w.float(1)   // max_smooth_line_width
	w.float(16)  // max_texture_lod_bias
	w.word(0)    // max_geom_output_vertices
	w.word(0)    // max_geom_total_output_components
	w.word(16)   // max_vertex_outputs
	w.word(16)   // max_vertex_attribs
	w.word(0)    // max_shader_patch_varyings
	w.word(0)    // min_texel_offset
	w.word(0)    // max_texel_offset
	w.word(0)    // min_texture_gather_offset
	w.word(0)    // max_texture_gather_offset
	w.word(256)  // texture_buffer_offset_alignment
	w.word(256)  // uniform_buffer_offset_alignment
	w.word(32)   // shader_buffer_offset_alignment
	w.word(0)    // capability_bits
	w.zeros(8)   // sample_locations
	w.word(0)    // max_vertex_attrib_stride
	w.word(0)    // max_shader_buffer_frag_compute
	w.word(0)    // max_shader_buffer_other_stages
	w.word(0)    // max_shader_image_frag_compute
	w.word(0)    // max_shader_image_other_stages
	w.word(0)    // max_image_samples
	w.word(0)    // max_compute_work_group_invocations
	w.word(0)    // max_compute_shared_memory_size
	w.zeros(3)   // max_compute_grid_size
	w.zeros(3)   // max_compute_block_size
	w.word(8192) // max_texture_2d_size
	w.word(256)  // max_texture_3d_size
	w.word(4096) // max_texture_cube_size
	w.word(0)    // max_combined_shader_buffers
	w.zeros(6)   // max_atomic_counters
	w.zeros(6)   // max_atomic_counter_buffers
	w.word(0)    // max_combined_atomic_counters
	w.word(0)    // max_combined_atomic_counter_buffers
	w.word(5)    // host_feature_check_version
	w.zeros(16)  // supported_readback_formats
	w.zeros(16)  // scanout
	w.word(0)    // capability_bits_v2
	w.word(0)    // max_video_memory
	name := rendererName(adapter)
	w.bytes(name[:]) // renderer
	w.float(0)       // max_anisotropy
	w.word(16)       // max_texture_samplers
	w.zeros(16)      // supported_multisample_formats
	w.word(65520)    // max_const_buffer_size[0], PIPE_SHADER_VERTEX; the decoder appends the sys vector
	w.word(65536)    // max_const_buffer_size[1], PIPE_SHADER_FRAGMENT
	w.zeros(4)       // max_const_buffer_size[2..5]
	w.word(0)        // num_video_caps
	w.zeros(128)     // video_caps[32], 16 bytes each
	w.word(0)        // max_uniform_block_size
	w.word(0)        // max_tcs_outputs
	w.word(0)        // max_tes_outputs

	return v1, w.b
}

// rendererName returns the renderer field for an adapter name. It removes control characters,
// cuts the name to 63 bytes at a UTF-8 boundary, and fills the rest with zero bytes.
func rendererName(adapter string) [rendererField]byte {
	var field [rendererField]byte
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, adapter)
	if len(name) > rendererField-1 {
		cut := rendererField - 1
		for cut > 0 && !utf8.RuneStart(name[cut]) {
			cut--
		}
		name = name[:cut]
	}
	copy(field[:], name)
	return field
}
