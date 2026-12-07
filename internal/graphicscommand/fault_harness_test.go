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
	"os"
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
	disposeCalls atomic.Int64
}

var _ graphicsdriver.Image = (*faultImage)(nil)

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
	savedLastPoolSweep := theCommandQueueManager.lastPoolSweep.Swap(0)
	savedBufferBytes := bufferBytes.Load()
	savedCompletedFrames := completedFrames.Load()
	savedFlushes := flushes.Load()
	savedCommandsRun := commandsRun.Load()
	savedVerticesSent := verticesSent.Load()

	theCommandQueueManager.peakM.Lock()
	savedVerticesUse := theCommandQueueManager.verticesUse
	savedIndicesUse := theCommandQueueManager.indicesUse
	theCommandQueueManager.verticesUse = recent.Peak{}
	theCommandQueueManager.indicesUse = recent.Peak{}
	theCommandQueueManager.peakM.Unlock()

	theCommandQueueManager.pool.m.Lock()
	savedPool := theCommandQueueManager.pool.cache
	theCommandQueueManager.pool.cache = nil
	theCommandQueueManager.pool.m.Unlock()

	theCommandQueueManager.current = nil
	theCommandQueueManager.generation = 0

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
		// reportedBufferBytes is accurately deducted from the global bufferBytes counter.
		discardQueue := func(q *commandQueue) {
			if q == nil {
				return
			}
			for _, c := range q.commands {
				if wpc, ok := c.(*writePixelsCommand); ok {
					for _, a := range wpc.args {
						if a.pixels != nil && a.pixels.Len() > 0 {
							a.pixels.Release()
						}
					}
				}
			}
			q.resetCommands(graphicsdriver.FlushModeIntermediate)
			if q.reportedBufferBytes != 0 {
				bufferBytes.Add(-q.reportedBufferBytes)
				q.reportedBufferBytes = 0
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

		_ = theCommandQueueManager.asyncErr.Swap(nil)
		theRenderThread = savedThread
		theCommandQueueManager.current = savedCurrent
		theCommandQueueManager.generation = savedGen
		if savedAsyncErr != nil {
			theCommandQueueManager.asyncErr.Store(savedAsyncErr)
		}
		theCommandQueueManager.lastPoolSweep.Store(savedLastPoolSweep)
		theCommandQueueManager.peakM.Lock()
		theCommandQueueManager.verticesUse = savedVerticesUse
		theCommandQueueManager.indicesUse = savedIndicesUse
		theCommandQueueManager.peakM.Unlock()
		theCommandQueueManager.pool.m.Lock()
		theCommandQueueManager.pool.cache = savedPool
		theCommandQueueManager.pool.m.Unlock()

		bufferBytes.Store(savedBufferBytes)
		completedFrames.Store(savedCompletedFrames)
		flushes.Store(savedFlushes)
		commandsRun.Store(savedCommandsRun)
		verticesSent.Store(savedVerticesSent)
	})

	return &faultHarness{driver: drv}
}

