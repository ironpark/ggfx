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
	"image"
	"math"
	"slices"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// The tests in this file drive graphics12's frame logic against fake COM objects, whose vtables
// point at Go callbacks, so that they need no GPU and can inject API failures.

const (
	fakeE_FAIL        = 0x80004005
	fakeE_OUTOFMEMORY = 0x8007000e
)

// fakeD3D12 records the calls to the fake COM objects of the running test, and follows the
// command list's open/closed state the way Direct3D 12 does.
type fakeD3D12 struct {
	// closeHR, signalHR, resizeHR and deviceRemovedHR are returned by
	// ID3D12GraphicsCommandList::Close, ID3D12CommandQueue::Signal,
	// IDXGISwapChain::ResizeBuffers and ID3D12Device::GetDeviceRemovedReason.
	closeHR         uintptr
	signalHR        uintptr
	resizeHR        uintptr
	deviceRemovedHR uintptr
	fenceCompleted  uint64

	listOpen bool
	// misuses counts calls Direct3D 12 rejects or that are invalid: resetting an open list,
	// closing a closed one, recording into a closed one, executing an open one.
	misuses         int
	allocatorResets int

	recording []_D3D12_RESOURCE_BARRIER_Transition
	closed    []_D3D12_RESOURCE_BARRIER_Transition
	// executed are the barriers of the command lists submitted to the queue, in order.
	executed []_D3D12_RESOURCE_BARRIER_Transition

	resizes              map[uintptr]int
	presents             map[uintptr]int
	swapBufs             []*_ID3D12Resource
	rtvCreated           int
	dsvCreated           int
	srvCreated           int
	heapsCreated         int
	heapsReleased        int
	heapStartCalls       int
	nextHeapBase         uintptr
	heapBases            map[uintptr]uintptr
	buffersCreated       int
	buffersReleased      int
	mapCalls             int
	unmapCalls           int
	nextGPUAddr          uint64
	bufferData           map[uintptr][]byte
	bufferGPUAddr        map[uintptr]uint64
	resourceBarrierCalls int
	omSetRTCalls         int
	clearDSVCalls        int
	lastClearedDSV       uintptr
	vertexBufferViews    []_D3D12_VERTEX_BUFFER_VIEW
	indexBufferSets      int
	boundSRVHandles      []uint64
	drawInstancedCalls   [][4]uint32
	drawIndexedCalls     [][5]uint32
}

var (
	theFakeD3D12     *fakeD3D12
	fakeVtblsOnce    sync.Once
	fakeDeviceVtbl   _ID3D12Device_Vtbl
	fakeHeapVtbl     _ID3D12DescriptrHeap_Vtbl
	fakeListVtbl     _ID3D12GraphicsCommandList_Vtbl
	fakeAllocVtbl    _ID3D12CommandAllocator_Vtbl
	fakeQueueVtbl    _ID3D12CommandQueue_Vtbl
	fakeFenceVtbl    _ID3D12Fence_Vtbl
	fakeResourceVtbl _ID3D12Resource_Vtbl
	fakeSwapVtbl     _IDXGISwapChain_Vtbl
	fakeSwap4Vtbl    _IDXGISwapChain4_Vtbl
)

