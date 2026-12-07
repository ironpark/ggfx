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
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// FormatLayout is the linear layout of a resource at level 0. A row of blocks has no padding, and a
// layer has no padding after its last row.
type FormatLayout struct {
	Stride      uint32 // bytes from the start of a row of blocks to the start of the next row
	LayerStride uint32 // bytes of one layer, which is the distance to the next layer
	BlockBytes  uint32 // bytes of one block
	BlockWidth  uint32 // width of one block in texels
	BlockHeight uint32 // height of one block in texels
}

// bufferBlockBytes is the bytes of one block of a buffer. The only buffer format is R8_UNORM.
const bufferBlockBytes = 1

// LayoutOf returns the linear layout of level 0 of the resource that a describes.
// It runs the validation of CreateResource for the arguments.
// It accepts exactly the shapes that CreateResource accepts, and it gives the same error for any other shape.
// A buffer of height 0 has the layout of a buffer of height 1.
// The layer stride is the size that the resource table counts for the resource.
// LayoutOf does not read the table, so it does not apply the limits that depend on other resources.
// Those limits are the handle in use, the count of resources, and the total bytes.
func LayoutOf(a vtest.ResourceArgs) (FormatLayout, error) {
	if a.Handle == 0 {
		return FormatLayout{}, errZeroHandle
	}
	return layoutOf(a)
}

// layoutOf returns the layout for the arguments of a resource. It does not look at the handle.
func layoutOf(a vtest.ResourceArgs) (FormatLayout, error) {
	kind, err := validateArgs(a)
	if err != nil {
		return FormatLayout{}, err
	}
	// validateArgs bounds a buffer to 256 MiB and a texture to 8192 x 8192 texels, so the size fits 32 bits.
	layer := uint32(sizeOf(kind, a.Width, a.Height))
	if kind == kindBuffer {
		return FormatLayout{Stride: a.Width, LayerStride: layer, BlockBytes: bufferBlockBytes, BlockWidth: 1, BlockHeight: 1}, nil
	}
	return FormatLayout{Stride: a.Width * texelBytes, LayerStride: layer, BlockBytes: texelBytes, BlockWidth: 1, BlockHeight: 1}, nil
}

// Layout returns the linear layout of level 0 of a resource with the given format and size in texels.
// It is LayoutOf for a resource without a handle. The format R8_UNORM with a height of 0 or 1 is a
// buffer, and every other shape is a 2D texture. Layout gives the error of CreateResource for a shape
// that CreateResource refuses, and the error text names resource 0.
func Layout(format, width, height uint32) (FormatLayout, error) {
	a := vtest.ResourceArgs{
		Target: proto.TargetTexture2D, Format: format, Width: width, Height: height, Depth: 1, ArraySize: 1,
	}
	if format == proto.FormatR8Unorm && height <= 1 {
		a.Target = proto.TargetBuffer
	}
	return layoutOf(a)
}
