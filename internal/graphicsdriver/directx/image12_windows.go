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

type image12 struct {
	graphics *graphics12
	width    int
	height   int

	// format is the image's pixel format. A screen image is always PixelFormatRGBA8, whatever
	// its swap chain's format is.
	format graphicsdriver.PixelFormat

	// surface is the surface this image is presented on. surface is non-nil iff screen is true.
	surface *surface12
	screen  bool

	external bool
	// nv12Plane reports whether the image is one plane of an external DXGI_FORMAT_NV12 resource,
	// and planeSlice which: 0 is the Y plane, viewed as R8_UNORM, and 1 the chroma plane, viewed
	// as R8G8_UNORM. The two share ext. A plane is sampled, and nothing else: it is not read.
	nv12Plane  bool
	planeSlice uint32
	dxgiFormat _DXGI_FORMAT
	opaque     bool
	swapRB     bool
	extViewID  uint64
	ext        *extRecord12

	resState  _D3D12_RESOURCE_STATES
	texture   *_ID3D12Resource
	hasRTV    bool
	rtvSlot   int
	rtvHandle _D3D12_CPU_DESCRIPTOR_HANDLE

	depthTexture      *_ID3D12Resource
	hasDSV            bool
	dsvSlot           int
	dsvHandle         _D3D12_CPU_DESCRIPTOR_HANDLE
	pendingDepthClear bool
	clearDepthVal     float32
	disposed          bool
}

func (i *image12) Dispose() {
	if i.disposed {
		return
	}
	i.disposed = true
	if i.external {
		i.graphics.disposeExternalImage(i)
		return
	}
	// Dispose the images later as this image might still be used.
	i.graphics.removeImage(i)
}

func (i *image12) disposeImpl() {
	if i.hasDSV {
		i.graphics.dsvPool.freeSlot(i.dsvSlot)
		i.hasDSV = false
		i.dsvSlot = 0
		i.dsvHandle = _D3D12_CPU_DESCRIPTOR_HANDLE{}
	}
	if i.depthTexture != nil {
		i.depthTexture.Release()
		i.depthTexture = nil
	}
	if i.hasRTV {
		i.graphics.rtvPool.freeSlot(i.rtvSlot)
		i.hasRTV = false
		i.rtvSlot = 0
		i.rtvHandle = _D3D12_CPU_DESCRIPTOR_HANDLE{}
	}
	if i.texture != nil {
		i.texture.Release()
		i.texture = nil
	}
}

func (i *image12) ClearDepth(depth float32, region image.Rectangle) error {
	if i.graphics.lost != nil {
		return i.graphics.lost
	}
	if !i.graphics.drawCommandListOpen {
		return errors.New("directx: draw command list is not open")
	}
	if !i.hasDSV {
		return nil
	}
	iw, ih := i.internalSize()
	region = region.Intersect(image.Rect(0, 0, iw, ih))
	if region.Empty() {
		return nil
	}
	dsv := i.dsvHandle
	if image.Rect(0, 0, i.width, i.height).In(region) {
		i.pendingDepthClear = false
		i.graphics.needFlushDrawCommandList = true
		i.graphics.drawCommandList.ClearDepthStencilView(dsv, _D3D12_CLEAR_FLAG_DEPTH, depth, 0, nil)
		return nil
	}
	if i.pendingDepthClear {
		i.pendingDepthClear = false
		i.graphics.drawCommandList.ClearDepthStencilView(dsv, _D3D12_CLEAR_FLAG_DEPTH, i.clearDepthVal, 0, nil)
	}
	i.graphics.needFlushDrawCommandList = true
	i.graphics.clearDepthRect[0] = _D3D12_RECT{
		left:   int32(region.Min.X),
		top:    int32(region.Min.Y),
		right:  int32(region.Max.X),
		bottom: int32(region.Max.Y),
	}
	i.graphics.drawCommandList.ClearDepthStencilView(dsv, _D3D12_CLEAR_FLAG_DEPTH, depth, 0, i.graphics.clearDepthRect[:])
	return nil
}

func (i *image12) dsvFormat() _DXGI_FORMAT {
	if i.hasDSV {
		return _DXGI_FORMAT_D32_FLOAT
	}
	return _DXGI_FORMAT_UNKNOWN
}

