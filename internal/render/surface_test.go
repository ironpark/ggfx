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

package render

import (
	"errors"
	"fmt"
	"image"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

type countingScreenSurface struct {
	mu    sync.Mutex
	calls []image.Point
}

func (s *countingScreenSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	s.mu.Lock()
	s.calls = append(s.calls, image.Pt(width, height))
	s.mu.Unlock()
	return driver.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
}

func (s *countingScreenSurface) FlipsY() bool { return false }

func (s *countingScreenSurface) Readable() bool { return true }

func (s *countingScreenSurface) Dispose() {}

func (s *countingScreenSurface) snapshotCalls() []image.Point {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]image.Point, len(s.calls))
	copy(out, s.calls)
	return out
}

func mustScreen(t *testing.T, s *Surface, w, h int) *Image {
	t.Helper()
	img, ok := s.Screen(w, h)
	if !ok || img == nil {
		t.Fatalf("Screen(%d, %d) = (%v, %v), want non-nil, true", w, h, img, ok)
	}
	return img
}

// A screen image replaced by a resize or surface disposal is terminal: subsequent draws, writes,
// or reads on it (or using it as a source) are no-ops and never re-create a screen backend at the
// old size.
func TestDisposedScreenNeverReallocates(t *testing.T) {
	surf := &countingScreenSurface{}
	s := newSurface(surf)

	oldScreen := mustScreen(t, s, 64, 64)
	oldScreen.Fill(1, 0, 0, 1, image.Rect(0, 0, 64, 64))

	// Flush so the initial screen allocation runs on the render thread.
	if err := graphicscommand.FlushCommands(driver, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	if calls := surf.snapshotCalls(); len(calls) != 1 || calls[0] != image.Pt(64, 64) {
		t.Fatalf("after initial Screen(64, 64): NewScreenImage calls = %v, want [(64,64)]", calls)
	}

	// Resize replaces oldScreen and permanently disposes it.
	newScreen := mustScreen(t, s, 128, 128)
	if oldScreen.CanBeSource() {
		t.Error("oldScreen.CanBeSource() = true after resize, want false")
	}

	// Exercise every mutating and reading operation on the stale screen image, plus using it as a source.
	src := NewImage(16, 16, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.Fill(0, 1, 0, 1, image.Rect(0, 0, 16, 16))

	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(vs[:], 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	dr := image.Rect(0, 0, 16, 16)
	sr := [graphics.ShaderSrcImageCount]image.Rectangle{dr}

	oldScreen.Fill(0, 0, 1, 1, dr)
	oldScreen.DrawTriangles([graphics.ShaderSrcImageCount]*Image{src}, vs[:], graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, sr, atlas.NearestFilterShader(), nil, true)
	oldScreen.DrawQuads([]*Image{src}, vs[:], graphicsdriver.BlendCopy, dr, []image.Rectangle{dr}, atlas.NearestFilterShader())
	oldScreen.WritePixel(1, 1, [4]byte{1, 2, 3, 4})
	oldScreen.WritePixels(make([]byte, 4*4*4), image.Rect(0, 0, 4, 4))
	_ = oldScreen.ReadPixel(1, 1)
	oldScreen.ReadPixels(make([]byte, 4*4*4), image.Rect(0, 0, 4, 4))

	// Also try drawing from oldScreen into newScreen.
	newScreen.DrawTriangles([graphics.ShaderSrcImageCount]*Image{oldScreen}, vs[:], graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, sr, atlas.NearestFilterShader(), nil, true)
	newScreen.DrawQuads([]*Image{oldScreen}, vs[:], graphicsdriver.BlendCopy, dr, []image.Rectangle{dr}, atlas.NearestFilterShader())
	newScreen.Fill(0, 1, 0, 1, image.Rect(0, 0, 128, 128))

	if err := graphicscommand.FlushCommands(driver, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	calls := surf.snapshotCalls()
	for i, pt := range calls {
		if i > 0 && pt == image.Pt(64, 64) {
			t.Fatalf("stale screen re-allocated at old size (64,64): NewScreenImage calls = %v", calls)
		}
	}
	if len(calls) != 2 || calls[1] != image.Pt(128, 128) {
		t.Fatalf("after resize and stale draws: NewScreenImage calls = %v, want [(64,64) (128,128)]", calls)
	}

	// Disposing the surface also makes newScreen terminal.
	s.Dispose()
	newScreen.Fill(1, 1, 1, 1, image.Rect(0, 0, 128, 128))
	if err := graphicscommand.FlushCommands(driver, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	if calls := surf.snapshotCalls(); len(calls) != 2 {
		t.Fatalf("after Surface.Dispose and draw to stale screen: NewScreenImage calls = %v, want len 2", calls)
	}
}

// DrawQuads skips only quads whose source is a disposed screen image while still drawing every
// valid quad in order and never reallocating the disposed screen.
func TestDrawQuadsSkipsOnlyDisposedSources(t *testing.T) {
	surf := &countingScreenSurface{}
	s := newSurface(surf)

	oldScreen := mustScreen(t, s, 32, 32)
	oldScreen.Fill(0, 0, 1, 1, image.Rect(0, 0, 32, 32))
	if err := graphicscommand.FlushCommands(driver, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	// Replace oldScreen so it becomes permanently disposed.
	_ = mustScreen(t, s, 64, 64)
	defer s.Dispose()

	icon1 := NewImage(8, 8, atlas.ImageTypeRegular)
	defer icon1.Deallocate()
	icon1.Fill(1, 0, 0, 1, image.Rect(0, 0, 8, 8))

	icon2 := NewImage(8, 8, atlas.ImageTypeRegular)
	defer icon2.Deallocate()
	icon2.Fill(0, 1, 0, 1, image.Rect(0, 0, 8, 8))

	dst := NewImage(32, 16, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	const quad = 4 * graphics.VertexFloatCount
	vs := make([]float32, 3*quad)
	// Quad 0: icon1 at (0, 0)..(8, 8)
	graphics.QuadVerticesFromDstAndSrc(vs[0:quad], 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	// Quad 1: disposed oldScreen at (0, 0)..(32, 16) — must be skipped.
	graphics.QuadVerticesFromDstAndSrc(vs[quad:2*quad], 0, 0, 32, 16, 0, 0, 32, 32, 1, 1, 1, 1)
	// Quad 2: icon2 at (4, 0)..(12, 8) — overlaps right half of icon1 to verify order.
	graphics.QuadVerticesFromDstAndSrc(vs[2*quad:3*quad], 4, 0, 12, 8, 0, 0, 8, 8, 1, 1, 1, 1)

	srcs := []*Image{icon1, oldScreen, icon2}
	regions := []image.Rectangle{
		image.Rect(0, 0, 8, 8),
		image.Rect(0, 0, 32, 32),
		image.Rect(0, 0, 8, 8),
	}
	dst.DrawQuads(srcs, vs, graphicsdriver.BlendSourceOver, image.Rect(0, 0, 32, 16), regions, atlas.NearestFilterShader())

	if got, want := dst.ReadPixel(1, 4), [4]byte{0xff, 0, 0, 0xff}; got != want {
		t.Errorf("icon1 pixel at (1,4) = %v, want %v", got, want)
	}
	if got, want := dst.ReadPixel(6, 4), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Errorf("overlapping icon2 pixel at (6,4) = %v, want %v (order preserved)", got, want)
	}
	if got, want := dst.ReadPixel(10, 4), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Errorf("icon2 pixel at (10,4) = %v, want %v", got, want)
	}
	if got, want := dst.ReadPixel(20, 4), [4]byte{0, 0, 0, 0}; got != want {
		t.Errorf("unwritten area at (20,4) = %v, want transparent %v", got, want)
	}
	var oldSizeAllocs int
	for _, pt := range surf.snapshotCalls() {
		if pt == image.Pt(32, 32) {
			oldSizeAllocs++
		}
	}
	if oldSizeAllocs != 1 {
		t.Fatalf("disposed 32x32 screen was re-allocated: NewScreenImage calls = %v", surf.snapshotCalls())
	}
}

// staleKeptSurface mimics Metal's KeptSurface behavior where Kept() continues returning true
// from the previous presentation until the old screen image's queued Dispose actually executes
// on the render thread (or stays true whenever the driver considers a previous frame presented).
type staleKeptSurface struct {
	mu          sync.Mutex
	driverKept  bool
	keptCalls   int
	lastCreated image.Point
}

func (s *staleKeptSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	img, err := driver.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.lastCreated = image.Pt(width, height)
	s.mu.Unlock()
	return img, nil
}

func (s *staleKeptSurface) FlipsY() bool   { return false }
func (s *staleKeptSurface) Readable() bool { return true }
func (s *staleKeptSurface) Dispose()       {}

func (s *staleKeptSurface) Kept() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keptCalls++
	return s.driverKept
}

func (s *staleKeptSurface) setDriverKept(v bool) {
	s.mu.Lock()
	s.driverKept = v
	s.mu.Unlock()
}

func (s *staleKeptSurface) snapshotKeptCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keptCalls
}

// failOnceBeginDriver wraps a driver and fails its next Begin() call once.
type failOnceBeginDriver struct {
	graphicsdriver.Graphics
	failNext atomic.Bool
}

func (g *failOnceBeginDriver) Begin() error {
	if g.failNext.Swap(false) {
		return errors.New("injected Begin failure")
	}
	return g.Graphics.Begin()
}

// restoreAfterFaultInjection puts the real driver back and reopens the frame
// when the test ends, also when it stops early, so the tests after it still
// run inside a frame (TestMain's MainInFrame) on a working driver.
func restoreAfterFaultInjection(t *testing.T, realDriver graphicsdriver.Graphics) {
	t.Helper()
	t.Cleanup(func() {
		swapDriverForTesting(realDriver)
		if !inFrame.Load() {
			_ = BeginFrame()
		}
	})
}

// commitAtlasMaintenance runs, on the real driver, the commands queued so far,
// such as the page compaction atlas.BeginFrame queues now and then, which can
// move whiteImage to a new backend image. Done before a fault is armed, the
// fault fails only the batch under test; otherwise it can fail that move too
// and leave whiteImage's new page failed for every test after it.
func commitAtlasMaintenance(t *testing.T, realDriver graphicsdriver.Graphics) {
	t.Helper()
	if err := graphicscommand.FlushCommands(realDriver, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("flush atlas maintenance: %v", err)
	}
	graphicscommand.Sync()
}

// TestKeptAfterDeferredResize verifies Z1 / C-X10: after a size change, Surface.Screen keeps
// reporting kept == false (without consulting KeptSurface.Kept) until the render-thread callback
// queued right after the old screen's Dispose has run (or been dropped on flush error), after
// which Screen consults the driver's Kept() directly.
func TestKeptAfterDeferredResize(t *testing.T) {
	// TestMain runs tests inside an open frame; balance EndFrame/BeginFrame across steps.
	stepFrame := func(doFlush, present bool) {
		t.Helper()
		if err := EndFrame(); err != nil {
			t.Fatalf("EndFrame: %v", err)
		}
		if doFlush {
			if err := Flush(present); err != nil {
				t.Fatalf("Flush(%v): %v", present, err)
			}
		}
		if err := BeginFrame(); err != nil {
			t.Fatalf("BeginFrame: %v", err)
		}
	}

	surf := &staleKeptSurface{}
	s := newSurface(surf)
	defer s.Dispose()

	// 1. Steady state (no resize in flight): initial Screen(64,64) creates screen without touching
	// the resize gate; subsequent Screen(64,64) consults driver Kept() directly for both false/true.
	scr := mustScreen(t, s, 64, 64)
	if s.Kept() {
		t.Fatalf("initial Screen(64,64): Kept() = true, want false")
	}
	if s.resizeGen != 0 {
		t.Fatalf("steady state touched resizeGen: got %d, want 0", s.resizeGen)
	}
	scr.Fill(1, 0, 0, 1, image.Rect(0, 0, 64, 64))
	stepFrame(true, true)

	surf.setDriverKept(false)
	_ = mustScreen(t, s, 64, 64)
	if s.Kept() {
		t.Fatalf("steady-state Screen(64,64) with driver Kept=false: got true, want false")
	}
	surf.setDriverKept(true)
	_ = mustScreen(t, s, 64, 64)
	if !s.Kept() {
		t.Fatalf("steady-state Screen(64,64) with driver Kept=true: got false, want true")
	}
	if s.resizeGen != 0 {
		t.Fatalf("steady state touched resizeGen: got %d, want 0", s.resizeGen)
	}
	calls := surf.snapshotKeptCalls()
	if calls != 2 {
		t.Fatalf("expected 2 steady-state driver Kept() calls, got %d", calls)
	}

	// 2. Resize A->B, frame draws NOTHING, and dispose has NOT run yet (no flush yet):
	// driver still answers Kept()==true from old presentation A; next Screen(B) must report false
	// without consulting driver Kept().
	_ = mustScreen(t, s, 128, 128)
	if s.Kept() {
		t.Fatalf("resize Screen(128,128): Kept() = true, want false")
	}
	stepFrame(false, false)

	_ = mustScreen(t, s, 128, 128)
	if s.Kept() {
		t.Fatalf("Screen(128,128) before queued dispose ran: Kept() = true, want false")
	}
	if got := surf.snapshotKeptCalls(); got != calls {
		t.Fatalf("driver Kept() consulted before queued dispose ran: calls = %d, want %d", got, calls)
	}

	// 3. Once the flush executes the queued dispose + callback on the render thread, Screen(B)
	// returns the driver's Kept() answer directly (both false and true).
	stepFrame(true, true)

	surf.setDriverKept(false)
	_ = mustScreen(t, s, 128, 128)
	if s.Kept() {
		t.Fatalf("Screen(128,128) after dispose with driver Kept=false: got true, want false")
	}
	surf.setDriverKept(true)
	_ = mustScreen(t, s, 128, 128)
	if !s.Kept() {
		t.Fatalf("Screen(128,128) after dispose with driver Kept=true: got false, want true")
	}
	calls += 2
	if got := surf.snapshotKeptCalls(); got != calls {
		t.Fatalf("expected driver Kept() consulted twice after dispose ran: calls = %d, want %d", got, calls)
	}

	// 4. Resize away and back (B -> C -> B) before dispose runs: latest generation keeps the gate
	// shut until gen C->B's callback executes.
	_ = mustScreen(t, s, 96, 96)
	if s.Kept() {
		t.Fatalf("B->C Screen(96,96): Kept() = true, want false")
	}
	stepFrame(false, false)

	_ = mustScreen(t, s, 128, 128)
	if s.Kept() {
		t.Fatalf("C->B Screen(128,128): Kept() = true, want false")
	}
	stepFrame(false, false)

	_ = mustScreen(t, s, 128, 128)
	if s.Kept() {
		t.Fatalf("B->C->B before dispose ran: Kept() = true, want false")
	}
	if got := surf.snapshotKeptCalls(); got != calls {
		t.Fatalf("driver Kept() consulted during B->C->B before dispose ran: calls = %d, want %d", got, calls)
	}
	stepFrame(true, true)
	_ = mustScreen(t, s, 128, 128)
	if !s.Kept() {
		t.Fatalf("B->C->B after dispose ran with driver Kept=true: got false, want true")
	}
	calls++

	// 5. Case 1: resize -> draw -> Flush(false) -> Flush(true) -> next Screen returns driver's answer.
	scr = mustScreen(t, s, 160, 160)
	scr.Fill(0, 1, 0, 1, image.Rect(0, 0, 160, 160))
	stepFrame(true, false)
	stepFrame(true, true)
	surf.setDriverKept(true)
	_ = mustScreen(t, s, 160, 160)
	if !s.Kept() {
		t.Fatalf("case 1 (resize + draw + Flush(false) + Flush(true)): Kept() = false, want true")
	}
	calls++

	// 6. Case 3: one-shot Begin() failure on the flush carrying the resize must abort the callback
	// without advancing disposedGen, keep Kept() == false on the next same-size Screen() call, and
	// recreate s.screen so the recovery flush succeeds; once that flush completes, subsequent
	// frames consult the driver's Kept().
	realDriver := GraphicsDriver()
	failDrv := &failOnceBeginDriver{Graphics: realDriver}
	failDrv.failNext.Store(true)
	swapDriverForTesting(failDrv)
	defer func() { swapDriverForTesting(realDriver) }()

	failedScr := mustScreen(t, s, 192, 192)
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame before failing Begin: %v", err)
	}
	if err := Flush(true); err == nil {
		t.Fatalf("expected injected Begin failure from Flush, got nil")
	}
	swapDriverForTesting(realDriver)
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame after failing Begin: %v", err)
	}
	surf.setDriverKept(true)
	recoveredScr := mustScreen(t, s, 192, 192)
	if s.Kept() {
		t.Fatalf("case 3 (immediately after aborted resize): Kept() = true, want false")
	}
	if recoveredScr == failedScr {
		t.Fatalf("case 3 (same-size recovery): expected new screen image, got failed screen")
	}
	if got := surf.snapshotKeptCalls(); got != calls {
		t.Fatalf("case 3 consulted driver Kept() during recovery frame: calls = %d, want %d", got, calls)
	}
	recoveredScr.Fill(0, 0, 1, 1, image.Rect(0, 0, 192, 192))
	stepFrame(true, true)

	_ = mustScreen(t, s, 192, 192)
	if !s.Kept() {
		t.Fatalf("case 3 (after recovery flush): gate stuck shut, Kept() = false, want true")
	}
	calls++
	if got := surf.snapshotKeptCalls(); got != calls {
		t.Fatalf("case 3 driver Kept() calls = %d, want %d", got, calls)
	}
}

// TestSurfaceResizeFailureSameSizeRecovery verifies M2: if the flush carrying a resize fails
// (leaving the newly created screen image in proxyFailed state and aborting the resize callback),
// calling Screen(w, h) again at the exact same size recreates the screen image with Kept() == false
// and allows subsequent draws and reads to succeed cleanly.
func TestSurfaceResizeFailureSameSizeRecovery(t *testing.T) {
	realDriver := driver
	restoreAfterFaultInjection(t, realDriver)

	surf := &countingScreenSurface{}
	s := newSurface(surf)
	defer s.Dispose()

	scr := mustScreen(t, s, 32, 32)
	scr.Fill(1, 0, 0, 1, image.Rect(0, 0, 32, 32))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame initial: %v", err)
	}
	if err := Flush(true); err != nil {
		t.Fatalf("Flush initial: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame before resize: %v", err)
	}

	commitAtlasMaintenance(t, realDriver)
	failDrv := &failOnceBeginDriver{Graphics: realDriver}
	failDrv.failNext.Store(true)
	swapDriverForTesting(failDrv)

	failedScr := mustScreen(t, s, 64, 64)
	failedScr.Fill(0, 1, 0, 1, image.Rect(0, 0, 64, 64))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame failing resize: %v", err)
	}
	if err := Flush(true); err == nil {
		t.Fatalf("expected injected Begin failure on resize flush, got nil")
	}
	swapDriverForTesting(realDriver)
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame recovery: %v", err)
	}

	// Same size 64x64 must recreate the proxyFailed screen and render cleanly.
	recoveredScr := mustScreen(t, s, 64, 64)
	if recoveredScr == failedScr {
		t.Fatalf("same-size recovery returned stale failed screen")
	}
	if s.Kept() {
		t.Fatalf("Kept() on recovery frame = true, want false")
	}
	recoveredScr.Fill(0, 0, 1, 1, image.Rect(0, 0, 64, 64))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame recovery: %v", err)
	}
	if err := Flush(true); err != nil {
		t.Fatalf("Flush recovery failed: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame post-recovery: %v", err)
	}
	if got, want := recoveredScr.ReadPixel(10, 10), [4]byte{0, 0, 0xff, 0xff}; got != want {
		t.Fatalf("recovered screen pixel = %v, want %v", got, want)
	}
}

