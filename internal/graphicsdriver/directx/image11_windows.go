// Copyright 2023 The Ebitengine Authors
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

package directx

import (
	"errors"
	"fmt"
	"image"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

type image11 struct {
	graphics *graphics11
	width    int
	height   int

	// surface is the surface this image is presented on. surface is non-nil iff the image is a
	// screen image whose surface is not disposed.
	surface *surface11
	screen  bool

	external bool
	// nv12Plane reports whether the image is one plane of an external DXGI_FORMAT_NV12 texture:
	// its Y plane, viewed as R8_UNORM, or its chroma plane, viewed as R8G8_UNORM. The two share
	// ext. A plane is sampled, and nothing else: it is not read.
	nv12Plane   bool
	dxgiFormat  _DXGI_FORMAT
	swapRB      bool
	forceOpaque bool
	ext         *extRecord11

	texture            *_ID3D11Texture2D
	renderTargetView   *_ID3D11RenderTargetView
	shaderResourceView *_ID3D11ShaderResourceView
	depthTexture       *_ID3D11Texture2D
	depthStencilView   *_ID3D11DepthStencilView
}

func (i *image11) internalSize() (int, int) {
	if i.screen || i.external {
		return i.width, i.height
	}
	return graphics.InternalImageSize(i.width), graphics.InternalImageSize(i.height)
}

func (i *image11) Dispose() {
	if i.external {
		i.graphics.disposeExternalImage(i)
		return
	}
	if i.screen && i.surface != nil && i.surface.screenImage == i {
		i.surface.drawn = false
		i.surface.screenImage = nil
	}
	i.disposeBuffers()
}

func (i *image11) disposeBuffers() {
	if i.texture != nil {
		i.texture.Release()
		i.texture = nil
	}
	if i.renderTargetView != nil {
		i.renderTargetView.Release()
		i.renderTargetView = nil
	}
	if i.shaderResourceView != nil {
		i.shaderResourceView.Release()
		i.shaderResourceView = nil
	}
	if i.depthStencilView != nil {
		i.depthStencilView.Release()
		i.depthStencilView = nil
	}
	if i.depthTexture != nil {
		i.depthTexture.Release()
		i.depthTexture = nil
	}
}

func (i *image11) ClearDepth(depth float32, region image.Rectangle) error {
	if i.depthStencilView == nil {
		return nil
	}
	iw, ih := i.internalSize()
	region = region.Intersect(image.Rect(0, 0, iw, ih))
	if region.Empty() {
		return nil
	}
	if image.Rect(0, 0, i.width, i.height).In(region) {
		i.graphics.deviceContext.ClearDepthStencilView(i.depthStencilView, uint8(_D3D11_CLEAR_DEPTH), depth, 0)
		return nil
	}
	return i.graphics.clearDepthRegion(i, depth, region)
}

func (i *image11) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	if i.screen {
		return errors.New("directx: ReadPixels cannot be called on the screen")
	}
	if i.nv12Plane {
		return fmt.Errorf("directx: ReadPixels cannot be called on a plane of an external NV12 image: %w", errors.ErrUnsupported)
	}
	if i.external && i.ext == nil {
		return errors.New("directx: the image is already disposed")
	}
	var unionRegion image.Rectangle
	for _, a := range args {
		if got, want := len(a.Pixels), 4*a.Region.Dx()*a.Region.Dy(); got != want {
			return fmt.Errorf("directx: len(pixels) must be %d but %d at ReadPixels", want, got)
		}
		if a.Region.Empty() {
			continue
		}
		unionRegion = unionRegion.Union(a.Region)
	}
	if unionRegion.Empty() {
		return nil
	}

	var (
		staging *_ID3D11Texture2D
		oneOff  bool
		err     error
	)
	if i.external && i.dxgiFormat != _DXGI_FORMAT_R8G8B8A8_UNORM {
		staging, err = i.graphics.createStagingTextureWithFormat(unionRegion.Dx(), unionRegion.Dy(), i.dxgiFormat)
		oneOff = true
	} else {
		staging, oneOff, err = i.graphics.acquireStagingTexture(unionRegion.Dx(), unionRegion.Dy())
	}
	if err != nil {
		return err
	}
	if oneOff {
		defer staging.Release()
	}

	if i.external {
		if err := i.graphics.prepareExternalUse(i); err != nil {
			return err
		}
	}

	i.graphics.deviceContext.CopySubresourceRegion(unsafe.Pointer(staging), 0, 0, 0, 0, unsafe.Pointer(i.texture), 0, &_D3D11_BOX{
		left:   uint32(unionRegion.Min.X),
		top:    uint32(unionRegion.Min.Y),
		front:  0,
		right:  uint32(unionRegion.Max.X),
		bottom: uint32(unionRegion.Max.Y),
		back:   1,
	})

	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := i.graphics.deviceContext.Map(unsafe.Pointer(staging), 0, _D3D11_MAP_READ, 0, &mapped); err != nil {
		return err
	}
	defer i.graphics.deviceContext.Unmap(unsafe.Pointer(staging), 0)

	stride := int(mapped.RowPitch)
	srcPix := unsafe.Slice((*byte)(mapped.pData), stride*unionRegion.Dy())
	for _, a := range args {
		if a.Region.Empty() {
			continue
		}
		w := a.Region.Dx()
		h := a.Region.Dy()
		if unionRegion == a.Region && stride == 4*w {
			copy(a.Pixels, srcPix)
		} else {
			offset := 4*(a.Region.Min.X-unionRegion.Min.X) + stride*(a.Region.Min.Y-unionRegion.Min.Y)
			for j := 0; j < h; j++ {
				copy(a.Pixels[j*4*w:(j+1)*4*w], srcPix[offset+j*stride:])
			}
		}
		if i.external && (i.swapRB || i.forceOpaque) {
			graphicsdriver.FixupExternalReadbackRGBA(a.Pixels, w, h, 0, i.swapRB, i.forceOpaque)
		}
	}

	return nil
}

