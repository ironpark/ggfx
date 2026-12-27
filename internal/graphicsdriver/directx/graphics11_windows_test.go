// Copyright 2026 The Ebitengine Authors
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
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

type cbBindCall struct {
	stage     string // "VS" or "PS"
	startSlot uint32
	buffers   []*_ID3D11Buffer
}

type drawInstancedCall struct {
	vertexCountPerInstance uint32
	instanceCount          uint32
	startVertexLocation    uint32
	startInstanceLocation  uint32
}

type drawIndexedCall struct {
	indexCount         uint32
	startIndexLocation uint32
	baseVertexLocation int32
}

type iaVBSetCall struct {
	startSlot uint32
	buffer    *_ID3D11Buffer
	stride    uint32
	offset    uint32
}

// fakeD3D11 records calls to fake Direct3D 11 and DXGI COM objects for the running test.
// All callbacks use typed pointer parameters so go vet reports zero unsafeptr warnings.
type fakeD3D11 struct {
	events []string

	// waitForGPUIdle controls.
	getDataCalls    int
	getDataHR       uintptr
	getDataDone     uint32
	removedReasonHR uintptr
	reasonCalls     int

	// Swap chain controls.
	resizeHR uintptr
	presents map[*_IDXGISwapChain]int

	// Named objects and backing memory for Map/Unmap/CopySubresourceRegion.
	bufferNames map[*_ID3D11Buffer]string
	bufData     map[*_ID3D11Buffer][]byte
	texNames    map[*_ID3D11Texture2D]string
	texDims     map[*_ID3D11Texture2D]image.Point
	texData     map[*_ID3D11Texture2D][]byte

	// Optional recycled pointer returned by next CreateBuffer (to test reused COM address safety).
	nextBuffer *_ID3D11Buffer

	// Recorded draw/pipeline calls.
	cbBinds            []cbBindCall
	iaVBBinds          []iaVBSetCall
	iaIBBinds          []*_ID3D11Buffer
	vsBinds            []*_ID3D11VertexShader
	ilBinds            []*_ID3D11InputLayout
	scissorRects       []_D3D11_RECT
	drawInstancedCalls []drawInstancedCall
	drawIndexedCalls   []drawIndexedCall
	createdTexDescs    []_D3D11_TEXTURE2D_DESC
	releasedTextures   []*_ID3D11Texture2D
	releasedVS         int
	releasedIL         int

	// Keep fake COM objects rooted for the duration of the test so GC never collects an object
	// returned through a COM out-parameter.
	keepAlive []any
}

var (
	theFakeD3D11        *fakeD3D11
	fake11VtblsOnce     sync.Once
	fake11DeviceVtbl    _ID3D11Device_Vtbl
	fake11ContextVtbl   _ID3D11DeviceContext_Vtbl
	fake11QueryVtbl     _ID3D11Query_Vtbl
	fake11BufferVtbl    _ID3D11Buffer_Vtbl
	fake11Texture2DVtbl _ID3D11Texture2D_Vtbl
	fake11RTVVtbl       _ID3D11RenderTargetView_Vtbl
	fake11SRVVtbl       _ID3D11ShaderResourceView_Vtbl
	fake11VSVtbl        _ID3D11VertexShader_Vtbl
	fake11ILVtbl        _ID3D11InputLayout_Vtbl
	fake11PSVtbl        _ID3D11PixelShader_Vtbl
	fake11BlendVtbl     _ID3D11BlendState_Vtbl
	fake11RastVtbl      _ID3D11RasterizerState_Vtbl
	fake11DSVStateVtbl  _ID3D11DepthStencilState_Vtbl
	fake11SwapVtbl      _IDXGISwapChain_Vtbl
)

//go:noinline
func ensureFakeCOMStack() {
	var pad [16 << 10]byte
	runtime.KeepAlive(&pad)
}

