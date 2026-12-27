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
	"errors"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
)

type glCall struct {
	op   string
	u0   uint32
	i0   int
	i1   int
	size int
}

// recordingGLContext records the GL calls made by openGLState and Graphics.useProgram.
type recordingGLContext struct {
	gl.Context

	nextBuffer uint32
	calls      []glCall

	loadErr       error
	loadCalls     int
	enableCalls   int
	maxTexSizeVal int

	boundFramebuffer uint32
	nextFramebuffer  uint32
	createFBOZero    bool
	linkStatusFail   bool
}

func (r *recordingGLContext) LoadFunctions() error {
	r.loadCalls++
	return r.loadErr
}
func (r *recordingGLContext) IsES() bool       { return false }
func (r *recordingGLContext) GetError() uint32 { return gl.NO_ERROR }

func (r *recordingGLContext) Enable(uint32)                                    { r.enableCalls++ }
func (r *recordingGLContext) Disable(uint32)                                   {}
func (r *recordingGLContext) DepthMask(bool)                                   {}
func (r *recordingGLContext) BlendFuncSeparate(uint32, uint32, uint32, uint32) {}
func (r *recordingGLContext) BlendEquationSeparate(uint32, uint32)             {}
func (r *recordingGLContext) GetInteger(pname uint32) int {
	switch pname {
	case gl.MAX_TEXTURE_SIZE:
		return r.maxTexSizeVal
	case gl.FRAMEBUFFER_BINDING:
		return int(r.boundFramebuffer)
	default:
		return 0
	}
}

func (r *recordingGLContext) CreateFramebuffer() uint32 {
	if r.createFBOZero {
		return 0
	}
	r.nextFramebuffer++
	r.calls = append(r.calls, glCall{op: "CreateFramebuffer", u0: r.nextFramebuffer})
	return r.nextFramebuffer
}

func (r *recordingGLContext) BindFramebuffer(target uint32, f uint32) {
	if target == gl.FRAMEBUFFER {
		r.boundFramebuffer = f
	}
	r.calls = append(r.calls, glCall{op: "BindFramebuffer", u0: target, i0: int(f)})
}

func (r *recordingGLContext) FramebufferTexture2D(target, attachment, textarget, texture uint32, level int32) {
	r.calls = append(r.calls, glCall{op: "FramebufferTexture2D", u0: target, i0: int(attachment), i1: int(texture)})
}

func (r *recordingGLContext) CheckFramebufferStatus(uint32) uint32 {
	return gl.FRAMEBUFFER_COMPLETE
}

func (r *recordingGLContext) Viewport(x, y, width, height int32) {
	r.calls = append(r.calls, glCall{op: "Viewport", i0: int(width), i1: int(height)})
}

func (r *recordingGLContext) Scissor(x, y, width, height int32) {
	r.calls = append(r.calls, glCall{op: "Scissor", i0: int(x), i1: int(y)})
}

func (r *recordingGLContext) DrawElements(mode uint32, count int32, xtype uint32, offset int) {
	r.calls = append(r.calls, glCall{op: "DrawElements", u0: mode, i0: int(count), i1: offset})
}

func (r *recordingGLContext) FrontFace(mode uint32) {
	r.calls = append(r.calls, glCall{op: "FrontFace", u0: mode})
}

func (r *recordingGLContext) CullFace(mode uint32) {
	r.calls = append(r.calls, glCall{op: "CullFace", u0: mode})
}

func (r *recordingGLContext) DepthFunc(fn uint32) {
	r.calls = append(r.calls, glCall{op: "DepthFunc", u0: fn})
}

func (r *recordingGLContext) GetProgrami(p uint32, pname uint32) int {
	if pname == gl.LINK_STATUS && r.linkStatusFail {
		return gl.FALSE
	}
	return gl.TRUE
}

func (r *recordingGLContext) GetProgramInfoLog(uint32) string { return "link failed" }
func (r *recordingGLContext) GetShaderInfoLog(uint32) string  { return "" }

