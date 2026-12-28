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
			SysMemPitch: w * 4,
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
