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

package graphicscommand

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/shader"
	"github.com/ironpark/ggfx/internal/thread"
)

var faultHarnessShaderIR = sync.OnceValue(func() *shader.Program {
	ir, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		panic(fmt.Sprintf("graphicscommand: compiling fault harness shader failed: %v", err))
	}
	return ir
})

// faultEvent records a single driver or external callback operation in chronological order.
type faultEvent struct {
	Op       string
	ImageID  int
	ShaderID int
	Mode     graphicsdriver.FlushMode
	Note     string
	Err      error
}

// faultHooks configures deterministic per-method error injection on faultDriver.
type faultHooks struct {
	Begin         func() error
	End           func(mode graphicsdriver.FlushMode) error
	NewImage      func(width, height int, format graphicsdriver.PixelFormat) error
	NewDepthImage func(width, height int, format graphicsdriver.PixelFormat) error
	NewShader     func(desc *graphicsdriver.ShaderDescriptor) error
	SetVertices   func(vertices []float32, indices []uint32) error
	DrawTriangles func(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, sh graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion) error
	WritePixels   func(img *faultImage, args []graphicsdriver.PixelsArgs) error
	ReadPixels    func(img *faultImage, args []graphicsdriver.PixelsArgs) error
	Trim          func() error
	Close         func() error
}

// faultDriver is a deterministic fault-injection and synchronization-barrier implementation of
// graphicsdriver.Graphics for command queue, lifecycle, and TOCTOU testing (§2.2(1)~(2), §4.3.1).
type faultDriver struct {
	hookMu sync.Mutex
	hooks  faultHooks

	barrierMu         sync.Mutex
	enterEndCh        chan struct{}
	releaseEndCh      chan struct{}
	activeReleaseCh   chan struct{}
	activeRelease     func()
	endBarrierOneShot bool

	logMu  sync.Mutex
	events []faultEvent

	nextImageID  atomic.Int64
	nextShaderID atomic.Int64

	createdImages      atomic.Int64
	createdDepthImages atomic.Int64
	disposedImages     atomic.Int64
	liveImages         atomic.Int64

	createdShaders  atomic.Int64
	disposedShaders atomic.Int64
	liveShaders     atomic.Int64

	beginCalls         atomic.Int64
	endCalls           atomic.Int64
	setVerticesCalls   atomic.Int64
	drawTrianglesCalls atomic.Int64
	writePixelsCalls   atomic.Int64
	readPixelsCalls    atomic.Int64
	trimCalls          atomic.Int64
	closeCalls         atomic.Int64
}

var _ graphicsdriver.Graphics = (*faultDriver)(nil)

func newFaultDriver() *faultDriver {
	return &faultDriver{}
}

func (d *faultDriver) setHooks(h faultHooks) {
	d.hookMu.Lock()
	d.hooks = h
	d.hookMu.Unlock()
}

func (d *faultDriver) updateHooks(fn func(*faultHooks)) {
	d.hookMu.Lock()
	fn(&d.hooks)
	d.hookMu.Unlock()
}

func (d *faultDriver) snapshotHooks() faultHooks {
	d.hookMu.Lock()
	h := d.hooks
	d.hookMu.Unlock()
	return h
}

// armEndBarrier installs a channel barrier inside End(): the render goroutine signals
// enterEndCh upon entering End() and blocks until the returned release closure (or
// releaseEndBarrier) is invoked. Any previously armed barrier is safely released first.
// The returned release closure is protected by sync.Once and safe to call multiple times.
// When oneShot is true, the barrier disarms itself after the first End() enters it.
func (d *faultDriver) armEndBarrier(oneShot bool) (enterEndCh <-chan struct{}, release func()) {
	enter := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var once sync.Once
	rel := func() {
		once.Do(func() {
			d.barrierMu.Lock()
			if d.releaseEndCh == releaseCh {
				d.enterEndCh = nil
				d.releaseEndCh = nil
				d.endBarrierOneShot = false
			}
			if d.activeReleaseCh == releaseCh {
				d.activeReleaseCh = nil
				d.activeRelease = nil
			}
			d.barrierMu.Unlock()
			close(releaseCh)
		})
	}

	d.barrierMu.Lock()
	prevRelease := d.activeRelease
	d.enterEndCh = enter
	d.releaseEndCh = releaseCh
	d.activeReleaseCh = releaseCh
	d.activeRelease = rel
	d.endBarrierOneShot = oneShot
	d.barrierMu.Unlock()

	if prevRelease != nil {
		prevRelease()
	}
	return enter, rel
}

// releaseEndBarrier unblocks any render goroutine waiting inside End() and disarms the barrier.
// Safe to call multiple times (e.g. from t.Cleanup).
func (d *faultDriver) releaseEndBarrier() {
	d.barrierMu.Lock()
	rel := d.activeRelease
	d.enterEndCh = nil
	d.releaseEndCh = nil
	d.activeReleaseCh = nil
	d.activeRelease = nil
	d.endBarrierOneShot = false
	d.barrierMu.Unlock()
	if rel != nil {
		rel()
	}
}

func (d *faultDriver) recordEvent(ev faultEvent) {
	d.logMu.Lock()
	d.events = append(d.events, ev)
	d.logMu.Unlock()
}

// recordExternal logs a RunExternal callback execution in the same chronological log as driver ops.
func (d *faultDriver) recordExternal(imgID int, note string) {
	d.recordEvent(faultEvent{
		Op:      "RunExternal",
		ImageID: imgID,
		Note:    note,
	})
}

func (d *faultDriver) eventsSnapshot() []faultEvent {
	d.logMu.Lock()
	defer d.logMu.Unlock()
	return slices.Clone(d.events)
}

func (d *faultDriver) clearEvents() {
	d.logMu.Lock()
	d.events = d.events[:0]
	d.logMu.Unlock()
}

func (d *faultDriver) eventOps() []string {
	evs := d.eventsSnapshot()
	ops := make([]string, len(evs))
	for i, ev := range evs {
		ops[i] = ev.Op
	}
	return ops
}

func (d *faultDriver) Initialize() error {
	return nil
}

func (d *faultDriver) Close() error {
	d.closeCalls.Add(1)
	var err error
	if fn := d.snapshotHooks().Close; fn != nil {
		err = fn()
	}
	d.recordEvent(faultEvent{Op: "Close", Err: err})
	return err
}

func (d *faultDriver) Trim() error {
	d.trimCalls.Add(1)
	var err error
	if fn := d.snapshotHooks().Trim; fn != nil {
		err = fn()
	}
	d.recordEvent(faultEvent{Op: "Trim", Err: err})
	return err
}

func (d *faultDriver) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            d.MaxImageSize(),
		FlipsY:                  d.FlipsY(),
		ClipSpaceDepthZeroToOne: d.ClipSpaceDepthZeroToOne(),
		NeedsClearingScreen:     d.NeedsClearingScreen(),
		SupportsA8:              d.SupportsPixelFormat(graphicsdriver.PixelFormatA8),
		Supports3D:              true,
	}
}

func (d *faultDriver) ColorSpace() color.ColorSpace {
	return color.ColorSpaceSRGB
}

func (d *faultDriver) Begin() error {
	d.beginCalls.Add(1)
	var err error
	if fn := d.snapshotHooks().Begin; fn != nil {
		err = fn()
	}
	d.recordEvent(faultEvent{Op: "Begin", Err: err})
	return err
}

func (d *faultDriver) End(mode graphicsdriver.FlushMode) error {
	d.endCalls.Add(1)

	d.barrierMu.Lock()
	enterCh := d.enterEndCh
	releaseCh := d.releaseEndCh
	if d.endBarrierOneShot && enterCh != nil {
		d.enterEndCh = nil
		d.releaseEndCh = nil
		d.endBarrierOneShot = false
	}
	d.barrierMu.Unlock()

	if enterCh != nil {
		select {
		case enterCh <- struct{}{}:
		case <-releaseCh:
		}
	}
	if releaseCh != nil {
		<-releaseCh
	}

	var err error
	if fn := d.snapshotHooks().End; fn != nil {
		err = fn(mode)
	}
	d.recordEvent(faultEvent{Op: "End", Mode: mode, Err: err})
	return err
}

func (d *faultDriver) SetVertices(vertices []float32, indices []uint32) error {
	d.setVerticesCalls.Add(1)
	var err error
	if fn := d.snapshotHooks().SetVertices; fn != nil {
		err = fn(vertices, indices)
	}
	d.recordEvent(faultEvent{Op: "SetVertices", Err: err})
	return err
}

func (d *faultDriver) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	if fn := d.snapshotHooks().NewImage; fn != nil {
		if err := fn(width, height, format); err != nil {
			d.recordEvent(faultEvent{Op: "NewImage", Err: err})
			return nil, err
		}
	}
	img := d.makeImage(width, height, format, false)
	d.recordEvent(faultEvent{Op: "NewImage", ImageID: img.id})
	return img, nil
}

func (d *faultDriver) NewDepthImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	if fn := d.snapshotHooks().NewDepthImage; fn != nil {
		if err := fn(width, height, format); err != nil {
			d.recordEvent(faultEvent{Op: "NewDepthImage", Err: err})
			return nil, err
		}
	}
	img := d.makeImage(width, height, format, true)
	d.createdDepthImages.Add(1)
	d.recordEvent(faultEvent{Op: "NewDepthImage", ImageID: img.id})
	return img, nil
}

func (d *faultDriver) makeImage(width, height int, format graphicsdriver.PixelFormat, depth bool) *faultImage {
	id := int(d.nextImageID.Add(1))
	d.createdImages.Add(1)
	d.liveImages.Add(1)
	return &faultImage{
		id:     id,
		driver: d,
		width:  width,
		height: height,
		format: format,
		depth:  depth,
		pixels: make([]byte, width*height*format.BytesPerPixel()),
	}
}

func (d *faultDriver) SupportsPixelFormat(format graphicsdriver.PixelFormat) bool {
	return format == graphicsdriver.PixelFormatRGBA8 || format == graphicsdriver.PixelFormatA8
}

func (d *faultDriver) NewSurface(desc graphicsdriver.SurfaceDescriptor) (graphicsdriver.Surface, error) {
	return &faultSurface{driver: d}, nil
}

func (d *faultDriver) NeedsClearingScreen() bool {
	return false
}

func (d *faultDriver) MaxImageSize() int {
	return 4096
}

func (d *faultDriver) NewShader(desc *graphicsdriver.ShaderDescriptor) (graphicsdriver.Shader, error) {
	if fn := d.snapshotHooks().NewShader; fn != nil {
		if err := fn(desc); err != nil {
			d.recordEvent(faultEvent{Op: "NewShader", Err: err})
			return nil, err
		}
	}
	id := int(d.nextShaderID.Add(1))
	d.createdShaders.Add(1)
	d.liveShaders.Add(1)
	sh := &faultShader{id: id, driver: d}
	d.recordEvent(faultEvent{Op: "NewShader", ShaderID: id})
	return sh, nil
}

func (d *faultDriver) FlipsY() bool {
	return false
}

func (d *faultDriver) ClipSpaceDepthZeroToOne() bool {
	return true
}

func (d *faultDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, sh graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	d.drawTrianglesCalls.Add(1)
	var err error
	if fn := d.snapshotHooks().DrawTriangles; fn != nil {
		err = fn(dst, srcs, sh, dstRegions)
	}
	var dstID int
	if fi, ok := dst.(*faultImage); ok && fi != nil {
		dstID = fi.id
	}
	d.recordEvent(faultEvent{Op: "DrawTriangles", ImageID: dstID, Err: err})
	return err
}

type faultImage struct {
	id           int
	driver       *faultDriver
	width        int
	height       int
	format       graphicsdriver.PixelFormat
	depth        bool
	mu           sync.Mutex
	pixels       []byte
	disposed     atomic.Bool
	createFailed atomic.Bool
	disposeCalls atomic.Int64
}

