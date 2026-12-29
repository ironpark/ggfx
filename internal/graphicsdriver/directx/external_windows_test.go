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

package directx

import (
	"bytes"
	"errors"
	"image"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// --- D3D11 External Fake-COM Harness ---

type fake11ExtFenceCall struct {
	op    string // "Signal" or "Wait"
	fence *_ID3D11Fence
	value uint64
}

type fake11PSSetSRVCall struct {
	startSlot uint32
	views     []*_ID3D11ShaderResourceView
}

type fake11Ext struct {
	// Shared resource/fence open controls.
	openTexDesc     _D3D11_TEXTURE2D_DESC
	openTexHR       uintptr
	openTexPixels   []byte
	openTexRowPitch uint32
	openFenceHR     uintptr
	fenceCompleted  uint64
	fenceSignalHR   uintptr
	fenceWaitHR     uintptr
	fenceAutoEvent  bool
	getDataHR       uintptr
	getDataDone     uint32
	getDataFlags    []uint32
	deviceRemovedHR uintptr

	// formatSupport is what CheckFormatSupport reports of a format. It fails for a format that
	// is not there, as a device does for one it does not know.
	formatSupport map[_DXGI_FORMAT]uint32
	// srvFailCall makes that CreateShaderResourceView call fail, counted from 1.
	srvFailCall int

	// Recorded calls.
	formatSupportCalls []_DXGI_FORMAT
	srvDescs           []_D3D11_SHADER_RESOURCE_VIEW_DESC
	srvResPtrs         []unsafe.Pointer
	srvCalls           int

	events           []string
	fenceCalls       []fake11ExtFenceCall
	psSRVCalls       []fake11PSSetSRVCall
	createdStaging   []_D3D11_TEXTURE2D_DESC
	releasedTextures int
	releasedSRVs     int
	releasedFences   int
	releasedQueries  int

	texDescByPtr  map[*_ID3D11Texture2D]_D3D11_TEXTURE2D_DESC
	texDataByPtr  map[*_ID3D11Texture2D][]byte
	texPitchByPtr map[*_ID3D11Texture2D]uint32
	bufDataByPtr  map[*_ID3D11Buffer][]byte
	keepAlive     []any
}

var (
	theFake11Ext      *fake11Ext
	fake11ExtOnce     sync.Once
	fake11ExtDevVtbl  _ID3D11Device_Vtbl
	fake11ExtDev1Vtbl _ID3D11Device1_Vtbl
	fake11ExtDev5Vtbl _ID3D11Device5_Vtbl
	fake11ExtCtxVtbl  _ID3D11DeviceContext_Vtbl
	fake11ExtCtx4Vtbl _ID3D11DeviceContext4_Vtbl
	fake11ExtTexVtbl  _ID3D11Texture2D_Vtbl
	fake11ExtSRVVtbl  _ID3D11ShaderResourceView_Vtbl
	fake11ExtRTVVtbl  _ID3D11RenderTargetView_Vtbl
	fake11ExtFncVtbl  _ID3D11Fence_Vtbl
	fake11ExtQryVtbl  _ID3D11Query_Vtbl
	fake11ExtBufVtbl  _ID3D11Buffer_Vtbl
	fake11ExtBldVtbl  _ID3D11BlendState_Vtbl
	fake11ExtRstVtbl  _ID3D11RasterizerState_Vtbl
	fake11ExtDSSVtbl  _ID3D11DepthStencilState_Vtbl
	fake11ExtPSVtbl   _ID3D11PixelShader_Vtbl
	fake11ExtVSVtbl   _ID3D11VertexShader_Vtbl
	fake11ExtILVtbl   _ID3D11InputLayout_Vtbl
)

func initFake11ExtVtbls() {
	f := func() *fake11Ext { return theFake11Ext }

	fake11ExtDevVtbl.Release = syscall.NewCallback(func(this *_ID3D11Device) uintptr { return 0 })
	fake11ExtDevVtbl.GetDeviceRemovedReason = syscall.NewCallback(func(this *_ID3D11Device) uintptr {
		return f().deviceRemovedHR
	})
	fake11ExtDevVtbl.CheckFormatSupport = syscall.NewCallback(func(this *_ID3D11Device, format uintptr, out *uint32) uintptr {
		f().formatSupportCalls = append(f().formatSupportCalls, _DXGI_FORMAT(format))
		support, ok := f().formatSupport[_DXGI_FORMAT(format)]
		if !ok {
			return fakeE_FAIL
		}
		*out = support
		return 0
	})
	fake11ExtDevVtbl.CreateShaderResourceView = syscall.NewCallback(func(this *_ID3D11Device, res unsafe.Pointer, desc *_D3D11_SHADER_RESOURCE_VIEW_DESC, out **_ID3D11ShaderResourceView) uintptr {
		f().srvCalls++
		if f().srvCalls == f().srvFailCall {
			return fakeE_FAIL
		}
		if desc != nil {
			f().srvDescs = append(f().srvDescs, *desc)
			f().srvResPtrs = append(f().srvResPtrs, res)
		}
		srv := &_ID3D11ShaderResourceView{vtbl: &fake11ExtSRVVtbl}
		f().keepAlive = append(f().keepAlive, srv)
		*out = srv
		return 0
	})
	fake11ExtDevVtbl.CreateRenderTargetView = syscall.NewCallback(func(this *_ID3D11Device, res unsafe.Pointer, desc *_D3D11_RENDER_TARGET_VIEW_DESC, out **_ID3D11RenderTargetView) uintptr {
		rtv := &_ID3D11RenderTargetView{vtbl: &fake11ExtRTVVtbl}
		f().keepAlive = append(f().keepAlive, rtv)
		*out = rtv
		return 0
	})
	fake11ExtDevVtbl.CreateBuffer = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_BUFFER_DESC, initData *_D3D11_SUBRESOURCE_DATA, out **_ID3D11Buffer) uintptr {
		b := &_ID3D11Buffer{vtbl: &fake11ExtBufVtbl}
		data := make([]byte, max(int(desc.ByteWidth), 16))
		f().bufDataByPtr[b] = data
		f().keepAlive = append(f().keepAlive, b, data)
		*out = b
		return 0
	})
	fake11ExtDevVtbl.CreateTexture2D = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_TEXTURE2D_DESC, initData *_D3D11_SUBRESOURCE_DATA, out **_ID3D11Texture2D) uintptr {
		tex := &_ID3D11Texture2D{vtbl: &fake11ExtTexVtbl}
		f().keepAlive = append(f().keepAlive, tex)
		if desc != nil {
			f().texDescByPtr[tex] = *desc
			if desc.Usage == _D3D11_USAGE_STAGING {
				f().createdStaging = append(f().createdStaging, *desc)
				pitch := f().openTexRowPitch
				minPitch := desc.Width * 4
				if pitch < minPitch {
					pitch = minPitch
				}
				buf := make([]byte, int(pitch)*int(desc.Height))
				f().texDataByPtr[tex] = buf
				f().texPitchByPtr[tex] = pitch
				f().keepAlive = append(f().keepAlive, buf)
			}
		}
		*out = tex
		return 0
	})
	fake11ExtDevVtbl.CreateQuery = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_QUERY_DESC, out **_ID3D11Query) uintptr {
		q := &_ID3D11Query{vtbl: &fake11ExtQryVtbl}
		f().keepAlive = append(f().keepAlive, q)
		*out = q
		f().events = append(f().events, "CreateQuery")
		return 0
	})
	fake11ExtDevVtbl.CreateBlendState = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_BLEND_DESC, out **_ID3D11BlendState) uintptr {
		bs := &_ID3D11BlendState{vtbl: &fake11ExtBldVtbl}
		f().keepAlive = append(f().keepAlive, bs)
		*out = bs
		return 0
	})
	fake11ExtDevVtbl.CreateRasterizerState = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_RASTERIZER_DESC, out **_ID3D11RasterizerState) uintptr {
		rs := &_ID3D11RasterizerState{vtbl: &fake11ExtRstVtbl}
		f().keepAlive = append(f().keepAlive, rs)
		*out = rs
		return 0
	})
	fake11ExtDevVtbl.CreateDepthStencilState = syscall.NewCallback(func(this *_ID3D11Device, desc *_D3D11_DEPTH_STENCIL_DESC, out **_ID3D11DepthStencilState) uintptr {
		dss := &_ID3D11DepthStencilState{vtbl: &fake11ExtDSSVtbl}
		f().keepAlive = append(f().keepAlive, dss)
		*out = dss
		return 0
	})

	fake11ExtDev1Vtbl.Release = syscall.NewCallback(func(this *_ID3D11Device1) uintptr { return 0 })
	fake11ExtDev1Vtbl.OpenSharedResource1 = syscall.NewCallback(func(this *_ID3D11Device1, h windows.Handle, riid *windows.GUID, out *unsafe.Pointer) uintptr {
		if f().openTexHR != 0 {
			return f().openTexHR
		}
		tex := &_ID3D11Texture2D{vtbl: &fake11ExtTexVtbl}
		f().texDescByPtr[tex] = f().openTexDesc
		if len(f().openTexPixels) > 0 {
			cp := slices.Clone(f().openTexPixels)
			f().texDataByPtr[tex] = cp
			f().texPitchByPtr[tex] = f().openTexDesc.Width * 4
			f().keepAlive = append(f().keepAlive, cp)
		}
		f().keepAlive = append(f().keepAlive, tex)
		*out = unsafe.Pointer(tex)
		return 0
	})

	fake11ExtDev5Vtbl.Release = syscall.NewCallback(func(this *_ID3D11Device5) uintptr { return 0 })
	fake11ExtDev5Vtbl.OpenSharedFence = syscall.NewCallback(func(this *_ID3D11Device5, h windows.Handle, riid *windows.GUID, out **_ID3D11Fence) uintptr {
		if f().openFenceHR != 0 {
			return f().openFenceHR
		}
		fn := &_ID3D11Fence{vtbl: &fake11ExtFncVtbl}
		f().keepAlive = append(f().keepAlive, fn)
		*out = fn
		return 0
	})

	fake11ExtCtxVtbl.Release = syscall.NewCallback(func(this *_ID3D11DeviceContext) uintptr { return 0 })
	fake11ExtCtxVtbl.ClearState = syscall.NewCallback(func(this *_ID3D11DeviceContext) uintptr {
		f().events = append(f().events, "ClearState")
		return 0
	})
	fake11ExtCtxVtbl.Flush = syscall.NewCallback(func(this *_ID3D11DeviceContext) uintptr {
		f().events = append(f().events, "Flush")
		return 0
	})
	fake11ExtCtxVtbl.End = syscall.NewCallback(func(this *_ID3D11DeviceContext, pAsync unsafe.Pointer) uintptr {
		f().events = append(f().events, "End(query)")
		return 0
	})
	fake11ExtCtxVtbl.GetData = syscall.NewCallback(func(this *_ID3D11DeviceContext, pAsync unsafe.Pointer, pData *uint32, dataSize, flags uintptr) uintptr {
		f().getDataFlags = append(f().getDataFlags, uint32(flags))
		f().events = append(f().events, "GetData")
		if f().getDataHR == 0 && pData != nil {
			*pData = f().getDataDone
		}
		return f().getDataHR
	})
	fake11ExtCtxVtbl.PSSetShaderResources = syscall.NewCallback(func(this *_ID3D11DeviceContext, startSlot, numViews uintptr, ppViews **_ID3D11ShaderResourceView) uintptr {
		var views []*_ID3D11ShaderResourceView
		if numViews > 0 && ppViews != nil {
			views = slices.Clone(unsafe.Slice(ppViews, int(numViews)))
		}
		f().psSRVCalls = append(f().psSRVCalls, fake11PSSetSRVCall{
			startSlot: uint32(startSlot),
			views:     views,
		})
		return 0
	})
	fake11ExtCtxVtbl.OMSetRenderTargets = syscall.NewCallback(func(this *_ID3D11DeviceContext, n uintptr, pp **_ID3D11RenderTargetView, dsv *_ID3D11DepthStencilView) uintptr {
		return 0
	})
	fake11ExtCtxVtbl.RSSetViewports = syscall.NewCallback(func(this *_ID3D11DeviceContext, n uintptr, p *_D3D11_VIEWPORT) uintptr { return 0 })
	fake11ExtCtxVtbl.RSSetScissorRects = syscall.NewCallback(func(this *_ID3D11DeviceContext, n uintptr, p *_D3D11_RECT) uintptr { return 0 })
	fake11ExtCtxVtbl.RSSetState = syscall.NewCallback(func(this *_ID3D11DeviceContext, rs *_ID3D11RasterizerState) uintptr { return 0 })
	fake11ExtCtxVtbl.OMSetBlendState = syscall.NewCallback(func(this *_ID3D11DeviceContext, bs *_ID3D11BlendState, factor *float32, mask uintptr) uintptr {
		return 0
	})
	fake11ExtCtxVtbl.OMSetDepthStencilState = syscall.NewCallback(func(this *_ID3D11DeviceContext, dss *_ID3D11DepthStencilState, ref uintptr) uintptr { return 0 })
	fake11ExtCtxVtbl.IASetVertexBuffers = syscall.NewCallback(func(this *_ID3D11DeviceContext, slot, n uintptr, pp **_ID3D11Buffer, s, o *uint32) uintptr { return 0 })
	fake11ExtCtxVtbl.IASetIndexBuffer = syscall.NewCallback(func(this *_ID3D11DeviceContext, ib *_ID3D11Buffer, fmt, off uintptr) uintptr { return 0 })
	fake11ExtCtxVtbl.IASetInputLayout = syscall.NewCallback(func(this *_ID3D11DeviceContext, il *_ID3D11InputLayout) uintptr { return 0 })
	fake11ExtCtxVtbl.IASetPrimitiveTopology = syscall.NewCallback(func(this *_ID3D11DeviceContext, topo uintptr) uintptr { return 0 })
	fake11ExtCtxVtbl.VSSetShader = syscall.NewCallback(func(this *_ID3D11DeviceContext, vs *_ID3D11VertexShader, pp **_ID3D11ClassInstance, n uintptr) uintptr {
		return 0
	})
	fake11ExtCtxVtbl.PSSetShader = syscall.NewCallback(func(this *_ID3D11DeviceContext, ps *_ID3D11PixelShader, pp **_ID3D11ClassInstance, n uintptr) uintptr {
		return 0
	})
	fake11ExtCtxVtbl.VSSetConstantBuffers = syscall.NewCallback(func(this *_ID3D11DeviceContext, slot, n uintptr, pp **_ID3D11Buffer) uintptr { return 0 })
	fake11ExtCtxVtbl.PSSetConstantBuffers = syscall.NewCallback(func(this *_ID3D11DeviceContext, slot, n uintptr, pp **_ID3D11Buffer) uintptr { return 0 })
	fake11ExtCtxVtbl.DrawIndexed = syscall.NewCallback(func(this *_ID3D11DeviceContext, count, start, base uintptr) uintptr {
		f().events = append(f().events, "DrawIndexed")
		return 0
	})
	fake11ExtCtxVtbl.Map = syscall.NewCallback(func(this *_ID3D11DeviceContext, res unsafe.Pointer, sub, mapType, mapFlags uintptr, pMapped *_D3D11_MAPPED_SUBRESOURCE) uintptr {
		if data, ok := f().bufDataByPtr[(*_ID3D11Buffer)(res)]; ok {
			pMapped.pData = unsafe.Pointer(&data[0])
			pMapped.RowPitch = uint32(len(data))
			pMapped.DepthPitch = uint32(len(data))
			return 0
		}
		tex := (*_ID3D11Texture2D)(res)
		if data, ok := f().texDataByPtr[tex]; ok {
			pMapped.pData = unsafe.Pointer(&data[0])
			pMapped.RowPitch = f().texPitchByPtr[tex]
			pMapped.DepthPitch = uint32(len(data))
			return 0
		}
		return fakeE_FAIL
	})
	fake11ExtCtxVtbl.Unmap = syscall.NewCallback(func(this *_ID3D11DeviceContext, res unsafe.Pointer, sub uintptr) uintptr { return 0 })
	fake11ExtCtxVtbl.CopySubresourceRegion = syscall.NewCallback(func(this *_ID3D11DeviceContext, dstRes unsafe.Pointer, dstSub, dstX, dstY, dstZ uintptr, srcRes unsafe.Pointer, srcSub uintptr, srcBox *_D3D11_BOX) uintptr {
		f().events = append(f().events, "CopySubresourceRegion")
		dstTex := (*_ID3D11Texture2D)(dstRes)
		srcTex := (*_ID3D11Texture2D)(srcRes)
		dstData, okDst := f().texDataByPtr[dstTex]
		srcData, okSrc := f().texDataByPtr[srcTex]
		if !okDst || !okSrc || srcBox == nil {
			return 0
		}
		dstPitch := int(f().texPitchByPtr[dstTex])
		srcPitch := int(f().texPitchByPtr[srcTex])
		w := int(srcBox.right - srcBox.left)
		h := int(srcBox.bottom - srcBox.top)
		for row := range h {
			sOff := (int(srcBox.top)+row)*srcPitch + int(srcBox.left)*4
			dOff := (int(dstY)+row)*dstPitch + int(dstX)*4
			copy(dstData[dOff:dOff+w*4], srcData[sOff:sOff+w*4])
		}
		return 0
	})

	fake11ExtCtx4Vtbl.Release = syscall.NewCallback(func(this *_ID3D11DeviceContext4) uintptr { return 0 })
	if is64bit {
		fake11ExtCtx4Vtbl.Signal = syscall.NewCallback(func(this *_ID3D11DeviceContext4, fence *_ID3D11Fence, val uintptr) uintptr {
			f().events = append(f().events, "Context4.Signal")
			f().fenceCalls = append(f().fenceCalls, fake11ExtFenceCall{op: "Signal", fence: fence, value: uint64(val)})
			return f().fenceSignalHR
		})
		fake11ExtCtx4Vtbl.Wait = syscall.NewCallback(func(this *_ID3D11DeviceContext4, fence *_ID3D11Fence, val uintptr) uintptr {
			f().events = append(f().events, "Context4.Wait")
			f().fenceCalls = append(f().fenceCalls, fake11ExtFenceCall{op: "Wait", fence: fence, value: uint64(val)})
			return f().fenceWaitHR
		})
		fake11ExtFncVtbl.SetEventOnCompletion = syscall.NewCallback(func(this *_ID3D11Fence, val, event uintptr) uintptr {
			if f().fenceAutoEvent {
				_ = windows.SetEvent(windows.Handle(event))
			}
			return 0
		})
	} else {
		fake11ExtCtx4Vtbl.Signal = syscall.NewCallback(func(this *_ID3D11DeviceContext4, fence *_ID3D11Fence, lo, hi uintptr) uintptr {
			f().events = append(f().events, "Context4.Signal")
			f().fenceCalls = append(f().fenceCalls, fake11ExtFenceCall{op: "Signal", fence: fence, value: uint64(lo) | (uint64(hi) << 32)})
			return f().fenceSignalHR
		})
		fake11ExtCtx4Vtbl.Wait = syscall.NewCallback(func(this *_ID3D11DeviceContext4, fence *_ID3D11Fence, lo, hi uintptr) uintptr {
			f().events = append(f().events, "Context4.Wait")
			f().fenceCalls = append(f().fenceCalls, fake11ExtFenceCall{op: "Wait", fence: fence, value: uint64(lo) | (uint64(hi) << 32)})
			return f().fenceWaitHR
		})
		fake11ExtFncVtbl.SetEventOnCompletion = syscall.NewCallback(func(this *_ID3D11Fence, lo, hi, event uintptr) uintptr {
			if f().fenceAutoEvent {
				_ = windows.SetEvent(windows.Handle(event))
			}
			return 0
		})
	}

	fake11ExtTexVtbl.GetDesc = syscall.NewCallback(func(this *_ID3D11Texture2D, out *_D3D11_TEXTURE2D_DESC) uintptr {
		if d, ok := f().texDescByPtr[this]; ok && out != nil {
			*out = d
		}
		return 0
	})
	fake11ExtTexVtbl.Release = syscall.NewCallback(func(this *_ID3D11Texture2D) uintptr {
		f().releasedTextures++
		return 0
	})
	fake11ExtSRVVtbl.Release = syscall.NewCallback(func(this *_ID3D11ShaderResourceView) uintptr {
		f().releasedSRVs++
		return 0
	})
	fake11ExtRTVVtbl.Release = syscall.NewCallback(func(this *_ID3D11RenderTargetView) uintptr { return 0 })
	fake11ExtFncVtbl.Release = syscall.NewCallback(func(this *_ID3D11Fence) uintptr {
		f().releasedFences++
		return 0
	})
	fake11ExtFncVtbl.GetCompletedValue = syscall.NewCallback(func(this *_ID3D11Fence) uintptr {
		return uintptr(f().fenceCompleted)
	})
	fake11ExtQryVtbl.Release = syscall.NewCallback(func(this *_ID3D11Query) uintptr {
		f().releasedQueries++
		return 0
	})
	fake11ExtBufVtbl.Release = syscall.NewCallback(func(this *_ID3D11Buffer) uintptr { return 0 })
	fake11ExtBldVtbl.Release = syscall.NewCallback(func(this *_ID3D11BlendState) uintptr { return 0 })
	fake11ExtRstVtbl.Release = syscall.NewCallback(func(this *_ID3D11RasterizerState) uintptr { return 0 })
	fake11ExtDSSVtbl.Release = syscall.NewCallback(func(this *_ID3D11DepthStencilState) uintptr { return 0 })
	fake11ExtPSVtbl.Release = syscall.NewCallback(func(this *_ID3D11PixelShader) uintptr { return 0 })
	fake11ExtVSVtbl.Release = syscall.NewCallback(func(this *_ID3D11VertexShader) uintptr { return 0 })
	fake11ExtILVtbl.Release = syscall.NewCallback(func(this *_ID3D11InputLayout) uintptr { return 0 })
}

