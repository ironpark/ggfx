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
	"math"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

const (
	// minUploadArenaSize is the initial upload arena size per frame slot: enough for typical
	// glyph and sprite-region uploads without growing.
	minUploadArenaSize = 256 * 1024

	// maxUploadArenaSize bounds each frame slot's persistently mapped upload arena (and any
	// retained backing buffer after reset). 16 MiB fits a full 2048x2048 RGBA8 atlas page in
	// one frame slot (32 MiB across frameCount=2 slots) while staying well within 32-bit
	// (GOARCH=386) virtual address space limits. Transfers larger than this budget use an
	// exact-size one-off upload buffer released on the next fence completion.
	maxUploadArenaSize = 16 * 1024 * 1024

	// minReadbackBufferSize and maxReadbackBufferSize bound the retained readback buffer reused
	// across ReadPixels calls. ReadPixels calls larger than maxReadbackBufferSize use a one-off
	// readback buffer released immediately before ReadPixels returns.
	minReadbackBufferSize = 64 * 1024
	maxReadbackBufferSize = 16 * 1024 * 1024
)

func createMappedUploadBuffer(device *_ID3D12Device, size uint64) (*_ID3D12Resource, unsafe.Pointer, error) {
	b, err := createBuffer(device, size, _D3D12_HEAP_TYPE_UPLOAD)
	if err != nil {
		return nil, nil, err
	}
	// An upload heap resource can stay mapped while the GPU reads it; the CPU only writes it.
	m, err := b.Map(0, &_D3D12_RANGE{Begin: 0, End: 0})
	if err != nil {
		b.Release()
		return nil, nil, err
	}
	if m == nil {
		b.Release()
		return nil, nil, fmt.Errorf("directx: ID3D12Resource::Map failed")
	}
	return b, m, nil
}

// geometryRing12 is one frame slot's persistently mapped upload ring for vertex, index, or
// instanced-quad data.
//
// Safety invariant: finishGPUWork does NOT reset geometryRing12 because mid-frame drains from
// DrawTriangles/DrawQuads (uniform/SRV exhaustion), WritePixels (upload arena exhaustion), or
// resizeSwapChainDesktop must preserve the activeVertexBuffer/activeIndexBuffer/activeQuadBuffer
// slices referenced by remaining draws in the same batch. Geometry rings are reset only on
// SetVertices/SetQuadInstances ring exhaustion (after finishGPUWork drains the GPU), on frame
// completion in End, or on Trim/Close.
type geometryRing12 struct {
	buffer     *_ID3D12Resource
	gpuAddress _D3D12_GPU_VIRTUAL_ADDRESS
	data       unsafe.Pointer
	size       uint64
	offset     uint64
	peakUse    uint64

	retired      []*_ID3D12Resource
	retiredBytes uint64
}

func (r *geometryRing12) hasRoom(needBytes uint64) bool {
	return geometryRingHasRoom(r.size, r.offset, r.retiredBytes, needBytes)
}

func (r *geometryRing12) alloc(device *_ID3D12Device, size uint64) (_D3D12_GPU_VIRTUAL_ADDRESS, unsafe.Pointer, error) {
	if size == 0 {
		return 0, nil, nil
	}
	alignedSize := alignUpGeometryRing(size)
	if alignedSize == math.MaxUint64 {
		return 0, nil, fmt.Errorf("directx: geometry ring allocation size %d overflows alignment", size)
	}
	alignedOff := alignUpGeometryRing(r.offset)
	if r.buffer == nil || alignedOff > r.size || alignedSize > r.size-alignedOff {
		newSize := nextGeometryRingSize(r.size, alignedSize)
		if newSize > uint64(math.MaxInt) {
			return 0, nil, fmt.Errorf("directx: geometry ring allocation size %d exceeds address space limit", newSize)
		}
		if r.buffer != nil {
			if r.offset == 0 {
				r.buffer.Unmap(0, nil)
				r.buffer.Release()
			} else {
				r.retired = append(r.retired, r.buffer)
				r.retiredBytes += r.size
			}
		}
		r.buffer, r.gpuAddress, r.data, r.size, r.offset = nil, 0, nil, 0, 0

		b, m, err := createMappedUploadBuffer(device, newSize)
		if err != nil {
			return 0, nil, err
		}
		r.buffer = b
		r.gpuAddress = b.GetGPUVirtualAddress()
		r.data = m
		r.size = newSize
		alignedOff = 0
	}
	r.offset = alignedOff + alignedSize
	totalUsed := r.retiredBytes + r.offset
	if totalUsed < r.retiredBytes {
		totalUsed = maxGeometryRingBytes
	}
	r.peakUse = max(r.peakUse, totalUsed)
	return r.gpuAddress + _D3D12_GPU_VIRTUAL_ADDRESS(alignedOff), unsafe.Add(r.data, alignedOff), nil
}

func (r *geometryRing12) reset(use *recent.Peak) {
	for i, b := range r.retired {
		b.Unmap(0, nil)
		b.Release()
		r.retired[i] = nil
	}
	r.retired = r.retired[:0]
	r.retiredBytes = 0
	r.offset = 0

	var peak uint64
	if use != nil {
		peak = r.peakUse
		r.peakUse = 0
	}
	if r.buffer != nil {
		if shouldReleaseGeometryRing(r.size, peak, use) {
			r.buffer.Unmap(0, nil)
			r.buffer.Release()
			r.buffer, r.gpuAddress, r.data, r.size = nil, 0, nil, 0
		}
	} else if use != nil {
		use.ObserveNow(int(min(peak, maxGeometryRingBytes)))
	}
}

func (r *geometryRing12) release() {
	r.reset(nil)
	if r.buffer != nil {
		r.buffer.Unmap(0, nil)
		r.buffer.Release()
	}
	*r = geometryRing12{}
}

// uploadArena12 is one frame slot's bounded upload buffer pool for WritePixels copies.
//
// Fence and reuse invariant:
//   - Bytes in buffer[0:offset] and every buffer in retired may be referenced by
//     CopyTextureRegion commands recorded on drawCommandList or already submitted via an
//     earlier End(FlushModeIntermediate) during this frameIndex.
//   - No byte in buffer[0:offset] is overwritten, and no buffer in retired is unmapped or
//     released, until reset() runs.
//   - reset() is called only after the GPU has completed all commands previously submitted for
//     this frameIndex: either moveToNextFrame() waited for
//     fences[frameIndex] >= fenceValues[frameIndex], or waitForCommandQueue() signaled a new
//     fence value on fences[frameIndex] and waited for it on the FIFO DIRECT command queue
//     (covering both the just-submitted drawCommandList and any prior intermediate submissions).
//   - Therefore, once reset() returns, zero GPU commands reference any prior byte of this slot.
//
// Memory bound invariant:
//   - Ordinary arena storage (buffer plus any outgrown arena buffers in retired) never exceeds
//     maxUploadArenaSize (16 MiB) per slot, plus at most one oversized one-off buffer.
//   - When an ordinary allocation (size <= maxUploadArenaSize) does not fit in buffer and growing
//     would exceed maxUploadArenaSize (including any pending retired bytes), graphics12 drains the
//     command queue (even if drawCommandList is empty due to an intermediate submission) and
//     recycles the slot from offset 0.
//   - Oversized transfers (size > maxUploadArenaSize) use an exact-size one-off buffer stored in
//     retired and never folded into buffer; if retired already holds bytes, the slot is drained
//     first so at most one oversized one-off buffer is live per slot (a subsequent small upload
//     may still be served from existing free room in buffer while that single one-off is pending).
//   - On frame-end reset(use), buffer is released to shrink once recent.Peak ages out (60–120
//     frame-clock ticks with recent.ShrinkFactor hysteresis), returning temporary growth.
type uploadArena12 struct {
	buffer  *_ID3D12Resource
	data    unsafe.Pointer
	size    uint64
	offset  uint64
	peakUse uint64

	// retired holds previous arena buffers outgrown within the budget and exact-size one-off
	// buffers for transfers larger than maxUploadArenaSize. All are unmapped and released on reset.
	retired      []*_ID3D12Resource
	retiredBytes uint64
}

func (a *uploadArena12) reset(use *recent.Peak) {
	for i, b := range a.retired {
		b.Unmap(0, nil)
		b.Release()
		a.retired[i] = nil
	}
	a.retired = a.retired[:0]
	a.retiredBytes = 0
	a.offset = 0

	if use != nil {
		peak := a.peakUse
		a.peakUse = 0
		if a.buffer != nil {
			want := min(uint64(use.Capacity(int(a.size), int(peak), minUploadArenaSize)), maxUploadArenaSize)
			if want < a.size {
				a.buffer.Unmap(0, nil)
				a.buffer.Release()
				a.buffer, a.data, a.size = nil, nil, 0
			}
		}
	}
}

func (a *uploadArena12) release() {
	a.reset(nil)
	if a.buffer != nil {
		a.buffer.Unmap(0, nil)
		a.buffer.Release()
	}
	*a = uploadArena12{}
}

type graphics12 struct {
	debug             *_ID3D12Debug
	dredEnabled       bool
	device            *_ID3D12Device
	commandQueue      *_ID3D12CommandQueue
	rtvDescriptorSize uint32
	dsvDescriptorSize uint32
	rtvPool           descriptorPool12
	dsvPool           descriptorPool12

	fences         [frameCount]*_ID3D12Fence
	fenceValues    [frameCount]uint64
	fenceWaitEvent windows.Handle

	// drawCommandAllocators are command allocators for the DIRECT command list, which records both
	// draws and texture copies with resource barriers between them.
	drawCommandAllocators [frameCount]*_ID3D12CommandAllocator

	// drawCommandList is the DIRECT command list for draws and copies.
	//
	// Between Begin and End, drawCommandList is open unless lost is set: every path that closes it
	// in the middle of a frame (finishGPUWork, resizeSwapChainDesktop) reopens it or latches lost.
	// Outside a frame it is closed.
	drawCommandList          *_ID3D12GraphicsCommandList
	drawCommandListOpen      bool
	needFlushDrawCommandList bool

	// lost latches the first Terminal failure (§0.1 of docs/multilayer-remediation-plan.md): a
	// failed command list Close or Reset, command allocator Reset, fence Signal or GPU wait, or a
	// present that reports the device removed. After it is set, the command list's state and the
	// GPU's progress are unknown, so Begin, End, Trim and the GPU waits return lost without
	// touching the device. It is always a deviceLostError.
	lost error

	// drawListState is the state set on drawCommandList since its last Reset.
	drawListState drawListState12

	// uploadArenas hold per-frame bounded upload buffers for WritePixels, reset when the frame
	// completes and shrunk via uploadArenaUse.
	uploadArenas   [frameCount]uploadArena12
	uploadArenaUse recent.Peak

	// readbackBuffer is a bounded readback buffer reused across ReadPixels calls and shrunk via
	// readbackBufferUse. Transfers larger than maxReadbackBufferSize use a one-off buffer.
	// pendingReadbacks holds any readback buffer whose copy submission returned an error before
	// GPU completion was confirmed, so it is not released while a copy may still be in flight.
	readbackBuffer     *_ID3D12Resource
	readbackBufferSize uint64
	readbackBufferUse  recent.Peak
	pendingReadbacks   [frameCount][]*_ID3D12Resource

	// Persistently mapped per-frame geometry upload rings for vertices, indices, and instanced quads.
	vertexRings        [frameCount]geometryRing12
	vertexRingUse      recent.Peak
	indexRings         [frameCount]geometryRing12
	indexRingUse       recent.Peak
	quadRings          [frameCount]geometryRing12
	quadRingUse        recent.Peak
	activeVertexBuffer _D3D12_VERTEX_BUFFER_VIEW
	activeIndexBuffer  _D3D12_INDEX_BUFFER_VIEW
	activeQuadBuffer   _D3D12_VERTEX_BUFFER_VIEW

	graphicsInfra             *graphicsInfra
	supportsDirectComposition bool

	// surfaces are the surfaces that have render targets, in creation order.
	surfaces []*surface12

	// tmpSwapChains, tmpPresentSurfaces, and tmpPresentBarriers are temporary slices reused in End.
	tmpSwapChains      []*swapChain
	tmpPresentSurfaces []*surface12
	tmpPresentBarriers []_D3D12_RESOURCE_BARRIER_Transition

	// clearDepthRect is a scratch 1-element rect slice passed to ClearDepthStencilView (whose
	// purego call would otherwise cause a local []_D3D12_RECT to escape to the heap).
	clearDepthRect [1]_D3D12_RECT

	// frameIndex is the index of the frame resources: the vertex buffers, the command allocators, and
	// the fences. frameIndex cycles through frameCount frames independently of the swap chains' back
	// buffer indices, as each surface's swap chain has its own (see surface12.backBufferIndex).
	// frameIndex must stay stable within a frame.
	frameIndex          int
	prevBeginFrameIndex int

	disposedImages  [frameCount][]*image12
	disposedShaders [frameCount][]*shader12

	pipelineStates

	// External D3D shared texture support (dedicated monotonic retireFence independent of
	// frameCount slot fences so FlushModeIntermediate drains retire promptly).
	adapterLUID          _LUID
	supportsNV12         bool
	retireFence          *_ID3D12Fence
	retireSerial         uint64
	nextExtViewID        uint64
	extWaitSubmitted     bool
	activeExtImages      []*extRecord12
	pendingExtFenceWaits []extFenceWait12
	liveExternal         map[*extRecord12]struct{}
	retiredExternal      []*extRecord12
	extDispatcher        graphicsdriver.ExternalReleaseDispatcher

	// bgPainter paints the backgrounds of the surfaces' underlay visuals, on the host's threads. It is
	// set once, before any surface exists, and closed by Close. liveTrees are the DirectComposition
	// trees of all the surfaces that are not disposed, including those without a screen image, which
	// surfaces does not hold.
	bgPainter dcompSolidPainter
	liveTrees dcompTreeSet

	closed       bool
	closedAtomic atomic.Bool
}

