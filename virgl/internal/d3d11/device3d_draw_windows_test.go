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

package d3d11

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// drawSize is the width and height of the draw targets, in texels.
const drawSize = 64

var (
	// drawClear is the clear color of the draw tests.
	drawClear = [4]float32{0.2, 0.4, 0.6, 1}
	// clearTexel is drawClear as RGBA8 bytes.
	clearTexel = [4]byte{51, 102, 153, 255}
)

// drawVertexSource reads a 2D position and an RGB color, and passes the color on.
const drawVertexSource = `
struct VSIn {
	float2 pos : LOC0;
	float3 col : LOC1;
};

struct VSOut {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

VSOut main(VSIn i) {
	VSOut o;
	o.pos = float4(i.pos, 0.0, 1.0);
	o.col = i.col;
	return o;
}
`

// scaleVertexSource multiplies the position by the first vertex constant.
const scaleVertexSource = `
cbuffer VSConstants : register(b0) {
	float4 scale;
};

struct VSIn {
	float2 pos : LOC0;
	float3 col : LOC1;
};

struct VSOut {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

VSOut main(VSIn i) {
	VSOut o;
	o.pos = float4(i.pos * scale.xy, 0.0, 1.0);
	o.col = i.col;
	return o;
}
`

// drawPixelHLSL returns the color with alpha 1.
const drawPixelHLSL = `
struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return float4(i.col, 1.0);
}
`

// drawPixelAlphaHLSL returns the color with alpha 0.5.
const drawPixelAlphaHLSL = `
struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return float4(i.col, 0.5);
}
`

// biasPixelHLSL adds the first pixel constant to the color.
const biasPixelHLSL = `
cbuffer PSConstants : register(b0) {
	float4 bias;
};

struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return float4(i.col, 1.0) + bias;
}
`

// brokenHLSL is a pixel shader with a syntax error.
const brokenHLSL = "float4 main( : SV_Target {"

// drawVertex is one vertex of the test layout: a 2D position, then an RGB color. It is 20 bytes.
type drawVertex [5]float32

// triangleVertices are the three vertices of the test triangle: red, green, and blue.
var triangleVertices = []drawVertex{
	{-0.8, -0.8, 1, 0, 0},
	{0.8, -0.8, 0, 1, 0},
	{0, 0.8, 0, 0, 1},
}

// quadIndices are the indexes of the two counterclockwise triangles of a quad.
var quadIndices = []uint32{0, 1, 2, 2, 1, 3}

// vertexBytes packs vs as 20-byte records, little-endian.
func vertexBytes(vs []drawVertex) []byte {
	out := make([]byte, 20*len(vs))
	for i, v := range vs {
		for j, f := range v {
			binary.LittleEndian.PutUint32(out[20*i+4*j:], math.Float32bits(f))
		}
	}
	return out
}

// quadCorners returns the four corners of a quad that covers the target. All corners have color rgb.
func quadCorners(rgb [3]float32) []drawVertex {
	corner := func(x, y float32) drawVertex { return drawVertex{x, y, rgb[0], rgb[1], rgb[2]} }
	return []drawVertex{corner(-1, -1), corner(1, -1), corner(-1, 1), corner(1, 1)}
}

// expandVertices returns the vertices that idx selects from vs.
func expandVertices(vs []drawVertex, idx []uint32) []drawVertex {
	out := make([]drawVertex, len(idx))
	for i, k := range idx {
		out[i] = vs[k]
	}
	return out
}

// quadList returns the six vertices of the quad without indexes.
func quadList(rgb [3]float32) []drawVertex {
	return expandVertices(quadCorners(rgb), quadIndices)
}

// packIndices packs idx as 2-byte or 4-byte little-endian values.
func packIndices(idx []uint32, size int) []byte {
	out := make([]byte, size*len(idx))
	for i, v := range idx {
		if size == 2 {
			binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
		} else {
			binary.LittleEndian.PutUint32(out[4*i:], v)
		}
	}
	return out
}

// drawPipelineDesc returns the descriptor of the test layout with the pixel shader ps.
func drawPipelineDesc(ps string) gpu3d.PipelineDesc {
	return gpu3d.PipelineDesc{
		VertexSource:   drawVertexSource,
		FragmentSource: ps,
		VertexEntry:    "main",
		FragmentEntry:  "main",
		Attributes: []gpu3d.Attribute{
			{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
			{Slot: 1, Buffer: 1, Offset: 0, Format: gpu3d.FormatRGB32F},
		},
		Blend: gpu3d.Blend{WriteMask: 15},
	}
}

// triangleBindings binds vb to two vertex buffer slots. The positions start at byte 0 and the
// colors start at byte 8 of each 20-byte vertex.
func triangleBindings(vb gpu3d.Buffer) []gpu3d.VertexBuffer {
	return []gpu3d.VertexBuffer{
		{Buffer: vb, Stride: 20, Offset: 0},
		{Buffer: vb, Stride: 20, Offset: 8},
	}
}

// baseCall returns a draw of count vertices from the first vertex into the whole target.
func baseCall(target gpu3d.Texture, p gpu3d.Pipeline, vbs []gpu3d.VertexBuffer, count int) gpu3d.DrawCall {
	return gpu3d.DrawCall{
		Target:        target,
		Pipeline:      p,
		VertexBuffers: vbs,
		Viewport:      gpu3d.Viewport{W: drawSize, H: drawSize, MaxZ: 1},
		Scissor:       image.Rect(0, 0, drawSize, drawSize),
		Count:         count,
	}
}

// mustPipeline creates a pipeline and closes it at the end of the test.
func mustPipeline(t *testing.T, d *Device3D, desc gpu3d.PipelineDesc) gpu3d.Pipeline {
	t.Helper()

	p, err := d.NewPipeline(desc)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// newDrawTarget creates a 64 x 64 render target of format f and clears it to drawClear.
func newDrawTarget(t *testing.T, d *Device3D, f gpu3d.Format) *texture3D {
	t.Helper()

	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: f, Usage: gpu3d.UsageRenderTarget})
	clearTexture(t, tex, drawClear)
	return tex
}

// clearTexture clears tex to c and fails the test on an error.
func clearTexture(t *testing.T, tex *texture3D, c [4]float32) {
	t.Helper()

	if err := tex.Clear(c); err != nil {
		t.Fatal(err)
	}
}

// newVertexBuffer creates a vertex buffer that holds vs.
func newVertexBuffer(t *testing.T, d *Device3D, vs []drawVertex) *buffer3D {
	t.Helper()

	b := mustBuffer(t, d, gpu3d.BufferDesc{Size: 20 * len(vs), Usage: gpu3d.UsageVertex})
	if err := b.Update(0, vertexBytes(vs)); err != nil {
		t.Fatal(err)
	}
	return b
}

// newIndexBuffer creates an index buffer. The indexes start at byte off, and each index has size
// bytes. The bytes before off are 0.
func newIndexBuffer(t *testing.T, d *Device3D, idx []uint32, size, off int) *buffer3D {
	t.Helper()

	b := mustBuffer(t, d, gpu3d.BufferDesc{Size: off + size*len(idx), Usage: gpu3d.UsageIndex})
	if err := b.Update(off, packIndices(idx, size)); err != nil {
		t.Fatal(err)
	}
	return b
}

// readAll returns every texel of the target with rows of 4 * drawSize bytes.
func readAll(t *testing.T, tex *texture3D) []byte {
	t.Helper()

	return readTexture(t, tex, image.Rect(0, 0, drawSize, drawSize), 4*drawSize)
}

// mustDraw runs c and fails the test on an error.
func mustDraw(t *testing.T, d *Device3D, c gpu3d.DrawCall) {
	t.Helper()

	if err := d.Draw(c); err != nil {
		t.Fatalf("Draw: %v", err)
	}
}

// requireImage fails the test when a texel of got differs from want(x, y) by more than tolerance.
// The alpha byte must match exactly.
func requireImage(t *testing.T, what string, got []byte, want func(x, y int) [4]byte, tolerance int) {
	t.Helper()

	if len(got) != 4*drawSize*drawSize {
		t.Fatalf("%s: got %d bytes, want %d", what, len(got), 4*drawSize*drawSize)
	}
	for y := 0; y < drawSize; y++ {
		for x := 0; x < drawSize; x++ {
			i := 4 * (y*drawSize + x)
			if err := pixelError(got[i:i+4], 1, want(x, y), tolerance); err != nil {
				t.Fatalf("%s: texel (%d, %d): %v", what, x, y, err)
			}
		}
	}
}

// uniform returns a function that gives c for every texel.
func uniform(c [4]byte) func(x, y int) [4]byte {
	return func(int, int) [4]byte { return c }
}

// inRect returns in for the texels of r and out for the other texels.
func inRect(r image.Rectangle, in, out [4]byte) func(x, y int) [4]byte {
	return func(x, y int) [4]byte {
		if image.Pt(x, y).In(r) {
			return in
		}
		return out
	}
}

// orderTexel returns c with the red and blue bytes swapped when bgra is true.
func orderTexel(c [4]byte, bgra bool) [4]byte {
	if bgra {
		c[0], c[2] = c[2], c[0]
	}
	return c
}