func newFakeGraphics11Ext(t *testing.T, withFence bool) (*graphics11, *fake11Ext) {
	t.Helper()
	fake11ExtOnce.Do(initFake11ExtVtbls)
	ensureFakeCOMStack()
	fake := &fake11Ext{
		openTexDesc: _D3D11_TEXTURE2D_DESC{
			Width:      17,
			Height:     9,
			MipLevels:  1,
			ArraySize:  1,
			Format:     _DXGI_FORMAT_B8G8R8A8_UNORM,
			SampleDesc: _DXGI_SAMPLE_DESC{Count: 1},
			Usage:      _D3D11_USAGE_DEFAULT,
			BindFlags:  uint32(_D3D11_BIND_SHADER_RESOURCE),
			MiscFlags:  uint32(_D3D11_RESOURCE_MISC_SHARED | _D3D11_RESOURCE_MISC_SHARED_NTHANDLE),
		},
		fenceAutoEvent: true,
		texDescByPtr:   map[*_ID3D11Texture2D]_D3D11_TEXTURE2D_DESC{},
		texDataByPtr:   map[*_ID3D11Texture2D][]byte{},
		texPitchByPtr:  map[*_ID3D11Texture2D]uint32{},
		bufDataByPtr:   map[*_ID3D11Buffer][]byte{},
	}
	theFake11Ext = fake
	t.Cleanup(func() { theFake11Ext = nil })

	g := &graphics11{
		device:        &_ID3D11Device{vtbl: &fake11ExtDevVtbl},
		deviceContext: &_ID3D11DeviceContext{vtbl: &fake11ExtCtxVtbl},
		device1:       &_ID3D11Device1{vtbl: &fake11ExtDev1Vtbl},
		extAvailable:  true,
		adapterLUID:   _LUID{LowPart: 0x11223344, HighPart: -3},
		vertexBuffer:  &_ID3D11Buffer{vtbl: &fake11ExtBufVtbl},
		indexBuffer:   &_ID3D11Buffer{vtbl: &fake11ExtBufVtbl},
	}
	if withFence {
		ev, err := windows.CreateEvent(nil, 0, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		g.device5 = &_ID3D11Device5{vtbl: &fake11ExtDev5Vtbl}
		g.deviceContext4 = &_ID3D11DeviceContext4{vtbl: &fake11ExtCtx4Vtbl}
		g.retireFence = &_ID3D11Fence{vtbl: &fake11ExtFncVtbl}
		g.retireEvent = ev
		g.supportsFence = true
		t.Cleanup(func() {
			if g.retireEvent != 0 {
				_ = windows.CloseHandle(g.retireEvent)
				g.retireEvent = 0
			}
		})
	}
	return g, fake
}

// newExternalD3DTextureImage imports a texture of one plane, as most of the tests here do.
func (g *graphics11) newExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	r, err := g.NewExternalD3DTextureImage(desc, onRelease)
	if err != nil {
		return nil, 0, 0, err
	}
	return r.Image, r.Width, r.Height, nil
}

func newFakeShader11Ext(g *graphics11) *shader11 {
	return &shader11{
		graphics:    g,
		pixelShader: &_ID3D11PixelShader{vtbl: &fake11ExtPSVtbl},
		vertexStage: &vertexStage11{
			vertexShader: &_ID3D11VertexShader{vtbl: &fake11ExtVSVtbl},
			inputLayout:  &_ID3D11InputLayout{vtbl: &fake11ExtILVtbl},
		},
	}
}

func TestGraphics11ExternalQueryInfo(t *testing.T) {
	ensureFakeCOMStack()
	g, _ := newFakeGraphics11Ext(t, true)

	info := g.QueryD3DExternalInfo()
	if !info.Available || info.D3DVersion != 11 {
		t.Fatalf("unexpected info: %+v", info)
	}
	if info.AdapterLUIDLow != 0x11223344 || info.AdapterLUIDHigh != -3 {
		t.Fatalf("LUID mismatch: %+v", info)
	}
	if !info.SupportsFence || info.SupportsOpaqueSwizzle {
		t.Fatalf("capabilities mismatch: SupportsFence=%v SupportsOpaqueSwizzle=%v", info.SupportsFence, info.SupportsOpaqueSwizzle)
	}
	if !slices.Equal(info.DXGIFormats, []uint32{87, 88, 28}) {
		t.Fatalf("DXGIFormats = %v, want [87 88 28]", info.DXGIFormats)
	}
	if g.SubmitWouldWait() {
		t.Fatalf("SubmitWouldWait() = true, want false")
	}

	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if closedInfo := g.QueryD3DExternalInfo(); closedInfo.Available {
		t.Fatalf("QueryD3DExternalInfo after Close should be unavailable, got %+v", closedInfo)
	}
}

func TestGraphics11ExternalImportValidation(t *testing.T) {
	ensureFakeCOMStack()

	t.Run("KeyedMutexRejected", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		fake.openTexDesc.MiscFlags |= uint32(_D3D11_RESOURCE_MISC_SHARED_KEYEDMUTEX)
		_, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}, nil)
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("err = %v, want ErrUnsupported", err)
		}
		if fake.releasedTextures != 1 {
			t.Fatalf("releasedTextures = %d, want 1", fake.releasedTextures)
		}
	})

	t.Run("BGRAAndRGBAOpaqueRejected", func(t *testing.T) {
		for _, fmtVal := range []_DXGI_FORMAT{_DXGI_FORMAT_B8G8R8A8_UNORM, _DXGI_FORMAT_R8G8B8A8_UNORM} {
			g, fake := newFakeGraphics11Ext(t, true)
			fake.openTexDesc.Format = fmtVal
			_, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234, Opaque: true}, nil)
			if !errors.Is(err, errors.ErrUnsupported) {
				t.Fatalf("format %d + Opaque: err = %v, want ErrUnsupported", fmtVal, err)
			}
			if fake.releasedTextures != 1 {
				t.Fatalf("format %d: leaked texture on rejection", fmtVal)
			}
		}
	})

	t.Run("BGRXNativeOpaqueAllowed", func(t *testing.T) {
		for _, opaqueFlag := range []bool{false, true} {
			g, fake := newFakeGraphics11Ext(t, true)
			fake.openTexDesc.Format = _DXGI_FORMAT_B8G8R8X8_UNORM
			img, w, h, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234, Opaque: opaqueFlag}, nil)
			if err != nil {
				t.Fatalf("BGRX Opaque=%v failed: %v", opaqueFlag, err)
			}
			if w != 17 || h != 9 {
				t.Fatalf("dims = %dx%d, want 17x9", w, h)
			}
			im := img.(*image11)
			iw, ih := im.internalSize()
			if iw != 17 || ih != 9 || !im.forceOpaque || !im.swapRB {
				t.Fatalf("unexpected image11 state: internal=%dx%d forceOpaque=%v swapRB=%v", iw, ih, im.forceOpaque, im.swapRB)
			}
			if err := im.WritePixels(nil); err == nil {
				t.Fatalf("WritePixels on external image should fail")
			}
			if err := im.ClearDepth(1.0, image.Rect(0, 0, 17, 9)); err != nil {
				t.Fatalf("ClearDepth on external image should be no-op, got %v", err)
			}
			im.Dispose()
			g.extDispatcher.Wait()
		}
	})

	t.Run("FenceWithoutDevice5Rejected", func(t *testing.T) {
		g, _ := newFakeGraphics11Ext(t, false)
		_, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234, Fence: 0x5678, FenceValue: 1}, nil)
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("err = %v, want ErrUnsupported", err)
		}
	})
}