func (r *recordingGLContext) DeleteFramebuffer(f uint32) {
	r.calls = append(r.calls, glCall{op: "DeleteFramebuffer", u0: f})
}

func (r *recordingGLContext) DeleteTexture(t uint32) {
	r.calls = append(r.calls, glCall{op: "DeleteTexture", u0: t})
}

func (r *recordingGLContext) DeleteProgram(p uint32) {
	r.calls = append(r.calls, glCall{op: "DeleteProgram", u0: p})
}

func (r *recordingGLContext) DeleteShader(s uint32) {
	r.calls = append(r.calls, glCall{op: "DeleteShader", u0: s})
}

func (r *recordingGLContext) CreateBuffer() uint32 {
	r.nextBuffer++
	r.calls = append(r.calls, glCall{op: "CreateBuffer", u0: r.nextBuffer})
	return r.nextBuffer
}

func (r *recordingGLContext) DeleteBuffer(b uint32) {
	r.calls = append(r.calls, glCall{op: "DeleteBuffer", u0: b})
}

func (r *recordingGLContext) BindBuffer(target uint32, b uint32) {
	r.calls = append(r.calls, glCall{op: "BindBuffer", u0: target, i0: int(b)})
}

func (r *recordingGLContext) BindBufferBase(target uint32, index uint32, b uint32) {
	r.calls = append(r.calls, glCall{op: "BindBufferBase", u0: target, i0: int(index), i1: int(b)})
}

func (r *recordingGLContext) BufferInit(target uint32, size int, usage uint32) {
	r.calls = append(r.calls, glCall{op: "BufferInit", u0: target, size: size, i0: int(usage)})
}

func (r *recordingGLContext) BufferSubData(target uint32, offset int, data []byte) {
	r.calls = append(r.calls, glCall{op: "BufferSubData", u0: target, i0: offset, size: len(data)})
}

func (r *recordingGLContext) UseProgram(p uint32) {
	r.calls = append(r.calls, glCall{op: "UseProgram", u0: p})
}

func (r *recordingGLContext) ActiveTexture(unit uint32) {
	r.calls = append(r.calls, glCall{op: "ActiveTexture", u0: unit})
}

func (r *recordingGLContext) BindTexture(target uint32, tex uint32) {
	r.calls = append(r.calls, glCall{op: "BindTexture", u0: target, i0: int(tex)})
}

func (r *recordingGLContext) Uniform1i(loc int32, v int32) {
	r.calls = append(r.calls, glCall{op: "Uniform1i", i0: int(loc), i1: int(v)})
}

func (r *recordingGLContext) resetCalls() {
	r.calls = r.calls[:0]
}