var (
	_ graphicsdriver.Graphics              = (*graphics12)(nil)
	_ graphicsdriver.InstancedQuadDrawer   = (*graphics12)(nil)
	_ graphicsdriver.MainThreadRunner      = (*graphics12)(nil)
	_ graphicsdriver.D3DTextureImporter    = (*graphics12)(nil)
	_ graphicsdriver.ExternalReleasePoller = (*graphics12)(nil)
)

// extRecord12 is the backing of an external image: the resource, the state of all of its
// subresources, the producer's fence and the release callback. An image of one plane is the only
// reference to its record. The two planes of an NV12 texture share one, so that one barrier over
// all subresources transitions both, the fence is waited for once, whichever plane is used
// first, and the resource is released and the callback called once, after both are disposed.
type extRecord12 struct {
	resource *_ID3D12Resource
	state    _D3D12_RESOURCE_STATES
	// planeRefs is how many images of the record are not disposed yet: 1, or 2 for NV12.
	planeRefs      int
	waitFence      *_ID3D12Fence
	waitFenceValue uint64
	waitPending    bool
	waitQueued     bool

	usedInCurrentList bool
	lastUsedSerial    uint64
	stamped           bool
	retireSerial      uint64

	onRelease   func()
	comReleased bool
	cbTaken     bool
}

func (r *extRecord12) releaseCOM() {
	if r.comReleased {
		return
	}
	r.comReleased = true
	if r.resource != nil {
		r.resource.Release()
		r.resource = nil
	}
	if r.waitFence != nil {
		r.waitFence.Release()
		r.waitFence = nil
	}
}

func (r *extRecord12) takeCallback() func() {
	if r.cbTaken {
		return nil
	}
	r.cbTaken = true
	fn := r.onRelease
	r.onRelease = nil
	return fn
}

type extFenceWait12 struct {
	rec   *extRecord12
	fence *_ID3D12Fence
	value uint64
}

func newGraphics12(useWARP bool, useDebugLayer bool, useDRED bool, featureLevel _D3D_FEATURE_LEVEL) (*graphics12, error) {
	g := &graphics12{}

	// Initialize not only a device but also other members like a fence.
	// Even if initializing a device succeeds, initializing a fence might fail (#2142).
	if err := g.initializeDesktop(useWARP, useDebugLayer, useDRED, featureLevel); err != nil {
		return nil, err
	}

	return g, nil
}

func (g *graphics12) initializeDesktop(useWARP bool, useDebugLayer bool, useDRED bool, featureLevel _D3D_FEATURE_LEVEL) (ferr error) {
	if err := d3d12.Load(); err != nil {
		return err
	}

	// As g's lifetime is the same as the process's lifetime, debug and other objects are never released
	// if this initialization succeeds.

	// The debug interface is optional and might not exist.
	if useDebugLayer {
		d, err := _D3D12GetDebugInterface()
		if err != nil {
			return err
		}
		g.debug = d
		defer func() {
			if ferr != nil {
				g.debug.Release()
				g.debug = nil
			}
		}()
		g.debug.EnableDebugLayer()
	}

	// GGFX_DIRECTX's dred token enables Device Removed Extended Data so a device removal can be
	// diagnosed (the page-fault address and the GPU's last command). It must be enabled before the
	// device is created.
	if useDRED {
		settings, err := _D3D12GetDREDSettings()
		if err != nil {
			return err
		}
		settings.SetAutoBreadcrumbsEnablement(_D3D12_DRED_ENABLEMENT_FORCED_ON)
		settings.SetPageFaultEnablement(_D3D12_DRED_ENABLEMENT_FORCED_ON)
		settings.Release()
		g.dredEnabled = true
	}

	// The painter of the underlays' backgrounds creates a Direct3D 11 device of its own when a host
	// first asks for a background, and knows nothing of g but the kind of its device.
	driverType := _D3D_DRIVER_TYPE_HARDWARE
	if useWARP {
		driverType = _D3D_DRIVER_TYPE_WARP
	}
	g.bgPainter = newDCompSolidPainter11(driverType)

	f, err := _CreateDXGIFactory()
	if err != nil {
		return err
	}
	gi, err := newGraphicsInfra(f)
	if err != nil {
		return err
	}
	g.graphicsInfra = gi
	defer func() {
		if ferr != nil {
			g.graphicsInfra.release()
			g.graphicsInfra = nil
		}
	}()

	adapters, err := g.graphicsInfra.appendAdapters(nil, useWARP)
	if err != nil {
		return err
	}
	defer func() {
		for _, a := range adapters {
			a.Release()
		}
	}()

	var adapter *_IDXGIAdapter1
	if useWARP {
		if len(adapters) > 0 {
			adapter = adapters[0]
		}
	} else {
		for _, a := range adapters {
			desc, err := a.GetDesc1()
			if err != nil {
				continue
			}
			if desc.Flags&_DXGI_ADAPTER_FLAG_SOFTWARE != 0 {
				continue
			}

			// Test D3D12CreateDevice without creating an actual device.
			if _, err := _D3D12CreateDevice(unsafe.Pointer(a), featureLevel, &_IID_ID3D12Device, false); err != nil {
				continue
			}
			adapter = a
			break
		}
	}

	if adapter == nil {
		return errors.New("directx: DirectX 12 is not supported")
	}

	if desc, err := adapter.GetDesc1(); err == nil {
		g.adapterLUID = desc.AdapterLuid
	}

	d, err := _D3D12CreateDevice(unsafe.Pointer(adapter), featureLevel, &_IID_ID3D12Device, true)
	if err != nil {
		return err
	}
	g.device = (*_ID3D12Device)(d)
	defer func() {
		if ferr != nil {
			g.device.Release()
			g.device = nil
		}
	}()
	g.supportsNV12 = g.probeNV12Support()

	if err := g.initializeMembers(); err != nil {
		return err
	}
	defer func() {
		if ferr != nil {
			g.releaseMembers()
		}
	}()

	// GetCopyableFootprints might return an invalid value with Wine (#2114).
	// To check this early, call NewImage here.
	i, err := g.NewImage(1, 1, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		return err
	}
	i.Dispose()

	g.supportsDirectComposition = g.graphicsInfra.supportsComposition(unsafe.Pointer(g.commandQueue))

	return nil
}

func (g *graphics12) initializeMembers() (ferr error) {
	defer func() {
		if ferr != nil {
			g.releaseMembers()
		}
	}()

	// Create an event for a fence.
	e, err := windows.CreateEventEx(nil, nil, 0, windows.EVENT_MODIFY_STATE|windows.SYNCHRONIZE)
	if err != nil {
		return fmt.Errorf("directx: CreateEvent failed: %w", err)
	}
	g.fenceWaitEvent = e

	// Create a command queue.
	desc := _D3D12_COMMAND_QUEUE_DESC{
		Type:  _D3D12_COMMAND_LIST_TYPE_DIRECT,
		Flags: _D3D12_COMMAND_QUEUE_FLAG_NONE,
	}
	c, err := g.device.CreateCommandQueue(&desc)
	if err != nil {
		return err
	}
	g.commandQueue = c

	// Create command allocators.
	for i := range frameCount {
		dca, err := g.device.CreateCommandAllocator(_D3D12_COMMAND_LIST_TYPE_DIRECT)
		if err != nil {
			return err
		}
		g.drawCommandAllocators[i] = dca
	}

	// Create a frame fence.
	for i := range frameCount {
		f, err := g.device.CreateFence(0, _D3D12_FENCE_FLAG_NONE)
		if err != nil {
			return err
		}
		g.fences[i] = f
	}

	// Create dedicated monotonic retirement fence for external shared textures.
	rf, err := g.device.CreateFence(0, _D3D12_FENCE_FLAG_NONE)
	if err != nil {
		return err
	}
	g.retireFence = rf

	// Create command list.
	dcl, err := g.device.CreateCommandList(0, _D3D12_COMMAND_LIST_TYPE_DIRECT, g.drawCommandAllocators[0], nil)
	if err != nil {
		return err
	}
	g.drawCommandList = dcl

	// Close the command list once as this is immediately Reset at Begin.
	if err := g.drawCommandList.Close(); err != nil {
		return err
	}

	// Offscreen images allocate RTV/DSV descriptors from pooled CPU-only heaps; each surface has
	// its own swap-chain RTV heap (see surface12).
	g.rtvDescriptorSize = g.device.GetDescriptorHandleIncrementSize(_D3D12_DESCRIPTOR_HEAP_TYPE_RTV)
	g.dsvDescriptorSize = g.device.GetDescriptorHandleIncrementSize(_D3D12_DESCRIPTOR_HEAP_TYPE_DSV)
	g.rtvPool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_RTV, g.rtvDescriptorSize)
	g.dsvPool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_DSV, g.dsvDescriptorSize)

	if err := g.pipelineStates.initialize(g.device); err != nil {
		return err
	}

	return nil
}

// releaseMembers releases the objects created by initializeMembers.
func (g *graphics12) releaseMembers() {
	g.pipelineStates.release()

	for i := range g.uploadArenas {
		g.uploadArenas[i].release()
	}
	if g.readbackBuffer != nil {
		g.readbackBuffer.Release()
		g.readbackBuffer = nil
		g.readbackBufferSize = 0
	}
	for i := range g.pendingReadbacks {
		g.releasePendingReadbacks(i)
	}

	g.rtvPool.release()
	g.dsvPool.release()
	g.rtvDescriptorSize = 0
	g.dsvDescriptorSize = 0

	if g.drawCommandList != nil {
		g.drawCommandList.Release()
		g.drawCommandList = nil
	}

	if g.retireFence != nil {
		g.retireFence.Release()
		g.retireFence = nil
	}

	for i := range frameCount {
		if g.fences[i] != nil {
			g.fences[i].Release()
			g.fences[i] = nil
		}
		if g.drawCommandAllocators[i] != nil {
			g.drawCommandAllocators[i].Release()
			g.drawCommandAllocators[i] = nil
		}
	}

	if g.commandQueue != nil {
		g.commandQueue.Release()
		g.commandQueue = nil
	}

	if g.fenceWaitEvent != 0 {
		_ = windows.CloseHandle(g.fenceWaitEvent)
		g.fenceWaitEvent = 0
	}
}

func (g *graphics12) Initialize() (err error) {
	// Initialization should already be done.
	return nil
}

func (g *graphics12) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            g.MaxImageSize(),
		FlipsY:                  g.FlipsY(),
		ClipSpaceDepthZeroToOne: g.ClipSpaceDepthZeroToOne(),
		NeedsClearingScreen:     g.NeedsClearingScreen(),
		SupportsA8:              g.SupportsPixelFormat(graphicsdriver.PixelFormatA8),
		Supports3D:              true,
		SupportsInstancedQuads:  true,
	}
}

// Trim waits for all submitted GPU work to finish, releases idle staging/readback/vertex/index/
// quad/uniform buffers across every frame slot, and marks oversized DirectComposition swap chains to
// shrink before the next draw to their screens (see beginSurfaceDraw). Must be called on the
// render thread outside a frame.
func (g *graphics12) Trim() error {
	if g.closed || g.device == nil {
		return nil
	}
	if err := g.finishGPUWork(false); err != nil {
		return err
	}
	if err := g.PollExternalReleases(); err != nil {
		return err
	}

	for i := range frameCount {
		g.releaseResources(i)
		g.vertexRings[i].release()
		g.indexRings[i].release()
		g.quadRings[i].release()
		g.uploadArenas[i].release()
		g.pipelineStates.frames[i].release()
		g.releasePendingReadbacks(i)
	}
	g.vertexRingUse = recent.Peak{}
	g.indexRingUse = recent.Peak{}
	g.quadRingUse = recent.Peak{}
	g.activeVertexBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
	g.activeIndexBuffer = _D3D12_INDEX_BUFFER_VIEW{}
	g.activeQuadBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
	g.uploadArenaUse = recent.Peak{}
	g.pipelineStates.uniformRingUse = recent.Peak{}

	if g.readbackBuffer != nil {
		g.readbackBuffer.Release()
		g.readbackBuffer = nil
		g.readbackBufferSize = 0
	}
	g.readbackBufferUse = recent.Peak{}
	g.prevBeginFrameIndex = -1

	for _, s := range g.surfaces {
		if s.swapChain != nil {
			s.swapChain.releaseSpare()
		}
		if s.swapChain != nil && s.screenImage != nil {
			s.swapChain.requestShrinkIfOversized(s.screenImage.width, s.screenImage.height)
		}
	}
	return nil
}

