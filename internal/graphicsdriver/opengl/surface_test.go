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

//go:build !playstation5

package opengl

import (
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
)

type surfaceTestGLContext struct {
	recordingGLContext

	flushCalls      int
	blitCalls       int
	nextTexture     uint32
	nextFramebuffer uint32
	nextSync        uintptr
	procAddrFn      func(string) uintptr
	procAddrSet     int
	currentCtx      string
	events          []string
}

func (c *surfaceTestGLContext) Flush() {
	c.flushCalls++
	c.events = append(c.events, c.currentCtx+":Flush")
}

func (c *surfaceTestGLContext) FenceSync(condition uint32, flags uint32) uintptr {
	c.nextSync++
	c.events = append(c.events, c.currentCtx+":FenceSync")
	return c.nextSync
}

func (c *surfaceTestGLContext) WaitSync(sync uintptr, flags uint32, timeout uint64) {
	c.events = append(c.events, c.currentCtx+":WaitSync")
}

func (c *surfaceTestGLContext) DeleteSync(sync uintptr) {
	c.events = append(c.events, c.currentCtx+":DeleteSync")
}

func (c *surfaceTestGLContext) GetInteger(pname uint32) int {
	switch pname {
	case gl.MAX_TEXTURE_SIZE:
		return 4096
	case gl.MAJOR_VERSION:
		return 3
	case gl.MINOR_VERSION:
		return 3
	default:
		return 0
	}
}

func (c *surfaceTestGLContext) CreateTexture() uint32 {
	c.nextTexture++
	return c.nextTexture
}

func (c *surfaceTestGLContext) TexParameteri(uint32, uint32, int32) {}
func (c *surfaceTestGLContext) PixelStorei(uint32, int32)           {}
func (c *surfaceTestGLContext) TexImage2D(uint32, int32, int32, int32, int32, uint32, uint32, []byte) {
}

func (c *surfaceTestGLContext) CreateFramebuffer() uint32 {
	c.nextFramebuffer++
	return c.nextFramebuffer
}

func (c *surfaceTestGLContext) BindFramebuffer(uint32, uint32)                             {}
func (c *surfaceTestGLContext) FramebufferTexture2D(uint32, uint32, uint32, uint32, int32) {}
func (c *surfaceTestGLContext) BlitFramebuffer(int32, int32, int32, int32, int32, int32, int32, int32, uint32, uint32) {
	c.blitCalls++
	c.events = append(c.events, c.currentCtx+":BlitFramebuffer")
}

func (c *surfaceTestGLContext) SetProcAddressFunc(fn func(string) uintptr) {
	c.procAddrFn = fn
	c.procAddrSet++
}

type fakeDrawingContext struct {
	makeCurrentCalls int
	onMakeCurrent    func()
}

func (c *fakeDrawingContext) MakeContextCurrent() error {
	c.makeCurrentCalls++
	if c.onMakeCurrent != nil {
		c.onMakeCurrent()
	}
	return nil
}

type fakeDrawingContextWithProcAddr struct {
	fakeDrawingContext
	procAddrCalls int
}

func (c *fakeDrawingContextWithProcAddr) GetProcAddress(name string) uintptr {
	c.procAddrCalls++
	if name == "glFlush" {
		return 0x1234
	}
	return 0
}

type fakePresenter struct {
	makeCurrentCalls int
	swapIntervals    []int
	swapBuffersCalls int
	onMakeCurrent    func()
	onSwapBuffers    func()
}

func (p *fakePresenter) MakeContextCurrent() error {
	p.makeCurrentCalls++
	if p.onMakeCurrent != nil {
		p.onMakeCurrent()
	}
	return nil
}

func (p *fakePresenter) SwapInterval(interval int) error {
	p.swapIntervals = append(p.swapIntervals, interval)
	return nil
}

func (p *fakePresenter) SwapBuffers() error {
	p.swapBuffersCalls++
	if p.onSwapBuffers != nil {
		p.onSwapBuffers()
	}
	return nil
}

