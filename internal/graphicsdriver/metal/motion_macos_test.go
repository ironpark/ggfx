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
	if !m.setPending(layers, caCurrentMediaTime(), time.Now()) {
		t.Fatal("setPending returned false")
	}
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
				s.HasMotionSprite(9, 1)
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
	if s.HasMotionSprite(9, 1) {
		t.Error("HasMotionSprite after Dispose = true")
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

	if got, want := s.MotionCaps(), (graphicsdriver.MotionCaps{Tracks: true, CommitNow: true, Frames: true, ClipFade: true, ResidentSprites: true}); got != want {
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

// TestMotionFramesOnALayer checks a flip book as the manager keeps and shows it: its frames in
// one image with a pixel around each, the part of the image the layer shows with no track, with
// a track of one frame and under an animation that jumps, and that neither the image nor the
// animation is made again for the same book given again.
func TestMotionFramesOnALayer(t *testing.T) {
	host := newTestHostLayer(t)
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()
	if err := loadIOSurface(); err != nil {
		t.Fatalf("loadIOSurface: %v", err)
	}
	var (
		sel_contentsRect    = objc.RegisterName("contentsRect")
		sel_contents        = objc.RegisterName("contents")
		sel_calculationMode = objc.RegisterName("calculationMode")
		sel_values          = objc.RegisterName("values")
		sel_keyTimes        = objc.RegisterName("keyTimes")
		sel_count           = objc.RegisterName("count")
		sel_objectAtIndex   = objc.RegisterName("objectAtIndex:")
		sel_rectValue       = objc.RegisterName("rectValue")
		sel_doubleValue     = objc.RegisterName("doubleValue")
		sel_beginTime       = objc.RegisterName("beginTime")
		sel_isEqualToString = objc.RegisterName("isEqualToString:")
	)

	// Five frames of 3 by 2 pixels lie three by two in an image of 15 by 8. Each pixel says its
	// frame and where in it it is.
	const w, h, n = 3, 2, 5
	newFrames := func() []*image.RGBA {
		frames := make([]*image.RGBA, n)
		for i := range frames {
			f := image.NewRGBA(image.Rect(0, 0, w, h))
			for y := range h {
				for x := range w {
					f.SetRGBA(x, y, color.RGBA{R: uint8(40 * (i + 1)), G: uint8(10 * x), B: uint8(10 * y), A: 0xff})
				}
			}
			frames[i] = f
		}
		return frames
	}
	frames := newFrames()
	grid, ok := graphicsdriver.MotionFramesGrid(w, h, n)
	if !ok || grid.Cols != 3 || grid.Rows != 2 {
		t.Fatalf("grid = %+v, %v, want 3 columns and 2 rows", grid, ok)
	}
	rectOf := func(i int) cgRect {
		x, y := grid.Origin(i)
		return cgRect{Origin: cgPoint{X: float64(x) / 15, Y: float64(y) / 8}, Size: cocoa.CGSize{Width: 3.0 / 15, Height: 2.0 / 8}}
	}
	whole := cgRect{Size: cocoa.CGSize{Width: 1, Height: 1}}
	near := func(a, b cgRect) bool {
		return closeTo(a.Origin.X, b.Origin.X) && closeTo(a.Origin.Y, b.Origin.Y) && closeTo(a.Size.Width, b.Size.Width) && closeTo(a.Size.Height, b.Size.Height)
	}
	begin := time.Now()
	flip := graphicsdriver.MotionTrack{Property: graphicsdriver.MotionFrame, Values: []float32{0, n}, Duration: 2 * time.Second, Repeat: math.Inf(1), Begin: begin}
	layer := graphicsdriver.MotionLayer{
		ID: 1, Frame: image.Rect(0, 0, 30, 20), Scale: 2,
		Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: frames, SpriteID: 4, SpriteVersion: 1},
		Tracks: []graphicsdriver.MotionTrack{
			flip,
			{Property: graphicsdriver.MotionRotate, Values: []float32{0, 1}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
		},
	}
	var m motionManager
	defer m.clearLocked()
	set := func(l graphicsdriver.MotionLayer) *motionSlot {
		t.Helper()
		m.setLayers(t, []graphicsdriver.MotionLayer{l})
		m.applyTo(host)
		if len(m.slots) != 1 {
			t.Fatalf("%d slots, want 1", len(m.slots))
		}
		return m.slots[0]
	}
	rectShown := func(s *motionSlot) cgRect { return objc.Send[cgRect](s.contentLayer, sel_contentsRect) }

	slot := set(layer)
	// The one image: every frame where the grid says, with its edge again around it.
	surface := uintptr(slot.contentLayer.Send(sel_contents))
	if surface == 0 {
		t.Fatal("the flip book's layer has no contents")
	}
	if r, _, _ := purego.SyscallN(ioSurface.lock, surface, 1, 0); int32(r) != 0 {
		t.Fatalf("IOSurfaceLock = %d", int32(r))
	}
	base, _, _ := purego.SyscallN(ioSurface.baseAddress, surface)
	stride, _, _ := purego.SyscallN(ioSurface.bytesPerRow, surface)
	pix := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), 8*int(stride))
	clamp := func(v, hi int) int { return min(max(v, 0), hi) }
	for i := range n {
		x0, y0 := grid.Origin(i)
		for y := -1; y <= h; y++ {
			for x := -1; x <= w; x++ {
				at := (y0+y)*int(stride) + (x0+x)*4
				// BGRA of the frame's nearest pixel.
				want := [4]uint8{uint8(10 * clamp(y, h-1)), uint8(10 * clamp(x, w-1)), uint8(40 * (i + 1)), 0xff}
				if got := [4]uint8(pix[at:]); got != want {
					t.Errorf("frame %d, pixel (%d, %d) of the image: BGRA %v, want %v", i, x, y, got, want)
				}
			}
		}
	}
	purego.SyscallN(ioSurface.unlock, surface, 1, 0)

	// Under the animation the layer's own value is the first frame, for a track that does not
	// hold to show before and after.
	if got := rectShown(slot); !near(got, rectOf(0)) {
		t.Errorf("with a track: contentsRect = %+v, want the first frame's %+v", got, rectOf(0))
	}
	anim := slot.contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionFrame])
	if anim == 0 {
		t.Fatal("no animation of frames")
	}
	if !objc.Send[bool](anim.Send(sel_calculationMode), sel_isEqualToString, nsCalculationDiscrete) {
		t.Error("the animation of frames does not jump from frame to frame")
	}
	values, times := anim.Send(sel_values), anim.Send(sel_keyTimes)
	if got := objc.Send[uint](values, sel_count); got != n {
		t.Fatalf("the animation has %d frames, want %d", got, n)
	}
	// One time more than frames: the last is the end of the pass.
	if got := objc.Send[uint](times, sel_count); got != n+1 {
		t.Fatalf("the animation has %d times, want %d", got, n+1)
	}
	for i := range n {
		if got := objc.Send[cgRect](values.Send(sel_objectAtIndex, uint(i)), sel_rectValue); !near(got, rectOf(i)) {
			t.Errorf("frame %d of the animation = %+v, want %+v", i, got, rectOf(i))
		}
		if got, want := objc.Send[float64](times.Send(sel_objectAtIndex, uint(i)), sel_doubleValue), float64(i)/n; !closeTo(got, want) {
			t.Errorf("frame %d shows from %g of a pass, want %g", i, got, want)
		}
	}
	if got := objc.Send[float64](times.Send(sel_objectAtIndex, uint(n)), sel_doubleValue); got != 1 {
		t.Errorf("the last time = %g, want 1", got)
	}
	// It and the turn start at one moment.
	turn := slot.contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionRotate])
	if a, b := objc.Send[float64](anim, sel_beginTime), objc.Send[float64](turn, sel_beginTime); a != b {
		t.Errorf("the frames begin at %g and the turn at %g", a, b)
	}

	// Given again, in new images that hold other pixels under the same name: nothing is read,
	// copied or made again.
	copied, built, animated, contents := m.spritesCopied, m.spritesBuilt, m.animationsSet, m.contentsSet
	again := layer
	again.Content.Frames = newFrames()
	again.Content.Frames[2].Pix[0] ^= 0xff
	again.Frame = again.Frame.Add(image.Pt(7, 0))
	set(again)
	if m.spritesCopied != copied || m.spritesBuilt != built || m.animationsSet != animated || m.contentsSet != contents || m.spritesHashed != 0 {
		t.Errorf("given again: %d copies, %d images, %d animations, %d contents, %d hashes more",
			m.spritesCopied-copied, m.spritesBuilt-built, m.animationsSet-animated, m.contentsSet-contents, m.spritesHashed)
	}
	// A new version is a new image, under the animation that runs.
	again.Content.SpriteVersion = 2
	set(again)
	if m.spritesCopied != copied+1 || m.spritesBuilt != built+1 || m.animationsSet != animated {
		t.Errorf("a new version: %d copies, %d images, %d animations more, want 1, 1 and 0",
			m.spritesCopied-copied, m.spritesBuilt-built, m.animationsSet-animated)
	}

	// A track of one frame is no animation: the layer shows that part.
	held := layer
	held.Tracks = []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionFrame, Values: []float32{3.7}}}
	slot = set(held)
	if got := rectShown(slot); !near(got, rectOf(3)) {
		t.Errorf("held at 3.7: contentsRect = %+v, want frame 3's %+v", got, rectOf(3))
	}
	if slot.contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionFrame]) != 0 {
		t.Error("held at one frame, the animation of frames is still there")
	}
	// With no track the first frame shows.
	held.Tracks = nil
	if got := rectShown(set(held)); !near(got, rectOf(0)) {
		t.Errorf("with no track: contentsRect = %+v, want the first frame's %+v", got, rectOf(0))
	}

	// Frames of another size lie otherwise in their image: the same track, of as many frames at
	// the same times, is then another animation, and one frame held another part.
	set(layer)
	animated = m.animationsSet
	wider := layer
	wider.Content.SpriteVersion = 3
	wider.Content.Frames = make([]*image.RGBA, n)
	for i := range wider.Content.Frames {
		wider.Content.Frames[i] = image.NewRGBA(image.Rect(0, 0, 2*w, h))
	}
	wideGrid, _ := graphicsdriver.MotionFramesGrid(2*w, h, n)
	slot = set(wider)
	if m.animationsSet != animated+1 {
		t.Errorf("frames of another size under the same track: %d animations more, want 1", m.animationsSet-animated)
	}
	anim = slot.contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionFrame])
	if got, want := objc.Send[cgRect](anim.Send(sel_values).Send(sel_objectAtIndex, uint(4)), sel_rectValue), motionFrameRect(wideGrid, 4); !near(got, want) {
		t.Errorf("frame 4 of the animation of wider frames = %+v, want %+v", got, want)
	}
	set(held)
	held.Content = wider.Content
	if got, want := rectShown(set(held)), motionFrameRect(wideGrid, 0); !near(got, want) {
		t.Errorf("wider frames with no track: contentsRect = %+v, want %+v", got, want)
	}

	// A sprite named as a flip book, and as large as the book's one image, is not that image.
	set(layer)
	copied = m.spritesCopied
	same := layer
	same.Tracks = nil
	same.Content = graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 4, SpriteVersion: 1, Sprite: image.NewRGBA(image.Rect(0, 0, 15, 8))}
	slot = set(same)
	if m.spritesCopied != copied+1 {
		t.Errorf("a sprite named as a flip book: %d copies more, want 1", m.spritesCopied-copied)
	}
	// The previously cached flip book is reused from bookCache when it returns.
	set(layer)
	if m.spritesCopied != copied+1 {
		t.Errorf("a cached flip book returning: %d copies more, want 1", m.spritesCopied-copied)
	}
	// And a flip book named as a sprite that was never uploaded as a book is not the sprite.
	sameOnly := same
	sameOnly.Content.SpriteVersion = 99
	set(sameOnly)
	copied = m.spritesCopied
	bookNamedAsSprite := layer
	bookNamedAsSprite.Content.SpriteVersion = 99
	set(bookNamedAsSprite)
	if m.spritesCopied != copied+1 {
		t.Errorf("a flip book named as a sprite: %d copies more, want 1", m.spritesCopied-copied)
	}

	// A sprite on the layer that showed a flip book shows whole.
	sprite := layer
	sprite.Tracks = nil
	sprite.Content = graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, Sprite: frames[0]}
	slot = set(sprite)
	if got := rectShown(slot); !near(got, whole) {
		t.Errorf("a sprite after a flip book: contentsRect = %+v, want the whole image", got)
	}
	if slot.contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionFrame]) != 0 {
		t.Error("a sprite after a flip book still has the animation of frames")
	}

	// With no name the pixels name the frames: the same in other images are the same book.
	unnamed := layer
	unnamed.Content.SpriteID, unnamed.Content.SpriteVersion = 0, 0
	set(unnamed)
	copied = m.spritesCopied
	unnamed.Content.Frames = newFrames()
	set(unnamed)
	if m.spritesCopied != copied {
		t.Errorf("the same pixels with no name: %d copies more", m.spritesCopied-copied)
	}
	unnamed.Content.Frames[4].Pix[5] ^= 0xff
	set(unnamed)
	if m.spritesCopied != copied+1 {
		t.Errorf("other pixels with no name: %d copies more, want 1", m.spritesCopied-copied)
	}

	// In another color a book is another image, the frames' pixels by the color, and in one
	// color one image. With no color it is as it was given. Each is tagged with the swap chain's
	// color space when it is shown, and the layer shows the very image that is kept.
	set(layer)
	plain := m.pending[0].book
	copied = m.spritesCopied
	red := layer
	red.Content.Color = color.NRGBA{R: 0xff, A: 0x80}
	redToo := red
	redToo.ID = 2
	white := layer
	white.ID = 3
	white.Content.Color = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	m.setLayers(t, []graphicsdriver.MotionLayer{red, redToo, white})
	if m.spritesCopied != copied+1 {
		t.Errorf("a book in two colors: %d copies more, want 1", m.spritesCopied-copied)
	}
	if a, b, c := m.pending[0].book, m.pending[1].book, m.pending[2].book; a == 0 || a != b || a == c || c != plain {
		t.Errorf("books of red, red and white = %#x, %#x, %#x; the plain one was %#x", a, b, c, plain)
	}
	objc.ID(class_CATransaction).Send(sel_begin)
	objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
	m.applyLocked(host, 800, 600, ioSurface.kDisplayP3)
	objc.ID(class_CATransaction).Send(sel_commit)
	copyValue, err := purego.Dlsym(purego.RTLD_DEFAULT, "IOSurfaceCopyValue")
	if err != nil {
		t.Fatal(err)
	}
	cfEqual, err := purego.Dlsym(purego.RTLD_DEFAULT, "CFEqual")
	if err != nil {
		t.Fatal(err)
	}
	for i, slot := range m.slots {
		shown := uintptr(slot.contentLayer.Send(sel_contents))
		if shown != m.pending[i].book {
			t.Errorf("layer %d shows %#x, want its book %#x", i, shown, m.pending[i].book)
		}
		name, _, _ := purego.SyscallN(copyValue, shown, ioSurface.kColorSpace)
		if eq, _, _ := purego.SyscallN(cfEqual, name, ioSurface.kDisplayP3); name == 0 || uint8(eq) == 0 {
			t.Errorf("layer %d: the book's color space is not Display P3", i)
		}
		if name != 0 {
			purego.SyscallN(ioSurface.cfRelease, name)
		}
	}
	{
		book := m.pending[0].book
		purego.SyscallN(ioSurface.lock, book, 1, 0)
		base, _, _ := purego.SyscallN(ioSurface.baseAddress, book)
		stride, _, _ := purego.SyscallN(ioSurface.bytesPerRow, book)
		x0, y0 := grid.Origin(0)
		// The second pixel of the first frame is (40, 10, 0, 255): BGRA by red at half.
		px := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), 8*int(stride))[y0*int(stride)+(x0+1)*4:]
		if got, want := [4]uint8(px), [4]uint8{0, 0, 20, 0x80}; got != want {
			t.Errorf("the red book's pixel = %v, want %v", got, want)
		}
		purego.SyscallN(ioSurface.unlock, book, 1, 0)
	}

	// A book that left the list and comes back under its name is made again, and the layer
	// shows the one that is kept: the one it showed before is not held on to.
	plainLayer := layer
	plainLayer.Tracks = nil
	set(plainLayer)
	gone := plainLayer
	gone.Content = graphicsdriver.MotionContent{}
	m.setLayers(t, []graphicsdriver.MotionLayer{gone})
	slot = set(plainLayer)
	if shown := uintptr(slot.contentLayer.Send(sel_contents)); shown != m.pending[0].book {
		t.Errorf("a book made again: the layer shows %#x, want %#x", shown, m.pending[0].book)
	}
	// No layers hold no books.
	m.setLayers(t, nil)
	if len(m.pending) != 0 {
		t.Errorf("%d layers pending after none were set", len(m.pending))
	}
	set(layer)

	// Each pending layer holds its book once, and a keyed book is also retained once by
	// bookCache until dropped, evicted, or cleared. Unkeyed books are never cached.
	{
		retainCount, err := purego.Dlsym(purego.RTLD_DEFAULT, "CFGetRetainCount")
		if err != nil {
			t.Fatal(err)
		}
		held := func(book uintptr) int {
			n, _, _ := purego.SyscallN(retainCount, book)
			return int(n)
		}
		var fresh motionManager
		defer fresh.clearLocked()
		second := layer
		second.ID = 2
		fresh.setLayers(t, []graphicsdriver.MotionLayer{layer, second})
		book := fresh.pending[0].book
		if got := held(book); got != 3 || fresh.pending[1].book != book {
			t.Errorf("a keyed book of two pending layers + bookCache is held %d times, want 3", got)
		}
		for range 3 {
			fresh.setLayers(t, []graphicsdriver.MotionLayer{layer})
		}
		if got := held(book); got != 2 || fresh.pending[0].book != book {
			t.Errorf("a keyed book of one pending layer + bookCache, set three times, is held %d times, want 2", got)
		}
		// Leaving pending keeps the keyed book in bookCache until dropped or cleared.
		purego.SyscallN(ioSurface.cfRetain, book)
		fresh.setLayers(t, nil)
		if got := held(book); got != 2 {
			t.Errorf("a keyed book in bookCache after setLayers(nil) is held %d times besides here, want 1", got-1)
		}
		if !fresh.hasSprite(layer.Content.SpriteID, layer.Content.SpriteVersion) {
			t.Error("hasSprite = false while keyed book is in bookCache")
		}
		fresh.dropLayersLocked()
		if got := held(book); got != 1 {
			t.Errorf("after dropLayersLocked its keyed book is held %d times besides here, want 0", got-1)
		}
		if fresh.hasSprite(layer.Content.SpriteID, layer.Content.SpriteVersion) {
			t.Error("hasSprite = true after dropLayersLocked released bookCache")
		}
		purego.SyscallN(ioSurface.cfRelease, book)

		// Unkeyed books are not cached and are released as soon as pending drops them.
		unkeyed1 := layer
		unkeyed1.Content.SpriteID, unkeyed1.Content.SpriteVersion = 0, 0
		unkeyed2 := unkeyed1
		unkeyed2.ID = 2
		fresh.setLayers(t, []graphicsdriver.MotionLayer{unkeyed1, unkeyed2})
		ubook := fresh.pending[0].book
		if got := held(ubook); got != 2 || fresh.pending[1].book != ubook {
			t.Errorf("an unkeyed book of two pending layers is held %d times, want 2", got)
		}
		purego.SyscallN(ioSurface.cfRetain, ubook)
		fresh.setLayers(t, nil)
		if got := held(ubook); got != 1 {
			t.Errorf("an unkeyed book of no pending layer is held %d times besides here, want 0", got-1)
		}
		purego.SyscallN(ioSurface.cfRelease, ubook)

		// So does a manager that is cleared.
		fresh.setLayers(t, []graphicsdriver.MotionLayer{layer, second})
		book = fresh.pending[0].book
		purego.SyscallN(ioSurface.cfRetain, book)
		fresh.clearLocked()
		if got := held(book); got != 1 {
			t.Errorf("after the manager is cleared its book is held %d times besides here, want 0", got-1)
		}
		if len(fresh.resident) != 0 {
			t.Errorf("after clearLocked resident map has %d entries, want 0", len(fresh.resident))
		}
		purego.SyscallN(ioSurface.cfRelease, book)

		// Frames of another size under a name are not the book that has it.
		fresh.setLayers(t, []graphicsdriver.MotionLayer{layer})
		book = fresh.pending[0].book
		sized := layer
		sized.Content.Frames = make([]*image.RGBA, n)
		for i := range sized.Content.Frames {
			sized.Content.Frames[i] = image.NewRGBA(image.Rect(0, 0, w, 2*h))
		}
		fresh.setLayers(t, []graphicsdriver.MotionLayer{sized})
		if fresh.pending[0].book == book || fresh.pending[0].grid.H != 2*h {
			t.Errorf("frames of another size under the same name took the book of the others: grid %+v", fresh.pending[0].grid)
		}
	}

	// Frames without their pixels show nothing, and their track is not kept.
	bare := layer
	bare.Content.Frames = []*image.RGBA{frames[0], {Rect: image.Rect(0, 0, w, h), Stride: 4 * w}}
	slot = set(bare)
	if slot.contentLayer.Send(sel_contents) != 0 {
		t.Error("frames without their pixels show something")
	}
	if slot.contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionFrame]) != 0 {
		t.Error("frames without their pixels have an animation of frames")
	}
	if got := rectShown(slot); !near(got, whole) {
		t.Errorf("frames without their pixels: contentsRect = %+v, want the whole image", got)
	}
	if slot.contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionRotate]) == 0 {
		t.Error("frames without their pixels lost the turn too")
	}
}

