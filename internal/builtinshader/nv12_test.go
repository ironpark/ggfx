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

package builtinshader_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

var nv12Targets = []graphicsdriver.ShaderTarget{
	{Language: graphicsdriver.ShaderLanguageMSL},
	{Language: graphicsdriver.ShaderLanguageHLSL, Version: 50},
	{Language: graphicsdriver.ShaderLanguageGLSL, Version: 330},
	{Language: graphicsdriver.ShaderLanguageGLSLES, Version: 300},
	{Language: graphicsdriver.ShaderLanguageSPIRV, Version: 10},
}

func forEachNV12Shader(t *testing.T, f func(t *testing.T, filter builtinshader.Filter, address builtinshader.Address, src string)) {
	t.Helper()
	for filter := builtinshader.Filter(0); filter < builtinshader.FilterCount; filter++ {
		for address := builtinshader.Address(0); address < builtinshader.AddressCount; address++ {
			t.Run(fmt.Sprintf("filter_%d_address_%d", filter, address), func(t *testing.T) {
				f(t, filter, address, string(builtinshader.NV12ShaderSource(filter, address)))
			})
		}
	}
}

// Every one of the nine NV12 shaders translates to every backend's language, and takes the 64-byte
// uniform block graphicsdriver.NV12Uniforms fills.
func TestNV12ShadersCompileAllBackends(t *testing.T) {
	if len(nv12Targets) != 5 {
		t.Fatalf("%d shader targets, want the 5 backends'", len(nv12Targets))
	}
	count := 0
	forEachNV12Shader(t, func(t *testing.T, filter builtinshader.Filter, address builtinshader.Address, src string) {
		count++
		prog, err := shader.CompileUser([]byte(src))
		if err != nil {
			t.Fatalf("CompileUser: %v\nsource:\n%s", err, src)
		}

		if got, want := prog.UniformDwordCount, builtinshader.NV12UniformDwordCount; got != want {
			t.Errorf("UniformDwordCount = %d, want %d", got, want)
		}
		if got, want := prog.UniformDwordCount, graphicsdriver.NV12UniformDwordCount; got != want {
			t.Errorf("UniformDwordCount = %d, want graphicsdriver.NV12UniformDwordCount (%d)", got, want)
		}
		if builtinshader.NV12UniformDwordCount != 16 {
			t.Errorf("NV12UniformDwordCount = %d, want 16", builtinshader.NV12UniformDwordCount)
		}
		// The members are at the offsets NV12Uniforms writes them at: a vec4f each, in order.
		wantNames := []string{"row0", "row1", "row2", "uv_clamp"}
		if len(prog.Uniforms) != len(wantNames) {
			t.Fatalf("%d uniforms, want %d (%v)", len(prog.Uniforms), len(wantNames), wantNames)
		}
		for k, u := range prog.Uniforms {
			if u.Name != wantNames[k] {
				t.Errorf("uniform %d is %q, want %q", k, u.Name, wantNames[k])
			}
			if want := []int{4 * k, 4*k + 1, 4*k + 2, 4*k + 3}; !slices.Equal(u.Slots, want) {
				t.Errorf("uniform %q is at dwords %v, want %v", u.Name, u.Slots, want)
			}
		}

		// The shaders bound their reads by the source region, which a draw gives them.
		if !prog.ReadsSrcRegions {
			t.Error("ReadsSrcRegions = false: the shader does not clamp to the source region")
		}
		if prog.Is3D {
			t.Error("Is3D = true")
		}

		for _, target := range nv12Targets {
			vs, err := prog.VertexStage(target)
			if err != nil {
				t.Errorf("VertexStage(%v): %v", target, err)
			}
			if len(vs.Code) == 0 {
				t.Errorf("VertexStage(%v) is empty", target)
			}
			fs, err := prog.FragmentStage(target)
			if err != nil {
				t.Errorf("FragmentStage(%v): %v", target, err)
			}
			if len(fs.Code) == 0 {
				t.Errorf("FragmentStage(%v) is empty", target)
			}
			// HLSL Shader Model 5.0 (D3DCompile) does not provide the SM 6.0 select() intrinsic.
			if target.Language == graphicsdriver.ShaderLanguageHLSL && target.Version == 50 {
				if strings.Contains(string(vs.Code), "select(") {
					t.Errorf("VertexStage HLSL SM 5.0 contains unsupported select() intrinsic:\n%s", vs.Code)
				}
				if strings.Contains(string(fs.Code), "select(") {
					t.Errorf("FragmentStage HLSL SM 5.0 contains unsupported select() intrinsic:\n%s", fs.Code)
				}
			}
		}
	})
	if want := builtinshader.FilterCount * builtinshader.AddressCount; count != want || want != 9 {
		t.Errorf("%d NV12 shaders, want 9", count)
	}
}