type trackingDisposeSurface struct {
	disposed atomic.Int32
}

func (s *trackingDisposeSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	return driver.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
}

func (s *trackingDisposeSurface) FlipsY() bool { return false }

func (s *trackingDisposeSurface) Dispose() {
	s.disposed.Add(1)
}

func TestSurfaceDisposeSync(t *testing.T) {
	// TestMain runs inside an open frame. Calling DisposeSync inside a frame must panic before
	// it has any effect: the surface, its screen, and the screen's pixels are all kept.
	surfInFrame := &trackingDisposeSurface{}
	sInFrame := newSurface(surfInFrame)
	scrInFrame := mustScreen(t, sInFrame, 16, 16)
	scrInFrame.Fill(0, 1, 0, 1, image.Rect(0, 0, 16, 16))
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("DisposeSync inside frame: expected panic, got none")
			}
			if !strings.Contains(fmt.Sprint(r), "DisposeSync is called inside a frame") {
				t.Fatalf("DisposeSync inside frame: unexpected panic %q", fmt.Sprint(r))
			}
		}()
		_ = sInFrame.DisposeSync()
	}()
	if sInFrame.IsDisposed() || sInFrame.screen != scrInFrame {
		t.Fatalf("DisposeSync inside frame released the surface or its screen before it panicked")
	}
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	defer func() {
		if err := BeginFrame(); err != nil {
			t.Fatalf("restore BeginFrame: %v", err)
		}
	}()
	if err := DrainDisposals(); err != nil {
		t.Fatalf("DrainDisposals: %v", err)
	}
	if got := surfInFrame.disposed.Load(); got != 0 {
		t.Fatalf("surfInFrame.disposed = %d after a panicking DisposeSync, want 0", got)
	}
	if got, want := scrInFrame.ReadPixel(3, 3), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Fatalf("screen pixel after a panicking DisposeSync = %v, want %v", got, want)
	}
	if err := sInFrame.DisposeSync(); err != nil {
		t.Fatalf("DisposeSync between frames: %v", err)
	}
	if got := surfInFrame.disposed.Load(); got != 1 {
		t.Fatalf("surfInFrame.disposed = %d, want 1", got)
	}

	// Normal disposal between frames completes synchronously without advancing Tick().
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	surf := &trackingDisposeSurface{}
	s := newSurface(surf)
	scr := mustScreen(t, s, 32, 32)
	scr.Fill(1, 0, 0, 1, image.Rect(0, 0, 32, 32))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}

	tickBefore := Tick()
	if err := s.DisposeSync(); err != nil {
		t.Fatalf("DisposeSync: %v", err)
	}
	if got := surf.disposed.Load(); got != 1 {
		t.Fatalf("after DisposeSync: surf.disposed = %d, want 1 immediately", got)
	}
	if got := Tick(); got != tickBefore {
		t.Fatalf("DisposeSync advanced Tick() from %d to %d", tickBefore, got)
	}

	// Calling DisposeSync a second time is idempotent.
	if err := s.DisposeSync(); err != nil {
		t.Fatalf("second DisposeSync: %v", err)
	}
	if got := surf.disposed.Load(); got != 1 {
		t.Fatalf("after second DisposeSync: surf.disposed = %d, want 1", got)
	}
}

