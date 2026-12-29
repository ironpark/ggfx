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

//go:build windows

package ggfx_test

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"runtime"
	"slices"
	"structs"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
)

// Minimal self-contained Direct3D 11 producer bindings so Windows CI exercises real shared
// NT texture handles and shared fences against Go D3D11, Go D3D12, and Zig DX12 consumers.

const (
	d3dTestIs64Bit = unsafe.Sizeof(uintptr(0)) == 8

	d3dTestSDKVersion           = 7
	d3dTestDriverTypeUnknown    = 0
	d3dTestFeatureLevel11_0     = 0xb000
	d3dTestBindShaderResource   = 0x8
	d3dTestMiscShared           = 0x2
	d3dTestMiscSharedKeyedMutex = 0x100
	d3dTestMiscSharedNTHandle   = 0x800
	d3dTestFenceFlagShared      = 0x2
	dxgiTestSharedResourceRead  = 0x80000000
	dxgiTestSharedResourceWrite = 0x1
	dxgiTestFormatR8G8B8A8UNorm = 28
	dxgiTestFormatB8G8R8A8UNorm = 87
	dxgiTestFormatB8G8R8X8UNorm = 88
	dxgiTestFormatNV12          = 103
	hrENotImpl                  = 0x80004001
	hrDXGIErrorUnsupported      = 0x887A0004
	hrEInvalidArg               = 0x80070057
)

var (
	d3dTestDXGIDLL  = windows.NewLazySystemDLL("dxgi.dll")
	d3dTestD3D11DLL = windows.NewLazySystemDLL("d3d11.dll")

	procCreateDXGIFactory1 = d3dTestDXGIDLL.NewProc("CreateDXGIFactory1")
	procD3D11CreateDevice  = d3dTestD3D11DLL.NewProc("D3D11CreateDevice")

	iidTestIDXGIFactory4        = windows.GUID{Data1: 0x1bc6ea02, Data2: 0xef36, Data3: 0x464f, Data4: [...]byte{0xbf, 0x0c, 0x21, 0xca, 0x39, 0xe5, 0x16, 0x8a}}
	iidTestIDXGIAdapter1        = windows.GUID{Data1: 0x29038f61, Data2: 0x3839, Data3: 0x4626, Data4: [...]byte{0x91, 0xfd, 0x08, 0x68, 0x79, 0x01, 0x1a, 0x05}}
	iidTestIDXGIResource1       = windows.GUID{Data1: 0x30961379, Data2: 0x4609, Data3: 0x4a41, Data4: [...]byte{0x99, 0x8e, 0x54, 0xfe, 0x56, 0x7e, 0xe0, 0xc1}}
	iidTestID3D11Device5        = windows.GUID{Data1: 0x8ffde202, Data2: 0xa0e7, Data3: 0x45df, Data4: [...]byte{0x9e, 0x01, 0xe8, 0x37, 0x80, 0x1b, 0x5e, 0xa0}}
	iidTestID3D11DeviceContext4 = windows.GUID{Data1: 0x917600da, Data2: 0xf58c, Data3: 0x4c33, Data4: [...]byte{0x98, 0xd8, 0x3e, 0x15, 0xb3, 0x90, 0xfa, 0x24}}
	iidTestID3D11Fence          = windows.GUID{Data1: 0xaffde9d1, Data2: 0x1df7, Data3: 0x4bb7, Data4: [...]byte{0x8a, 0x34, 0x0f, 0x46, 0x25, 0x1d, 0xab, 0x80}}
)

type testCOMObj struct {
	vtbl *[160]uintptr
}

func (o *testCOMObj) release() {
	if o != nil {
		_, _, _ = syscall.Syscall(o.vtbl[2], 1, uintptr(unsafe.Pointer(o)), 0, 0)
	}
}

func (o *testCOMObj) queryInterface(riid *windows.GUID) (*testCOMObj, uint32) {
	var out *testCOMObj
	r, _, _ := syscall.Syscall(o.vtbl[0], 3, uintptr(unsafe.Pointer(o)), uintptr(unsafe.Pointer(riid)), uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(riid)
	return out, uint32(r)
}

type testD3D11Tex2DDesc struct {
	_              structs.HostLayout
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         int32
	SampleCount    uint32
	SampleQuality  uint32
	Usage          int32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

type testD3D11SubresourceData struct {
	_                structs.HostLayout
	PSysMem          unsafe.Pointer
	SysMemPitch      uint32
	SysMemSlicePitch uint32
}

type testD3D11Producer struct {
	adapter  *testCOMObj
	device   *testCOMObj
	device5  *testCOMObj
	context  *testCOMObj
	context4 *testCOMObj
}

func newTestD3D11Producer(t *testing.T, luidLow uint32, luidHigh int32) *testD3D11Producer {
	t.Helper()
	var factory4 *testCOMObj
	r, _, _ := procCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidTestIDXGIFactory4)), uintptr(unsafe.Pointer(&factory4)))
	if uint32(r) != 0 || factory4 == nil {
		t.Skipf("CreateDXGIFactory1(IDXGIFactory4) unavailable (hr=0x%08x)", uint32(r))
	}
	defer factory4.release()

	var adapter *testCOMObj
	// IDXGIFactory4::EnumAdapterByLuid is vtable slot 26.
	if d3dTestIs64Bit {
		luid := uintptr(luidLow) | (uintptr(uint32(luidHigh)) << 32)
		r, _, _ = syscall.Syscall6(factory4.vtbl[26], 4, uintptr(unsafe.Pointer(factory4)), luid, uintptr(unsafe.Pointer(&iidTestIDXGIAdapter1)), uintptr(unsafe.Pointer(&adapter)), 0, 0)
	} else {
		r, _, _ = syscall.Syscall6(factory4.vtbl[26], 5, uintptr(unsafe.Pointer(factory4)), uintptr(luidLow), uintptr(uint32(luidHigh)), uintptr(unsafe.Pointer(&iidTestIDXGIAdapter1)), uintptr(unsafe.Pointer(&adapter)), 0)
	}
	if uint32(r) != 0 || adapter == nil {
		t.Skipf("IDXGIFactory4::EnumAdapterByLuid(%#x, %d) failed (hr=0x%08x)", luidLow, luidHigh, uint32(r))
	}

	fl := uint32(d3dTestFeatureLevel11_0)
	var chosenFL uint32
	var dev, ctx *testCOMObj
	r, _, _ = procD3D11CreateDevice.Call(
		uintptr(unsafe.Pointer(adapter)),
		d3dTestDriverTypeUnknown,
		0,
		0,
		uintptr(unsafe.Pointer(&fl)),
		1,
		d3dTestSDKVersion,
		uintptr(unsafe.Pointer(&dev)),
		uintptr(unsafe.Pointer(&chosenFL)),
		uintptr(unsafe.Pointer(&ctx)),
	)
	if uint32(r) != 0 || dev == nil || ctx == nil {
		adapter.release()
		t.Skipf("producer D3D11CreateDevice on matching LUID failed (hr=0x%08x)", uint32(r))
	}

	p := &testD3D11Producer{adapter: adapter, device: dev, context: ctx}
	if d5, hr := dev.queryInterface(&iidTestID3D11Device5); hr == 0 && d5 != nil {
		p.device5 = d5
	}
	if c4, hr := ctx.queryInterface(&iidTestID3D11DeviceContext4); hr == 0 && c4 != nil {
		p.context4 = c4
	}
	t.Cleanup(func() {
		p.context4.release()
		p.device5.release()
		p.context.release()
		p.device.release()
		p.adapter.release()
	})
	return p
}

