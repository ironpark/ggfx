//go:build darwin && !ios

package metal

import (
	"image"
	"image/color"
	"sync"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	gcolor "github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

func TestCALoopManagerLifecycleAndReuse(t *testing.T) {
	if err := loadCALoops(); err != nil {
		t.Fatalf("loadCALoops: %v", err)
	}
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	hostLayer := objc.ID(class_CALayer).Send(sel_layer)
	hostLayer.Send(sel_retain)
	defer hostLayer.Send(sel_release)
	hostLayer.Send(sel_setFrame, cgRect{Size: cocoa.CGSize{Width: 400, Height: 300}})

	sprite := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for i := 0; i < len(sprite.Pix); i += 4 {
		sprite.Pix[i], sprite.Pix[i+1], sprite.Pix[i+2], sprite.Pix[i+3] = 255, 255, 255, 200
	}

	var m loopManager
	loops := []graphicsdriver.NativeLoop{
		{
			ID:       101,
			Bounds:   image.Rect(20, 20, 52, 52),
			Clip:     image.Rect(0, 0, 200, 200),
			Scale:    2,
			SpriteID: 7,
			Sprite:   sprite,
			Color:    color.NRGBA{R: 255, G: 255, B: 255, A: 255},
			Kind:     graphicsdriver.NativeLoopRotate,
			Period:   time.Second,
			Phase:    250 * time.Millisecond,
		},
		{
			ID:           102,
			Bounds:       image.Rect(80, 40, 240, 64),
			Clip:         image.Rect(0, 0, 800, 600),
			Scale:        2,
			Color:        color.NRGBA{R: 120, G: 120, B: 130, A: 255},
			CornerRadius: 8,
			Kind:         graphicsdriver.NativeLoopPulse,
			Period:       2 * time.Second,
			Phase:        500 * time.Millisecond,
			MinOpacity:   0.5,
		},
		{
			ID:           103,
			Bounds:       image.Rect(100, 100, 116, 116),
			Scale:        2,
			Color:        color.NRGBA{R: 80, G: 160, B: 255, A: 255},
			CornerRadius: 8,
			Kind:         graphicsdriver.NativeLoopHop,
			Period:       800 * time.Millisecond,
			HopPx:        -12,
		},
	}

	objc.ID(class_CATransaction).Send(sel_begin)
	objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
	m.setPending(loops)
	m.applyLocked(hostLayer, 800, 600, 0)
	objc.ID(class_CATransaction).Send(sel_commit)

	if m.root == 0 || len(m.slots) != 3 {
		t.Fatalf("after first apply: root=%v slots=%d, want non-zero root and 3 slots", m.root, len(m.slots))
	}
	if len(m.spriteCache) != 1 {
		t.Fatalf("spriteCache len = %d, want 1", len(m.spriteCache))
	}
	// Verify loop 103 (empty Clip, NativeLoopHop) does not clip its hop to Bounds.
	hopClipFrame := objc.Send[cgRect](m.slots[2].clipLayer, sel_bounds)
	if hopClipFrame.Size.Width < 399 || hopClipFrame.Size.Height < 299 {
		t.Fatalf("unclipped NativeLoopHop clipLayer size = %+v, want full host bounds 400x300", hopClipFrame.Size)
	}
	origSpinnerLayer := m.slots[0].contentLayer

	// Calling applyLocked again without dirty or resize must be a no-op.
	m.applyLocked(hostLayer, 800, 600, 0)
	if m.slots[0].contentLayer != origSpinnerLayer {
		t.Fatal("non-dirty applyLocked recreated contentLayer")
	}

	// Scroll loop 101 and drop loop 103: loop 101 must reuse its live CALayer in place.
	scrolled := []graphicsdriver.NativeLoop{loops[0], loops[1]}
	scrolled[0].Bounds = scrolled[0].Bounds.Add(image.Pt(0, 40))

	objc.ID(class_CATransaction).Send(sel_begin)
	objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
	m.setPending(scrolled)
	m.applyLocked(hostLayer, 800, 600, 0)
	objc.ID(class_CATransaction).Send(sel_commit)

	if len(m.slots) != 2 {
		t.Fatalf("after scroll/shrink: slots=%d, want 2", len(m.slots))
	}
	if m.slots[0].contentLayer != origSpinnerLayer {
		t.Fatal("scrolling loop 101 recreated contentLayer instead of reusing live animation")
	}

	// Clearing all loops removes root sublayer and releases cached sprites.
	objc.ID(class_CATransaction).Send(sel_begin)
	objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
	m.setPending(nil)
	m.applyLocked(hostLayer, 800, 600, 0)
	objc.ID(class_CATransaction).Send(sel_commit)
	if m.root != 0 || len(m.slots) != 0 {
		t.Fatalf("after SetLoops(nil): root=%v slots=%d, want 0, 0", m.root, len(m.slots))
	}

	// clearLocked releases sprite cache cleanly.
	m.clearLocked()
	if len(m.spriteCache) != 0 {
		t.Fatalf("after clearLocked: spriteCache len = %d, want 0", len(m.spriteCache))
	}
}

// testLoops returns a keyed sprite loop and a solid pulse loop.
func testLoops() []graphicsdriver.NativeLoop {
	sprite := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := 0; i < len(sprite.Pix); i += 4 {
		sprite.Pix[i], sprite.Pix[i+1], sprite.Pix[i+2], sprite.Pix[i+3] = 255, 255, 255, 255
	}
	return []graphicsdriver.NativeLoop{
		{
			ID: 1, Bounds: image.Rect(10, 10, 18, 18), Scale: 2,
			SpriteID: 9, Sprite: sprite, Color: color.NRGBA{R: 255, G: 255, B: 255, A: 255},
			Kind: graphicsdriver.NativeLoopRotate, Period: time.Second,
		},
		{
			ID: 2, Bounds: image.Rect(40, 40, 80, 50), Scale: 2,
			Color: color.NRGBA{R: 100, G: 100, B: 100, A: 255}, CornerRadius: 4,
			Kind: graphicsdriver.NativeLoopPulse, Period: time.Second, MinOpacity: 0.5,
		},
	}
}

// newTestSwapChain makes a swap chain on g's device whose layer is 400x300 points.
func newTestSwapChain(t *testing.T, g *Graphics) *swapChain {
	t.Helper()
	if err := loadCALoops(); err != nil {
		t.Fatalf("loadCALoops: %v", err)
	}
	c, err := newSwapChain(g.device, gcolor.ColorSpaceSRGB)
	if err != nil {
		t.Skipf("swap chain unavailable: %v", err)
	}
	c.layer.Send(sel_setFrame, cgRect{Size: cocoa.CGSize{Width: 400, Height: 300}})
	return c
}

// presentTestFrame acquires, "draws" (an empty committed command buffer), and presents one frame.
func presentTestFrame(t *testing.T, g *Graphics, c *swapChain) {
	t.Helper()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()
	if tex, _ := c.acquire(800, 600); tex == (mtl.Texture{}) {
		t.Fatal("acquire returned no texture")
	}
	cb := g.cq.CommandBuffer()
	cb.Commit()
	c.present(cb, nil)
	cb.WaitUntilCompleted()
}

func loopSlotCount(c *swapChain) (slots int, root bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.loops.slots), c.loops.root != 0
}

