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

package builtinshader

import (
	"bytes"
	"fmt"
	"sync"
	"text/template"
)

// NV12UniformDwordCount is the size of the uniform block of the NV12 shaders in dwords: 64 bytes.
// graphicsdriver.NV12Uniforms fills it.
const NV12UniformDwordCount = 16

var (
	nv12Shaders  [FilterCount][AddressCount][]byte
	nv12ShadersM sync.Mutex
)

// nv12Helpers is the WGSL the NV12 shaders share.
//
// Source 0 is the Y plane, whose red channel is Y, and source 1 the chroma plane, at half the
// size, whose red and green channels are Cb and Cr. A position is in pixels of the Y plane, as
// v.src_pos is; the chroma of a luma position p is the texel at p * 0.5, so that a luma pixel
// reads the chroma texel it lies on (chroma sited at the center of its 2x2 luma pixels). The Y
// plane is alone on its texture, at its origin, as an external image is.
//
// nv12_tap never reads outside source image 0, nor outside the chroma texels u.uv_clamp
// bounds: those under the source region, which need not be all of the plane (see
// graphicsdriver.NV12Uniforms). A frame decoded into a 1920x1088 surface and drawn through a
// 1920x1080 sub-image then never shows its padding rows, with any filter.
const nv12Helpers = `
struct Uniforms {
	// The rows of the 3x4 matrix from (Y, Cb, Cr) to RGB.
	row0: vec4f,
	row1: vec4f,
	row2: vec4f,
	// The chroma texels a draw may read, inclusive: (minU, minV, maxU, maxV).
	uv_clamp: vec4f,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

// nv12_tap returns (Y, Cb, Cr) at the luma position p, clamped to source image 0.
fn nv12_tap(p: vec2f) -> vec3f {
	let origin = src0_origin();
	let q = clamp(p, origin, max(origin, origin + src0_size() - vec2f(1.0)));
	let y = src0_unsafe_at(q).x;
	let c = src1_unsafe_at(clamp(q * 0.5, u.uv_clamp.xy, u.uv_clamp.zw)).xy;
	return vec3f(y, c.x, c.y);
}

// nv12_rgb converts (Y, Cb, Cr) to RGB in [0, 1].
fn nv12_rgb(yuv: vec3f) -> vec3f {
	return clamp(vec3f(
		dot(u.row0.xyz, yuv) + u.row0.w,
		dot(u.row1.xyz, yuv) + u.row1.w,
		dot(u.row2.xyz, yuv) + u.row2.w,
	), vec3f(0.0), vec3f(1.0));
}

// nv12_inside returns 1 where the luma position p is inside source image 0, and 0 elsewhere.
fn nv12_inside(p: vec2f) -> f32 {
	let origin = src0_origin();
	let inside = step(origin, p) - step(origin + src0_size(), p);
	return inside.x * inside.y;
}
`