// Close waits for the GPU command queue to become idle and releases all Direct3D 12 and DXGI
// resources idempotently. Must be called on the render thread.
func (g *graphics12) Close() error {
	if g.closed {
		return nil
	}
	g.closed = true
	g.closedAtomic.Store(true)

	// No background is painted from here on, whichever way Close returns. The painter's device is
	// its own, so it does not matter what g's GPU work is up to.
	if g.bgPainter != nil {
		g.bgPainter.close()
	}
	var hooks *syncHooks
	if g.graphicsInfra != nil {
		hooks = &g.graphicsInfra.hooks
	}

	var errs []error
	if g.drawCommandList != nil && g.commandQueue != nil && g.fences[g.frameIndex] != nil && g.fenceWaitEvent != 0 {
		if g.extWaitSubmitted || len(g.pendingExtFenceWaits) > 0 {
			// An external producer fence wait was submitted or is queued on the open command list.
			// An unsignaled fence stalls the queue indefinitely without triggering TDR, so bound
			// the Close wait.
			if g.lost == nil {
				if err := g.submitDrawCommandList(); err != nil {
					errs = append(errs, err)
				}
			}
			confirmed, waitErr := g.signalAndWaitTimeout(closeExternalWaitTimeout)
			if waitErr != nil {
				errs = append(errs, waitErr)
			}
			if !confirmed {
				// GPU completion could not be confirmed; abandon COM teardown to avoid GPU UAF,
				// but dispatch all remaining external release callbacks outside any lock.
				cbs := g.drainExternalResources(false)
				g.extDispatcher.Dispatch(cbs)
				// The trees are no GPU resources: releasing them only takes the windows' contents away.
				g.liveTrees.close(hooks)
				return errors.Join(errs...)
			}
		} else if err := g.finishGPUWork(false); err != nil {
			errs = append(errs, err)
			// GPU work may still be executing; releasing COM resources before the GPU is idle
			// risks a use-after-free. Release them only if the device is removed or the queue
			// can still be waited for: the failure latched before Close, or the one just now,
			// might have been the command list's rather than the wait's.
			if !g.isDeviceRemoved(err) && g.signalAndWait() != nil {
				cbs := g.drainExternalResources(false)
				g.extDispatcher.Dispatch(cbs)
				g.liveTrees.close(hooks)
				return errors.Join(errs...)
			}
		}
	}

	extCallbacks := g.drainExternalResources(true)

	for i := range frameCount {
		g.releaseResources(i)
		g.vertexRings[i].release()
		g.indexRings[i].release()
		g.quadRings[i].release()
	}
	g.vertexRingUse = recent.Peak{}
	g.indexRingUse = recent.Peak{}
	g.quadRingUse = recent.Peak{}
	g.activeVertexBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
	g.activeIndexBuffer = _D3D12_INDEX_BUFFER_VIEW{}
	g.activeQuadBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
	for _, s := range slices.Clone(g.surfaces) {
		if s.screenImage != nil {
			s.screenImage.surface = nil
			s.screenImage = nil
		}
		s.releaseRenderTargets()
		if s.rtvDescriptorHeap != nil {
			s.rtvDescriptorHeap.Release()
			s.rtvDescriptorHeap = nil
			s.rtvStart = _D3D12_CPU_DESCRIPTOR_HANDLE{}
		}
		if s.swapChain != nil {
			s.swapChain.release()
			s.swapChain = nil
		}
		s.drawn = false
	}
	g.surfaces = nil
	g.tmpSwapChains = nil
	g.tmpPresentSurfaces = nil
	g.tmpPresentBarriers = nil
	// The trees of all the surfaces go now, with or without a screen image, disposed later or never.
	g.liveTrees.close(hooks)

	g.releaseMembers()

	if g.device != nil {
		g.device.Release()
		g.device = nil
	}
	if g.debug != nil {
		g.debug.Release()
		g.debug = nil
	}
	if g.graphicsInfra != nil {
		g.graphicsInfra.release()
		g.graphicsInfra = nil
	}
	g.extDispatcher.Dispatch(extCallbacks)
	return errors.Join(errs...)
}

func createBuffer(device *_ID3D12Device, bufferSize uint64, heapType _D3D12_HEAP_TYPE) (*_ID3D12Resource, error) {
	state := _D3D12_RESOURCE_STATE_GENERIC_READ
	if heapType == _D3D12_HEAP_TYPE_READBACK {
		state = _D3D12_RESOURCE_STATE_COPY_DEST
	}

	r, err := device.CreateCommittedResource(&_D3D12_HEAP_PROPERTIES{
		Type:                 heapType,
		CPUPageProperty:      _D3D12_CPU_PAGE_PROPERTY_UNKNOWN,
		MemoryPoolPreference: _D3D12_MEMORY_POOL_UNKNOWN,
		CreationNodeMask:     1,
		VisibleNodeMask:      1,
	}, _D3D12_HEAP_FLAG_NONE, &_D3D12_RESOURCE_DESC{
		Dimension:        _D3D12_RESOURCE_DIMENSION_BUFFER,
		Alignment:        0,
		Width:            bufferSize,
		Height:           1,
		DepthOrArraySize: 1,
		MipLevels:        1,
		Format:           _DXGI_FORMAT_UNKNOWN,
		SampleDesc: _DXGI_SAMPLE_DESC{
			Count:   1,
			Quality: 0,
		},
		Layout: _D3D12_TEXTURE_LAYOUT_ROW_MAJOR,
		Flags:  _D3D12_RESOURCE_FLAG_NONE,
	}, state, nil)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// allocUpload returns a persistently mapped upload buffer, a 512-byte-aligned offset into it,
// and the corresponding writable byte slice of length size.
func (g *graphics12) allocUpload(size uint64) (*_ID3D12Resource, uint64, []byte, error) {
	a := &g.uploadArenas[g.frameIndex]

	// Oversized transfers get an exact-size one-off upload buffer rather than growing the arena.
	// Drain first if the slot already holds retired/one-off buffers so repeated oversized
	// WritePixels (even across FlushModeIntermediate calls) never pile up more than one buffer.
	if size > maxUploadArenaSize {
		if a.retiredBytes > 0 {
			if err := g.finishGPUWork(true); err != nil {
				return nil, 0, nil, err
			}
		}
		b, m, err := createMappedUploadBuffer(g.device, size)
		if err != nil {
			return nil, 0, nil, err
		}
		a.retired = append(a.retired, b)
		a.retiredBytes += size
		return b, 0, unsafe.Slice((*byte)(m), size), nil
	}

	// Fast path: serve from existing free room in a.buffer (even if a single oversized one-off
	// buffer is pending in a.retired; growth/overflow paths below drain if retiredBytes+size
	// exceeds the budget).
	alignedOff := (a.offset + textureDataPlacementAlignment - 1) &^ (textureDataPlacementAlignment - 1)
	if a.buffer != nil && alignedOff >= a.offset && size <= a.size && alignedOff <= a.size-size {
		a.offset = alignedOff + size
		a.peakUse = max(a.peakUse, a.offset)
		return a.buffer, alignedOff, unsafe.Slice((*byte)(unsafe.Add(a.data, alignedOff)), size), nil
	}

	newSize := max(a.size*2, size, minUploadArenaSize)
	if newSize > maxUploadArenaSize || newSize < a.size {
		newSize = maxUploadArenaSize
	}

	if a.buffer != nil && (a.size >= maxUploadArenaSize || a.retiredBytes+a.size+newSize > maxUploadArenaSize) {
		if err := g.finishGPUWork(true); err != nil {
			return nil, 0, nil, err
		}
		if size <= a.size {
			a.offset = size
			a.peakUse = max(a.peakUse, a.offset)
			return a.buffer, 0, unsafe.Slice((*byte)(a.data), size), nil
		}
		// The GPU is idle for this slot, so the smaller arena buffer can be released immediately.
		a.buffer.Unmap(0, nil)
		a.buffer.Release()
		a.buffer, a.data, a.size = nil, nil, 0
	} else if a.buffer != nil {
		a.retired = append(a.retired, a.buffer)
		a.retiredBytes += a.size
		a.buffer, a.data, a.size, a.offset = nil, nil, 0, 0
	} else if a.retiredBytes+newSize > maxUploadArenaSize {
		if err := g.finishGPUWork(true); err != nil {
			return nil, 0, nil, err
		}
	}

	b, m, err := createMappedUploadBuffer(g.device, newSize)
	if err != nil {
		return nil, 0, nil, err
	}
	a.buffer = b
	a.data = m
	a.size = newSize
	a.offset = size
	a.peakUse = max(a.peakUse, a.offset)
	return a.buffer, 0, unsafe.Slice((*byte)(a.data), size), nil
}

// acquireReadbackBuffer returns a readback buffer of at least size bytes. If oneOff is true, the
// transfer exceeded maxReadbackBufferSize and the caller must release the returned buffer after
// ReadPixels finishes.
func (g *graphics12) acquireReadbackBuffer(size uint64) (*_ID3D12Resource, bool, error) {
	if size > maxReadbackBufferSize {
		b, err := createBuffer(g.device, size, _D3D12_HEAP_TYPE_READBACK)
		if err != nil {
			return nil, false, err
		}
		return b, true, nil
	}
	want := min(uint64(g.readbackBufferUse.Capacity(int(g.readbackBufferSize), int(size), minReadbackBufferSize)), maxReadbackBufferSize)
	if g.readbackBuffer != nil && g.readbackBufferSize == want {
		return g.readbackBuffer, false, nil
	}
	if g.readbackBuffer != nil {
		g.readbackBuffer.Release()
		g.readbackBuffer = nil
		g.readbackBufferSize = 0
	}
	b, err := createBuffer(g.device, want, _D3D12_HEAP_TYPE_READBACK)
	if err != nil {
		return nil, false, err
	}
	g.readbackBuffer = b
	g.readbackBufferSize = want
	return b, false, nil
}

// trimReadbackBuffer releases the retained readback buffer once recent ReadPixels calls no longer
// need its size.
func (g *graphics12) trimReadbackBuffer() {
	if g.readbackBuffer == nil {
		return
	}
	want := min(uint64(g.readbackBufferUse.Capacity(int(g.readbackBufferSize), 0, minReadbackBufferSize)), maxReadbackBufferSize)
	if want < g.readbackBufferSize {
		g.readbackBuffer.Release()
		g.readbackBuffer = nil
		g.readbackBufferSize = 0
	}
}

// retireInFlightReadback keeps buf alive in the current frame slot until a subsequent fence
// confirms GPU completion. If buf is the shared readbackBuffer, it is detached so future calls
// cannot reuse or release it while the copy may still be in flight.
func (g *graphics12) retireInFlightReadback(buf *_ID3D12Resource) {
	if buf == g.readbackBuffer {
		g.readbackBuffer = nil
		g.readbackBufferSize = 0
	}
	g.pendingReadbacks[g.frameIndex] = append(g.pendingReadbacks[g.frameIndex], buf)
}

// releasePendingReadbacks releases readback buffers retired during frameIndex once GPU completion
// of that frame slot has been confirmed.
func (g *graphics12) releasePendingReadbacks(frameIndex int) {
	for i, b := range g.pendingReadbacks[frameIndex] {
		b.Release()
		g.pendingReadbacks[frameIndex][i] = nil
	}
	g.pendingReadbacks[frameIndex] = g.pendingReadbacks[frameIndex][:0]
}

// surface12 is the swap chain on one window.
type surface12 struct {
	// compositionHost holds the window's DirectComposition tree, if any, and gives the surface the
	// underlay capabilities.
	compositionHost

	graphics *graphics12
	window   windows.HWND

	// swapChain is nil until the first screen image is created.
	swapChain *swapChain

	rtvDescriptorHeap *_ID3D12DescriptorHeap
	rtvStart          _D3D12_CPU_DESCRIPTOR_HANDLE
	renderTargets     [frameCount]*_ID3D12Resource
	states            [frameCount]_D3D12_RESOURCE_STATES

	// backBufferIndex is the index of the swap chain's current back buffer, which the screen image
	// renders into and which present flips. It is updated when the swap chain is created, resized,
	// or presented.
	backBufferIndex int

	screenImage *image12

	// drawn reports whether the screen image was drawn to since the previous present.
	drawn bool
}

// NewSurface records the window. Its swap chain is created with the first screen image, on the
// rendering thread.
func (g *graphics12) NewSurface(desc graphicsdriver.SurfaceDescriptor) (graphicsdriver.Surface, error) {
	w, err := hwndFromDescriptor(desc)
	if err != nil {
		return nil, err
	}
	tree, err := newSurfaceDCompTree(w)
	if err != nil {
		return nil, err
	}
	if !g.liveTrees.add(tree) {
		if tree != nil {
			tree.release()
		}
		return nil, errors.New("directx: the graphics is closed")
	}
	return &surface12{
		compositionHost: compositionHost{
			tree:      tree,
			hooks:     &g.graphicsInfra.hooks,
			painter:   g.bgPainter,
			liveTrees: &g.liveTrees,
		},
		graphics: g,
		window:   w,
	}, nil
}

func (s *surface12) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	return s.graphics.newScreenImage(s, width, height)
}