func initFake11Vtbls() {
	f := func() *fakeD3D11 { return theFakeD3D11 }

	fake11DeviceVtbl.Release = syscall.NewCallback(func(this *_ID3D11Device) uintptr {
		f().events = append(f().events, "device.Release")
		return 0
	})
	fake11DeviceVtbl.CreateQuery = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_QUERY_DESC, out **_ID3D11Query) uintptr {
		q := &_ID3D11Query{vtbl: &fake11QueryVtbl}
		f().keepAlive = append(f().keepAlive, q)
		*out = q
		f().events = append(f().events, "CreateQuery")
		return 0
	})
	fake11DeviceVtbl.GetDeviceRemovedReason = syscall.NewCallback(func(this *_ID3D11Device) uintptr {
		f().reasonCalls++
		f().events = append(f().events, "GetDeviceRemovedReason")
		return f().removedReasonHR
	})
	fake11DeviceVtbl.CreateBuffer = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_BUFFER_DESC, initData *_D3D11_SUBRESOURCE_DATA, out **_ID3D11Buffer) uintptr {
		var b *_ID3D11Buffer
		if f().nextBuffer != nil {
			b = f().nextBuffer
			f().nextBuffer = nil
		} else {
			b = &_ID3D11Buffer{vtbl: &fake11BufferVtbl}
			f().keepAlive = append(f().keepAlive, b)
		}
		buf := make([]byte, max(int(desc.ByteWidth), 1))
		f().bufData[b] = buf
		f().keepAlive = append(f().keepAlive, buf)
		*out = b
		f().events = append(f().events, fmt.Sprintf("CreateBuffer(%d)", desc.ByteWidth))
		return 0
	})
	fake11DeviceVtbl.CreateTexture2D = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_TEXTURE2D_DESC, initData *_D3D11_SUBRESOURCE_DATA, out **_ID3D11Texture2D) uintptr {
		tex := &_ID3D11Texture2D{vtbl: &fake11Texture2DVtbl}
		f().keepAlive = append(f().keepAlive, tex)
		if desc != nil {
			f().createdTexDescs = append(f().createdTexDescs, *desc)
			f().texDims[tex] = image.Pt(int(desc.Width), int(desc.Height))
			if desc.Usage == _D3D11_USAGE_STAGING {
				data := make([]byte, int(desc.Width)*int(desc.Height)*4)
				f().texData[tex] = data
				f().keepAlive = append(f().keepAlive, data)
			}
		}
		*out = tex
		f().events = append(f().events, fmt.Sprintf("CreateTexture2D(%dx%d)", desc.Width, desc.Height))
		return 0
	})
	fake11DeviceVtbl.CreateRenderTargetView = syscall.NewCallback(func(this *_ID3D11Device, res unsafe.Pointer, desc *_D3D11_RENDER_TARGET_VIEW_DESC, out **_ID3D11RenderTargetView) uintptr {
		rtv := &_ID3D11RenderTargetView{vtbl: &fake11RTVVtbl}
		f().keepAlive = append(f().keepAlive, rtv)
		*out = rtv
		return 0
	})
	fake11DeviceVtbl.CreateShaderResourceView = syscall.NewCallback(func(this *_ID3D11Device, res unsafe.Pointer, desc *_D3D11_SHADER_RESOURCE_VIEW_DESC, out **_ID3D11ShaderResourceView) uintptr {
		srv := &_ID3D11ShaderResourceView{vtbl: &fake11SRVVtbl}
		f().keepAlive = append(f().keepAlive, srv)
		*out = srv
		return 0
	})
	fake11DeviceVtbl.CreateBlendState = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_BLEND_DESC, out **_ID3D11BlendState) uintptr {
		bs := &_ID3D11BlendState{vtbl: &fake11BlendVtbl}
		f().keepAlive = append(f().keepAlive, bs)
		*out = bs
		return 0
	})
	fake11DeviceVtbl.CreateRasterizerState = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_RASTERIZER_DESC, out **_ID3D11RasterizerState) uintptr {
		rs := &_ID3D11RasterizerState{vtbl: &fake11RastVtbl}
		f().keepAlive = append(f().keepAlive, rs)
		*out = rs
		return 0
	})
	fake11DeviceVtbl.CreateDepthStencilState = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_DEPTH_STENCIL_DESC, out **_ID3D11DepthStencilState) uintptr {
		dss := &_ID3D11DepthStencilState{vtbl: &fake11DSVStateVtbl}
		f().keepAlive = append(f().keepAlive, dss)
		*out = dss
		return 0
	})
	fake11DeviceVtbl.CreatePixelShader = syscall.NewCallback(func(this *_ID3D11Device, bytecode unsafe.Pointer, length uintptr, linkage *_ID3D11ClassLinkage, out **_ID3D11PixelShader) uintptr {
		ps := &_ID3D11PixelShader{vtbl: &fake11PSVtbl}
		f().keepAlive = append(f().keepAlive, ps)
		*out = ps
		return 0
	})

	fake11ContextVtbl.Release = syscall.NewCallback(func(this *_ID3D11DeviceContext) uintptr {
		f().events = append(f().events, "context.Release")
		return 0
	})
	fake11ContextVtbl.End = syscall.NewCallback(func(this *_ID3D11DeviceContext, pAsync unsafe.Pointer) uintptr {
		f().events = append(f().events, "End")
		return 0
	})
	fake11ContextVtbl.GetData = syscall.NewCallback(func(this *_ID3D11DeviceContext, pAsync unsafe.Pointer, pData *uint32, dataSize, flags uintptr) uintptr {
		f().getDataCalls++
		f().events = append(f().events, "GetData")
		if f().getDataHR == 0 && pData != nil {
			*pData = f().getDataDone
		}
		return f().getDataHR
	})
	fake11ContextVtbl.Flush = syscall.NewCallback(func(this *_ID3D11DeviceContext) uintptr {
		f().events = append(f().events, "Flush")
		return 0
	})
	fake11ContextVtbl.ClearState = syscall.NewCallback(func(this *_ID3D11DeviceContext) uintptr {
		f().events = append(f().events, "ClearState")
		return 0
	})
	fake11ContextVtbl.IASetPrimitiveTopology = syscall.NewCallback(func(this *_ID3D11DeviceContext, topology uintptr) uintptr {
		f().events = append(f().events, fmt.Sprintf("IASetPrimitiveTopology(%d)", topology))
		return 0
	})
	fake11ContextVtbl.IASetVertexBuffers = syscall.NewCallback(func(this *_ID3D11DeviceContext, startSlot, numBuffers uintptr, ppBuffers **_ID3D11Buffer, pStrides, pOffsets *uint32) uintptr {
		if numBuffers > 0 && ppBuffers != nil && pStrides != nil && pOffsets != nil {
			f().iaVBBinds = append(f().iaVBBinds, iaVBSetCall{
				startSlot: uint32(startSlot),
				buffer:    *ppBuffers,
				stride:    *pStrides,
				offset:    *pOffsets,
			})
		}
		f().events = append(f().events, "IASetVertexBuffers")
		return 0
	})
	fake11ContextVtbl.IASetIndexBuffer = syscall.NewCallback(func(this *_ID3D11DeviceContext, pIndexBuffer *_ID3D11Buffer, format, offset uintptr) uintptr {
		f().iaIBBinds = append(f().iaIBBinds, pIndexBuffer)
		f().events = append(f().events, "IASetIndexBuffer")
		return 0
	})
	fake11ContextVtbl.IASetInputLayout = syscall.NewCallback(func(this *_ID3D11DeviceContext, layout *_ID3D11InputLayout) uintptr {
		f().ilBinds = append(f().ilBinds, layout)
		return 0
	})
	fake11ContextVtbl.VSSetShader = syscall.NewCallback(func(this *_ID3D11DeviceContext, vs *_ID3D11VertexShader, ppClassInstances **_ID3D11ClassInstance, numClassInstances uintptr) uintptr {
		f().vsBinds = append(f().vsBinds, vs)
		return 0
	})
	fake11ContextVtbl.PSSetShader = syscall.NewCallback(func(this *_ID3D11DeviceContext, ps *_ID3D11PixelShader, ppClassInstances **_ID3D11ClassInstance, numClassInstances uintptr) uintptr {
		return 0
	})
	fake11ContextVtbl.VSSetConstantBuffers = syscall.NewCallback(func(this *_ID3D11DeviceContext, startSlot, numBuffers uintptr, ppBuffers **_ID3D11Buffer) uintptr {
		var bufs []*_ID3D11Buffer
		if numBuffers > 0 && ppBuffers != nil {
			bufs = slices.Clone(unsafe.Slice(ppBuffers, int(numBuffers)))
		}
		f().cbBinds = append(f().cbBinds, cbBindCall{
			stage:     "VS",
			startSlot: uint32(startSlot),
			buffers:   bufs,
		})
		return 0
	})
	fake11ContextVtbl.PSSetConstantBuffers = syscall.NewCallback(func(this *_ID3D11DeviceContext, startSlot, numBuffers uintptr, ppBuffers **_ID3D11Buffer) uintptr {
		var bufs []*_ID3D11Buffer
		if numBuffers > 0 && ppBuffers != nil {
			bufs = slices.Clone(unsafe.Slice(ppBuffers, int(numBuffers)))
		}
		f().cbBinds = append(f().cbBinds, cbBindCall{
			stage:     "PS",
			startSlot: uint32(startSlot),
			buffers:   bufs,
		})
		return 0
	})
	fake11ContextVtbl.PSSetShaderResources = syscall.NewCallback(func(this *_ID3D11DeviceContext, startSlot, numViews uintptr, ppViews **_ID3D11ShaderResourceView) uintptr {
		return 0
	})
	fake11ContextVtbl.RSSetViewports = syscall.NewCallback(func(this *_ID3D11DeviceContext, numViewports uintptr, pViewports *_D3D11_VIEWPORT) uintptr {
		return 0
	})
	fake11ContextVtbl.RSSetScissorRects = syscall.NewCallback(func(this *_ID3D11DeviceContext, numRects uintptr, pRects *_D3D11_RECT) uintptr {
		if numRects > 0 && pRects != nil {
			f().scissorRects = append(f().scissorRects, *pRects)
		}
		return 0
	})
	fake11ContextVtbl.RSSetState = syscall.NewCallback(func(this *_ID3D11DeviceContext, state *_ID3D11RasterizerState) uintptr {
		return 0
	})
	fake11ContextVtbl.OMSetBlendState = syscall.NewCallback(func(this *_ID3D11DeviceContext, state *_ID3D11BlendState, factor *float32, sampleMask uintptr) uintptr {
		return 0
	})
	fake11ContextVtbl.OMSetDepthStencilState = syscall.NewCallback(func(this *_ID3D11DeviceContext, state *_ID3D11DepthStencilState, stencilRef uintptr) uintptr {
		return 0
	})
	fake11ContextVtbl.Map = syscall.NewCallback(func(this *_ID3D11DeviceContext, res unsafe.Pointer, subresource, mapType, mapFlags uintptr, pMapped *_D3D11_MAPPED_SUBRESOURCE) uintptr {
		if data, ok := f().bufData[(*_ID3D11Buffer)(res)]; ok {
			pMapped.pData = unsafe.Pointer(&data[0])
			pMapped.RowPitch = uint32(len(data))
			pMapped.DepthPitch = uint32(len(data))
			return 0
		}
		if data, ok := f().texData[(*_ID3D11Texture2D)(res)]; ok {
			dim := f().texDims[(*_ID3D11Texture2D)(res)]
			pMapped.pData = unsafe.Pointer(&data[0])
			pMapped.RowPitch = uint32(dim.X * 4)
			pMapped.DepthPitch = uint32(len(data))
			return 0
		}
		return fakeE_FAIL
	})
	fake11ContextVtbl.Unmap = syscall.NewCallback(func(this *_ID3D11DeviceContext, res unsafe.Pointer, subresource uintptr) uintptr {
		return 0
	})
	fake11ContextVtbl.DrawIndexed = syscall.NewCallback(func(this *_ID3D11DeviceContext, indexCount, startIndexLocation, baseVertexLocation uintptr) uintptr {
		f().drawIndexedCalls = append(f().drawIndexedCalls, drawIndexedCall{
			indexCount:         uint32(indexCount),
			startIndexLocation: uint32(startIndexLocation),
			baseVertexLocation: int32(baseVertexLocation),
		})
		return 0
	})
	fake11ContextVtbl.DrawInstanced = syscall.NewCallback(func(this *_ID3D11DeviceContext, vertexCountPerInstance, instanceCount, startVertexLocation, startInstanceLocation uintptr) uintptr {
		f().drawInstancedCalls = append(f().drawInstancedCalls, drawInstancedCall{
			vertexCountPerInstance: uint32(vertexCountPerInstance),
			instanceCount:          uint32(instanceCount),
			startVertexLocation:    uint32(startVertexLocation),
			startInstanceLocation:  uint32(startInstanceLocation),
		})
		return 0
	})
	fake11ContextVtbl.CopySubresourceRegion = syscall.NewCallback(func(this *_ID3D11DeviceContext, dstRes unsafe.Pointer, dstSub, dstX, dstY, dstZ uintptr, srcRes unsafe.Pointer, srcSub uintptr, srcBox *_D3D11_BOX) uintptr {
		dstTex := (*_ID3D11Texture2D)(dstRes)
		srcTex := (*_ID3D11Texture2D)(srcRes)
		dstData, okDst := f().texData[dstTex]
		srcData, okSrc := f().texData[srcTex]
		if !okDst || !okSrc || srcBox == nil {
			return 0
		}
		dstStride := f().texDims[dstTex].X * 4
		srcStride := f().texDims[srcTex].X * 4
		w := int(srcBox.right - srcBox.left)
		h := int(srcBox.bottom - srcBox.top)
		for row := range h {
			srcOff := (int(srcBox.top)+row)*srcStride + int(srcBox.left)*4
			dstOff := (int(dstY)+row)*dstStride + int(dstX)*4
			copy(dstData[dstOff:dstOff+w*4], srcData[srcOff:srcOff+w*4])
		}
		return 0
	})
	fake11ContextVtbl.OMSetRenderTargets = syscall.NewCallback(func(this *_ID3D11DeviceContext, numViews uintptr, ppRTV **_ID3D11RenderTargetView, dsv *_ID3D11DepthStencilView) uintptr {
		tag := "OMSetRenderTargets"
		if numViews == 0 || (numViews == 1 && ppRTV != nil && *ppRTV == nil && dsv == nil) {
			tag = "OMSetRenderTargets(nil)"
		}
		f().events = append(f().events, tag)
		return 0
	})

	fake11QueryVtbl.Release = syscall.NewCallback(func(this *_ID3D11Query) uintptr {
		f().events = append(f().events, "query.Release")
		return 0
	})
	fake11BufferVtbl.Release = syscall.NewCallback(func(this *_ID3D11Buffer) uintptr {
		name := f().bufferNames[this]
		if name == "" {
			name = "buffer"
		}
		f().events = append(f().events, name+".Release")
		return 0
	})
	fake11Texture2DVtbl.Release = syscall.NewCallback(func(this *_ID3D11Texture2D) uintptr {
		f().releasedTextures = append(f().releasedTextures, this)
		name := f().texNames[this]
		if name == "" {
			name = "texture"
		}
		f().events = append(f().events, name+".Release")
		return 0
	})
	fake11RTVVtbl.Release = syscall.NewCallback(func(this *_ID3D11RenderTargetView) uintptr {
		f().events = append(f().events, "rtv.Release")
		return 0
	})
	fake11SRVVtbl.Release = syscall.NewCallback(func(this *_ID3D11ShaderResourceView) uintptr {
		return 0
	})
	fake11VSVtbl.Release = syscall.NewCallback(func(this *_ID3D11VertexShader) uintptr {
		f().releasedVS++
		return 0
	})
	fake11ILVtbl.Release = syscall.NewCallback(func(this *_ID3D11InputLayout) uintptr {
		f().releasedIL++
		return 0
	})
	fake11PSVtbl.Release = syscall.NewCallback(func(this *_ID3D11PixelShader) uintptr {
		return 0
	})
	fake11BlendVtbl.Release = syscall.NewCallback(func(this *_ID3D11BlendState) uintptr {
		return 0
	})
	fake11RastVtbl.Release = syscall.NewCallback(func(this *_ID3D11RasterizerState) uintptr {
		return 0
	})
	fake11DSVStateVtbl.Release = syscall.NewCallback(func(this *_ID3D11DepthStencilState) uintptr {
		return 0
	})

	fake11SwapVtbl.Release = syscall.NewCallback(func(this *_IDXGISwapChain) uintptr {
		f().events = append(f().events, "swapChain.Release")
		return 0
	})
	fake11SwapVtbl.ResizeBuffers = syscall.NewCallback(func(this *_IDXGISwapChain, count, width, height, format, flags uintptr) uintptr {
		f().events = append(f().events, "ResizeBuffers")
		return f().resizeHR
	})
	fake11SwapVtbl.GetBuffer = syscall.NewCallback(func(this *_IDXGISwapChain, buffer uintptr, riid *windows.GUID, ppSurface *unsafe.Pointer) uintptr {
		tex := &_ID3D11Texture2D{vtbl: &fake11Texture2DVtbl}
		f().keepAlive = append(f().keepAlive, tex)
		*ppSurface = unsafe.Pointer(tex)
		f().events = append(f().events, "GetBuffer")
		return 0
	})
	fake11SwapVtbl.Present = syscall.NewCallback(func(this *_IDXGISwapChain, syncInterval, flags uintptr) uintptr {
		f().presents[this]++
		f().events = append(f().events, "Present")
		return 0
	})
}

