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
	"fmt"
	"image"
	"math"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

var (
	white = [4]byte{255, 255, 255, 255}
	black = [4]byte{0, 0, 0, 255}
)

// texelOf returns the color rgb with the alpha 1 as RGBA8 bytes.
func texelOf(rgb [3]float32) [4]byte {
	return [4]byte{round255(float64(rgb[0])), round255(float64(rgb[1])), round255(float64(rgb[2])), 255}
}

// TestDrawTriangle draws the test triangle into a target of each byte format and compares each texel
// with the color that the barycentric weights give.
func TestDrawTriangle(t *testing.T) {
	d := newTestDevice(t)
	vb := newVertexBuffer(t, d, triangleVertices)
	for _, c := range []struct {
		name   string
		format gpu3d.Format
		bgra   bool
	}{
		{"RGBA8", gpu3d.FormatRGBA8, false},
		{"BGRA8", gpu3d.FormatBGRA8, true},
		{"RGBX8", gpu3d.FormatRGBX8, false},
		{"BGRX8", gpu3d.FormatBGRX8, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			target := newDrawTarget(t, d, c.format)
			desc := drawPipelineDesc("draw_fs")
			desc.TargetFormat = c.format
			p := mustPipeline(t, d, desc)
			mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 3))
			requireImage(t, "triangle", readAll(t, target), triangleWant(c.bgra), 2)
		})
	}
	t.Run("RGBA16F", func(t *testing.T) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA16F)
		desc := drawPipelineDesc("draw_fs")
		desc.TargetFormat = gpu3d.FormatRGBA16F
		quad := newVertexBuffer(t, d, quadList([3]float32{4, -2, 0.5}))
		mustDraw(t, d, baseCall(target, mustPipeline(t, d, desc), triangleBindings(quad), 6))
		got := readTexture(t, target, image.Rect(7, 9, 8, 10), 8)
		if want := halfBytes(4, -2, 0.5, 1); !bytes.Equal(got, want) {
			t.Errorf("float texel = %v, want %v", got, want)
		}
	})
	t.Run("R8", func(t *testing.T) {
		target := newDrawTarget(t, d, gpu3d.FormatR8)
		desc := drawPipelineDesc("draw_fs")
		desc.TargetFormat = gpu3d.FormatR8
		quad := newVertexBuffer(t, d, quadList([3]float32{0.4, 1, 1}))
		mustDraw(t, d, baseCall(target, mustPipeline(t, d, desc), triangleBindings(quad), 6))
		if got := readTexture(t, target, image.Rect(7, 9, 9, 10), 2); !bytes.Equal(got, []byte{102, 102}) {
			t.Errorf("R8 texels = %v, want 102", got)
		}
	})
}

// TestDrawTargetFormat checks that a draw needs the target format and the depth target of its pipeline,
// and that a pipeline without a target format draws into FormatRGBA8.
func TestDrawTargetFormat(t *testing.T) {
	d := newTestDevice(t)
	vb := newVertexBuffer(t, d, triangleVertices)
	desc := drawPipelineDesc("draw_fs")
	desc.TargetFormat = gpu3d.FormatUnknown
	p := mustPipeline(t, d, desc)
	if p.targetFormat != gpu3d.FormatRGBA8 {
		t.Fatalf("the pipeline without a target format has the format %d, want FormatRGBA8", p.targetFormat)
	}
	rgba := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	mustDraw(t, d, baseCall(rgba, p, triangleBindings(vb), 3))
	requireImage(t, "triangle", readAll(t, rgba), triangleWant(false), 2)

	for _, f := range []gpu3d.Format{gpu3d.FormatBGRA8, gpu3d.FormatRGBX8, gpu3d.FormatR8, gpu3d.FormatRGBA16F} {
		target := newDrawTarget(t, d, f)
		err := d.Draw(baseCall(target, p, triangleBindings(vb), 3))
		requireError(t, "draw into another format", err, fmt.Sprintf("metal: DrawCall.Target has the format %d, DrawCall.Pipeline has PipelineDesc.TargetFormat %d", f, gpu3d.FormatRGBA8))
	}
	depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 1, 0)
	c := baseCall(rgba, p, triangleBindings(vb), 3)
	c.DepthTarget = depth
	requireError(t, "depth target without HasDepth", d.Draw(c), "metal: DrawCall.DepthTarget is set: true, DrawCall.Pipeline has PipelineDesc.HasDepth false")
	desc.HasDepth = true
	withDepth := mustPipeline(t, d, desc)
	requireError(t, "HasDepth without a depth target", d.Draw(baseCall(rgba, withDepth, triangleBindings(vb), 3)),
		"metal: DrawCall.DepthTarget is set: false, DrawCall.Pipeline has PipelineDesc.HasDepth true")
	// A depth target with both tests off draws every fragment.
	c.Pipeline = withDepth
	clearTexture(t, rgba, drawClear)
	mustDraw(t, d, c)
	requireImage(t, "triangle with an idle depth target", readAll(t, rgba), triangleWant(false), 2)

	for _, f := range []gpu3d.Format{gpu3d.FormatD24S8, gpu3d.FormatRG32F} {
		desc.TargetFormat = f
		if _, err := d.NewPipeline(desc); err == nil {
			t.Errorf("NewPipeline with the target format %d passed", f)
		}
	}
}

// TestDrawIndexed draws the quad through indexes of both sizes, with an offset, a first index, and a
// base vertex.
func TestDrawIndexed(t *testing.T) {
	d := newTestDevice(t)
	p := mustPipeline(t, d, drawPipelineDesc("draw_fs"))
	green := [3]float32{0, 1, 0}
	// Four vertices outside the target, then the quad: the base vertex 4 selects the quad.
	away := drawVertex{5, 5, 1, 0, 0}
	vb := newVertexBuffer(t, d, append([]drawVertex{away, away, away, away}, quadCorners(green)...))
	// Index 0 three times is a triangle without area. A draw that ignores First draws it and one half
	// of the quad.
	indexes := append([]uint32{0, 0, 0}, quadIndices...)
	for _, size := range []int{2, 4} {
		for _, off := range []int{0, 4, 12} {
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			c := baseCall(target, p, triangleBindings(vb), 6)
			c.IndexBuffer = newIndexBuffer(t, d, indexes, size, off)
			c.IndexSize, c.IndexOffset = size, off
			c.First, c.BaseVertex = 3, 4
			mustDraw(t, d, c)
			requireImage(t, fmt.Sprintf("index size %d, offset %d", size, off), readAll(t, target), uniform(texelOf(green)), 0)

			c.Count = 7
			requireError(t, "indexes past the end", d.Draw(c),
				fmt.Sprintf("metal: DrawCall.IndexBuffer needs %d bytes, the buffer has %d", off+size*10, off+size*9))
		}
	}

	// A draw without indexes from the first vertex 4: two vertices of the quad are missing, so the draw
	// needs the list of six.
	list := newVertexBuffer(t, d, append([]drawVertex{away, away, away}, quadList(green)...))
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	c := baseCall(target, p, triangleBindings(list), 6)
	c.First = 3
	mustDraw(t, d, c)
	requireImage(t, "first vertex 3", readAll(t, target), uniform(texelOf(green)), 0)
	c.Count = 7
	requireError(t, "vertices past the end", d.Draw(c), "metal: DrawCall.VertexBuffers[0] needs 188 bytes, the buffer has 180")
}

// TestDrawValidation checks the errors of a draw with a wrong object, and that a refused draw changes
// nothing.
func TestDrawValidation(t *testing.T) {
	d := newTestDevice(t)
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	sampled := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	smallDepth := mustTexture(t, d, gpu3d.TextureDesc{Width: 32, Height: drawSize, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil})
	closedTex := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
	closedTex.Close()
	closedBuf := newVertexBuffer(t, d, triangleVertices)
	closedBuf.Close()
	closedPipe := mustPipeline(t, d, drawPipelineDesc("draw_fs"))
	closedPipe.Close()
	closedPipe.Close()
	samplePipe := mustPipeline(t, d, drawPipelineDesc("sample_fs"))
	depthDesc := drawPipelineDesc("draw_fs")
	depthDesc.HasDepth = true
	depthPipe := mustPipeline(t, d, depthDesc)
	binding := func(tex gpu3d.Texture) []gpu3d.TextureBinding {
		return []gpu3d.TextureBinding{{}, {Texture: tex}}
	}

	for _, c := range []struct {
		name string
		edit func(c *gpu3d.DrawCall)
		want string
	}{
		{"closed target", func(c *gpu3d.DrawCall) { c.Target = closedTex }, "metal: DrawCall.Target is not an open texture of this device"},
		{"target without the usage", func(c *gpu3d.DrawCall) { c.Target = sampled }, "metal: DrawCall.Target has no UsageRenderTarget"},
		{"color texture as depth target", func(c *gpu3d.DrawCall) { c.Pipeline, c.DepthTarget = depthPipe, sampled }, "metal: DrawCall.DepthTarget has no UsageDepthStencil"},
		{"closed depth target", func(c *gpu3d.DrawCall) { c.Pipeline, c.DepthTarget = depthPipe, closedTex }, "metal: DrawCall.DepthTarget is not an open texture of this device"},
		{"depth target of another size", func(c *gpu3d.DrawCall) { c.Pipeline, c.DepthTarget = depthPipe, smallDepth }, "metal: DrawCall.DepthTarget is 32 x 64, DrawCall.Target is 64 x 64"},
		{"closed pipeline", func(c *gpu3d.DrawCall) { c.Pipeline = closedPipe }, "metal: DrawCall.Pipeline is not an open pipeline of this device"},
		{"closed vertex buffer", func(c *gpu3d.DrawCall) { c.VertexBuffers[1].Buffer = closedBuf }, "metal: DrawCall.VertexBuffers[1].Buffer is not an open buffer of this device"},
		{"nil vertex buffer", func(c *gpu3d.DrawCall) { c.VertexBuffers[0].Buffer = nil }, "gpu3d: VertexBuffer.Buffer is nil"},
		{"index buffer as vertex buffer", func(c *gpu3d.DrawCall) { c.VertexBuffers[1].Buffer = f.ib }, "metal: DrawCall.VertexBuffers[1].Buffer has no UsageVertex"},
		{"vertex buffer as index buffer", func(c *gpu3d.DrawCall) { c.IndexBuffer, c.IndexSize = f.vb, 2 }, "metal: DrawCall.IndexBuffer has no UsageIndex"},
		{"closed index buffer", func(c *gpu3d.DrawCall) { c.IndexBuffer, c.IndexSize = closedBuf, 2 }, "metal: DrawCall.IndexBuffer is not an open buffer of this device"},
		{"missing vertex buffer", func(c *gpu3d.DrawCall) { c.VertexBuffers = c.VertexBuffers[:1] }, "metal: the attribute at slot 1 reads DrawCall.VertexBuffers[1], which is missing"},
		{"vertices past the end", func(c *gpu3d.DrawCall) { c.Count = 4 }, "metal: DrawCall.VertexBuffers[0] needs 68 bytes, the buffer has 60"},
		{"first vertex past the end", func(c *gpu3d.DrawCall) { c.First = 1 }, "metal: DrawCall.VertexBuffers[0] needs 68 bytes, the buffer has 60"},
		{"offset past the end", func(c *gpu3d.DrawCall) { c.VertexBuffers[1].Offset = 12 }, "metal: DrawCall.VertexBuffers[1] needs 64 bytes, the buffer has 60"},
		{"stride past the end", func(c *gpu3d.DrawCall) { c.VertexBuffers[0].Stride = 28 }, "metal: DrawCall.VertexBuffers[0] needs 64 bytes, the buffer has 60"},
		{"indexes past the end", func(c *gpu3d.DrawCall) { c.IndexBuffer, c.IndexSize, c.Count = f.ib, 2, 4 }, "metal: DrawCall.IndexBuffer needs 8 bytes, the buffer has 6"},
		{"index offset past the end", func(c *gpu3d.DrawCall) { c.IndexBuffer, c.IndexSize, c.IndexOffset = f.ib, 2, 2 }, "metal: DrawCall.IndexBuffer needs 8 bytes, the buffer has 6"},
		{"target as a texture", func(c *gpu3d.DrawCall) { c.Pipeline, c.FSTextures = samplePipe, binding(f.target) }, "metal: DrawCall.FSTextures[1].Texture is DrawCall.Target"},
		{"target as a vertex texture", func(c *gpu3d.DrawCall) { c.VSTextures = binding(f.target) }, "metal: DrawCall.VSTextures[1].Texture is DrawCall.Target"},
		{"closed texture", func(c *gpu3d.DrawCall) { c.FSTextures = binding(closedTex) }, "metal: DrawCall.FSTextures[1].Texture is not an open texture of this device"},
		{"texture without the usage", func(c *gpu3d.DrawCall) {
			c.FSTextures = binding(mustTexture(t, d, gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget}))
		}, "metal: DrawCall.FSTextures[1].Texture has no UsageSampled"},
		{"no target", func(c *gpu3d.DrawCall) { c.Target = nil }, "gpu3d: DrawCall.Target is nil"},
		{"odd constants", func(c *gpu3d.DrawCall) { c.FSConstants = make([]byte, 15) }, "gpu3d: DrawCall.FSConstants"},
	} {
		call := f.call(3)
		call.VertexBuffers = triangleBindings(f.vb)
		c.edit(&call)
		requireError(t, c.name, d.Draw(call), c.want)
	}
	requireImage(t, "target after the refused draws", readAll(t, f.target), uniform(clearTexel), 0)
	mustDraw(t, d, f.call(3))
	requireImage(t, "triangle", readAll(t, f.target), triangleWant(false), 2)
}

