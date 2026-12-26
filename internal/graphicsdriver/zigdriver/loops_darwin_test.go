//go:build darwin && !ios && (amd64 || arm64)

package zigdriver

import (
	"image"
	"image/color"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/drivertest"
	"github.com/ironpark/ggfx/internal/shader"
)

// newTestViewSurface returns a surface of g on a new NSView in no window, and the view.
func newTestViewSurface(t *testing.T, g *Graphics) (*Surface, objc.ID) {
	t.Helper()
	cls := objc.GetClass("NSView")
	if cls == 0 {
		t.Skip("no NSView class")
	}
	view := objc.ID(cls).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	t.Cleanup(func() { view.Send(objc.RegisterName("release")) })
	surf, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
		Kind:   graphicsdriver.SurfaceKindNSView,
		NSView: graphicsdriver.NSView(view),
	})
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}
	return surf.(*Surface), view
}

// A Metal surface on the swap chain takes loops, sprites of any layout included, until it is
// disposed; one on a CAMetalLayer takes none.
func TestSurfaceLoopsOnMetal(t *testing.T) {
	for _, noIOSurface := range []bool{false, true} {
		opts := Options{Slots: 2}
		if noIOSurface {
			opts.Flags |= DeviceFlagMetalNoIOSurface
		}
		g := newTestGraphics(t, opts)
		if g.Caps().Backend != BackendMetal {
			_ = g.Close()
			t.Skip("not the Metal backend")
		}
		s, _ := newTestViewSurface(t, g)
		if got, want := s.SupportsLoops(), !noIOSurface; got != want {
			t.Fatalf("MetalNoIOSurface %v: SupportsLoops() = %v, want %v", noIOSurface, got, want)
		}
		loops := testNativeLoops()
		if got, want := s.SetLoops(loops), !noIOSurface; got != want {
			t.Fatalf("MetalNoIOSurface %v: SetLoops() = %v, want %v", noIOSurface, got, want)
		}
		if !noIOSurface {
			// A part of a larger image: its rows are farther apart than they are wide.
			whole := image.NewRGBA(image.Rect(0, 0, 16, 16))
			loops[0].Sprite = whole.SubImage(image.Rect(3, 5, 9, 16)).(*image.RGBA)
			// A sprite with no pixels shows nothing, and is no reason to refuse the others.
			loops[1].Sprite = image.NewRGBA(image.Rectangle{})
			if !s.SetLoops(loops) {
				t.Error("SetLoops() = false for a sub-image sprite and an empty one")
			}
			if !s.SetLoops(nil) {
				t.Error("SetLoops(nil) = false")
			}
		}
		s.Dispose()
		if s.SupportsLoops() {
			t.Error("SupportsLoops() = true after Dispose")
		}
		if s.SetLoops(loops) {
			t.Error("SetLoops() = true after Dispose")
		}
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if s.SetLoops(loops) || s.SupportsLoops() {
			t.Error("a closed device's surface takes loops")
		}
	}
}

