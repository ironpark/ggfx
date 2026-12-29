//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func TestSyncPresentHooksPerSurfaceFIFO(t *testing.T) {
	g := &Graphics{}
	var order []string

	// Multiple hooks on the same surface run in strict FIFO order (never overwrite).
	g.appendSyncPresentHook(1, func() { order = append(order, "s1-a") })
	g.appendSyncPresentHook(1, func() { order = append(order, "s1-b") })
	g.appendSyncPresentHook(2, func() { order = append(order, "s2-a") })
	g.appendSyncPresentHook(3, func() { order = append(order, "s3-a") })

	// Deleting a disposed surface drops only that surface's hooks.
	g.deleteSyncPresentHook(3)

	// Presenting surface 1 drains ONLY surface 1's hooks; surface 2 remains untouched.
	for _, fn := range g.takeSurfaceSyncHooks(1) {
		fn()
	}
	if !slices.Equal(order, []string{"s1-a", "s1-b"}) {
		t.Fatalf("after surface 1 present: order = %v, want [s1-a s1-b]", order)
	}
	if again := g.takeSurfaceSyncHooks(1); len(again) != 0 {
		t.Fatalf("surface 1 hooks not cleared: len = %d", len(again))
	}

	// Presenting surface 2 drains surface 2's hooks cleanly.
	for _, fn := range g.takeSurfaceSyncHooks(2) {
		fn()
	}
	if !slices.Equal(order, []string{"s1-a", "s1-b", "s2-a"}) {
		t.Fatalf("after surface 2 present: order = %v, want [s1-a s1-b s2-a]", order)
	}

	// takeAllSyncHooksOrdered drains remaining surfaces in deterministic ID order.
	order = order[:0]
	g.appendSyncPresentHook(20, func() { order = append(order, "20") })
	g.appendSyncPresentHook(5, func() { order = append(order, "5a") })
	g.appendSyncPresentHook(5, func() { order = append(order, "5b") })
	for _, fn := range g.takeAllSyncHooksOrdered() {
		fn()
	}
	if !slices.Equal(order, []string{"5a", "5b", "20"}) {
		t.Fatalf("ordered drain = %v, want [5a 5b 20]", order)
	}

	// clearSyncPresentHooks discards all hooks (e.g. on submit failure).
	g.appendSyncPresentHook(9, func() { order = append(order, "9") })
	g.clearSyncPresentHooks()
	if rem := g.takeAllSyncHooksOrdered(); len(rem) != 0 {
		t.Fatalf("after clear len = %d, want 0", len(rem))
	}
}

// fakeDX12 is a Graphics whose library is replaced by one that behaves as the DirectX 12 driver does
// for presents with hooks, and records the calls.
type fakeDX12 struct {
	g         *Graphics
	events    []string
	requested bool
	submitSt  int32
	finishSt  int32
	onSubmit  func() // runs once, during a submission
	refuse    bool   // the frame has started in the shown swapchain
	commitErr string // the message of a failed commit without hooks
	occluded  bool   // what the driver tells once the present is finished
}