func TestGraphics11ExternalDrawWaitDisposeAndPollFence(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics11Ext(t, true)

	var released atomic.Int32
	img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
		Handle:     0x1234,
		Fence:      0x5678,
		FenceValue: 42,
	}, func() {
		released.Add(1)
	})
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage: %v", err)
	}
	extImg := img.(*image11)
	dst := &image11{
		graphics: g,
		width:    17,
		height:   9,
		texture:  &_ID3D11Texture2D{vtbl: &fake11ExtTexVtbl},
	}
	sh := newFakeShader11Ext(g)
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)

	// Draw twice; Context4.Wait must run once before the first draw.
	srcs := [graphics.ShaderSrcImageCount]graphicsdriver.Image{extImg}
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 17, 9), IndexCount: 6}}
	if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err != nil {
		t.Fatalf("DrawTriangles 1: %v", err)
	}
	if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err != nil {
		t.Fatalf("DrawTriangles 2: %v", err)
	}

	// Refuse drawing into external dst.
	if err := g.DrawTriangles(extImg, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err == nil {
		t.Fatalf("DrawTriangles with external dst should fail")
	}

	if len(fake.fenceCalls) != 1 || fake.fenceCalls[0].op != "Wait" || fake.fenceCalls[0].value != 42 {
		t.Fatalf("fenceCalls = %+v, want single Wait(42)", fake.fenceCalls)
	}

	// Dispose must unbind SRV with a full-length nil slice (NumViews == ShaderSrcImageCount).
	extImg.Dispose()
	if len(fake.psSRVCalls) == 0 {
		t.Fatalf("expected PSSetShaderResources unbind on Dispose")
	}
	lastSRV := fake.psSRVCalls[len(fake.psSRVCalls)-1]
	if len(lastSRV.views) != graphics.ShaderSrcImageCount {
		t.Fatalf("SRV unbind NumViews = %d, want %d", len(lastSRV.views), graphics.ShaderSrcImageCount)
	}
	for idx, v := range lastSRV.views {
		if v != nil {
			t.Fatalf("SRV unbind slot %d = %v, want nil", idx, v)
		}
	}

	// End(FlushModeIntermediate) must signal retireFence + Flush before early return!
	fake.fenceCompleted = 0
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End(Intermediate): %v", err)
	}
	if len(fake.fenceCalls) != 2 || fake.fenceCalls[1].op != "Signal" || fake.fenceCalls[1].value != 1 {
		t.Fatalf("fenceCalls after End = %+v, want Signal(1)", fake.fenceCalls)
	}
	if !slices.Contains(fake.events, "Flush") {
		t.Fatalf("expected Flush in End(Intermediate), events=%v", fake.events)
	}

	// While retireFence completed == 0, PollExternalReleases must NOT release COM or fire callback.
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases(pending): %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 || fake.releasedTextures != 0 || fake.releasedSRVs != 0 || fake.releasedFences != 0 {
		t.Fatalf("released prematurely: cb=%d tex=%d srv=%d fence=%d", released.Load(), fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
	}

	// Advance retireFence to 1 -> COM released + callback dispatched exactly once.
	fake.fenceCompleted = 1
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases(done): %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 1 || fake.releasedTextures != 1 || fake.releasedSRVs != 1 || fake.releasedFences != 1 {
		t.Fatalf("unexpected release counts: cb=%d tex=%d srv=%d fence=%d", released.Load(), fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
	}
}

func TestGraphics11ExternalEventQueryFallbackAndReadPixels(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics11Ext(t, false) // no ID3D11Device5 -> event query fallback

	// Populate 17x9 BGRX raw pixels: B=10, G=20, R=30, X=0.
	fake.openTexDesc.Format = _DXGI_FORMAT_B8G8R8X8_UNORM
	raw := make([]byte, 17*9*4)
	for i := 0; i < len(raw); i += 4 {
		raw[i+0] = 10 // B
		raw[i+1] = 20 // G
		raw[i+2] = 30 // R
		raw[i+3] = 0  // X
	}
	fake.openTexPixels = raw

	var released atomic.Int32
	img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}, func() {
		released.Add(1)
	})
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage: %v", err)
	}
	extImg := img.(*image11)

	// Test BOTH tightly-packed fast path (RowPitch == 17*4) and padded RowPitch (256).
	for _, pitch := range []uint32{17 * 4, 256} {
		fake.openTexRowPitch = pitch
		out := make([]byte, 17*9*4)
		if err := extImg.ReadPixels([]graphicsdriver.PixelsArgs{{
			Pixels: out,
			Region: image.Rect(0, 0, 17, 9),
		}}); err != nil {
			t.Fatalf("ReadPixels(pitch=%d): %v", pitch, err)
		}
		for px := 0; px < len(out); px += 4 {
			if out[px+0] != 30 || out[px+1] != 20 || out[px+2] != 10 || out[px+3] != 0xff {
				t.Fatalf("pitch=%d pixel %d = %v, want [30 20 10 255]", pitch, px/4, out[px:px+4])
			}
		}
	}
	if len(fake.createdStaging) != 2 || fake.createdStaging[0].Format != _DXGI_FORMAT_B8G8R8X8_UNORM {
		t.Fatalf("expected one-off staging texture with B8G8R8X8_UNORM, got %+v", fake.createdStaging)
	}

	// Dispose + End(Intermediate) -> creates event query + End + Flush.
	extImg.Dispose()
	fake.getDataHR = 1 // S_FALSE (not ready yet)
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End(Intermediate): %v", err)
	}
	if len(fake.getDataFlags) == 0 || fake.getDataFlags[0] != _D3D11_ASYNC_GETDATA_DONOTFLUSH {
		t.Fatalf("expected GetData with D3D11_ASYNC_GETDATA_DONOTFLUSH, got %v", fake.getDataFlags)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 {
		t.Fatalf("released before event query completed")
	}

	// Complete query (S_OK && done == 1) -> query, SRV, texture released + onRelease fires.
	fake.getDataHR = 0
	fake.getDataDone = 1
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases: %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 1 || fake.releasedQueries != 1 || fake.releasedSRVs != 1 {
		t.Fatalf("unexpected release state: cb=%d queries=%d srvs=%d", released.Load(), fake.releasedQueries, fake.releasedSRVs)
	}
}

func TestGraphics11ExternalCloseTimeoutAbandonsCOMButDrainsCallbacks(t *testing.T) {
	ensureFakeCOMStack()
	prevTimeout := closeExternalWaitTimeout
	closeExternalWaitTimeout = 15 * time.Millisecond
	t.Cleanup(func() { closeExternalWaitTimeout = prevTimeout })

	g, fake := newFakeGraphics11Ext(t, true)
	fake.fenceAutoEvent = false // simulate unsignaled producer fence -> WaitForSingleObject times out
	fake.fenceCompleted = 0

	var released atomic.Int32
	img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
		Handle:     0x1234,
		Fence:      0x5678,
		FenceValue: 1,
	}, func() {
		released.Add(1)
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	extImg := img.(*image11)
	if err := g.prepareExternalUse(extImg); err != nil {
		t.Fatalf("prepareExternalUse: %v", err)
	}

	err = g.Close()
	if err == nil {
		t.Fatalf("expected Close timeout error")
	}
	g.extDispatcher.Wait()
	if released.Load() != 1 {
		t.Fatalf("onRelease count = %d, want 1", released.Load())
	}
	if fake.releasedTextures != 0 || fake.releasedSRVs != 0 || fake.releasedFences != 0 {
		t.Fatalf("COM objects must be abandoned on unconfirmed Close timeout, got tex=%d srv=%d fence=%d", fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
	}
}

func TestGraphics11ExternalDisposeUnusedImmediateAndDeviceRemoved(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics11Ext(t, true)

	// 1. Unused external image disposes and fires onRelease immediately without End().
	var unusedReleased atomic.Int32
	unusedImg, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
		Handle: 0x1001,
		Fence:  0x2001,
	}, func() {
		unusedReleased.Add(1)
	})
	if err != nil {
		t.Fatalf("import unused: %v", err)
	}
	unusedImg.Dispose()
	g.extDispatcher.Wait()
	if unusedReleased.Load() != 1 || fake.releasedTextures != 1 || fake.releasedSRVs != 1 || fake.releasedFences != 1 {
		t.Fatalf("unused immediate release mismatch: cb=%d tex=%d srv=%d fence=%d", unusedReleased.Load(), fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
	}

	// 1b. Trim retires unstamped retired external entries once waitForGPUIdle confirms idle.
	var trimReleased atomic.Int32
	trimImg, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1003}, func() {
		trimReleased.Add(1)
	})
	if err != nil {
		t.Fatalf("import trim: %v", err)
	}
	if err := g.prepareExternalUse(trimImg.(*image11)); err != nil {
		t.Fatalf("prepareExternalUse trim: %v", err)
	}
	trimImg.Dispose() // unstamped (End has not run yet)
	fake.getDataHR = 0
	fake.getDataDone = 1
	if err := g.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	g.extDispatcher.Wait()
	if trimReleased.Load() != 1 || len(g.retiredExternal) != 0 {
		t.Fatalf("Trim did not retire unstamped external entry: cb=%d remaining=%d", trimReleased.Load(), len(g.retiredExternal))
	}

	// 2. retireFence.GetCompletedValue() == math.MaxUint64 latches device-removed error.
	usedImg, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1002}, nil)
	if err != nil {
		t.Fatalf("import used: %v", err)
	}
	if err := g.prepareExternalUse(usedImg.(*image11)); err != nil {
		t.Fatalf("prepareExternalUse: %v", err)
	}
	usedImg.Dispose()
	fake.fenceCompleted = 0
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End: %v", err)
	}
	fake.fenceCompleted = math.MaxUint64
	var dl deviceLostError
	if err := g.PollExternalReleases(); !errors.As(err, &dl) {
		t.Fatalf("expected deviceLostError on MaxUint64, got %v", err)
	}
	if g.extDeviceRemovedErr == nil {
		t.Fatalf("expected extDeviceRemovedErr to be latched")
	}
}

// --- D3D12 External Fake-COM Harness ---

type fake12FeatureCall struct {
	feature uint32
	size    uint32
	format  _DXGI_FORMAT
}

type fake12Ext struct {
	openResDesc     _D3D12_RESOURCE_DESC
	openResHR       uintptr
	openFenceHR     uintptr
	reuseResPtr     *_ID3D12Resource
	waitHR          uintptr
	signalHR        uintptr
	closeHR         uintptr
	deviceRemovedHR uintptr

	retireCompleted uint64
	frameCompleted  uint64
	fenceAutoEvent  bool

	// formatSupport1 is the Support1 bits CheckFeatureSupport reports of a format. It fails for
	// a format that is not there, as a device does for one it does not know.
	formatSupport1 map[_DXGI_FORMAT]uint32
	featureCalls   []fake12FeatureCall

	listOpen   bool
	events     []string
	barriers   []_D3D12_RESOURCE_BARRIER_Transition
	srvDescs   []_D3D12_SHADER_RESOURCE_VIEW_DESC
	srvResPtrs []uintptr
	fpDescs    []_D3D12_RESOURCE_DESC
	waitCalls  []uint64
	sigCalls   []struct {
		fence *_ID3D12Fence
		val   uint64
	}
	releasedRes   []*_ID3D12Resource
	releasedFence int

	readbackSrc  []byte
	readbackData map[*_ID3D12Resource][]byte
	keepAlive    []any
}

var (
	theFake12Ext     *fake12Ext
	fake12ExtOnce    sync.Once
	fake12ExtDevVtbl _ID3D12Device_Vtbl
	fake12ExtQVtbl   _ID3D12CommandQueue_Vtbl
	fake12ExtCLVtbl  _ID3D12GraphicsCommandList_Vtbl
	fake12ExtCAVtbl  _ID3D12CommandAllocator_Vtbl
	fake12ExtFncVtbl _ID3D12Fence_Vtbl
	fake12ExtResVtbl _ID3D12Resource_Vtbl
	fake12ExtHpVtbl  _ID3D12DescriptrHeap_Vtbl
	fake12ExtRSVtbl  _ID3D12RootSignature_Vtbl
	fake12ExtPSOVtbl _ID3D12PipelineState_Vtbl
)

