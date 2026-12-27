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
	"image"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

const fakeE_NOINTERFACE = 0x80004002

// fakeComposition records, in order, the calls that decide what a window shows: presents, waits for
// the GPU, and the calls into the DirectComposition tree. The swap chains are named sc0, sc1 and so
// on, in the order of their creation.
type fakeComposition struct {
	events []string

	// syncIntervals are the sync intervals of the presents since the test last reset them.
	syncIntervals []uintptr

	chains   []*_IDXGISwapChain
	releases map[uintptr]int

	// commitHR and presentHR are returned by IDCompositionDevice::Commit and
	// IDXGISwapChain::Present.
	commitHR  uintptr
	presentHR uintptr
	// waitErr is returned by wait.
	waitErr error

	// frameTime is the time of the compositor's last frame. It makes one after each commit, for which
	// framePending is set, unless it is stalled.
	frameTime    int64
	framePending bool
	stalled      bool
	// now is the compositor's time in microseconds. It advances with each look at it.
	now int64
	// interval, if not 0, has the compositor make its frames only at multiples of it, and all of them if
	// steady is set. now only advances with the tests' clock then (see useClock).
	interval, committedAt int64
	steady                bool
	// ahead is how much later than a frame is made its time is, and cutoff how long before that a
	// commit must be for the frame to have it.
	ahead, cutoff int64
	// due is when the next frame for the commits is made. It might not have the last one yet.
	due int64
	// statsHR is returned by IDCompositionDevice::GetFrameStatistics.
	statsHR uintptr
}

var (
	theFakeComposition   *fakeComposition
	fakeCompositionOnce  sync.Once
	fakeCompSwapVtbl     _IDXGISwapChain_Vtbl
	fakeDCompDeviceVtbl  _IDCompositionDevice_Vtbl
	fakeDCompContentVtbl _IDCompositionVisual_Vtbl
)

// compose makes the compositor's frames up to now.
func (f *fakeComposition) compose() {
	if f.interval == 0 {
		f.now++
		if f.framePending && !f.stalled {
			f.framePending = false
			f.frameTime = f.now
		}
		return
	}
	last := f.now / f.interval * f.interval
	for f.framePending && f.now >= f.due {
		f.frameTime = max(f.frameTime, f.due+f.ahead)
		f.framePending = f.firstFrame() > f.due
		f.due = f.firstFrame()
	}
	if f.steady {
		f.frameTime = max(f.frameTime, last+f.ahead)
	}
}

// firstFrame returns when the compositor makes the first frame that has the last commit.
func (f *fakeComposition) firstFrame() int64 {
	return ((f.committedAt+f.cutoff)/f.interval + 1) * f.interval
}

// useClock makes the waits take the compositor's time instead of real time.
func (f *fakeComposition) useClock(t *testing.T) {
	now, sleep := dcompNow, dcompSleep
	t.Cleanup(func() { dcompNow, dcompSleep = now, sleep })
	start := time.Now()
	dcompNow = func() time.Time { return start.Add(time.Duration(f.now) * time.Microsecond) }
	dcompSleep = func(d time.Duration) { f.now += d.Microseconds() }
	commitWaitLimit = 100 * time.Millisecond
}

func (f *fakeComposition) name(chain uintptr) string {
	if chain == 0 {
		return "nil"
	}
	i := slices.IndexFunc(f.chains, func(c *_IDXGISwapChain) bool { return uintptr(unsafe.Pointer(c)) == chain })
	return fmt.Sprintf("sc%d", i)
}

func (f *fakeComposition) newSwapChain() *_IDXGISwapChain {
	c := &_IDXGISwapChain{vtbl: &fakeCompSwapVtbl}
	f.chains = append(f.chains, c)
	return c
}

func (f *fakeComposition) wait() error {
	f.events = append(f.events, "wait")
	return f.waitErr
}

// take returns the events since the last call.
func (f *fakeComposition) take() []string {
	e := f.events
	f.events = nil
	return e
}

func initFakeCompositionVtbls() {
	f := func() *fakeComposition { return theFakeComposition }

	fakeCompSwapVtbl.QueryInterface = syscall.NewCallback(func(this, riid, out uintptr) uintptr {
		return fakeE_NOINTERFACE
	})
	fakeCompSwapVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		f().releases[this]++
		return 0
	})
	fakeCompSwapVtbl.ResizeBuffers = syscall.NewCallback(func(this, count, width, height, format, flags uintptr) uintptr {
		f().events = append(f().events, "resize "+f().name(this))
		return 0
	})
	fakeCompSwapVtbl.Present = syscall.NewCallback(func(this, syncInterval, flags uintptr) uintptr {
		e := "present " + f().name(this)
		if flags&uintptr(_DXGI_PRESENT_TEST) != 0 {
			e = "test " + f().name(this)
		}
		f().events = append(f().events, e)
		f().syncIntervals = append(f().syncIntervals, syncInterval)
		return f().presentHR
	})

	fakeDCompDeviceVtbl.Commit = syscall.NewCallback(func(this uintptr) uintptr {
		f().events = append(f().events, "commit")
		f().committedAt = f().now
		if f().interval != 0 {
			if f().compose(); !f().framePending {
				f().due = f().firstFrame()
			}
		}
		f().framePending = true
		return f().commitHR
	})
	fakeDCompDeviceVtbl.GetFrameStatistics = syscall.NewCallback(func(this uintptr, stats *_DCOMPOSITION_FRAME_STATISTICS) uintptr {
		f().compose()
		stats.lastFrameTime = f().frameTime
		stats.currentTime = f().now
		stats.timeFrequency = 1e6
		return f().statsHR
	})
	fakeDCompDeviceVtbl.WaitForCommitCompletion = syscall.NewCallback(func(this uintptr) uintptr {
		f().events = append(f().events, "wait commit")
		if f().interval != 0 && f().framePending {
			f().now = max(f().now, f().firstFrame())
			f().compose()
		}
		if f().framePending {
			// Like the real one with a compositor that makes no frames.
			select {}
		}
		return 0
	})
	fakeDCompContentVtbl.SetContent = syscall.NewCallback(func(this, content uintptr) uintptr {
		f().events = append(f().events, "content "+f().name(content))
		return 0
	})
}

// newFakeCompositionSwapChain returns a swap chain, not presented yet, in a fake DirectComposition
// tree. The fakes do not create swap chains through IDXGIFactory4: a callback cannot write to an
// output parameter on the caller's stack, which might move meanwhile.
func newFakeCompositionSwapChain(t *testing.T) (*swapChain, *fakeComposition) {
	t.Helper()
	fakeCompositionOnce.Do(initFakeCompositionVtbls)

	f := &fakeComposition{releases: map[uintptr]int{}, frameTime: 1, now: 1}
	theFakeComposition = f
	limit := commitWaitLimit
	commitWaitLimit = time.Hour // for a slow machine not to change what the tests see
	t.Cleanup(func() { theFakeComposition, commitWaitLimit = nil, limit })

	s := &swapChain{
		infra: &graphicsInfra{},
		tree: &dcompTree{
			device:  &_IDCompositionDevice{vtbl: &fakeDCompDeviceVtbl},
			content: &_IDCompositionVisual{vtbl: &fakeDCompContentVtbl},
		},
		bufferCount: frameCount,
	}
	s.setCompositionSwapChain(f.newSwapChain(), false)
	return s, f
}

