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

package ggfx

import (
	"image"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// YUVMatrix selects the YCbCr-to-RGB color matrix used when sampling an NV12 external image.
//
// The output is non-linear R'G'B': BT.2020 uses its non-constant-luminance coefficients, and no
// conversion of primaries or of the transfer function is applied. Chroma is taken as sited at the
// center of each 2x2 block of luma pixels.
//
// An external image that is not NV12 ignores the matrix, but a value that is none of the
// constants below is refused by the import of any image.
type YUVMatrix uint8

const (
	// YUVMatrixDefault uses the surface's own metadata where there is some (for example the
	// "IOSurfaceYCbCrMatrix" attachment of a macOS IOSurface) and falls back to YUVMatrixBT709.
	YUVMatrixDefault YUVMatrix = iota

	// YUVMatrixBT601 is ITU-R BT.601 (Kr = 0.299, Kb = 0.114): standard-definition video, JPEG.
	YUVMatrixBT601

	// YUVMatrixBT709 is ITU-R BT.709 (Kr = 0.2126, Kb = 0.0722): high-definition video.
	YUVMatrixBT709

	// YUVMatrixBT2020 is ITU-R BT.2020 non-constant luminance (Kr = 0.2627, Kb = 0.0593).
	YUVMatrixBT2020
)

// YUVRange selects the range of the sample values of an NV12 external image.
//
// An external image that is not NV12 ignores the range, but a value that is none of the constants
// below is refused by the import of any image.
type YUVRange uint8

const (
	// YUVRangeDefault uses the range the pixel format encodes where it encodes one (macOS '420v'
	// is limited, '420f' is full) and falls back to YUVRangeLimited.
	YUVRangeDefault YUVRange = iota

	// YUVRangeLimited is Y in [16, 235] and Cb, Cr in [16, 240] ("video", "TV" or "studio" range).
	YUVRangeLimited

	// YUVRangeFull is Y, Cb and Cr in [0, 255] ("full", "PC" or "JPEG" range).
	YUVRangeFull
)

// The public values are the internal ones.
var (
	_ [0]struct{} = [YUVMatrixDefault - YUVMatrix(graphicsdriver.YUVMatrixDefault)]struct{}{}
	_ [0]struct{} = [YUVMatrixBT601 - YUVMatrix(graphicsdriver.YUVMatrixBT601)]struct{}{}
	_ [0]struct{} = [YUVMatrixBT709 - YUVMatrix(graphicsdriver.YUVMatrixBT709)]struct{}{}
	_ [0]struct{} = [YUVMatrixBT2020 - YUVMatrix(graphicsdriver.YUVMatrixBT2020)]struct{}{}
	_ [0]struct{} = [YUVRangeDefault - YUVRange(graphicsdriver.YUVRangeDefault)]struct{}{}
	_ [0]struct{} = [YUVRangeLimited - YUVRange(graphicsdriver.YUVRangeLimited)]struct{}{}
	_ [0]struct{} = [YUVRangeFull - YUVRange(graphicsdriver.YUVRangeFull)]struct{}{}
)

// drawNV12 draws the triangles of vertices and indices on i from sr of src, an NV12 external
// image, with filter and address: vertices, dr and sr are as Image.DrawTriangles of the renderer
// takes them, and are those the draw of an RGBA image would have.
//
// An NV12 image is two planes of YCbCr, which one of the NV12 shaders converts as it samples: the
// renderer completes the draw with the chroma plane. The uniforms hold the matrix of the image
// and the chroma texels under sr, so that a draw from a sub-image reads no chroma of the pixels
// around it. There are no mipmaps of an NV12 image.
func (i *Image) drawNV12(src *render.Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, dr, sr image.Rectangle, filter builtinshader.Filter, address builtinshader.Address) {
	uniforms := src.NV12Uniforms(sr)
	srcs := [graphics.ShaderSrcImageCount]*render.Image{src}
	i.image.DrawTriangles(srcs, vertices, indices, blend, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NV12Shader(filter, address), uniforms[:], true)
}

// panicIfNV12ShaderSource panics if img, a source image of a draw with a user's shader by caller,
// is an NV12 external image: a shader reads the textures of its sources as they are, and those of
// an NV12 image are its planes of YCbCr, not RGBA.
func panicIfNV12ShaderSource(caller string, img *Image) {
	if img.image.IsNV12() {
		panic("ggfx: " + caller + " cannot sample an NV12 external image directly; draw it to an RGBA image first")
	}
}
