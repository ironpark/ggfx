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
	"errors"
	"image"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// DMABufPlane describes one memory plane of a Linux DMA-BUF image.
type DMABufPlane struct {
	FD       int
	Stride   uint32
	Offset   uint32
	Modifier uint64
}

// DMABufDesc describes a Linux DMA-BUF image to import via [NewExternalDMABufImage].
//
// Every plane must carry the same explicit DRM format modifier, one that
// [github.com/ironpark/ggfx/host.QueryVulkanDRMInfo] lists for FourCC with as many planes as
// the modifier defines; DRM_FORMAT_MOD_INVALID (implicit modifiers) is refused. All planes
// must live in one DMA-BUF object: planes in separate objects (disjoint) are refused.
//
// Where [github.com/ironpark/ggfx/host.QueryVulkanDRMInfo] lists it, DRM_FORMAT_NV12
// (0x3231564e) is supported as well: what a video decoder or a camera gives. Such a buffer is
// imported without a copy and converted to RGB as it is drawn (see YUVMatrix and YUVRange
// below). Its Width and Height are even, and it has exactly two planes: Y, then interleaved
// Cb, Cr at half the size, the stride of each at least Width bytes. With DRM_FORMAT_MOD_LINEAR
// the two may be in separate DMA-BUF objects. It has no alpha: the image is opaque.
//
// The caller retains ownership of all file descriptors in Planes and SyncFileFD and
// may close them once [NewExternalDMABufImage] returns.
//
// The fence of SyncFileFD must signal. The graphics queue waits for it with the first frame that
// draws the image, and every frame after that one waits behind it, whatever it draws: a fence
// that never signals, such as that of a producer that hung, stops all rendering.
type DMABufDesc struct {
	Width  int
	Height int
	FourCC uint32
	// SyncFileFD is a sync_file the GPU waits on before it first reads the buffer.
	// Zero or a negative value means none, so a zero DMABufDesc has none
	// (a sync_file at descriptor 0 cannot be passed). Without one, the GPU waits on
	// the DMA-BUF's implicit fences instead: those of the writes pending at the
	// import. That needs Linux 6.0 and a driver that imports sync_files; elsewhere
	// the producer must have finished writing before the import.
	SyncFileFD int
	Planes     []DMABufPlane

	// YUVMatrix and YUVRange are how a DRM_FORMAT_NV12 buffer is converted to RGB. A buffer tells
	// neither: the zero values are BT.709 and limited range. A buffer that is not NV12 ignores
	// them, but a value that is none of the constants is an error.
	YUVMatrix YUVMatrix
	YUVRange  YUVRange
}

// NewExternalDMABufImage imports a Linux DMA-BUF into an unmanaged, non-atlased
// *ggfx.Image. onRelease (optional) is invoked after Deallocate once GPU use retires.
//
// The returned image is read-only: it can be drawn from, read with At or ReadPixels
// (when the driver supports readback for its modifier), and deallocated, but drawing into
// it, writing its pixels or filling it panics. Deallocate disposes of it for good; unlike
// other images it is not reallocated on next use.
//
// A DRM_FORMAT_NV12 buffer gives an image like any other: its Format is [PixelFormatRGBA], and
// DrawImage, DrawImages, DrawTriangles, SubImage, ReadPixels, At and RGBA64At work on it,
// converting to opaque RGB with desc.YUVMatrix and desc.YUVRange. It cannot be one of the Images
// of DrawTrianglesShader or DrawRectShader, which panic: draw it to an RGBA image first. Reading
// its pixels draws them to a temporary image first, so that a read is slower than one of an RGBA
// buffer, and is not cached.
//
// onRelease runs on a goroutine of its own, never on the render thread, one callback at
// a time and in no particular order. Unless the host runs with SingleThread, it may call
// ggfx functions (for example to import the next buffer). With
// [github.com/ironpark/ggfx/host.Options] SingleThread, operations that execute graphics
// commands—NewExternalDMABufImage among them—must run on the renderer's thread, so the
// callback must hand such work over to it instead.
//
// onRelease is not called the moment the GPU is done with the buffer, but some milliseconds
// later, whether or not anything is rendered meanwhile. With SingleThread, though, releases are
// collected only when the renderer submits a frame or trims, or by
// [github.com/ironpark/ggfx/host.PollReleases]: an application that renders only when a new
// buffer arrives must call it, or its producer can wait forever for a buffer back. Callbacks
// still pending when the driver closes are always delivered, after its GPU device is destroyed
// (or abandoned, if it could not be confirmed idle), possibly after Close has returned.
func NewExternalDMABufImage(desc DMABufDesc, onRelease func()) (*Image, error) {
	if render.Terminated() {
		return nil, errors.New("ggfx: NewExternalDMABufImage cannot be called after Terminate")
	}

	syncFD := desc.SyncFileFD
	if syncFD <= 0 {
		syncFD = -1
	}
	drvPlanes := make([]graphicsdriver.DMABufPlane, len(desc.Planes))
	for i, p := range desc.Planes {
		drvPlanes[i] = graphicsdriver.DMABufPlane{
			FD:       p.FD,
			Stride:   p.Stride,
			Offset:   p.Offset,
			Modifier: p.Modifier,
		}
	}
	drvDesc := graphicsdriver.DMABufDesc{
		Width:      desc.Width,
		Height:     desc.Height,
		FourCC:     desc.FourCC,
		SyncFileFD: syncFD,
		Planes:     drvPlanes,
		YUVMatrix:  graphicsdriver.YUVMatrix(desc.YUVMatrix),
		YUVRange:   graphicsdriver.YUVRange(desc.YUVRange),
	}
	if err := graphicsdriver.ValidateDMABufDesc(drvDesc, 0); err != nil {
		return nil, err
	}

	rimg, err := render.NewExternalDMABufImage(drvDesc, onRelease)
	if err != nil {
		return nil, err
	}

	return wrapExternalImage(rimg), nil
}

func wrapExternalImage(rimg *render.Image) *Image {
	w, h := rimg.Size()
	i := &Image{image: rimg}
	i.geom.Store(newImageGeometry(image.Rect(0, 0, w, h)))
	i.addr = i
	return i
}