func TestSetUniformsOrphaningAndCaching(t *testing.T) {
	rec := &recordingGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.state.reset(&g.context); err != nil {
		t.Fatal(err)
	}
	rec.resetCalls()

	// Internal block + 16-byte user block (4 uint32s).
	u16 := make([]uint32, graphics.PreservedUniformDwordCount+4)
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{Internal: 1, User: 10})

	// Initial creation calls BufferInit once per block via newUniformBuffer, then BufferSubData,
	// without a redundant second BufferInit.
	var initCount, subCount int
	for _, c := range rec.calls {
		switch c.op {
		case "BufferInit":
			initCount++
		case "BufferSubData":
			subCount++
		}
	}
	if initCount != 2 || subCount != 2 {
		t.Fatalf("first upload: got BufferInit=%d BufferSubData=%d, want 2, 2 (calls: %v)", initCount, subCount, rec.calls)
	}

	// Same non-zero versions: no uploads at all.
	rec.resetCalls()
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{Internal: 1, User: 10})
	if len(rec.calls) != 0 {
		t.Fatalf("unchanged versions: got %v, want no GL calls", rec.calls)
	}

	// Distinct user version: must orphan the existing UBO, upload data, and re-bind its
	// indexed UBO binding point on desktop GL so drivers that cache backing storage addresses
	// at BindBufferBase (e.g. NVIDIA Linux) sample the freshly orphaned allocation.
	rec.resetCalls()
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{Internal: 1, User: 11})
	var want []glCall
	if orphanBuffers {
		want = append(want, glCall{op: "BufferInit", u0: gl.UNIFORM_BUFFER, size: 16, i0: gl.DYNAMIC_DRAW})
	}
	want = append(want, glCall{op: "BufferSubData", u0: gl.UNIFORM_BUFFER, i0: 0, size: 16})
	if orphanBuffers {
		want = append(want, glCall{op: "BindBufferBase", u0: gl.UNIFORM_BUFFER, i0: 1, i1: int(g.state.uniformBuffers[1])})
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("user rewrite: got %v, want %v", rec.calls, want)
	}

	// Growing the user block to 64 bytes, then writing a 16-byte block, must orphan at the
	// allocated 64-byte buffer size so a subsequent 64-byte write stays within storage bounds,
	// and re-bind the indexed binding point afterward.
	u64 := make([]uint32, graphics.PreservedUniformDwordCount+16)
	g.state.setUniforms(&g.context, u64, graphicsdriver.UniformVersions{Internal: 1, User: 12})
	rec.resetCalls()
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{Internal: 1, User: 13})
	if orphanBuffers {
		wantSmall := []glCall{
			{op: "BufferInit", u0: gl.UNIFORM_BUFFER, size: 64, i0: gl.DYNAMIC_DRAW},
			{op: "BufferSubData", u0: gl.UNIFORM_BUFFER, i0: 0, size: 16},
			{op: "BindBufferBase", u0: gl.UNIFORM_BUFFER, i0: 1, i1: int(g.state.uniformBuffers[1])},
		}
		if !slices.Equal(rec.calls, wantSmall) {
			t.Fatalf("smaller rewrite after grow: got %v, want %v", rec.calls, wantSmall)
		}
	}

	// Version 0 (unknown) must still upload instead of matching a zero cached version.
	g.state.resetLastUniforms()
	rec.resetCalls()
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{})
	subCount = 0
	for _, c := range rec.calls {
		if c.op == "BufferSubData" {
			subCount++
		}
	}
	if subCount != 2 {
		t.Fatalf("version 0 upload: got BufferSubData=%d, want 2 (calls: %v)", subCount, rec.calls)
	}
}

func makeLinkedShader(g *Graphics, p program, samplerLocs [graphics.ShaderSrcImageCount]int32) *Shader {
	s := &Shader{
		graphics:         g,
		p:                p,
		linked:           true,
		samplerLocations: samplerLocs,
	}
	for i := range s.samplerUnits {
		s.samplerUnits[i] = -1
	}
	return s
}

