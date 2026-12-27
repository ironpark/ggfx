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
	"image"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
	"github.com/ironpark/ggfx/internal/recent"
)

type glCall struct {
	op   string
	u0   uint32
	u1   uint32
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
	uboAlignVal   int
	isES          bool

	boundFramebuffer uint32
	nextFramebuffer  uint32
	createFBOZero    bool
	linkStatusFail   bool
}

func (r *recordingGLContext) LoadFunctions() error {
	r.loadCalls++
	return r.loadErr
}
func (r *recordingGLContext) IsES() bool       { return r.isES }
func (r *recordingGLContext) GetError() uint32 { return gl.NO_ERROR }

func (r *recordingGLContext) Enable(cap uint32) {
	r.enableCalls++
	r.calls = append(r.calls, glCall{op: "Enable", u0: cap})
}
func (r *recordingGLContext) Disable(cap uint32) {
	r.calls = append(r.calls, glCall{op: "Disable", u0: cap})
}
func (r *recordingGLContext) DepthMask(flag bool) {
	v := 0
	if flag {
		v = 1
	}
	r.calls = append(r.calls, glCall{op: "DepthMask", i0: v})
}
func (r *recordingGLContext) ClearDepthf(float32) {
	r.calls = append(r.calls, glCall{op: "ClearDepthf"})
}
func (r *recordingGLContext) Clear(mask uint32) {
	r.calls = append(r.calls, glCall{op: "Clear", u0: mask})
}
func (r *recordingGLContext) BlendFuncSeparate(srcRGB, dstRGB, srcA, dstA uint32) {
	r.calls = append(r.calls, glCall{op: "BlendFuncSeparate", u0: srcRGB, u1: dstRGB, i0: int(srcA), i1: int(dstA)})
}
func (r *recordingGLContext) BlendEquationSeparate(modeRGB, modeA uint32) {
	r.calls = append(r.calls, glCall{op: "BlendEquationSeparate", u0: modeRGB, u1: modeA})
}
func (r *recordingGLContext) GetInteger(pname uint32) int {
	switch pname {
	case gl.MAX_TEXTURE_SIZE:
		return r.maxTexSizeVal
	case gl.FRAMEBUFFER_BINDING:
		return int(r.boundFramebuffer)
	case gl.UNIFORM_BUFFER_OFFSET_ALIGNMENT:
		return r.uboAlignVal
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
	r.calls = append(r.calls, glCall{op: "BindBufferBase", u0: target, u1: b, i0: int(index), i1: int(b)})
}

func (r *recordingGLContext) BindBufferRange(target uint32, index uint32, b uint32, offset int, size int) {
	r.calls = append(r.calls, glCall{op: "BindBufferRange", u0: target, u1: b, i0: int(index), i1: offset, size: size})
}

func (r *recordingGLContext) PixelStorei(pname uint32, param int32) {
	r.calls = append(r.calls, glCall{op: "PixelStorei", u0: pname, i0: int(param)})
}

func (r *recordingGLContext) ReadPixels(dst []byte, x, y, width, height int32, format, xtype uint32) {
	r.calls = append(r.calls, glCall{op: "ReadPixels", u0: format, i0: int(x), i1: int(y), size: len(dst)})
}

func (r *recordingGLContext) TexSubImage2D(target uint32, level, xoffset, yoffset, width, height int32, format, xtype uint32, pixels []byte) {
	r.calls = append(r.calls, glCall{op: "TexSubImage2D", u0: format, size: len(pixels)})
}

func (r *recordingGLContext) Finish() {
	r.calls = append(r.calls, glCall{op: "Finish"})
}

func (r *recordingGLContext) Flush() {
	r.calls = append(r.calls, glCall{op: "Flush"})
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
	rec := &recordingGLContext{uboAlignVal: 256}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.state.reset(&g.context); err != nil {
		t.Fatal(err)
	}
	rec.resetCalls()

	// Internal block + 16-byte user block (4 uint32s).
	internalSize := graphics.PreservedUniformDwordCount * 4
	internalAligned := alignUp(internalSize, 256)
	u16 := make([]uint32, graphics.PreservedUniformDwordCount+4)
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{Internal: 1, User: 10})

	// Initial creation allocates one ring UBO (CreateBuffer + BindBuffer + BufferInit),
	// uploads both blocks at aligned offsets, and binds each with BindBufferRange.
	ubo := uint32(g.state.uniformBuffer)
	wantFirst := []glCall{
		{op: "CreateBuffer", u0: ubo},
		{op: "BindBuffer", u0: gl.UNIFORM_BUFFER, i0: int(ubo)},
		{op: "BufferInit", u0: gl.UNIFORM_BUFFER, i0: gl.DYNAMIC_DRAW, size: minUniformBufferBytes},
		{op: "BufferSubData", u0: gl.UNIFORM_BUFFER, i0: 0, size: internalSize},
		{op: "BindBufferRange", u0: gl.UNIFORM_BUFFER, u1: ubo, i0: int(graphicsdriver.GLInternalUniformBlockBinding), i1: 0, size: internalSize},
		{op: "BufferSubData", u0: gl.UNIFORM_BUFFER, i0: internalAligned, size: 16},
		{op: "BindBufferRange", u0: gl.UNIFORM_BUFFER, u1: ubo, i0: int(graphicsdriver.GLUserUniformBlockBinding), i1: internalAligned, size: 16},
	}
	if !slices.Equal(rec.calls, wantFirst) {
		t.Fatalf("first upload:\n got: %v\nwant: %v", rec.calls, wantFirst)
	}

	// Same non-zero versions: no GL calls at all.
	rec.resetCalls()
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{Internal: 1, User: 10})
	if len(rec.calls) != 0 {
		t.Fatalf("unchanged versions: got %v, want no GL calls", rec.calls)
	}

	// Distinct user version: appends at next aligned offset in the ring with NO BufferInit
	// and only rebinds the user block via BindBufferRange (leaving internal binding untouched).
	nextOff := internalAligned + 256
	rec.resetCalls()
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{Internal: 1, User: 11})
	wantUser := []glCall{
		{op: "BufferSubData", u0: gl.UNIFORM_BUFFER, i0: nextOff, size: 16},
		{op: "BindBufferRange", u0: gl.UNIFORM_BUFFER, u1: ubo, i0: int(graphicsdriver.GLUserUniformBlockBinding), i1: nextOff, size: 16},
	}
	if !slices.Equal(rec.calls, wantUser) {
		t.Fatalf("user rewrite:\n got: %v\nwant: %v", rec.calls, wantUser)
	}

	// Larger 64-byte user block still appends cleanly at the next aligned offset without orphaning.
	u64 := make([]uint32, graphics.PreservedUniformDwordCount+16)
	nextOff += 256
	rec.resetCalls()
	g.state.setUniforms(&g.context, u64, graphicsdriver.UniformVersions{Internal: 1, User: 12})
	want64 := []glCall{
		{op: "BufferSubData", u0: gl.UNIFORM_BUFFER, i0: nextOff, size: 64},
		{op: "BindBufferRange", u0: gl.UNIFORM_BUFFER, u1: ubo, i0: int(graphicsdriver.GLUserUniformBlockBinding), i1: nextOff, size: 64},
	}
	if !slices.Equal(rec.calls, want64) {
		t.Fatalf("64-byte user update:\n got: %v\nwant: %v", rec.calls, want64)
	}

	// Version 0 (unknown) must still upload both blocks into fresh aligned ring slots.
	g.state.resetLastUniforms()
	rec.resetCalls()
	g.state.setUniforms(&g.context, u16, graphicsdriver.UniformVersions{})
	var subCount, rangeCount int
	for _, c := range rec.calls {
		switch c.op {
		case "BufferSubData":
			subCount++
		case "BindBufferRange":
			rangeCount++
		}
	}
	if subCount != 2 || rangeCount != 2 {
		t.Fatalf("version 0 upload: got BufferSubData=%d BindBufferRange=%d, want 2, 2 (calls: %v)", subCount, rangeCount, rec.calls)
	}
}