func initFakeVtbls() {
	f := func() *fakeD3D12 { return theFakeD3D12 }

	fakeDeviceVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	fakeDeviceVtbl.GetDeviceRemovedReason = syscall.NewCallback(func(this uintptr) uintptr {
		return f().deviceRemovedHR
	})
	fakeDeviceVtbl.CreateCommittedResource = syscall.NewCallback(func(this uintptr, hp *_D3D12_HEAP_PROPERTIES, hf uintptr, desc *_D3D12_RESOURCE_DESC, initState uintptr, clearVal *_D3D12_CLEAR_VALUE, riid *windows.GUID, out **_ID3D12Resource) uintptr {
		f().buffersCreated++
		res := &_ID3D12Resource{vtbl: &fakeResourceVtbl}
		key := uintptr(unsafe.Pointer(res))
		size := desc.Width
		if size == 0 {
			size = 64
		}
		f().bufferData[key] = make([]byte, size)
		f().nextGPUAddr += 0x1000000
		f().bufferGPUAddr[key] = f().nextGPUAddr
		*out = res
		return 0
	})
	fakeDeviceVtbl.CreateDescriptorHeap = syscall.NewCallback(func(this uintptr, desc *_D3D12_DESCRIPTOR_HEAP_DESC, riid *windows.GUID, out **_ID3D12DescriptorHeap) uintptr {
		f().heapsCreated++
		h := &_ID3D12DescriptorHeap{vtbl: &fakeHeapVtbl}
		f().nextHeapBase += 0x10000
		f().heapBases[uintptr(unsafe.Pointer(h))] = f().nextHeapBase
		*out = h
		return 0
	})
	fakeDeviceVtbl.CreateShaderResourceView = syscall.NewCallback(func(this, res, desc, handle uintptr) uintptr {
		f().srvCreated++
		return 0
	})
	fakeDeviceVtbl.CreateRenderTargetView = syscall.NewCallback(func(this, res, desc, handle uintptr) uintptr {
		f().rtvCreated++
		return 0
	})
	fakeDeviceVtbl.CreateDepthStencilView = syscall.NewCallback(func(this, res, desc, handle uintptr) uintptr {
		f().dsvCreated++
		return 0
	})
	fakeHeapVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		f().heapsReleased++
		return 0
	})
	fakeHeapVtbl.GetCPUDescriptorHandleForHeapStart = syscall.NewCallback(func(this uintptr, out *_D3D12_CPU_DESCRIPTOR_HANDLE) uintptr {
		f().heapStartCalls++
		if base, ok := f().heapBases[this]; ok {
			out.ptr = base
		} else {
			out.ptr = 0x1000
		}
		return 0
	})
	fakeListVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	fakeListVtbl.Close = syscall.NewCallback(func(this uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
			return fakeE_FAIL
		}
		if hr := f().closeHR; hr != 0 {
			return hr
		}
		f().listOpen = false
		f().closed = f().recording
		f().recording = nil
		return 0
	})
	fakeListVtbl.Reset = syscall.NewCallback(func(this, allocator, pso uintptr) uintptr {
		if f().listOpen {
			f().misuses++
			return fakeE_FAIL
		}
		f().listOpen = true
		f().recording = nil
		return 0
	})
	fakeListVtbl.ResourceBarrier = syscall.NewCallback(func(this, n uintptr, p *_D3D12_RESOURCE_BARRIER_Transition) uintptr {
		if !f().listOpen {
			f().misuses++
			return 0
		}
		f().resourceBarrierCalls++
		bs := unsafe.Slice(p, n)
		f().recording = append(f().recording, bs...)
		return 0
	})
	fakeListVtbl.SetGraphicsRootSignature = syscall.NewCallback(func(this, rs uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
		}
		return 0
	})
	fakeListVtbl.SetDescriptorHeaps = syscall.NewCallback(func(this, n, pp uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
		}
		return 0
	})
	fakeListVtbl.IASetPrimitiveTopology = syscall.NewCallback(func(this, topo uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
		}
		return 0
	})
	fakeListVtbl.SetPipelineState = syscall.NewCallback(func(this, ps uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
		}
		return 0
	})
	fakeListVtbl.RSSetViewports = syscall.NewCallback(func(this, n uintptr, p *_D3D12_VIEWPORT) uintptr {
		if !f().listOpen {
			f().misuses++
		}
		return 0
	})
	fakeListVtbl.RSSetScissorRects = syscall.NewCallback(func(this, n uintptr, p *_D3D12_RECT) uintptr {
		if !f().listOpen {
			f().misuses++
		}
		return 0
	})
	fakeListVtbl.IASetVertexBuffers = syscall.NewCallback(func(this, startSlot, n uintptr, p *_D3D12_VERTEX_BUFFER_VIEW) uintptr {
		if !f().listOpen {
			f().misuses++
			return 0
		}
		if n > 0 && p != nil {
			f().vertexBufferViews = append(f().vertexBufferViews, unsafe.Slice(p, n)...)
		}
		return 0
	})
	fakeListVtbl.IASetIndexBuffer = syscall.NewCallback(func(this uintptr, p *_D3D12_INDEX_BUFFER_VIEW) uintptr {
		if !f().listOpen {
			f().misuses++
			return 0
		}
		f().indexBufferSets++
		return 0
	})
	fakeListVtbl.OMSetRenderTargets = syscall.NewCallback(func(this, n uintptr, p *_D3D12_CPU_DESCRIPTOR_HANDLE, single uintptr, dsv *_D3D12_CPU_DESCRIPTOR_HANDLE) uintptr {
		if !f().listOpen {
			f().misuses++
			return 0
		}
		f().omSetRTCalls++
		return 0
	})
	fakeListVtbl.ClearDepthStencilView = syscall.NewCallback(func(this, dsv, clearFlags, depthBits, stencil, numRects, rects uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
			return 0
		}
		f().clearDSVCalls++
		f().lastClearedDSV = dsv
		return 0
	})
	fakeListVtbl.DrawInstanced = syscall.NewCallback(func(this, vCount, instCount, startV, startInst uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
			return 0
		}
		f().drawInstancedCalls = append(f().drawInstancedCalls, [4]uint32{uint32(vCount), uint32(instCount), uint32(startV), uint32(startInst)})
		return 0
	})
	fakeListVtbl.DrawIndexedInstanced = syscall.NewCallback(func(this, idxCount, instCount, startIdx, baseV, startInst uintptr) uintptr {
		if !f().listOpen {
			f().misuses++
			return 0
		}
		f().drawIndexedCalls = append(f().drawIndexedCalls, [5]uint32{uint32(idxCount), uint32(instCount), uint32(startIdx), uint32(baseV), uint32(startInst)})
		return 0
	})
	if is64bit {
		fakeListVtbl.SetGraphicsRootConstantBufferView = syscall.NewCallback(func(this, idx, addr uintptr) uintptr {
			if !f().listOpen {
				f().misuses++
			}
			return 0
		})
		fakeListVtbl.SetGraphicsRootDescriptorTable = syscall.NewCallback(func(this, idx, handle uintptr) uintptr {
			if !f().listOpen {
				f().misuses++
				return 0
			}
			f().boundSRVHandles = append(f().boundSRVHandles, uint64(handle))
			return 0
		})
	} else {
		fakeListVtbl.SetGraphicsRootConstantBufferView = syscall.NewCallback(func(this, idx, addrLo, addrHi uintptr) uintptr {
			if !f().listOpen {
				f().misuses++
			}
			return 0
		})
		fakeListVtbl.SetGraphicsRootDescriptorTable = syscall.NewCallback(func(this, idx, handleLo, handleHi uintptr) uintptr {
			if !f().listOpen {
				f().misuses++
				return 0
			}
			f().boundSRVHandles = append(f().boundSRVHandles, uint64(handleLo)|(uint64(handleHi)<<32))
			return 0
		})
	}
	fakeAllocVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	fakeAllocVtbl.Reset = syscall.NewCallback(func(this uintptr) uintptr {
		f().allocatorResets++
		return 0
	})
	fakeQueueVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	fakeQueueVtbl.ExecuteCommandLists = syscall.NewCallback(func(this, n, pp uintptr) uintptr {
		if f().listOpen {
			f().misuses++
		}
		f().executed = append(f().executed, f().closed...)
		f().closed = nil
		return 0
	})
	fakeResourceVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		f().buffersReleased++
		delete(f().bufferData, this)
		delete(f().bufferGPUAddr, this)
		return 0
	})
	fakeResourceVtbl.Map = syscall.NewCallback(func(this, subres uintptr, readRange *_D3D12_RANGE, out *unsafe.Pointer) uintptr {
		f().mapCalls++
		if data, ok := f().bufferData[this]; ok && len(data) > 0 {
			*out = unsafe.Pointer(&data[0])
		}
		return 0
	})
	fakeResourceVtbl.Unmap = syscall.NewCallback(func(this, subres uintptr, writtenRange *_D3D12_RANGE) uintptr {
		f().unmapCalls++
		return 0
	})
	fakeResourceVtbl.GetGPUVirtualAddress = syscall.NewCallback(func(this uintptr) uintptr {
		return uintptr(f().bufferGPUAddr[this])
	})
	fakeSwapVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	fakeSwapVtbl.GetBuffer = syscall.NewCallback(func(this, index, riid uintptr, out **_ID3D12Resource) uintptr {
		buf := &_ID3D12Resource{vtbl: &fakeResourceVtbl}
		f().swapBufs = append(f().swapBufs, buf)
		*out = buf
		return 0
	})
	fakeSwapVtbl.ResizeBuffers = syscall.NewCallback(func(this, count, width, height, format, flags uintptr) uintptr {
		f().resizes[this]++
		return f().resizeHR
	})
	fakeSwapVtbl.Present = syscall.NewCallback(func(this, syncInterval, flags uintptr) uintptr {
		f().presents[this]++
		return 0
	})
	fakeSwap4Vtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	fakeSwap4Vtbl.GetCurrentBackBufferIndex = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	fakeFenceVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		return 0
	})
	// Default completed value is MaxUint64-1 so normal tests treat the GPU as caught up
	// without hitting the D3D12 MaxUint64 device-removed sentinel (on 32-bit, returning
	// 0xfffffffe in r1 also guarantees uint64(r1)|(uint64(r2)<<32) != math.MaxUint64).
	fakeFenceVtbl.GetCompletedValue = syscall.NewCallback(func(this uintptr) uintptr {
		return uintptr(f().fenceCompleted)
	})
	if is64bit {
		fakeQueueVtbl.Signal = syscall.NewCallback(func(this, fence, value uintptr) uintptr {
			return f().signalHR
		})
		fakeFenceVtbl.SetEventOnCompletion = syscall.NewCallback(func(this, value, event uintptr) uintptr {
			_ = windows.SetEvent(windows.Handle(event))
			return 0
		})
	} else {
		fakeQueueVtbl.Signal = syscall.NewCallback(func(this, fence, valueLo, valueHi uintptr) uintptr {
			return f().signalHR
		})
		fakeFenceVtbl.SetEventOnCompletion = syscall.NewCallback(func(this, valueLo, valueHi, event uintptr) uintptr {
			_ = windows.SetEvent(windows.Handle(event))
			return 0
		})
	}
}