// TestMotionResidentSpritesAndBookCache checks GPU-resident sprite and flip-book references
// without CPU pixels, bounded LRU eviction of bookCache, HasMotionSprite consistency across
// eviction/drop/dispose, and atomic refusal of missing or tint-mismatched references.
func TestMotionResidentSpritesAndBookCache(t *testing.T) {
	host := newTestHostLayer(t)
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	sprite := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	frames := make([]*image.RGBA, 4)
	for i := range frames {
		f := image.NewRGBA(image.Rect(0, 0, 4, 4))
		for j := range f.Pix {
			f.Pix[j] = byte(40 * (i + 1))
		}
		frames[i] = f
	}

	var m motionManager
	defer m.clearLocked()

	// Nothing resident initially.
	if m.hasSprite(0, 0) || m.hasSprite(1, 0) || m.hasSprite(0, 1) || m.hasSprite(10, 1) {
		t.Fatal("fresh manager reported resident sprite")
	}

	// Missing resident sprite and flipbook refs are refused without modifying pending.
	spriteRef := graphicsdriver.MotionLayer{
		ID: 1, Frame: image.Rect(0, 0, 16, 16), Scale: 2,
		Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 10, SpriteVersion: 1},
	}
	bookRef := graphicsdriver.MotionLayer{
		ID: 2, Frame: image.Rect(20, 0, 36, 16), Scale: 2,
		Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: 20, SpriteVersion: 1},
		Tracks:  []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionFrame, Values: []float32{0, 4}, Duration: time.Second, Repeat: math.Inf(1)}},
	}
	if m.setPending([]graphicsdriver.MotionLayer{spriteRef}, caCurrentMediaTime(), time.Now()) {
		t.Fatal("missing resident sprite ref was accepted")
	}
	if m.setPending([]graphicsdriver.MotionLayer{bookRef}, caCurrentMediaTime(), time.Now()) {
		t.Fatal("missing resident flipbook ref was accepted")
	}

	// Upload both sprite and flipbook with CPU pixels.
	spriteUpload := spriteRef
	spriteUpload.Content.Sprite = sprite
	bookUpload := bookRef
	bookUpload.Content.Frames = frames
	m.setLayers(t, []graphicsdriver.MotionLayer{spriteUpload, bookUpload})
	if !m.hasSprite(10, 1) || !m.hasSprite(20, 1) {
		t.Fatal("uploaded sprite/book not reported resident before apply")
	}
	m.applyTo(host)
	copied, built := m.spritesCopied, m.spritesBuilt

	// Switch to resident refs (nil Sprite / nil Frames) while still active: drops CPU sprite
	// copy from pending and reuses GPU IOSurfaces with zero copies or rebuilds.
	m.setLayers(t, []graphicsdriver.MotionLayer{spriteRef, bookRef})
	if m.pending[0].sprite != nil || m.pending[0].surface == 0 {
		t.Errorf("resident sprite ref did not switch to GPU-only surface: sprite=%v surface=%#x", m.pending[0].sprite, m.pending[0].surface)
	}
	m.applyTo(host)
	if m.spritesCopied != copied || m.spritesBuilt != built {
		t.Errorf("resident refs rebuilt sprites: copied +%d built +%d", m.spritesCopied-copied, m.spritesBuilt-built)
	}

	// Simulate brief cover/offscreen transition: clear all layers. Both remain in GPU caches!
	m.setLayers(t, nil)
	m.applyTo(host)
	if !m.hasSprite(10, 1) || !m.hasSprite(20, 1) {
		t.Fatal("sprite/book lost residency while still in bounded LRU caches")
	}

	// Re-show using resident refs ONLY (no CPU pixels!).
	m.setLayers(t, []graphicsdriver.MotionLayer{spriteRef, bookRef})
	m.applyTo(host)
	if len(m.slots) != 2 || m.spritesCopied != copied || m.spritesBuilt != built {
		t.Fatalf("after cover/uncover: slots=%d copied=+%d built=+%d", len(m.slots), m.spritesCopied-copied, m.spritesBuilt-built)
	}

	// Tint mismatch on resident-only sprite/book must be refused atomically without losing layers.
	badTintSprite := spriteRef
	badTintSprite.Content.Color = color.NRGBA{R: 255, A: 255}
	if m.setPending([]graphicsdriver.MotionLayer{badTintSprite}, caCurrentMediaTime(), time.Now()) {
		t.Error("resident sprite ref with mismatched tint was accepted")
	}
	badTintBook := bookRef
	badTintBook.Content.Color = color.NRGBA{G: 255, A: 255}
	if m.setPending([]graphicsdriver.MotionLayer{badTintBook}, caCurrentMediaTime(), time.Now()) {
		t.Error("resident book ref with mismatched tint was accepted")
	}
	if len(m.pending) != 2 {
		t.Fatalf("failed resident ref calls mutated pending: len=%d, want 2", len(m.pending))
	}

	// Same-call upload + resident ref: layer 0 uploads (30, 1), layer 1 references (30, 1) with nil.
	sameCall0 := bookUpload
	sameCall0.ID = 10
	sameCall0.Content.SpriteID = 30
	sameCall1 := bookRef
	sameCall1.ID = 11
	sameCall1.Content.SpriteID = 30
	m.setLayers(t, []graphicsdriver.MotionLayer{sameCall0, sameCall1})
	if m.pending[0].book == 0 || m.pending[0].book != m.pending[1].book {
		t.Fatal("same-call resident ref did not share book uploaded by earlier layer")
	}

	// Test bookCache LRU eviction by count: fill past maxCachedMotionBooks and verify LRU is evicted.
	m.setLayers(t, nil)
	m.dropLayersLocked()
	if m.hasSprite(10, 1) || m.hasSprite(20, 1) || m.hasSprite(30, 1) {
		t.Fatal("hasSprite = true after setLayers(nil) + dropLayersLocked()")
	}
	if len(m.resident) != 0 {
		t.Fatalf("resident map not empty after drop: %d", len(m.resident))
	}

	for id := uint64(1); id <= maxCachedMotionBooks; id++ {
		l := bookUpload
		l.ID = id
		l.Content.SpriteID = 1000 + id
		l.Content.SpriteVersion = 1
		m.setLayers(t, []graphicsdriver.MotionLayer{l})
	}
	// Touch 1001 so 1002 becomes LRU.
	touch := bookRef
	touch.ID = 1
	touch.Content.SpriteID = 1001
	touch.Content.SpriteVersion = 1
	m.setLayers(t, []graphicsdriver.MotionLayer{touch})
	// Insert one more (1000 + maxCachedMotionBooks + 1) to evict 1002.
	extra := bookUpload
	extra.ID = 999
	extra.Content.SpriteID = 1000 + maxCachedMotionBooks + 1
	extra.Content.SpriteVersion = 1
	m.setLayers(t, []graphicsdriver.MotionLayer{extra})
	// Clear pending so only bookCache holds entries.
	m.setLayers(t, nil)
	if !m.hasSprite(1001, 1) {
		t.Error("recently used book 1001 was evicted")
	}
	if m.hasSprite(1002, 1) {
		t.Error("LRU book 1002 still reported resident after eviction")
	}
	evictedRef := bookRef
	evictedRef.Content.SpriteID = 1002
	if m.setPending([]graphicsdriver.MotionLayer{evictedRef}, caCurrentMediaTime(), time.Now()) {
		t.Error("evicted book 1002 accepted as resident ref")
	}
	if len(m.bookCache) != maxCachedMotionBooks {
		t.Errorf("bookCache len = %d, want %d", len(m.bookCache), maxCachedMotionBooks)
	}

	// Test bookCache byte-budget eviction: 1-frame 2046x4094 flipbook produces a 2048x4096
	// atlas = exact 32 MiB. Two fit in 64 MiB; a third must evict the first.
	m.dropLayersLocked()
	bigFrame := image.NewRGBA(image.Rect(0, 0, 2046, 4094))
	for id := uint64(2001); id <= 2003; id++ {
		big := graphicsdriver.MotionLayer{
			ID: id, Frame: image.Rect(0, 0, 32, 32), Scale: 1,
			Content: graphicsdriver.MotionContent{
				Kind: graphicsdriver.MotionFrames, SpriteID: id, SpriteVersion: 1,
				Frames: []*image.RGBA{bigFrame},
			},
		}
		m.setLayers(t, []graphicsdriver.MotionLayer{big})
	}
	m.setLayers(t, nil)
	if m.bookCacheBytes > maxCachedMotionBookBytes {
		t.Errorf("bookCacheBytes = %d, exceeds budget %d", m.bookCacheBytes, maxCachedMotionBookBytes)
	}
	if len(m.bookCache) != 2 {
		t.Errorf("bookCache len after byte-budget eviction = %d, want 2", len(m.bookCache))
	}
	if m.hasSprite(2001, 1) {
		t.Error("oldest 32 MiB book 2001 still resident after byte-budget eviction")
	}
	if !m.hasSprite(2002, 1) || !m.hasSprite(2003, 1) {
		t.Error("retained 32 MiB books 2002/2003 missing from cache")
	}
}