// round255 converts a color channel in 0 to 1 to a byte.
func round255(v float64) byte {
	return byte(math.Round(255 * v))
}

// triangleColor returns the barycentric weights of the pixel center (x, y) in the test triangle.
// The weights are the red, green, and blue shares of the color. The flag reports whether the pixel
// center is inside the triangle.
func triangleColor(x, y int) ([3]float64, bool) {
	px := (float64(x)+0.5)/drawSize*2 - 1
	py := 1 - (float64(y)+0.5)/drawSize*2
	ax, ay := -0.8, -0.8
	bx, by := 0.8, -0.8
	cx, cy := 0.0, 0.8

	det := (by-cy)*(ax-cx) + (cx-bx)*(ay-cy)
	a := ((by-cy)*(px-cx) + (cx-bx)*(py-cy)) / det
	b := ((cy-ay)*(px-cx) + (ax-cx)*(py-cy)) / det
	c := 1 - a - b
	if a < 0 || b < 0 || c < 0 {
		return [3]float64{}, false
	}
	return [3]float64{a, b, c}, true
}

// triangleWant returns the expected image of the test triangle over the clear color. The bgra flag
// selects the byte order of a BGRA8 target.
func triangleWant(bgra bool) func(x, y int) [4]byte {
	return func(x, y int) [4]byte {
		rgb, inside := triangleColor(x, y)
		if !inside {
			return orderTexel(clearTexel, bgra)
		}
		return orderTexel([4]byte{round255(rgb[0]), round255(rgb[1]), round255(rgb[2]), 255}, bgra)
	}
}

// drawFixture holds the objects of a triangle draw on one device.
type drawFixture struct {
	target *texture3D
	pipe   gpu3d.Pipeline
	vb     *buffer3D // the triangle, 60 bytes
	ib     *buffer3D // indexes 0, 1, 2 as 16-bit values
}

// newDrawFixture creates a cleared target, a pipeline from desc, the triangle, and its indexes.
func newDrawFixture(t *testing.T, d *Device3D, desc gpu3d.PipelineDesc) *drawFixture {
	t.Helper()

	return &drawFixture{
		target: newDrawTarget(t, d, gpu3d.FormatRGBA8),
		pipe:   mustPipeline(t, d, desc),
		vb:     newVertexBuffer(t, d, triangleVertices),
		ib:     newIndexBuffer(t, d, []uint32{0, 1, 2}, 2, 0),
	}
}

// call returns a plain draw of count triangle vertices.
func (f *drawFixture) call(count int) gpu3d.DrawCall {
	return baseCall(f.target, f.pipe, triangleBindings(f.vb), count)
}

// constBytes returns n bytes of constants. The first float4 is v, and the rest is 0.
func constBytes(n int, v ...float32) []byte {
	p := make([]byte, n)
	for i, f := range v {
		binary.LittleEndian.PutUint32(p[4*i:], math.Float32bits(f))
	}
	return p
}

// opBlend returns an enabled blend state with the operation op for both colors and alpha. Both
// factors are ONE.
func opBlend(op uint8) gpu3d.Blend {
	return gpu3d.Blend{
		Enable: true,
		SrcRGB: 1, DstRGB: 1, OpRGB: op,
		SrcA: 1, DstA: 1, OpA: op,
		WriteMask: 15,
	}
}

// statePipelineDesc returns a descriptor whose blend state depends on idx. The indexes 0 to 399 give
// distinct blend states. The rasterizer state depends on idx too, with 12 combinations.
func statePipelineDesc(idx int) gpu3d.PipelineDesc {
	srcs := []uint8{1, 2, 3, 4, 5}
	dsts := []uint8{0x11, 0x12, 0x13, 0x14, 0x15}
	desc := drawPipelineDesc(drawPixelHLSL)
	src, dst := srcs[idx%5], dsts[(idx/5)%5]
	desc.Blend = gpu3d.Blend{
		Enable: true,
		SrcRGB: src, DstRGB: dst, OpRGB: 0,
		SrcA: src, DstA: dst, OpA: 0,
		WriteMask: uint8((idx / 25) % 16),
	}
	desc.CullFace = uint8(idx % 3)
	desc.FrontCCW = (idx/3)%2 == 1
	desc.Scissor = (idx/6)%2 == 1
	return desc
}

// newStatePipeline creates the pipeline of statePipelineDesc(idx). The test closes it.
func newStatePipeline(t *testing.T, d *Device3D, idx int) gpu3d.Pipeline {
	t.Helper()

	p, err := d.NewPipeline(statePipelineDesc(idx))
	if err != nil {
		t.Fatalf("NewPipeline(%d): %v", idx, err)
	}
	return p
}

func TestDevice3DDrawTriangle(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		// The 60 byte buffer holds the whole triangle, so the range test must accept it.
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		mustDraw(t, d, f.call(3))
		requireImage(t, "triangle", readAll(t, f.target), triangleWant(false), 2)
	})
}

func TestDevice3DDrawBGRA(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		target := newDrawTarget(t, d, gpu3d.FormatBGRA8)
		vb := newVertexBuffer(t, d, triangleVertices)
		p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
		mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 3))

		// The bytes of the read are B, G, R, and A.
		requireImage(t, "BGRA8 triangle", readAll(t, target), triangleWant(true), 2)
	})
}

func TestDevice3DDrawCulling(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, c := range []struct {
			cull     uint8
			frontCCW bool
			drawn    bool
		}{
			{0, false, true},
			{0, true, true},
			{1, false, true},
			{1, true, false},
			{2, false, false},
			{2, true, true},
		} {
			t.Run(fmt.Sprintf("cull %d frontCCW %t", c.cull, c.frontCCW), func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelHLSL)
				desc.CullFace = c.cull
				desc.FrontCCW = c.frontCCW
				f := newDrawFixture(t, d, desc)
				mustDraw(t, d, f.call(3))

				want := uniform(clearTexel)
				if c.drawn {
					want = triangleWant(false)
				}
				requireImage(t, "culling", readAll(t, f.target), want, 2)
			})
		}
	})
}

func TestDevice3DDrawIndexed(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		mustDraw(t, d, f.call(3))
		plain := readAll(t, f.target)
		requireImage(t, "plain triangle", plain, triangleWant(false), 2)

		for _, size := range []int{2, 4} {
			for _, off := range []int{0, 4, 8} {
				t.Run(fmt.Sprintf("size %d offset %d", size, off), func(t *testing.T) {
					c := f.call(3)
					c.IndexBuffer = newIndexBuffer(t, d, []uint32{0, 1, 2}, size, off)
					c.IndexSize = size
					c.IndexOffset = off
					clearTexture(t, f.target, drawClear)
					mustDraw(t, d, c)
					requireSameBytes(t, "indexed triangle", readAll(t, f.target), plain)
				})
			}
		}

		// The vertex buffer has a vertex before the triangle. BaseVertex 1 adds 1 to each index.
		junk := drawVertex{5, 5, 0, 0, 0}
		withJunk := newVertexBuffer(t, d, append([]drawVertex{junk}, triangleVertices...))
		for _, size := range []int{2, 4} {
			t.Run(fmt.Sprintf("base vertex 1 size %d", size), func(t *testing.T) {
				c := baseCall(f.target, f.pipe, triangleBindings(withJunk), 3)
				c.IndexBuffer = newIndexBuffer(t, d, []uint32{0, 1, 2}, size, 0)
				c.IndexSize = size
				c.BaseVertex = 1
				clearTexture(t, f.target, drawClear)
				mustDraw(t, d, c)
				requireSameBytes(t, "base vertex triangle", readAll(t, f.target), plain)
			})
		}

		// Six indexes draw two triangles that cover the target.
		quad := newVertexBuffer(t, d, quadCorners([3]float32{0, 1, 0}))
		for _, size := range []int{2, 4} {
			t.Run(fmt.Sprintf("quad size %d", size), func(t *testing.T) {
				c := baseCall(f.target, f.pipe, triangleBindings(quad), 6)
				c.IndexBuffer = newIndexBuffer(t, d, quadIndices, size, 0)
				c.IndexSize = size
				clearTexture(t, f.target, drawClear)
				mustDraw(t, d, c)
				requireImage(t, "quad", readAll(t, f.target), uniform([4]byte{0, 255, 0, 255}), 2)
			})
		}
	})
}

func TestDevice3DDrawFirst(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		mustDraw(t, d, f.call(3))
		plain := readAll(t, f.target)

		// The first triangle covers the whole target with magenta. The test triangle follows it.
		big := []drawVertex{{-1, -1, 1, 0, 1}, {3, -1, 1, 0, 1}, {-1, 3, 1, 0, 1}}
		vb := newVertexBuffer(t, d, append(big, triangleVertices...))
		c := baseCall(f.target, f.pipe, triangleBindings(vb), 3)

		c.First = 3
		clearTexture(t, f.target, drawClear)
		mustDraw(t, d, c)
		requireSameBytes(t, "triangle from vertex 3", readAll(t, f.target), plain)

		c.First = 0
		clearTexture(t, f.target, drawClear)
		mustDraw(t, d, c)
		requireImage(t, "magenta triangle from vertex 0", readAll(t, f.target), uniform([4]byte{255, 0, 255, 255}), 2)
	})
}

