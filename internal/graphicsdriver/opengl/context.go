// Copyright 2016 Hajime Hoshi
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
	"image"
	"runtime"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
)

type blendFactor int

type blendOperation int

func convertBlendFactor(f graphicsdriver.BlendFactor) blendFactor {
	switch f {
	case graphicsdriver.BlendFactorZero:
		return gl.ZERO
	case graphicsdriver.BlendFactorOne:
		return gl.ONE
	case graphicsdriver.BlendFactorSourceColor:
		return gl.SRC_COLOR
	case graphicsdriver.BlendFactorOneMinusSourceColor:
		return gl.ONE_MINUS_SRC_COLOR
	case graphicsdriver.BlendFactorSourceAlpha:
		return gl.SRC_ALPHA
	case graphicsdriver.BlendFactorOneMinusSourceAlpha:
		return gl.ONE_MINUS_SRC_ALPHA
	case graphicsdriver.BlendFactorDestinationColor:
		return gl.DST_COLOR
	case graphicsdriver.BlendFactorOneMinusDestinationColor:
		return gl.ONE_MINUS_DST_COLOR
	case graphicsdriver.BlendFactorDestinationAlpha:
		return gl.DST_ALPHA
	case graphicsdriver.BlendFactorOneMinusDestinationAlpha:
		return gl.ONE_MINUS_DST_ALPHA
	case graphicsdriver.BlendFactorSourceAlphaSaturated:
		return gl.SRC_ALPHA_SATURATE
	default:
		panic(fmt.Sprintf("opengl: invalid blend factor %d", f))
	}
}

func convertBlendOperation(o graphicsdriver.BlendOperation) blendOperation {
	switch o {
	case graphicsdriver.BlendOperationAdd:
		return gl.FUNC_ADD
	case graphicsdriver.BlendOperationSubtract:
		return gl.FUNC_SUBTRACT
	case graphicsdriver.BlendOperationReverseSubtract:
		return gl.FUNC_REVERSE_SUBTRACT
	case graphicsdriver.BlendOperationMin:
		return gl.MIN
	case graphicsdriver.BlendOperationMax:
		return gl.MAX
	default:
		panic(fmt.Sprintf("opengl: invalid blend operation %d", o))
	}
}

func convertDepthFunc(f graphicsdriver.DepthFunc) uint32 {
	switch f {
	case graphicsdriver.DepthNone, graphicsdriver.DepthAlways:
		return gl.ALWAYS
	case graphicsdriver.DepthLess:
		return gl.LESS
	case graphicsdriver.DepthLessEqual:
		return gl.LEQUAL
	case graphicsdriver.DepthGreater:
		return gl.GREATER
	case graphicsdriver.DepthGreaterEqual:
		return gl.GEQUAL
	case graphicsdriver.DepthEqual:
		return gl.EQUAL
	default:
		panic(fmt.Sprintf("opengl: invalid depth func %d", f))
	}
}

type (
	textureNative     uint32
	framebufferNative uint32
	shader            uint32
	program           uint32
	buffer            uint32
)

const invalidFramebuffer = (1 << 32) - 1

type context struct {
	ctx gl.Context

	screenFramebuffer            framebufferNative // This might not be the default frame buffer '0' (e.g. iOS).
	screenFramebufferCaptured    bool
	lastFramebuffer              framebufferNative
	lastTextures                 [graphics.ShaderSrcImageCount]textureNative
	activeTexture                int
	lastViewportWidth            int
	lastViewportHeight           int
	lastBlend                    graphicsdriver.Blend
	lastBlendValid               bool
	lastRenderState              graphicsdriver.RenderState
	lastDepthValid               bool
	lastCullValid                bool
	lastFrontFace                uint32
	lastScissor                  [4]int32
	lastScissorValid             bool
	maxTextureSize               int
	uniformBufferOffsetAlignment int
	loaded                       bool
	loadErr                      error
	parallelShaderCompileDone    bool

	// tmpPixels is scratch for reading an A8 framebuffer as RGBA on OpenGL ES.
	tmpPixels []byte
}