// A Metal surface on the swap chain takes motion layers, at once or with its next frame, until
// it is disposed; one on a CAMetalLayer takes none.
func TestSurfaceMotionOnMetal(t *testing.T) {
	for _, noIOSurface := range []bool{false, true} {
		opts := Options{Slots: 2}
		if noIOSurface {
			opts.Flags |= DeviceFlagMetalNoIOSurface
		}
		g := newTestGraphics(t, opts)
		if g.Caps().Backend != BackendMetal {
			_ = g.Close()
			t.Skip("not the Metal backend")
		}
		s, _ := newTestViewSurface(t, g)
		want := graphicsdriver.MotionCaps{}
		if !noIOSurface {
			want = graphicsdriver.MotionCaps{Tracks: true, CommitNow: true, Frames: true, ClipFade: true, ResidentSprites: true}
		}
		if got := s.MotionCaps(); got != want {
			t.Fatalf("MetalNoIOSurface %v: MotionCaps() = %+v, want %+v", noIOSurface, got, want)
		}
		layers := testMotionLayers()
		for _, commit := range []graphicsdriver.MotionCommit{graphicsdriver.MotionWithFrame, graphicsdriver.MotionNow} {
			if got := s.SetMotionLayers(layers, commit); got != !noIOSurface {
				t.Fatalf("MetalNoIOSurface %v: SetMotionLayers(%v) = %v, want %v", noIOSurface, commit, got, !noIOSurface)
			}
		}
		if !noIOSurface {
			// Older callers pack layers at the original stride, with no clip fade.
			legacy := []MotionLayer{{ID: 1}, {ID: 2, Parent: 1}}
			if got := setNativeMotionLayers(g.lib, g.dev, s.id, legacy, MotionCommitNow); got != StatusOK {
				t.Errorf("legacy motion layers returned %d", got)
			}
			// A part of a larger image, and a sprite with no pixels.
			whole := image.NewRGBA(image.Rect(0, 0, 16, 16))
			layers[1].Content.Sprite = whole.SubImage(image.Rect(3, 5, 9, 16)).(*image.RGBA)
			layers[1].Content.SpriteVersion++
			layers[2].Content = graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, Sprite: image.NewRGBA(image.Rectangle{})}
			if !s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
				t.Error("SetMotionLayers() = false for a sub-image sprite and an empty one")
			}
			// An image is not shown yet, and loops and layers take each other's place.
			image := []graphicsdriver.MotionLayer{{Scale: 1, Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionImage}}}
			if s.SetMotionLayers(image, graphicsdriver.MotionNow) {
				t.Error("SetMotionLayers() = true for an image")
			}
			if !s.SetLoops(testNativeLoops()) || !s.SetMotionLayers(nil, graphicsdriver.MotionNow) {
				t.Error("loops, then no layers, were refused")
			}
		}
		s.Dispose()
		if s.MotionCaps() != (graphicsdriver.MotionCaps{}) {
			t.Error("MotionCaps() is not empty after Dispose")
		}
		if s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
			t.Error("SetMotionLayers() = true after Dispose")
		}
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if s.SetMotionLayers(layers, graphicsdriver.MotionNow) || s.MotionCaps() != (graphicsdriver.MotionCaps{}) || s.HasMotionSprite(9, 1) {
			t.Error("a closed device's surface takes motion layers")
		}
	}
}