type damageTrackingKeptSurface struct {
	staleKeptSurface
	damageMu    sync.Mutex
	damageCalls int
	lastDamage  []image.Rectangle
	lastWasNil  bool
	latchedKeep atomic.Bool
	resetCalls  atomic.Int32
}

func (s *damageTrackingKeptSurface) Kept() bool {
	kept := s.staleKeptSurface.Kept()
	s.latchedKeep.Store(kept)
	return kept
}

func (s *damageTrackingKeptSurface) ResetKept() {
	s.latchedKeep.Store(false)
	s.resetCalls.Add(1)
}

func (s *damageTrackingKeptSurface) SetDamage(rects []image.Rectangle) {
	s.damageMu.Lock()
	s.damageCalls++
	s.lastWasNil = rects == nil
	if rects == nil {
		s.lastDamage = nil
	} else {
		s.lastDamage = append([]image.Rectangle(nil), rects...)
	}
	s.damageMu.Unlock()
}

// TestSurfaceScreenMinimizeAndRestore verifies that Screen(0, 0) returns (nil, false) without
// disposing the existing screen image, resets any latched driver keep flag via KeptResetter
// even across merged frames without Flush, and that the subsequent non-zero restore frame forces
// Kept() == false, resets full damage (SetDamage(nil)), and clears the reused screen image.
func TestSurfaceScreenMinimizeAndRestore(t *testing.T) {
	surf := &damageTrackingKeptSurface{}
	s := newSurface(surf)
	defer s.Dispose()

	scr1 := mustScreen(t, s, 32, 32)
	scr1.Fill(1, 0, 0, 1, image.Rect(0, 0, 32, 32))
	s.SetDamage([]image.Rectangle{image.Rect(0, 0, 8, 8)})

	// Simulate driver keeping the previous frame and a steady-state frame latching keep=true
	// without an intervening Flush before minimize.
	surf.setDriverKept(true)
	_ = mustScreen(t, s, 32, 32)
	if !s.Kept() || !surf.latchedKeep.Load() {
		t.Fatalf("expected steady-state frame to latch driver keep=true")
	}
	keptBefore := surf.snapshotKeptCalls()
	resetsBefore := surf.resetCalls.Load()

	// Minimize: (0, 0), (0, 32), (32, 0) must all return (nil, false), clear latched driver keep,
	// and keep scr1 intact.
	for _, sz := range [][2]int{{0, 0}, {0, 32}, {32, 0}} {
		got, ok := s.Screen(sz[0], sz[1])
		if ok || got != nil {
			t.Fatalf("Screen(%d, %d) = (%v, %v), want (nil, false)", sz[0], sz[1], got, ok)
		}
		if s.Kept() {
			t.Fatalf("Kept() while minimized = true, want false")
		}
		if surf.latchedKeep.Load() {
			t.Fatalf("Screen(%d, %d) left driver latchedKeep = true, want false", sz[0], sz[1])
		}
		if s.screen != scr1 || scr1.disposed.Load() {
			t.Fatalf("Screen(%d, %d) disposed or cleared s.screen unexpectedly", sz[0], sz[1])
		}
	}
	if surf.resetCalls.Load() <= resetsBefore {
		t.Fatalf("Screen(0, 0) did not invoke KeptResetter.ResetKept()")
	}
	// Content of scr1 must NOT have been cleared during minimize.
	if got, want := scr1.ReadPixel(4, 4), [4]byte{0xff, 0, 0, 0xff}; got != want {
		t.Fatalf("screen pixel during minimize = %v, want %v (must not be cleared)", got, want)
	}

	// Simulate keep getting re-latched externally before restore to verify restore also resets it.
	surf.latchedKeep.Store(true)
	resetsBeforeRestore := surf.resetCalls.Load()

	// Restore to same size 32x32: must reuse scr1, force Kept() == false without consulting
	// driver Kept(), reset driver keep, reset full damage (SetDamage(nil)), and clear the screen.
	scr2 := mustScreen(t, s, 32, 32)
	if scr2 != scr1 {
		t.Fatalf("same-size restore replaced s.screen, want preserved screen image")
	}
	if s.Kept() {
		t.Fatalf("restore frame Kept() = true, want false")
	}
	if surf.latchedKeep.Load() {
		t.Fatalf("restore frame left driver latchedKeep = true, want false")
	}
	if surf.resetCalls.Load() <= resetsBeforeRestore {
		t.Fatalf("restore frame did not invoke KeptResetter.ResetKept()")
	}
	if got := surf.snapshotKeptCalls(); got != keptBefore {
		t.Fatalf("restore frame consulted driver Kept(): calls = %d, want %d", got, keptBefore)
	}
	surf.damageMu.Lock()
	wasNil := surf.lastWasNil
	surf.damageMu.Unlock()
	if !wasNil {
		t.Fatalf("restore frame did not reset full damage via SetDamage(nil)")
	}
	if got, want := scr2.ReadPixel(4, 4), [4]byte{0, 0, 0, 0}; got != want {
		t.Fatalf("restore frame screen pixel = %v, want cleared %v", got, want)
	}

	// Following steady-state frame consults driver Kept() again.
	_ = mustScreen(t, s, 32, 32)
	if !s.Kept() {
		t.Fatalf("frame after restore with driver Kept=true: got false, want true")
	}
}