var (
	_ graphicsdriver.Image            = (*faultImage)(nil)
	_ graphicsdriver.UncommittedImage = (*faultImage)(nil)
)

func (i *faultImage) CreateFailed() bool {
	return i.createFailed.Load()
}

func (i *faultImage) Dispose() {
	i.disposeCalls.Add(1)
	if i.disposed.CompareAndSwap(false, true) {
		i.driver.liveImages.Add(-1)
		i.driver.disposedImages.Add(1)
	}
	i.driver.recordEvent(faultEvent{Op: "DisposeImage", ImageID: i.id})
}

func (i *faultImage) WritePixels(args []graphicsdriver.PixelsArgs) error {
	i.driver.writePixelsCalls.Add(1)
	if fn := i.driver.snapshotHooks().WritePixels; fn != nil {
		if err := fn(i, args); err != nil {
			i.driver.recordEvent(faultEvent{Op: "WritePixels", ImageID: i.id, Err: err})
			return err
		}
	}
	bpp := i.format.BytesPerPixel()
	i.mu.Lock()
	for _, a := range args {
		w := a.Region.Dx()
		for row := range a.Region.Dy() {
			srcOff := row * w * bpp
			dstOff := ((a.Region.Min.Y+row)*i.width + a.Region.Min.X) * bpp
			copy(i.pixels[dstOff:dstOff+w*bpp], a.Pixels[srcOff:srcOff+w*bpp])
		}
	}
	i.mu.Unlock()
	i.driver.recordEvent(faultEvent{Op: "WritePixels", ImageID: i.id})
	return nil
}

func (i *faultImage) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	i.driver.readPixelsCalls.Add(1)
	if fn := i.driver.snapshotHooks().ReadPixels; fn != nil {
		if err := fn(i, args); err != nil {
			i.driver.recordEvent(faultEvent{Op: "ReadPixels", ImageID: i.id, Err: err})
			return err
		}
	}
	bpp := i.format.BytesPerPixel()
	i.mu.Lock()
	for _, a := range args {
		w := a.Region.Dx()
		for row := range a.Region.Dy() {
			srcOff := ((a.Region.Min.Y+row)*i.width + a.Region.Min.X) * bpp
			dstOff := row * w * bpp
			copy(a.Pixels[dstOff:dstOff+w*bpp], i.pixels[srcOff:srcOff+w*bpp])
		}
	}
	i.mu.Unlock()
	i.driver.recordEvent(faultEvent{Op: "ReadPixels", ImageID: i.id})
	return nil
}

func (i *faultImage) ClearDepth(depth float32, region image.Rectangle) error {
	i.driver.recordEvent(faultEvent{Op: "ClearDepth", ImageID: i.id})
	return nil
}

type faultShader struct {
	id           int
	driver       *faultDriver
	disposed     atomic.Bool
	disposeCalls atomic.Int64
}

var _ graphicsdriver.Shader = (*faultShader)(nil)

func (s *faultShader) Dispose() {
	s.disposeCalls.Add(1)
	if s.disposed.CompareAndSwap(false, true) {
		s.driver.liveShaders.Add(-1)
		s.driver.disposedShaders.Add(1)
	}
	s.driver.recordEvent(faultEvent{Op: "DisposeShader", ShaderID: s.id})
}

type faultSurface struct {
	driver   *faultDriver
	disposed atomic.Bool
}

var _ graphicsdriver.Surface = (*faultSurface)(nil)

func (s *faultSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	return s.driver.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
}

func (s *faultSurface) FlipsY() bool {
	return false
}

func (s *faultSurface) Dispose() {
	if s.disposed.CompareAndSwap(false, true) {
		s.driver.recordEvent(faultEvent{Op: "DisposeSurface"})
	}
}

// faultHarness isolates theCommandQueueManager and theRenderThread for the duration of a test
// so fault-injection tests never interfere with the real GPU driver initialized by TestMain.
type faultHarness struct {
	driver *faultDriver
}

func newFaultHarness(t *testing.T, async bool) *faultHarness {
	t.Helper()

	// Ensure the pre-existing render thread has no in-flight flush touching theCommandQueueManager.
	Sync()

	savedThread := theRenderThread
	savedCurrent := theCommandQueueManager.current
	savedGen := theCommandQueueManager.generation
	savedAsyncErr := theCommandQueueManager.asyncErr.Swap(nil)
	savedTerminalErr := theCommandQueueManager.terminalErr.Swap(nil)
	savedPendingDisposals := theCommandQueueManager.pendingDisposals
	savedBufferedImages := theCommandQueueManager.bufferedImages
	savedPendingUploadBytes := theCommandQueueManager.pendingUploadBytes
	savedPendingDisposalCount := theCommandQueueManager.pendingDisposalCount.Swap(0)
	savedLastPoolSweep := theCommandQueueManager.lastPoolSweep.Swap(0)
	savedBufferBytes := bufferBytes.Load()
	savedUniformBufferBytes := uniformBufferBytes.Load()
	savedCompletedFrames := completedFrames.Load()
	savedFlushes := flushes.Load()
	savedCommandsRun := commandsRun.Load()
	savedVerticesSent := verticesSent.Load()

	theCommandQueueManager.peakM.Lock()
	savedVerticesUse := theCommandQueueManager.verticesUse
	savedIndicesUse := theCommandQueueManager.indicesUse
	savedQuadsUse := theCommandQueueManager.quadsUse
	savedFBVerticesUse := theCommandQueueManager.fbVerticesUse
	savedFBIndicesUse := theCommandQueueManager.fbIndicesUse
	savedFBStaticIndicesUse := theCommandQueueManager.fbStaticIndicesUse
	theCommandQueueManager.verticesUse = recent.Peak{}
	theCommandQueueManager.indicesUse = recent.Peak{}
	theCommandQueueManager.quadsUse = recent.Peak{}
	theCommandQueueManager.fbVerticesUse = recent.Peak{}
	theCommandQueueManager.fbIndicesUse = recent.Peak{}
	theCommandQueueManager.fbStaticIndicesUse = recent.Peak{}
	theCommandQueueManager.peakM.Unlock()

	theCommandQueueManager.pool.m.Lock()
	savedPool := theCommandQueueManager.pool.cache
	theCommandQueueManager.pool.cache = nil
	theCommandQueueManager.pool.m.Unlock()

	theCommandQueueManager.current = nil
	theCommandQueueManager.generation = 0
	theCommandQueueManager.pendingDisposals = nil
	theCommandQueueManager.bufferedImages = nil
	theCommandQueueManager.pendingUploadBytes = 0

	drv := newFaultDriver()

	var cancel context.CancelFunc
	var loopDone chan struct{}
	if async {
		osTh := thread.NewOSThread()
		theRenderThread = osTh
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		loopDone = make(chan struct{})
		go func() {
			defer close(loopDone)
			_ = osTh.LoopAndStop(ctx)
		}()
	} else {
		theRenderThread = thread.NewNoopThread()
	}

	t.Cleanup(func() {
		drv.releaseEndBarrier()
		if async {
			Sync()
			cancel()
			<-loopDone
		}

		// Clean up all queues created during the test before restoring pre-test queues so
		// unexecuted commands (e.g. callbacks, ManagedBytes) are released and each queue's
		// reportedBufferBytes / reportedUniformBytes are accurately deducted from global counters.
		discardQueue := func(q *commandQueue) {
			if q == nil {
				return
			}
			q.resetCommands(graphicsdriver.FlushModeIntermediate, 0, nil, true)
			if q.reportedBufferBytes != 0 {
				bufferBytes.Add(-q.reportedBufferBytes)
				q.reportedBufferBytes = 0
			}
			if q.reportedUniformBytes != 0 {
				uniformBufferBytes.Add(-q.reportedUniformBytes)
				q.reportedUniformBytes = 0
			}
		}

		discardQueue(theCommandQueueManager.current)
		theCommandQueueManager.pool.m.Lock()
		testPool := theCommandQueueManager.pool.cache
		theCommandQueueManager.pool.cache = nil
		theCommandQueueManager.pool.m.Unlock()
		for _, q := range testPool {
			discardQueue(q)
		}

		if got := bufferBytes.Load(); got != savedBufferBytes {
			t.Errorf("faultHarness cleanup: bufferBytes after discarding test queues = %d, want %d", got, savedBufferBytes)
		}
		if got := uniformBufferBytes.Load(); got != savedUniformBufferBytes {
			t.Errorf("faultHarness cleanup: uniformBufferBytes after discarding test queues = %d, want %d", got, savedUniformBufferBytes)
		}

		_ = theCommandQueueManager.asyncErr.Swap(nil)
		_ = theCommandQueueManager.terminalErr.Swap(nil)
		theRenderThread = savedThread
		theCommandQueueManager.current = savedCurrent
		theCommandQueueManager.generation = savedGen
		if savedAsyncErr != nil {
			theCommandQueueManager.asyncErr.Store(savedAsyncErr)
		}
		if savedTerminalErr != nil {
			theCommandQueueManager.terminalErr.Store(savedTerminalErr)
		}
		theCommandQueueManager.pendingDisposals = savedPendingDisposals
		theCommandQueueManager.bufferedImages = savedBufferedImages
		theCommandQueueManager.pendingUploadBytes = savedPendingUploadBytes
		theCommandQueueManager.pendingDisposalCount.Store(savedPendingDisposalCount)
		theCommandQueueManager.lastPoolSweep.Store(savedLastPoolSweep)
		theCommandQueueManager.peakM.Lock()
		theCommandQueueManager.verticesUse = savedVerticesUse
		theCommandQueueManager.indicesUse = savedIndicesUse
		theCommandQueueManager.quadsUse = savedQuadsUse
		theCommandQueueManager.fbVerticesUse = savedFBVerticesUse
		theCommandQueueManager.fbIndicesUse = savedFBIndicesUse
		theCommandQueueManager.fbStaticIndicesUse = savedFBStaticIndicesUse
		theCommandQueueManager.peakM.Unlock()
		theCommandQueueManager.pool.m.Lock()
		theCommandQueueManager.pool.cache = savedPool
		theCommandQueueManager.pool.m.Unlock()

		bufferBytes.Store(savedBufferBytes)
		uniformBufferBytes.Store(savedUniformBufferBytes)
		completedFrames.Store(savedCompletedFrames)
		flushes.Store(savedFlushes)
		commandsRun.Store(savedCommandsRun)
		verticesSent.Store(savedVerticesSent)
	})

	return &faultHarness{driver: drv}
}

func makeFilledManagedBytes(size int, fill byte) graphics.ManagedBytes {
	return graphics.NewManagedBytes(size, func(bs []byte) {
		for i := range bs {
			bs[i] = fill
		}
	})
}

// makeTrackedManagedBytes creates a ManagedBytes filled with fill and returns the address of its
// first byte so tests can verify with isReturnedToBytesPool whether the exact backing slice has
// been returned to graphics' upload byte pool.
func makeTrackedManagedBytes(size int, fill byte) (graphics.ManagedBytes, *byte) {
	var ptr *byte
	mb := graphics.NewManagedBytes(size, func(bs []byte) {
		for i := range bs {
			bs[i] = fill
		}
		if len(bs) > 0 {
			ptr = &bs[0]
		}
	})
	return mb, ptr
}

// isReturnedToBytesPool reports whether the backing slice whose first byte is wantPtr is currently
// retained in graphics' upload byte pool, restoring any popped buffers in their original LIFO order.
func isReturnedToBytesPool(size int, wantPtr *byte) bool {
	var popped []graphics.ManagedBytes
	found := false
	for range 256 {
		before := graphics.BytesPoolBytes()
		var gotPtr *byte
		mb := graphics.NewManagedBytes(size, func(bs []byte) {
			if len(bs) > 0 {
				gotPtr = &bs[0]
			}
		})
		after := graphics.BytesPoolBytes()
		if after >= before {
			// Cache miss: freshly allocated slice, so no further cached entries in this class.
			break
		}
		popped = append(popped, mb)
		if gotPtr == wantPtr {
			found = true
			break
		}
	}
	for i := len(popped) - 1; i >= 0; i-- {
		popped[i].Release()
	}
	return found
}

