//go:build darwin && !ios

package metal

import (
	"image"
	"image/color"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	gcolor "github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// loopLayers returns loops as the motion layers Surface.SetLoops makes of them.
func loopLayers(loops []graphicsdriver.NativeLoop, now time.Time) []graphicsdriver.MotionLayer {
	var layers []graphicsdriver.MotionLayer
	for i := range loops {
		if l, ok := graphicsdriver.MotionLayerFromLoop(&loops[i], now); ok {
			layers = append(layers, l)
		}
	}
	return layers
}

// setLoops sets loops on m as Surface.SetLoops does on its swap chain's manager.
func (m *motionManager) setLoops(loops []graphicsdriver.NativeLoop) {
	now := time.Now()
	m.setPending(loopLayers(loops, now), caCurrentMediaTime(), now)
}

// setLayers sets layers on m as Surface.SetMotionLayers does on its swap chain's manager.
func (m *motionManager) setLayers(t *testing.T, layers []graphicsdriver.MotionLayer) {
	t.Helper()
	if !graphicsdriver.ValidMotionLayers(layers) {
		t.Fatal("the layers are not valid")
	}
	m.setPending(layers, caCurrentMediaTime(), time.Now())
}

// applyTo applies m's pending layers to host, a layer of 400x300 points and 800x600 pixels, in a
// transaction as a present does.
func (m *motionManager) applyTo(host objc.ID) {
	objc.ID(class_CATransaction).Send(sel_begin)
	objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
	m.applyLocked(host, 800, 600, 0)
	objc.ID(class_CATransaction).Send(sel_commit)
}

// newTestHostLayer returns a layer of 400x300 points for a manager to put its layers in.
func newTestHostLayer(t *testing.T) objc.ID {
	t.Helper()
	if err := loadCALoops(); err != nil {
		t.Fatalf("loadCALoops: %v", err)
	}
	// An autorelease pool and a transaction belong to the thread they began on.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	host := objc.ID(class_CALayer).Send(sel_layer)
	host.Send(sel_retain)
	t.Cleanup(func() { host.Send(sel_release) })
	host.Send(sel_setFrame, cgRect{Size: cocoa.CGSize{Width: 400, Height: 300}})
	return host
}

func TestCALoopManagerLifecycleAndReuse(t *testing.T) {
	if err := loadCALoops(); err != nil {
		t.Fatalf("loadCALoops: %v", err)
	}
	// An autorelease pool and a transaction belong to the thread they began on.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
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

	var m motionManager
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

	m.setLoops(loops)
	m.applyTo(hostLayer)

	if m.root == 0 || len(m.slots) != 3 {
		t.Fatalf("after first apply: root=%v slots=%d, want non-zero root and 3 slots", m.root, len(m.slots))
	}
	if len(m.spriteCache) != 1 {
		t.Fatalf("spriteCache len = %d, want 1", len(m.spriteCache))
	}
	// Loop 103 (empty Clip, NativeLoopHop) does not clip its hop to Bounds, while loop 101 clips.
	if objc.Send[bool](m.slots[2].clipLayer, sel_masksToBounds) {
		t.Fatal("the clip layer of a loop with no clip masks")
	}
	if !objc.Send[bool](m.slots[0].clipLayer, sel_masksToBounds) {
		t.Fatal("the clip layer of a loop with a clip does not mask")
	}
	if got := m.animationsSet; got != 3 {
		t.Fatalf("animations set for 3 loops: %d", got)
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

	m.setLoops(scrolled)
	m.applyTo(hostLayer)

	if len(m.slots) != 2 {
		t.Fatalf("after scroll/shrink: slots=%d, want 2", len(m.slots))
	}
	if m.slots[0].contentLayer != origSpinnerLayer {
		t.Fatal("scrolling loop 101 recreated contentLayer instead of reusing live animation")
	}
	// A loop given again goes on where it is, whatever its Phase says of now.
	if got := m.animationsSet; got != 3 {
		t.Fatalf("animations set after loops were given again: %d, want 3", got)
	}

	// Clearing all loops removes root sublayer and releases cached sprites.
	m.setPending(nil, caCurrentMediaTime(), time.Now())
	m.applyTo(hostLayer)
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
	return len(c.motion.slots), c.motion.root != 0
}

// TestSwapChainLoopsSurviveDrop checks that loops set once are shown again after the window hides
// (drop tears the layers down) and returns, without the caller calling SetLoops again.
func TestSwapChainLoopsSurviveDrop(t *testing.T) {
	g := newTestGraphics(t)
	c := newTestSwapChain(t, g)
	defer c.release()

	now := time.Now()
	if !c.setMotion(loopLayers(testLoops(), now), graphicsdriver.MotionWithFrame, now) {
		t.Fatal("setMotion on a live chain = false")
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
	if c.setMotion(loopLayers(testLoops(), now), graphicsdriver.MotionWithFrame, now) {
		t.Fatal("setMotion on a released chain = true")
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
	layers := loopLayers(loops, time.Now())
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
				s.MotionCaps()
				s.SetMotionLayers(layers, graphicsdriver.MotionNow)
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
	if s.MotionCaps() != (graphicsdriver.MotionCaps{}) {
		t.Error("MotionCaps after Dispose is not empty")
	}
	if s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
		t.Error("SetMotionLayers after Dispose = true")
	}
}

// TestLoopSpritePixelsCopied checks that SetLoops owns the sprite pixels it was given: changing the
// caller's buffer afterwards changes nothing pending, and an unkeyed sprite (SpriteID 0) whose
// reused buffer holds new pixels is shown anew while identical pixels are not rebuilt.
func TestLoopSpritePixelsCopied(t *testing.T) {
	if err := loadCALoops(); err != nil {
		t.Fatalf("loadCALoops: %v", err)
	}
	// An autorelease pool and a transaction belong to the thread they began on.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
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

	var m motionManager
	defer m.clearLocked()
	apply := func() { m.applyTo(hostLayer) }

	m.setLoops(loops)
	if m.pending[0].sprite == buf {
		t.Fatal("setPending kept the caller's sprite image instead of a copy")
	}
	fill(0x80) // the caller reuses its buffer at once
	if got := m.pending[0].sprite.Pix[0]; got != 0x40 {
		t.Fatalf("pending sprite pixel after the caller changed its buffer = %#x, want 0x40", got)
	}
	apply()
	first := m.slots[0].content

	// Same buffer, new pixels: the content key changes, so the layer is given the new sprite.
	m.setLoops(loops)
	apply()
	second := m.slots[0].content
	if second == first {
		t.Fatal("unkeyed sprite with new pixels in a reused buffer kept its old content key")
	}

	// A new buffer with the same pixels reuses the pending copy and keeps the content key.
	copied := m.pending[0].sprite
	same := image.NewRGBA(buf.Rect)
	copy(same.Pix, buf.Pix)
	again := []graphicsdriver.NativeLoop{loops[0]}
	again[0].Sprite = same
	m.setLoops(again)
	if m.pending[0].sprite != copied {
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
	// An autorelease pool and a transaction belong to the thread they began on.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	sprite := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	var m motionManager
	defer m.clearLocked()
	key := func(id uint64) motionSpriteKey {
		return motionSpriteKey{spriteID: id, w: 2, h: 2, col: color.NRGBA{A: 255}}
	}
	for id := uint64(1); id <= maxCachedLoopSprites; id++ {
		if m.surfaceForSprite(key(id), sprite, 0) == 0 {
			t.Fatalf("surfaceForSprite(%d) = 0", id)
		}
	}
	m.surfaceForSprite(key(1), sprite, 0) // 1 is now the most recently used
	m.surfaceForSprite(key(maxCachedLoopSprites+1), sprite, 0)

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

var (
	sel_masksToBounds   = objc.RegisterName("masksToBounds")
	sel_animationForKey = objc.RegisterName("animationForKey:")
	sel_valueForKeyPath = objc.RegisterName("valueForKeyPath:")
	sel_doubleValue     = objc.RegisterName("doubleValue")
	sel_superlayer      = objc.RegisterName("superlayer")
	sel_zPosition       = objc.RegisterName("zPosition")
	sel_position        = objc.RegisterName("position")
	sel_opacity         = objc.RegisterName("opacity")
	sel_beginTime       = objc.RegisterName("beginTime")
	sel_duration        = objc.RegisterName("duration")
	sel_repeatCount     = objc.RegisterName("repeatCount")
	sel_values          = objc.RegisterName("values")
	sel_count           = objc.RegisterName("count")
)

// layerValue returns what layer has for a property with no animation applied.
func layerValue(layer objc.ID, prop graphicsdriver.MotionProperty) float64 {
	if prop == graphicsdriver.MotionOpacity {
		return float64(objc.Send[float32](layer, sel_opacity))
	}
	return objc.Send[float64](layer.Send(sel_valueForKeyPath, nsMotionKeyPaths[prop]), sel_doubleValue)
}

func closeTo(got, want float64) bool {
	return math.Abs(got-want) < 1e-3
}

// TestMotionLayerTree checks the layers' places: the order of the list is the order on the screen,
// a layer is in its parent, and a constant track is a value of the layer with no animation.
func TestMotionLayerTree(t *testing.T) {
	host := newTestHostLayer(t)
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	rect := graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{R: 0xff, A: 0xff}}
	layers := []graphicsdriver.MotionLayer{
		{ID: 1, Frame: image.Rect(100, 100, 100, 100), AnchorX: 20, AnchorY: 10, Tracks: []graphicsdriver.MotionTrack{
			{Property: graphicsdriver.MotionRotate, Values: []float32{0.5}},
			{Property: graphicsdriver.MotionTranslateX, Values: []float32{30}},
		}},
		{ID: 2, Parent: 1, Frame: image.Rect(0, 0, 40, 20), AnchorX: 20, AnchorY: 10, Content: rect, Tracks: []graphicsdriver.MotionTrack{
			{Property: graphicsdriver.MotionScaleY, Values: []float32{0.1}},
			{Property: graphicsdriver.MotionOpacity, Values: []float32{0.25}},
		}},
		{ID: 3, Frame: image.Rect(0, 0, 10, 10), Content: rect},
	}
	var m motionManager
	defer m.clearLocked()
	m.setLayers(t, layers)
	m.applyTo(host)
	if len(m.slots) != 3 {
		t.Fatalf("slots: %d, want 3", len(m.slots))
	}
	group, child, top := m.slots[0], m.slots[1], m.slots[2]
	if got := child.clipLayer.Send(sel_superlayer); got != group.contentLayer {
		t.Error("the child is not in its parent's content layer")
	}
	if got := top.clipLayer.Send(sel_superlayer); got != m.root {
		t.Error("a layer with no parent is not in the root")
	}
	for i, s := range m.slots {
		if got := objc.Send[float64](s.clipLayer, sel_zPosition); got != float64(i) {
			t.Errorf("layer %d: zPosition %g", i, got)
		}
	}
	if m.animationsSet != 0 || m.constantsSet != 4 {
		t.Errorf("animations %d, constants %d, want 0 and 4", m.animationsSet, m.constantsSet)
	}
	for _, c := range []struct {
		slot *motionSlot
		prop graphicsdriver.MotionProperty
		want float64
	}{
		{group, graphicsdriver.MotionRotate, 0.5},
		{group, graphicsdriver.MotionTranslateX, 15}, // 30 pixels are 15 points
		{child, graphicsdriver.MotionScaleY, 0.1},
		{child, graphicsdriver.MotionScaleX, 1},
		{child, graphicsdriver.MotionOpacity, 0.25},
		{top, graphicsdriver.MotionOpacity, 1},
	} {
		if got := layerValue(c.slot.contentLayer, c.prop); !closeTo(got, c.want) {
			t.Errorf("layer %d, property %d: %g, want %g", c.slot.id, c.prop, got, c.want)
		}
	}
	// The group has no size: it is where its anchor is, and so is the child's anchor in it,
	// (20, 10) pixels from the group's frame both.
	if got := objc.Send[cgPoint](group.contentLayer, sel_position); !closeTo(got.X, 60) || !closeTo(got.Y, 55) {
		t.Errorf("the group is at %+v, want (60, 55)", got)
	}
	if got := objc.Send[cgRect](group.contentLayer, sel_bounds); !closeTo(got.Origin.X, 10) || !closeTo(got.Origin.Y, 5) {
		t.Errorf("the group's bounds start at %+v, want (10, 5)", got.Origin)
	}
	if got := objc.Send[cgPoint](child.contentLayer, sel_position); !closeTo(got.X, 10) || !closeTo(got.Y, 5) {
		t.Errorf("the child is at %+v, want (10, 5)", got)
	}

	// Only the group's translation changes, as a pointer followed does: nothing else is touched.
	moved := append([]graphicsdriver.MotionLayer(nil), layers...)
	moved[0].Tracks = []graphicsdriver.MotionTrack{
		{Property: graphicsdriver.MotionRotate, Values: []float32{0.5}},
		{Property: graphicsdriver.MotionTranslateX, Values: []float32{50}},
	}
	made, contents := m.slotsMade, m.contentsSet
	m.setLayers(t, moved)
	m.applyTo(host)
	if m.slotsMade != made || m.contentsSet != contents || m.constantsSet != 5 {
		t.Errorf("after one value changed: %d layers made, %d contents set, %d constants set; want %d, %d, 5",
			m.slotsMade, m.contentsSet, m.constantsSet, made, contents)
	}
	if got := layerValue(m.slots[0].contentLayer, graphicsdriver.MotionTranslateX); !closeTo(got, 25) {
		t.Errorf("the group's translation: %g, want 25", got)
	}

	// The order changes, and the child leaves its parent: the same layers, placed anew.
	reordered := []graphicsdriver.MotionLayer{moved[2], moved[0], moved[1]}
	reordered[2].Parent = 0
	m.setLayers(t, reordered)
	m.applyTo(host)
	if m.slotsMade != made {
		t.Errorf("reordering made %d layers", m.slotsMade-made)
	}
	if m.slots[0] != top || m.slots[2] != child {
		t.Error("reordering did not keep the layers of the same IDs")
	}
	if got := child.clipLayer.Send(sel_superlayer); got != m.root {
		t.Error("the child that left its parent is not in the root")
	}
	if got := objc.Send[float64](top.clipLayer, sel_zPosition); got != 0 {
		t.Errorf("the layer now first has zPosition %g", got)
	}
	// A track taken away leaves the property at rest.
	if got := layerValue(child.contentLayer, graphicsdriver.MotionScaleY); !closeTo(got, 0.1) {
		t.Errorf("the child's scale: %g, want 0.1", got)
	}
	reordered[2].Tracks = nil
	m.setLayers(t, reordered)
	m.applyTo(host)
	if got := layerValue(child.contentLayer, graphicsdriver.MotionScaleY); !closeTo(got, 1) {
		t.Errorf("the child's scale with no track: %g, want 1", got)
	}
	if got := layerValue(child.contentLayer, graphicsdriver.MotionOpacity); !closeTo(got, 1) {
		t.Errorf("the child's opacity with no track: %g, want 1", got)
	}
}

// TestMotionSetAgainGoesOn checks that layers given again change nothing they do not have to: a
// track with the same start goes on, a sprite of the same name is neither read nor copied, and a
// track whose start moved starts anew.
func TestMotionSetAgainGoesOn(t *testing.T) {
	host := newTestHostLayer(t)
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	sprite := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	begin := time.Now()
	layers := func(begin time.Time, version uint64) []graphicsdriver.MotionLayer {
		return []graphicsdriver.MotionLayer{{
			ID: 7, Frame: image.Rect(0, 0, 4, 4),
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 3, SpriteVersion: version, Sprite: sprite},
			Tracks: []graphicsdriver.MotionTrack{{
				Property: graphicsdriver.MotionOpacity, Values: []float32{1, 0}, Duration: time.Second, Repeat: 10,
				Eases: []graphicsdriver.MotionEase{{Kind: graphicsdriver.MotionStep}}, Hold: true, Begin: begin,
			}},
		}}
	}
	animBegin := func(m *motionManager) float64 {
		anim := m.slots[0].contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionOpacity])
		if anim == 0 {
			t.Fatal("the layer has no animation of its opacity")
		}
		return objc.Send[float64](anim, sel_beginTime)
	}
	var m motionManager
	defer m.clearLocked()
	m.setLayers(t, layers(begin, 1))
	m.applyTo(host)
	if m.animationsSet != 1 || m.contentsSet != 1 || m.spritesCopied != 1 || m.spritesHashed != 0 {
		t.Fatalf("first: %d animations, %d contents, %d sprites copied, %d hashed; want 1, 1, 1, 0",
			m.animationsSet, m.contentsSet, m.spritesCopied, m.spritesHashed)
	}
	anim := m.slots[0].contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionOpacity])
	beginTime := animBegin(&m)
	if got := objc.Send[float32](anim, sel_repeatCount); got != 10 {
		t.Errorf("repeatCount = %g, want 10", got)
	}
	if got := objc.Send[float64](anim, sel_duration); got != 1 {
		t.Errorf("duration = %g, want 1", got)
	}
	// A step is two keys at one time, and one more when it is the last, taken just short of
	// the end.
	if got := objc.Send[uint64](anim.Send(sel_values), sel_count); got != 4 {
		t.Errorf("keys = %d, want 4", got)
	}

	// Again, the pixels changed under the same name and the start 2 ms off: nothing happens.
	sprite.Pix[0] = 0
	time.Sleep(20 * time.Millisecond)
	m.setLayers(t, layers(begin.Add(2*time.Millisecond), 1))
	m.applyTo(host)
	if m.animationsSet != 1 || m.contentsSet != 1 || m.spritesCopied != 1 || m.slotsMade != 1 {
		t.Errorf("given again: %d animations, %d contents, %d sprites copied, %d layers; want 1 of each",
			m.animationsSet, m.contentsSet, m.spritesCopied, m.slotsMade)
	}
	if got := animBegin(&m); got != beginTime {
		t.Errorf("the animation's start moved from %v to %v", beginTime, got)
	}

	// A new version: the pixels are copied and shown, and the track goes on.
	m.setLayers(t, layers(begin, 2))
	m.applyTo(host)
	if m.animationsSet != 1 || m.contentsSet != 2 || m.spritesCopied != 2 {
		t.Errorf("new version: %d animations, %d contents, %d sprites copied; want 1, 2, 2", m.animationsSet, m.contentsSet, m.spritesCopied)
	}

	// The start moved by a second, as when a caret is reset by a key: the track starts anew.
	m.setLayers(t, layers(begin.Add(time.Second), 2))
	m.applyTo(host)
	if m.animationsSet != 2 {
		t.Errorf("start moved: %d animations, want 2", m.animationsSet)
	}
	if got := animBegin(&m); !closeTo(got-beginTime, 1) {
		t.Errorf("the animation's start moved by %v, want 1 s", got-beginTime)
	}

	// With no Begin a track starts at the call, each call anew.
	free := layers(time.Time{}, 2)
	m.setLayers(t, free)
	first := m.pending[0].tracks[0].begin
	time.Sleep(20 * time.Millisecond)
	m.setLayers(t, free)
	if got := m.pending[0].tracks[0].begin; got == first {
		t.Errorf("a track with no Begin, set again 20 ms later, kept its start")
	}
}

