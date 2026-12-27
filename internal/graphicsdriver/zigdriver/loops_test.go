//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"errors"
	"image"
	"testing"
	"time"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func testNativeLoops() []graphicsdriver.NativeLoop {
	sprite := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	return []graphicsdriver.NativeLoop{
		{ID: 1, Bounds: image.Rect(0, 0, 16, 16), Scale: 2, Sprite: sprite, Kind: graphicsdriver.NativeLoopRotate, Period: time.Second},
		{ID: 2, Bounds: image.Rect(20, 0, 36, 16), Scale: 2, Kind: graphicsdriver.NativeLoopPulse, Period: time.Second, MinOpacity: 0.5},
	}
}

// A surface of a backend that shows no loops says so and takes none.
func TestSurfaceLoopsUnsupportedOnNullBackend(t *testing.T) {
	g := newTestGraphics(t, Options{})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	if g.Caps().Backend != BackendNull {
		t.Skip("a synthetic view handle is for the null backend only")
	}
	surf, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
		Kind:   graphicsdriver.SurfaceKindNSView,
		NSView: graphicsdriver.NSView(0x1234),
	})
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}
	s := surf.(graphicsdriver.LoopedSurface)
	if s.SupportsLoops() {
		t.Error("SupportsLoops() = true on the null backend")
	}
	if s.SetLoops(testNativeLoops()) {
		t.Error("SetLoops() = true on the null backend")
	}
	if s.SetLoops(nil) {
		t.Error("SetLoops(nil) = true on the null backend")
	}
}

// A driver library built before loops were added still loads, and its surfaces show none; one
// with only one of the two functions is taken as having neither.
func TestLibraryWithoutLoopsLoads(t *testing.T) {
	origOpen, origLookup, origClose, origVersion := openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn
	defer func() {
		openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn = origOpen, origLookup, origClose, origVersion
	}()
	openLibraryHandleFn = func(path string) (string, uintptr, error) { return path, 0xD00D, nil }
	callABIVersionFn = func(uintptr) uint32 { return DriverABIVersion }
	closed := false
	closeLibraryFn = func(uintptr) { closed = true }

	for _, c := range []struct {
		supports, set bool
	}{{false, false}, {true, false}, {false, true}, {true, true}} {
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if (name == "ggfx_surface_supports_loops" && !c.supports) || (name == "ggfx_surface_set_loops" && !c.set) {
				return 0, errors.New("symbol not found: " + name)
			}
			return 0x1000, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/fake.so")
		if err != nil || closed {
			t.Fatalf("%+v: openAndVerifyLibrary = %v, closed = %v", c, err, closed)
		}
		want := c.supports && c.set
		if got := lib.fnSurfaceSetLoops != 0; got != want {
			t.Errorf("%+v: ggfx_surface_set_loops resolved = %v, want %v", c, got, want)
		}
		if got := lib.fnSurfaceSupportsLoops != 0; got != want {
			t.Errorf("%+v: ggfx_surface_supports_loops resolved = %v, want %v", c, got, want)
		}
	}

	// Such a library's surfaces show no loops, and nothing is called.
	s := &Surface{g: &Graphics{lib: &library{}, dev: 1}}
	if s.SupportsLoops() {
		t.Error("SupportsLoops() = true with a library that has no loops")
	}
	if s.SetLoops(testNativeLoops()) {
		t.Error("SetLoops() = true with a library that has no loops")
	}
}