// referenceTintPixel computes the original integer-division premultiplied RGBA->BGRA tint formula.
func referenceTintPixel(sr, sg, sb, sa byte, col color.NRGBA) [4]byte {
	if sa == 0 || col.A == 0 {
		return [4]byte{0, 0, 0, 0}
	}
	cr, cg, cb, ca := uint32(col.R), uint32(col.G), uint32(col.B), uint32(col.A)
	return [4]byte{
		byte((uint32(sb)*cb*ca + 32512) / 65025),
		byte((uint32(sg)*cg*ca + 32512) / 65025),
		byte((uint32(sr)*cr*ca + 32512) / 65025),
		byte((uint32(sa)*ca + 127) / 255),
	}
}

// TestTintRGBAtoBGRABitExact checks that tintRGBAtoBGRA matches the reference division formula
// bit-for-bit across ca==0, untinted white, arbitrary tints, all 256 channel values, sa==0 with
// non-zero RGB, and non-tight strides.
func TestTintRGBAtoBGRABitExact(t *testing.T) {
	tints := []color.NRGBA{
		{R: 0, G: 0, B: 0, A: 0},
		{R: 255, G: 128, B: 64, A: 0},
		{R: 255, G: 255, B: 255, A: 255},
		{R: 0, G: 0, B: 0, A: 1},
		{R: 1, G: 2, B: 3, A: 4},
		{R: 255, G: 128, B: 64, A: 128},
		{R: 127, G: 255, B: 0, A: 254},
		{R: 37, G: 193, B: 89, A: 211},
	}

	// Build a 256x3 source with non-tight stride:
	//   row 0: all 256 values across R,G,B,A with sa == 0..255
	//   row 1: sa == 0 with non-zero R,G,B (tests sa==0 -> zero pixel semantics)
	//   row 2: sa == 255 with reversed channels
	const w, h = 256, 3
	const srcStride = w*4 + 12
	const dstStride = w*4 + 20
	src := make([]byte, (h-1)*srcStride+w*4)
	for x := range w {
		o0 := 0*srcStride + x*4
		src[o0+0], src[o0+1], src[o0+2], src[o0+3] = byte(x), byte(255-x), byte((x*73)&0xff), byte(x)

		o1 := 1*srcStride + x*4
		src[o1+0], src[o1+1], src[o1+2], src[o1+3] = byte(x^0xaa), byte(x^0x55), byte(255-x), 0

		o2 := 2*srcStride + x*4
		src[o2+0], src[o2+1], src[o2+2], src[o2+3] = byte(255-x), byte(x), byte((x*37)&0xff), 255
	}

	dst := make([]byte, (h-1)*dstStride+w*4)
	for _, col := range tints {
		// Pre-fill dst with sentinel bytes to verify every output pixel (and clear on ca==0) is written.
		for i := range dst {
			dst[i] = 0xa5
		}
		tintRGBAtoBGRA(dst, src, w, h, dstStride, srcStride, col)
		for y := range h {
			for x := range w {
				so := y*srcStride + x*4
				do := y*dstStride + x*4
				want := referenceTintPixel(src[so+0], src[so+1], src[so+2], src[so+3], col)
				got := [4]byte(dst[do : do+4])
				if got != want {
					t.Fatalf("tint=%+v pixel(%d,%d) src=%v: got %v, want %v",
						col, x, y, src[so:so+4], got, want)
				}
			}
		}
	}
}

