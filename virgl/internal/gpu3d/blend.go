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

// The single-source blend factors that a device maps. The numbers are the virgl numbers. Blend.Validate
// accepts also the four factors of the blend constant, 7, 8, 0x17, and 0x18.
const (
	BlendOne              uint8 = 0x01 // 1
	BlendSrcColor         uint8 = 0x02 // the source color
	BlendSrcAlpha         uint8 = 0x03 // the source alpha
	BlendDstAlpha         uint8 = 0x04 // the destination alpha
	BlendDstColor         uint8 = 0x05 // the destination color
	BlendSrcAlphaSaturate uint8 = 0x06 // min(source alpha, 1 - destination alpha) for a color, 1 for alpha
	BlendZero             uint8 = 0x11 // 0
	BlendInvSrcColor      uint8 = 0x12 // 1 - the source color
	BlendInvSrcAlpha      uint8 = 0x13 // 1 - the source alpha
	BlendInvDstAlpha      uint8 = 0x14 // 1 - the destination alpha
	BlendInvDstColor      uint8 = 0x15 // 1 - the destination color
)

// FormatHasAlpha reports whether a render target of format f stores alpha. FormatRGBX8 and FormatBGRX8
// have an unused byte, and FormatR8 has no alpha, so a blend reads their destination alpha as 1.
func FormatHasAlpha(f Format) bool {
	return f == FormatRGBA8 || f == FormatBGRA8 || f == FormatRGBA16F
}

// NormalizeBlendFactor returns the virgl blend factor that a device uses for the virgl factor. Each
// device maps the result to its own number, so all devices blend alike.
//
// With isAlpha, the factor belongs to the alpha blend. There a color factor becomes its alpha factor,
// and SRC_ALPHA_SATURATE becomes ONE, because a device accepts no color factor in the alpha blend.
//
// Without targetHasAlpha, the target stores no alpha, see FormatHasAlpha. Such a target reads
// DST_ALPHA as 1 and INV_DST_ALPHA as 0. The color factor SRC_ALPHA_SATURATE is
// min(source alpha, 1 - destination alpha), so it is 0 on such a target.
//
// Any other factor returns unchanged. Blend.Validate tells whether a factor is accepted.
func NormalizeBlendFactor(factor uint8, isAlpha, targetHasAlpha bool) uint8 {
	if isAlpha {
		switch factor {
		case BlendSrcColor:
			factor = BlendSrcAlpha
		case BlendInvSrcColor:
			factor = BlendInvSrcAlpha
		case BlendDstColor:
			factor = BlendDstAlpha
		case BlendInvDstColor:
			factor = BlendInvDstAlpha
		case BlendSrcAlphaSaturate:
			factor = BlendOne
		}
	}
	if !targetHasAlpha {
		switch factor {
		case BlendDstAlpha:
			return BlendOne
		case BlendInvDstAlpha, BlendSrcAlphaSaturate:
			return BlendZero
		}
	}
	return factor
}