func makeSimpleQuadVertices(w, h float32) []float32 {
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 1, 1, 1, 1)
	return vs
}

func waitForSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

// TestFaultDriverNormalLifecycleAndCounts verifies faultDriver's resource survival counters,
// pixel storage round-trip, and chronological event logging across a complete lifecycle.
func TestFaultDriverNormalLifecycleAndCounts(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver

	img := NewImage(4, 4, nil, "color")
	depthImg := NewDepthImage(4, 4, graphicsdriver.PixelFormatRGBA8, "depth")
	sh := NewShader(faultHarnessShaderIR(), "nearest")

	// Flush creation commands.
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("initial FlushCommands: %v", err)
	}
	if got := drv.liveImages.Load(); got != 2 {
		t.Fatalf("liveImages after create = %d, want 2", got)
	}
	if got := drv.createdDepthImages.Load(); got != 1 {
		t.Fatalf("createdDepthImages = %d, want 1", got)
	}
	if got := drv.liveShaders.Load(); got != 1 {
		t.Fatalf("liveShaders after create = %d, want 1", got)
	}

	// WritePixels -> DrawTriangles -> ReadPixels round-trip.
	drv.clearEvents()
	wantPixels := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0xff}, 4*4)
	img.WritePixels(drv, graphics.NewManagedBytes(len(wantPixels), func(bs []byte) {
		copy(bs, wantPixels)
	}), image.Rect(0, 0, 4, 4))

	dr := image.Rect(0, 0, 4, 4)
	depthImg.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{img},
		makeSimpleQuadVertices(4, 4),
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		dr,
		[graphics.ShaderSrcImageCount]image.Rectangle{dr},
		sh,
		nil,
	)

	gotPixels := make([]byte, len(wantPixels))
	if err := img.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: gotPixels, Region: dr}}); err != nil {
		t.Fatalf("ReadPixels: %v", err)
	}
	if !bytes.Equal(gotPixels, wantPixels) {
		t.Fatalf("ReadPixels mismatch: got %x, want %x", gotPixels[:8], wantPixels[:8])
	}

	wantOps := []string{"Begin", "SetVertices", "WritePixels", "DrawTriangles", "ReadPixels", "End"}
	if gotOps := drv.eventOps(); !slices.Equal(gotOps, wantOps) {
		t.Fatalf("event ops = %v, want %v", gotOps, wantOps)
	}

	// Dispose every resource and verify live counts return to 0.
	drv.clearEvents()
	img.Dispose()
	depthImg.Dispose()
	sh.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("dispose FlushCommands: %v", err)
	}
	if got := drv.liveImages.Load(); got != 0 {
		t.Errorf("liveImages after dispose = %d, want 0", got)
	}
	if got := drv.disposedImages.Load(); got != 2 {
		t.Errorf("disposedImages = %d, want 2", got)
	}
	if got := drv.liveShaders.Load(); got != 0 {
		t.Errorf("liveShaders after dispose = %d, want 0", got)
	}
	if got := drv.disposedShaders.Load(); got != 1 {
		t.Errorf("disposedShaders = %d, want 1", got)
	}
}

// TestFaultDriverErrorInjectionHooks verifies that every error injection hook on faultDriver
// propagates its error through graphicscommand and preserves Begin/End pairing.
func TestFaultDriverErrorInjectionHooks(t *testing.T) {
	injected := func(name string) error { return errors.New("injected " + name + " error") }

	t.Run("Begin", func(t *testing.T) {
		h := newFaultHarness(t, false)
		want := injected("Begin")
		h.driver.setHooks(faultHooks{Begin: func() error { return want }})
		_ = NewImage(4, 4, nil, "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
		if h.driver.endCalls.Load() != 0 {
			t.Errorf("End should not be called when Begin fails; endCalls = %d", h.driver.endCalls.Load())
		}
	})

	t.Run("End", func(t *testing.T) {
		h := newFaultHarness(t, false)
		want := injected("End")
		h.driver.setHooks(faultHooks{End: func(graphicsdriver.FlushMode) error { return want }})
		_ = NewImage(4, 4, nil, "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
	})

	t.Run("NewImage", func(t *testing.T) {
		h := newFaultHarness(t, false)
		want := injected("NewImage")
		h.driver.setHooks(faultHooks{NewImage: func(int, int, graphicsdriver.PixelFormat) error { return want }})
		_ = NewImage(4, 4, nil, "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
		if h.driver.endCalls.Load() != 1 {
			t.Errorf("End must still be called after mid-batch NewImage failure; endCalls = %d", h.driver.endCalls.Load())
		}
		if h.driver.liveImages.Load() != 0 {
			t.Errorf("liveImages = %d, want 0", h.driver.liveImages.Load())
		}
	})

	t.Run("NewDepthImage", func(t *testing.T) {
		h := newFaultHarness(t, false)
		want := injected("NewDepthImage")
		h.driver.setHooks(faultHooks{NewDepthImage: func(int, int, graphicsdriver.PixelFormat) error { return want }})
		_ = NewDepthImage(4, 4, graphicsdriver.PixelFormatRGBA8, "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
		if h.driver.liveImages.Load() != 0 {
			t.Errorf("liveImages = %d, want 0", h.driver.liveImages.Load())
		}
	})

	t.Run("NewShader", func(t *testing.T) {
		h := newFaultHarness(t, false)
		want := injected("NewShader")
		h.driver.setHooks(faultHooks{NewShader: func(*graphicsdriver.ShaderDescriptor) error { return want }})
		_ = NewShader(faultHarnessShaderIR(), "fail")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
		if h.driver.liveShaders.Load() != 0 {
			t.Errorf("liveShaders = %d, want 0", h.driver.liveShaders.Load())
		}
	})

	t.Run("SetVertices", func(t *testing.T) {
		h := newFaultHarness(t, false)
		dst := NewImage(4, 4, nil, "")
		sh := NewShader(faultHarnessShaderIR(), "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		want := injected("SetVertices")
		h.driver.setHooks(faultHooks{SetVertices: func([]float32, []uint32) error { return want }})
		dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{}, makeSimpleQuadVertices(4, 4), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, 4, 4), [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		if err := FlushCommands(h.driver, graphicsdriver.FlushModePresent); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
	})

	t.Run("DrawTriangles", func(t *testing.T) {
		h := newFaultHarness(t, false)
		dst := NewImage(4, 4, nil, "")
		sh := NewShader(faultHarnessShaderIR(), "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		want := injected("DrawTriangles")
		h.driver.setHooks(faultHooks{DrawTriangles: func(graphicsdriver.Image, [graphics.ShaderSrcImageCount]graphicsdriver.Image, graphicsdriver.Shader, []graphicsdriver.DstRegion) error {
			return want
		}})
		dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{}, makeSimpleQuadVertices(4, 4), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, 4, 4), [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		if err := FlushCommands(h.driver, graphicsdriver.FlushModePresent); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
	})

	t.Run("WritePixels", func(t *testing.T) {
		h := newFaultHarness(t, false)
		img := NewImage(4, 4, nil, "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		want := injected("WritePixels")
		h.driver.setHooks(faultHooks{WritePixels: func(*faultImage, []graphicsdriver.PixelsArgs) error { return want }})
		img.WritePixels(h.driver, makeFilledManagedBytes(4*4*4, 0xaa), image.Rect(0, 0, 4, 4))
		// flushBufferedWritePixels via ReadPixels so the writePixelsCommand is enqueued and runs.
		if err := img.ReadPixels(h.driver, []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}}); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
	})

	t.Run("ReadPixels", func(t *testing.T) {
		h := newFaultHarness(t, false)
		img := NewImage(4, 4, nil, "")
		if err := FlushCommands(h.driver, graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		want := injected("ReadPixels")
		h.driver.setHooks(faultHooks{ReadPixels: func(*faultImage, []graphicsdriver.PixelsArgs) error { return want }})
		if err := img.ReadPixels(h.driver, []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}}); !errors.Is(err, want) {
			t.Fatalf("got err = %v, want %v", err, want)
		}
	})
}

// TestFaultDriverAsyncEndBarrierSynchronization verifies that enterEndCh / releaseEndCh
// deterministically pause the render goroutine inside an asynchronous End() call and
// control the exact moment an async error is latched into theCommandQueueManager.
func TestFaultDriverAsyncEndBarrierSynchronization(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver

	// Warm up an image synchronously first.
	img := NewImage(4, 4, nil, "async-target")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("sync warmup flush: %v", err)
	}

	wantErr := errors.New("injected async End failure")
	enterEndCh, releaseEnd := drv.armEndBarrier(true)
	defer releaseEnd()
	drv.setHooks(faultHooks{
		End: func(mode graphicsdriver.FlushMode) error {
			if mode == graphicsdriver.FlushModeEndFrame {
				return wantErr
			}
			return nil
		},
	})

	// Enqueue a non-sync command so FlushModeEndFrame runs asynchronously on the OSThread.
	var cbRan atomic.Bool
	var cbAborted atomic.Bool
	EnqueueCallback(func(aborted bool) {
		cbRan.Store(true)
		cbAborted.Store(aborted)
	})
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("async FlushCommands returned immediate error %v, want nil", err)
	}

	// Block deterministically until the render goroutine is paused inside End().
	waitForSignal(t, enterEndCh, "render goroutine entering End()")

	// Callbacks must NOT fire before End() completes successfully.
	if cbRan.Load() {
		t.Fatalf("callback ran prematurely before End() completed: ran=%v aborted=%v", cbRan.Load(), cbAborted.Load())
	}
	if err := DrainAsyncErr(); err != nil {
		t.Fatalf("asyncErr latched prematurely before End() released: %v", err)
	}

	// Release End() and wait for the render goroutine to finish latching wantErr.
	releaseEnd()
	// Calling releaseEnd a second time must be a safe no-op (sync.Once).
	releaseEnd()
	Sync()

	if !cbRan.Load() || !cbAborted.Load() {
		t.Fatalf("callback after failing End(): ran=%v aborted=%v, want true, true", cbRan.Load(), cbAborted.Load())
	}

	if err := DrainAsyncErr(); !errors.Is(err, wantErr) {
		t.Fatalf("DrainAsyncErr() = %v, want %v", err, wantErr)
	}
	// Cleanly dispose image after clearing the injected error.
	drv.setHooks(faultHooks{})
	img.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("cleanup flush: %v", err)
	}
	if got := drv.liveImages.Load(); got != 0 {
		t.Errorf("liveImages after cleanup = %d, want 0", got)
	}
}

// TestFaultDriverEndBarrierSafetyAndStateRestore verifies that:
//  1. An unconsumed enterEndCh never deadlocks End() or t.Cleanup's Sync() on early return.
//  2. Re-arming armEndBarrier safely releases any previously held barrier without panicking.
//  3. faultHarness restores bufferBytes, completedFrames, peak trackers, and lastPoolSweep,
//     and releases unexecuted commands on discarded queues.
func TestFaultDriverEndBarrierSafetyAndStateRestore(t *testing.T) {
	beforeBuf := bufferBytes.Load()
	beforeFrames := completedFrames.Load()
	beforeSweep := theCommandQueueManager.lastPoolSweep.Load()
	theCommandQueueManager.peakM.Lock()
	beforeVPeak := theCommandQueueManager.verticesUse
	beforeIPeak := theCommandQueueManager.indicesUse
	theCommandQueueManager.peakM.Unlock()

	var unexecutedCbRan atomic.Bool
	var unexecutedCbAborted atomic.Bool

	t.Run("early_exit_with_unconsumed_enterCh_and_rearm", func(t *testing.T) {
		h := newFaultHarness(t, true)
		drv := h.driver

		dst := NewImage(4, 4, nil, "state-restore-dst")
		sh := NewShader(faultHarnessShaderIR(), "state-restore-sh")
		if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("warmup flush: %v", err)
		}

		// Grow vertex/index buffers, advance completedFrames, peak trackers, and lastPoolSweep.
		dst.DrawTriangles(
			[graphics.ShaderSrcImageCount]*Image{},
			makeSimpleQuadVertices(4, 4),
			graphics.QuadIndices(),
			graphicsdriver.BlendCopy,
			graphicsdriver.RenderState{},
			image.Rect(0, 0, 4, 4),
			[graphics.ShaderSrcImageCount]image.Rectangle{},
			sh,
			nil,
		)
		if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("present flush: %v", err)
		}
		theCommandQueueManager.lastPoolSweep.Store(12345)

		// Arm barrier 1, trigger an async End() that enters barrier 1, then re-arm barrier 2
		// without manually releasing barrier 1: barrier 1 must be released cleanly.
		enter1, release1 := drv.armEndBarrier(true)
		EnqueueCallback(func(bool) {})
		if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatalf("async flush 1: %v", err)
		}
		waitForSignal(t, enter1, "barrier 1 entry")

		_, release2 := drv.armEndBarrier(true)
		// Calling release1 after re-arm must be a safe no-op.
		release1()
		release1()

		// Trigger a second async End() and return WITHOUT reading enter2 or calling release2.
		// Cleanup must unblock End() and complete Sync() without deadlock.
		EnqueueCallback(func(bool) {})
		if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatalf("async flush 2: %v", err)
		}
		// Leave an unflushed callback in current so cleanup must resetCommands() on it.
		EnqueueCallback(func(aborted bool) {
			unexecutedCbRan.Store(true)
			unexecutedCbAborted.Store(aborted)
		})
		_ = release2
	})

	if !unexecutedCbRan.Load() || !unexecutedCbAborted.Load() {
		t.Errorf("unexecuted callback in discarded current queue: ran=%v aborted=%v, want true, true", unexecutedCbRan.Load(), unexecutedCbAborted.Load())
	}
	if got := bufferBytes.Load(); got != beforeBuf {
		t.Errorf("bufferBytes after faultHarness cleanup = %d, want %d", got, beforeBuf)
	}
	if got := completedFrames.Load(); got != beforeFrames {
		t.Errorf("completedFrames after faultHarness cleanup = %d, want %d", got, beforeFrames)
	}
	if got := theCommandQueueManager.lastPoolSweep.Load(); got != beforeSweep {
		t.Errorf("lastPoolSweep after faultHarness cleanup = %d, want %d", got, beforeSweep)
	}
	theCommandQueueManager.peakM.Lock()
	afterVPeak := theCommandQueueManager.verticesUse
	afterIPeak := theCommandQueueManager.indicesUse
	theCommandQueueManager.peakM.Unlock()
	if afterVPeak != beforeVPeak || afterIPeak != beforeIPeak {
		t.Errorf("peak trackers not restored: got (%+v, %+v), want (%+v, %+v)", afterVPeak, afterIPeak, beforeVPeak, beforeIPeak)
	}
}