func initFake12ExtVtbls() {
	f := func() *fake12Ext { return theFake12Ext }

	fake12ExtDevVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr { return 0 })
	fake12ExtDevVtbl.GetDeviceRemovedReason = syscall.NewCallback(func(this uintptr) uintptr {
		return f().deviceRemovedHR
	})
	fake12ExtDevVtbl.CheckFeatureSupport = syscall.NewCallback(func(this, feature uintptr, data *_D3D12_FEATURE_DATA_FORMAT_SUPPORT, size uintptr) uintptr {
		call := fake12FeatureCall{feature: uint32(feature), size: uint32(size)}
		// D3D12_FEATURE_FORMAT_SUPPORT is 3, and its data 12 bytes: anything else is not it.
		if feature != 3 || size != 12 || data == nil {
			f().featureCalls = append(f().featureCalls, call)
			return fakeE_INVALIDARG
		}
		call.format = data.Format
		f().featureCalls = append(f().featureCalls, call)
		support, ok := f().formatSupport1[data.Format]
		if !ok {
			return fakeE_FAIL
		}
		data.Support1 = _D3D12_FORMAT_SUPPORT1(support)
		data.Support2 = 0
		return 0
	})
	fake12ExtDevVtbl.OpenSharedHandle = syscall.NewCallback(func(this uintptr, h windows.Handle, riid *windows.GUID, out *unsafe.Pointer) uintptr {
		if riid != nil && *riid == _IID_ID3D12Fence {
			if f().openFenceHR != 0 {
				return f().openFenceHR
			}
			fn := &_ID3D12Fence{vtbl: &fake12ExtFncVtbl}
			f().keepAlive = append(f().keepAlive, fn)
			*out = unsafe.Pointer(fn)
			return 0
		}
		if f().openResHR != 0 {
			return f().openResHR
		}
		res := f().reuseResPtr
		if res == nil {
			res = &_ID3D12Resource{vtbl: &fake12ExtResVtbl}
			f().keepAlive = append(f().keepAlive, res)
		}
		*out = unsafe.Pointer(res)
		return 0
	})
	fake12ExtDevVtbl.CreateShaderResourceView = syscall.NewCallback(func(this uintptr, res *_ID3D12Resource, desc *_D3D12_SHADER_RESOURCE_VIEW_DESC, handle uintptr) uintptr {
		if desc != nil {
			f().srvDescs = append(f().srvDescs, *desc)
		}
		f().srvResPtrs = append(f().srvResPtrs, uintptr(unsafe.Pointer(res)))
		return 0
	})
	fake12ExtDevVtbl.CreateRenderTargetView = syscall.NewCallback(func(this, res, desc, handle uintptr) uintptr { return 0 })
	fake12ExtDevVtbl.CreateDescriptorHeap = syscall.NewCallback(func(this uintptr, desc *_D3D12_DESCRIPTOR_HEAP_DESC, riid *windows.GUID, out **_ID3D12DescriptorHeap) uintptr {
		h := &_ID3D12DescriptorHeap{vtbl: &fake12ExtHpVtbl}
		f().keepAlive = append(f().keepAlive, h)
		*out = h
		return 0
	})
	fake12ExtDevVtbl.CreateCommittedResource = syscall.NewCallback(func(this uintptr, hp *_D3D12_HEAP_PROPERTIES, hf uintptr, desc *_D3D12_RESOURCE_DESC, initState uintptr, cv *_D3D12_CLEAR_VALUE, riid *windows.GUID, out **_ID3D12Resource) uintptr {
		r := &_ID3D12Resource{vtbl: &fake12ExtResVtbl}
		buf := make([]byte, max(int(desc.Width), 64))
		f().readbackData[r] = buf
		f().keepAlive = append(f().keepAlive, r, buf)
		*out = r
		return 0
	})
	if is64bit {
		fake12ExtDevVtbl.GetCopyableFootprints = syscall.NewCallback(func(this uintptr, desc *_D3D12_RESOURCE_DESC, first, num, baseOff uintptr, layouts *_D3D12_PLACED_SUBRESOURCE_FOOTPRINT, numRows *uint32, rowSize, totalBytes *uint64) uintptr {
			f().fpDescs = append(f().fpDescs, *desc)
			rowBytes := desc.Width * 4
			pitch := (rowBytes + textureDataPitchAlignment - 1) &^ (textureDataPitchAlignment - 1)
			total := pitch*uint64(desc.Height-1) + rowBytes
			layouts.Offset = 0
			layouts.Footprint = _D3D12_SUBRESOURCE_FOOTPRINT{
				Format:   desc.Format,
				Width:    uint32(desc.Width),
				Height:   desc.Height,
				Depth:    1,
				RowPitch: uint32(pitch),
			}
			*numRows = desc.Height
			*rowSize = rowBytes
			*totalBytes = total
			return 0
		})
	} else {
		fake12ExtDevVtbl.GetCopyableFootprints = syscall.NewCallback(func(this uintptr, desc *_D3D12_RESOURCE_DESC, first, num, baseLo, baseHi uintptr, layouts *_D3D12_PLACED_SUBRESOURCE_FOOTPRINT, numRows *uint32, rowSize, totalBytes *uint64) uintptr {
			f().fpDescs = append(f().fpDescs, *desc)
			rowBytes := desc.Width * 4
			pitch := (rowBytes + textureDataPitchAlignment - 1) &^ (textureDataPitchAlignment - 1)
			total := pitch*uint64(desc.Height-1) + rowBytes
			layouts.Offset = 0
			layouts.Footprint = _D3D12_SUBRESOURCE_FOOTPRINT{
				Format:   desc.Format,
				Width:    uint32(desc.Width),
				Height:   desc.Height,
				Depth:    1,
				RowPitch: uint32(pitch),
			}
			*numRows = desc.Height
			*rowSize = rowBytes
			*totalBytes = total
			return 0
		})
	}

	fake12ExtHpVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr { return 0 })
	fake12ExtHpVtbl.GetCPUDescriptorHandleForHeapStart = syscall.NewCallback(func(this uintptr, out *_D3D12_CPU_DESCRIPTOR_HANDLE) uintptr {
		out.ptr = 0x10000
		return 0
	})
	fake12ExtHpVtbl.GetGPUDescriptorHandleForHeapStart = syscall.NewCallback(func(this uintptr, out *_D3D12_GPU_DESCRIPTOR_HANDLE) uintptr {
		out.ptr = 0x20000
		return 0
	})

	fake12ExtResVtbl.GetDesc = syscall.NewCallback(func(this uintptr, out *_D3D12_RESOURCE_DESC) uintptr {
		*out = f().openResDesc
		return uintptr(unsafe.Pointer(out))
	})
	fake12ExtResVtbl.Release = syscall.NewCallback(func(this *_ID3D12Resource) uintptr {
		f().releasedRes = append(f().releasedRes, this)
		return 0
	})
	fake12ExtResVtbl.Map = syscall.NewCallback(func(this *_ID3D12Resource, sub uintptr, rng *_D3D12_RANGE, out *unsafe.Pointer) uintptr {
		if data, ok := f().readbackData[this]; ok {
			*out = unsafe.Pointer(&data[0])
			return 0
		}
		return fakeE_FAIL
	})
	fake12ExtResVtbl.Unmap = syscall.NewCallback(func(this, sub, rng uintptr) uintptr { return 0 })
	fake12ExtResVtbl.GetGPUVirtualAddress = syscall.NewCallback(func(this uintptr) uintptr { return 0x40000000 })

	fake12ExtCLVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.Reset = syscall.NewCallback(func(this, alloc, pso uintptr) uintptr {
		f().listOpen = true
		f().events = append(f().events, "CL.Reset")
		return 0
	})
	fake12ExtCLVtbl.Close = syscall.NewCallback(func(this uintptr) uintptr {
		f().events = append(f().events, "CL.Close")
		if f().closeHR != 0 {
			return f().closeHR
		}
		f().listOpen = false
		return 0
	})
	fake12ExtCLVtbl.ResourceBarrier = syscall.NewCallback(func(this, n uintptr, p *_D3D12_RESOURCE_BARRIER_Transition) uintptr {
		f().events = append(f().events, "CL.ResourceBarrier")
		if n > 0 && p != nil {
			f().barriers = append(f().barriers, unsafe.Slice(p, int(n))...)
		}
		return 0
	})
	fake12ExtCLVtbl.CopyTextureRegion = syscall.NewCallback(func(this uintptr, dst *_D3D12_TEXTURE_COPY_LOCATION_PlacedFootPrint, dx, dy, dz uintptr, src *_D3D12_TEXTURE_COPY_LOCATION_SubresourceIndex, box *_D3D12_BOX) uintptr {
		f().events = append(f().events, "CL.CopyTextureRegion")
		if dst != nil && box != nil && len(f().readbackSrc) > 0 {
			if out, ok := f().readbackData[dst.pResource]; ok {
				pitch := int(dst.PlacedFootprint.Footprint.RowPitch)
				srcW := int(f().openResDesc.Width)
				w := int(box.right - box.left)
				h := int(box.bottom - box.top)
				for row := range h {
					sOff := (int(box.top)+row)*srcW*4 + int(box.left)*4
					dOff := row * pitch
					copy(out[dOff:dOff+w*4], f().readbackSrc[sOff:sOff+w*4])
				}
			}
		}
		return 0
	})
	fake12ExtCLVtbl.SetGraphicsRootSignature = syscall.NewCallback(func(this, rs uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.SetDescriptorHeaps = syscall.NewCallback(func(this, n, pp uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.IASetPrimitiveTopology = syscall.NewCallback(func(this, topo uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.SetPipelineState = syscall.NewCallback(func(this, ps uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.RSSetViewports = syscall.NewCallback(func(this, n, p uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.RSSetScissorRects = syscall.NewCallback(func(this, n, p uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.IASetVertexBuffers = syscall.NewCallback(func(this, slot, n, p uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.IASetIndexBuffer = syscall.NewCallback(func(this, p uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.OMSetRenderTargets = syscall.NewCallback(func(this, n, p, single, dsv uintptr) uintptr { return 0 })
	fake12ExtCLVtbl.DrawIndexedInstanced = syscall.NewCallback(func(this, a, b, c, d, e uintptr) uintptr {
		f().events = append(f().events, "CL.DrawIndexedInstanced")
		return 0
	})
	if is64bit {
		fake12ExtCLVtbl.SetGraphicsRootConstantBufferView = syscall.NewCallback(func(this, idx, addr uintptr) uintptr { return 0 })
		fake12ExtCLVtbl.SetGraphicsRootDescriptorTable = syscall.NewCallback(func(this, idx, h uintptr) uintptr { return 0 })
	} else {
		fake12ExtCLVtbl.SetGraphicsRootConstantBufferView = syscall.NewCallback(func(this, idx, lo, hi uintptr) uintptr { return 0 })
		fake12ExtCLVtbl.SetGraphicsRootDescriptorTable = syscall.NewCallback(func(this, idx, lo, hi uintptr) uintptr { return 0 })
	}

	fake12ExtCAVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr { return 0 })
	fake12ExtCAVtbl.Reset = syscall.NewCallback(func(this uintptr) uintptr { return 0 })

	fake12ExtQVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr { return 0 })
	fake12ExtQVtbl.ExecuteCommandLists = syscall.NewCallback(func(this, n, pp uintptr) uintptr {
		f().events = append(f().events, "Queue.ExecuteCommandLists")
		return 0
	})
	if is64bit {
		fake12ExtQVtbl.Signal = syscall.NewCallback(func(this uintptr, fence *_ID3D12Fence, val uintptr) uintptr {
			f().events = append(f().events, "Queue.Signal")
			f().sigCalls = append(f().sigCalls, struct {
				fence *_ID3D12Fence
				val   uint64
			}{fence: fence, val: uint64(val)})
			return f().signalHR
		})
		fake12ExtQVtbl.Wait = syscall.NewCallback(func(this uintptr, fence *_ID3D12Fence, val uintptr) uintptr {
			f().events = append(f().events, "Queue.Wait")
			f().waitCalls = append(f().waitCalls, uint64(val))
			return f().waitHR
		})
		fake12ExtFncVtbl.SetEventOnCompletion = syscall.NewCallback(func(this, val, ev uintptr) uintptr {
			if f().fenceAutoEvent {
				_ = windows.SetEvent(windows.Handle(ev))
			}
			return 0
		})
	} else {
		fake12ExtQVtbl.Signal = syscall.NewCallback(func(this uintptr, fence *_ID3D12Fence, lo, hi uintptr) uintptr {
			f().events = append(f().events, "Queue.Signal")
			f().sigCalls = append(f().sigCalls, struct {
				fence *_ID3D12Fence
				val   uint64
			}{fence: fence, val: uint64(lo) | (uint64(hi) << 32)})
			return f().signalHR
		})
		fake12ExtQVtbl.Wait = syscall.NewCallback(func(this uintptr, fence *_ID3D12Fence, lo, hi uintptr) uintptr {
			f().events = append(f().events, "Queue.Wait")
			f().waitCalls = append(f().waitCalls, uint64(lo)|(uint64(hi)<<32))
			return f().waitHR
		})
		fake12ExtFncVtbl.SetEventOnCompletion = syscall.NewCallback(func(this, lo, hi, ev uintptr) uintptr {
			if f().fenceAutoEvent {
				_ = windows.SetEvent(windows.Handle(ev))
			}
			return 0
		})
	}

	fake12ExtFncVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		f().releasedFence++
		return 0
	})
	fake12ExtFncVtbl.GetCompletedValue = syscall.NewCallback(func(this *_ID3D12Fence) uintptr {
		return uintptr(f().retireCompleted)
	})
	fake12ExtRSVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr { return 0 })
	fake12ExtPSOVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr { return 0 })
}

func newFakeGraphics12Ext(t *testing.T) (*graphics12, *fake12Ext) {
	t.Helper()
	fake12ExtOnce.Do(initFake12ExtVtbls)
	ensureFakeCOMStack()
	fake := &fake12Ext{
		openResDesc: _D3D12_RESOURCE_DESC{
			Dimension:        _D3D12_RESOURCE_DIMENSION_TEXTURE2D,
			Width:            17,
			Height:           9,
			DepthOrArraySize: 1,
			MipLevels:        1,
			Format:           _DXGI_FORMAT_B8G8R8A8_UNORM,
			SampleDesc:       _DXGI_SAMPLE_DESC{Count: 1},
			Flags:            _D3D12_RESOURCE_FLAG_NONE,
		},
		retireCompleted: 0,
		frameCompleted:  math.MaxUint64 - 1,
		fenceAutoEvent:  true,
		readbackData:    map[*_ID3D12Resource][]byte{},
	}
	theFake12Ext = fake
	t.Cleanup(func() { theFake12Ext = nil })

	ev, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}

	g := &graphics12{
		graphicsInfra:       &graphicsInfra{},
		device:              &_ID3D12Device{vtbl: &fake12ExtDevVtbl},
		commandQueue:        &_ID3D12CommandQueue{vtbl: &fake12ExtQVtbl},
		drawCommandList:     &_ID3D12GraphicsCommandList{vtbl: &fake12ExtCLVtbl},
		retireFence:         &_ID3D12Fence{vtbl: &fake12ExtFncVtbl},
		fenceWaitEvent:      ev,
		adapterLUID:         _LUID{LowPart: 0xAABBCCDD, HighPart: 7},
		prevBeginFrameIndex: -1,
		activeVertexBuffer:  _D3D12_VERTEX_BUFFER_VIEW{BufferLocation: 0x1000, SizeInBytes: 64, StrideInBytes: 16},
		activeIndexBuffer:   _D3D12_INDEX_BUFFER_VIEW{BufferLocation: 0x2000, SizeInBytes: 24, Format: _DXGI_FORMAT_R32_UINT},
	}
	g.rtvPool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_RTV, 32)
	g.dsvPool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_DSV, 32)
	g.pipelineStates.rootSignature = &_ID3D12RootSignature{vtbl: &fake12ExtRSVtbl}
	g.pipelineStates.shaderDescriptorHeap = &_ID3D12DescriptorHeap{vtbl: &fake12ExtHpVtbl}
	g.pipelineStates.shaderDescriptorSize = 32
	g.pipelineStates.shaderDescriptorCPUStart = _D3D12_CPU_DESCRIPTOR_HANDLE{ptr: 0x10000}
	g.pipelineStates.shaderDescriptorGPUStart = _D3D12_GPU_DESCRIPTOR_HANDLE{ptr: 0x20000}
	for i := range frameCount {
		g.drawCommandAllocators[i] = &_ID3D12CommandAllocator{vtbl: &fake12ExtCAVtbl}
		g.fences[i] = &_ID3D12Fence{vtbl: &fake12ExtFncVtbl}
	}
	t.Cleanup(func() {
		if g.fenceWaitEvent != 0 {
			_ = windows.CloseHandle(g.fenceWaitEvent)
			g.fenceWaitEvent = 0
		}
	})
	return g, fake
}

// newExternalD3DTextureImage imports a texture of one plane, as most of the tests here do.
func (g *graphics12) newExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	r, err := g.NewExternalD3DTextureImage(desc, onRelease)
	if err != nil {
		return nil, 0, 0, err
	}
	return r.Image, r.Width, r.Height, nil
}

func newFakeShader12Ext(g *graphics12) *shader12 {
	pso := &_ID3D12PipelineState{vtbl: &fake12ExtPSOVtbl}
	s := &shader12{
		graphics: g,
		pipelineStates: map[pipelineStateKey]*_ID3D12PipelineState{
			{
				blend:     graphicsdriver.BlendCopy,
				rtvFormat: _DXGI_FORMAT_R8G8B8A8_UNORM,
				dsvFormat: _DXGI_FORMAT_UNKNOWN,
			}: pso,
		},
	}
	return s
}

func TestGraphics12ExternalQueryAndValidation(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics12Ext(t)

	info := g.QueryD3DExternalInfo()
	if !info.Available || info.D3DVersion != 12 || !info.SupportsFence || !info.SupportsOpaqueSwizzle {
		t.Fatalf("unexpected D3D12 info: %+v", info)
	}
	if info.AdapterLUIDLow != 0xAABBCCDD || info.AdapterLUIDHigh != 7 {
		t.Fatalf("LUID mismatch: %+v", info)
	}
	if g.SubmitWouldWait() {
		t.Fatalf("SubmitWouldWait() = true, want false")
	}

	// DENY_SHADER_RESOURCE rejected.
	fake.openResDesc.Flags = _D3D12_RESOURCE_FLAG_DENY_SHADER_RESOURCE
	if _, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100}, nil); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("DENY_SHADER_RESOURCE: err = %v, want ErrUnsupported", err)
	}

	// Valid BGRA8 with Opaque: true -> Shader4ComponentMapping == 0x1A88.
	fake.openResDesc.Flags = _D3D12_RESOURCE_FLAG_NONE
	fake.openResDesc.Format = _DXGI_FORMAT_B8G8R8A8_UNORM
	img, w, h, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Opaque: true}, nil)
	if err != nil {
		t.Fatalf("import BGRA+Opaque: %v", err)
	}
	if w != 17 || h != 9 {
		t.Fatalf("dims = %dx%d, want 17x9", w, h)
	}
	im := img.(*image12)
	srvDesc := im.shaderResourceViewDesc()
	if srvDesc.Format != _DXGI_FORMAT_B8G8R8A8_UNORM || srvDesc.Shader4ComponentMapping != 0x1A88 {
		t.Fatalf("SRV desc = %+v, want Format=87 Mapping=0x1A88", srvDesc)
	}
	im.Dispose()
	g.extDispatcher.Wait()
}