func (i *image12) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	if i.nv12Plane {
		return fmt.Errorf("directx: ReadPixels cannot be called on a plane of an external NV12 image: %w", errors.ErrUnsupported)
	}
	if i.graphics.lost != nil {
		return i.graphics.lost
	}
	if !i.graphics.drawCommandListOpen {
		return errors.New("directx: draw command list is not open")
	}
	if i.screen {
		return errors.New("directx: ReadPixels cannot be called on the screen")
	}
	if i.texture == nil || (i.external && i.ext == nil) {
		return errors.New("directx: the image is already disposed")
	}

	bpp := i.format.BytesPerPixel()
	var unionRegion image.Rectangle
	for _, a := range args {
		if a.Region.Empty() {
			continue
		}
		if len(a.Pixels) != bpp*a.Region.Dx()*a.Region.Dy() {
			return fmt.Errorf("directx: len(Pixels) must be %d, but %d", bpp*a.Region.Dx()*a.Region.Dy(), len(a.Pixels))
		}
		unionRegion = unionRegion.Union(a.Region)
	}
	if unionRegion.Empty() {
		return nil
	}

	readFormat := dxgiFormat(i.format)
	readFlags := _D3D12_RESOURCE_FLAG_ALLOW_RENDER_TARGET
	if i.external {
		readFormat = i.dxgiFormat
		readFlags = _D3D12_RESOURCE_FLAG_NONE
	}
	desc := _D3D12_RESOURCE_DESC{
		Dimension:        _D3D12_RESOURCE_DIMENSION_TEXTURE2D,
		Alignment:        0,
		Width:            uint64(unionRegion.Dx()),
		Height:           uint32(unionRegion.Dy()),
		DepthOrArraySize: 1,
		MipLevels:        1,
		Format:           readFormat,
		SampleDesc: _DXGI_SAMPLE_DESC{
			Count:   1,
			Quality: 0,
		},
		Layout: _D3D12_TEXTURE_LAYOUT_UNKNOWN,
		Flags:  readFlags,
	}
	layouts, _, _, totalBytes := i.graphics.device.GetCopyableFootprints(&desc, 0, 1, 0)
	readingStagingBuffer, oneOff, err := i.graphics.acquireReadbackBuffer(totalBytes)
	if err != nil {
		return err
	}

	if i.external {
		i.graphics.recordExternalUse(i)
	}
	if rb, ok := i.transiteState(_D3D12_RESOURCE_STATE_COPY_SOURCE); ok {
		var rbBuf [1]_D3D12_RESOURCE_BARRIER_Transition
		rbBuf[0] = rb
		i.graphics.drawCommandList.ResourceBarrier(rbBuf[:])
	}

	dst := _D3D12_TEXTURE_COPY_LOCATION_PlacedFootPrint{
		pResource:       readingStagingBuffer,
		Type:            _D3D12_TEXTURE_COPY_TYPE_PLACED_FOOTPRINT,
		PlacedFootprint: layouts,
	}
	src := _D3D12_TEXTURE_COPY_LOCATION_SubresourceIndex{
		pResource:        i.texture,
		Type:             _D3D12_TEXTURE_COPY_TYPE_SUBRESOURCE_INDEX,
		SubresourceIndex: 0,
	}
	i.graphics.needFlushDrawCommandList = true
	i.graphics.drawCommandList.CopyTextureRegion_PlacedFootPrint_SubresourceIndex(
		&dst, 0, 0, 0, &src, &_D3D12_BOX{
			left:   uint32(unionRegion.Min.X),
			top:    uint32(unionRegion.Min.Y),
			front:  0,
			right:  uint32(unionRegion.Max.X),
			bottom: uint32(unionRegion.Max.Y),
			back:   1,
		})

	if err := i.graphics.flushDrawCommandList(); err != nil {
		// Completion is unconfirmed (e.g. fence wait failed after ExecuteCommandLists), so keep
		// the destination buffer alive until a later confirmed fence completion for this slot.
		i.graphics.retireInFlightReadback(readingStagingBuffer)
		return err
	}
	if oneOff {
		defer readingStagingBuffer.Release()
	}

	m, err := readingStagingBuffer.Map(0, &_D3D12_RANGE{Begin: 0, End: uintptr(totalBytes)})
	if err != nil {
		return err
	}
	if m == nil {
		readingStagingBuffer.Unmap(0, &_D3D12_RANGE{Begin: 0, End: 0})
		return errors.New("directx: ID3D12Resource::Map failed")
	}
	defer readingStagingBuffer.Unmap(0, &_D3D12_RANGE{Begin: 0, End: 0})

	srcPix := unsafe.Slice((*byte)(m), totalBytes)
	for _, a := range args {
		if a.Region.Empty() {
			continue
		}
		copyFromFootprint(a.Pixels, a.Region, srcPix, unionRegion.Min, int(layouts.Footprint.RowPitch), bpp)
		if i.external && (i.swapRB || i.opaque) {
			graphicsdriver.FixupExternalReadbackRGBA(a.Pixels, a.Region.Dx(), a.Region.Dy(), 0, i.swapRB, i.opaque)
		}
	}

	return nil
}