// TestMotionTracksKeepStartAcrossDrop checks that tracks go on from where they would be when the
// layers are made again after the window was hidden.
func TestMotionTracksKeepStartAcrossDrop(t *testing.T) {
	host := newTestHostLayer(t)
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	var m motionManager
	defer m.clearLocked()
	m.setLoops(testLoops())
	m.applyTo(host)
	key := nsMotionAnimKeys[graphicsdriver.MotionRotate]
	before := objc.Send[float64](m.slots[0].contentLayer.Send(sel_animationForKey, key), sel_beginTime)
	m.dropLayersLocked()
	if len(m.slots) != 0 || !m.dirty {
		t.Fatalf("after the drop: %d slots, dirty %v", len(m.slots), m.dirty)
	}
	time.Sleep(20 * time.Millisecond)
	m.applyTo(host)
	if len(m.slots) != 2 {
		t.Fatalf("after the drop and an apply: %d slots, want 2", len(m.slots))
	}
	if got := objc.Send[float64](m.slots[0].contentLayer.Send(sel_animationForKey, key), sel_beginTime); got != before {
		t.Errorf("the loop's start moved from %v to %v across the drop", before, got)
	}
}

// TestSwapChainMotionNow checks that MotionNow shows layers with no frame on a chain that shows
// one, and leaves them for the first frame on a chain that does not.
func TestSwapChainMotionNow(t *testing.T) {
	g := newTestGraphics(t)
	c := newTestSwapChain(t, g)
	defer c.release()

	now := time.Now()
	layers := loopLayers(testLoops(), now)
	if !c.setMotion(layers, graphicsdriver.MotionNow, now) {
		t.Fatal("setMotion = false")
	}
	if n, root := loopSlotCount(c); n != 0 || root {
		t.Fatalf("before any frame: slots=%d root=%v, want none: nothing is shown to put them over", n, root)
	}
	// Nor is anything shown while the first frame is presented but not yet on the layer, as
	// when the main thread is to show it.
	func() {
		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()
		if tex, _ := c.acquire(800, 600); tex == (mtl.Texture{}) {
			t.Fatal("acquire returned no texture")
		}
		cb := g.cq.CommandBuffer()
		cb.Commit()
		var show func()
		c.present(cb, func(f func()) { show = f })
		if show == nil {
			t.Fatal("present left nothing for the main thread")
		}
		if !c.setMotion(layers, graphicsdriver.MotionNow, now) {
			t.Fatal("setMotion = false")
		}
		if n, root := loopSlotCount(c); n != 0 || root {
			t.Fatalf("with the first frame not yet shown: slots=%d root=%v, want none", n, root)
		}
		show()
	}()
	if n, _ := loopSlotCount(c); n != 2 {
		t.Fatalf("after the first frame: slots=%d, want 2", n)
	}

	// With a frame on the screen, layers change with no present.
	if !c.setMotion(layers[:1], graphicsdriver.MotionNow, now) {
		t.Fatal("setMotion = false")
	}
	if n, _ := loopSlotCount(c); n != 1 {
		t.Fatalf("after MotionNow with one layer: slots=%d, want 1", n)
	}
	if !c.setMotion(nil, graphicsdriver.MotionNow, now) {
		t.Fatal("setMotion = false")
	}
	if n, root := loopSlotCount(c); n != 0 || root {
		t.Fatalf("after MotionNow with none: slots=%d root=%v, want none", n, root)
	}
	// MotionWithFrame waits for the frame.
	if !c.setMotion(layers, graphicsdriver.MotionWithFrame, now) {
		t.Fatal("setMotion = false")
	}
	if n, _ := loopSlotCount(c); n != 0 {
		t.Fatalf("after MotionWithFrame and no frame: slots=%d, want 0", n)
	}
	presentTestFrame(t, g, c)
	if n, _ := loopSlotCount(c); n != 2 {
		t.Fatalf("after the frame: slots=%d, want 2", n)
	}

	// A hidden window shows nothing: the layers wait for its first frame back.
	c.drop()
	if !c.setMotion(layers[:1], graphicsdriver.MotionNow, now) {
		t.Fatal("setMotion = false")
	}
	if n, root := loopSlotCount(c); n != 0 || root {
		t.Fatalf("MotionNow on a hidden window: slots=%d root=%v, want none", n, root)
	}
	presentTestFrame(t, g, c)
	if n, _ := loopSlotCount(c); n != 1 {
		t.Fatalf("after the first frame back: slots=%d, want 1", n)
	}
}