func TestUseProgramPreservesTextureBindings(t *testing.T) {
	rec := &recordingGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.state.reset(&g.context); err != nil {
		t.Fatal(err)
	}

	shaderA := makeLinkedShader(g, 1, [graphics.ShaderSrcImageCount]int32{10, -1, -1, -1})
	shaderNoTex := makeLinkedShader(g, 2, [graphics.ShaderSrcImageCount]int32{-1, -1, -1, -1})
	shaderB := makeLinkedShader(g, 3, [graphics.ShaderSrcImageCount]int32{20, -1, -1, -1})
	shaderMulti := makeLinkedShader(g, 4, [graphics.ShaderSrcImageCount]int32{30, 31, -1, -1})

	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)
	versions := graphicsdriver.UniformVersions{Internal: 1}
	tex1 := [graphics.ShaderSrcImageCount]textureVariable{{valid: true, native: 100}}
	texNone := [graphics.ShaderSrcImageCount]textureVariable{}
	tex12 := [graphics.ShaderSrcImageCount]textureVariable{
		{valid: true, native: 100},
		{valid: true, native: 200},
	}

	// First draw with shaderA + tex1 binds tex1 on TEXTURE0 and sets shaderA's sampler uniform.
	if err := g.useProgram(shaderA, uniforms, versions, tex1); err != nil {
		t.Fatal(err)
	}

	// Switching to a textureless shader and back to shaderA with the same texture must not call
	// ActiveTexture or BindTexture again.
	rec.resetCalls()
	if err := g.useProgram(shaderNoTex, uniforms, versions, texNone); err != nil {
		t.Fatal(err)
	}
	if err := g.useProgram(shaderA, uniforms, versions, tex1); err != nil {
		t.Fatal(err)
	}
	want := []glCall{
		{op: "UseProgram", u0: 2},
		{op: "UseProgram", u0: 1},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("switch through textureless shader: got %v, want %v", rec.calls, want)
	}

	// Switching to shaderB with the same texture must still assign shaderB's sampler uniform,
	// without redundant ActiveTexture or BindTexture calls.
	rec.resetCalls()
	if err := g.useProgram(shaderB, uniforms, versions, tex1); err != nil {
		t.Fatal(err)
	}
	want = []glCall{
		{op: "UseProgram", u0: 3},
		{op: "Uniform1i", i0: 20, i1: 0},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("switch to shaderB with same texture: got %v, want %v", rec.calls, want)
	}

	// Multi-texture draw activates TEXTURE1 for tex2; switching back to shaderA with tex1 must
	// switch back to TEXTURE0 and rebind tex1.
	if err := g.useProgram(shaderMulti, uniforms, versions, tex12); err != nil {
		t.Fatal(err)
	}
	rec.resetCalls()
	if err := g.useProgram(shaderA, uniforms, versions, tex1); err != nil {
		t.Fatal(err)
	}
	want = []glCall{
		{op: "UseProgram", u0: 1},
		{op: "ActiveTexture", u0: gl.TEXTURE0},
		{op: "BindTexture", u0: gl.TEXTURE_2D, i0: 100},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("switch back from multi-texture: got %v, want %v", rec.calls, want)
	}
}