// TestFaultDriverWritePixelsVsRunExternalOrderLog verifies that faultDriver captures the exact
// chronological order between WritePixels and RunExternal callbacks.
func TestFaultDriverWritePixelsVsRunExternalOrderLog(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver

	dst := NewImage(4, 4, nil, "external-dst")
	sh := NewShader(faultHarnessShaderIR(), "nearest")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("init flush: %v", err)
	}

	// 1. When a DrawTriangles flushes buffered WritePixels prior to RunExternal, the log
	// observes WritePixels strictly before RunExternal.
	drv.clearEvents()
	dst.WritePixels(drv, makeFilledManagedBytes(4*4*4, 0x44), image.Rect(0, 0, 4, 4))
	dst.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{},
		makeSimpleQuadVertices(4, 4),
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		image.Rect(0, 0, 4, 4),
		[graphics.ShaderSrcImageCount]image.Rectangle{},
		sh,
		nil,
	)
	if err := RunExternal(drv, dst, func(g graphicsdriver.Graphics, img graphicsdriver.Image) error {
		drv.recordExternal(img.(*faultImage).id, "after-draw")
		return nil
	}); err != nil {
		t.Fatalf("RunExternal: %v", err)
	}
	ops := drv.eventOps()
	wpIdx := slices.Index(ops, "WritePixels")
	extIdx := slices.Index(ops, "RunExternal")
	if wpIdx < 0 || extIdx < 0 || wpIdx >= extIdx {
		t.Fatalf("expected WritePixels before RunExternal, got ops = %v", ops)
	}

	// 2. With Wave 1 §2.2(2) encapsulation, RunExternal(drv, dst, ...) automatically flushes
	// buffered WritePixels on dst ahead of the external callback even with no intervening draw.
	drv.clearEvents()
	dst.WritePixels(drv, makeFilledManagedBytes(4*4*4, 0x55), image.Rect(0, 0, 4, 4))
	if err := RunExternal(drv, dst, func(g graphicsdriver.Graphics, img graphicsdriver.Image) error {
		drv.recordExternal(img.(*faultImage).id, "after-buffered-write")
		return nil
	}); err != nil {
		t.Fatalf("RunExternal: %v", err)
	}
	ops = drv.eventOps()
	wpIdx = slices.Index(ops, "WritePixels")
	extIdx = slices.Index(ops, "RunExternal")
	if wpIdx < 0 || extIdx < 0 || wpIdx >= extIdx {
		t.Fatalf("expected buffered WritePixels before RunExternal, got ops = %v", ops)
	}

	// 3. When dst == nil (offscreen replay), f receives nil as its image argument.
	var gotNilImg bool
	if err := RunExternal(drv, nil, func(g graphicsdriver.Graphics, img graphicsdriver.Image) error {
		gotNilImg = img == nil
		return nil
	}); err != nil {
		t.Fatalf("RunExternal(nil): %v", err)
	}
	if !gotNilImg {
		t.Errorf("RunExternal(drv, nil, f) did not pass nil image to f")
	}
}

// ---------------------------------------------------------------------------
// Wave 1 Concurrency, Proxy State Machine, Pending Disposal, and RunExternal Tests
// (§0.1, BC-3.2, §2.2(1)~(2), §4.3.1)
// ---------------------------------------------------------------------------

// runAsyncErrTOCTOUReadPixelsScenario verifies §4.3.1:
// Both when an async End() error is already latched BEFORE ReadPixels enters flush AND when
// async End() fails concurrently with ReadPixels, the caller's pixel buffer must never race
// with a stranded readPixelsCommand on a subsequent flush, and queued disposals must not leak.
func runAsyncErrTOCTOUReadPixelsScenario(t *testing.T, failBeforeRead bool) {
	t.Helper()
	h := newFaultHarness(t, true)
	drv := h.driver

	imgKeep := NewImage(4, 4, nil, "keep")
	imgDispose := NewImage(4, 4, nil, "dispose-during-async-err")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup flush: %v", err)
	}

	asyncErr := errors.New("injected async End failure")
	var failEnd atomic.Bool
	failEnd.Store(true)
	enterEndCh, releaseEnd := drv.armEndBarrier(true)
	defer releaseEnd()
	drv.setHooks(faultHooks{
		End: func(mode graphicsdriver.FlushMode) error {
			if mode == graphicsdriver.FlushModeEndFrame && failEnd.Swap(false) {
				return asyncErr
			}
			return nil
		},
	})

	// Kick off an async frame flush that will fail in End().
	EnqueueCallback(func(bool) {})
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("async FlushCommands: %v", err)
	}
	waitForSignal(t, enterEndCh, "async End() barrier")

	if failBeforeRead {
		// Timing A: async error is already latched BEFORE ReadPixels enters flush().
		releaseEnd()
		Sync()
	}

	// Queue a disposal plus a synchronous ReadPixels borrowing callerBuf.
	imgDispose.Dispose()

	var poolLenBeforeRead int
	if !failBeforeRead {
		// Seed a pooled queue so we can observe deterministically (via pool.m) when
		// ReadPixels has entered flush(), passed the initial asyncErr check, and popped
		// the replacement queue right before blocking on the render thread.
		theCommandQueueManager.pool.m.Lock()
		if len(theCommandQueueManager.pool.cache) == 0 {
			theCommandQueueManager.pool.cache = append(theCommandQueueManager.pool.cache, &commandQueue{})
		}
		poolLenBeforeRead = len(theCommandQueueManager.pool.cache)
		theCommandQueueManager.pool.m.Unlock()
	}

	callerBuf := make([]byte, 4*4*4)
	readDone := make(chan error, 1)
	var readJoined bool
	// Registered via defer (runs before newFaultHarness's t.Cleanup in LIFO order) so even on
	// timeout or early t.Fatal, the barrier is released and the spawned ReadPixels goroutine
	// always exits before global queue/thread state is restored.
	defer func() {
		releaseEnd()
		if !readJoined {
			<-readDone
		}
	}()
	go func() {
		readDone <- imgKeep.ReadPixels(drv, []graphicsdriver.PixelsArgs{
			{Pixels: callerBuf, Region: image.Rect(0, 0, 4, 4)},
		})
	}()

	if !failBeforeRead {
		// Timing B: wait deterministically until ReadPixels has detached the queue inside
		// flush() (past the entry drainAsyncErr check), then release the failing async End().
		deadline := time.Now().Add(2 * time.Second)
		for {
			theCommandQueueManager.pool.m.Lock()
			remaining := len(theCommandQueueManager.pool.cache)
			theCommandQueueManager.pool.m.Unlock()
			if remaining < poolLenBeforeRead || len(readDone) > 0 || time.Now().After(deadline) {
				break
			}
			runtime.Gosched()
		}
		runtime.Gosched()
		releaseEnd()
	}

	var readErr error
	select {
	case readErr = <-readDone:
		readJoined = true
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ReadPixels to return")
	}
	if !errors.Is(readErr, asyncErr) {
		t.Fatalf("ReadPixels err = %v, want wrapping %v", readErr, asyncErr)
	}

	// Immediately mutate callerBuf on the caller goroutine after ReadPixels returned.
	// If readPixelsCommand remained stranded in c.current, a subsequent flush would race here.
	for i := range callerBuf {
		callerBuf[i] = 0xfe
	}

	// Subsequent healthy flush must succeed without touching callerBuf and must have
	// preserved + executed imgDispose.Dispose().
	EnqueueCallback(func(bool) {})
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("follow-up healthy flush failed: %v", err)
	}
	if got := drv.liveImages.Load(); got != 1 {
		t.Errorf("liveImages after follow-up flush = %d, want 1 (imgDispose must not leak)", got)
	}
	if got := drv.readPixelsCalls.Load(); got != 0 {
		t.Errorf("readPixelsCalls = %d, want 0 (borrowed ReadPixels body must not run after prior async error)", got)
	}

	imgKeep.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("final cleanup flush: %v", err)
	}
}