// newFakeD3D12 makes the fake COM objects record into a new fakeD3D12 for the duration of t.
func newFakeD3D12(t *testing.T) *fakeD3D12 {
	t.Helper()
	fakeVtblsOnce.Do(initFakeVtbls)

	fake := &fakeD3D12{
		fenceCompleted: math.MaxUint64 - 1,
		resizes:        map[uintptr]int{},
		presents:       map[uintptr]int{},
		heapBases:      map[uintptr]uintptr{},
		bufferData:     map[uintptr][]byte{},
		bufferGPUAddr:  map[uintptr]uint64{},
		nextGPUAddr:    0x40000000,
	}
	theFakeD3D12 = fake
	t.Cleanup(func() { theFakeD3D12 = nil })
	return fake
}

// newFakeSwapChain returns a swap chain whose IDXGISwapChain and IDXGISwapChain4 are fakes.
func newFakeSwapChain(infra *graphicsInfra) *swapChain {
	return &swapChain{
		infra:        infra,
		swapChain:    &_IDXGISwapChain{vtbl: &fakeSwapVtbl},
		swapChain4:   &_IDXGISwapChain4{vtbl: &fakeSwap4Vtbl},
		bufferCount:  frameCount,
		bufferWidth:  1024,
		bufferHeight: 1024,
	}
}

// newFakeGraphics12 returns a graphics12 whose command list, allocators, queue and fences are
// fakes recording into the returned fakeD3D12, as initializeMembers leaves them: the list closed.
func newFakeGraphics12(t *testing.T) (*graphics12, *fakeD3D12) {
	t.Helper()
	fake := newFakeD3D12(t)

	event, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}

	g := &graphics12{
		drawCommandList:     &_ID3D12GraphicsCommandList{vtbl: &fakeListVtbl},
		commandQueue:        &_ID3D12CommandQueue{vtbl: &fakeQueueVtbl},
		fenceWaitEvent:      event,
		graphicsInfra:       &graphicsInfra{},
		prevBeginFrameIndex: -1,
	}
	t.Cleanup(func() {
		if g.fenceWaitEvent != 0 {
			_ = windows.CloseHandle(g.fenceWaitEvent)
			g.fenceWaitEvent = 0
		}
	})
	for i := range frameCount {
		g.drawCommandAllocators[i] = &_ID3D12CommandAllocator{vtbl: &fakeAllocVtbl}
		g.fences[i] = &_ID3D12Fence{vtbl: &fakeFenceVtbl}
	}
	return g, fake
}

// newFakeSurface12 returns a surface of g with a screen image and a swap chain with render
// targets, and adds it to g's surfaces.
func newFakeSurface12(g *graphics12) *surface12 {
	s := &surface12{graphics: g}
	s.swapChain = newFakeSwapChain(g.graphicsInfra)
	for i := range frameCount {
		s.renderTargets[i] = &_ID3D12Resource{vtbl: &fakeResourceVtbl}
	}
	s.screenImage = &image12{
		graphics: g,
		width:    640,
		height:   480,
		screen:   true,
		surface:  s,
	}
	g.surfaces = append(g.surfaces, s)
	return s
}

// drawFakeScreen records what DrawTriangles records for the first draw to s's screen: the
// transition of its back buffer to RENDER_TARGET.
func drawFakeScreen(t *testing.T, g *graphics12, s *surface12) {
	t.Helper()
	if err := g.beginSurfaceDraw(s); err != nil {
		t.Fatalf("beginSurfaceDraw: %v", err)
	}
	if rb, ok := s.screenImage.transiteState(_D3D12_RESOURCE_STATE_RENDER_TARGET); ok {
		g.drawCommandList.ResourceBarrier([]_D3D12_RESOURCE_BARRIER_Transition{rb})
	}
	g.needFlushDrawCommandList = true
}

func swapChainKey(s *swapChain) uintptr {
	return uintptr(unsafe.Pointer(s.swapChain))
}

func isDeviceLostErr(err error) bool {
	var dl interface{ IsDeviceLost() bool }
	return errors.As(err, &dl) && dl.IsDeviceLost()
}

// submittedPresentBarrier reports whether a barrier transitioning resource to PRESENT was submitted.
func (f *fakeD3D12) submittedPresentBarrier(resource *_ID3D12Resource) bool {
	return slices.ContainsFunc(f.executed, func(b _D3D12_RESOURCE_BARRIER_Transition) bool {
		return b.Transition.pResource == resource && b.Transition.StateAfter == _D3D12_RESOURCE_STATE_PRESENT
	})
}

// A Trim's shrink request must not resize a surface that the next frames do not draw: the frame
// does not present it, so its window would show the discarded contents of the resized buffers.
func TestGraphics12ShrinkWaitsForDraw(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	a := newFakeSurface12(g)
	b := newFakeSurface12(g)
	b.swapChain.shrinkRequested = true
	// Were b resized anyway, the resize would fail, which Begin would report.
	fake.resizeHR = fakeE_OUTOFMEMORY

	for range 2 {
		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		drawFakeScreen(t, g, a)
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("End: %v", err)
		}
	}

	if got := fake.resizes[swapChainKey(b.swapChain)]; got != 0 {
		t.Errorf("undrawn surface's swap chain resized %d times, want 0", got)
	}
	if !b.swapChain.shrinkRequested || !b.hasRenderTargets() {
		t.Errorf("undrawn surface's pending shrink was consumed: shrinkRequested=%t, render targets=%t", b.swapChain.shrinkRequested, b.hasRenderTargets())
	}
	if got := fake.presents[swapChainKey(b.swapChain)]; got != 0 {
		t.Errorf("undrawn surface presented %d times, want 0", got)
	}
	if got := fake.presents[swapChainKey(a.swapChain)]; got != 2 {
		t.Errorf("drawn surface presented %d times, want 2", got)
	}

	// The first draw to b applies the shrink.
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := g.beginSurfaceDraw(b); err == nil {
		t.Fatal("beginSurfaceDraw succeeded, want the injected ResizeBuffers failure")
	}
	if got := fake.resizes[swapChainKey(b.swapChain)]; got != 1 {
		t.Errorf("drawn surface's swap chain resized %d times, want 1", got)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End: %v", err)
	}
	if fake.misuses != 0 {
		t.Errorf("%d invalid command list calls", fake.misuses)
	}
}

