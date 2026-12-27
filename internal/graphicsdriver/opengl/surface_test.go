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
	"image"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
)

type surfaceTestGLContext struct {
	recordingGLContext

	flushCalls      int
	blitCalls       int
	readPixelsCalls int
	nextTexture     uint32
	nextFramebuffer uint32
	createFBOZero   bool
	nextSync        uintptr
	procAddrFn      func(string) uintptr
	procAddrSet     int
	currentCtx      string
	events          []string
	fboAttachments  []uint32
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
	if c.createFBOZero {
		return 0
	}
	c.nextFramebuffer++
	return c.nextFramebuffer
}

func (c *surfaceTestGLContext) BindFramebuffer(target, fb uint32) {
	c.events = append(c.events, c.currentCtx+":BindFramebuffer")
}
func (c *surfaceTestGLContext) FramebufferTexture2D(target, attachment, textarget, texture uint32, level int32) {
	c.fboAttachments = append(c.fboAttachments, texture)
	c.events = append(c.events, c.currentCtx+":FramebufferTexture2D")
}
func (c *surfaceTestGLContext) BlitFramebuffer(int32, int32, int32, int32, int32, int32, int32, int32, uint32, uint32) {
	c.blitCalls++
	c.events = append(c.events, c.currentCtx+":BlitFramebuffer")
}
func (c *surfaceTestGLContext) ReadPixels([]byte, int32, int32, int32, int32, uint32, uint32) {
	c.readPixelsCalls++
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
		"draw:FenceSync",
		"draw:Flush",
		"p1:WaitSync",
		"p1:BindFramebuffer",
		"p1:FramebufferTexture2D",
		"p1:BlitFramebuffer",
		"p1:FramebufferTexture2D",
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
	// Verify go_opengl-B9: copyScreen attaches the screen texture, blits, and detaches (texture 0).
	if len(rec.fboAttachments) < 2 || rec.fboAttachments[len(rec.fboAttachments)-1] != 0 {
		t.Fatalf("copyScreen FBO attachments = %v, want trailing 0 detach", rec.fboAttachments)
	}
}