func TestSurfaceWindowStateHiddenSkipsPresent(t *testing.T) {
	rec := &surfaceTestGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	drawCtx := &fakeDrawingContext{}
	g.SetDrawingContext(drawCtx)
	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	p1 := &fakePresenter{}
	p2 := &fakePresenter{}
	s1 := &Surface{graphics: g, presenter: p1}
	s2 := &Surface{graphics: g, presenter: p2}
	g.surfaces = []*Surface{s1, s2}

	if _, err := s1.NewScreenImage(64, 64); err != nil {
		t.Fatalf("s1.NewScreenImage: %v", err)
	}
	if _, err := s2.NewScreenImage(64, 64); err != nil {
		t.Fatalf("s2.NewScreenImage: %v", err)
	}

	// Verify Surface implements graphicsdriver.WindowStateSurface.
	var ws graphicsdriver.WindowStateSurface = s2
	ws.SetWindowState(false, false, true)

	s1.drawn = true
	s2.drawn = true
	drawCtxBefore := drawCtx.makeCurrentCalls

	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End(FlushModePresent): %v", err)
	}

	if p1.makeCurrentCalls != 1 || p1.swapBuffersCalls != 1 {
		t.Fatalf("visible surface p1: MakeContextCurrent=%d SwapBuffers=%d, want 1, 1", p1.makeCurrentCalls, p1.swapBuffersCalls)
	}
	if len(p1.swapIntervals) != 1 || p1.swapIntervals[0] != 1 {
		t.Fatalf("visible surface p1 SwapIntervals = %v, want [1]", p1.swapIntervals)
	}
	if p2.makeCurrentCalls != 0 || p2.swapBuffersCalls != 0 || len(p2.swapIntervals) != 0 {
		t.Fatalf("hidden surface p2: MakeContextCurrent=%d SwapBuffers=%d SwapIntervals=%v, want 0, 0, []", p2.makeCurrentCalls, p2.swapBuffersCalls, p2.swapIntervals)
	}
	if s2.drawn {
		t.Fatalf("hidden surface s2.drawn = true after present, want false")
	}
	if rec.blitCalls != 1 {
		t.Fatalf("BlitFramebuffer calls = %d, want 1", rec.blitCalls)
	}
	if drawCtx.makeCurrentCalls != drawCtxBefore+1 {
		t.Fatalf("drawing context restored %d times, want 1", drawCtx.makeCurrentCalls-drawCtxBefore)
	}

	// Unhide s2 and verify it presents on the next frame.
	ws.SetWindowState(false, false, false)
	s2.drawn = true
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("second End(FlushModePresent): %v", err)
	}
	if p2.makeCurrentCalls != 1 || p2.swapBuffersCalls != 1 {
		t.Fatalf("unhidden surface p2: MakeContextCurrent=%d SwapBuffers=%d, want 1, 1", p2.makeCurrentCalls, p2.swapBuffersCalls)
	}
	if rec.blitCalls != 2 {
		t.Fatalf("BlitFramebuffer calls after unhide = %d, want 2", rec.blitCalls)
	}
}

func TestEndBeforeInitializeSkipsFlush(t *testing.T) {
	rec := &surfaceTestGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	g.SetDrawingContext(&fakeDrawingContext{})

	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End before Initialize: %v", err)
	}
	if rec.flushCalls != 0 {
		t.Fatalf("Flush called %d times before Initialize, want 0", rec.flushCalls)
	}

	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End after Initialize: %v", err)
	}
	if rec.flushCalls != 1 {
		t.Fatalf("Flush called %d times after Initialize, want 1", rec.flushCalls)
	}
}

func TestSetDrawingContextInjectsProcAddressFunc(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		name := "direct"
		if wrapped {
			name = "debug_wrapped"
		}
		t.Run(name, func(t *testing.T) {
			rec := &surfaceTestGLContext{}
			g := &Graphics{colorSpace: color.ColorSpaceSRGB}
			if wrapped {
				g.context.ctx = &gl.DebugContext{Context: rec}
			} else {
				g.context.ctx = rec
			}

			provider := &fakeDrawingContextWithProcAddr{}
			g.SetDrawingContext(provider)
			if rec.procAddrFn == nil {
				t.Fatalf("expected procAddrFn to be injected, got nil")
			}
			if got := rec.procAddrFn("glFlush"); got != 0x1234 {
				t.Fatalf("procAddrFn(glFlush) = %#x, want 0x1234", got)
			}
			if provider.procAddrCalls != 1 {
				t.Fatalf("provider.GetProcAddress calls = %d, want 1", provider.procAddrCalls)
			}

			// Passing a context without GetProcAddress clears the injected resolver.
			g.SetDrawingContext(&fakeDrawingContext{})
			if rec.procAddrFn != nil {
				t.Fatalf("expected procAddrFn to be cleared, got non-nil")
			}
		})
	}
}

func TestPresentSynchronizesAcrossContexts(t *testing.T) {
	rec := &surfaceTestGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	drawCtx := &fakeDrawingContext{
		onMakeCurrent: func() { rec.currentCtx = "draw" },
	}
	g.SetDrawingContext(drawCtx)
	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	p1 := &fakePresenter{
		onMakeCurrent: func() { rec.currentCtx = "p1" },
		onSwapBuffers: func() { rec.events = append(rec.events, "p1:SwapBuffers") },
	}
	s1 := &Surface{graphics: g, presenter: p1}
	g.surfaces = []*Surface{s1}
	if _, err := s1.NewScreenImage(64, 64); err != nil {
		t.Fatalf("s1.NewScreenImage: %v", err)
	}

	// Nothing drawn: End(FlushModePresent) must only flush and not create sync objects.
	rec.events = nil
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End(no draw): %v", err)
	}
	if !slices.Equal(rec.events, []string{"draw:Flush"}) {
		t.Fatalf("no-draw present events = %v, want [draw:Flush]", rec.events)
	}

	// Drawn surface: synchronize draw -> presenter BlitFramebuffer, and presenter BlitFramebuffer -> draw.
	rec.events = nil
	s1.drawn = true
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End(drawn): %v", err)
	}
	want := []string{
		"draw:Flush",
		"draw:FenceSync",
		"draw:Flush",
		"p1:WaitSync",
		"p1:BlitFramebuffer",
		"p1:FenceSync",
		"p1:Flush",
		"p1:SwapBuffers",
		"draw:WaitSync",
		"draw:DeleteSync",
		"draw:DeleteSync",
	}
	if !slices.Equal(rec.events, want) {
		t.Fatalf("present sync events:\n got: %v\nwant: %v", rec.events, want)
	}
}