func (i *image12) WritePixels(args []graphicsdriver.PixelsArgs) error {
	if i.graphics.lost != nil {
		return i.graphics.lost
	}
	if !i.graphics.drawCommandListOpen {
		return errors.New("directx: draw command list is not open")
	}
	if i.screen {
		return errors.New("directx: WritePixels cannot be called on the screen")
	}
	if i.external {
		return errors.New("directx: WritePixels cannot be called on an external image")
	}
	if i.texture == nil {
		return errors.New("directx: the image is already disposed")
	}

	// Each region has a copy footprint of its own in the upload buffer, rather than all sharing one
	// of their union, which can be nearly as large as the texture for scattered regions.
	bpp := i.format.BytesPerPixel()
	var totalBytes uint64
	for _, a := range args {
		if a.Region.Empty() {
			continue
		}
		if len(a.Pixels) != bpp*a.Region.Dx()*a.Region.Dy() {
			return fmt.Errorf("directx: len(Pixels) must be %d, but %d", bpp*a.Region.Dx()*a.Region.Dy(), len(a.Pixels))
		}
		_, _, totalBytes = placeFootprint(totalBytes, a.Region.Dx(), a.Region.Dy(), bpp)
	}
	if totalBytes == 0 {
		return nil
	}

	buf, baseOffset, srcBytes, err := i.graphics.allocUpload(totalBytes)
	if err != nil {
		return err
	}

	if rb, ok := i.transiteState(_D3D12_RESOURCE_STATE_COPY_DEST); ok {
		var rbBuf [1]_D3D12_RESOURCE_BARRIER_Transition
		rbBuf[0] = rb
		i.graphics.drawCommandList.ResourceBarrier(rbBuf[:])
	}

	i.graphics.needFlushDrawCommandList = true

	var end uint64
	for _, a := range args {
		if a.Region.Empty() {
			continue
		}
		var offset uint64
		var rowPitch uint32
		offset, rowPitch, end = placeFootprint(end, a.Region.Dx(), a.Region.Dy(), bpp)
		copyToFootprint(srcBytes[offset:end], a.Region.Min, int(rowPitch), a.Pixels, a.Region, bpp)

		dst := _D3D12_TEXTURE_COPY_LOCATION_SubresourceIndex{
			pResource:        i.texture,
			Type:             _D3D12_TEXTURE_COPY_TYPE_SUBRESOURCE_INDEX,
			SubresourceIndex: 0,
		}
		src := _D3D12_TEXTURE_COPY_LOCATION_PlacedFootPrint{
			pResource: buf,
			Type:      _D3D12_TEXTURE_COPY_TYPE_PLACED_FOOTPRINT,
			PlacedFootprint: _D3D12_PLACED_SUBRESOURCE_FOOTPRINT{
				Offset: baseOffset + offset,
				Footprint: _D3D12_SUBRESOURCE_FOOTPRINT{
					Format:   dxgiFormat(i.format),
					Width:    uint32(a.Region.Dx()),
					Height:   uint32(a.Region.Dy()),
					Depth:    1,
					RowPitch: rowPitch,
				},
			},
		}
		i.graphics.drawCommandList.CopyTextureRegion_SubresourceIndex_PlacedFootPrint(
			&dst, uint32(a.Region.Min.X), uint32(a.Region.Min.Y), 0, &src, &_D3D12_BOX{
				left:   0,
				top:    0,
				front:  0,
				right:  uint32(a.Region.Dx()),
				bottom: uint32(a.Region.Dy()),
				back:   1,
			})
	}

	return nil
}

// dxgiFormat returns the format of an offscreen image's texture, its views and its copy
// footprints.
func dxgiFormat(format graphicsdriver.PixelFormat) _DXGI_FORMAT {
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		return _DXGI_FORMAT_R8G8B8A8_UNORM
	case graphicsdriver.PixelFormatA8:
		return _DXGI_FORMAT_R8_UNORM
	}
	panic(fmt.Sprintf("directx: unexpected pixel format %s", format))
}

// renderTargetFormat returns the format of the image's render target view, which a pipeline
// state that draws into the image must be made for.
func (i *image12) renderTargetFormat() _DXGI_FORMAT {
	if i.screen {
		return _DXGI_FORMAT_B8G8R8A8_UNORM
	}
	return dxgiFormat(i.format)
}