// FlipsY reports true: a back buffer's rows go down from clip-space Y = 1.
func (s *surface12) FlipsY() bool { return true }

// Dispose releases the swap chain and the render targets. Dispose is called on the rendering thread
// between Begin and End.
func (s *surface12) Dispose() {
	g := s.graphics
	g.surfaces = slices.DeleteFunc(g.surfaces, func(t *surface12) bool { return t == s })
	s.drawn = false
	if s.tree != nil {
		s.hooks.drop(s.tree)
	}

	if s.swapChain == nil && s.rtvDescriptorHeap == nil && s.renderTargets == [frameCount]*_ID3D12Resource{} {
		s.releaseTree()
		return
	}

	// The commands recorded so far and the frames in flight might still use the render targets.
	// Execute the recorded commands and wait for the GPU to be idle before releasing them.
	if err := g.finishGPUWork(true); err != nil {
		// finishGPUWork latched the device lost, so the End that closes this frame, and every
		// Begin after it, returns err: Surface.Dispose has no error result of its own. Leak the
		// resources rather than releasing what the GPU might still use.
		return
	}

	if s.screenImage != nil {
		s.screenImage.surface = nil
		s.screenImage = nil
	}
	s.releaseRenderTargets()
	if s.rtvDescriptorHeap != nil {
		s.rtvDescriptorHeap.Release()
		s.rtvDescriptorHeap = nil
		s.rtvStart = _D3D12_CPU_DESCRIPTOR_HANDLE{}
	}
	if s.swapChain != nil {
		s.swapChain.release()
		s.swapChain = nil
	}
	s.releaseTree()
}

func (g *graphics12) updateSwapChain(s *surface12, width, height int) error {
	if s.window == 0 {
		return errors.New("directx: the window handle is not initialized yet")
	}

	if s.rtvDescriptorHeap == nil {
		h, err := g.device.CreateDescriptorHeap(&_D3D12_DESCRIPTOR_HEAP_DESC{
			Type:           _D3D12_DESCRIPTOR_HEAP_TYPE_RTV,
			NumDescriptors: frameCount,
			Flags:          _D3D12_DESCRIPTOR_HEAP_FLAG_NONE,
			NodeMask:       0,
		})
		if err != nil {
			return err
		}
		start, err := h.GetCPUDescriptorHandleForHeapStart()
		if err != nil {
			h.Release()
			return err
		}
		s.rtvDescriptorHeap = h
		s.rtvStart = start
	}

	if err := g.updateSwapChainImpl(s, width, height); err != nil {
		return err
	}

	if !slices.Contains(g.surfaces, s) {
		g.surfaces = append(g.surfaces, s)
	}
	return nil
}

func (g *graphics12) updateSwapChainImpl(s *surface12, width, height int) error {
	if s.swapChain == nil {
		if err := g.initSwapChainDesktop(s, width, height); err != nil {
			return err
		}
		return nil
	}

	// If the buffers already cover the window and all back-buffer RTVs are intact, leave the
	// swap chain unchanged; the screen renders into the top-left window-sized region.
	if s.swapChain.canReuseBuffers(width, height) && s.hasRenderTargets() {
		return nil
	}

	// Otherwise reallocate the swap chain now, before this frame renders the screen, so that the
	// frame renders and presents at the new size. Presenting a stale-size buffer while the window is
	// already at the new size makes the compositor scale it for a moment (#3477).
	if err := g.resizeSwapChainDesktop(s, width, height); err != nil {
		return err
	}

	return nil
}

func (g *graphics12) initSwapChainDesktop(s *surface12, width, height int) (ferr error) {
	sc, err := g.graphicsInfra.newSwapChain(width, height, unsafe.Pointer(g.commandQueue), s.window, s.tree)
	if err != nil {
		return err
	}
	s.swapChain = sc
	defer func() {
		if ferr != nil {
			s.releaseRenderTargets()
			s.swapChain.release()
			s.swapChain = nil
		}
	}()

	if err := g.createRenderTargetViewsDesktop(s); err != nil {
		return err
	}

	idx, err := s.swapChain.currentBackBufferIndex()
	if err != nil {
		return err
	}
	s.backBufferIndex = idx
	s.states = [frameCount]_D3D12_RESOURCE_STATES{}
	s.swapChain.shrinkRequested = false

	return nil
}

// resizeSwapChainDesktop resizes the surface's swap chain in the middle of a frame, before the frame
// renders the screen. This must be called between Begin and End, while the command list is open.
//
// A failure of ResizeBuffers, of creating a new swap chain or of getting the new buffers is
// Recoverable: the command list is reopened all the same, so the rest of the frame, including the
// PRESENT barriers End records for the other surfaces, records into an open list, and only s is left
// without render targets, so it is neither drawn nor presented until a later draw resizes it again.
func (g *graphics12) resizeSwapChainDesktop(s *surface12, width, height int) (ferr error) {
	// Execute the commands recorded so far this frame and wait for the GPU to be idle, with the
	// command list closed. ResizeBuffers requires all references to the swap chain's buffers
	// released, all the GPU work referencing them finished, and the command list not recording. The
	// wait also covers the frames in flight that presented this swap chain.
	wasOpen := g.drawCommandListOpen
	if err := g.finishGPUWork(false); err != nil {
		return err
	}
	if wasOpen {
		defer func() {
			if err := g.reopenDrawCommandList(true); err != nil {
				ferr = errors.Join(ferr, err)
			}
		}()
	}

	// Only this surface's render targets are released. The other surfaces' swap chains are not
	// affected by ResizeBuffers.
	s.drawn = false
	s.releaseRenderTargets()
	defer func() {
		if ferr != nil {
			s.releaseRenderTargets()
		}
	}()

	if err := s.swapChain.resize(width, height); err != nil {
		return err
	}

	if err := g.createRenderTargetViewsDesktop(s); err != nil {
		return err
	}

	// ResizeBuffers resets the current back buffer index. Update backBufferIndex so that the screen
	// renders into the current back buffer. frameIndex is independent of it and stays unchanged: the
	// vertex buffers for this frame were already uploaded under frameIndex, and the command allocators
	// and fences are indexed by it.
	idx, err := s.swapChain.currentBackBufferIndex()
	if err != nil {
		return err
	}
	s.backBufferIndex = idx
	s.states = [frameCount]_D3D12_RESOURCE_STATES{}
	s.swapChain.shrinkRequested = false

	return nil
}

// beginSurfaceDraw records a draw to s's screen. The first draw since the last present reallocates
// s's swap chain first, if Trim asked to shrink its oversized buffers or a failed resize left it
// without render targets; s is marked drawn, and so presented at the end of the frame, only if that
// succeeds.
//
// The reallocation is done here rather than at Begin, for every surface: ResizeBuffers discards the
// contents of the back buffers, and a surface that the frame does not draw is not presented, so the
// window would show the undefined contents of the resized buffers. A surface drawn here is
// presented at the end of the frame, and the frame draws all of its screen, as the driver does not
// keep the last frame (NeedsClearingScreen). A surface already drawn since its last present, by an
// earlier intermediate flush, keeps its buffers until the next frame that draws it first.
func (g *graphics12) beginSurfaceDraw(s *surface12) error {
	if s.drawn {
		return nil
	}
	s.swapChain.beginFrame()
	if s.swapChain.reallocRequested() || !s.hasRenderTargets() {
		if err := g.resizeSwapChainDesktop(s, s.screenImage.width, s.screenImage.height); err != nil {
			return err
		}
	} else if s.swapChain.detachRequested() && s.swapChain.detach() == nil {
		// If no other swap chain can be created, the frame is drawn to the shown one all the same,
		// and its present comes as close to the hook as possible.
		if err := g.useDetachedSwapChain(s); err != nil {
			return err
		}
	}
	s.swapChain.frameBegun()
	s.drawn = true
	return nil
}

// useDetachedSwapChain makes the buffers of the swap chain that detach has just set the render targets
// of s. The replaced swap chain keeps its own buffers alive for the frames in flight that use them.
func (g *graphics12) useDetachedSwapChain(s *surface12) error {
	s.releaseRenderTargets()
	if err := g.createRenderTargetViewsDesktop(s); err != nil {
		return err
	}
	idx, err := s.swapChain.currentBackBufferIndex()
	if err != nil {
		s.releaseRenderTargets()
		return err
	}
	s.backBufferIndex = idx
	// The buffers of a new swap chain, and those of one that was presented, are in the PRESENT state.
	s.states = [frameCount]_D3D12_RESOURCE_STATES{}
	return nil
}

func (s *surface12) hasRenderTargets() bool {
	for _, r := range s.renderTargets {
		if r == nil {
			return false
		}
	}
	return true
}

// releaseRenderTargets releases the current render targets. The caller must make sure that the GPU
// no longer uses them.
func (s *surface12) releaseRenderTargets() {
	for i, r := range s.renderTargets {
		if r == nil {
			continue
		}
		r.Release()
		s.renderTargets[i] = nil
	}
}

func (g *graphics12) createRenderTargetViewsDesktop(s *surface12) (ferr error) {
	// Create frame resources.
	h := s.rtvStart
	if h.ptr == 0 {
		var err error
		h, err = s.rtvDescriptorHeap.GetCPUDescriptorHandleForHeapStart()
		if err != nil {
			return err
		}
		s.rtvStart = h
	}
	for i := range frameCount {
		r, err := s.swapChain.getBuffer(uint32(i), &_IID_ID3D12Resource)
		if err != nil {
			return err
		}
		s.renderTargets[i] = (*_ID3D12Resource)(r)
		defer func(i int) {
			if ferr != nil {
				s.renderTargets[i].Release()
				s.renderTargets[i] = nil
			}
		}(i)

		g.device.CreateRenderTargetView((*_ID3D12Resource)(r), nil, h)
		h.Offset(1, g.rtvDescriptorSize)
	}

	return nil
}

func (g *graphics12) ColorSpace() color.ColorSpace {
	return color.ColorSpaceSRGB
}

func (g *graphics12) Begin() error {
	if g.lost != nil {
		return g.lost
	}
	// End and Trim leave the command list closed. A new frame slot's allocator is reset; after an
	// intermediate flush the slot's allocator still backs the commands submitted so far.
	resetAllocator := g.prevBeginFrameIndex != g.frameIndex
	g.prevBeginFrameIndex = g.frameIndex
	// A DirectComposition swap chain that Trim asked to shrink is resized only before the next draw
	// to its screen (see beginSurfaceDraw), not here for every surface.
	return g.reopenDrawCommandList(resetAllocator)
}

// IsOccluded reports whether the screen is invisible: whether none of the windows presented at the
// last present was visible.
func (g *graphics12) IsOccluded() bool {
	if g.graphicsInfra == nil {
		return false
	}
	return g.graphicsInfra.occluded.Load()
}

// SetMainThreadRunner implements graphicsdriver.MainThreadRunner. f runs the hooks of
// SyncNextPresent.
func (g *graphics12) SetMainThreadRunner(f func(func())) {
	g.graphicsInfra.hooks.setRunner(f)
}