func newFakeGraphics11(t *testing.T) (*graphics11, *fakeD3D11) {
	t.Helper()
	fake11VtblsOnce.Do(initFake11Vtbls)
	ensureFakeCOMStack()

	fake := &fakeD3D11{
		getDataDone: 1,
		presents:    map[*_IDXGISwapChain]int{},
		bufferNames: map[*_ID3D11Buffer]string{},
		bufData:     map[*_ID3D11Buffer][]byte{},
		texNames:    map[*_ID3D11Texture2D]string{},
		texDims:     map[*_ID3D11Texture2D]image.Point{},
		texData:     map[*_ID3D11Texture2D][]byte{},
	}
	theFakeD3D11 = fake
	t.Cleanup(func() { theFakeD3D11 = nil })

	g := &graphics11{
		graphicsInfra: &graphicsInfra{graphicsInfraResources: &graphicsInfraResources{}},
		device:        &_ID3D11Device{vtbl: &fake11DeviceVtbl},
		deviceContext: &_ID3D11DeviceContext{vtbl: &fake11ContextVtbl},
	}
	return g, fake
}

func (f *fakeD3D11) newVertexStage() *vertexStage11 {
	vs := &_ID3D11VertexShader{vtbl: &fake11VSVtbl}
	il := &_ID3D11InputLayout{vtbl: &fake11ILVtbl}
	f.keepAlive = append(f.keepAlive, vs, il)
	return &vertexStage11{vertexShader: vs, inputLayout: il}
}

func (f *fakeD3D11) newPixelShader() *_ID3D11PixelShader {
	ps := &_ID3D11PixelShader{vtbl: &fake11PSVtbl}
	f.keepAlive = append(f.keepAlive, ps)
	return ps
}

func (f *fakeD3D11) newMappedBuffer(name string, size int) *_ID3D11Buffer {
	b := f.newBuffer(name)
	data := make([]byte, max(size, 1))
	f.bufData[b] = data
	f.keepAlive = append(f.keepAlive, data)
	return b
}

func (f *fakeD3D11) newTextureNamed(name string) *_ID3D11Texture2D {
	tex := f.newTexture()
	f.texNames[tex] = name
	return tex
}

func (f *fakeD3D11) newTextureWithPixels(w, h int, pixels []byte) *_ID3D11Texture2D {
	tex := f.newTexture()
	f.texDims[tex] = image.Pt(w, h)
	f.texData[tex] = pixels
	f.keepAlive = append(f.keepAlive, pixels)
	return tex
}

func (f *fakeD3D11) newSwapChain(infra *graphicsInfra, w, h int) *swapChain {
	sc := &_IDXGISwapChain{vtbl: &fake11SwapVtbl}
	f.keepAlive = append(f.keepAlive, sc)
	return &swapChain{
		infra:        infra,
		swapChain:    sc,
		bufferCount:  frameCount,
		bufferWidth:  w,
		bufferHeight: h,
	}
}

