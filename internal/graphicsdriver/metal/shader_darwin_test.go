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

package metal

import (
	"bytes"
	"image"
	"math"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
	"github.com/ironpark/ggfx/internal/shader"
)

func TestQuadRenderPipelineStateCachingAndDispose(t *testing.T) {
	g := newTestGraphics(t)

	prog2DA, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return v.color; }`))
	if err != nil {
		t.Fatalf("CompileUser A: %v", err)
	}
	prog2DB, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return src0_unsafe_at(v.src_pos) * v.color; }`))
	if err != nil {
		t.Fatalf("CompileUser B: %v", err)
	}
	prog3D, err := shader.CompileUser3D([]byte(`
fn vertex(v: Vertex3D) -> VertexOut3D {
	var out: VertexOut3D;
	out.clip_pos = vec4f(v.position, 1.0);
	out.world_pos = v.position;
	out.world_norm = v.normal;
	out.uv = v.uv;
	out.color = v.color;
	out.extra = vec4f(0.0);
	return out;
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`))
	if err != nil {
		t.Fatalf("CompileUser3D: %v", err)
	}

	shA, err := g.NewShader(prog2DA.Descriptor())
	if err != nil {
		t.Fatalf("NewShader A: %v", err)
	}
	sA := shA.(*Shader)

	shB, err := g.NewShader(prog2DB.Descriptor())
	if err != nil {
		t.Fatalf("NewShader B: %v", err)
	}
	defer shB.Dispose()
	sB := shB.(*Shader)

	sh3D, err := g.NewShader(prog3D.Descriptor())
	if err != nil {
		t.Fatalf("NewShader 3D: %v", err)
	}
	defer sh3D.Dispose()
	s3D := sh3D.(*Shader)

	// 3D shaders must refuse quad-mode RPS creation.
	if _, err := s3D.QuadRenderPipelineState(mtl.PixelFormatRGBA8UNorm, 0, graphicsdriver.BlendCopy); err == nil {
		t.Fatal("QuadRenderPipelineState on 3D shader succeeded, want error")
	}
	if len(s3D.rpss) != 0 {
		t.Fatalf("3D shader rpss len = %d after failed QuadRenderPipelineState, want 0", len(s3D.rpss))
	}

	// Triangle RPS and Quad RPS for the same (pix, depthPix, blend) must be distinct and cached.
	triRPS, err := sA.RenderPipelineState(mtl.PixelFormatRGBA8UNorm, 0, graphicsdriver.BlendCopy)
	if err != nil {
		t.Fatalf("RenderPipelineState: %v", err)
	}
	quadRPS, err := sA.QuadRenderPipelineState(mtl.PixelFormatRGBA8UNorm, 0, graphicsdriver.BlendCopy)
	if err != nil {
		t.Fatalf("QuadRenderPipelineState A: %v", err)
	}
	if triRPS == (mtl.RenderPipelineState{}) || quadRPS == (mtl.RenderPipelineState{}) {
		t.Fatalf("expected non-zero RPSs: tri=%v quad=%v", triRPS, quadRPS)
	}
	if triRPS == quadRPS {
		t.Fatal("triangle RPS and quad RPS must be distinct pipeline states")
	}
	quadRPSAgain, err := sA.QuadRenderPipelineState(mtl.PixelFormatRGBA8UNorm, 0, graphicsdriver.BlendCopy)
	if err != nil {
		t.Fatalf("QuadRenderPipelineState A (cached): %v", err)
	}
	if quadRPSAgain != quadRPS {
		t.Fatal("QuadRenderPipelineState did not return cached pipeline state")
	}
	if len(sA.rpss) != 2 {
		t.Fatalf("sA.rpss len = %d, want 2 (triangle + quad)", len(sA.rpss))
	}

	// Second 2D shader must reuse the same shared quad vertex function.
	fnBefore := g.vertexStages[quadVertexStageKey].fn
	if fnBefore == (mtl.Function{}) {
		t.Fatal("quadVertexStageKey not populated in g.vertexStages")
	}
	if _, err := sB.QuadRenderPipelineState(mtl.PixelFormatRGBA8UNorm, 0, graphicsdriver.BlendSourceOver); err != nil {
		t.Fatalf("QuadRenderPipelineState B: %v", err)
	}
	if got := g.vertexStages[quadVertexStageKey].fn; got != fnBefore {
		t.Fatal("second 2D shader recompiled quadVertexFunction instead of reusing cached function")
	}

	// Disposing sA must release both triangle and quad RPSs and clear g.rceState.pipeline if bound.
	g.rceState.pipeline = quadRPS
	sA.Dispose()
	if sA.rpss != nil {
		t.Fatal("sA.rpss not nil after Dispose")
	}
	if g.rceState.pipeline != (mtl.RenderPipelineState{}) {
		t.Fatal("Dispose did not clear g.rceState.pipeline when quad RPS was bound")
	}
}