func TestDevice3DDrawScissor(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		green := [4]byte{0, 255, 0, 255}
		for _, c := range []struct {
			name    string
			enabled bool
			rect    image.Rectangle
			want    func(x, y int) [4]byte
		}{
			{"inside the target", true, image.Rect(10, 20, 30, 40), inRect(image.Rect(10, 20, 30, 40), green, clearTexel)},
			{"empty", true, image.Rect(5, 5, 5, 10), uniform(clearTexel)},
			{"larger than the target", true, image.Rect(0, 0, 100, 100), uniform(green)},
			{"ignored when the pipeline has no scissor", false, image.Rect(0, 0, 1, 1), uniform(green)},
			{"zero and ignored when the pipeline has no scissor", false, image.Rectangle{}, uniform(green)},
		} {
			t.Run(c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelHLSL)
				desc.Scissor = c.enabled
				p := mustPipeline(t, d, desc)
				target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
				vb := newVertexBuffer(t, d, quadList([3]float32{0, 1, 0}))
				call := baseCall(target, p, triangleBindings(vb), 6)
				call.Scissor = c.rect
				mustDraw(t, d, call)
				requireImage(t, "scissor", readAll(t, target), c.want, 1)
			})
		}
	})
}

func TestDevice3DDrawViewport(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		green := [4]byte{0, 255, 0, 255}
		for _, c := range []struct {
			name string
			vp   gpu3d.Viewport
			want func(x, y int) [4]byte
		}{
			{"32 by 32 at 16", gpu3d.Viewport{X: 16, Y: 16, W: 32, H: 32, MaxZ: 1}, inRect(image.Rect(16, 16, 48, 48), green, clearTexel)},
			{"width 0", gpu3d.Viewport{W: 0, H: drawSize, MaxZ: 1}, uniform(clearTexel)},
			{"height 0", gpu3d.Viewport{W: drawSize, H: 0, MaxZ: 1}, uniform(clearTexel)},
		} {
			t.Run(c.name, func(t *testing.T) {
				p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
				target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
				vb := newVertexBuffer(t, d, quadList([3]float32{0, 1, 0}))
				call := baseCall(target, p, triangleBindings(vb), 6)
				call.Viewport = c.vp
				mustDraw(t, d, call)
				requireImage(t, "viewport", readAll(t, target), c.want, 1)
			})
		}
	})
}

func TestDevice3DDrawEmpty(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))

		// A count of 0 reads no vertex, so a buffer of one byte is accepted.
		short := mustBuffer(t, d, gpu3d.BufferDesc{Size: 1, Usage: gpu3d.UsageVertex})
		if err := d.Draw(baseCall(target, p, triangleBindings(short), 0)); err != nil {
			t.Fatalf("Count 0: %v", err)
		}
		requireImage(t, "target after the empty draw", readAll(t, target), uniform(clearTexel), 1)
	})
}

func TestDevice3DDrawConstants(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		desc := drawPipelineDesc(biasPixelHLSL)
		desc.VertexSource = scaleVertexSource
		p := mustPipeline(t, d, desc)
		vb := newVertexBuffer(t, d, quadList([3]float32{0.25, 0, 0}))
		target := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})

		// The constant sizes are the cases of the buffer growth: 256 bytes is the smallest buffer.
		black := [4]byte{0, 0, 0, 255}
		for _, n := range []int{16, 256, 272, 65536} {
			t.Run(fmt.Sprintf("%d bytes", n), func(t *testing.T) {
				clearTexture(t, target, [4]float32{0, 0, 0, 1})
				c := baseCall(target, p, triangleBindings(vb), 6)
				c.VSConstants = constBytes(n, 0.5, 0.5)
				c.FSConstants = constBytes(n, 0, 0.5)
				mustDraw(t, d, c)
				requireImage(t, "first draw", readAll(t, target),
					inRect(image.Rect(16, 16, 48, 48), [4]byte{64, 128, 0, 255}, black), 2)

				// The second draw has other constants. It covers the target, so the old constants show.
				c.VSConstants = constBytes(n, 1, 1)
				c.FSConstants = constBytes(n, 0, 0, 0.5)
				mustDraw(t, d, c)
				requireImage(t, "second draw", readAll(t, target), uniform([4]byte{64, 0, 128, 255}), 2)
			})
		}
	})
}

func TestDevice3DDrawBlendDisabled(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		vb := newVertexBuffer(t, d, quadList([3]float32{0.4, 0.2, 0.8}))
		for _, c := range []struct {
			name string
			mask uint8
			want [4]byte
		}{
			{"write mask 0", 0, clearTexel},
			{"write mask 1 writes red only", 1, [4]byte{102, 102, 153, 255}},
			{"write mask 15", 15, [4]byte{102, 51, 204, 255}},
		} {
			t.Run(c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelHLSL)
				desc.Blend = gpu3d.Blend{WriteMask: c.mask}
				p := mustPipeline(t, d, desc)
				target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
				mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 6))
				requireImage(t, "blend disabled", readAll(t, target), uniform(c.want), 1)
			})
		}
	})
}

func TestDevice3DDrawBlendEnabled(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		vb := newVertexBuffer(t, d, quadList([3]float32{0.4, 0.2, 0.8}))
		for _, c := range []struct {
			name  string
			ps    string
			blend gpu3d.Blend
			want  [4]byte
		}{
			{
				// Source 0.4 0.2 0.8 at alpha 0.5 over 0.2 0.4 0.6: 0.5 * src + 0.5 * dst.
				name:  "SRC_ALPHA and INV_SRC_ALPHA",
				ps:    drawPixelAlphaHLSL,
				blend: gpu3d.Blend{Enable: true, SrcRGB: 3, DstRGB: 0x13, OpRGB: 0, SrcA: 0x11, DstA: 1, OpA: 0, WriteMask: 15},
				want:  [4]byte{76, 76, 178, 255},
			},
			{"add", drawPixelHLSL, opBlend(0), [4]byte{153, 153, 255, 255}},
			{"subtract", drawPixelHLSL, opBlend(1), [4]byte{51, 0, 51, 0}},
			{"reverse subtract", drawPixelHLSL, opBlend(2), [4]byte{0, 51, 0, 0}},
			{"min", drawPixelHLSL, opBlend(3), [4]byte{51, 51, 153, 255}},
			{"max", drawPixelHLSL, opBlend(4), [4]byte{102, 102, 204, 255}},
			{
				// SRC_COLOR in the alpha factor is changed to SRC_ALPHA, so it is accepted.
				name:  "color factor in the alpha factor",
				ps:    drawPixelHLSL,
				blend: gpu3d.Blend{Enable: true, SrcRGB: 1, DstRGB: 1, OpRGB: 0, SrcA: 2, DstA: 1, OpA: 0, WriteMask: 15},
				want:  [4]byte{153, 153, 255, 255},
			},
		} {
			t.Run(c.name, func(t *testing.T) {
				desc := drawPipelineDesc(c.ps)
				desc.Blend = c.blend
				p := mustPipeline(t, d, desc)
				target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
				mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 6))
				requireImage(t, "blend", readAll(t, target), uniform(c.want), 1)
			})
		}
	})
}