// TestContextResetLoadFunctionsFailureAndRetry verifies that a failed LoadFunctions() is never
// swallowed by sync.Once, blocks GL calls while unloaded, and succeeds cleanly upon retry.
func TestContextResetLoadFunctionsFailureAndRetry(t *testing.T) {
	errNoCtx := errors.New("no current GL context")
	rec := &recordingGLContext{
		loadErr:       errNoCtx,
		maxTexSizeVal: 4096,
	}
	g := newGraphics(rec, color.ColorSpaceSRGB)

	// First attempt fails: no GL calls may execute.
	if err := g.Initialize(); !errors.Is(err, errNoCtx) {
		t.Fatalf("first Initialize() err = %v, want %v", err, errNoCtx)
	}
	if rec.enableCalls != 0 {
		t.Fatalf("GL Enable called %d times after failed LoadFunctions", rec.enableCalls)
	}
	if g.context.loaded || g.initialized {
		t.Fatalf("expected loaded=false initialized=false after failure, got loaded=%v initialized=%v", g.context.loaded, g.initialized)
	}
	if got := g.MaxImageSize(); got != 0 {
		t.Fatalf("MaxImageSize() while unloaded = %d, want 0", got)
	}

	// Second attempt with LoadFunctions still failing must STILL return error and not issue GL calls.
	if err := g.Initialize(); !errors.Is(err, errNoCtx) {
		t.Fatalf("second Initialize() err = %v, want %v", err, errNoCtx)
	}
	if rec.enableCalls != 0 {
		t.Fatalf("GL Enable called %d times after second failed LoadFunctions", rec.enableCalls)
	}
	if rec.loadCalls != 2 {
		t.Fatalf("loadCalls = %d, want 2", rec.loadCalls)
	}

	// Context becomes valid: third attempt succeeds.
	rec.loadErr = nil
	if err := g.Initialize(); err != nil {
		t.Fatalf("third Initialize() failed: %v", err)
	}
	if !g.context.loaded || !g.initialized || g.context.loadErr != nil {
		t.Fatalf("expected loaded=true initialized=true loadErr=nil, got loaded=%v initialized=%v loadErr=%v", g.context.loaded, g.initialized, g.context.loadErr)
	}
	if rec.enableCalls == 0 {
		t.Fatal("expected GL Enable to be called after successful LoadFunctions")
	}
	if got := g.MaxImageSize(); got != 4096 {
		t.Fatalf("MaxImageSize() = %d, want 4096", got)
	}

	// Subsequent Reset() makes the drawing context current, reloads GL function pointers for the
	// current context, and refreshes cached maxTextureSize.
	drawCtx := &fakeDrawingContext{}
	g.drawingContext = drawCtx
	rec.maxTexSizeVal = 8192
	if err := g.Reset(); err != nil {
		t.Fatalf("Reset() failed: %v", err)
	}
	if drawCtx.makeCurrentCalls != 1 {
		t.Fatalf("MakeContextCurrent calls on Reset() = %d, want 1", drawCtx.makeCurrentCalls)
	}
	if rec.loadCalls != 4 {
		t.Fatalf("loadCalls after Reset() = %d, want 4 (reloaded on Reset)", rec.loadCalls)
	}
	if got := g.MaxImageSize(); got != 8192 {
		t.Fatalf("MaxImageSize() after Reset() = %d, want 8192", got)
	}

	// Reset() failing MakeContextCurrent must mark initialized=false without reloading or calling GL.
	errMakeCurrent := errors.New("make context current failed")
	g.drawingContext = failingDrawingContext{err: errMakeCurrent}
	enableBefore := rec.enableCalls
	if err := g.Reset(); !errors.Is(err, errMakeCurrent) {
		t.Fatalf("Reset() with failing MakeContextCurrent err = %v, want %v", err, errMakeCurrent)
	}
	if g.initialized {
		t.Fatal("g.initialized = true after failed Reset(), want false")
	}
	if rec.loadCalls != 4 {
		t.Fatalf("loadCalls after failed MakeContextCurrent = %d, want 4", rec.loadCalls)
	}
	if rec.enableCalls != enableBefore {
		t.Fatalf("GL Enable called after failed MakeContextCurrent: got %d, want %d", rec.enableCalls, enableBefore)
	}
}

type failingDrawingContext struct{ err error }

func (c failingDrawingContext) MakeContextCurrent() error { return c.err }

// TestImageAndShaderDisposeIdempotent verifies that double Dispose() on Image and Shader
// deletes each underlying GL resource at most once and zeroes all handles.
func TestImageAndShaderDisposeIdempotent(t *testing.T) {
	rec := &recordingGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.Initialize(); err != nil {
		t.Fatal(err)
	}
	rec.resetCalls()

	img := &Image{
		graphics:     g,
		texture:      11,
		depthTexture: 12,
		framebuffer:  &framebuffer{native: 13},
		hasDepth:     true,
	}
	img.Dispose()
	img.Dispose()

	wantImg := []glCall{
		{op: "DeleteFramebuffer", u0: 13},
		{op: "DeleteTexture", u0: 12},
		{op: "DeleteTexture", u0: 11},
	}
	if !slices.Equal(rec.calls, wantImg) {
		t.Fatalf("double Image.Dispose() calls = %v, want %v", rec.calls, wantImg)
	}

	rec.resetCalls()
	sh := &Shader{
		graphics:   g,
		p:          21,
		fs:         22,
		vertex:     &vertexShader{shader: 23},
		ownsVertex: true,
	}
	sh.Dispose()
	sh.Dispose()

	wantSh := []glCall{
		{op: "DeleteShader", u0: 22},
		{op: "DeleteShader", u0: 23},
		{op: "DeleteProgram", u0: 21},
	}
	if !slices.Equal(rec.calls, wantSh) {
		t.Fatalf("double Shader.Dispose() calls = %v, want %v", rec.calls, wantSh)
	}
}