func (g *graphics12) End(mode graphicsdriver.FlushMode) (ferr error) {
	// The swap chain might still be nil when Begin-End is invoked not by a frame (e.g., Image.At).

	if mode == graphicsdriver.FlushModePresent {
		g.graphicsInfra.hooks.beginPresent()
		defer func() {
			if err := g.graphicsInfra.hooks.endPresent(); err != nil {
				ferr = errors.Join(ferr, err)
			}
		}()
	}

	if g.lost != nil {
		return g.lost
	}

	// Transition the drawn back buffers to PRESENT in a single batched ResourceBarrier call, and
	// present exactly the surfaces whose barriers were recorded. The command list is open here
	// (see drawCommandList), so this covers every drawn surface; there might be no surfaces in tests.
	presentSurfaces := g.tmpPresentSurfaces[:0]
	presentBarriers := g.tmpPresentBarriers[:0]
	if mode == graphicsdriver.FlushModePresent && g.drawCommandListOpen {
		for _, s := range g.surfaces {
			if !g.shouldPresent(s) {
				continue
			}
			if rb, ok := s.screenImage.transiteState(_D3D12_RESOURCE_STATE_PRESENT); ok {
				presentBarriers = append(presentBarriers, rb)
			}
			presentSurfaces = append(presentSurfaces, s)
		}
		if len(presentBarriers) > 0 {
			g.drawCommandList.ResourceBarrier(presentBarriers)
		}
	}
	defer func() {
		clear(presentSurfaces)
		g.tmpPresentSurfaces = presentSurfaces[:0]
		clear(presentBarriers)
		g.tmpPresentBarriers = presentBarriers[:0]
	}()

	if err := g.submitDrawCommandList(); err != nil {
		return err
	}

	// An intermediate flush does not wait for the GPU, so the frame's geometry rings, uniform ring,
	// upload arena, and descriptors stay taken until the frame completes below or a ring/arena
	// budget exhaustion drains the GPU.

	var presentErr error
	if mode == graphicsdriver.FlushModePresent {
		presentErr = g.presentDesktop(presentSurfaces)
		if presentErr != nil && g.isDeviceRemoved(presentErr) {
			return g.loseDevice(presentErr)
		}
	}

	if mode != graphicsdriver.FlushModeIntermediate {
		// Even if presentDesktop failed on one or more windows (without device removal),
		// ExecuteCommandLists may already have submitted work for this frame slot, so we must
		// still signal the slot's fence and advance to the next slot to avoid resetting an
		// in-flight command allocator on the next Begin.
		if mode == graphicsdriver.FlushModePresent {
			if err := g.moveToNextFrame(); err != nil {
				if presentErr != nil {
					return errors.Join(presentErr, err)
				}
				return err
			}
		} else {
			// The back buffer stays current, so wait before reusing its frame resources.
			if err := g.waitForCommandQueue(); err != nil {
				return err
			}
		}
		// Reset the command allocator when the next frame begins, even if the back buffer did not change.
		g.prevBeginFrameIndex = -1

		g.releaseResources(g.frameIndex)
		g.vertexRings[g.frameIndex].reset(&g.vertexRingUse)
		g.indexRings[g.frameIndex].reset(&g.indexRingUse)
		g.quadRings[g.frameIndex].reset(&g.quadRingUse)
		g.activeVertexBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
		g.activeIndexBuffer = _D3D12_INDEX_BUFFER_VIEW{}
		g.activeQuadBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
		g.pipelineStates.resetFrame(g.frameIndex, true)
		g.uploadArenas[g.frameIndex].reset(&g.uploadArenaUse)
		g.releasePendingReadbacks(g.frameIndex)
		g.trimReadbackBuffer()
	}

	if g.lost == nil && len(g.retiredExternal) > 0 {
		if err := g.PollExternalReleases(); err != nil {
			return errors.Join(presentErr, err)
		}
	}

	return presentErr
}

// shouldPresent reports whether the surface is presented at the present in this frame.
func (g *graphics12) shouldPresent(s *surface12) bool {
	// A surface that was not drawn keeps showing its previous frame. A drawn surface always has
	// render targets (see beginSurfaceDraw); checking them keeps End from recording a barrier
	// on a released back buffer all the same.
	return s.screenImage != nil && s.drawn && s.hasRenderTargets()
}

// presentDesktop presents surfaces, whose back buffers End transitioned to PRESENT.
func (g *graphics12) presentDesktop(surfaces []*surface12) error {
	swapChains := g.tmpSwapChains[:0]
	for _, s := range surfaces {
		swapChains = append(swapChains, s.swapChain)
	}
	err := g.graphicsInfra.present(swapChains, func(i int) error {
		s := surfaces[i]
		s.drawn = false
		idx, err := s.swapChain.currentBackBufferIndex()
		if err != nil {
			return err
		}
		s.backBufferIndex = idx
		return nil
	}, g.waitForCommandQueue)
	clear(swapChains)
	g.tmpSwapChains = swapChains[:0]
	return err
}

func (g *graphics12) isDeviceRemoved(err error) bool {
	if errors.Is(err, _DXGI_ERROR_DEVICE_REMOVED) || errors.Is(err, _DXGI_ERROR_DEVICE_HUNG) || errors.Is(err, _DXGI_ERROR_DEVICE_RESET) {
		return true
	}
	return g.device != nil && g.device.GetDeviceRemovedReason() != nil
}

// FinishForcedFrame waits for a frame forced while the game loop is blocked (e.g. during a window
// resize) to finish on the GPU, so it reaches the screen immediately rather than a frame late, which
// DirectX 12's frame pipelining would otherwise cause (#3477).
func (g *graphics12) FinishForcedFrame() error {
	return g.waitForCommandQueue()
}

// moveToNextFrame signals the current frame slot's fence and waits until the next slot's previous
// frame has completed. A failure latches the device lost.
func (g *graphics12) moveToNextFrame() error {
	g.fenceValues[g.frameIndex]++
	fv := g.fenceValues[g.frameIndex]
	if err := g.commandQueue.Signal(g.fences[g.frameIndex], fv); err != nil {
		return g.loseDevice(err)
	}

	// Update the frame index. The frame resources cycle independently of the swap chains, whose back
	// buffer indices are updated at present. Waiting for the fence of the next frame index below also
	// makes sure that the GPU finished the frame that last rendered into each surface's next back
	// buffer, as a swap chain's back buffer is not reused until frameCount presents later.
	g.frameIndex = (g.frameIndex + 1) % frameCount

	completed := g.fences[g.frameIndex].GetCompletedValue()
	if completed == math.MaxUint64 {
		// loseDevice queries GetDeviceRemovedReason() (and dumps DRED if enabled) once.
		return g.loseDevice(_DXGI_ERROR_DEVICE_REMOVED)
	}
	if completed < g.fenceValues[g.frameIndex] {
		if err := g.fences[g.frameIndex].SetEventOnCompletion(g.fenceValues[g.frameIndex], g.fenceWaitEvent); err != nil {
			return g.loseDevice(err)
		}
		if _, err := windows.WaitForSingleObject(g.fenceWaitEvent, windows.INFINITE); err != nil {
			return g.loseDevice(err)
		}
	}
	return nil
}

func (g *graphics12) releaseResources(frameIndex int) {
	for i, img := range g.disposedImages[frameIndex] {
		img.disposeImpl()
		g.disposedImages[frameIndex][i] = nil
	}
	g.disposedImages[frameIndex] = g.disposedImages[frameIndex][:0]

	for i, s := range g.disposedShaders[frameIndex] {
		s.disposeImpl()
		g.disposedShaders[frameIndex][i] = nil
	}
	g.disposedShaders[frameIndex] = g.disposedShaders[frameIndex][:0]
}

// flushDrawCommandList executes the commands recorded on drawCommandList, if any, and waits for
// their completion, keeping the list open. See finishGPUWork.
func (g *graphics12) flushDrawCommandList() error {
	if g.lost != nil {
		return g.lost
	}
	if !g.needFlushDrawCommandList || !g.drawCommandListOpen {
		return nil
	}
	return g.finishGPUWork(true)
}

// finishGPUWork executes what drawCommandList recorded, waits for the GPU to be idle, and recycles
// the current frame slot's transient resources, which the GPU no longer uses: the disposed images
// and shaders, the uniform ring and descriptors, the upload arena and the pending readbacks. If
// reopen is true and the list was open, it is reopened on the slot's reset allocator, so the frame
// can keep recording.
//
// This is the only way the driver closes the command list in the middle of a frame, apart from
// resizeSwapChainDesktop, which reopens it itself. Every failure here is Terminal and latches the
// device lost (see lost), so the list is never left closed for a later command to record into.
func (g *graphics12) finishGPUWork(reopen bool) error {
	if g.lost != nil {
		return g.lost
	}
	wasOpen := g.drawCommandListOpen
	if err := g.submitDrawCommandList(); err != nil {
		return err
	}
	// Signaling the command queue and waiting for it makes the GPU idle, since the queue executes
	// serially. This covers the frames in flight and earlier intermediate flushes too.
	if err := g.waitForCommandQueue(); err != nil {
		return err
	}
	g.releaseResources(g.frameIndex)
	g.pipelineStates.resetFrame(g.frameIndex, false)
	g.uploadArenas[g.frameIndex].reset(nil)
	g.releasePendingReadbacks(g.frameIndex)
	if reopen && wasOpen {
		return g.reopenDrawCommandList(true)
	}
	g.prevBeginFrameIndex = -1
	return nil
}

// submitDrawCommandList closes drawCommandList, if it is open, and executes it. A closed list is
// always executed, even if it recorded no draw or copy: the images already track the states its
// barriers transition them to. For external shared textures, it restores active resources back to
// COMMON before Close, runs pending CommandQueue::Wait fences before ExecuteCommandLists, and
// signals the dedicated monotonic retireFence after ExecuteCommandLists. Any failure latches the
// device lost.
func (g *graphics12) submitDrawCommandList() error {
	if !g.drawCommandListOpen {
		return nil
	}

	// 1. Before Close(), restore every external texture used in this command list back to COMMON.
	// Tracking via stable extRecord12 pointers ensures barriers are still recorded even if
	// image12.Dispose() ran earlier in the same command list.
	if len(g.activeExtImages) > 0 {
		var restoreBarriers []_D3D12_RESOURCE_BARRIER_Transition
		for _, rec := range g.activeExtImages {
			if rec.state != _D3D12_RESOURCE_STATE_COMMON && rec.resource != nil {
				restoreBarriers = append(restoreBarriers, _D3D12_RESOURCE_BARRIER_Transition{
					Type:  _D3D12_RESOURCE_BARRIER_TYPE_TRANSITION,
					Flags: _D3D12_RESOURCE_BARRIER_FLAG_NONE,
					Transition: _D3D12_RESOURCE_TRANSITION_BARRIER{
						pResource:   rec.resource,
						Subresource: _D3D12_RESOURCE_BARRIER_ALL_SUBRESOURCES,
						StateBefore: rec.state,
						StateAfter:  _D3D12_RESOURCE_STATE_COMMON,
					},
				})
				rec.state = _D3D12_RESOURCE_STATE_COMMON
			}
		}
		if len(restoreBarriers) > 0 {
			g.drawCommandList.ResourceBarrier(restoreBarriers)
		}
	}

	g.drawCommandListOpen = false
	g.needFlushDrawCommandList = false

	// 2. Close the command list.
	if err := g.drawCommandList.Close(); err != nil {
		g.clearActiveExtListTracking()
		return g.loseDevice(err)
	}

	// 3. Before ExecuteCommandLists, run CommandQueue::Wait for every pending producer fence.
	// If any Wait fails, skip ExecuteCommandLists and latch device lost.
	if len(g.pendingExtFenceWaits) > 0 {
		for _, w := range g.pendingExtFenceWaits {
			if err := g.commandQueue.Wait(w.fence, w.value); err != nil {
				g.clearActiveExtListTracking()
				return g.loseDevice(err)
			}
			w.rec.waitPending = false
			w.rec.waitQueued = false
			g.extWaitSubmitted = true
		}
		clear(g.pendingExtFenceWaits)
		g.pendingExtFenceWaits = g.pendingExtFenceWaits[:0]
	}

	// 4. Execute the command list.
	g.commandQueue.ExecuteCommandLists([]*_ID3D12GraphicsCommandList{g.drawCommandList})

	// 5. Signal dedicated monotonic retireFence whenever external images were used in this list
	// or any retired external entries are awaiting a serial stamp.
	hasExtWork := len(g.activeExtImages) > 0 || g.hasUnstampedRetiredExternal()
	if hasExtWork && g.retireFence != nil {
		nextSerial := g.retireSerial + 1
		if err := g.commandQueue.Signal(g.retireFence, nextSerial); err != nil {
			g.clearActiveExtListTracking()
			return g.loseDevice(err)
		}
		g.retireSerial = nextSerial
		for _, rec := range g.activeExtImages {
			rec.usedInCurrentList = false
			rec.lastUsedSerial = nextSerial
		}
		for _, rec := range g.retiredExternal {
			if !rec.stamped {
				rec.retireSerial = nextSerial
				rec.stamped = true
			}
		}
		clear(g.activeExtImages)
		g.activeExtImages = g.activeExtImages[:0]
		return nil
	}

	g.clearActiveExtListTracking()
	return nil
}

// reopenDrawCommandList reopens the closed drawCommandList on the current frame slot's allocator,
// resetting the allocator first if resetAllocator is true, which requires the GPU to have completed
// the commands recorded with it. A failure latches the device lost.
func (g *graphics12) reopenDrawCommandList(resetAllocator bool) error {
	if resetAllocator {
		if err := g.drawCommandAllocators[g.frameIndex].Reset(); err != nil {
			return g.loseDevice(err)
		}
	}
	if err := g.drawCommandList.Reset(g.drawCommandAllocators[g.frameIndex], nil); err != nil {
		return g.loseDevice(err)
	}
	g.drawCommandListOpen = true
	g.prevBeginFrameIndex = g.frameIndex
	g.drawListState = drawListState12{}
	return nil
}