func (p *testD3D11Producer) createSharedTexture(t *testing.T, w, h uint32, dxgiFormat int32, miscFlags uint32, initialPixels []byte) (*testCOMObj, windows.Handle) {
	t.Helper()
	return p.createSharedTextureWithPitch(t, w, h, dxgiFormat, miscFlags, initialPixels, w*4)
}

// createSharedTextureWithPitch is createSharedTexture for pixels whose rows are pitch bytes
// apart. Those of a planar format are its planes, one after the other, all at that pitch.
func (p *testD3D11Producer) createSharedTextureWithPitch(t *testing.T, w, h uint32, dxgiFormat int32, miscFlags uint32, initialPixels []byte, pitch uint32) (*testCOMObj, windows.Handle) {
	t.Helper()
	desc := testD3D11Tex2DDesc{
		Width:       w,
		Height:      h,
		MipLevels:   1,
		ArraySize:   1,
		Format:      dxgiFormat,
		SampleCount: 1,
		Usage:       0, // D3D11_USAGE_DEFAULT
		BindFlags:   d3dTestBindShaderResource,
		MiscFlags:   miscFlags,
	}
	var initPtr unsafe.Pointer
	var initData testD3D11SubresourceData
	if len(initialPixels) > 0 {
		initData = testD3D11SubresourceData{
			PSysMem:     unsafe.Pointer(&initialPixels[0]),
			SysMemPitch: pitch,
		}
		initPtr = unsafe.Pointer(&initData)
	}
	var tex *testCOMObj
	// ID3D11Device::CreateTexture2D is vtable slot 5.
	r, _, _ := syscall.Syscall6(p.device.vtbl[5], 4, uintptr(unsafe.Pointer(p.device)), uintptr(unsafe.Pointer(&desc)), uintptr(initPtr), uintptr(unsafe.Pointer(&tex)), 0, 0)
	runtime.KeepAlive(&desc)
	runtime.KeepAlive(&initData)
	runtime.KeepAlive(initialPixels)
	if uint32(r) != 0 || tex == nil {
		hr := uint32(r)
		if hr == hrENotImpl || hr == hrDXGIErrorUnsupported || hr == hrEInvalidArg {
			t.Skipf("producer CreateTexture2D(format=%d, misc=0x%x) unsupported on this adapter/WARP (hr=0x%08x)", dxgiFormat, miscFlags, hr)
		}
		t.Fatalf("producer CreateTexture2D(format=%d, misc=0x%x) failed (hr=0x%08x)", dxgiFormat, miscFlags, hr)
	}

	res1, hr := tex.queryInterface(&iidTestIDXGIResource1)
	if hr != 0 || res1 == nil {
		tex.release()
		t.Skipf("producer QueryInterface(IDXGIResource1) unavailable (hr=0x%08x)", hr)
	}
	defer res1.release()

	var sharedHandle windows.Handle
	// IDXGIResource1::CreateSharedHandle is vtable slot 13.
	r, _, _ = syscall.Syscall6(res1.vtbl[13], 5, uintptr(unsafe.Pointer(res1)), 0, dxgiTestSharedResourceRead|dxgiTestSharedResourceWrite, 0, uintptr(unsafe.Pointer(&sharedHandle)), 0)
	if uint32(r) != 0 || sharedHandle == 0 {
		tex.release()
		hr := uint32(r)
		if hr == hrENotImpl || hr == hrDXGIErrorUnsupported {
			t.Skipf("producer IDXGIResource1::CreateSharedHandle unsupported on this adapter/WARP (hr=0x%08x)", hr)
		}
		t.Fatalf("producer IDXGIResource1::CreateSharedHandle failed (hr=0x%08x)", hr)
	}

	// Flush producer context so initial upload is visible to the consumer queue.
	// ID3D11DeviceContext::Flush is vtable slot 111.
	_, _, _ = syscall.Syscall(p.context.vtbl[111], 1, uintptr(unsafe.Pointer(p.context)), 0, 0)
	return tex, sharedHandle
}

func (p *testD3D11Producer) createSharedFence(t *testing.T, initial uint64) (*testCOMObj, windows.Handle) {
	t.Helper()
	if p.device5 == nil || p.context4 == nil {
		t.Skip("producer ID3D11Device5 / ID3D11DeviceContext4 unavailable")
	}
	var fence *testCOMObj
	var r uintptr
	// ID3D11Device5::CreateFence is vtable slot 68.
	if d3dTestIs64Bit {
		r, _, _ = syscall.Syscall6(p.device5.vtbl[68], 5, uintptr(unsafe.Pointer(p.device5)), uintptr(initial), d3dTestFenceFlagShared, uintptr(unsafe.Pointer(&iidTestID3D11Fence)), uintptr(unsafe.Pointer(&fence)), 0)
	} else {
		r, _, _ = syscall.Syscall6(p.device5.vtbl[68], 6, uintptr(unsafe.Pointer(p.device5)), uintptr(initial), uintptr(initial>>32), d3dTestFenceFlagShared, uintptr(unsafe.Pointer(&iidTestID3D11Fence)), uintptr(unsafe.Pointer(&fence)))
	}
	if uint32(r) != 0 || fence == nil {
		hr := uint32(r)
		if hr == hrENotImpl || hr == hrDXGIErrorUnsupported {
			t.Skipf("producer ID3D11Device5::CreateFence(SHARED) unsupported on this adapter/WARP (hr=0x%08x)", hr)
		}
		t.Fatalf("producer ID3D11Device5::CreateFence(SHARED) failed (hr=0x%08x)", hr)
	}

	var fenceHandle windows.Handle
	// ID3D11Fence::CreateSharedHandle is vtable slot 7.
	const genericAll = 0x10000000
	r, _, _ = syscall.Syscall6(fence.vtbl[7], 5, uintptr(unsafe.Pointer(fence)), 0, genericAll, 0, uintptr(unsafe.Pointer(&fenceHandle)), 0)
	if uint32(r) != 0 || fenceHandle == 0 {
		fence.release()
		hr := uint32(r)
		if hr == hrENotImpl || hr == hrDXGIErrorUnsupported {
			t.Skipf("producer ID3D11Fence::CreateSharedHandle unsupported on this adapter/WARP (hr=0x%08x)", hr)
		}
		t.Fatalf("producer ID3D11Fence::CreateSharedHandle failed (hr=0x%08x)", hr)
	}
	return fence, fenceHandle
}