// TestSurfaceResidentMotionOnMetal tests GPU-resident sprite and flip-book references without
// CPU pixels, bounded LRU bookCache retention across offscreen/cover transitions, second-surface
// isolation, and strict HasMotionSprite consistency across drop, dispose, and close on real Metal.
func TestSurfaceResidentMotionOnMetal(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	if g.Caps().Backend != BackendMetal {
		_ = g.Close()
		t.Skip("not the Metal backend")
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	s1, _ := newTestViewSurface(t, g)
	s2, _ := newTestViewSurface(t, g)
	defer s2.Dispose()

	if !s1.MotionCaps().ResidentSprites {
		t.Fatalf("MotionCaps().ResidentSprites = false on Metal swapchain: %+v", s1.MotionCaps())
	}
	if s1.HasMotionSprite(10, 1) || s1.HasMotionSprite(20, 1) {
		t.Fatal("fresh surface reported resident sprite")
	}

	// Draw and present one frame on s1 so it is on-screen and MotionNow applies layers immediately.
	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Dispose()
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	screen, err := s1.NewScreenImage(64, 64)
	if err != nil {
		t.Fatal(err)
	}
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 64, 64, 0, 0, 64, 64, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	uniforms := drivertest.MakeInternalUniforms(prog, 64, 64, s1.FlipsY())
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 64, 64), IndexCount: len(is)}}
	if err := g.DrawTriangles(screen, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	screen.Dispose()
	if !s1.Kept() {
		t.Fatal("s1 did not present a frame")
	}

	sprite := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	frames := make([]*image.RGBA, 4)
	for i := range frames {
		f := image.NewRGBA(image.Rect(0, 0, 4, 4))
		for j := range f.Pix {
			f.Pix[j] = byte(50 * (i + 1))
		}
		frames[i] = f
	}

	spriteRef := graphicsdriver.MotionLayer{
		ID: 1, Frame: image.Rect(0, 0, 16, 16), Scale: 2,
		Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 10, SpriteVersion: 1},
	}
	bookRef := graphicsdriver.MotionLayer{
		ID: 2, Frame: image.Rect(20, 0, 36, 16), Scale: 2,
		Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: 20, SpriteVersion: 1},
		Tracks:  []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionFrame, Values: []float32{0, 4}, Duration: time.Second, Repeat: math.Inf(1)}},
	}

	// First use without pixels must be rejected cleanly.
	if s1.SetMotionLayers([]graphicsdriver.MotionLayer{spriteRef}, graphicsdriver.MotionNow) {
		t.Fatal("missing resident sprite accepted on s1")
	}
	if s1.SetMotionLayers([]graphicsdriver.MotionLayer{bookRef}, graphicsdriver.MotionNow) {
		t.Fatal("missing resident flipbook accepted on s1")
	}

	// Upload with CPU pixels on s1.
	spriteUpload := spriteRef
	spriteUpload.Content.Sprite = sprite
	bookUpload := bookRef
	bookUpload.Content.Frames = frames
	if !s1.SetMotionLayers([]graphicsdriver.MotionLayer{spriteUpload, bookUpload}, graphicsdriver.MotionNow) {
		t.Fatal("initial upload SetMotionLayers = false")
	}
	if !s1.HasMotionSprite(10, 1) || !s1.HasMotionSprite(20, 1) {
		t.Fatal("HasMotionSprite = false after upload on s1")
	}
	// Second window s2 must NOT report s1's sprites as resident and must refuse resident refs.
	if s2.HasMotionSprite(10, 1) || s2.HasMotionSprite(20, 1) {
		t.Fatal("s2 falsely reported s1's sprites resident")
	}
	if s2.SetMotionLayers([]graphicsdriver.MotionLayer{spriteRef}, graphicsdriver.MotionNow) {
		t.Fatal("s2 accepted s1's resident sprite ref")
	}
	if s2.SetMotionLayers([]graphicsdriver.MotionLayer{bookRef}, graphicsdriver.MotionNow) {
		t.Fatal("s2 accepted s1's resident flipbook ref")
	}

	// Brief offscreen/cover transition: clear layers, verify residency persists in GPU caches,
	// then re-show using nil CPU pixels.
	if !s1.SetMotionLayers(nil, graphicsdriver.MotionNow) {
		t.Fatal("SetMotionLayers(nil) = false")
	}
	if !s1.HasMotionSprite(10, 1) || !s1.HasMotionSprite(20, 1) {
		t.Fatal("HasMotionSprite = false after SetMotionLayers(nil) while cached on GPU")
	}
	if !s1.SetMotionLayers([]graphicsdriver.MotionLayer{spriteRef, bookRef}, graphicsdriver.MotionNow) {
		t.Fatal("SetMotionLayers with resident refs after cover = false")
	}

	// Tint mismatch must be rejected cleanly without corrupting existing layers.
	badTint := spriteRef
	badTint.Content.Color = color.NRGBA{R: 255, A: 255}
	if s1.SetMotionLayers([]graphicsdriver.MotionLayer{badTint}, graphicsdriver.MotionNow) {
		t.Error("mismatched tint resident sprite ref accepted")
	}

	// Drop caches via Hidden window state after clearing pending -> residency must become false.
	if !s1.SetMotionLayers(nil, graphicsdriver.MotionNow) {
		t.Fatal("SetMotionLayers(nil) before hide = false")
	}
	s1.SetWindowState(false, false, true)
	if s1.HasMotionSprite(10, 1) || s1.HasMotionSprite(20, 1) {
		t.Fatal("HasMotionSprite = true after SetWindowState(hidden=true) dropped GPU caches")
	}
	if s1.SetMotionLayers([]graphicsdriver.MotionLayer{spriteRef}, graphicsdriver.MotionNow) {
		t.Error("dropped sprite accepted as resident ref")
	}
	if s1.SetMotionLayers([]graphicsdriver.MotionLayer{bookRef}, graphicsdriver.MotionNow) {
		t.Error("dropped book accepted as resident ref")
	}

	// Re-upload and dispose: HasMotionSprite must immediately return false.
	s1.SetWindowState(false, false, false)
	if !s1.SetMotionLayers([]graphicsdriver.MotionLayer{spriteUpload, bookUpload}, graphicsdriver.MotionWithFrame) {
		t.Fatal("re-upload after unhide = false")
	}
	if !s1.HasMotionSprite(10, 1) || !s1.HasMotionSprite(20, 1) {
		t.Fatal("HasMotionSprite = false after re-upload")
	}
	s1.Dispose()
	if s1.HasMotionSprite(10, 1) || s1.HasMotionSprite(20, 1) {
		t.Fatal("HasMotionSprite = true after Dispose")
	}
}