// waitForCommandQueue signals the current frame slot's fence and waits until the GPU reaches it. A
// failure latches the device lost: the GPU's progress is unknown afterwards.
func (g *graphics12) waitForCommandQueue() error {
	if g.lost != nil {
		return g.lost
	}
	if err := g.signalAndWait(); err != nil {
		return g.loseDevice(err)
	}
	return nil
}

// signalAndWait signals the current frame slot's fence and waits until the GPU reaches it,
// whether or not the device is latched lost. Only waitForCommandQueue and Close use it.
func (g *graphics12) signalAndWait() error {
	g.fenceValues[g.frameIndex]++
	fv := g.fenceValues[g.frameIndex]
	if err := g.commandQueue.Signal(g.fences[g.frameIndex], fv); err != nil {
		return err
	}
	if err := g.fences[g.frameIndex].SetEventOnCompletion(fv, g.fenceWaitEvent); err != nil {
		return err
	}
	if _, err := windows.WaitForSingleObject(g.fenceWaitEvent, windows.INFINITE); err != nil {
		return err
	}
	return nil
}

// loseDevice latches the device lost with err, unless it already is, and returns the latched
// error, which is always a deviceLostError.
func (g *graphics12) loseDevice(err error) error {
	if g.lost != nil {
		return g.lost
	}
	err = g.withDeviceRemovedReason(err)
	if _, ok := err.(deviceLostError); !ok {
		err = deviceLostError{err: err}
	}
	g.lost = err
	return err
}

// withDeviceRemovedReason augments err with the device-removed reason when the device has been removed.
// A GPU fault surfaces from a later API call (e.g. command list Close) as a generic
// DXGI_ERROR_DEVICE_REMOVED, so appending the reason — and DRED's breadcrumbs/page-fault when enabled —
// pinpoints the underlying cause.
func (g *graphics12) withDeviceRemovedReason(err error) error {
	if err == nil || g.device == nil {
		return err
	}
	if reason := g.device.GetDeviceRemovedReason(); reason != nil {
		if g.dredEnabled {
			g.dumpDRED()
		}
		return deviceLostError{err: fmt.Errorf("%w (device removed reason: %w)", err, reason)}
	}
	return err
}

// SupportsDirectComposition reports whether this driver can present through DirectComposition.
// It must be called before the window is created, as it decides whether the window can be created
// without a redirection surface.
func (g *graphics12) SupportsDirectComposition() bool {
	return g.supportsDirectComposition
}

func (g *graphics12) SetVertices(vertices []float32, indices []uint32) error {
	if g.lost != nil {
		return g.lost
	}
	if len(vertices) == 0 || len(indices) == 0 {
		return nil
	}

	vBytes := uint64(len(vertices)) * uint64(unsafe.Sizeof(float32(0)))
	iBytes := uint64(len(indices)) * uint64(unsafe.Sizeof(uint32(0)))
	if vBytes > math.MaxUint32 {
		return fmt.Errorf("directx: vertex data size %d exceeds uint32 limit", vBytes)
	}
	if iBytes > math.MaxUint32 {
		return fmt.Errorf("directx: index data size %d exceeds uint32 limit", iBytes)
	}

	fi := g.frameIndex
	if !g.vertexRings[fi].hasRoom(vBytes) || !g.indexRings[fi].hasRoom(iBytes) {
		if err := g.finishGPUWork(true); err != nil {
			return err
		}
		g.vertexRings[fi].reset(nil)
		g.indexRings[fi].reset(nil)
		g.activeVertexBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
		g.activeIndexBuffer = _D3D12_INDEX_BUFFER_VIEW{}
	}

	vGPU, vPtr, err := g.vertexRings[fi].alloc(g.device, vBytes)
	if err != nil {
		return err
	}
	iGPU, iPtr, err := g.indexRings[fi].alloc(g.device, iBytes)
	if err != nil {
		return err
	}

	copy(unsafe.Slice((*float32)(vPtr), len(vertices)), vertices)
	copy(unsafe.Slice((*uint32)(iPtr), len(indices)), indices)

	g.activeVertexBuffer = _D3D12_VERTEX_BUFFER_VIEW{
		BufferLocation: vGPU,
		SizeInBytes:    uint32(vBytes),
		StrideInBytes:  graphics.VertexFloatCount * uint32(unsafe.Sizeof(float32(0))),
	}
	g.activeIndexBuffer = _D3D12_INDEX_BUFFER_VIEW{
		BufferLocation: iGPU,
		SizeInBytes:    uint32(iBytes),
		Format:         _DXGI_FORMAT_R32_UINT,
	}
	return nil
}

// SetQuadInstances implements graphicsdriver.InstancedQuadDrawer.
func (g *graphics12) SetQuadInstances(quads []graphics.QuadInstance) error {
	if g.lost != nil {
		return g.lost
	}
	if len(quads) == 0 {
		return nil
	}

	qBytes := uint64(len(quads)) * uint64(graphics.QuadInstanceBytes)
	if qBytes > math.MaxUint32 {
		return fmt.Errorf("directx: quad instance data size %d exceeds uint32 limit", qBytes)
	}

	fi := g.frameIndex
	if !g.quadRings[fi].hasRoom(qBytes) {
		if err := g.finishGPUWork(true); err != nil {
			return err
		}
		g.quadRings[fi].reset(nil)
		g.activeQuadBuffer = _D3D12_VERTEX_BUFFER_VIEW{}
	}

	qGPU, qPtr, err := g.quadRings[fi].alloc(g.device, qBytes)
	if err != nil {
		return err
	}

	copy(unsafe.Slice((*graphics.QuadInstance)(qPtr), len(quads)), quads)
	g.activeQuadBuffer = _D3D12_VERTEX_BUFFER_VIEW{
		BufferLocation: qGPU,
		SizeInBytes:    uint32(qBytes),
		StrideInBytes:  graphics.QuadInstanceBytes,
	}
	return nil
}

// SupportsPixelFormat reports PixelFormatRGBA8 and PixelFormatA8.
//
// An A8 image is a DXGI_FORMAT_R8_UNORM texture, drawn into through a plain R8 render target
// view and sampled through a shader resource view that maps all four components to the red one.
// Sampling, rendering to and blending R8_UNORM are required at feature level 11_0, the lowest
// Direct3D 12 runs at, so no device needs asking.
func (g *graphics12) SupportsPixelFormat(format graphicsdriver.PixelFormat) bool {
	switch format {
	case graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8:
		return true
	}
	return false
}

func (g *graphics12) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, false)
}

func (g *graphics12) NewDepthImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, true)
}

func (g *graphics12) newImage(width, height int, format graphicsdriver.PixelFormat, withDepth bool) (graphicsdriver.Image, error) {
	if g.lost != nil {
		return nil, g.lost
	}
	if !g.SupportsPixelFormat(format) {
		return nil, fmt.Errorf("directx: unsupported pixel format %s", format)
	}
	graphicsdriver.CheckSize("directx", width, height, g.MaxImageSize())
	iw := uint64(graphics.InternalImageSize(width))
	ih := uint32(graphics.InternalImageSize(height))
	desc := _D3D12_RESOURCE_DESC{
		Dimension:        _D3D12_RESOURCE_DIMENSION_TEXTURE2D,
		Alignment:        0,
		Width:            iw,
		Height:           ih,
		DepthOrArraySize: 1,
		MipLevels:        1,
		Format:           dxgiFormat(format),
		SampleDesc: _DXGI_SAMPLE_DESC{
			Count:   1,
			Quality: 0,
		},
		Layout: _D3D12_TEXTURE_LAYOUT_UNKNOWN,
		Flags:  _D3D12_RESOURCE_FLAG_ALLOW_RENDER_TARGET,
	}

	state := _D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE
	t, err := g.device.CreateCommittedResource(&_D3D12_HEAP_PROPERTIES{
		Type:                 _D3D12_HEAP_TYPE_DEFAULT, // Upload?
		CPUPageProperty:      _D3D12_CPU_PAGE_PROPERTY_UNKNOWN,
		MemoryPoolPreference: _D3D12_MEMORY_POOL_UNKNOWN,
		CreationNodeMask:     1,
		VisibleNodeMask:      1,
	}, _D3D12_HEAP_FLAG_NONE, &desc, state, nil)
	if err != nil {
		return nil, err
	}

	i := &image12{
		graphics: g,
		width:    width,
		height:   height,
		format:   format,
		texture:  t,
		resState: state,
	}
	if withDepth {
		depthDesc := _D3D12_RESOURCE_DESC{
			Dimension:        _D3D12_RESOURCE_DIMENSION_TEXTURE2D,
			Alignment:        0,
			Width:            iw,
			Height:           ih,
			DepthOrArraySize: 1,
			MipLevels:        1,
			Format:           _DXGI_FORMAT_D32_FLOAT,
			SampleDesc: _DXGI_SAMPLE_DESC{
				Count:   1,
				Quality: 0,
			},
			Layout: _D3D12_TEXTURE_LAYOUT_UNKNOWN,
			Flags:  _D3D12_RESOURCE_FLAG_ALLOW_DEPTH_STENCIL,
		}
		clearVal := _D3D12_CLEAR_VALUE{
			Format: _DXGI_FORMAT_D32_FLOAT,
			Color:  [4]float32{1.0, 0, 0, 0},
		}
		dt, err := g.device.CreateCommittedResource(&_D3D12_HEAP_PROPERTIES{
			Type:                 _D3D12_HEAP_TYPE_DEFAULT,
			CPUPageProperty:      _D3D12_CPU_PAGE_PROPERTY_UNKNOWN,
			MemoryPoolPreference: _D3D12_MEMORY_POOL_UNKNOWN,
			CreationNodeMask:     1,
			VisibleNodeMask:      1,
		}, _D3D12_HEAP_FLAG_NONE, &depthDesc, _D3D12_RESOURCE_STATE_DEPTH_WRITE, &clearVal)
		if err != nil {
			t.Release()
			return nil, err
		}
		dsvSlot, dsvHandle, err := g.dsvPool.alloc(g.device)
		if err != nil {
			dt.Release()
			t.Release()
			return nil, err
		}
		g.device.CreateDepthStencilView(dt, nil, dsvHandle)
		i.depthTexture = dt
		i.hasDSV = true
		i.dsvSlot = dsvSlot
		i.dsvHandle = dsvHandle
		i.pendingDepthClear = true
		i.clearDepthVal = 1.0
	}
	return i, nil
}

func (g *graphics12) newScreenImage(s *surface12, width, height int) (graphicsdriver.Image, error) {
	if g.lost != nil {
		return nil, g.lost
	}
	if s.screenImage != nil {
		s.screenImage.Dispose()
		s.screenImage = nil
	}
	s.drawn = false

	// updateSwapChain resizes the swap chain to the new size immediately, so the screen image can be
	// created with the new size and the frame renders and presents at that size (#3477).
	if err := g.updateSwapChain(s, width, height); err != nil {
		return nil, err
	}

	i := &image12{
		graphics: g,
		width:    width,
		height:   height,
		screen:   true,
		surface:  s,
	}
	s.screenImage = i
	return i, nil
}

func (g *graphics12) removeImage(img *image12) {
	g.disposedImages[g.frameIndex] = append(g.disposedImages[g.frameIndex], img)
}

func (g *graphics12) removeShader(s *shader12) {
	g.disposedShaders[g.frameIndex] = append(g.disposedShaders[g.frameIndex], s)
}

func (g *graphics12) NeedsClearingScreen() bool {
	// TODO: Confirm this is really true.
	return true
}

func (g *graphics12) MaxImageSize() int {
	return _D3D12_REQ_TEXTURE2D_U_OR_V_DIMENSION
}

func (g *graphics12) NewShader(desc *graphicsdriver.ShaderDescriptor) (graphicsdriver.Shader, error) {
	var vsh *_ID3DBlob
	var ownsVS bool
	var err error
	if desc.Is3D {
		vsh, err = compileVertexShader(desc)
		ownsVS = true
	} else {
		vsh, err = vertexShaderBlob(desc)
	}
	if err != nil {
		return nil, err
	}
	psh, err := compileShader(desc)
	if err != nil {
		if ownsVS {
			vsh.Release()
		}
		return nil, err
	}

	s := &shader12{
		graphics:               g,
		userConstantBufferSize: userConstantBufferSize(desc),
		textureCount:           desc.TextureCount,
		is3D:                   desc.Is3D,
		vertexShader:           vsh,
		ownsVertexShader:       ownsVS,
		pixelShader:            psh,
	}
	return s, nil
}

// FlipsY reports true: a texture's rows go down from clip-space Y = 1.
func (g *graphics12) FlipsY() bool {
	return true
}

// ClipSpaceDepthZeroToOne reports true: Direct3D clip-space Z is [0, 1].
func (g *graphics12) ClipSpaceDepthZeroToOne() bool {
	return true
}

