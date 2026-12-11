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
	"testing"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
	"github.com/ironpark/ggfx/internal/shader"
)

// newTestChainedSurface makes a surface drawing into a swap chain of its own, with no window.
func newTestChainedSurface(t *testing.T, g *Graphics) *Surface {
	t.Helper()
	s := &Surface{graphics: g}
	s.view.device = g.device
	s.view.pixelFormat = mtl.PixelFormatBGRA8UNorm
	s.view.chain = newTestSwapChain(t, g)
	g.surfacesMu.Lock()
	g.surfaces = append(g.surfaces, s)
	g.surfacesMu.Unlock()
	t.Cleanup(s.Dispose)
	return s
}

// TestFrameCommitsIndependentOfDestinationSwitches draws a frame that switches between an offscreen
// image and the screen many times, as a UI compositing layers does, and checks that it makes a
// bounded number of command buffers: one committed before the screen's buffer is taken and one at
// the end, not one per switch. The command queue is capped at maxCommandBuffersInFlight, and making
// a command buffer past the cap blocks until the GPU completes one.
func TestFrameCommitsIndependentOfDestinationSwitches(t *testing.T) {
	g := newTestGraphics(t)
	s := newTestChainedSurface(t, g)

	prog, err := shader.CompileUser([]byte(`
fn fragment(v: Vertex) -> vec4f { return vec4f(1.0, 0.0, 0.0, 1.0); }
`))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Dispose()

	const w, h = 16, 16
	off, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer off.Dispose()

	const switches = 2 * maxCommandBuffersInFlight
	for frame := range 3 {
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr, err := s.NewScreenImage(w, h)
		if err != nil {
			t.Fatal(err)
		}
		vs, is := fullQuadVertices(w, h)
		if err := g.SetVertices(vs, is); err != nil {
			t.Fatal(err)
		}
		u := makeInternalUniforms(prog, w, h)
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		region := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}
		for i := range switches {
			dst := off
			if i%2 == 1 {
				dst = scr
			}
			if err := g.DrawTriangles(dst, srcs, sh, region, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{}); err != nil {
				t.Fatal(err)
			}
		}
		if n := frameCommandBuffers(g); n > 2 {
			t.Errorf("frame %d: %d destination switches made %d command buffers, want at most 2 (one before the screen is taken, one at the end)", frame, switches, n)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		scr.Dispose()
	}
}

// TestDisplayLinkFollowsScreen checks that a view's display link follows the display showing its
// window: the CoreVideo binding accepts the main display's ID, the display is set from the window at
// once and again when the window posts NSWindowDidChangeScreenNotification (through the purego
// block the notification center calls), notifications of other windows are ignored, and neither a
// removed observer nor a released view's display link is touched again.
func TestDisplayLinkFollowsScreen(t *testing.T) {
	var v view
	if err := v.initCADisplayLink(); err != nil {
		t.Fatal(err)
	}
	if v.pacer == nil {
		t.Skip("no display link (no active display)")
	}
	defer v.releaseDisplayLink()

	cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	var cgMainDisplayID func() uint32
	purego.RegisterLibFunc(&cgMainDisplayID, cg, "CGMainDisplayID")
	mainDisplay := cgMainDisplayID()
	if !v.pacer.locked(func() {
		if ret := cvDisplayLinkSetCurrentCGDisplay(v.displayLink, mainDisplay); ret != kCVReturnSuccess {
			t.Errorf("CVDisplayLinkSetCurrentCGDisplay(main display) = %d, want success", ret)
		}
	}) {
		t.Fatal("locked on a live pacer did not run")
	}

	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()
	// Stand-ins for windows: AppKit makes real ones on the main thread only. Only the notification
	// object's identity matters to the observer; displayOfWindow, which asks a window its screen, is
	// replaced.
	nsObject := objc.ID(objc.GetClass("NSObject"))
	window := nsObject.Send(objc.RegisterName("new"))
	defer window.Send(sel_release)
	other := nsObject.Send(objc.RegisterName("new"))
	defer other.Send(sel_release)

	var asked []objc.ID
	saved := displayOfWindow
	displayOfWindow = func(w objc.ID) (uint32, bool) {
		asked = append(asked, w)
		return mainDisplay, true
	}
	defer func() { displayOfWindow = saved }()

	loadScreenFollow()
	center := objc.ID(class_NSNotificationCenter).Send(sel_defaultCenter)
	post := func(obj objc.ID) {
		center.Send(objc.RegisterName("postNotificationName:object:"), nsWindowDidChangeScreenNotificationName, obj)
	}

	// A nil queue runs the block on the posting thread, synchronously.
	v.followScreen(window, 0)
	if len(asked) != 1 || asked[0] != window {
		t.Fatalf("after followScreen: display asked of %v, want once of the window", asked)
	}
	post(window)
	if len(asked) != 2 || asked[1] != window {
		t.Fatalf("after the window changed screens: display asked of %v, want twice of the window", asked)
	}
	post(other)
	if len(asked) != 2 {
		t.Fatalf("another window's screen change was followed: display asked of %v", asked)
	}

	v.stopFollowingScreen()
	post(window)
	if len(asked) != 2 {
		t.Fatalf("a removed observer still followed the window: display asked of %v", asked)
	}

	v.releaseDisplayLink()
	v.screenChanged(window)
	if len(asked) != 2 {
		t.Fatalf("a released view's display link was pointed at a display: display asked of %v", asked)
	}
	if v.pacer.locked(func() {}) {
		t.Error("locked on a released pacer reported it ran")
	}
}