func BenchmarkSetMotionLayersMetal(b *testing.B) {
	if resolvedTestLibPath == "" && !HasEmbeddedLibrary() {
		b.Skip("zig driver library not found (set GGFX_DRIVER_LIB)")
	}
	g, err := NewGraphics(Options{LibPath: resolvedTestLibPath, Slots: 2})
	if err != nil {
		b.Fatalf("NewGraphics: %v", err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()
	if g.Caps().Backend != BackendMetal {
		b.Skip("not the Metal backend")
	}
	cls := objc.GetClass("NSView")
	if cls == 0 {
		b.Skip("no NSView class")
	}
	view := objc.ID(cls).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer view.Send(objc.RegisterName("release"))
	surf, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
		Kind:   graphicsdriver.SurfaceKindNSView,
		NSView: graphicsdriver.NSView(view),
	})
	if err != nil {
		b.Fatalf("NewSurface: %v", err)
	}
	s := surf.(*Surface)
	defer s.Dispose()

	sprite := image.NewRGBA(image.Rect(0, 0, 32, 32))
	frames := make([]*image.RGBA, 24)
	for i := range frames {
		frames[i] = image.NewRGBA(image.Rect(0, 0, 16, 16))
	}
	ease := []graphicsdriver.MotionEase{
		{Kind: graphicsdriver.MotionBezier, X1: 0.42, Y1: 0, X2: 0.58, Y2: 1},
		{Kind: graphicsdriver.MotionStep},
	}
	begin := time.Now()

	spriteLayers := make([]graphicsdriver.MotionLayer, 8)
	for i := range spriteLayers {
		spriteLayers[i] = graphicsdriver.MotionLayer{
			ID: uint64(i + 1), Frame: image.Rect(i*40, 0, i*40+32, 32), Clip: image.Rect(0, 0, 800, 600),
			ClipFade: graphicsdriver.MotionInsets{Top: 12, Bottom: 12}, Scale: 2, AnchorX: 16, AnchorY: 16,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: uint64(100 + i), SpriteVersion: 1, Sprite: sprite},
			Tracks: []graphicsdriver.MotionTrack{
				{Property: graphicsdriver.MotionRotate, Values: []float32{0, 2 * math.Pi}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
				{Property: graphicsdriver.MotionOpacity, Values: []float32{1, 0.3, 1}, Times: []float32{0, 0.5, 1}, Eases: ease, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
			},
		}
	}
	flipbookLayers := make([]graphicsdriver.MotionLayer, 4)
	for i := range flipbookLayers {
		flipbookLayers[i] = graphicsdriver.MotionLayer{
			ID: uint64(i + 1), Frame: image.Rect(i*64, 0, i*64+64, 64), Clip: image.Rect(0, 0, 800, 600),
			ClipFade: graphicsdriver.MotionInsets{Top: 8}, Scale: 2,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: uint64(200 + i), SpriteVersion: 1, Frames: frames},
			Tracks: []graphicsdriver.MotionTrack{
				{Property: graphicsdriver.MotionFrame, Values: []float32{0, 24}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
				{Property: graphicsdriver.MotionTranslateX, Values: []float32{0, 40}, Eases: []graphicsdriver.MotionEase{{Kind: graphicsdriver.MotionBezier, X1: 0.4, X2: 0.6, Y2: 1}}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
			},
		}
	}
	residentFlipbookLayers := make([]graphicsdriver.MotionLayer, len(flipbookLayers))
	copy(residentFlipbookLayers, flipbookLayers)
	for i := range residentFlipbookLayers {
		residentFlipbookLayers[i].Content.Frames = nil
	}

	b.Run("Empty", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if !s.SetMotionLayers(nil, graphicsdriver.MotionWithFrame) {
				b.Fatal("SetMotionLayers = false")
			}
		}
	})
	b.Run("Sprites", func(b *testing.B) {
		if !s.SetMotionLayers(spriteLayers, graphicsdriver.MotionWithFrame) {
			b.Fatal("warmup SetMotionLayers = false")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if !s.SetMotionLayers(spriteLayers, graphicsdriver.MotionWithFrame) {
				b.Fatal("SetMotionLayers = false")
			}
		}
	})
	b.Run("Flipbook", func(b *testing.B) {
		if !s.SetMotionLayers(flipbookLayers, graphicsdriver.MotionWithFrame) {
			b.Fatal("warmup SetMotionLayers = false")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if !s.SetMotionLayers(flipbookLayers, graphicsdriver.MotionWithFrame) {
				b.Fatal("SetMotionLayers = false")
			}
		}
	})
	b.Run("ResidentFlipbook", func(b *testing.B) {
		if !s.SetMotionLayers(flipbookLayers, graphicsdriver.MotionWithFrame) {
			b.Fatal("warmup upload SetMotionLayers = false")
		}
		if !s.SetMotionLayers(residentFlipbookLayers, graphicsdriver.MotionWithFrame) {
			b.Fatal("warmup resident SetMotionLayers = false")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if !s.SetMotionLayers(residentFlipbookLayers, graphicsdriver.MotionWithFrame) {
				b.Fatal("SetMotionLayers = false")
			}
		}
	})
	b.Run("HasMotionSprite", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if !s.HasMotionSprite(200, 1) {
				b.Fatal("HasMotionSprite = false")
			}
		}
	})
}