// TestSetUniformsRingAlignmentWraparoundAndShrink verifies go_opengl-O3: offset alignment
// (including default fallback and non-power-of-two), ring wraparound rebinding unchanged blocks,
// frame boundary orphaning, and recent.Peak auto-shrinking.
func TestSetUniformsRingAlignmentWraparoundAndShrink(t *testing.T) {
	// 1. Default alignment fallback (GetInteger returning 0 -> 256) and custom/non-POT alignment.
	for _, tc := range []struct {
		query int
		want  int
	}{
		{query: 0, want: 256},
		{query: 64, want: 64},
		{query: 48, want: 48},
	} {
		rec := &recordingGLContext{uboAlignVal: tc.query}
		g := newGraphics(rec, color.ColorSpaceSRGB)
		if err := g.state.reset(&g.context); err != nil {
			t.Fatal(err)
		}
		if g.context.uniformBufferOffsetAlignment != tc.want {
			t.Fatalf("align query=%d: got %d, want %d", tc.query, g.context.uniformBufferOffsetAlignment, tc.want)
		}
		u := make([]uint32, graphics.PreservedUniformDwordCount+5) // 20 bytes
		rec.resetCalls()
		for v := uint64(1); v <= 5; v++ {
			g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: v, User: v + 100})
		}
		for _, c := range rec.calls {
			if c.op == "BindBufferRange" {
				if c.i1%tc.want != 0 {
					t.Fatalf("align=%d: BindBufferRange offset=%d not aligned", tc.want, c.i1)
				}
				if c.i1+c.size > g.state.uniformBufferSizeInBytes {
					t.Fatalf("align=%d: range [%d, %d) exceeds buffer size %d", tc.want, c.i1, c.i1+c.size, g.state.uniformBufferSizeInBytes)
				}
			}
		}
	}

	// 2. Wraparound must re-upload and re-bind unchanged blocks in the new/orphaned ring pass,
	// and recent.Peak must shrink the ring back down after a spike ages out.
	rec := &recordingGLContext{uboAlignVal: 256}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.state.reset(&g.context); err != nil {
		t.Fatal(err)
	}
	u := make([]uint32, graphics.PreservedUniformDwordCount+16)
	// First upload sets internal=1, user=1.
	g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: 1, User: 1})
	initialCap := g.state.uniformBufferSizeInBytes

	// Keep internal=1 constant while updating user version enough times to overflow initialCap,
	// and verify wraparound rebinds both blocks; then grow past ShrinkFactor*minUniformBufferBytes
	// so aging out exercises automatic shrinking back to minUniformBufferBytes.
	v := uint64(2)
	for g.state.uniformBufferSizeInBytes == initialCap {
		rec.resetCalls()
		g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: 1, User: v})
		v++
		if v > 1000 {
			t.Fatal("ring UBO did not wrap/grow within 1000 draws")
		}
	}
	// On the wrap/grow draw, BOTH internal (binding 0, even though version 1 was unchanged) and
	// user (binding 1) must have been re-bound via BindBufferRange starting at offset 0.
	var sawInternalAt0, sawUser bool
	for _, c := range rec.calls {
		if c.op == "BindBufferRange" {
			if c.i0 == int(graphicsdriver.GLInternalUniformBlockBinding) && c.i1 == 0 {
				sawInternalAt0 = true
			}
			if c.i0 == int(graphicsdriver.GLUserUniformBlockBinding) && c.i1 > 0 {
				sawUser = true
			}
		}
	}
	if !sawInternalAt0 || !sawUser {
		t.Fatalf("wraparound draw must rebind both internal@0 and user; calls=%v", rec.calls)
	}
	// Continue growing past recent.ShrinkFactor * minUniformBufferBytes (256 KiB) to test auto-shrink.
	for g.state.uniformBufferSizeInBytes <= recent.ShrinkFactor*minUniformBufferBytes {
		g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: 1, User: v})
		v++
		if v > 4000 {
			t.Fatal("ring UBO did not grow past ShrinkFactor*minUniformBufferBytes")
		}
	}
	grownCap := g.state.uniformBufferSizeInBytes
	if grownCap <= initialCap {
		t.Fatalf("expected ring growth: grownCap=%d initialCap=%d", grownCap, initialCap)
	}

	// End frame and verify frame-start reset orphans once on desktop without reallocating while peak is recent.
	g.state.endUniformFrame()
	rec.resetCalls()
	g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: 2, User: v})
	if g.state.uniformBufferSizeInBytes != grownCap {
		t.Fatalf("immediate next frame shrank prematurely: got %d, want %d", g.state.uniformBufferSizeInBytes, grownCap)
	}
	var frameStartInits int
	for _, c := range rec.calls {
		if c.op == "BufferInit" {
			frameStartInits++
		}
	}
	if orphanBuffers && frameStartInits != 1 {
		t.Fatalf("frame-start orphan BufferInit count = %d, want 1 (calls=%v)", frameStartInits, rec.calls)
	}

	// Advance frame clock past recent.Window so spike ages out; next frame shrinks back to minUniformBufferBytes.
	g.state.endUniformFrame()
	recent.AdvanceBy(3 * recent.Window)
	g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: 3, User: v + 1})
	if g.state.uniformBufferSizeInBytes != minUniformBufferBytes {
		t.Fatalf("after aging out, ring UBO size = %d, want %d", g.state.uniformBufferSizeInBytes, minUniformBufferBytes)
	}

	// Frame start with unchanged uniforms must not reset offset back to 0 mid-frame when a
	// second draw in the same frame updates uniforms.
	g.state.endUniformFrame()
	offBefore := g.state.uniformBufferOffset
	rec.resetCalls()
	g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: 3, User: v + 1})
	if len(rec.calls) != 0 {
		t.Fatalf("unchanged frame-start draw calls = %v, want none", rec.calls)
	}
	g.state.setUniforms(&g.context, u, graphicsdriver.UniformVersions{Internal: 3, User: v + 2})
	if g.state.uniformBufferOffset <= offBefore {
		t.Fatalf("subsequent dirty draw after unchanged frame-start draw overwrote offset: before=%d after=%d", offBefore, g.state.uniformBufferOffset)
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

	// Multi-texture draw activates TEXTURE1 for tex2 while tex1 remains cached on TEXTURE0.
	if err := g.useProgram(shaderMulti, uniforms, versions, tex12); err != nil {
		t.Fatal(err)
	}

	// Consecutive multi-texture draw with the same textures must emit zero ActiveTexture or BindTexture calls.
	rec.resetCalls()
	if err := g.useProgram(shaderMulti, uniforms, versions, tex12); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("repeated multi-texture draw: got %v, want no GL calls", rec.calls)
	}

	// Switching back to shaderA with tex1 must NOT call ActiveTexture or BindTexture because tex1
	// is still bound on TEXTURE0 (per-unit cache, go_opengl-O1).
	rec.resetCalls()
	if err := g.useProgram(shaderA, uniforms, versions, tex1); err != nil {
		t.Fatal(err)
	}
	want = []glCall{
		{op: "UseProgram", u0: 1},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("switch back from multi-texture: got %v, want %v", rec.calls, want)
	}

	// Drawing shaderA with a different texture on unit 0 switches activeTexture to TEXTURE0 and
	// binds the new texture without disturbing unit 1's cached binding.
	tex3 := [graphics.ShaderSrcImageCount]textureVariable{{valid: true, native: 300}}
	rec.resetCalls()
	if err := g.useProgram(shaderA, uniforms, versions, tex3); err != nil {
		t.Fatal(err)
	}
	want = []glCall{
		{op: "ActiveTexture", u0: gl.TEXTURE0},
		{op: "BindTexture", u0: gl.TEXTURE_2D, i0: 300},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("bind new texture on unit 0: got %v, want %v", rec.calls, want)
	}

	// Back to multi-texture with [tex3, tex2]: unit 0 has tex3, unit 1 STILL has tex2 -> only UseProgram!
	tex32 := [graphics.ShaderSrcImageCount]textureVariable{
		{valid: true, native: 300},
		{valid: true, native: 200},
	}
	rec.resetCalls()
	if err := g.useProgram(shaderMulti, uniforms, versions, tex32); err != nil {
		t.Fatal(err)
	}
	want = []glCall{
		{op: "UseProgram", u0: 4},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("unit 1 preserved across unit 0 rebind: got %v, want %v", rec.calls, want)
	}

	// Deleting tex2 invalidates unit 1, so rebinding tex2 (e.g. reused GL ID) emits ActiveTexture+BindTexture.
	g.context.deleteTexture(200)
	rec.resetCalls()
	if err := g.useProgram(shaderMulti, uniforms, versions, tex32); err != nil {
		t.Fatal(err)
	}
	want = []glCall{
		{op: "ActiveTexture", u0: gl.TEXTURE0 + 1},
		{op: "BindTexture", u0: gl.TEXTURE_2D, i0: 200},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("rebind after deleteTexture: got %v, want %v", rec.calls, want)
	}

	// bindTexture (used by WritePixels/newTexture) operates on activeTexture (unit 1) and
	// invalidates unit 1's prior binding so the next draw rebinds tex2.
	g.context.bindTexture(400)
	rec.resetCalls()
	if err := g.useProgram(shaderMulti, uniforms, versions, tex32); err != nil {
		t.Fatal(err)
	}
	want = []glCall{
		{op: "BindTexture", u0: gl.TEXTURE_2D, i0: 200},
	}
	if !slices.Equal(rec.calls, want) {
		t.Fatalf("rebind after bindTexture on active unit 1: got %v, want %v", rec.calls, want)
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

// TestSetViewportCachesScreenFramebuffer verifies go_opengl-O5.
func TestSetViewportCachesScreenFramebuffer(t *testing.T) {
	rec := &recordingGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.Initialize(); err != nil {
		t.Fatal(err)
	}

	sfb := g.context.newScreenFramebuffer(800, 600)
	rec.resetCalls()
	g.context.setViewport(sfb)
	g.context.setViewport(sfb)
	g.context.setViewport(sfb)

	var vpCalls []glCall
	for _, c := range rec.calls {
		if c.op == "Viewport" {
			vpCalls = append(vpCalls, c)
		}
	}
	wantVP := []glCall{{op: "Viewport", i0: 800, i1: 600}}
	if !slices.Equal(vpCalls, wantVP) {
		t.Fatalf("repeated screen setViewport calls = %v, want %v", vpCalls, wantVP)
	}

	// Resized screen framebuffer updates viewport once.
	sfb2 := g.context.newScreenFramebuffer(1024, 768)
	rec.resetCalls()
	g.context.setViewport(sfb2)
	g.context.setViewport(sfb2)
	vpCalls = nil
	for _, c := range rec.calls {
		if c.op == "Viewport" {
			vpCalls = append(vpCalls, c)
		}
	}
	wantVP = []glCall{{op: "Viewport", i0: 1024, i1: 768}}
	if !slices.Equal(vpCalls, wantVP) {
		t.Fatalf("resized screen setViewport calls = %v, want %v", vpCalls, wantVP)
	}

	// Reset invalidates viewport cache.
	if err := g.context.reset(); err != nil {
		t.Fatal(err)
	}
	rec.resetCalls()
	g.context.setViewport(sfb2)
	vpCalls = nil
	for _, c := range rec.calls {
		if c.op == "Viewport" {
			vpCalls = append(vpCalls, c)
		}
	}
	if !slices.Equal(vpCalls, wantVP) {
		t.Fatalf("post-reset setViewport calls = %v, want %v", vpCalls, wantVP)
	}
}

// TestBlendAndRenderStateIndependentDiffing verifies go_opengl-O7.
func TestBlendAndRenderStateIndependentDiffing(t *testing.T) {
	rec := &recordingGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)

	// reset() must emit both BlendFuncSeparate and BlendEquationSeparate for BlendSourceOver
	// even though zero Blend{} already has BlendOperationAdd == 0.
	if err := g.context.reset(); err != nil {
		t.Fatal(err)
	}
	var funcCalls, eqCalls int
	for _, c := range rec.calls {
		switch c.op {
		case "BlendFuncSeparate":
			funcCalls++
		case "BlendEquationSeparate":
			eqCalls++
		}
	}
	if funcCalls != 1 || eqCalls != 1 {
		t.Fatalf("after reset(): BlendFuncSeparate=%d BlendEquationSeparate=%d, want 1, 1", funcCalls, eqCalls)
	}

	// Changing factors only (all standard blends use BlendOperationAdd) skips BlendEquationSeparate.
	rec.resetCalls()
	g.context.blend(graphicsdriver.BlendCopy)
	g.context.blend(graphicsdriver.BlendLighter)
	funcCalls, eqCalls = 0, 0
	for _, c := range rec.calls {
		switch c.op {
		case "BlendFuncSeparate":
			funcCalls++
		case "BlendEquationSeparate":
			eqCalls++
		}
	}
	if funcCalls != 2 || eqCalls != 0 {
		t.Fatalf("factor-only blend transitions: BlendFuncSeparate=%d BlendEquationSeparate=%d, want 2, 0", funcCalls, eqCalls)
	}

	// Changing operation only skips BlendFuncSeparate.
	subBlend := graphicsdriver.BlendLighter
	subBlend.BlendOperationRGB = graphicsdriver.BlendOperationSubtract
	rec.resetCalls()
	g.context.blend(subBlend)
	funcCalls, eqCalls = 0, 0
	for _, c := range rec.calls {
		switch c.op {
		case "BlendFuncSeparate":
			funcCalls++
		case "BlendEquationSeparate":
			eqCalls++
		}
	}
	if funcCalls != 0 || eqCalls != 1 {
		t.Fatalf("op-only blend transition: BlendFuncSeparate=%d BlendEquationSeparate=%d, want 0, 1", funcCalls, eqCalls)
	}

	// setRenderState diffs depth vs cull independently, and clearDepth invalidates only depth.
	rs0 := graphicsdriver.RenderState{DepthTest: graphicsdriver.DepthLess, DepthWrite: true, CullMode: graphicsdriver.CullBack}
	g.context.setRenderState(rs0, true, false, true)

	// Change CullMode only: no depth GL calls.
	rec.resetCalls()
	rsCullOnly := rs0
	rsCullOnly.CullMode = graphicsdriver.CullFront
	g.context.setRenderState(rsCullOnly, true, false, true)
	for _, c := range rec.calls {
		if c.op == "DepthFunc" || c.op == "DepthMask" || (c.op == "Enable" && c.u0 == gl.DEPTH_TEST) || (c.op == "Disable" && c.u0 == gl.DEPTH_TEST) {
			t.Fatalf("cull-only transition emitted depth call: %v (all=%v)", c, rec.calls)
		}
	}

	// Change DepthWrite only: no cull GL calls.
	rec.resetCalls()
	rsDepthOnly := rsCullOnly
	rsDepthOnly.DepthWrite = false
	g.context.setRenderState(rsDepthOnly, true, false, true)
	for _, c := range rec.calls {
		if c.op == "CullFace" || (c.op == "Enable" && c.u0 == gl.CULL_FACE) || (c.op == "Disable" && c.u0 == gl.CULL_FACE) {
			t.Fatalf("depth-only transition emitted cull call: %v (all=%v)", c, rec.calls)
		}
	}

	// clearDepth invalidates only depth, leaving cull cached.
	fb := &framebuffer{native: 5, viewportWidth: 64, viewportHeight: 64}
	g.context.clearDepth(fb, 1.0, image.Rect(0, 0, 64, 64), false)
	rec.resetCalls()
	g.context.setRenderState(rsDepthOnly, true, false, true)
	var sawDepth, sawCull bool
	for _, c := range rec.calls {
		switch {
		case c.op == "DepthFunc" || c.op == "DepthMask" || ((c.op == "Enable" || c.op == "Disable") && c.u0 == gl.DEPTH_TEST):
			sawDepth = true
		case c.op == "CullFace" || ((c.op == "Enable" || c.op == "Disable") && c.u0 == gl.CULL_FACE):
			sawCull = true
		}
	}
	if !sawDepth || sawCull {
		t.Fatalf("after clearDepth, setRenderState sawDepth=%v sawCull=%v (calls=%v), want true, false", sawDepth, sawCull, rec.calls)
	}
}