// TestDrawCulling draws the test triangle, which is counterclockwise in clip space, with each cull face
// and each front winding.
func TestDrawCulling(t *testing.T) {
	d := newTestDevice(t)
	vb := newVertexBuffer(t, d, triangleVertices)
	for _, c := range []struct {
		cull     int
		frontCCW bool
		drawn    bool
	}{
		{0, false, true},
		{0, true, true},
		{1, false, true},  // the triangle is a back face, and the front faces are culled
		{1, true, false},  // the triangle is a front face
		{2, false, false}, // the triangle is a back face
		{2, true, true},
	} {
		desc := drawPipelineDesc("draw_fs")
		desc.CullFace, desc.FrontCCW = uint8(c.cull), c.frontCCW
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		mustDraw(t, d, baseCall(target, mustPipeline(t, d, desc), triangleBindings(vb), 3))
		want := uniform(clearTexel)
		if c.drawn {
			want = triangleWant(false)
		}
		requireImage(t, fmt.Sprintf("cull face %d, front counterclockwise %t", c.cull, c.frontCCW), readAll(t, target), want, 2)
	}
}

// TestDrawLinesPoints draws a line and points with each cull face. A line and a point have no face, so
// no cull face drops them.
func TestDrawLinesPoints(t *testing.T) {
	d := newTestDevice(t)
	// The line runs through the centers of the texels of row 10.
	y := 1 - 10.5/float32(drawSize/2)
	line := newVertexBuffer(t, d, []drawVertex{{-1, y, 1, 1, 1}, {1, y, 1, 1, 1}})
	center := func(x, y int) drawVertex {
		return drawVertex{(float32(x)+0.5)/(drawSize/2) - 1, 1 - (float32(y)+0.5)/(drawSize/2), 1, 1, 1}
	}
	points := newVertexBuffer(t, d, []drawVertex{center(5, 7), center(40, 2), center(63, 63)})
	for cull := range 3 {
		for _, ccw := range []bool{false, true} {
			desc := drawPipelineDesc("draw_fs")
			desc.CullFace, desc.FrontCCW = uint8(cull), ccw
			p := mustPipeline(t, d, desc)

			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			c := baseCall(target, p, triangleBindings(line), 2)
			c.Topology = gpu3d.TopologyLines
			mustDraw(t, d, c)
			got := readAll(t, target)
			for row := 9; row <= 11; row++ {
				// The ends of a line are open, so the test leaves the first and the last texels out.
				for x := 2; x < drawSize-2; x++ {
					want := clearTexel
					if row == 10 {
						want = white
					}
					if texel := [4]byte(got[4*(row*drawSize+x):]); texel != want {
						t.Fatalf("line with cull face %d: texel (%d, %d) is %v, want %v", cull, x, row, texel, want)
					}
				}
			}

			clearTexture(t, target, drawClear)
			c = baseCall(target, p, triangleBindings(points), 3)
			c.Topology = gpu3d.TopologyPoints
			mustDraw(t, d, c)
			requireImage(t, fmt.Sprintf("points with cull face %d", cull), readAll(t, target), func(x, y int) [4]byte {
				switch image.Pt(x, y) {
				case image.Pt(5, 7), image.Pt(40, 2), image.Pt(63, 63):
					return white
				}
				return clearTexel
			}, 0)
		}
	}
}

// TestDrawViewport checks that a draw paints only the texels whose centers are inside its viewport,
// for a primitive that is larger than the viewport, and that the viewport places the primitive.
func TestDrawViewport(t *testing.T) {
	d := newTestDevice(t)
	p := mustPipeline(t, d, pipelineDesc("scale_vs", "draw_fs"))
	quad := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	for _, c := range []struct {
		name  string
		view  gpu3d.Viewport
		scale float32
		want  image.Rectangle
	}{
		{"whole target", gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, 1, image.Rect(0, 0, 64, 64)},
		{"part", gpu3d.Viewport{X: 8, Y: 16, W: 24, H: 32, MaxZ: 1}, 1, image.Rect(8, 16, 32, 48)},
		{"part with a larger quad", gpu3d.Viewport{X: 8, Y: 16, W: 24, H: 32, MaxZ: 1}, 4, image.Rect(8, 16, 32, 48)},
		{"half quad", gpu3d.Viewport{X: 8, Y: 16, W: 24, H: 32, MaxZ: 1}, 0.5, image.Rect(14, 24, 26, 40)},
		{"fraction", gpu3d.Viewport{X: 2.5, Y: 2.25, W: 3, H: 3.5, MaxZ: 1}, 1, image.Rect(2, 2, 5, 6)},
		{"fraction with a larger quad", gpu3d.Viewport{X: 2.5, Y: 2.25, W: 3, H: 3.5, MaxZ: 1}, 4, image.Rect(2, 2, 5, 6)},
		{"fraction above a half", gpu3d.Viewport{X: 2.75, Y: 2.75, W: 3, H: 3, MaxZ: 1}, 4, image.Rect(3, 3, 6, 6)},
		{"past the target", gpu3d.Viewport{X: 48, Y: 48, W: 32, H: 32, MaxZ: 1}, 4, image.Rect(48, 48, 64, 64)},
		{"before the target", gpu3d.Viewport{X: -16, Y: -16, W: 32, H: 32, MaxZ: 1}, 4, image.Rect(0, 0, 16, 16)},
		{"outside the target", gpu3d.Viewport{X: 64, Y: 0, W: 32, H: 32, MaxZ: 1}, 4, image.Rectangle{}},
		{"thin", gpu3d.Viewport{X: 10, Y: 10, W: 0.25, H: 20, MaxZ: 1}, 4, image.Rectangle{}},
		{"no width", gpu3d.Viewport{X: 10, Y: 10, W: 0, H: 20, MaxZ: 1}, 4, image.Rectangle{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			call := baseCall(target, p, triangleBindings(quad), 6)
			call.Viewport = c.view
			call.VSConstants = floatBytes(c.scale, c.scale, 0, 0)
			mustDraw(t, d, call)
			requireImage(t, c.name, readAll(t, target), inRect(c.want, white, clearTexel), 0)
		})
	}

	// The viewport gives the range of the depth: a vertex at the depth 0 gets MinZ.
	t.Run("depth range", func(t *testing.T) {
		probe := newDepthProbe(t, d)
		depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 1, 0)
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		call := baseCall(target, probe.pipe, triangleBindings(quad), 6)
		call.DepthTarget = depth
		call.DepthStencil = gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareAlways}
		call.Viewport = gpu3d.Viewport{W: 32, H: 64, MinZ: 0.25, MaxZ: 0.75}
		call.VSConstants = floatBytes(1, 1, 0, 0)
		mustDraw(t, d, call)
		call.Viewport.X = 32
		call.VSConstants = floatBytes(1, 1, 1, 0)
		mustDraw(t, d, call)
		probe.requireDepth("depth 0", depth, image.Rect(0, 0, 32, 64), 0.2, 0.3)
		probe.requireDepth("depth 1", depth, image.Rect(32, 0, 64, 64), 0.7, 0.8)
	})
}