// SetLoops, SupportsLoops, SetMotionLayers and MotionCaps are called from any goroutine while
// the rendering thread presents, disposes of the surface and closes the device.
func TestSurfaceSetLoopsConcurrentWithDispose(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	if g.Caps().Backend != BackendMetal {
		_ = g.Close()
		t.Skip("not the Metal backend")
	}
	s, _ := newTestViewSurface(t, g)

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	// A frame that draws to the screen, so that its present shows the loops set by then.
	frame := func() {
		t.Helper()
		if err := g.Begin(); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		screen, err := s.NewScreenImage(64, 64)
		if err != nil {
			t.Fatalf("NewScreenImage: %v", err)
		}
		vs := make([]float32, 4*graphics.VertexFloatCount)
		graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 64, 64, 0, 0, 64, 64, 1, 1, 1, 1)
		is := graphics.QuadIndices()
		if err := g.SetVertices(vs, is); err != nil {
			t.Fatal(err)
		}
		uniforms := drivertest.MakeInternalUniforms(prog, 64, 64, s.FlipsY())
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 64, 64), IndexCount: len(is)}}
		if err := g.DrawTriangles(screen, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("End: %v", err)
		}
		screen.Dispose()
	}

	loops := testNativeLoops()
	layers := testMotionLayers()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				s.SupportsLoops()
				s.MotionCaps()
				s.HasMotionSprite(9, 1)
				switch (n + i) % 5 {
				case 0:
					s.SetLoops(nil)
				case 1:
					s.SetMotionLayers(layers, graphicsdriver.MotionNow)
				case 2:
					s.SetMotionLayers(layers, graphicsdriver.MotionWithFrame)
				case 3:
					s.SetMotionLayers(nil, graphicsdriver.MotionNow)
				default:
					s.SetLoops(loops)
				}
			}
		})
	}
	base, _ := g.MemoryStats()
	for range 20 {
		frame()
	}
	if after, _ := g.MemoryStats(); after.CommandBuffers == base.CommandBuffers {
		t.Fatal("the frames committed nothing: no present showed the loops")
	}
	if !s.Kept() {
		t.Fatal("the surface presented no frame")
	}
	s.Dispose()
	// The native surface goes with the next frame's commands.
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	close(stop)
	wg.Wait()

	if s.SupportsLoops() {
		t.Error("SupportsLoops() = true after Dispose")
	}
	if s.SetLoops(loops) {
		t.Error("SetLoops() = true after Dispose")
	}
	if s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
		t.Error("SetMotionLayers() = true after Dispose")
	}
	if s.HasMotionSprite(9, 1) {
		t.Error("HasMotionSprite() = true after Dispose")
	}
}