func TestBeginFrameErrorResetsInFrameAfterAtlasEndFrame(t *testing.T) {
	// TestMain runs inside an open frame; close it first, then restore it on return.
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	defer func() {
		if err := BeginFrame(); err != nil {
			t.Fatalf("restore BeginFrame: %v", err)
		}
	}()

	// Latch an error so BeginFrame enters its error-rollback path (atlas.EndFrame -> inFrame.Store(false)).
	injected := errors.New("injected read error")
	setError(injected)
	err := BeginFrame()
	if !errors.Is(err, injected) {
		t.Fatalf("BeginFrame with latched error = %v, want %v", err, injected)
	}
	if inFrame.Load() {
		t.Fatalf("inFrame.Load() = true after failed BeginFrame, want false")
	}
	// DrainDisposals must succeed without panicking on atlas.inFrame mismatch.
	if err := DrainDisposals(); err != nil {
		t.Fatalf("DrainDisposals after failed BeginFrame: %v", err)
	}
	// DriverLimits and concurrent driver queries must run cleanly under -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 16 {
				_ = GraphicsDriver()
				_ = IsOpenGLES()
				_ = SupportsDirectComposition()
				_ = Occluded()
				if _, _, err := DriverLimits(); err != nil {
					t.Errorf("DriverLimits: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestSurfaceScreenContractPanics(t *testing.T) {
	surf := &countingScreenSurface{}
	s := newSurface(surf)

	cases := []struct {
		name string
		fn   func()
	}{
		{"nil surface", func() { var nilSurf *Surface; _, _ = nilSurf.Screen(16, 16) }},
		{"negative width", func() { _, _ = s.Screen(-1, 16) }},
		{"negative height", func() { _, _ = s.Screen(16, -1) }},
		{"disposed surface", func() {
			s.Dispose()
			_, _ = s.Screen(16, 16)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("%s: expected panic, got none", tc.name)
				}
			}()
			tc.fn()
		})
	}
}