// A failed swap chain resize in the middle of a frame is Recoverable: the command list stays open,
// so End still transitions the other drawn surfaces to PRESENT before presenting them.
func TestGraphics12FailedResizeKeepsOtherSurfacesPresentable(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	a := newFakeSurface12(g)
	b := newFakeSurface12(g)
	b.swapChain.shrinkRequested = true
	fake.resizeHR = fakeE_OUTOFMEMORY

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	drawFakeScreen(t, g, a)
	err := g.beginSurfaceDraw(b)
	if err == nil {
		t.Fatal("beginSurfaceDraw succeeded, want the injected ResizeBuffers failure")
	}
	if isDeviceLostErr(err) || g.lost != nil {
		t.Fatalf("a failed ResizeBuffers latched the device lost: %v", err)
	}
	if !g.drawCommandListOpen || !fake.listOpen {
		t.Fatal("the command list is closed after a failed resize")
	}
	if b.hasRenderTargets() || b.drawn {
		t.Errorf("surface of the failed resize: render targets=%t, drawn=%t, want neither", b.hasRenderTargets(), b.drawn)
	}

	aBackBuffer := a.renderTargets[a.backBufferIndex]
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End: %v", err)
	}
	if got := fake.presents[swapChainKey(a.swapChain)]; got != 1 {
		t.Errorf("drawn surface presented %d times, want 1", got)
	}
	if !fake.submittedPresentBarrier(aBackBuffer) {
		t.Error("drawn surface presented without its back buffer transitioned to PRESENT")
	}
	if got := fake.presents[swapChainKey(b.swapChain)]; got != 0 {
		t.Errorf("surface of the failed resize presented %d times, want 0", got)
	}
	if fake.misuses != 0 {
		t.Errorf("%d invalid command list calls", fake.misuses)
	}

	// The next draw to b retries the resize, as b has no render targets, even with no shrink
	// pending.
	b.swapChain.shrinkRequested = false
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := g.beginSurfaceDraw(b); err == nil {
		t.Fatal("beginSurfaceDraw succeeded, want the injected ResizeBuffers failure")
	}
	if got := fake.resizes[swapChainKey(b.swapChain)]; got != 2 {
		t.Errorf("swap chain resized %d times, want 2", got)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End: %v", err)
	}
	if fake.misuses != 0 {
		t.Errorf("%d invalid command list calls", fake.misuses)
	}
}

// A failure that leaves the command list or the GPU in an unknown state is Terminal: it latches
// the device lost, and End and every later Begin return it without touching the device.
func TestGraphics12CommandListFailureLatchesDeviceLost(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	a := newFakeSurface12(g)

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	drawFakeScreen(t, g, a)
	fake.closeHR = fakeE_FAIL
	err := g.End(graphicsdriver.FlushModePresent)
	if !isDeviceLostErr(err) {
		t.Fatalf("End with a failing Close returned %v, want a device lost error", err)
	}
	if got := fake.presents[swapChainKey(a.swapChain)]; got != 0 {
		t.Errorf("surface presented %d times after its frame failed to submit, want 0", got)
	}

	resets := fake.allocatorResets
	for _, f := range []func() error{
		g.Begin,
		func() error { return g.End(graphicsdriver.FlushModePresent) },
		g.FinishForcedFrame,
		g.flushDrawCommandList,
	} {
		if got := f(); got != err {
			t.Errorf("got %v after the device was lost, want the latched %v", got, err)
		}
	}
	if fake.allocatorResets != resets {
		t.Error("the device was used after it was lost")
	}
}

// Surface.Dispose has no error result: a failed GPU wait in it latches the device lost, so the End
// that closes the frame reports it.
func TestGraphics12DisposeWaitFailureReachesEnd(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	a := newFakeSurface12(g)
	b := newFakeSurface12(g)

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	drawFakeScreen(t, g, a)
	fake.signalHR = fakeE_FAIL
	b.Dispose()
	if slices.Contains(g.surfaces, b) {
		t.Error("disposed surface is still presented")
	}
	if b.swapChain == nil {
		t.Error("swap chain released although the GPU might still use it")
	}

	if err := g.End(graphicsdriver.FlushModePresent); !isDeviceLostErr(err) {
		t.Fatalf("End after a failed wait in Dispose returned %v, want a device lost error", err)
	}
	if fake.misuses != 0 {
		t.Errorf("%d invalid command list calls", fake.misuses)
	}
}