// runMidBatchDisposePreservationScenario verifies §2.2(1) and §0.1:
// When a command fails mid-batch, the disposeImage / disposeShader commands queued after the
// failing command must not be dropped: the batch goes on past the failed command, so they run in
// the same batch (a batch that fails as a whole carries them forward instead).
func runMidBatchDisposePreservationScenario(t *testing.T) {
	t.Helper()
	h := newFaultHarness(t, false)
	drv := h.driver

	imgLive := NewImage(4, 4, nil, "live")
	shLive := NewShader(faultHarnessShaderIR(), "live-shader")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup flush: %v", err)
	}

	injectedErr := errors.New("injected mid-batch DrawTriangles error")
	var failOnce atomic.Bool
	failOnce.Store(true)
	drv.setHooks(faultHooks{
		DrawTriangles: func(graphicsdriver.Image, [graphics.ShaderSrcImageCount]graphicsdriver.Image, graphicsdriver.Shader, []graphicsdriver.DstRegion) error {
			if failOnce.Swap(false) {
				return injectedErr
			}
			return nil
		},
	})

	// Enqueue a failing draw followed by disposals in the same batch.
	imgLive.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{},
		makeSimpleQuadVertices(4, 4),
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		image.Rect(0, 0, 4, 4),
		[graphics.ShaderSrcImageCount]image.Rectangle{},
		shLive,
		nil,
	)
	imgLive.Dispose()
	shLive.Dispose()

	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); !errors.Is(err, injectedErr) {
		t.Fatalf("failing batch err = %v, want %v", err, injectedErr)
	}

	// Follow-up flush must execute the preserved pending disposals so live counts reach 0.
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("follow-up flush: %v", err)
	}
	if got := drv.liveImages.Load(); got != 0 {
		t.Errorf("liveImages after follow-up flush = %d, want 0 (unexecuted disposeImage leaked)", got)
	}
	if got := drv.liveShaders.Load(); got != 0 {
		t.Errorf("liveShaders after follow-up flush = %d, want 0 (unexecuted disposeShader leaked)", got)
	}
}

// runExternalBufferedWritePixelsOrderScenario verifies §2.2(2):
// Buffered WritePixels on dst must be flushed BEFORE RunExternal executes on dst so that
// stale CPU writes can never overwrite external rendering on a subsequent flush.
func runExternalBufferedWritePixelsOrderScenario(t *testing.T) {
	t.Helper()
	h := newFaultHarness(t, false)
	drv := h.driver

	dst := NewImage(4, 4, nil, "external-dst")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup flush: %v", err)
	}

	drv.clearEvents()
	region := image.Rect(0, 0, 4, 4)
	dst.WritePixels(drv, makeFilledManagedBytes(4*4*4, 0x11), region)

	externalBytes := bytes.Repeat([]byte{0x99}, 4*4*4)
	if err := RunExternal(drv, dst, func(g graphicsdriver.Graphics, dstImg graphicsdriver.Image) error {
		fi := dstImg.(*faultImage)
		drv.recordExternal(fi.id, "external-overwrite")
		return fi.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: externalBytes, Region: region}})
	}); err != nil {
		t.Fatalf("RunExternal: %v", err)
	}

	got := make([]byte, 4*4*4)
	if err := dst.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: got, Region: region}}); err != nil {
		t.Fatalf("ReadPixels: %v", err)
	}

	ops := drv.eventOps()
	wpIdx := slices.Index(ops, "WritePixels")
	extIdx := slices.Index(ops, "RunExternal")
	if wpIdx < 0 || extIdx < 0 || wpIdx >= extIdx {
		t.Fatalf("expected buffered WritePixels before RunExternal, got ops = %v", ops)
	}
	if !bytes.Equal(got, externalBytes) {
		t.Fatalf("dst pixels overwritten by stale buffered WritePixels: got %x, want %x", got[:8], externalBytes[:8])
	}
}

func TestCommandQueueAsyncErrTOCTOU_ReadPixels(t *testing.T) {
	t.Run("fail_before_read_enters_flush", func(t *testing.T) {
		runAsyncErrTOCTOUReadPixelsScenario(t, true)
	})
	t.Run("fail_while_read_in_flight", func(t *testing.T) {
		runAsyncErrTOCTOUReadPixelsScenario(t, false)
	})
}

func runAsyncErrTOCTOURunExternalScenario(t *testing.T, failBeforeCall bool) {
	t.Helper()
	h := newFaultHarness(t, true)
	drv := h.driver

	imgKeep := NewImage(4, 4, nil, "keep-ext")
	imgDispose := NewImage(4, 4, nil, "dispose-ext")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup flush: %v", err)
	}

	asyncErr := errors.New("injected async End failure for RunExternal")
	var failEnd atomic.Bool
	failEnd.Store(true)
	enterEndCh, releaseEnd := drv.armEndBarrier(true)
	defer releaseEnd()
	drv.setHooks(faultHooks{
		End: func(mode graphicsdriver.FlushMode) error {
			if mode == graphicsdriver.FlushModeEndFrame && failEnd.Swap(false) {
				return asyncErr
			}
			return nil
		},
	})

	EnqueueCallback(func(bool) {})
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("async FlushCommands: %v", err)
	}
	waitForSignal(t, enterEndCh, "async End() barrier")

	if failBeforeCall {
		releaseEnd()
		Sync()
	}

	imgDispose.Dispose()

	var poolLenBefore int
	if !failBeforeCall {
		theCommandQueueManager.pool.m.Lock()
		if len(theCommandQueueManager.pool.cache) == 0 {
			theCommandQueueManager.pool.cache = append(theCommandQueueManager.pool.cache, &commandQueue{})
		}
		poolLenBefore = len(theCommandQueueManager.pool.cache)
		theCommandQueueManager.pool.m.Unlock()
	}

	var callbackRan atomic.Bool
	callerState := 1
	extDone := make(chan error, 1)
	var extJoined bool
	defer func() {
		releaseEnd()
		if !extJoined {
			<-extDone
		}
	}()
	go func() {
		extDone <- RunExternal(drv, imgKeep, func(g graphicsdriver.Graphics, img graphicsdriver.Image) error {
			callbackRan.Store(true)
			callerState = 2
			return nil
		})
	}()

	if !failBeforeCall {
		deadline := time.Now().Add(2 * time.Second)
		for {
			theCommandQueueManager.pool.m.Lock()
			remaining := len(theCommandQueueManager.pool.cache)
			theCommandQueueManager.pool.m.Unlock()
			if remaining < poolLenBefore || len(extDone) > 0 || time.Now().After(deadline) {
				break
			}
			runtime.Gosched()
		}
		runtime.Gosched()
		releaseEnd()
	}

	var extErr error
	select {
	case extErr = <-extDone:
		extJoined = true
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunExternal to return")
	}
	if !errors.Is(extErr, asyncErr) {
		t.Fatalf("RunExternal err = %v, want wrapping %v", extErr, asyncErr)
	}

	// Mutate callerState immediately after RunExternal returns; a stranded external callback would race here.
	callerState = 3
	_ = callerState

	EnqueueCallback(func(bool) {})
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("follow-up flush: %v", err)
	}
	if callbackRan.Load() {
		t.Errorf("RunExternal callback ran after prior async error")
	}
	if got := drv.liveImages.Load(); got != 1 {
		t.Errorf("liveImages after follow-up flush = %d, want 1", got)
	}

	imgKeep.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("final cleanup flush: %v", err)
	}
}

func TestCommandQueueAsyncErrTOCTOU_RunExternal(t *testing.T) {
	t.Run("fail_before_run_external", func(t *testing.T) {
		runAsyncErrTOCTOURunExternalScenario(t, true)
	})
	t.Run("fail_while_run_external_in_flight", func(t *testing.T) {
		runAsyncErrTOCTOURunExternalScenario(t, false)
	})
}

func TestCommandQueueMidBatchErrorPreservesDisposals(t *testing.T) {
	runMidBatchDisposePreservationScenario(t)
}

func TestCommandQueueRunExternalOrderAfterBufferedWritePixels(t *testing.T) {
	runExternalBufferedWritePixelsOrderScenario(t)
}

func TestProxyFailedAndDisposedStatesNoPanic(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver

	// 1. Failing NewImage and NewShader transition proxies to proxyFailed.
	imgErr := errors.New("oom creating image")
	shErr := errors.New("shader compile failed")
	drv.setHooks(faultHooks{
		NewImage:  func(int, int, graphicsdriver.PixelFormat) error { return imgErr },
		NewShader: func(*graphicsdriver.ShaderDescriptor) error { return shErr },
	})

	failedImg := NewImage(4, 4, nil, "failed-img")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, imgErr) {
		t.Fatalf("NewImage flush err = %v, want %v", err, imgErr)
	}
	if failedImg.state != proxyFailed {
		t.Fatalf("failedImg.state = %v, want proxyFailed", failedImg.state)
	}

	failedSh := NewShader(faultHarnessShaderIR(), "failed-sh")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, shErr) {
		t.Fatalf("NewShader flush err = %v, want %v", err, shErr)
	}
	if failedSh.state != proxyFailed {
		t.Fatalf("failedSh.state = %v, want proxyFailed", failedSh.state)
	}

	// 2. Unexecuted NewImage/NewShader in a Begin-failed batch also transition to proxyFailed.
	beginErr := errors.New("begin failed")
	drv.setHooks(faultHooks{Begin: func() error { return beginErr }})
	unexecImg := NewImage(4, 4, nil, "unexec-img")
	unexecSh := NewShader(faultHarnessShaderIR(), "unexec-sh")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, beginErr) {
		t.Fatalf("Begin fail err = %v, want %v", err, beginErr)
	}
	if unexecImg.state != proxyFailed {
		t.Errorf("unexecImg.state = %v, want proxyFailed", unexecImg.state)
	}
	if unexecSh.state != proxyFailed {
		t.Errorf("unexecSh.state = %v, want proxyFailed", unexecSh.state)
	}

	// Clear hooks and create healthy peers for mixed-operand checks.
	drv.setHooks(faultHooks{})
	liveImg := NewDepthImage(4, 4, graphicsdriver.PixelFormatRGBA8, "live-img")
	liveSh := NewShader(faultHarnessShaderIR(), "live-sh")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("healthy create flush: %v", err)
	}

	// 3. Disposing failed proxies must be an idempotent no-op without panicking.
	failedImg.Dispose()
	failedSh.Dispose()
	unexecImg.Dispose()
	unexecSh.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("disposing failed proxies returned error: %v", err)
	}
	if drv.disposedImages.Load() != 0 || drv.disposedShaders.Load() != 0 {
		t.Errorf("disposed failed proxies unexpectedly invoked driver Dispose: images=%d shaders=%d",
			drv.disposedImages.Load(), drv.disposedShaders.Load())
	}

	// 4. WritePixels / ReadPixels / DrawTriangles / ClearDepth / RunExternal on non-live proxies
	// must return ErrInvalidProxyState rather than panicking.
	mb, mbPtr := makeTrackedManagedBytes(4*4*4, 0x77)
	failedImg.WritePixels(drv, mb, image.Rect(0, 0, 4, 4))
	failedImg.flushBufferedWritePixels()
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Errorf("WritePixels on failed image err = %v, want ErrInvalidProxyState", err)
	}
	if !isReturnedToBytesPool(4*4*4, mbPtr) {
		t.Errorf("ManagedBytes on failed WritePixels was not released")
	}

	if err := failedImg.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}}); !errors.Is(err, ErrInvalidProxyState) {
		t.Errorf("ReadPixels on failed image err = %v, want ErrInvalidProxyState", err)
	}

	var extCalled bool
	if err := RunExternal(drv, failedImg, func(graphicsdriver.Graphics, graphicsdriver.Image) error {
		extCalled = true
		return nil
	}); !errors.Is(err, ErrInvalidProxyState) {
		t.Errorf("RunExternal on failed image err = %v, want ErrInvalidProxyState", err)
	}
	if extCalled {
		t.Errorf("RunExternal callback ran on failed image")
	}

	failedImg.DrawTriangles([graphics.ShaderSrcImageCount]*Image{}, makeSimpleQuadVertices(4, 4), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, 4, 4), [graphics.ShaderSrcImageCount]image.Rectangle{}, liveSh, nil)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Errorf("DrawTriangles(failed dst) err = %v, want ErrInvalidProxyState", err)
	}

	liveImg.DrawTriangles([graphics.ShaderSrcImageCount]*Image{failedImg}, makeSimpleQuadVertices(4, 4), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, 4, 4), [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 4, 4)}, liveSh, nil)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Errorf("DrawTriangles(failed src) err = %v, want ErrInvalidProxyState", err)
	}

	liveImg.DrawTriangles([graphics.ShaderSrcImageCount]*Image{}, makeSimpleQuadVertices(4, 4), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, 4, 4), [graphics.ShaderSrcImageCount]image.Rectangle{}, failedSh, nil)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Errorf("DrawTriangles(failed shader) err = %v, want ErrInvalidProxyState", err)
	}

	// Dispose liveImg & liveSh twice: first disposes once, second is idempotent no-op, ClearDepth after dispose errors cleanly.
	liveImg.Dispose()
	liveImg.Dispose()
	liveSh.Dispose()
	liveSh.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("double dispose flush: %v", err)
	}
	if drv.disposedImages.Load() != 1 || drv.disposedShaders.Load() != 1 {
		t.Errorf("double dispose called driver Dispose wrong number of times: images=%d shaders=%d, want 1, 1",
			drv.disposedImages.Load(), drv.disposedShaders.Load())
	}

	liveImg.ClearDepth(1.0, image.Rect(0, 0, 4, 4))
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Errorf("ClearDepth on disposed image err = %v, want ErrInvalidProxyState", err)
	}
}