// TestReadPixelsHoistsBindAndPackAlignmentNoFlush verifies go_opengl-O6.
func TestReadPixelsHoistsBindAndPackAlignmentNoFlush(t *testing.T) {
	t.Run("desktop_a8_multi_region", func(t *testing.T) {
		rec := &recordingGLContext{}
		g := newGraphics(rec, color.ColorSpaceSRGB)
		if err := g.Initialize(); err != nil {
			t.Fatal(err)
		}
		img := &Image{
			graphics: g,
			texture:  10,
			width:    16,
			height:   16,
			format:   graphicsdriver.PixelFormatA8,
		}
		args := []graphicsdriver.PixelsArgs{
			{Pixels: make([]byte, 4*4), Region: image.Rect(0, 0, 4, 4)},
			{Pixels: make([]byte, 2*3), Region: image.Rect(4, 4, 6, 7)},
			{Pixels: make([]byte, 0), Region: image.Rect(0, 0, 0, 0)},
		}
		rec.resetCalls()
		if err := img.ReadPixels(args); err != nil {
			t.Fatalf("ReadPixels: %v", err)
		}
		var flushCount, pack1, pack4, readCount int
		for _, c := range rec.calls {
			switch c.op {
			case "Flush":
				flushCount++
			case "PixelStorei":
				if c.u0 == gl.PACK_ALIGNMENT && c.i0 == 1 {
					pack1++
				} else if c.u0 == gl.PACK_ALIGNMENT && c.i0 == 4 {
					pack4++
				}
			case "ReadPixels":
				readCount++
			}
		}
		if flushCount != 0 || pack1 != 1 || pack4 != 1 || readCount != 2 {
			t.Fatalf("desktop A8 ReadPixels: flush=%d pack1=%d pack4=%d read=%d, want 0, 1, 1, 2 (calls=%v)",
				flushCount, pack1, pack4, readCount, rec.calls)
		}
	})

	t.Run("validates_all_args_upfront_and_skips_empty", func(t *testing.T) {
		rec := &recordingGLContext{}
		g := newGraphics(rec, color.ColorSpaceSRGB)
		if err := g.Initialize(); err != nil {
			t.Fatal(err)
		}
		img := &Image{
			graphics: g,
			texture:  11,
			width:    16,
			height:   16,
			format:   graphicsdriver.PixelFormatRGBA8,
		}

		// Empty args or empty regions perform zero GL calls (no FBO creation).
		rec.resetCalls()
		if err := img.ReadPixels(nil); err != nil {
			t.Fatalf("ReadPixels(nil): %v", err)
		}
		if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: nil, Region: image.Rect(0, 0, 0, 0)}}); err != nil {
			t.Fatalf("ReadPixels(empty region): %v", err)
		}
		if len(rec.calls) != 0 || img.framebuffer != nil {
			t.Fatalf("empty ReadPixels emitted calls=%v fbo=%v, want none", rec.calls, img.framebuffer)
		}

		// Second arg has wrong buffer length: must fail before creating FBO or issuing ReadPixels for arg 0.
		badArgs := []graphicsdriver.PixelsArgs{
			{Pixels: make([]byte, 4*2*2), Region: image.Rect(0, 0, 2, 2)},
			{Pixels: make([]byte, 3), Region: image.Rect(2, 2, 4, 4)},
		}
		rec.resetCalls()
		if err := img.ReadPixels(badArgs); err == nil {
			t.Fatal("expected error for mismatched buffer length in second arg")
		}
		if len(rec.calls) != 0 {
			t.Fatalf("failed upfront validation emitted GL calls: %v", rec.calls)
		}
	})

	t.Run("es_a8_multi_region_no_flush_no_pack_alignment", func(t *testing.T) {
		rec := &recordingGLContext{isES: true}
		g := newGraphics(rec, color.ColorSpaceSRGB)
		if err := g.Initialize(); err != nil {
			t.Fatal(err)
		}
		img := &Image{
			graphics: g,
			texture:  12,
			width:    16,
			height:   16,
			format:   graphicsdriver.PixelFormatA8,
		}
		args := []graphicsdriver.PixelsArgs{
			{Pixels: make([]byte, 2*2), Region: image.Rect(0, 0, 2, 2)},
			{Pixels: make([]byte, 3*2), Region: image.Rect(2, 2, 5, 4)},
		}
		rec.resetCalls()
		if err := img.ReadPixels(args); err != nil {
			t.Fatalf("ReadPixels(ES A8): %v", err)
		}
		var flushCount, packCount, rgbaReads int
		for _, c := range rec.calls {
			switch c.op {
			case "Flush":
				flushCount++
			case "PixelStorei":
				packCount++
			case "ReadPixels":
				if c.u0 == gl.RGBA {
					rgbaReads++
				}
			}
		}
		if flushCount != 0 || packCount != 0 || rgbaReads != 2 {
			t.Fatalf("ES A8 ReadPixels: flush=%d pack=%d rgbaReads=%d, want 0, 0, 2", flushCount, packCount, rgbaReads)
		}
	})
}

