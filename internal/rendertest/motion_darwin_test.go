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
	"bytes"
	"image"
	"image/color"
	"math"
	"runtime"
	"structs"
	"sync"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// The motion tests draw the view's layers as Core Animation shows them at a moment of its clock,
// with a CARenderer: what the window server would show then, with no window and no waiting. The
// same tests run on either Metal driver, which have to show the same.

type motionRect struct {
	_          structs.HostLayout
	X, Y, W, H float64
}

var coreAnimation struct {
	once             sync.Once
	err              error
	currentMediaTime func() float64
	newDevice        func() objc.ID
	colorCreateGray  func(gray, alpha float64) uintptr
	colorRelease     func(uintptr)
}

func loadCoreAnimation() error {
	c := &coreAnimation
	c.once.Do(func() {
		qc, err := purego.Dlopen("/System/Library/Frameworks/QuartzCore.framework/QuartzCore", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			c.err = err
			return
		}
		metal, err := purego.Dlopen("/System/Library/Frameworks/Metal.framework/Metal", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			c.err = err
			return
		}
		purego.RegisterLibFunc(&c.currentMediaTime, qc, "CACurrentMediaTime")
		purego.RegisterLibFunc(&c.newDevice, metal, "MTLCreateSystemDefaultDevice")
		cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			c.err = err
			return
		}
		purego.RegisterLibFunc(&c.colorCreateGray, cg, "CGColorCreateGenericGray")
		purego.RegisterLibFunc(&c.colorRelease, cg, "CGColorRelease")
	})
	return c.err
}

// motionW and motionH are the size in pixels of the frames the motion tests present, at two
// pixels a point.
const (
	motionW, motionH = 400, 300
	motionScale      = 2
)

// layerShots draws the view's layer, over black, into a texture of a point a pixel.
type layerShots struct {
	t        *testing.T
	tex      mtl.Texture
	renderer objc.ID
	w, h     int
	// unseen is what the texture is filled with before the renderer draws: half clear, which
	// nothing drawn over black is, so that a texture not drawn yet can be told.
	unseen []byte
}

// newLayerShots returns what draws the view's layers, for a test that holds its thread.
func newLayerShots(t *testing.T) *layerShots {
	t.Helper()
	if err := loadCoreAnimation(); err != nil {
		t.Skipf("no Core Animation: %v", err)
	}
	dev := coreAnimation.newDevice()
	if dev == 0 {
		t.Skip("no Metal device")
	}
	defer dev.Send(objc.RegisterName("release"))
	s := &layerShots{t: t, w: motionW / motionScale, h: motionH / motionScale}
	// MTLPixelFormatBGRA8Unorm, to be drawn into and read: MTLTextureUsageRenderTarget and
	// ShaderRead, MTLStorageModeShared.
	desc := objc.ID(objc.GetClass("MTLTextureDescriptor")).Send(objc.RegisterName("texture2DDescriptorWithPixelFormat:width:height:mipmapped:"), uintptr(80), uintptr(s.w), uintptr(s.h), false)
	desc.Send(objc.RegisterName("setUsage:"), uintptr(5))
	desc.Send(objc.RegisterName("setStorageMode:"), uintptr(0))
	tex := dev.Send(objc.RegisterName("newTextureWithDescriptor:"), desc)
	if tex == 0 {
		t.Skip("no shared texture on this device")
	}
	s.tex = mtl.NewTexture(tex)
	s.unseen = make([]byte, 4*s.w*s.h)
	for i := range s.unseen {
		s.unseen[i] = 0x7f
	}
	s.renderer = objc.ID(objc.GetClass("CARenderer")).Send(objc.RegisterName("rendererWithMTLTexture:options:"), tex, uintptr(0))
	if s.renderer == 0 {
		s.tex.Release()
		t.Skip("no CARenderer")
	}
	s.renderer.Send(objc.RegisterName("retain"))
	// The view is in no window and its layer has no size, so that it shows nothing of the
	// frames presented but the layers over them. It is drawn in a black layer while the test
	// runs: the renderer draws over what the texture holds, and black leaves nothing of it.
	bounds := motionRect{W: float64(s.w), H: float64(s.h)}
	viewLayer := view.Send(objc.RegisterName("layer"))
	frame := objc.ID(objc.GetClass("CALayer")).Send(objc.RegisterName("layer"))
	frame.Send(objc.RegisterName("setFrame:"), bounds)
	black := coreAnimation.colorCreateGray(0, 1)
	frame.Send(objc.RegisterName("setBackgroundColor:"), black)
	coreAnimation.colorRelease(black)
	// The view's layer goes in before the renderer has the tree: the renderer's next frame
	// shows nothing of a layer added to a tree it already has.
	frame.Send(objc.RegisterName("addSublayer:"), viewLayer)
	s.renderer.Send(objc.RegisterName("setLayer:"), frame)
	s.renderer.Send(objc.RegisterName("setBounds:"), bounds)
	t.Cleanup(func() {
		viewLayer.Send(objc.RegisterName("removeFromSuperlayer"))
		s.renderer.Send(objc.RegisterName("setLayer:"), uintptr(0))
		s.renderer.Send(objc.RegisterName("release"))
		s.tex.Release()
	})
	// A machine whose renderer draws nothing, not even this test's own black layer, has
	// nothing to check the driver's layers by.
	if _, ok := s.shoot(coreAnimation.currentMediaTime(), 5*time.Second); !ok {
		t.Skip("CARenderer draws nothing on this machine")
	}
	return s
}