// present ends a frame as the drivers do.
func (f *fakeComposition) present(s *swapChain) error {
	return f.presentAll(s.infra, s)
}

func (f *fakeComposition) presentAll(g *graphicsInfra, swapChains ...*swapChain) error {
	g.hooks.beginPresent()
	err := g.present(swapChains, nil, f.wait)
	return errors.Join(err, g.hooks.endPresent())
}

// drawAndPresent draws and presents a frame as the drivers do.
func (f *fakeComposition) drawAndPresent(t *testing.T, s *swapChain) error {
	t.Helper()
	f.draw(t, s)
	return f.present(s)
}

// draw starts a frame as the drivers' beginSurfaceDraw does.
func (f *fakeComposition) draw(t *testing.T, s *swapChain) {
	t.Helper()
	s.beginFrame()
	if s.detachRequested() {
		if err := s.detach(); err != nil {
			t.Fatal(err)
		}
	}
	s.frameBegun()
}

// newFakeHookedSwapChain returns a swap chain that the window shows already, with a spare one, and the
// host's side of it. The hooks run on another goroutine, like those on a main thread, so that a lock
// held around them would block forever.
func newFakeHookedSwapChain(t *testing.T) (*swapChain, *compositionHost, *fakeComposition) {
	t.Helper()
	s, f := newFakeCompositionSwapChain(t)
	s.infra.hooks.setRunner(func(fn func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			panic("a hook of SyncNextPresent is blocked")
		}
	})
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	s.spare = f.newSwapChain()
	f.take()
	return s, &compositionHost{tree: s.tree, hooks: &s.infra.hooks}, f
}

// hook returns a hook that moves an underlay as a host does: it commits by itself.
func (f *fakeComposition) hook(t *testing.T, h *compositionHost, name string) func() {
	return func() {
		f.events = append(f.events, name)
		if !h.SupportsUnderlay() {
			t.Error("SupportsUnderlay is false in the hook")
		}
		if err := h.CommitDComp(); err != nil {
			t.Errorf("CommitDComp in the hook: %v", err)
		}
	}
}

func checkEvents(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

// A new swap chain has no contents, so the window must keep showing the one it replaces until the
// new one's first frame is presented and finished by the GPU.
func TestCompositionAttachesSwapChainAfterItsFirstFrame(t *testing.T) {
	s, f := newFakeCompositionSwapChain(t)
	checkEvents(t, "creation", f.take())

	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "first present", f.take(), "present sc0", "wait", "content sc0", "commit")

	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "second present", f.take(), "present sc0")

	s.setCompositionSwapChain(f.newSwapChain(), true)
	checkEvents(t, "alpha mode change", f.take())
	if got := f.releases[uintptr(unsafe.Pointer(f.chains[0]))]; got != 0 {
		t.Error("the swap chain the window shows was released before its replacement was presented")
	}
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present after the alpha mode change", f.take(), "present sc1", "wait", "content sc1", "commit")
	if got := f.releases[uintptr(unsafe.Pointer(f.chains[0]))]; got != 1 {
		t.Errorf("the replaced swap chain was released %d times, want 1", got)
	}
}

// A swap chain that is replaced before its first present was never shown, so the one the window
// shows must outlive it.
func TestCompositionKeepsShownSwapChainAcrossReplacements(t *testing.T) {
	s, f := newFakeCompositionSwapChain(t)
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}

	for i := range 3 {
		s.setCompositionSwapChain(f.newSwapChain(), i%2 == 0)
	}
	releases := func() (n []int) {
		for _, c := range f.chains {
			n = append(n, f.releases[uintptr(unsafe.Pointer(c))])
		}
		return n
	}
	if got, want := releases(), []int{0, 1, 1, 0}; !slices.Equal(got, want) {
		t.Errorf("before the present: releases %v, want %v", got, want)
	}

	f.take()
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present", f.take(), "present sc3", "wait", "content sc3", "commit")
	if got, want := releases(), []int{1, 1, 1, 0}; !slices.Equal(got, want) {
		t.Errorf("after the present: releases %v, want %v", got, want)
	}

	// Releasing a swap chain that replaced a shown one, but was not presented, releases both.
	s.setCompositionSwapChain(f.newSwapChain(), false)
	s.release()
	if got, want := releases(), []int{1, 1, 1, 1, 1}; !slices.Equal(got, want) {
		t.Errorf("after the release: releases %v, want %v", got, want)
	}
}

// If the commit that shows a new swap chain fails, the visual must go back to the shown one, as the
// host's next commit would otherwise show the new one, and the next present must try again.
func TestCompositionFailedAttachRestoresSwapChain(t *testing.T) {
	s, f := newFakeCompositionSwapChain(t)
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	s.setCompositionSwapChain(f.newSwapChain(), true)
	f.take()

	f.commitHR = fakeE_FAIL
	if err := f.present(s); err != nil {
		t.Errorf("present after the first Commit failure: %v", err)
	}
	checkEvents(t, "failed commit", f.take(), "present sc1", "wait", "content sc1", "commit", "content sc0")
	if got := f.releases[uintptr(unsafe.Pointer(f.chains[0]))]; got != 0 {
		t.Error("the swap chain the window shows was released after a failed commit")
	}

	f.commitHR = 0
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "retry", f.take(), "present sc1", "wait", "content sc1", "commit")
}

// Without a finished first frame there is nothing to show yet.
func TestCompositionDoesNotAttachUnfinishedSwapChain(t *testing.T) {
	s, f := newFakeCompositionSwapChain(t)
	f.take()

	f.presentHR = fakeE_FAIL
	if err := f.present(s); err == nil {
		t.Error("present succeeded, want the injected Present failure")
	}
	checkEvents(t, "failed present", f.take(), "present sc0")

	f.presentHR = 0
	f.waitErr = errors.New("injected wait failure")
	if err := f.present(s); !errors.Is(err, f.waitErr) {
		t.Errorf("present returned %v, want the injected wait failure", err)
	}
	checkEvents(t, "failed wait", f.take(), "present sc0", "wait")

	// The frame of the failed wait must not count for a later present that fails.
	f.presentHR = fakeE_FAIL
	_ = f.present(s)
	checkEvents(t, "failed present after a failed wait", f.take(), "present sc0")

	f.presentHR = 0
	f.waitErr = nil
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present", f.take(), "present sc0", "wait", "content sc0", "commit")
}