func (f *fakeD3D11) newBuffer(name string) *_ID3D11Buffer {
	b := &_ID3D11Buffer{vtbl: &fake11BufferVtbl}
	f.bufferNames[b] = name
	f.keepAlive = append(f.keepAlive, b)
	return b
}

func (f *fakeD3D11) newTexture() *_ID3D11Texture2D {
	tex := &_ID3D11Texture2D{vtbl: &fake11Texture2DVtbl}
	f.keepAlive = append(f.keepAlive, tex)
	return tex
}

func (f *fakeD3D11) newRTV() *_ID3D11RenderTargetView {
	rtv := &_ID3D11RenderTargetView{vtbl: &fake11RTVVtbl}
	f.keepAlive = append(f.keepAlive, rtv)
	return rtv
}

func (f *fakeD3D11) takeEvents() []string {
	e := f.events
	f.events = nil
	return e
}

// A Trim's shrink request must not resize a surface that the frame does not draw: the frame does
// not present it, so its window would show the discarded contents of the resized buffers. The
// fake COM objects are those of graphics12_windows_test.go.
func TestGraphics11ShrinkWaitsForDraw(t *testing.T) {
	fake := newFakeD3D12(t)
	// No device context: Begin and End must not need one to present what was drawn.
	g := &graphics11{graphicsInfra: &graphicsInfra{}}

	newSurface := func() *surface11 {
		s := &surface11{graphics: g, swapChain: newFakeSwapChain(g.graphicsInfra)}
		s.screenImage = &image11{graphics: g, width: 640, height: 480, screen: true, surface: s}
		g.surfaces = append(g.surfaces, s)
		return s
	}
	a := newSurface()
	b := newSurface()
	// Both screens have their back buffers; only b has a shrink pending.
	a.screenImage.texture = &_ID3D11Texture2D{}
	b.screenImage.texture = &_ID3D11Texture2D{}
	b.swapChain.shrinkRequested = true

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	// What DrawTriangles does for a draw to a's screen.
	if err := g.beginSurfaceDraw(a); err != nil {
		t.Fatalf("beginSurfaceDraw: %v", err)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End: %v", err)
	}

	if got := fake.resizes[swapChainKey(b.swapChain)]; got != 0 {
		t.Errorf("undrawn surface's swap chain resized %d times, want 0", got)
	}
	if !b.swapChain.shrinkRequested {
		t.Error("undrawn surface's pending shrink was consumed")
	}
	if got := fake.presents[swapChainKey(b.swapChain)]; got != 0 {
		t.Errorf("undrawn surface presented %d times, want 0", got)
	}
	if got := fake.presents[swapChainKey(a.swapChain)]; got != 1 {
		t.Errorf("drawn surface presented %d times, want 1", got)
	}
}

// B2: waitForGPUIdle must not hang when GetData returns S_OK with done == 0 or persistent S_FALSE
// after GPU device removal.
func TestGraphics11WaitForGPUIdleDeviceRemoved(t *testing.T) {
	t.Run("ready_done_nonzero", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		fake.getDataHR = 0 // S_OK
		fake.getDataDone = 1
		if err := g.waitForGPUIdle(); err != nil {
			t.Fatalf("waitForGPUIdle: %v", err)
		}
		if fake.reasonCalls != 0 {
			t.Errorf("GetDeviceRemovedReason called %d times, want 0", fake.reasonCalls)
		}
	})

	t.Run("ready_done_zero_without_removed_reason", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		fake.getDataHR = 0 // S_OK
		fake.getDataDone = 0
		fake.removedReasonHR = 0 // S_OK
		err := g.waitForGPUIdle()
		if err == nil {
			t.Fatal("waitForGPUIdle succeeded for done==0, want error")
		}
		if isDeviceLostErr(err) {
			t.Errorf("unexpected device-lost error when reason is S_OK: %v", err)
		}
		if fake.getDataCalls != 1 || fake.reasonCalls != 1 {
			t.Errorf("calls: GetData=%d GetDeviceRemovedReason=%d, want 1 and 1", fake.getDataCalls, fake.reasonCalls)
		}
	})

	t.Run("ready_done_zero_with_device_removed", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		fake.getDataHR = 0 // S_OK
		fake.getDataDone = 0
		fake.removedReasonHR = uintptr(_DXGI_ERROR_DEVICE_REMOVED)
		err := g.waitForGPUIdle()
		if !errors.Is(err, _DXGI_ERROR_DEVICE_REMOVED) || !isDeviceLostErr(err) {
			t.Fatalf("waitForGPUIdle returned %v, want DXGI_ERROR_DEVICE_REMOVED", err)
		}
		if fake.getDataCalls != 1 || fake.reasonCalls != 1 {
			t.Errorf("calls: GetData=%d GetDeviceRemovedReason=%d, want 1 and 1", fake.getDataCalls, fake.reasonCalls)
		}
	})

	t.Run("persistent_s_false_with_device_removed", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		fake.getDataHR = 1 // S_FALSE
		fake.removedReasonHR = uintptr(_DXGI_ERROR_DEVICE_REMOVED)
		err := g.waitForGPUIdle()
		if !errors.Is(err, _DXGI_ERROR_DEVICE_REMOVED) || !isDeviceLostErr(err) {
			t.Fatalf("waitForGPUIdle returned %v, want DXGI_ERROR_DEVICE_REMOVED", err)
		}
		// Spins 0..7 yield via Gosched; spin 8 checks GetDeviceRemovedReason before sleeping.
		if fake.getDataCalls != 9 {
			t.Errorf("GetData called %d times, want 9", fake.getDataCalls)
		}
		if fake.reasonCalls != 1 {
			t.Errorf("GetDeviceRemovedReason called %d times, want 1", fake.reasonCalls)
		}
	})
}

// B3: Both beginSurfaceDraw and newScreenImage must unbind RTVs and Flush the immediate context
// before calling ResizeBuffers so D3D11 releases deferred back-buffer references.
func TestGraphics11ResizeFlushesBeforeResizeBuffers(t *testing.T) {
	t.Run("beginSurfaceDraw", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		s := &surface11{
			graphics:  g,
			swapChain: fake.newSwapChain(g.graphicsInfra, 1024, 1024),
		}
		s.swapChain.shrinkRequested = true
		s.screenImage = &image11{
			graphics:         g,
			width:            640,
			height:           480,
			screen:           true,
			surface:          s,
			texture:          fake.newTexture(),
			renderTargetView: fake.newRTV(),
		}
		g.surfaces = append(g.surfaces, s)
		g.state.bound = true

		if err := g.beginSurfaceDraw(s); err != nil {
			t.Fatalf("beginSurfaceDraw: %v", err)
		}
		want := []string{
			"texture.Release",
			"rtv.Release",
			"OMSetRenderTargets(nil)",
			"Flush",
			"ResizeBuffers",
			"GetBuffer",
		}
		if got := fake.takeEvents(); !slices.Equal(got, want) {
			t.Errorf("beginSurfaceDraw events = %v, want %v", got, want)
		}
		if g.state.bound {
			t.Error("draw state was not reset before ResizeBuffers")
		}
	})

	t.Run("newScreenImage", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		s := &surface11{
			graphics:  g,
			swapChain: fake.newSwapChain(g.graphicsInfra, 640, 480),
		}
		s.screenImage = &image11{
			graphics:         g,
			width:            640,
			height:           480,
			screen:           true,
			surface:          s,
			texture:          fake.newTexture(),
			renderTargetView: fake.newRTV(),
		}
		g.surfaces = append(g.surfaces, s)
		g.state.bound = true

		if _, err := g.newScreenImage(s, 800, 600); err != nil {
			t.Fatalf("newScreenImage: %v", err)
		}
		want := []string{
			"texture.Release",
			"rtv.Release",
			"OMSetRenderTargets(nil)",
			"Flush",
			"ResizeBuffers",
			"GetBuffer",
		}
		if got := fake.takeEvents(); !slices.Equal(got, want) {
			t.Errorf("newScreenImage events = %v, want %v", got, want)
		}
		if g.state.bound {
			t.Error("draw state was not reset before ResizeBuffers")
		}
	})
}