// at returns what the view's layers show at the host time at, over black, a point a pixel, from
// the top.
func (s *layerShots) at(at float64) *image.RGBA {
	s.t.Helper()
	img, ok := s.shoot(at, 10*time.Second)
	if !ok {
		s.t.Fatal("the renderer, which drew before, drew nothing in 10 s")
	}
	return img
}

// shoot is at, and false when the renderer has not drawn within wait.
func (s *layerShots) shoot(at float64, wait time.Duration) (*image.RGBA, bool) {
	s.t.Helper()
	objc.ID(objc.GetClass("CATransaction")).Send(objc.RegisterName("flush"))
	whole := mtl.Region{Size: mtl.Size{Width: s.w, Height: s.h, Depth: 1}}
	if err := s.tex.ReplaceRegion(whole, 0, s.unseen, 4*s.w); err != nil {
		s.t.Fatal(err)
	}
	s.renderer.Send(objc.RegisterName("beginFrameAtTime:timeStamp:"), at, uintptr(0))
	s.renderer.Send(objc.RegisterName("addUpdateRect:"), motionRect{W: float64(s.w), H: float64(s.h)})
	s.renderer.Send(objc.RegisterName("render"))
	s.renderer.Send(objc.RegisterName("endFrame"))

	// The renderer draws when it will, and tells nobody: wait until the texture is drawn all
	// over, and twice the same.
	drawn := func(bgra []byte) bool {
		for i := 3; i < len(bgra); i += 4 {
			if bgra[i] != 0xff {
				return false
			}
		}
		return true
	}
	bgra, last := make([]byte, 4*s.w*s.h), make([]byte, 4*s.w*s.h)
	for deadline := time.Now().Add(wait); ; {
		if err := s.tex.GetBytes(bgra, 4*s.w, whole, 0); err != nil {
			s.t.Fatal(err)
		}
		if drawn(bgra) && bytes.Equal(bgra, last) {
			break
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		bgra, last = last, bgra
		time.Sleep(200 * time.Microsecond)
	}
	// The texture's rows go up the layer.
	img := image.NewRGBA(image.Rect(0, 0, s.w, s.h))
	for y := range s.h {
		src := bgra[4*s.w*(s.h-1-y):]
		dst := img.Pix[img.Stride*y:]
		for x := range s.w {
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = src[4*x+2], src[4*x+1], src[4*x], src[4*x+3]
		}
	}
	return img, true
}

// The layers are drawn over black: a layer's color shows by the channels it has more of, and a
// white layer's opacity by how bright it is.

func reddish(c color.RGBA) bool {
	return int(c.R) > int(c.G)+0x40 && int(c.R) > int(c.B)+0x40
}

func greenish(c color.RGBA) bool {
	return int(c.G) > int(c.R)+0x40 && int(c.G) > int(c.B)+0x40
}

func bluish(c color.RGBA) bool {
	return int(c.B) > int(c.R)+0x40 && int(c.B) > int(c.G)+0x40
}

// whitish reports a white layer more than half opaque.
func whitish(c color.RGBA) bool {
	return c.R > 0x80 && c.G > 0x80 && c.B > 0x80
}

// boxOf returns the bounds, in points, of the pixels of img that are is.
// colorNear reports whether got is want to within tol on every channel.
func colorNear(got, want color.RGBA, tol int) bool {
	d := func(a, b uint8) bool { return int(a)-int(b) <= tol && int(b)-int(a) <= tol }
	return d(got.R, want.R) && d(got.G, want.G) && d(got.B, want.B) && d(got.A, want.A)
}

func boxOf(img *image.RGBA, is func(color.RGBA) bool) image.Rectangle {
	var box image.Rectangle
	for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
		for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
			if is(img.RGBAAt(x, y)) {
				box = box.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	return box
}

// boxNear reports whether got is want to a point each side, as a layer's edge may fall within one.
func boxNear(got, want image.Rectangle) bool {
	if want.Empty() {
		return got.Empty()
	}
	d := func(a, b int) bool { return a-b <= 1 && b-a <= 1 }
	return d(got.Min.X, want.Min.X) && d(got.Min.Y, want.Min.Y) && d(got.Max.X, want.Max.X) && d(got.Max.Y, want.Max.Y)
}

var (
	red   = color.NRGBA{R: 0xff, A: 0xff}
	green = color.NRGBA{G: 0xff, A: 0xff}
	white = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
)

// presentViewOf draws and presents a frame of viewSurface of w by h pixels.
func presentViewOf(t *testing.T, w, h int) {
	t.Helper()
	fr, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	screen, ok := fr.Screen(viewSurface, w, h)
	if !ok {
		t.Fatalf("Screen(%d, %d) returned ok=false", w, h)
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

// motionTest readies the view for a test of motion layers: a frame of motionW by motionH pixels
// on the screen, so that layers show with no frame more, and nothing over it.
func motionTest(t *testing.T) *layerShots {
	t.Helper()
	if viewSurface == nil {
		t.Skipf("no Metal surface: %v", viewSurfaceErr)
	}
	if caps := viewSurface.MotionCaps(); !caps.Tracks || !caps.CommitNow {
		t.Fatalf("a Metal surface of driver %q shows no motion layers: %+v", gpuDriverUsed(), caps)
	}
	// A transaction and an autorelease pool belong to the thread they began on.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	t.Cleanup(func() { pool.Send(objc.RegisterName("release")) })
	shots := newLayerShots(t)
	viewSurface.SetWindowState(host.WindowState{})
	viewSurface.SetMotionLayers(nil, host.MotionWithFrame)
	presentViewOf(t, motionW, motionH)
	t.Cleanup(func() {
		viewSurface.SetWindowState(host.WindowState{})
		viewSurface.SetMotionLayers(nil, host.MotionWithFrame)
		presentView(t)
		if roots, _ := loopLayers(); roots != 0 {
			t.Errorf("with no motion layers, the view's layer has %d sublayers", roots)
		}
	})
	return shots
}

// part runs f as the part of t named name, on t's own goroutine: the renderer, and the thread it
// was made on, are t's.
func part(t *testing.T, name string, f func()) {
	t.Helper()
	failed := t.Failed()
	f()
	if !failed && t.Failed() {
		t.Logf("the above in: %s", name)
	}
}

func setNow(t *testing.T, layers ...host.MotionLayer) {
	t.Helper()
	if !viewSurface.SetMotionLayers(layers, host.MotionNow) {
		t.Fatal("SetMotionLayers = false")
	}
}

// TestSurfaceMotionTracks checks what a track shows at chosen times, on either Metal driver: the
// times of its values, each easing, a step, the passes, a pass backwards, and what holds before
// the first pass and after the last.
func TestSurfaceMotionTracks(t *testing.T) {
	shots := motionTest(t)

	// The layer at rest: 20 by 10 points at (80, 60), scaled and turned about its middle.
	frame := image.Rect(160, 120, 200, 140)
	rest := image.Rect(80, 60, 100, 70)
	// shown returns the track's property as img shows it, in the track's units.
	shown := func(img *image.RGBA, prop host.MotionProperty) float64 {
		box := boxOf(img, whitish)
		if prop == host.MotionOpacity {
			return float64(img.RGBAAt(90, 65).R) / 0xff
		}
		if box.Empty() {
			return math.NaN()
		}
		switch prop {
		case host.MotionTranslateX:
			return float64(box.Min.X-rest.Min.X) * motionScale
		case host.MotionTranslateY:
			return float64(box.Min.Y-rest.Min.Y) * motionScale
		case host.MotionScale, host.MotionScaleX:
			return float64(box.Dx()) / float64(rest.Dx())
		case host.MotionScaleY:
			return float64(box.Dy()) / float64(rest.Dy())
		}
		panic("not reached")
	}
	// A layer's edge is found to a point: two pixels, a tenth of its width, a fifth of its height.
	tolerance := [...]float64{
		host.MotionOpacity: 0.02, host.MotionTranslateX: 2.01, host.MotionTranslateY: 2.01,
		host.MotionScale: 0.11, host.MotionScaleX: 0.11, host.MotionScaleY: 0.21,
	}

	const sec = time.Second
	inf := math.Inf(1)
	easeInOut := host.MotionEase{Kind: host.MotionBezier, X1: 0.42, Y1: 0, X2: 0.58, Y2: 1}
	step := host.MotionEase{Kind: host.MotionStep}
	tests := []struct {
		name  string
		track host.MotionTrack
		// at are seconds from the track's begin, and want what shows then.
		at, want []float64
	}{
		{
			name:  "linear, even times, without end",
			track: host.MotionTrack{Property: host.MotionTranslateX, Values: []float32{0, 100, 0}, Duration: 10 * sec, Repeat: inf},
			at:    []float64{0.001, 2.5, 5, 7.5, 12.5, 1005},
			want:  []float64{0, 50, 100, 50, 50, 100},
		},
		{
			name: "times",
			track: host.MotionTrack{
				Property: host.MotionOpacity, Values: []float32{1, 0.5, 0}, Times: []float32{0, 0.2, 1},
				Duration: 10 * sec, Repeat: inf,
			},
			at:   []float64{1, 2, 6},
			want: []float64{0.75, 0.5, 0.25},
		},
		{
			name: "step: the earlier value until the later one's time",
			track: host.MotionTrack{
				Property: host.MotionOpacity, Values: []float32{1, 0, 1}, Times: []float32{0, 0.5, 1},
				Eases: []host.MotionEase{step, step}, Duration: 10 * sec, Repeat: inf,
			},
			at:   []float64{0.1, 4.9, 5.1, 9.9, 10.1, 15.1},
			want: []float64{1, 1, 0, 0, 1, 0},
		},
		{
			name: "step after a linear segment",
			track: host.MotionTrack{
				Property: host.MotionTranslateY, Values: []float32{0, 40, 80}, Times: []float32{0, 0.5, 1},
				Eases: []host.MotionEase{{}, step}, Duration: 10 * sec, Repeat: inf,
			},
			at:   []float64{2.5, 7.5, 9.9},
			want: []float64{20, 40, 40},
		},
		{
			name: "a step last, held: the last value after the pass",
			track: host.MotionTrack{
				Property: host.MotionTranslateY, Values: []float32{0, 40}, Eases: []host.MotionEase{step},
				Duration: 10 * sec, Hold: true,
			},
			at:   []float64{5, 15},
			want: []float64{0, 40},
		},
		{
			name: "bezier",
			track: host.MotionTrack{
				Property: host.MotionTranslateX, Values: []float32{0, 100}, Eases: []host.MotionEase{easeInOut},
				Duration: 10 * sec, Repeat: inf,
			},
			// cubic-bezier(0.42, 0, 0.58, 1) is symmetric, and a quarter of the way in at 0.1292.
			at:   []float64{5, 2.5, 7.5},
			want: []float64{50, 12.92, 87.08},
		},
		{
			name:  "one pass, not held: at rest before and after",
			track: host.MotionTrack{Property: host.MotionScale, Values: []float32{2, 4}, Duration: 10 * sec},
			at:    []float64{-5, 5, 15},
			want:  []float64{1, 3, 1},
		},
		{
			name:  "three passes, held: the first value before, the last after",
			track: host.MotionTrack{Property: host.MotionScaleX, Values: []float32{2, 4}, Duration: 10 * sec, Repeat: 3, Hold: true},
			at:    []float64{-5, 5, 25, 35},
			want:  []float64{2, 3, 3, 4},
		},
		{
			name:  "alternate: every other pass backwards",
			track: host.MotionTrack{Property: host.MotionScaleY, Values: []float32{0, 10}, Duration: 10 * sec, Repeat: 3, Alternate: true, Hold: true},
			at:    []float64{2, 12, 22, 35},
			want:  []float64{2, 8, 2, 10},
		},
		{
			name:  "alternate, two passes, held: back at the first value",
			track: host.MotionTrack{Property: host.MotionTranslateX, Values: []float32{0, 100}, Duration: 10 * sec, Repeat: 2, Alternate: true, Hold: true},
			at:    []float64{12, 25},
			want:  []float64{80, 0},
		},
		{
			name:  "half a pass, held",
			track: host.MotionTrack{Property: host.MotionTranslateX, Values: []float32{0, 100}, Duration: 10 * sec, Repeat: 0.5, Hold: true},
			at:    []float64{2, 8},
			want:  []float64{20, 50},
		},
		{
			name:  "one value: no motion",
			track: host.MotionTrack{Property: host.MotionTranslateY, Values: []float32{-60}},
			at:    []float64{-100, 0, 100},
			want:  []float64{-60, -60, -60},
		},
	}
	for _, tc := range tests {
		part(t, tc.name, func() {
			track := tc.track
			// The two clocks are read as near each other as here, by the driver too.
			begin, hostBegin := time.Now(), coreAnimation.currentMediaTime()
			track.Begin = begin
			setNow(t, host.MotionLayer{
				ID: 1, Frame: frame, Scale: motionScale, AnchorX: 20, AnchorY: 10,
				Content: host.MotionContent{Kind: host.MotionRect, Color: white},
				Tracks:  []host.MotionTrack{track},
			})
			for i, at := range tc.at {
				got, want := shown(shots.at(hostBegin+at), track.Property), tc.want[i]
				if !(math.Abs(got-want) <= tolerance[track.Property]) {
					t.Errorf("at %gs: shows %g, want %g", at, got, want)
				}
			}
		})
	}

	// With no Begin a track starts at the call.
	part(t, "no begin", func() {
		hostBegin := coreAnimation.currentMediaTime()
		setNow(t, host.MotionLayer{
			ID: 1, Frame: frame, Scale: motionScale,
			Content: host.MotionContent{Kind: host.MotionRect, Color: white},
			Tracks:  []host.MotionTrack{{Property: host.MotionTranslateX, Values: []float32{0, 100}, Duration: 10 * sec}},
		})
		if got := shown(shots.at(hostBegin+5), host.MotionTranslateX); math.Abs(got-50) > 2.01 {
			t.Errorf("5 s after the call: shows %g, want 50", got)
		}
	})
}

// TestSurfaceMotionLayers checks where layers show, on either Metal driver: the order of a
// layer's scale, turn and move, its anchor, a layer in another, the order of the list, a clip,
// and a sprite.
func TestSurfaceMotionLayers(t *testing.T) {
	shots := motionTest(t)
	now := coreAnimation.currentMediaTime()
	constant := func(prop host.MotionProperty, v float32) host.MotionTrack {
		return host.MotionTrack{Property: prop, Values: []float32{v}}
	}
	rect := func(c color.NRGBA) host.MotionContent {
		return host.MotionContent{Kind: host.MotionRect, Color: c}
	}
	const quarter = math.Pi / 2

	part(t, "turns clockwise about its anchor", func() {
		// 20 by 10 points at (80, 60), turned a quarter about its top left: it hangs down from
		// there, to the left.
		setNow(t, host.MotionLayer{
			ID: 1, Frame: image.Rect(160, 120, 200, 140), Scale: motionScale, Content: rect(red),
			Tracks: []host.MotionTrack{constant(host.MotionRotate, quarter)},
		})
		if got, want := boxOf(shots.at(now), reddish), image.Rect(70, 60, 80, 80); !boxNear(got, want) {
			t.Errorf("shows at %v, want %v", got, want)
		}
		// An anchor outside the layer: 10 points right of it, level with its top.
		setNow(t, host.MotionLayer{
			ID: 1, Frame: image.Rect(160, 120, 200, 140), Scale: motionScale, AnchorX: 60, Content: rect(red),
			Tracks: []host.MotionTrack{constant(host.MotionRotate, quarter)},
		})
		if got, want := boxOf(shots.at(now), reddish), image.Rect(100, 30, 110, 50); !boxNear(got, want) {
			t.Errorf("about an anchor outside it: shows at %v, want %v", got, want)
		}
	})

	part(t, "scales, then turns, then moves along the screen", func() {
		// 20 by 10 points about (90, 65): twice as wide, then a quarter turn, 10 by 40, then 10
		// points right.
		layer := host.MotionLayer{
			ID: 1, Frame: image.Rect(160, 120, 200, 140), Scale: motionScale, AnchorX: 20, AnchorY: 10, Content: rect(red),
			Tracks: []host.MotionTrack{
				constant(host.MotionTranslateX, 20), constant(host.MotionRotate, quarter), constant(host.MotionScaleX, 2),
			},
		}
		setNow(t, layer)
		want := image.Rect(95, 45, 105, 85)
		if got := boxOf(shots.at(now), reddish); !boxNear(got, want) {
			t.Errorf("shows at %v, want %v", got, want)
		}
		// The same, each track moving, at rest at the same values.
		begin, hostBegin := time.Now(), coreAnimation.currentMediaTime()
		moving := func(prop host.MotionProperty, from, to float32) host.MotionTrack {
			return host.MotionTrack{Property: prop, Values: []float32{from, to}, Duration: 10 * time.Second, Begin: begin, Hold: true}
		}
		layer.Tracks = []host.MotionTrack{
			moving(host.MotionScaleX, 1, 3), moving(host.MotionRotate, 0, 2*quarter), moving(host.MotionTranslateX, 0, 40),
		}
		setNow(t, layer)
		if got := boxOf(shots.at(hostBegin+5), reddish); !boxNear(got, want) {
			t.Errorf("moving, halfway: shows at %v, want %v", got, want)
		}
		// At the end: three times as wide, half a turn, 20 points right.
		if got, want := boxOf(shots.at(hostBegin+20), reddish), image.Rect(80, 60, 140, 70); !boxNear(got, want) {
			t.Errorf("moving, ended: shows at %v, want %v", got, want)
		}
	})

	part(t, "a layer in another moves, turns and fades with it", func() {
		// A group with no size at (50, 50), turned a quarter and half clear. In it, 20 by 10
		// points at (10, 0), moved 20 points along the group's x, which points down the screen.
		group := host.MotionLayer{
			ID: 10, Frame: image.Rect(100, 100, 100, 100), Scale: motionScale,
			Tracks: []host.MotionTrack{constant(host.MotionRotate, quarter), constant(host.MotionOpacity, 0.5)},
		}
		child := host.MotionLayer{
			ID: 11, Parent: 10, Frame: image.Rect(20, 0, 60, 20), Scale: motionScale, Content: rect(white),
			Tracks: []host.MotionTrack{constant(host.MotionTranslateX, 40)},
		}
		setNow(t, group, child)
		img := shots.at(now)
		half := func(c color.RGBA) bool { return c.R > 0x60 && c.R < 0xa0 }
		if got, want := boxOf(img, half), image.Rect(40, 80, 50, 100); !boxNear(got, want) {
			t.Errorf("shows half clear at %v, want %v", got, want)
		}
		if got := boxOf(img, func(c color.RGBA) bool { return c.R >= 0xa0 }); !got.Empty() {
			t.Errorf("shows opaque at %v, in a group half clear", got)
		}
		// The group's anchor is the point its layers turn about: 30 points right of its frame,
		// where the moved child's near corner is, which stays there, at (80, 50).
		group.AnchorX = 60
		setNow(t, group, child)
		if got, want := boxOf(shots.at(now), half), image.Rect(70, 50, 80, 70); !boxNear(got, want) {
			t.Errorf("about the group's anchor: shows at %v, want %v", got, want)
		}
		// The child turns about its own anchor within the turned group: back upright.
		group.AnchorX = 0
		child.Tracks = []host.MotionTrack{constant(host.MotionRotate, -quarter)}
		setNow(t, group, child)
		if got, want := boxOf(shots.at(now), half), image.Rect(50, 60, 70, 70); !boxNear(got, want) {
			t.Errorf("the child turned back: shows at %v, want %v", got, want)
		}
	})

	part(t, "the later in the list is over the earlier", func() {
		a := host.MotionLayer{ID: 1, Frame: image.Rect(20, 20, 60, 60), Scale: motionScale, Content: rect(red)}
		b := host.MotionLayer{ID: 2, Frame: image.Rect(40, 40, 80, 80), Scale: motionScale, Content: rect(green)}
		setNow(t, a, b)
		if got := shots.at(now).RGBAAt(25, 25); !greenish(got) {
			t.Errorf("where both are: %v, want the later, green", got)
		}
		// The same layers the other way round.
		setNow(t, b, a)
		if got := shots.at(now).RGBAAt(25, 25); !reddish(got) {
			t.Errorf("where both are, the order turned: %v, want the later, red", got)
		}
		// And among the layers of one group.
		group := host.MotionLayer{ID: 9, Frame: image.Rect(20, 20, 20, 20), Scale: motionScale}
		a.Parent, b.Parent = 9, 9
		setNow(t, group, a, b)
		if got := shots.at(now).RGBAAt(35, 35); !greenish(got) {
			t.Errorf("where both are, in a group: %v, want the later, green", got)
		}
		setNow(t, group, b, a)
		if got := shots.at(now).RGBAAt(35, 35); !reddish(got) {
			t.Errorf("where both are, in a group, the order turned: %v, want the later, red", got)
		}
	})

	part(t, "a clip stays where it is", func() {
		// 20 by 10 points at (80, 60), cut to its left half and moved 5 points right.
		layer := host.MotionLayer{
			ID: 1, Frame: image.Rect(160, 120, 200, 140), Clip: image.Rect(160, 120, 180, 140), Scale: motionScale, Content: rect(red),
			Tracks: []host.MotionTrack{constant(host.MotionTranslateX, 10)},
		}
		setNow(t, layer)
		if got, want := boxOf(shots.at(now), reddish), image.Rect(85, 60, 90, 70); !boxNear(got, want) {
			t.Errorf("shows at %v, want %v", got, want)
		}
		// No clip: all of it shows where it went, though outside its frame.
		layer.Clip = image.Rectangle{}
		setNow(t, layer)
		if got, want := boxOf(shots.at(now), reddish), image.Rect(85, 60, 105, 70); !boxNear(got, want) {
			t.Errorf("with no clip: shows at %v, want %v", got, want)
		}
		// A clip cuts the layers in the layer too.
		group := host.MotionLayer{ID: 9, Frame: image.Rect(160, 120, 200, 140), Clip: image.Rect(160, 120, 180, 130), Scale: motionScale}
		child := host.MotionLayer{ID: 1, Parent: 9, Frame: image.Rect(0, 0, 40, 20), Scale: motionScale, Content: rect(red)}
		setNow(t, group, child)
		if got, want := boxOf(shots.at(now), reddish), image.Rect(80, 60, 90, 65); !boxNear(got, want) {
			t.Errorf("in a clipped group: shows at %v, want %v", got, want)
		}
	})

	part(t, "a sprite, named by its ID and version", func() {
		// 8 by 4 pixels, the left half red and the right blue, shown 20 by 10 points at (10, 50).
		sprite := image.NewRGBA(image.Rect(0, 0, 8, 4))
		paint := func(left, right color.RGBA) {
			for y := range 4 {
				for x := range 8 {
					c := left
					if x >= 4 {
						c = right
					}
					sprite.SetRGBA(x, y, c)
				}
			}
		}
		paint(color.RGBA{R: 0xff, A: 0xff}, color.RGBA{B: 0xff, A: 0xff})
		layer := host.MotionLayer{
			ID: 1, Frame: image.Rect(20, 100, 60, 120), Scale: motionScale, AnchorX: 20, AnchorY: 10,
			Content: host.MotionContent{Kind: host.MotionSprite, SpriteID: 5, SpriteVersion: 1, Sprite: sprite},
		}
		setNow(t, layer)
		img := shots.at(now)
		if got, want := boxOf(img, reddish), image.Rect(10, 50, 20, 60); !boxNear(got, want) {
			t.Errorf("the red half shows at %v, want %v", got, want)
		}
		if got, want := boxOf(img, bluish), image.Rect(20, 50, 30, 60); !boxNear(got, want) {
			t.Errorf("the blue half shows at %v, want %v", got, want)
		}
		// Its rows go down the screen, and its colors are its own: the top half green over a
		// bottom half of a blue that is not full.
		for y := range 4 {
			for x := range 8 {
				c := color.RGBA{G: 0xff, A: 0xff}
				if y >= 2 {
					c = color.RGBA{R: 0x20, G: 0x40, B: 0xc0, A: 0xff}
				}
				sprite.SetRGBA(x, y, c)
			}
		}
		layer.Content.SpriteVersion = 7
		setNow(t, layer)
		img = shots.at(now)
		if got, want := boxOf(img, greenish), image.Rect(10, 50, 30, 55); !boxNear(got, want) {
			t.Errorf("the green top half shows at %v, want %v", got, want)
		}
		if got, want := boxOf(img, bluish), image.Rect(10, 55, 30, 60); !boxNear(got, want) {
			t.Errorf("the blue bottom half shows at %v, want %v", got, want)
		}
		// The renderer's texture has no color space, so a color comes out as it went in.
		if got, want := img.RGBAAt(20, 58), (color.RGBA{R: 0x20, G: 0x40, B: 0xc0, A: 0xff}); !colorNear(got, want, 3) {
			t.Errorf("the blue of the sprite shows as %v, want %v", got, want)
		}
		paint(color.RGBA{R: 0xff, A: 0xff}, color.RGBA{B: 0xff, A: 0xff})
		layer.Content.SpriteVersion = 1
		setNow(t, layer)

		// Half a turn about its middle: the halves change sides.
		layer.Tracks = []host.MotionTrack{constant(host.MotionRotate, 2*quarter)}
		setNow(t, layer)
		if got, want := boxOf(shots.at(now), bluish), image.Rect(10, 50, 20, 60); !boxNear(got, want) {
			t.Errorf("turned half round, the blue half shows at %v, want %v", got, want)
		}
		layer.Tracks = nil

		// The same name: the pixels are not looked at, so that giving a layer again costs nothing.
		paint(color.RGBA{G: 0xff, A: 0xff}, color.RGBA{G: 0xff, A: 0xff})
		setNow(t, layer)
		if got := boxOf(shots.at(now), greenish); !got.Empty() {
			t.Errorf("new pixels under the same version show, at %v", got)
		}
		// A new version: they show.
		layer.Content.SpriteVersion = 2
		setNow(t, layer)
		if got, want := boxOf(shots.at(now), greenish), image.Rect(10, 50, 30, 60); !boxNear(got, want) {
			t.Errorf("a new version shows green at %v, want %v", got, want)
		}
		// The caller's pixels are its own again after the call.
		paint(color.RGBA{}, color.RGBA{})
		layer.Frame = layer.Frame.Add(image.Pt(40, 0))
		setNow(t, layer)
		if got, want := boxOf(shots.at(now), greenish), image.Rect(30, 50, 50, 60); !boxNear(got, want) {
			t.Errorf("moved, the caller's pixels cleared: shows green at %v, want %v", got, want)
		}
		// A tint multiplies the sprite.
		layer.Content.Color = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0x80}
		setNow(t, layer)
		if got := shots.at(now).RGBAAt(40, 55); !greenish(got) || got.G < 0x68 || got.G > 0x98 {
			t.Errorf("tinted half clear: %v, want green half as bright", got)
		}
		// No name: the pixels name it.
		paint(color.RGBA{R: 0xff, A: 0xff}, color.RGBA{R: 0xff, A: 0xff})
		layer.Content = host.MotionContent{Kind: host.MotionSprite, Sprite: sprite}
		setNow(t, layer)
		if got, want := boxOf(shots.at(now), reddish), image.Rect(30, 50, 50, 60); !boxNear(got, want) {
			t.Errorf("with no name: shows red at %v, want %v", got, want)
		}
		paint(color.RGBA{B: 0xff, A: 0xff}, color.RGBA{B: 0xff, A: 0xff})
		setNow(t, layer)
		if got, want := boxOf(shots.at(now), bluish), image.Rect(30, 50, 50, 60); !boxNear(got, want) {
			t.Errorf("with no name, new pixels: shows blue at %v, want %v", got, want)
		}
	})

	part(t, "a rounded rectangle", func() {
		setNow(t, host.MotionLayer{
			ID: 1, Frame: image.Rect(40, 40, 120, 120), Scale: motionScale,
			Content: host.MotionContent{Kind: host.MotionRect, Color: red, CornerRadius: 40},
		})
		img := shots.at(now)
		if got := img.RGBAAt(21, 21); reddish(got) {
			t.Errorf("the corner of a circle: %v, want nothing", got)
		}
		if got := img.RGBAAt(40, 40); !reddish(got) {
			t.Errorf("the middle of a circle: %v, want red", got)
		}
	})
}

// TestSurfaceMotionCommit checks when layers show: at once with MotionNow and no GPU work, with
// the next frame otherwise; that they go on across a hidden window as if they had run; and that
// layers a surface cannot show are refused whole.
func TestSurfaceMotionCommit(t *testing.T) {
	shots := motionTest(t)
	begin, hostBegin := time.Now(), coreAnimation.currentMediaTime()
	layer := func(c color.NRGBA) host.MotionLayer {
		return host.MotionLayer{
			ID: 1, Frame: image.Rect(160, 120, 200, 140), Scale: motionScale,
			Content: host.MotionContent{Kind: host.MotionRect, Color: c},
			Tracks:  []host.MotionTrack{{Property: host.MotionTranslateX, Values: []float32{0, 100}, Duration: 10 * time.Second, Repeat: math.Inf(1), Begin: begin}},
		}
	}
	commits := func() int64 {
		var info ggfx.DebugInfo
		ggfx.ReadDebugInfo(&info)
		return info.Driver.CommandBuffers
	}
	// 20 by 10 points at (80, 60), 25 points right 5 s in.
	want := image.Rect(105, 60, 125, 70)

	before := commits()
	setNow(t, layer(red))
	if got := boxOf(shots.at(hostBegin+5), reddish); !boxNear(got, want) {
		t.Fatalf("with MotionNow and no frame: shows at %v, want %v", got, want)
	}
	if got := commits(); got != before {
		t.Errorf("MotionNow committed %d command buffers", got-before)
	}

	// With the frame: not before it.
	if !viewSurface.SetMotionLayers([]host.MotionLayer{layer(green)}, host.MotionWithFrame) {
		t.Fatal("SetMotionLayers = false")
	}
	if got := boxOf(shots.at(hostBegin+5), greenish); !got.Empty() {
		t.Errorf("with MotionWithFrame, before the frame: shows green at %v", got)
	}
	presentViewOf(t, motionW, motionH)
	if got := boxOf(shots.at(hostBegin+5), greenish); !boxNear(got, want) {
		t.Errorf("with MotionWithFrame, after the frame: shows green at %v, want %v", got, want)
	}

	// Layers that cannot be shown change nothing.
	for name, bad := range map[string][]host.MotionLayer{
		"an image":               {{ID: 1, Frame: image.Rect(0, 0, 8, 8), Content: host.MotionContent{Kind: host.MotionImage}}},
		"a parent not before it": {{ID: 1, Parent: 2, Frame: image.Rect(0, 0, 8, 8)}, {ID: 2}},
		"an ID twice":            {{ID: 1}, {ID: 1}},
		"a property twice": {{ID: 1, Tracks: []host.MotionTrack{
			{Property: host.MotionOpacity, Values: []float32{1}}, {Property: host.MotionOpacity, Values: []float32{0}},
		}}},
		"times that go back": {{ID: 1, Tracks: []host.MotionTrack{
			{Property: host.MotionOpacity, Values: []float32{1, 0, 1}, Times: []float32{0, 0.6, 0.5}, Duration: time.Second},
		}}},
		"no duration":             {{ID: 1, Tracks: []host.MotionTrack{{Property: host.MotionOpacity, Values: []float32{1, 0}}}}},
		"a sprite with no pixels": {{ID: 1, Content: host.MotionContent{Kind: host.MotionSprite}}},
	} {
		if viewSurface.SetMotionLayers(bad, host.MotionNow) {
			t.Errorf("layers with %s were taken", name)
		}
	}
	if got := boxOf(shots.at(hostBegin+5), greenish); !boxNear(got, want) {
		t.Errorf("after layers were refused: shows green at %v, want %v", got, want)
	}

	// Hidden, the layers go; shown again, with the first frame, they are where they would be.
	viewSurface.SetWindowState(host.WindowState{Hidden: true})
	if roots, _ := loopLayers(); roots != 0 {
		t.Fatalf("hidden, the view's layer has %d sublayers", roots)
	}
	// Set while hidden, even with MotionNow, they wait for the frame.
	setNow(t, layer(red))
	if roots, _ := loopLayers(); roots != 0 {
		t.Fatalf("hidden, after MotionNow, the view's layer has %d sublayers", roots)
	}
	viewSurface.SetWindowState(host.WindowState{})
	presentViewOf(t, motionW, motionH)
	if got := boxOf(shots.at(hostBegin+5), reddish); !boxNear(got, want) {
		t.Errorf("shown again: shows at %v, want %v", got, want)
	}

	// Loops and motion layers are one list: each call replaces what the other set.
	loop := host.NativeLoop{ID: 3, Bounds: image.Rect(20, 20, 60, 60), Scale: motionScale, Color: green, Kind: host.NativeLoopPulse, Period: time.Second, MinOpacity: 1}
	if !viewSurface.SetLoops([]host.NativeLoop{loop}) {
		t.Fatal("SetLoops = false")
	}
	presentViewOf(t, motionW, motionH)
	img := shots.at(hostBegin + 5)
	if got := boxOf(img, reddish); !got.Empty() {
		t.Errorf("after SetLoops, the motion layer still shows, at %v", got)
	}
	if got, want := boxOf(img, greenish), image.Rect(10, 10, 30, 30); !boxNear(got, want) {
		t.Errorf("the loop shows at %v, want %v", got, want)
	}
	// A loop is a layer that can be given with others.
	asLayer, ok := host.MotionLayerFromLoop(loop)
	if !ok {
		t.Fatal("MotionLayerFromLoop = false")
	}
	setNow(t, asLayer, layer(red))
	img = shots.at(hostBegin + 5)
	if got, want := boxOf(img, greenish), image.Rect(10, 10, 30, 30); !boxNear(got, want) {
		t.Errorf("the loop as a layer shows at %v, want %v", got, want)
	}
	if got := boxOf(img, reddish); !boxNear(got, want) {
		t.Errorf("the layer with it shows at %v, want %v", got, want)
	}
	if _, ok := host.MotionLayerFromLoop(host.NativeLoop{Bounds: image.Rect(0, 0, 4, 4)}); ok {
		t.Error("a loop with no period made a layer")
	}
}

// TestSurfaceMotionGoesOn checks that layers given again as they were go on where they are: a
// track is not started anew, though its Begin is some milliseconds off, while one whose Begin
// moved is.
func TestSurfaceMotionGoesOn(t *testing.T) {
	shots := motionTest(t)
	begin, hostBegin := time.Now(), coreAnimation.currentMediaTime()
	layer := func(begin time.Time) host.MotionLayer {
		return host.MotionLayer{
			ID: 1, Frame: image.Rect(160, 120, 200, 140), Scale: motionScale,
			Content: host.MotionContent{Kind: host.MotionRect, Color: red},
			Tracks:  []host.MotionTrack{{Property: host.MotionTranslateX, Values: []float32{0, 100}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin}},
		}
	}
	// 20 by 10 points at (80, 60), over 50 points a second.
	at := func(pt int) image.Rectangle { return image.Rect(80+pt, 60, 100+pt, 70) }
	check := func(what string, want image.Rectangle) {
		t.Helper()
		if got := boxOf(shots.at(hostBegin+0.5), reddish); !boxNear(got, want) {
			t.Errorf("%s: shows at %v, want %v", what, got, want)
		}
	}
	setNow(t, layer(begin))
	check("first", at(25))
	// 2 ms off, as a caller that works its Begin out each time may be: the track goes on. Had
	// it started anew it would be 0.1 points off, too little to see; so see that it is not
	// anew by the next, which moves it for good.
	setNow(t, layer(begin.Add(2*time.Millisecond)))
	check("2 ms off", at(25))
	// 300 ms later: started anew, 15 points behind.
	setNow(t, layer(begin.Add(300*time.Millisecond)))
	check("300 ms later", at(10))
	// And 2 ms from that one, not from the first.
	setNow(t, layer(begin.Add(302*time.Millisecond)))
	check("302 ms later", at(10))
	// A loop keeps going whatever its phase says of the moment it is given again.
	loop := host.NativeLoop{ID: 1, Bounds: image.Rect(160, 120, 200, 140), Scale: motionScale, Color: red, Kind: host.NativeLoopHop, Period: 2 * time.Second, HopPx: 40}
	hopBegin := coreAnimation.currentMediaTime()
	if !viewSurface.SetLoops([]host.NativeLoop{loop}) {
		t.Fatal("SetLoops = false")
	}
	presentViewOf(t, motionW, motionH)
	// A quarter of a period in, the hop is halfway to its far end, 20 points down, and at its
	// fastest, so that a start 200 ms late would show: 6 points behind.
	halfway := image.Rect(80, 70, 100, 80)
	if got := boxOf(shots.at(hopBegin+0.5), reddish); !boxNear(got, halfway) {
		t.Errorf("the hop, a quarter of a period in: shows at %v, want %v", got, halfway)
	}
	time.Sleep(200 * time.Millisecond)
	if !viewSurface.SetLoops([]host.NativeLoop{loop}) {
		t.Fatal("SetLoops = false")
	}
	presentViewOf(t, motionW, motionH)
	if got := boxOf(shots.at(hopBegin+0.5), reddish); !boxNear(got, halfway) {
		t.Errorf("the hop, given again 200 ms later: shows at %v, want %v", got, halfway)
	}
	hop := image.Rect(80, 80, 100, 90)
	// A loop's phase is where it starts.
	loop.ID, loop.Phase = 2, time.Second
	hopBegin = coreAnimation.currentMediaTime()
	if !viewSurface.SetLoops([]host.NativeLoop{loop}) {
		t.Fatal("SetLoops = false")
	}
	presentViewOf(t, motionW, motionH)
	if got := boxOf(shots.at(hopBegin), reddish); !boxNear(got, hop) {
		t.Errorf("a hop that starts half a period in: shows at %v, want %v", got, hop)
	}
}