func (c *context) setActiveTexture(unit int) {
	if c.activeTexture == unit {
		return
	}
	c.ctx.ActiveTexture(uint32(gl.TEXTURE0 + unit))
	c.activeTexture = unit
}

func (c *context) bindTexture(t textureNative) {
	if c.lastTextures[c.activeTexture] == t {
		return
	}
	c.ctx.BindTexture(gl.TEXTURE_2D, uint32(t))
	c.lastTextures[c.activeTexture] = t
}

func (c *context) bindTextureAt(unit int, t textureNative) {
	if c.lastTextures[unit] == t {
		return
	}
	c.setActiveTexture(unit)
	c.ctx.BindTexture(gl.TEXTURE_2D, uint32(t))
	c.lastTextures[unit] = t
}

func (c *context) bindFramebuffer(f framebufferNative) {
	if c.lastFramebuffer == f {
		return
	}
	c.ctx.BindFramebuffer(gl.FRAMEBUFFER, uint32(f))
	c.lastFramebuffer = f
}

func (c *context) setViewport(f *framebuffer) {
	c.bindFramebuffer(f.native)
	if c.lastViewportWidth == f.viewportWidth && c.lastViewportHeight == f.viewportHeight {
		return
	}

	// On some environments, viewport size must be within the framebuffer size.
	// e.g. Edge (#71), Chrome on GPD Pocket (#420), macOS Mojave (#691).
	// Use the same size of the framebuffer here.
	c.ctx.Viewport(0, 0, int32(f.viewportWidth), int32(f.viewportHeight))

	c.lastViewportWidth = f.viewportWidth
	c.lastViewportHeight = f.viewportHeight
}

func (c *context) newScreenFramebuffer(width, height int) *framebuffer {
	return &framebuffer{
		native:         c.screenFramebuffer,
		viewportWidth:  width,
		viewportHeight: height,
	}
}

func (c *context) getMaxTextureSize() int {
	if !c.loaded {
		return 0
	}
	if c.maxTextureSize == 0 {
		c.maxTextureSize = c.ctx.GetInteger(gl.MAX_TEXTURE_SIZE)
	}
	return c.maxTextureSize
}

func (c *context) reset() error {
	if !c.loaded {
		// Load OpenGL functions after WGL is initialized especially for Windows (#2452).
		if err := c.ctx.LoadFunctions(); err != nil {
			c.loadErr = err
			return err
		}
		c.loaded = true
		c.loadErr = nil
	}

	c.maxTextureSize = 0
	c.parallelShaderCompileDone = false
	c.lastTextures = [graphics.ShaderSrcImageCount]textureNative{}
	c.activeTexture = 0
	c.lastFramebuffer = invalidFramebuffer
	c.lastViewportWidth = 0
	c.lastViewportHeight = 0
	c.lastBlend = graphicsdriver.Blend{}
	c.lastBlendValid = false
	c.lastRenderState = graphicsdriver.RenderState{}
	c.lastDepthValid = false
	c.lastCullValid = false
	c.lastFrontFace = 0
	c.lastScissorValid = false

	c.ctx.ActiveTexture(gl.TEXTURE0)
	c.ctx.Enable(gl.BLEND)
	c.ctx.Enable(gl.SCISSOR_TEST)
	c.ctx.Disable(gl.DEPTH_TEST)
	c.ctx.DepthMask(false)
	c.ctx.Disable(gl.CULL_FACE)
	c.blend(graphicsdriver.BlendSourceOver)
	if !c.screenFramebufferCaptured {
		c.screenFramebuffer = framebufferNative(c.ctx.GetInteger(gl.FRAMEBUFFER_BINDING))
		c.screenFramebufferCaptured = true
	}
	c.bindFramebuffer(c.screenFramebuffer)
	align := c.ctx.GetInteger(gl.UNIFORM_BUFFER_OFFSET_ALIGNMENT)
	if align <= 0 {
		align = 256
	}
	c.uniformBufferOffsetAlignment = align
	// TODO: Need to update screenFramebufferWidth/Height?
	return nil
}

func (c *context) scissor(x, y, width, height int32) {
	s := [4]int32{x, y, width, height}
	if c.lastScissorValid && c.lastScissor == s {
		return
	}
	c.ctx.Scissor(x, y, width, height)
	c.lastScissor = s
	c.lastScissorValid = true
}