// While the window is occluded, a present is only a test and puts no frame into the swap chain. A
// new swap chain's first present must be a real one all the same, or it would never be attached.
func TestCompositionAttachesSwapChainReplacedWhileOccluded(t *testing.T) {
	s, f := newFakeCompositionSwapChain(t)
	f.presentHR = uintptr(windows.DXGI_STATUS_OCCLUDED)
	for range 2 {
		if err := f.present(s); err != nil {
			t.Fatal(err)
		}
	}
	checkEvents(t, "occluded presents", f.take(), "present sc0", "wait", "content sc0", "commit", "test sc0")

	s.setCompositionSwapChain(f.newSwapChain(), true)
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present after the alpha mode change", f.take(), "present sc1", "wait", "content sc1", "commit")
}

// The commit after a resize must not come before the resized frame's present, as it also shows what
// the host changed in the tree. It needs no wait for the GPU: the visual already shows the swap chain.
func TestCompositionCommitsResizeAfterPresent(t *testing.T) {
	s, f := newFakeCompositionSwapChain(t)
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	f.take()

	if err := s.resize(2000, 1000); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "resize", f.take(), "resize sc0")

	f.commitHR = fakeE_FAIL
	if err := f.present(s); err != nil {
		t.Errorf("present after the first Commit failure: %v", err)
	}
	checkEvents(t, "failed commit", f.take(), "present sc0", "commit")

	f.commitHR = 0
	for range 2 {
		if err := f.present(s); err != nil {
			t.Fatal(err)
		}
	}
	checkEvents(t, "presents", f.take(), "present sc0", "commit", "present sc0")
}

// A frame with a hook must show together with what the hook changed: the frame goes to a swap chain
// that is not shown, and one commit after the hook shows both. The host's commit in the hook must not
// show the change alone.
func TestSyncNextPresentShowsFrameAndHookInOneCommit(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	// The two swap chains take turns. A frame without a hook stays in the shown one.
	for i, want := range [][]string{
		{"wait commit", "present sc1", "wait", "hook a", "hook b", "content sc1", "commit"},
		{"wait commit", "present sc0", "wait", "hook a", "hook b", "content sc0", "commit"},
		{"present sc0"},
		{"wait commit", "present sc1", "wait", "hook a", "hook b", "content sc1", "commit"},
	} {
		f.syncIntervals = nil
		if i != 2 {
			for _, name := range []string{"hook a", "hook b"} {
				if !h.SyncNextPresent(f.hook(t, h, name)) {
					t.Fatal("SyncNextPresent = false, want true")
				}
			}
		}
		if err := f.drawAndPresent(t, s); err != nil {
			t.Fatal(err)
		}
		checkEvents(t, fmt.Sprintf("frame %d", i), f.take(), want...)
		// The wait for the commit takes the place of the one for the vertical blank.
		wantInterval := uintptr(0)
		if i == 2 {
			wantInterval = 1
		}
		if !slices.Equal(f.syncIntervals, []uintptr{wantInterval}) {
			t.Errorf("frame %d: sync intervals %v, want [%d]", i, f.syncIntervals, wantInterval)
		}
	}
	if len(f.releases) != 0 {
		t.Errorf("swap chains were released: %v", f.releases)
	}

	// The host commits by itself again after the present.
	if err := h.CommitDComp(); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "the host's commit", f.take(), "commit")
}

// The frame might have been drawn to the shown swap chain before its hook was registered. The present
// must then come after the hook, right before the commit.
func TestSyncNextPresentAfterTheFirstDraw(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	h.SyncNextPresent(f.hook(t, h, "hook"))
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present", f.take(), "wait commit", "wait", "hook", "present sc0", "commit")
}

// Each frame waits for the commit of the one before, wherever that was drawn, but only once, and not for
// commits without a frame, after which the compositor might make none.
func TestSyncNextPresentPacesFrames(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	late := func() {
		t.Helper()
		h.SyncNextPresent(f.hook(t, h, "hook"))
		if err := f.present(s); err != nil {
			t.Fatal(err)
		}
	}
	late()
	checkEvents(t, "first late hook", f.take(), "wait commit", "wait", "hook", "present sc0", "commit")
	late()
	checkEvents(t, "second late hook", f.take(), "wait commit", "wait", "hook", "present sc0", "commit")

	// The host commits by itself again.
	if err := h.CommitDComp(); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "the host's commit", f.take(), "commit")

	s.tree.lastFrameTime(s.tree.device) // the compositor processes that
	if !s.tree.waitForCommit() {
		t.Fatal("waitForCommit = false, want true")
	}
	h.SyncNextPresent(f.hook(t, h, "hook"))
	if err := f.presentAll(s.infra); err != nil {
		t.Fatal(err)
	}
	if err := h.CommitDComp(); err != nil {
		t.Fatal(err)
	}
	f.take()
	late()
	checkEvents(t, "after commits without a frame", f.take(), "wait", "hook", "present sc0", "commit")
}

// While the display is off, the compositor might not process a commit, and WaitForCommitCompletion
// might not return. The frames must go on, with their hooks, and the host's calls too.
func TestSyncNextPresentWithStalledCompositor(t *testing.T) {
	for _, statsHR := range []uintptr{0, 0x80004005} {
		s, h, f := newFakeHookedSwapChain(t)
		commitWaitLimit = 50 * time.Millisecond
		f.stalled = true
		f.framePending = true
		f.statsHR = statsHR
		frame := func(name string, want ...string) {
			t.Helper()
			h.SyncNextPresent(f.hook(t, h, "hook"))
			if err := f.drawAndPresent(t, s); err != nil {
				t.Error(err)
			}
			checkEvents(t, name, f.take(), want...)
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			// The wait gives up only once the frame is in the spare swap chain, which the visual might
			// still show.
			start := time.Now()
			if err := s.tree.commitFrame(); err != nil {
				t.Error(err)
			}
			f.take()
			frame("frame that gives up", "wait", "hook", "present sc1", "wait", "content sc1", "commit")
			if d := time.Since(start); d < commitWaitLimit {
				t.Errorf("the wait gave up after %v, want %v", d, commitWaitLimit)
			}
			// The next ones do not wait at all, and leave the spare swap chain alone.
			commitWaitLimit = time.Hour
			for range 3 {
				frame("stalled frame", "wait", "hook", "present sc1", "commit")
			}
			if err := h.CommitDComp(); err != nil {
				t.Error(err)
			}
			checkEvents(t, "the host's commit", f.take(), "commit")

			// The first frame the compositor tells might be from before the stall, and one that it does
			// not tell ends no stall.
			for _, hr := range []uintptr{0x80004005 - statsHR, 0} {
				f.statsHR = hr
				frame("still stalled frame", "wait", "hook", "present sc1", "commit")
			}

			// The frames wait for the compositor again once it goes on, and until it stalls again.
			f.stalled = false
			frame("first frame after the stall", "wait commit", "present sc0", "wait", "hook", "content sc0", "commit")
			frame("second frame after the stall", "wait commit", "present sc1", "wait", "hook", "content sc1", "commit")
			f.stalled = true
			commitWaitLimit = 50 * time.Millisecond
			frame("second stall", "wait", "hook", "present sc0", "wait", "content sc0", "commit")
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the present waits for the stalled compositor")
		}
	}
}