// TestSwapChainLoopsSurviveDrop checks that loops set once are shown again after the window hides
// (drop tears the layers down) and returns, without the caller calling SetLoops again.
func TestSwapChainLoopsSurviveDrop(t *testing.T) {
	g := newTestGraphics(t)
	c := newTestSwapChain(t, g)
	defer c.release()

	if !c.setLoops(testLoops()) {
		t.Fatal("setLoops on a live chain = false")
	}
	presentTestFrame(t, g, c)
	if n, root := loopSlotCount(c); n != 2 || !root {
		t.Fatalf("after first present: slots=%d root=%v, want 2, true", n, root)
	}

	c.drop()
	if n, root := loopSlotCount(c); n != 0 || root {
		t.Fatalf("after drop: slots=%d root=%v, want 0, false (layers torn down)", n, root)
	}

	presentTestFrame(t, g, c)
	if n, root := loopSlotCount(c); n != 2 || !root {
		t.Fatalf("after drop and the next present: slots=%d root=%v, want 2, true", n, root)
	}

	c.release()
	if c.setLoops(testLoops()) {
		t.Fatal("setLoops on a released chain = true")
	}
	if c.alive() {
		t.Fatal("alive() after release = true")
	}
}

// TestSurfaceSetLoopsConcurrentWithDispose runs SetLoops and SupportsLoops from other goroutines
// while the surface is disposed on this one. Run with -race.
func TestSurfaceSetLoopsConcurrentWithDispose(t *testing.T) {
	g := newTestGraphics(t)
	c := newTestSwapChain(t, g)
	s := &Surface{graphics: g}
	s.view.device = g.device
	s.view.pixelFormat = mtl.PixelFormatBGRA8UNorm
	s.view.chain = c
	g.surfacesMu.Lock()
	g.surfaces = append(g.surfaces, s)
	g.surfacesMu.Unlock()

	loops := testLoops()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				s.SupportsLoops()
				s.SetLoops(loops)
			}
		})
	}
	time.Sleep(5 * time.Millisecond)
	s.Dispose()
	time.Sleep(5 * time.Millisecond)
	close(stop)
	wg.Wait()

	if s.SupportsLoops() {
		t.Error("SupportsLoops after Dispose = true")
	}
	if s.SetLoops(loops) {
		t.Error("SetLoops after Dispose = true")
	}
}