func TestDevice3DDrawErrors(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, opts Device3DOptions) {
		other := openResourceDevice(t, opts)
		desc := drawPipelineDesc(drawPixelHLSL)
		for _, c := range []struct {
			name   string
			want   string // text that the error must contain
			closes bool   // the target is closed, so it cannot be read back
			call   func(t *testing.T, f *drawFixture) gpu3d.DrawCall
		}{
			{
				name: "slot 0 one byte short",
				want: "DrawCall.VertexBuffers[0]",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.VertexBuffers[0].Buffer = mustBuffer(t, d, gpu3d.BufferDesc{Size: 47, Usage: gpu3d.UsageVertex})
					return c
				},
			},
			{
				name: "slot 1 one byte short",
				want: "DrawCall.VertexBuffers[1]",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.VertexBuffers[1].Buffer = mustBuffer(t, d, gpu3d.BufferDesc{Size: 59, Usage: gpu3d.UsageVertex})
					return c
				},
			},
			{
				name: "count past the buffer",
				want: "DrawCall.VertexBuffers[",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(4)
					return c
				},
			},
			{
				name: "first past the buffer",
				want: "DrawCall.VertexBuffers[",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.First = 3
					return c
				},
			},
			{
				name: "missing vertex buffer slot",
				want: "DrawCall.VertexBuffers[1]",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.VertexBuffers = c.VertexBuffers[:1]
					return c
				},
			},
			{
				name: "index range one index too long",
				want: "DrawCall.IndexBuffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.IndexBuffer = mustBuffer(t, d, gpu3d.BufferDesc{Size: 5, Usage: gpu3d.UsageIndex})
					c.IndexSize = 2
					return c
				},
			},
			{
				name: "index offset pushes the range past the buffer",
				want: "DrawCall.IndexBuffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.IndexBuffer = f.ib
					c.IndexSize = 2
					c.IndexOffset = 2
					return c
				},
			},
			{
				name: "vertex buffer without UsageVertex",
				want: "UsageVertex",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.VertexBuffers[0].Buffer = mustBuffer(t, d, gpu3d.BufferDesc{Size: 60, Usage: gpu3d.UsageIndex})
					return c
				},
			},
			{
				name: "index buffer without UsageIndex",
				want: "UsageIndex",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.IndexBuffer = f.vb
					c.IndexSize = 2
					return c
				},
			},
			{
				name:   "closed target",
				want:   "DrawCall.Target",
				closes: true,
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					f.target.Close()
					return f.call(3)
				},
			},
			{
				name: "closed pipeline",
				want: "DrawCall.Pipeline",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					p := mustPipeline(t, d, desc)
					p.Close()
					c := f.call(3)
					c.Pipeline = p
					return c
				},
			},
			{
				name: "closed vertex buffer",
				want: "DrawCall.VertexBuffers[1].Buffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					vb := newVertexBuffer(t, d, triangleVertices)
					vb.Close()
					c := f.call(3)
					c.VertexBuffers[1].Buffer = vb
					return c
				},
			},
			{
				name: "closed index buffer",
				want: "DrawCall.IndexBuffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					ib := newIndexBuffer(t, d, []uint32{0, 1, 2}, 2, 0)
					ib.Close()
					c := f.call(3)
					c.IndexBuffer = ib
					c.IndexSize = 2
					return c
				},
			},
			{
				name:   "target of another device",
				want:   "DrawCall.Target",
				closes: false,
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.Target = newDrawTarget(t, other, gpu3d.FormatRGBA8)
					return c
				},
			},
			{
				name: "pipeline of another device",
				want: "DrawCall.Pipeline",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.Pipeline = mustPipeline(t, other, desc)
					return c
				},
			},
			{
				name: "vertex buffer of another device",
				want: "DrawCall.VertexBuffers[0].Buffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.VertexBuffers[0].Buffer = newVertexBuffer(t, other, triangleVertices)
					return c
				},
			},
			{
				name: "index buffer of another device",
				want: "DrawCall.IndexBuffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					c := f.call(3)
					c.IndexBuffer = newIndexBuffer(t, other, []uint32{0, 1, 2}, 2, 0)
					c.IndexSize = 2
					return c
				},
			},
			{
				name: "typed nil target",
				want: "DrawCall.Target",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					var tgt *texture3D
					c := f.call(3)
					c.Target = tgt
					return c
				},
			},
			{
				name: "typed nil pipeline",
				want: "DrawCall.Pipeline",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					var p *pipeline3D
					c := f.call(3)
					c.Pipeline = p
					return c
				},
			},
			{
				name: "typed nil vertex buffer",
				want: "DrawCall.VertexBuffers[0].Buffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					var b *buffer3D
					c := f.call(3)
					c.VertexBuffers[0].Buffer = b
					return c
				},
			},
			{
				name: "typed nil index buffer",
				want: "DrawCall.IndexBuffer",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					var b *buffer3D
					c := f.call(3)
					c.IndexBuffer = b
					c.IndexSize = 2
					return c
				},
			},
			{
				name: "target without UsageRenderTarget",
				want: "UsageRenderTarget",
				call: func(t *testing.T, f *drawFixture) gpu3d.DrawCall {
					tex := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
					c := f.call(3)
					c.Target = tex
					return c
				},
			},
		} {
			t.Run(c.name, func(t *testing.T) {
				f := newDrawFixture(t, d, desc)
				err := d.Draw(c.call(t, f))
				requireD3D11Error(t, c.name, err)
				if err != nil && !strings.Contains(err.Error(), c.want) {
					t.Errorf("error %q does not contain %q", err, c.want)
				}
				if !c.closes {
					requireImage(t, "target after the error", readAll(t, f.target), uniform(clearTexel), 1)
				}
			})
		}
	})
}

func TestDevice3DDrawPipelineErrors(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, opts Device3DOptions) {
		base := drawPipelineDesc(drawPixelHLSL)
		for _, c := range []struct {
			name string
			edit func(p *gpu3d.PipelineDesc)
		}{
			{"broken vertex HLSL", func(p *gpu3d.PipelineDesc) { p.VertexSource = brokenHLSL }},
			{"broken fragment HLSL", func(p *gpu3d.PipelineDesc) { p.FragmentSource = brokenHLSL }},
			{"missing vertex entry", func(p *gpu3d.PipelineDesc) { p.VertexEntry = "missing" }},
			{"missing fragment entry", func(p *gpu3d.PipelineDesc) { p.FragmentEntry = "missing" }},
			{"long compiler text", func(p *gpu3d.PipelineDesc) { p.VertexSource = manyErrorsHLSL() }},
		} {
			t.Run(c.name, func(t *testing.T) {
				desc := base
				c.edit(&desc)
				_, err := d.NewPipeline(desc)
				requireD3D11Error(t, c.name, err)
				if err == nil {
					return
				}
				if !strings.Contains(err.Error(), "error X") {
					t.Errorf("error %q does not contain the compiler text", err)
				}
				if n := len(err.Error()); n > maxErrorBytes {
					t.Errorf("error has %d bytes, the limit is %d", n, maxErrorBytes)
				}
			})
		}

		const constantText = "d3d11: constant blend factors are not supported"
		fields := []struct {
			name string
			set  func(b *gpu3d.Blend, v uint8)
		}{
			{"SrcRGB", func(b *gpu3d.Blend, v uint8) { b.SrcRGB = v }},
			{"DstRGB", func(b *gpu3d.Blend, v uint8) { b.DstRGB = v }},
			{"SrcA", func(b *gpu3d.Blend, v uint8) { b.SrcA = v }},
			{"DstA", func(b *gpu3d.Blend, v uint8) { b.DstA = v }},
		}
		for _, f := range fields {
			for _, v := range []uint8{7, 8, 0x17, 0x18} {
				t.Run(fmt.Sprintf("constant %s %#x", f.name, v), func(t *testing.T) {
					desc := base
					desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: 1, DstRGB: 1, SrcA: 1, DstA: 1, WriteMask: 15}
					f.set(&desc.Blend, v)
					_, err := d.NewPipeline(desc)
					if err == nil || err.Error() != constantText {
						t.Fatalf("NewPipeline error = %v, want %q", err, constantText)
					}
				})
			}
		}

		t.Run("constant factor with blending off", func(t *testing.T) {
			desc := base
			desc.Blend = gpu3d.Blend{SrcRGB: 7, DstA: 0x18, WriteMask: 15}
			p, err := d.NewPipeline(desc)
			if err != nil {
				t.Fatalf("NewPipeline: %v", err)
			}
			p.Close()
		})

		t.Run("closed device", func(t *testing.T) {
			closed := openResourceDevice(t, opts)
			closed.Close()
			_, err := closed.NewPipeline(base)
			requireD3D11Error(t, "NewPipeline", err)
		})
	})
}

// manyErrorsHLSL returns a vertex shader with 400 undefined names, so the compiler text is long.
func manyErrorsHLSL() string {
	var b strings.Builder
	b.WriteString("float4 main() : SV_Position {\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "\tfloat x%d = undefined%d;\n", i, i)
	}
	b.WriteString("\treturn 0;\n}\n")
	return b.String()
}

func TestDevice3DDrawRasterizerState(t *testing.T) {
	// Two draws with the same pixels can differ in the state, so the state is read directly.
	for _, c := range []struct {
		cull                 uint8
		frontCCW, scissor    bool
		wantCull             _D3D11_CULL_MODE
		wantCCW, wantScissor _BOOL
	}{
		{0, false, false, _D3D11_CULL_NONE, 0, 0},
		{1, true, true, _D3D11_CULL_FRONT, 1, 1},
		{2, true, false, _D3D11_CULL_BACK, 1, 0},
		{2, false, true, _D3D11_CULL_BACK, 0, 1},
	} {
		st := pipelineState{cullFace: c.cull, frontCCW: c.frontCCW, scissor: c.scissor}
		want := _D3D11_RASTERIZER_DESC{
			FillMode:              _D3D11_FILL_SOLID,
			CullMode:              c.wantCull,
			FrontCounterClockwise: c.wantCCW,
			DepthClipEnable:       1,
			ScissorEnable:         c.wantScissor,
		}
		if got := rasterizerDesc(st); got != want {
			t.Errorf("cull %d frontCCW %t scissor %t: rasterizer state %+v, want %+v", c.cull, c.frontCCW, c.scissor, got, want)
		}
	}
}

// boundScissor returns the first scissor rectangle that the device context holds.
func boundScissor(d *Device3D) _D3D11_RECT {
	n := uint32(1)
	var r _D3D11_RECT
	_, _, _ = syscall.Syscall(d.context.vtbl.RSGetScissorRects, 3, uintptr(unsafe.Pointer(d.context)),
		uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&r)))
	return r
}