func TestQuadVertexStageMatchesFragmentShadersBitExact(t *testing.T) {
	g := newTestGraphics(t)

	const customWGSL = `
struct Uniforms {
	tint: vec4f,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn fragment(v: Vertex) -> vec4f {
	let c = src0_at(v.src_pos);
	let o = dst_origin();
	// Verify custom varying is zeroed by ggfx_quad_vertex and position/src_pos/color/uniforms match.
	return c * v.color * u.tint + v.custom + vec4f(o * 0.0, 0.0, 0.0);
}
`
	cases := []struct {
		name      string
		src       []byte
		userFloat []float32
	}{
		{
			name: "builtin_nearest_unsafe",
			src:  builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe),
		},
		{
			name: "builtin_linear_clamp",
			src:  builtinshader.ShaderSource(builtinshader.FilterLinear, builtinshader.AddressClampToZero),
		},
		{
			name:      "custom_with_uniforms_and_custom_varying",
			src:       []byte(customWGSL),
			userFloat: []float32{0.75, 1.0, 0.5, 1.0},
		},
	}

	const dstW, dstH = 48, 32
	const srcW, srcH = 16, 16

	srcImg, err := g.NewImage(srcW, srcH, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage src: %v", err)
	}
	defer srcImg.Dispose()

	srcPix := make([]byte, srcW*srcH*4)
	for y := range srcH {
		for x := range srcW {
			off := (y*srcW + x) * 4
			srcPix[off+0] = byte(32 + x*12)
			srcPix[off+1] = byte(24 + y*14)
			srcPix[off+2] = byte(200 - x*6 - y*4)
			srcPix[off+3] = 0xff
		}
	}

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin upload: %v", err)
	}
	if err := srcImg.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: srcPix, Region: image.Rect(0, 0, srcW, srcH)}}); err != nil {
		t.Fatalf("WritePixels: %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End upload: %v", err)
	}

	quads := []graphics.QuadInstance{
		// Instance 0: skipped via baseInstance=1 in draw 1, drawn via baseInstance=0 in a separate scissor
		graphics.QuadInstanceFromSrcAndScale(0, 0, 12, 10, 1, 1, 2, 2, 1, 1, 1, 1),
		// Instance 1: scaled + tinted
		graphics.QuadInstanceFromSrcAndScale(2, 3, 14, 15, 1.25, 0.75, 16, 4, 0.5, 1, 0.75, 1),
		// Instance 2: clipped by scissor
		graphics.QuadInstanceFromSrcAndScale(0, 0, 16, 16, 1, 1, 30, 12, 1, 0.5, 0.25, 0.8),
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := shader.CompileUser(tc.src)
			if err != nil {
				t.Fatalf("CompileUser: %v", err)
			}
			sh, err := g.NewShader(prog.Descriptor())
			if err != nil {
				t.Fatalf("NewShader: %v", err)
			}
			defer sh.Dispose()
			s := sh.(*Shader)

			dstTri, err := g.NewImage(dstW, dstH, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				t.Fatalf("NewImage dstTri: %v", err)
			}
			defer dstTri.Dispose()
			dstInst, err := g.NewImage(dstW, dstH, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				t.Fatalf("NewImage dstInst: %v", err)
			}
			defer dstInst.Dispose()

			uniforms := makeInternalUniforms(prog, dstW, dstH)
			uniforms[graphics.DstRegionSizeUniformDwordIndex] = math.Float32bits(dstW)
			uniforms[graphics.DstRegionSizeUniformDwordIndex+1] = math.Float32bits(dstH)
			srcIW, srcIH := float32(graphics.InternalImageSize(srcW)), float32(graphics.InternalImageSize(srcH))
			uniforms[graphics.SourceTextureSizeUniformDwordIndex] = math.Float32bits(srcIW)
			uniforms[graphics.SourceTextureSizeUniformDwordIndex+1] = math.Float32bits(srcIH)
			uniforms[graphics.SourceImageRegionSizeUniformDwordIndex] = math.Float32bits(srcW)
			uniforms[graphics.SourceImageRegionSizeUniformDwordIndex+1] = math.Float32bits(srcH)
			for i, fv := range tc.userFloat {
				uniforms[graphics.PreservedUniformDwordCount+i] = math.Float32bits(fv)
			}

			// 1. Reference triangle-expanded path via DrawTriangles.
			vs := make([]float32, len(quads)*4*graphics.VertexFloatCount)
			graphics.ExpandQuadInstances(vs, quads)
			var is []uint32
			for k := range quads {
				base := uint32(k * 4)
				for _, idx := range graphics.QuadIndices() {
					is = append(is, base+idx)
				}
			}
			var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
			srcs[0] = srcImg

			regions := []image.Rectangle{
				image.Rect(0, 0, dstW, dstH),
				image.Rect(14, 2, 42, 26),
			}

			if err := g.Begin(); err != nil {
				t.Fatalf("Begin tri: %v", err)
			}
			if err := g.SetVertices(vs, is); err != nil {
				t.Fatalf("SetVertices: %v", err)
			}
			ver := graphicsdriver.UniformVersions{
				Internal: graphicsdriver.NewUniformVersion(),
				User:     graphicsdriver.NewUniformVersion(),
			}
			dstRegions := []graphicsdriver.DstRegion{
				{Region: regions[0], IndexCount: 6},
				{Region: regions[1], IndexCount: 12},
			}
			if err := g.DrawTriangles(dstTri, srcs, sh, dstRegions, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, ver); err != nil {
				t.Fatalf("DrawTriangles: %v", err)
			}
			if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
				t.Fatalf("End tri: %v", err)
			}

			// 2. Instanced quad vertex stage path via QuadRenderPipelineState + DrawPrimitivesInstanced.
			if err := g.Begin(); err != nil {
				t.Fatalf("Begin inst: %v", err)
			}
			dstInstImg := dstInst.(*Image)
			srcMetalImg := srcImg.(*Image)
			quadRPS, err := s.QuadRenderPipelineState(dstInstImg.colorPixelFormat(), dstInstImg.depthPixelFormat(), graphicsdriver.BlendSourceOver)
			if err != nil {
				t.Fatalf("QuadRenderPipelineState: %v", err)
			}

			var rpd mtl.RenderPassDescriptor
			rpd.ColorAttachments[0].LoadAction = mtl.LoadActionClear
			rpd.ColorAttachments[0].StoreAction = mtl.StoreActionStore
			rpd.ColorAttachments[0].Texture = dstInstImg.mtlTexture()
			rce := g.renderCommandEncoder(rpd)
			iw, ih := dstInstImg.internalSize()
			rce.SetViewport(mtl.Viewport{Width: float64(iw), Height: float64(ih), ZFar: 1})
			rce.SetRenderPipelineState(quadRPS)
			rce.SetFrontFacingWinding(mtl.WindingClockwise)
			rce.SetCullMode(mtl.CullModeNone)
			rce.SetVertexBytes(unsafe.Pointer(&quads[0]), uintptr(len(quads))*unsafe.Sizeof(quads[0]), graphicsdriver.MetalVertexBufferIndex)
			internalSize := uintptr(graphics.PreservedUniformDwordCount) * 4
			rce.SetVertexBytes(unsafe.Pointer(&uniforms[0]), internalSize, graphicsdriver.MetalInternalUniformBufferIndex)
			if s.desc.FragmentReadsInternalUniforms {
				rce.SetFragmentBytes(unsafe.Pointer(&uniforms[0]), internalSize, graphicsdriver.MetalInternalUniformBufferIndex)
			}
			if user := uniforms[graphics.PreservedUniformDwordCount:]; len(user) > 0 {
				rce.SetFragmentBytes(unsafe.Pointer(&user[0]), uintptr(len(user))*4, graphicsdriver.MetalUserUniformBufferIndex)
			}
			rce.SetFragmentTexture(srcMetalImg.sampledTexture(), 0)

			// Draw quad 0 with region 0, then quads 1..2 with region 1 using baseInstance=1.
			rce.SetScissorRect(mtl.ScissorRect{X: regions[0].Min.X, Y: regions[0].Min.Y, Width: regions[0].Dx(), Height: regions[0].Dy()})
			rce.DrawPrimitivesInstanced(mtl.PrimitiveTypeTriangleStrip, 0, 4, 1, 0)
			rce.SetScissorRect(mtl.ScissorRect{X: regions[1].Min.X, Y: regions[1].Min.Y, Width: regions[1].Dx(), Height: regions[1].Dy()})
			rce.DrawPrimitivesInstanced(mtl.PrimitiveTypeTriangleStrip, 0, 4, 2, 1)
			rce.EndEncoding()
			if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
				t.Fatalf("End inst: %v", err)
			}

			gotTri := make([]byte, dstW*dstH*4)
			gotInst := make([]byte, dstW*dstH*4)
			if err := dstTri.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: gotTri, Region: image.Rect(0, 0, dstW, dstH)}}); err != nil {
				t.Fatalf("ReadPixels tri: %v", err)
			}
			if err := dstInst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: gotInst, Region: image.Rect(0, 0, dstW, dstH)}}); err != nil {
				t.Fatalf("ReadPixels inst: %v", err)
			}
			// Sanity check that pixels are non-zero (we actually rendered something).
			nonZero := false
			for _, b := range gotTri {
				if b != 0 {
					nonZero = true
					break
				}
			}
			if !nonZero {
				t.Fatal("rendered output is completely transparent black")
			}
			if !bytes.Equal(gotInst, gotTri) {
				for y := range dstH {
					for x := range dstW {
						o := (y*dstW + x) * 4
						if !bytes.Equal(gotInst[o:o+4], gotTri[o:o+4]) {
							t.Fatalf("first mismatch at (%d,%d): inst=%v tri=%v", x, y, gotInst[o:o+4], gotTri[o:o+4])
						}
					}
				}
			}
		})
	}
}