func (c *context) blend(blend graphicsdriver.Blend) {
	if c.lastBlendValid && c.lastBlend == blend {
		return
	}
	if !c.lastBlendValid ||
		c.lastBlend.BlendFactorSourceRGB != blend.BlendFactorSourceRGB ||
		c.lastBlend.BlendFactorDestinationRGB != blend.BlendFactorDestinationRGB ||
		c.lastBlend.BlendFactorSourceAlpha != blend.BlendFactorSourceAlpha ||
		c.lastBlend.BlendFactorDestinationAlpha != blend.BlendFactorDestinationAlpha {
		c.ctx.BlendFuncSeparate(
			uint32(convertBlendFactor(blend.BlendFactorSourceRGB)),
			uint32(convertBlendFactor(blend.BlendFactorDestinationRGB)),
			uint32(convertBlendFactor(blend.BlendFactorSourceAlpha)),
			uint32(convertBlendFactor(blend.BlendFactorDestinationAlpha)),
		)
	}
	if !c.lastBlendValid ||
		c.lastBlend.BlendOperationRGB != blend.BlendOperationRGB ||
		c.lastBlend.BlendOperationAlpha != blend.BlendOperationAlpha {
		c.ctx.BlendEquationSeparate(
			uint32(convertBlendOperation(blend.BlendOperationRGB)),
			uint32(convertBlendOperation(blend.BlendOperationAlpha)),
		)
	}
	c.lastBlend = blend
	c.lastBlendValid = true
}

func (c *context) setRenderState(rs graphicsdriver.RenderState, hasDepth bool, flipsY bool, is3D bool) {
	if !hasDepth {
		rs.DepthTest = graphicsdriver.DepthNone
		rs.DepthWrite = false
	}
	if !c.lastDepthValid || c.lastRenderState.DepthTest != rs.DepthTest || c.lastRenderState.DepthWrite != rs.DepthWrite {
		if rs.DepthTest == graphicsdriver.DepthNone && !rs.DepthWrite {
			c.ctx.Disable(gl.DEPTH_TEST)
			c.ctx.DepthMask(false)
		} else {
			c.ctx.Enable(gl.DEPTH_TEST)
			c.ctx.DepthFunc(convertDepthFunc(rs.DepthTest))
			c.ctx.DepthMask(rs.DepthWrite)
		}
		c.lastRenderState.DepthTest = rs.DepthTest
		c.lastRenderState.DepthWrite = rs.DepthWrite
		c.lastDepthValid = true
	}
	if !c.lastCullValid || c.lastRenderState.CullMode != rs.CullMode {
		switch rs.CullMode {
		case graphicsdriver.CullNone:
			c.ctx.Disable(gl.CULL_FACE)
		case graphicsdriver.CullBack:
			c.ctx.Enable(gl.CULL_FACE)
			c.ctx.CullFace(gl.BACK)
		case graphicsdriver.CullFront:
			c.ctx.Enable(gl.CULL_FACE)
			c.ctx.CullFace(gl.FRONT)
		default:
			panic(fmt.Sprintf("opengl: invalid cull mode %d", rs.CullMode))
		}
		c.lastRenderState.CullMode = rs.CullMode
		c.lastCullValid = true
	}

	// 2D shaders treat clockwise in Y-down destination coordinates as front-facing
	// (GL_CCW on unflipped offscreen FBOs, GL_CW on Y-flipped default framebuffers).
	// 3D shaders treat counter-clockwise in Y-up NDC as front-facing
	// (GL_CW on unflipped offscreen FBOs where clip Y is negated, GL_CCW on Y-flipped framebuffers).
	frontFace := uint32(gl.CW)
	if is3D == flipsY {
		frontFace = gl.CCW
	}
	if c.lastFrontFace != frontFace {
		c.ctx.FrontFace(frontFace)
		c.lastFrontFace = frontFace
	}
}

