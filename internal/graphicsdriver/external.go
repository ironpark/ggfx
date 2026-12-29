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
	"errors"
	"fmt"
	"math"
	"sync"
)

// Supported macOS IOSurface OSType pixel formats for external IOSurface import.
const (
	IOSurfacePixelFormatBGRA uint32 = 0x42475241 // 'BGRA'
	IOSurfacePixelFormatRGBA uint32 = 0x52474241 // 'RGBA'

	// The bi-planar 8-bit 4:2:0 formats, NV12: a plane of Y and a plane of interleaved Cb, Cr at
	// half the size. The format tells the range of the samples.
	IOSurfacePixelFormatNV12Limited uint32 = 0x34323076 // '420v' (video range)
	IOSurfacePixelFormatNV12Full    uint32 = 0x34323066 // '420f' (full range)
)

// Supported Windows DXGI_FORMAT values for external Direct3D shared texture import.
const (
	DXGIFormatR8G8B8A8UNorm uint32 = 28  // DXGI_FORMAT_R8G8B8A8_UNORM
	DXGIFormatB8G8R8A8UNorm uint32 = 87  // DXGI_FORMAT_B8G8R8A8_UNORM
	DXGIFormatB8G8R8X8UNorm uint32 = 88  // DXGI_FORMAT_B8G8R8X8_UNORM
	DXGIFormatNV12          uint32 = 103 // DXGI_FORMAT_NV12
)

// The DXGI_FORMAT values the planes of a DXGI_FORMAT_NV12 texture are viewed with. They are not
// formats of a texture to import.
const (
	DXGIFormatR8UNorm   uint32 = 61 // DXGI_FORMAT_R8_UNORM (plane 0: Y)
	DXGIFormatR8G8UNorm uint32 = 49 // DXGI_FORMAT_R8G8_UNORM (plane 1: Cb, Cr)
)

// IOSurfaceDesc describes a macOS IOSurface to import into a Metal graphics driver.
type IOSurfaceDesc struct {
	Surface uintptr
	Opaque  bool

	// YUVMatrix and YUVRange are how an NV12 surface is converted to RGB. Any other surface
	// ignores them, but they must be valid.
	YUVMatrix YUVMatrix
	YUVRange  YUVRange
}

// IOSurfaceInfo reports the active Metal driver's external IOSurface import capabilities.
type IOSurfaceInfo struct {
	Available           bool
	PixelFormats        []uint32
	SupportsOpaque      bool
	SupportsSharedEvent bool
	MaxImageSize        int
}

// D3DSharedTextureDesc describes a Windows Direct3D shared 2D texture to import into a DirectX
// graphics driver.
type D3DSharedTextureDesc struct {
	Handle     uintptr
	Fence      uintptr
	FenceValue uint64
	Opaque     bool

	// YUVMatrix and YUVRange are how a DXGI_FORMAT_NV12 texture is converted to RGB. Any other
	// texture ignores them, but they must be valid.
	YUVMatrix YUVMatrix
	YUVRange  YUVRange
}

// ExternalImageResult is what the import of an external image gives.
//
// An image of one plane has Image alone, Width x Height pixels of premultiplied RGBA8 as far as
// sampling goes, and the other members zero.
//
// An NV12 image has two: Image is the Y plane, Width x Height texels whose red channel is Y, and
// UVImage the chroma plane, UVWidth x UVHeight texels whose red and green channels are Cb and
// Cr, with UVWidth == (Width+1)/2 and UVHeight == (Height+1)/2. The two are views of one backing
// the driver counts the references of: the backing is released, and the release callback of the
// import called, once, after both are disposed and the GPU is done with them. Neither is read
// with ReadPixels, which reports an error. YUVMatrix and YUVRange are what the surface says of
// itself, or the defaults where it says nothing (see ResolveYUVOptions).
type ExternalImageResult struct {
	Image   Image
	UVImage Image

	Width, Height     int
	UVWidth, UVHeight int

	YUVMatrix YUVMatrix
	YUVRange  YUVRange
}

// IsNV12 reports whether r is an NV12 image, of two planes.
func (r ExternalImageResult) IsNV12() bool {
	return r.UVImage != nil
}

// Dispose disposes the images of r, if any. It is for a result that is not kept.
func (r ExternalImageResult) Dispose() {
	if r.UVImage != nil && r.UVImage != r.Image {
		r.UVImage.Dispose()
	}
	if r.Image != nil {
		r.Image.Dispose()
	}
}