// TestDirectFlipBookPackingParity checks that direct flip-book packing into an IOSurface matches
// newTintedSurface(PackMotionFrames(frames, grid), tint, space) byte-for-byte across borders,
// corners, trailing unused grid cells, SubImage inputs, 1x1 frames, and all tint fast paths.
func TestDirectFlipBookPackingParity(t *testing.T) {
	if err := loadIOSurface(); err != nil {
		t.Fatalf("loadIOSurface: %v", err)
	}

	readSurface := func(surface uintptr, aw, ah int) ([]byte, int) {
		t.Helper()
		if r, _, _ := purego.SyscallN(ioSurface.lock, surface, 1, 0); int32(r) != 0 {
			t.Fatalf("IOSurfaceLock = %d", int32(r))
		}
		defer purego.SyscallN(ioSurface.unlock, surface, 1, 0)
		base, _, _ := purego.SyscallN(ioSurface.baseAddress, surface)
		stride, _, _ := purego.SyscallN(ioSurface.bytesPerRow, surface)
		raw := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), (ah-1)*int(stride)+aw*4)
		out := make([]byte, aw*ah*4)
		for y := range ah {
			copy(out[y*aw*4:(y+1)*aw*4], raw[y*int(stride):y*int(stride)+aw*4])
		}
		return out, int(stride)
	}

	makeSubFrames := func(w, h, n int) []*image.RGBA {
		frames := make([]*image.RGBA, n)
		for i := range n {
			// Embed inside a larger image to exercise SubImage non-zero origin & padded Stride.
			parent := image.NewRGBA(image.Rect(0, 0, w+5, h+4))
			for j := range parent.Pix {
				parent.Pix[j] = 0xee
			}
			sub := parent.SubImage(image.Rect(2, 1, 2+w, 1+h)).(*image.RGBA)
			for y := range h {
				for x := range w {
					c := color.RGBA{
						R: byte((37*(i+1) + 19*x + 7*y) & 0xff),
						G: byte((53*(i+1) + 11*x + 29*y) & 0xff),
						B: byte((71*(i+1) + 23*x + 13*y) & 0xff),
						A: byte(0x40 + ((i*31 + x*17 + y*43) % 0xc0)),
					}
					// Exercise sa == 0 with non-zero RGB on an edge/corner pixel too.
					if (x == 0 && y == 0 && i%2 == 1) || (x == w-1 && y == h-1 && i == 0) {
						c = color.RGBA{R: 99, G: 88, B: 77, A: 0}
					}
					sub.SetRGBA(2+x, 1+y, c)
				}
			}
			frames[i] = sub
		}
		return frames
	}

	shapes := []struct {
		name    string
		w, h, n int
	}{
		{"1x1_single", 1, 1, 1},
		{"1x1_five_with_trailing_cell", 1, 1, 5},
		{"3x2_five_with_trailing_cell", 3, 2, 5},
		{"7x1_three", 7, 1, 3},
		{"1x5_four", 1, 5, 4},
	}
	tints := []color.NRGBA{
		{R: 255, G: 128, B: 64, A: 0},
		{R: 255, G: 255, B: 255, A: 255},
		{R: 255, G: 128, B: 64, A: 128},
		{R: 13, G: 217, B: 91, A: 200},
	}

	for _, sh := range shapes {
		frames := makeSubFrames(sh.w, sh.h, sh.n)
		grid, ok := graphicsdriver.MotionFramesGrid(sh.w, sh.h, sh.n)
		if !ok {
			t.Fatalf("%s: MotionFramesGrid failed", sh.name)
		}
		aw, ah := grid.Size()
		for _, tint := range tints {
			refAtlas := graphicsdriver.PackMotionFrames(frames, grid)
			refSurf := newTintedSurface(refAtlas, tint, ioSurface.kSRGB)
			if refSurf == 0 {
				t.Fatalf("%s tint=%+v: reference newTintedSurface returned 0", sh.name, tint)
			}
			gotSurf := newTintedFramesSurface(frames, grid, tint, ioSurface.kSRGB)
			if gotSurf == 0 {
				purego.SyscallN(ioSurface.cfRelease, refSurf)
				t.Fatalf("%s tint=%+v: newTintedFramesSurface returned 0", sh.name, tint)
			}
			refPix, _ := readSurface(refSurf, aw, ah)
			gotPix, _ := readSurface(gotSurf, aw, ah)
			purego.SyscallN(ioSurface.cfRelease, refSurf)
			purego.SyscallN(ioSurface.cfRelease, gotSurf)

			for y := range ah {
				for x := range aw {
					o := (y*aw + x) * 4
					if [4]byte(gotPix[o:o+4]) != [4]byte(refPix[o:o+4]) {
						t.Fatalf("%s tint=%+v pixel(%d,%d): got %v, want %v",
							sh.name, tint, x, y, gotPix[o:o+4], refPix[o:o+4])
					}
				}
			}

			// Also verify packTintedFramesBGRA zeroes trailing cells on a non-zeroed buffer.
			bufStride := aw*4 + 16
			dirty := make([]byte, (ah-1)*bufStride+aw*4)
			for i := range dirty {
				dirty[i] = 0xcd
			}
			packTintedFramesBGRA(dirty, bufStride, frames, grid, tint)
			for y := range ah {
				for x := range aw {
					o := y*bufStride + x*4
					ro := (y*aw + x) * 4
					if [4]byte(dirty[o:o+4]) != [4]byte(refPix[ro:ro+4]) {
						t.Fatalf("%s tint=%+v dirty-buf pixel(%d,%d): got %v, want %v",
							sh.name, tint, x, y, dirty[o:o+4], refPix[ro:ro+4])
					}
				}
			}
		}
	}
}