func (c *context) clearDepth(f *framebuffer, depth float32, region image.Rectangle, flipsScissorY bool) {
	c.bindFramebuffer(f.native)
	y := region.Min.Y
	if flipsScissorY {
		y = f.viewportHeight - region.Max.Y
	}
	c.scissor(int32(region.Min.X), int32(y), int32(region.Dx()), int32(region.Dy()))
	c.ctx.DepthMask(true)
	c.ctx.ClearDepthf(depth)
	c.ctx.Clear(gl.DEPTH_BUFFER_BIT)
	c.lastDepthValid = false
}

func (c *context) newDepthTexture(width, height int) (textureNative, error) {
	t := c.ctx.CreateTexture()
	if t <= 0 {
		return 0, errors.New("opengl: creating depth texture failed")
	}
	c.bindTexture(textureNative(t))
	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.NEAREST)
	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.NEAREST)
	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE)
	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE)
	c.ctx.TexImage2D(gl.TEXTURE_2D, 0, gl.DEPTH_COMPONENT32F, int32(width), int32(height), gl.DEPTH_COMPONENT, gl.FLOAT, nil)
	return textureNative(t), nil
}

// newTexture makes a texture of format. An A8 texture is GL_R8 sampled through the swizzle RRRR, so
// a shader reads a stored v as (v, v, v, v); see graphicsdriver.PixelFormatA8. A texture's swizzle is
// state of the texture object, so it holds in every context the texture is shared with.
func (c *context) newTexture(width, height int, format graphicsdriver.PixelFormat) (textureNative, error) {
	t := c.ctx.CreateTexture()
	if t <= 0 {
		return 0, errors.New("opengl: creating texture failed")
	}
	c.bindTexture(textureNative(t))

	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.NEAREST)
	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.NEAREST)
	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE)
	c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE)
	c.ctx.PixelStorei(gl.UNPACK_ALIGNMENT, 4)

	// Firefox warns the usage of textures without specifying pixels (#629, #2077)
	//
	//     Error: WebGL warning: drawElements: This operation requires zeroing texture data. This is slow.
	//
	// In Ebitengine, textures are filled with pixels later by the filter that ignores destination, so it is fine
	// to leave textures as uninitialized here. Rather, extra memory allocating for initialization should be
	// avoided.
	//
	// See also https://stackoverflow.com/questions/57734645.
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		c.ctx.TexImage2D(gl.TEXTURE_2D, 0, gl.RGBA, int32(width), int32(height), gl.RGBA, gl.UNSIGNED_BYTE, nil)
	case graphicsdriver.PixelFormatA8:
		c.ctx.TexImage2D(gl.TEXTURE_2D, 0, gl.R8, int32(width), int32(height), gl.RED, gl.UNSIGNED_BYTE, nil)
		c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_SWIZZLE_R, gl.RED)
		c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_SWIZZLE_G, gl.RED)
		c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_SWIZZLE_B, gl.RED)
		c.ctx.TexParameteri(gl.TEXTURE_2D, gl.TEXTURE_SWIZZLE_A, gl.RED)
	default:
		c.deleteTexture(textureNative(t))
		return 0, fmt.Errorf("opengl: unsupported pixel format %s", format)
	}

	return textureNative(t), nil
}

// supportsTextureSwizzle reports whether textures can have a swizzle (GL_TEXTURE_SWIZZLE_*), and so
// whether GL_R8 can stand for PixelFormatA8: OpenGL 3.3+ and OpenGL ES 3.0+, where GL_R8 is also
// color-renderable. WebGL has no texture swizzle. The functions must have been loaded.
//
// Contexts older than OpenGL 3.3 could have GL_ARB_texture_swizzle, but the driver's shaders are
// GLSL 3.30 and need OpenGL 3.3 anyway.
func (c *context) supportsTextureSwizzle() bool {
	if runtime.GOOS == "js" {
		return false
	}
	// GL_MAJOR_VERSION and GL_MINOR_VERSION are OpenGL 3.0 and OpenGL ES 3.0 queries. An older
	// context answers GL_INVALID_ENUM and leaves 0.
	major := c.ctx.GetInteger(gl.MAJOR_VERSION)
	minor := c.ctx.GetInteger(gl.MINOR_VERSION)
	// Drain the error queue, but not forever: a lost context keeps answering an error.
	for range 8 {
		if c.ctx.GetError() == gl.NO_ERROR {
			break
		}
	}
	if c.ctx.IsES() {
		return major >= 3
	}
	return major > 3 || major == 3 && minor >= 3
}

