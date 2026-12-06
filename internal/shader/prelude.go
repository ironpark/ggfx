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

package shader

import (
	"fmt"
	"strings"
)

// The names of the entry points the prelude declares. Backends look them up by these names.
const (
	VertexEntryPoint   = "ggfx_vertex"
	FragmentEntryPoint = "ggfx_fragment"
)

// Prelude returns the WGSL that is prepended to every user shader. It declares the internal
// uniform block, the source textures, the vertex entry point, the fragment entry point that calls
// the user's fragment function, and the helper functions a shader may call.
//
// The internal uniform block is bound at group 0 binding 0, the source textures at group 0
// bindings 1..textureCount, and a user's uniform block, if any, at group 1 binding 0.
func Prelude(textureCount int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `struct GgfxInternal {
	dst_texture_size: vec2f,
	dst_origin: vec2f,
	dst_size: vec2f,
	src_texture_sizes: array<vec4f, %[1]d>,
	src_origins: array<vec4f, %[1]d>,
	src_sizes: array<vec4f, %[1]d>,
	projection: mat4x4f,
}
@group(0) @binding(0) var<uniform> ggfx_internal: GgfxInternal;
`, textureCount)
	for i := range textureCount {
		fmt.Fprintf(&b, "@group(0) @binding(%d) var ggfx_src%d: texture_2d<f32>;\n", i+1, i)
	}
	b.WriteString(`
// Vertex is what the fragment function receives: the fragment's position on the destination
// texture in pixels, the corresponding position on the first source texture in pixels, the vertex
// color, and the custom vertex values.
struct Vertex {
	position: vec4f,
	src_pos: vec2f,
	color: vec4f,
	custom: vec4f,
}

struct GgfxVertexIn {
	@location(0) dst_pos: vec2f,
	@location(1) src_pos: vec2f,
	@location(2) color: vec4f,
	@location(3) custom: vec4f,
}

struct GgfxVertexOut {
	@builtin(position) position: vec4f,
	@location(0) src_pos: vec2f,
	@location(1) color: vec4f,
	@location(2) custom: vec4f,
}

@vertex fn ggfx_vertex(in: GgfxVertexIn) -> GgfxVertexOut {
	var out: GgfxVertexOut;
	out.position = ggfx_internal.projection * vec4f(in.dst_pos, 0.0, 1.0);
	out.src_pos = in.src_pos;
	out.color = in.color;
	out.custom = in.custom;
	return out;
}

var<private> ggfx_front_facing: bool;

@fragment fn ggfx_fragment(in: GgfxVertexOut, @builtin(front_facing) ff: bool) -> @location(0) vec4f {
	ggfx_front_facing = ff;
	var v: Vertex;
	v.position = in.position;
	v.src_pos = in.src_pos;
	v.color = in.color;
	v.custom = in.custom;
	return fragment(v);
}

// front_facing reports whether the current fragment belongs to a front-facing triangle.
fn front_facing() -> bool { return ggfx_front_facing; }

// dst_texture_size returns the size of the destination texture in pixels.
fn dst_texture_size() -> vec2f { return ggfx_internal.dst_texture_size; }

// dst_origin returns the origin of the destination image on its texture in pixels.
fn dst_origin() -> vec2f { return ggfx_internal.dst_origin; }

// dst_size returns the size of the destination image in pixels.
fn dst_size() -> vec2f { return ggfx_internal.dst_size; }

// src_texture_size returns the size of the first source texture in pixels.
fn src_texture_size() -> vec2f { return ggfx_internal.src_texture_sizes[0].xy; }
`)
	for i := range textureCount {
		fmt.Fprintf(&b, `
// src%[1]d_texture_size returns the size of source texture %[1]d in pixels.
fn src%[1]d_texture_size() -> vec2f { return ggfx_internal.src_texture_sizes[%[1]d].xy; }

// src%[1]d_origin returns the origin of source image %[1]d on its texture in pixels.
fn src%[1]d_origin() -> vec2f { return ggfx_internal.src_origins[%[1]d].xy; }

// src%[1]d_size returns the size of source image %[1]d in pixels.
fn src%[1]d_size() -> vec2f { return ggfx_internal.src_sizes[%[1]d].xy; }

// src%[1]d_unsafe_at returns the color at pos on source texture %[1]d without checking that pos is
// inside the source image. pos is in pixels of source texture %[1]d.
fn src%[1]d_unsafe_at(pos: vec2f) -> vec4f {
	return textureLoad(ggfx_src%[1]d, vec2i(pos), 0);
}

// src%[1]d_at returns the color at pos on source texture %[1]d, or transparent black when pos is
// outside source image %[1]d. pos is in pixels of source texture %[1]d.
fn src%[1]d_at(pos: vec2f) -> vec4f {
	let origin = ggfx_internal.src_origins[%[1]d].xy;
	let size = ggfx_internal.src_sizes[%[1]d].xy;
	let inside = step(origin, pos) - step(origin + size, pos);
	let clamped = clamp(pos, origin, max(origin, origin + size - vec2f(1.0)));
	return textureLoad(ggfx_src%[1]d, vec2i(clamped), 0) * inside.x * inside.y;
}
`, i)
		if i == 0 {
			continue
		}
		fmt.Fprintf(&b, `
// src%[1]d_unsafe_at_from_src0 is src%[1]d_unsafe_at with pos given in pixels of source texture 0.
fn src%[1]d_unsafe_at_from_src0(pos: vec2f) -> vec4f {
	return src%[1]d_unsafe_at(pos - ggfx_internal.src_origins[0].xy + ggfx_internal.src_origins[%[1]d].xy);
}

// src%[1]d_at_from_src0 is src%[1]d_at with pos given in pixels of source texture 0.
fn src%[1]d_at_from_src0(pos: vec2f) -> vec4f {
	return src%[1]d_at(pos - ggfx_internal.src_origins[0].xy + ggfx_internal.src_origins[%[1]d].xy);
}
`, i)
	}
	return b.String()
}

