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

	// Recorded calls.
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
	fake11ExtDevVtbl.CreateShaderResourceView = syscall.NewCallback(func(this *_ID3D11Device, res unsafe.Pointer, desc *_D3D11_SHADER_RESOURCE_VIEW_DESC, out **_ID3D11ShaderResourceView) uintptr {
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