// B1: After surface12.Dispose() latches device-lost mid-batch, every draw/upload/resource-creation
// method must return the latched lost error without recording into the closed command list.
// Calling command-recording methods while !drawCommandListOpen (even with lost == nil) must also
// fail without touching the command list.
func TestGraphics12LostAndClosedCommandListGuards(t *testing.T) {
	t.Run("mid-batch dispose latches lost", func(t *testing.T) {
		g, fake := newFakeGraphics12(t)
		a := newFakeSurface12(g)
		b := newFakeSurface12(g)
		img := &image12{
			graphics:  g,
			width:     16,
			height:    16,
			format:    graphicsdriver.PixelFormatRGBA8,
			texture:   &_ID3D12Resource{vtbl: &fakeResourceVtbl},
			hasDSV:    true,
			dsvHandle: _D3D12_CPU_DESCRIPTOR_HANDLE{ptr: 0x3000},
		}
		sh := &shader12{graphics: g}
		pix := make([]byte, 4*2*2)
		args := []graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 2, 2)}}

		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		fake.signalHR = fakeE_FAIL
		b.Dispose()
		if g.lost == nil || !isDeviceLostErr(g.lost) {
			t.Fatalf("g.lost = %v, want latched deviceLostError", g.lost)
		}
		wantLost := g.lost

		if err := g.SetVertices([]float32{1, 2, 3}, []uint32{0, 1, 2}); err != wantLost {
			t.Errorf("SetVertices = %v, want latched %v", err, wantLost)
		}
		if err := g.SetQuadInstances([]graphics.QuadInstance{{}}); err != wantLost {
			t.Errorf("SetQuadInstances = %v, want latched %v", err, wantLost)
		}
		if err := g.DrawTriangles(img, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 3}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, make([]uint32, graphics.PreservedUniformDwordCount), graphicsdriver.UniformVersions{Internal: 1}); err != wantLost {
			t.Errorf("DrawTriangles = %v, want latched %v", err, wantLost)
		}
		if err := g.DrawQuads(img, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, make([]uint32, graphics.PreservedUniformDwordCount), graphicsdriver.UniformVersions{Internal: 1}); err != wantLost {
			t.Errorf("DrawQuads = %v, want latched %v", err, wantLost)
		}
		if _, err := g.newScreenImage(a, 640, 480); err != wantLost {
			t.Errorf("newScreenImage = %v, want latched %v", err, wantLost)
		}
		if _, err := g.newImage(16, 16, graphicsdriver.PixelFormatRGBA8, false); err != wantLost {
			t.Errorf("newImage = %v, want latched %v", err, wantLost)
		}
		if err := img.WritePixels(args); err != wantLost {
			t.Errorf("WritePixels = %v, want latched %v", err, wantLost)
		}
		if err := img.ReadPixels(args); err != wantLost {
			t.Errorf("ReadPixels = %v, want latched %v", err, wantLost)
		}
		if err := img.ClearDepth(1.0, image.Rect(0, 0, 16, 16)); err != wantLost {
			t.Errorf("ClearDepth = %v, want latched %v", err, wantLost)
		}
		if fake.misuses != 0 {
			t.Errorf("%d invalid command list calls after mid-batch device lost", fake.misuses)
		}
	})

	t.Run("closed command list without device lost", func(t *testing.T) {
		g, fake := newFakeGraphics12(t)
		img := &image12{
			graphics:  g,
			width:     16,
			height:    16,
			format:    graphicsdriver.PixelFormatRGBA8,
			texture:   &_ID3D12Resource{vtbl: &fakeResourceVtbl},
			hasDSV:    true,
			dsvHandle: _D3D12_CPU_DESCRIPTOR_HANDLE{ptr: 0x3000},
		}
		sh := &shader12{graphics: g}
		pix := make([]byte, 4*2*2)
		args := []graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 2, 2)}}

		if g.drawCommandListOpen || g.lost != nil {
			t.Fatalf("unexpected initial state: open=%t lost=%v", g.drawCommandListOpen, g.lost)
		}
		if err := g.DrawTriangles(img, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 3}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, make([]uint32, graphics.PreservedUniformDwordCount), graphicsdriver.UniformVersions{Internal: 1}); err == nil {
			t.Error("DrawTriangles succeeded with closed command list")
		}
		if err := g.DrawQuads(img, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, make([]uint32, graphics.PreservedUniformDwordCount), graphicsdriver.UniformVersions{Internal: 1}); err == nil {
			t.Error("DrawQuads succeeded with closed command list")
		}
		if err := img.WritePixels(args); err == nil {
			t.Error("WritePixels succeeded with closed command list")
		}
		if err := img.ReadPixels(args); err == nil {
			t.Error("ReadPixels succeeded with closed command list")
		}
		if err := img.ClearDepth(1.0, image.Rect(0, 0, 16, 16)); err == nil {
			t.Error("ClearDepth succeeded with closed command list")
		}
		if fake.misuses != 0 {
			t.Errorf("%d invalid command list calls with closed command list", fake.misuses)
		}
	})
}

// B4: SupportsDirectComposition returns the cached probe result and IsOccluded guards nil
// graphicsInfra, so both are safe after Close() and under concurrent goroutine reads.
func TestGraphics12SupportsDCompAndIsOccludedSafeAfterClose(t *testing.T) {
	g, _ := newFakeGraphics12(t)
	g.supportsDirectComposition = true
	g.graphicsInfra.occluded.Store(true)

	if !g.SupportsDirectComposition() {
		t.Fatal("SupportsDirectComposition() = false, want true")
	}
	if !g.IsOccluded() {
		t.Fatal("IsOccluded() = false, want true before Close")
	}

	// Concurrent reads while open.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				if !g.SupportsDirectComposition() {
					t.Errorf("concurrent SupportsDirectComposition() = false, want true")
					return
				}
				_ = g.IsOccluded()
			}
		}()
	}
	wg.Wait()

	// Release via Close() (clears graphicsInfra and commandQueue).
	g.graphicsInfra.graphicsInfraResources = &graphicsInfraResources{}
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if g.graphicsInfra != nil || g.commandQueue != nil {
		t.Fatalf("Close did not clear graphicsInfra (%v) or commandQueue (%v)", g.graphicsInfra, g.commandQueue)
	}

	// Must remain safe after Close() and concurrently.
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				if !g.SupportsDirectComposition() {
					t.Errorf("post-Close SupportsDirectComposition() = false, want true")
					return
				}
				if g.IsOccluded() {
					t.Errorf("post-Close IsOccluded() = true, want false")
					return
				}
			}
		}()
	}
	wg.Wait()
}

// B5: newScreenImage and resizeSwapChainDesktop must clear s.drawn so an earlier intermediate
// draw does not leave a replaced or resized surface marked drawn for End(FlushModePresent).
func TestGraphics12NewScreenImageAndResizeClearDrawn(t *testing.T) {
	t.Run("newScreenImage clears drawn when reusing buffers", func(t *testing.T) {
		g, fake := newFakeGraphics12(t)
		s := newFakeSurface12(g)
		s.window = 1
		s.rtvDescriptorHeap = &_ID3D12DescriptorHeap{vtbl: &fakeHeapVtbl}
		s.swapChain.tree = &dcompTree{}

		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		drawFakeScreen(t, g, s)
		if !s.drawn {
			t.Fatal("expected s.drawn == true after drawFakeScreen")
		}
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("End(Intermediate): %v", err)
		}

		if err := g.Begin(); err != nil {
			t.Fatalf("Begin 2: %v", err)
		}
		if _, err := s.NewScreenImage(800, 600); err != nil {
			t.Fatalf("NewScreenImage: %v", err)
		}
		if s.drawn {
			t.Fatal("s.drawn remained true after NewScreenImage")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("End(Present): %v", err)
		}
		if got := fake.presents[swapChainKey(s.swapChain)]; got != 0 {
			t.Errorf("undrawn replaced screen image was presented %d times, want 0", got)
		}
		if fake.misuses != 0 {
			t.Errorf("%d invalid command list calls", fake.misuses)
		}
	})

	t.Run("resizeSwapChainDesktop clears drawn", func(t *testing.T) {
		g, fake := newFakeGraphics12(t)
		g.device = &_ID3D12Device{vtbl: &fakeDeviceVtbl}
		s := newFakeSurface12(g)
		s.rtvDescriptorHeap = &_ID3D12DescriptorHeap{vtbl: &fakeHeapVtbl}

		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		drawFakeScreen(t, g, s)
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("End(Intermediate): %v", err)
		}
		if !s.drawn {
			t.Fatal("expected s.drawn == true after intermediate draw")
		}

		if err := g.Begin(); err != nil {
			t.Fatalf("Begin 2: %v", err)
		}
		if err := g.resizeSwapChainDesktop(s, 800, 600); err != nil {
			t.Fatalf("resizeSwapChainDesktop: %v", err)
		}
		if s.drawn {
			t.Fatal("s.drawn remained true after resizeSwapChainDesktop")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("End(Present): %v", err)
		}
		if got := fake.presents[swapChainKey(s.swapChain)]; got != 0 {
			t.Errorf("resized surface without subsequent draw was presented %d times, want 0", got)
		}
		if fake.misuses != 0 {
			t.Errorf("%d invalid command list calls", fake.misuses)
		}
	})
}