// TestMotionGeometryCaching verifies that applyLocked skips redundant ObjC geometry sends for
// unchanged layers/root bounds, applies incremental single-property changes accurately, and
// properly reapplies root frame after dropLayersLocked recreates m.root.
func TestMotionGeometryCaching(t *testing.T) {
	host := newTestHostLayer(t)
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	sel_frame := objc.RegisterName("frame")
	sel_cornerRadius := objc.RegisterName("cornerRadius")
	sel_contentsScale := objc.RegisterName("contentsScale")
	sel_anchorPoint := objc.RegisterName("anchorPoint")

	rect := graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{R: 0x80, G: 0x40, B: 0x20, A: 0xff}}
	layers := []graphicsdriver.MotionLayer{
		{
			ID: 1, Frame: image.Rect(10, 20, 90, 60), Clip: image.Rect(0, 0, 200, 200),
			ClipRadius: 6, Scale: 2, AnchorX: 40, AnchorY: 20, Content: rect,
			Tracks: []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionOpacity, Values: []float32{0.8}}},
		},
		{
			ID: 2, Frame: image.Rect(100, 40, 140, 80),
			Scale: 2, AnchorX: 20, AnchorY: 20, Content: rect,
		},
	}

	var m motionManager
	defer m.clearLocked()
	m.setLayers(t, layers)
	m.applyTo(host)

	// First apply sets root frame once and all 8 cached geometry properties on both slots.
	if m.rootFramesSet != 1 || m.geomPropsSet != 16 {
		t.Fatalf("first apply: rootFramesSet=%d geomPropsSet=%d, want 1 and 16", m.rootFramesSet, m.geomPropsSet)
	}

	// Changing only track value and content color must skip all root and slot geometry sends.
	updated := append([]graphicsdriver.MotionLayer(nil), layers...)
	updated[0].Tracks = []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionOpacity, Values: []float32{0.5}}}
	updated[1].Content.Color = color.NRGBA{R: 0x10, G: 0x90, B: 0xe0, A: 0xff}
	m.setLayers(t, updated)
	m.applyTo(host)
	if m.rootFramesSet != 1 || m.geomPropsSet != 16 {
		t.Fatalf("unchanged geometry apply: rootFramesSet=%d geomPropsSet=%d, want 1 and 16", m.rootFramesSet, m.geomPropsSet)
	}

	// Changing only ClipRadius on layer 0 must send only 1 geometry property.
	updated[0].ClipRadius = 12
	m.setLayers(t, updated)
	m.applyTo(host)
	if m.rootFramesSet != 1 || m.geomPropsSet != 17 {
		t.Fatalf("clipRadius-only change: rootFramesSet=%d geomPropsSet=%d, want 1 and 17", m.rootFramesSet, m.geomPropsSet)
	}
	if got := objc.Send[float64](m.slots[0].clipLayer, sel_cornerRadius); !closeTo(got, 6) {
		t.Errorf("clipLayer cornerRadius = %g, want 6", got)
	}

	// Translating layer 1 (no clip, same size/anchor) must send only 1 geometry property (position).
	updated[1].Frame = updated[1].Frame.Add(image.Pt(20, 10))
	m.setLayers(t, updated)
	m.applyTo(host)
	if m.rootFramesSet != 1 || m.geomPropsSet != 18 {
		t.Fatalf("position-only change: rootFramesSet=%d geomPropsSet=%d, want 1 and 18", m.rootFramesSet, m.geomPropsSet)
	}
	if got := objc.Send[cgPoint](m.slots[1].contentLayer, sel_position); !closeTo(got.X, 70) || !closeTo(got.Y, 35) {
		t.Errorf("layer 1 position = %+v, want (70, 35)", got)
	}

	// Reordering layers updates only zPosition on both slots (+2).
	reordered := []graphicsdriver.MotionLayer{updated[1], updated[0]}
	m.setLayers(t, reordered)
	m.applyTo(host)
	if m.rootFramesSet != 1 || m.geomPropsSet != 20 {
		t.Fatalf("reorder: rootFramesSet=%d geomPropsSet=%d, want 1 and 20", m.rootFramesSet, m.geomPropsSet)
	}
	if got := objc.Send[float64](m.slots[0].clipLayer, sel_zPosition); got != 0 {
		t.Errorf("reordered slot 0 zPosition = %g, want 0", got)
	}
	if got := objc.Send[float64](m.slots[1].clipLayer, sel_zPosition); got != 1 {
		t.Errorf("reordered slot 1 zPosition = %g, want 1", got)
	}

	// Verify cached anchorPoint and contentsScale reflect actual ObjC layer state.
	if got := objc.Send[cgPoint](m.slots[0].contentLayer, sel_anchorPoint); !closeTo(got.X, 0.5) || !closeTo(got.Y, 0.5) {
		t.Errorf("slot 0 anchorPoint = %+v, want (0.5, 0.5)", got)
	}
	if got := objc.Send[float64](m.slots[0].contentLayer, sel_contentsScale); !closeTo(got, 2) {
		t.Errorf("slot 0 contentsScale = %g, want 2", got)
	}

	// Changing hostLayer bounds must update root.frame (+1).
	newBounds := cgRect{Size: cocoa.CGSize{Width: 500, Height: 300}}
	host.Send(sel_setFrame, newBounds)
	objc.ID(class_CATransaction).Send(sel_begin)
	objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
	m.applyLocked(host, 1000, 600, 0)
	objc.ID(class_CATransaction).Send(sel_commit)
	if m.rootFramesSet != 2 {
		t.Fatalf("after host resize: rootFramesSet=%d, want 2", m.rootFramesSet)
	}
	if got := objc.Send[cgRect](m.root, sel_frame); got != newBounds {
		t.Errorf("m.root frame after resize = %+v, want %+v", got, newBounds)
	}

	// Dropping layers (tearing down m.root) and re-applying with the same host bounds must
	// still set m.root's frame on the recreated root layer!
	m.dropLayersLocked()
	objc.ID(class_CATransaction).Send(sel_begin)
	objc.ID(class_CATransaction).Send(sel_setDisableActions, true)
	m.applyLocked(host, 1000, 600, 0)
	objc.ID(class_CATransaction).Send(sel_commit)
	if m.rootFramesSet != 3 {
		t.Fatalf("after drop+reapply: rootFramesSet=%d, want 3", m.rootFramesSet)
	}
	if got := objc.Send[cgRect](m.root, sel_frame); got != newBounds {
		t.Errorf("recreated m.root frame = %+v, want %+v", got, newBounds)
	}
}