func newFakeDX12(t *testing.T) *fakeDX12 {
	t.Helper()
	g := newTestGraphics(t, Options{Slots: 2})
	realLib, realCaps := g.lib, g.caps
	t.Cleanup(func() {
		g.lib, g.caps = realLib, realCaps
		if err := g.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	f := &fakeDX12{g: g}
	lib := *realLib
	g.lib = &lib
	g.caps.Backend = BackendDX12
	lib.fnSubmit = purego.NewCallback(func(dev, batch, mode uintptr, res *SubmitResult, errBuf *byte, errCap uintptr) uintptr {
		f.events = append(f.events, "submit")
		if fn := f.onSubmit; fn != nil {
			f.onSubmit = nil
			fn()
		}
		*res = SubmitResult{}
		if f.submitSt == StatusOK && uint32(mode) == FlushPresent && f.requested {
			f.requested = false
			res.Flags = ResultFlagNeedsMainThreadPresent
		}
		if f.commitErr != "" {
			res.Flags |= ResultFlagCompositionFailed
			copy(unsafe.Slice(errBuf, errCap), f.commitErr+"\x00")
		}
		return uintptr(uint32(f.submitSt))
	})
	lib.fnSurfaceTrySyncPresent = purego.NewCallback(func(dev, surface uintptr) uintptr {
		f.events = append(f.events, fmt.Sprint("try ", surface))
		if f.refuse {
			return 0
		}
		f.requested = true
		return 1
	})
	lib.fnFinishSyncPresent = purego.NewCallback(func(dev uintptr, errBuf *byte, errCap uintptr) uintptr {
		f.events = append(f.events, "finish")
		*errBuf = 0
		return uintptr(uint32(f.finishSt))
	})
	lib.fnIsOccluded = purego.NewCallback(func(dev uintptr) uintptr {
		if f.occluded && slices.Contains(f.events, "finish") {
			return 1
		}
		return 0
	})
	lib.fnSurfaceSupportsUnderlay = purego.NewCallback(func(dev, surface uintptr) uintptr { return 1 })
	lib.fnSurfaceRequestMainThreadPresent = purego.NewCallback(func(dev, surface uintptr) uintptr {
		f.events = append(f.events, fmt.Sprint("request ", surface))
		f.requested = true
		return 0
	})
	lib.fnSurfaceDCompSetUnderlayVisualBounds = purego.NewCallback(func(dev, surface, visual, bounds, clip, visible, errBuf, errCap uintptr) uintptr {
		f.events = append(f.events, "bounds")
		return uintptr(StatusOK)
	})
	lib.fnSurfaceDCompSetUnderlayVisualBackground = purego.NewCallback(func(dev, surface, visual, hasColor, rgb, errBuf, errCap uintptr) uintptr {
		if hasColor == 0 {
			f.events = append(f.events, "background off")
		} else {
			f.events = append(f.events, fmt.Sprintf("background %06x", rgb))
		}
		return uintptr(StatusOK)
	})
	lib.fnSurfaceDCompCommit = purego.NewCallback(func(dev, surface, errBuf, errCap uintptr) uintptr {
		f.events = append(f.events, "host commit")
		return uintptr(StatusOK)
	})

	// As with a real window system, the hooks run on another thread than the render thread.
	g.runOnMainThread = func(fn func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			panic("deadlock: the hooks do not return")
		}
	}
	return f
}

func (f *fakeDX12) hook(t *testing.T, s *Surface, name string) {
	t.Helper()
	if !s.SyncNextPresent(func() { f.events = append(f.events, name) }) {
		t.Fatalf("SyncNextPresent(%s) = false, want true", name)
	}
}

func (f *fakeDX12) present() error {
	f.events = nil
	if err := f.g.Begin(); err != nil {
		return err
	}
	return f.g.End(graphicsdriver.FlushModePresent)
}

func (f *fakeDX12) check(t *testing.T, what string, want ...string) {
	t.Helper()
	if !slices.Equal(f.events, want) {
		t.Fatalf("%s: events = %q, want %q", what, f.events, want)
	}
}

// The hooks run between the submission and what shows the frame, and may use the surface.
func TestDX12SyncPresentOrder(t *testing.T) {
	f := newFakeDX12(t)
	s7, s9 := &Surface{g: f.g, id: 7}, &Surface{g: f.g, id: 9}

	f.hook(t, s9, "9")
	if !s7.SyncNextPresent(func() {
		if err := s7.SetUnderlayVisualBounds(1, image.Rect(0, 0, 4, 4), image.Rectangle{}, true); err != nil {
			t.Error(err)
		}
		if err := s7.CommitDComp(); err != nil {
			t.Error(err)
		}
		f.hook(t, s7, "next")
	}) {
		t.Fatal("SyncNextPresent = false, want true")
	}
	f.hook(t, s7, "7b")
	f.check(t, "SyncNextPresent", "try 9", "try 7", "try 7")

	f.requested = false // as if the present before consumed the requests while they were made
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	if len(f.events) < 2 {
		t.Fatalf("events = %q", f.events)
	}
	slices.Sort(f.events[:2]) // the order of the requests does not matter
	f.check(t, "present", "request 7", "request 9", "submit", "bounds", "host commit", "try 7", "7b", "9", "finish")

	// A hook registered in a hook waits for the next present, and each runs once.
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "second present", "request 7", "submit", "next", "finish")
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "third present", "submit")
}