// B8 + O2: Geometry rings avoid the old arbitrary 16-batch drain cliff for small batches, do not
// Map/Unmap per call, drain and reset the command allocator when the 16 MiB ring budget fills
// across sustained End(FlushModeIntermediate) calls, and preserve active geometry views across
// unrelated finishGPUWork drains.
func TestGraphics12IntermediateDrainResetsAllocator(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	g.device = &_ID3D12Device{vtbl: &fakeDeviceVtbl}

	smallVerts := make([]float32, graphics.VertexFloatCount*4)
	smallIdx := []uint32{0, 1, 2, 1, 2, 3}

	// 20 small intermediate batches fit easily inside the initial 64 KiB persistently mapped rings:
	// no arbitrary 16-batch stall, only 2 Map calls total (1 vertex ring + 1 index ring), 0 Unmaps.
	for i := range 20 {
		if err := g.Begin(); err != nil {
			t.Fatalf("small Begin %d: %v", i, err)
		}
		if err := g.SetVertices(smallVerts, smallIdx); err != nil {
			t.Fatalf("small SetVertices %d: %v", i, err)
		}
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("small End %d: %v", i, err)
		}
	}
	if fake.allocatorResets != 1 {
		t.Fatalf("small batches triggered unexpected allocator resets: got %d, want 1", fake.allocatorResets)
	}
	if fake.mapCalls != 2 || fake.unmapCalls != 0 {
		t.Fatalf("small batches Map/Unmap = (%d, %d), want (2, 0)", fake.mapCalls, fake.unmapCalls)
	}

	// Sustained large batches across FlushModeIntermediate eventually hit the 16 MiB vertex ring
	// budget, draining via finishGPUWork(true) which resets drawCommandAllocators[frameIndex].
	largeVerts := make([]float32, 1024*1024) // 4 MiB per call
	resetsBeforeLarge := fake.allocatorResets
	for i := range 5 {
		if err := g.Begin(); err != nil {
			t.Fatalf("large Begin %d: %v", i, err)
		}
		if err := g.SetVertices(largeVerts, smallIdx); err != nil {
			t.Fatalf("large SetVertices %d: %v", i, err)
		}
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("large End %d: %v", i, err)
		}
	}
	if fake.allocatorResets <= resetsBeforeLarge {
		t.Fatalf("allocatorResets did not advance on ring-exhaustion drain: before=%d after=%d", resetsBeforeLarge, fake.allocatorResets)
	}

	// Unrelated mid-frame finishGPUWork(true) MUST NOT reset geometry rings or clear active views.
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin before mid-frame drain: %v", err)
	}
	if err := g.SetVertices(smallVerts, smallIdx); err != nil {
		t.Fatalf("SetVertices before mid-frame drain: %v", err)
	}
	if err := g.SetQuadInstances([]graphics.QuadInstance{{DstX0: 1, DstY0: 2, DstX1: 3, DstY1: 4}}); err != nil {
		t.Fatalf("SetQuadInstances before mid-frame drain: %v", err)
	}
	wantVB := g.activeVertexBuffer
	wantIB := g.activeIndexBuffer
	wantQB := g.activeQuadBuffer
	wantVOff := g.vertexRings[g.frameIndex].offset
	wantIOff := g.indexRings[g.frameIndex].offset
	wantQOff := g.quadRings[g.frameIndex].offset
	if err := g.finishGPUWork(true); err != nil {
		t.Fatalf("finishGPUWork(true): %v", err)
	}
	if g.activeVertexBuffer != wantVB || g.activeIndexBuffer != wantIB || g.activeQuadBuffer != wantQB {
		t.Fatal("finishGPUWork(true) clobbered active geometry buffer views")
	}
	if g.vertexRings[g.frameIndex].offset != wantVOff || g.indexRings[g.frameIndex].offset != wantIOff || g.quadRings[g.frameIndex].offset != wantQOff {
		t.Fatal("finishGPUWork(true) reset geometry rings mid-batch")
	}

	// finishGPUWork(false) outside an open list must leave prevBeginFrameIndex == -1 so the next
	// Begin resets the allocator.
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End(Intermediate): %v", err)
	}
	if err := g.finishGPUWork(false); err != nil {
		t.Fatalf("finishGPUWork(false): %v", err)
	}
	if g.prevBeginFrameIndex != -1 {
		t.Fatalf("prevBeginFrameIndex after finishGPUWork(false) = %d, want -1", g.prevBeginFrameIndex)
	}
	resetsBeforeNextBegin := fake.allocatorResets
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin after finishGPUWork(false): %v", err)
	}
	if fake.allocatorResets != resetsBeforeNextBegin+1 {
		t.Fatalf("allocatorResets after Begin = %d, want %d", fake.allocatorResets, resetsBeforeNextBegin+1)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End(EndFrame): %v", err)
	}
	if g.activeVertexBuffer.SizeInBytes != 0 || g.activeIndexBuffer.SizeInBytes != 0 || g.activeQuadBuffer.SizeInBytes != 0 {
		t.Fatal("End(EndFrame) did not clear active geometry buffer views")
	}
	if fake.misuses != 0 {
		t.Errorf("%d invalid command list calls", fake.misuses)
	}
}

// B9: ID3D12Fence::GetCompletedValue() returns math.MaxUint64 when the device has been removed.
// moveToNextFrame must treat that sentinel as device-lost rather than normal completion.
func TestGraphics12FenceDeviceRemovedSentinel(t *testing.T) {
	if !is64bit {
		t.Skip("syscall.NewCallback cannot return 64-bit values in EAX:EDX on 32-bit")
	}

	t.Run("nil device falls back to DXGI_ERROR_DEVICE_REMOVED", func(t *testing.T) {
		g, fake := newFakeGraphics12(t)
		fake.fenceCompleted = math.MaxUint64

		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		err := g.End(graphicsdriver.FlushModePresent)
		if !isDeviceLostErr(err) {
			t.Fatalf("End returned %v, want deviceLostError", err)
		}
		if !errors.Is(err, _DXGI_ERROR_DEVICE_REMOVED) {
			t.Errorf("End error = %v, want wrapping DXGI_ERROR_DEVICE_REMOVED", err)
		}
		if g.lost != err {
			t.Errorf("g.lost = %v, want %v", g.lost, err)
		}
	})

	t.Run("device GetDeviceRemovedReason is reported", func(t *testing.T) {
		g, fake := newFakeGraphics12(t)
		g.device = &_ID3D12Device{vtbl: &fakeDeviceVtbl}
		fake.fenceCompleted = math.MaxUint64
		fake.deviceRemovedHR = uintptr(_DXGI_ERROR_DEVICE_HUNG)

		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		err := g.End(graphicsdriver.FlushModePresent)
		if !isDeviceLostErr(err) {
			t.Fatalf("End returned %v, want deviceLostError", err)
		}
		if !errors.Is(err, _DXGI_ERROR_DEVICE_HUNG) {
			t.Errorf("End error = %v, want wrapping DXGI_ERROR_DEVICE_HUNG", err)
		}
		if g.lost != err {
			t.Errorf("g.lost = %v, want %v", g.lost, err)
		}
	})
}