func TestGraphics12ExternalSubmitOrderCommonRestoreWaitAndRetireFence(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics12Ext(t)

	var released atomic.Int32
	img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
		Handle:     0x100,
		Fence:      0x200,
		FenceValue: 99,
		Opaque:     true,
	}, func() {
		released.Add(1)
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	extImg := img.(*image12)
	dst := &image12{
		graphics: g,
		width:    17,
		height:   9,
		format:   graphicsdriver.PixelFormatRGBA8,
		texture:  &_ID3D12Resource{vtbl: &fake12ExtResVtbl},
		resState: _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE,
	}
	sh := newFakeShader12Ext(g)
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	srcs := [graphics.ShaderSrcImageCount]graphicsdriver.Image{extImg}
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 17, 9), IndexCount: 6}}
	if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err != nil {
		t.Fatalf("DrawTriangles: %v", err)
	}

	// Dispose mid-command-list BEFORE End(Intermediate)!
	extImg.Dispose()
	if len(g.disposedImages[g.frameIndex]) != 0 {
		t.Fatalf("external image must not be placed in disposedImages[frameIndex]")
	}

	// End(FlushModeIntermediate) must:
	// 1) transition external resource PSR -> COMMON before Close()
	// 2) Close()
	// 3) Queue.Wait(99) BEFORE ExecuteCommandLists
	// 4) ExecuteCommandLists
	// 5) Queue.Signal(retireFence, 1)
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End(Intermediate): %v", err)
	}

	// Verify exact barrier transitions: COMMON->PSR during draw, then PSR->COMMON restore.
	var extBarriers []_D3D12_RESOURCE_TRANSITION_BARRIER
	for _, b := range fake.barriers {
		if b.Transition.pResource != dst.texture {
			extBarriers = append(extBarriers, b.Transition)
		}
	}
	if len(extBarriers) != 2 ||
		extBarriers[0].StateBefore != _D3D12_RESOURCE_STATE_COMMON || extBarriers[0].StateAfter != _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE ||
		extBarriers[1].StateBefore != _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE || extBarriers[1].StateAfter != _D3D12_RESOURCE_STATE_COMMON {
		t.Fatalf("external barriers = %+v, want COMMON->PSR then PSR->COMMON", extBarriers)
	}

	// Verify event order: last ResourceBarrier < CL.Close < Queue.Wait < Queue.ExecuteCommandLists < Queue.Signal.
	idxBarrier := -1
	idxClose := -1
	idxWait := -1
	idxExec := -1
	idxSig := -1
	for i, ev := range fake.events {
		switch ev {
		case "CL.ResourceBarrier":
			idxBarrier = i
		case "CL.Close":
			idxClose = i
		case "Queue.Wait":
			idxWait = i
		case "Queue.ExecuteCommandLists":
			idxExec = i
		case "Queue.Signal":
			idxSig = i
		}
	}
	if !(idxBarrier >= 0 && idxBarrier < idxClose && idxClose < idxWait && idxWait < idxExec && idxExec < idxSig) {
		t.Fatalf("unexpected submit order %v (barrier=%d close=%d wait=%d exec=%d sig=%d)", fake.events, idxBarrier, idxClose, idxWait, idxExec, idxSig)
	}
	if !slices.Equal(fake.waitCalls, []uint64{99}) {
		t.Fatalf("waitCalls = %v, want [99]", fake.waitCalls)
	}

	// Not completed yet -> callback must NOT fire.
	fake.retireCompleted = 0
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases(pending): %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 || len(fake.releasedRes) != 0 {
		t.Fatalf("retired early: cb=%d res=%d", released.Load(), len(fake.releasedRes))
	}

	// Complete retireFence -> srvCache invalidated, COM released, callback fires!
	fake.retireCompleted = 1
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases(done): %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 1 || len(fake.releasedRes) != 1 || fake.releasedFence != 1 {
		t.Fatalf("unexpected retire counts: cb=%d res=%d fence=%d", released.Load(), len(fake.releasedRes), fake.releasedFence)
	}
	if len(g.pipelineStates.frames[g.frameIndex].srvCache) != 0 {
		t.Fatalf("srvCache should be invalidated after external retirement, got %d entries", len(g.pipelineStates.frames[g.frameIndex].srvCache))
	}
}

func TestGraphics12ExternalSRVTableKeyDistinctForSamePointerAndReadPixels(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics12Ext(t)

	// Force two imports to share the exact same COM pointer with different Opaque flags.
	sharedPtr := &_ID3D12Resource{vtbl: &fake12ExtResVtbl}
	fake.reuseResPtr = sharedPtr
	imgAlpha, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Opaque: false}, nil)
	if err != nil {
		t.Fatalf("import alpha: %v", err)
	}
	imgOpaque, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Opaque: true}, nil)
	if err != nil {
		t.Fatalf("import opaque: %v", err)
	}
	k1 := makeSRVTableKey([graphics.ShaderSrcImageCount]*image12{imgAlpha.(*image12)})
	k2 := makeSRVTableKey([graphics.ShaderSrcImageCount]*image12{imgOpaque.(*image12)})
	if k1 == k2 {
		t.Fatalf("srvTableKey collided for same pointer with Opaque=false vs Opaque=true")
	}

	// ReadPixels on external B8G8R8A8 + Opaque=true must pass Format=87, Flags=NONE and fixup BGRA->RGBA + A=255.
	raw := make([]byte, 17*9*4)
	for i := 0; i < len(raw); i += 4 {
		raw[i+0] = 17 // B
		raw[i+1] = 34 // G
		raw[i+2] = 51 // R
		raw[i+3] = 0  // A
	}
	fake.readbackSrc = raw
	fake.retireCompleted = 100

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	sub := make([]byte, 5*3*4)
	if err := imgOpaque.(*image12).ReadPixels([]graphicsdriver.PixelsArgs{{
		Pixels: sub,
		Region: image.Rect(12, 6, 17, 9),
	}}); err != nil {
		t.Fatalf("ReadPixels: %v", err)
	}
	if len(fake.fpDescs) != 1 || fake.fpDescs[0].Format != _DXGI_FORMAT_B8G8R8A8_UNORM || fake.fpDescs[0].Flags != _D3D12_RESOURCE_FLAG_NONE {
		t.Fatalf("footprint desc = %+v, want Format=87 Flags=NONE", fake.fpDescs)
	}
	wantPx := bytes.Repeat([]byte{51, 34, 17, 255}, 5*3)
	if !bytes.Equal(sub, wantPx) {
		t.Fatalf("ReadPixels got %v, want %v", sub[:8], wantPx[:8])
	}

	imgAlpha.Dispose()
	imgOpaque.Dispose()
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End: %v", err)
	}
	g.extDispatcher.Wait()
}

func TestGraphics12ExternalWaitFailureSkipsExecuteAndCloseTimeoutDrains(t *testing.T) {
	ensureFakeCOMStack()
	prevTimeout := closeExternalWaitTimeout
	closeExternalWaitTimeout = 15 * time.Millisecond
	t.Cleanup(func() { closeExternalWaitTimeout = prevTimeout })

	t.Run("WaitFailureSkipsExecute", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		fake.waitHR = fakeE_FAIL
		img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Fence: 0x200, FenceValue: 5}, nil)
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		g.recordExternalUse(img.(*image12))
		err = g.End(graphicsdriver.FlushModeIntermediate)
		if err == nil || g.lost == nil {
			t.Fatalf("expected Wait failure to lose device, err=%v lost=%v", err, g.lost)
		}
		if slices.Contains(fake.events, "Queue.ExecuteCommandLists") {
			t.Fatalf("ExecuteCommandLists must NOT run after Queue.Wait fails, events=%v", fake.events)
		}
	})

	t.Run("CloseTimeoutAbandonsCOMAndDrainsCallbacks", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		fake.fenceAutoEvent = false
		fake.retireCompleted = 0

		var released atomic.Int32
		img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Fence: 0x200, FenceValue: 1}, func() {
			released.Add(1)
		})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		g.recordExternalUse(img.(*image12))
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("End: %v", err)
		}
		// Close must time out cleanly without hanging, abandon COM, and deliver onRelease!
		if err := g.Close(); err == nil {
			t.Fatalf("expected Close timeout error")
		}
		g.extDispatcher.Wait()
		if released.Load() != 1 {
			t.Fatalf("onRelease count = %d, want 1", released.Load())
		}
		if len(fake.releasedRes) != 0 || fake.releasedFence != 0 {
			t.Fatalf("COM objects must be abandoned on Close timeout, got res=%d fence=%d", len(fake.releasedRes), fake.releasedFence)
		}
	})

	t.Run("CloseWithPendingUnsubmittedFenceWaitBeforeEndBoundsTimeout", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		fake.fenceAutoEvent = false
		fake.retireCompleted = 0

		var released atomic.Int32
		img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
			Handle:     0x100,
			Fence:      0x200,
			FenceValue: 7,
		}, func() {
			released.Add(1)
		})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		// Record external use with pending fence wait, then call Close() BEFORE End():
		// g.extWaitSubmitted is still false while g.pendingExtFenceWaits is non-empty.
		g.recordExternalUse(img.(*image12))
		if g.extWaitSubmitted || len(g.pendingExtFenceWaits) != 1 {
			t.Fatalf("unexpected pre-Close state: extWaitSubmitted=%v pending=%d", g.extWaitSubmitted, len(g.pendingExtFenceWaits))
		}
		if err := g.Close(); err == nil {
			t.Fatalf("expected bounded Close timeout error")
		}
		g.extDispatcher.Wait()
		if released.Load() != 1 {
			t.Fatalf("onRelease count = %d, want 1", released.Load())
		}
		if !slices.Equal(fake.waitCalls, []uint64{7}) {
			t.Fatalf("waitCalls = %v, want [7]", fake.waitCalls)
		}
		if len(fake.releasedRes) != 0 || fake.releasedFence != 0 {
			t.Fatalf("COM objects must be abandoned on Close timeout, got res=%d fence=%d", len(fake.releasedRes), fake.releasedFence)
		}
	})
}

func TestGraphics12ExternalPostPresentIdleDeallocateAndDeviceRemoved(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics12Ext(t)

	var released atomic.Int32
	img, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
		Handle: 0x100,
		Opaque: true,
	}, func() {
		released.Add(1)
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	extImg := img.(*image12)
	dst := &image12{
		graphics: g,
		width:    17,
		height:   9,
		format:   graphicsdriver.PixelFormatRGBA8,
		texture:  &_ID3D12Resource{vtbl: &fake12ExtResVtbl},
		resState: _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE,
	}
	sh := newFakeShader12Ext(g)
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)

	// Frame 1: draw external image and End(FlushModePresent).
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin frame 1: %v", err)
	}
	srcs := [graphics.ShaderSrcImageCount]graphicsdriver.Image{extImg}
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 17, 9), IndexCount: 6}}
	if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err != nil {
		t.Fatalf("DrawTriangles: %v", err)
	}
	fake.retireCompleted = 10 // allow moveToNextFrame fence wait if needed
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End(Present): %v", err)
	}
	if g.retireSerial != 1 {
		t.Fatalf("retireSerial after frame 1 = %d, want 1", g.retireSerial)
	}

	// Idle drain: Begin -> Dispose -> End(FlushModeIntermediate) while retireFence is still 0.
	fake.retireCompleted = 0
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin idle: %v", err)
	}
	extImg.Dispose()
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End(Intermediate): %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 {
		t.Fatalf("retired before retireFence reached 1")
	}

	// Retire once dedicated retireFence reaches 1 (no Present needed!).
	fake.retireCompleted = 1
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases: %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 1 || len(fake.releasedRes) != 1 {
		t.Fatalf("post-present idle retire failed: cb=%d res=%d", released.Load(), len(fake.releasedRes))
	}

	// Verify retireFence == MaxUint64 latches device lost.
	img2, _, _, err := g.newExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x101}, nil)
	if err != nil {
		t.Fatalf("import 2: %v", err)
	}
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin 2: %v", err)
	}
	g.recordExternalUse(img2.(*image12))
	img2.Dispose()
	fake.retireCompleted = 0
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End 2: %v", err)
	}
	fake.retireCompleted = math.MaxUint64
	if err := g.PollExternalReleases(); err == nil || g.lost == nil {
		t.Fatalf("expected MaxUint64 to lose device, err=%v lost=%v", err, g.lost)
	}
}

// --- NV12 ---

const fakeE_INVALIDARG = 0x80070057

// nv12FenceDone is a fence value past every serial these tests signal: the GPU is done.
const nv12FenceDone = 1 << 20

// nv12Formats are the formats a device must support for NV12 textures to be sampled: the format
// itself as a texture, and those its Y and chroma planes are viewed with as shader resources.
var nv12Formats = []_DXGI_FORMAT{_DXGI_FORMAT_NV12, _DXGI_FORMAT_R8_UNORM, _DXGI_FORMAT_R8G8_UNORM}

func TestNV12Constants(t *testing.T) {
	if _DXGI_FORMAT_R8G8_UNORM != 49 || _DXGI_FORMAT_R8_UNORM != 61 || _DXGI_FORMAT_NV12 != 103 {
		t.Fatalf("DXGI formats = R8G8 %d, R8 %d, NV12 %d, want 49, 61, 103", _DXGI_FORMAT_R8G8_UNORM, _DXGI_FORMAT_R8_UNORM, _DXGI_FORMAT_NV12)
	}
	if graphicsdriver.DXGIFormatNV12 != uint32(_DXGI_FORMAT_NV12) {
		t.Fatalf("graphicsdriver.DXGIFormatNV12 = %d, want %d", graphicsdriver.DXGIFormatNV12, _DXGI_FORMAT_NV12)
	}
	if _D3D11_FORMAT_SUPPORT_TEXTURE2D != 0x20 || _D3D11_FORMAT_SUPPORT_SHADER_LOAD != 0x100 {
		t.Fatalf("D3D11_FORMAT_SUPPORT bits = %#x, %#x, want 0x20, 0x100", _D3D11_FORMAT_SUPPORT_TEXTURE2D, _D3D11_FORMAT_SUPPORT_SHADER_LOAD)
	}
	// D3D12_FEATURE: D3D12_OPTIONS (0), ARCHITECTURE (1), FEATURE_LEVELS (2), FORMAT_SUPPORT (3).
	if _D3D12_FEATURE_FORMAT_SUPPORT != 3 {
		t.Fatalf("D3D12_FEATURE_FORMAT_SUPPORT = %d, want 3", _D3D12_FEATURE_FORMAT_SUPPORT)
	}
	if _D3D12_FORMAT_SUPPORT1_TEXTURE2D != 0x20 || _D3D12_FORMAT_SUPPORT1_SHADER_LOAD != 0x100 {
		t.Fatalf("D3D12_FORMAT_SUPPORT1 bits = %#x, %#x, want 0x20, 0x100", _D3D12_FORMAT_SUPPORT1_TEXTURE2D, _D3D12_FORMAT_SUPPORT1_SHADER_LOAD)
	}
	var data _D3D12_FEATURE_DATA_FORMAT_SUPPORT
	if unsafe.Sizeof(data) != 12 || unsafe.Offsetof(data.Format) != 0 || unsafe.Offsetof(data.Support1) != 4 || unsafe.Offsetof(data.Support2) != 8 {
		t.Fatalf("D3D12_FEATURE_DATA_FORMAT_SUPPORT layout: size %d, offsets %d, %d, %d, want 12 and 0, 4, 8",
			unsafe.Sizeof(data), unsafe.Offsetof(data.Format), unsafe.Offsetof(data.Support1), unsafe.Offsetof(data.Support2))
	}
	// CheckFormatSupport is the 30th method of ID3D11Device, and CheckFeatureSupport the 14th of
	// ID3D12Device: each after IUnknown's three, and the second after ID3D12Object's four more.
	ptr := unsafe.Sizeof(uintptr(0))
	if got := unsafe.Offsetof(_ID3D11Device_Vtbl{}.CheckFormatSupport) / ptr; got != 29 {
		t.Fatalf("ID3D11Device::CheckFormatSupport is vtable slot %d, want 29", got)
	}
	if got := unsafe.Offsetof(_ID3D12Device_Vtbl{}.CheckFeatureSupport) / ptr; got != 13 {
		t.Fatalf("ID3D12Device::CheckFeatureSupport is vtable slot %d, want 13", got)
	}
}

