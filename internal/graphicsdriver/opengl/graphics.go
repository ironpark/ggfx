// Copyright 2018 The Ebiten Authors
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
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
)

// flushOnEnd reports whether End/present issues a fallback glFlush. WebGL flushes implicitly
// when compositing the canvas, so explicit gl.flush() adds unnecessary GPU-process IPC overhead.
const flushOnEnd = runtime.GOOS != "js"

type activatedTexture struct {
	textureNative textureNative
	index         int
}

// Presenter is what the rendered frame is presented through: a window on a
// desktop, or the context of a system that has no window system.
type Presenter = graphicsdriver.GLPresenter

type Graphics struct {
	state      openGLState
	context    context
	colorSpace color.ColorSpace

	// finishGen is a monotonic generation counter starting at 1 and incremented whenever glFinish
	// (or a full context reset) completes. DrawTriangles stamps each touched Image's lastDrawGen
	// with finishGen so WritePixels only calls glFinish on images referenced since the last finish.
	finishGen uint64

	// surfaces are the presentation targets, in creation order.
	surfacesMu sync.Mutex
	surfaces   []*Surface

	// drawingContext is the context everything is drawn in. It is nil in a browser, where the one
	// context is always current.
	drawingContext interface{ MakeContextCurrent() error }

	// activatedTextures is a set of activated textures.
	// textureNative cannot be a map key unfortunately.
	activatedTextures []activatedTexture

	// a8Supported reports whether images can be PixelFormatA8. It is decided at Initialize.
	a8Supported bool

	// initialized reports whether Initialize has succeeded and GL function pointers are loaded.
	initialized bool

	closed bool
}

var (
	_ graphicsdriver.Graphics      = (*Graphics)(nil)
	_ graphicsdriver.ContextCloser = (*Graphics)(nil)
)

type glContextTrimmer interface {
	Trim()
}

type glContextCloser interface {
	Close()
}

func (g *Graphics) rawGLContext() gl.Context {
	ctx := g.context.ctx
	if d, ok := ctx.(*gl.DebugContext); ok {
		ctx = d.Context
	}
	return ctx
}

func newGraphics(ctx gl.Context, colorSpace color.ColorSpace) *Graphics {
	g := &Graphics{
		colorSpace: colorSpace,
		finishGen:  1,
	}
	if isDebug {
		g.context.ctx = &gl.DebugContext{Context: ctx}
	} else {
		g.context.ctx = ctx
	}
	return g
}

func (g *Graphics) ColorSpace() color.ColorSpace {
	return g.colorSpace
}

func (g *Graphics) Begin() error {
	// Do nothing.
	return nil
}

func (g *Graphics) End(mode graphicsdriver.FlushMode) error {
	if mode == graphicsdriver.FlushModePresent || mode == graphicsdriver.FlushModeEndFrame {
		g.state.endUniformFrame()
		if runtime.GOOS == "ios" {
			g.context.lastViewportWidth = 0
			g.context.lastViewportHeight = 0
		}
	}
	if mode == graphicsdriver.FlushModePresent {
		return g.present()
	}

	if g.initialized && flushOnEnd {
		// Call glFlush to prevent black flicking (especially on Android (#226) and iOS).
		// TODO: examples/sprites worked without this. Is this really needed?
		g.context.ctx.Flush()
	}

	return nil
}