// O3: graphics12 advertises SupportsInstancedQuads, validates shader/buffer state, copies quads
// into the persistently mapped quad ring, binds vertex slot 0 without an index buffer, and issues
// DrawInstanced(6, count, 0, offset) skipping empty regions.
func TestGraphics12InstancedQuads(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	g.device = &_ID3D12Device{vtbl: &fakeDeviceVtbl}
	g.rtvDescriptorSize = 32
	g.rtvPool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_RTV, g.rtvDescriptorSize)
	g.pipelineStates.rootSignature = &_ID3D12RootSignature{}
	g.pipelineStates.shaderDescriptorHeap = &_ID3D12DescriptorHeap{vtbl: &fakeHeapVtbl}
	g.pipelineStates.shaderDescriptorSize = 32
	g.pipelineStates.shaderDescriptorCPUStart = _D3D12_CPU_DESCRIPTOR_HANDLE{ptr: 0x10000}
	g.pipelineStates.shaderDescriptorGPUStart = _D3D12_GPU_DESCRIPTOR_HANDLE{ptr: 0x20000}

	if !g.Capabilities().SupportsInstancedQuads {
		t.Fatal("Capabilities().SupportsInstancedQuads = false, want true")
	}

	dst := &image12{
		graphics: g,
		width:    64,
		height:   64,
		format:   graphicsdriver.PixelFormatRGBA8,
		texture:  &_ID3D12Resource{vtbl: &fakeResourceVtbl},
		resState: _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE,
	}
	src := &image12{
		graphics: g,
		width:    32,
		height:   32,
		format:   graphicsdriver.PixelFormatRGBA8,
		texture:  &_ID3D12Resource{vtbl: &fakeResourceVtbl},
		resState: _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE,
	}
	quadPSO := &_ID3D12PipelineState{}
	sh2D := &shader12{
		graphics: g,
		pipelineStates: map[pipelineStateKey]*_ID3D12PipelineState{
			{
				blend:          graphicsdriver.BlendSourceOver,
				rtvFormat:      _DXGI_FORMAT_R8G8B8A8_UNORM,
				dsvFormat:      _DXGI_FORMAT_UNKNOWN,
				instancedQuads: true,
			}: quadPSO,
		},
	}
	sh3D := &shader12{graphics: g, is3D: true}
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)
	versions := graphicsdriver.UniformVersions{Internal: 1}
	regions := []graphicsdriver.QuadDstRegion{
		{Region: image.Rect(0, 0, 32, 32), QuadCount: 3},
		{Region: image.Rect(0, 0, 16, 16), QuadCount: 0},
		{Region: image.Rect(32, 0, 64, 64), QuadCount: 5},
	}

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{src}, nil, regions, 0, graphicsdriver.BlendSourceOver, uniforms, versions); err == nil {
		t.Fatal("DrawQuads with nil shader succeeded")
	}
	if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{src}, sh3D, regions, 0, graphicsdriver.BlendSourceOver, uniforms, versions); err == nil {
		t.Fatal("DrawQuads with 3D shader succeeded")
	}
	if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{src}, sh2D, regions, 0, graphicsdriver.BlendSourceOver, uniforms, versions); err == nil {
		t.Fatal("DrawQuads without SetQuadInstances succeeded")
	}

	// Empty or all-zero-count dstRegions must early-return cleanly without marking a surface
	// drawn, touching uniforms, or requiring an active quad buffer.
	undrawnSurface := newFakeSurface12(g)
	if err := g.DrawQuads(undrawnSurface.screenImage, [graphics.ShaderSrcImageCount]graphicsdriver.Image{src}, sh2D, nil, 0, graphicsdriver.BlendSourceOver, nil, versions); err != nil {
		t.Fatalf("DrawQuads with nil dstRegions: %v", err)
	}
	if err := g.DrawQuads(undrawnSurface.screenImage, [graphics.ShaderSrcImageCount]graphicsdriver.Image{src}, sh2D, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 8, 8), QuadCount: 0}}, 0, graphicsdriver.BlendSourceOver, nil, versions); err != nil {
		t.Fatalf("DrawQuads with zero-count dstRegions: %v", err)
	}
	if undrawnSurface.drawn || g.needFlushDrawCommandList || len(fake.drawInstancedCalls) != 0 {
		t.Fatalf("zero-quad DrawQuads mutated state: drawn=%v needFlush=%v draws=%d", undrawnSurface.drawn, g.needFlushDrawCommandList, len(fake.drawInstancedCalls))
	}

	quads := make([]graphics.QuadInstance, 10)
	for i := range quads {
		quads[i] = graphics.QuadInstance{
			DstX0: float32(i), DstY0: float32(i + 1), DstX1: float32(i + 10), DstY1: float32(i + 11),
			SrcX0: 0, SrcY0: 0, SrcX1: 1, SrcY1: 1,
			ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1,
		}
	}
	if err := g.SetQuadInstances(quads); err != nil {
		t.Fatalf("SetQuadInstances: %v", err)
	}

	// Verify quad bytes were written directly into the persistently mapped ring buffer.
	ringBufKey := uintptr(unsafe.Pointer(g.quadRings[g.frameIndex].buffer))
	writtenQuads := unsafe.Slice((*graphics.QuadInstance)(unsafe.Pointer(&fake.bufferData[ringBufKey][0])), len(quads))
	if !slices.Equal(writtenQuads, quads) {
		t.Fatal("quad ring data mismatch after SetQuadInstances")
	}

	if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{src}, sh2D, regions, 2, graphicsdriver.BlendSourceOver, uniforms, versions); err != nil {
		t.Fatalf("DrawQuads: %v", err)
	}
	if fake.indexBufferSets != 0 {
		t.Errorf("DrawQuads bound index buffer %d times, want 0", fake.indexBufferSets)
	}
	if len(fake.vertexBufferViews) != 1 || fake.vertexBufferViews[0].StrideInBytes != graphics.QuadInstanceBytes {
		t.Fatalf("vertexBufferViews = %+v, want 1 view with StrideInBytes=%d", fake.vertexBufferViews, graphics.QuadInstanceBytes)
	}
	wantDraws := [][4]uint32{
		{6, 3, 0, 2},
		{6, 5, 0, 5},
	}
	if !slices.Equal(fake.drawInstancedCalls, wantDraws) {
		t.Fatalf("DrawInstanced calls = %v, want %v", fake.drawInstancedCalls, wantDraws)
	}
	if len(fake.drawIndexedCalls) != 0 {
		t.Errorf("DrawQuads issued %d DrawIndexedInstanced calls, want 0", len(fake.drawIndexedCalls))
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End: %v", err)
	}
	if fake.misuses != 0 {
		t.Errorf("%d invalid command list calls", fake.misuses)
	}
}