// B4: SupportsDirectComposition returns the cached capability without probing COM objects, so it is
// safe after Close() and under concurrent access.
func TestGraphics11SupportsDirectCompositionCached(t *testing.T) {
	for _, want := range []bool{false, true} {
		g, _ := newFakeGraphics11(t)
		g.supportsDirectComposition = want

		if got := g.SupportsDirectComposition(); got != want {
			t.Fatalf("before Close: SupportsDirectComposition() = %v, want %v", got, want)
		}
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if g.device != nil || g.graphicsInfra != nil {
			t.Fatal("Close did not clear device and graphicsInfra")
		}
		if got := g.SupportsDirectComposition(); got != want {
			t.Fatalf("after Close: SupportsDirectComposition() = %v, want %v", got, want)
		}

		// Concurrent reads must be race-free.
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 64 {
					if got := g.SupportsDirectComposition(); got != want {
						t.Errorf("concurrent SupportsDirectComposition() = %v, want %v", got, want)
					}
				}
			}()
		}
		wg.Wait()
	}
}

// B5: newScreenImage clears s.drawn (whether resize fails or succeeds without a draw), and End
// skips any surface whose screenImage or texture is nil even if drawn is set.
func TestGraphics11NewScreenImageClearsDrawnAndEndGuardsNil(t *testing.T) {
	t.Run("newScreenImage_clears_drawn_on_resize_failure", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		fake.resizeHR = fakeE_OUTOFMEMORY
		s := &surface11{
			graphics:  g,
			swapChain: fake.newSwapChain(g.graphicsInfra, 640, 480),
			drawn:     true,
		}
		s.screenImage = &image11{
			graphics: g,
			width:    640,
			height:   480,
			screen:   true,
			surface:  s,
			texture:  fake.newTexture(),
		}
		g.surfaces = append(g.surfaces, s)

		if _, err := g.newScreenImage(s, 800, 600); err == nil {
			t.Fatal("newScreenImage succeeded, want injected ResizeBuffers failure")
		}
		if s.drawn {
			t.Error("s.drawn remained true after failed newScreenImage")
		}
		if s.screenImage != nil {
			t.Error("s.screenImage remained non-nil after failed newScreenImage")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("End: %v", err)
		}
		if got := fake.presents[s.swapChain.swapChain]; got != 0 {
			t.Errorf("surface presented %d times after failed resize, want 0", got)
		}
	})

	t.Run("newScreenImage_clears_drawn_without_draw", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		s := &surface11{
			graphics:  g,
			swapChain: fake.newSwapChain(g.graphicsInfra, 640, 480),
			drawn:     true,
		}
		s.screenImage = &image11{
			graphics: g,
			width:    640,
			height:   480,
			screen:   true,
			surface:  s,
			texture:  fake.newTexture(),
		}
		g.surfaces = append(g.surfaces, s)

		if _, err := g.newScreenImage(s, 800, 600); err != nil {
			t.Fatalf("newScreenImage: %v", err)
		}
		if s.drawn {
			t.Error("s.drawn remained true after newScreenImage without draw")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("End: %v", err)
		}
		if got := fake.presents[s.swapChain.swapChain]; got != 0 {
			t.Errorf("undrawn resized surface presented %d times, want 0", got)
		}
	})

	t.Run("end_guards_nil_screenImage_and_texture", func(t *testing.T) {
		g, fake := newFakeGraphics11(t)
		sNilImg := &surface11{
			graphics:  g,
			swapChain: fake.newSwapChain(g.graphicsInfra, 640, 480),
			drawn:     true,
		}
		sNilTex := &surface11{
			graphics:  g,
			swapChain: fake.newSwapChain(g.graphicsInfra, 640, 480),
			drawn:     true,
		}
		sNilTex.screenImage = &image11{
			graphics: g,
			width:    640,
			height:   480,
			screen:   true,
			surface:  sNilTex,
			texture:  nil,
		}
		sValid := &surface11{
			graphics:  g,
			swapChain: fake.newSwapChain(g.graphicsInfra, 640, 480),
			drawn:     true,
		}
		sValid.screenImage = &image11{
			graphics: g,
			width:    640,
			height:   480,
			screen:   true,
			surface:  sValid,
			texture:  fake.newTexture(),
		}
		g.surfaces = append(g.surfaces, sNilImg, sNilTex, sValid)

		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("End: %v", err)
		}
		if got := fake.presents[sNilImg.swapChain.swapChain]; got != 0 {
			t.Errorf("surface with nil screenImage presented %d times, want 0", got)
		}
		if got := fake.presents[sNilTex.swapChain.swapChain]; got != 0 {
			t.Errorf("surface with nil texture presented %d times, want 0", got)
		}
		if got := fake.presents[sValid.swapChain.swapChain]; got != 1 {
			t.Errorf("valid drawn surface presented %d times, want 1", got)
		}
	})
}

// B7: Trim must ClearState, restore TRIANGLELIST topology, release dynamic buffers and staging
// texture, and Flush.
func TestGraphics11TrimClearsStateReleasesBuffersAndFlushes(t *testing.T) {
	g, fake := newFakeGraphics11(t)
	g.vertexBuffer = fake.newBuffer("vb")
	g.vertexBufferSizeInBytes = 1024
	g.indexBuffer = fake.newBuffer("ib")
	g.indexBufferSizeInBytes = 512
	g.quadInstanceBuffer = fake.newBuffer("qib")
	g.quadInstanceBufferSizeInBytes = 256
	g.stagingTexture = fake.newTextureNamed("staging")
	g.stagingW = 64
	g.stagingH = 64
	g.state.bound = true

	if err := g.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}

	want := []string{
		"CreateQuery",
		"End",
		"Flush",
		"GetData",
		"query.Release",
		"ClearState",
		fmt.Sprintf("IASetPrimitiveTopology(%d)", _D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST),
		"vb.Release",
		"ib.Release",
		"qib.Release",
		"staging.Release",
		"Flush",
	}
	if got := fake.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("Trim events = %v, want %v", got, want)
	}
	if g.vertexBuffer != nil || g.vertexBufferSizeInBytes != 0 {
		t.Errorf("vertexBuffer not cleared: ptr=%v size=%d", g.vertexBuffer, g.vertexBufferSizeInBytes)
	}
	if g.indexBuffer != nil || g.indexBufferSizeInBytes != 0 {
		t.Errorf("indexBuffer not cleared: ptr=%v size=%d", g.indexBuffer, g.indexBufferSizeInBytes)
	}
	if g.quadInstanceBuffer != nil || g.quadInstanceBufferSizeInBytes != 0 {
		t.Errorf("quadInstanceBuffer not cleared: ptr=%v size=%d", g.quadInstanceBuffer, g.quadInstanceBufferSizeInBytes)
	}
	if g.stagingTexture != nil || g.stagingW != 0 || g.stagingH != 0 {
		t.Errorf("stagingTexture not cleared: ptr=%v size=%dx%d", g.stagingTexture, g.stagingW, g.stagingH)
	}
	if g.state.bound {
		t.Error("draw state was not reset by Trim")
	}

	// Close also calls ClearState before Flush.
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closeEvents := fake.takeEvents()
	clearIdx := slices.Index(closeEvents, "ClearState")
	flushIdx := slices.Index(closeEvents, "Flush")
	if clearIdx < 0 || flushIdx < 0 || clearIdx >= flushIdx {
		t.Errorf("Close events = %v, want ClearState before Flush", closeEvents)
	}
}

