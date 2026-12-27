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
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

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

	// Named objects for readable event logs.
	bufferNames map[*_ID3D11Buffer]string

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
		f().events = append(f().events, "texture.Release")
		return 0
	})
	fake11RTVVtbl.Release = syscall.NewCallback(func(this *_ID3D11RenderTargetView) uintptr {
		f().events = append(f().events, "rtv.Release")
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

// B7: Trim must ClearState, restore TRIANGLELIST topology, release dynamic buffers, and Flush.
func TestGraphics11TrimClearsStateReleasesBuffersAndFlushes(t *testing.T) {
	g, fake := newFakeGraphics11(t)
	g.vertexBuffer = fake.newBuffer("vb")
	g.vertexBufferSizeInBytes = 1024
	g.indexBuffer = fake.newBuffer("ib")
	g.indexBufferSizeInBytes = 512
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