// The source is cached, and is not that of the RGBA shader of the same filter and address.
func TestNV12ShaderSourceIsCachedAndDistinct(t *testing.T) {
	seen := map[string]bool{}
	forEachNV12Shader(t, func(t *testing.T, filter builtinshader.Filter, address builtinshader.Address, src string) {
		a := builtinshader.NV12ShaderSource(filter, address)
		b := builtinshader.NV12ShaderSource(filter, address)
		if &a[0] != &b[0] {
			t.Error("NV12ShaderSource does not cache its result")
		}
		if src == string(builtinshader.ShaderSource(filter, address)) {
			t.Error("the NV12 shader is the RGBA shader")
		}
		if seen[src] {
			t.Error("two NV12 shaders have the same source")
		}
		seen[src] = true
	})
}

func TestNV12ShaderSourceInvalidArguments(t *testing.T) {
	for name, f := range map[string]func(){
		"filter":  func() { builtinshader.NV12ShaderSource(builtinshader.FilterCount, builtinshader.AddressUnsafe) },
		"address": func() { builtinshader.NV12ShaderSource(builtinshader.FilterNearest, builtinshader.AddressCount) },
		"negative": func() {
			builtinshader.NV12ShaderSource(-1, builtinshader.AddressUnsafe)
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("NV12ShaderSource did not panic")
				}
			}()
			f()
		})
	}
}

// fragmentBody returns the body of the fragment function of src.
func fragmentBody(t *testing.T, src string) string {
	t.Helper()
	idx := strings.Index(src, "fn fragment(v: Vertex) -> vec4f {")
	if idx < 0 {
		t.Fatalf("no fragment function in:\n%s", src)
	}
	return src[idx:]
}

// Every tap goes through nv12_tap, which clamps the luma position to the source region and the
// chroma position to the uniform's bounds: no shader reads either plane in any other way, so
// none reads the padding of a frame under a sub-image.
func TestNV12ShadersClampEveryTap(t *testing.T) {
	forEachNV12Shader(t, func(t *testing.T, filter builtinshader.Filter, address builtinshader.Address, src string) {
		for _, want := range []string{
			"let q = clamp(p, origin, max(origin, origin + src0_size() - vec2f(1.0)));",
			"src0_unsafe_at(q).x",
			"src1_unsafe_at(clamp(q * 0.5, u.uv_clamp.xy, u.uv_clamp.zw)).xy",
			"@group(1) @binding(0) var<uniform> u: Uniforms;",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("the shader lacks %q:\n%s", want, src)
			}
		}
		// The planes are read in nv12_tap alone.
		if n := strings.Count(src, "src0_unsafe_at("); n != 1 {
			t.Errorf("%d reads of the Y plane in the source, want the one of nv12_tap", n)
		}
		if n := strings.Count(src, "src1_unsafe_at("); n != 1 {
			t.Errorf("%d reads of the chroma plane in the source, want the one of nv12_tap", n)
		}
		for _, unwanted := range []string{"src0_at(", "src1_at(", "src2_", "src3_", "textureLoad("} {
			if strings.Contains(src, unwanted) {
				t.Errorf("the shader reads a source with %q", unwanted)
			}
		}

		body := fragmentBody(t, src)
		taps := strings.Count(body, "nv12_tap(")
		want := 4
		if filter == builtinshader.FilterNearest {
			want = 1
		}
		if taps != want {
			t.Errorf("%d taps in the fragment function, want %d:\n%s", taps, want, body)
		}
	})
}