// TestContextResetPreservesScreenFramebuffer verifies go_opengl-B3: screenFramebuffer is captured
// once per drawing context (reset on SetDrawingContext), rebound on context.reset(), and never
// overwritten by a currently bound offscreen FBO during Reset().
func TestContextResetPreservesScreenFramebuffer(t *testing.T) {
	rec := &recordingGLContext{boundFramebuffer: 7}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if g.context.screenFramebuffer != 7 {
		t.Fatalf("initial screenFramebuffer = %d, want 7", g.context.screenFramebuffer)
	}
	if g.context.lastFramebuffer != 7 {
		t.Fatalf("initial lastFramebuffer = %d, want 7", g.context.lastFramebuffer)
	}

	// Simulate an offscreen FBO (42) remaining bound when Reset() runs on a live context.
	rec.nextFramebuffer = 41
	offscreenFB, err := g.context.newFramebuffer(100, 0, 64, 64)
	if err != nil {
		t.Fatalf("newFramebuffer: %v", err)
	}
	if offscreenFB.native != 42 || rec.boundFramebuffer != 42 {
		t.Fatalf("offscreenFB=%d bound=%d, want 42, 42", offscreenFB.native, rec.boundFramebuffer)
	}

	rec.resetCalls()
	if err := g.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if g.context.screenFramebuffer != 7 {
		t.Fatalf("screenFramebuffer after Reset = %d, want 7 (must not be overwritten by offscreen FBO 42)", g.context.screenFramebuffer)
	}
	if g.context.lastFramebuffer != 7 || rec.boundFramebuffer != 7 {
		t.Fatalf("lastFramebuffer=%d boundFramebuffer=%d after Reset, want 7, 7", g.context.lastFramebuffer, rec.boundFramebuffer)
	}

	// Screen framebuffer helper must target 7, not 42.
	if sfb := g.context.newScreenFramebuffer(320, 240); sfb.native != 7 {
		t.Fatalf("newScreenFramebuffer().native = %d, want 7", sfb.native)
	}

	// Deleting the offscreen FBO must not be skipped (no leak).
	rec.resetCalls()
	g.context.deleteFramebuffer(offscreenFB.native)
	wantDel := []glCall{{op: "DeleteFramebuffer", u0: 42}}
	if !slices.Equal(rec.calls, wantDel) {
		t.Fatalf("deleteFramebuffer(42) calls = %v, want %v", rec.calls, wantDel)
	}

	// Switching the drawing context via SetDrawingContext resets capture for the new context.
	rec.boundFramebuffer = 9
	g.SetDrawingContext(&fakeDrawingContext{})
	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize on new drawing context: %v", err)
	}
	if g.context.screenFramebuffer != 9 || g.context.lastFramebuffer != 9 {
		t.Fatalf("after SetDrawingContext+Initialize: screenFramebuffer=%d lastFramebuffer=%d, want 9, 9",
			g.context.screenFramebuffer, g.context.lastFramebuffer)
	}
}

// TestStateResetDeletesSharedVertexShaders verifies go_opengl-B7: openGLState.reset deletes cached
// shared vertex shader objects before dropping the map.
func TestStateResetDeletesSharedVertexShaders(t *testing.T) {
	rec := &recordingGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.Initialize(); err != nil {
		t.Fatal(err)
	}
	g.state.vertexShaders = map[int]*vertexShader{
		0: {shader: 31},
		1: {shader: 32},
		2: {shader: 0},
	}

	rec.resetCalls()
	if err := g.state.reset(&g.context); err != nil {
		t.Fatal(err)
	}
	if g.state.vertexShaders != nil {
		t.Fatalf("vertexShaders = %v, want nil", g.state.vertexShaders)
	}
	var deleted []uint32
	for _, c := range rec.calls {
		if c.op == "DeleteShader" {
			deleted = append(deleted, c.u0)
		}
	}
	slices.Sort(deleted)
	if !slices.Equal(deleted, []uint32{31, 32}) {
		t.Fatalf("deleted shared vertex shaders = %v, want [31 32]", deleted)
	}
}
