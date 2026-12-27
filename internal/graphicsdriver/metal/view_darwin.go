// Copyright 2019 The Ebiten Authors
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
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/ca"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// maximumDrawableCount is the maximum number of drawable objects.
//
// Each is a whole screen's memory, 23 MB for a window 3000 by 2000 pixels. A game drawing every
// refresh wants 3 (#2880, #2883, #3278); a UI, which draws a frame now and then and mostly a part
// of one, keeps up with 2, one on the screen and one drawn in, at 120 frames a second.
const maximumDrawableCount = 2

type view struct {
	// windowLiveResizing, windowFullscreen, and windowHidden are what the window system last told
	// of the view's window. They are written on the window system's goroutine and read on the
	// rendering thread.
	windowLiveResizing atomic.Bool
	windowFullscreen   atomic.Bool
	windowHidden       atomic.Bool

	// liveResizing reports whether the window is being resized by the user on macOS, as of the
	// current frame.
	liveResizing atomic.Bool

	// stateMu serializes frame activity, pending drawable ownership, hidden-window drawable
	// reclamation, and view release so SetWindowState never races with an async intermediate flush
	// or live-resize transaction. Never held across runOnMainThread or blocking Metal waits.
	stateMu              sync.Mutex
	stateCond            *sync.Cond
	inFrame              bool
	hasPending           bool
	pendingAfterEndFrame bool
	dropping             bool
	released             bool
	hideGen              uint64
	droppedGen           uint64
	// drawablesDropped reports whether drawables were reclaimed for hide generation droppedGen
	// and no frame has taken a drawable since. It only gates repeated drops; restoring the
	// layer's drawable size after a drop is tracked by drawableSizeDirty.
	drawablesDropped bool

	// dropHook, when non-nil in tests, is invoked by dropDrawablesNow in place of/alongside layer drop.
	dropHook func()

	device mtl.Device
	ml     ca.MetalLayer

	// chain is the swap chain the view draws into and shows instead of ml's drawables, nil when
	// it draws into ml's (see useSwapChain). It is set once in initialize and never changes, so
	// it may be read from any goroutine; releasing the view releases the chain, which then
	// refuses every use under its own mutex, rather than clearing the field.
	chain *swapChain

	// pixelFormat is the layer's pixel format, which the view sets once. A draw to the screen
	// asks for it, and asking the layer is a message to it, allocating each time.
	pixelFormat mtl.PixelFormat

	// queuedPresents is the number of drawables that are queued for presentation and not presented yet.
	// This is used to wait for all the queued presentations before switching to transaction-synced
	// presentation (see updatePresentationState).
	// queuedPresents is incremented on the rendering thread and decremented on Metal's presentation thread.
	queuedPresents atomic.Int32

	// presentedHandler is the handler called when a drawable is presented.
	// presentedHandler is created at most once and reused for all the drawables.
	// A zero presentedHandler means the handler is not created yet or not available.
	presentedHandler objc.Block

	// presentedHandlerOnce guards the creation of presentedHandler.
	presentedHandlerOnce sync.Once

	// presentsWithTransaction is the last value set for the layer's presentsWithTransaction property.
	// On macOS this is true while windowed (false in fullscreen), and always false on iOS.
	presentsWithTransaction atomic.Bool

	// drawableWidth and drawableHeight are the last drawable size set at setDrawableSize.
	// These are used only on the rendering thread, and only on macOS.
	drawableWidth  int
	drawableHeight int

	// drawableSizeDirty reports whether the drawable size recorded at setDrawableSize is not
	// applied to the layer yet: after setDrawableSize, or after dropDrawables shrinks the layer to
	// 1x1. It is guarded by stateMu, and used only on macOS.
	drawableSizeDirty bool

	// runOnMainThread runs a function on the main thread synchronously.
	// This is set at most once at the initialization on macOS, and nil on iOS.
	runOnMainThread func(f func())

	// pacer paces frame acquisition to CVDisplayLink callbacks on macOS.
	// Set once during initializeOS and immutable thereafter.
	pacer *displayPacer

	// displayLink is the CVDisplayLinkRef pacer drives, set with it. It is released by the
	// pacer's release, so it is used only under displayPacer.locked. macOS only.
	displayLink uintptr

	// screenObserver and screenBlock observe the view's window moving to another screen (see
	// followScreen). macOS only.
	screenObserver objc.ID
	screenBlock    objc.Block
}