// TestDrawScissor checks the scissor of a pipeline with one, and that a pipeline without one ignores
// the rectangle.
func TestDrawScissor(t *testing.T) {
	d := newTestDevice(t)
	quad := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	desc := drawPipelineDesc("draw_fs")
	plain := mustPipeline(t, d, desc)
	desc.Scissor = true
	scissor := mustPipeline(t, d, desc)
	for _, c := range []struct {
		name string
		pipe *pipelineMetal
		rect image.Rectangle
		view gpu3d.Viewport
		want image.Rectangle
	}{
		{"part", scissor, image.Rect(10, 20, 30, 25), gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rect(10, 20, 30, 25)},
		{"one texel", scissor, image.Rect(63, 63, 64, 64), gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rect(63, 63, 64, 64)},
		{"past the target", scissor, image.Rect(50, 50, 500, 500), gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rect(50, 50, 64, 64)},
		{"first texels", scissor, image.Rect(0, 0, 5, 5), gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rect(0, 0, 5, 5)},
		{"outside the target", scissor, image.Rect(64, 0, 80, 64), gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rectangle{}},
		{"empty", scissor, image.Rect(10, 10, 10, 30), gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rectangle{}},
		{"with a viewport", scissor, image.Rect(10, 20, 30, 40), gpu3d.Viewport{X: 20, Y: 30, W: 40, H: 30, MaxZ: 1}, image.Rect(20, 30, 30, 40)},
		{"apart from the viewport", scissor, image.Rect(0, 0, 10, 10), gpu3d.Viewport{X: 20, Y: 30, W: 40, H: 30, MaxZ: 1}, image.Rectangle{}},
		{"pipeline without a scissor", plain, image.Rect(10, 20, 30, 25), gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rect(0, 0, 64, 64)},
		{"pipeline without a scissor, empty", plain, image.Rectangle{}, gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}, image.Rect(0, 0, 64, 64)},
	} {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		call := baseCall(target, c.pipe, triangleBindings(quad), 6)
		call.Scissor, call.Viewport = c.rect, c.view
		mustDraw(t, d, call)
		requireImage(t, c.name, readAll(t, target), inRect(c.want, white, clearTexel), 0)
	}

	// Draws with and without a scissor share one pass: each sets its own rectangle.
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	readAll(t, target)
	red := newVertexBuffer(t, d, quadList([3]float32{1, 0, 0}))
	call := baseCall(target, scissor, triangleBindings(red), 6)
	call.Scissor = image.Rect(0, 0, 8, 8)
	mustDraw(t, d, baseCall(target, plain, triangleBindings(quad), 6))
	mustDraw(t, d, call)
	call.Pipeline = plain
	call.Viewport = gpu3d.Viewport{X: 32, Y: 32, W: 32, H: 32, MaxZ: 1}
	mustDraw(t, d, call)
	if d.encoders != 1 {
		t.Errorf("%d encoders, want 1", d.encoders)
	}
	requireImage(t, "three draws", readAll(t, target), func(x, y int) [4]byte {
		if p := image.Pt(x, y); p.In(image.Rect(0, 0, 8, 8)) || p.In(image.Rect(32, 32, 64, 64)) {
			return [4]byte{255, 0, 0, 255}
		}
		return white
	}, 0)
}

// tableEntry returns entry i of the table of table_fs as four floats.
func tableEntry(i int) [4]float32 {
	return [4]float32{float32(i%7) / 8, float32(i%5) / 4, float32(i%3) / 2, 1}
}

// tableBytes returns the first n entries of the table.
func tableBytes(n int) []byte {
	out := make([]byte, 0, 16*n)
	for i := range n {
		e := tableEntry(i)
		out = append(out, floatBytes(e[:]...)...)
	}
	return out
}

// tableTexel returns entry i of the table as the texel that a draw of it writes.
func tableTexel(i int) [4]byte {
	e := tableEntry(i)
	return [4]byte{round255(float64(e[0])), round255(float64(e[1])), round255(float64(e[2])), 255}
}

// TestDrawConstantTail draws with 65536 bytes of constants, then with 16 bytes, then with none. The
// function reads all 65536 bytes each time. The bytes that a draw does not give are 0, and never those
// of the draw before.
func TestDrawConstantTail(t *testing.T) {
	d := newTestDevice(t)
	p := mustPipeline(t, d, drawPipelineDesc("table_fs"))
	if p.fsConstants != maxConstantBytes || p.vsConstants != 0 {
		t.Fatalf("the pipeline reads %d and %d bytes of constants, want 0 and %d", p.vsConstants, p.fsConstants, maxConstantBytes)
	}
	quad := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	full := func(x, y int) [4]byte { return tableTexel(x + drawSize*y) }
	first := func(x, y int) [4]byte {
		if x == 0 && y == 0 {
			return tableTexel(0)
		}
		return [4]byte{}
	}
	zero := uniform([4]byte{})

	t.Run("one draw for each read", func(t *testing.T) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		c := baseCall(target, p, triangleBindings(quad), 6)
		c.FSConstants = tableBytes(4096)
		mustDraw(t, d, c)
		requireImage(t, "65536 bytes", readAll(t, target), full, 0)
		c.FSConstants = tableBytes(1)
		mustDraw(t, d, c)
		requireImage(t, "16 bytes", readAll(t, target), first, 0)
		c.FSConstants = nil
		mustDraw(t, d, c)
		requireImage(t, "no bytes", readAll(t, target), zero, 0)
	})
	t.Run("one render pass", func(t *testing.T) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		readAll(t, target)
		scissorDesc := drawPipelineDesc("table_fs")
		scissorDesc.Scissor = true
		sp := mustPipeline(t, d, scissorDesc)
		c := baseCall(target, sp, triangleBindings(quad), 6)
		for i, constants := range [][]byte{tableBytes(4096), tableBytes(1), nil, tableBytes(4096), {}, tableBytes(2)} {
			c.FSConstants = constants
			c.Scissor = image.Rect(0, 10*i, drawSize, 10*i+10)
			mustDraw(t, d, c)
		}
		if d.encoders != 1 {
			t.Errorf("%d encoders, want 1", d.encoders)
		}
		requireImage(t, "six draws", readAll(t, target), func(x, y int) [4]byte {
			if y >= 60 {
				return clearTexel
			}
			switch i := x + drawSize*y; y / 10 {
			case 0, 3:
				return tableTexel(i)
			case 5:
				// Rows 50 to 59 do not hold the entries 0 and 1.
			}
			return [4]byte{}
		}, 0)
	})
	t.Run("constants above the declared size", func(t *testing.T) {
		// bias_fs reads 16 bytes. A draw gives more, and the function gets the first 16.
		bias := mustPipeline(t, d, drawPipelineDesc("bias_fs"))
		if bias.fsConstants != 16 {
			t.Fatalf("the pipeline reads %d bytes of constants, want 16", bias.fsConstants)
		}
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		black := newVertexBuffer(t, d, quadList([3]float32{0, 0, 0}))
		c := baseCall(target, bias, triangleBindings(black), 6)
		c.FSConstants = append(floatBytes(0.2, 0.4, 0.6, 0), tableBytes(4095)...)
		// The vertex function has no constants, and the draw gives some.
		c.VSConstants = tableBytes(4)
		mustDraw(t, d, c)
		requireImage(t, "first constant", readAll(t, target), uniform(clearTexel), 0)
	})
}

// TestDrawConstantsMany gives each of 4096 draws its own constants: one draw for each texel. The
// constants fill more than one chunk of the ring, and the draws more than one command buffer.
func TestDrawConstantsMany(t *testing.T) {
	d := newTestDevice(t)
	desc := pipelineDesc("scale_vs", "bias_fs")
	desc.Scissor = true
	p := mustPipeline(t, d, desc)
	quad := newVertexBuffer(t, d, quadList([3]float32{0, 0, 0}))
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	readAll(t, target)
	serial := d.serial
	color := func(i int) [4]float32 {
		return [4]float32{float32(i%64) / 64, float32(i/64) / 64, float32(i%5) / 4, 1}
	}
	c := baseCall(target, p, triangleBindings(quad), 6)
	c.VSConstants = floatBytes(1, 1, 0, 0)
	for i := range drawSize * drawSize {
		rgba := color(i)
		c.FSConstants = floatBytes(rgba[:]...)
		c.Scissor = image.Rect(i%64, i/64, i%64+1, i/64+1)
		mustDraw(t, d, c)
		if d.pendingBytes > maxPendingBytes {
			t.Fatalf("draw %d: %d pending bytes", i, d.pendingBytes)
		}
	}
	if got := d.serial - serial; got != 4 {
		t.Errorf("4096 draws took %d command buffers, want 4", got)
	}
	requireImage(t, "4096 draws", readAll(t, target), func(x, y int) [4]byte {
		rgba := color(x + 64*y)
		return [4]byte{round255(float64(rgba[0])), round255(float64(rgba[1])), round255(float64(rgba[2])), 255}
	}, 1)

	// The vertex constants were the same in each draw, so the ring holds them once for each chunk and
	// each command buffer, and the chunks of the complete command buffers are free again.
	if n := len(d.ring.full); n != 0 {
		t.Errorf("%d full chunks after the read, want 0", n)
	}
	if n := len(d.ring.free); n > maxFreeChunks {
		t.Errorf("%d free chunks, the limit is %d", n, maxFreeChunks)
	}
}

// TestDrawConstantMemory gives each of 8192 draws 65536 bytes of constants of its own, 512 MiB in all,
// without a read. The ring holds the constants of the command buffers in flight and of the open one
// only, so its memory has a limit that does not grow with the draws.
func TestDrawConstantMemory(t *testing.T) {
	d := newTestDevice(t)
	desc := drawPipelineDesc("table_fs")
	desc.Scissor = true
	p := mustPipeline(t, d, desc)
	quad := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	readAll(t, target)
	// Each command buffer takes maxPendingBytes of constants at most, and maxInflight of them are in
	// flight beside the open one.
	const limit = (maxInflight+1)*maxPendingBytes/ringChunkBytes + maxFreeChunks + 2
	allocated, serial := d.dev.currentAllocatedSize(), d.serial
	constants := tableBytes(4096)
	c := baseCall(target, p, triangleBindings(quad), 6)
	const draws = 8192
	for i := range draws {
		// Entry i of the table is the color of texel i of the target, and each draw has another table.
		texel := i % 4096
		copy(constants[16*texel:], floatBytes(float32(i%256)/255, float32(i/256)/255, 0, 1))
		c.FSConstants = constants
		c.Scissor = image.Rect(texel%64, texel/64, texel%64+1, texel/64+1)
		mustDraw(t, d, c)
		if n := len(d.ring.full) + len(d.ring.free) + 1; n > limit {
			t.Fatalf("draw %d: the ring has %d chunks, the limit is %d", i, n, limit)
		}
		if len(d.inflight) > maxInflight {
			t.Fatalf("draw %d: %d command buffers in flight", i, len(d.inflight))
		}
	}
	if got, want := d.serial-serial, uint64(draws*maxConstantBytes/maxPendingBytes); got != want {
		t.Errorf("%d draws took %d command buffers, want %d", draws, got, want)
	}
	if now := d.dev.currentAllocatedSize(); now > allocated+limit*ringChunkBytes+(64<<20) {
		t.Errorf("the device memory grew from %d to %d bytes", allocated, now)
	}
	requireImage(t, "the last draw of each texel", readAll(t, target), func(x, y int) [4]byte {
		i := 4096 + x + 64*y
		return [4]byte{byte(i % 256), byte(i / 256), 0, 255}
	}, 0)
	if n := len(d.ring.full); n != 0 || len(d.ring.free) > maxFreeChunks {
		t.Errorf("%d full chunks and %d free chunks after the read, want 0 and at most %d", n, len(d.ring.free), maxFreeChunks)
	}
}