func (i *image11) WritePixels(args []graphicsdriver.PixelsArgs) error {
	if i.screen {
		return errors.New("directx: WritePixels cannot be called on the screen")
	}
	if i.external {
		return errors.New("directx: WritePixels cannot be called on an external image")
	}
	for _, a := range args {
		if got, want := len(a.Pixels), 4*a.Region.Dx()*a.Region.Dy(); got != want {
			return fmt.Errorf("directx: len(pixels) must be %d but %d at WritePixels", want, got)
		}
	}
	for _, a := range args {
		if a.Region.Empty() {
			continue
		}
		i.graphics.deviceContext.UpdateSubresource(unsafe.Pointer(i.texture), 0, &_D3D11_BOX{
			left:   uint32(a.Region.Min.X),
			top:    uint32(a.Region.Min.Y),
			front:  0,
			right:  uint32(a.Region.Max.X),
			bottom: uint32(a.Region.Max.Y),
			back:   1,
		}, unsafe.Pointer(&a.Pixels[0]), uint32(4*a.Region.Dx()), 0)
	}
	return nil
}

func (i *image11) ensureRenderTargetView() (*_ID3D11RenderTargetView, error) {
	if i.external {
		return nil, errors.New("directx: cannot create render target view for an external image")
	}
	if i.renderTargetView == nil {
		rtv, err := i.graphics.device.CreateRenderTargetView(unsafe.Pointer(i.texture), nil)
		if err != nil {
			return nil, err
		}
		i.renderTargetView = rtv
	}
	return i.renderTargetView, nil
}

func (i *image11) getShaderResourceView() (*_ID3D11ShaderResourceView, error) {
	if i.shaderResourceView == nil {
		srv, err := i.graphics.device.CreateShaderResourceView(unsafe.Pointer(i.texture), nil)
		if err != nil {
			return nil, err
		}
		i.shaderResourceView = srv
	}
	return i.shaderResourceView, nil
}