// shaderResourceViewDesc returns the description of the view a shader samples the image through.
//
// An A8 image is an R8 texture whose view maps all four components to the red one, so that it
// samples as (v, v, v, v), as graphicsdriver.PixelFormatA8 requires.
//
// A plane of an NV12 texture is the plane slice of the resource, with the components as they
// are (0x1688): the Y plane samples as (Y, 0, 0, 1) and the chroma plane as (Cb, Cr, 0, 1).
// Whether the texture was imported as opaque does not matter.
func (i *image12) shaderResourceViewDesc() _D3D12_SHADER_RESOURCE_VIEW_DESC {
	if i.external {
		mapping := uint32(_D3D12_DEFAULT_SHADER_4_COMPONENT_MAPPING)
		if i.opaque && !i.nv12Plane {
			mapping = _D3D12_SHADER_4_COMPONENT_MAPPING_OPAQUE
		}
		return _D3D12_SHADER_RESOURCE_VIEW_DESC{
			Format:                  i.dxgiFormat,
			ViewDimension:           _D3D12_SRV_DIMENSION_TEXTURE2D,
			Shader4ComponentMapping: mapping,
			Texture2D: _D3D12_TEX2D_SRV{
				MipLevels:  1,
				PlaneSlice: i.planeSlice,
			},
		}
	}
	mapping := uint32(_D3D12_DEFAULT_SHADER_4_COMPONENT_MAPPING)
	if i.format == graphicsdriver.PixelFormatA8 {
		mapping = _D3D12_ENCODE_SHADER_4_COMPONENT_MAPPING_0_0_0_0
	}
	return _D3D12_SHADER_RESOURCE_VIEW_DESC{
		Format:                  dxgiFormat(i.format),
		ViewDimension:           _D3D12_SRV_DIMENSION_TEXTURE2D,
		Shader4ComponentMapping: mapping,
		Texture2D: _D3D12_TEX2D_SRV{
			MipLevels: 1,
		},
	}
}

func (i *image12) resource() *_ID3D12Resource {
	if i.screen {
		return i.surface.renderTargets[i.surface.backBufferIndex]
	}
	return i.texture
}

func (i *image12) state() _D3D12_RESOURCE_STATES {
	if i.screen {
		return i.surface.states[i.surface.backBufferIndex]
	}
	if i.external && i.ext != nil {
		return i.ext.state
	}
	return i.resState
}

func (i *image12) setState(newState _D3D12_RESOURCE_STATES) {
	if i.screen {
		i.surface.states[i.surface.backBufferIndex] = newState
		return
	}
	if i.external && i.ext != nil {
		i.ext.state = newState
	}
	i.resState = newState
}

func (i *image12) transiteState(newState _D3D12_RESOURCE_STATES) (_D3D12_RESOURCE_BARRIER_Transition, bool) {
	if i.state() == newState {
		return _D3D12_RESOURCE_BARRIER_Transition{}, false
	}
	oldState := i.state()
	i.setState(newState)

	return _D3D12_RESOURCE_BARRIER_Transition{
		Type:  _D3D12_RESOURCE_BARRIER_TYPE_TRANSITION,
		Flags: _D3D12_RESOURCE_BARRIER_FLAG_NONE,
		Transition: _D3D12_RESOURCE_TRANSITION_BARRIER{
			pResource:   i.resource(),
			Subresource: _D3D12_RESOURCE_BARRIER_ALL_SUBRESOURCES,
			StateBefore: oldState,
			StateAfter:  newState,
		},
	}, true
}

func (i *image12) internalSize() (int, int) {
	if i.screen || i.external {
		return i.width, i.height
	}
	return graphics.InternalImageSize(i.width), graphics.InternalImageSize(i.height)
}

func (i *image12) setAsRenderTarget(drawCommandList *_ID3D12GraphicsCommandList, device *_ID3D12Device) error {
	if i.external {
		return errors.New("directx: cannot draw to an external image")
	}
	if err := i.ensureRenderTargetView(device); err != nil {
		return err
	}

	var rtvBuf [1]_D3D12_CPU_DESCRIPTOR_HANDLE
	if i.screen {
		rtv := i.surface.rtvStart
		if rtv.ptr == 0 {
			var err error
			rtv, err = i.surface.rtvDescriptorHeap.GetCPUDescriptorHandleForHeapStart()
			if err != nil {
				return err
			}
			i.surface.rtvStart = rtv
		}
		rtv.Offset(int32(i.surface.backBufferIndex), i.graphics.rtvDescriptorSize)
		rtvBuf[0] = rtv
		drawCommandList.OMSetRenderTargets(rtvBuf[:], false, nil)
		return nil
	}

	rtvBuf[0] = i.rtvHandle
	if i.hasDSV {
		dsv := i.dsvHandle
		drawCommandList.OMSetRenderTargets(rtvBuf[:], false, &dsv)
		return nil
	}

	drawCommandList.OMSetRenderTargets(rtvBuf[:], false, nil)
	return nil
}

func (i *image12) ensureRenderTargetView(device *_ID3D12Device) error {
	if i.external {
		return errors.New("directx: cannot create render target view for an external image")
	}
	if i.screen || i.hasRTV {
		return nil
	}

	slot, rtv, err := i.graphics.rtvPool.alloc(device)
	if err != nil {
		return err
	}
	device.CreateRenderTargetView(i.texture, nil, rtv)
	i.hasRTV = true
	i.rtvSlot = slot
	i.rtvHandle = rtv

	return nil
}