// readFramebufferPixels reads the requested regions of f, whose color attachment is of format,
// into each arg's tightly packed Pixels buffer. Callers must validate arg buffer lengths first.
func (c *context) readFramebufferPixels(f *framebuffer, format graphicsdriver.PixelFormat, args []graphicsdriver.PixelsArgs) {
	c.bindFramebuffer(f.native)

	if format != graphicsdriver.PixelFormatA8 {
		for _, arg := range args {
			if arg.Region.Empty() {
				continue
			}
			c.ctx.ReadPixels(
				arg.Pixels,
				int32(arg.Region.Min.X),
				int32(arg.Region.Min.Y),
				int32(arg.Region.Dx()),
				int32(arg.Region.Dy()),
				gl.RGBA,
				gl.UNSIGNED_BYTE,
			)
		}
		return
	}

	if c.ctx.IsES() {
		// OpenGL ES guarantees only GL_RGBA/GL_UNSIGNED_BYTE for a normalized color buffer (the
		// other pair it reads is the implementation's choice), so read RGBA and keep red.
		maxBytes := 0
		for _, arg := range args {
			if arg.Region.Empty() {
				continue
			}
			n := arg.Region.Dx() * arg.Region.Dy()
			need := 4 * n
			if need > maxBytes {
				maxBytes = need
			}
			if cap(c.tmpPixels) < need {
				c.tmpPixels = make([]byte, need)
			}
			tmp := c.tmpPixels[:need]
			c.ctx.ReadPixels(
				tmp,
				int32(arg.Region.Min.X),
				int32(arg.Region.Min.Y),
				int32(arg.Region.Dx()),
				int32(arg.Region.Dy()),
				gl.RGBA,
				gl.UNSIGNED_BYTE,
			)
			for i := range n {
				arg.Pixels[i] = tmp[4*i]
			}
		}
		if cap(c.tmpPixels) > 64*1024 && maxBytes < cap(c.tmpPixels)/4 {
			c.tmpPixels = nil
		}
		return
	}

	// A row of 1 byte a pixel need not be a multiple of the default alignment of 4.
	c.ctx.PixelStorei(gl.PACK_ALIGNMENT, 1)
	for _, arg := range args {
		if arg.Region.Empty() {
			continue
		}
		c.ctx.ReadPixels(
			arg.Pixels,
			int32(arg.Region.Min.X),
			int32(arg.Region.Min.Y),
			int32(arg.Region.Dx()),
			int32(arg.Region.Dy()),
			gl.RED,
			gl.UNSIGNED_BYTE,
		)
	}
	c.ctx.PixelStorei(gl.PACK_ALIGNMENT, 4)
}

func (c *context) deleteTexture(t textureNative) {
	for i, lt := range c.lastTextures {
		if lt == t {
			c.lastTextures[i] = 0
		}
	}
	c.ctx.DeleteTexture(uint32(t))
}

func (c *context) newFramebuffer(texture, depthTexture textureNative, width, height int) (*framebuffer, error) {
	f := c.ctx.CreateFramebuffer()
	if f <= 0 {
		return nil, fmt.Errorf("opengl: creating framebuffer failed: the returned value is not positive but %d", f)
	}
	c.bindFramebuffer(framebufferNative(f))

	c.ctx.FramebufferTexture2D(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, uint32(texture), 0)
	if depthTexture != 0 {
		c.ctx.FramebufferTexture2D(gl.FRAMEBUFFER, gl.DEPTH_ATTACHMENT, gl.TEXTURE_2D, uint32(depthTexture), 0)
	}

	if shouldCheckFramebufferStatus() {
		if s := c.ctx.CheckFramebufferStatus(gl.FRAMEBUFFER); s != gl.FRAMEBUFFER_COMPLETE {
			var err error
			if s != 0 {
				err = fmt.Errorf("opengl: creating framebuffer failed: %v", s)
			} else if e := c.ctx.GetError(); e != gl.NO_ERROR {
				err = fmt.Errorf("opengl: creating framebuffer failed: (glGetError) %d", e)
			} else {
				err = fmt.Errorf("opengl: creating framebuffer failed: unknown error")
			}
			c.deleteFramebuffer(framebufferNative(f))
			return nil, err
		}
	}

	return &framebuffer{
		native:         framebufferNative(f),
		viewportWidth:  width,
		viewportHeight: height,
	}, nil
}