func TestDevice3DDrawScissorBound(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		// The bound scissor rectangle is the scissor of the draw cut to the target. Without a
		// scissor, it is the whole target.
		for _, c := range []struct {
			name    string
			enabled bool
			rect    image.Rectangle
			want    _D3D11_RECT
		}{
			{"cut to the target", true, image.Rect(10, 20, 100, 100), _D3D11_RECT{left: 10, top: 20, right: drawSize, bottom: drawSize}},
			{"whole target without a pipeline scissor", false, image.Rect(10, 20, 100, 100), _D3D11_RECT{left: 0, top: 0, right: drawSize, bottom: drawSize}},
		} {
			t.Run(c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelHLSL)
				desc.Scissor = c.enabled
				p := mustPipeline(t, d, desc)
				target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
				vb := newVertexBuffer(t, d, quadList([3]float32{0, 1, 0}))
				call := baseCall(target, p, triangleBindings(vb), 6)
				call.Scissor = c.rect
				mustDraw(t, d, call)
				if got := boundScissor(d); got != c.want {
					t.Fatalf("bound scissor %+v, want %+v", got, c.want)
				}
			})
		}
	})
}

func TestDevice3DDrawErrorLimit(t *testing.T) {
	long := errors.New("d3d11: D3DCompile failed: " + strings.Repeat("é", 3000))
	got := limitError(long)
	if n := len(got.Error()); n > maxErrorBytes {
		t.Fatalf("limited error has %d bytes, the limit is %d", n, maxErrorBytes)
	}
	if !utf8.ValidString(got.Error()) {
		t.Fatal("limited error is not valid UTF-8")
	}
	if !strings.HasPrefix(got.Error(), "d3d11: D3DCompile failed: ") {
		t.Fatalf("limited error %q lost its start", got)
	}

	short := errors.New("d3d11: short")
	if got := limitError(short); got.Error() != short.Error() {
		t.Fatalf("short error changed to %q", got)
	}
}

func TestDevice3DDrawViewportLimits(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		nan := float32(math.NaN())
		for _, c := range []struct {
			name string
			vp   gpu3d.Viewport
			want string
		}{
			{"width above the limit", gpu3d.Viewport{W: 40000, H: drawSize, MaxZ: 1}, "Viewport.W"},
			{"X plus W above the limit", gpu3d.Viewport{X: 32000, W: 1000, H: drawSize, MaxZ: 1}, "Viewport.X"},
			{"NaN origin", gpu3d.Viewport{X: nan, W: drawSize, H: drawSize, MaxZ: 1}, "not finite"},
		} {
			t.Run(c.name, func(t *testing.T) {
				call := f.call(3)
				call.Viewport = c.vp
				err := d.Draw(call)
				if err == nil || !strings.HasPrefix(err.Error(), "gpu3d: ") || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("Draw error = %v, want a gpu3d error with %q", err, c.want)
				}
			})
		}
		requireImage(t, "target after the errors", readAll(t, f.target), uniform(clearTexel), 1)
	})
}

func TestDevice3DDrawAfterDraw(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		mustDraw(t, d, f.call(3))
		requireImage(t, "triangle", readAll(t, f.target), triangleWant(false), 2)

		// The target and the buffers are free after the draw, so each one updates and closes.
		if err := f.target.Update(image.Rect(0, 0, 1, 1), []byte{1, 2, 3, 4}, 4); err != nil {
			t.Fatal(err)
		}
		requireSameBytes(t, "texel after Update", readTexture(t, f.target, image.Rect(0, 0, 1, 1), 4), []byte{1, 2, 3, 4})

		ones := bytes.Repeat([]byte{0xAB}, 60)
		if err := f.vb.Update(0, ones); err != nil {
			t.Fatal(err)
		}
		requireSameBytes(t, "vertex buffer after Update", bufferBytes(t, d, f.vb), ones)
		if err := f.ib.Update(0, make([]byte, 6)); err != nil {
			t.Fatal(err)
		}
		f.vb.Close()
		f.ib.Close()
		f.target.Close()

		if err := d.device.GetDeviceRemovedReason(); err != nil {
			t.Fatalf("the device is removed after the draw: %v", err)
		}
		mustBuffer(t, d, gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	})
}

// boundRenderTarget returns the render target view that the device context holds, or nil when
// none is bound. The reference that the call adds is released.
func boundRenderTarget(d *Device3D) *_ID3D11RenderTargetView {
	var rtv *_ID3D11RenderTargetView
	_, _, _ = syscall.Syscall6(d.context.vtbl.OMGetRenderTargets, 4, uintptr(unsafe.Pointer(d.context)),
		1, uintptr(unsafe.Pointer(&rtv)), 0, 0, 0)
	if rtv != nil {
		rtv.Release()
	}
	return rtv
}

func TestDevice3DDrawUnbindsTarget(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		mustDraw(t, d, f.call(3))
		if rtv := boundRenderTarget(d); rtv != nil {
			t.Fatal("a render target view stays bound after the draw")
		}
	})
}

func TestDevice3DDrawReferences(t *testing.T) {
	forEachResourceOptions(t, func(t *testing.T, opts Device3DOptions) {
		// Create and close one device first, as the resource tests do. Then take the baseline.
		openResourceDevice(t, opts).Close()
		wantDevice, wantAdapter := controlReleaseCounts(t, opts)

		d := openResourceDevice(t, opts)
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		vb := newVertexBuffer(t, d, quadList([3]float32{0, 1, 0}))
		bindings := triangleBindings(vb)

		// Twenty pipelines stay open until the device closes. Their blend states use the indexes 300
		// to 319, which differ from the indexes of the transient pipelines.
		open := make([]gpu3d.Pipeline, 0, 20)
		for i := 0; i < 20; i++ {
			p := newStatePipeline(t, d, 300+i)
			open = append(open, p)
			mustDraw(t, d, baseCall(target, p, bindings, 6))
		}

		// Each of the 300 transient pipelines has its own blend state and closes after its draw.
		for i := 0; i < 300; i++ {
			p := newStatePipeline(t, d, i)
			mustDraw(t, d, baseCall(target, p, bindings, 6))
			p.Close()
			if n := len(d.blends); n > maxStateCache {
				t.Fatalf("%d blend states are cached after draw %d, the limit is %d", n, i, maxStateCache)
			}
			if n := len(d.rasterizers); n > maxStateCache {
				t.Fatalf("%d rasterizer states are cached after draw %d, the limit is %d", n, i, maxStateCache)
			}
		}

		// 320 blend states were created. The cache is cleared once, when it holds 256 states, so 64 remain.
		if got := len(d.blends); got != 64 {
			t.Fatalf("%d blend states are cached, want 64", got)
		}
		for _, p := range open {
			p.Close()
		}
		target.Close()
		vb.Close()

		gotDevice, gotAdapter := releaseCounts(t, d.device, d.Close)
		if gotDevice != wantDevice {
			t.Errorf("DXGI device has %d references after Close, want %d", gotDevice, wantDevice)
		}
		if gotAdapter != wantAdapter {
			t.Errorf("adapter has %d references after Close, want %d", gotAdapter, wantAdapter)
		}
	})
}

// vertexIDHLSL draws a triangle that covers the target. It reads no input, only SV_VertexID.
const vertexIDHLSL = `
struct VSOut {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

VSOut main(uint id : SV_VertexID) {
	VSOut o;
	float2 uv = float2((id << 1) & 2, id & 2);
	o.pos = float4(uv * float2(2.0, -2.0) + float2(-1.0, 1.0), 0.0, 1.0);
	o.col = float3(0.0, 1.0, 0.0);
	return o;
}
`

// drawPixelAlpha04HLSL returns the color with alpha 0.4.
const drawPixelAlpha04HLSL = `
struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return float4(i.col, 0.4);
}
`

// depthPixelHLSL writes the depth of the pixel to the red channel.
const depthPixelHLSL = `
struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return float4(i.pos.z, 0.0, 0.0, 1.0);
}
`

// constantTableHLSL returns the float4 at index y*64+x of a 4096 entry constant block, for the pixel
// (x, y). One draw reads the whole block.
const constantTableHLSL = `
cbuffer C : register(b0) {
	float4 c[4096];
};

struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	int idx = (int)i.pos.y * 64 + (int)i.pos.x;
	return c[idx];
}
`

// blendClear is the clear color of the blend tests. Its RGBA8 texel is 51, 102, 153, 204.
var blendClear = [4]float32{0.2, 0.4, 0.6, 0.8}

// badControl reports whether r is a control character other than newline and tab.
func badControl(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\t'
}

// onesBytes returns n bytes of float32 ones. n is a multiple of 4.
func onesBytes(n int) []byte {
	p := make([]byte, n)
	for i := 0; i < n; i += 4 {
		binary.LittleEndian.PutUint32(p[i:], math.Float32bits(1))
	}
	return p
}

// addRefCount adds one reference to the object whose AddRef method is addRef, and returns the new
// count. The caller releases the reference again.
func addRefCount(obj unsafe.Pointer, addRef uintptr) uint32 {
	r, _, _ := syscall.Syscall(addRef, 1, uintptr(obj), 0, 0)
	return uint32(r)
}

// boundVertexBuffers returns the vertex buffers of the slots 0 to n-1 that the device context holds.
// The references that the call adds are released.
func boundVertexBuffers(d *Device3D, n int) []*_ID3D11Buffer {
	bufs := make([]*_ID3D11Buffer, n)
	strides := make([]uint32, n)
	offsets := make([]uint32, n)
	_, _, _ = syscall.Syscall6(d.context.vtbl.IAGetVertexBuffers, 6, uintptr(unsafe.Pointer(d.context)),
		0, uintptr(n), uintptr(unsafe.Pointer(&bufs[0])), uintptr(unsafe.Pointer(&strides[0])),
		uintptr(unsafe.Pointer(&offsets[0])))
	for _, b := range bufs {
		if b != nil {
			b.Release()
		}
	}
	return bufs
}