// present swaps the buffers of every surface drawn to since the previous present, and makes the
// drawing context current again.
func (g *Graphics) present() (retErr error) {
	g.surfacesMu.Lock()
	surfaces := append([]*Surface(nil), g.surfaces...)
	g.surfacesMu.Unlock()

	var presented bool
	var switched bool
	var flushed bool
	var drawSync uintptr
	var blitSyncBuf [4]uintptr
	blitSyncs := blitSyncBuf[:0]
	defer func() {
		restored := !switched
		if switched {
			if err := g.makeContextCurrent(); err != nil {
				retErr = errors.Join(retErr, err)
			} else {
				restored = true
			}
		}
		if restored {
			for _, sync := range blitSyncs {
				g.context.ctx.WaitSync(sync, 0, gl.TIMEOUT_IGNORED)
				g.context.ctx.DeleteSync(sync)
			}
			if drawSync != 0 {
				g.context.ctx.DeleteSync(drawSync)
			}
		}
	}()
	for _, s := range surfaces {
		if !s.drawn {
			continue
		}
		s.drawn = false
		if s.presenter == nil || s.screen == nil || s.hidden.Load() {
			continue
		}
		if !switched {
			// Place a GPU fence in the drawing context and flush it together with prior draws
			// before switching to any presenter context so writes to the shared screen texture
			// complete before BlitFramebuffer.
			if g.initialized {
				drawSync = g.context.ctx.FenceSync(gl.SYNC_GPU_COMMANDS_COMPLETE, 0)
				g.context.ctx.Flush()
				flushed = true
			}
		}
		if err := s.presenter.MakeContextCurrent(); err != nil {
			return err
		}
		switched = true
		if drawSync != 0 {
			g.context.ctx.WaitSync(drawSync, 0, gl.TIMEOUT_IGNORED)
		}
		s.copyScreen()
		// Fence the blit in the presenter context so the drawing context's next frame waits
		// for BlitFramebuffer to finish reading s.screen.texture before overwriting it.
		if blitSync := g.context.ctx.FenceSync(gl.SYNC_GPU_COMMANDS_COMPLETE, 0); blitSync != 0 {
			g.context.ctx.Flush()
			blitSyncs = append(blitSyncs, blitSync)
		}

		// Only the first swap of a frame waits for the display. Waiting on every window would
		// wait one refresh per window.
		//
		// Call SwapInterval even though vsync is not changed.
		// When toggling to fullscreen, vsync state might be reset unexpectedly (#1787).
		//
		// SwapInterval is affected by the current monitor of the window.
		// This needs to be called at least after SetMonitor.
		// Without SwapInterval after SetMonitor, vsynch doesn't work (#375).
		interval := 1
		if presented {
			interval = 0
		}
		if err := s.presenter.SwapInterval(interval); err != nil {
			return err
		}
		if err := s.presenter.SwapBuffers(); err != nil {
			return err
		}
		presented = true
	}
	if !flushed && g.initialized && flushOnEnd {
		g.context.ctx.Flush()
	}
	return nil
}

type glProcAddressProvider interface {
	GetProcAddress(name string) uintptr
}

type glProcAddressSetter interface {
	SetProcAddressFunc(func(string) uintptr)
}

// SetDrawingContext sets the context everything is drawn in. It must share objects with every
// surface's context, and is never presented. SetDrawingContext must be called before Initialize.
// If context also implements GetProcAddress(string) uintptr, the driver injects it into the GL
// function loader to query before falling back to platform symbol resolution.
func (g *Graphics) SetDrawingContext(context interface{ MakeContextCurrent() error }) {
	g.drawingContext = context
	g.context.loaded = false
	g.context.loadErr = nil
	g.context.screenFramebuffer = 0
	g.context.screenFramebufferCaptured = false
	g.initialized = false
	ctx := g.context.ctx
	if d, ok := ctx.(*gl.DebugContext); ok {
		ctx = d.Context
	}
	if setter, ok := ctx.(glProcAddressSetter); ok {
		if p, ok := context.(glProcAddressProvider); ok {
			setter.SetProcAddressFunc(p.GetProcAddress)
		} else {
			setter.SetProcAddressFunc(nil)
		}
	}
}

func (g *Graphics) makeContextCurrent() error {
	if g.drawingContext == nil {
		return nil
	}
	return g.drawingContext.MakeContextCurrent()
}

func (g *Graphics) checkSize(width, height int) {
	graphicsdriver.CheckSize("opengl", width, height, g.context.getMaxTextureSize())
}