// TestDrawBlend checks the blend of a target with alpha.
func TestDrawBlend(t *testing.T) {
	d := newTestDevice(t)
	red := newVertexBuffer(t, d, quadList([3]float32{1, 0, 0}))
	for _, c := range []struct {
		name  string
		blend gpu3d.Blend
		want  [4]byte
	}{
		{"off", gpu3d.Blend{WriteMask: 15}, [4]byte{255, 0, 0, 128}},
		{"source alpha", gpu3d.Blend{
			Enable: true, WriteMask: 15,
			SrcRGB: gpu3d.BlendSrcAlpha, DstRGB: gpu3d.BlendInvSrcAlpha,
			SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendInvSrcAlpha,
		}, [4]byte{153, 51, 77, 255}},
		{"add", gpu3d.Blend{
			Enable: true, WriteMask: 15,
			SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendZero, DstA: gpu3d.BlendOne,
		}, [4]byte{255, 102, 153, 255}},
		{"subtract", gpu3d.Blend{
			Enable: true, WriteMask: 15, OpRGB: 1, OpA: 1,
			SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendOne,
		}, [4]byte{204, 0, 0, 0}},
		{"reverse subtract", gpu3d.Blend{
			Enable: true, WriteMask: 15, OpRGB: 2, OpA: 2,
			SrcRGB: gpu3d.BlendSrcAlpha, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendOne,
		}, [4]byte{0, 102, 153, 128}},
		{"min", gpu3d.Blend{
			Enable: true, WriteMask: 15, OpRGB: 3, OpA: 3,
			SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendOne,
		}, [4]byte{51, 0, 0, 128}},
		{"max", gpu3d.Blend{
			Enable: true, WriteMask: 15, OpRGB: 4, OpA: 4,
			SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendOne,
		}, [4]byte{255, 102, 153, 255}},
		{"destination color and alpha", gpu3d.Blend{
			Enable: true, WriteMask: 15,
			SrcRGB: gpu3d.BlendDstColor, DstRGB: gpu3d.BlendInvDstAlpha, SrcA: gpu3d.BlendDstAlpha, DstA: gpu3d.BlendZero,
		}, [4]byte{51, 0, 0, 128}},
		// A color factor in the alpha blend is the alpha factor of the same side.
		{"color factors in the alpha blend", gpu3d.Blend{
			Enable: true, WriteMask: 15,
			SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendZero, SrcA: gpu3d.BlendSrcColor, DstA: gpu3d.BlendInvSrcColor,
		}, [4]byte{255, 0, 0, 191}},
		// The saturate factor is min(As, 1 - Ad) for the color, here 0, and 1 for the alpha.
		{"saturate", gpu3d.Blend{
			Enable: true, WriteMask: 15,
			SrcRGB: gpu3d.BlendSrcAlphaSaturate, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendSrcAlphaSaturate, DstA: gpu3d.BlendZero,
		}, [4]byte{51, 102, 153, 128}},
	} {
		desc := drawPipelineDesc("alpha_fs")
		desc.Blend = c.blend
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		mustDraw(t, d, baseCall(target, mustPipeline(t, d, desc), triangleBindings(red), 6))
		got := readTexture(t, target, image.Rect(30, 30, 31, 31), 4)
		for i := range 4 {
			if diff := int(got[i]) - int(c.want[i]); diff < -1 || diff > 1 {
				t.Errorf("%s: texel %v, want %v", c.name, got, c.want)
				break
			}
		}
	}

	for _, f := range []uint8{7, 8, 0x17, 0x18} {
		for field := range 4 {
			b := gpu3d.Blend{Enable: true, WriteMask: 15, SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendOne}
			*[]*uint8{&b.SrcRGB, &b.DstRGB, &b.SrcA, &b.DstA}[field] = f
			desc := drawPipelineDesc("draw_fs")
			desc.Blend = b
			_, err := d.NewPipeline(desc)
			requireError(t, fmt.Sprintf("blend factor %#x", f), err, "metal: constant blend factors are not supported")
			// The factor has no effect without blending.
			desc.Blend.Enable = false
			mustPipeline(t, d, desc)
		}
	}
}

// TestDrawBlendNoAlpha checks the blend of a target without alpha. The alpha of such a target reads as
// 1 in a factor, whatever the unused byte of the texture holds.
func TestDrawBlendNoAlpha(t *testing.T) {
	d := newTestDevice(t)
	white := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	for _, f := range []struct {
		name   string
		format gpu3d.Format
		alpha  bool
		bgra   bool
	}{
		{"RGBX8", gpu3d.FormatRGBX8, false, false},
		{"BGRX8", gpu3d.FormatBGRX8, false, true},
		{"R8", gpu3d.FormatR8, false, false},
		{"RGBA8", gpu3d.FormatRGBA8, true, false},
		{"BGRA8", gpu3d.FormatBGRA8, true, true},
	} {
		for _, c := range []struct {
			name      string
			blend     gpu3d.Blend
			alpha, no [3]byte // the color for a target with alpha and without, in R, G, B order
		}{
			// The target has the color (0.2, 0.4, 0.6) and the stored alpha 0. The source is white with
			// the alpha 0.5.
			{"destination alpha", gpu3d.Blend{
				Enable: true, WriteMask: 15,
				SrcRGB: gpu3d.BlendDstAlpha, DstRGB: gpu3d.BlendZero, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero,
			}, [3]byte{0, 0, 0}, [3]byte{255, 255, 255}},
			{"inverse destination alpha", gpu3d.Blend{
				Enable: true, WriteMask: 15,
				SrcRGB: gpu3d.BlendInvDstAlpha, DstRGB: gpu3d.BlendZero, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero,
			}, [3]byte{255, 255, 255}, [3]byte{0, 0, 0}},
			{"destination alpha on the destination", gpu3d.Blend{
				Enable: true, WriteMask: 15,
				SrcRGB: gpu3d.BlendZero, DstRGB: gpu3d.BlendDstAlpha, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero,
			}, [3]byte{0, 0, 0}, [3]byte{51, 102, 153}},
			{"saturate", gpu3d.Blend{
				Enable: true, WriteMask: 15,
				SrcRGB: gpu3d.BlendSrcAlphaSaturate, DstRGB: gpu3d.BlendOne, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero,
			}, [3]byte{179, 230, 255}, [3]byte{51, 102, 153}},
		} {
			target := newDrawTarget(t, d, f.format)
			clearTexture(t, target, [4]float32{0.2, 0.4, 0.6, 0})
			desc := drawPipelineDesc("alpha_fs")
			desc.TargetFormat, desc.Blend = f.format, c.blend
			mustDraw(t, d, baseCall(target, mustPipeline(t, d, desc), triangleBindings(white), 6))
			want := c.no
			if f.alpha {
				want = c.alpha
			}
			if f.bgra {
				want[0], want[2] = want[2], want[0]
			}
			n := 3
			if f.format == gpu3d.FormatR8 {
				n = 1
			}
			got := readTexture(t, target, image.Rect(30, 30, 31, 31), 4)
			for i := range n {
				if diff := int(got[i]) - int(want[i]); diff < -1 || diff > 1 {
					t.Errorf("%s, %s: texel %v, want %v", f.name, c.name, got, want[:n])
					break
				}
			}
			if n == 3 && !f.alpha && got[3] != 255 {
				t.Errorf("%s, %s: the alpha reads %d, want 255", f.name, c.name, got[3])
			}
		}
	}
}

func TestColorWriteMaskOf(t *testing.T) {
	// gpu3d has R in bit 0, and Metal has R in bit 3.
	want := [16]mtlColorWriteMask{0, 8, 4, 12, 2, 10, 6, 14, 1, 9, 5, 13, 3, 11, 7, 15}
	for mask, w := range want {
		if got := colorWriteMaskOf(uint8(mask)); got != w {
			t.Errorf("colorWriteMaskOf(%d) = %d, want %d", mask, got, w)
		}
	}
	if colorWriteMaskOf(1) != mtlColorWriteMaskRed || colorWriteMaskOf(2) != mtlColorWriteMaskGreen ||
		colorWriteMaskOf(4) != mtlColorWriteMaskBlue || colorWriteMaskOf(8) != mtlColorWriteMaskAlpha {
		t.Error("a channel of gpu3d is not the same channel of Metal")
	}
}

// TestDrawWriteMask draws with each write mask, with blending and without it. A channel outside the
// mask keeps the color of the clear.
func TestDrawWriteMask(t *testing.T) {
	d := newTestDevice(t)
	white := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	for _, f := range []struct {
		format gpu3d.Format
		order  [4]int // the byte of each channel R, G, B, A
	}{
		{gpu3d.FormatRGBA8, [4]int{0, 1, 2, 3}},
		{gpu3d.FormatBGRA8, [4]int{2, 1, 0, 3}},
	} {
		for _, blend := range []bool{false, true} {
			for mask := range 16 {
				target := newDrawTarget(t, d, f.format)
				clearTexture(t, target, [4]float32{0.2, 0.4, 0.6, 0.8})
				desc := drawPipelineDesc("draw_fs")
				desc.TargetFormat = f.format
				desc.Blend = gpu3d.Blend{WriteMask: uint8(mask)}
				if blend {
					desc.Blend = gpu3d.Blend{
						Enable: true, WriteMask: uint8(mask),
						SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendZero, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero,
					}
				}
				mustDraw(t, d, baseCall(target, mustPipeline(t, d, desc), triangleBindings(white), 6))
				got := readTexture(t, target, image.Rect(30, 30, 31, 31), 4)
				clear := [4]byte{51, 102, 153, 204}
				for ch := range 4 {
					want := clear[ch]
					if mask&(1<<ch) != 0 {
						want = 255
					}
					if got[f.order[ch]] != want {
						t.Errorf("format %d, blend %t, mask %d: texel %v, channel %d is %d, want %d", f.format, blend, mask, got, ch, got[f.order[ch]], want)
					}
				}
			}
		}
	}
}