type deferredUncommittedImage struct {
	graphicsdriver.Image
	createFailed atomic.Bool
}

var _ graphicsdriver.UncommittedImage = (*deferredUncommittedImage)(nil)

func (i *deferredUncommittedImage) CreateFailed() bool {
	return i.createFailed.Load()
}

type deferredEndFailSurface struct {
	mu      sync.Mutex
	created []*deferredUncommittedImage
	calls   []image.Point
}

func (s *deferredEndFailSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	base, err := driver.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		return nil, err
	}
	img := &deferredUncommittedImage{Image: base}
	s.mu.Lock()
	s.created = append(s.created, img)
	s.calls = append(s.calls, image.Pt(width, height))
	s.mu.Unlock()
	return img, nil
}

func (s *deferredEndFailSurface) FlipsY() bool   { return false }
func (s *deferredEndFailSurface) Readable() bool { return true }
func (s *deferredEndFailSurface) Dispose()       {}

func (s *deferredEndFailSurface) failLastCreated() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.created); n > 0 {
		last := s.created[n-1]
		last.createFailed.Store(true)
		last.Image.Dispose()
	}
}

type failOnceEndDriver struct {
	graphicsdriver.Graphics
	failNext atomic.Bool
	onFail   func()
}

func unwrapDeferredImage(img graphicsdriver.Image) graphicsdriver.Image {
	if d, ok := img.(*deferredUncommittedImage); ok {
		return d.Image
	}
	return img
}

func (g *failOnceEndDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	for i, src := range srcs {
		srcs[i] = unwrapDeferredImage(src)
	}
	return g.Graphics.DrawTriangles(unwrapDeferredImage(dst), srcs, shader, dstRegions, indexOffset, blend, renderState, uniforms, versions)
}

func (g *failOnceEndDriver) End(mode graphicsdriver.FlushMode) error {
	if g.failNext.Swap(false) {
		if g.onFail != nil {
			g.onFail()
		}
		// Keep the underlying real driver's Begin/End balanced.
		_ = g.Graphics.End(mode)
		return errors.New("injected recoverable End failure")
	}
	return g.Graphics.End(mode)
}