// SupportsPixelFormat reports PixelFormatA8 where a texture can have a swizzle: OpenGL 3.3+ and
// OpenGL ES 3.0+, but not WebGL. An A8 image is a GL_R8 texture sampled as RRRR.
func (g *Graphics) SupportsPixelFormat(format graphicsdriver.PixelFormat) bool {
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		return true
	case graphicsdriver.PixelFormatA8:
		return g.a8Supported
	}
	return false
}

func (g *Graphics) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, false)
}

func (g *Graphics) NewDepthImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, true)
}

func (g *Graphics) newImage(width, height int, format graphicsdriver.PixelFormat, withDepth bool) (graphicsdriver.Image, error) {
	if !g.SupportsPixelFormat(format) {
		return nil, fmt.Errorf("opengl: unsupported pixel format %s", format)
	}
	i := &Image{
		graphics: g,
		width:    width,
		height:   height,
		format:   format,
	}
	w := graphics.InternalImageSize(width)
	h := graphics.InternalImageSize(height)
	g.checkSize(w, h)
	t, err := g.context.newTexture(w, h, format)
	if err != nil {
		return nil, err
	}
	i.texture = t
	if withDepth {
		dt, err := g.context.newDepthTexture(w, h)
		if err != nil {
			g.context.deleteTexture(t)
			return nil, err
		}
		i.depthTexture = dt
		i.hasDepth = true
		i.pendingDepthClear = true
		i.clearDepthVal = 1.0
	}
	return i, nil
}

// Surface is a window's GL context and its default framebuffer, or the canvas in a browser.
//
// Vertex arrays, framebuffers and the state cached in Graphics belong to one context, so everything is
// drawn in the drawing context, which shares textures with the windows' contexts. A window's screen
// image is a texture there, copied to the window's default framebuffer when presenting.
//
// Without a Presenter, as in a browser, there is one context: the screen image is its default
// framebuffer, and the surface is the only one.
type Surface struct {
	graphics  *Graphics
	presenter Presenter

	// screen is the current screen image.
	screen *Image

	// drawn reports whether the screen image was drawn to since the previous present.
	drawn bool

	// hidden reports whether the surface's window is hidden (minimized or unmapped).
	hidden atomic.Bool

	// readFramebuffer is the framebuffer in the surface's context that the screen image is copied
	// from. It is zero until the first copy.
	readFramebuffer framebufferNative
}

var _ graphicsdriver.WindowStateSurface = (*Surface)(nil)

// SetWindowState implements graphicsdriver.WindowStateSurface.
func (s *Surface) SetWindowState(_, _, hidden bool) {
	s.hidden.Store(hidden)
}

// NewSurface ignores desc.Transparent: on the desktop the GLFW framebuffer hint decides whether the
// window composites, and in the browser the canvas does. On the desktop, desc carries a Presenter
// whose context shares objects with the drawing context.
func (g *Graphics) NewSurface(desc graphicsdriver.SurfaceDescriptor) (graphicsdriver.Surface, error) {
	p, err := presenterFromDescriptor(desc)
	if err != nil {
		return nil, err
	}
	g.surfacesMu.Lock()
	defer g.surfacesMu.Unlock()
	if p == nil && len(g.surfaces) > 0 {
		return nil, errors.New("opengl: only one surface is supported without a Presenter")
	}
	s := &Surface{
		graphics:  g,
		presenter: p,
	}
	g.surfaces = append(g.surfaces, s)
	return s, nil
}

func (s *Surface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	g := s.graphics
	var i *Image
	if s.presenter != nil {
		img, err := g.NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			return nil, err
		}
		i = img.(*Image)
	} else {
		g.checkSize(width, height)
		i = &Image{
			graphics: g,
			width:    width,
			height:   height,
			screen:   true,
		}
	}
	i.surface = s
	s.screen = i
	s.drawn = false
	return i, nil
}

