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

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// IOSurfaceDesc describes a macOS IOSurface to import via [NewExternalIOSurfaceImage].
//
// Supported surfaces are non-planar (IOSurfaceGetPlaneCount == 0), 4 bytes per element,
// with pixel format 'BGRA' (0x42475241) or 'RGBA' (0x52474241). Width and height are read
// from the surface itself. Pixels are interpreted as premultiplied alpha with no color-space
// conversion.
//
// Where [github.com/ironpark/ggfx/host.QueryIOSurfaceInfo] lists them, the bi-planar 8-bit
// 4:2:0 formats '420v' (0x34323076, limited range) and '420f' (0x34323066, full range), NV12,
// are supported as well: what a video decoder or a camera gives. Such a surface is imported
// without a copy and converted to RGB as it is drawn (see YUVMatrix and YUVRange below). It may
// have an odd width or height, its chroma plane then being (width+1)/2 x (height+1)/2. It has no
// alpha: Opaque is ignored, and the image is opaque.
//
// Preconditions & ownership: Surface must be a valid, live local IOSurfaceRef for the duration
// of the call (passing a dangling or cross-process raw pointer is undefined behavior). The
// caller retains ownership and may CFRelease it once [NewExternalIOSurfaceImage] returns.
// ggfx calls CFRetain and IOSurfaceIncrementUseCount during import, and pairs them with
// IOSurfaceDecrementUseCount and CFRelease once GPU reads finish (before onRelease runs).
//
// The producer must have finished writing to Surface before import. For a CVPixelBuffer backed
// by an IOSurface, pass CVPixelBufferGetIOSurface(pb); if pb itself must stay alive until
// GPU reads finish, retain pb and release it in onRelease (or immediately on import error),
// and keep any Go wrapper alive across the call with runtime.KeepAlive.
type IOSurfaceDesc struct {
	Surface uintptr // IOSurfaceRef (non-zero, valid local CF object)
	Opaque  bool    // sample alpha as 1.0 and read back alpha as 0xFF (RGB unchanged)

	// YUVMatrix and YUVRange are how an NV12 surface is converted to RGB. The zero values take
	// the matrix from the surface's "IOSurfaceYCbCrMatrix" attachment, or BT.709 without one, and
	// the range from the pixel format. A surface that is not NV12 ignores them, but a value that
	// is none of the constants is an error.
	YUVMatrix YUVMatrix
	YUVRange  YUVRange
}

// NewExternalIOSurfaceImage imports a macOS IOSurface into an unmanaged, non-atlased, read-only
// *ggfx.Image whose bounds match the surface's exact pixel dimensions. onRelease (optional) is
// invoked after Deallocate once GPU reads retire and ggfx has released its IOSurface use count
// and CF reference.
//
// The returned image is read-only: it can be drawn from, read with At or ReadPixels, and
// deallocated, but drawing into it, writing its pixels, setting pixels, or filling it panics.
// ClearDepth is a no-op (external images have no depth buffer). Deallocate disposes of it for
// good; unlike other images it is not reallocated on next use.
//
// Pixels are interpreted as premultiplied alpha RGBA8 with no color-space conversion; setting
// desc.Opaque forces sampled alpha to 1.0 and readback alpha to 0xFF without modifying RGB.
//
// An NV12 surface gives an image like any other: its Format is [PixelFormatRGBA], and DrawImage,
// DrawImages, DrawTriangles, SubImage, ReadPixels, At and RGBA64At work on it, converting to
// opaque RGB with desc.YUVMatrix and desc.YUVRange. It cannot be one of the Images of
// DrawTrianglesShader or DrawRectShader, which panic: draw it to an RGBA image first. Reading
// its pixels draws them to a temporary image first, so that a read is slower than one of an RGBA
// surface, and is not cached.
//
// onRelease runs on a goroutine of its own, never on the render thread, one callback at a time
// and in no particular order. Unless the host runs with SingleThread, it may call ggfx functions
// (for example to import the next surface). With [github.com/ironpark/ggfx/host.Options]
// SingleThread, operations that execute graphics commands—NewExternalIOSurfaceImage among them—
// must run on the renderer's thread, so the callback must hand such work over to it instead.
//
// Even when onRelease is nil, deallocation or GC cleanup tracks GPU retirement so idle apps
// automatically reclaim the IOSurface use count and CF reference (with SingleThread, call
// [github.com/ironpark/ggfx/host.PollReleases] when idle). Callbacks still pending when the
// driver closes are delivered after its GPU device is destroyed (or abandoned, if it could not
// be confirmed idle, in which case the GPU may still be reading the surface), possibly after
// Close has returned.
func NewExternalIOSurfaceImage(desc IOSurfaceDesc, onRelease func()) (*Image, error) {
	if render.Terminated() {
		return nil, errors.New("ggfx: NewExternalIOSurfaceImage cannot be called after Terminate")
	}
	drvDesc := graphicsdriver.IOSurfaceDesc{
		Surface:   desc.Surface,
		Opaque:    desc.Opaque,
		YUVMatrix: graphicsdriver.YUVMatrix(desc.YUVMatrix),
		YUVRange:  graphicsdriver.YUVRange(desc.YUVRange),
	}
	if err := graphicsdriver.ValidateIOSurfaceDesc(drvDesc); err != nil {
		return nil, err
	}
	rimg, err := render.NewExternalIOSurfaceImage(drvDesc, onRelease)
	if err != nil {
		return nil, err
	}
	return wrapExternalImage(rimg), nil
}