// boundIndexBuffer returns the index buffer that the device context holds, or nil. The reference that
// the call adds is released.
func boundIndexBuffer(d *Device3D) *_ID3D11Buffer {
	var b *_ID3D11Buffer
	var format _DXGI_FORMAT
	var offset uint32
	_, _, _ = syscall.Syscall6(d.context.vtbl.IAGetIndexBuffer, 4, uintptr(unsafe.Pointer(d.context)),
		uintptr(unsafe.Pointer(&b)), uintptr(unsafe.Pointer(&format)), uintptr(unsafe.Pointer(&offset)), 0, 0)
	if b != nil {
		b.Release()
	}
	return b
}

// boundConstantBuffer returns the constant buffer of register 0 of the vertex stage, or of the pixel
// stage when vertex is false. The reference that the call adds is released.
func boundConstantBuffer(d *Device3D, vertex bool) *_ID3D11Buffer {
	get := d.context.vtbl.PSGetConstantBuffers
	if vertex {
		get = d.context.vtbl.VSGetConstantBuffers
	}
	var b *_ID3D11Buffer
	_, _, _ = syscall.Syscall6(get, 4, uintptr(unsafe.Pointer(d.context)), 0, 1,
		uintptr(unsafe.Pointer(&b)), 0, 0)
	if b != nil {
		b.Release()
	}
	return b
}

// removeWARPDevice removes the WARP device d with an out-of-range copy, as TestDevice3DResourceRemoved
// does. The test skips when the device stays.
func removeWARPDevice(t *testing.T, d *Device3D) {
	t.Helper()

	gb := mustBuffer(t, d, gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	box := _D3D11_BOX{left: 0, top: 0, front: 0, right: 17, bottom: 1, back: 1}
	src := make([]byte, 32)
	d.context.UpdateSubresource(unsafe.Pointer(gb.buf), 0, &box, unsafe.Pointer(&src[0]), 0, 0)
	d.context.Flush()
	if err := d.device.GetDeviceRemovedReason(); err == nil {
		t.Skip("the out-of-range UpdateSubresource did not remove the WARP device on this host")
	}
}

// runBlendCase draws the quad vb with desc into a target that holds blendClear, and requires want.
func runBlendCase(t *testing.T, d *Device3D, desc gpu3d.PipelineDesc, vb *buffer3D, want [4]byte, tolerance int) {
	t.Helper()

	p := mustPipeline(t, d, desc)
	target := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
	clearTexture(t, target, blendClear)
	mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 6))
	requireImage(t, "blend", readAll(t, target), uniform(want), tolerance)
}

func TestDevice3DDrawPipelineTypedNil(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		// The vertex shader has two inputs, so one attribute cannot fill its layout.
		desc := drawPipelineDesc(drawPixelHLSL)
		desc.Attributes = desc.Attributes[:1]
		p, err := d.NewPipeline(desc)
		if err == nil {
			p.Close()
			t.Fatal("NewPipeline with a missing attribute: got nil error")
		}
		if p != nil {
			t.Fatalf("NewPipeline returned %T with an error, want a nil interface", p)
		}
	})
}

func TestDevice3DDrawNoAttributes(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		t.Run("shader with LOC0 input", func(t *testing.T) {
			desc := gpu3d.PipelineDesc{
				VertexSource: drawVertexSource, FragmentSource: drawPixelHLSL,
				VertexEntry: "main", FragmentEntry: "main",
				Blend: gpu3d.Blend{WriteMask: 15},
			}
			p, err := d.NewPipeline(desc)
			if err == nil {
				p.Close()
				t.Fatal("NewPipeline: got nil error for a vertex shader with inputs and no attributes")
			}
			requireD3D11Error(t, "NewPipeline", err)
			if p != nil {
				t.Fatalf("NewPipeline returned %T with an error, want a nil interface", p)
			}
		})

		t.Run("SV_VertexID draws without vertex buffers", func(t *testing.T) {
			desc := gpu3d.PipelineDesc{
				VertexSource: vertexIDHLSL, FragmentSource: drawPixelHLSL,
				VertexEntry: "main", FragmentEntry: "main",
				Blend: gpu3d.Blend{WriteMask: 15},
			}
			p := mustPipeline(t, d, desc)
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			mustDraw(t, d, baseCall(target, p, nil, 3))
			requireImage(t, "full-screen triangle", readAll(t, target), uniform([4]byte{0, 255, 0, 255}), 2)
		})
	})
}

func TestDevice3DDrawErrorText(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		desc := drawPipelineDesc(drawPixelHLSL)

		// The compiler text names the source of an error, so it must not name the working directory.
		desc.VertexSource = brokenHLSL
		_, err = d.NewPipeline(desc)
		requireD3D11Error(t, "broken shader", err)
		if err != nil && strings.Contains(err.Error(), wd) {
			t.Errorf("error %q contains the working directory %q", err, wd)
		}

		// Invalid UTF-8 and control characters in the compiler text do not reach the error.
		desc.VertexSource = "#error bad \xff\xfe and \x01 text\n" + drawVertexSource
		_, err = d.NewPipeline(desc)
		requireD3D11Error(t, "#error", err)
		if err == nil {
			return
		}
		if !utf8.ValidString(err.Error()) {
			t.Errorf("error text is not valid UTF-8: %q", err)
		}
		if strings.ContainsFunc(err.Error(), badControl) {
			t.Errorf("error text %q contains a control character", err)
		}
	})
}

// TestDevice3DDrawPipelineKeepsNoSource checks that a pipeline keeps no string, so no shader source
// stays in memory after the compile.
func TestDevice3DDrawPipelineKeepsNoSource(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
		if _, ok := p.(*pipeline3D); !ok {
			t.Fatalf("NewPipeline returned %T, want *pipeline3D", p)
		}
		if field := stringField(reflect.TypeOf(pipeline3D{}), "pipeline3D"); field != "" {
			t.Fatalf("the pipeline keeps a string in %s", field)
		}
	})
}

// stringField returns the path of the first field of t that holds a string. It follows the struct
// fields and the elements of arrays, and it does not follow pointers or slices. It returns "" when no
// such field exists.
func stringField(t reflect.Type, path string) string {
	switch t.Kind() {
	case reflect.String:
		return path
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if p := stringField(f.Type, path+"."+f.Name); p != "" {
				return p
			}
		}
	case reflect.Array:
		return stringField(t.Elem(), path+"[]")
	}
	return ""
}

func TestDevice3DDrawNoAlphaTarget(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		vb := newVertexBuffer(t, d, quadList([3]float32{0.4, 0.2, 0.8}))

		// DST_ALPHA is the color factor of the source, and ZERO is the destination factor.
		desc := drawPipelineDesc(drawPixelHLSL)
		desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: 4, DstRGB: 0x11, OpRGB: 0, SrcA: 1, DstA: 0x11, OpA: 0, WriteMask: 15}
		p := mustPipeline(t, d, desc)

		for _, c := range []struct {
			name   string
			format gpu3d.Format
			want   [4]byte
		}{
			// Without alpha, DST_ALPHA reads as 1, so the color is the source.
			{"RGBX8", gpu3d.FormatRGBX8, [4]byte{102, 51, 204, 255}},
			{"BGRX8", gpu3d.FormatBGRX8, [4]byte{204, 51, 102, 255}},
			// With alpha 0, DST_ALPHA reads as 0, so the color is 0.
			{"RGBA8 with alpha 0", gpu3d.FormatRGBA8, [4]byte{0, 0, 0, 255}},
		} {
			t.Run(c.name, func(t *testing.T) {
				target := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: c.format, Usage: gpu3d.UsageRenderTarget})
				clearTexture(t, target, [4]float32{0.2, 0.4, 0.6, 0})
				mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 6))
				requireImage(t, c.name, readAll(t, target), uniform(c.want), 1)
			})
		}
	})
}

// TestDevice3DDrawSaturateNoAlpha checks SRC_ALPHA_SATURATE as a color factor. Without alpha, the
// destination alpha reads as 1, so the factor is min(source alpha, 1 - 1) and the color is 0. With
// alpha and a destination alpha of 0, the factor is min(source alpha, 1), so the color keeps its value.
func TestDevice3DDrawSaturateNoAlpha(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		vb := newVertexBuffer(t, d, quadList([3]float32{0.4, 0.2, 0.8}))

		// SRC_ALPHA_SATURATE is 6, and ZERO is 0x11.
		desc := drawPipelineDesc(drawPixelHLSL)
		desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: 6, DstRGB: 0x11, OpRGB: 0, SrcA: 1, DstA: 0x11, OpA: 0, WriteMask: 15}
		p := mustPipeline(t, d, desc)

		for _, c := range []struct {
			name   string
			format gpu3d.Format
			want   [4]byte
		}{
			{"RGBX8", gpu3d.FormatRGBX8, [4]byte{0, 0, 0, 255}},
			{"BGRX8", gpu3d.FormatBGRX8, [4]byte{0, 0, 0, 255}},
			{"RGBA8 with alpha 0", gpu3d.FormatRGBA8, [4]byte{102, 51, 204, 255}},
		} {
			t.Run(c.name, func(t *testing.T) {
				target := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: c.format, Usage: gpu3d.UsageRenderTarget})
				clearTexture(t, target, [4]float32{0.2, 0.4, 0.6, 0})
				mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 6))
				requireImage(t, c.name, readAll(t, target), uniform(c.want), 1)
			})
		}
	})
}