// O3: Capabilities advertises SupportsInstancedQuads and quadInputElementDescsForDX11 matches
// graphics.QuadInstance (3 float4 per-instance attributes at LOC0..LOC2, step rate 1, 48B total).
func TestGraphics11CapabilitiesAndQuadInputLayout(t *testing.T) {
	var g graphics11
	if !g.Capabilities().SupportsInstancedQuads {
		t.Fatal("Capabilities().SupportsInstancedQuads = false, want true")
	}
	if len(quadInputElementDescsForDX11) != 3 {
		t.Fatalf("len(quadInputElementDescsForDX11) = %d, want 3", len(quadInputElementDescsForDX11))
	}
	totalBytes := 0
	for i, d := range quadInputElementDescsForDX11 {
		if d.SemanticName != vertexAttributeSemanticName {
			t.Errorf("elem %d SemanticName mismatch", i)
		}
		if d.SemanticIndex != uint32(i) {
			t.Errorf("elem %d SemanticIndex = %d, want %d", i, d.SemanticIndex, i)
		}
		if d.Format != _DXGI_FORMAT_R32G32B32A32_FLOAT {
			t.Errorf("elem %d Format = %d, want R32G32B32A32_FLOAT", i, d.Format)
		}
		if d.InputSlot != 0 {
			t.Errorf("elem %d InputSlot = %d, want 0", i, d.InputSlot)
		}
		if d.AlignedByteOffset != _D3D11_APPEND_ALIGNED_ELEMENT {
			t.Errorf("elem %d AlignedByteOffset = %#x, want APPEND_ALIGNED_ELEMENT", i, d.AlignedByteOffset)
		}
		if d.InputSlotClass != _D3D11_INPUT_PER_INSTANCE_DATA {
			t.Errorf("elem %d InputSlotClass = %d, want PER_INSTANCE_DATA", i, d.InputSlotClass)
		}
		if d.InstanceDataStepRate != 1 {
			t.Errorf("elem %d InstanceDataStepRate = %d, want 1", i, d.InstanceDataStepRate)
		}
		totalBytes += 16
	}
	if totalBytes != graphics.QuadInstanceBytes {
		t.Errorf("total per-instance bytes = %d, want %d", totalBytes, graphics.QuadInstanceBytes)
	}
}

// O3: SetQuadInstances and DrawQuads upload instances, issue DrawInstanced(6, count, 0, offset)
// with scissor updates, switch IA buffers cleanly against DrawTriangles, reject 3D shaders, and
// release quad resources on Close.
func TestGraphics11SetQuadInstancesAndDrawQuads(t *testing.T) {
	g, fake := newFakeGraphics11(t)
	g.internalConstantBuffer = fake.newMappedBuffer("internalCB", internalConstantBufferSize)
	triVS := fake.newVertexStage()
	quadVS := fake.newVertexStage()
	g.quadVertexStages = map[int]*vertexStage11{1: quadVS}

	dst := &image11{
		graphics:         g,
		width:            128,
		height:           128,
		texture:          fake.newTexture(),
		renderTargetView: fake.newRTV(),
	}
	sh2D := &shader11{
		graphics:     g,
		textureCount: 1,
		vertexStage:  triVS,
		pixelShader:  fake.newPixelShader(),
	}
	sh3D := &shader11{
		graphics:     g,
		textureCount: 1,
		is3D:         true,
		vertexStage:  triVS,
		pixelShader:  fake.newPixelShader(),
	}
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)
	ver := graphicsdriver.UniformVersions{Internal: 1}
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image

	// 3D shaders are rejected immediately.
	if err := g.DrawQuads(dst, noSrcs, sh3D, nil, 0, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
		t.Fatal("DrawQuads accepted a 3D shader, want error")
	}

	// Empty SetQuadInstances is a no-op; DrawQuads with no positive QuadCount is a no-op even
	// without a quadInstanceBuffer; positive QuadCount without buffer returns an error.
	if err := g.SetQuadInstances(nil); err != nil {
		t.Fatalf("SetQuadInstances(nil): %v", err)
	}
	if g.quadInstanceBuffer != nil {
		t.Fatal("SetQuadInstances(nil) created a buffer")
	}
	if err := g.DrawQuads(dst, noSrcs, sh2D, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: 0}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
		t.Fatalf("DrawQuads(zero count): %v", err)
	}
	if err := g.DrawQuads(dst, noSrcs, sh2D, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
		t.Fatal("DrawQuads without quadInstanceBuffer succeeded, want error")
	}

	// Upload quad instances and verify mapped contents.
	quads := []graphics.QuadInstance{
		{DstX0: 1, DstY0: 2, DstX1: 11, DstY1: 12, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10, ColorR: 1, ColorG: 0.5, ColorB: 0.25, ColorA: 1},
		{DstX0: 20, DstY0: 30, DstX1: 40, DstY1: 50, SrcX0: 1, SrcY0: 2, SrcX1: 3, SrcY1: 4, ColorR: 0.2, ColorG: 0.4, ColorB: 0.6, ColorA: 0.8},
		{DstX0: 5, DstY0: 6, DstX1: 7, DstY1: 8, SrcX0: 9, SrcY0: 10, SrcX1: 11, SrcY1: 12, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
	}
	if err := g.SetQuadInstances(quads); err != nil {
		t.Fatalf("SetQuadInstances: %v", err)
	}
	if g.quadInstanceBuffer == nil || g.quadInstanceBufferSizeInBytes < graphicsdriver.MinVertexBufferBytes {
		t.Fatalf("quadInstanceBuffer = %v size = %d, want >= %d", g.quadInstanceBuffer, g.quadInstanceBufferSizeInBytes, graphicsdriver.MinVertexBufferBytes)
	}
	raw := fake.bufData[g.quadInstanceBuffer]
	gotQuads := unsafe.Slice((*graphics.QuadInstance)(unsafe.Pointer(&raw[0])), len(quads))
	if !slices.Equal(gotQuads, quads) {
		t.Errorf("uploaded quads = %+v, want %+v", gotQuads, quads)
	}

	// Also upload vertices/indices to verify IA switching between DrawTriangles and DrawQuads.
	verts := make([]float32, 3*graphics.VertexFloatCount)
	idxs := []uint32{0, 1, 2}
	if err := g.SetVertices(verts, idxs); err != nil {
		t.Fatalf("SetVertices: %v", err)
	}

	// 1) DrawTriangles binds vertexBuffer, indexBuffer, and triangle vertex stage.
	if err := g.DrawTriangles(dst, noSrcs, sh2D, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 32, 32), IndexCount: 3}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, ver); err != nil {
		t.Fatalf("DrawTriangles(1): %v", err)
	}
	if len(fake.iaVBBinds) != 1 || fake.iaVBBinds[0].buffer != g.vertexBuffer || fake.iaVBBinds[0].stride != graphics.VertexFloatCount*4 {
		t.Fatalf("after DrawTriangles(1): iaVBBinds = %+v", fake.iaVBBinds)
	}
	if len(fake.iaIBBinds) != 1 || fake.iaIBBinds[0] != g.indexBuffer {
		t.Fatalf("after DrawTriangles(1): iaIBBinds = %+v", fake.iaIBBinds)
	}
	if !slices.Equal(fake.vsBinds, []*_ID3D11VertexShader{triVS.vertexShader}) || !slices.Equal(fake.ilBinds, []*_ID3D11InputLayout{triVS.inputLayout}) {
		t.Fatalf("after DrawTriangles(1): vs/il binds mismatch")
	}

	// 2) DrawQuads switches slot 0 to quadInstanceBuffer and quad vertex stage, leaves indexBuffer
	// untouched, skips QuadCount <= 0, updates scissor only when changed, and issues DrawInstanced(6, count, 0, off).
	fake.scissorRects = nil
	regions := []graphicsdriver.QuadDstRegion{
		{Region: image.Rect(0, 0, 32, 32), QuadCount: 1}, // same scissor as DrawTriangles
		{Region: image.Rect(4, 4, 20, 20), QuadCount: 0}, // skipped
		{Region: image.Rect(8, 8, 64, 64), QuadCount: 2}, // new scissor
	}
	if err := g.DrawQuads(dst, noSrcs, sh2D, regions, 1, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
		t.Fatalf("DrawQuads: %v", err)
	}
	if len(fake.iaVBBinds) != 2 || fake.iaVBBinds[1].buffer != g.quadInstanceBuffer || fake.iaVBBinds[1].stride != graphics.QuadInstanceBytes {
		t.Fatalf("after DrawQuads: iaVBBinds = %+v", fake.iaVBBinds)
	}
	if len(fake.iaIBBinds) != 1 {
		t.Fatalf("DrawQuads unexpectedly called IASetIndexBuffer: count=%d", len(fake.iaIBBinds))
	}
	if !slices.Equal(fake.vsBinds, []*_ID3D11VertexShader{triVS.vertexShader, quadVS.vertexShader}) ||
		!slices.Equal(fake.ilBinds, []*_ID3D11InputLayout{triVS.inputLayout, quadVS.inputLayout}) {
		t.Fatalf("after DrawQuads: vs/il did not switch to quadVertexStage")
	}
	wantDraws := []drawInstancedCall{
		{vertexCountPerInstance: 6, instanceCount: 1, startVertexLocation: 0, startInstanceLocation: 1},
		{vertexCountPerInstance: 6, instanceCount: 2, startVertexLocation: 0, startInstanceLocation: 2},
	}
	if !slices.Equal(fake.drawInstancedCalls, wantDraws) {
		t.Errorf("DrawInstanced calls = %+v, want %+v", fake.drawInstancedCalls, wantDraws)
	}
	wantScissors := []_D3D11_RECT{{left: 8, top: 8, right: 64, bottom: 64}}
	if !slices.Equal(fake.scissorRects, wantScissors) {
		t.Errorf("DrawQuads scissor updates = %+v, want %+v", fake.scissorRects, wantScissors)
	}

	// 3) Switching back to DrawTriangles rebinds vertexBuffer and triangle VS/IL without rebinding indexBuffer.
	if err := g.DrawTriangles(dst, noSrcs, sh2D, []graphicsdriver.DstRegion{{Region: image.Rect(8, 8, 64, 64), IndexCount: 3}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, ver); err != nil {
		t.Fatalf("DrawTriangles(2): %v", err)
	}
	if len(fake.iaVBBinds) != 3 || fake.iaVBBinds[2].buffer != g.vertexBuffer {
		t.Fatalf("after DrawTriangles(2): iaVBBinds = %+v", fake.iaVBBinds)
	}
	if len(fake.iaIBBinds) != 1 {
		t.Fatalf("DrawTriangles(2) redundantly rebound indexBuffer: count=%d", len(fake.iaIBBinds))
	}
	if !slices.Equal(fake.vsBinds, []*_ID3D11VertexShader{triVS.vertexShader, quadVS.vertexShader, triVS.vertexShader}) ||
		!slices.Equal(fake.ilBinds, []*_ID3D11InputLayout{triVS.inputLayout, quadVS.inputLayout, triVS.inputLayout}) {
		t.Fatalf("after DrawTriangles(2): vs/il did not switch back to triangle vertexStage")
	}

	// 4) Reallocating quadInstanceBuffer clears cached state.vertexBuffer so even a recycled COM
	// address rebinds on the next DrawQuads.
	if err := g.DrawQuads(dst, noSrcs, sh2D, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
		t.Fatalf("DrawQuads(before realloc): %v", err)
	}
	prevVBBinds := len(fake.iaVBBinds)
	recycled := g.quadInstanceBuffer
	fake.nextBuffer = recycled
	bigQuads := make([]graphics.QuadInstance, graphicsdriver.MinVertexBufferBytes/graphics.QuadInstanceBytes+64)
	if err := g.SetQuadInstances(bigQuads); err != nil {
		t.Fatalf("SetQuadInstances(grow): %v", err)
	}
	if g.quadInstanceBuffer != recycled {
		t.Fatal("test setup error: expected recycled COM pointer")
	}
	if err := g.DrawQuads(dst, noSrcs, sh2D, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
		t.Fatalf("DrawQuads(after realloc): %v", err)
	}
	if len(fake.iaVBBinds) != prevVBBinds+1 {
		t.Errorf("recycled quadInstanceBuffer was not rebound: binds=%d, want %d", len(fake.iaVBBinds), prevVBBinds+1)
	}

	// 5) Close releases quadInstanceBuffer and quadVertexStages.
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if g.quadInstanceBuffer != nil || g.quadVertexStages != nil {
		t.Fatalf("Close did not clear quad resources: buf=%v stages=%v", g.quadInstanceBuffer, g.quadVertexStages)
	}
	if fake.releasedVS != 1 || fake.releasedIL != 1 {
		t.Errorf("Close released quad VS=%d IL=%d, want 1 and 1", fake.releasedVS, fake.releasedIL)
	}
}

