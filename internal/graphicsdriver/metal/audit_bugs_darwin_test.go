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

//go:build darwin && !ios

package metal

import (
	"image"
	"image/color"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"

	gcolor "github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

var sel_isOpaque = objc.RegisterName("isOpaque")

func layerIsOpaque(layer objc.ID) bool {
	return objc.Send[bool](layer, sel_isOpaque)
}

func newTestUnderlaySwapChainSurface(t *testing.T, g *Graphics, runner func(func())) *Surface {
	t.Helper()
	c, err := newSwapChain(g.device, gcolor.ColorSpaceSRGB)
	if err != nil {
		t.Skipf("IOSurface swap chain unavailable: %v", err)
	}
	s := &Surface{graphics: g, opaqueFlag: true, appliedOpaque: true}
	s.view.runOnMainThread = runner
	s.view.device = g.device
	s.view.pixelFormat = mtl.PixelFormatBGRA8UNorm
	s.view.chain = c
	c.setOpaqueInitial(true)
	g.surfacesMu.Lock()
	g.surfaces = append(g.surfaces, s)
	g.surfacesMu.Unlock()
	t.Cleanup(s.Dispose)
	return s
}

func newTestUnderlayMetalLayerSurface(t *testing.T, g *Graphics, runner func(func())) *Surface {
	t.Helper()
	saved := useSwapChain
	useSwapChain = false
	defer func() { useSwapChain = saved }()

	s := &Surface{graphics: g, opaqueFlag: true, appliedOpaque: true}
	s.view.runOnMainThread = runner
	if err := s.view.initialize(g.device, gcolor.ColorSpaceSRGB); err != nil {
		t.Skipf("CAMetalLayer unavailable: %v", err)
	}
	s.view.ml.SetOpaque(true)
	g.surfacesMu.Lock()
	g.surfaces = append(g.surfaces, s)
	g.surfacesMu.Unlock()
	t.Cleanup(s.Dispose)
	return s
}

func newTestSolidTexture(t *testing.T, g *Graphics, w, h int, fill [4]byte) mtl.Texture {
	t.Helper()
	tex := g.device.NewTextureWithDescriptor(mtl.TextureDescriptor{
		TextureType: mtl.TextureType2D,
		PixelFormat: mtl.PixelFormatRGBA8UNorm,
		Width:       w,
		Height:      h,
		StorageMode: textureStorageMode(g.device),
		Usage:       mtl.TextureUsageRenderTarget | mtl.TextureUsageShaderRead,
	})
	if tex == (mtl.Texture{}) {
		t.Fatalf("NewTextureWithDescriptor(%dx%d) failed", w, h)
	}
	pix := make([]byte, 4*w*h)
	for i := 0; i < len(pix); i += 4 {
		copy(pix[i:i+4], fill[:])
	}
	img := &Image{graphics: g, width: w, height: h, format: graphicsdriver.PixelFormatRGBA8, texture: tex}
	if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, w, h)}}); err != nil {
		tex.Release()
		t.Fatal(err)
	}
	return tex
}