func (g *graphics12) DrawTriangles(dstImage graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shaderImpl graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if g.lost != nil {
		return g.lost
	}
	if !g.drawCommandListOpen {
		return errors.New("directx: draw command list is not open")
	}
	if shaderImpl == nil {
		return fmt.Errorf("directx: shader is nil")
	}

	hasDraw := false
	for _, r := range dstRegions {
		if r.IndexCount > 0 {
			hasDraw = true
			break
		}
	}
	if hasDraw && (g.activeVertexBuffer.SizeInBytes == 0 || g.activeIndexBuffer.SizeInBytes == 0) {
		return errors.New("directx: vertex or index buffer is not set")
	}

	dst := dstImage.(*image12)
	if dst.external {
		return errors.New("directx: cannot draw to an external image")
	}
	var srcImages [graphics.ShaderSrcImageCount]*image12
	for i, s := range srcs {
		if s == nil {
			continue
		}
		src := s.(*image12)
		if src == dst {
			return errors.New("directx: destination and source images must be different")
		}
		if src.external && src.ext == nil {
			return errors.New("directx: external image is already disposed")
		}
		srcImages[i] = src
	}

	// The first draw to a screen since its last present is where its swap chain is reallocated if
	// needed. The resize waits for the GPU and recycles the frame's uniform ring and descriptors, so
	// it comes before planning this draw's uniforms and SRV table.
	if dst.surface != nil {
		if err := g.beginSurfaceDraw(dst.surface); err != nil {
			return err
		}
	}

	srvKey := makeSRVTableKey(srcImages)
	shader := shaderImpl.(*shader12)
	var userLen int
	if len(uniforms) > graphics.PreservedUniformDwordCount {
		userLen = len(uniforms) - graphics.PreservedUniformDwordCount
	}
	_, _, needUniformBytes, _, _, _ := g.pipelineStates.frames[g.frameIndex].drawUniformPlan(shader.userConstantBufferSize, userLen, versions)
	needSRV := g.pipelineStates.needsSRVDescriptors(g.frameIndex, &g.drawListState, srvKey)

	// When the frame's descriptors or uniform ring budget run out, wait for the GPU to finish the
	// draws so far, which frees them while preserving the active geometry ring slices.
	if !g.pipelineStates.hasRoom(g.frameIndex, needUniformBytes, needSRV) {
		if err := g.finishGPUWork(true); err != nil {
			return err
		}
	}

	var resourceBarriers [1 + graphics.ShaderSrcImageCount]_D3D12_RESOURCE_BARRIER_Transition
	numBarriers := 0
	if rb, ok := dst.transiteState(_D3D12_RESOURCE_STATE_RENDER_TARGET); ok {
		resourceBarriers[numBarriers] = rb
		numBarriers++
	}
	for _, src := range srcImages {
		if src == nil {
			continue
		}
		if src.external {
			g.recordExternalUse(src)
		}
		if rb, ok := src.transiteState(_D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE); ok {
			resourceBarriers[numBarriers] = rb
			numBarriers++
		}
	}
	if numBarriers > 0 {
		g.drawCommandList.ResourceBarrier(resourceBarriers[:numBarriers])
	}

	backIdx := -1
	if dst.screen {
		backIdx = dst.surface.backBufferIndex
	}
	if g.drawListState.rtvImage != dst || g.drawListState.rtvBackIndex != backIdx {
		if err := dst.setAsRenderTarget(g.drawCommandList, g.device); err != nil {
			return err
		}
		g.drawListState.rtvImage = dst
		g.drawListState.rtvBackIndex = backIdx
	}
	if dst.pendingDepthClear {
		iw, ih := dst.internalSize()
		if err := dst.ClearDepth(dst.clearDepthVal, image.Rect(0, 0, iw, ih)); err != nil {
			return err
		}
	}

	w, h := dst.internalSize()
	g.needFlushDrawCommandList = true
	if g.drawListState.viewportW != w || g.drawListState.viewportH != h {
		var vpBuf [1]_D3D12_VIEWPORT
		vpBuf[0] = _D3D12_VIEWPORT{
			TopLeftX: 0,
			TopLeftY: 0,
			Width:    float32(w),
			Height:   float32(h),
			MinDepth: _D3D12_MIN_DEPTH,
			MaxDepth: _D3D12_MAX_DEPTH,
		}
		g.drawCommandList.RSSetViewports(vpBuf[:])
		g.drawListState.viewportW = w
		g.drawListState.viewportH = h
	}
	if g.activeVertexBuffer.SizeInBytes > 0 && g.drawListState.vertexBuffer != g.activeVertexBuffer {
		var vbvBuf [1]_D3D12_VERTEX_BUFFER_VIEW
		vbvBuf[0] = g.activeVertexBuffer
		g.drawCommandList.IASetVertexBuffers(0, vbvBuf[:])
		g.drawListState.vertexBuffer = g.activeVertexBuffer
	}
	if g.activeIndexBuffer.SizeInBytes > 0 && g.drawListState.indexBuffer != g.activeIndexBuffer {
		ibv := g.activeIndexBuffer
		g.drawCommandList.IASetIndexBuffer(&ibv)
		g.drawListState.indexBuffer = ibv
	}

	// The projection is already flipped for Direct3D's render targets (see FlipsY).
	if err := g.pipelineStates.drawTriangles(g.device, g.drawCommandList, &g.drawListState, g.frameIndex, dst.renderTargetFormat(), dst.dsvFormat(), srcImages, srvKey, shader, dstRegions, uniforms[:graphics.PreservedUniformDwordCount], uniforms[graphics.PreservedUniformDwordCount:], versions, blend, renderState, indexOffset); err != nil {
		return err
	}

	return nil
}

// DrawQuads implements graphicsdriver.InstancedQuadDrawer.
func (g *graphics12) DrawQuads(dstImage graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shaderImpl graphicsdriver.Shader, dstRegions []graphicsdriver.QuadDstRegion, quadOffset int, blend graphicsdriver.Blend, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if g.lost != nil {
		return g.lost
	}
	if !g.drawCommandListOpen {
		return errors.New("directx: draw command list is not open")
	}
	if shaderImpl == nil {
		return fmt.Errorf("directx: shader is nil")
	}
	shader := shaderImpl.(*shader12)
	if shader.is3D {
		return errors.New("directx: DrawQuads cannot be used with a 3D shader")
	}
	if quadOffset < 0 {
		return fmt.Errorf("directx: negative quad offset %d", quadOffset)
	}

	hasDraw := false
	for _, r := range dstRegions {
		if r.QuadCount > 0 {
			hasDraw = true
			break
		}
	}
	if !hasDraw {
		return nil
	}
	if g.activeQuadBuffer.SizeInBytes == 0 {
		return errors.New("directx: quad instance buffer is not set")
	}

	dst := dstImage.(*image12)
	if dst.external {
		return errors.New("directx: cannot draw to an external image")
	}
	var srcImages [graphics.ShaderSrcImageCount]*image12
	for i, s := range srcs {
		if s == nil {
			continue
		}
		src := s.(*image12)
		if src == dst {
			return errors.New("directx: destination and source images must be different")
		}
		if src.external && src.ext == nil {
			return errors.New("directx: external image is already disposed")
		}
		srcImages[i] = src
	}

	if dst.surface != nil {
		if err := g.beginSurfaceDraw(dst.surface); err != nil {
			return err
		}
	}

	srvKey := makeSRVTableKey(srcImages)
	var userLen int
	if len(uniforms) > graphics.PreservedUniformDwordCount {
		userLen = len(uniforms) - graphics.PreservedUniformDwordCount
	}
	_, _, needUniformBytes, _, _, _ := g.pipelineStates.frames[g.frameIndex].drawUniformPlan(shader.userConstantBufferSize, userLen, versions)
	needSRV := g.pipelineStates.needsSRVDescriptors(g.frameIndex, &g.drawListState, srvKey)

	if !g.pipelineStates.hasRoom(g.frameIndex, needUniformBytes, needSRV) {
		if err := g.finishGPUWork(true); err != nil {
			return err
		}
	}

	var resourceBarriers [1 + graphics.ShaderSrcImageCount]_D3D12_RESOURCE_BARRIER_Transition
	numBarriers := 0
	if rb, ok := dst.transiteState(_D3D12_RESOURCE_STATE_RENDER_TARGET); ok {
		resourceBarriers[numBarriers] = rb
		numBarriers++
	}
	for _, src := range srcImages {
		if src == nil {
			continue
		}
		if src.external {
			g.recordExternalUse(src)
		}
		if rb, ok := src.transiteState(_D3D12_RESOURCE_STATE_PIXEL_SHADER_RESOURCE); ok {
			resourceBarriers[numBarriers] = rb
			numBarriers++
		}
	}
	if numBarriers > 0 {
		g.drawCommandList.ResourceBarrier(resourceBarriers[:numBarriers])
	}

	backIdx := -1
	if dst.screen {
		backIdx = dst.surface.backBufferIndex
	}
	if g.drawListState.rtvImage != dst || g.drawListState.rtvBackIndex != backIdx {
		if err := dst.setAsRenderTarget(g.drawCommandList, g.device); err != nil {
			return err
		}
		g.drawListState.rtvImage = dst
		g.drawListState.rtvBackIndex = backIdx
	}
	if dst.pendingDepthClear {
		iw, ih := dst.internalSize()
		if err := dst.ClearDepth(dst.clearDepthVal, image.Rect(0, 0, iw, ih)); err != nil {
			return err
		}
	}

	w, h := dst.internalSize()
	g.needFlushDrawCommandList = true
	if g.drawListState.viewportW != w || g.drawListState.viewportH != h {
		var vpBuf [1]_D3D12_VIEWPORT
		vpBuf[0] = _D3D12_VIEWPORT{
			TopLeftX: 0,
			TopLeftY: 0,
			Width:    float32(w),
			Height:   float32(h),
			MinDepth: _D3D12_MIN_DEPTH,
			MaxDepth: _D3D12_MAX_DEPTH,
		}
		g.drawCommandList.RSSetViewports(vpBuf[:])
		g.drawListState.viewportW = w
		g.drawListState.viewportH = h
	}
	if g.activeQuadBuffer.SizeInBytes > 0 && g.drawListState.vertexBuffer != g.activeQuadBuffer {
		var vbvBuf [1]_D3D12_VERTEX_BUFFER_VIEW
		vbvBuf[0] = g.activeQuadBuffer
		g.drawCommandList.IASetVertexBuffers(0, vbvBuf[:])
		g.drawListState.vertexBuffer = g.activeQuadBuffer
	}

	if err := g.pipelineStates.drawQuads(g.device, g.drawCommandList, &g.drawListState, g.frameIndex, dst.renderTargetFormat(), dst.dsvFormat(), srcImages, srvKey, shader, dstRegions, uniforms[:graphics.PreservedUniformDwordCount], uniforms[graphics.PreservedUniformDwordCount:], versions, blend, graphicsdriver.RenderState{}, quadOffset); err != nil {
		return err
	}

	return nil
}

// probeNV12Support reports whether the device can sample the two planes of a DXGI_FORMAT_NV12
// texture: the format itself as a 2D texture, and the formats its planes are viewed with.
func (g *graphics12) probeNV12Support() bool {
	if g.device == nil {
		return false
	}
	return g.device.formatSupport1(_DXGI_FORMAT_NV12)&_D3D12_FORMAT_SUPPORT1_TEXTURE2D != 0 &&
		g.device.formatSupport1(_DXGI_FORMAT_R8_UNORM)&_D3D12_FORMAT_SUPPORT1_SHADER_LOAD != 0 &&
		g.device.formatSupport1(_DXGI_FORMAT_R8G8_UNORM)&_D3D12_FORMAT_SUPPORT1_SHADER_LOAD != 0
}

func (g *graphics12) QueryD3DExternalInfo() graphicsdriver.D3DExternalInfo {
	if g.closedAtomic.Load() {
		return graphicsdriver.D3DExternalInfo{}
	}
	formats := []uint32{
		graphicsdriver.DXGIFormatB8G8R8A8UNorm,
		graphicsdriver.DXGIFormatB8G8R8X8UNorm,
		graphicsdriver.DXGIFormatR8G8B8A8UNorm,
	}
	if g.supportsNV12 {
		formats = append(formats, graphicsdriver.DXGIFormatNV12)
	}
	return graphicsdriver.D3DExternalInfo{
		Available:             true,
		D3DVersion:            12,
		AdapterLUIDLow:        g.adapterLUID.LowPart,
		AdapterLUIDHigh:       g.adapterLUID.HighPart,
		DXGIFormats:           formats,
		SupportsFence:         true,
		SupportsOpaqueSwizzle: true,
		MaxImageSize:          g.MaxImageSize(),
	}
}