// The pixelated filter takes its derivatives before any position is wrapped or clamped, and
// before any return. Along an axis the derivative of which is 0, where a fragment is all in the
// texel of its position, the rate stays the 1 it starts as: all of that texel, the tap at p1.
func TestNV12PixelatedDerivativesComeFirst(t *testing.T) {
	for address := builtinshader.Address(0); address < builtinshader.AddressCount; address++ {
		src := string(builtinshader.NV12ShaderSource(builtinshader.FilterPixelated, address))
		body := fragmentBody(t, src)

		const derivatives = "let inversed_scale = min(vec2f(abs(dpdx(v.src_pos.x)), abs(dpdy(v.src_pos.y))), vec2f(1.0));"
		dIdx := strings.Index(body, derivatives)
		if dIdx < 0 {
			t.Fatalf("address %d: the derivatives are missing:\n%s", address, body)
		}
		for _, later := range []string{"adjust_src_pos_for_address_repeat(", "nv12_tap(", "nv12_inside(", "return", "clamp("} {
			idx := strings.Index(body, later)
			if idx >= 0 && idx < dIdx {
				t.Errorf("address %d: %q comes before the derivatives", address, later)
			}
		}
		for _, branch := range []string{
			"if inversed_scale.x != 0.0 {\n\t\trate.x = clamp(fract(p1.x) / inversed_scale.x, 0.0, 1.0);",
			"if inversed_scale.y != 0.0 {\n\t\trate.y = clamp(fract(p1.y) / inversed_scale.y, 0.0, 1.0);",
		} {
			if !strings.Contains(body, branch) {
				t.Errorf("address %d: the per-axis branch %q is missing:\n%s", address, branch, body)
			}
		}
		if !strings.Contains(body, "var rate = vec2f(1.0);") {
			t.Errorf("address %d: the rate does not start as 1:\n%s", address, body)
		}
		if strings.Count(src, "dpdx(") != 1 || strings.Count(src, "dpdy(") != 1 {
			t.Errorf("address %d: the derivatives are taken more than once", address)
		}
	}
	// No other filter takes a derivative.
	for _, filter := range []builtinshader.Filter{builtinshader.FilterNearest, builtinshader.FilterLinear} {
		for address := builtinshader.Address(0); address < builtinshader.AddressCount; address++ {
			src := string(builtinshader.NV12ShaderSource(filter, address))
			if strings.Contains(src, "dpdx(") || strings.Contains(src, "dpdy(") {
				t.Errorf("filter %d address %d takes a derivative", filter, address)
			}
		}
	}
}

// With AddressRepeat every luma tap is wrapped by itself, after the rate is taken from the
// unwrapped position, and reads Y and chroma where it wrapped to.
func TestNV12RepeatWrapsEachTap(t *testing.T) {
	for _, filter := range []builtinshader.Filter{builtinshader.FilterLinear, builtinshader.FilterPixelated} {
		src := string(builtinshader.NV12ShaderSource(filter, builtinshader.AddressRepeat))
		body := fragmentBody(t, src)
		wraps := []string{
			"let t0 = adjust_src_pos_for_address_repeat(c0);",
			"let t1 = adjust_src_pos_for_address_repeat(vec2f(c1.x, c0.y));",
			"let t2 = adjust_src_pos_for_address_repeat(vec2f(c0.x, c1.y));",
			"let t3 = adjust_src_pos_for_address_repeat(c1);",
		}
		rateIdx := strings.Index(body, "rate = fract(p1);")
		if rateIdx < 0 {
			rateIdx = strings.LastIndex(body, "rate.y = clamp(fract(p1.y)")
		}
		if rateIdx < 0 {
			t.Fatalf("filter %d: no rate:\n%s", filter, body)
		}
		for _, w := range wraps {
			idx := strings.Index(body, w)
			if idx < 0 {
				t.Errorf("filter %d: %q is missing:\n%s", filter, w, body)
				continue
			}
			if idx < rateIdx {
				t.Errorf("filter %d: %q comes before the rate", filter, w)
			}
		}
		if n := strings.Count(body, "adjust_src_pos_for_address_repeat("); n != 4 {
			t.Errorf("filter %d: %d wraps, want one a tap (4)", filter, n)
		}
		if !strings.Contains(body, "mix(mix(nv12_tap(t0), nv12_tap(t1), rate.x), mix(nv12_tap(t2), nv12_tap(t3), rate.x), rate.y)") {
			t.Errorf("filter %d: the taps read are not the wrapped ones:\n%s", filter, body)
		}
		if !strings.Contains(src, "r.x >= origin.x + size.x || r.x < origin.x") {
			t.Errorf("filter %d: the repeat helper lacks its boundary guards", filter)
		}
	}

	src := string(builtinshader.NV12ShaderSource(builtinshader.FilterNearest, builtinshader.AddressRepeat))
	if !strings.Contains(src, "nv12_tap(adjust_src_pos_for_address_repeat(floor(v.src_pos) + 0.5))") {
		t.Errorf("nearest: the tap is not wrapped:\n%s", src)
	}

	// The other address modes wrap nothing.
	for filter := builtinshader.Filter(0); filter < builtinshader.FilterCount; filter++ {
		for _, address := range []builtinshader.Address{builtinshader.AddressUnsafe, builtinshader.AddressClampToZero} {
			if strings.Contains(string(builtinshader.NV12ShaderSource(filter, address)), "adjust_src_pos_for_address_repeat") {
				t.Errorf("filter %d address %d wraps", filter, address)
			}
		}
	}
}