// A hook may set and remove an underlay visual's background: the driver gets it between the
// submission and what shows the frame, in the order of the hook's calls, so that it shows with the
// frame as the bounds do.
func TestDX12SyncPresentBackgroundOrder(t *testing.T) {
	f := newFakeDX12(t)
	s := &Surface{g: f.g, id: 7}

	if !s.SyncNextPresent(func() {
		if err := s.SetUnderlayVisualBackground(1, color.NRGBA{R: 0x10, G: 0x20, B: 0x30, A: 0xff}); err != nil {
			t.Error(err)
		}
		if err := s.SetUnderlayVisualBounds(1, image.Rect(0, 0, 4, 4), image.Rectangle{}, true); err != nil {
			t.Error(err)
		}
		if err := s.SetUnderlayVisualBackground(1, color.Black); err != nil {
			t.Error(err)
		}
		if err := s.CommitDComp(); err != nil {
			t.Error(err)
		}
	}) {
		t.Fatal("SyncNextPresent = false, want true")
	}
	f.hook(t, s, "after")
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "present", "request 7", "submit", "background 102030", "bounds", "background 000000", "host commit", "after", "finish")

	// Removing it in the next frame's hook, and nothing once no hook is left.
	if !s.SyncNextPresent(func() {
		if err := s.SetUnderlayVisualBackground(1, nil); err != nil {
			t.Error(err)
		}
	}) {
		t.Fatal("SyncNextPresent = false, want true")
	}
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "second present", "request 7", "submit", "background off", "finish")
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "third present", "submit")

	// Outside a hook the call goes to the driver at once; the host commits it.
	f.events = nil
	if err := s.SetUnderlayVisualBackground(1, color.White); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitDComp(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "outside a hook", "background ffffff", "host commit")
}

// Narrowing a supplied clip that collapses to empty at int32 bounds must hide the visual rather
// than passing an empty clip (which the native driver treats as unrestricted).
func TestSetUnderlayVisualBoundsCollapsedClipHides(t *testing.T) {
	if ^uint(0)>>32 == 0 {
		t.Skip("64-bit int required for >MaxInt32 coordinates")
	}
	var gotVisible uintptr
	var gotClip Rect
	lib := &library{
		fnSurfaceDCompSetUnderlayVisualBounds: purego.NewCallback(func(dev, surface, visual uintptr, bounds, clip *Rect, visible, errBuf, errCap uintptr) uintptr {
			if clip != nil {
				gotClip = *clip
			}
			gotVisible = visible
			return uintptr(StatusOK)
		}),
	}
	g := &Graphics{lib: lib, dev: 1}
	s := &Surface{g: g, id: 7}
	bounds := image.Rect(0, 0, math.MaxInt32+3, 10)
	clip := image.Rect(math.MaxInt32+1, 0, math.MaxInt32+2, 10)
	if err := s.SetUnderlayVisualBounds(1, bounds, clip, true); err != nil {
		t.Fatalf("SetUnderlayVisualBounds: %v", err)
	}
	if gotVisible != 0 {
		t.Fatalf("visible = %d (clip=%+v), want 0 when clamped clip collapsed", gotVisible, gotClip)
	}
}

func TestDX12SyncPresentFailures(t *testing.T) {
	f := newFakeDX12(t)
	s := &Surface{g: f.g, id: 7}

	// The hooks of a rejected submission wait for the next one, before those registered since.
	f.hook(t, s, "a")
	f.submitSt = StatusErrOutOfMemory
	f.onSubmit = func() { f.hook(t, s, "b") }
	if err := f.present(); !rolledBack(err) {
		t.Fatalf("rejected present = %v, want an error that reports the rollback", err)
	}
	f.check(t, "rejected present", "request 7", "submit", "try 7")
	f.submitSt = StatusOK

	// The frame was submitted, so its error must not report a rollback.
	f.finishSt = StatusErrInternal
	if err := f.present(); err == nil || rolledBack(err) || deviceLost(err) {
		t.Fatalf("present with a failed commit = %v, want an error without rollback or device loss", err)
	}
	f.check(t, "present after the rejected one", "request 7", "submit", "a", "b", "finish")
	f.finishSt = StatusOK

	// The frames show even if there is no main thread left to run the hooks.
	f.hook(t, s, "c")
	runner := f.g.runOnMainThread
	f.g.runOnMainThread = nil
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "present without a main thread", "request 7", "submit", "finish")
	f.g.runOnMainThread = runner

	// A lost device shows nothing any more.
	f.hook(t, s, "d")
	f.submitSt = StatusErrDeviceLost
	if err := f.present(); !deviceLost(err) {
		t.Fatalf("present on a lost device = %v, want a device loss", err)
	}
	f.submitSt = StatusOK
	if hooks := f.g.takeAllSyncHooksOrdered(); len(hooks) != 0 {
		t.Fatalf("%d hooks left after the device was lost, want 0", len(hooks))
	}
	if errors.Is(f.present(), ErrClosed) {
		t.Fatal("present after the loss: closed")
	}
}

