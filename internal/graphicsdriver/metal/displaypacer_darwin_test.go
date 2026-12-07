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

package metal

import (
	"image"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// TestDisplayPacerCallbackDuringStopIdle verifies that an output callback entering while
// CVDisplayLinkStop (stopFn) is blocking never deadlocks and leaves the pacer ready to restart.
func TestDisplayPacerCallbackDuringStopIdle(t *testing.T) {
	var starts, stops atomic.Int32
	stopEntered := make(chan struct{})
	callbackDone := make(chan struct{})

	var p *displayPacer
	p = newDisplayPacer(
		func() int32 {
			starts.Add(1)
			return kCVReturnSuccess
		},
		func() int32 {
			stops.Add(1)
			// Simulate CVDisplayLinkStop blocking until the in-flight CoreVideo output callback returns.
			select {
			case <-stopEntered:
			default:
				close(stopEntered)
			}
			<-callbackDone
			return kCVReturnSuccess
		},
		nil,
	)
	p.idleTimeout = 10 * time.Millisecond
	p.waitTimeout = time.Second

	// Deliver an initial tick so the first wait() starts the link and arms the idle timer.
	waitDone := make(chan struct{})
	go func() {
		p.wait()
		close(waitDone)
	}()
	// Wait until startFn has run, then deliver tick.
	deadline := time.Now().Add(time.Second)
	for starts.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for startFn")
		}
		time.Sleep(time.Millisecond)
	}
	p.onCallback()
	select {
	case <-waitDone:
	case <-time.After(time.Second):
		t.Fatal("first wait() did not wake on tick")
	}

	// Wait deterministically for stopIdle to enter stopFn.
	select {
	case <-stopEntered:
	case <-time.After(time.Second):
		t.Fatal("stopIdle did not invoke stopFn")
	}

	// Invoke onCallback while stopFn is blocked holding p.mu. If onCallback acquired p.mu,
	// this would deadlock immediately.
	cbFinished := make(chan struct{})
	go func() {
		p.onCallback()
		close(cbFinished)
	}()
	select {
	case <-cbFinished:
	case <-time.After(time.Second):
		t.Fatal("onCallback blocked while stopIdle held p.mu (deadlock)")
	}
	close(callbackDone)

	// Wait until stopIdle finishes setting p.started = false.
	deadline = time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		started := p.started
		p.mu.Unlock()
		if !started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pacer did not transition to stopped after stopFn returned")
		}
		time.Sleep(time.Millisecond)
	}

	// A subsequent wait() must restart the link and drain the stale tick from before stop.
	wait2Done := make(chan struct{})
	go func() {
		p.wait()
		close(wait2Done)
	}()
	deadline = time.Now().Add(time.Second)
	for starts.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("second wait() did not restart display link")
		}
		time.Sleep(time.Millisecond)
	}
	// Stale tick from during stopIdle must have been drained, so wait2 is still waiting until a fresh tick.
	select {
	case <-wait2Done:
		t.Fatal("second wait() returned prematurely on stale tick from stopped session")
	case <-time.After(15 * time.Millisecond):
	}
	p.onCallback()
	select {
	case <-wait2Done:
	case <-time.After(time.Second):
		t.Fatal("second wait() did not wake on fresh tick")
	}

	p.release()
	if got := stops.Load(); got < 2 {
		t.Errorf("stops = %d, want >= 2 (idle stop + release)", got)
	}
}