func (p *testD3D11Producer) signalFence(t *testing.T, fence *testCOMObj, val uint64) {
	t.Helper()
	var r uintptr
	// ID3D11DeviceContext4::Signal is vtable slot 147.
	if d3dTestIs64Bit {
		r, _, _ = syscall.Syscall(p.context4.vtbl[147], 3, uintptr(unsafe.Pointer(p.context4)), uintptr(unsafe.Pointer(fence)), uintptr(val))
	} else {
		r, _, _ = syscall.Syscall6(p.context4.vtbl[147], 4, uintptr(unsafe.Pointer(p.context4)), uintptr(unsafe.Pointer(fence)), uintptr(val), uintptr(val>>32), 0, 0)
	}
	if uint32(r) != 0 {
		t.Fatalf("producer ID3D11DeviceContext4::Signal(%d) failed (hr=0x%08x)", val, uint32(r))
	}
	// ID3D11DeviceContext::Flush is vtable slot 111.
	_, _, _ = syscall.Syscall(p.context.vtbl[111], 1, uintptr(unsafe.Pointer(p.context)), 0, 0)
}

// flushInFrameDisposals forces an intermediate command-queue flush while inside MainInFrame's
// open frame so queued Deallocate disposals reach the graphics driver immediately.
func flushInFrameDisposals(scratch *ggfx.Image) {
	scratch.Clear()
	b := scratch.Bounds()
	tmp := make([]byte, b.Dx()*b.Dy()*4)
	scratch.ReadPixels(tmp)
}

func waitForRelease(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ch:
			return
		case <-ticker.C:
			_, _ = host.PollReleases()
		case <-deadline.C:
			t.Fatalf("timed out waiting for onRelease (%s)", what)
		}
	}
}

func TestExternalD3DQueryInfo(t *testing.T) {
	info := host.QueryD3DExternalInfo()
	if !info.Available {
		t.Skipf("active driver (%v) does not support D3D external textures", host.CurrentDriver())
	}
	if info.D3DVersion != 11 && info.D3DVersion != 12 {
		t.Fatalf("unexpected D3DVersion=%d", info.D3DVersion)
	}
	for _, wantFmt := range []uint32{dxgiTestFormatB8G8R8A8UNorm, dxgiTestFormatB8G8R8X8UNorm, dxgiTestFormatR8G8B8A8UNorm} {
		if !slices.Contains(info.DXGIFormats, wantFmt) {
			t.Fatalf("DXGIFormats %v missing %d", info.DXGIFormats, wantFmt)
		}
	}
	if info.MaxImageSize <= 0 {
		t.Fatalf("MaxImageSize = %d, want > 0", info.MaxImageSize)
	}
	if info.D3DVersion == 12 && !info.SupportsOpaqueSwizzle {
		t.Fatalf("D3D12 must report SupportsOpaqueSwizzle=true")
	}
	if info.D3DVersion == 11 && info.SupportsOpaqueSwizzle {
		t.Fatalf("D3D11 must report SupportsOpaqueSwizzle=false")
	}
}

func TestExternalD3DTextureFormatsDrawReadPixelsAndRelease(t *testing.T) {
	info := host.QueryD3DExternalInfo()
	if !info.Available {
		t.Skip("D3D external texture import unavailable on active driver")
	}
	producer := newTestD3D11Producer(t, info.AdapterLUIDLow, info.AdapterLUIDHigh)

	const (
		w = 17
		h = 9
	)
	cases := []struct {
		name      string
		format    int32
		opaqueReq bool
		swapRB    bool
		expectA   byte
		expectErr error
	}{
		{"BGRA8_alpha", dxgiTestFormatB8G8R8A8UNorm, false, true, 0x40, nil},
		{"BGRA8_opaque", dxgiTestFormatB8G8R8A8UNorm, true, true, 0xff, func() error {
			if !info.SupportsOpaqueSwizzle {
				return errors.ErrUnsupported
			}
			return nil
		}()},
		{"BGRX8_default", dxgiTestFormatB8G8R8X8UNorm, false, true, 0xff, nil},
		{"BGRX8_opaque", dxgiTestFormatB8G8R8X8UNorm, true, true, 0xff, nil},
		{"RGBA8_alpha", dxgiTestFormatR8G8B8A8UNorm, false, false, 0x40, nil},
		{"RGBA8_opaque", dxgiTestFormatR8G8B8A8UNorm, true, false, 0xff, func() error {
			if !info.SupportsOpaqueSwizzle {
				return errors.ErrUnsupported
			}
			return nil
		}()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Asymmetric premultiplied pixels (R != G != B, low alpha 0x40 or 0x00) to catch
			// BGRA/RGBA channel swaps and opaque alpha swizzle bugs.
			srcRaw := make([]byte, w*h*4)
			wantRGBA := make([]byte, w*h*4)
			for y := range h {
				for x := range w {
					r := byte(10 + x*2)
					g := byte(20 + y*3)
					b := byte(30 + x)
					a := byte(0x40)
					if tc.opaqueReq || tc.format == dxgiTestFormatB8G8R8X8UNorm {
						a = 0x00 // raw source alpha 0x00 must read/sample as 0xff when opaque
					}
					off := (y*w + x) * 4
					if tc.swapRB {
						srcRaw[off+0], srcRaw[off+1], srcRaw[off+2], srcRaw[off+3] = b, g, r, a
					} else {
						srcRaw[off+0], srcRaw[off+1], srcRaw[off+2], srcRaw[off+3] = r, g, b, a
					}
					wantRGBA[off+0], wantRGBA[off+1], wantRGBA[off+2], wantRGBA[off+3] = r, g, b, tc.expectA
				}
			}

			tex, handle := producer.createSharedTexture(t, w, h, tc.format, d3dTestMiscShared|d3dTestMiscSharedNTHandle, srcRaw)
			defer tex.release()

			released := make(chan struct{}, 1)
			img, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{
				Handle: uintptr(handle),
				Opaque: tc.opaqueReq,
			}, func() {
				released <- struct{}{}
			})
			// Ownership contract: caller may CloseHandle immediately after import returns.
			_ = windows.CloseHandle(handle)

			if tc.expectErr != nil {
				if !errors.Is(err, tc.expectErr) {
					t.Fatalf("NewExternalD3DTextureImage err = %v, want %v", err, tc.expectErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewExternalD3DTextureImage: %v", err)
			}

			if got, want := img.Bounds(), image.Rect(0, 0, w, h); got != want {
				t.Fatalf("Bounds = %v, want %v", got, want)
			}

			// 1. GPU shader sampling via DrawImage into a regular image.
			dst := ggfx.NewImage(w, h)
			defer dst.Deallocate()
			op := &ggfx.DrawImageOptions{}
			op.Blend = ggfx.BlendCopy
			dst.DrawImage(img, op)
			gotDraw := make([]byte, w*h*4)
			dst.ReadPixels(gotDraw)
			compareRGBA(t, gotDraw, wantRGBA, w, 1)

			// 2. Direct ReadPixels on the external image (tests BGRA/BGRX/Opaque readback fixup).
			gotRead := make([]byte, w*h*4)
			img.ReadPixels(gotRead)
			compareRGBA(t, gotRead, wantRGBA, w, 1)

			// 3. Odd bottom-right corner At() check.
			gotCorner := color.RGBAModel.Convert(img.At(w-1, h-1)).(color.RGBA)
			off := ((h-1)*w + (w - 1)) * 4
			wantCorner := color.RGBA{R: wantRGBA[off], G: wantRGBA[off+1], B: wantRGBA[off+2], A: wantRGBA[off+3]}
			if !sameColors(gotCorner, wantCorner, 1) {
				t.Fatalf("At(%d,%d) = %v, want %v", w-1, h-1, gotCorner, wantCorner)
			}

			// 4. ClearDepth is a no-op (no panic), and write/draw-dst ops panic on external images.
			img.ClearDepth(1.0)
			assertPanics(t, "WritePixels", func() { img.WritePixels(make([]byte, w*h*4)) })
			assertPanics(t, "Fill", func() { img.Fill(color.White) })
			assertPanics(t, "Clear", func() { img.Clear() })
			assertPanics(t, "Set", func() { img.Set(0, 0, color.White) })
			assertPanics(t, "DrawImage(dst)", func() { img.DrawImage(dst, nil) })

			// 5. Deallocate + intermediate flush inside MainInFrame triggers onRelease via PollReleases.
			img.Deallocate()
			flushInFrameDisposals(dst)
			waitForRelease(t, released, tc.name)
		})
	}
}

