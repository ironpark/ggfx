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

	texture            *_ID3D11Texture2D
	renderTargetView   *_ID3D11RenderTargetView
	shaderResourceView *_ID3D11ShaderResourceView
	depthTexture       *_ID3D11Texture2D
	depthStencilView   *_ID3D11DepthStencilView
}

func (i *image11) internalSize() (int, int) {
	if i.screen {
		return i.width, i.height
	}
	return graphics.InternalImageSize(i.width), graphics.InternalImageSize(i.height)
}

func (i *image11) Dispose() {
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

	staging, err := i.graphics.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:     uint32(unionRegion.Dx()),
		Height:    uint32(unionRegion.Dy()),
		MipLevels: 1,
		ArraySize: 1,
		Format:    _DXGI_FORMAT_R8G8B8A8_UNORM,
		SampleDesc: _DXGI_SAMPLE_DESC{
			Count:   1,
			Quality: 0,
		},
		Usage:          _D3D11_USAGE_STAGING,
		BindFlags:      0,
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_READ),
		MiscFlags:      0,
	}, nil)
	if err != nil {
		return err
	}
	defer staging.Release()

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
		if unionRegion == a.Region && stride == 4*w {
			copy(a.Pixels, srcPix)
			continue
		}
		offset := 4*(a.Region.Min.X-unionRegion.Min.X) + stride*(a.Region.Min.Y-unionRegion.Min.Y)
		for j := 0; j < a.Region.Dy(); j++ {
			copy(a.Pixels[j*4*w:(j+1)*4*w], srcPix[offset+j*stride:])
		}
	}

	return nil
}

func (i *image11) WritePixels(args []graphicsdriver.PixelsArgs) error {
	if i.screen {
		return errors.New("directx: WritePixels cannot be called on the screen")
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