// TestPresentSkipsDisposedReplacedAndFailedDraws verifies go_opengl-B5.
func TestPresentSkipsDisposedReplacedAndFailedDraws(t *testing.T) {
	rec := &surfaceTestGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	g.SetDrawingContext(&fakeDrawingContext{})
	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	p1 := &fakePresenter{}
	p2 := &fakePresenter{}
	s1 := &Surface{graphics: g, presenter: p1}
	s2 := &Surface{graphics: g, presenter: p2}
	g.surfaces = []*Surface{s1, s2}

	scr1, err := s1.NewScreenImage(64, 64)
	if err != nil {
		t.Fatalf("s1.NewScreenImage: %v", err)
	}
	scr2, err := s2.NewScreenImage(64, 64)
	if err != nil {
		t.Fatalf("s2.NewScreenImage: %v", err)
	}

	// 1. Disposing a drawn screen image clears s1.drawn and s1.screen.
	s1.drawn = true
	scr1.Dispose()
	if s1.screen != nil || s1.drawn {
		t.Fatalf("after Dispose: s1.screen=%v s1.drawn=%v, want nil, false", s1.screen, s1.drawn)
	}

	// 2. Even if s1.drawn is somehow true while s1.screen == nil, present() skips s1 and still
	// gives s2 SwapInterval(1) (first actually presented surface).
	s1.drawn = true
	s2.drawn = true
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End(FlushModePresent): %v", err)
	}
	if p1.makeCurrentCalls != 0 || p1.swapBuffersCalls != 0 {
		t.Fatalf("disposed s1 presented: makeCurrent=%d swap=%d, want 0, 0", p1.makeCurrentCalls, p1.swapBuffersCalls)
	}
	if len(p2.swapIntervals) != 1 || p2.swapIntervals[0] != 1 {
		t.Fatalf("s2 SwapIntervals = %v, want [1]", p2.swapIntervals)
	}

	// 3. Replacing a surface's screen image clears s2.drawn.
	s2.drawn = true
	scr2, err = s2.NewScreenImage(128, 128)
	if err != nil {
		t.Fatalf("s2.NewScreenImage resize: %v", err)
	}
	if s2.drawn {
		t.Fatal("s2.drawn = true after NewScreenImage, want false")
	}

	// 4. DrawTriangles does not set drawn when len(dstRegions)==0, setViewport fails, or link fails.
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)
	okShader := makeLinkedShader(g, 1, [graphics.ShaderSrcImageCount]int32{-1, -1, -1, -1})
	okShader.desc = &graphicsdriver.ShaderDescriptor{}
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image

	// 4a. setViewport failure (CreateFramebuffer returns 0).
	rec.createFBOZero = true
	if err := g.DrawTriangles(scr2, noSrcs, okShader, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: 6}}, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err == nil {
		t.Fatal("expected DrawTriangles error when CreateFramebuffer returns 0")
	}
	if s2.drawn {
		t.Fatal("s2.drawn = true after failed setViewport, want false")
	}
	rec.createFBOZero = false

	// 4b. useProgram / shader link failure.
	rec.linkStatusFail = true
	badShader := &Shader{graphics: g, p: 2, vertex: &vertexShader{shader: 1}, fs: 2, desc: &graphicsdriver.ShaderDescriptor{}}
	if err := g.DrawTriangles(scr2, noSrcs, badShader, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: 6}}, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err == nil {
		t.Fatal("expected DrawTriangles error when shader link fails")
	}
	if s2.drawn {
		t.Fatal("s2.drawn = true after failed useProgram, want false")
	}
	rec.linkStatusFail = false

	// 4c. Empty dstRegions does not mark surface drawn.
	if err := g.DrawTriangles(scr2, noSrcs, okShader, nil, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatalf("DrawTriangles empty dstRegions: %v", err)
	}
	if s2.drawn {
		t.Fatal("s2.drawn = true after empty dstRegions draw, want false")
	}

	// 4d. Non-empty successful DrawTriangles marks surface drawn.
	if err := g.DrawTriangles(scr2, noSrcs, okShader, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: 6}}, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatalf("DrawTriangles valid: %v", err)
	}
	if !s2.drawn {
		t.Fatal("s2.drawn = false after valid non-empty DrawTriangles, want true")
	}

	// 5. copyScreen returns early if CreateFramebuffer returns 0.
	s3 := &Surface{graphics: g, presenter: &fakePresenter{}}
	if _, err := s3.NewScreenImage(32, 32); err != nil {
		t.Fatalf("s3.NewScreenImage: %v", err)
	}
	rec.createFBOZero = true
	blitsBefore := rec.blitCalls
	attachBefore := len(rec.fboAttachments)
	s3.copyScreen()
	if rec.blitCalls != blitsBefore || len(rec.fboAttachments) != attachBefore || s3.readFramebuffer != 0 {
		t.Fatalf("copyScreen with failed CreateFramebuffer: blits=%d->%d attachments=%d->%d readFBO=%d",
			blitsBefore, rec.blitCalls, attachBefore, len(rec.fboAttachments), s3.readFramebuffer)
	}
}

// TestReadPixelsRejectsScreenImage verifies go_opengl-B6.
func TestReadPixelsRejectsScreenImage(t *testing.T) {
	rec := &surfaceTestGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	for _, withPresenter := range []bool{false, true} {
		var p Presenter
		if withPresenter {
			p = &fakePresenter{}
		}
		s := &Surface{graphics: g, presenter: p}
		img, err := s.NewScreenImage(16, 16)
		if err != nil {
			t.Fatalf("NewScreenImage(presenter=%v): %v", withPresenter, err)
		}
		buf := make([]byte, 4*4*4)
		err = img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: buf, Region: image.Rect(0, 0, 4, 4)}})
		if err == nil {
			t.Fatalf("ReadPixels on screen (presenter=%v) succeeded, want error", withPresenter)
		}
	}
	if rec.readPixelsCalls != 0 {
		t.Fatalf("glReadPixels called %d times on screen images, want 0", rec.readPixelsCalls)
	}
}