func (v *view) waitNotDroppingLocked() {
	for v.dropping {
		if v.stateCond == nil {
			v.stateCond = sync.NewCond(&v.stateMu)
		}
		v.stateCond.Wait()
	}
}

func (v *view) beginFrame() {
	v.stateMu.Lock()
	v.waitNotDroppingLocked()
	v.inFrame = true
	v.pendingAfterEndFrame = false
	v.stateMu.Unlock()
}

func (v *view) beginPendingDrawable() bool {
	v.stateMu.Lock()
	v.waitNotDroppingLocked()
	if v.released {
		v.stateMu.Unlock()
		return false
	}
	v.hasPending = true
	v.pendingAfterEndFrame = false
	v.drawablesDropped = false
	v.stateMu.Unlock()
	return true
}

func (v *view) clearPendingDrawable() {
	v.stateMu.Lock()
	v.hasPending = false
	v.pendingAfterEndFrame = false
	v.stateMu.Unlock()
}

func (v *view) beginRelease() bool {
	v.stateMu.Lock()
	v.waitNotDroppingLocked()
	if v.released {
		v.stateMu.Unlock()
		return false
	}
	v.released = true
	v.inFrame = false
	v.hasPending = false
	v.pendingAfterEndFrame = false
	v.stateMu.Unlock()
	return true
}

// endFrameAndDropIfHidden marks the end of a render batch on the rendering thread and, if the
// window is hidden and no intermediate-flush drawable remains in flight, reclaims drawables and
// calls onDiscardPending (when an unpresented end-of-frame drawable is retired) and onDrop.
func (v *view) endFrameAndDropIfHidden(endOfFrame bool, onDiscardPending, onDrop func()) {
	v.stateMu.Lock()
	v.inFrame = false
	if endOfFrame && v.hasPending {
		v.pendingAfterEndFrame = true
	}
	v.dropIfHiddenLocked(onDiscardPending, onDrop)
}

// dropIfHidden reclaims drawables on the rendering thread when no render batch or unpresented
// drawable is active and a hide transition or newly acquired hidden drawable needs reclamation.
func (v *view) dropIfHidden(onDrop func()) {
	v.stateMu.Lock()
	v.dropIfHiddenLocked(nil, onDrop)
}

func (v *view) dropIfHiddenLocked(onDiscardPending, onDrop func()) {
	canDropPending := v.hasPending && v.pendingAfterEndFrame && onDiscardPending != nil
	if v.released || v.inFrame || (v.hasPending && !canDropPending) || v.dropping || !v.windowHidden.Load() || (v.hideGen <= v.droppedGen && v.drawablesDropped) {
		v.stateMu.Unlock()
		return
	}
	gen := v.hideGen
	v.dropping = true
	if canDropPending {
		v.hasPending = false
		v.pendingAfterEndFrame = false
	}
	v.stateMu.Unlock()

	v.finishDrop(gen, canDropPending, onDiscardPending, onDrop)
}

func (v *view) finishDrop(gen uint64, discardPending bool, onDiscardPending, onDrop func()) {
	completed := false
	defer func() {
		v.stateMu.Lock()
		if completed {
			if gen > v.droppedGen {
				v.droppedGen = gen
			}
			v.drawablesDropped = true
		}
		v.dropping = false
		if v.stateCond != nil {
			v.stateCond.Broadcast()
		}
		v.stateMu.Unlock()
	}()
	if discardPending && onDiscardPending != nil {
		onDiscardPending()
	}
	if onDrop != nil {
		onDrop()
	}
	v.dropDrawables()
	completed = true
}

// setWindowState records what the view's window is doing, for the next frame to take. When a
// window transitions to hidden while quiescent (no active render batch, and either no pending
// drawable or an unpresented end-of-frame drawable after FlushModeEndFrame), drawables are
// reclaimed immediately so memory is freed even if Begin is never called again; otherwise
// reclamation is deferred to the rendering thread's safe frame boundary.
func (v *view) setWindowState(liveResizing, fullscreen, hidden bool, onDiscardPending func()) {
	v.windowLiveResizing.Store(liveResizing)
	v.windowFullscreen.Store(fullscreen)
	wasHidden := v.windowHidden.Swap(hidden)
	if !hidden || wasHidden {
		return
	}
	v.stateMu.Lock()
	v.hideGen++
	gen := v.hideGen
	canDropPending := v.hasPending && v.pendingAfterEndFrame && onDiscardPending != nil
	if v.released || v.inFrame || (v.hasPending && !canDropPending) || v.dropping {
		v.stateMu.Unlock()
		return
	}
	v.dropping = true
	if canDropPending {
		v.hasPending = false
		v.pendingAfterEndFrame = false
	}
	v.stateMu.Unlock()

	v.finishDrop(gen, canDropPending, onDiscardPending, nil)
}