func TestExternalD3DTextureFenceSync(t *testing.T) {
	info := host.QueryD3DExternalInfo()
	if !info.Available || !info.SupportsFence {
		t.Skip("D3D external texture fence sync unavailable on active driver")
	}
	producer := newTestD3D11Producer(t, info.AdapterLUIDLow, info.AdapterLUIDHigh)

	const w, h = 17, 9
	raw := make([]byte, w*h*4)
	want := make([]byte, w*h*4)
	for i := 0; i < len(raw); i += 4 {
		raw[i+0], raw[i+1], raw[i+2], raw[i+3] = 0x22, 0x44, 0x88, 0xff // BGRA
		want[i+0], want[i+1], want[i+2], want[i+3] = 0x88, 0x44, 0x22, 0xff
	}
	tex, texHandle := producer.createSharedTexture(t, w, h, dxgiTestFormatB8G8R8A8UNorm, d3dTestMiscShared|d3dTestMiscSharedNTHandle, raw)
	defer tex.release()

	fence, fenceHandle := producer.createSharedFence(t, 0)
	defer fence.release()
	producer.signalFence(t, fence, 1)

	released := make(chan struct{}, 1)
	img, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{
		Handle:     uintptr(texHandle),
		Fence:      uintptr(fenceHandle),
		FenceValue: 1,
	}, func() {
		released <- struct{}{}
	})
	_ = windows.CloseHandle(texHandle)
	_ = windows.CloseHandle(fenceHandle)
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage(fence): %v", err)
	}

	dst := ggfx.NewImage(w, h)
	defer dst.Deallocate()
	op := &ggfx.DrawImageOptions{}
	op.Blend = ggfx.BlendCopy
	dst.DrawImage(img, op)
	got := make([]byte, w*h*4)
	dst.ReadPixels(got)
	compareRGBA(t, got, want, w, 1)

	img.Deallocate()
	flushInFrameDisposals(dst)
	waitForRelease(t, released, "fence-sync")
}

func assertPanics(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s on external image did not panic", name)
		}
	}()
	fn()
}

func TestExternalD3DTextureRejectsKeyedMutexAndInvalidHandles(t *testing.T) {
	info := host.QueryD3DExternalInfo()
	if !info.Available {
		t.Skip("D3D external texture import unavailable on active driver")
	}

	if _, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 0}, nil); err == nil {
		t.Fatalf("Handle=0 should fail")
	}
	if _, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 0xdeadbeef}, nil); err == nil {
		t.Fatalf("bogus Handle should fail")
	}

	if info.D3DVersion == 11 {
		producer := newTestD3D11Producer(t, info.AdapterLUIDLow, info.AdapterLUIDHigh)
		tex, handle := producer.createSharedTexture(t, 16, 16, dxgiTestFormatB8G8R8A8UNorm, d3dTestMiscSharedKeyedMutex|d3dTestMiscSharedNTHandle, nil)
		defer tex.release()
		defer windows.CloseHandle(handle)

		called := false
		_, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: uintptr(handle)}, func() {
			called = true
		})
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("keyed-mutex texture err = %v, want ErrUnsupported (hint: %s)", err, fmt.Sprintf("%T", err))
		}
		if called {
			t.Fatalf("onRelease must not be called when import fails")
		}
	}
}

// --- NV12 ---

// d3dNV12Frame is the samples of an NV12 texture: w x h of Y, and w/2 x h/2 pairs of Cb and Cr.
// Both are even: Direct3D makes no NV12 texture of an odd size.
type d3dNV12Frame struct {
	w, h     int
	uvW, uvH int
	y        []byte
	cbcr     []byte
}

// newD3DNV12PatternFrame returns a frame whose every sample differs from its neighbors', within
// what a limited range holds, so that it is a valid frame of either range.
func newD3DNV12PatternFrame(w, h int) *d3dNV12Frame {
	f := &d3dNV12Frame{w: w, h: h, uvW: w / 2, uvH: h / 2, y: make([]byte, w*h), cbcr: make([]byte, w*h/2)}
	for y := range h {
		for x := range w {
			f.y[y*w+x] = byte(16 + (x*37+y*59)%220)
		}
	}
	for y := range f.uvH {
		for x := range f.uvW {
			f.cbcr[(y*f.uvW+x)*2] = byte(16 + (x*71+y*43+30)%225)
			f.cbcr[(y*f.uvW+x)*2+1] = byte(240 - (x*53+y*97+110)%225)
		}
	}
	return f
}