func TestBeginFailurePreservesPendingDisposalsAndReleasesManagedBytes(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver

	img := NewImage(4, 4, nil, "pending-img")
	sh := NewShader(faultHarnessShaderIR(), "pending-sh")
	surf, err := drv.NewSurface(graphicsdriver.SurfaceDescriptor{})
	if err != nil {
		t.Fatal(err)
	}
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup flush: %v", err)
	}

	// 1. (*Image).Dispose releases bufferedWritePixelsArgs ManagedBytes.
	bufferedMB, bufferedPtr := makeTrackedManagedBytes(4*4*4, 0x33)
	img.WritePixels(drv, bufferedMB, image.Rect(0, 0, 4, 4))

	// 2. Unexecuted writePixelsCommand releases untaken ManagedBytes on Begin failure,
	// while disposeImage / disposeShader / disposeSurface are preserved across consecutive failures.
	unexecMB, unexecPtr := makeTrackedManagedBytes(4*4*4, 0x44)
	img2 := NewImage(4, 4, nil, "img2")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup img2: %v", err)
	}
	img2.WritePixels(drv, unexecMB, image.Rect(0, 0, 4, 4))
	img2.flushBufferedWritePixels()

	img.Dispose()
	if !isReturnedToBytesPool(4*4*4, bufferedPtr) {
		t.Errorf("buffered ManagedBytes not released by (*Image).Dispose()")
	}
	sh.Dispose()
	DisposeSurface(surf)

	beginErr := errors.New("transient begin error")
	drv.setHooks(faultHooks{Begin: func() error { return beginErr }})
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); !errors.Is(err, beginErr) {
		t.Fatalf("first Begin fail err = %v, want %v", err, beginErr)
	}
	if !isReturnedToBytesPool(4*4*4, unexecPtr) {
		t.Errorf("unexecuted writePixelsCommand ManagedBytes not released on Begin failure")
	}

	// Second Begin failure must keep previously carried-over disposals intact plus new img2 disposal.
	img2.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); !errors.Is(err, beginErr) {
		t.Fatalf("second Begin fail err = %v, want %v", err, beginErr)
	}

	// Recovery flush executes all preserved disposals.
	drv.setHooks(faultHooks{})
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("recovery flush: %v", err)
	}
	if got := drv.liveImages.Load(); got != 0 {
		t.Errorf("liveImages after recovery = %d, want 0", got)
	}
	if got := drv.liveShaders.Load(); got != 0 {
		t.Errorf("liveShaders after recovery = %d, want 0", got)
	}
	if !surf.(*faultSurface).disposed.Load() {
		t.Errorf("surface was not disposed after recovery flush")
	}
}

func TestUniformBufferBytesConcurrency(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver

	dst := NewImage(16, 16, nil, "uniform-race-dst")
	sh := NewShader(faultHarnessShaderIR(), "uniform-race-sh")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup flush: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if n := UniformBufferBytes(); n < 0 {
					t.Errorf("UniformBufferBytes() = %d, want >= 0", n)
					return
				}
			}
		}()
	}

	vs := makeSimpleQuadVertices(16, 16)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, 16, 16)
	var u [16]uint32
	for frame := range 40 {
		for draw := range 32 {
			u[0] = uint32(frame*32 + draw)
			dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, u[:])
		}
		mode := graphicsdriver.FlushModeEndFrame
		if frame%10 == 9 {
			mode = graphicsdriver.FlushModePresent
		}
		if err := FlushCommands(drv, mode); err != nil {
			t.Fatalf("frame %d flush: %v", frame, err)
		}
		recent.Advance()
	}

	Sync()
	FinalizeIdleUniforms()
	if err := Trim(drv); err != nil {
		t.Fatalf("Trim: %v", err)
	}

	stop.Store(true)
	wg.Wait()

	dst.Dispose()
	sh.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("cleanup flush: %v", err)
	}
}

type stubDriverWithResetAndForced struct {
	faultDriver
}

func (*stubDriverWithResetAndForced) Reset() error             { return nil }
func (*stubDriverWithResetAndForced) FinishForcedFrame() error { return nil }

func TestStoppedRenderThreadPropagatesError(t *testing.T) {
	// Isolate global thread/queue state, then explicitly stop the render OSThread.
	_ = newFaultHarness(t, false)
	drv := &stubDriverWithResetAndForced{}

	osTh := thread.NewOSThread()
	theRenderThread = osTh
	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = osTh.LoopAndStop(ctx)
	}()

	// Warm up an image while the thread is still alive.
	img := NewImage(4, 4, nil, "pre-stop")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("pre-stop flush: %v", err)
	}

	// Stop the render thread.
	cancel()
	<-loopDone

	if err := InitializeGraphicsDriverState(drv); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("InitializeGraphicsDriverState after stop = %v, want ErrThreadStopped", err)
	}
	if err := ResetGraphicsDriverState(drv); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("ResetGraphicsDriverState after stop = %v, want ErrThreadStopped", err)
	}
	if err := FinishForcedFrame(drv); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("FinishForcedFrame after stop = %v, want ErrThreadStopped", err)
	}
	if err := PrepareCloseDriver(drv); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("PrepareCloseDriver after stop = %v, want ErrThreadStopped", err)
	}
	if _, err := Capabilities(drv); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("Capabilities after stop = %v, want ErrThreadStopped", err)
	}
	if err := Trim(drv); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("Trim after stop = %v, want ErrThreadStopped", err)
	}

	// Queued commands submitted after stop must return ErrThreadStopped and release ManagedBytes / callbacks.
	unsubmittedImg := NewImage(4, 4, nil, "post-stop")
	mb, mbPtr := makeTrackedManagedBytes(4*4*4, 0x22)
	img.WritePixels(drv, mb, image.Rect(0, 0, 4, 4))
	img.flushBufferedWritePixels()
	var cbRan atomic.Bool
	var cbAborted atomic.Bool
	EnqueueCallback(func(aborted bool) {
		cbRan.Store(true)
		cbAborted.Store(aborted)
	})

	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("FlushCommands after stop = %v, want ErrThreadStopped", err)
	}
	if unsubmittedImg.state != proxyFailed {
		t.Errorf("unsubmittedImg.state after stop = %v, want proxyFailed", unsubmittedImg.state)
	}
	if !isReturnedToBytesPool(4*4*4, mbPtr) {
		t.Errorf("ManagedBytes not released on ErrThreadStopped flush")
	}
	if !cbRan.Load() || !cbAborted.Load() {
		t.Errorf("callbackCommand on ErrThreadStopped flush: ran=%v aborted=%v, want true, true", cbRan.Load(), cbAborted.Load())
	}

	if err := img.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}}); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("ReadPixels after stop = %v, want ErrThreadStopped", err)
	}

	var extRan bool
	if err := RunExternal(drv, img, func(graphicsdriver.Graphics, graphicsdriver.Image) error {
		extRan = true
		return nil
	}); !errors.Is(err, thread.ErrThreadStopped) {
		t.Errorf("RunExternal after stop = %v, want ErrThreadStopped", err)
	}
	if extRan {
		t.Errorf("RunExternal callback ran on stopped render thread")
	}
}

type fakeDeviceLostErr struct{ msg string }

func (e fakeDeviceLostErr) Error() string      { return e.msg }
func (e fakeDeviceLostErr) IsDeviceLost() bool { return true }

// TestTerminalErrPermanentLatch verifies M1:
//  1. When async Flush 1 fails with a terminal device-lost error, an already-queued async Flush 2
//     does NOT call driver.Begin(), discards pendingDisposals, aborts its callbacks, and settles
//     its unexecuted commands.
//  2. All subsequent sync and async flushes (plus ReadPixels and RunExternal) immediately return
//     the latched terminal error without ever touching the dead driver again.
func TestTerminalErrPermanentLatch(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver

	imgLive := NewImage(4, 4, nil, "live")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("warmup flush: %v", err)
	}

	// Arm End barrier on async Flush 1 and return a terminal device-lost error from End().
	lostErr := fakeDeviceLostErr{msg: "gpu device lost"}
	enterEndCh, releaseEnd := drv.armEndBarrier(true)
	defer releaseEnd()
	drv.setHooks(faultHooks{
		End: func(mode graphicsdriver.FlushMode) error {
			return lostErr
		},
	})
	beginBefore := drv.beginCalls.Load()

	var cb1Aborted atomic.Bool
	EnqueueCallback(func(aborted bool) { cb1Aborted.Store(aborted) })
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("async Flush 1 immediate err = %v, want nil", err)
	}
	waitForSignal(t, enterEndCh, "async Flush 1 End() barrier")

	// Submit async Flush 2 while Flush 1 is still inside End() (before terminalErr is latched).
	// Flush 2 blocks in CallAsync until Flush 1 finishes, then runs on the render thread.
	var cb2Ran, cb2Aborted atomic.Bool
	mb2, mb2Ptr := makeTrackedManagedBytes(4*4*4, 0x33)
	imgLive.WritePixels(drv, mb2, image.Rect(0, 0, 4, 4))
	imgLive.flushBufferedWritePixels()
	EnqueueCallback(func(aborted bool) {
		cb2Ran.Store(true)
		cb2Aborted.Store(aborted)
	})

	flush2Done := make(chan error, 1)
	go func() {
		flush2Done <- FlushCommands(drv, graphicsdriver.FlushModeEndFrame)
	}()

	// Give Flush 2 time to enter CallAsync, then release Flush 1's failing End().
	time.Sleep(10 * time.Millisecond)
	releaseEnd()

	if err := <-flush2Done; err != nil && !errors.Is(err, lostErr) {
		t.Fatalf("async Flush 2 unexpected err = %v", err)
	}
	Sync()

	if got := drv.beginCalls.Load() - beginBefore; got != 1 {
		t.Fatalf("driver.Begin() calls across Flush 1 + queued Flush 2 = %d, want 1 (Flush 2 must not invoke dead driver)", got)
	}
	if !cb1Aborted.Load() {
		t.Errorf("Flush 1 callback reported aborted=false even though End() failed with terminal error")
	}
	if !cb2Ran.Load() || !cb2Aborted.Load() {
		t.Errorf("Flush 2 callback: ran=%v aborted=%v, want true, true", cb2Ran.Load(), cb2Aborted.Load())
	}
	if !isReturnedToBytesPool(4*4*4, mb2Ptr) {
		t.Errorf("Flush 2 ManagedBytes were not released")
	}

	// All subsequent sync and async flushes, ReadPixels, and RunExternal must immediately return
	// lostErr without ever invoking driver.Begin() again.
	beginAfterLatch := drv.beginCalls.Load()
	for _, mode := range []graphicsdriver.FlushMode{
		graphicsdriver.FlushModeEndFrame,
		graphicsdriver.FlushModeIntermediate,
		graphicsdriver.FlushModePresent,
	} {
		var cbRan, cbAborted atomic.Bool
		postImg := NewImage(2, 2, nil, "post-terminal")
		EnqueueCallback(func(aborted bool) {
			cbRan.Store(true)
			cbAborted.Store(aborted)
		})
		err := FlushCommands(drv, mode)
		if !errors.Is(err, lostErr) {
			t.Fatalf("post-latch FlushCommands(%v) err = %v, want %v", mode, err, lostErr)
		}
		if postImg.state != proxyFailed {
			t.Errorf("post-latch image state = %v, want proxyFailed", postImg.state)
		}
		if !cbRan.Load() || !cbAborted.Load() {
			t.Errorf("post-latch callback(%v): ran=%v aborted=%v, want true, true", mode, cbRan.Load(), cbAborted.Load())
		}
	}
	if err := imgLive.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}}); !errors.Is(err, lostErr) {
		t.Fatalf("post-latch ReadPixels err = %v, want %v", err, lostErr)
	}
	if err := RunExternal(drv, imgLive, func(graphicsdriver.Graphics, graphicsdriver.Image) error {
		t.Errorf("RunExternal body ran after terminal error latch")
		return nil
	}); !errors.Is(err, lostErr) {
		t.Fatalf("post-latch RunExternal err = %v, want %v", err, lostErr)
	}
	if got := drv.beginCalls.Load(); got != beginAfterLatch {
		t.Fatalf("driver.Begin() called %d times after terminal latch, want 0", got-beginAfterLatch)
	}
	if got := theCommandQueueManager.pendingDisposalCount.Load(); got != 0 {
		t.Fatalf("pendingDisposalCount after terminal latch = %d, want 0", got)
	}
}

