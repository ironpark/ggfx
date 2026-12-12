package ggfx_test

import (
	"image"
	"image/color"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
)

// The native Metal driver's own count of an image's textures agrees with what ggfx counts for
// it from above; the other drivers report nothing. (That the count falls again when the driver
// disposes an image is the driver's own test: ggfx decides when that happens.)
func TestDebugInfoDriverMemory(t *testing.T) {
	// A readback flushes every pending command, the disposals of earlier tests' images too.
	// Drawing first puts the atlas page ggfx already counts for the image on the GPU, so the
	// two counts start from the same images.
	flush := ggfx.NewImage(1, 1)
	defer flush.Deallocate()
	flush.Fill(color.White)
	flush.ReadPixels(make([]byte, 4))

	var before ggfx.DebugInfo
	ggfx.ReadDebugInfo(&before)
	native := host.DriverImplementation() == "zig" && host.CurrentDriver().Library == host.GraphicsLibraryMetal
	if !native {
		if before.Driver.Reported {
			t.Fatalf("Driver = %+v with the %q driver, which counts no memory", before.Driver, host.DriverImplementation())
		}
		return
	}
	if !before.Driver.Reported {
		t.Fatal("Driver.Reported = false with the native Metal driver")
	}
	if before.Driver.DeviceAllocatedBytes <= 0 {
		t.Fatalf("Driver.DeviceAllocatedBytes = %d, want Metal's count", before.Driver.DeviceAllocatedBytes)
	}

	img := ggfx.NewImageWithOptions(image.Rect(0, 0, 200, 100), &ggfx.NewImageOptions{Unmanaged: true})
	img.Fill(color.White)
	img.ReadPixels(make([]byte, 4*200*100))

	var after ggfx.DebugInfo
	ggfx.ReadDebugInfo(&after)
	// What ggfx counts for the images it has on the GPU, atlas pages included: filling the
	// image may have made one.
	counted := func(d *ggfx.DebugInfo) int64 {
		n := d.Isolated.Bytes - d.ScreenBytes
		for _, p := range d.AtlasPages {
			n += p.Bytes
		}
		return n
	}
	want := counted(&after) - counted(&before)
	if want <= 0 {
		t.Fatalf("ggfx counts %d more bytes for a new unmanaged image", want)
	}
	if got := after.Driver.ImageBytes - before.Driver.ImageBytes; got != want {
		t.Errorf("Driver.ImageBytes grew by %d, want %d as ggfx's own count did", got, want)
	}
}