// TestSwapChainSpriteWithoutItsPixels checks that a sprite with fewer pixels than its bounds say
// shows nothing, as one with none does, and leaves the chain as usable as it was.
func TestSwapChainSpriteWithoutItsPixels(t *testing.T) {
	g := newTestGraphics(t)
	c := newTestSwapChain(t, g)
	defer c.release()
	presentTestFrame(t, g, c)

	now := time.Now()
	for name, sp := range map[string]*image.RGBA{
		"no pixels":        {Rect: image.Rect(0, 0, 4, 4), Stride: 16},
		"a row short":      {Rect: image.Rect(0, 0, 4, 4), Stride: 16, Pix: make([]byte, 48)},
		"rows too narrow":  {Rect: image.Rect(0, 0, 4, 4), Stride: 8, Pix: make([]byte, 64)},
		"bounds elsewhere": {Rect: image.Rect(8, 8, 12, 12), Stride: 16, Pix: make([]byte, 60)},
	} {
		for _, keyed := range []uint64{0, 7} {
			layers := []graphicsdriver.MotionLayer{{
				ID: 1, Frame: image.Rect(0, 0, 8, 8), Scale: 2,
				Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: keyed, Sprite: sp},
			}}
			if !c.setMotion(layers, graphicsdriver.MotionNow, now) {
				t.Fatalf("%s, sprite ID %d: setMotion = false", name, keyed)
			}
			c.mu.Lock()
			kind, sprite := c.motion.pending[0].kind, c.motion.pending[0].sprite
			c.mu.Unlock()
			if kind != graphicsdriver.MotionNone || sprite != nil {
				t.Errorf("%s, sprite ID %d: the layer shows kind %v, want nothing", name, keyed, kind)
			}
		}
		lp := testLoops()[:1]
		lp[0].Sprite = sp
		if !c.setMotion(loopLayers(lp, now), graphicsdriver.MotionWithFrame, now) {
			t.Fatalf("%s: setMotion of a loop = false", name)
		}
	}
	// The chain presents as before.
	presentTestFrame(t, g, c)
	if n, _ := loopSlotCount(c); n != 1 {
		t.Fatalf("after a frame: slots=%d, want 1", n)
	}
}