func (v *view) colorPixelFormat() mtl.PixelFormat {
	return v.pixelFormat
}

func (v *view) initialize(device mtl.Device, colorSpace color.ColorSpace) error {
	v.device = device
	v.pixelFormat = mtl.PixelFormatBGRA8UNorm

	if useSwapChain {
		if c, err := newSwapChain(device, colorSpace); err == nil {
			v.chain = c
		}
	}

	if v.chain == nil {
		ml, err := ca.NewMetalLayer(colorSpace)
		if err != nil {
			return fmt.Errorf("metal: ca.NewMetalLayer failed: %w", err)
		}
		v.stateMu.Lock()
		v.ml = ml
		v.stateMu.Unlock()
		v.ml.SetDevice(v.device)
		// https://developer.apple.com/documentation/quartzcore/cametallayer/1478155-pixelformat
		//
		// The pixel format for a Metal layer must be MTLPixelFormatBGRA8Unorm,
		// MTLPixelFormatBGRA8Unorm_sRGB, MTLPixelFormatRGBA16Float, MTLPixelFormatBGRA10_XR, or
		// MTLPixelFormatBGRA10_XR_sRGB.
		v.ml.SetPixelFormat(v.pixelFormat)

		// Presents wait for the display. The layer's default might differ (#1364).
		v.ml.SetDisplaySyncEnabled(true)
		// Not framebuffer only: the next frame copies the drawable presented last (see Kept).
		v.ml.SetFramebufferOnly(false)

		// presentsWithTransaction starts disabled (always disabled on iOS); initializeOS enables
		// it on macOS for windowed surfaces before frame 1, and updatePresentationState tracks
		// fullscreen transitions thereafter.
		v.ml.SetPresentsWithTransaction(false)
		v.presentsWithTransaction.Store(false)

		v.ml.SetMaximumDrawableCount(maximumDrawableCount)
	}

	if err := v.initializeOS(); err != nil {
		return err
	}

	return nil
}

// viewHandle is a cgo-free replacement for cgo.Handle to pass *displayPacer through C callbacks.
// Value() performs a lock-free atomic snapshot read so CVDisplayLinkOutputCallback never acquires a mutex.
type viewHandle uintptr

var (
	viewHandleMu      sync.Mutex
	viewHandleTable   atomic.Pointer[map[viewHandle]*displayPacer]
	viewHandleCounter viewHandle
)

func newViewHandle(p *displayPacer) viewHandle {
	viewHandleMu.Lock()
	defer viewHandleMu.Unlock()
	viewHandleCounter++
	h := viewHandleCounter
	old := viewHandleTable.Load()
	n := 1
	if old != nil {
		n = len(*old) + 1
	}
	next := make(map[viewHandle]*displayPacer, n)
	if old != nil {
		for k, v := range *old {
			next[k] = v
		}
	}
	next[h] = p
	viewHandleTable.Store(&next)
	return h
}

func deleteViewHandle(h viewHandle) {
	if h == 0 {
		return
	}
	viewHandleMu.Lock()
	defer viewHandleMu.Unlock()
	old := viewHandleTable.Load()
	if old == nil {
		return
	}
	if _, ok := (*old)[h]; !ok {
		return
	}
	next := make(map[viewHandle]*displayPacer, len(*old)-1)
	for k, v := range *old {
		if k != h {
			next[k] = v
		}
	}
	viewHandleTable.Store(&next)
}

func (h viewHandle) Value() *displayPacer {
	m := viewHandleTable.Load()
	if m == nil {
		return nil
	}
	return (*m)[h]
}

const (
	kCVReturnSuccess = 0

	// linkIdle is how long the display link runs with no frame waiting for it before it stops: a
	// display link that runs calls in at every refresh, 120 times a second, for nothing.
	linkIdle = 500 * time.Millisecond

	// linkWaitTimeout bounds how long displayPacer.wait blocks when the display link delivers no
	// callback (e.g. display sleep), preventing rendering from stalling indefinitely.
	linkWaitTimeout = 500 * time.Millisecond
)