// FlipsY reports whether the screen image is the default framebuffer, which it is without a
// Presenter: clip-space Y = -1 is the window's bottom row there, not the image's top.
func (s *Surface) FlipsY() bool {
	return s.presenter == nil
}

// copyScreen copies the screen image to the default framebuffer. The surface's context must be
// current, and the drawing context must have been flushed since the screen image was drawn.
func (s *Surface) copyScreen() {
	if s.screen == nil {
		return
	}
	ctx := s.graphics.context.ctx
	if s.readFramebuffer == 0 {
		f := ctx.CreateFramebuffer()
		if f == 0 {
			return
		}
		s.readFramebuffer = framebufferNative(f)
	}
	// Attaching the texture again each time is what makes the drawing context's changes to it
	// visible here.
	ctx.BindFramebuffer(gl.READ_FRAMEBUFFER, uint32(s.readFramebuffer))
	ctx.FramebufferTexture2D(gl.READ_FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, uint32(s.screen.texture), 0)
	// The texture's rows go upward from the image's top, and the default framebuffer's go upward from
	// the window's bottom: flip the rows.
	w, h := int32(s.screen.width), int32(s.screen.height)
	ctx.BlitFramebuffer(0, 0, w, h, 0, h, w, 0, gl.COLOR_BUFFER_BIT, gl.NEAREST)
	// Detach the screen texture so glDeleteTextures in the drawing context does not leave its
	// storage pinned by this shared presenter context's framebuffer across resizes.
	ctx.FramebufferTexture2D(gl.READ_FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, 0, 0)
}

// Dispose forgets the surface. The objects in its context go with the context, which the window
// destroys.
func (s *Surface) Dispose() {
	g := s.graphics
	g.surfacesMu.Lock()
	g.surfaces = slices.DeleteFunc(g.surfaces, func(t *Surface) bool { return t == s })
	g.surfacesMu.Unlock()
}

func (g *Graphics) Initialize() error {
	if err := g.makeContextCurrent(); err != nil {
		return err
	}
	if err := g.state.reset(&g.context); err != nil {
		return err
	}
	g.a8Supported = g.context.supportsTextureSwizzle()
	g.finishGen++
	g.initialized = true
	return nil
}

// CloseContext implements graphicsdriver.ContextCloser. It releases cached GL programs/shaders,
// VAO, VBO, IBO, UBO, and CPU/WebGL scratch buffers on the render thread while the drawing
// context is still alive. CloseContext is idempotent.
func (g *Graphics) CloseContext() error {
	if g.closed {
		return nil
	}
	g.closed = true
	g.context.tmpPixels = nil
	g.activatedTextures = nil
	if c, ok := g.rawGLContext().(glContextCloser); ok {
		c.Close()
	}
	if !g.initialized {
		return nil
	}
	g.initialized = false
	if err := g.makeContextCurrent(); err != nil {
		return err
	}
	g.state.close(&g.context)
	return nil
}

// Close implements graphicsdriver.Graphics. When render.Terminate has already executed
// CloseContext on the render thread, Close is a no-op on the main thread; direct callers
// without CloseContext still release all GL resources cleanly.
func (g *Graphics) Close() error {
	return g.CloseContext()
}

// Trim waits for pending GL work and releases idle dynamic buffers (VBO/IBO/UBO) and scratch
// buffers (including WebGL's temporary JS ArrayBuffer). Must run on the render thread outside a frame.
func (g *Graphics) Trim() error {
	if g.closed {
		return nil
	}
	g.context.tmpPixels = nil
	if len(g.activatedTextures) == 0 && cap(g.activatedTextures) > 0 {
		g.activatedTextures = nil
	}
	if t, ok := g.rawGLContext().(glContextTrimmer); ok {
		t.Trim()
	}
	if !g.initialized {
		return nil
	}
	if err := g.makeContextCurrent(); err != nil {
		return err
	}
	g.context.ctx.Finish()
	g.finishGen++
	g.state.trimBuffers(&g.context)
	return nil
}