func TestStencilOperations(t *testing.T) {
	want := map[uint8]mtlStencilOperation{
		gpu3d.StencilKeep:     0,
		gpu3d.StencilZero:     1,
		gpu3d.StencilReplace:  2,
		gpu3d.StencilIncr:     3,
		gpu3d.StencilDecr:     4,
		gpu3d.StencilIncrWrap: 6,
		gpu3d.StencilDecrWrap: 7,
		gpu3d.StencilInvert:   5,
	}
	if len(stencilOperations) != len(want) {
		t.Fatalf("the table has %d operations, want %d", len(stencilOperations), len(want))
	}
	for op, w := range want {
		if got := stencilOperations[op]; got != w {
			t.Errorf("stencil operation %d maps to %d, want %d", op, got, w)
		}
	}
	// The numbers of virgl, which the table must not take as the numbers of Metal.
	if gpu3d.StencilInvert != 7 || gpu3d.StencilIncrWrap != 5 || gpu3d.StencilDecrWrap != 6 {
		t.Error("the stencil operations of gpu3d changed")
	}
	for f := range uint8(8) {
		if got := compareFunctions[f]; got != mtlCompareFunction(f) {
			t.Errorf("compare function %d maps to %d", f, got)
		}
	}
}

// TestDrawStencilOps runs each stencil operation on the GPU, as the operation of each of the three
// results of the tests, and reads the stencil that it wrote.
func TestDrawStencilOps(t *testing.T) {
	d := newTestDevice(t)
	probe := newDepthProbe(t, d)
	all := image.Rect(0, 0, drawSize, drawSize)
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	for _, c := range []struct {
		name       string
		op         uint8
		start, ref uint8
		writeMask  uint8
		want       uint8
	}{
		{"keep", gpu3d.StencilKeep, 5, 9, 255, 5},
		{"zero", gpu3d.StencilZero, 5, 9, 255, 0},
		{"replace", gpu3d.StencilReplace, 5, 9, 255, 9},
		{"increment", gpu3d.StencilIncr, 5, 9, 255, 6},
		{"increment at the end", gpu3d.StencilIncr, 255, 9, 255, 255},
		{"decrement", gpu3d.StencilDecr, 5, 9, 255, 4},
		{"decrement at the end", gpu3d.StencilDecr, 0, 9, 255, 0},
		{"increment and wrap", gpu3d.StencilIncrWrap, 5, 9, 255, 6},
		{"increment and wrap at the end", gpu3d.StencilIncrWrap, 255, 9, 255, 0},
		{"decrement and wrap", gpu3d.StencilDecrWrap, 5, 9, 255, 4},
		{"decrement and wrap at the end", gpu3d.StencilDecrWrap, 0, 9, 255, 255},
		{"invert", gpu3d.StencilInvert, 0x35, 9, 255, 0xca},
		{"replace with a write mask", gpu3d.StencilReplace, 0x50, 0xff, 0x0f, 0x5f},
		{"invert with a write mask", gpu3d.StencilInvert, 0x35, 9, 0xf0, 0xc5},
	} {
		for _, result := range []string{"pass", "stencil fail", "depth fail"} {
			depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 0.5, c.start)
			face := gpu3d.StencilFace{Func: gpu3d.CompareAlways}
			ds := gpu3d.DepthStencil{StencilTest: true, ReadMask: 255, WriteMask: c.writeMask, StencilRef: c.ref}
			switch result {
			case "pass":
				face.PassOp = c.op
			case "stencil fail":
				face.Func, face.FailOp = gpu3d.CompareNever, c.op
			case "depth fail":
				face.DepthFailOp = c.op
				ds.DepthTest, ds.DepthFunc = true, gpu3d.CompareNever
			}
			ds.Front, ds.Back = face, face
			call := baseCall(target, probe.pipe, triangleBindings(probe.quad), 6)
			call.DepthTarget, call.DepthStencil = depth, ds
			call.VSConstants = floatBytes(1, 1, 0.25, 0)
			mustDraw(t, d, call)
			probe.requireStencil(c.name+", "+result, depth, all, c.want)
			// No operation of the stencil changes the depth.
			probe.requireDepth(c.name+", "+result, depth, all, 0.45, 0.55)
		}
	}
}

// TestDrawStencilTest checks the compare of the stencil test with its masks, and that each face has its
// own state.
func TestDrawStencilTest(t *testing.T) {
	d := newTestDevice(t)
	probe := newDepthProbe(t, d)
	all := image.Rect(0, 0, drawSize, drawSize)
	for _, c := range []struct {
		name     string
		fn       uint8
		ref      uint8
		readMask uint8
		stored   uint8
		pass     bool
	}{
		{"never", gpu3d.CompareNever, 5, 255, 5, false},
		{"always", gpu3d.CompareAlways, 5, 255, 9, true},
		{"equal", gpu3d.CompareEqual, 5, 255, 5, true},
		{"not equal", gpu3d.CompareNotEqual, 5, 255, 5, false},
		// The reference is on the left: the test passes when the reference is less than the stored value.
		{"less", gpu3d.CompareLess, 5, 255, 9, true},
		{"less, greater reference", gpu3d.CompareLess, 9, 255, 5, false},
		{"less or equal", gpu3d.CompareLEqual, 5, 255, 5, true},
		{"greater", gpu3d.CompareGreater, 9, 255, 5, true},
		{"greater, less reference", gpu3d.CompareGreater, 5, 255, 9, false},
		{"greater or equal", gpu3d.CompareGEqual, 5, 255, 9, false},
		{"equal with a read mask", gpu3d.CompareEqual, 0x1f, 0x0f, 0x2f, true},
		{"equal without a read mask", gpu3d.CompareEqual, 0x1f, 0xff, 0x2f, false},
	} {
		depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 1, c.stored)
		face := gpu3d.StencilFace{Func: c.fn}
		got := probe.passes(depth, 0.5, gpu3d.DepthStencil{StencilTest: true, Front: face, Back: face, ReadMask: c.readMask, StencilRef: c.ref})
		want := black
		if c.pass {
			want = white
		}
		requireImage(t, c.name, got, uniform(want), 0)
	}

	// The quad is counterclockwise in clip space. It is a front face only with a counterclockwise front.
	for _, ccw := range []bool{false, true} {
		desc := pipelineDesc("scale_vs", "draw_fs")
		desc.HasDepth, desc.FrontCCW = true, ccw
		p := mustPipeline(t, d, desc)
		depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 1, 0)
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		call := baseCall(target, p, triangleBindings(probe.quad), 6)
		call.DepthTarget = depth
		call.VSConstants = floatBytes(1, 1, 0.5, 0)
		call.DepthStencil = gpu3d.DepthStencil{
			StencilTest: true, ReadMask: 255, WriteMask: 255, StencilRef: 0x11,
			Front: gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace},
			Back:  gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilInvert},
		}
		mustDraw(t, d, call)
		want := uint8(0xff)
		if ccw {
			want = 0x11
		}
		probe.requireStencil(fmt.Sprintf("front counterclockwise %t", ccw), depth, all, want)
	}
}

// TestDrawDepthTest checks the depth test, the depth write, and that a draw without the depth test
// writes no depth.
func TestDrawDepthTest(t *testing.T) {
	d := newTestDevice(t)
	probe := newDepthProbe(t, d)
	all := image.Rect(0, 0, drawSize, drawSize)
	for _, c := range []struct {
		name       string
		fn         uint8
		z          float32
		pass       bool
		test       bool
		write      bool
		wantStored float32
	}{
		{"less, nearer", gpu3d.CompareLess, 0.25, true, true, true, 0.25},
		{"less, farther", gpu3d.CompareLess, 0.75, false, true, true, 0.5},
		{"less, no write", gpu3d.CompareLess, 0.25, true, true, false, 0.5},
		{"greater, farther", gpu3d.CompareGreater, 0.75, true, true, true, 0.75},
		{"greater, nearer", gpu3d.CompareGreater, 0.25, false, true, true, 0.5},
		{"equal", gpu3d.CompareEqual, 0.5, true, true, true, 0.5},
		{"not equal", gpu3d.CompareNotEqual, 0.5, false, true, true, 0.5},
		{"less or equal", gpu3d.CompareLEqual, 0.5, true, true, true, 0.5},
		{"greater or equal", gpu3d.CompareGEqual, 0.25, false, true, true, 0.5},
		{"never", gpu3d.CompareNever, 0.25, false, true, true, 0.5},
		{"always", gpu3d.CompareAlways, 0.75, true, true, true, 0.75},
		// The depth write needs the depth test, as in OpenGL.
		{"no test, write", gpu3d.CompareNever, 0.25, true, false, true, 0.5},
		{"no test", gpu3d.CompareLess, 0.75, true, false, false, 0.5},
	} {
		depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 0.5, 0)
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		call := baseCall(target, probe.pipe, triangleBindings(probe.quad), 6)
		call.DepthTarget = depth
		call.DepthStencil = gpu3d.DepthStencil{DepthTest: c.test, DepthWrite: c.write, DepthFunc: c.fn}
		call.VSConstants = floatBytes(1, 1, c.z, 0)
		mustDraw(t, d, call)
		want := clearTexel
		if c.pass {
			want = white
		}
		requireImage(t, c.name, readAll(t, target), uniform(want), 0)
		probe.requireDepth(c.name, depth, all, c.wantStored-0.05, c.wantStored+0.05)
	}
}

