//go:build windows && (amd64 || arm64)

package zigdriver

import (
	"image"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/drivertest"
	"github.com/ironpark/ggfx/internal/shader"
)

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
		wsPopup                 = 0x80000000
		wsExNoRedirectionBitmap = 0x00200000
		wsExNoActivate          = 0x08000000
		wsExToolWindow          = 0x00000080
	)
	// The window is not shown: the test needs its visual tree, not what is on the display.
	h, _, err := user32.NewProc("CreateWindowExW").Call(
		wsExNoRedirectionBitmap|wsExNoActivate|wsExToolWindow, uintptr(unsafe.Pointer(class)), 0, wsPopup,
		0, 0, 320, 240, 0, 0, 0, 0)
	if h == 0 {
		skipDX12(t, "no window can be created: %v", err)
	}
	t.Cleanup(func() { _, _, _ = user32.NewProc("DestroyWindow").Call(h) })
	return windows.HWND(h)
}

// Frames with hooks must work with the real Direct3D and DirectComposition, whether the hook is
// registered before the frame draws to the surface, after, or without a draw, and across a resize and
// a Trim. GGFX_DIRECTX=warp runs it without a GPU.
func TestDX12SyncNextPresentWithRealDevice(t *testing.T) {
	// A window belongs to the thread that made it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if g.caps.Backend != BackendDX12 {
		skipDX12(t, "not the DirectX 12 driver")
	}
	surface, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
		Kind: graphicsdriver.SurfaceKindHWND,
		HWND: graphicsdriver.HWND(newTestCompositionWindow(t)),
	})
	if err != nil {
		t.Fatal(err)
	}
	s := surface.(*Surface)
	if !s.SupportsUnderlay() {
		skipDX12(t, "DirectComposition is not available")
	}
	if s.SyncNextPresent(func() {}) {
		t.Fatal("SyncNextPresent without a main thread = true, want false")
	}
	g.SetMainThreadRunner(func(fn func()) {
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
	})
	visual, err := s.CreateUnderlayVisual()
	if err != nil {
		t.Fatal(err)
	}

	finished := 0
	lib, finish := *g.lib, g.lib.fnFinishSyncPresent
	lib.fnFinishSyncPresent = purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr {
		finished++
		return call3(finish, dev, errBuf, errCap)
	})
	g.lib = &lib

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: make([]byte, 8*8*4), Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	var screen graphicsdriver.Image
	width := 0
	const (
		noHook = iota
		hookBefore
		hookAfter
		hookTooLate // like hookAfter, but the frame is in the shown swapchain
	)
	frame := func(name string, w, hook int, drawn bool) {
		t.Helper()
		ran := 0
		register := func() {
			t.Helper()
			if s.SyncNextPresent(func() {
				if finished != 0 {
					t.Errorf("%s: the hook ran after the driver finished the present", name)
				}
				ran++
				if err := s.SetUnderlayVisualBounds(visual, image.Rect(ran, 0, 64, 64), image.Rectangle{}, true); err != nil {
					t.Errorf("%s: SetUnderlayVisualBounds: %v", name, err)
				}
				if err := s.CommitDComp(); err != nil {
					t.Errorf("%s: CommitDComp: %v", name, err)
				}
			}) == (hook == hookTooLate) {
				t.Fatalf("%s: SyncNextPresent = %t, want %t", name, hook == hookTooLate, hook != hookTooLate)
			}
		}
		finished = 0
		if hook == hookBefore {
			register()
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if w != width {
			if screen != nil {
				screen.Dispose()
			}
			if screen, err = s.NewScreenImage(w, 240); err != nil {
				t.Fatal(err)
			}
			width = w
		}
		if drawn {
			quad := make([]float32, 4*graphics.VertexFloatCount)
			graphics.QuadVerticesFromDstAndSrc(quad, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
			if err := g.SetVertices(quad, graphics.QuadIndices()); err != nil {
				t.Fatal(err)
			}
			var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
			srcs[0] = src
			region := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(graphics.QuadIndices())}}
			if err := g.DrawTriangles(screen, srcs, sh, region, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
				drivertest.MakeInternalUniforms(prog, w, 240, g.FlipsY()), graphicsdriver.UniformVersions{Internal: uint64(w)}); err != nil {
				t.Fatal(err)
			}
			// The draw reaches the driver before a late hook is registered.
			if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
				t.Fatal(err)
			}
			if err := g.Begin(); err != nil {
				t.Fatal(err)
			}
		}
		if hook == hookAfter || hook == hookTooLate {
			register()
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("%s: End: %v", name, err)
		}
		want := 0
		if hook == hookBefore || hook == hookAfter {
			want = 1
		}
		if ran != want || finished != want {
			t.Errorf("%s: %d hooks ran and %d presents were finished, want %d", name, ran, finished, want)
		}
	}

	frame("hook on the first frame", 320, hookBefore, true)
	for range 3 {
		frame("plain", 320, noHook, true)
		frame("hook", 320, hookBefore, true)
		frame("hook again", 320, hookBefore, true)
		frame("late hook", 320, hookTooLate, true)
	}
	frame("hook without a draw", 320, hookBefore, false)
	frame("hook while growing", 1200, hookBefore, true)
	frame("late hook while growing", 2200, hookTooLate, true)
	if err := g.Trim(); err != nil {
		t.Fatal(err)
	}
	frame("hook after Trim", 2200, hookBefore, true)
	s.SetOpaque(false)
	frame("hook with SetOpaque", 2200, hookBefore, true)
	frame("hook after SetOpaque", 2200, hookBefore, true)
	s.SetOpaque(true)
	frame("late hook with SetOpaque", 2200, hookAfter, true)

	// A disposed surface drops its hooks.
	if !s.SyncNextPresent(func() { t.Error("the hook of a disposed surface ran") }) {
		t.Fatal("SyncNextPresent = false, want true")
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	s.Dispose()
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
}
