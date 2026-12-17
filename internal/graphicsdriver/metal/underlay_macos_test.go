//go:build darwin

package metal

import (
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

func TestSwapChainHookCanCallSetOpaqueWithoutDeadlock(t *testing.T) {
	dev, err := mtl.CreateSystemDefaultDevice()
	if err != nil {
		t.Skip("no Metal device")
	}

	c, err := newSwapChain(dev, color.ColorSpaceSRGB)
	if err != nil {
		t.Fatal(err)
	}
	defer c.release()

	cq := dev.NewCommandQueue()
	defer cq.Release()

	tex, _ := c.acquire(16, 16)
	if tex == (mtl.Texture{}) {
		t.Fatal("acquire returned zero texture")
	}
	cb := cq.CommandBuffer()
	cb.Commit()

	var order []string
	c.presentWithHooks(cb, func(fn func()) { fn() }, []func(){
		func() {
			order = append(order, "hook-1")
			// Must NOT deadlock on c.mu!
			c.setOpaque(false)
		},
		func() {
			order = append(order, "hook-2")
			c.setOpaque(true)
		},
	})
	if !slices.Equal(order, []string{"hook-1", "hook-2"}) {
		t.Fatalf("hooks ran %v, want [hook-1 hook-2]", order)
	}
}