// TestDepthStencilCache checks that the cache of depth and stencil states holds at most maxStateCache
// states, that equal states share one, and that a state of a full cache still draws.
func TestDepthStencilCache(t *testing.T) {
	d := newTestDevice(t)
	probe := newDepthProbe(t, d)
	depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 1, 7)
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	call := baseCall(target, probe.pipe, triangleBindings(probe.quad), 6)
	call.DepthTarget = depth
	call.VSConstants = floatBytes(1, 1, 0.5, 0)
	equal := gpu3d.StencilFace{Func: gpu3d.CompareEqual}

	// Without a test, the functions and the masks select no state.
	for i := range 20 {
		call.DepthStencil = gpu3d.DepthStencil{DepthFunc: uint8(i % 8), DepthWrite: i%2 == 0, ReadMask: uint8(i), StencilRef: uint8(i)}
		mustDraw(t, d, call)
	}
	if n := len(d.depthStencils); n != 1 {
		t.Fatalf("%d states for draws without a test, want 1", n)
	}
	// The reference is no part of a state.
	for ref := range 256 {
		call.DepthStencil = gpu3d.DepthStencil{StencilTest: true, Front: equal, Back: equal, ReadMask: 255, StencilRef: uint8(ref)}
		mustDraw(t, d, call)
	}
	if n := len(d.depthStencils); n != 2 {
		t.Fatalf("%d states after 256 references, want 2", n)
	}
	for i := range 3 * maxStateCache {
		clearTexture(t, target, drawClear)
		call.DepthStencil = gpu3d.DepthStencil{
			StencilTest: true, Front: equal, Back: equal,
			ReadMask: uint8(0x80 | i&0x7f), WriteMask: uint8(i >> 7), StencilRef: 7,
		}
		mustDraw(t, d, call)
		if n := len(d.depthStencils); n > maxStateCache {
			t.Fatalf("draw %d: %d states, the limit is %d", i, n, maxStateCache)
		}
	}
	// The stencil 7 equals the reference under each of the masks, so the last draw painted.
	requireImage(t, "last draw", readAll(t, target), uniform(white), 0)
}

// instanceCell is the side of one cell of the instance tests, in texels. A cell is 0.5 wide in clip
// space.
const instanceCell = drawSize / 4

// Colors of the instance tests.
var (
	instanceRed   = [3]float32{1, 0, 0}
	instanceGreen = [3]float32{0, 1, 0}
)

// cellCorners returns the six corners of the two triangles of cell (0, 0), the top left cell.
func cellCorners() []float32 {
	return []float32{-1, 1, -0.5, 1, -1, 0.5, -1, 0.5, -0.5, 1, -0.5, 0.5}
}

// instancePipeline returns the pipeline of inst_vs. Buffer 0 holds the corners, which are data of each
// vertex. Buffer 1 holds the offsets with the divisor offDiv. Buffer 2 holds the colors with the
// divisor colDiv.
func instancePipeline(offDiv, colDiv int) gpu3d.PipelineDesc {
	return gpu3d.PipelineDesc{
		VertexSource:   testMSL,
		FragmentSource: testMSL,
		VertexEntry:    "inst_vs",
		FragmentEntry:  "draw_fs",
		Attributes: []gpu3d.Attribute{
			{Slot: 0, Buffer: 0, Format: gpu3d.FormatRG32F},
			{Slot: 1, Buffer: 1, Format: gpu3d.FormatRG32F, Divisor: offDiv},
			{Slot: 2, Buffer: 2, Format: gpu3d.FormatRGB32F, Divisor: colDiv},
		},
		Blend: gpu3d.Blend{WriteMask: 15},
	}
}

// instanceBindings binds the corners, the offsets, and the colors to the buffers 0, 1, and 2.
func instanceBindings(corners, offsets, colors gpu3d.Buffer) []gpu3d.VertexBuffer {
	return []gpu3d.VertexBuffer{
		{Buffer: corners, Stride: 8},
		{Buffer: offsets, Stride: 8},
		{Buffer: colors, Stride: 12},
	}
}

// cellsWant returns the texels of a target with the color of cells[i] in cell (i, row). Each other
// texel keeps the clear color.
func cellsWant(row int, cells ...[3]float32) func(x, y int) [4]byte {
	return func(x, y int) [4]byte {
		col := x / instanceCell
		if y/instanceCell != row || col >= len(cells) {
			return clearTexel
		}
		return texelOf(cells[col])
	}
}

// TestDrawInstanced draws one cell four times. The offsets step once for each instance, and the colors
// step once for each two instances. The indexed draw gives two instances in the second row.
func TestDrawInstanced(t *testing.T) {
	d := newTestDevice(t)
	t.Run("draw", func(t *testing.T) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		p := mustPipeline(t, d, instancePipeline(1, 2))
		corners := floatBuffer(t, d, cellCorners()...)
		offsets := floatBuffer(t, d, 0, 0, 0.5, 0, 1, 0, 1.5, 0)
		colors := floatBuffer(t, d, 1, 0, 0, 0, 1, 0)
		c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
		c.Instances = 4
		mustDraw(t, d, c)
		requireImage(t, "four instances", readAll(t, target),
			cellsWant(0, instanceRed, instanceRed, instanceGreen, instanceGreen), 0)
	})
	t.Run("indexed", func(t *testing.T) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		p := mustPipeline(t, d, instancePipeline(1, 1))
		corners := floatBuffer(t, d, -1, 1, -0.5, 1, -1, 0.5, -0.5, 0.5)
		offsets := floatBuffer(t, d, 0, -0.5, 0.5, -0.5)
		colors := floatBuffer(t, d, 0, 1, 0, 1, 0, 0)
		c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
		c.IndexBuffer = newIndexBuffer(t, d, []uint32{0, 1, 2, 2, 1, 3}, 2, 0)
		c.IndexSize = 2
		c.Instances = 2
		mustDraw(t, d, c)
		requireImage(t, "two indexed instances", readAll(t, target), cellsWant(1, instanceGreen, instanceRed), 0)

		// An indexed draw tests the data of each instance too.
		c.Instances = 3
		requireError(t, "three indexed instances", d.Draw(c), "metal: DrawCall.VertexBuffers[1] needs 24 bytes, the buffer has 16")
	})
	t.Run("one instance", func(t *testing.T) {
		// Instances 0 and 1 both draw instance 0.
		for _, n := range []int{0, 1} {
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			p := mustPipeline(t, d, instancePipeline(1, 1))
			corners := floatBuffer(t, d, cellCorners()...)
			offsets := floatBuffer(t, d, 0.5, 0)
			colors := floatBuffer(t, d, 0, 1, 0)
			c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
			c.Instances = n
			mustDraw(t, d, c)
			requireImage(t, "one instance", readAll(t, target), cellsWant(0, [3]float32{0.2, 0.4, 0.6}, instanceGreen), 0)
		}
	})
	t.Run("divisor", func(t *testing.T) {
		// The colors step once for each three instances: five instances read two colors.
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		p := mustPipeline(t, d, instancePipeline(1, 3))
		corners := floatBuffer(t, d, cellCorners()...)
		offsets := floatBuffer(t, d, 0, 0, 0.5, 0, 1, 0, 1.5, 0)
		colors := floatBuffer(t, d, 1, 0, 0, 0, 1, 0)
		c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
		c.Instances = 4
		mustDraw(t, d, c)
		requireImage(t, "divisor 3", readAll(t, target),
			cellsWant(0, instanceRed, instanceRed, instanceRed, instanceGreen), 0)
	})
}

// TestDrawInstanceRange refuses a draw whose instances read past the end of a buffer of per-instance
// data. The last instance i reads element i / d of an attribute with the divisor d.
func TestDrawInstanceRange(t *testing.T) {
	d := newTestDevice(t)
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	p := mustPipeline(t, d, instancePipeline(1, 2))
	corners := floatBuffer(t, d, cellCorners()...)
	offsets := floatBuffer(t, d, 0, 0, 0.5, 0, 1, 0, 1.5, 0)
	colors := floatBuffer(t, d, 1, 0, 0, 0, 1, 0)
	c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
	c.Instances = 4
	mustDraw(t, d, c)
	c.Instances = 5
	requireError(t, "5 instances", d.Draw(c), "DrawCall.VertexBuffers[1] needs 40 bytes, the buffer has 32")
	c.VertexBuffers[1].Buffer = floatBuffer(t, d, 0, 0, 0.5, 0, 1, 0, 1.5, 0, 0, -0.5, 0.5, -0.5)
	c.Instances = 6
	requireError(t, "6 instances", d.Draw(c), "DrawCall.VertexBuffers[2] needs 36 bytes, the buffer has 24")
}

// TestDrawVertexFormats reads each vertex format. A format with less than four components gets
// (0, 0, 0, 1) for the others.
func TestDrawVertexFormats(t *testing.T) {
	d := newTestDevice(t)
	corners := floatBuffer(t, d, cellCorners()...)
	cell := image.Rect(0, 0, instanceCell, instanceCell)
	for _, c := range []struct {
		name   string
		vs     string
		format gpu3d.Format
		data   []byte
		stride int
		want   [4]byte
	}{
		// The stride 0 gives each vertex the same element.
		{"two unsigned 16-bit integers", "uint_vs", gpu3d.FormatRG16Uint, []byte{40, 0, 80, 0}, 0, [4]byte{40, 80, 0, 255}},
		{"four normalized bytes", "draw_vs", gpu3d.FormatRGBA8Vertex, []byte{51, 102, 204, 255}, 0, [4]byte{51, 102, 204, 255}},
		{"one float", "draw_vs", gpu3d.FormatR32F, floatBytes(0.4), 0, [4]byte{102, 0, 0, 255}},
		{"two floats", "draw_vs", gpu3d.FormatRG32F, floatBytes(0.4, 0.8), 0, [4]byte{102, 204, 0, 255}},
		{"three floats", "draw_vs", gpu3d.FormatRGB32F, floatBytes(0.4, 0.8, 0.2), 0, [4]byte{102, 204, 51, 255}},
		{"four floats", "draw_vs", gpu3d.FormatRGBA32F, floatBytes(0.4, 0.8, 0.2, 0.5), 0, [4]byte{102, 204, 51, 255}},
		// A stride above the size of the element: six elements, 20 bytes apart.
		{"three floats with a stride", "draw_vs", gpu3d.FormatRGB32F, bytes.Repeat(append(floatBytes(0.4, 0.8, 0.2), 0xee, 0xee, 0xee, 0xee, 0xee, 0xee, 0xee, 0xee), 6)[:112], 20, [4]byte{102, 204, 51, 255}},
		// A stride below the size of the element: the elements overlap.
		{"two floats with a short stride", "draw_vs", gpu3d.FormatRG32F, floatBytes(0.4, 0.4, 0.4, 0.4, 0.4, 0.4, 0.4), 4, [4]byte{102, 102, 0, 255}},
	} {
		desc := pipelineDesc(c.vs, "draw_fs")
		desc.Attributes[1].Format = c.format
		p := mustPipeline(t, d, desc)
		vals := mustBuffer(t, d, gpu3d.BufferDesc{Size: len(c.data), Usage: gpu3d.UsageVertex})
		if err := vals.Update(0, c.data); err != nil {
			t.Fatal(err)
		}
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		mustDraw(t, d, baseCall(target, p, []gpu3d.VertexBuffer{{Buffer: corners, Stride: 8}, {Buffer: vals, Stride: c.stride}}, 6))
		requireImage(t, c.name, readAll(t, target), inRect(cell, c.want, clearTexel), 0)
	}
}