// slowRun is what the frames of runHooked did.
type slowRun struct {
	waits []int64 // how long each frame waited, in microseconds
	shown []int   // the frames that went to the shown swap chain
	// gaveUp is how many frames there were until the first one that gave up, including it, or all.
	gaveUp int
}

// long returns how many of the frames waited longer than us.
func (r slowRun) long(us int64) int {
	n := 0
	for _, w := range r.waits {
		if w > us {
			n++
		}
	}
	return n
}

// afterGivingUp returns what the frames after the first one that gave up did.
func (r slowRun) afterGivingUp() slowRun {
	return slowRun{waits: r.waits[r.gaveUp:]}
}

// runHooked presents frames with hooks, whose starts are gap apart, for a time with a compositor that makes
// its frames every interval. The hooks take work, between the frame's wait and its commit.
func (f *fakeComposition) runHooked(t *testing.T, s *swapChain, h *compositionHost, interval, long, gap, work int64) (r slowRun) {
	t.Helper()
	f.interval = interval
	f.due = min(f.due, f.firstFrame())
	for i, end := 0, f.now+long; f.now < end; i++ {
		start := f.now
		h.SyncNextPresent(func() { f.now += work })
		f.draw(t, s)
		if !s.attachPending {
			r.shown = append(r.shown, i)
		} else if s.tree.stalled && f.framePending {
			t.Errorf("frame %d went to the other swap chain, which the compositor still shows", i)
		}
		if err := f.present(s); err != nil {
			t.Fatal(err)
		}
		if events := f.take(); s.tree.stalled && slices.Contains(events, "wait commit") {
			t.Errorf("frame %d waited for a commit that is processed", i)
		}
		r.waits = append(r.waits, f.now-start-work)
		if s.tree.stalled && r.gaveUp == 0 {
			r.gaveUp = len(r.waits)
		}
		f.now = max(f.now, start+gap)
	}
	if r.gaveUp == 0 {
		r.gaveUp = len(r.waits)
	}
	return r
}

// newSlowComposition returns a swap chain whose compositor's frames have a time that is ahead of when they
// are made, and which also makes frames for other windows if steady is set.
func newSlowComposition(t *testing.T, ahead int64, steady bool) (*swapChain, *compositionHost, *fakeComposition) {
	s, h, f := newFakeHookedSwapChain(t)
	f.useClock(t)
	f.steady, f.ahead, f.cutoff = steady, ahead, 5*ms
	f.now, f.frameTime, f.committedAt = 10001*ms, 10000*ms, 10000*ms
	return s, h, f
}

// ms is a millisecond of the fake compositor's time.
const ms = 1000

// While the compositor makes only a few frames per second, as in a disconnected remote session, the
// frames must not wait for each.
func TestSyncNextPresentWithSlowCompositor(t *testing.T) {
	for _, interval := range []int64{120 * ms, 150 * ms, 200 * ms, 260 * ms, 10000 * ms} {
		for _, ahead := range []int64{0, 16 * ms, 31 * ms, 42 * ms} {
			for _, gap := range []int64{4 * ms, 16 * ms, 40 * ms, 55 * ms, 67 * ms, 100 * ms, 500 * ms} {
				for _, steady := range []bool{false, true} {
					t.Run(fmt.Sprintf("every %d ms, %d ms ahead, hooks every %d ms, steady %t", interval/ms, ahead/ms, gap/ms, steady), func(t *testing.T) {
						s, h, f := newSlowComposition(t, ahead, steady)
						r := f.runHooked(t, s, h, interval, 6000*ms, gap, 0)
						if n := r.long(90 * ms); n > 1 {
							t.Errorf("%d frames waited until they gave up, want 1 at most", n)
						}
						// A compositor that is nearly prompt may have the frames wait for what is left
						// until its next frame.
						if n, limit := r.long(max(200*ms-interval, 0)+5*ms), 1; n > limit {
							t.Errorf("%d frames waited long, want %d at most: %v", n, limit, r.waits)
						}
					})
				}
			}
		}
	}
}

// Once the compositor is prompt again, the frames must go to the other swap chain again, however far apart
// they are, whether or not other windows have the compositor make frames, and even if the compositor's
// frames have the time at which the display shows them, a frame of the display later.
func TestSyncNextPresentAfterSlowCompositor(t *testing.T) {
	for _, interval := range []int64{7 * ms, 16 * ms, 31 * ms, 42 * ms} {
		for _, ahead := range []int64{0, interval / 2, interval} {
			for _, gap := range []int64{4 * ms, 16 * ms, 40 * ms, 55 * ms, 67 * ms, 100 * ms, 500 * ms} {
				for _, steady := range []bool{false, true} {
					t.Run(fmt.Sprintf("every %d ms, %.1f ms ahead, hooks every %d ms, steady %t", interval/ms, float64(ahead)/ms, gap/ms, steady), func(t *testing.T) {
						s, h, f := newSlowComposition(t, ahead, steady)
						f.runHooked(t, s, h, 100000*ms, 1000*ms, gap, 0)
						s.tree.stalled = true
						r := f.runHooked(t, s, h, interval, 3000*ms, gap, 0)
						if n := r.long(interval + 10*ms); n > 0 {
							t.Errorf("%d frames waited longer than for a frame of the compositor", n)
						}
						// The first frames cannot know yet, up to one that is after the compositor's
						// second frame.
						last := int(2*interval/gap) + 2
						if len(r.shown) > 0 && r.shown[len(r.shown)-1] > last {
							t.Errorf("%d frames went to the shown swap chain, up to %d, want none after %d", len(r.shown), r.shown[len(r.shown)-1], last)
						}
						if s.tree.stalled && gap <= 16*ms {
							t.Error("still stalled with a prompt compositor")
						}
					})
				}
			}
		}
	}
}