// A hook that the driver refuses is dropped, and the driver is told of the others again before each
// submission that might start their frame, as the present before might have consumed the request.
func TestDX12SyncPresentRefusedHooks(t *testing.T) {
	f := newFakeDX12(t)
	s := &Surface{g: f.g, id: 7}
	f.refuse = true
	if s.SyncNextPresent(func() { t.Error("a refused hook ran") }) {
		t.Fatal("SyncNextPresent for a started frame = true, want false")
	}
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "present after a refused hook", "submit")

	f.refuse = false
	f.onSubmit = func() { f.hook(t, s, "a") } // its present consumes the request
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "present that a hook came too late for", "submit", "try 7", "finish")
	f.requested, f.events = false, nil
	if err := f.g.submitCurrent(FlushIntermediate); err != nil {
		t.Fatal(err)
	}
	f.check(t, "intermediate flush", "request 7", "submit")
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "next present", "request 7", "submit", "a", "finish")

	// So does a rejected present that failed only after it had consumed the request.
	f.hook(t, s, "b")
	f.submitSt = StatusErrOutOfMemory
	f.onSubmit = func() { f.requested = false }
	if err := f.present(); !rolledBack(err) {
		t.Fatalf("rejected present = %v, want an error that reports the rollback", err)
	}
	f.submitSt, f.events = StatusOK, nil
	if err := f.g.submitCurrent(FlushIntermediate); err != nil {
		t.Fatal(err)
	}
	f.check(t, "intermediate flush after a rejected present", "request 7", "submit")
	if !f.requested {
		t.Fatal("the frame's draws did not find the request")
	}
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
	f.check(t, "present after a rejected one", "request 7", "submit", "b", "finish")
}

// Whether the window is visible is only known once the frames that waited for the hooks are presented.
func TestDX12SyncPresentOccluded(t *testing.T) {
	f := newFakeDX12(t)
	s := &Surface{g: f.g, id: 7}
	for _, occluded := range []bool{true, false, true} {
		f.occluded = occluded
		f.hook(t, s, "a")
		if err := f.present(); err != nil {
			t.Fatal(err)
		}
		if got := f.g.IsOccluded(); got != occluded {
			t.Errorf("IsOccluded = %t, want %t", got, occluded)
		}
	}
}

// A failed commit that the driver reports is the present's error, but not one of the frame.
func TestDX12ReportsFailedCompositionCommit(t *testing.T) {
	f := newFakeDX12(t)
	s := &Surface{g: f.g, id: 7}
	const message = "commit failed (0x80004005)"
	f.commitErr = message
	for _, hooked := range []bool{false, true} {
		want := []string{"submit"}
		if hooked {
			f.hook(t, s, "a")
			want = []string{"request 7", "submit", "a", "finish"}
		}
		err := f.present()
		if err == nil || !strings.Contains(err.Error(), message) || rolledBack(err) || deviceLost(err) {
			t.Fatalf("hooked %t: present = %v, want an error with %q without rollback or device loss", hooked, err, message)
		}
		f.check(t, "present with a failed commit", want...)
	}
	f.finishSt = StatusErrDeviceLost
	f.hook(t, s, "b")
	if err := f.present(); !deviceLost(err) || !strings.Contains(err.Error(), message) {
		t.Fatalf("present = %v, want both the device loss and %q", err, message)
	}
	f.finishSt, f.commitErr = StatusOK, ""
	if err := f.present(); err != nil {
		t.Fatal(err)
	}
}