// TestDrawIndexedOutsideBuffer draws with indexes and a vertex buffer that ends before its first
// element. The device cannot test the indexes, and the caller keeps them inside the buffer, so such a
// draw reads no vertex of that buffer in fact. The slot reads zeros, and the draw is no error.
func TestDrawIndexedOutsideBuffer(t *testing.T) {
	d := newTestDevice(t)
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	c := f.call(3)
	c.IndexBuffer, c.IndexSize = f.ib, 2
	c.VertexBuffers[1].Offset = 56
	mustDraw(t, d, c)
	requireImage(t, "colors outside the buffer", readAll(t, f.target), func(x, y int) [4]byte {
		if _, inside := triangleColor(x, y); inside {
			return black
		}
		return clearTexel
	}, 0)
	// The next draw of the pass binds the buffer again.
	c.VertexBuffers[1].Offset = 8
	mustDraw(t, d, c)
	requireImage(t, "colors inside the buffer", readAll(t, f.target), triangleWant(false), 2)
}

// sourceTexels are the texels of the 2 x 2 texture of the sampler tests, in rows.
var sourceTexels = [4][4]byte{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 128}}

// newSourceTexture returns the 2 x 2 texture of sourceTexels.
func newSourceTexture(t *testing.T, d *DeviceMetal) *textureMetal {
	t.Helper()
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 2, Height: 2, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	var data []byte
	for _, texel := range sourceTexels {
		data = append(data, texel[:]...)
	}
	if err := tex.Update(tex.bounds(), data, 8); err != nil {
		t.Fatal(err)
	}
	return tex
}

// wrapTexel returns the index of the texel of a row of n texels that the coordinate u reads with the
// wrap w and the nearest filter. It returns -1 for the border.
func wrapTexel(w gpu3d.Wrap, u float64, n int) int {
	switch w {
	case gpu3d.WrapRepeat:
		u -= math.Floor(u)
	case gpu3d.WrapMirrorRepeat:
		u = math.Mod(math.Abs(u), 2)
		if u > 1 {
			u = 2 - u
		}
	case gpu3d.WrapClampToBorder:
		if u < 0 || u >= 1 {
			return -1
		}
	}
	return min(max(int(math.Floor(u*float64(n))), 0), n-1)
}

// TestDrawSamplerWrap reads the source texture at coordinates from -1 to 2 with each pair of wraps.
func TestDrawSamplerWrap(t *testing.T) {
	d := newTestDevice(t)
	source := newSourceTexture(t, d)
	p := mustPipeline(t, d, drawPipelineDesc("sample_map_fs"))
	uv := newVertexBuffer(t, d, uvQuad())
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	wraps := []gpu3d.Wrap{gpu3d.WrapRepeat, gpu3d.WrapClampToEdge, gpu3d.WrapClampToBorder, gpu3d.WrapMirrorRepeat}
	for _, ws := range wraps {
		for _, wt := range wraps {
			for _, border := range [][4]float32{{0, 0, 0, 0}, {0, 0, 0, 1}, {1, 1, 1, 1}} {
				c := baseCall(target, p, triangleBindings(uv), 6)
				c.FSConstants = floatBytes(3, 3, -1, -1)
				// WrapR is no coordinate of a 2D texture, so its border needs no color of Metal.
				c.FSTextures = []gpu3d.TextureBinding{{Texture: source, Sampler: gpu3d.SamplerDesc{WrapS: ws, WrapT: wt, WrapR: gpu3d.WrapClampToBorder, Border: border}}}
				mustDraw(t, d, c)
				borderTexel := [4]byte{round255(float64(border[0])), round255(float64(border[1])), round255(float64(border[2])), round255(float64(border[3]))}
				requireImage(t, fmt.Sprintf("wrap %d, %d, border %v", ws, wt, border), readAll(t, target), func(x, y int) [4]byte {
					u := (float64(x)+0.5)/drawSize*3 - 1
					v := (float64(y)+0.5)/drawSize*3 - 1
					tx, ty := wrapTexel(ws, u, 2), wrapTexel(wt, v, 2)
					if tx < 0 || ty < 0 {
						return borderTexel
					}
					return sourceTexels[2*ty+tx]
				}, 0)
				if ws != gpu3d.WrapClampToBorder && wt != gpu3d.WrapClampToBorder {
					break
				}
			}
		}
	}
}

// TestDrawSamplerBorder checks that a border color that Metal does not have is an error of the draw
// when a wrap reads it, and no error when no wrap of the two coordinates does.
func TestDrawSamplerBorder(t *testing.T) {
	d := newTestDevice(t)
	source := newSourceTexture(t, d)
	p := mustPipeline(t, d, drawPipelineDesc("sample_fs"))
	uv := newVertexBuffer(t, d, uvQuad())
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	draw := func(s gpu3d.SamplerDesc) error {
		c := baseCall(target, p, triangleBindings(uv), 6)
		c.FSTextures = []gpu3d.TextureBinding{{Texture: source, Sampler: s}}
		return d.Draw(c)
	}
	source4 := func(x, y int) [4]byte { return sourceTexels[2*(y/32)+x/32] }
	for _, border := range [][4]float32{{1, 0, 0, 1}, {0, 0, 0, 0.5}, {1, 1, 1, 0}, {0.5, 0.5, 0.5, 0.5}, {0, 0, 0, 0.999}} {
		for _, s := range []gpu3d.SamplerDesc{
			{WrapS: gpu3d.WrapClampToBorder, Border: border},
			{WrapT: gpu3d.WrapClampToBorder, Border: border},
			{WrapS: gpu3d.WrapClampToBorder, WrapT: gpu3d.WrapClampToBorder, Border: border},
		} {
			requireError(t, fmt.Sprintf("border %v", border), draw(s), "is not a border color of Metal")
		}
		for _, s := range []gpu3d.SamplerDesc{
			{Border: border},
			{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapMirrorRepeat, Border: border},
			{WrapR: gpu3d.WrapClampToBorder, Border: border},
		} {
			if err := draw(s); err != nil {
				t.Fatalf("border %v without a wrap that reads it: %v", border, err)
			}
		}
	}
	requireImage(t, "after the refused draws", readAll(t, target), source4, 0)

	// A refused sampler of the vertex stage is an error too, and a slot without a texture has no
	// sampler to refuse.
	c := baseCall(target, p, triangleBindings(uv), 6)
	bad := gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToBorder, Border: [4]float32{1, 0, 0, 1}}
	c.FSTextures = []gpu3d.TextureBinding{{Texture: source}, {Sampler: bad}}
	mustDraw(t, d, c)
	c.VSTextures = []gpu3d.TextureBinding{{Texture: source, Sampler: bad}}
	requireError(t, "vertex sampler", d.Draw(c), "is not a border color of Metal")
}

func TestSamplerKeyOf(t *testing.T) {
	near, lin := gpu3d.FilterNearest, gpu3d.FilterLinear
	for _, c := range []struct {
		name string
		desc gpu3d.SamplerDesc
		want samplerKey
		err  string
	}{
		{"zero value", gpu3d.SamplerDesc{}, samplerKey{}, ""},
		{"unused fields", gpu3d.SamplerDesc{WrapR: gpu3d.WrapMirrorRepeat, MipFilter: lin, Border: [4]float32{0.3, 0.2, 0.1, 0}, LODBias: 3, MinLOD: -4, MaxLOD: 9},
			samplerKey{}, ""},
		{"wraps", gpu3d.SamplerDesc{WrapS: gpu3d.WrapMirrorRepeat, WrapT: gpu3d.WrapClampToEdge},
			samplerKey{wrapS: gpu3d.WrapMirrorRepeat, wrapT: gpu3d.WrapClampToEdge}, ""},
		{"transparent border", gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToBorder},
			samplerKey{wrapS: gpu3d.WrapClampToBorder, border: mtlSamplerBorderColorTransparentBlack}, ""},
		{"black border", gpu3d.SamplerDesc{WrapT: gpu3d.WrapClampToBorder, Border: [4]float32{0, 0, 0, 1}},
			samplerKey{wrapT: gpu3d.WrapClampToBorder, border: mtlSamplerBorderColorOpaqueBlack}, ""},
		{"white border", gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToBorder, WrapT: gpu3d.WrapClampToBorder, Border: [4]float32{1, 1, 1, 1}},
			samplerKey{wrapS: gpu3d.WrapClampToBorder, wrapT: gpu3d.WrapClampToBorder, border: mtlSamplerBorderColorOpaqueWhite}, ""},
		{"other border", gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToBorder, Border: [4]float32{1, 1, 1, 0.5}}, samplerKey{},
			"metal: SamplerDesc.Border [1 1 1 0.5] is not a border color of Metal"},
		{"two filters", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: near, MinLOD: -1000, MaxLOD: 1000}, samplerKey{min: lin, mag: near}, ""},
		{"two filters and a bias", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: near, LODBias: 0.5, MaxLOD: 1000}, samplerKey{},
			"metal: SamplerDesc.LODBias 0.5 with two different filters is not supported"},
		{"two filters and a negative bias", gpu3d.SamplerDesc{MinFilter: near, MagFilter: lin, LODBias: -2, MaxLOD: 1000}, samplerKey{},
			"metal: SamplerDesc.LODBias -2 with two different filters is not supported"},
		{"one filter and a bias", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: lin, LODBias: 0.5, MaxLOD: 1000}, samplerKey{min: lin, mag: lin}, ""},
		// A range of levels at or below 0 always magnifies, and a range above 0 always minifies.
		{"levels at 0", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: near}, samplerKey{min: near, mag: near}, ""},
		{"levels below 0", gpu3d.SamplerDesc{MinFilter: near, MagFilter: lin, MinLOD: -8, MaxLOD: -1}, samplerKey{min: lin, mag: lin}, ""},
		{"levels above 0", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: near, MinLOD: 0.5, MaxLOD: 4}, samplerKey{min: lin, mag: lin}, ""},
	} {
		if err := c.desc.Validate(); err != nil {
			t.Fatalf("%s: the descriptor is not valid: %v", c.name, err)
		}
		got, err := samplerKeyOf(c.desc)
		if c.err != "" {
			requireError(t, c.name, err, c.err)
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: key %+v, error %v, want %+v", c.name, got, err, c.want)
		}
	}
}