// fillRows sets the luma rows [y0, y1), both even, and the chroma under them to one color.
func (f *d3dNV12Frame) fillRows(y0, y1 int, y, cb, cr byte) {
	for row := y0; row < y1; row++ {
		for x := range f.w {
			f.y[row*f.w+x] = y
		}
	}
	for row := y0 / 2; row < y1/2; row++ {
		for x := range f.uvW {
			f.cbcr[(row*f.uvW+x)*2] = cb
			f.cbcr[(row*f.uvW+x)*2+1] = cr
		}
	}
}

// share makes a shared NV12 texture of the frame on the producer's device: the rows of the Y
// plane, then those of the interleaved chroma plane, w bytes each.
func (f *d3dNV12Frame) share(t *testing.T, p *testD3D11Producer, miscFlags uint32) (*testCOMObj, windows.Handle) {
	t.Helper()
	pixels := make([]byte, 0, len(f.y)+len(f.cbcr))
	pixels = append(pixels, f.y...)
	pixels = append(pixels, f.cbcr...)
	return p.createSharedTextureWithPitch(t, uint32(f.w), uint32(f.h), dxgiTestFormatNV12, miscFlags, pixels, uint32(f.w))
}

// d3dNV12RefRGB converts the samples (y, cb, cr), as bytes, to RGB bytes with the equations of
// the ITU-R recommendations themselves, apart from the driver's: E'R = E'Y + 2(1-Kr)E'Cr and so
// on, from the samples scaled as the range says. A texture tells neither a matrix nor a range:
// the defaults are BT.709 and the limited range.
func d3dNV12RefRGB(m ggfx.YUVMatrix, r ggfx.YUVRange, y, cb, cr float64) [3]float64 {
	var kr, kb float64
	switch m {
	case ggfx.YUVMatrixBT601:
		kr, kb = 0.299, 0.114
	case ggfx.YUVMatrixBT2020:
		kr, kb = 0.2627, 0.0593
	default:
		kr, kb = 0.2126, 0.0722
	}
	kg := 1 - kr - kb
	var ey, epb, epr float64
	if r == ggfx.YUVRangeFull {
		ey, epb, epr = y/255, (cb-128)/255, (cr-128)/255
	} else {
		ey, epb, epr = (y-16)/219, (cb-128)/224, (cr-128)/224
	}
	red := ey + 2*(1-kr)*epr
	blue := ey + 2*(1-kb)*epb
	green := (ey - kr*red - kb*blue) / kg
	clamp := func(v float64) float64 { return min(max(v, 0), 1) * 255 }
	return [3]float64{clamp(red), clamp(green), clamp(blue)}
}

// refAt returns the color of the luma pixel (x, y) of f, which takes the chroma texel it lies on.
func (f *d3dNV12Frame) refAt(m ggfx.YUVMatrix, r ggfx.YUVRange, x, y int) [3]float64 {
	c := ((y/2)*f.uvW + x/2) * 2
	return d3dNV12RefRGB(m, r, float64(f.y[y*f.w+x]), float64(f.cbcr[c]), float64(f.cbcr[c+1]))
}

// d3dNV12Tolerance is how far a channel may be from its reference: 2/255.
const d3dNV12Tolerance = 2.0

func d3dNV12Near(got []byte, want [3]float64, wantA float64, tol float64) bool {
	for k := range 3 {
		if d := float64(got[k]) - want[k]; d < -tol-0.5 || d > tol+0.5 {
			return false
		}
	}
	d := float64(got[3]) - wantA
	return d >= -tol-0.5 && d <= tol+0.5
}

// checkD3DNV12Pixels compares pix, RGBA8 pixels of a dw x dh image, with want at every pixel.
func checkD3DNV12Pixels(t *testing.T, label string, pix []byte, dw, dh int, want func(x, y int) ([3]float64, float64)) {
	t.Helper()
	bad := 0
	for y := range dh {
		for x := range dw {
			o := (y*dw + x) * 4
			rgb, a := want(x, y)
			if d3dNV12Near(pix[o:o+4], rgb, a, d3dNV12Tolerance) {
				continue
			}
			if bad < 6 {
				t.Errorf("%s: pixel (%d, %d) = %v, want (%.1f, %.1f, %.1f, %.0f) within %v", label, x, y, pix[o:o+4], rgb[0], rgb[1], rgb[2], a, d3dNV12Tolerance)
			}
			bad++
		}
	}
	if bad > 0 {
		t.Fatalf("%s: %d of %d pixels are off", label, bad, dw*dh)
	}
}

// requireD3DNV12 skips the test unless the active driver imports NV12 textures.
func requireD3DNV12(t *testing.T) host.D3DExternalInfo {
	t.Helper()
	info := host.QueryD3DExternalInfo()
	if !info.Available {
		t.Skipf("active driver (%v) does not support D3D external textures", host.CurrentDriver())
	}
	if !slices.Contains(info.DXGIFormats, dxgiTestFormatNV12) {
		t.Skipf("active driver (%v) does not advertise DXGI_FORMAT_NV12: %v", host.CurrentDriver(), info.DXGIFormats)
	}
	return info
}

// d3dReleaseCounter counts the calls of an onRelease, which there is to be one of for a texture,
// however many planes it has.
type d3dReleaseCounter struct {
	n  atomic.Int32
	ch chan struct{}
}

func newD3DReleaseCounter() *d3dReleaseCounter {
	return &d3dReleaseCounter{ch: make(chan struct{}, 8)}
}

func (c *d3dReleaseCounter) onRelease() {
	c.n.Add(1)
	select {
	case c.ch <- struct{}{}:
	default:
	}
}

// expectOnce waits for the callback of an image that was deallocated, and checks that it is
// called once: it flushes and polls again after it, as the release of a second plane would need.
func (c *d3dReleaseCounter) expectOnce(t *testing.T, scratch *ggfx.Image, what string) {
	t.Helper()
	flushInFrameDisposals(scratch)
	waitForRelease(t, c.ch, what)
	for range 5 {
		flushInFrameDisposals(scratch)
		_, _ = host.PollReleases()
		time.Sleep(10 * time.Millisecond)
	}
	if n := c.n.Load(); n != 1 {
		t.Fatalf("%s: onRelease ran %d times, want 1", what, n)
	}
}

// TestExternalD3DNV12QueryInfo checks that NV12 is listed with the single-plane formats, not
// instead of them.
func TestExternalD3DNV12QueryInfo(t *testing.T) {
	info := requireD3DNV12(t)
	for _, wantFmt := range []uint32{dxgiTestFormatB8G8R8A8UNorm, dxgiTestFormatB8G8R8X8UNorm, dxgiTestFormatR8G8B8A8UNorm, dxgiTestFormatNV12} {
		if n := len(slices.DeleteFunc(slices.Clone(info.DXGIFormats), func(f uint32) bool { return f != wantFmt })); n != 1 {
			t.Errorf("DXGIFormats %v lists %d %d times, want once", info.DXGIFormats, wantFmt, n)
		}
	}
}

