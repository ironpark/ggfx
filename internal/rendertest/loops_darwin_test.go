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

//go:build !ios

package rendertest_test

import (
	"fmt"
	"image"
	"image/color"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/host"
)

// loopLayers returns the layers shown over the view's layer for loops: the root the driver adds
// to it, and how many loops that root holds.
func loopLayers() (roots, loops int) {
	count := func(layer objc.ID) int {
		subs := layer.Send(objc.RegisterName("sublayers"))
		if subs == 0 {
			return 0
		}
		return int(objc.Send[uint](subs, objc.RegisterName("count")))
	}
	layer := view.Send(objc.RegisterName("layer"))
	if layer == 0 {
		return 0, 0
	}
	roots = count(layer)
	if roots == 0 {
		return 0, 0
	}
	subs := layer.Send(objc.RegisterName("sublayers"))
	root := objc.Send[objc.ID](subs, objc.RegisterName("objectAtIndex:"), uint(0))
	return roots, count(root)
}

var coreGraphics struct {
	once                sync.Once
	err                 error
	colorSpaceCreateRGB func() uintptr
	colorSpaceRelease   func(uintptr)
	bitmapContextCreate func(data unsafe.Pointer, w, h, bitsPerComponent, bytesPerRow uintptr, space uintptr, info uint32) uintptr
	contextScaleCTM     func(ctx uintptr, sx, sy float64)
	contextRelease      func(uintptr)
}

// renderLoopLayers draws the loops' layers as they are set, not as the compositor animates them
// at some moment, into w x h pixels at scale pixels per point, premultiplied RGBA.
func renderLoopLayers(w, h int, scale float64) (*image.RGBA, error) {
	cg := &coreGraphics
	cg.once.Do(func() {
		lib, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			cg.err = err
			return
		}
		purego.RegisterLibFunc(&cg.colorSpaceCreateRGB, lib, "CGColorSpaceCreateDeviceRGB")
		purego.RegisterLibFunc(&cg.colorSpaceRelease, lib, "CGColorSpaceRelease")
		purego.RegisterLibFunc(&cg.bitmapContextCreate, lib, "CGBitmapContextCreate")
		purego.RegisterLibFunc(&cg.contextScaleCTM, lib, "CGContextScaleCTM")
		purego.RegisterLibFunc(&cg.contextRelease, lib, "CGContextRelease")
	})
	if cg.err != nil {
		return nil, cg.err
	}
	layer := view.Send(objc.RegisterName("layer"))
	subs := layer.Send(objc.RegisterName("sublayers"))
	if subs == 0 || objc.Send[uint](subs, objc.RegisterName("count")) == 0 {
		return nil, fmt.Errorf("the view's layer has no sublayer")
	}
	root := objc.Send[objc.ID](subs, objc.RegisterName("objectAtIndex:"), uint(0))

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	space := cg.colorSpaceCreateRGB()
	defer cg.colorSpaceRelease(space)
	// kCGImageAlphaPremultipliedLast, in memory order R, G, B, A.
	ctx := cg.bitmapContextCreate(unsafe.Pointer(&img.Pix[0]), uintptr(w), uintptr(h), 8, uintptr(img.Stride), space, 1)
	if ctx == 0 {
		return nil, fmt.Errorf("CGBitmapContextCreate failed")
	}
	defer cg.contextRelease(ctx)
	cg.contextScaleCTM(ctx, scale, scale)
	root.Send(objc.RegisterName("renderInContext:"), ctx)
	return img, nil
}

// presentView draws and presents a frame of viewSurface, as a window's frame does.
func presentView(t *testing.T) {
	t.Helper()
	fr, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	screen, ok := fr.Screen(viewSurface, 64, 64)
	if !ok {
		t.Fatal("Screen(64, 64) returned ok=false")
	}
	viewSurface.SetDamage(nil)
	screen.Fill(color.RGBA{0x20, 0x20, 0x20, 0xff})
	if err := fr.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(true); err != nil {
		t.Fatal(err)
	}
}