// nv12ProbeCases are devices by what they report of the formats of nv12Formats, in that order: a
// negative value is a format the device does not know. The bits are those of both D3D11 and D3D12.
var nv12ProbeCases = []struct {
	name    string
	support [3]int64
	want    bool
}{
	{name: "All", support: [3]int64{0x20, 0x100, 0x100}, want: true},
	{name: "AllAndMore", support: [3]int64{0x7fffffff, 0x7fffffff, 0x7fffffff}, want: true},
	{name: "NV12Unknown", support: [3]int64{-1, 0x100, 0x100}},
	{name: "NV12NotATexture2D", support: [3]int64{0x100, 0x100, 0x100}},
	{name: "R8Unknown", support: [3]int64{0x20, -1, 0x100}},
	{name: "R8NotLoadable", support: [3]int64{0x20, 0x20, 0x100}},
	{name: "R8G8Unknown", support: [3]int64{0x20, 0x100, -1}},
	{name: "R8G8NotLoadable", support: [3]int64{0x20, 0x100, 0x20}},
	{name: "Nothing", support: [3]int64{0, 0, 0}},
}

func nv12ProbeSupport(support [3]int64) map[_DXGI_FORMAT]uint32 {
	m := map[_DXGI_FORMAT]uint32{}
	for i, f := range nv12Formats {
		if support[i] >= 0 {
			m[f] = uint32(support[i])
		}
	}
	return m
}

// nv12TextureDesc11 is an NV12 texture as a decoder shares it.
func nv12TextureDesc11(width, height uint32) _D3D11_TEXTURE2D_DESC {
	return _D3D11_TEXTURE2D_DESC{
		Width:      width,
		Height:     height,
		MipLevels:  1,
		ArraySize:  1,
		Format:     _DXGI_FORMAT_NV12,
		SampleDesc: _DXGI_SAMPLE_DESC{Count: 1},
		Usage:      _D3D11_USAGE_DEFAULT,
		BindFlags:  uint32(_D3D11_BIND_SHADER_RESOURCE),
		MiscFlags:  uint32(_D3D11_RESOURCE_MISC_SHARED | _D3D11_RESOURCE_MISC_SHARED_NTHANDLE),
	}
}

func TestGraphics11NV12ProbeAndQueryInfo(t *testing.T) {
	ensureFakeCOMStack()

	for _, tc := range nv12ProbeCases {
		t.Run(tc.name, func(t *testing.T) {
			g, fake := newFakeGraphics11Ext(t, true)
			fake.formatSupport = nv12ProbeSupport(tc.support)

			if got := g.probeNV12Support(); got != tc.want {
				t.Fatalf("probeNV12Support() = %v, want %v", got, tc.want)
			}
			// Each format that is asked about is one of the three, and NV12 itself is the first.
			if len(fake.formatSupportCalls) == 0 || fake.formatSupportCalls[0] != _DXGI_FORMAT_NV12 {
				t.Fatalf("CheckFormatSupport calls = %v, want NV12 first", fake.formatSupportCalls)
			}
			for _, f := range fake.formatSupportCalls {
				if !slices.Contains(nv12Formats, f) {
					t.Fatalf("CheckFormatSupport(%d) is none of %v", f, nv12Formats)
				}
			}
			if tc.want && !slices.Equal(fake.formatSupportCalls, nv12Formats) {
				t.Fatalf("CheckFormatSupport calls = %v, want %v", fake.formatSupportCalls, nv12Formats)
			}

			// NV12 is advertised when the probe found it, after the single-plane formats.
			g.supportsNV12 = g.probeNV12Support()
			want := []uint32{87, 88, 28}
			if tc.want {
				want = append(want, 103)
			}
			if info := g.QueryD3DExternalInfo(); !slices.Equal(info.DXGIFormats, want) {
				t.Fatalf("DXGIFormats = %v, want %v", info.DXGIFormats, want)
			}
		})
	}

	t.Run("NoDevice", func(t *testing.T) {
		g := &graphics11{}
		if g.probeNV12Support() {
			t.Fatalf("probeNV12Support() without a device = true")
		}
	})
}

func TestGraphics11NV12ImportValidation(t *testing.T) {
	ensureFakeCOMStack()

	// rejected imports the texture and wants it refused, with nothing left of it.
	rejected := func(t *testing.T, g *graphics11, fake *fake11Ext, desc graphicsdriver.D3DSharedTextureDesc, wantUnsupported bool) {
		t.Helper()
		var released atomic.Int32
		r, err := g.NewExternalD3DTextureImage(desc, func() { released.Add(1) })
		if err == nil {
			t.Fatalf("import succeeded: %+v", r)
		}
		if got := errors.Is(err, errors.ErrUnsupported); got != wantUnsupported {
			t.Fatalf("errors.Is(%v, ErrUnsupported) = %v, want %v", err, got, wantUnsupported)
		}
		if r.Image != nil || r.UVImage != nil {
			t.Fatalf("rejected import returned images: %+v", r)
		}
		if fake.releasedTextures != 1 {
			t.Fatalf("releasedTextures = %d, want 1", fake.releasedTextures)
		}
		if created := len(fake.srvDescs); fake.releasedSRVs != created {
			t.Fatalf("releasedSRVs = %d, want the %d created", fake.releasedSRVs, created)
		}
		if len(g.liveExternal) != 0 {
			t.Fatalf("liveExternal has %d records after a rejected import", len(g.liveExternal))
		}
		// The caller keeps what it gave: onRelease is for an import that succeeded.
		g.extDispatcher.Wait()
		if released.Load() != 0 {
			t.Fatalf("onRelease ran %d times for a rejected import", released.Load())
		}
	}
	handle := graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}

	t.Run("DeviceWithoutNV12", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		rejected(t, g, fake, handle, true)
		if len(fake.srvDescs) != 0 {
			t.Fatalf("views created for an unsupported format: %+v", fake.srvDescs)
		}
	})

	for _, size := range [][2]uint32{{17, 8}, {16, 9}, {17, 9}, {1, 2}, {2, 1}} {
		t.Run("OddSize", func(t *testing.T) {
			g, fake := newFakeGraphics11Ext(t, true)
			g.supportsNV12 = true
			fake.openTexDesc = nv12TextureDesc11(size[0], size[1])
			rejected(t, g, fake, handle, false)
			if len(fake.srvDescs) != 0 {
				t.Fatalf("%dx%d: views created: %+v", size[0], size[1], fake.srvDescs)
			}
		})
	}

	t.Run("ArraySize", func(t *testing.T) {
		// A decoder's pool is a texture array, of which a slice would have to be chosen.
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.openTexDesc.ArraySize = 4
		rejected(t, g, fake, handle, false)
	})

	t.Run("Multisampled", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.openTexDesc.SampleDesc.Count = 4
		rejected(t, g, fake, handle, false)
	})

	t.Run("NoMipLevels", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.openTexDesc.MipLevels = 0
		rejected(t, g, fake, handle, false)
	})

	t.Run("NotAShaderResource", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.openTexDesc.BindFlags = uint32(_D3D11_BIND_RENDER_TARGET)
		rejected(t, g, fake, handle, true)
	})

	t.Run("KeyedMutex", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.openTexDesc.MiscFlags |= uint32(_D3D11_RESOURCE_MISC_SHARED_KEYEDMUTEX)
		rejected(t, g, fake, handle, true)
	})

	t.Run("YViewFails", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.srvFailCall = 1
		rejected(t, g, fake, handle, false)
		if fake.srvCalls != 1 {
			t.Fatalf("CreateShaderResourceView calls = %d, want 1", fake.srvCalls)
		}
	})

	t.Run("UVViewFailsAndYViewIsReleased", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.srvFailCall = 2
		rejected(t, g, fake, handle, false)
		if fake.srvCalls != 2 || len(fake.srvDescs) != 1 || fake.srvDescs[0].Format != _DXGI_FORMAT_R8_UNORM {
			t.Fatalf("CreateShaderResourceView calls = %d, created %+v, want the Y view alone", fake.srvCalls, fake.srvDescs)
		}
		if fake.releasedSRVs != 1 {
			t.Fatalf("releasedSRVs = %d, want the Y view released", fake.releasedSRVs)
		}
	})

	t.Run("FenceFailsAndBothViewsAreReleased", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.openFenceHR = fakeE_FAIL
		rejected(t, g, fake, graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234, Fence: 0x5678, FenceValue: 1}, false)
		if len(fake.srvDescs) != 2 || fake.releasedSRVs != 2 {
			t.Fatalf("created %d views and released %d, want 2 and 2", len(fake.srvDescs), fake.releasedSRVs)
		}
	})

	t.Run("OpaqueIsIgnored", func(t *testing.T) {
		// Opaque is refused for the single-plane formats that have alpha, as D3D11 cannot
		// swizzle. NV12 has none.
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234, Opaque: true}, nil)
		if err != nil {
			t.Fatalf("NV12 with Opaque: %v", err)
		}
		for _, img := range []graphicsdriver.Image{r.Image, r.UVImage} {
			if im := img.(*image11); im.forceOpaque || im.swapRB {
				t.Fatalf("plane has forceOpaque=%v swapRB=%v, want neither", im.forceOpaque, im.swapRB)
			}
		}
		r.Image.Dispose()
		r.UVImage.Dispose()
		g.extDispatcher.Wait()
	})

	t.Run("SmallestSize", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(2, 2)
		r, err := g.NewExternalD3DTextureImage(handle, nil)
		if err != nil {
			t.Fatalf("2x2 NV12: %v", err)
		}
		if r.Width != 2 || r.Height != 2 || r.UVWidth != 1 || r.UVHeight != 1 {
			t.Fatalf("sizes = %dx%d and %dx%d, want 2x2 and 1x1", r.Width, r.Height, r.UVWidth, r.UVHeight)
		}
		r.Image.Dispose()
		r.UVImage.Dispose()
		g.extDispatcher.Wait()
	})
}

func TestGraphics11NV12PlanesShareOneRecord(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics11Ext(t, true)
	g.supportsNV12 = true
	fake.openTexDesc = nv12TextureDesc11(16, 8)
	fake.openTexDesc.MipLevels = 3

	var released atomic.Int32
	r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
		Handle:     0x1234,
		Fence:      0x5678,
		FenceValue: 42,
	}, func() {
		released.Add(1)
	})
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage: %v", err)
	}
	if r.Width != 16 || r.Height != 8 || r.UVWidth != 8 || r.UVHeight != 4 {
		t.Fatalf("sizes = %dx%d and %dx%d, want 16x8 and 8x4", r.Width, r.Height, r.UVWidth, r.UVHeight)
	}
	// A texture says nothing of its matrix or range: they are the caller's, or the defaults.
	if r.YUVMatrix != 0 || r.YUVRange != 0 {
		t.Fatalf("YUVMatrix = %d, YUVRange = %d, want the defaults", r.YUVMatrix, r.YUVRange)
	}
	yImg, uvImg := r.Image.(*image11), r.UVImage.(*image11)

	// Two views of the one texture, told apart by their formats, each of its first mip level.
	if len(fake.srvDescs) != 2 || fake.srvResPtrs[0] != fake.srvResPtrs[1] || fake.srvResPtrs[0] != unsafe.Pointer(yImg.texture) {
		t.Fatalf("views = %+v of %v, want two of the imported texture", fake.srvDescs, fake.srvResPtrs)
	}
	for i, want := range []_DXGI_FORMAT{_DXGI_FORMAT_R8_UNORM, _DXGI_FORMAT_R8G8_UNORM} {
		d := fake.srvDescs[i]
		if d.Format != want || d.ViewDimension != _D3D11_SRV_DIMENSION_TEXTURE2D || d.Texture2D.MostDetailedMip != 0 || d.Texture2D.MipLevels != 1 {
			t.Fatalf("view %d = %+v, want a TEXTURE2D view of format %d and one mip level", i, d, want)
		}
	}
	if yImg.dxgiFormat != _DXGI_FORMAT_R8_UNORM || uvImg.dxgiFormat != _DXGI_FORMAT_R8G8_UNORM {
		t.Fatalf("plane formats = %d, %d, want R8_UNORM, R8G8_UNORM", yImg.dxgiFormat, uvImg.dxgiFormat)
	}
	if yImg.shaderResourceView == nil || uvImg.shaderResourceView == nil || yImg.shaderResourceView == uvImg.shaderResourceView {
		t.Fatalf("planes need a view each: %p, %p", yImg.shaderResourceView, uvImg.shaderResourceView)
	}
	for name, im := range map[string]*image11{"Y": yImg, "UV": uvImg} {
		if !im.external || !im.nv12Plane {
			t.Fatalf("%s: external=%v nv12Plane=%v, want both", name, im.external, im.nv12Plane)
		}
	}
	if w, h := yImg.internalSize(); w != 16 || h != 8 {
		t.Fatalf("Y internal size = %dx%d, want 16x8", w, h)
	}
	if w, h := uvImg.internalSize(); w != 8 || h != 4 {
		t.Fatalf("UV internal size = %dx%d, want 8x4", w, h)
	}

	// One record for both, which owns the texture, the views and the fence.
	rec := yImg.ext
	if rec == nil || uvImg.ext != rec {
		t.Fatalf("planes have records %p and %p, want one", yImg.ext, uvImg.ext)
	}
	if rec.planeRefs != 2 || rec.srvY != yImg.shaderResourceView || rec.srvUV != uvImg.shaderResourceView || !rec.waitPending {
		t.Fatalf("record = %+v, want planeRefs 2, both views and a pending wait", rec)
	}
	if len(g.liveExternal) != 1 {
		t.Fatalf("liveExternal has %d records, want 1", len(g.liveExternal))
	}

	// A plane is sampled, and nothing else.
	for name, im := range map[string]*image11{"Y": yImg, "UV": uvImg} {
		w, h := im.width, im.height
		err := im.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4*w*h), Region: image.Rect(0, 0, w, h)}})
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("%s: ReadPixels = %v, want ErrUnsupported", name, err)
		}
		if err := im.WritePixels(nil); err == nil {
			t.Fatalf("%s: WritePixels succeeded", name)
		}
	}
	if len(fake.createdStaging) != 0 || len(fake.fenceCalls) != 0 || rec.everUsed {
		t.Fatalf("a refused ReadPixels used the texture: staging=%d fenceCalls=%v everUsed=%v", len(fake.createdStaging), fake.fenceCalls, rec.everUsed)
	}

	dst := &image11{
		graphics: g,
		width:    16,
		height:   8,
		texture:  &_ID3D11Texture2D{vtbl: &fake11ExtTexVtbl},
	}
	sh := newFakeShader11Ext(g)
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 8), IndexCount: 6}}
	draw := func(srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image) {
		t.Helper()
		if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err != nil {
			t.Fatalf("DrawTriangles: %v", err)
		}
	}

	// Both planes in one draw, twice: the fence is waited for once, whichever plane comes first.
	draw([graphics.ShaderSrcImageCount]graphicsdriver.Image{yImg, uvImg})
	draw([graphics.ShaderSrcImageCount]graphicsdriver.Image{yImg, uvImg})
	if len(fake.fenceCalls) != 1 || fake.fenceCalls[0].op != "Wait" || fake.fenceCalls[0].value != 42 {
		t.Fatalf("fenceCalls = %+v, want a single Wait(42)", fake.fenceCalls)
	}
	var bound *fake11PSSetSRVCall
	for i := range fake.psSRVCalls {
		if c := &fake.psSRVCalls[i]; len(c.views) >= 2 && c.views[0] != nil {
			bound = c
		}
	}
	if bound == nil || bound.startSlot != 0 || bound.views[0] != rec.srvY || bound.views[1] != rec.srvUV {
		t.Fatalf("PSSetShaderResources calls = %+v, want the Y view in slot 0 and the UV view in slot 1", fake.psSRVCalls)
	}
	if err := g.DrawTriangles(uvImg, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err == nil {
		t.Fatalf("DrawTriangles into a plane succeeded")
	}

	// The Y plane goes first, and takes its view out of the pipeline. The record stays, with the
	// texture and both views, for the UV plane.
	unbinds := len(fake.psSRVCalls)
	yImg.Dispose()
	yImg.Dispose()
	if rec.planeRefs != 1 || len(g.liveExternal) != 1 || len(g.retiredExternal) != 0 {
		t.Fatalf("after Y: planeRefs=%d live=%d retired=%d, want 1, 1, 0", rec.planeRefs, len(g.liveExternal), len(g.retiredExternal))
	}
	if len(fake.psSRVCalls) != unbinds+1 {
		t.Fatalf("PSSetShaderResources calls after the Y plane = %d, want one unbind", len(fake.psSRVCalls)-unbinds)
	}
	if last := fake.psSRVCalls[len(fake.psSRVCalls)-1]; len(last.views) != graphics.ShaderSrcImageCount || slices.ContainsFunc(last.views, func(v *_ID3D11ShaderResourceView) bool { return v != nil }) {
		t.Fatalf("unbind = %+v, want %d nil views", last, graphics.ShaderSrcImageCount)
	}
	fake.fenceCompleted = nv12FenceDone
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End: %v", err)
	}
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases: %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 || fake.releasedTextures != 0 || fake.releasedSRVs != 0 || fake.releasedFences != 0 {
		t.Fatalf("released with a plane alive: cb=%d tex=%d srv=%d fence=%d", released.Load(), fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
	}

	// The UV plane is still drawn, without another wait.
	draw([graphics.ShaderSrcImageCount]graphicsdriver.Image{uvImg})
	if len(fake.fenceCalls) != 2 || fake.fenceCalls[1].op != "Signal" {
		t.Fatalf("fenceCalls = %+v, want the Wait and the Signal of End", fake.fenceCalls)
	}

	// The last plane retires the record: once the GPU is done, everything goes, once.
	fake.fenceCompleted = 0
	uvImg.Dispose()
	if rec.planeRefs != 0 || len(g.liveExternal) != 0 || len(g.retiredExternal) != 1 {
		t.Fatalf("after UV: planeRefs=%d live=%d retired=%d, want 0, 0, 1", rec.planeRefs, len(g.liveExternal), len(g.retiredExternal))
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End: %v", err)
	}
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases(pending): %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 || fake.releasedTextures != 0 || fake.releasedSRVs != 0 {
		t.Fatalf("released before the GPU was done: cb=%d tex=%d srv=%d", released.Load(), fake.releasedTextures, fake.releasedSRVs)
	}
	fake.fenceCompleted = nv12FenceDone
	for range 2 {
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases(done): %v", err)
		}
	}
	g.extDispatcher.Wait()
	if released.Load() != 1 || fake.releasedTextures != 1 || fake.releasedSRVs != 2 || fake.releasedFences != 1 {
		t.Fatalf("release counts: cb=%d tex=%d srv=%d fence=%d, want 1, 1, 2, 1", released.Load(), fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
	}
	if len(g.retiredExternal) != 0 {
		t.Fatalf("retiredExternal has %d records left", len(g.retiredExternal))
	}
}