func (c *context) deleteFramebuffer(f framebufferNative) {
	if f == c.screenFramebuffer {
		return
	}
	// If a framebuffer to be deleted is bound, a newly bound framebuffer
	// will be a default framebuffer.
	// https://www.khronos.org/opengles/sdk/docs/man/xhtml/glDeleteFramebuffers.xml
	if c.lastFramebuffer == f {
		c.lastFramebuffer = invalidFramebuffer
		c.lastViewportWidth = 0
		c.lastViewportHeight = 0
	}
	c.ctx.DeleteFramebuffer(uint32(f))
}

func (c *context) newShader(shaderType uint32, source string) (shader, error) {
	s := c.ctx.CreateShader(shaderType)
	if s == 0 {
		return 0, fmt.Errorf("opengl: glCreateShader failed: shader type: %d", shaderType)
	}

	c.ctx.ShaderSource(s, source)
	c.ctx.CompileShader(s)

	return shader(s), nil
}

func (c *context) newProgram(shaders []shader) (program, error) {
	p := c.ctx.CreateProgram()
	if p == 0 {
		return 0, errors.New("opengl: glCreateProgram failed")
	}

	for _, shader := range shaders {
		c.ctx.AttachShader(p, uint32(shader))
	}

	c.ctx.LinkProgram(p)
	return program(p), nil
}

func (c *context) deleteProgram(p program) {
	c.ctx.DeleteProgram(uint32(p))
}

func (c *context) newArrayBuffer(size int) buffer {
	b := c.ctx.CreateBuffer()
	c.ctx.BindBuffer(gl.ARRAY_BUFFER, b)
	c.ctx.BufferInit(gl.ARRAY_BUFFER, size, gl.DYNAMIC_DRAW)
	return buffer(b)
}

func (c *context) newElementArrayBuffer(size int) buffer {
	b := c.ctx.CreateBuffer()
	c.ctx.BindBuffer(gl.ELEMENT_ARRAY_BUFFER, b)
	c.ctx.BufferInit(gl.ELEMENT_ARRAY_BUFFER, size, gl.DYNAMIC_DRAW)
	return buffer(b)
}

func (c *context) newUniformBuffer(size int) buffer {
	b := c.ctx.CreateBuffer()
	c.ctx.BindBuffer(gl.UNIFORM_BUFFER, b)
	c.ctx.BufferInit(gl.UNIFORM_BUFFER, size, gl.DYNAMIC_DRAW)
	return buffer(b)
}

// shaderTarget returns the GLSL target to translate shaders to: GLSL ES 3.00 for OpenGL ES and
// WebGL 2, and GLSL 3.30 for desktop OpenGL.
func (c *context) shaderTarget() graphicsdriver.ShaderTarget {
	if c.ctx.IsES() {
		return graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageGLSLES, Version: 300}
	}
	return graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageGLSL, Version: 330}
}

func shouldCheckFramebufferStatus() bool {
	// CheckFramebufferStatus is slow and should be avoided especially in browsers.
	// See https://developer.mozilla.org/en-US/docs/Web/API/WebGL_API/WebGL_best_practices#avoid_blocking_api_calls_in_production
	//
	// TODO: Should this be avoided in all environments?
	return runtime.GOOS != "js"
}

// enableParallelShaderCompile enables KHR_parallel_shader_compile in a browser, where getting a
// WebGL extension is what turns it on.
func (c *context) enableParallelShaderCompile() {
	if !c.loaded || c.parallelShaderCompileDone {
		return
	}
	c.parallelShaderCompileDone = true
	if runtime.GOOS != "js" {
		return
	}
	c.ctx.GetExtension("KHR_parallel_shader_compile")
}