func TestDevice3DDrawConstantTail(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		p := mustPipeline(t, d, drawPipelineDesc(constantTableHLSL))
		vb := newVertexBuffer(t, d, quadList([3]float32{0, 1, 0}))
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		draw := func(constants []byte) {
			c := baseCall(target, p, triangleBindings(vb), 6)
			c.FSConstants = constants
			mustDraw(t, d, c)
		}
		white := [4]byte{255, 255, 255, 255}

		// The first draw sets all 4096 entries, so the last entry, at index 4095, reaches the shader.
		draw(onesBytes(65536))
		requireImage(t, "65536 bytes of ones", readAll(t, target), uniform(white), 1)

		// The second draw sets only the first entry. Index 8 is pixel (8, 0), index 20 is (20, 0),
		// index 3000 is (56, 46), and index 4095 is (63, 63). All of them must read 0.
		draw(onesBytes(16))
		requireImage(t, "16 bytes of ones", readAll(t, target), func(x, y int) [4]byte {
			if x == 0 && y == 0 {
				return white
			}
			return [4]byte{}
		}, 1)

		// A draw without constants reads 0 from every entry.
		draw(nil)
		requireImage(t, "no constants", readAll(t, target), uniform([4]byte{}), 1)
	})
}

func TestDevice3DDrawIndexedFirst(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		mustDraw(t, d, f.call(3))
		plain := readAll(t, f.target)

		for _, size := range []int{2, 4} {
			for _, off := range []int{0, 4} {
				t.Run(fmt.Sprintf("size %d offset %d", size, off), func(t *testing.T) {
					// First 1 reads indexes 1 to 3, so index 0 is skipped. The buffer ends at index 3.
					end := off + size*4
					c := f.call(3)
					c.IndexBuffer = newIndexBuffer(t, d, []uint32{0, 0, 1, 2}, size, off)
					c.IndexSize = size
					c.IndexOffset = off
					c.First = 1
					clearTexture(t, f.target, drawClear)
					mustDraw(t, d, c)
					requireSameBytes(t, "indexes that end at the buffer end", readAll(t, f.target), plain)

					// One byte less than the end is refused, and the target keeps its clear color.
					c.IndexBuffer = mustBuffer(t, d, gpu3d.BufferDesc{Size: end - 1, Usage: gpu3d.UsageIndex})
					clearTexture(t, f.target, drawClear)
					err := d.Draw(c)
					requireD3D11Error(t, "one byte short", err)
					if err != nil && !strings.Contains(err.Error(), "DrawCall.IndexBuffer") {
						t.Errorf("error %q does not name DrawCall.IndexBuffer", err)
					}
					requireImage(t, "target after the error", readAll(t, f.target), uniform(clearTexel), 1)
				})
			}
		}
	})
}

func TestDevice3DDrawConstantGrowth(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))
		for _, n := range []int{16, 272, 65536} {
			prev := d.vsConstants.buf
			if prev != nil {
				// The test holds one reference to the previous buffer while the draw runs.
				addRefCount(unsafe.Pointer(prev), prev.vtbl.AddRef)
			}

			c := f.call(3)
			c.VSConstants = make([]byte, n)
			mustDraw(t, d, c)

			if prev != nil {
				if d.vsConstants.buf != prev {
					// The growth released the reference of the device. Only the reference of the
					// hold and this new reference remain, so the count is 2.
					if got := addRefCount(unsafe.Pointer(prev), prev.vtbl.AddRef); got != 2 {
						t.Errorf("growth to %d bytes: the previous buffer has %d references, want 2", n, got)
					}
					prev.Release()
				}
				prev.Release()
			}
		}
	})
}

func TestDevice3DDrawViewportCorners(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
		vb := newVertexBuffer(t, d, quadList([3]float32{0, 1, 0}))
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		c := baseCall(target, p, triangleBindings(vb), 6)

		// The viewport covers columns 30 to 45 and rows 4 to 43. A swap of X and Y, or of W and H,
		// moves the area.
		c.Viewport = gpu3d.Viewport{X: 30, Y: 4, W: 16, H: 40, MaxZ: 1}
		mustDraw(t, d, c)
		green := [4]byte{0, 255, 0, 255}
		requireImage(t, "viewport 16 by 40 at (30, 4)", readAll(t, target),
			inRect(image.Rect(30, 4, 46, 44), green, clearTexel), 1)
	})
}

func TestDevice3DDrawDepthRange(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		p := mustPipeline(t, d, drawPipelineDesc(depthPixelHLSL))
		vb := newVertexBuffer(t, d, quadList([3]float32{0, 1, 0}))
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		c := baseCall(target, p, triangleBindings(vb), 6)

		// The vertex depth is 0, so the pixel depth is MinZ. That is 0.25, which is 64 in red.
		c.Viewport = gpu3d.Viewport{W: drawSize, H: drawSize, MinZ: 0.25, MaxZ: 0.5}
		mustDraw(t, d, c)
		requireImage(t, "depth 0.25", readAll(t, target), uniform([4]byte{64, 0, 0, 255}), 2)
	})
}

// blendFactorCases lists each factor of the virgl map. The source is (0.4, 0.2, 0.8) with alpha 0.4,
// and the target holds (0.2, 0.4, 0.6) with alpha 0.8. The RGB column is the result with SrcRGB set
// to the factor and DstRGB ZERO. The alpha column is the result with SrcA set to the factor and DstA
// ZERO.
var blendFactorCases = []struct {
	name  string
	f     uint8
	rgb   [3]byte
	alpha byte
}{
	{"ZERO", 0x11, [3]byte{0, 0, 0}, 0},
	{"ONE", 1, [3]byte{102, 51, 204}, 102},
	{"SRC_COLOR", 2, [3]byte{41, 10, 163}, 41},
	{"SRC_ALPHA", 3, [3]byte{41, 20, 82}, 41},
	{"DST_ALPHA", 4, [3]byte{82, 41, 163}, 82},
	{"DST_COLOR", 5, [3]byte{20, 20, 122}, 82},
	{"SRC_ALPHA_SATURATE", 6, [3]byte{20, 10, 41}, 102},
	{"INV_SRC_COLOR", 0x12, [3]byte{61, 41, 41}, 61},
	{"INV_SRC_ALPHA", 0x13, [3]byte{61, 31, 122}, 61},
	{"INV_DST_ALPHA", 0x14, [3]byte{20, 10, 41}, 20},
	{"INV_DST_COLOR", 0x15, [3]byte{82, 31, 82}, 20},
}

// blendOpCases lists each operation. The RGB column is the result with ONE and ONE factors on RGB.
// The alpha column is the result with ONE and ONE factors on alpha.
var blendOpCases = []struct {
	name  string
	op    uint8
	rgb   [3]byte
	alpha byte
}{
	{"ADD", 0, [3]byte{153, 153, 255}, 255},
	{"SUBTRACT", 1, [3]byte{51, 0, 51}, 0},
	{"REVERSE_SUBTRACT", 2, [3]byte{0, 51, 0}, 102},
	{"MIN", 3, [3]byte{51, 51, 153}, 102},
	{"MAX", 4, [3]byte{102, 102, 204}, 204},
}

func TestDevice3DDrawBlendFactors(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		vb := newVertexBuffer(t, d, quadList([3]float32{0.4, 0.2, 0.8}))
		src := [3]byte{102, 51, 204}
		for _, c := range blendFactorCases {
			t.Run("RGB "+c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelAlpha04HLSL)
				desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: c.f, DstRGB: 0x11, SrcA: 1, DstA: 0x11, WriteMask: 15}
				runBlendCase(t, d, desc, vb, [4]byte{c.rgb[0], c.rgb[1], c.rgb[2], 102}, 1)
			})
			t.Run("alpha "+c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelAlpha04HLSL)
				desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: 1, DstRGB: 0x11, SrcA: c.f, DstA: 0x11, WriteMask: 15}
				runBlendCase(t, d, desc, vb, [4]byte{src[0], src[1], src[2], c.alpha}, 1)
			})
		}
		for _, c := range blendOpCases {
			t.Run("RGB "+c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelAlpha04HLSL)
				desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: 1, DstRGB: 1, OpRGB: c.op, SrcA: 1, DstA: 0x11, WriteMask: 15}
				runBlendCase(t, d, desc, vb, [4]byte{c.rgb[0], c.rgb[1], c.rgb[2], 102}, 1)
			})
			t.Run("alpha "+c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelAlpha04HLSL)
				desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: 1, DstRGB: 0x11, SrcA: 1, DstA: 1, OpA: c.op, WriteMask: 15}
				runBlendCase(t, d, desc, vb, [4]byte{src[0], src[1], src[2], c.alpha}, 1)
			})
		}
	})
}