// If a frame's hooks take long, the compositor may make its frame between the wait and the commit. An app
// that draws at the pace of the display has it there each time, and only the commit sees it then.
func TestSyncNextPresentWithWorkBeforeCommit(t *testing.T) {
	for _, work := range []int64{2 * ms, 8 * ms, 12 * ms} {
		for _, interval := range []int64{16 * ms, 31 * ms} {
			for _, ahead := range []int64{0, interval / 2, interval} {
				for _, gap := range []int64{interval, interval / 2} {
					if gap <= work {
						continue
					}
					for phase := int64(0); phase < interval; phase += 2 * ms {
						t.Run(fmt.Sprintf("%d ms of work, every %d ms, %.1f ms ahead, hooks every %.1f ms, phase %d", work/ms, interval/ms, float64(ahead)/ms, float64(gap)/ms, phase/ms), func(t *testing.T) {
							s, h, f := newSlowComposition(t, ahead, false)
							f.runHooked(t, s, h, 100000*ms, 1000*ms, gap, work)
							s.tree.stalled = true
							f.now = (f.now/interval+1)*interval + phase
							r := f.runHooked(t, s, h, interval, 1000*ms, gap, work)
							if n := r.long(interval + 10*ms); n > 0 {
								t.Errorf("%d frames waited longer than for a frame of the compositor", n)
							}
							last := int(2*interval/gap) + 2
							if len(r.shown) > 0 && r.shown[len(r.shown)-1] > last {
								t.Errorf("%d frames went to the shown swap chain, up to %d, want none after %d", len(r.shown), r.shown[len(r.shown)-1], last)
							}
						})
					}
				}
			}
		}
		// It must not end the stall of a slow compositor either.
		for _, interval := range []int64{120 * ms, 150 * ms, 200 * ms, 260 * ms} {
			for _, ahead := range []int64{0, 16 * ms, 31 * ms, 42 * ms} {
				for _, gap := range []int64{4 * ms, 16 * ms, 31 * ms, 40 * ms, 55 * ms, 67 * ms, 100 * ms} {
					gap = max(gap, work)
					for phase := int64(0); phase < interval; phase += 30 * ms {
						t.Run(fmt.Sprintf("%d ms of work, every %d ms, %d ms ahead, hooks every %d ms, phase %d", work/ms, interval/ms, ahead/ms, gap/ms, phase/ms), func(t *testing.T) {
							s, h, f := newSlowComposition(t, ahead, false)
							f.now = (f.now/interval+1)*interval + phase
							r := f.runHooked(t, s, h, interval, 2000*ms, gap, work).afterGivingUp()
							if n := r.long(90 * ms); n > 0 {
								t.Errorf("%d more frames waited until they gave up, want none", n)
							}
							if n := r.long(max(200*ms-interval, 0) + 5*ms); n > 0 {
								t.Errorf("%d more frames waited long, want none: %v", n, r.waits)
							}
						})
					}
				}
			}
		}
	}
}

// If the compositor tells its last frame only after the commit, that one might be from before it.
func TestSyncNextPresentWaitsForFrameAfterUnknownOne(t *testing.T) {
	s, _, f := newFakeHookedSwapChain(t)
	commitWaitLimit = 50 * time.Millisecond
	f.statsHR = 0x80004005
	if err := s.tree.commitFrame(); err != nil {
		t.Fatal(err)
	}
	f.take()
	f.statsHR = 0
	f.stalled = true
	if s.tree.waitForCommit() {
		t.Error("waitForCommit = true, want false")
	}
	checkEvents(t, "waitForCommit", f.take())
}

// A frame that the GPU might not have finished must not be shown, even if it is presented after the hook.
func TestSyncNextPresentWithStalledCompositorAndFailingGPUWait(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	commitWaitLimit = time.Millisecond
	f.stalled = true
	f.waitErr = errors.New("fake wait failure")
	h.SyncNextPresent(f.hook(t, h, "hook"))
	if err := f.drawAndPresent(t, s); !errors.Is(err, f.waitErr) {
		t.Errorf("present = %v, want the wait's failure", err)
	}
	checkEvents(t, "present", f.take(), "wait", "hook", "present sc1", "wait", "commit")
	if !s.attachPending {
		t.Error("attachPending = false, want true")
	}
}

// A commit long ago needs no wait, which could be for a later one of the host, made as the compositor
// stalled.
func TestSyncNextPresentDoesNotWaitForOldCommit(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	s.tree.lastFrameTime(s.tree.device) // the compositor processes the first frame
	commitWaitLimit = time.Millisecond
	time.Sleep(2 * time.Millisecond)
	f.stalled = true
	if err := h.CommitDComp(); err != nil {
		t.Fatal(err)
	}
	f.take()
	h.SyncNextPresent(f.hook(t, h, "hook"))
	if err := f.drawAndPresent(t, s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present", f.take(), "present sc1", "wait", "hook", "content sc1", "commit")
}

// The hook must run, and what it changed must be committed, even if there is no frame to show.
func TestSyncNextPresentRunsHookWithoutFrame(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)

	h.SyncNextPresent(f.hook(t, h, "hook"))
	f.presentHR = fakeE_FAIL
	if err := f.drawAndPresent(t, s); err == nil {
		t.Error("present succeeded, want the injected Present failure")
	}
	checkEvents(t, "failed present", f.take(), "wait commit", "present sc1", "wait", "hook", "commit")
	f.presentHR = 0

	// The next frame shows the swap chain.
	if err := f.drawAndPresent(t, s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present after a failed one", f.take(), "present sc1", "wait", "content sc1", "commit")

	h.SyncNextPresent(f.hook(t, h, "hook"))
	f.waitErr = errors.New("injected wait failure")
	if err := f.drawAndPresent(t, s); !errors.Is(err, f.waitErr) {
		t.Errorf("present returned %v, want the injected wait failure", err)
	}
	checkEvents(t, "failed wait", f.take(), "wait commit", "present sc0", "wait", "hook", "commit")
	f.waitErr = nil

	// The surface is not drawn.
	h.SyncNextPresent(f.hook(t, h, "hook"))
	if err := f.presentAll(s.infra); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "no draw", f.take(), "hook", "commit")
}

// The host was told that its commit in the hook succeeded, so the present must report a failure of
// the one that stands for it, and the next one must try again.
func TestSyncNextPresentRetriesFailedCommit(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	for _, tc := range []struct {
		what         string
		frame        func() error
		failed, next []string
	}{
		{"detached", func() error { return f.drawAndPresent(t, s) },
			[]string{"wait commit", "present sc1", "wait", "hook", "content sc1", "commit", "content sc0"},
			[]string{"present sc1", "wait", "content sc1", "commit"}},
		{"shown", func() error { return f.present(s) },
			[]string{"wait commit", "wait", "hook", "present sc1", "commit"},
			[]string{"present sc1", "commit"}},
	} {
		h.SyncNextPresent(f.hook(t, h, "hook"))
		f.commitHR = fakeE_FAIL
		if err := tc.frame(); err != nil {
			t.Errorf("%s: present after the first Commit failure: %v", tc.what, err)
		}
		checkEvents(t, tc.what+": failed commit", f.take(), tc.failed...)
		f.commitHR = 0
		if err := f.present(s); err != nil {
			t.Fatal(err)
		}
		checkEvents(t, tc.what+": next frame", f.take(), tc.next...)
	}
}