// TestWritePixelsPerImageFinishGen verifies go_opengl-O2.
func TestWritePixelsPerImageFinishGen(t *testing.T) {
	rec := &recordingGLContext{}
	g := newGraphics(rec, color.ColorSpaceSRGB)
	if err := g.Initialize(); err != nil {
		t.Fatal(err)
	}

	srcA := &Image{graphics: g, texture: 101, width: 8, height: 8, format: graphicsdriver.PixelFormatRGBA8}
	dstB := &Image{graphics: g, texture: 102, width: 8, height: 8, format: graphicsdriver.PixelFormatRGBA8}
	untouchedC := &Image{graphics: g, texture: 103, width: 8, height: 8, format: graphicsdriver.PixelFormatRGBA8}

	sh := makeLinkedShader(g, 1, [graphics.ShaderSrcImageCount]int32{0, -1, -1, -1})
	sh.desc = &graphicsdriver.ShaderDescriptor{}
	uniforms := make([]uint32, graphics.PreservedUniformDwordCount)
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: 6}}
	px := []graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4*2*2), Region: image.Rect(0, 0, 2, 2)}}

	countFinish := func() int {
		n := 0
		for _, c := range rec.calls {
			if c.op == "Finish" {
				n++
			}
		}
		return n
	}

	// Draw srcA -> dstB.
	if err := g.DrawTriangles(dstB, [graphics.ShaderSrcImageCount]graphicsdriver.Image{srcA}, sh, regions, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}

	// 1. WritePixels on untouched image C does NOT call Finish().
	rec.resetCalls()
	if err := untouchedC.WritePixels(px); err != nil {
		t.Fatal(err)
	}
	if n := countFinish(); n != 0 {
		t.Fatalf("WritePixels on untouched image called Finish %d times, want 0", n)
	}

	// 2. WritePixels on srcA (used in current generation) calls Finish() once and advances finishGen.
	rec.resetCalls()
	if err := srcA.WritePixels(px); err != nil {
		t.Fatal(err)
	}
	if n := countFinish(); n != 1 {
		t.Fatalf("WritePixels on drawn srcA called Finish %d times, want 1", n)
	}

	// 3. WritePixels on dstB immediately afterward does NOT call a second Finish().
	rec.resetCalls()
	if err := dstB.WritePixels(px); err != nil {
		t.Fatal(err)
	}
	if n := countFinish(); n != 0 {
		t.Fatalf("WritePixels on dstB after Finish called Finish %d times, want 0", n)
	}

	// 4. Trim() calls Finish() and advances finishGen, so subsequent WritePixels skips Finish().
	if err := g.DrawTriangles(dstB, [graphics.ShaderSrcImageCount]graphicsdriver.Image{srcA}, sh, regions, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.Trim(); err != nil {
		t.Fatal(err)
	}
	rec.resetCalls()
	if err := dstB.WritePixels(px); err != nil {
		t.Fatal(err)
	}
	if n := countFinish(); n != 0 {
		t.Fatalf("WritePixels on dstB after Trim called Finish %d times, want 0", n)
	}

	// 5. Reset() advances finishGen, so WritePixels on previously drawn image skips Finish().
	if err := g.DrawTriangles(dstB, [graphics.ShaderSrcImageCount]graphicsdriver.Image{srcA}, sh, regions, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.Reset(); err != nil {
		t.Fatal(err)
	}
	rec.resetCalls()
	if err := srcA.WritePixels(px); err != nil {
		t.Fatal(err)
	}
	if n := countFinish(); n != 0 {
		t.Fatalf("WritePixels on srcA after Reset called Finish %d times, want 0", n)
	}
}