// NewExternalD3DTextureImage implements graphicsdriver.D3DTextureImporter.
//
// A DXGI_FORMAT_NV12 texture gives two images, one of each plane, over one record (see
// extRecord12). Any other gives one.
func (g *graphics12) NewExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	var none graphicsdriver.ExternalImageResult
	if g.closed {
		return none, errors.New("directx: graphics driver is closed")
	}
	if g.lost != nil {
		return none, g.lost
	}
	if g.device == nil || g.retireFence == nil {
		return none, errors.New("directx: D3D12 device is not initialized")
	}
	if desc.Handle == 0 {
		return none, errors.New("directx: D3D shared texture handle must be non-zero")
	}

	rawRes, err := g.device.OpenSharedHandle(windows.Handle(desc.Handle), &_IID_ID3D12Resource)
	if err != nil {
		return none, err
	}
	res := (*_ID3D12Resource)(rawRes)
	var ok bool
	defer func() {
		if !ok && res != nil {
			res.Release()
		}
	}()

	resDesc := res.GetDesc()
	maxSize := uint64(g.MaxImageSize())
	if resDesc.Dimension != _D3D12_RESOURCE_DIMENSION_TEXTURE2D {
		return none, fmt.Errorf("directx: external resource must be TEXTURE2D, got dimension %d", resDesc.Dimension)
	}
	if resDesc.Width == 0 || resDesc.Height == 0 || resDesc.Width > maxSize || uint64(resDesc.Height) > maxSize {
		return none, fmt.Errorf("directx: external texture dimensions %dx%d out of range [1, %d]", resDesc.Width, resDesc.Height, maxSize)
	}
	if resDesc.DepthOrArraySize != 1 {
		return none, fmt.Errorf("directx: external texture DepthOrArraySize must be 1, got %d", resDesc.DepthOrArraySize)
	}
	if resDesc.SampleDesc.Count != 1 {
		return none, fmt.Errorf("directx: external texture must be single-sampled, got SampleDesc.Count=%d", resDesc.SampleDesc.Count)
	}
	if resDesc.MipLevels < 1 {
		return none, fmt.Errorf("directx: external texture MipLevels must be >= 1, got %d", resDesc.MipLevels)
	}
	if resDesc.Flags&_D3D12_RESOURCE_FLAG_DENY_SHADER_RESOURCE != 0 {
		return none, fmt.Errorf("directx: external texture has D3D12_RESOURCE_FLAG_DENY_SHADER_RESOURCE: %w", errors.ErrUnsupported)
	}

	var nv12, swapRB, opaque bool
	switch resDesc.Format {
	case _DXGI_FORMAT_B8G8R8A8_UNORM:
		swapRB = true
		opaque = desc.Opaque
	case _DXGI_FORMAT_B8G8R8X8_UNORM:
		swapRB = true
		opaque = true
	case _DXGI_FORMAT_R8G8B8A8_UNORM:
		opaque = desc.Opaque
	case _DXGI_FORMAT_NV12:
		// NV12 has no alpha: Opaque says nothing of it, and is ignored.
		if !g.supportsNV12 {
			return none, fmt.Errorf("directx: the device cannot sample DXGI_FORMAT_NV12 textures: %w", errors.ErrUnsupported)
		}
		if resDesc.Width < 2 || resDesc.Height < 2 || resDesc.Width%2 != 0 || resDesc.Height%2 != 0 {
			return none, fmt.Errorf("directx: external NV12 texture dimensions %dx%d must be even and at least 2x2", resDesc.Width, resDesc.Height)
		}
		nv12 = true
	default:
		return none, fmt.Errorf("directx: unsupported external texture DXGI_FORMAT %d: %w", resDesc.Format, errors.ErrUnsupported)
	}

	var waitFence *_ID3D12Fence
	if desc.Fence != 0 {
		rawFence, err := g.device.OpenSharedHandle(windows.Handle(desc.Fence), &_IID_ID3D12Fence)
		if err != nil {
			return none, err
		}
		waitFence = (*_ID3D12Fence)(rawFence)
		defer func() {
			if !ok && waitFence != nil {
				waitFence.Release()
			}
		}()
	}

	rec := &extRecord12{
		resource:       res,
		state:          _D3D12_RESOURCE_STATE_COMMON,
		planeRefs:      1,
		waitFence:      waitFence,
		waitFenceValue: desc.FenceValue,
		waitPending:    waitFence != nil,
		onRelease:      onRelease,
	}
	if g.liveExternal == nil {
		g.liveExternal = make(map[*extRecord12]struct{})
	}
	g.liveExternal[rec] = struct{}{}
	ok = true

	if !nv12 {
		g.nextExtViewID++
		img := &image12{
			graphics:   g,
			width:      int(resDesc.Width),
			height:     int(resDesc.Height),
			format:     graphicsdriver.PixelFormatRGBA8,
			external:   true,
			dxgiFormat: resDesc.Format,
			opaque:     opaque,
			swapRB:     swapRB,
			extViewID:  g.nextExtViewID,
			texture:    res,
			resState:   _D3D12_RESOURCE_STATE_COMMON,
			ext:        rec,
		}
		return graphicsdriver.ExternalImageResult{Image: img, Width: img.width, Height: img.height}, nil
	}

	// The planes of an NV12 resource are its plane slices: 0 is Y, viewed as R8_UNORM, and 1 the
	// chroma, viewed as R8G8_UNORM. Each is a view of its own, with a view ID of its own.
	rec.planeRefs = 2
	g.nextExtViewID++
	yImg := &image12{
		graphics:   g,
		width:      int(resDesc.Width),
		height:     int(resDesc.Height),
		format:     graphicsdriver.PixelFormatRGBA8,
		external:   true,
		nv12Plane:  true,
		planeSlice: 0,
		dxgiFormat: _DXGI_FORMAT_R8_UNORM,
		extViewID:  g.nextExtViewID,
		texture:    res,
		resState:   _D3D12_RESOURCE_STATE_COMMON,
		ext:        rec,
	}
	g.nextExtViewID++
	uvImg := &image12{
		graphics:   g,
		width:      int(resDesc.Width / 2),
		height:     int(resDesc.Height / 2),
		format:     graphicsdriver.PixelFormatRGBA8,
		external:   true,
		nv12Plane:  true,
		planeSlice: 1,
		dxgiFormat: _DXGI_FORMAT_R8G8_UNORM,
		extViewID:  g.nextExtViewID,
		texture:    res,
		resState:   _D3D12_RESOURCE_STATE_COMMON,
		ext:        rec,
	}
	// A texture says nothing of its color matrix or range: the zero values leave them to the
	// caller's, and to the defaults.
	return graphicsdriver.ExternalImageResult{
		Image:    yImg,
		UVImage:  uvImg,
		Width:    yImg.width,
		Height:   yImg.height,
		UVWidth:  uvImg.width,
		UVHeight: uvImg.height,
	}, nil
}

func (g *graphics12) recordExternalUse(img *image12) {
	rec := img.ext
	if rec == nil {
		return
	}
	if !rec.usedInCurrentList {
		rec.usedInCurrentList = true
		g.activeExtImages = append(g.activeExtImages, rec)
	}
	if rec.waitFence != nil && rec.waitPending && !rec.waitQueued {
		rec.waitQueued = true
		g.pendingExtFenceWaits = append(g.pendingExtFenceWaits, extFenceWait12{
			rec:   rec,
			fence: rec.waitFence,
			value: rec.waitFenceValue,
		})
	}
}

func (g *graphics12) clearActiveExtListTracking() {
	for _, rec := range g.activeExtImages {
		rec.usedInCurrentList = false
	}
	clear(g.activeExtImages)
	g.activeExtImages = g.activeExtImages[:0]
	for _, w := range g.pendingExtFenceWaits {
		w.rec.waitQueued = false
	}
	clear(g.pendingExtFenceWaits)
	g.pendingExtFenceWaits = g.pendingExtFenceWaits[:0]
}

func (g *graphics12) hasUnstampedRetiredExternal() bool {
	for _, rec := range g.retiredExternal {
		if !rec.stamped {
			return true
		}
	}
	return false
}

func (g *graphics12) invalidateExtResourceSRV(res *_ID3D12Resource) {
	if res == nil {
		return
	}
	g.pipelineStates.invalidateResourceSRV(res)
	if g.drawListState.srvValid && slices.Contains(g.drawListState.srvKey.resources[:], res) {
		g.drawListState.srvValid = false
		g.drawListState.srvKey = srvTableKey{}
	}
}

// disposeExternalImage disposes img, an external image or one plane of an NV12 one. The record
// is retired, and its callback called later, only with the last of its images: the other plane
// of an NV12 texture might still be drawn, and the record tracks the state of both.
func (g *graphics12) disposeExternalImage(img *image12) {
	rec := img.ext
	if rec == nil {
		return
	}
	img.ext = nil
	img.texture = nil

	rec.planeRefs--
	if rec.planeRefs > 0 {
		return
	}

	delete(g.liveExternal, rec)

	if rec.usedInCurrentList {
		// Still referenced by the open command list; submitDrawCommandList will restore COMMON,
		// execute, signal retireFence, and stamp this entry.
		rec.stamped = false
		g.retiredExternal = append(g.retiredExternal, rec)
		return
	}

	if rec.lastUsedSerial == 0 {
		// Never referenced by any command list; release immediately.
		g.invalidateExtResourceSRV(rec.resource)
		rec.releaseCOM()
		g.extDispatcher.DispatchOne(rec.takeCallback())
		return
	}

	// Previously submitted and not used in the current open command list.
	rec.retireSerial = rec.lastUsedSerial
	rec.stamped = true
	g.retiredExternal = append(g.retiredExternal, rec)
}

func (g *graphics12) SubmitWouldWait() bool {
	// FlushModeIntermediate on Go D3D12 never waits on the next frame slot's fence.
	return false
}

func (g *graphics12) PollExternalReleases() error {
	if g.closed {
		return nil
	}
	if g.lost != nil {
		return g.lost
	}
	if len(g.retiredExternal) == 0 || g.retireFence == nil {
		return nil
	}

	completed := g.retireFence.GetCompletedValue()
	if completed == math.MaxUint64 {
		return g.loseDevice(_DXGI_ERROR_DEVICE_REMOVED)
	}

	var cbs []func()
	keep := 0
	for _, rec := range g.retiredExternal {
		if rec.stamped && rec.retireSerial <= completed {
			g.invalidateExtResourceSRV(rec.resource)
			rec.releaseCOM()
			if cb := rec.takeCallback(); cb != nil {
				cbs = append(cbs, cb)
			}
		} else {
			g.retiredExternal[keep] = rec
			keep++
		}
	}
	clear(g.retiredExternal[keep:])
	g.retiredExternal = g.retiredExternal[:keep]
	g.extDispatcher.Dispatch(cbs)
	return nil
}

func (g *graphics12) signalAndWaitTimeout(timeout time.Duration) (confirmedIdleOrRemoved bool, err error) {
	if g.isDeviceRemoved(nil) {
		return true, deviceLostError{err: _DXGI_ERROR_DEVICE_REMOVED}
	}
	g.fenceValues[g.frameIndex]++
	fv := g.fenceValues[g.frameIndex]
	if err := g.commandQueue.Signal(g.fences[g.frameIndex], fv); err != nil {
		return g.isDeviceRemoved(err), err
	}
	if completed := g.fences[g.frameIndex].GetCompletedValue(); completed == math.MaxUint64 {
		return true, deviceLostError{err: _DXGI_ERROR_DEVICE_REMOVED}
	} else if completed >= fv {
		return true, nil
	}
	if err := g.fences[g.frameIndex].SetEventOnCompletion(fv, g.fenceWaitEvent); err != nil {
		return g.isDeviceRemoved(err), err
	}
	timeoutMs := uint32(max(timeout.Milliseconds(), 1))
	ev, err := windows.WaitForSingleObject(g.fenceWaitEvent, timeoutMs)
	if err != nil {
		return g.isDeviceRemoved(err), err
	}
	if ev == windows.WAIT_OBJECT_0 {
		completed := g.fences[g.frameIndex].GetCompletedValue()
		if completed == math.MaxUint64 || g.isDeviceRemoved(nil) {
			return true, deviceLostError{err: _DXGI_ERROR_DEVICE_REMOVED}
		}
		if completed >= fv {
			return true, nil
		}
	}
	if g.isDeviceRemoved(nil) {
		return true, deviceLostError{err: _DXGI_ERROR_DEVICE_REMOVED}
	}
	return false, errors.New("directx: timed out waiting for D3D12 GPU idle on Close")
}

func (g *graphics12) drainExternalResources(releaseCOM bool) []func() {
	var cbs []func()
	for _, rec := range g.retiredExternal {
		if releaseCOM {
			g.invalidateExtResourceSRV(rec.resource)
			rec.releaseCOM()
		}
		if cb := rec.takeCallback(); cb != nil {
			cbs = append(cbs, cb)
		}
	}
	clear(g.retiredExternal)
	g.retiredExternal = nil

	for rec := range g.liveExternal {
		if releaseCOM {
			g.invalidateExtResourceSRV(rec.resource)
			rec.releaseCOM()
		}
		if cb := rec.takeCallback(); cb != nil {
			cbs = append(cbs, cb)
		}
	}
	clear(g.liveExternal)
	g.liveExternal = nil

	g.clearActiveExtListTracking()
	return cbs
}
