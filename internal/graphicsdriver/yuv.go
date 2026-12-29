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

package graphicsdriver

import (
	"fmt"
	"image"
	"math"
)

// YUVMatrix selects the YCbCr-to-RGB color matrix of an NV12 external image. The output is
// non-linear R'G'B': BT.2020 uses its non-constant-luminance coefficients, and no primaries or
// transfer-function conversion is applied.
type YUVMatrix uint8

const (
	// YUVMatrixDefault takes the matrix from the surface's metadata where there is one, and
	// YUVMatrixBT709 otherwise.
	YUVMatrixDefault YUVMatrix = iota
	YUVMatrixBT601
	YUVMatrixBT709
	YUVMatrixBT2020
)

// YUVRange selects the range of the sample values of an NV12 external image.
type YUVRange uint8

const (
	// YUVRangeDefault takes the range from the pixel format where it encodes one (macOS '420v'
	// and '420f'), and YUVRangeLimited otherwise.
	YUVRangeDefault YUVRange = iota
	// YUVRangeLimited is Y in [16, 235] and Cb, Cr in [16, 240].
	YUVRangeLimited
	// YUVRangeFull is Y, Cb and Cr in [0, 255].
	YUVRangeFull
)

// ValidateYUVOptions reports an error for a matrix or a range that is none of the constants.
func ValidateYUVOptions(m YUVMatrix, r YUVRange) error {
	if m > YUVMatrixBT2020 {
		return fmt.Errorf("graphicsdriver: invalid YUV matrix %d", m)
	}
	if r > YUVRangeFull {
		return fmt.Errorf("graphicsdriver: invalid YUV range %d", r)
	}
	return nil
}

// ResolveYUVOptions returns the matrix and range an NV12 image is sampled with: what the caller
// asked for (reqM, reqR) where that is not the default, else what the surface says of itself
// (detM, detR), else BT.709 and limited range. A value that is none of the constants counts as
// the default, so the result is never a default nor invalid.
func ResolveYUVOptions(reqM YUVMatrix, reqR YUVRange, detM YUVMatrix, detR YUVRange) (YUVMatrix, YUVRange) {
	m := reqM
	if m == YUVMatrixDefault || m > YUVMatrixBT2020 {
		m = detM
	}
	if m == YUVMatrixDefault || m > YUVMatrixBT2020 {
		m = YUVMatrixBT709
	}
	r := reqR
	if r == YUVRangeDefault || r > YUVRangeFull {
		r = detR
	}
	if r == YUVRangeDefault || r > YUVRangeFull {
		r = YUVRangeLimited
	}
	return m, r
}

// yuvLumaCoefficients returns Kr and Kb of m, which must not be the default.
func yuvLumaCoefficients(m YUVMatrix) (kr, kb float64) {
	switch m {
	case YUVMatrixBT601:
		return 0.299, 0.114
	case YUVMatrixBT2020:
		return 0.2627, 0.0593
	default:
		return 0.2126, 0.0722
	}
}

// YUVToRGBRows returns the 3x4 affine matrix, row by row, that converts the samples of an NV12
// image as a texture gives them, (Y, Cb, Cr) each normalized from a byte to [0, 1], to
// non-linear R'G'B' in [0, 1] (before clamping):
//
//	R = dot(rows[0:3], yuv) + rows[3]
//	G = dot(rows[4:7], yuv) + rows[7]
//	B = dot(rows[8:11], yuv) + rows[11]
//
// The default matrix and range are BT.709 and limited range (see ResolveYUVOptions).
func YUVToRGBRows(m YUVMatrix, r YUVRange) [12]float32 {
	m, r = ResolveYUVOptions(m, r, YUVMatrixDefault, YUVRangeDefault)
	kr, kb := yuvLumaCoefficients(m)
	kg := 1 - kr - kb

	// With Y' in [0, 1] and Cb', Cr' in [-0.5, 0.5]:
	//   R = Y' + 2(1-Kr) Cr'
	//   G = Y' - 2Kb(1-Kb)/Kg Cb' - 2Kr(1-Kr)/Kg Cr'
	//   B = Y' + 2(1-Kb) Cb'
	rv := 2 * (1 - kr)
	gu := -2 * kb * (1 - kb) / kg
	gv := -2 * kr * (1 - kr) / kg
	bu := 2 * (1 - kb)

	// Y' = sy * (y - oy), and Cb' = sc * (cb - oc), with y and cb the normalized samples.
	sy, sc := 1.0, 1.0
	oy, oc := 0.0, 128.0/255.0
	if r == YUVRangeLimited {
		sy, sc = 255.0/219.0, 255.0/224.0
		oy = 16.0 / 255.0
	}

	return [12]float32{
		float32(sy), 0, float32(rv * sc), float32(-sy*oy - rv*sc*oc),
		float32(sy), float32(gu * sc), float32(gv * sc), float32(-sy*oy - (gu+gv)*sc*oc),
		float32(sy), float32(bu * sc), 0, float32(-sy*oy - bu*sc*oc),
	}
}

// NV12UniformDwordCount is the size of the uniform block of the built-in NV12 shaders in dwords:
// three rows of the color matrix and the chroma clamp, a vec4f each.
const NV12UniformDwordCount = 16

// NV12Uniforms returns the uniform block of the built-in NV12 shaders (see builtinshader) for a
// draw from srcRect of an NV12 image whose chroma plane is uvW x uvH texels: the rows of
// YUVToRGBRows(m, r), then the chroma texels the draw may read, inclusive, as
// (minU, minV, maxU, maxV). srcRect is in pixels of the luma plane.
//
// The bounds are those of the chroma texels that the luma pixels of srcRect lie on, so that a
// draw from a sub-image never reads chroma that belongs to pixels outside it alone, such as the
// padding rows of a 1920x1088 frame under a 1920x1080 sub-image.
func NV12Uniforms(m YUVMatrix, r YUVRange, srcRect image.Rectangle, uvW, uvH int) [NV12UniformDwordCount]uint32 {
	var u [NV12UniformDwordCount]uint32
	for k, v := range YUVToRGBRows(m, r) {
		u[k] = math.Float32bits(v)
	}
	minU, maxU := nv12ChromaBounds(srcRect.Min.X, srcRect.Max.X, uvW)
	minV, maxV := nv12ChromaBounds(srcRect.Min.Y, srcRect.Max.Y, uvH)
	u[12] = math.Float32bits(float32(minU))
	u[13] = math.Float32bits(float32(minV))
	u[14] = math.Float32bits(float32(maxU))
	u[15] = math.Float32bits(float32(maxV))
	return u
}

// nv12ChromaBounds returns the first and the last chroma texel under the luma pixels [lo, hi)
// along one axis of a chroma plane n texels long. The result is within the plane, and in order,
// whatever the arguments are.
func nv12ChromaBounds(lo, hi, n int) (first, last int) {
	if n <= 0 {
		return 0, 0
	}
	// An arithmetic shift floors, for a negative value as well.
	first = min(max(lo>>1, 0), n-1)
	last = min(max((hi-1)>>1, first), n-1)
	return first, last
}