// With AddressClampToZero the alpha is the coverage of the taps inside the image, a fragment with
// none is transparent, and the color is that of the taps inside, normalized, then premultiplied:
// a tap outside darkens nothing.
func TestNV12ClampToZeroIsCoveragePremultiplied(t *testing.T) {
	for _, filter := range []builtinshader.Filter{builtinshader.FilterLinear, builtinshader.FilterPixelated} {
		src := string(builtinshader.NV12ShaderSource(filter, builtinshader.AddressClampToZero))
		body := fragmentBody(t, src)
		ordered := []string{
			"let w0 = (1.0 - rate.x) * (1.0 - rate.y) * nv12_inside(t0);",
			"let w1 = rate.x * (1.0 - rate.y) * nv12_inside(t1);",
			"let w2 = (1.0 - rate.x) * rate.y * nv12_inside(t2);",
			"let w3 = rate.x * rate.y * nv12_inside(t3);",
			"let a = w0 + w1 + w2 + w3;",
			"if a <= 0.0 {\n\t\treturn vec4f(0.0);\n\t}",
			"let yuv = (w0 * nv12_tap(t0) + w1 * nv12_tap(t1) + w2 * nv12_tap(t2) + w3 * nv12_tap(t3)) / a;",
			"let coverage = min(a, 1.0);",
			"return vec4f(nv12_rgb(yuv) * coverage, coverage) * v.color;",
		}
		at := 0
		for _, want := range ordered {
			idx := strings.Index(body[at:], want)
			if idx < 0 {
				t.Fatalf("filter %d: %q is missing or out of order:\n%s", filter, want, body)
			}
			at += idx + len(want)
		}
	}

	src := string(builtinshader.NV12ShaderSource(builtinshader.FilterNearest, builtinshader.AddressClampToZero))
	body := fragmentBody(t, src)
	for _, want := range []string{
		"let a = nv12_inside(v.src_pos);",
		"if a <= 0.0 {\n\t\treturn vec4f(0.0);\n\t}",
		"return vec4f(nv12_rgb(nv12_tap(v.src_pos)) * a, a) * v.color;",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("nearest: %q is missing:\n%s", want, body)
		}
	}

	// nv12_inside is the test src0_at makes.
	if !strings.Contains(src, "let inside = step(origin, p) - step(origin + src0_size(), p);") {
		t.Errorf("nv12_inside is not the region test of src0_at:\n%s", src)
	}

	// The other address modes are opaque: alpha 1, and no coverage.
	for filter := builtinshader.Filter(0); filter < builtinshader.FilterCount; filter++ {
		for _, address := range []builtinshader.Address{builtinshader.AddressUnsafe, builtinshader.AddressRepeat} {
			body := fragmentBody(t, string(builtinshader.NV12ShaderSource(filter, address)))
			if strings.Contains(body, "nv12_inside(") || strings.Contains(body, "vec4f(0.0)") {
				t.Errorf("filter %d address %d has a coverage", filter, address)
			}
			if !strings.Contains(body, ", 1.0) * v.color;") {
				t.Errorf("filter %d address %d is not opaque times the vertex color:\n%s", filter, address, body)
			}
		}
	}
}

// The conversion clamps to [0, 1]: out-of-range samples, as limited-range video has above white
// and below black, give neither a negative color nor one above the alpha.
func TestNV12ConversionClamps(t *testing.T) {
	src := string(builtinshader.NV12ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	for _, want := range []string{
		"dot(u.row0.xyz, yuv) + u.row0.w,",
		"dot(u.row1.xyz, yuv) + u.row1.w,",
		"dot(u.row2.xyz, yuv) + u.row2.w,",
		"), vec3f(0.0), vec3f(1.0));",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the conversion lacks %q:\n%s", want, src)
		}
	}
}

// The taps of the linear and the pixelated filters are the centers of the texel of the one
// position p1 and of the texel before it: no tap comes from a position of its own, which could
// round to the other side of an edge between texels than p1 does, and a center is wrapped and
// clamped to no other texel than its own.
func TestNV12TapsAreTexelCenters(t *testing.T) {
	for _, filter := range []builtinshader.Filter{builtinshader.FilterLinear, builtinshader.FilterPixelated} {
		for address := builtinshader.Address(0); address < builtinshader.AddressCount; address++ {
			body := fragmentBody(t, string(builtinshader.NV12ShaderSource(filter, address)))
			for _, w := range []string{"let c1 = floor(p1) + 0.5;", "let c0 = c1 - 1.0;"} {
				if !strings.Contains(body, w) {
					t.Errorf("filter %d address %d: %q is missing:\n%s", filter, address, w, body)
				}
			}
			if strings.Contains(body, "p0") {
				t.Errorf("filter %d address %d: a tap has a position of its own, p0:\n%s", filter, address, body)
			}
			if address != builtinshader.AddressRepeat {
				for _, w := range []string{"let t0 = c0;", "let t1 = vec2f(c1.x, c0.y);", "let t2 = vec2f(c0.x, c1.y);", "let t3 = c1;"} {
					if !strings.Contains(body, w) {
						t.Errorf("filter %d address %d: %q is missing:\n%s", filter, address, w, body)
					}
				}
			}
		}
	}
}