// TestErrThreadStoppedClearsPendingDisposals verifies m1: when ErrThreadStopped occurs in
// flushQueued, any pendingDisposals carried over from earlier transient failures are cleared
// so driver object references do not remain retained.
func TestErrThreadStoppedClearsPendingDisposals(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver

	osTh := thread.NewOSThread()
	theRenderThread = osTh
	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = osTh.LoopAndStop(ctx)
	}()
	defer func() {
		cancel()
		<-loopDone
	}()

	img := NewImage(4, 4, nil, "pending-disposal")
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("initial flush: %v", err)
	}

	// Cause a transient Begin failure so img.Dispose() is stored in pendingDisposals.
	drv.setHooks(faultHooks{
		Begin: func() error { return errors.New("transient begin error") },
	})
	img.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err == nil {
		t.Fatalf("expected transient Begin error")
	}
	if got := len(theCommandQueueManager.pendingDisposals); got != 1 {
		t.Fatalf("len(pendingDisposals) = %d, want 1", got)
	}

	// Stop the render thread and attempt another flush.
	cancel()
	<-loopDone

	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); !errors.Is(err, thread.ErrThreadStopped) {
		t.Fatalf("FlushCommands after stop = %v, want ErrThreadStopped", err)
	}
	if got := len(theCommandQueueManager.pendingDisposals); got != 0 {
		t.Fatalf("len(pendingDisposals) after ErrThreadStopped = %d, want 0", got)
	}
	if got := theCommandQueueManager.pendingDisposalCount.Load(); got != 0 {
		t.Fatalf("pendingDisposalCount after ErrThreadStopped = %d, want 0", got)
	}
}

// TestTrimReclaimsCommandPoolsAndPropagatesDriverError verifies §3 and BC-3:
//   - Trim(drv) reclaims drawTrianglesCommandPool, writePixelsCommandPool, and q.commands backing
//     capacity across current and pooled queues.
//   - Trim(drv) executes drv.Trim() on the render thread and propagates recoverable errors.
//   - A terminal device-lost error from drv.Trim() latches terminalErr so subsequent Trim calls do
//     not touch the dead driver again while still returning the latched terminal error.
func TestTrimReclaimsCommandPoolsAndPropagatesDriverError(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver

	dst := NewImage(32, 32, nil, "trim-dst")
	sh := NewShader(faultHarnessShaderIR(), "trim-sh")
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("setup flush: %v", err)
	}

	// Build a burst of non-merging drawTrianglesCommands and writePixelsCommands so q.commands,
	// drawTrianglesCommandPool, and writePixelsCommandPool all retain significant capacity.
	vs := make([]float32, 4*graphics.VertexFloatCount)
	is := []uint32{0, 1, 2, 1, 2, 3}
	dr := image.Rect(0, 0, 8, 8)
	for i := range 64 {
		blend := graphicsdriver.BlendSourceOver
		if i%2 == 1 {
			blend = graphicsdriver.BlendCopy
		}
		dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{}, vs, is, blend, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		mb := makeFilledManagedBytes(4*2*2, byte(i))
		dst.WritePixels(drv, mb, image.Rect(0, 0, 2, 2))
		dst.flushBufferedWritePixels()
	}
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("burst flush: %v", err)
	}
	Sync()

	cmdCapBefore, drawPoolBefore, writePoolBefore := QueuePoolStatsForTesting()
	if cmdCapBefore == 0 || drawPoolBefore == 0 || writePoolBefore == 0 {
		t.Fatalf("expected non-zero pre-Trim stats, got commandsCap=%d drawPool=%d writePool=%d",
			cmdCapBefore, drawPoolBefore, writePoolBefore)
	}

	// 1. Recoverable error from drv.Trim() is propagated while CPU command pools are still trimmed.
	recErr := errors.New("recoverable trim failure")
	drv.setHooks(faultHooks{
		Trim: func() error { return recErr },
	})
	if err := Trim(drv); !errors.Is(err, recErr) {
		t.Fatalf("Trim(drv) with recoverable error = %v, want %v", err, recErr)
	}
	if got := drv.trimCalls.Load(); got != 1 {
		t.Fatalf("drv.Trim calls = %d, want 1", got)
	}

	cmdCapAfter, drawPoolAfter, writePoolAfter := QueuePoolStatsForTesting()
	if cmdCapAfter != 0 || drawPoolAfter != 0 || writePoolAfter != 0 {
		t.Fatalf("after Trim: commandsCap=%d drawPool=%d writePool=%d, want 0/0/0",
			cmdCapAfter, drawPoolAfter, writePoolAfter)
	}

	// 2. Clear hook and verify a clean Trim succeeds.
	drv.setHooks(faultHooks{})
	if err := Trim(drv); err != nil {
		t.Fatalf("clean Trim(drv) = %v, want nil", err)
	}
	if got := drv.trimCalls.Load(); got != 2 {
		t.Fatalf("drv.Trim calls = %d, want 2", got)
	}

	// 3. Terminal device-lost error from drv.Trim() latches terminalErr and prevents further driver calls.
	lostErr := fakeDeviceLostErr{msg: "trim device lost"}
	drv.setHooks(faultHooks{
		Trim: func() error { return lostErr },
	})
	if err := Trim(drv); !errors.Is(err, lostErr) {
		t.Fatalf("terminal Trim(drv) = %v, want %v", err, lostErr)
	}
	if got := drv.trimCalls.Load(); got != 3 {
		t.Fatalf("drv.Trim calls = %d, want 3", got)
	}
	if err := Trim(drv); !errors.Is(err, lostErr) {
		t.Fatalf("post-terminal Trim(drv) = %v, want %v", err, lostErr)
	}
	if got := drv.trimCalls.Load(); got != 3 {
		t.Fatalf("drv.Trim called after terminal latch: got %d, want 3", got)
	}
}

// TestPrepareCloseDriverThenCloseOnCallerPropagatesError verifies BC-3 shutdown ordering and
// error propagation under the two-phase contract: PrepareCloseDriver never closes the driver,
// and Close, called on the caller's thread afterwards, runs exactly once and reports its error.
func TestPrepareCloseDriverThenCloseOnCallerPropagatesError(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver

	var closeErr = errors.New("close leak detected")
	drv.setHooks(faultHooks{
		Close: func() error { return closeErr },
	})
	if err := PrepareCloseDriver(drv); err != nil {
		t.Fatalf("PrepareCloseDriver(drv) = %v, want nil", err)
	}
	if got := drv.closeCalls.Load(); got != 0 {
		t.Fatalf("drv.Close calls after PrepareCloseDriver = %d, want 0", got)
	}
	if err := drv.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("drv.Close() = %v, want %v", err, closeErr)
	}
	if got := drv.closeCalls.Load(); got != 1 {
		t.Fatalf("drv.Close calls = %d, want 1", got)
	}
}

// TestEndFailureDemotesUncommittedImagesAndAbortsCallbacks verifies Neon CRITICAL-1 / Astra M4:
//   - Callbacks run with aborted=false ONLY after End(mode) succeeds without error.
//   - When End(mode) fails with a recoverable error, collected callbacks receive aborted=true.
//   - Any newImageCommand executed in the failing batch whose driver image reports
//     UncommittedImage.CreateFailed() == true is demoted to proxyFailed (image == nil), while
//     images committed earlier (CreateFailed() == false, e.g. via an earlier FlushIntermediate)
//     remain proxyLive.
func TestEndFailureDemotesUncommittedImagesAndAbortsCallbacks(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver

	// First create and commit imgCommitted in a successful FlushIntermediate.
	imgCommitted := NewImage(8, 8, nil, "committed")
	var cb0Ran, cb0Aborted atomic.Bool
	EnqueueCallback(func(aborted bool) {
		cb0Ran.Store(true)
		cb0Aborted.Store(aborted)
	})
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("initial FlushIntermediate: %v", err)
	}
	if !cb0Ran.Load() || cb0Aborted.Load() {
		t.Fatalf("successful flush callback: ran=%v aborted=%v, want true, false", cb0Ran.Load(), cb0Aborted.Load())
	}
	if imgCommitted.state != proxyLive || imgCommitted.image == nil {
		t.Fatalf("imgCommitted state=%v image=%v, want proxyLive non-nil", imgCommitted.state, imgCommitted.image)
	}

	// Next batch creates two images: imgEarly (simulating an image committed mid-batch by an
	// internal FlushIntermediate -> CreateFailed()==false) and imgDeferred (rolled back by End()
	// -> CreateFailed()==true). End() fails with a recoverable error.
	imgEarly := NewImage(8, 8, nil, "early-committed")
	imgDeferred := NewImage(8, 8, nil, "deferred-rolled-back")
	var cb1Ran, cb1Aborted atomic.Bool
	EnqueueCallback(func(aborted bool) {
		cb1Ran.Store(true)
		cb1Aborted.Store(aborted)
	})

	endErr := errors.New("recoverable End batch rollback")
	drv.setHooks(faultHooks{
		End: func(mode graphicsdriver.FlushMode) error {
			// Simulate zigdriver marking only the uncommitted batch's image as createFailed.
			if fi, ok := imgDeferred.image.(*faultImage); ok && fi != nil {
				fi.createFailed.Store(true)
				// Also simulate rollback of native resource count.
				drv.liveImages.Add(-1)
			}
			return endErr
		},
	})

	err := FlushCommands(drv, graphicsdriver.FlushModePresent)
	if !errors.Is(err, endErr) {
		t.Fatalf("FlushCommands with failing End() = %v, want %v", err, endErr)
	}
	if !cb1Ran.Load() || !cb1Aborted.Load() {
		t.Fatalf("callback on failing End(): ran=%v aborted=%v, want true, true", cb1Ran.Load(), cb1Aborted.Load())
	}
	if imgDeferred.state != proxyFailed || imgDeferred.image != nil {
		t.Fatalf("uncommitted rolled-back image: state=%v image=%v, want proxyFailed nil", imgDeferred.state, imgDeferred.image)
	}
	if imgEarly.state != proxyLive || imgEarly.image == nil {
		t.Fatalf("mid-batch committed image: state=%v image=%v, want proxyLive non-nil", imgEarly.state, imgEarly.image)
	}
	if imgCommitted.state != proxyLive || imgCommitted.image == nil {
		t.Fatalf("earlier committed image: state=%v image=%v, want proxyLive non-nil", imgCommitted.state, imgCommitted.image)
	}

	// A command's own recoverable error does not fail the batch (§0.1): the batch is still
	// submitted, so its callbacks commit, and only the failed write's destination is affected.
	// As a write defines its region's content, its live destination is invalidated.
	drv.setHooks(faultHooks{})
	var cb2Ran, cb2Aborted atomic.Bool
	EnqueueCallback(func(aborted bool) {
		cb2Ran.Store(true)
		cb2Aborted.Store(aborted)
	})
	loopErr := errors.New("recoverable WritePixels error")
	drv.setHooks(faultHooks{
		WritePixels: func(img *faultImage, args []graphicsdriver.PixelsArgs) error {
			return loopErr
		},
	})
	mb := makeFilledManagedBytes(4*2*2, 0xaa)
	imgCommitted.WritePixels(drv, mb, image.Rect(0, 0, 2, 2))
	imgCommitted.flushBufferedWritePixels()
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); !errors.Is(err, loopErr) {
		t.Fatalf("FlushCommands with loop error = %v, want %v", err, loopErr)
	}
	if !cb2Ran.Load() || cb2Aborted.Load() {
		t.Fatalf("callback in a batch with a failed command: ran=%v aborted=%v, want true, false", cb2Ran.Load(), cb2Aborted.Load())
	}
	if !imgCommitted.IsInvalidated() || imgCommitted.image != nil {
		t.Fatalf("image whose write failed: invalidated=%v image=%v, want true nil", imgCommitted.IsInvalidated(), imgCommitted.image)
	}

	// Clean up live images.
	drv.setHooks(faultHooks{})
	imgCommitted.Dispose() // no-op on proxyFailed; its driver image was released when invalidated
	imgEarly.Dispose()
	imgDeferred.Dispose() // no-op on proxyFailed
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("cleanup flush: %v", err)
	}
	if got := drv.liveImages.Load(); got != 0 {
		t.Fatalf("liveImages after cleanup = %d, want 0", got)
	}
}