// O4: image11.ReadPixels pools and reuses a bounded D3D11_USAGE_STAGING texture, uses a one-off
// texture above maxStagingTextureBytes, trims on non-intermediate End once idle, and releases on Close.
func TestGraphics11ReadPixelsStagingPool(t *testing.T) {
	g, fake := newFakeGraphics11(t)

	// Build a 128x128 RGBA8 source texture with distinct per-pixel bytes.
	const srcW, srcH = 128, 128
	srcPixels := make([]byte, srcW*srcH*4)
	for y := range srcH {
		for x := range srcW {
			off := (y*srcW + x) * 4
			srcPixels[off+0] = byte(x)
			srcPixels[off+1] = byte(y)
			srcPixels[off+2] = byte(x ^ y)
			srcPixels[off+3] = 255
		}
	}
	img := &image11{
		graphics: g,
		width:    srcW,
		height:   srcH,
		texture:  fake.newTextureWithPixels(srcW, srcH, srcPixels),
	}

	// 1) Initial 64x64 ReadPixels creates a 64x64 pooled staging texture and keeps it alive.
	buf64 := make([]byte, 64*64*4)
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: buf64, Region: image.Rect(0, 0, 64, 64)}}); err != nil {
		t.Fatalf("ReadPixels(64x64): %v", err)
	}
	if len(fake.createdTexDescs) != 1 || fake.createdTexDescs[0].Width != 64 || fake.createdTexDescs[0].Height != 64 {
		t.Fatalf("created staging textures = %+v, want one 64x64", fake.createdTexDescs)
	}
	if len(fake.releasedTextures) != 0 {
		t.Fatalf("pooled staging texture was released prematurely: %d", len(fake.releasedTextures))
	}
	pooled1 := g.stagingTexture
	if pooled1 == nil || g.stagingW != 64 || g.stagingH != 64 {
		t.Fatalf("staging state = (%v, %dx%d), want non-nil 64x64", pooled1, g.stagingW, g.stagingH)
	}

	// 2) Smaller 32x32 ReadPixels reuses the 64x64 staging texture and unpacks rows using RowPitch.
	buf32 := make([]byte, 32*32*4)
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: buf32, Region: image.Rect(10, 20, 42, 52)}}); err != nil {
		t.Fatalf("ReadPixels(32x32): %v", err)
	}
	if len(fake.createdTexDescs) != 1 || len(fake.releasedTextures) != 0 || g.stagingTexture != pooled1 {
		t.Fatalf("32x32 ReadPixels did not reuse pooled texture: created=%d released=%d", len(fake.createdTexDescs), len(fake.releasedTextures))
	}
	for y := range 32 {
		for x := range 32 {
			off := (y*32 + x) * 4
			if buf32[off] != byte(10+x) || buf32[off+1] != byte(20+y) || buf32[off+2] != byte((10+x)^(20+y)) || buf32[off+3] != 255 {
				t.Fatalf("pixel (%d,%d) = %v, want [%d %d %d 255]", x, y, buf32[off:off+4], byte(10+x), byte(20+y), byte((10+x)^(20+y)))
			}
		}
	}

	// 3) 32x128 ReadPixels grows monotonically to 64x128 and releases the old 64x64 texture.
	buf32x128 := make([]byte, 32*128*4)
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: buf32x128, Region: image.Rect(0, 0, 32, 128)}}); err != nil {
		t.Fatalf("ReadPixels(32x128): %v", err)
	}
	if len(fake.createdTexDescs) != 2 || fake.createdTexDescs[1].Width != 64 || fake.createdTexDescs[1].Height != 128 {
		t.Fatalf("grown staging texture = %+v, want 64x128", fake.createdTexDescs)
	}
	if len(fake.releasedTextures) != 1 || fake.releasedTextures[0] != pooled1 {
		t.Fatalf("old staging texture not released on growth: released=%v", fake.releasedTextures)
	}
	pooled2 := g.stagingTexture

	// 4) Request exceeding maxStagingTextureBytes uses a one-off texture, released immediately,
	// leaving the pooled 64x128 texture intact.
	hugeImg := &image11{
		graphics: g,
		width:    2049,
		height:   2048,
		texture:  fake.newTexture(),
	}
	bufHuge := make([]byte, 2049*2048*4)
	if err := hugeImg.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: bufHuge, Region: image.Rect(0, 0, 2049, 2048)}}); err != nil {
		t.Fatalf("ReadPixels(2049x2048): %v", err)
	}
	if len(fake.createdTexDescs) != 3 || fake.createdTexDescs[2].Width != 2049 || fake.createdTexDescs[2].Height != 2048 {
		t.Fatalf("one-off staging texture = %+v, want 2049x2048", fake.createdTexDescs)
	}
	if len(fake.releasedTextures) != 2 {
		t.Fatalf("one-off staging texture was not released: released=%d, want 2", len(fake.releasedTextures))
	}
	if g.stagingTexture != pooled2 || g.stagingW != 64 || g.stagingH != 128 {
		t.Fatalf("pooled staging texture disturbed by one-off read: ptr=%v size=%dx%d", g.stagingTexture, g.stagingW, g.stagingH)
	}

	// 5) FlushModeIntermediate must not trim even after the idle window; FlushModeEndFrame trims.
	recent.AdvanceBy(2 * recent.Window)
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End(Intermediate): %v", err)
	}
	if g.stagingTexture != pooled2 {
		t.Fatal("End(FlushModeIntermediate) trimmed the pooled staging texture")
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End(EndFrame): %v", err)
	}
	if g.stagingTexture != nil || g.stagingW != 0 || g.stagingH != 0 {
		t.Fatalf("End(FlushModeEndFrame) did not release idle staging texture: ptr=%v size=%dx%d", g.stagingTexture, g.stagingW, g.stagingH)
	}
	if len(fake.releasedTextures) != 3 || fake.releasedTextures[2] != pooled2 {
		t.Fatalf("releasedTextures = %d, want 3 including pooled2", len(fake.releasedTextures))
	}

	// 6) Close releases an active pooled staging texture immediately.
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: buf64, Region: image.Rect(0, 0, 64, 64)}}); err != nil {
		t.Fatalf("ReadPixels(re-pool): %v", err)
	}
	pooled3 := g.stagingTexture
	if pooled3 == nil {
		t.Fatal("staging texture not re-pooled")
	}
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if g.stagingTexture != nil || !slices.Contains(fake.releasedTextures, pooled3) {
		t.Fatal("Close did not release pooled staging texture")
	}
}