// D3DExternalInfo reports the active DirectX driver's external shared texture import capabilities.
type D3DExternalInfo struct {
	Available             bool
	D3DVersion            int
	AdapterLUIDLow        uint32
	AdapterLUIDHigh       int32
	DXGIFormats           []uint32
	SupportsFence         bool
	SupportsOpaqueSwizzle bool
	MaxImageSize          int
}

// IOSurfaceImporter is implemented by graphics drivers that can query macOS IOSurface import
// capabilities and import external IOSurface images.
type IOSurfaceImporter interface {
	// QueryIOSurfaceInfo reports external IOSurface import capabilities.
	// It is safe to call from any goroutine.
	QueryIOSurfaceInfo() IOSurfaceInfo

	// NewExternalIOSurfaceImage imports desc and returns the backing image, or the two of an NV12
	// surface, together with the surface's authoritative pixel dimensions. Must be called on the
	// render thread. On error, onRelease is not registered or called.
	NewExternalIOSurfaceImage(desc IOSurfaceDesc, onRelease func()) (ExternalImageResult, error)
}

// D3DTextureImporter is implemented by graphics drivers that can query Windows Direct3D external
// shared texture capabilities and import shared 2D textures.
type D3DTextureImporter interface {
	// QueryD3DExternalInfo reports external Direct3D shared texture import capabilities.
	// It is safe to call from any goroutine.
	QueryD3DExternalInfo() D3DExternalInfo

	// NewExternalD3DTextureImage imports desc and returns the backing image, or the two of an NV12
	// texture, together with the texture's authoritative pixel dimensions. Must be called on the
	// render thread. On error, onRelease is not registered or called.
	NewExternalD3DTextureImage(desc D3DSharedTextureDesc, onRelease func()) (ExternalImageResult, error)
}

// IsSupportedIOSurfacePixelFormat reports whether format is supported for external IOSurface
// import, by a driver that imports every format ggfx knows of: what a driver imports is what its
// IOSurfaceInfo lists.
func IsSupportedIOSurfacePixelFormat(format uint32) bool {
	switch format {
	case IOSurfacePixelFormatBGRA, IOSurfacePixelFormatRGBA,
		IOSurfacePixelFormatNV12Limited, IOSurfacePixelFormatNV12Full:
		return true
	default:
		return false
	}
}

// IsSupportedD3DExternalDXGIFormat reports whether format is supported for external Direct3D shared
// texture import, by a driver that imports every format ggfx knows of: what a driver imports is
// what its D3DExternalInfo lists.
func IsSupportedD3DExternalDXGIFormat(format uint32) bool {
	switch format {
	case DXGIFormatR8G8B8A8UNorm, DXGIFormatB8G8R8A8UNorm, DXGIFormatB8G8R8X8UNorm, DXGIFormatNV12:
		return true
	default:
		return false
	}
}

// ValidateIOSurfaceDesc validates an IOSurface descriptor before handing it to a native driver.
func ValidateIOSurfaceDesc(desc IOSurfaceDesc) error {
	if desc.Surface == 0 {
		return errors.New("graphicsdriver: IOSurface handle must be non-zero")
	}
	return ValidateYUVOptions(desc.YUVMatrix, desc.YUVRange)
}

// ValidateD3DSharedTextureDesc validates a Direct3D shared texture descriptor before handing it
// to a native driver.
func ValidateD3DSharedTextureDesc(desc D3DSharedTextureDesc) error {
	if desc.Handle == 0 {
		return errors.New("graphicsdriver: D3D shared texture handle must be non-zero")
	}
	return ValidateYUVOptions(desc.YUVMatrix, desc.YUVRange)
}

// ExternalReleaseDispatcher runs external-image release callbacks serially on a dedicated
// goroutine off the render thread.
//
// Dispatch and DispatchOne never block waiting for callbacks (so calling them from the render
// thread or inside Graphics.Close cannot deadlock with callbacks that re-enter ggfx). A zero
// ExternalReleaseDispatcher is ready for use.
type ExternalReleaseDispatcher struct {
	mu    sync.Mutex
	queue []func()
	idle  chan struct{}
}