// TestDisplayPacerCallbackDuringReleaseWhileWaiting verifies that release() unblocks a blocked
// waiter and completes stopFn -> releaseFn in order even when a callback enters during stopFn.
func TestDisplayPacerCallbackDuringReleaseWhileWaiting(t *testing.T) {
	var order []string
	var orderMu sync.Mutex
	record := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}

	startedCh := make(chan struct{})
	stopEntered := make(chan struct{})
	callbackDone := make(chan struct{})

	var p *displayPacer
	p = newDisplayPacer(
		func() int32 {
			close(startedCh)
			return kCVReturnSuccess
		},
		func() int32 {
			record("stop")
			close(stopEntered)
			<-callbackDone
			return kCVReturnSuccess
		},
		func() {
			record("release")
		},
	)
	p.idleTimeout = time.Hour
	p.waitTimeout = time.Hour

	waitDone := make(chan struct{})
	go func() {
		p.wait()
		close(waitDone)
	}()

	select {
	case <-startedCh:
	case <-time.After(time.Second):
		t.Fatal("wait() did not start display link")
	}
	// Ensure waiter has entered select.
	deadline := time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		w := p.waiters
		p.mu.Unlock()
		if w == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter count did not reach 1")
		}
		time.Sleep(time.Millisecond)
	}

	releaseDone := make(chan struct{})
	go func() {
		p.release()
		close(releaseDone)
	}()

	select {
	case <-stopEntered:
	case <-time.After(time.Second):
		t.Fatal("release() did not call stopFn")
	}

	// Callback fires concurrently while release() is blocked in stopFn.
	cbDone := make(chan struct{})
	go func() {
		p.onCallback()
		close(cbDone)
	}()
	select {
	case <-cbDone:
	case <-time.After(time.Second):
		t.Fatal("onCallback deadlocked during release()")
	}
	close(callbackDone)

	select {
	case <-releaseDone:
	case <-time.After(time.Second):
		t.Fatal("release() did not finish")
	}
	select {
	case <-waitDone:
	case <-time.After(time.Second):
		t.Fatal("wait() did not wake up on release()")
	}

	// Second release() must be an idempotent no-op.
	p.release()

	orderMu.Lock()
	defer orderMu.Unlock()
	if len(order) != 2 || order[0] != "stop" || order[1] != "release" {
		t.Fatalf("release order = %v, want [stop release]", order)
	}
}

// TestDisplayPacerStartFailureSkipsWait verifies that a non-success CVDisplayLinkStart skips waiting.
func TestDisplayPacerStartFailureSkipsWait(t *testing.T) {
	p := newDisplayPacer(
		func() int32 { return -6660 }, // kCVReturnError
		func() int32 { return kCVReturnSuccess },
		nil,
	)
	p.waitTimeout = time.Hour

	done := make(chan struct{})
	go func() {
		p.wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("wait() blocked despite startFn returning error")
	}
	p.release()
}

// TestDisplayPacerSleepTimeoutAndActiveWaiterProtection verifies that wait() unblocks after
// waitTimeout when the display delivers no ticks (e.g. display sleep) and that stopIdle never
// stops the display link while waiters > 0.
func TestDisplayPacerSleepTimeoutAndActiveWaiterProtection(t *testing.T) {
	var stops atomic.Int32
	p := newDisplayPacer(
		func() int32 { return kCVReturnSuccess },
		func() int32 {
			stops.Add(1)
			return kCVReturnSuccess
		},
		nil,
	)
	p.idleTimeout = 10 * time.Millisecond
	p.waitTimeout = 40 * time.Millisecond

	// First wait wakes on tick and arms the 10ms idle timer.
	w1 := make(chan struct{})
	go func() {
		p.wait()
		close(w1)
	}()
	time.Sleep(2 * time.Millisecond)
	p.onCallback()
	<-w1

	// Immediately start a second wait with no ticks; it stays blocked past the 10ms idleTimer
	// and must wake via the 40ms waitTimeout without stopIdle having stopped the link while waiting.
	start := time.Now()
	p.wait()
	elapsed := time.Since(start)
	if elapsed < 25*time.Millisecond || elapsed > time.Second {
		t.Errorf("sleep-timeout wait elapsed = %v, want ~40ms", elapsed)
	}
	if got := stops.Load(); got != 0 {
		t.Errorf("stopFn called %d times while waiter was active, want 0", got)
	}

	// Now truly idle: stopIdle must eventually stop the link.
	deadline := time.Now().Add(time.Second)
	for stops.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("idle link was not stopped after waiter exited")
		}
		time.Sleep(2 * time.Millisecond)
	}
	p.release()
}