// O5: drawState11 tracks constant buffer slot b0 and slot b1 (PS vs 3D VS) independently so
// alternating custom 2D shaders, built-in 2D shaders (userCB == nil), and 3D shaders avoids
// redundant VSSetConstantBuffers / PSSetConstantBuffers calls.
func TestGraphics11SplitConstantBufferTracking(t *testing.T) {
	g, fake := newFakeGraphics11(t)
	internalCB := fake.newMappedBuffer("internalCB", internalConstantBufferSize)
	g.internalConstantBuffer = internalCB
	g.vertexBuffer = fake.newMappedBuffer("vb", 1024)
	g.indexBuffer = fake.newMappedBuffer("ib", 1024)

	cbA := fake.newMappedBuffer("cbA", 16)
	cbB := fake.newMappedBuffer("cbB", 16)
	cbC := fake.newMappedBuffer("cbC", 16)
	vs := fake.newVertexStage()
	ps := fake.newPixelShader()

	dst := &image11{
		graphics:         g,
		width:            64,
		height:           64,
		texture:          fake.newTexture(),
		renderTargetView: fake.newRTV(),
	}
	shCustomA := &shader11{graphics: g, vertexStage: vs, pixelShader: ps, userConstantBuffer: cbA, userConstantBufferSize: 16}
	shBuiltin := &shader11{graphics: g, vertexStage: vs, pixelShader: ps}
	shCustomB := &shader11{graphics: g, vertexStage: vs, pixelShader: ps, userConstantBuffer: cbB, userConstantBufferSize: 16}
	sh3DC := &shader11{graphics: g, is3D: true, vertexStage: vs, pixelShader: ps, userConstantBuffer: cbC, userConstantBufferSize: 16}
	sh3DB := &shader11{graphics: g, is3D: true, vertexStage: vs, pixelShader: ps, userConstantBuffer: cbB, userConstantBufferSize: 16}

	uniformsInternal := make([]uint32, graphics.PreservedUniformDwordCount)
	uniformsWithUser := make([]uint32, graphics.PreservedUniformDwordCount+4)
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 64, 64), IndexCount: 3}}
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image

	draw := func(sh *shader11, u []uint32, ver graphicsdriver.UniformVersions) []cbBindCall {
		t.Helper()
		fake.cbBinds = nil
		if err := g.DrawTriangles(dst, noSrcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, ver); err != nil {
			t.Fatalf("DrawTriangles: %v", err)
		}
		return slices.Clone(fake.cbBinds)
	}
	checkBinds := func(step string, got []cbBindCall, want ...cbBindCall) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %d CB binds (%+v), want %d (%+v)", step, len(got), got, len(want), want)
		}
		for i := range want {
			if got[i].stage != want[i].stage || got[i].startSlot != want[i].startSlot || !slices.Equal(got[i].buffers, want[i].buffers) {
				t.Fatalf("%s: bind[%d] = %+v, want %+v", step, i, got[i], want[i])
			}
		}
	}

	ver := graphicsdriver.UniformVersions{Internal: 1, User: 1}

	// 1. First draw with custom 2D shader A: binds b0 on VS+PS and b1 on PS only (not VS).
	checkBinds("1_custom2D_A", draw(shCustomA, uniformsWithUser, ver),
		cbBindCall{stage: "VS", startSlot: 0, buffers: []*_ID3D11Buffer{internalCB}},
		cbBindCall{stage: "PS", startSlot: 0, buffers: []*_ID3D11Buffer{internalCB}},
		cbBindCall{stage: "PS", startSlot: 1, buffers: []*_ID3D11Buffer{cbA}},
	)

	// 2. Built-in 2D shader (userCB == nil): leaves b0 and b1 untouched -> 0 CB binds.
	checkBinds("2_builtin_2D", draw(shBuiltin, uniformsInternal, ver))

	// 3. Back to custom 2D shader A: psUserCB is still cbA -> 0 CB binds.
	checkBinds("3_custom2D_A_again", draw(shCustomA, uniformsWithUser, ver))

	// 4. Switch to custom 2D shader B: only PS slot 1 changes -> 1 CB bind.
	checkBinds("4_custom2D_B", draw(shCustomB, uniformsWithUser, ver),
		cbBindCall{stage: "PS", startSlot: 1, buffers: []*_ID3D11Buffer{cbB}},
	)

	// 5. Switch to 3D shader C: binds PS slot 1 and VS slot 1; slot 0 stays cached -> 2 CB binds.
	checkBinds("5_3D_C", draw(sh3DC, uniformsWithUser, ver),
		cbBindCall{stage: "PS", startSlot: 1, buffers: []*_ID3D11Buffer{cbC}},
		cbBindCall{stage: "VS", startSlot: 1, buffers: []*_ID3D11Buffer{cbC}},
	)

	// 6. Built-in 2D shader (userCB == nil): leaves psUserCB and vsUserCB intact -> 0 CB binds.
	checkBinds("6_builtin_after_3D", draw(shBuiltin, uniformsInternal, ver))

	// 7. Same 3D shader C again: both PS b1 and VS b1 are still cbC -> 0 CB binds.
	checkBinds("7_3D_C_again", draw(sh3DC, uniformsWithUser, ver))

	// 8. Custom 2D shader B updates PS b1 to cbB while VS b1 remains cbC; then 3D shader using cbB
	// only needs to bind VS b1.
	checkBinds("8a_custom2D_B", draw(shCustomB, uniformsWithUser, ver),
		cbBindCall{stage: "PS", startSlot: 1, buffers: []*_ID3D11Buffer{cbB}},
	)
	checkBinds("8b_3D_B", draw(sh3DB, uniformsWithUser, ver),
		cbBindCall{stage: "VS", startSlot: 1, buffers: []*_ID3D11Buffer{cbB}},
	)
}