// TestSurfaceEndFailureSameSizeRecovery verifies Neon CRITICAL-1 / Astra M4:
// when a driver defers NewScreenImage creation into the batch and End(mode) fails with a
// recoverable error (marking CreateFailed() == true), commandQueue demotes the screen proxy to
// proxyFailed and aborts the resize/create callback so Surface.Screen(w, h) at the exact same
// size recreates the screen image cleanly on the next frame.
func TestSurfaceEndFailureSameSizeRecovery(t *testing.T) {
	realDriver := driver
	restoreAfterFaultInjection(t, realDriver)

	surf := &deferredEndFailSurface{}
	s := newSurface(surf)
	defer s.Dispose()

	failDrv := &failOnceEndDriver{
		Graphics: realDriver,
		onFail:   surf.failLastCreated,
	}
	swapDriverForTesting(failDrv)

	// 1. Initial creation fails at End(mode) with CreateFailed() == true.
	commitAtlasMaintenance(t, realDriver)
	failDrv.failNext.Store(true)

	failedInit := mustScreen(t, s, 48, 48)
	failedInit.Fill(1, 0, 0, 1, image.Rect(0, 0, 48, 48))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame initial failing End: %v", err)
	}
	if err := Flush(true); err == nil {
		t.Fatalf("expected injected End failure on initial Screen(48,48), got nil")
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame after initial End failure: %v", err)
	}

	// Same size 48x48 must recreate the demoted screen image and render cleanly.
	recoveredInit := mustScreen(t, s, 48, 48)
	if recoveredInit == failedInit {
		t.Fatalf("same-size recovery after initial End failure returned stale failed screen")
	}
	recoveredInit.Fill(0, 1, 0, 1, image.Rect(0, 0, 48, 48))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame recovery 48x48: %v", err)
	}
	if err := Flush(true); err != nil {
		t.Fatalf("Flush recovery 48x48: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame post-initial recovery: %v", err)
	}
	if got, want := recoveredInit.ReadPixel(8, 8), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Fatalf("recovered initial screen pixel = %v, want %v", got, want)
	}

	// 2. Resize to 80x80 fails at End(mode) with CreateFailed() == true.
	commitAtlasMaintenance(t, realDriver)
	failDrv.failNext.Store(true)

	failedResize := mustScreen(t, s, 80, 80)
	failedResize.Fill(1, 0, 0, 1, image.Rect(0, 0, 80, 80))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame resize failing End: %v", err)
	}
	if err := Flush(true); err == nil {
		t.Fatalf("expected injected End failure on resize Screen(80,80), got nil")
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame after resize End failure: %v", err)
	}

	// Same size 80x80 must recreate the demoted screen image with Kept() == false and succeed.
	recoveredResize := mustScreen(t, s, 80, 80)
	if recoveredResize == failedResize {
		t.Fatalf("same-size recovery after resize End failure returned stale failed screen")
	}
	if s.Kept() {
		t.Fatalf("Kept() on resize End-failure recovery frame = true, want false")
	}
	recoveredResize.Fill(0, 0, 1, 1, image.Rect(0, 0, 80, 80))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame recovery 80x80: %v", err)
	}
	if err := Flush(true); err != nil {
		t.Fatalf("Flush recovery 80x80: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame post-resize recovery: %v", err)
	}
	if got, want := recoveredResize.ReadPixel(12, 12), [4]byte{0, 0, 0xff, 0xff}; got != want {
		t.Fatalf("recovered resized screen pixel = %v, want %v", got, want)
	}
}

// batchFailSurface makes screen images whose creation, like a driver that defers it into the
// command batch, is only committed when that batch's End succeeds: failPending marks every
// image created since the last successful End as CreateFailed.
type batchFailSurface struct {
	base    graphicsdriver.Graphics
	mu      sync.Mutex
	pending []*deferredUncommittedImage
	created int
}

func (s *batchFailSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	img, err := s.base.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		return nil, err
	}
	d := &deferredUncommittedImage{Image: img}
	s.mu.Lock()
	s.pending = append(s.pending, d)
	s.created++
	s.mu.Unlock()
	return d, nil
}

func (s *batchFailSurface) FlipsY() bool   { return false }
func (s *batchFailSurface) Readable() bool { return true }
func (s *batchFailSurface) Dispose()       {}

func (s *batchFailSurface) commitPending() {
	s.mu.Lock()
	s.pending = nil
	s.mu.Unlock()
}

func (s *batchFailSurface) failPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.pending {
		d.createFailed.Store(true)
		d.Image.Dispose()
	}
	s.pending = nil
}

func (s *batchFailSurface) createdCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.created
}

// noClearBatchFailDriver is a driver that keeps the screen cleared itself
// (NeedsClearingScreen() == false, like Zig Metal), so Screen() queues no clear, and whose
// next End can be made to fail recoverably, rolling back the batch's screen creations.
type noClearBatchFailDriver struct {
	graphicsdriver.Graphics
	surf     *batchFailSurface
	failNext atomic.Bool
}

func (g *noClearBatchFailDriver) NeedsClearingScreen() bool { return false }

func (g *noClearBatchFailDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	for i, src := range srcs {
		srcs[i] = unwrapDeferredImage(src)
	}
	return g.Graphics.DrawTriangles(unwrapDeferredImage(dst), srcs, shader, dstRegions, indexOffset, blend, renderState, uniforms, versions)
}

func (g *noClearBatchFailDriver) End(mode graphicsdriver.FlushMode) error {
	if g.failNext.Swap(false) {
		g.surf.failPending()
		// Keep the underlying real driver's Begin/End balanced.
		_ = g.Graphics.End(mode)
		return errors.New("injected recoverable End failure")
	}
	if err := g.Graphics.End(mode); err != nil {
		return err
	}
	g.surf.commitPending()
	return nil
}

// TestSurfaceScreenRecoversWhenIntermediateFlushPrecedesFirstScreenDraw verifies that on a
// driver with NeedsClearingScreen() == false, an intermediate flush (an offscreen ReadPixels)
// between Screen() and the frame's first screen draw cannot consume the screen's abort-watching
// callback ahead of the batch that creates the screen: when the batch with the first screen draw
// then fails recoverably at End, the next frame's Screen(w, h) at the same size still yields a
// screen that renders.
func TestSurfaceScreenRecoversWhenIntermediateFlushPrecedesFirstScreenDraw(t *testing.T) {
	realDriver := driver
	restoreAfterFaultInjection(t, realDriver)
	commitAtlasMaintenance(t, realDriver)

	surf := &batchFailSurface{base: realDriver}
	s := newSurface(surf)
	defer s.Dispose()

	drv := &noClearBatchFailDriver{Graphics: realDriver, surf: surf}
	swapDriverForTesting(drv)

	const w, h = 40, 24
	scr := mustScreen(t, s, w, h)

	// Intermediate flush before any screen draw.
	off := NewImage(8, 8, atlas.ImageTypeRegular)
	defer off.Dispose()
	off.Fill(1, 1, 1, 1, image.Rect(0, 0, 8, 8))
	if _, err := off.ReadPixelsForTesting(make([]byte, 4*8*8), image.Rect(0, 0, 8, 8)); err != nil {
		t.Fatalf("offscreen ReadPixels: %v", err)
	}

	// The batch with the frame's first screen draw fails recoverably at End.
	drv.failNext.Store(true)
	scr.Fill(1, 0, 0, 1, image.Rect(0, 0, w, h))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame failing frame: %v", err)
	}
	if err := Flush(true); err == nil {
		t.Fatal("expected injected End failure on the first screen draw batch, got nil")
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame after End failure: %v", err)
	}

	// Next frame at the same size: the screen must be live (or replaced) and render.
	recovered := mustScreen(t, s, w, h)
	if recovered.IsInvalidated() {
		t.Fatal("Screen(w, h) after recoverable End failure returned an invalidated screen")
	}
	if s.Kept() {
		t.Fatal("Kept() on the frame after a failed first screen draw = true, want false")
	}
	recovered.Fill(0, 1, 0, 1, image.Rect(0, 0, w, h))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame recovery: %v", err)
	}
	if err := Flush(true); err != nil {
		t.Fatalf("Flush recovery: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame post-recovery: %v", err)
	}
	if got, want := recovered.ReadPixel(5, 5), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Fatalf("recovered screen pixel = %v, want %v", got, want)
	}
	if got := surf.createdCount(); got < 1 {
		t.Fatalf("driver screen creations = %d, want >= 1", got)
	}
}