func makeFilledManagedBytes(size int, fill byte) *graphics.ManagedBytes {
	return graphics.NewManagedBytes(size, func(bs []byte) {
		for i := range bs {
			bs[i] = fill
		}
	})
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
	img.WritePixels(graphics.NewManagedBytes(len(wantPixels), func(bs []byte) {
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
		img.WritePixels(makeFilledManagedBytes(4*4*4, 0xaa), image.Rect(0, 0, 4, 4))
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
	EnqueueCallback(func() { cbRan.Store(true) })
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("async FlushCommands returned immediate error %v, want nil", err)
	}

	// Block deterministically until the render goroutine is paused inside End().
	waitForSignal(t, enterEndCh, "render goroutine entering End()")

	if !cbRan.Load() {
		t.Fatalf("callback did not run before End() barrier")
	}
	if err := DrainAsyncErr(); err != nil {
		t.Fatalf("asyncErr latched prematurely before End() released: %v", err)
	}

	// Release End() and wait for the render goroutine to finish latching wantErr.
	releaseEnd()
	// Calling releaseEnd a second time must be a safe no-op (sync.Once).
	releaseEnd()
	Sync()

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
		EnqueueCallback(func() {})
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
		EnqueueCallback(func() {})
		if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatalf("async flush 2: %v", err)
		}
		// Leave an unflushed callback in current so cleanup must resetCommands() on it.
		EnqueueCallback(func() { unexecutedCbRan.Store(true) })
		_ = release2
	})

	if !unexecutedCbRan.Load() {
		t.Errorf("unexecuted callback in discarded current queue was not released by cleanup resetCommands")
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
	dstID := dst.DriverImage().(*faultImage).id

	// 1. When a DrawTriangles flushes buffered WritePixels prior to RunExternal, the log
	// observes WritePixels strictly before RunExternal.
	drv.clearEvents()
	dst.WritePixels(makeFilledManagedBytes(4*4*4, 0x44), image.Rect(0, 0, 4, 4))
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
	if err := RunExternal(drv, func(g graphicsdriver.Graphics) error {
		drv.recordExternal(dstID, "after-draw")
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

	// 2. Baseline Wave 0 observation: a buffered WritePixels with no intervening draw stays
	// buffered across RunExternal until a later command flushes it, so RunExternal is logged
	// before WritePixels (this is the exact hazard Wave 1 §2.2(2) fixes).
	drv.clearEvents()
	dst.WritePixels(makeFilledManagedBytes(4*4*4, 0x55), image.Rect(0, 0, 4, 4))
	if err := RunExternal(drv, func(g graphicsdriver.Graphics) error {
		drv.recordExternal(dstID, "during-buffered-write")
		return nil
	}); err != nil {
		t.Fatalf("RunExternal: %v", err)
	}
	// Force the buffered WritePixels to flush via ReadPixels.
	if err := dst.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}}); err != nil {
		t.Fatalf("ReadPixels: %v", err)
	}
	ops = drv.eventOps()
	wpIdx = slices.Index(ops, "WritePixels")
	extIdx = slices.Index(ops, "RunExternal")
	if wpIdx < 0 || extIdx < 0 || extIdx >= wpIdx {
		t.Fatalf("Wave 0 baseline expects RunExternal before later WritePixels flush, got ops = %v", ops)
	}
}

// ---------------------------------------------------------------------------
// Wave 1 Scenario Helpers (§2.2(1)~(2), §4.3.1)
//
// In Wave 0, production commandqueue.go / external.go are not modified yet.
// These helpers encode the exact concurrency, TOCTOU, pending-disposal, and
// RunExternal ordering invariants to be activated in Wave 1 (or reproduced now
// by setting GGFX_TEST_WAVE1_QUEUE=1).
// ---------------------------------------------------------------------------

func requireWave1QueueEnabled(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("GGFX_TEST_WAVE1_QUEUE") == "" {
		t.Skipf("enabled in Wave 1 (%s; set GGFX_TEST_WAVE1_QUEUE=1 to run against current code)", reason)
	}
}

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
	EnqueueCallback(func() {})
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
	EnqueueCallback(func() {})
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

// runMidBatchDisposePreservationScenario verifies §2.2(1):
// When a command fails mid-batch, any unexecuted disposeImage / disposeShader commands queued
// after the failing command must be carried forward rather than silently dropped.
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
	dstDriverImg := dst.DriverImage().(*faultImage)

	drv.clearEvents()
	region := image.Rect(0, 0, 4, 4)
	dst.WritePixels(makeFilledManagedBytes(4*4*4, 0x11), region)

	// In Wave 1, RunExternal will accept dst directly and flush buffered writes automatically.
	externalBytes := bytes.Repeat([]byte{0x99}, 4*4*4)
	if err := RunExternal(drv, func(g graphicsdriver.Graphics) error {
		drv.recordExternal(dstDriverImg.id, "external-overwrite")
		return dstDriverImg.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: externalBytes, Region: region}})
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
	requireWave1QueueEnabled(t, "unconditional detach and TOCTOU-safe borrowed ReadPixels")
	t.Run("fail_before_read_enters_flush", func(t *testing.T) {
		runAsyncErrTOCTOUReadPixelsScenario(t, true)
	})
	t.Run("fail_while_read_in_flight", func(t *testing.T) {
		runAsyncErrTOCTOUReadPixelsScenario(t, false)
	})
}

func TestCommandQueueMidBatchErrorPreservesDisposals(t *testing.T) {
	requireWave1QueueEnabled(t, "pending disposal carry-over on mid-batch error")
	runMidBatchDisposePreservationScenario(t)
}

func TestCommandQueueRunExternalOrderAfterBufferedWritePixels(t *testing.T) {
	requireWave1QueueEnabled(t, "RunExternal(driver, dst, f) buffered WritePixels encapsulation")
	runExternalBufferedWritePixelsOrderScenario(t)
}