// Dispatch queues all non-nil callbacks in callbacks to run one at a time in FIFO order on a
// goroutine outside the caller's thread. It returns immediately without waiting for them.
func (d *ExternalReleaseDispatcher) Dispatch(callbacks []func()) {
	if len(callbacks) == 0 {
		return
	}
	d.mu.Lock()
	added := false
	for _, fn := range callbacks {
		if fn != nil {
			d.queue = append(d.queue, fn)
			added = true
		}
	}
	if !added || d.idle != nil {
		d.mu.Unlock()
		return
	}
	idle := make(chan struct{})
	d.idle = idle
	d.mu.Unlock()

	go d.run(idle)
}

// DispatchOne queues a single non-nil callback to run on the dispatcher goroutine.
// It returns immediately without waiting for fn.
func (d *ExternalReleaseDispatcher) DispatchOne(fn func()) {
	if fn == nil {
		return
	}
	d.mu.Lock()
	d.queue = append(d.queue, fn)
	if d.idle != nil {
		d.mu.Unlock()
		return
	}
	idle := make(chan struct{})
	d.idle = idle
	d.mu.Unlock()

	go d.run(idle)
}

func (d *ExternalReleaseDispatcher) run(idle chan struct{}) {
	for {
		d.mu.Lock()
		queue := d.queue
		d.queue = nil
		if len(queue) == 0 {
			d.idle = nil
			d.mu.Unlock()
			close(idle)
			return
		}
		d.mu.Unlock()

		for i, fn := range queue {
			queue[i] = nil
			fn()
		}
	}
}

// Wait blocks until every release callback queued so far has returned.
// It must not be called from a release callback, or from inside a lock a callback may acquire.
func (d *ExternalReleaseDispatcher) Wait() {
	d.mu.Lock()
	idle := d.idle
	d.mu.Unlock()
	if idle != nil {
		<-idle
	}
}

// FixupExternalReadbackRGBA fixes up CPU readback bytes of an external 4-byte-per-pixel texture in
// place to premultiplied RGBA8 order: swapping B and R when swapRB is true, and forcing alpha to
// 0xFF when forceOpaque is true (leaving RGB unchanged).
//
// rowStride is the byte distance between consecutive rows; rowStride <= 0 means tightly packed
// (width*4). Both tightly packed and padded rows are supported, including buffers whose final row
// is not padded to rowStride (i.e. len(pixels) == (height-1)*rowStride + width*4). Padding bytes
// beyond width*4 in each row are left untouched.
func FixupExternalReadbackRGBA(pixels []byte, width, height, rowStride int, swapRB, forceOpaque bool) {
	if (!swapRB && !forceOpaque) || width <= 0 || height <= 0 {
		return
	}
	rowBytes64 := int64(width) * 4
	if rowBytes64 > math.MaxInt {
		panic(fmt.Sprintf("graphicsdriver: FixupExternalReadbackRGBA row bytes overflow for width %d", width))
	}
	rowBytes := int(rowBytes64)
	if rowStride <= 0 {
		rowStride = rowBytes
	}
	if rowStride < rowBytes {
		panic(fmt.Sprintf("graphicsdriver: FixupExternalReadbackRGBA rowStride (%d) < width*4 (%d)", rowStride, rowBytes))
	}
	needed64 := int64(height-1)*int64(rowStride) + int64(rowBytes)
	if int64(len(pixels)) < needed64 {
		panic(fmt.Sprintf("graphicsdriver: FixupExternalReadbackRGBA len(pixels) (%d) < needed (%d)", len(pixels), needed64))
	}
	if rowStride == rowBytes {
		fixupExternalReadbackRow(pixels[:height*rowBytes], swapRB, forceOpaque)
		return
	}
	for y := range height {
		start := y * rowStride
		fixupExternalReadbackRow(pixels[start:start+rowBytes], swapRB, forceOpaque)
	}
}

func fixupExternalReadbackRow(row []byte, swapRB, forceOpaque bool) {
	switch {
	case swapRB && forceOpaque:
		for i := 0; i+3 < len(row); i += 4 {
			row[i], row[i+2] = row[i+2], row[i]
			row[i+3] = 0xff
		}
	case swapRB:
		for i := 0; i+3 < len(row); i += 4 {
			row[i], row[i+2] = row[i+2], row[i]
		}
	case forceOpaque:
		for i := 3; i < len(row); i += 4 {
			row[i] = 0xff
		}
	}
}