// A failed commit is only reported from the third one in a row on, with hooks or without, and the
// surface's next present tries again. The hooks run once each. A lost device is reported at once.
func TestCommitFailuresAreReportedFromTheThirdOn(t *testing.T) {
	const deviceRemoved = 0x887A0005
	s, h, f := newFakeHookedSwapChain(t)
	hook := func() {
		t.Helper()
		if !h.SyncNextPresent(f.hook(t, h, "hook")) {
			t.Fatal("SyncNextPresent = false, want true")
		}
	}
	drawn := func() error { return f.drawAndPresent(t, s) }
	undrawn := func() error { return f.presentAll(s.infra) }
	attach := []string{"content sc1", "commit", "content sc0"}
	for i, step := range []struct {
		hooked  bool
		frame   func() error
		hr      uintptr
		wantErr bool
		want    []string
	}{
		{true, drawn, fakeE_FAIL, false, append([]string{"wait commit", "present sc1", "wait", "hook"}, attach...)},
		// The commit is tried again even if only another surface is presented.
		{false, undrawn, fakeE_FAIL, false, attach},
		{false, drawn, fakeE_FAIL, true, append([]string{"present sc1", "wait"}, attach...)},
		{true, undrawn, fakeE_FAIL, true, append([]string{"hook"}, attach...)},
		{false, undrawn, 0, false, attach[:2]},
		{false, undrawn, 0, false, nil},
		// Success starts the count again.
		{true, undrawn, fakeE_FAIL, false, []string{"hook", "commit"}},
		{false, undrawn, fakeE_FAIL, false, []string{"commit"}},
		{true, func() error { return f.present(s) }, 0, false, []string{"wait commit", "wait", "hook", "present sc1", "commit"}},
		{true, undrawn, fakeE_FAIL, false, []string{"hook", "commit"}},
		{false, undrawn, fakeE_FAIL, false, []string{"commit"}},
		{false, drawn, fakeE_FAIL, true, []string{"present sc1", "commit"}},
		{false, drawn, 0, false, []string{"present sc1", "commit"}},
		{false, drawn, 0, false, []string{"present sc1"}},
		{true, undrawn, deviceRemoved, true, []string{"hook", "commit"}},
		{false, undrawn, deviceRemoved, true, []string{"commit"}},
		{false, undrawn, 0, false, []string{"commit"}},
	} {
		if step.hooked {
			hook()
		}
		f.commitHR = step.hr
		if err := step.frame(); (err != nil) != step.wantErr {
			t.Errorf("present %d = %v, want an error: %t", i, err, step.wantErr)
		}
		checkEvents(t, fmt.Sprintf("present %d", i), f.take(), step.want...)
	}

	// Each surface has its own count.
	other := &swapChain{
		infra:       s.infra,
		tree:        &dcompTree{device: s.tree.device, content: s.tree.content},
		bufferCount: frameCount,
	}
	other.setCompositionSwapChain(f.newSwapChain(), false)
	s.commitPending = true
	f.commitHR = fakeE_FAIL
	for i, swapChains := range [][]*swapChain{{s}, {s}, {other}, {other}} {
		// s is tried again with other, too.
		if err := f.presentAll(s.infra, swapChains...); (err != nil) != (i >= 2) {
			t.Errorf("two surfaces: present %d = %v", i, err)
		}
	}
	if s.tree.commitFailures != 2 || other.tree.commitFailures != 2 {
		t.Errorf("failures = %d, %d, want 2, 2", s.tree.commitFailures, other.tree.commitFailures)
	}

	// A released swap chain is not tried again.
	f.commitHR = 0
	s.release()
	if len(s.infra.hooks.retry) != 1 {
		t.Errorf("%d swap chains to try again, want 1", len(s.infra.hooks.retry))
	}
	f.take()
	if err := f.presentAll(s.infra); err != nil {
		t.Error(err)
	}
	checkEvents(t, "after the release", f.take(), "content sc2", "commit")
}

// A frame drawn to the shown swap chain cannot wait for a hook any more, so none is accepted until its
// present. One drawn to another swap chain can.
func TestSyncNextPresentRefusesHooksOfStartedFrame(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	add := func(what string, want bool) {
		t.Helper()
		if got := h.SyncNextPresent(f.hook(t, h, what)); got != want {
			t.Errorf("SyncNextPresent %s = %t, want %t", what, got, want)
		}
	}
	present := func(what string, want ...string) {
		t.Helper()
		if err := f.present(s); err != nil {
			t.Fatal(err)
		}
		checkEvents(t, what, f.take(), want...)
	}

	f.draw(t, s)
	add("late", false)
	add("late again", false)
	present("frame without a hook", "present sc0")
	present("next present", "present sc0") // The refused hooks never run.

	add("early", true)
	f.draw(t, s)
	add("after the early one", true)
	present("frame with hooks", "wait commit", "present sc1", "wait", "early", "after the early one", "content sc1", "commit")

	// If the frame of an accepted hook has to go to the shown swap chain, no other one is accepted.
	s.releaseSpare()
	add("early", true)
	s.beginFrame()
	s.frameBegun() // The drivers go on like this if detach fails.
	add("after a failed detach", false)
	present("frame without another swap chain", "wait commit", "wait", "early", "present sc1", "commit")

	// A failed present leaves the frame drawn for the next one.
	f.draw(t, s)
	f.presentHR = fakeE_FAIL
	if err := f.present(s); err == nil {
		t.Error("present succeeded, want the injected Present failure")
	}
	add("after a failed present", false)
	f.presentHR = 0
	f.take()
	present("retried frame", "present sc1")
	add("after the present", true)
}

// Whether a frame starts and whether a hook is accepted are decided in one step: every accepted hook runs
// with a frame that no visual shows yet.
func TestSyncNextPresentRacesWithFrameStart(t *testing.T) {
	s, h, _ := newFakeHookedSwapChain(t)
	for range 2000 {
		accepted := make(chan bool)
		go func() { accepted <- h.SyncNextPresent(func() {}) }()
		s.beginFrame()
		detach := s.detachRequested()
		if ok := <-accepted; ok != detach {
			t.Fatalf("SyncNextPresent = %t, but the frame waits for hooks: %t", ok, detach)
		}
		s.infra.hooks.beginPresent()
		s.infra.hooks.presenting = nil
	}
}

func TestSyncNextPresentAcceptsAndDropsHooks(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	if h.SyncNextPresent(nil) {
		t.Error("SyncNextPresent(nil) = true, want false")
	}
	if (&compositionHost{hooks: h.hooks}).SyncNextPresent(func() {}) {
		t.Error("SyncNextPresent without a DirectComposition tree = true, want false")
	}

	// A hook registered in a hook is for the next present.
	h.SyncNextPresent(func() { h.SyncNextPresent(f.hook(t, h, "nested")) })
	if err := f.drawAndPresent(t, s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present", f.take(), "wait commit", "present sc1", "wait", "content sc1", "commit")
	if err := f.drawAndPresent(t, s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "next present", f.take(), "wait commit", "present sc0", "wait", "nested", "content sc0", "commit")

	// The hooks of a disposed surface are dropped, and only its.
	other := &compositionHost{tree: &dcompTree{device: h.tree.device, content: h.tree.content}, hooks: h.hooks}
	other.SyncNextPresent(f.hook(t, other, "other"))
	h.SyncNextPresent(f.hook(t, h, "hook"))
	h.hooks.drop(h.tree)
	if err := f.presentAll(s.infra); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present after a disposal", f.take(), "other", "commit")

	// Without a main thread there is nowhere to run a hook.
	h.hooks.setRunner(nil)
	if h.SyncNextPresent(func() {}) {
		t.Error("SyncNextPresent without a main-thread runner = true, want false")
	}
}

// A swap chain kept from before a reallocation has the wrong size or alpha mode for the next frame.
func TestSyncNextPresentDropsUnfitSpareSwapChain(t *testing.T) {
	s, h, f := newFakeHookedSwapChain(t)
	sc0, sc1 := f.chains[0], f.chains[1]
	if err := s.resize(2000, 1000); err != nil {
		t.Fatal(err)
	}
	if s.spare != nil || f.releases[uintptr(unsafe.Pointer(sc1))] != 1 {
		t.Error("the spare swap chain was kept over a resize")
	}

	// Neither is the shown one kept, if the detached one is resized before its present.
	s.spare = f.newSwapChain()
	h.SyncNextPresent(f.hook(t, h, "hook"))
	if err := s.detach(); err != nil {
		t.Fatal(err)
	}
	if err := s.resize(3000, 1000); err != nil {
		t.Fatal(err)
	}
	f.take()
	if err := f.present(s); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "present", f.take(), "wait commit", "present sc2", "wait", "hook", "content sc2", "commit")
	if s.spare != nil || f.releases[uintptr(unsafe.Pointer(sc0))] != 1 {
		t.Error("the replaced swap chain was kept for frames of another size")
	}
}