// presentInspectSurface captures the underlying graphicsdriver.Image created for its screen so
// tests can read directly from the GPU image at present time, bypassing render.Image.pixelCache.
type presentInspectSurface struct {
	base graphicsdriver.Graphics
	mu   sync.Mutex
	img  graphicsdriver.Image
	kept atomic.Bool
}

func (s *presentInspectSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	img, err := s.base.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.img = img
	s.mu.Unlock()
	return img, nil
}

func (s *presentInspectSurface) FlipsY() bool   { return s.base.FlipsY() }
func (s *presentInspectSurface) Readable() bool { return true }
func (s *presentInspectSurface) Dispose()       {}
func (s *presentInspectSurface) Kept() bool     { return s.kept.Load() }

func (s *presentInspectSurface) currentImage() graphicsdriver.Image {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.img
}

type presentInspectDriver struct {
	graphicsdriver.Graphics
	surf      *presentInspectSurface
	onPresent func(img graphicsdriver.Image)
}

func (g *presentInspectDriver) NeedsClearingScreen() bool { return false }

func (g *presentInspectDriver) End(mode graphicsdriver.FlushMode) error {
	if mode == graphicsdriver.FlushModePresent && g.onPresent != nil {
		if img := g.surf.currentImage(); img != nil {
			g.onPresent(img)
		}
	}
	return g.Graphics.End(mode)
}

// TestScreenPixelCacheFlushedOnEndFrame verifies [core_api_render-B1]: pending 1x1 writes
// (WritePixel / 1x1 WritePixels) and dirty cached tiles on a surface screen are flushed into the
// frame's command queue during render.EndFrame before present.
func TestScreenPixelCacheFlushedOnEndFrame(t *testing.T) {
	realDriver := GraphicsDriver()
	restoreAfterFaultInjection(t, realDriver)
	commitAtlasMaintenance(t, realDriver)

	surf := &presentInspectSurface{base: realDriver}
	s := newSurface(surf)
	defer s.Dispose()

	var presentMu sync.Mutex
	var presented [3][4]byte
	var presentCalls int
	var readErr error
	readPoints := [3]image.Point{{3, 4}, {5, 6}, {7, 8}}

	drv := &presentInspectDriver{
		Graphics: realDriver,
		surf:     surf,
		onPresent: func(img graphicsdriver.Image) {
			var bufs [3][4]byte
			args := make([]graphicsdriver.PixelsArgs, len(readPoints))
			for idx, pt := range readPoints {
				args[idx] = graphicsdriver.PixelsArgs{
					Pixels: bufs[idx][:],
					Region: image.Rect(pt.X, pt.Y, pt.X+1, pt.Y+1),
				}
			}
			err := img.ReadPixels(args)
			presentMu.Lock()
			presentCalls++
			presented = bufs
			readErr = err
			presentMu.Unlock()
		},
	}
	swapDriverForTesting(drv)

	const w, h = 16, 16
	red := [4]byte{0xff, 0x00, 0x00, 0xff}
	green := [4]byte{0x00, 0xff, 0x00, 0xff}
	blue := [4]byte{0x00, 0x00, 0xff, 0xff}

	// Frame 1: buffer 1x1 writes in pixelCache.dots (WritePixel + 1x1 WritePixels) with no other draws.
	scr := mustScreen(t, s, w, h)
	scr.WritePixel(3, 4, red)
	scr.WritePixels(green[:], image.Rect(5, 6, 6, 7))

	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame frame 1: %v", err)
	}
	scr.mu.Lock()
	dotsLeft := len(scr.cache.dots)
	scr.mu.Unlock()
	if dotsLeft != 0 {
		t.Fatalf("after EndFrame frame 1: len(screen.cache.dots) = %d, want 0", dotsLeft)
	}
	if err := Flush(true); err != nil {
		t.Fatalf("Flush(true) frame 1: %v", err)
	}
	graphicscommand.Sync()

	presentMu.Lock()
	calls1, err1, px1 := presentCalls, readErr, presented
	presentMu.Unlock()
	if err1 != nil {
		t.Fatalf("GPU ReadPixels at present 1: %v", err1)
	}
	if calls1 != 1 {
		t.Fatalf("present calls = %d, want 1", calls1)
	}
	if px1[0] != red {
		t.Fatalf("GPU screen(3,4) at present 1 = %v, want %v", px1[0], red)
	}
	if px1[1] != green {
		t.Fatalf("GPU screen(5,6) at present 1 = %v, want %v", px1[1], green)
	}

	// Frame 2: keep previous frame, populate a cached tile via ReadPixel, dirty it via WritePixel,
	// and verify EndFrame flushes the dirty tile to the GPU before present.
	surf.kept.Store(true)
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame frame 2: %v", err)
	}
	scr2 := mustScreen(t, s, w, h)
	if scr2 != scr || !s.Kept() {
		t.Fatalf("frame 2 expected kept screen reuse: same=%v kept=%v", scr2 == scr, s.Kept())
	}
	if got := scr2.ReadPixel(3, 4); got != red {
		t.Fatalf("ReadPixel(3,4) on kept screen = %v, want %v", got, red)
	}
	scr2.WritePixel(7, 8, blue)

	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame frame 2: %v", err)
	}
	scr2.mu.Lock()
	var anyDirty bool
	for _, tile := range scr2.cache.tiles {
		if tile.needsWriteBack {
			anyDirty = true
		}
	}
	scr2.mu.Unlock()
	if anyDirty {
		t.Fatalf("after EndFrame frame 2: screen still has dirty cached tile")
	}
	if err := Flush(true); err != nil {
		t.Fatalf("Flush(true) frame 2: %v", err)
	}
	graphicscommand.Sync()

	presentMu.Lock()
	calls2, err2, px2 := presentCalls, readErr, presented
	presentMu.Unlock()
	if err2 != nil {
		t.Fatalf("GPU ReadPixels at present 2: %v", err2)
	}
	if calls2 != 2 {
		t.Fatalf("present calls = %d, want 2", calls2)
	}
	if px2[0] != red || px2[1] != green || px2[2] != blue {
		t.Fatalf("GPU screen pixels at present 2 = %v, want [%v %v %v]", px2, red, green, blue)
	}
}

type mockMotionSurface struct {
	mu       sync.Mutex
	disposed bool
	layers   int
}

func (s *mockMotionSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	return driver.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
}

func (s *mockMotionSurface) FlipsY() bool { return false }