// displayPacer paces frame rendering to CVDisplayLink output callbacks without acquiring any mutex
// inside the callback. CVDisplayLinkStop blocks until any in-flight callback returns, so keeping
// onCallback lock-free guarantees stopIdle and release can never deadlock with it.
type displayPacer struct {
	tick   chan struct{}
	closed chan struct{}

	startFn   func() int32
	stopFn    func() int32
	releaseFn func()

	idleTimeout time.Duration
	waitTimeout time.Duration
	nowFn       func() time.Time

	// mu serializes Start/Stop/Release, waiter tracking, and idle timer state.
	// onCallback NEVER acquires mu.
	mu         sync.Mutex
	started    bool
	released   bool
	waiters    int
	lastActive time.Time
	timerEpoch uint64
	idleTimer  *time.Timer
	waitTimer  *time.Timer
}

func newDisplayPacer(startFn, stopFn func() int32, releaseFn func()) *displayPacer {
	return &displayPacer{
		tick:        make(chan struct{}, 1),
		closed:      make(chan struct{}),
		startFn:     startFn,
		stopFn:      stopFn,
		releaseFn:   releaseFn,
		idleTimeout: linkIdle,
		waitTimeout: linkWaitTimeout,
		nowFn:       time.Now,
	}
}

func (p *displayPacer) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

// onCallback delivers a display refresh tick from the CoreVideo callback thread without locking.
func (p *displayPacer) onCallback() {
	select {
	case p.tick <- struct{}{}:
	default:
	}
}

func (p *displayPacer) takeWaitTimerLocked() *time.Timer {
	if t := p.waitTimer; t != nil {
		p.waitTimer = nil
		t.Reset(p.waitTimeout)
		return t
	}
	return time.NewTimer(p.waitTimeout)
}

func (p *displayPacer) putWaitTimerLocked(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	if p.waitTimer == nil && !p.released {
		p.waitTimer = t
	}
}

func (p *displayPacer) scheduleIdleStopLocked(d time.Duration) {
	p.timerEpoch++
	epoch := p.timerEpoch
	if p.idleTimer != nil {
		p.idleTimer.Stop()
	}
	p.idleTimer = time.AfterFunc(d, func() {
		p.stopIdle(epoch)
	})
}

func (p *displayPacer) wait() {
	p.mu.Lock()
	if p.released {
		p.mu.Unlock()
		return
	}
	if !p.started {
		// Drain any leftover tick from before the display link stopped.
		select {
		case <-p.tick:
		default:
		}
		if p.startFn != nil && p.startFn() != kCVReturnSuccess {
			p.mu.Unlock()
			return
		}
		p.started = true
	}
	p.waiters++
	p.lastActive = p.now()
	t := p.takeWaitTimerLocked()
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.waiters--
		p.lastActive = p.now()
		if p.waiters == 0 && p.started && !p.released && p.idleTimer == nil {
			p.scheduleIdleStopLocked(p.idleTimeout)
		}
		p.putWaitTimerLocked(t)
		p.mu.Unlock()
	}()

	select {
	case <-p.tick:
	case <-t.C:
	case <-p.closed:
	}
}

func (p *displayPacer) stopIdle(epoch uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released || !p.started || epoch != p.timerEpoch {
		return
	}
	if p.waiters > 0 {
		// A waiter is active; clear idleTimer so the last waiter's exit arms a fresh timer.
		p.idleTimer = nil
		return
	}
	if elapsed := p.now().Sub(p.lastActive); elapsed < p.idleTimeout {
		p.scheduleIdleStopLocked(p.idleTimeout - elapsed)
		return
	}
	p.idleTimer = nil
	if p.stopFn != nil {
		p.stopFn()
	}
	p.started = false
}

// locked runs f with the pacer's lifecycle serialized, unless the pacer is released, and reports
// whether it ran. f must not block on a display link callback, which never takes mu.
func (p *displayPacer) locked(f func()) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return false
	}
	f()
	return true
}

func (p *displayPacer) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	p.timerEpoch++
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	if p.waitTimer != nil {
		p.waitTimer.Stop()
		p.waitTimer = nil
	}
	close(p.closed)
	p.started = false
	if p.stopFn != nil {
		p.stopFn()
	}
	if p.releaseFn != nil {
		p.releaseFn()
	}
}
