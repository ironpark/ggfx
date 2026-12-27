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
	"bytes"
	"image"
	"math"
	"testing"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
	"github.com/ironpark/ggfx/internal/shader"
)

func makeQuadTestUniforms(p *shader.Program, dstW, dstH, srcW, srcH int) []uint32 {
	u := makeInternalUniforms(p, dstW, dstH)
	u[graphics.DstRegionSizeUniformDwordIndex] = math.Float32bits(float32(dstW))
	u[graphics.DstRegionSizeUniformDwordIndex+1] = math.Float32bits(float32(dstH))
	srcIW, srcIH := float32(graphics.InternalImageSize(srcW)), float32(graphics.InternalImageSize(srcH))
	u[graphics.SourceTextureSizeUniformDwordIndex] = math.Float32bits(srcIW)
	u[graphics.SourceTextureSizeUniformDwordIndex+1] = math.Float32bits(srcIH)
	u[graphics.SourceImageRegionSizeUniformDwordIndex] = math.Float32bits(float32(srcW))
	u[graphics.SourceImageRegionSizeUniformDwordIndex+1] = math.Float32bits(float32(srcH))
	return u
}

func readRGBA(t *testing.T, img graphicsdriver.Image, w, h int) []byte {
	t.Helper()
	pix := make([]byte, w*h*4)
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, w, h)}}); err != nil {
		t.Fatalf("ReadPixels: %v", err)
	}
	return pix
}

func pixelAt(pix []byte, w, x, y int) [4]byte {
	o := (y*w + x) * 4
	return [4]byte(pix[o : o+4])
}