// TestExternalD3DNV12MatricesRangesAndSizes imports shared NV12 textures of a producer device
// with each matrix and each range, and checks every pixel the image gives, read and drawn,
// against the ITU-R equations, and that the texture is released once.
func TestExternalD3DNV12MatricesRangesAndSizes(t *testing.T) {
	info := requireD3DNV12(t)
	producer := newTestD3D11Producer(t, info.AdapterLUIDLow, info.AdapterLUIDHigh)

	// The matrices and the ranges give colors far enough apart for a wrong one to be told.
	probe := newD3DNV12PatternFrame(18, 10)
	apart := func(a, b [3]float64) bool {
		for k := range 3 {
			if d := a[k] - b[k]; d > 3*d3dNV12Tolerance || d < -3*d3dNV12Tolerance {
				return true
			}
		}
		return false
	}
	told := func(a, b func(x, y int) [3]float64) int {
		n := 0
		for y := range probe.h {
			for x := range probe.w {
				if apart(a(x, y), b(x, y)) {
					n++
				}
			}
		}
		return n
	}
	for _, pair := range [][2]ggfx.YUVMatrix{{ggfx.YUVMatrixBT601, ggfx.YUVMatrixBT709}, {ggfx.YUVMatrixBT709, ggfx.YUVMatrixBT2020}, {ggfx.YUVMatrixBT601, ggfx.YUVMatrixBT2020}} {
		n := told(
			func(x, y int) [3]float64 { return probe.refAt(pair[0], ggfx.YUVRangeLimited, x, y) },
			func(x, y int) [3]float64 { return probe.refAt(pair[1], ggfx.YUVRangeLimited, x, y) },
		)
		if n < probe.w*probe.h/4 {
			t.Fatalf("the test frame tells matrices %d and %d apart at %d pixels only", pair[0], pair[1], n)
		}
	}
	if n := told(
		func(x, y int) [3]float64 { return probe.refAt(ggfx.YUVMatrixBT709, ggfx.YUVRangeLimited, x, y) },
		func(x, y int) [3]float64 { return probe.refAt(ggfx.YUVMatrixBT709, ggfx.YUVRangeFull, x, y) },
	); n < probe.w*probe.h/4 {
		t.Fatalf("the test frame tells the ranges apart at %d pixels only", n)
	}

	matrixCases := []struct {
		name    string
		request ggfx.YUVMatrix
		want    ggfx.YUVMatrix
	}{
		{"default709", ggfx.YUVMatrixDefault, ggfx.YUVMatrixBT709},
		{"bt601", ggfx.YUVMatrixBT601, ggfx.YUVMatrixBT601},
		{"bt709", ggfx.YUVMatrixBT709, ggfx.YUVMatrixBT709},
		{"bt2020", ggfx.YUVMatrixBT2020, ggfx.YUVMatrixBT2020},
	}
	rangeCases := []struct {
		name    string
		request ggfx.YUVRange
		want    ggfx.YUVRange
	}{
		{"default_limited", ggfx.YUVRangeDefault, ggfx.YUVRangeLimited},
		{"limited", ggfx.YUVRangeLimited, ggfx.YUVRangeLimited},
		{"full", ggfx.YUVRangeFull, ggfx.YUVRangeFull},
	}
	sizes := []struct{ w, h int }{{2, 2}, {16, 8}, {18, 10}}

	scratch := ggfx.NewImage(4, 4)
	defer scratch.Deallocate()

	for _, rc := range rangeCases {
		for _, mc := range matrixCases {
			for _, sz := range sizes {
				t.Run(fmt.Sprintf("%s/%s/%dx%d", rc.name, mc.name, sz.w, sz.h), func(t *testing.T) {
					w, h := sz.w, sz.h
					frame := newD3DNV12PatternFrame(w, h)
					tex, handle := frame.share(t, producer, d3dTestMiscShared|d3dTestMiscSharedNTHandle)
					defer tex.release()

					// Opaque says nothing of a texture without alpha: it is not refused, on
					// Direct3D 11 either.
					released := newD3DReleaseCounter()
					img, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{
						Handle:    uintptr(handle),
						Opaque:    w%4 == 0,
						YUVMatrix: mc.request,
						YUVRange:  rc.request,
					}, released.onRelease)
					// Ownership contract: caller may CloseHandle immediately after import returns.
					_ = windows.CloseHandle(handle)
					if err != nil {
						t.Fatalf("NewExternalD3DTextureImage: %v", err)
					}
					if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
						t.Fatalf("Bounds() = %v, want %v", got, image.Rect(0, 0, w, h))
					}
					want := func(x, y int) ([3]float64, float64) {
						return frame.refAt(mc.want, rc.want, x, y), 255
					}

					pix := make([]byte, w*h*4)
					img.ReadPixels(pix)
					checkD3DNV12Pixels(t, "ReadPixels", pix, w, h, want)

					for _, p := range []image.Point{{0, 0}, {w - 1, h - 1}, {w / 2, h / 2}, {w - 1, 0}, {0, h - 1}} {
						rgb, _ := want(p.X, p.Y)
						c := color.RGBAModel.Convert(img.At(p.X, p.Y)).(color.RGBA)
						if !d3dNV12Near([]byte{c.R, c.G, c.B, c.A}, rgb, 255, d3dNV12Tolerance) {
							t.Errorf("At(%d, %d) = %v, want (%.1f, %.1f, %.1f, 255)", p.X, p.Y, c, rgb[0], rgb[1], rgb[2])
						}
						c64 := img.RGBA64At(p.X, p.Y)
						if c64.A != 0xffff || !d3dNV12Near([]byte{byte(c64.R >> 8), byte(c64.G >> 8), byte(c64.B >> 8), byte(c64.A >> 8)}, rgb, 255, d3dNV12Tolerance) {
							t.Errorf("RGBA64At(%d, %d) = %v, want (%.1f, %.1f, %.1f, 255)", p.X, p.Y, c64, rgb[0], rgb[1], rgb[2])
						}
					}
					// Outside the image there is nothing.
					if c := color.RGBAModel.Convert(img.At(-1, 0)).(color.RGBA); c != (color.RGBA{}) {
						t.Errorf("At(-1, 0) = %v, want zero", c)
					}
					if c := color.RGBAModel.Convert(img.At(w, h)).(color.RGBA); c != (color.RGBA{}) {
						t.Errorf("At(%d, %d) = %v, want zero", w, h, c)
					}

					// Drawn at its size with each filter, the image is what it reads as.
					for _, filter := range []ggfx.Filter{ggfx.FilterNearest, ggfx.FilterLinear, ggfx.FilterPixelated} {
						dst := ggfx.NewImage(w, h)
						dst.DrawImage(img, &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy, Filter: filter})
						dst.ReadPixels(pix)
						dst.Deallocate()
						checkD3DNV12Pixels(t, fmt.Sprintf("DrawImage(filter %d)", filter), pix, w, h, want)
					}

					// Like any external image, it is read-only.
					assertPanics(t, "WritePixels", func() { img.WritePixels(make([]byte, w*h*4)) })
					assertPanics(t, "Fill", func() { img.Fill(color.White) })
					assertPanics(t, "DrawImage(dst)", func() { img.DrawImage(scratch, nil) })

					if n := released.n.Load(); n != 0 {
						t.Fatalf("onRelease ran %d times before Deallocate", n)
					}
					img.Deallocate()
					released.expectOnce(t, scratch, t.Name())
				})
			}
		}
	}
}