func TestGraphics11NV12UnusedPlanesAndClose(t *testing.T) {
	ensureFakeCOMStack()

	t.Run("UnusedReleasesWithTheLastPlane", func(t *testing.T) {
		for _, uvFirst := range []bool{false, true} {
			g, fake := newFakeGraphics11Ext(t, true)
			g.supportsNV12 = true
			fake.openTexDesc = nv12TextureDesc11(16, 8)
			var released atomic.Int32
			r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234, Fence: 0x5678, FenceValue: 3}, func() { released.Add(1) })
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			first, last := r.Image, r.UVImage
			if uvFirst {
				first, last = last, first
			}
			first.Dispose()
			g.extDispatcher.Wait()
			if released.Load() != 0 || fake.releasedTextures != 0 || fake.releasedSRVs != 0 || fake.releasedFences != 0 {
				t.Fatalf("uvFirst=%v: released with a plane alive: cb=%d tex=%d srv=%d fence=%d", uvFirst, released.Load(), fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
			}
			last.Dispose()
			g.extDispatcher.Wait()
			if released.Load() != 1 || fake.releasedTextures != 1 || fake.releasedSRVs != 2 || fake.releasedFences != 1 {
				t.Fatalf("uvFirst=%v: release counts: cb=%d tex=%d srv=%d fence=%d, want 1, 1, 2, 1", uvFirst, released.Load(), fake.releasedTextures, fake.releasedSRVs, fake.releasedFences)
			}
			if len(fake.fenceCalls) != 0 {
				t.Fatalf("uvFirst=%v: an unused texture needs no fence: %+v", uvFirst, fake.fenceCalls)
			}
		}
	})

	t.Run("CloseReleasesLivePlanesOnce", func(t *testing.T) {
		g, fake := newFakeGraphics11Ext(t, true)
		g.supportsNV12 = true
		fake.openTexDesc = nv12TextureDesc11(16, 8)
		fake.fenceCompleted = nv12FenceDone
		var released atomic.Int32
		r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}, func() { released.Add(1) })
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if err := g.prepareExternalUse(r.UVImage.(*image11)); err != nil {
			t.Fatalf("prepareExternalUse: %v", err)
		}
		// One plane is disposed and the other is not when the driver closes.
		r.Image.Dispose()
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		g.extDispatcher.Wait()
		if released.Load() != 1 || fake.releasedTextures != 1 || fake.releasedSRVs != 2 {
			t.Fatalf("release counts: cb=%d tex=%d srv=%d, want 1, 1, 2", released.Load(), fake.releasedTextures, fake.releasedSRVs)
		}
		// Disposing what is left of a closed driver's image is harmless.
		r.UVImage.Dispose()
		g.extDispatcher.Wait()
		if released.Load() != 1 || fake.releasedTextures != 1 || fake.releasedSRVs != 2 {
			t.Fatalf("after a late Dispose: cb=%d tex=%d srv=%d, want 1, 1, 2", released.Load(), fake.releasedTextures, fake.releasedSRVs)
		}
	})
}

// nv12ResourceDesc12 is an NV12 texture as a decoder shares it.
func nv12ResourceDesc12(width uint64, height uint32) _D3D12_RESOURCE_DESC {
	return _D3D12_RESOURCE_DESC{
		Dimension:        _D3D12_RESOURCE_DIMENSION_TEXTURE2D,
		Width:            width,
		Height:           height,
		DepthOrArraySize: 1,
		MipLevels:        1,
		Format:           _DXGI_FORMAT_NV12,
		SampleDesc:       _DXGI_SAMPLE_DESC{Count: 1},
		Flags:            _D3D12_RESOURCE_FLAG_NONE,
	}
}

func TestGraphics12NV12ProbeAndQueryInfo(t *testing.T) {
	ensureFakeCOMStack()

	for _, tc := range nv12ProbeCases {
		t.Run(tc.name, func(t *testing.T) {
			g, fake := newFakeGraphics12Ext(t)
			fake.formatSupport1 = nv12ProbeSupport(tc.support)

			if got := g.probeNV12Support(); got != tc.want {
				t.Fatalf("probeNV12Support() = %v, want %v", got, tc.want)
			}
			// Each call is D3D12_FEATURE_FORMAT_SUPPORT (3) with its 12 bytes of data, about one
			// of the three formats, of which NV12 itself is the first.
			if len(fake.featureCalls) == 0 || fake.featureCalls[0].format != _DXGI_FORMAT_NV12 {
				t.Fatalf("CheckFeatureSupport calls = %+v, want NV12 first", fake.featureCalls)
			}
			var asked []_DXGI_FORMAT
			for _, c := range fake.featureCalls {
				if c.feature != 3 || c.size != 12 || !slices.Contains(nv12Formats, c.format) {
					t.Fatalf("CheckFeatureSupport call = %+v, want feature 3, size 12 and one of %v", c, nv12Formats)
				}
				asked = append(asked, c.format)
			}
			if tc.want && !slices.Equal(asked, nv12Formats) {
				t.Fatalf("CheckFeatureSupport formats = %v, want %v", asked, nv12Formats)
			}

			g.supportsNV12 = g.probeNV12Support()
			want := []uint32{87, 88, 28}
			if tc.want {
				want = append(want, 103)
			}
			if info := g.QueryD3DExternalInfo(); !slices.Equal(info.DXGIFormats, want) {
				t.Fatalf("DXGIFormats = %v, want %v", info.DXGIFormats, want)
			}
		})
	}

	t.Run("FormatSupport1", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		fake.formatSupport1 = map[_DXGI_FORMAT]uint32{_DXGI_FORMAT_NV12: 0x12345678}
		if got := g.device.formatSupport1(_DXGI_FORMAT_NV12); got != 0x12345678 {
			t.Fatalf("formatSupport1(NV12) = %#x, want 0x12345678", got)
		}
		// A format the device does not know has no bits, and a failure is not one.
		if got := g.device.formatSupport1(_DXGI_FORMAT_R8G8_UNORM); got != 0 {
			t.Fatalf("formatSupport1 of an unknown format = %#x, want 0", got)
		}
		// The fake refuses anything that is not D3D12_FEATURE_FORMAT_SUPPORT with its data.
		data := _D3D12_FEATURE_DATA_FORMAT_SUPPORT{Format: _DXGI_FORMAT_NV12}
		if err := g.device.CheckFeatureSupport(_D3D12_FEATURE_FORMAT_SUPPORT, unsafe.Pointer(&data), uint32(unsafe.Sizeof(data))); err != nil || data.Support1 != 0x12345678 {
			t.Fatalf("CheckFeatureSupport = %v with Support1 %#x, want nil and 0x12345678", err, data.Support1)
		}
		if err := g.device.CheckFeatureSupport(0, unsafe.Pointer(&data), uint32(unsafe.Sizeof(data))); err == nil {
			t.Fatalf("CheckFeatureSupport(D3D12_FEATURE_D3D12_OPTIONS) with format data succeeded")
		}
	})

	t.Run("NoDevice", func(t *testing.T) {
		g := &graphics12{}
		if g.probeNV12Support() {
			t.Fatalf("probeNV12Support() without a device = true")
		}
	})
}

func TestGraphics12NV12ImportValidation(t *testing.T) {
	ensureFakeCOMStack()

	rejected := func(t *testing.T, g *graphics12, fake *fake12Ext, desc graphicsdriver.D3DSharedTextureDesc, wantUnsupported bool) {
		t.Helper()
		var released atomic.Int32
		r, err := g.NewExternalD3DTextureImage(desc, func() { released.Add(1) })
		if err == nil {
			t.Fatalf("import succeeded: %+v", r)
		}
		if got := errors.Is(err, errors.ErrUnsupported); got != wantUnsupported {
			t.Fatalf("errors.Is(%v, ErrUnsupported) = %v, want %v", err, got, wantUnsupported)
		}
		if r.Image != nil || r.UVImage != nil {
			t.Fatalf("rejected import returned images: %+v", r)
		}
		if len(fake.releasedRes) != 1 {
			t.Fatalf("released resources = %d, want 1", len(fake.releasedRes))
		}
		if len(g.liveExternal) != 0 {
			t.Fatalf("liveExternal has %d records after a rejected import", len(g.liveExternal))
		}
		g.extDispatcher.Wait()
		if released.Load() != 0 {
			t.Fatalf("onRelease ran %d times for a rejected import", released.Load())
		}
	}
	handle := graphicsdriver.D3DSharedTextureDesc{Handle: 0x100}

	t.Run("DeviceWithoutNV12", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		rejected(t, g, fake, handle, true)
	})

	for _, size := range [][2]uint32{{17, 8}, {16, 9}, {17, 9}, {1, 2}, {2, 1}} {
		t.Run("OddSize", func(t *testing.T) {
			g, fake := newFakeGraphics12Ext(t)
			g.supportsNV12 = true
			fake.openResDesc = nv12ResourceDesc12(uint64(size[0]), size[1])
			rejected(t, g, fake, handle, false)
		})
	}

	t.Run("ArraySize", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		fake.openResDesc.DepthOrArraySize = 4
		rejected(t, g, fake, handle, false)
	})

	t.Run("Multisampled", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		fake.openResDesc.SampleDesc.Count = 4
		rejected(t, g, fake, handle, false)
	})

	t.Run("NoMipLevels", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		fake.openResDesc.MipLevels = 0
		rejected(t, g, fake, handle, false)
	})

	t.Run("NotATexture2D", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		fake.openResDesc.Dimension = _D3D12_RESOURCE_DIMENSION_BUFFER
		rejected(t, g, fake, handle, false)
	})

	t.Run("DenyShaderResource", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		fake.openResDesc.Flags = _D3D12_RESOURCE_FLAG_DENY_SHADER_RESOURCE
		rejected(t, g, fake, handle, true)
	})

	t.Run("FenceFails", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		fake.openFenceHR = fakeE_FAIL
		rejected(t, g, fake, graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Fence: 0x200, FenceValue: 1}, false)
	})

	t.Run("SmallestSize", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(2, 2)
		r, err := g.NewExternalD3DTextureImage(handle, nil)
		if err != nil {
			t.Fatalf("2x2 NV12: %v", err)
		}
		if r.Width != 2 || r.Height != 2 || r.UVWidth != 1 || r.UVHeight != 1 {
			t.Fatalf("sizes = %dx%d and %dx%d, want 2x2 and 1x1", r.Width, r.Height, r.UVWidth, r.UVHeight)
		}
		r.Image.Dispose()
		r.UVImage.Dispose()
		g.extDispatcher.Wait()
	})
}

