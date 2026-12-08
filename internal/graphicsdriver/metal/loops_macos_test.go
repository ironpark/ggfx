//go:build darwin && !ios

package metal

import (
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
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