// Regression test for [cluster_zig_core_metal-X1]: presentOnMainThread must not hold g.mainErrMu
// while invoking SyncNextPresent hooks, so a hook can safely call NewSurface on the main thread.
func TestPresentOnMainThreadUnlocksMainErrMuBeforeHooks(t *testing.T) {
	var presented bool
	fnPresentNext := purego.NewCallback(func(dev, flush uintptr, outSID *uint64, errBuf *byte, errCap uintptr) uintptr {
		if !presented {
			presented = true
			*outSID = 7
		} else {
			*outSID = 0
		}
		return uintptr(StatusOK)
	})
	fnSurfaceCreate := purego.NewCallback(func(dev, desc uintptr, outHandle *uint64, outCaps *SurfaceCaps, errBuf *byte, errCap uintptr) uintptr {
		*outHandle = 99
		*outCaps = SurfaceCaps{StructSize: uint32(unsafe.Sizeof(SurfaceCaps{}))}
		return uintptr(StatusOK)
	})

	g := &Graphics{
		dev: 1,
		caps: DriverCaps{
			Backend: BackendMetal,
		},
		lib: &library{
			fnPresentNextOnMainThread: fnPresentNext,
			fnSurfaceCreate:           fnSurfaceCreate,
		},
	}

	hookRan := false
	var hookErr error
	g.appendSyncPresentHook(7, func() {
		hookRan = true
		_, hookErr = g.NewSurface(graphicsdriver.SurfaceDescriptor{
			Kind:   graphicsdriver.SurfaceKindNSView,
			NSView: graphicsdriver.NSView(0x1234),
		})
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		g.presentOnMainThread(true)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: presentOnMainThread held g.mainErrMu while invoking SyncNextPresent hook")
	}
	if g.presentErr != nil {
		t.Fatalf("presentErr = %v, want nil", g.presentErr)
	}
	if !hookRan {
		t.Fatal("SyncNextPresent hook did not run")
	}
	if hookErr != nil {
		t.Fatalf("NewSurface inside SyncNextPresent hook failed: %v", hookErr)
	}
}

// Regression test for [zig_bridge_core-B2]: SetMainThreadRunner(nil) clears hooks, inline
// presentOnMainThread(false) never runs hooks on the render thread, and withCATransaction
// unwinds cleanly if a hook panics.
func TestRunnerTeardownAndInlinePresentNeverRunHooks(t *testing.T) {
	var presentAllCalls int
	var presentNextCalls int
	fnPresentAll := purego.NewCallback(func(dev uintptr, errBuf *byte, errCap uintptr) uintptr {
		presentAllCalls++
		return uintptr(StatusOK)
	})
	fnPresentNext := purego.NewCallback(func(dev, flush uintptr, outSID *uint64, errBuf *byte, errCap uintptr) uintptr {
		presentNextCalls++
		*outSID = 0
		return uintptr(StatusOK)
	})
	fnSetMode := purego.NewCallback(func(dev, mode uintptr) uintptr { return 0 })

	g := &Graphics{
		dev: 1,
		lib: &library{
			fnPresentOnMainThread:     fnPresentAll,
			fnPresentNextOnMainThread: fnPresentNext,
			fnSetMainThreadMode:       fnSetMode,
		},
	}

	// SetMainThreadRunner(nil) clears any pending hooks.
	g.appendSyncPresentHook(1, func() { t.Error("hook survived SetMainThreadRunner(nil)") })
	g.SetMainThreadRunner(nil)
	if rem := g.takeAllSyncHooksOrdered(); len(rem) != 0 {
		t.Fatalf("SetMainThreadRunner(nil) left %d hooks, want 0", len(rem))
	}

	// Inline presentOnMainThread(false) clears rather than invokes hooks.
	hookRan := false
	g.appendSyncPresentHook(7, func() { hookRan = true })
	g.presentOnMainThread(false)
	if hookRan {
		t.Fatal("presentOnMainThread(false) executed SyncNextPresent hook inline")
	}
	if rem := g.takeAllSyncHooksOrdered(); len(rem) != 0 {
		t.Fatalf("presentOnMainThread(false) left %d hooks, want 0", len(rem))
	}
	if presentAllCalls != 1 || presentNextCalls != 0 {
		t.Fatalf("present calls: all=%d next=%d, want 1, 0", presentAllCalls, presentNextCalls)
	}

	// withCATransaction commits without leaking an open transaction when fn panics.
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		withCATransaction(func() {
			panic("expected test panic")
		})
	}()
	if recovered != "expected test panic" {
		t.Fatalf("recovered = %v, want expected test panic", recovered)
	}
	// A subsequent transaction still runs normally.
	ran := false
	withCATransaction(func() { ran = true })
	if !ran {
		t.Fatal("withCATransaction did not execute after panic recovery")
	}
}