// TestSurfaceLoops checks that a Metal surface, of either driver, shows the loops it was given
// with its next present, as layers the compositor animates: a rotating sprite, a pulsing
// rectangle and a hopping one; that loops set again keep their layers; and that the layers leave
// with the loops, when the window hides, and return with its next frame.
func TestSurfaceLoops(t *testing.T) {
	if viewSurface == nil {
		t.Skipf("no Metal surface: %v", viewSurfaceErr)
	}
	if !viewSurface.SupportsLoops() {
		t.Fatalf("a Metal surface of driver %q supports no loops", gpuDriverUsed())
	}
	t.Cleanup(func() {
		viewSurface.SetWindowState(host.WindowState{})
		viewSurface.SetLoops(nil)
		presentView(t)
		if roots, _ := loopLayers(); roots != 0 {
			t.Errorf("with no loops, the view's layer has %d sublayers", roots)
		}
	})

	sprite := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	loops := []host.NativeLoop{
		{ID: 1, Bounds: image.Rect(4, 4, 20, 20), Scale: 2, Sprite: sprite, SpriteID: 7, Color: color.NRGBA{0xff, 0x80, 0, 0xff}, Kind: host.NativeLoopRotate, Period: time.Second},
		{ID: 2, Bounds: image.Rect(24, 4, 40, 20), Clip: image.Rect(24, 4, 40, 12), ClipRadius: 2, Scale: 2, Color: color.NRGBA{0x80, 0x80, 0x80, 0xff}, CornerRadius: 3, Kind: host.NativeLoopPulse, Period: 2 * time.Second, MinOpacity: 0.4},
		{ID: 3, Bounds: image.Rect(44, 4, 60, 20), Scale: 2, Color: color.NRGBA{0, 0, 0xff, 0xff}, Kind: host.NativeLoopHop, Period: time.Second, Phase: 250 * time.Millisecond, HopPx: 6},
	}
	if !viewSurface.SetLoops(loops) {
		t.Fatal("SetLoops = false")
	}
	// The caller's sprite is its own again once SetLoops returns.
	for i := range sprite.Pix {
		sprite.Pix[i] = 0
	}
	// Loops change with a present, not before.
	if roots, _ := loopLayers(); roots != 0 {
		t.Fatalf("before a present, the view's layer has %d sublayers", roots)
	}
	presentView(t)
	if roots, n := loopLayers(); roots != 1 || n != len(loops) {
		t.Fatalf("after a present, %d sublayers holding %d loops, want 1 holding %d", roots, n, len(loops))
	}

	// What the layers show: the sprite in its tint, the rectangles in their color, each where
	// its loop is, the second cut to its clip.
	img, err := renderLoopLayers(64, 64, 2)
	if err != nil {
		t.Fatal(err)
	}
	near := func(got, want color.RGBA) bool {
		d := func(a, b uint8) bool { return max(a, b)-min(a, b) < 6 }
		return d(got.R, want.R) && d(got.G, want.G) && d(got.B, want.B) && d(got.A, want.A)
	}
	for _, c := range []struct {
		x, y int
		want color.RGBA
		what string
	}{
		{12, 12, color.RGBA{0xff, 0x80, 0, 0xff}, "the tinted sprite"},
		{12, 26, color.RGBA{}, "below the sprite"},
		{32, 8, color.RGBA{0x80, 0x80, 0x80, 0xff}, "the pulsing rectangle within its clip"},
		{32, 16, color.RGBA{}, "the pulsing rectangle outside its clip"},
		{24, 4, color.RGBA{}, "the clip's rounded corner"},
		{52, 12, color.RGBA{0, 0, 0xff, 0xff}, "the hopping rectangle"},
		{52, 40, color.RGBA{}, "below the hopping rectangle"},
		{2, 2, color.RGBA{}, "outside every loop"},
	} {
		// The layers are drawn without the flip their root has on the screen: from the bottom.
		if got := img.RGBAAt(c.x, img.Rect.Dy()-1-c.y); !near(got, c.want) {
			t.Errorf("%s at (%d, %d) = %v, want %v", c.what, c.x, c.y, got, c.want)
		}
	}

	// The same loops, moved: still one layer each. A sprite's ID names its pixels, so the sprite
	// is given as it was.
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	loops[0].Bounds = image.Rect(4, 30, 20, 46)
	if !viewSurface.SetLoops(loops[:2]) {
		t.Fatal("SetLoops = false")
	}
	presentView(t)
	if roots, n := loopLayers(); roots != 1 || n != 2 {
		t.Fatalf("after two loops were set, %d sublayers holding %d loops, want 1 holding 2", roots, n)
	}

	// A hidden window's surface lets its layers go, and its next frame shows the loops again,
	// though nobody set them again.
	viewSurface.SetWindowState(host.WindowState{Hidden: true})
	if roots, _ := loopLayers(); roots != 0 {
		t.Fatalf("hidden, the view's layer has %d sublayers", roots)
	}
	viewSurface.SetWindowState(host.WindowState{})
	presentView(t)
	if roots, n := loopLayers(); roots != 1 || n != 2 {
		t.Fatalf("shown again, %d sublayers holding %d loops, want 1 holding 2", roots, n)
	}
}