// TestDrawSamplerFilter checks which filter a read gets: the magnification filter for a texture that
// the draw enlarges, and the filter that the range of levels of the sampler state selects.
func TestDrawSamplerFilter(t *testing.T) {
	d := newTestDevice(t)
	source := newSourceTexture(t, d)
	uv := newVertexBuffer(t, d, uvQuad())
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	near, lin := gpu3d.FilterNearest, gpu3d.FilterLinear
	clamp := func(s gpu3d.SamplerDesc) gpu3d.SamplerDesc {
		s.WrapS, s.WrapT = gpu3d.WrapClampToEdge, gpu3d.WrapClampToEdge
		return s
	}
	for _, c := range []struct {
		name   string
		fs     string
		desc   gpu3d.SamplerDesc
		linear bool
	}{
		{"nearest", "sample_fs", gpu3d.SamplerDesc{MaxLOD: 1000}, false},
		{"linear", "sample_fs", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: lin, MaxLOD: 1000}, true},
		// The texture of 2 texels covers 64 texels, so the read magnifies.
		{"magnify nearest", "sample_fs", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: near, MinLOD: -1000, MaxLOD: 1000}, false},
		{"magnify linear", "sample_fs", gpu3d.SamplerDesc{MinFilter: near, MagFilter: lin, MinLOD: -1000, MaxLOD: 1000}, true},
		{"levels above 0", "sample_fs", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: near, MinLOD: 1, MaxLOD: 2}, true},
		{"levels at 0", "sample_fs", gpu3d.SamplerDesc{MinFilter: near, MagFilter: lin}, true},
		{"one filter with a bias", "sample_fs", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: lin, LODBias: 3, MaxLOD: 1000}, true},
		{"nearest with a bias", "sample_fs", gpu3d.SamplerDesc{LODBias: -3, MaxLOD: 1000}, false},
		// The bias of the function is 4 levels, and the draw enlarges by 5 levels, so the read
		// magnifies still.
		{"bias of the function", "sample_bias_fs", gpu3d.SamplerDesc{MinFilter: lin, MagFilter: near, MaxLOD: 1000}, false},
	} {
		p := mustPipeline(t, d, drawPipelineDesc(c.fs))
		call := baseCall(target, p, triangleBindings(uv), 6)
		call.FSTextures = []gpu3d.TextureBinding{{Texture: source, Sampler: clamp(c.desc)}}
		mustDraw(t, d, call)
		got := readAll(t, target)
		// Texel (31, 8) is next to the edge between the red texel and the green one. The linear filter
		// blends them there.
		texel := [4]byte(got[4*(8*drawSize+31):])
		if blended := texel != sourceTexels[0]; blended != c.linear {
			t.Errorf("%s: texel (31, 8) is %v, want a blend: %t", c.name, texel, c.linear)
		}
		if corner := [4]byte(got[:4]); corner != sourceTexels[0] {
			t.Errorf("%s: texel (0, 0) is %v, want %v", c.name, corner, sourceTexels[0])
		}
	}

	p := mustPipeline(t, d, drawPipelineDesc("sample_fs"))
	call := baseCall(target, p, triangleBindings(uv), 6)
	call.FSTextures = []gpu3d.TextureBinding{{Texture: source, Sampler: gpu3d.SamplerDesc{MinFilter: lin, LODBias: 1, MaxLOD: 1000}}}
	requireError(t, "bias with two filters", d.Draw(call), "metal: SamplerDesc.LODBias 1 with two different filters is not supported")
}

// TestDrawTextureSlots binds textures to the slots 3 and 15 with samplers at the slots 5 and 15, and
// checks that a slot that a function reads and the draw leaves empty reads (0, 0, 0, 0).
func TestDrawTextureSlots(t *testing.T) {
	d := newTestDevice(t)
	p := mustPipeline(t, d, drawPipelineDesc("high_slot_fs"))
	if p.fsTextures != 1<<3|1<<15 || p.fsSamplers != 1<<5|1<<15 || p.vsTextures != 0 || p.vsSamplers != 0 {
		t.Fatalf("the pipeline reads the textures %#x and the samplers %#x", p.fsTextures, p.fsSamplers)
	}
	uv := newVertexBuffer(t, d, uvQuad())
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	one := func(c [4]byte) *textureMetal {
		tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		if err := tex.Update(tex.bounds(), c[:], 4); err != nil {
			t.Fatal(err)
		}
		return tex
	}
	a, b := one([4]byte{51, 0, 0, 51}), one([4]byte{0, 102, 0, 102})
	bind := func(slots map[int]gpu3d.Texture) []gpu3d.TextureBinding {
		list := make([]gpu3d.TextureBinding, 16)
		for i, tex := range slots {
			list[i].Texture = tex
		}
		return list
	}
	for _, c := range []struct {
		name  string
		slots map[int]gpu3d.Texture
		want  [4]byte
	}{
		// The function adds the two reads and 0.5 of blue.
		{"both", map[int]gpu3d.Texture{3: a, 15: b}, [4]byte{51, 102, 128, 153}},
		{"first", map[int]gpu3d.Texture{3: a}, [4]byte{51, 0, 128, 51}},
		{"second", map[int]gpu3d.Texture{15: b}, [4]byte{0, 102, 128, 102}},
		{"none", nil, [4]byte{0, 0, 128, 0}},
		{"other slots", map[int]gpu3d.Texture{0: a, 5: b, 14: a}, [4]byte{0, 0, 128, 0}},
	} {
		call := baseCall(target, p, triangleBindings(uv), 6)
		call.FSTextures = bind(c.slots)
		if c.slots == nil {
			call.FSTextures = nil
		}
		mustDraw(t, d, call)
		requireImage(t, c.name, readAll(t, target), uniform(c.want), 1)
	}
	// One pass: a slot that a draw leaves empty does not keep the texture of the draw before.
	readAll(t, target)
	scissorDesc := drawPipelineDesc("high_slot_fs")
	scissorDesc.Scissor = true
	sp := mustPipeline(t, d, scissorDesc)
	call := baseCall(target, sp, triangleBindings(uv), 6)
	call.FSTextures = bind(map[int]gpu3d.Texture{3: a, 15: b})
	call.Scissor = image.Rect(0, 0, 32, 64)
	mustDraw(t, d, call)
	call.FSTextures = nil
	call.Scissor = image.Rect(32, 0, 64, 64)
	mustDraw(t, d, call)
	if d.encoders != 1 {
		t.Errorf("%d encoders, want 1", d.encoders)
	}
	requireImage(t, "two draws", readAll(t, target), inRect(image.Rect(0, 0, 32, 64), [4]byte{51, 102, 128, 153}, [4]byte{0, 0, 128, 0}), 1)
}

// TestDrawVertexTexture reads a texture in the vertex function, and a texture of one byte, which a
// function reads as (R, 0, 0, 1).
func TestDrawVertexTexture(t *testing.T) {
	d := newTestDevice(t)
	p := mustPipeline(t, d, pipelineDesc("vtex_vs", "draw_fs"))
	if p.vsTextures != 1 || p.vsSamplers != 1 || p.fsTextures != 0 {
		t.Fatalf("the pipeline reads the vertex textures %#x and the vertex samplers %#x", p.vsTextures, p.vsSamplers)
	}
	quad := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatBGRA8, Usage: gpu3d.UsageSampled})
	if err := tex.Update(tex.bounds(), []byte{204, 102, 51, 255}, 4); err != nil {
		t.Fatal(err)
	}
	call := baseCall(target, p, triangleBindings(quad), 6)
	call.VSTextures = []gpu3d.TextureBinding{{Texture: tex}}
	mustDraw(t, d, call)
	// The texture holds B, G, R, A bytes, and the function reads R, G, B.
	requireImage(t, "vertex texture", readAll(t, target), uniform([4]byte{51, 102, 204, 255}), 0)
	call.VSTextures = nil
	mustDraw(t, d, call)
	requireImage(t, "no vertex texture", readAll(t, target), uniform(black), 0)

	r8 := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatR8, Usage: gpu3d.UsageSampled})
	if err := r8.Update(r8.bounds(), []byte{153}, 1); err != nil {
		t.Fatal(err)
	}
	uv := newVertexBuffer(t, d, uvQuad())
	call = baseCall(target, mustPipeline(t, d, drawPipelineDesc("sample_fs")), triangleBindings(uv), 6)
	call.FSTextures = []gpu3d.TextureBinding{{Texture: r8}}
	mustDraw(t, d, call)
	requireImage(t, "texture of one byte", readAll(t, target), uniform([4]byte{153, 0, 0, 255}), 0)

	// A texture that a clear filled and no draw wrote reads as the clear.
	cleared := mustTexture(t, d, gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
	clearTexture(t, cleared, [4]float32{0.2, 0.4, 0.6, 0.8})
	call.FSTextures = []gpu3d.TextureBinding{{Texture: cleared}}
	mustDraw(t, d, call)
	// A clear of the texture between two draws of one target: each draw reads its own clear.
	clearTexture(t, cleared, [4]float32{1, 0, 0, 1})
	call.Viewport = gpu3d.Viewport{W: 32, H: 64, MaxZ: 1}
	mustDraw(t, d, call)
	requireImage(t, "cleared texture", readAll(t, target), inRect(image.Rect(0, 0, 32, 64), [4]byte{255, 0, 0, 255}, [4]byte{51, 102, 153, 204}), 0)
}

// TestDrawRenderToTexture draws into a texture and reads it in the next draw, and back.
func TestDrawRenderToTexture(t *testing.T) {
	d := newTestDevice(t)
	a, b := newDrawTarget(t, d, gpu3d.FormatRGBA8), newDrawTarget(t, d, gpu3d.FormatRGBA8)
	draw := mustPipeline(t, d, drawPipelineDesc("draw_fs"))
	sample := mustPipeline(t, d, drawPipelineDesc("sample_fs"))
	tri, uv := newVertexBuffer(t, d, triangleVertices), newVertexBuffer(t, d, uvQuad())
	mustDraw(t, d, baseCall(a, draw, triangleBindings(tri), 3))
	for i := range 5 {
		src, dst := a, b
		if i%2 == 1 {
			src, dst = b, a
		}
		clearTexture(t, dst, [4]float32{1, 1, 1, 1})
		c := baseCall(dst, sample, triangleBindings(uv), 6)
		c.FSTextures = []gpu3d.TextureBinding{{Texture: src, Sampler: gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}}}
		mustDraw(t, d, c)
	}
	requireImage(t, "after five copies", readAll(t, b), triangleWant(false), 2)
	requireImage(t, "the source of the last copy", readAll(t, a), triangleWant(false), 2)
}