// O6: Offscreen RTV/DSV descriptors come from pooled heaps and screen/offscreen setAsRenderTarget
// reuse cached CPU handles with zero GetCPUDescriptorHandleForHeapStart COM calls.
func TestGraphics12PooledRTVDSVAndCachedHandles(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	g.device = &_ID3D12Device{vtbl: &fakeDeviceVtbl}
	g.rtvDescriptorSize = 32
	g.dsvDescriptorSize = 32
	g.rtvPool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_RTV, g.rtvDescriptorSize)
	g.dsvPool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_DSV, g.dsvDescriptorSize)

	img1, err := g.NewDepthImage(32, 32, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewDepthImage 1: %v", err)
	}
	img2, err := g.NewDepthImage(32, 32, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewDepthImage 2: %v", err)
	}
	// Both depth images share one DSV pool chunk (1 heap created, 1 heap-start query).
	if fake.heapsCreated != 1 || fake.heapStartCalls != 1 {
		t.Fatalf("after 2 depth images: heapsCreated=%d heapStartCalls=%d, want (1, 1)", fake.heapsCreated, fake.heapStartCalls)
	}

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	im1 := img1.(*image12)
	im2 := img2.(*image12)
	if err := im1.setAsRenderTarget(g.drawCommandList, g.device); err != nil {
		t.Fatalf("setAsRenderTarget img1: %v", err)
	}
	if err := im2.setAsRenderTarget(g.drawCommandList, g.device); err != nil {
		t.Fatalf("setAsRenderTarget img2: %v", err)
	}
	// 1 RTV pool chunk + 1 DSV pool chunk = 2 total heaps and 2 heap-start queries.
	if fake.heapsCreated != 2 || fake.heapStartCalls != 2 {
		t.Fatalf("after first RTV allocs: heapsCreated=%d heapStartCalls=%d, want (2, 2)", fake.heapsCreated, fake.heapStartCalls)
	}

	// Repeated setAsRenderTarget and ClearDepth on offscreen & cached screen images must make ZERO
	// GetCPUDescriptorHandleForHeapStart COM calls.
	s := newFakeSurface12(g)
	s.rtvDescriptorHeap = &_ID3D12DescriptorHeap{vtbl: &fakeHeapVtbl}
	s.rtvStart = _D3D12_CPU_DESCRIPTOR_HANDLE{ptr: 0x90000}
	startCallsBefore := fake.heapStartCalls
	for range 5 {
		if err := im1.setAsRenderTarget(g.drawCommandList, g.device); err != nil {
			t.Fatalf("repeat setAsRenderTarget img1: %v", err)
		}
		if err := im2.setAsRenderTarget(g.drawCommandList, g.device); err != nil {
			t.Fatalf("repeat setAsRenderTarget img2: %v", err)
		}
		if err := s.screenImage.setAsRenderTarget(g.drawCommandList, g.device); err != nil {
			t.Fatalf("repeat setAsRenderTarget screen: %v", err)
		}
	}
	if err := im1.ClearDepth(0.5, image.Rect(0, 0, 16, 16)); err != nil {
		t.Fatalf("ClearDepth partial: %v", err)
	}
	if g.clearDepthRect[0] != (_D3D12_RECT{left: 0, top: 0, right: 16, bottom: 16}) {
		t.Fatalf("clearDepthRect[0] = %+v, want {0 0 16 16}", g.clearDepthRect[0])
	}
	if err := im1.ClearDepth(1.0, image.Rect(0, 0, 32, 32)); err != nil {
		t.Fatalf("ClearDepth full: %v", err)
	}
	if fake.clearDSVCalls != 3 {
		t.Fatalf("ClearDepthStencilView calls = %d, want 3 (pending full + partial + full)", fake.clearDSVCalls)
	}
	if fake.lastClearedDSV != im1.dsvHandle.ptr {
		t.Fatalf("lastClearedDSV = %#x, want cached %#x", fake.lastClearedDSV, im1.dsvHandle.ptr)
	}
	if fake.heapStartCalls != startCallsBefore {
		t.Fatalf("setAsRenderTarget/ClearDepth called GetCPUDescriptorHandleForHeapStart %d times, want 0", fake.heapStartCalls-startCallsBefore)
	}

	// Disposing returns slots to pools; releaseMembers releases both chunk heaps.
	im1.disposeImpl()
	im2.disposeImpl()
	if len(g.rtvPool.free) != 2 || len(g.dsvPool.free) != 2 {
		t.Fatalf("pool free lists after dispose = (rtv=%d, dsv=%d), want (2, 2)", len(g.rtvPool.free), len(g.dsvPool.free))
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End: %v", err)
	}
	g.releaseMembers()
	if fake.heapsReleased != 2 {
		t.Fatalf("heapsReleased after releaseMembers = %d, want 2", fake.heapsReleased)
	}
}

// O7: End(FlushModePresent) batches all drawn surfaces' PRESENT barriers into a single
// ID3D12GraphicsCommandList::ResourceBarrier call.
func TestGraphics12EndBatchesPresentBarriers(t *testing.T) {
	g, fake := newFakeGraphics12(t)
	s1 := newFakeSurface12(g)
	s2 := newFakeSurface12(g)
	s3 := newFakeSurface12(g)

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	drawFakeScreen(t, g, s1)
	drawFakeScreen(t, g, s2)
	drawFakeScreen(t, g, s3)

	fake.resourceBarrierCalls = 0
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End(Present): %v", err)
	}
	if fake.resourceBarrierCalls != 1 {
		t.Fatalf("End(Present) issued %d ResourceBarrier calls for 3 drawn surfaces, want 1 batched call", fake.resourceBarrierCalls)
	}
	for i, s := range []*surface12{s1, s2, s3} {
		if !fake.submittedPresentBarrier(s.renderTargets[0]) {
			t.Errorf("surface %d missing PRESENT barrier", i)
		}
	}
	if fake.misuses != 0 {
		t.Errorf("%d invalid command list calls", fake.misuses)
	}
}
