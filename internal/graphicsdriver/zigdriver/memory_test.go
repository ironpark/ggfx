//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"errors"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// The driver's memory report follows an image from its creation to its disposal; a backend
// that counts nothing says so.
func TestMemoryStatsFollowsImages(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	base, ok := g.MemoryStats()
	if g.Caps().Backend != BackendMetal {
		if ok {
			t.Fatalf("MemoryStats() = %+v, true on backend %d, which counts no memory", base, g.Caps().Backend)
		}
		return
	}
	if !ok {
		t.Fatal("MemoryStats() = false on Metal")
	}
	if base.Images != 0 || base.ImageBytes != 0 {
		t.Fatalf("a new device reports images: %+v", base)
	}

	frame := func(f func()) {
		t.Helper()
		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		f()
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatalf("End: %v", err)
		}
	}

	var img graphicsdriver.Image
	frame(func() {
		var err error
		if img, err = g.NewImage(64, 32, graphicsdriver.PixelFormatRGBA8); err != nil {
			t.Fatalf("NewImage: %v", err)
		}
	})
	st, _ := g.MemoryStats()
	if st.Images != 1 || st.ImageBytes != 64*32*4 {
		t.Fatalf("after a 64x32 RGBA image: Images = %d, ImageBytes = %d, want 1, %d", st.Images, st.ImageBytes, 64*32*4)
	}
	if st.DeviceAllocatedBytes <= 0 {
		t.Fatalf("DeviceAllocatedBytes = %d, want what Metal says the device allocated", st.DeviceAllocatedBytes)
	}

	frame(func() { img.Dispose() })
	st, _ = g.MemoryStats()
	if st.Images != 0 || st.ImageBytes != 0 {
		t.Fatalf("after disposing the image: Images = %d, ImageBytes = %d, want 0, 0", st.Images, st.ImageBytes)
	}

	// A frame that draws nothing commits nothing to the GPU.
	committed := st.CommandBuffers
	for range 3 {
		frame(func() {})
	}
	st, _ = g.MemoryStats()
	if st.CommandBuffers != committed {
		t.Fatalf("three empty frames committed %d command buffers, want none", st.CommandBuffers-committed)
	}

	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st, ok := g.MemoryStats(); ok {
		t.Fatalf("MemoryStats() on a closed device = %+v, true", st)
	}
}

// A driver library built before ggfx_memory_stats still loads; it only has no report.
func TestLibraryWithoutMemoryStatsLoads(t *testing.T) {
	origOpen, origLookup, origClose, origVersion := openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn
	defer func() {
		openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn = origOpen, origLookup, origClose, origVersion
	}()
	openLibraryHandleFn = func(path string) (string, uintptr, error) { return path, 0xD00D, nil }
	callABIVersionFn = func(uintptr) uint32 { return DriverABIVersion }
	closed := false
	closeLibraryFn = func(uintptr) { closed = true }

	for _, has := range []bool{false, true} {
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if name == "ggfx_memory_stats" && !has {
				return 0, errors.New("symbol not found: " + name)
			}
			return 0x1000, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/fake.so")
		if err != nil || closed {
			t.Fatalf("with ggfx_memory_stats present = %v: openAndVerifyLibrary = %v, closed = %v", has, err, closed)
		}
		if got := lib.fnMemoryStats != 0; got != has {
			t.Fatalf("with ggfx_memory_stats present = %v: resolved = %v", has, got)
		}
	}
}