// nv12Sampling is the WGSL body of the fragment function of an NV12 shader.
//
// The filters take the taps the RGBA shaders take (see sampling): one for the nearest filter,
// and four luma texels for the others, each of which reads Y and the chroma under it. What
// is filtered is (Y, Cb, Cr), which is then converted: the conversion is affine, so that this is
// the same as filtering the converted colors, but for the clamp to [0, 1].
//
// The derivatives of the pixelated filter are taken first, before anything wraps or clamps a
// position and before any return: a derivative is defined in uniform control flow only, and that
// of a wrapped position jumps at the seam.
//
// An NV12 image has no alpha. With AddressClampToZero, the alpha of a fragment is how much of
// its filter footprint is inside the image, and its color that of the taps inside alone,
// premultiplied: a tap outside contributes nothing, instead of black, so that the edge of the
// image fades out without a dark fringe.
const nv12Sampling = `
{{if eq .Filter .FilterNearest}}
{{if eq .Address .AddressUnsafe}}
	return vec4f(nv12_rgb(nv12_tap(v.src_pos)), 1.0) * v.color;
{{else if eq .Address .AddressClampToZero}}
	let a = nv12_inside(v.src_pos);
	if a <= 0.0 {
		return vec4f(0.0);
	}
	return vec4f(nv12_rgb(nv12_tap(v.src_pos)) * a, a) * v.color;
{{else if eq .Address .AddressRepeat}}
	// The center of the texel is wrapped, not the position: one within a rounding error of the
	// edge of a texel would wrap onto the next.
	return vec4f(nv12_rgb(nv12_tap(adjust_src_pos_for_address_repeat(floor(v.src_pos) + 0.5))), 1.0) * v.color;
{{end}}
{{else}}
{{if eq .Filter .FilterLinear}}
	let p1 = v.src_pos + 0.5;
	let rate = fract(p1);
{{else if eq .Filter .FilterPixelated}}
	// inversed_scale is the size of the region on the source image.
	// The size is the inverse of the geometry-matrix scale.
	// Cap the inversed_scale to 1 as dpdx/dpdy is not accurate on some machines (#3182).
	let inversed_scale = min(vec2f(abs(dpdx(v.src_pos.x)), abs(dpdy(v.src_pos.y))), vec2f(1.0));
	let p1 = v.src_pos + inversed_scale / 2.0;
	// Without a scale, the fragment is all in the texel of its position: that of p1.
	var rate = vec2f(1.0);
	if inversed_scale.x != 0.0 {
		rate.x = clamp(fract(p1.x) / inversed_scale.x, 0.0, 1.0);
	}
	if inversed_scale.y != 0.0 {
		rate.y = clamp(fract(p1.y) / inversed_scale.y, 0.0, 1.0);
	}
{{end}}

	// The four luma taps, at the centers of the texel of p1 and of the one before it on each
	// axis: rate is how far p1 is into its texel, so that the texel before has what is left. The
	// rate and the texels come from the one p1. A texel taken from a position of its own, half a
	// pixel or less before p1, is another texel when the two round to different sides of an edge
	// between texels, which they do where a draw at the size of the image puts every p1 on one;
	// and a tap at a center is far from any edge, so that wrapping or clamping it moves it to no
	// other texel.
	let c1 = floor(p1) + 0.5;
	let c0 = c1 - 1.0;
{{if eq .Address .AddressRepeat}}
	// Each tap is wrapped by itself, after the rate is taken, and reads the chroma under where it
	// wrapped to: at the seam of a period of odd size, the chroma of the taps on its two sides is
	// not that of neighboring positions.
	let t0 = adjust_src_pos_for_address_repeat(c0);
	let t1 = adjust_src_pos_for_address_repeat(vec2f(c1.x, c0.y));
	let t2 = adjust_src_pos_for_address_repeat(vec2f(c0.x, c1.y));
	let t3 = adjust_src_pos_for_address_repeat(c1);
{{else}}
	let t0 = c0;
	let t1 = vec2f(c1.x, c0.y);
	let t2 = vec2f(c0.x, c1.y);
	let t3 = c1;
{{end}}

{{if eq .Address .AddressClampToZero}}
	// The weight of each tap, or 0 for a tap outside the image.
	let w0 = (1.0 - rate.x) * (1.0 - rate.y) * nv12_inside(t0);
	let w1 = rate.x * (1.0 - rate.y) * nv12_inside(t1);
	let w2 = (1.0 - rate.x) * rate.y * nv12_inside(t2);
	let w3 = rate.x * rate.y * nv12_inside(t3);
	let a = w0 + w1 + w2 + w3;
	if a <= 0.0 {
		return vec4f(0.0);
	}
	let yuv = (w0 * nv12_tap(t0) + w1 * nv12_tap(t1) + w2 * nv12_tap(t2) + w3 * nv12_tap(t3)) / a;
	let coverage = min(a, 1.0);
	return vec4f(nv12_rgb(yuv) * coverage, coverage) * v.color;
{{else}}
	let yuv = mix(mix(nv12_tap(t0), nv12_tap(t1), rate.x), mix(nv12_tap(t2), nv12_tap(t3), rate.x), rate.y);
	return vec4f(nv12_rgb(yuv), 1.0) * v.color;
{{end}}
{{end}}
`

var nv12Tmpl = template.Must(template.New("nv12").Parse(nv12Helpers + Repeat + `
fn fragment(v: Vertex) -> vec4f {
` + nv12Sampling + `
}
`))

// NV12ShaderSource returns the WGSL source of the shader that draws an NV12 external image with
// filter and address: source 0 is its Y plane and source 1 its chroma plane, and the uniform
// block, of NV12UniformDwordCount dwords, is what graphicsdriver.NV12Uniforms returns. The
// result is premultiplied RGBA, scaled by the vertex color as the RGBA shaders' is (see
// ShaderSource), with alpha 1 but outside the image with AddressClampToZero.
func NV12ShaderSource(filter Filter, address Address) []byte {
	if filter < 0 || filter >= FilterCount {
		panic(fmt.Sprintf("builtinshader: invalid filter %d", filter))
	}
	if address < 0 || address >= AddressCount {
		panic(fmt.Sprintf("builtinshader: invalid address %d", address))
	}
	nv12ShadersM.Lock()
	defer nv12ShadersM.Unlock()

	if s := nv12Shaders[filter][address]; s != nil {
		return s
	}

	var buf bytes.Buffer
	if err := nv12Tmpl.Execute(&buf, NewParams(filter, address)); err != nil {
		panic(fmt.Sprintf("builtinshader: nv12Tmpl.Execute failed: %v", err))
	}

	b := buf.Bytes()
	nv12Shaders[filter][address] = b
	return b
}