// Regression test for [zig_bridge_core-B3]: concurrent Surface.SyncNextPresent and Surface.Dispose
// must never leave orphaned hooks in g.syncHooks after Dispose returns.
func TestSyncNextPresentDisposeRaceLeavesNoOrphanedHooks(t *testing.T) {
	fnSupports := purego.NewCallback(func(dev, surface uintptr) uintptr { return 1 })
	fnReq := purego.NewCallback(func(dev, surface uintptr) uintptr { return 0 })
	fnTry := purego.NewCallback(func(dev, surface uintptr) uintptr { return 1 })

	for _, backend := range []uint32{BackendMetal, BackendDX12} {
		name := "metal"
		if backend == BackendDX12 {
			name = "dx12"
		}
		t.Run(name, func(t *testing.T) {
			g := &Graphics{
				dev:  1,
				caps: DriverCaps{Backend: backend},
				lib: &library{
					fnSurfaceSupportsUnderlay:         fnSupports,
					fnSurfaceRequestMainThreadPresent: fnReq,
					fnSurfaceTrySyncPresent:           fnTry,
					fnPresentNextOnMainThread:         1,
					fnFinishSyncPresent:               1,
				},
				runOnMainThread: func(fn func()) { fn() },
			}
			g.ring.init(2)

			// Disposed surface is immediately rejected under syncHooksMu.
			dead := &Surface{g: g, id: 1}
			dead.disposed.Store(true)
			if g.appendSyncPresentHookIfLive(dead, func() {}) {
				t.Fatal("appendSyncPresentHookIfLive succeeded on disposed surface")
			}
			if g.tryAppendSyncPresentHook(dead, func() {}) {
				t.Fatal("tryAppendSyncPresentHook succeeded on disposed surface")
			}

			// Concurrent stress: SyncNextPresent racing against Dispose across many iterations.
			var orphanCount atomic.Int64
			for iter := range 300 {
				s := &Surface{g: g, id: uint64(iter + 10)}
				g.surfacesMu.Lock()
				g.surfaces = append(g.surfaces, s)
				g.surfacesMu.Unlock()

				var wg sync.WaitGroup
				start := make(chan struct{})
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					s.SyncNextPresent(func() { orphanCount.Add(1) })
				}()
				go func() {
					defer wg.Done()
					<-start
					s.Dispose()
				}()
				close(start)
				wg.Wait()

				// Reset pending surface disposal slot between iterations so cmds don't grow unbounded.
				g.ring.cur().reset()
				g.pendingDisposeSurfaces = g.pendingDisposeSurfaces[:0]

				if rem := g.takeSurfaceSyncHooks(s.id); len(rem) != 0 {
					t.Fatalf("iter %d: %d orphaned hook(s) left after Surface.Dispose", iter, len(rem))
				}
			}
			if orphanCount.Load() != 0 {
				t.Fatalf("orphaned hooks executed: %d", orphanCount.Load())
			}
		})
	}
}