func TestGraphics12NV12PlaneViewsAndSRVTableKeys(t *testing.T) {
	ensureFakeCOMStack()

	// Opaque is for the alpha of a single-plane format. A plane is sampled as it is, either way.
	for _, opaque := range []bool{false, true} {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		fake.openResDesc.MipLevels = 3

		r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Opaque: opaque}, nil)
		if err != nil {
			t.Fatalf("Opaque=%v: import: %v", opaque, err)
		}
		if r.Width != 16 || r.Height != 8 || r.UVWidth != 8 || r.UVHeight != 4 || r.YUVMatrix != 0 || r.YUVRange != 0 {
			t.Fatalf("Opaque=%v: result = %+v, want 16x8, 8x4 and the default matrix and range", opaque, r)
		}
		yImg, uvImg := r.Image.(*image12), r.UVImage.(*image12)

		for _, p := range []struct {
			name   string
			im     *image12
			format _DXGI_FORMAT
			slice  uint32
			w, h   int
		}{
			{"Y", yImg, _DXGI_FORMAT_R8_UNORM, 0, 16, 8},
			{"UV", uvImg, _DXGI_FORMAT_R8G8_UNORM, 1, 8, 4},
		} {
			if !p.im.external || !p.im.nv12Plane || p.im.planeSlice != p.slice || p.im.dxgiFormat != p.format {
				t.Fatalf("Opaque=%v %s: external=%v nv12Plane=%v planeSlice=%d dxgiFormat=%d, want plane %d of format %d",
					opaque, p.name, p.im.external, p.im.nv12Plane, p.im.planeSlice, p.im.dxgiFormat, p.slice, p.format)
			}
			if p.im.opaque || p.im.swapRB {
				t.Fatalf("Opaque=%v %s: opaque=%v swapRB=%v, want neither", opaque, p.name, p.im.opaque, p.im.swapRB)
			}
			if w, h := p.im.internalSize(); w != p.w || h != p.h {
				t.Fatalf("Opaque=%v %s: internal size = %dx%d, want %dx%d", opaque, p.name, w, h, p.w, p.h)
			}
			d := p.im.shaderResourceViewDesc()
			if d.Format != p.format || d.ViewDimension != _D3D12_SRV_DIMENSION_TEXTURE2D || d.Shader4ComponentMapping != 0x1688 ||
				d.Texture2D.PlaneSlice != p.slice || d.Texture2D.MostDetailedMip != 0 || d.Texture2D.MipLevels != 1 {
				t.Fatalf("Opaque=%v %s: SRV desc = %+v, want format %d, mapping 0x1688, plane slice %d and one mip level", opaque, p.name, d, p.format, p.slice)
			}
			// A plane is sampled, and nothing else.
			err := p.im.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4*p.w*p.h), Region: image.Rect(0, 0, p.w, p.h)}})
			if !errors.Is(err, errors.ErrUnsupported) {
				t.Fatalf("Opaque=%v %s: ReadPixels = %v, want ErrUnsupported", opaque, p.name, err)
			}
			if err := p.im.WritePixels(nil); err == nil {
				t.Fatalf("Opaque=%v %s: WritePixels succeeded", opaque, p.name)
			}
		}
		if len(fake.fpDescs) != 0 || len(fake.events) != 0 {
			t.Fatalf("Opaque=%v: a refused ReadPixels reached the device: footprints=%d events=%v", opaque, len(fake.fpDescs), fake.events)
		}

		// One record and one resource for both planes.
		rec := yImg.ext
		if rec == nil || uvImg.ext != rec || rec.planeRefs != 2 || yImg.resource() != uvImg.resource() || rec.resource != yImg.resource() {
			t.Fatalf("Opaque=%v: records %p and %p with planeRefs %d, want one record of 2 planes over one resource", opaque, yImg.ext, uvImg.ext, rec.planeRefs)
		}
		if len(g.liveExternal) != 1 {
			t.Fatalf("Opaque=%v: liveExternal has %d records, want 1", opaque, len(g.liveExternal))
		}

		// The two planes are one resource pointer, and still two entries of a table of views.
		type srcs = [graphics.ShaderSrcImageCount]*image12
		keys := map[srvTableKey]string{}
		for name, s := range map[string]srcs{
			"Y":    {yImg},
			"UV":   {uvImg},
			"Y,UV": {yImg, uvImg},
			"UV,Y": {uvImg, yImg},
			"Y,Y":  {yImg, yImg},
		} {
			k := makeSRVTableKey(s)
			if other, ok := keys[k]; ok {
				t.Fatalf("Opaque=%v: srvTableKey of %q collides with that of %q", opaque, name, other)
			}
			keys[k] = name
		}
		k := makeSRVTableKey(srcs{yImg, uvImg})
		if k.resources[0] != k.resources[1] || k.planeSlices != [graphics.ShaderSrcImageCount]uint32{0, 1} ||
			k.dxgiFmts[0] != _DXGI_FORMAT_R8_UNORM || k.dxgiFmts[1] != _DXGI_FORMAT_R8G8_UNORM || k.opaqueMask != 0 {
			t.Fatalf("Opaque=%v: srvTableKey = %+v, want one resource with plane slices 0 and 1", opaque, k)
		}
		if k != makeSRVTableKey(srcs{yImg, uvImg}) {
			t.Fatalf("Opaque=%v: srvTableKey of the same planes differs", opaque)
		}

		yImg.Dispose()
		uvImg.Dispose()
		g.extDispatcher.Wait()
		if len(fake.releasedRes) != 1 {
			t.Fatalf("Opaque=%v: released resources = %d, want 1", opaque, len(fake.releasedRes))
		}
	}
}

func TestGraphics12NV12PlanesShareOneRecord(t *testing.T) {
	ensureFakeCOMStack()
	g, fake := newFakeGraphics12Ext(t)
	g.supportsNV12 = true
	fake.openResDesc = nv12ResourceDesc12(16, 8)

	var released atomic.Int32
	r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
		Handle:     0x100,
		Fence:      0x200,
		FenceValue: 99,
	}, func() {
		released.Add(1)
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	yImg, uvImg := r.Image.(*image12), r.UVImage.(*image12)
	rec := yImg.ext
	extRes := rec.resource

	dst := &image12{
		graphics: g,
		width:    16,
		height:   8,
		format:   graphicsdriver.PixelFormatRGBA8,
		texture:  &_ID3D12Resource{vtbl: &fake12ExtResVtbl},
		resState: _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE,
	}
	sh := newFakeShader12Ext(g)
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 8), IndexCount: 6}}
	draw := func(srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image) {
		t.Helper()
		if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err != nil {
			t.Fatalf("DrawTriangles: %v", err)
		}
	}
	extBarriers := func() []_D3D12_RESOURCE_TRANSITION_BARRIER {
		var bs []_D3D12_RESOURCE_TRANSITION_BARRIER
		for _, b := range fake.barriers {
			if b.Transition.pResource == extRes {
				bs = append(bs, b.Transition)
			}
		}
		return bs
	}
	count := func(event string) int {
		n := 0
		for _, ev := range fake.events {
			if ev == event {
				n++
			}
		}
		return n
	}

	// Both planes in one draw, twice, in one command list.
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	draw([graphics.ShaderSrcImageCount]graphicsdriver.Image{yImg, uvImg})
	draw([graphics.ShaderSrcImageCount]graphicsdriver.Image{yImg, uvImg})
	if err := g.DrawTriangles(uvImg, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{}); err == nil {
		t.Fatalf("DrawTriangles into a plane succeeded")
	}

	// One barrier, of all subresources, takes both planes to the shader.
	bs := extBarriers()
	if len(bs) != 1 || bs[0].Subresource != _D3D12_RESOURCE_BARRIER_ALL_SUBRESOURCES ||
		bs[0].StateBefore != _D3D12_RESOURCE_STATE_COMMON || bs[0].StateAfter != _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE {
		t.Fatalf("barriers of the NV12 resource = %+v, want one COMMON->PSR of all subresources", bs)
	}
	if yImg.state() != _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE || uvImg.state() != _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE {
		t.Fatalf("plane states = %#x, %#x, want both PSR", yImg.state(), uvImg.state())
	}
	if len(g.activeExtImages) != 1 || len(g.pendingExtFenceWaits) != 1 {
		t.Fatalf("active records = %d, pending waits = %d, want 1 and 1", len(g.activeExtImages), len(g.pendingExtFenceWaits))
	}

	// The views of the table: plane slice 0 as R8_UNORM, plane slice 1 as R8G8_UNORM.
	var planeViews []_D3D12_SHADER_RESOURCE_VIEW_DESC
	for i, d := range fake.srvDescs {
		if fake.srvResPtrs[i] == uintptr(unsafe.Pointer(extRes)) {
			planeViews = append(planeViews, d)
		}
	}
	if len(planeViews) != 2 {
		t.Fatalf("views of the NV12 resource = %+v, want two for the two draws of one table", planeViews)
	}
	for i, want := range []_DXGI_FORMAT{_DXGI_FORMAT_R8_UNORM, _DXGI_FORMAT_R8G8_UNORM} {
		d := planeViews[i]
		if d.Format != want || d.Texture2D.PlaneSlice != uint32(i) || d.Shader4ComponentMapping != 0x1688 || d.Texture2D.MipLevels != 1 {
			t.Fatalf("view %d = %+v, want format %d, plane slice %d, mapping 0x1688", i, d, want, i)
		}
	}

	// The Y plane is disposed in the middle of the list. The record stays for the UV plane.
	yImg.Dispose()
	yImg.Dispose()
	if rec.planeRefs != 1 || len(g.liveExternal) != 1 || len(g.retiredExternal) != 0 {
		t.Fatalf("after Y: planeRefs=%d live=%d retired=%d, want 1, 1, 0", rec.planeRefs, len(g.liveExternal), len(g.retiredExternal))
	}

	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End: %v", err)
	}
	// One barrier back to the common state, and one wait for the fence, before the list runs.
	bs = extBarriers()
	if len(bs) != 2 || bs[1].Subresource != _D3D12_RESOURCE_BARRIER_ALL_SUBRESOURCES ||
		bs[1].StateBefore != _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE || bs[1].StateAfter != _D3D12_RESOURCE_STATE_COMMON {
		t.Fatalf("barriers of the NV12 resource = %+v, want COMMON->PSR then PSR->COMMON", bs)
	}
	if !slices.Equal(fake.waitCalls, []uint64{99}) {
		t.Fatalf("waitCalls = %v, want [99]", fake.waitCalls)
	}
	if slices.Index(fake.events, "Queue.Wait") > slices.Index(fake.events, "Queue.ExecuteCommandLists") {
		t.Fatalf("the wait must come before the list is executed: %v", fake.events)
	}
	fake.retireCompleted = nv12FenceDone
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases: %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 || len(fake.releasedRes) != 0 || fake.releasedFence != 0 {
		t.Fatalf("released with a plane alive: cb=%d res=%d fence=%d", released.Load(), len(fake.releasedRes), fake.releasedFence)
	}

	// The UV plane is drawn in the next list: a barrier again, but no second wait.
	fake.retireCompleted = 0
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin 2: %v", err)
	}
	draw([graphics.ShaderSrcImageCount]graphicsdriver.Image{uvImg})
	if bs = extBarriers(); len(bs) != 3 || bs[2].StateAfter != _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE {
		t.Fatalf("barriers of the NV12 resource = %+v, want a third to PSR", bs)
	}
	executed := count("Queue.ExecuteCommandLists")

	// The last plane retires the record: once the GPU is done, everything goes, once.
	uvImg.Dispose()
	if rec.planeRefs != 0 || len(g.liveExternal) != 0 || len(g.retiredExternal) != 1 {
		t.Fatalf("after UV: planeRefs=%d live=%d retired=%d, want 0, 0, 1", rec.planeRefs, len(g.liveExternal), len(g.retiredExternal))
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End 2: %v", err)
	}
	if bs = extBarriers(); len(bs) != 4 || bs[3].StateAfter != _D3D12_RESOURCE_STATE_COMMON {
		t.Fatalf("barriers of the NV12 resource = %+v, want a fourth back to COMMON", bs)
	}
	if count("Queue.ExecuteCommandLists") != executed+1 || !slices.Equal(fake.waitCalls, []uint64{99}) {
		t.Fatalf("second list: executed %d times, waitCalls = %v, want once and [99]", count("Queue.ExecuteCommandLists")-executed, fake.waitCalls)
	}
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases(pending): %v", err)
	}
	g.extDispatcher.Wait()
	if released.Load() != 0 || len(fake.releasedRes) != 0 {
		t.Fatalf("released before the GPU was done: cb=%d res=%d", released.Load(), len(fake.releasedRes))
	}
	fake.retireCompleted = nv12FenceDone
	for range 2 {
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases(done): %v", err)
		}
	}
	g.extDispatcher.Wait()
	if released.Load() != 1 || len(fake.releasedRes) != 1 || fake.releasedRes[0] != extRes || fake.releasedFence != 1 {
		t.Fatalf("release counts: cb=%d res=%d fence=%d, want 1, 1, 1", released.Load(), len(fake.releasedRes), fake.releasedFence)
	}
	if len(g.retiredExternal) != 0 {
		t.Fatalf("retiredExternal has %d records left", len(g.retiredExternal))
	}
}

func TestGraphics12NV12UnusedPlanesAndDrain(t *testing.T) {
	ensureFakeCOMStack()

	t.Run("UnusedReleasesWithTheLastPlane", func(t *testing.T) {
		for _, uvFirst := range []bool{false, true} {
			g, fake := newFakeGraphics12Ext(t)
			g.supportsNV12 = true
			fake.openResDesc = nv12ResourceDesc12(16, 8)
			var released atomic.Int32
			r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100, Fence: 0x200, FenceValue: 3}, func() { released.Add(1) })
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			first, last := r.Image, r.UVImage
			if uvFirst {
				first, last = last, first
			}
			first.Dispose()
			g.extDispatcher.Wait()
			if released.Load() != 0 || len(fake.releasedRes) != 0 || fake.releasedFence != 0 {
				t.Fatalf("uvFirst=%v: released with a plane alive: cb=%d res=%d fence=%d", uvFirst, released.Load(), len(fake.releasedRes), fake.releasedFence)
			}
			last.Dispose()
			g.extDispatcher.Wait()
			if released.Load() != 1 || len(fake.releasedRes) != 1 || fake.releasedFence != 1 {
				t.Fatalf("uvFirst=%v: release counts: cb=%d res=%d fence=%d, want 1, 1, 1", uvFirst, released.Load(), len(fake.releasedRes), fake.releasedFence)
			}
			if len(fake.waitCalls) != 0 {
				t.Fatalf("uvFirst=%v: an unused texture needs no fence wait: %v", uvFirst, fake.waitCalls)
			}
		}
	})

	t.Run("DrainReleasesLivePlanesOnce", func(t *testing.T) {
		g, fake := newFakeGraphics12Ext(t)
		g.supportsNV12 = true
		fake.openResDesc = nv12ResourceDesc12(16, 8)
		var released atomic.Int32
		r, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x100}, func() { released.Add(1) })
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		// Each plane notes the use of the one record.
		g.recordExternalUse(r.Image.(*image12))
		g.recordExternalUse(r.UVImage.(*image12))
		if len(g.activeExtImages) != 1 {
			t.Fatalf("active records = %d, want 1 for both planes", len(g.activeExtImages))
		}
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("End: %v", err)
		}
		// One plane is disposed and the other is not when the driver closes, which drains what
		// is left: the record of both, once.
		r.Image.Dispose()
		cbs := g.drainExternalResources(true)
		if len(cbs) != 1 || len(fake.releasedRes) != 1 || len(g.liveExternal) != 0 {
			t.Fatalf("drained %d callbacks and %d resources with %d records left, want 1, 1, 0", len(cbs), len(fake.releasedRes), len(g.liveExternal))
		}
		g.extDispatcher.Dispatch(cbs)
		g.extDispatcher.Wait()
		if released.Load() != 1 {
			t.Fatalf("onRelease ran %d times, want 1", released.Load())
		}
		// Disposing what is left of a drained record's image releases nothing again.
		r.UVImage.Dispose()
		fake.retireCompleted = nv12FenceDone
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases: %v", err)
		}
		g.extDispatcher.Wait()
		if released.Load() != 1 || len(fake.releasedRes) != 1 {
			t.Fatalf("after a late Dispose: cb=%d res=%d, want 1, 1", released.Load(), len(fake.releasedRes))
		}
	})
}