// TestB1ScreenImageDisposePreservesUnderlaySync verifies go_metal-B1:
// disposing an old screen image (on resize) or hiding the window calls resetKeptAndDamage(),
// which must NOT wipe pending SyncNextPresent hooks or SetOpaque sync flags, whereas
// Surface.Dispose() must still clear them.
func TestB1ScreenImageDisposePreservesUnderlaySync(t *testing.T) {
	t.Run("SwapChainResizeAndHide", func(t *testing.T) {
		g := newTestGraphics(t)
		var runnerCalls int
		runner := func(fn func()) {
			runnerCalls++
			fn()
		}
		s := newTestUnderlaySwapChainSurface(t, g, runner)

		// Frame 1: present 16x16.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr16, err := s.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		if s.texture() == (mtl.Texture{}) {
			t.Fatal("frame 1 texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}

		// Resize frame: producer sets SetOpaque(false) + SyncNextPresent before the queued
		// oldScreen.Dispose() + NewScreenImage(32, 32) run on the render thread.
		var hookCalls int
		var opaqueInHook bool
		s.SetOpaque(false)
		if !s.SyncNextPresent(func() {
			hookCalls++
			opaqueInHook = layerIsOpaque(s.view.chain.layer)
		}) {
			t.Fatal("SyncNextPresent = false, want true")
		}

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr16.Dispose() // triggers resetKeptAndDamage()
		scr32, err := s.NewScreenImage(32, 32)
		if err != nil {
			t.Fatal(err)
		}
		defer scr32.Dispose()
		if s.texture() == (mtl.Texture{}) {
			t.Fatal("resize frame texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}

		if hookCalls != 1 {
			t.Fatalf("resize hookCalls = %d, want 1", hookCalls)
		}
		if opaqueInHook {
			t.Fatalf("layer isOpaque inside resize hook = true, want false")
		}
		if layerIsOpaque(s.view.chain.layer) {
			t.Fatalf("layer isOpaque after resize present = true, want false")
		}
		if runnerCalls == 0 {
			t.Fatal("expected runOnMainThread to be invoked for resize underlay sync")
		}

		// Window hide calls resetKeptAndDamage() too; pending hook/opacity must survive until present.
		var hideHookCalls int
		s.SetOpaque(true)
		if !s.SyncNextPresent(func() { hideHookCalls++ }) {
			t.Fatal("SyncNextPresent before hide = false, want true")
		}
		s.SetWindowState(false, false, true)
		s.SetWindowState(false, false, false)

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if hideHookCalls != 1 {
			t.Fatalf("hideHookCalls after present = %d, want 1", hideHookCalls)
		}
		if !layerIsOpaque(s.view.chain.layer) {
			t.Fatalf("layer isOpaque after unhide present = false, want true")
		}

		// Surface.Dispose() MUST clear pending hooks so they never run afterwards.
		var disposedHookCalls int
		if !s.SyncNextPresent(func() { disposedHookCalls++ }) {
			t.Fatal("SyncNextPresent before Dispose = false, want true")
		}
		s.Dispose()
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if disposedHookCalls != 0 {
			t.Fatalf("disposedHookCalls = %d, want 0", disposedHookCalls)
		}
	})

	t.Run("MetalLayerResize", func(t *testing.T) {
		g := newTestGraphics(t)
		s := newTestUnderlayMetalLayerSurface(t, g, func(fn func()) { fn() })

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr16, err := s.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		if s.texture() == (mtl.Texture{}) {
			t.Fatal("frame 1 CAMetalLayer texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}

		var hookCalls int
		s.SetOpaque(false)
		if !s.SyncNextPresent(func() { hookCalls++ }) {
			t.Fatal("SyncNextPresent on CAMetalLayer = false, want true")
		}

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr16.Dispose()
		scr32, err := s.NewScreenImage(32, 32)
		if err != nil {
			t.Fatal(err)
		}
		defer scr32.Dispose()
		if s.texture() == (mtl.Texture{}) {
			t.Fatal("resize CAMetalLayer texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}

		if hookCalls != 1 {
			t.Fatalf("CAMetalLayer resize hookCalls = %d, want 1", hookCalls)
		}
		if layerIsOpaque(objc.ID(s.view.ml.Layer())) {
			t.Fatalf("CAMetalLayer isOpaque after resize = true, want false")
		}
	})
}

// TestB2UnderlayNoDrawPresentReentrantHooksAndOpaqueSync verifies all go_metal-B2 defects:
//  1. No-draw present frames (g.cb == 0 && !hasPending) drain SyncNextPresent hooks and apply SetOpaque.
//  2. Re-entrant SyncNextPresent/SetOpaque queued inside a hook are NOT consumed in the same frame.
//  3. Skipped surfaces apply pending SetOpaque on the main thread before clearing syncPresent.
//  4. Live-resizing withTransaction CAMetalLayer applies opacity inside runOnMainThread (never off-thread),
//     and the non-transaction CAMetalLayer fallback applies & flushes opacity properly.
func TestB2UnderlayNoDrawPresentReentrantHooksAndOpaqueSync(t *testing.T) {
	t.Run("NoDrawPresentSwapChain", func(t *testing.T) {
		g := newTestGraphics(t)
		var onMain int
		s := newTestUnderlaySwapChainSurface(t, g, func(fn func()) {
			onMain++
			fn()
		})

		// Frame 1: present a real frame so swapChain is onScreen with opaque=true.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr, err := s.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		defer scr.Dispose()
		if s.texture() == (mtl.Texture{}) {
			t.Fatal("frame 1 texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if !layerIsOpaque(s.view.chain.layer) {
			t.Fatal("initial layer isOpaque = false, want true")
		}

		// Frame 2: NO draw (g.cb == 0 && !hasPending), SetOpaque(false) + SyncNextPresent.
		var hookCalls int
		var opaqueDuringHook bool
		s.SetOpaque(false)
		if !s.SyncNextPresent(func() {
			hookCalls++
			opaqueDuringHook = layerIsOpaque(s.view.chain.layer)
		}) {
			t.Fatal("SyncNextPresent = false, want true")
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if hookCalls != 1 {
			t.Fatalf("no-draw present hookCalls = %d, want 1", hookCalls)
		}
		if opaqueDuringHook {
			t.Fatal("layer isOpaque during no-draw hook = true, want false")
		}
		if layerIsOpaque(s.view.chain.layer) {
			t.Fatal("layer isOpaque after no-draw present = true, want false")
		}

		// Frame 3: NO draw, SetOpaque(true) alone (no hook).
		mainBefore := onMain
		s.SetOpaque(true)
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if onMain <= mainBefore {
			t.Fatal("expected runOnMainThread call for SetOpaque-only no-draw present")
		}
		if !layerIsOpaque(s.view.chain.layer) {
			t.Fatal("layer isOpaque after SetOpaque(true) no-draw present = false, want true")
		}
	})

	t.Run("NoDrawPresentMetalLayer", func(t *testing.T) {
		g := newTestGraphics(t)
		s := newTestUnderlayMetalLayerSurface(t, g, func(fn func()) { fn() })

		var hookCalls int
		var opaqueInHook bool
		s.SetOpaque(false)
		if !s.SyncNextPresent(func() {
			hookCalls++
			opaqueInHook = layerIsOpaque(objc.ID(s.view.ml.Layer()))
		}) {
			t.Fatal("SyncNextPresent = false, want true")
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if hookCalls != 1 {
			t.Fatalf("CAMetalLayer no-draw hookCalls = %d, want 1", hookCalls)
		}
		if opaqueInHook || layerIsOpaque(objc.ID(s.view.ml.Layer())) {
			t.Fatal("CAMetalLayer isOpaque after no-draw SetOpaque(false) = true, want false")
		}
	})

	t.Run("ReentrantHookNotConsumedInSameFrame", func(t *testing.T) {
		cases := []struct {
			name       string
			useChain   bool
			fullscreen bool
			drawFrame1 bool
		}{
			{"SwapChainPresent", true, false, true},
			{"SwapChainSkipped", true, false, false},
			{"MetalLayerWithTransaction", false, false, true},
			{"MetalLayerNonTransaction", false, true, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				g := newTestGraphics(t)
				var s *Surface
				var layerID objc.ID
				if tc.useChain {
					s = newTestUnderlaySwapChainSurface(t, g, func(fn func()) { fn() })
					layerID = s.view.chain.layer
				} else {
					s = newTestUnderlayMetalLayerSurface(t, g, func(fn func()) { fn() })
					layerID = objc.ID(s.view.ml.Layer())
				}

				if tc.fullscreen {
					// Register hooks while windowed (or directly on syncHooks for non-tx fallback),
					// then switch to fullscreen before presenting.
					s.SetWindowState(false, true, false)
					if err := g.Begin(); err != nil {
						t.Fatal(err)
					}
					if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
						t.Fatal(err)
					}
				}

				var order []string
				queueHook := func(fn func()) {
					if tc.fullscreen {
						// In fullscreen SupportsUnderlay is false on CAMetalLayer; inject directly to
						// exercise the non-transaction fallback drain path.
						s.mu.Lock()
						s.syncHooks = append(s.syncHooks, fn)
						s.syncPresent = true
						s.mu.Unlock()
						return
					}
					if !s.SyncNextPresent(fn) {
						t.Fatal("SyncNextPresent = false, want true")
					}
				}

				queueHook(func() {
					order = append(order, "frame1")
					s.SetOpaque(false)
					queueHook(func() {
						order = append(order, "frame2")
					})
				})

				// Frame 1.
				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				var scr graphicsdriver.Image
				if tc.drawFrame1 {
					var err error
					scr, err = s.NewScreenImage(16, 16)
					if err != nil {
						t.Fatal(err)
					}
					defer scr.Dispose()
					if s.texture() == (mtl.Texture{}) {
						t.Fatal("frame 1 texture() returned zero")
					}
				}
				if err := g.End(graphicsdriver.FlushModePresent); err != nil {
					t.Fatal(err)
				}

				if !slices.Equal(order, []string{"frame1"}) {
					t.Fatalf("after frame 1: order = %v, want [frame1] (re-entrant hook ran in same frame!)", order)
				}
				if !layerIsOpaque(layerID) {
					t.Fatal("after frame 1: layer isOpaque = false, want true (re-entrant SetOpaque leaked into frame 1!)")
				}

				// Frame 2: consumes re-entrant hook and SetOpaque(false).
				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				if err := g.End(graphicsdriver.FlushModePresent); err != nil {
					t.Fatal(err)
				}

				if !slices.Equal(order, []string{"frame1", "frame2"}) {
					t.Fatalf("after frame 2: order = %v, want [frame1 frame2]", order)
				}
				if layerIsOpaque(layerID) {
					t.Fatal("after frame 2: layer isOpaque = true, want false")
				}
			})
		}
	})

	t.Run("WithTransactionLiveResizingAppliesOpaqueOnMainThread", func(t *testing.T) {
		g := newTestGraphics(t)
		var mainCalls int
		var opaqueBeforeMain, opaqueAfterMain bool
		var s *Surface
		runner := func(fn func()) {
			mainCalls++
			if s != nil {
				opaqueBeforeMain = layerIsOpaque(objc.ID(s.view.ml.Layer()))
			}
			fn()
			if s != nil {
				opaqueAfterMain = layerIsOpaque(objc.ID(s.view.ml.Layer()))
			}
		}
		s = newTestUnderlayMetalLayerSurface(t, g, runner)

		// Put surface in liveResizing mode, mark opaqueFlag changed even if syncPresent was false
		// (verifying the liveResizing withTransaction branch applies opacity inside runOnMainThread).
		s.SetWindowState(true, false, false)
		s.mu.Lock()
		s.opaqueFlag = false
		s.syncPresent = false
		s.mu.Unlock()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr, err := s.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		defer scr.Dispose()
		if s.texture() == (mtl.Texture{}) {
			t.Fatal("texture() returned zero")
		}
		mainCalls = 0
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}

		if mainCalls != 1 {
			t.Fatalf("runOnMainThread calls during liveResizing present = %d, want 1", mainCalls)
		}
		if !opaqueBeforeMain {
			t.Fatal("ml.SetOpaque ran on render thread BEFORE runOnMainThread instead of inside main-thread transaction")
		}
		if opaqueAfterMain {
			t.Fatal("ml.SetOpaque did not apply inside main-thread transaction")
		}
	})

	t.Run("NonTransactionMetalLayerNoRunnerAppliesOpaque", func(t *testing.T) {
		g := newTestGraphics(t)
		s := newTestUnderlayMetalLayerSurface(t, g, nil)
		s.SetWindowState(false, true, false)

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr, err := s.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		defer scr.Dispose()
		s.SetOpaque(false)
		if s.texture() == (mtl.Texture{}) {
			t.Fatal("texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if layerIsOpaque(objc.ID(s.view.ml.Layer())) {
			t.Fatal("non-transaction CAMetalLayer isOpaque = true, want false")
		}
	})

	t.Run("MultiSurfacePresentedAndSkipped", func(t *testing.T) {
		g := newTestGraphics(t)
		runner := func(fn func()) { fn() }
		s1 := newTestUnderlaySwapChainSurface(t, g, runner)
		s2 := newTestUnderlaySwapChainSurface(t, g, runner)

		var s1Order, s2Order []string
		if !s1.SyncNextPresent(func() {
			s1Order = append(s1Order, "s1-f1")
			s1.SyncNextPresent(func() {
				s1Order = append(s1Order, "s1-f2")
			})
		}) {
			t.Fatal("s1 SyncNextPresent = false")
		}
		s2.SetOpaque(false)
		if !s2.SyncNextPresent(func() {
			s2Order = append(s2Order, "s2-f1")
		}) {
			t.Fatal("s2 SyncNextPresent = false")
		}

		// Frame 1: s1 acquires and presents, s2 skips drawing.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr1, err := s1.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		defer scr1.Dispose()
		if s1.texture() == (mtl.Texture{}) {
			t.Fatal("s1 texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(s1Order, []string{"s1-f1"}) {
			t.Fatalf("after frame 1: s1Order = %v, want [s1-f1]", s1Order)
		}
		if !slices.Equal(s2Order, []string{"s2-f1"}) {
			t.Fatalf("after frame 1: s2Order = %v, want [s2-f1]", s2Order)
		}
		if layerIsOpaque(s2.view.chain.layer) {
			t.Fatal("after frame 1: skipped surface s2 isOpaque = true, want false")
		}

		// Frame 2 (no draws): s1's re-entrant hook runs now.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s1Order, []string{"s1-f1", "s1-f2"}) {
			t.Fatalf("after frame 2: s1Order = %v, want [s1-f1 s1-f2]", s1Order)
		}
	})
}

// TestB3SupportsUnderlayLifecycleAndRace verifies go_metal-B3:
//  1. Windowed CAMetalLayer reports SupportsUnderlay() == true BEFORE frame 1.
//  2. SwapChain and CAMetalLayer report SupportsUnderlay() == false after Dispose().
//  3. Concurrent SupportsUnderlay() calls with updatePresentationState() and Dispose() are race-free.
func TestB3SupportsUnderlayLifecycleAndRace(t *testing.T) {
	t.Run("MetalLayerBeforeFrame1AndDispose", func(t *testing.T) {
		g := newTestGraphics(t)
		s := newTestUnderlayMetalLayerSurface(t, g, func(fn func()) { fn() })

		// Before frame 1 (no g.Begin() yet): must already report true!
		if !s.SupportsUnderlay() {
			t.Fatal("CAMetalLayer SupportsUnderlay() before frame 1 = false, want true")
		}
		if !s.view.ml.PresentsWithTransaction() {
			t.Fatal("CAMetalLayer PresentsWithTransaction() before frame 1 = false, want true")
		}
		if !s.SyncNextPresent(func() {}) {
			t.Fatal("CAMetalLayer SyncNextPresent() before frame 1 = false, want true")
		}

		// Switch to fullscreen -> Begin() updates presentation state -> SupportsUnderlay() becomes false.
		s.SetWindowState(false, true, false)
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		if s.SupportsUnderlay() {
			t.Fatal("CAMetalLayer SupportsUnderlay() in fullscreen = true, want false")
		}

		// Switch back to windowed -> Begin() re-enables presentsWithTransaction.
		s.SetWindowState(false, false, false)
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		if !s.SupportsUnderlay() {
			t.Fatal("CAMetalLayer SupportsUnderlay() back in windowed = false, want true")
		}

		// Dispose -> SupportsUnderlay() becomes false.
		s.Dispose()
		if s.SupportsUnderlay() {
			t.Fatal("CAMetalLayer SupportsUnderlay() after Dispose = true, want false")
		}
		if s.SyncNextPresent(func() {}) {
			t.Fatal("CAMetalLayer SyncNextPresent() after Dispose = true, want false")
		}
	})

	t.Run("SwapChainAfterDispose", func(t *testing.T) {
		g := newTestGraphics(t)
		s := newTestUnderlaySwapChainSurface(t, g, func(fn func()) { fn() })
		if !s.SupportsUnderlay() {
			t.Fatal("swapChain SupportsUnderlay() before Dispose = false, want true")
		}
		s.Dispose()
		if s.SupportsUnderlay() {
			t.Fatal("swapChain SupportsUnderlay() after Dispose = true, want false")
		}
		if s.SyncNextPresent(func() {}) {
			t.Fatal("swapChain SyncNextPresent() after Dispose = true, want false")
		}
	})

	t.Run("MetalLayerConcurrentWithUpdateAndDispose", func(t *testing.T) {
		g := newTestGraphics(t)
		s := newTestUnderlayMetalLayerSurface(t, g, func(fn func()) { fn() })

		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					_ = s.SupportsUnderlay()
					_ = s.SyncNextPresent(func() {})
				}
			}()
		}

		for i := range 6 {
			s.SetWindowState(false, i%2 == 0, false)
			if err := g.Begin(); err != nil {
				t.Fatal(err)
			}
			if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
				t.Fatal(err)
			}
		}
		s.Dispose()
		time.Sleep(2 * time.Millisecond)
		close(stop)
		wg.Wait()

		if s.SupportsUnderlay() {
			t.Fatal("SupportsUnderlay() after concurrent Dispose = true, want false")
		}
	})
}

// TestB4PinnedOSThreadAndPoolLifecycle verifies go_metal-B4:
// Begin/End/Trim/Close, swapChain.drop/release/setMotion(MotionNow), and view.dropDrawables
// safely pin the OS thread and manage local NSAutoreleasePools even when invoked from unlocked
// goroutines.
func TestB4PinnedOSThreadAndPoolLifecycle(t *testing.T) {
	t.Run("BeginEndTrimCloseOnUnlockedGoroutines", func(t *testing.T) {
		runOnUnlocked := func(fn func() error) error {
			errCh := make(chan error, 1)
			go func() {
				// Deliberately unlocked goroutine with scheduler yields.
				errCh <- fn()
			}()
			return <-errCh
		}

		// Case 1: Normal Begin/End/Trim/Close on unlocked goroutines (Close with pool.ID == 0).
		if err := runOnUnlocked(func() error {
			drv, err := NewGraphics(gcolor.ColorSpaceSRGB)
			if err != nil {
				return nil
			}
			g := drv.(*Graphics)
			if err := g.Initialize(); err != nil {
				return err
			}
			img, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				return err
			}
			pix := make([]byte, 4*8*8)
			for range 4 {
				if err := g.Begin(); err != nil {
					return err
				}
				if g.pool.ID == 0 || !g.poolLocked {
					t.Errorf("inside Begin(): pool.ID=%v poolLocked=%v, want non-zero and true", g.pool.ID, g.poolLocked)
				}
				runtime.Gosched()
				if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
					return err
				}
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					return err
				}
				if g.pool.ID != 0 || g.poolLocked {
					t.Errorf("after End(): pool.ID=%v poolLocked=%v, want 0 and false", g.pool.ID, g.poolLocked)
				}
				runtime.Gosched()
			}
			if err := g.Trim(); err != nil {
				return err
			}
			img.Dispose()
			if err := g.Close(); err != nil {
				return err
			}
			// Idempotent second Close.
			return g.Close()
		}); err != nil {
			t.Fatal(err)
		}

		// Case 2: Close called while g.pool is still active (Begin without End on unlocked goroutine).
		if err := runOnUnlocked(func() error {
			drv, err := NewGraphics(gcolor.ColorSpaceSRGB)
			if err != nil {
				return nil
			}
			g := drv.(*Graphics)
			if err := g.Initialize(); err != nil {
				return err
			}
			if err := g.Begin(); err != nil {
				return err
			}
			runtime.Gosched()
			if err := g.Close(); err != nil {
				return err
			}
			if g.pool.ID != 0 || g.poolLocked {
				t.Errorf("after Close() with open pool: pool.ID=%v poolLocked=%v, want 0 and false", g.pool.ID, g.poolLocked)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("DropReleaseSetMotionNowOnUnlockedGoroutines", func(t *testing.T) {
		g := newTestGraphics(t)
		sChain := newTestUnderlaySwapChainSurface(t, g, func(fn func()) { fn() })
		sML := newTestUnderlayMetalLayerSurface(t, g, func(fn func()) { fn() })

		// Present one frame on both surfaces so swapChain is onScreen and CAMetalLayer has a drawable.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scrC, err := sChain.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		defer scrC.Dispose()
		scrM, err := sML.NewScreenImage(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		defer scrM.Dispose()
		if sChain.texture() == (mtl.Texture{}) || sML.texture() == (mtl.Texture{}) {
			t.Fatal("texture() returned zero")
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}

		// Run MotionNow, swapChain.drop (via SetWindowState), view.dropDrawables (via SetWindowState),
		// and release on separate unlocked goroutines.
		var wg sync.WaitGroup
		var okMotion atomic.Bool
		wg.Add(1)
		go func() {
			defer wg.Done()
			layers := []graphicsdriver.MotionLayer{{
				ID:      1,
				Frame:   image.Rect(0, 0, 8, 8),
				Scale:   1,
				Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{R: 255, A: 255}},
			}}
			okMotion.Store(sChain.SetMotionLayers(layers, graphicsdriver.MotionNow))
		}()
		wg.Wait()
		if !okMotion.Load() {
			t.Fatal("SetMotionLayers(..., MotionNow) on unlocked goroutine = false, want true")
		}

		wg.Add(2)
		go func() {
			defer wg.Done()
			sChain.SetWindowState(false, false, true)
		}()
		go func() {
			defer wg.Done()
			sML.SetWindowState(false, false, true)
		}()
		wg.Wait()

		// Release on unlocked goroutines.
		wg.Add(2)
		go func() {
			defer wg.Done()
			sChain.Dispose()
		}()
		go func() {
			defer wg.Done()
			sML.Dispose()
		}()
		wg.Wait()
	})
}

// TestB5MotionApplyTracksScaleXToScaleNotClobbered verifies go_metal-B5:
// transitioning a MotionLayer from MotionScaleX/Y to constant MotionScale must not let the
// removed MotionScaleX/Y reset overwrite CALayer.transform back to 1.0.
func TestB5MotionApplyTracksScaleXToScaleNotClobbered(t *testing.T) {
	host := newTestHostLayer(t)
	var m motionManager
	defer m.clearLocked()

	scalePathX := nsMotionKeyPaths[graphicsdriver.MotionScaleX]
	scalePathY := nsMotionKeyPaths[graphicsdriver.MotionScaleY]
	layerScale := func(layer objc.ID) (sx, sy float64) {
		vx := layer.Send(sel_valueForKeyPath, scalePathX)
		vy := layer.Send(sel_valueForKeyPath, scalePathY)
		return objc.Send[float64](vx, sel_doubleValue), objc.Send[float64](vy, sel_doubleValue)
	}
	checkScale := func(step string, wantX, wantY float64) {
		t.Helper()
		if len(m.slots) != 1 {
			t.Fatalf("%s: slots = %d, want 1", step, len(m.slots))
		}
		gotX, gotY := layerScale(m.slots[0].contentLayer)
		if math.Abs(gotX-wantX) > 1e-4 || math.Abs(gotY-wantY) > 1e-4 {
			t.Fatalf("%s: transform.scale = (%.4f, %.4f), want (%.4f, %.4f)", step, gotX, gotY, wantX, wantY)
		}
	}

	baseLayer := func(tracks ...graphicsdriver.MotionTrack) []graphicsdriver.MotionLayer {
		return []graphicsdriver.MotionLayer{{
			ID:      42,
			Frame:   image.Rect(0, 0, 40, 40),
			Scale:   2,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{R: 255, A: 255}},
			Tracks:  tracks,
		}}
	}

	// Step 1: Constant MotionScaleX=2.0, MotionScaleY=3.0.
	m.setLayers(t, baseLayer(
		graphicsdriver.MotionTrack{Property: graphicsdriver.MotionScaleX, Values: []float32{2.0}},
		graphicsdriver.MotionTrack{Property: graphicsdriver.MotionScaleY, Values: []float32{3.0}},
	))
	m.applyTo(host)
	checkScale("initial ScaleX/Y", 2.0, 3.0)

	// Step 2: Transition to constant MotionScale=0.5 (MotionScale precedes ScaleX/Y in enum order).
	m.setLayers(t, baseLayer(
		graphicsdriver.MotionTrack{Property: graphicsdriver.MotionScale, Values: []float32{0.5}},
	))
	m.applyTo(host)
	checkScale("ScaleX/Y -> constant Scale", 0.5, 0.5)

	// Step 3: Re-apply same constant MotionScale=0.5 (cached steady-state check).
	m.setLayers(t, baseLayer(
		graphicsdriver.MotionTrack{Property: graphicsdriver.MotionScale, Values: []float32{0.5}},
	))
	m.applyTo(host)
	checkScale("repeat constant Scale", 0.5, 0.5)

	// Step 4: Transition from MotionScale=0.5 to MotionScaleX=1.5 only (Y must reset to 1.0).
	m.setLayers(t, baseLayer(
		graphicsdriver.MotionTrack{Property: graphicsdriver.MotionScaleX, Values: []float32{1.5}},
	))
	m.applyTo(host)
	checkScale("Scale -> ScaleX only", 1.5, 1.0)

	// Step 5: Transition from animated MotionScaleX to constant MotionScale=0.25.
	m.setLayers(t, baseLayer(
		graphicsdriver.MotionTrack{
			Property: graphicsdriver.MotionScaleX,
			Values:   []float32{1.0, 2.0},
			Duration: time.Second,
			Repeat:   math.Inf(1),
		},
	))
	m.applyTo(host)
	if m.slots[0].contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionScaleX]) == 0 {
		t.Fatal("animated MotionScaleX animation was not attached")
	}
	m.setLayers(t, baseLayer(
		graphicsdriver.MotionTrack{Property: graphicsdriver.MotionScale, Values: []float32{0.25}},
	))
	m.applyTo(host)
	if m.slots[0].contentLayer.Send(sel_animationForKey, nsMotionAnimKeys[graphicsdriver.MotionScaleX]) != 0 {
		t.Fatal("removed MotionScaleX animation still attached after transition to MotionScale")
	}
	checkScale("animated ScaleX -> constant Scale", 0.25, 0.25)
}

// TestB6AsyncEndFrameSetDamageRace verifies go_metal-B6 across both async FlushModeEndFrame
// windows:
//  1. Window 1 (post-Begin): Frame N+1 calls SetDamage([fullScreen]) after Frame N's Begin()
//     and before Frame N's startFrom()/End(FlushModeEndFrame).
//  2. Window 2 (pre-Begin): Frame N+1 calls Kept() + SetDamage([fullScreen]) before Frame N's
//     Begin() starts.
//  3. Steady-state: when no newer SetDamage arrives, FlushModeEndFrame still retires damage.
//  4. Concurrent SetDamage/Kept vs Begin/startFrom/End(FlushModeEndFrame) is race-free under -race.
func TestB6AsyncEndFrameSetDamageRace(t *testing.T) {
	const w, h = 16, 16
	red := [4]byte{255, 0, 0, 255}
	zero := [4]byte{0, 0, 0, 0}
	smallRect := []image.Rectangle{image.Rect(0, 0, 4, 4)}
	fullRect := []image.Rectangle{image.Rect(0, 0, w, h)}

	readPixel := func(t *testing.T, g *Graphics, tex mtl.Texture, x, y int) [4]byte {
		t.Helper()
		img := &Image{graphics: g, width: w, height: h, format: graphicsdriver.PixelFormatRGBA8, texture: tex}
		px := make([]byte, 4)
		if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: px, Region: image.Rect(x, y, x+1, y+1)}}); err != nil {
			t.Fatal(err)
		}
		return [4]byte(px)
	}

	t.Run("Window1_PostBegin", func(t *testing.T) {
		g := newTestGraphics(t)
		s := &Surface{graphics: g}
		g.surfacesMu.Lock()
		g.surfaces = append(g.surfaces, s)
		g.surfacesMu.Unlock()
		defer func() {
			s.mu.Lock()
			s.forgetLastLocked()
			s.mu.Unlock()
			g.surfacesMu.Lock()
			g.surfaces = slices.DeleteFunc(g.surfaces, func(x *Surface) bool { return x == s })
			g.surfacesMu.Unlock()
		}()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		texA := newTestSolidTexture(t, g, w, h, red)
		defer texA.Release()
		texB := newTestSolidTexture(t, g, w, h, zero)
		defer texB.Release()
		s.presented(texA)
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		// Frame N on producer: Kept + partial damage.
		if !s.Kept() {
			t.Fatal("Frame N Kept() = false, want true")
		}
		s.SetDamage(smallRect)

		// Frame N starts on render thread.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}

		// Frame N+1 runs on producer while Frame N is active: Kept + full-screen damage.
		if !s.Kept() {
			t.Fatal("Frame N+1 Kept() = false, want true")
		}
		s.SetDamage(fullRect)

		// Frame N's startFrom MUST use Frame N's smallRect snapshot and copy texA into texB.
		if !s.startFrom(texB, false) {
			t.Fatal("Frame N startFrom = false, want true")
		}
		if got := readPixel(t, g, texB, 10, 10); got != red {
			t.Fatalf("Window1: texB(10,10) = %v, want %v (startFrom falsely observed Frame N+1 full damage)", got, red)
		}

		// Frame N ends asynchronously without presenting: MUST NOT wipe Frame N+1's fullRect!
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		gotDamaged := s.damaged
		gotDamage := slices.Clone(s.damage)
		s.mu.Unlock()
		if !gotDamaged || !slices.Equal(gotDamage, fullRect) {
			t.Fatalf("Window1: after async EndFrame, damaged=%v damage=%v, want true %v", gotDamaged, gotDamage, fullRect)
		}
	})

	t.Run("Window2_PreBegin", func(t *testing.T) {
		g := newTestGraphics(t)
		s := &Surface{graphics: g}
		g.surfacesMu.Lock()
		g.surfaces = append(g.surfaces, s)
		g.surfacesMu.Unlock()
		defer func() {
			s.mu.Lock()
			s.forgetLastLocked()
			s.mu.Unlock()
			g.surfacesMu.Lock()
			g.surfaces = slices.DeleteFunc(g.surfaces, func(x *Surface) bool { return x == s })
			g.surfacesMu.Unlock()
		}()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		texA := newTestSolidTexture(t, g, w, h, red)
		defer texA.Release()
		texB := newTestSolidTexture(t, g, w, h, zero)
		defer texB.Release()
		texC := newTestSolidTexture(t, g, w, h, zero)
		defer texC.Release()
		s.presented(texA)
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		// Frame N on producer: Kept + partial damage.
		if !s.Kept() {
			t.Fatal("Frame N Kept() = false, want true")
		}
		s.SetDamage(smallRect)

		// Frame N+1 starts on producer BEFORE Frame N's Begin() runs on render thread!
		if !s.Kept() {
			t.Fatal("Frame N+1 Kept() = false, want true")
		}
		s.SetDamage(fullRect)

		// Frame N runs on render thread: batchMultiKept forces conservative copy and preserves fullRect.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if !s.startFrom(texB, false) {
			t.Fatal("Frame N startFrom = false, want true")
		}
		if got := readPixel(t, g, texB, 10, 10); got != red {
			t.Fatalf("Window2: texB(10,10) = %v, want %v (startFrom skipped copy under overlapping Kept)", got, red)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		gotDamaged := s.damaged
		gotDamage := slices.Clone(s.damage)
		s.mu.Unlock()
		if !gotDamaged || !slices.Equal(gotDamage, fullRect) {
			t.Fatalf("Window2: after Frame N EndFrame, damaged=%v damage=%v, want true %v", gotDamaged, gotDamage, fullRect)
		}

		// Frame N+1 now runs on render thread with single pendingKeptCalls and fullRect intact:
		// startFrom skips copying texA into texC!
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if !s.startFrom(texC, false) {
			t.Fatal("Frame N+1 startFrom = false, want true")
		}
		if got := readPixel(t, g, texC, 10, 10); got != zero {
			t.Fatalf("Window2: Frame N+1 texC(10,10) = %v, want untouched %v (fullRect cover optimization lost)", got, zero)
		}
		s.presented(texC)
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("StaleDamageRetiredWhenNoNewerSetDamage", func(t *testing.T) {
		g := newTestGraphics(t)
		s := &Surface{graphics: g}
		g.surfacesMu.Lock()
		g.surfaces = append(g.surfaces, s)
		g.surfacesMu.Unlock()
		defer func() {
			g.surfacesMu.Lock()
			g.surfaces = slices.DeleteFunc(g.surfaces, func(x *Surface) bool { return x == s })
			g.surfacesMu.Unlock()
		}()

		s.SetDamage(smallRect)
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		damaged, n := s.damaged, len(s.damage)
		s.mu.Unlock()
		if damaged || n != 0 {
			t.Fatalf("after quiet FlushModeEndFrame: damaged=%v len=%d, want false 0", damaged, n)
		}
	})

	t.Run("TwoFrameNoSetDamage_Major1", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			beginFirstN bool // true = Window1 (Frame N Begin before Frame N+1 Kept), false = Window2
		}{
			{name: "Window1_PostBegin", beginFirstN: true},
			{name: "Window2_PreBegin", beginFirstN: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := newTestGraphics(t)
				s := &Surface{graphics: g}
				g.surfacesMu.Lock()
				g.surfaces = append(g.surfaces, s)
				g.surfacesMu.Unlock()
				defer func() {
					s.mu.Lock()
					s.forgetLastLocked()
					s.mu.Unlock()
					g.surfacesMu.Lock()
					g.surfaces = slices.DeleteFunc(g.surfaces, func(x *Surface) bool { return x == s })
					g.surfacesMu.Unlock()
				}()

				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				texA := newTestSolidTexture(t, g, w, h, red)
				defer texA.Release()
				texB := newTestSolidTexture(t, g, w, h, zero)
				defer texB.Release()
				texC := newTestSolidTexture(t, g, w, h, zero)
				defer texC.Release()
				s.presented(texA)
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatal(err)
				}

				// Frame N: Kept() + full-screen damage + async FlushModeEndFrame.
				if !s.Kept() {
					t.Fatal("Frame N Kept() = false, want true")
				}
				s.SetDamage(fullRect)

				if tc.beginFirstN {
					if err := g.Begin(); err != nil {
						t.Fatal(err)
					}
				}

				// Frame N+1: Kept() WITHOUT SetDamage (must NOT inherit Frame N's stale fullRect).
				if !s.Kept() {
					t.Fatal("Frame N+1 Kept() = false, want true")
				}

				if !tc.beginFirstN {
					if err := g.Begin(); err != nil {
						t.Fatal(err)
					}
				}

				if !s.startFrom(texB, false) {
					t.Fatal("Frame N startFrom = false, want true")
				}
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatal(err)
				}

				// Frame N+1 executes and presents: MUST copy texA into texC (not skip via stale
				// fullRect) and MUST NOT pollute lastDamage with Frame N's damage.
				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				if !s.startFrom(texC, false) {
					t.Fatal("Frame N+1 startFrom = false, want true")
				}
				if got := readPixel(t, g, texC, 10, 10); got != red {
					t.Fatalf("%s: Frame N+1 texC(10,10) = %v, want %v (leaked stale fullRect skipped s.last copy)", tc.name, got, red)
				}
				s.presented(texC)
				s.mu.Lock()
				ld := slices.Clone(s.lastDamage)
				s.mu.Unlock()
				if ld != nil {
					t.Fatalf("%s: Frame N+1 lastDamage = %v, want nil", tc.name, ld)
				}
				if err := g.End(graphicsdriver.FlushModePresent); err != nil {
					t.Fatal(err)
				}
			})
		}
	})

	t.Run("ThreeFrameOffscreenAsyncEndFrame_Major2", func(t *testing.T) {
		g := newTestGraphics(t)
		s := &Surface{graphics: g}
		g.surfacesMu.Lock()
		g.surfaces = append(g.surfaces, s)
		g.surfacesMu.Unlock()
		defer func() {
			s.mu.Lock()
			s.forgetLastLocked()
			s.mu.Unlock()
			g.surfacesMu.Lock()
			g.surfaces = slices.DeleteFunc(g.surfaces, func(x *Surface) bool { return x == s })
			g.surfacesMu.Unlock()
		}()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		texA := newTestSolidTexture(t, g, w, h, red)
		defer texA.Release()
		texB := newTestSolidTexture(t, g, w, h, zero)
		defer texB.Release()
		texC := newTestSolidTexture(t, g, w, h, zero)
		defer texC.Release()
		s.presented(texA)
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		// Producer queues:
		//   Frame 1: offscreen-only async FlushModeEndFrame (does NOT call s.Kept()).
		//   Frame 2: Kept() + smallRect + async FlushModeEndFrame.
		//   Frame 3: Kept() + fullRect + FlushModePresent.
		// All producer calls happen before Frame 1's Begin() executes on the render thread.
		if !s.Kept() {
			t.Fatal("Frame 2 Kept() = false, want true")
		}
		s.SetDamage(smallRect)
		if !s.Kept() {
			t.Fatal("Frame 3 Kept() = false, want true")
		}
		s.SetDamage(fullRect)

		// Render thread executes Frame 1 (offscreen-only: never calls startFrom on s).
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		pkAfterF1 := s.pendingKeptCalls
		dmgAfterF1 := slices.Clone(s.damage)
		s.mu.Unlock()
		if pkAfterF1 != 2 {
			t.Fatalf("after offscreen Frame 1: pendingKeptCalls = %d, want 2 (offscreen frame stole kept count)", pkAfterF1)
		}
		if !slices.Equal(dmgAfterF1, fullRect) {
			t.Fatalf("after offscreen Frame 1: damage = %v, want %v", dmgAfterF1, fullRect)
		}

		// Render thread executes Frame 2 (partial draw with mid-frame FlushModeIntermediate):
		// pendingKeptCalls == 2 forces batchMultiKept == true so startFrom MUST copy texA into texB.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if !s.startFrom(texB, false) {
			t.Fatal("Frame 2 startFrom = false, want true")
		}
		if got := readPixel(t, g, texB, 10, 10); got != red {
			t.Fatalf("Frame 2 texB(10,10) = %v, want %v (offscreen Frame 1 stole pendingKeptCalls and caused Frame 2 to skip copy)", got, red)
		}
		// Intermediate flush inside Frame 2 must preserve frameUsedKept until EndFrame.
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		pkAfterF2 := s.pendingKeptCalls
		dmgAfterF2 := slices.Clone(s.damage)
		s.mu.Unlock()
		if pkAfterF2 != 1 {
			t.Fatalf("after Frame 2: pendingKeptCalls = %d, want 1", pkAfterF2)
		}
		if !slices.Equal(dmgAfterF2, fullRect) {
			t.Fatalf("after Frame 2: damage = %v, want %v", dmgAfterF2, fullRect)
		}

		// Render thread executes Frame 3: pendingKeptCalls == 1 and fullRect intact -> skips copy.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if !s.startFrom(texC, false) {
			t.Fatal("Frame 3 startFrom = false, want true")
		}
		if got := readPixel(t, g, texC, 10, 10); got != zero {
			t.Fatalf("Frame 3 texC(10,10) = %v, want untouched %v", got, zero)
		}
		s.presented(texC)
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ConcurrentSetDamageAndEndFrame", func(t *testing.T) {
		g := newTestGraphics(t)
		s := &Surface{graphics: g}
		g.surfacesMu.Lock()
		g.surfaces = append(g.surfaces, s)
		g.surfacesMu.Unlock()
		defer func() {
			s.mu.Lock()
			s.forgetLastLocked()
			s.mu.Unlock()
			g.surfacesMu.Lock()
			g.surfaces = slices.DeleteFunc(g.surfaces, func(x *Surface) bool { return x == s })
			g.surfacesMu.Unlock()
		}()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		texA := newTestSolidTexture(t, g, w, h, red)
		defer texA.Release()
		texB := newTestSolidTexture(t, g, w, h, zero)
		defer texB.Release()
		s.presented(texA)
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				s.Kept()
				if i%2 == 0 {
					s.SetDamage(smallRect)
				} else {
					s.SetDamage(fullRect)
				}
			}
		}()

		for range 30 {
			if err := g.Begin(); err != nil {
				t.Fatal(err)
			}
			_ = s.startFrom(texB, false)
			if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
				t.Fatal(err)
			}
		}
		close(stop)
		wg.Wait()
	})
}

func TestB4RunInCATransactionCommitsOnHookPanic(t *testing.T) {
	// Verify defer-guarded CATransaction.commit keeps the thread-local transaction stack
	// balanced when a SyncNextPresent user hook panics.
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			runInCATransaction(func() bool {
				panic("user hook panic")
			})
		}()
		if !panicked {
			t.Error("expected panic from runInCATransaction hook")
		}

		// Subsequent transaction on the same OS thread must succeed cleanly.
		ran := false
		runInCATransaction(func() bool {
			ran = true
			return true
		})
		if !ran {
			t.Error("follow-up runInCATransaction did not execute")
		}
	}()
	<-done
}