// TestSurfaceRefusesMotionLayersItCannotShow checks that layers that are not well formed, or that
// the driver does not show, are refused whole and change nothing.
func TestSurfaceRefusesMotionLayersItCannotShow(t *testing.T) {
	g := newTestGraphics(t)
	c := newTestSwapChain(t, g)
	s := &Surface{graphics: g}
	s.view.chain = c
	defer c.release()

	if got, want := s.MotionCaps(), (graphicsdriver.MotionCaps{Tracks: true, CommitNow: true}); got != want {
		t.Errorf("MotionCaps = %+v, want %+v", got, want)
	}
	good := loopLayers(testLoops(), time.Now())
	if !s.SetMotionLayers(good, graphicsdriver.MotionWithFrame) {
		t.Fatal("SetMotionLayers = false")
	}
	bad := append([]graphicsdriver.MotionLayer(nil), good...)
	bad = append(bad, graphicsdriver.MotionLayer{ID: 9, Frame: image.Rect(0, 0, 4, 4), Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionImage}})
	if s.SetMotionLayers(bad, graphicsdriver.MotionWithFrame) {
		t.Error("layers with an image were taken")
	}
	bad[len(bad)-1] = graphicsdriver.MotionLayer{ID: 9, Parent: 77, Frame: image.Rect(0, 0, 4, 4)}
	if s.SetMotionLayers(bad, graphicsdriver.MotionWithFrame) {
		t.Error("layers with a parent that is not there were taken")
	}
	c.mu.Lock()
	n := len(c.motion.pending)
	c.mu.Unlock()
	if n != len(good) {
		t.Errorf("pending layers after refusals: %d, want %d", n, len(good))
	}
}

