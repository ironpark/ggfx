package zigdriver

import (
	"errors"
	"fmt"
	"image"
	"slices"
	"strings"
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