// TestExternalD3DNV12PaddedFrameSubImageNoBleed imports a texture with 8 rows of padding under
// its picture, as a decoder gives for a picture whose height is not a multiple of 16 (1920x1088
// for 1920x1080), whose padding holds another color than the picture's last rows, and checks
// that nothing of the padding shows through the sub-image of the picture, drawn with the linear
// filter at a scale that puts fragments across the picture's last row.
func TestExternalD3DNV12PaddedFrameSubImageNoBleed(t *testing.T) {
	info := requireD3DNV12(t)
	producer := newTestD3D11Producer(t, info.AdapterLUIDLow, info.AdapterLUIDHigh)
	const (
		w, h     = 64, 48
		pictureH = 40
		flatY0   = 32 // the picture's last rows are of one color from here on
	)
	// The picture's last rows and the padding differ in every sample.
	const (
		picY, picCb, picCr = 120, 100, 160
		padY, padCb, padCr = 235, 240, 16
	)

	scratch := ggfx.NewImage(4, 4)
	defer scratch.Deallocate()

	for _, yuvRange := range []ggfx.YUVRange{ggfx.YUVRangeLimited, ggfx.YUVRangeFull} {
		t.Run(fmt.Sprintf("range_%d", yuvRange), func(t *testing.T) {
			frame := newD3DNV12PatternFrame(w, h)
			frame.fillRows(flatY0, pictureH, picY, picCb, picCr)
			frame.fillRows(pictureH, h, padY, padCb, padCr)
			tex, handle := frame.share(t, producer, d3dTestMiscShared|d3dTestMiscSharedNTHandle)
			defer tex.release()

			released := newD3DReleaseCounter()
			img, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{
				Handle:    uintptr(handle),
				YUVMatrix: ggfx.YUVMatrixBT709,
				YUVRange:  yuvRange,
			}, released.onRelease)
			_ = windows.CloseHandle(handle)
			if err != nil {
				t.Fatalf("NewExternalD3DTextureImage: %v", err)
			}
			if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
				t.Fatalf("Bounds() = %v, want %v", got, image.Rect(0, 0, w, h))
			}
			sub := img.SubImage(image.Rect(0, 0, w, pictureH)).(*ggfx.Image)
			if got := sub.Bounds(); got != image.Rect(0, 0, w, pictureH) {
				t.Fatalf("sub-image Bounds() = %v, want %v", got, image.Rect(0, 0, w, pictureH))
			}

			pic := d3dNV12RefRGB(ggfx.YUVMatrixBT709, yuvRange, picY, picCb, picCr)
			pad := d3dNV12RefRGB(ggfx.YUVMatrixBT709, yuvRange, padY, padCb, padCr)
			apart := 0.0
			for k := range 3 {
				apart = max(apart, pic[k]-pad[k], pad[k]-pic[k])
			}
			if apart < 60 {
				t.Fatalf("the picture's color %v and the padding's %v are too alike to tell a bleed", pic, pad)
			}

			// The sub-image reads as the picture, to its last row.
			subPix := make([]byte, w*pictureH*4)
			sub.ReadPixels(subPix)
			checkD3DNV12Pixels(t, "sub-image ReadPixels", subPix, w, pictureH, func(x, y int) ([3]float64, float64) {
				return frame.refAt(ggfx.YUVMatrixBT709, yuvRange, x, y), 255
			})
			c := color.RGBAModel.Convert(sub.At(w-1, pictureH-1)).(color.RGBA)
			if !d3dNV12Near([]byte{c.R, c.G, c.B, c.A}, pic, 255, d3dNV12Tolerance) {
				t.Errorf("sub-image At(last pixel) = %v, want the picture's %v", c, pic)
			}
			if c := color.RGBAModel.Convert(sub.At(0, pictureH)).(color.RGBA); c != (color.RGBA{}) {
				t.Errorf("sub-image At(0, %d) = %v, want zero: the padding is outside it", pictureH, c)
			}

			// Scaled by 1.5 down the image, the last destination rows read between the centers of
			// the rows around the picture's edge: 59 maps to 39.67, a sixth into row 40.
			const (
				scaleX, scaleY = 0.25, 1.5
				dw             = w / 4
				subDH          = pictureH * 3 / 2
				fullDH         = h * 3 / 2
				firstFlatRow   = flatY0*3/2 + 2 // the first row that reads the flat rows alone
			)
			draw := func(src *ggfx.Image, dh int, filter ggfx.Filter) []byte {
				dst := ggfx.NewImage(dw, dh)
				defer dst.Deallocate()
				op := &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy, Filter: filter}
				op.GeoM.Scale(scaleX, scaleY)
				dst.DrawImage(src, op)
				pix := make([]byte, dw*dh*4)
				dst.ReadPixels(pix)
				return pix
			}
			rowsAre := func(label string, pix []byte, y0, y1 int, want [3]float64) {
				t.Helper()
				for y := y0; y < y1; y++ {
					for x := range dw {
						o := (y*dw + x) * 4
						if !d3dNV12Near(pix[o:o+4], want, 255, d3dNV12Tolerance) {
							t.Fatalf("%s: pixel (%d, %d) = %v, want (%.1f, %.1f, %.1f, 255) within %v", label, x, y, pix[o:o+4], want[0], want[1], want[2], d3dNV12Tolerance)
						}
					}
				}
			}

			for _, filter := range []ggfx.Filter{ggfx.FilterLinear, ggfx.FilterNearest, ggfx.FilterPixelated} {
				pix := draw(sub, subDH, filter)
				rowsAre(fmt.Sprintf("sub-image, filter %d", filter), pix, firstFlatRow, subDH, pic)
			}

			// The whole texture drawn the same way does show the padding in those rows: the check
			// above would see a bleed if there were one.
			pix := draw(img, fullDH, ggfx.FilterLinear)
			o := ((subDH-1)*dw + dw/2) * 4
			if d3dNV12Near(pix[o:o+4], pic, 255, 2*d3dNV12Tolerance) {
				t.Fatalf("the whole texture's row %d = %v is the picture's color: the padding is not where the test puts it", subDH-1, pix[o:o+4])
			}
			rowsAre("whole texture padding", pix, subDH+3, fullDH, pad)

			// Drawn with triangles from the sub-image, with each address mode that reads inside it.
			for _, address := range []ggfx.Address{ggfx.AddressUnsafe, ggfx.AddressClampToZero} {
				dst := ggfx.NewImage(dw, subDH)
				vs := []ggfx.Vertex{
					{DstX: 0, DstY: 0, SrcX: 0, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: dw, DstY: 0, SrcX: w, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: 0, DstY: subDH, SrcX: 0, SrcY: pictureH, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: dw, DstY: subDH, SrcX: w, SrcY: pictureH, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
				}
				dst.DrawTriangles(vs, []uint16{0, 1, 2, 1, 2, 3}, sub, &ggfx.DrawTrianglesOptions{Blend: ggfx.BlendCopy, Filter: ggfx.FilterLinear, Address: address})
				tri := make([]byte, dw*subDH*4)
				dst.ReadPixels(tri)
				dst.Deallocate()
				// With AddressClampToZero the very last row fades out, at the picture's color: the
				// rows before it are whole.
				rowsAre(fmt.Sprintf("DrawTriangles, address %d", address), tri, firstFlatRow, subDH-1, pic)
				last := tri[((subDH-1)*dw+dw/2)*4:][:4]
				if a := float64(last[3]); a < 128 {
					t.Errorf("DrawTriangles, address %d: last row alpha = %v, want most of a pixel", address, a)
				} else {
					premultiplied := [3]float64{pic[0] * a / 255, pic[1] * a / 255, pic[2] * a / 255}
					if !d3dNV12Near(last, premultiplied, a, d3dNV12Tolerance) {
						t.Errorf("DrawTriangles, address %d: last row = %v, want the picture's color %v at alpha %v", address, last, pic, a)
					}
				}
			}

			// The sub-image is a view of the image: deallocating the image releases the texture.
			if n := released.n.Load(); n != 0 {
				t.Fatalf("onRelease ran %d times before Deallocate", n)
			}
			img.Deallocate()
			released.expectOnce(t, scratch, t.Name())
		})
	}
}