// TestSpriteIsShownAsAnIOSurface checks that a sprite goes to its layer as an IOSurface of its
// own pixels, tinted, whose colors are of the swap chain's color space. A CGImage is what Core
// Animation draws again in this process to convert its colors, and keeps the copies of.
func TestSpriteIsShownAsAnIOSurface(t *testing.T) {
	host := newTestHostLayer(t)
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()
	if err := loadIOSurface(); err != nil {
		t.Fatalf("loadIOSurface: %v", err)
	}
	open := func(path string) uintptr {
		lib, err := purego.Dlopen(path, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			t.Fatal(err)
		}
		return lib
	}
	ios := open("/System/Library/Frameworks/IOSurface.framework/IOSurface")
	cf := open("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation")
	var (
		surfaceTypeID func() uintptr
		typeIDOf      func(ref uintptr) uintptr
		copyValue     func(surface, key uintptr) uintptr
		equal         func(a, b uintptr) bool
		widthOf       func(surface uintptr) uintptr
		heightOf      func(surface uintptr) uintptr
	)
	purego.RegisterLibFunc(&surfaceTypeID, ios, "IOSurfaceGetTypeID")
	purego.RegisterLibFunc(&copyValue, ios, "IOSurfaceCopyValue")
	purego.RegisterLibFunc(&widthOf, ios, "IOSurfaceGetWidth")
	purego.RegisterLibFunc(&heightOf, ios, "IOSurfaceGetHeight")
	purego.RegisterLibFunc(&typeIDOf, cf, "CFGetTypeID")
	purego.RegisterLibFunc(&equal, cf, "CFEqual")

	// 5 by 3 pixels inside a larger image, so that neither its first pixel nor its rows are
	// where the image's are. The last row is half clear, and one pixel wholly.
	whole := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for i := range whole.Pix {
		whole.Pix[i] = 0x99
	}
	sprite := whole.SubImage(image.Rect(2, 1, 7, 4)).(*image.RGBA)
	for y := range 3 {
		for x := range 5 {
			c := color.RGBA{R: uint8(200 - 30*x), G: uint8(40 + 50*y), B: uint8(10 + 20*x + 5*y), A: 0xff}
			if y == 2 {
				c = color.RGBA{R: uint8(0x80 - 20*x), G: 0x40, B: uint8(10 * x), A: 0x80}
			}
			if x == 4 && y == 1 {
				c = color.RGBA{}
			}
			sprite.SetRGBA(2+x, 1+y, c)
		}
	}
	tint := color.NRGBA{R: 255, G: 128, B: 64, A: 128}
	// check reads surface back: premultiplied BGRA of the sprite by the tint, of the color space
	// that space names.
	check := func(what string, surface, space uintptr) {
		t.Helper()
		if got, want := typeIDOf(surface), surfaceTypeID(); got != want {
			t.Fatalf("%s: a CF object of type %d, want an IOSurface (%d)", what, got, want)
		}
		if w, h := widthOf(surface), heightOf(surface); w != 5 || h != 3 {
			t.Fatalf("%s: %d by %d pixels, want 5 by 3", what, w, h)
		}
		name := copyValue(surface, ioSurface.kColorSpace)
		if name == 0 || !equal(name, space) {
			t.Errorf("%s: the surface's color space is not the one asked for", what)
		}
		if name != 0 {
			purego.SyscallN(ioSurface.cfRelease, name)
		}
		if r, _, _ := purego.SyscallN(ioSurface.lock, surface, 1, 0); int32(r) != 0 { // read only
			t.Fatalf("%s: IOSurfaceLock = %d", what, int32(r))
		}
		defer purego.SyscallN(ioSurface.unlock, surface, 1, 0)
		base, _, _ := purego.SyscallN(ioSurface.baseAddress, surface)
		stride, _, _ := purego.SyscallN(ioSurface.bytesPerRow, surface)
		pix := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), 3*int(stride))
		mul := func(s, c uint8) uint8 { return uint8((uint32(s)*uint32(c)*uint32(tint.A) + 32512) / 65025) }
		for y := range 3 {
			for x := range 5 {
				s := sprite.RGBAAt(2+x, 1+y)
				want := [4]uint8{mul(s.B, tint.B), mul(s.G, tint.G), mul(s.R, tint.R), uint8((uint32(s.A)*uint32(tint.A) + 127) / 255)}
				if got := [4]uint8(pix[y*int(stride)+x*4:]); got != want {
					t.Errorf("%s: pixel (%d, %d) is BGRA %v, want %v", what, x, y, got, want)
				}
			}
		}
	}

	var m motionManager
	defer m.clearLocked()
	m.setLayers(t, []graphicsdriver.MotionLayer{{
		ID: 1, Frame: image.Rect(0, 0, 10, 6), Scale: 2,
		Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, Color: tint, Sprite: sprite},
	}})
	m.applyTo(host)
	if len(m.slots) != 1 {
		t.Fatalf("%d slots, want 1", len(m.slots))
	}
	contents := m.slots[0].contentLayer.Send(objc.RegisterName("contents"))
	if contents == 0 {
		t.Fatal("the sprite's layer has no contents")
	}
	check("on its layer", uintptr(contents), ioSurface.kSRGB)
	if m.spritesBuilt != 1 {
		t.Errorf("spritesBuilt = %d, want 1", m.spritesBuilt)
	}

	// In a swap chain of Display P3, the sprite's colors are of Display P3 as its frames' are.
	key := motionSpriteKey{w: 5, h: 3, col: tint}
	surface := m.surfaceForSprite(key, sprite, ioSurface.kDisplayP3)
	if surface == 0 {
		t.Fatal("surfaceForSprite = 0")
	}
	defer purego.SyscallN(ioSurface.cfRelease, surface)
	check("of Display P3", surface, ioSurface.kDisplayP3)
}