// Prelude3D returns the WGSL prepended to every 3D user shader. It declares the same internal
// uniform block (group 0 binding 0) and source textures (group 0 bindings 1..textureCount) as
// Prelude, plus 3D vertex/fragment structs, a vertex entry point calling the user's
// `fn vertex(v: Vertex3D) -> VertexOut3D`, a fragment entry point calling the user's
// `fn fragment(v: Fragment3D) -> vec4f`, and normalized [0, 1] UV bilinear sampling helpers.
func Prelude3D(textureCount int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `struct GgfxInternal {
	dst_texture_size: vec2f,
	dst_origin: vec2f,
	dst_size: vec2f,
	src_texture_sizes: array<vec4f, %[1]d>,
	src_origins: array<vec4f, %[1]d>,
	src_sizes: array<vec4f, %[1]d>,
	projection: mat4x4f,
}
@group(0) @binding(0) var<uniform> ggfx_internal: GgfxInternal;
`, textureCount)
	for i := range textureCount {
		fmt.Fprintf(&b, "@group(0) @binding(%d) var ggfx_src%d: texture_2d<f32>;\n", i+1, i)
	}
	b.WriteString(`
struct Vertex3D {
	position: vec3f,
	normal:   vec3f,
	uv:       vec2f,
	color:    vec4f,
}

struct VertexOut3D {
	clip_pos:   vec4f,
	world_pos:  vec3f,
	world_norm: vec3f,
	uv:         vec2f,
	color:      vec4f,
	extra:      vec4f,
}

struct Fragment3D {
	position:   vec4f,
	world_pos:  vec3f,
	world_norm: vec3f,
	uv:         vec2f,
	color:      vec4f,
	extra:      vec4f,
}

struct GgfxVertexIn {
	@location(0) dst_pos: vec2f,
	@location(1) src_pos: vec2f,
	@location(2) color: vec4f,
	@location(3) custom: vec4f,
}

struct GgfxVertexOut3D {
	@builtin(position) position: vec4f,
	@location(0) world_pos:  vec3f,
	@location(1) world_norm: vec3f,
	@location(2) uv:         vec2f,
	@location(3) color:      vec4f,
	@location(4) extra:      vec4f,
}

@vertex fn ggfx_vertex(in: GgfxVertexIn) -> GgfxVertexOut3D {
	var v: Vertex3D;
	v.position = vec3f(in.dst_pos.x, in.dst_pos.y, in.custom.x);
	v.normal = vec3f(in.custom.y, in.custom.z, in.custom.w);
	v.uv = in.src_pos;
	v.color = in.color;
	let u = vertex(v);
	var clip = u.clip_pos;
	let y_sign = ggfx_internal.projection[0][0];
	let z_scale = ggfx_internal.projection[1][1];
	let z_bias = ggfx_internal.projection[2][2];
	let tex = ggfx_internal.dst_texture_size;
	let dst_o = ggfx_internal.dst_origin;
	let dst_s = ggfx_internal.dst_size;
	let sx = dst_s.x / tex.x;
	let bx = (2.0 * dst_o.x + dst_s.x) / tex.x - 1.0;
	let sy = dst_s.y / tex.y;
	let by = 1.0 - (2.0 * dst_o.y + dst_s.y) / tex.y;
	clip.x = clip.x * sx + clip.w * bx;
	clip.y = y_sign * (clip.y * sy + clip.w * by);
	clip.z = clip.z * z_scale + clip.w * z_bias;
	var out: GgfxVertexOut3D;
	out.position = clip;
	out.world_pos = u.world_pos;
	out.world_norm = u.world_norm;
	out.uv = u.uv;
	out.color = u.color;
	out.extra = u.extra;
	return out;
}

var<private> ggfx_front_facing: bool;

@fragment fn ggfx_fragment(in: GgfxVertexOut3D, @builtin(front_facing) ff: bool) -> @location(0) vec4f {
	ggfx_front_facing = ff;
	var f: Fragment3D;
	f.position = in.position;
	f.world_pos = in.world_pos;
	f.world_norm = in.world_norm;
	f.uv = in.uv;
	f.color = in.color;
	f.extra = in.extra;
	return fragment(f);
}

// front_facing reports whether the current fragment belongs to a front-facing triangle.
fn front_facing() -> bool { return ggfx_front_facing; }

// dst_texture_size returns the size of the destination texture in pixels.
fn dst_texture_size() -> vec2f { return ggfx_internal.dst_texture_size; }

// dst_origin returns the origin of the destination image on its texture in pixels.
fn dst_origin() -> vec2f { return ggfx_internal.dst_origin; }

// dst_size returns the size of the destination image in pixels.
fn dst_size() -> vec2f { return ggfx_internal.dst_size; }

// src_texture_size returns the size of the first source texture in pixels.
fn src_texture_size() -> vec2f { return ggfx_internal.src_texture_sizes[0].xy; }
`)
	for i := range textureCount {
		fmt.Fprintf(&b, `
// src%[1]d_texture_size returns the size of source texture %[1]d in pixels.
fn src%[1]d_texture_size() -> vec2f { return ggfx_internal.src_texture_sizes[%[1]d].xy; }

// src%[1]d_origin returns the origin of source image %[1]d on its texture in pixels.
fn src%[1]d_origin() -> vec2f { return ggfx_internal.src_origins[%[1]d].xy; }

// src%[1]d_size returns the size of source image %[1]d in pixels.
fn src%[1]d_size() -> vec2f { return ggfx_internal.src_sizes[%[1]d].xy; }

// src%[1]d_has_texture reports whether source image %[1]d is bound.
fn src%[1]d_has_texture() -> bool { return ggfx_internal.src_sizes[%[1]d].x > 0.0; }

// src%[1]d_unsafe_at returns the color at pos on source texture %[1]d without checking bounds.
fn src%[1]d_unsafe_at(pos: vec2f) -> vec4f {
	return textureLoad(ggfx_src%[1]d, vec2i(pos), 0);
}

// src%[1]d_at returns the color at pos on source texture %[1]d, or transparent black outside source image %[1]d.
fn src%[1]d_at(pos: vec2f) -> vec4f {
	let origin = ggfx_internal.src_origins[%[1]d].xy;
	let size = ggfx_internal.src_sizes[%[1]d].xy;
	let inside = step(origin, pos) - step(origin + size, pos);
	let clamped = clamp(pos, origin, max(origin, origin + size - vec2f(1.0)));
	return textureLoad(ggfx_src%[1]d, vec2i(clamped), 0) * inside.x * inside.y;
}

// sample_src%[1]d bilinearly samples source image %[1]d at normalized UV coordinates with repeat wrapping.
fn sample_src%[1]d(uv: vec2f) -> vec4f {
	let origin = ggfx_internal.src_origins[%[1]d].xy;
	let size = ggfx_internal.src_sizes[%[1]d].xy;
	if size.x <= 0.0 || size.y <= 0.0 {
		return vec4f(0.0);
	}
	let p = fract(uv) * size - vec2f(0.5);
	let f = fract(p);
	let p0 = floor(p);
	let p1 = p0 + vec2f(1.0);
	let w0 = p0 + (vec2f(1.0) - step(vec2f(0.0), p0)) * size;
	let w1 = p1 - step(size, p1) * size;
	let max_idx = max(vec2i(0, 0), vec2i(size) - vec2i(1, 1));
	let i0 = clamp(vec2i(w0), vec2i(0, 0), max_idx);
	let i1 = clamp(vec2i(w1), vec2i(0, 0), max_idx);
	let o = vec2i(origin);
	let c00 = textureLoad(ggfx_src%[1]d, o + vec2i(i0.x, i0.y), 0);
	let c10 = textureLoad(ggfx_src%[1]d, o + vec2i(i1.x, i0.y), 0);
	let c01 = textureLoad(ggfx_src%[1]d, o + vec2i(i0.x, i1.y), 0);
	let c11 = textureLoad(ggfx_src%[1]d, o + vec2i(i1.x, i1.y), 0);
	return mix(mix(c00, c10, f.x), mix(c01, c11, f.x), f.y);
}

// sample_src%[1]d_clamp bilinearly samples source image %[1]d at normalized UV coordinates with clamp-to-edge wrapping.
fn sample_src%[1]d_clamp(uv: vec2f) -> vec4f {
	let origin = ggfx_internal.src_origins[%[1]d].xy;
	let size = ggfx_internal.src_sizes[%[1]d].xy;
	if size.x <= 0.0 || size.y <= 0.0 {
		return vec4f(0.0);
	}
	let p = clamp(uv, vec2f(0.0), vec2f(1.0)) * size - vec2f(0.5);
	let f = fract(p);
	let p0 = floor(p);
	let max_idx = max(vec2i(0, 0), vec2i(size) - vec2i(1, 1));
	let i0 = clamp(vec2i(p0), vec2i(0, 0), max_idx);
	let i1 = clamp(vec2i(p0) + vec2i(1, 1), vec2i(0, 0), max_idx);
	let o = vec2i(origin);
	let c00 = textureLoad(ggfx_src%[1]d, o + vec2i(i0.x, i0.y), 0);
	let c10 = textureLoad(ggfx_src%[1]d, o + vec2i(i1.x, i0.y), 0);
	let c01 = textureLoad(ggfx_src%[1]d, o + vec2i(i0.x, i1.y), 0);
	let c11 = textureLoad(ggfx_src%[1]d, o + vec2i(i1.x, i1.y), 0);
	return mix(mix(c00, c10, f.x), mix(c01, c11, f.x), f.y);
}
`, i)
	}
	return b.String()
}