// TestExternalD3DNV12FenceSync imports an NV12 texture with a shared fence of its producer: the
// two planes wait for the one fence, and the texture is drawn, more than once in a frame, read,
// and released once.
func TestExternalD3DNV12FenceSync(t *testing.T) {
	info := requireD3DNV12(t)
	if !info.SupportsFence {
		t.Skip("D3D external texture fence sync unavailable on active driver")
	}
	producer := newTestD3D11Producer(t, info.AdapterLUIDLow, info.AdapterLUIDHigh)

	const w, h = 16, 8
	frame := newD3DNV12PatternFrame(w, h)
	tex, texHandle := frame.share(t, producer, d3dTestMiscShared|d3dTestMiscSharedNTHandle)
	defer tex.release()

	fence, fenceHandle := producer.createSharedFence(t, 0)
	defer fence.release()
	producer.signalFence(t, fence, 1)

	released := newD3DReleaseCounter()
	img, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{
		Handle:     uintptr(texHandle),
		Fence:      uintptr(fenceHandle),
		FenceValue: 1,
		YUVMatrix:  ggfx.YUVMatrixBT601,
		YUVRange:   ggfx.YUVRangeFull,
	}, released.onRelease)
	_ = windows.CloseHandle(texHandle)
	_ = windows.CloseHandle(fenceHandle)
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage(NV12, fence): %v", err)
	}
	want := func(x, y int) ([3]float64, float64) {
		return frame.refAt(ggfx.YUVMatrixBT601, ggfx.YUVRangeFull, x, y), 255
	}

	// Two draws of the image side by side in one frame, and a read of each half.
	dst := ggfx.NewImage(2*w, h)
	defer dst.Deallocate()
	for k := range 2 {
		op := &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy}
		op.GeoM.Translate(float64(k*w), 0)
		dst.DrawImage(img, op)
	}
	got := make([]byte, 2*w*h*4)
	dst.ReadPixels(got)
	checkD3DNV12Pixels(t, "two draws", got, 2*w, h, func(x, y int) ([3]float64, float64) {
		return want(x%w, y)
	})

	// The image is read after it was drawn, and drawn again after it was read.
	pix := make([]byte, w*h*4)
	img.ReadPixels(pix)
	checkD3DNV12Pixels(t, "ReadPixels", pix, w, h, want)
	again := ggfx.NewImage(w, h)
	defer again.Deallocate()
	again.DrawImage(img, &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy, Filter: ggfx.FilterLinear})
	again.ReadPixels(pix)
	checkD3DNV12Pixels(t, "redraw", pix, w, h, want)

	if n := released.n.Load(); n != 0 {
		t.Fatalf("onRelease ran %d times before Deallocate", n)
	}
	img.Deallocate()
	released.expectOnce(t, dst, "NV12 fence sync")
}

// TestExternalD3DNV12Rejects checks what an NV12 import refuses, without calling onRelease.
func TestExternalD3DNV12Rejects(t *testing.T) {
	info := requireD3DNV12(t)
	producer := newTestD3D11Producer(t, info.AdapterLUIDLow, info.AdapterLUIDHigh)
	frame := newD3DNV12PatternFrame(16, 8)

	t.Run("InvalidYUVOptions", func(t *testing.T) {
		tex, handle := frame.share(t, producer, d3dTestMiscShared|d3dTestMiscSharedNTHandle)
		defer tex.release()
		defer windows.CloseHandle(handle)
		for _, desc := range []ggfx.D3DSharedTextureDesc{
			{Handle: uintptr(handle), YUVMatrix: ggfx.YUVMatrix(200)},
			{Handle: uintptr(handle), YUVRange: ggfx.YUVRange(200)},
		} {
			called := false
			if _, err := ggfx.NewExternalD3DTextureImage(desc, func() { called = true }); err == nil {
				t.Errorf("YUVMatrix %d, YUVRange %d: import succeeded", desc.YUVMatrix, desc.YUVRange)
			}
			if called {
				t.Errorf("YUVMatrix %d, YUVRange %d: onRelease called for an import that failed", desc.YUVMatrix, desc.YUVRange)
			}
		}
	})

	t.Run("KeyedMutex", func(t *testing.T) {
		if info.D3DVersion != 11 {
			t.Skip("Direct3D 12 does not tell a keyed-mutex texture from another")
		}
		tex, handle := frame.share(t, producer, d3dTestMiscSharedKeyedMutex|d3dTestMiscSharedNTHandle)
		defer tex.release()
		defer windows.CloseHandle(handle)
		called := false
		_, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: uintptr(handle)}, func() { called = true })
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("keyed-mutex NV12 texture err = %v, want ErrUnsupported", err)
		}
		if called {
			t.Fatalf("onRelease must not be called when import fails")
		}
	})
}