// Verification for [zig_bridge_core-O2]: when no sync hooks are pending, presentOnMainThread
// fast-paths directly to ggfx_present_on_main_thread with zero Go allocations and no
// presentNextOnMainThread loop. When hooks are active, draining the last hook exits cleanly
// without a trailing empty CATransaction.flush.
func TestPresentOnMainThreadFastPathAndHookDrain(t *testing.T) {
	var presentAllCalls int
	var presentNextCalls int
	var queue []uint64

	fnPresentAll := purego.NewCallback(func(dev uintptr, errBuf *byte, errCap uintptr) uintptr {
		presentAllCalls++
		queue = queue[:0]
		return uintptr(StatusOK)
	})
	fnPresentNext := purego.NewCallback(func(dev, flush uintptr, outSID *uint64, errBuf *byte, errCap uintptr) uintptr {
		presentNextCalls++
		if len(queue) == 0 {
			*outSID = 0
		} else {
			*outSID = queue[0]
			queue = queue[1:]
		}
		return uintptr(StatusOK)
	})

	g := &Graphics{
		dev: 1,
		lib: &library{
			fnPresentOnMainThread:     fnPresentAll,
			fnPresentNextOnMainThread: fnPresentNext,
		},
	}

	// Fast path: 0 sync hooks -> calls presentOnMainThread directly, never presentNextOnMainThread.
	g.presentOnMainThread(true)
	if presentAllCalls != 1 || presentNextCalls != 0 {
		t.Fatalf("fast path: all=%d next=%d, want 1, 0", presentAllCalls, presentNextCalls)
	}

	// Hook-active path: 1 hooked surface drains via presentNextOnMainThread, syncHooksCount hits 0,
	// and presentOnMainThread drains remaining queue without a second presentNextOnMainThread call.
	presentAllCalls, presentNextCalls = 0, 0
	queue = []uint64{7}
	ran := 0
	g.appendSyncPresentHook(7, func() { ran++ })
	if g.syncHooksCount.Load() != 1 {
		t.Fatalf("syncHooksCount = %d, want 1", g.syncHooksCount.Load())
	}
	g.presentOnMainThread(true)
	if ran != 1 || presentNextCalls != 1 || presentAllCalls != 1 {
		t.Fatalf("hook path: ran=%d next=%d all=%d, want 1, 1, 1", ran, presentNextCalls, presentAllCalls)
	}
	if g.syncHooksCount.Load() != 0 {
		t.Fatalf("syncHooksCount after drain = %d, want 0", g.syncHooksCount.Load())
	}

	// Hook registering a next-frame hook: second presentNextOnMainThread returns sid=0 and exits
	// without calling presentOnMainThread or flushing an empty CATransaction.
	presentAllCalls, presentNextCalls = 0, 0
	queue = []uint64{7}
	g.appendSyncPresentHook(7, func() {
		g.appendSyncPresentHook(7, func() {})
	})
	g.presentOnMainThread(true)
	if presentNextCalls != 2 || presentAllCalls != 0 {
		t.Fatalf("re-registered hook path: next=%d all=%d, want 2, 0", presentNextCalls, presentAllCalls)
	}
	if g.syncHooksCount.Load() != 1 {
		t.Fatalf("re-registered syncHooksCount = %d, want 1", g.syncHooksCount.Load())
	}
	g.clearSyncPresentHooks()
}

// Verification for [zig_bridge_core-O2]: zero Go heap allocations on both the hook-free
// presentOnMainThread fast path and the CATransaction-wrapped presentNextInCATransaction path
// against the real native driver library.
func TestPresentOnMainThreadZeroAllocsNative(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	// Warm up syscallArgsPool and CATransaction lazy init.
	for range 4 {
		g.presentOnMainThread(true)
		if g.lib.fnPresentNextOnMainThread != 0 {
			_, _ = g.presentNextInCATransaction()
		}
	}

	// Under -race, sync.Pool.Put inside purego.SyscallN intentionally drops ~25% of pooled
	// syscallArgs blocks, so enforce strict 0 allocs/run when -race is disabled.
	if allocs := testing.AllocsPerRun(50, func() {
		g.presentOnMainThread(true)
	}); !raceEnabled && allocs != 0 {
		t.Fatalf("native presentOnMainThread fast path allocs/run = %.2f, want 0", allocs)
	}
	if g.lib.fnPresentNextOnMainThread != 0 {
		if allocs := testing.AllocsPerRun(50, func() {
			sid, err := g.presentNextInCATransaction()
			if err != nil || sid != 0 {
				t.Fatalf("presentNextInCATransaction = (%d, %v), want (0, nil)", sid, err)
			}
		}); !raceEnabled && allocs != 0 {
			t.Fatalf("native presentNextInCATransaction allocs/run = %.2f, want 0", allocs)
		}
	}
}