// graphics11 must wait for the GPU between the present and the commit. GGFX_DIRECTX=warp runs it without
// a GPU.
func TestGraphics11WaitsForNewSwapChainBeforeAttaching(t *testing.T) {
	t.Setenv("GGFX_DIRECTX", os.Getenv("GGFX_DIRECTX")+",version=11")
	gr, err := NewGraphics()
	if err != nil {
		t.Skipf("no Direct3D 11 device: %v", err)
	}
	g := gr.(*graphics11)
	defer func() {
		if err := g.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if err := g.Initialize(); err != nil {
		t.Fatal(err)
	}
	sc, f := newFakeCompositionSwapChain(t)
	f.take()

	// Record the end of the query that waitForGPUIdle waits for. The context's class has methods past
	// those of the interface, which its library calls through the same table.
	realVtbl := g.deviceContext.vtbl
	slots := *(*[160]uintptr)(unsafe.Pointer(realVtbl))
	vtbl := (*_ID3D11DeviceContext_Vtbl)(unsafe.Pointer(&slots))
	vtbl.End = syscall.NewCallback(func(this, async uintptr) uintptr {
		f.events = append(f.events, "query")
		r, _, _ := syscall.SyscallN(realVtbl.End, this, async)
		return r
	})
	g.deviceContext.vtbl = vtbl
	defer func() { g.deviceContext.vtbl = realVtbl }()

	surfaces := g.surfaces
	g.surfaces = append(slices.Clone(surfaces), &surface11{
		swapChain:   sc,
		drawn:       true,
		screenImage: &image11{texture: &_ID3D11Texture2D{}},
	})
	defer func() { g.surfaces = surfaces }()
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	checkEvents(t, "End", f.take(), "present sc0", "query", "content sc0", "commit")
}

// graphics12 must wait for the command queue between the present and the commit.
func TestGraphics12WaitsForNewSwapChainBeforeAttaching(t *testing.T) {
	g, _ := newFakeGraphics12(t)
	s := newFakeSurface12(g)
	sc, f := newFakeCompositionSwapChain(t)
	f.take()
	s.swapChain.swapChain = sc.swapChain
	s.swapChain.tree = sc.tree
	s.swapChain.attachPending = true

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	drawFakeScreen(t, g, s)
	// End signals the fence once to end the frame, and presentDesktop once more to wait.
	before := g.fenceValues[0]
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	if got := g.fenceValues[0] - before; got != 2 {
		t.Errorf("the queue was signaled %d times, want 2", got)
	}
	checkEvents(t, "End", f.take(), "present sc0", "content sc0", "commit")
}

// skipDX12 skips the test as something is missing here, or fails it with GGFX_DX12_STRICT=1, as on CI.
func skipDX12(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("GGFX_DX12_STRICT") == "1" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

// newTestCompositionWindow returns a window that shows nothing but its DirectComposition tree.
func newTestCompositionWindow(t *testing.T) windows.HWND {
	t.Helper()
	user32 := windows.NewLazySystemDLL("user32.dll")
	class, err := windows.UTF16PtrFromString("STATIC")
	if err != nil {
		t.Fatal(err)
	}
	const (
		wsPopup        = 0x80000000
		wsExNoActivate = 0x08000000
		wsExToolWindow = 0x00000080
	)
	// The window is not shown: the tests need its visual tree, not what is on the display.
	h, _, err := user32.NewProc("CreateWindowExW").Call(
		_WS_EX_NOREDIRECTIONBITMAP|wsExNoActivate|wsExToolWindow, uintptr(unsafe.Pointer(class)), 0, wsPopup,
		0, 0, 320, 240, 0, 0, 0, 0)
	if h == 0 {
		skipDX12(t, "no window can be created: %v", err)
	}
	t.Cleanup(func() { _, _, _ = user32.NewProc("DestroyWindow").Call(h) })
	return windows.HWND(h)
}

// Replacing the swap chain for SetOpaque must work with the real Direct3D and DirectComposition: a
// swap chain that no visual shows can be presented, resized and replaced, and is attached by the
// frame's present. GGFX_DIRECTX=warp runs it without a GPU.
func TestSetOpaqueReplacesSwapChainWithRealDevice(t *testing.T) {
	// The compositor makes only a few frames per second while a remote session is disconnected.
	limit := commitWaitLimit
	commitWaitLimit = 10 * time.Second
	defer func() { commitWaitLimit = limit }()

	for _, version := range []string{"11", "12"} {
		t.Run("Direct3D"+version, func(t *testing.T) {
			// A window belongs to the thread that made it.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			t.Setenv("GGFX_DIRECTX", os.Getenv("GGFX_DIRECTX")+",version="+version)
			g, err := NewGraphics()
			if err != nil {
				skipDX12(t, "no Direct3D %s device: %v", version, err)
			}
			defer func() {
				if err := g.(interface{ Close() error }).Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			if err := g.Initialize(); err != nil {
				t.Fatal(err)
			}
			if !g.(interface{ SupportsDirectComposition() bool }).SupportsDirectComposition() {
				skipDX12(t, "DirectComposition is not available")
			}

			surface, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
				Kind: graphicsdriver.SurfaceKindHWND,
				HWND: graphicsdriver.HWND(newTestCompositionWindow(t)),
			})
			if err != nil {
				t.Fatal(err)
			}
			// Direct3D 12 disposes a surface between Begin and End.
			defer func() {
				if err := g.Begin(); err != nil {
					t.Error(err)
				}
				surface.Dispose()
				if err := g.End(graphicsdriver.FlushModePresent); err != nil {
					t.Error(err)
				}
			}()

			chain := func() *swapChain {
				if s, ok := surface.(*surface11); ok {
					return s.swapChain
				}
				return surface.(*surface12).swapChain
			}

			// frame presents a width x height frame. replaced reports whether the swap chain must be
			// a new one in the frame.
			hasRunner := false
			frame := func(width, height int, newScreen, replaced bool) {
				t.Helper()
				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				if newScreen {
					if _, err := surface.NewScreenImage(width, height); err != nil {
						t.Fatal(err)
					}
				}
				var sc *swapChain
				var err error
				switch g := g.(type) {
				case *graphics11:
					s := surface.(*surface11)
					err, sc = g.beginSurfaceDraw(s), s.swapChain
				case *graphics12:
					s := surface.(*surface12)
					err, sc = g.beginSurfaceDraw(s), s.swapChain
				}
				if err != nil {
					t.Fatal(err)
				}
				// The frame must be drawn to the swap chain that is presented.
				var target, buffer unsafe.Pointer
				switch s := surface.(type) {
				case *surface11:
					target = unsafe.Pointer(s.screenImage.texture)
					buffer, err = sc.getBuffer(0, &_IID_ID3D11Texture2D)
				case *surface12:
					target = unsafe.Pointer(s.renderTargets[s.backBufferIndex])
					var i int
					if i, err = sc.currentBackBufferIndex(); err != nil {
						t.Fatal(err)
					}
					buffer, err = sc.getBuffer(uint32(i), &_IID_ID3D12Resource)
				}
				if err != nil {
					t.Fatal(err)
				}
				(*_ID3D12Resource)(buffer).Release() // Any kind of buffer is an IUnknown.
				if target != buffer {
					t.Error("the screen is not the current back buffer of the swap chain")
				}
				if sc.attachPending != replaced {
					t.Errorf("before the present: attachPending = %t, want %t", sc.attachPending, replaced)
				}
				var late int
				if hasRunner {
					// The frame can only wait for another hook if no visual shows its swap chain yet.
					if got := surface.(graphicsdriver.UnderlaySurface).SyncNextPresent(func() { late++ }); got != replaced {
						t.Errorf("SyncNextPresent after the first draw = %t, want %t", got, replaced)
					}
				}
				if err := g.End(graphicsdriver.FlushModePresent); err != nil {
					t.Fatal(err)
				}
				if (late == 1) != (hasRunner && replaced) {
					t.Errorf("the hook registered after the first draw ran %d times", late)
				}
				if sc.attachPending || sc.commitPending || sc.previous != nil {
					t.Errorf("after the present: attachPending = %t, commitPending = %t, previous = %p, want none", sc.attachPending, sc.commitPending, sc.previous)
				}
			}

			u := surface.(graphicsdriver.UnderlaySurface)
			frame(320, 240, true, true)
			frame(320, 240, false, false)
			for i := range 6 {
				u.SetOpaque(i%2 != 0)
				frame(320, 240, false, true)
				frame(320, 240, false, false)
			}
			// A resize that grows the buffers, alone and along with an alpha mode change.
			frame(1500, 900, true, false)
			u.SetOpaque(false)
			frame(3000, 1200, true, true)
			// An alpha mode change before the replacement was presented.
			u.SetOpaque(true)
			if err := g.Begin(); err != nil {
				t.Fatal(err)
			}
			if _, err := surface.NewScreenImage(320, 240); err != nil {
				t.Fatal(err)
			}
			if err := g.End(graphicsdriver.FlushModePresent); err != nil {
				t.Fatal(err)
			}
			u.SetOpaque(false)
			frame(320, 240, false, true)

			// Hooks run once each, on the frame drawn after they are registered. The frame is in
			// another swap chain, whatever else changes with it.
			if u.SyncNextPresent(func() {}) {
				t.Error("SyncNextPresent without a main-thread runner = true, want false")
			}
			g.(graphicsdriver.MainThreadRunner).SetMainThreadRunner(func(f func()) { f() })
			hasRunner = true
			d := surface.(graphicsdriver.DCompSurface)
			visual, err := d.CreateUnderlayVisual()
			if err != nil {
				t.Fatal(err)
			}
			var ran, registered int
			hook := func() {
				t.Helper()
				registered++
				if !u.SyncNextPresent(func() {
					ran++
					r := image.Rect(ran, ran, ran+100, ran+100)
					if err := d.SetUnderlayVisualBounds(visual, r, r, true); err != nil {
						t.Error(err)
					}
					if err := d.CommitDComp(); err != nil {
						t.Error(err)
					}
				}) {
					t.Fatal("SyncNextPresent = false, want true")
				}
			}
			// bufferRefs returns the number of references to a buffer of the current swap chain.
			bufferRefs := func() uint32 {
				t.Helper()
				iid := &_IID_ID3D11Texture2D
				if version == "12" {
					iid = &_IID_ID3D12Resource
				}
				b, err := chain().getBuffer(0, iid)
				if err != nil {
					t.Fatal(err)
				}
				// Both kinds of buffers are IUnknown.
				return (*_ID3D12Resource)(b).Release()
			}
			refs := map[*_IDXGISwapChain]uint32{}
			for i := range 20 {
				hook()
				switch i {
				case 5:
					u.SetOpaque(true)
				case 10:
					if chain().spare == nil {
						t.Error("no spare swap chain after frames with a hook")
					}
					if err := g.(interface{ Trim() error }).Trim(); err != nil {
						t.Fatal(err)
					}
					if chain().spare != nil {
						t.Error("Trim kept the spare swap chain")
					}
				}
				frame(320+i/15*3000, 240, i == 15, true)
				if ran != registered {
					t.Fatalf("frame %d: %d hooks ran, want %d", i, ran, registered)
				}
				if i%4 == 0 {
					frame(320, 240, false, false)
				}
				// The last frames alternate between the same two swap chains.
				if i < 16 {
					continue
				}
				if n, ok := refs[chain().swapChain]; ok && bufferRefs() != n {
					t.Errorf("frame %d: %d references to the back buffer, want %d as before", i, bufferRefs(), n)
				}
				refs[chain().swapChain] = bufferRefs()
			}
			if len(refs) != 2 {
				t.Errorf("the last frames used %d swap chains, want 2", len(refs))
			}
			// ResizeBuffers needs all the references to the buffers released.
			frame(6000, 1200, true, false)
			// A frame without a hook can wait for one if its swap chain is new all the same.
			u.SetOpaque(false)
			frame(6000, 1200, false, true)

			// No hook is accepted from when the first draw has found none, even before it is done.
			frame(320, 240, false, false)
			sc := chain()
			real := sc.swapChain.vtbl
			slots := *(*[64]uintptr)(unsafe.Pointer(real))
			resized := 0
			vtbl := (*_IDXGISwapChain_Vtbl)(unsafe.Pointer(&slots))
			vtbl.ResizeBuffers = syscall.NewCallback(func(this, count, w, h, format, flags uintptr) uintptr {
				resized++
				if u.SyncNextPresent(func() { t.Error("a refused hook ran") }) {
					t.Error("SyncNextPresent during the first draw = true, want false")
				}
				r, _, _ := syscall.SyscallN(real.ResizeBuffers, this, count, w, h, format, flags)
				return r
			})
			sc.swapChain.vtbl = vtbl
			sc.shrinkRequested = true
			frame(320, 240, false, false)
			sc.swapChain.vtbl = real
			if resized != 1 {
				t.Errorf("ResizeBuffers was called %d times, want 1", resized)
			}
		})
	}
}