// TestLoopSpritePixelsCopied checks that SetLoops owns the sprite pixels it was given: changing the
// caller's buffer afterwards changes nothing pending, and an unkeyed sprite (SpriteID 0) whose
// reused buffer holds new pixels is shown anew while identical pixels are not rebuilt.
func TestLoopSpritePixelsCopied(t *testing.T) {
	if err := loadCALoops(); err != nil {
		t.Fatalf("loadCALoops: %v", err)
	}
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()
	hostLayer := objc.ID(class_CALayer).Send(sel_layer)
	hostLayer.Send(sel_retain)
	defer hostLayer.Send(sel_release)
	hostLayer.Send(sel_setFrame, cgRect{Size: cocoa.CGSize{Width: 400, Height: 300}})

	buf := image.NewRGBA(image.Rect(0, 0, 4, 4))
	fill := func(v byte) {
		for i := range buf.Pix {
			buf.Pix[i] = v
		}
	}
	fill(0x40)
	loops := []graphicsdriver.NativeLoop{{
		ID: 5, Bounds: image.Rect(0, 0, 4, 4), Scale: 1, Sprite: buf,
		Color: color.NRGBA{R: 255, G: 255, B: 255, A: 255},
		Kind:  graphicsdriver.NativeLoopRotate, Period: time.Second,
	}}

	var m loopManager
	defer m.clearLocked()
	apply := func() {
		objc.ID(class_CATransaction).Send(sel_begin)
		objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
		m.applyLocked(hostLayer, 400, 300, 0)
		objc.ID(class_CATransaction).Send(sel_commit)
	}

	m.setPending(loops)
	if m.pending[0].Sprite == buf {
		t.Fatal("setPending kept the caller's sprite image instead of a copy")
	}
	fill(0x80) // the caller reuses its buffer at once
	if got := m.pending[0].Sprite.Pix[0]; got != 0x40 {
		t.Fatalf("pending sprite pixel after the caller changed its buffer = %#x, want 0x40", got)
	}
	apply()
	first := m.slots[0].content

	// Same buffer, new pixels: the content key changes, so the layer is given the new sprite.
	m.setPending(loops)
	apply()
	second := m.slots[0].content
	if second == first {
		t.Fatal("unkeyed sprite with new pixels in a reused buffer kept its old content key")
	}

	// A new buffer with the same pixels reuses the pending copy and keeps the content key.
	copied := m.pending[0].Sprite
	same := image.NewRGBA(buf.Rect)
	copy(same.Pix, buf.Pix)
	again := []graphicsdriver.NativeLoop{loops[0]}
	again[0].Sprite = same
	m.setPending(again)
	if m.pending[0].Sprite != copied {
		t.Error("identical sprite pixels were copied again instead of reusing the pending copy")
	}
	apply()
	if m.slots[0].content != second {
		t.Error("identical sprite pixels in a new buffer changed the content key")
	}
}

// TestLoopSpriteCacheEvictsLeastRecentlyUsed fills the sprite cache, touches its oldest entry, and
// checks that the next insertion evicts the least recently used one instead.
func TestLoopSpriteCacheEvictsLeastRecentlyUsed(t *testing.T) {
	if err := loadCALoops(); err != nil {
		t.Fatalf("loadCALoops: %v", err)
	}
	sprite := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	var m loopManager
	defer m.clearLocked()
	key := func(id uint64) loopSpriteKey {
		return loopSpriteKey{spriteID: id, w: 2, h: 2, col: color.NRGBA{A: 255}}
	}
	for id := uint64(1); id <= maxCachedLoopSprites; id++ {
		if m.cgImageForSprite(key(id), sprite, sharedRGBSpace) == 0 {
			t.Fatalf("cgImageForSprite(%d) = 0", id)
		}
	}
	m.cgImageForSprite(key(1), sprite, sharedRGBSpace) // 1 is now the most recently used
	m.cgImageForSprite(key(maxCachedLoopSprites+1), sprite, sharedRGBSpace)

	if len(m.spriteCache) != maxCachedLoopSprites {
		t.Fatalf("cache size = %d, want %d", len(m.spriteCache), maxCachedLoopSprites)
	}
	if _, ok := m.spriteCache[key(1)]; !ok {
		t.Error("recently used sprite 1 was evicted")
	}
	if _, ok := m.spriteCache[key(2)]; ok {
		t.Error("least recently used sprite 2 was not evicted")
	}
}