func (g *Graphics) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            g.MaxImageSize(),
		FlipsY:                  g.FlipsY(),
		ClipSpaceDepthZeroToOne: g.ClipSpaceDepthZeroToOne(),
		NeedsClearingScreen:     g.NeedsClearingScreen(),
		SupportsA8:              g.SupportsPixelFormat(graphicsdriver.PixelFormatA8),
		Supports3D:              true,
	}
}

// Reset resets or initializes the current OpenGL state.
func (g *Graphics) Reset() error {
	if err := g.makeContextCurrent(); err != nil {
		g.initialized = false
		return err
	}
	g.context.loaded = false
	if err := g.state.reset(&g.context); err != nil {
		g.initialized = false
		return err
	}
	g.a8Supported = g.context.supportsTextureSwizzle()
	g.finishGen++
	g.initialized = true
	return nil
}

func (g *Graphics) SetVertices(vertices []float32, indices []uint32) error {
	g.state.setVertices(&g.context, vertices, indices)
	return nil
}

func (g *Graphics) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if shader == nil {
		return fmt.Errorf("opengl: shader is nil")
	}

	destination := dst.(*Image)

	if err := destination.setViewport(); err != nil {
		return err
	}
	g.context.blend(blend)
	flipsY := g.FlipsY()
	if destination.surface != nil {
		flipsY = destination.surface.FlipsY()
	}
	sh := shader.(*Shader)
	g.context.setRenderState(renderState, destination.hasDepth, flipsY, sh.desc.Is3D)

	// The projection is already flipped for the default framebuffer (see Surface.FlipsY).
	var imgs [graphics.ShaderSrcImageCount]textureVariable
	for i, src := range srcs {
		if src == nil {
			continue
		}
		imgs[i].valid = true
		imgs[i].native = src.(*Image).texture
	}

	if err := g.useProgram(shader.(*Shader), uniforms, versions, imgs); err != nil {
		return err
	}

	if len(dstRegions) == 0 {
		return nil
	}
	if destination.surface != nil {
		destination.surface.drawn = true
	}
	if g.finishGen == 0 {
		g.finishGen = 1
	}
	destination.lastDrawGen = g.finishGen
	for _, src := range srcs {
		if src != nil {
			src.(*Image).lastDrawGen = g.finishGen
		}
	}

	for _, dstRegion := range dstRegions {
		// The scissor box is in window coordinates, whose Y is upward too, so
		// a region of the final framebuffer is flipped like the projection.
		y := dstRegion.Region.Min.Y
		if destination.screen {
			y = destination.framebuffer.viewportHeight - dstRegion.Region.Max.Y
		}
		g.context.scissor(
			int32(dstRegion.Region.Min.X),
			int32(y),
			int32(dstRegion.Region.Dx()),
			int32(dstRegion.Region.Dy()),
		)
		g.context.ctx.DrawElements(gl.TRIANGLES, int32(dstRegion.IndexCount), gl.UNSIGNED_INT, indexOffset*int(unsafe.Sizeof(uint32(0))))
		indexOffset += dstRegion.IndexCount
	}

	return nil
}

func (g *Graphics) NeedsClearingScreen() bool {
	return true
}

func (g *Graphics) MaxImageSize() int {
	return g.context.getMaxTextureSize()
}

// FlipsY reports false: clip-space Y = -1 is a texture's first row, which is the image's top.
func (g *Graphics) FlipsY() bool {
	return false
}

// ClipSpaceDepthZeroToOne reports false: OpenGL clip-space Z is [-1, 1].
func (g *Graphics) ClipSpaceDepthZeroToOne() bool {
	return false
}

func (g *Graphics) NewShader(desc *graphicsdriver.ShaderDescriptor) (graphicsdriver.Shader, error) {
	s, err := newShader(g, desc)
	if err != nil {
		return nil, err
	}
	return s, nil
}
