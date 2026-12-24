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
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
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

	chains   []*_IDXGISwapChain
	releases map[uintptr]int

	// commitHR and presentHR are returned by IDCompositionDevice::Commit and
	// IDXGISwapChain::Present.
	commitHR  uintptr
	presentHR uintptr
	// waitErr is returned by wait.
	waitErr error
}

var (
	theFakeComposition   *fakeComposition
	fakeCompositionOnce  sync.Once
	fakeCompSwapVtbl     _IDXGISwapChain_Vtbl
	fakeDCompDeviceVtbl  _IDCompositionDevice_Vtbl
	fakeDCompContentVtbl _IDCompositionVisual_Vtbl
)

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
		return f().presentHR
	})

	fakeDCompDeviceVtbl.Commit = syscall.NewCallback(func(this uintptr) uintptr {
		f().events = append(f().events, "commit")
		return f().commitHR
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

	f := &fakeComposition{releases: map[uintptr]int{}}
	theFakeComposition = f
	t.Cleanup(func() { theFakeComposition = nil })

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

func (f *fakeComposition) present(s *swapChain) error {
	return s.infra.present([]*swapChain{s}, nil, f.wait)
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
	if err := f.present(s); err == nil {
		t.Error("present succeeded, want the injected Commit failure")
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
	if err := f.present(s); err == nil {
		t.Error("present succeeded, want the injected Commit failure")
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
		t.Skipf("no window can be created: %v", err)
	}
	t.Cleanup(func() { _, _, _ = user32.NewProc("DestroyWindow").Call(h) })
	return windows.HWND(h)
}

// Replacing the swap chain for SetOpaque must work with the real Direct3D and DirectComposition: a
// swap chain that no visual shows can be presented, resized and replaced, and is attached by the
// frame's present. GGFX_DIRECTX=warp runs it without a GPU.
func TestSetOpaqueReplacesSwapChainWithRealDevice(t *testing.T) {
	for _, version := range []string{"11", "12"} {
		t.Run("Direct3D"+version, func(t *testing.T) {
			// A window belongs to the thread that made it.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			t.Setenv("GGFX_DIRECTX", os.Getenv("GGFX_DIRECTX")+",version="+version)
			g, err := NewGraphics()
			if err != nil {
				t.Skipf("no Direct3D %s device: %v", version, err)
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
				t.Skip("DirectComposition is not available")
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

			// frame presents a width x height frame. replaced reports whether the swap chain must be
			// a new one in the frame.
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
				if sc.attachPending != replaced {
					t.Errorf("before the present: attachPending = %t, want %t", sc.attachPending, replaced)
				}
				if err := g.End(graphicsdriver.FlushModePresent); err != nil {
					t.Fatal(err)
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
		})
	}
}