// TestDisplayPacerStopIdleEpochAndReschedule verifies that stopIdle checks timerEpoch and
// reschedules for remaining time if activity occurred within idleTimeout.
func TestDisplayPacerStopIdleEpochAndReschedule(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	var stops atomic.Int32

	p := newDisplayPacer(
		func() int32 { return kCVReturnSuccess },
		func() int32 {
			stops.Add(1)
			return kCVReturnSuccess
		},
		nil,
	)
	p.idleTimeout = 100 * time.Millisecond
	p.waitTimeout = time.Second
	p.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	p.mu.Lock()
	p.started = true
	p.lastActive = now
	p.timerEpoch = 5
	p.idleTimer = time.AfterFunc(time.Hour, func() {})
	p.mu.Unlock()

	// Stale epoch must be ignored.
	p.stopIdle(4)
	if stops.Load() != 0 {
		t.Fatalf("stale epoch stopped link")
	}

	// Matching epoch before idleTimeout elapsed must reschedule without stopping.
	mu.Lock()
	now = now.Add(40 * time.Millisecond)
	mu.Unlock()
	p.stopIdle(5)
	if stops.Load() != 0 {
		t.Fatalf("early stopIdle stopped link before idleTimeout")
	}
	p.mu.Lock()
	epochAfterReschedule := p.timerEpoch
	p.mu.Unlock()
	if epochAfterReschedule != 6 {
		t.Fatalf("timerEpoch after reschedule = %d, want 6", epochAfterReschedule)
	}

	// Advance past idleTimeout and trigger matching epoch -> stops link.
	mu.Lock()
	now = now.Add(100 * time.Millisecond)
	mu.Unlock()
	p.stopIdle(epochAfterReschedule)
	if stops.Load() != 1 {
		t.Fatalf("stops = %d, want 1", stops.Load())
	}
	p.release()
}

// TestViewHandleLockFreeLookup verifies concurrent handle creation, lock-free reads, and deletion under -race.
func TestViewHandleLockFreeLookup(t *testing.T) {
	p := newDisplayPacer(nil, nil, nil)
	h := newViewHandle(p)
	defer deleteViewHandle(h)

	if got := h.Value(); got != p {
		t.Fatalf("h.Value() = %v, want %v", got, p)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = h.Value()
				}
			}
		}()
	}
	for range 100 {
		h2 := newViewHandle(p)
		if h2.Value() != p {
			t.Errorf("h2.Value() = %v, want %v", h2.Value(), p)
		}
		deleteViewHandle(h2)
	}
	close(stop)
	wg.Wait()
}