func TestO1DrawQuadsParityAndPaths(t *testing.T) {
	g := newTestGraphics(t)
	if !g.Capabilities().SupportsInstancedQuads {
		t.Fatal("Capabilities().SupportsInstancedQuads = false, want true")
	}

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatalf("CompileUser: %v", err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatalf("NewShader: %v", err)
	}
	defer sh.Dispose()

	const srcW, srcH = 16, 16
	srcImg, err := g.NewImage(srcW, srcH, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage src: %v", err)
	}
	defer srcImg.Dispose()
	srcPix := make([]byte, srcW*srcH*4)
	for y := range srcH {
		for x := range srcW {
			o := (y*srcW + x) * 4
			srcPix[o+0] = byte(64 + x*10)
			srcPix[o+1] = byte(48 + y*12)
			srcPix[o+2] = byte(220 - x*5 - y*5)
			srcPix[o+3] = 0xff
		}
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := srcImg.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: srcPix, Region: image.Rect(0, 0, srcW, srcH)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = srcImg

	t.Run("InlineExact85AndBuffered120Parity", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			count      int
			wantInline bool
		}{
			{"inline_5", 5, true},
			{"inline_exact_85", maxInlineQuads, true},
			{"buffered_120", 120, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const dstW, dstH = 128, 128
				dstTri, err := g.NewImage(dstW, dstH, graphicsdriver.PixelFormatRGBA8)
				if err != nil {
					t.Fatal(err)
				}
				defer dstTri.Dispose()
				dstQuad, err := g.NewImage(dstW, dstH, graphicsdriver.PixelFormatRGBA8)
				if err != nil {
					t.Fatal(err)
				}
				defer dstQuad.Dispose()

				quads := make([]graphics.QuadInstance, tc.count)
				for i := range quads {
					col := i % 16
					row := (i / 16) % 16
					r := float32((i%5)+1) / 5.0
					gr := float32(((i+2)%5)+1) / 5.0
					b := float32(((i+4)%5)+1) / 5.0
					quads[i] = graphics.QuadInstanceFromSrcAndScale(
						0, 0, 8, 8, 1, 1,
						float32(col*8), float32(row*8),
						r, gr, b, 1,
					)
				}
				uniforms := makeQuadTestUniforms(prog, dstW, dstH, srcW, srcH)
				ver := graphicsdriver.UniformVersions{Internal: graphicsdriver.NewUniformVersion()}

				// Triangle reference.
				vs := make([]float32, len(quads)*4*graphics.VertexFloatCount)
				graphics.ExpandQuadInstances(vs, quads)
				is := make([]uint32, 0, len(quads)*6)
				for k := range quads {
					base := uint32(k * 4)
					for _, idx := range graphics.QuadIndices() {
						is = append(is, base+idx)
					}
				}
				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				if err := g.SetVertices(vs, is); err != nil {
					t.Fatal(err)
				}
				if err := g.DrawTriangles(dstTri, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, dstW, dstH), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, ver); err != nil {
					t.Fatal(err)
				}
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatal(err)
				}

				// Instanced quads path.
				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				if err := g.SetQuadInstances(quads); err != nil {
					t.Fatal(err)
				}
				if g.usingInlineQuads != tc.wantInline {
					t.Fatalf("usingInlineQuads = %v, want %v", g.usingInlineQuads, tc.wantInline)
				}
				if err := g.DrawQuads(dstQuad, srcs, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, dstW, dstH), QuadCount: len(quads)}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
					t.Fatal(err)
				}
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatal(err)
				}

				gotTri := readRGBA(t, dstTri, dstW, dstH)
				gotQuad := readRGBA(t, dstQuad, dstW, dstH)
				if !bytes.Equal(gotQuad, gotTri) {
					t.Fatalf("%s: DrawQuads output differs from DrawTriangles", tc.name)
				}
			})
		}
	})

	t.Run("InterleavedTrianglesAndQuadsInOneRenderPass", func(t *testing.T) {
		solidProg, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return v.color; }`))
		if err != nil {
			t.Fatal(err)
		}
		solidSh, err := g.NewShader(solidProg.Descriptor())
		if err != nil {
			t.Fatal(err)
		}
		defer solidSh.Dispose()

		const dstW, dstH = 64, 32
		dst, err := g.NewImage(dstW, dstH, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		uniforms := makeQuadTestUniforms(solidProg, dstW, dstH, 1, 1)
		ver := graphicsdriver.UniformVersions{Internal: graphicsdriver.NewUniformVersion()}
		fullRect := image.Rect(0, 0, dstW, dstH)

		// Prepare two triangles in one VB/IB (indices 0..6 and 6..12).
		triQuads := []graphics.QuadInstance{
			{DstX0: 0, DstY0: 0, DstX1: 8, DstY1: 8, ColorR: 1, ColorG: 0, ColorB: 0, ColorA: 1},   // slot 0: red
			{DstX0: 24, DstY0: 0, DstX1: 32, DstY1: 8, ColorR: 0, ColorG: 1, ColorB: 0, ColorA: 1}, // slot 3: green
			{DstX0: 40, DstY0: 0, DstX1: 48, DstY1: 8, ColorR: 0, ColorG: 0, ColorB: 1, ColorA: 1}, // slot 5: blue
		}
		vs := make([]float32, len(triQuads)*4*graphics.VertexFloatCount)
		graphics.ExpandQuadInstances(vs, triQuads)
		var is []uint32
		for k := range triQuads {
			base := uint32(k * 4)
			for _, idx := range graphics.QuadIndices() {
				is = append(is, base+idx)
			}
		}

		// Inline batch 1 (slot 1: yellow), inline batch 2 (slot 2: cyan), buffered batch 1 (>85, slot 4: magenta),
		// buffered batch 2 (>85 in same uploadBuffer at a different offset, slot 6: white).
		inline1 := []graphics.QuadInstance{{DstX0: 8, DstY0: 0, DstX1: 16, DstY1: 8, ColorR: 1, ColorG: 1, ColorB: 0, ColorA: 1}}
		inline2 := []graphics.QuadInstance{{DstX0: 16, DstY0: 0, DstX1: 24, DstY1: 8, ColorR: 0, ColorG: 1, ColorB: 1, ColorA: 1}}
		buf1 := make([]graphics.QuadInstance, maxInlineQuads+5)
		buf1[maxInlineQuads+4] = graphics.QuadInstance{DstX0: 32, DstY0: 0, DstX1: 40, DstY1: 8, ColorR: 1, ColorG: 0, ColorB: 1, ColorA: 1}
		buf2 := make([]graphics.QuadInstance, maxInlineQuads+5)
		buf2[maxInlineQuads+4] = graphics.QuadInstance{DstX0: 48, DstY0: 0, DstX1: 56, DstY1: 8, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1}

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.SetVertices(vs, is); err != nil {
			t.Fatal(err)
		}
		// 1. Triangle 0 (red)
		if err := g.DrawTriangles(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.DstRegion{{Region: fullRect, IndexCount: 6}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		// 2. Inline quad batch 1 (yellow)
		if err := g.SetQuadInstances(inline1); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.QuadDstRegion{{Region: fullRect, QuadCount: 1}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		// 3. Inline quad batch 2 (cyan) - tests inlineQuadsGen rebind within same encoder!
		if err := g.SetQuadInstances(inline2); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.QuadDstRegion{{Region: fullRect, QuadCount: 1}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		// 4. Triangle 1 (green) - reuses same g.vb after inline SetVertexBytes!
		if err := g.DrawTriangles(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.DstRegion{{Region: fullRect, IndexCount: 6}}, 6, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		// 5. Buffered quad batch 1 (magenta)
		if err := g.SetQuadInstances(buf1); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.QuadDstRegion{{Region: fullRect, QuadCount: 1}}, maxInlineQuads+4, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		// 6. Triangle 2 (blue) - reuses same g.vb after buffered g.qb!
		if err := g.DrawTriangles(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.DstRegion{{Region: fullRect, IndexCount: 6}}, 12, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		// 7. Buffered quad batch 2 (white) - same uploadBuffer at a new qbOffset!
		if err := g.SetQuadInstances(buf2); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.QuadDstRegion{{Region: fullRect, QuadCount: 1}}, maxInlineQuads+4, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		pix := readRGBA(t, dst, dstW, dstH)
		wants := []struct {
			x    int
			want [4]byte
		}{
			{4, [4]byte{255, 0, 0, 255}},
			{12, [4]byte{255, 255, 0, 255}},
			{20, [4]byte{0, 255, 255, 255}},
			{28, [4]byte{0, 255, 0, 255}},
			{36, [4]byte{255, 0, 255, 255}},
			{44, [4]byte{0, 0, 255, 255}},
			{52, [4]byte{255, 255, 255, 255}},
		}
		for _, w := range wants {
			if got := pixelAt(pix, dstW, w.x, 4); got != w.want {
				t.Errorf("slot x=%d: got %v, want %v", w.x, got, w.want)
			}
		}
	})

	t.Run("MultipleRegionsEmptyClippingAndQuadOffset", func(t *testing.T) {
		solidProg, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return v.color; }`))
		if err != nil {
			t.Fatal(err)
		}
		solidSh, err := g.NewShader(solidProg.Descriptor())
		if err != nil {
			t.Fatal(err)
		}
		defer solidSh.Dispose()

		const dstW, dstH = 64, 16
		dst, err := g.NewImage(dstW, dstH, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		quads := []graphics.QuadInstance{
			{DstX0: 0, DstY0: 0, DstX1: 8, DstY1: 16, ColorR: 1, ColorG: 0, ColorB: 0, ColorA: 1},   // 0: skipped by quadOffset=1
			{DstX0: 8, DstY0: 0, DstX1: 16, DstY1: 16, ColorR: 0, ColorG: 1, ColorB: 0, ColorA: 1},  // 1: drawn, clipped to x=[8,12)
			{DstX0: 16, DstY0: 0, DstX1: 24, DstY1: 16, ColorR: 0, ColorG: 0, ColorB: 1, ColorA: 1}, // 2: empty scissor -> skipped
			{DstX0: 24, DstY0: 0, DstX1: 32, DstY1: 16, ColorR: 1, ColorG: 1, ColorB: 0, ColorA: 1}, // 3: empty scissor -> skipped
			{DstX0: 32, DstY0: 0, DstX1: 40, DstY1: 16, ColorR: 1, ColorG: 0, ColorB: 1, ColorA: 1}, // 4: out-of-bounds scissor -> skipped
			{DstX0: 40, DstY0: 0, DstX1: 48, DstY1: 16, ColorR: 0, ColorG: 1, ColorB: 1, ColorA: 1}, // 5: drawn!
		}
		uniforms := makeQuadTestUniforms(solidProg, dstW, dstH, 1, 1)
		ver := graphicsdriver.UniformVersions{Internal: graphicsdriver.NewUniformVersion()}

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.SetQuadInstances(quads); err != nil {
			t.Fatal(err)
		}
		regions := []graphicsdriver.QuadDstRegion{
			{Region: image.Rect(0, 0, 12, 16), QuadCount: 1},       // quad 1 (clipped at x=12)
			{Region: image.Rect(10, 10, 10, 10), QuadCount: 2},     // quads 2..3 (empty scissor, still advances offset!)
			{Region: image.Rect(500, 500, 510, 510), QuadCount: 1}, // quad 4 (OOB scissor, still advances offset!)
			{Region: image.Rect(0, 0, dstW, dstH), QuadCount: 1},   // quad 5
		}
		if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, regions, 1, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		pix := readRGBA(t, dst, dstW, dstH)
		checks := []struct {
			x    int
			want [4]byte
		}{
			{4, [4]byte{0, 0, 0, 0}},        // quad 0 skipped
			{10, [4]byte{0, 255, 0, 255}},   // quad 1 inside scissor
			{14, [4]byte{0, 0, 0, 0}},       // quad 1 clipped by scissor
			{20, [4]byte{0, 0, 0, 0}},       // quad 2 empty scissor
			{28, [4]byte{0, 0, 0, 0}},       // quad 3 empty scissor
			{36, [4]byte{0, 0, 0, 0}},       // quad 4 OOB scissor
			{44, [4]byte{0, 255, 255, 255}}, // quad 5 drawn at exact offset 5!
		}
		for _, c := range checks {
			if got := pixelAt(pix, dstW, c.x, 8); got != c.want {
				t.Errorf("x=%d: got %v, want %v", c.x, got, c.want)
			}
		}
	})

	t.Run("ValidationAndEndStateReset", func(t *testing.T) {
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
			t.Fatal(err)
		}
		sh3D, err := g.NewShader(prog3D.Descriptor())
		if err != nil {
			t.Fatal(err)
		}
		defer sh3D.Dispose()

		dst, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		uniforms := makeQuadTestUniforms(prog, 16, 16, 16, 16)
		ver := graphicsdriver.UniformVersions{Internal: graphicsdriver.NewUniformVersion()}
		reg := []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: 1}}

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, srcs, nil, reg, 0, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
			t.Error("expected error for nil shader")
		}
		if err := g.DrawQuads(dst, srcs, sh3D, reg, 0, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
			t.Error("expected error for 3D shader")
		}
		if err := g.DrawQuads(dst, srcs, sh, reg, 0, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
			t.Error("expected error when no quad instances set")
		}
		if err := g.SetQuadInstances([]graphics.QuadInstance{{DstX1: 8, DstY1: 8, ColorA: 1}}); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, srcs, sh, reg, -1, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
			t.Error("expected error for negative quadOffset")
		}
		if err := g.DrawQuads(dst, srcs, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 16, 16), QuadCount: -1}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
			t.Error("expected error for negative QuadCount")
		}
		if err := g.DrawQuads(dst, srcs, sh, reg, 1, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
			t.Error("expected error for out-of-bounds quadOffset")
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		// After End(), quad state must be cleared.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, srcs, sh, reg, 0, graphicsdriver.BlendCopy, uniforms, ver); err == nil {
			t.Error("expected error after End() reset quad state")
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("DrawQuadsAfter3DOnDepthImageResetsDepthAndCullState", func(t *testing.T) {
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
			t.Fatal(err)
		}
		sh3D, err := g.NewShader(prog3D.Descriptor())
		if err != nil {
			t.Fatal(err)
		}
		defer sh3D.Dispose()

		solidProg, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return v.color; }`))
		if err != nil {
			t.Fatal(err)
		}
		solidSh, err := g.NewShader(solidProg.Descriptor())
		if err != nil {
			t.Fatal(err)
		}
		defer solidSh.Dispose()

		const dstW, dstH = 32, 32
		dst, err := g.NewDepthImage(dstW, dstH, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		// Fullscreen 3D triangle at z=0.1 (CCW) writing red + depth 0.1.
		u3D := makeInternalUniforms(prog3D, dstW, dstH)
		u3D[graphics.DstRegionSizeUniformDwordIndex] = math.Float32bits(dstW)
		u3D[graphics.DstRegionSizeUniformDwordIndex+1] = math.Float32bits(dstH)
		p3D := u3D[graphics.ProjectionMatrixUniformDwordIndex:]
		p3D[0] = math.Float32bits(1)  // y_sign
		p3D[5] = math.Float32bits(1)  // z_scale
		p3D[10] = math.Float32bits(0) // z_bias
		verts3D := []float32{
			-1, -1, 0, 0, 1, 0, 0, 1, 0.1, 0, 0, 1,
			3, -1, 0, 0, 1, 0, 0, 1, 0.1, 0, 0, 1,
			-1, 3, 0, 0, 1, 0, 0, 1, 0.1, 0, 0, 1,
		}
		idx3D := []uint32{0, 1, 2}

		u2D := makeQuadTestUniforms(solidProg, dstW, dstH, 1, 1)
		q2D := []graphics.QuadInstance{
			{DstX0: 8, DstY0: 8, DstX1: 24, DstY1: 24, ColorR: 0, ColorG: 1, ColorB: 0, ColorA: 1},
		}
		full := image.Rect(0, 0, dstW, dstH)

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.SetVertices(verts3D, idx3D); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawTriangles(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, sh3D, []graphicsdriver.DstRegion{{Region: full, IndexCount: 3}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{
			DepthTest:  graphicsdriver.DepthLess,
			DepthWrite: true,
			CullMode:   graphicsdriver.CullBack,
		}, u3D, graphicsdriver.UniformVersions{Internal: graphicsdriver.NewUniformVersion()}); err != nil {
			t.Fatal(err)
		}
		// Now draw 2D quad at z=0.0 in the SAME render pass; depth test must reset to DepthNone
		// and cull mode to CullNone so the green 2D overlay draws cleanly over the 3D background.
		if err := g.SetQuadInstances(q2D); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawQuads(dst, [graphics.ShaderSrcImageCount]graphicsdriver.Image{}, solidSh, []graphicsdriver.QuadDstRegion{{Region: full, QuadCount: 1}}, 0, graphicsdriver.BlendCopy, u2D, graphicsdriver.UniformVersions{Internal: graphicsdriver.NewUniformVersion()}); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		pix := readRGBA(t, dst, dstW, dstH)
		if got := pixelAt(pix, dstW, 2, 2); got != [4]byte{255, 0, 0, 255} {
			t.Errorf("3D background pixel(2,2) = %v, want red [255 0 0 255]", got)
		}
		if got := pixelAt(pix, dstW, 16, 16); got != [4]byte{0, 255, 0, 255} {
			t.Errorf("2D quad overlay pixel(16,16) = %v, want green [0 255 0 255]", got)
		}
	})
}

func TestO4WaitUntilCompletedBeforeMainThreadDispatch(t *testing.T) {
	t.Run("SwapChainPresentWithHooks", func(t *testing.T) {
		g := newTestGraphics(t)
		c := newTestSwapChain(t, g)
		defer c.release()

		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()

		tex, _ := c.acquire(32, 32)
		if tex == (mtl.Texture{}) {
			t.Fatal("acquire returned zero texture")
		}
		cb := g.cq.CommandBuffer()
		var rpd mtl.RenderPassDescriptor
		rpd.ColorAttachments[0] = mtl.RenderPassColorAttachmentDescriptor{
			RenderPassAttachmentDescriptor: mtl.RenderPassAttachmentDescriptor{
				LoadAction:  mtl.LoadActionClear,
				StoreAction: mtl.StoreActionStore,
				Texture:     tex,
			},
			ClearColor: mtl.ClearColor{Red: 0.2, Green: 0.4, Blue: 0.6, Alpha: 1},
		}
		rce := cb.RenderCommandEncoderWithDescriptor(rpd)
		rce.EndEncoding()
		cb.Commit()

		var statusOnEntry mtl.CommandBufferStatus
		var ran bool
		c.presentWithHooks(cb, func(fn func()) {
			// O4: cb.WaitUntilCompleted() MUST already have completed on the render thread
			// BEFORE onMainThread is invoked!
			statusOnEntry = cb.Status()
			ran = true
			fn()
		}, nil)
		if !ran {
			t.Fatal("onMainThread callback did not run")
		}
		if statusOnEntry < mtl.CommandBufferStatusCompleted {
			t.Fatalf("cb.Status() on entry to onMainThread = %d, want >= Completed (%d)",
				statusOnEntry, mtl.CommandBufferStatusCompleted)
		}
	})

	t.Run("MetalLayerLiveResizePresentWithTransaction", func(t *testing.T) {
		g := newTestGraphics(t)
		var capturedCB mtl.CommandBuffer
		var statusOnEntry mtl.CommandBufferStatus
		var mainCalls int
		s := newTestUnderlayMetalLayerSurface(t, g, func(fn func()) {
			mainCalls++
			if capturedCB != (mtl.CommandBuffer{}) {
				statusOnEntry = capturedCB.Status()
			}
			fn()
		})
		s.SetWindowState(true, false, false) // liveResizing=true

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		scr, err := s.NewScreenImage(32, 32)
		if err != nil {
			t.Fatal(err)
		}
		defer scr.Dispose()
		tex := s.texture()
		if tex == (mtl.Texture{}) {
			t.Fatal("texture() returned zero")
		}
		// Encode a real clear pass into the drawable so cb has GPU work.
		var rpd mtl.RenderPassDescriptor
		rpd.ColorAttachments[0] = mtl.RenderPassColorAttachmentDescriptor{
			RenderPassAttachmentDescriptor: mtl.RenderPassAttachmentDescriptor{
				LoadAction:  mtl.LoadActionClear,
				StoreAction: mtl.StoreActionStore,
				Texture:     tex,
			},
		}
		rce := g.renderCommandEncoder(rpd)
		rce.EndEncoding()
		capturedCB = g.cb
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
		if mainCalls == 0 {
			t.Fatal("expected runOnMainThread to be called for live-resizing CAMetalLayer present")
		}
		if statusOnEntry < mtl.CommandBufferStatusCompleted {
			t.Fatalf("cb.Status() on entry to runOnMainThread = %d, want >= Completed (%d)",
				statusOnEntry, mtl.CommandBufferStatusCompleted)
		}
	})
}

func TestO5SwapChainOpaqueCachingAndPendingOpacityAfterDrop(t *testing.T) {
	g := newTestGraphics(t)
	var mainCalls int
	s := newTestUnderlaySwapChainSurface(t, g, func(fn func()) {
		mainCalls++
		fn()
	})
	c := s.view.chain

	if got := c.opaqueSets; got != 1 {
		t.Fatalf("initial opaqueSets = %d, want 1", got)
	}
	if !layerIsOpaque(c.layer) {
		t.Fatal("initial layer isOpaque = false, want true")
	}

	// Present 5 steady frames without changing opacity: zero additional setOpaque: calls.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	scr, err := s.NewScreenImage(16, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer scr.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	for i := range 5 {
		if err := g.Begin(); err != nil {
			t.Fatalf("frame %d Begin: %v", i, err)
		}
		if s.texture() == (mtl.Texture{}) {
			t.Fatalf("frame %d texture() = 0", i)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatalf("frame %d End: %v", i, err)
		}
	}
	if got := c.opaqueSets; got != 1 {
		t.Fatalf("opaqueSets after 5 unchanged frames = %d, want 1", got)
	}

	// Changing opacity sends setOpaque: exactly once.
	s.SetOpaque(false)
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if s.texture() == (mtl.Texture{}) {
		t.Fatal("texture() = 0")
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	if got := c.opaqueSets; got != 2 {
		t.Fatalf("opaqueSets after SetOpaque(false) = %d, want 2", got)
	}
	if layerIsOpaque(c.layer) {
		t.Fatal("layer isOpaque after SetOpaque(false) = true, want false")
	}

	// Polish check (#10): if chain still has pending opacity (even if syncPresent was cleared),
	// chained present still routes through onMainThread and applies opacity.
	c.setOpaque(true)
	if !c.hasPendingOpaque() {
		t.Fatal("expected hasPendingOpaque() == true")
	}
	mainBefore := mainCalls
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if s.texture() == (mtl.Texture{}) {
		t.Fatal("texture() = 0")
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	if mainCalls <= mainBefore {
		t.Fatal("chained present with hasPendingOpaque() did not dispatch via onMainThread")
	}
	if !layerIsOpaque(c.layer) || c.opaqueSets != 3 {
		t.Fatalf("after pending opaque flush: isOpaque=%v opaqueSets=%d, want true, 3", layerIsOpaque(c.layer), c.opaqueSets)
	}
}

func TestO6SurfaceScratchReuseAndNoRetention(t *testing.T) {
	g := newTestGraphics(t)
	s1 := newTestUnderlaySwapChainSurface(t, g, func(fn func()) { fn() })
	s2 := newTestUnderlaySwapChainSurface(t, g, func(fn func()) { fn() })

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	scr1, err := s1.NewScreenImage(16, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer scr1.Dispose()
	scr2, err := s2.NewScreenImage(16, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer scr2.Dispose()
	if s1.texture() == (mtl.Texture{}) {
		t.Fatal("s1.texture() = 0")
	}
	// s2 intentionally does not acquire a drawable -> goes to skippedBuf.
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}

	checkZeroed := func(name string, buf []*Surface) {
		t.Helper()
		if len(buf) != 0 {
			t.Fatalf("%s len = %d, want 0", name, len(buf))
		}
		full := buf[:cap(buf)]
		for i, p := range full {
			if p != nil {
				t.Fatalf("%s backing slot %d retained non-nil *Surface pointer", name, i)
			}
		}
	}

	if cap(g.surfacesBuf) < 2 || cap(g.chainedBuf) < 1 || cap(g.skippedBuf) < 1 {
		t.Fatalf("expected populated scratch capacities: surfaces=%d chained=%d skipped=%d",
			cap(g.surfacesBuf), cap(g.chainedBuf), cap(g.skippedBuf))
	}
	checkZeroed("surfacesBuf", g.surfacesBuf)
	checkZeroed("chainedBuf", g.chainedBuf)
	checkZeroed("skippedBuf", g.skippedBuf)

	// Record backing-array base pointers and run 5 steady frames + non-present flushes.
	surfacesCap := cap(g.surfacesBuf)
	chainedCap := cap(g.chainedBuf)
	skippedCap := cap(g.skippedBuf)
	for range 5 {
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if s1.texture() == (mtl.Texture{}) {
			t.Fatal("s1.texture() = 0")
		}
		if err := g.flushCommandBufferIfNeeded(false); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModePresent); err != nil {
			t.Fatal(err)
		}
	}
	if cap(g.surfacesBuf) != surfacesCap || cap(g.chainedBuf) != chainedCap || cap(g.skippedBuf) != skippedCap {
		t.Fatalf("scratch slices reallocated on steady frames: got (%d,%d,%d) want (%d,%d,%d)",
			cap(g.surfacesBuf), cap(g.chainedBuf), cap(g.skippedBuf), surfacesCap, chainedCap, skippedCap)
	}
	checkZeroed("surfacesBuf", g.surfacesBuf)
	checkZeroed("chainedBuf", g.chainedBuf)
	checkZeroed("skippedBuf", g.skippedBuf)
}

func TestO7CachedDrawableAndLastDimensions(t *testing.T) {
	g := newTestGraphics(t)
	s := newTestUnderlaySwapChainSurface(t, g, func(fn func()) { fn() })

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	scr, err := s.NewScreenImage(24, 18)
	if err != nil {
		t.Fatal(err)
	}
	defer scr.Dispose()

	tex := s.texture()
	if tex == (mtl.Texture{}) {
		t.Fatal("texture() = 0")
	}
	if s.drawableTexW != 24 || s.drawableTexH != 18 {
		t.Fatalf("cached drawableTex size = %dx%d, want 24x18", s.drawableTexW, s.drawableTexH)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	if s.drawableTexW != 0 || s.drawableTexH != 0 {
		t.Fatalf("drawableTex size not cleared after present: %dx%d", s.drawableTexW, s.drawableTexH)
	}
	if s.lastW != 24 || s.lastH != 18 {
		t.Fatalf("cached last size = %dx%d, want 24x18", s.lastW, s.lastH)
	}

	// Fallback check (#4 caveat): direct presented(extTex) and startFrom(extTex) without texture()
	// must read extTex's actual dimensions and update lastW/lastH cleanly.
	extTex := newTestSolidTexture(t, g, 12, 10, [4]byte{10, 20, 30, 255})
	defer extTex.Release()
	s.presented(extTex)
	if s.lastW != 12 || s.lastH != 10 {
		t.Fatalf("fallback presented(extTex) last size = %dx%d, want 12x10", s.lastW, s.lastH)
	}

	// resetKeptAndDamage must clear lastW/lastH.
	s.resetKeptAndDamage()
	if s.lastW != 0 || s.lastH != 0 {
		t.Fatalf("resetKeptAndDamage left last size = %dx%d, want 0x0", s.lastW, s.lastH)
	}
}
