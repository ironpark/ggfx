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

// D3DSharedTextureDesc describes a Windows Direct3D shared 2D texture to import via
// [NewExternalD3DTextureImage].
//
// Handle must be a valid local Windows NT HANDLE created on the same GPU adapter reported by
// [github.com/ironpark/ggfx/host.QueryD3DExternalInfo], without D3D11_RESOURCE_MISC_SHARED_KEYEDMUTEX
// (use D3D11_RESOURCE_MISC_SHARED | D3D11_RESOURCE_MISC_SHARED_NTHANDLE or D3D12_HEAP_FLAG_SHARED).
// Legacy KMT handles and keyed-mutex textures are refused. For D3D12 producers, the resource must
// be in D3D12_RESOURCE_STATE_COMMON when handed to ggfx.
//
// Supported formats are DXGI_FORMAT_B8G8R8A8_UNORM (87), DXGI_FORMAT_B8G8R8X8_UNORM (88), and
// DXGI_FORMAT_R8G8B8A8_UNORM (28), single-sample, non-array, shader-readable 2D textures.
// Width and height are read from the texture itself. Pixels are interpreted as premultiplied
// alpha with no color-space conversion.
//
// Where [github.com/ironpark/ggfx/host.QueryD3DExternalInfo] lists it, DXGI_FORMAT_NV12 (103) is
// supported as well: what a video decoder gives. Such a texture is imported without a copy and
// converted to RGB as it is drawn (see YUVMatrix and YUVRange below). Its width and height are
// even, and it has no alpha: Opaque is ignored, and the image is opaque. A decoder that outputs
// into a texture array (ArraySize > 1) must copy the frame to a shared texture of its own first.
//
// Note: Windows defaults to Direct3D 11 unless configured for D3D12 or built with -tags ggfxzig.
// On D3D11, Opaque: true is supported natively for B8G8R8X8_UNORM only; passing Opaque: true for
// B8G8R8A8_UNORM or R8G8B8A8_UNORM returns errors.ErrUnsupported (check
// [github.com/ironpark/ggfx/host.QueryD3DExternalInfo] SupportsOpaqueSwizzle).
//
// Ownership: the caller retains ownership of Handle and Fence and may CloseHandle them once
// [NewExternalD3DTextureImage] returns.
//
// Synchronization: Fence (if non-zero) must be a shared ID3D12Fence/ID3D11Fence NT HANDLE that
// will reach FenceValue. A fence that never signals stalls the graphics queue indefinitely (and
// is not cleared by Windows TDR); Close will wait only for a bounded timeout before abandoning
// the device.
type D3DSharedTextureDesc struct {
	Handle     uintptr // Windows NT HANDLE for the shared 2D texture (non-zero)
	Fence      uintptr // Optional Windows NT HANDLE for shared ID3D12Fence/ID3D11Fence (0 = ready)
	FenceValue uint64
	Opaque     bool // sample alpha as 1.0 and read back alpha as 0xFF (B8G8R8X8 is always opaque)

	// YUVMatrix and YUVRange are how a DXGI_FORMAT_NV12 texture is converted to RGB. A texture
	// tells neither: the zero values are BT.709 and limited range. A texture that is not NV12
	// ignores them, but a value that is none of the constants is an error.
	YUVMatrix YUVMatrix
	YUVRange  YUVRange
}

// NewExternalD3DTextureImage imports a Windows Direct3D shared 2D texture into an unmanaged,
// non-atlased, read-only *ggfx.Image whose bounds match the texture's exact pixel dimensions.
// onRelease (optional) is invoked after Deallocate once GPU reads retire and ggfx releases its
// COM references.
//
// The returned image is read-only: it can be drawn from, read with At or ReadPixels, and
// deallocated, but drawing into it, writing its pixels, setting pixels, or filling it panics.
// ClearDepth is a no-op (external images have no depth buffer). Deallocate disposes of it for
// good; unlike other images it is not reallocated on next use.
//
// Pixels are interpreted as premultiplied alpha RGBA8 with no color-space conversion; setting
// desc.Opaque forces sampled alpha to 1.0 and readback alpha to 0xFF without modifying RGB
// (see [D3DSharedTextureDesc] for the Direct3D 11 SupportsOpaqueSwizzle restriction).
//
// A DXGI_FORMAT_NV12 texture gives an image like any other: its Format is [PixelFormatRGBA], and
// DrawImage, DrawImages, DrawTriangles, SubImage, ReadPixels, At and RGBA64At work on it,
// converting to opaque RGB with desc.YUVMatrix and desc.YUVRange. It cannot be one of the Images
// of DrawTrianglesShader or DrawRectShader, which panic: draw it to an RGBA image first. Reading
// its pixels draws them to a temporary image first, so that a read is slower than one of an RGBA
// texture, and is not cached.
//
// onRelease runs on a goroutine of its own, never on the render thread, one callback at a time
// and in no particular order. Unless the host runs with SingleThread, it may call ggfx functions
// (for example to import the next frame). With [github.com/ironpark/ggfx/host.Options]
// SingleThread, operations that execute graphics commands—NewExternalD3DTextureImage among them—
// must run on the renderer's thread, so the callback must hand such work over to it instead.
//
// Even when onRelease is nil, deallocation or GC cleanup tracks GPU retirement so idle apps
// automatically reclaim COM references (with SingleThread, call
// [github.com/ironpark/ggfx/host.PollReleases] when idle). Callbacks still pending when the
// driver closes are delivered after its GPU device is destroyed (or abandoned after a bounded
// close timeout if a fence never signaled and the device could not be confirmed idle, in which
// case the GPU may still be reading the texture), possibly after Close has returned.
func NewExternalD3DTextureImage(desc D3DSharedTextureDesc, onRelease func()) (*Image, error) {
	if render.Terminated() {
		return nil, errors.New("ggfx: NewExternalD3DTextureImage cannot be called after Terminate")
	}
	drvDesc := graphicsdriver.D3DSharedTextureDesc{
		Handle:     desc.Handle,
		Fence:      desc.Fence,
		FenceValue: desc.FenceValue,
		Opaque:     desc.Opaque,
		YUVMatrix:  graphicsdriver.YUVMatrix(desc.YUVMatrix),
		YUVRange:   graphicsdriver.YUVRange(desc.YUVRange),
	}
	if err := graphicsdriver.ValidateD3DSharedTextureDesc(drvDesc); err != nil {
		return nil, err
	}
	rimg, err := render.NewExternalD3DTextureImage(drvDesc, onRelease)
	if err != nil {
		return nil, err
	}
	return wrapExternalImage(rimg), nil
}