// TestSetWindowStateHiddenReclamation verifies both:
//  1. When quiescent (no active frame or pending drawable), hiding immediately reclaims drawables
//     even if Begin() is never called again.
//  2. When a frame or pending drawable (e.g. after an intermediate flush) is active, SetWindowState
//     defers reclamation to the render thread's safe boundary and clears Kept()/last/damage there.
func TestSetWindowStateHiddenReclamation(t *testing.T) {
	g := newTestGraphics(t)
	tex := g.device.NewTextureWithDescriptor(mtl.TextureDescriptor{
		TextureType: mtl.TextureType2D,
		PixelFormat: mtl.PixelFormatBGRA8UNorm,
		Width:       16,
		Height:      16,
		StorageMode: textureStorageMode(g.device),
		Usage:       mtl.TextureUsageRenderTarget | mtl.TextureUsageShaderRead,
	})
	if tex == (mtl.Texture{}) {
		t.Fatal("NewTextureWithDescriptor failed")
	}
	defer tex.Release()

	var drops atomic.Int32
	s := &Surface{graphics: g}
	s.view.dropHook = func() {
		drops.Add(1)
	}
	g.surfacesMu.Lock()
	g.surfaces = append(g.surfaces, s)
	g.surfacesMu.Unlock()
	defer func() {
		g.surfacesMu.Lock()
		g.surfaces = append([]*Surface(nil), g.surfaces[:0]...)
		g.surfacesMu.Unlock()
		s.resetKeptAndDamage()
	}()

	// Case 1: Quiescent hide reclaims immediately with no Begin() needed.
	s.presented(tex)
	if !s.Kept() {
		t.Fatal("Kept() before hide = false, want true")
	}
	s.SetWindowState(false, false, true)
	if got := drops.Load(); got != 1 {
		t.Fatalf("quiescent hide drops = %d, want 1", got)
	}
	if s.Kept() {
		t.Fatal("Kept() after quiescent hide = true, want false")
	}

	// Unhide before next frame.
	s.SetWindowState(false, false, false)

	// Case 2: Hide while a frame + pending drawable (intermediate flush) is active must NOT drop
	// concurrently from SetWindowState, and must drop on the render thread once the pending drawable
	// finishes at End(FlushModeEndFrame).
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if !s.view.beginPendingDrawable() {
		t.Fatal("beginPendingDrawable failed")
	}
	s.SetDamage([]image.Rectangle{image.Rect(0, 0, 8, 8)})

	// End intermediate flush while pending drawable is still live.
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	// Hide from UI goroutine while pending drawable is still held across intermediate flush.
	s.SetWindowState(false, false, true)
	if got := drops.Load(); got != 1 {
		t.Fatalf("hide during pending drawable caused immediate drop: drops = %d, want 1", got)
	}

	// Complete the frame: present/discard clears pending drawable, and End reclaims on render thread.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	s.presented(tex) // simulate in-flight frame presenting right as window hid
	s.view.clearPendingDrawable()
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	if got := drops.Load(); got != 2 {
		t.Fatalf("drops after render-thread End = %d, want 2", got)
	}
	if s.Kept() {
		t.Fatal("Kept() after deferred hidden drop = true, want false")
	}
	s.mu.Lock()
	damaged := s.damaged
	s.mu.Unlock()
	if damaged {
		t.Fatal("damaged after deferred hidden drop = true, want false")
	}

	// Case 3 (M4a): While already hidden (hideGen == droppedGen, drawablesDropped == true),
	// running a frame that acquires a drawable resets drawablesDropped so the frame's End
	// reclaims drawables again instead of skipping because hideGen <= droppedGen.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if !s.view.beginPendingDrawable() {
		t.Fatal("beginPendingDrawable while hidden failed")
	}
	s.chained, s.drawableTex = true, tex
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if got := drops.Load(); got != 3 {
		t.Fatalf("drops after hidden-state frame = %d, want 3", got)
	}
	if s.chained || s.drawableTex != (mtl.Texture{}) {
		t.Fatalf("pending drawable not cleared after hidden-state EndFrame")
	}

	// Case 4 (M4b): Visible frame acquires a pending drawable and ends with FlushModeEndFrame
	// (!inFrame && hasPending). Hiding afterwards must immediately discard the pending drawable
	// and drop drawables without waiting for another Begin/End.
	s.SetWindowState(false, false, false)
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if !s.view.beginPendingDrawable() {
		t.Fatal("beginPendingDrawable for FlushModeEndFrame failed")
	}
	s.chained, s.drawableTex = true, tex
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if got := drops.Load(); got != 3 {
		t.Fatalf("visible End(FlushModeEndFrame) dropped unexpectedly: drops = %d, want 3", got)
	}
	s.SetWindowState(false, false, true)
	if got := drops.Load(); got != 4 {
		t.Fatalf("hide after End(FlushModeEndFrame) drops = %d, want 4", got)
	}
	if s.chained || s.drawableTex != (mtl.Texture{}) {
		t.Fatalf("pending drawable not discarded on hide after End(FlushModeEndFrame)")
	}

	// Case 5 (m5): Screen Image.Dispose / discardPending invalidates g.rceState.textures
	// holding s.drawableTex, and a panic inside dropHook still clears v.dropping via defer.
	s.SetWindowState(false, false, false)
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	s.chained, s.drawableTex = true, tex
	g.rceState.textures[0] = tex
	scrImg := &Image{graphics: g, surface: s, screen: true}
	scrImg.Dispose()
	if g.rceState.textures[0] != (mtl.Texture{}) {
		t.Fatalf("g.rceState.textures[0] was not cleared on screen Image.Dispose()")
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	origHook := s.view.dropHook
	s.view.dropHook = func() { panic("injected drop panic") }
	func() {
		defer func() { _ = recover() }()
		s.SetWindowState(false, false, true)
	}()
	s.view.dropHook = origHook
	// v.dropping must have been cleared by defer so beginFrame does not deadlock.
	s.view.beginFrame()
	s.view.endFrameAndDropIfHidden(true, s.discardPendingResources, s.resetKeptAndDamage)
}