type contextCloserWrapper struct {
	*faultDriver
	closeContextFn func() error
}

func (w *contextCloserWrapper) CloseContext() error {
	if w.closeContextFn != nil {
		return w.closeContextFn()
	}
	return nil
}

// TestPrepareCloseDriverSeparatesContextAndMainThreadClose verifies Astra M11:
//   - PrepareCloseDriver invokes ContextCloser.CloseContext() on the render thread without
//     calling driver.Close().
//   - Errors from CloseContext() are propagated to the caller.
//   - Drivers that do not implement ContextCloser still synchronize on the render thread and
//     leave Close() to run on the caller (main) thread after the render thread exits.
func TestPrepareCloseDriverSeparatesContextAndMainThreadClose(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver

	// 1. Non-ContextCloser driver: PrepareCloseDriver does not call Close().
	if err := PrepareCloseDriver(drv); err != nil {
		t.Fatalf("PrepareCloseDriver(non-ContextCloser) = %v, want nil", err)
	}
	if got := drv.closeCalls.Load(); got != 0 {
		t.Fatalf("drv.Close called during PrepareCloseDriver: got %d, want 0", got)
	}

	// 2. ContextCloser driver: CloseContext runs on the render thread (different goroutine
	// from the caller) and its error is propagated without calling Close().
	var ctxClosed atomic.Bool
	ctxErr := errors.New("gl context close failure")
	wrapped := &contextCloserWrapper{
		faultDriver: drv,
		closeContextFn: func() error {
			ctxClosed.Store(true)
			return ctxErr
		},
	}
	if err := PrepareCloseDriver(wrapped); !errors.Is(err, ctxErr) {
		t.Fatalf("PrepareCloseDriver(ContextCloser) = %v, want %v", err, ctxErr)
	}
	if !ctxClosed.Load() {
		t.Fatalf("CloseContext was not called")
	}
	if got := drv.closeCalls.Load(); got != 0 {
		t.Fatalf("drv.Close called during PrepareCloseDriver(ContextCloser): got %d, want 0", got)
	}

	if err := PrepareCloseDriver(nil); err != nil {
		t.Fatalf("PrepareCloseDriver(nil) = %v, want nil", err)
	}
}

// A frame that draws nothing leaves its writes buffered, except those of an image that failed to
// be made, which are given back at once: nothing can see them, and they would wait for good.
func TestIdleFrameDropsBufferedWritesOfFailedImage(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver

	imgErr := errors.New("oom creating image")
	drv.setHooks(faultHooks{NewImage: func(int, int, graphicsdriver.PixelFormat) error { return imgErr }})
	failedImg := NewImage(4, 4, nil, "failed-img")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, imgErr) {
		t.Fatalf("NewImage flush err = %v, want %v", err, imgErr)
	}

	written := 0
	drv.setHooks(faultHooks{WritePixels: func(*faultImage, []graphicsdriver.PixelsArgs) error {
		written++
		return nil
	}})
	liveImg := NewImage(4, 4, nil, "live-img")
	failedMB, failedPtr := makeTrackedManagedBytes(4*4*4, 0x11)
	liveMB, livePtr := makeTrackedManagedBytes(4*4*4, 0x22)
	failedImg.WritePixels(drv, failedMB, image.Rect(0, 0, 4, 4))
	liveImg.WritePixels(drv, liveMB, image.Rect(0, 0, 4, 4))
	if err := FlushCommands(drv, graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("frame with a write buffered in a failed image: %v", err)
	}
	if !isReturnedToBytesPool(4*4*4, failedPtr) {
		t.Errorf("the failed image's pixels were not given back")
	}
	if isReturnedToBytesPool(4*4*4, livePtr) || len(liveImg.bufferedWritePixelsArgs) != 1 || written != 0 {
		t.Errorf("the live image's write did not wait: buffered=%d, %d writes run", len(liveImg.bufferedWritePixelsArgs), written)
	}
	if got, want := theCommandQueueManager.pendingUploadBytes, 4*4*4; got != want {
		t.Errorf("pending upload bytes after the frame: got %d, want %d", got, want)
	}
	if got := len(theCommandQueueManager.bufferedImages); got != 1 {
		t.Errorf("images with buffered writes: got %d, want 1", got)
	}
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	if !isReturnedToBytesPool(4*4*4, livePtr) || written != 1 {
		t.Errorf("after a flush between frames: live pixels returned=%t, %d writes run, want true and 1", isReturnedToBytesPool(4*4*4, livePtr), written)
	}
}

// A flush enqueues the writes buffered in images not drawn yet, except for an image that failed to
// be made: its writes are given back rather than failing the flush, as nothing can see them.
func TestFlushDropsBufferedWritesOfFailedImage(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver

	imgErr := errors.New("oom creating image")
	drv.setHooks(faultHooks{NewImage: func(int, int, graphicsdriver.PixelFormat) error { return imgErr }})
	failedImg := NewImage(4, 4, nil, "failed-img")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, imgErr) {
		t.Fatalf("NewImage flush err = %v, want %v", err, imgErr)
	}

	var written []*faultImage
	drv.setHooks(faultHooks{WritePixels: func(img *faultImage, _ []graphicsdriver.PixelsArgs) error {
		written = append(written, img)
		return nil
	}})
	liveImg := NewImage(4, 4, nil, "live-img")
	failedMB, failedPtr := makeTrackedManagedBytes(4*4*4, 0x11)
	liveMB, livePtr := makeTrackedManagedBytes(4*4*4, 0x22)
	failedImg.WritePixels(drv, failedMB, image.Rect(0, 0, 4, 4))
	liveImg.WritePixels(drv, liveMB, image.Rect(0, 0, 4, 4))
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("flush with a write buffered in a failed image: %v", err)
	}
	if !isReturnedToBytesPool(4*4*4, failedPtr) || !isReturnedToBytesPool(4*4*4, livePtr) {
		t.Errorf("pixels not given back: failed returned=%t, live returned=%t", isReturnedToBytesPool(4*4*4, failedPtr), isReturnedToBytesPool(4*4*4, livePtr))
	}
	if len(written) != 1 || written[0] == nil || written[0] != liveImg.image {
		t.Errorf("images written: got %v, want only the live image", written)
	}
	if got := theCommandQueueManager.pendingUploadBytes; got != 0 {
		t.Errorf("pending upload bytes after the flush: got %d, want 0", got)
	}
}

// A write buffered in an image that is not drawn is enqueued by the flush, and is lost with it like
// any write when the batch fails as a whole: the image is invalidated rather than left looking
// written.
func TestBufferedWriteLostWithFailedFlushInvalidatesImage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hooks func(err error) faultHooks
	}{
		{name: "Begin", hooks: func(err error) faultHooks { return faultHooks{Begin: func() error { return err }} }},
		{name: "End", hooks: func(err error) faultHooks {
			return faultHooks{End: func(graphicsdriver.FlushMode) error { return err }}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFaultHarness(t, false)
			drv := h.driver
			img := NewImage(4, 4, nil, "written")
			if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
				t.Fatal(err)
			}

			failErr := errors.New("batch failed")
			drv.setHooks(tc.hooks(failErr))
			mb, mbPtr := makeTrackedManagedBytes(4*4*4, 1)
			img.WritePixels(drv, mb, image.Rect(0, 0, 4, 4))
			if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, failErr) {
				t.Fatalf("flush err = %v, want %v", err, failErr)
			}
			drv.setHooks(faultHooks{})
			if !img.IsInvalidated() {
				t.Error("image whose buffered write was lost with the batch is not invalidated")
			}
			if !isReturnedToBytesPool(4*4*4, mbPtr) {
				t.Error("pixels of the lost write were not given back")
			}
		})
	}
}

// A flush a write makes when the pixels written reach the limit has no caller to return its error
// to: the error is kept, with whether the batch failed as a whole, for the next flush, which then
// skips a borrowed read as after any failed asynchronous batch.
func TestLimitFlushKeepsBatchFailure(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver
	const w, ht = 1024, 2048
	big := NewImage(w, ht, nil, "big")
	other := NewImage(4, 4, nil, "other")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	endErr := errors.New("end failed")
	drv.setHooks(faultHooks{End: func(graphicsdriver.FlushMode) error { return endErr }})
	gen := theCommandQueueManager.generation
	big.WritePixels(drv, makeFilledManagedBytes(4*w*ht, 1), image.Rect(0, 0, w, ht))
	drv.setHooks(faultHooks{})
	if theCommandQueueManager.generation == gen {
		t.Fatal("a write reaching the limit did not flush")
	}
	if ae := theCommandQueueManager.asyncErr.Load(); ae == nil || !errors.Is(ae.err, endErr) || !ae.batchFailed {
		t.Fatalf("kept error = %+v, want %v with the batch failed as a whole", ae, endErr)
	}
	if !big.IsInvalidated() {
		t.Error("image whose write was lost in the limit flush is not invalidated")
	}

	reads := drv.readPixelsCalls.Load()
	err := other.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}})
	if !errors.Is(err, endErr) {
		t.Errorf("next flush err = %v, want %v", err, endErr)
	}
	if got := drv.readPixelsCalls.Load() - reads; got != 0 {
		t.Errorf("driver reads after a failed batch = %d, want 0", got)
	}
	if theCommandQueueManager.hasAsyncErr() {
		t.Error("the kept error was not drained by the next flush")
	}
}
