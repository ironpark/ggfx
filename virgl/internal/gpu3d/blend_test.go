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

package gpu3d

import "testing"

// TestFormatHasAlpha tests that only the three formats with a stored alpha report it. FormatRGBX8 and
// FormatBGRX8 have an unused byte, and FormatR8 has one channel.
func TestFormatHasAlpha(t *testing.T) {
	want := map[Format]bool{FormatRGBA8: true, FormatBGRA8: true, FormatRGBA16F: true}
	for f := FormatUnknown; f <= FormatRG16Uint; f++ {
		if got := FormatHasAlpha(f); got != want[f] {
			t.Errorf("FormatHasAlpha(%d) = %t, want %t", f, got, want[f])
		}
	}
	for _, f := range []Format{FormatRGBX8, FormatBGRX8, FormatR8} {
		if !f.Color() {
			t.Errorf("format %d is not a color format, so the test of its alpha proves nothing", f)
		}
	}
}

// TestNormalizeBlendFactor compares each accepted factor with a table of the rule of the Direct3D 11
// device: in the alpha blend a color factor becomes its alpha factor and SRC_ALPHA_SATURATE becomes ONE,
// and a target without alpha reads DST_ALPHA as 1, INV_DST_ALPHA as 0, and the color SRC_ALPHA_SATURATE as 0.
func TestNormalizeBlendFactor(t *testing.T) {
	const (
		one, srcC, srcA, dstA, dstC, sat       = 1, 2, 3, 4, 5, 6
		constC, constA                         = 7, 8
		zero, invSrcC, invSrcA, invDstA        = 0x11, 0x12, 0x13, 0x14
		invDstC, invConstC, invConstA    uint8 = 0x15, 0x17, 0x18
	)
	cases := []struct {
		name   string
		factor uint8
		// results for: color with alpha target, color without, alpha with alpha target, alpha without
		rgb, rgbNoAlpha, a, aNoAlpha uint8
	}{
		{"ONE", one, one, one, one, one},
		{"SRC_COLOR", srcC, srcC, srcC, srcA, srcA},
		{"SRC_ALPHA", srcA, srcA, srcA, srcA, srcA},
		{"DST_ALPHA", dstA, dstA, one, dstA, one},
		{"DST_COLOR", dstC, dstC, dstC, dstA, one},
		{"SRC_ALPHA_SATURATE", sat, sat, zero, one, one},
		{"CONST_COLOR", constC, constC, constC, constC, constC},
		{"CONST_ALPHA", constA, constA, constA, constA, constA},
		{"ZERO", zero, zero, zero, zero, zero},
		{"INV_SRC_COLOR", invSrcC, invSrcC, invSrcC, invSrcA, invSrcA},
		{"INV_SRC_ALPHA", invSrcA, invSrcA, invSrcA, invSrcA, invSrcA},
		{"INV_DST_ALPHA", invDstA, invDstA, zero, invDstA, zero},
		{"INV_DST_COLOR", invDstC, invDstC, invDstC, invDstA, zero},
		{"INV_CONST_COLOR", invConstC, invConstC, invConstC, invConstC, invConstC},
		{"INV_CONST_ALPHA", invConstA, invConstA, invConstA, invConstA, invConstA},
	}
	seen := map[uint8]bool{}
	for _, c := range cases {
		seen[c.factor] = true
		if err := validateBlendFactor("factor", c.factor); err != nil {
			t.Errorf("%s: %v, want an accepted factor", c.name, err)
		}
		got := [4]uint8{
			NormalizeBlendFactor(c.factor, false, true),
			NormalizeBlendFactor(c.factor, false, false),
			NormalizeBlendFactor(c.factor, true, true),
			NormalizeBlendFactor(c.factor, true, false),
		}
		if want := [4]uint8{c.rgb, c.rgbNoAlpha, c.a, c.aNoAlpha}; got != want {
			t.Errorf("%s: got %#x for (color, color no alpha, alpha, alpha no alpha), want %#x", c.name, got, want)
		}
	}
	// The table holds each factor that Blend.Validate accepts.
	for f := range 256 {
		if validateBlendFactor("factor", uint8(f)) == nil && !seen[uint8(f)] {
			t.Errorf("factor %#x is accepted and not in the table", f)
		}
	}
}

// TestNormalizeBlendFactorStable tests two properties for each number. A result returns unchanged for the
// same flags, so a device can normalize twice. And a result of the alpha blend is never a color factor or
// SRC_ALPHA_SATURATE, and a result for a target without alpha never reads the destination alpha.
func TestNormalizeBlendFactorStable(t *testing.T) {
	for f := range 256 {
		for _, isAlpha := range []bool{false, true} {
			for _, hasAlpha := range []bool{false, true} {
				got := NormalizeBlendFactor(uint8(f), isAlpha, hasAlpha)
				if again := NormalizeBlendFactor(got, isAlpha, hasAlpha); again != got {
					t.Errorf("factor %#x alpha=%t targetAlpha=%t: %#x, and then %#x", f, isAlpha, hasAlpha, got, again)
				}
				if isAlpha {
					switch got {
					case BlendSrcColor, BlendInvSrcColor, BlendDstColor, BlendInvDstColor, BlendSrcAlphaSaturate:
						t.Errorf("factor %#x: the alpha blend gets the factor %#x", f, got)
					}
				}
				if !hasAlpha {
					switch got {
					case BlendDstAlpha, BlendInvDstAlpha, BlendSrcAlphaSaturate:
						t.Errorf("factor %#x alpha=%t: a target without alpha gets the factor %#x", f, isAlpha, got)
					}
				}
			}
		}
	}
}
