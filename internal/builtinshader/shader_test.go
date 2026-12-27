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
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

// evalAdjustRepeat mirrors the exact IEEE-754 float32 operations in
// builtinshader.Repeat's adjust_src_pos_for_address_repeat.
func evalAdjustRepeat(p, origin, size float32) float32 {
	d := p - origin
	upper := origin + size - 1.0
	if origin > upper {
		upper = origin
	}
	r := d - size*float32(math.Floor(float64(d/size))) + origin
	if r >= origin+size {
		r = upper
	}
	if r < origin {
		r = upper
	}
	return r
}

// evalSrc0AtInside mirrors src0_at's step(origin, pos) - step(origin + size, pos) check in float32.
func evalSrc0AtInside(pos, origin, size float32) float32 {
	step := func(edge, x float32) float32 {
		if x < edge {
			return 0
		}
		return 1
	}
	return step(origin, pos) - step(origin+size, pos)
}

func evalFract32(x float32) float32 {
	return x - float32(math.Floor(float64(x)))
}

func TestBuiltinShadersCompileAllBackends(t *testing.T) {
	targets := []graphicsdriver.ShaderTarget{
		{Language: graphicsdriver.ShaderLanguageMSL},
		{Language: graphicsdriver.ShaderLanguageHLSL, Version: 50},
		{Language: graphicsdriver.ShaderLanguageGLSL, Version: 330},
		{Language: graphicsdriver.ShaderLanguageGLSLES, Version: 300},
		{Language: graphicsdriver.ShaderLanguageSPIRV, Version: 10},
	}

	for f := builtinshader.Filter(0); f < builtinshader.FilterCount; f++ {
		for a := builtinshader.Address(0); a < builtinshader.AddressCount; a++ {
			name := fmt.Sprintf("filter_%d_address_%d", f, a)
			t.Run(name, func(t *testing.T) {
				src := builtinshader.ShaderSource(f, a)
				prog, err := shader.CompileUser(src)
				if err != nil {
					t.Fatalf("CompileUser: %v\nsource:\n%s", err, src)
				}
				for _, target := range targets {
					vs, err := prog.VertexStage(target)
					if err != nil {
						t.Errorf("VertexStage(%v): %v", target, err)
					}
					fs, err := prog.FragmentStage(target)
					if err != nil {
						t.Errorf("FragmentStage(%v): %v", target, err)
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
		}
	}
}

func TestAddressRepeatShaderStructure(t *testing.T) {
	for _, filter := range []builtinshader.Filter{builtinshader.FilterLinear, builtinshader.FilterPixelated} {
		src := string(builtinshader.ShaderSource(filter, builtinshader.AddressRepeat))
		rateIdx := strings.Index(src, "let rate =")
		if rateIdx < 0 {
			rateIdx = strings.Index(src, "var rate =")
		}
		wrapIdx := strings.Index(src, "p1 = adjust_src_pos_for_address_repeat(p1);")
		if rateIdx < 0 || wrapIdx < 0 {
			t.Fatalf("filter %d: missing expected rate/wrap statements:\n%s", filter, src)
		}
		if rateIdx >= wrapIdx {
			t.Errorf("filter %d: rate must be computed before repeat-wrapping p1 to avoid a 1-texel seam when p1 rounds to origin+size", filter)
		}
		if !strings.Contains(src, "r.x >= origin.x + size.x || r.x < origin.x") || !strings.Contains(src, "r.y >= origin.y + size.y || r.y < origin.y") {
			t.Errorf("filter %d: adjust_src_pos_for_address_repeat missing upper/lower boundary guards:\n%s", filter, src)
		}
	}
}

func TestAddressRepeatFloat32Boundaries(t *testing.T) {
	// Specific IEEE-754 float32 edge cases where naive d - size*floor(d/size) + origin
	// rounds to origin+size (or underflows below origin) and makes src0_at return transparent black.
	cases := []struct {
		name      string
		origin    float32
		size      float32
		p         float32
		wantTexel int32
	}{
		{
			name:      "origin1024_size256_below_origin",
			origin:    1024,
			size:      256,
			p:         1024 - float32(math.Ldexp(1, -14)),
			wantTexel: 1279,
		},
		{
			name:      "origin0_size256_tiny_negative",
			origin:    0,
			size:      256,
			p:         -float32(math.Ldexp(1, -17)),
			wantTexel: 255,
		},
		{
			name:      "origin0_size2_negative_subnormal",
			origin:    0,
			size:      2,
			p:         -math.SmallestNonzeroFloat32,
			wantTexel: 1,
		},
		{
			name:      "origin1_size1_below_origin",
			origin:    1,
			size:      1,
			p:         math.Nextafter32(1, 0),
			wantTexel: 1,
		},
		{
			name:      "origin4096_size256_below_origin",
			origin:    4096,
			size:      256,
			p:         4096 - float32(math.Ldexp(1, -12)),
			wantTexel: 4351,
		},
		{
			name:      "origin1024_size256_multi_period_negative",
			origin:    1024,
			size:      256,
			p:         768 - float32(math.Ldexp(1, -14)),
			wantTexel: 1279,
		},
		{
			name:      "interior_near_upper_edge_not_clamped_to_integer",
			origin:    1024,
			size:      256,
			p:         1024 + 256 - 0.5,
			wantTexel: 1279,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evalAdjustRepeat(tc.p, tc.origin, tc.size)
			if got < tc.origin || got >= tc.origin+tc.size {
				t.Fatalf("evalAdjustRepeat(%g, %g, %g) = %g, outside [%g, %g)", tc.p, tc.origin, tc.size, got, tc.origin, tc.origin+tc.size)
			}
			if inside := evalSrc0AtInside(got, tc.origin, tc.size); inside != 1.0 {
				t.Fatalf("src0_at inside = %g for wrapped pos %g, want 1.0", inside, got)
			}
			if gotTexel := int32(got); gotTexel != tc.wantTexel {
				t.Fatalf("texel index = %d (pos=%g), want %d", gotTexel, got, tc.wantTexel)
			}
		})
	}

	// Verify interior near upper edge preserves fractional part.
	if got, want := evalAdjustRepeat(1024+256-0.5, 1024, 256), float32(1279.5); got != want {
		t.Errorf("interior near upper edge = %g, want %g", got, want)
	}

	// Verify FilterLinear continuity when p1 wraps at the upper boundary (rate computed before wrapping).
	for _, tc := range []struct {
		origin, size, eps float32
		wantW0Min         int32
	}{
		{1024, 256, float32(math.Ldexp(1, -14)), 1278},
		{0, 256, float32(math.Ldexp(1, -17)), 254},
	} {
		// v.src_pos just below origin - 0.5 -> p1 = origin - eps (wraps to origin+size-1),
		// p0 = origin - 1 - eps. Both endpoints must stay inside [origin, origin+size) and rate ~1.0
		// (selecting ~100% of upper edge texel w1 instead of jumping to w0 with rate=0.0).
		srcPos := tc.origin - 0.5 - tc.eps
		p0 := srcPos - 0.5
		p1 := srcPos + 0.5
		rate := evalFract32(p1)
		w0 := evalAdjustRepeat(p0, tc.origin, tc.size)
		w1 := evalAdjustRepeat(p1, tc.origin, tc.size)
		if evalSrc0AtInside(w0, tc.origin, tc.size) != 1 || evalSrc0AtInside(w1, tc.origin, tc.size) != 1 {
			t.Fatalf("origin=%g size=%g: wrapped endpoints out of bounds: w0=%g w1=%g", tc.origin, tc.size, w0, w1)
		}
		if int32(w1) != int32(tc.origin+tc.size-1) {
			t.Fatalf("origin=%g size=%g: w1 texel = %d, want %d", tc.origin, tc.size, int32(w1), int32(tc.origin+tc.size-1))
		}
		if int32(w0) < tc.wantW0Min || int32(w0) > int32(tc.origin+tc.size-1) {
			t.Fatalf("origin=%g size=%g: w0 texel = %d, want in [%d, %d]", tc.origin, tc.size, int32(w0), tc.wantW0Min, int32(tc.origin+tc.size-1))
		}
		if rate < 0.999 {
			t.Fatalf("origin=%g size=%g: pre-wrap rate = %g, want ~1.0 (avoiding 1-texel seam)", tc.origin, tc.size, rate)
		}
	}

	// Verify FilterLinear when p0 crosses just below origin=0 (v.src_pos = 0.5 - 2^-17):
	// p0 = -2^-17 wraps to 255 (upper edge) and p1 = 1 - 2^-17 stays at texel 0.
	{
		eps := float32(math.Ldexp(1, -17))
		srcPos := float32(0.5) - eps
		p0 := srcPos - 0.5
		p1 := srcPos + 0.5
		rate := evalFract32(p1)
		w0 := evalAdjustRepeat(p0, 0, 256)
		w1 := evalAdjustRepeat(p1, 0, 256)
		if evalSrc0AtInside(w0, 0, 256) != 1 || evalSrc0AtInside(w1, 0, 256) != 1 {
			t.Fatalf("origin=0 p0-cross: out of bounds w0=%g w1=%g", w0, w1)
		}
		if int32(w0) != 255 || int32(w1) != 0 {
			t.Fatalf("origin=0 p0-cross: texels = (%d, %d), want (255, 0)", int32(w0), int32(w1))
		}
		if rate < 0.999 {
			t.Fatalf("origin=0 p0-cross: rate = %g, want ~1.0", rate)
		}
	}

	// Exhaustive sweep around multiples of size across power-of-2 and non-power-of-2 dimensions.
	sizes := []float32{1, 2, 3, 5, 7, 13, 100, 255, 256, 257, 1000, 4096}
	origins := []float32{0, 1, 7, 255, 256, 1020, 1024, 4096}
	ks := []int{-100, -10, -2, -1, 0, 1, 2, 10, 100}
	for _, size := range sizes {
		for _, origin := range origins {
			for _, k := range ks {
				target := origin + float32(k)*size
				for delta := -4; delta <= 4; delta++ {
					p := target
					for range delta {
						p = math.Nextafter32(p, float32(math.Inf(1)))
					}
					for range -delta {
						p = math.Nextafter32(p, float32(math.Inf(-1)))
					}
					got := evalAdjustRepeat(p, origin, size)
					if got < origin || got >= origin+size || evalSrc0AtInside(got, origin, size) != 1 {
						t.Fatalf("OOB: origin=%g size=%g k=%d delta=%d p=%g -> got=%g", origin, size, k, delta, p, got)
					}
					wantTexel := int64(origin) + ((int64(math.Floor(float64(p-origin)))%int64(size))+int64(size))%int64(size)
					if int64(got) != wantTexel {
						t.Fatalf("wrong texel: origin=%g size=%g k=%d delta=%d p=%g -> got=%d want=%d",
							origin, size, k, delta, p, int64(got), wantTexel)
					}
				}
			}
		}
	}
}