func TestDevice3DDrawUnbinds(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		desc := drawPipelineDesc(biasPixelHLSL)
		desc.VertexSource = scaleVertexSource
		p := mustPipeline(t, d, desc)
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		vb := newVertexBuffer(t, d, triangleVertices)
		ib := newIndexBuffer(t, d, []uint32{0, 1, 2}, 2, 0)

		// The draw binds two vertex buffers, an index buffer, and constants for both stages.
		c := baseCall(target, p, triangleBindings(vb), 3)
		c.IndexBuffer = ib
		c.IndexSize = 2
		c.VSConstants = constBytes(16, 1, 1)
		c.FSConstants = constBytes(16, 0, 0)
		mustDraw(t, d, c)

		for slot, b := range boundVertexBuffers(d, 2) {
			if b != nil {
				t.Errorf("vertex buffer slot %d stays bound after the draw", slot)
			}
		}
		if boundIndexBuffer(d) != nil {
			t.Error("the index buffer stays bound after the draw")
		}
		if boundConstantBuffer(d, true) != nil {
			t.Error("the vertex constant buffer stays bound after the draw")
		}
		if boundConstantBuffer(d, false) != nil {
			t.Error("the pixel constant buffer stays bound after the draw")
		}
	})
}

func TestDevice3DDrawRemovedDevice(t *testing.T) {
	// Only the WARP device is removed on purpose, as in TestDevice3DResourceRemoved.
	d := openResourceDevice(t, Device3DOptions{WARP: true})
	p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	vb := newVertexBuffer(t, d, triangleVertices)
	removeWARPDevice(t, d)

	err := d.Draw(baseCall(target, p, triangleBindings(vb), 3))
	requireRemovedError(t, "Draw", err)
}

func TestDevice3DDrawClosedDevice(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		vb := newVertexBuffer(t, d, triangleVertices)
		d.Close()

		err := d.Draw(baseCall(target, p, triangleBindings(vb), 3))
		requireD3D11Error(t, "Draw after Close", err)
		if err != nil && !strings.Contains(err.Error(), "closed") {
			t.Errorf("error %q does not report a closed device", err)
		}
	})
}

func TestDevice3DDrawInvalidDescriptor(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, c := range []struct {
			name string
			edit func(p *gpu3d.PipelineDesc)
			want string
		}{
			{"cull face 3", func(p *gpu3d.PipelineDesc) { p.CullFace = 3 }, "PipelineDesc.CullFace"},
			{"empty vertex HLSL", func(p *gpu3d.PipelineDesc) { p.VertexSource = "" }, "PipelineDesc.VertexSource"},
		} {
			t.Run(c.name, func(t *testing.T) {
				desc := drawPipelineDesc(drawPixelHLSL)
				c.edit(&desc)
				p, err := d.NewPipeline(desc)
				if err == nil {
					p.Close()
					t.Fatal("NewPipeline: got nil error for an invalid descriptor")
				}
				if !strings.HasPrefix(err.Error(), "gpu3d: ") || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("NewPipeline error = %v, want a gpu3d error that names %s", err, c.want)
				}
				if p != nil {
					t.Fatalf("NewPipeline returned %T with an error, want a nil interface", p)
				}
			})
		}
	})
}

func TestDevice3DDrawAttributesCopied(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		desc := drawPipelineDesc(drawPixelHLSL)
		p := mustPipeline(t, d, desc)

		// The caller changes its attribute slice after NewPipeline. The pipeline keeps its own copy,
		// so the draw still reads the second vertex buffer.
		desc.Attributes[1].Buffer = 7

		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		vb := newVertexBuffer(t, d, triangleVertices)
		mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 3))
		requireImage(t, "triangle", readAll(t, target), triangleWant(false), 2)
	})
}

func TestDevice3DDrawLayoutFailureReleases(t *testing.T) {
	forEachResourceOptions(t, func(t *testing.T, opts Device3DOptions) {
		// Create and close one device first, as the resource tests do. Then take the baseline.
		openResourceDevice(t, opts).Close()
		wantDevice, wantAdapter := controlReleaseCounts(t, opts)

		d := openResourceDevice(t, opts)
		// One attribute cannot fill the layout, so NewPipeline fails after both shaders compile.
		desc := drawPipelineDesc(drawPixelHLSL)
		desc.Attributes = desc.Attributes[:1]
		for i := 0; i < 50; i++ {
			p, err := d.NewPipeline(desc)
			if err == nil {
				p.Close()
				t.Fatalf("NewPipeline %d: got nil error", i)
			}
		}

		gotDevice, gotAdapter := releaseCounts(t, d.device, d.Close)
		if gotDevice != wantDevice {
			t.Errorf("DXGI device has %d references after Close, want %d", gotDevice, wantDevice)
		}
		if gotAdapter != wantAdapter {
			t.Errorf("adapter has %d references after Close, want %d", gotAdapter, wantAdapter)
		}
	})
}

func TestDevice3DDrawCountZeroOutside(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDrawFixture(t, d, drawPipelineDesc(drawPixelHLSL))

		// Count 0 draws nothing, so a first vertex or index past the buffers is not an error.
		c := f.call(0)
		c.First = 1000
		if err := d.Draw(c); err != nil {
			t.Fatalf("Count 0 with a vertex range past the buffer: %v", err)
		}
		c.IndexBuffer = f.ib
		c.IndexSize = 2
		if err := d.Draw(c); err != nil {
			t.Fatalf("Count 0 with an index range past the buffer: %v", err)
		}
		requireImage(t, "target after the empty draws", readAll(t, f.target), uniform(clearTexel), 1)
	})
}

// TestBlendFactor3DTable compares blendFactor3D with the factors that the device used before
// gpu3d.NormalizeBlendFactor replaced its own tables. The four results of a factor are: the color blend
// and the alpha blend of a target with alpha, then both of a target without alpha.
func TestBlendFactor3DTable(t *testing.T) {
	const (
		one     = _D3D11_BLEND_ONE
		zero    = _D3D11_BLEND_ZERO
		srcC    = _D3D11_BLEND_SRC_COLOR
		invSrcC = _D3D11_BLEND_INV_SRC_COLOR
		srcA    = _D3D11_BLEND_SRC_ALPHA
		invSrcA = _D3D11_BLEND_INV_SRC_ALPHA
		dstA    = _D3D11_BLEND_DEST_ALPHA
		invDstA = _D3D11_BLEND_INV_DEST_ALPHA
		dstC    = _D3D11_BLEND_DEST_COLOR
		invDstC = _D3D11_BLEND_INV_DEST_COLOR
		sat     = _D3D11_BLEND_SRC_ALPHA_SAT
	)
	cases := []struct {
		name string
		f    uint8
		want [4]_D3D11_BLEND // color, alpha, color without target alpha, alpha without target alpha
	}{
		{"ONE", 1, [4]_D3D11_BLEND{one, one, one, one}},
		{"SRC_COLOR", 2, [4]_D3D11_BLEND{srcC, srcA, srcC, srcA}},
		{"SRC_ALPHA", 3, [4]_D3D11_BLEND{srcA, srcA, srcA, srcA}},
		{"DST_ALPHA", 4, [4]_D3D11_BLEND{dstA, dstA, one, one}},
		{"DST_COLOR", 5, [4]_D3D11_BLEND{dstC, dstA, dstC, one}},
		{"SRC_ALPHA_SATURATE", 6, [4]_D3D11_BLEND{sat, one, zero, one}},
		{"ZERO", 0x11, [4]_D3D11_BLEND{zero, zero, zero, zero}},
		{"INV_SRC_COLOR", 0x12, [4]_D3D11_BLEND{invSrcC, invSrcA, invSrcC, invSrcA}},
		{"INV_SRC_ALPHA", 0x13, [4]_D3D11_BLEND{invSrcA, invSrcA, invSrcA, invSrcA}},
		{"INV_DST_ALPHA", 0x14, [4]_D3D11_BLEND{invDstA, invDstA, zero, zero}},
		{"INV_DST_COLOR", 0x15, [4]_D3D11_BLEND{invDstC, invDstA, invDstC, zero}},
	}
	for _, c := range cases {
		got := [4]_D3D11_BLEND{
			blendFactor3D(c.f, false, true),
			blendFactor3D(c.f, true, true),
			blendFactor3D(c.f, false, false),
			blendFactor3D(c.f, true, false),
		}
		if got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	if len(cases) != len(blendFactors3D) {
		t.Errorf("the table has %d factors, blendFactors3D has %d", len(cases), len(blendFactors3D))
	}
	for _, f := range []gpu3d.Format{gpu3d.FormatRGBA8, gpu3d.FormatBGRA8, gpu3d.FormatRGBA16F} {
		if !hasAlpha3D(f) {
			t.Errorf("hasAlpha3D(%d) is false, want true", f)
		}
	}
	for _, f := range []gpu3d.Format{gpu3d.FormatRGBX8, gpu3d.FormatBGRX8, gpu3d.FormatR8} {
		if hasAlpha3D(f) {
			t.Errorf("hasAlpha3D(%d) is true, want false", f)
		}
	}
}