func (s *mockMotionSurface) Dispose() {
	s.mu.Lock()
	s.disposed = true
	s.mu.Unlock()
}

func (s *mockMotionSurface) MotionCaps() graphicsdriver.MotionCaps {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disposed {
		return graphicsdriver.MotionCaps{}
	}
	return graphicsdriver.MotionCaps{Tracks: true, CommitNow: true, ResidentSprites: true}
}

func (s *mockMotionSurface) SetMotionLayers(layers []graphicsdriver.MotionLayer, _ graphicsdriver.MotionCommit) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disposed {
		return false
	}
	s.layers = len(layers)
	return true
}

func (s *mockMotionSurface) HasMotionSprite(id, version uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.disposed && id > 0 && version > 0
}

// TestSurfaceConcurrentMotionAndDisposeRace verifies [core_api_render-B3]: concurrent
// MotionCaps / SetMotionLayers / HasMotionSprite / IsDisposed calls racing with Dispose and
// DisposeSync are data-race free under -race.
func TestSurfaceConcurrentMotionAndDisposeRace(t *testing.T) {
	runConcurrent := func(t *testing.T, disposeFn func(s *Surface)) {
		t.Helper()
		for range 16 {
			ms := &mockMotionSurface{}
			s := newSurface(ms)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for range 128 {
						_ = s.MotionCaps()
						_ = s.SetMotionLayers(nil, graphicsdriver.MotionNow)
						_ = s.HasMotionSprite(1, 1)
						_ = s.IsDisposed()
						s.SetDamage(nil)
						_ = s.SupportsLoops()
					}
				}()
			}
			close(start)
			disposeFn(s)
			wg.Wait()

			if !s.IsDisposed() {
				t.Fatalf("IsDisposed() = false after dispose")
			}
			if got := s.MotionCaps(); got != (graphicsdriver.MotionCaps{}) {
				t.Fatalf("MotionCaps() after dispose = %+v, want zero", got)
			}
			if s.SetMotionLayers(nil, graphicsdriver.MotionNow) {
				t.Fatalf("SetMotionLayers() after dispose = true, want false")
			}
			if s.HasMotionSprite(1, 1) {
				t.Fatalf("HasMotionSprite() after dispose = true, want false")
			}
		}
	}

	t.Run("Dispose", func(t *testing.T) {
		runConcurrent(t, func(s *Surface) { s.Dispose() })
	})

	t.Run("DisposeSync", func(t *testing.T) {
		if err := EndFrame(); err != nil {
			t.Fatalf("EndFrame: %v", err)
		}
		defer func() {
			if err := BeginFrame(); err != nil {
				t.Fatalf("restore BeginFrame: %v", err)
			}
		}()
		runConcurrent(t, func(s *Surface) {
			if err := s.DisposeSync(); err != nil {
				t.Errorf("DisposeSync: %v", err)
			}
		})
	})
}

// TestUploadDriverGatedByLifecycleAndSingleThread verifies [core_api_render-B4]: uploadDriver
// returns nil whenever SingleThread is active or lifecycle state is not phaseRunning.
func TestUploadDriverGatedByLifecycleAndSingleThread(t *testing.T) {
	if isSingleThread.Load() {
		if got := uploadDriver(); got != nil {
			t.Fatalf("uploadDriver() in SingleThread mode = %v, want nil", got)
		}
		return
	}
	if got := uploadDriver(); got == nil {
		t.Fatalf("uploadDriver() during phaseRunning = nil, want active driver")
	}

	// SingleThread gate must return nil.
	isSingleThread.Store(true)
	if got := uploadDriver(); got != nil {
		isSingleThread.Store(false)
		t.Fatalf("uploadDriver() with isSingleThread=true = %v, want nil", got)
	}
	isSingleThread.Store(false)

	// Leaving phaseRunning must return nil.
	prevState := state.Swap(phaseTerminating)
	got := uploadDriver()
	state.Store(prevState)
	if got != nil {
		t.Fatalf("uploadDriver() during phaseTerminating = %v, want nil", got)
	}
}

type noClearDriver struct {
	graphicsdriver.Graphics
}

func (g *noClearDriver) NeedsClearingScreen() bool { return false }

// TestSurfaceScreenClearsWhenNotKeptOnNoClearDriver verifies [core_api_render-B7]: on a driver
// with NeedsClearingScreen() == false (such as Metal), reusing an existing screen when Kept() is
// false—either after an unpresented frame or while a resize disposal is still in flight—clears the
// screen instead of leaving stale unpresented pixels behind.
func TestSurfaceScreenClearsWhenNotKeptOnNoClearDriver(t *testing.T) {
	realDriver := GraphicsDriver()
	restoreAfterFaultInjection(t, realDriver)
	commitAtlasMaintenance(t, realDriver)

	swapDriverForTesting(&noClearDriver{Graphics: realDriver})

	surf := &staleKeptSurface{}
	s := newSurface(surf)
	defer s.Dispose()

	// 1. Unpresented frame (Flush(false)) leaves stale red pixels on the screen; the next frame at
	// the same size with Kept() == false (!created) must clear the screen.
	scr1 := mustScreen(t, s, 32, 32)
	scr1.Fill(1, 0, 0, 1, image.Rect(0, 0, 32, 32))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame 1: %v", err)
	}
	if err := Flush(false); err != nil {
		t.Fatalf("Flush(false) 1: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame 2: %v", err)
	}

	surf.setDriverKept(false)
	scr2 := mustScreen(t, s, 32, 32)
	if scr2 != scr1 {
		t.Fatalf("expected same screen image to be reused at 32x32")
	}
	if s.Kept() {
		t.Fatalf("Kept() after unpresented frame = true, want false")
	}
	if got, want := scr2.ReadPixel(4, 4), [4]byte{0, 0, 0, 0}; got != want {
		t.Fatalf("screen pixel after unpresented frame with Kept()==false = %v, want cleared %v", got, want)
	}

	// 2. In-flight resize (no Flush between frames so disposedGen < resizeGen): even if the driver
	// still reports Kept() == true from an older presentation, Screen keeps Kept() == false and
	// must clear the reused resized screen.
	scr3 := mustScreen(t, s, 48, 48)
	scr3.Fill(0, 1, 0, 1, image.Rect(0, 0, 48, 48))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame 3 (no flush): %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame 4: %v", err)
	}

	surf.setDriverKept(true)
	scr4 := mustScreen(t, s, 48, 48)
	if scr4 != scr3 {
		t.Fatalf("expected same 48x48 screen image to be reused during in-flight resize")
	}
	if s.Kept() {
		t.Fatalf("Kept() during in-flight resize = true, want false")
	}
	if got, want := scr4.ReadPixel(4, 4), [4]byte{0, 0, 0, 0}; got != want {
		t.Fatalf("screen pixel during in-flight resize with Kept()==false = %v, want cleared %v", got, want)
	}
}
