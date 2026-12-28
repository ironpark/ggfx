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
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// The tests of the device run on the Metal device of the machine, like the tests of the bindings. They
// read back what the GPU drew. Every test also passes with MTL_DEBUG_LAYER=1.

// drawSize is the width and height of the draw targets, in texels.
const drawSize = 64

var (
	// drawClear is the clear color of the draw tests.
	drawClear = [4]float32{0.2, 0.4, 0.6, 1}
	// clearTexel is drawClear as RGBA8 bytes.
	clearTexel = [4]byte{51, 102, 153, 255}
)

// testMSL holds the functions of the device tests. A pipeline names one vertex function and one
// fragment function of it. A vertex function writes [[point_size]], as the MSL of naga does, so that
// it draws points too.
const testMSL = `
#include <metal_stdlib>
using namespace metal;

struct VIn {
    float2 pos [[attribute(0)]];
    float3 col [[attribute(1)]];
};

struct VOut {
    float4 position [[position]];
    float3 col [[user(col)]];
    float size [[point_size]];
};

struct FIn {
    float4 position [[position]];
    float3 col [[user(col)]];
};

struct Vector {
    float4 v;
};

struct Table {
    float4 entry[4096];
};

vertex VOut draw_vs(VIn in [[stage_in]]) {
    VOut o;
    o.position = float4(in.pos, 0.0, 1.0);
    o.col = in.col;
    o.size = 1.0;
    return o;
}

// scale_vs multiplies the position by the first two vertex constants. The third one is the depth.
vertex VOut scale_vs(VIn in [[stage_in]], constant Vector& c [[buffer(16)]]) {
    VOut o;
    o.position = float4(in.pos * c.v.xy, c.v.z, 1.0);
    o.col = in.col;
    o.size = 1.0;
    return o;
}

struct UIn {
    float2 pos [[attribute(0)]];
    uint4 val [[attribute(1)]];
};

// uint_vs reads unsigned integers and gives them as a color in bytes.
vertex VOut uint_vs(UIn in [[stage_in]]) {
    VOut o;
    o.position = float4(in.pos, 0.0, 1.0);
    o.col = float3(in.val.xyz) / 255.0;
    o.size = 1.0;
    return o;
}

struct IIn {
    float2 pos [[attribute(0)]];
    float2 offset [[attribute(1)]];
    float3 col [[attribute(2)]];
};

// inst_vs moves a cell of a quarter of clip space by the offset of its instance.
vertex VOut inst_vs(IIn in [[stage_in]]) {
    VOut o;
    o.position = float4(in.pos + in.offset, 0.0, 1.0);
    o.col = in.col;
    o.size = 1.0;
    return o;
}

// vtex_vs reads the color from the middle of a texture in the vertex function.
vertex VOut vtex_vs(VIn in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]]) {
    VOut o;
    o.position = float4(in.pos, 0.0, 1.0);
    o.col = t.sample(s, float2(0.5), level(0.0)).rgb;
    o.size = 1.0;
    return o;
}

// other_buffer_vs reads a buffer that no draw binds.
vertex VOut other_buffer_vs(VIn in [[stage_in]], constant Vector& c [[buffer(20)]]) {
    VOut o;
    o.position = float4(in.pos * c.v.xy, 0.0, 1.0);
    o.col = in.col;
    o.size = 1.0;
    return o;
}

fragment float4 draw_fs(FIn in [[stage_in]]) {
    return float4(in.col, 1.0);
}

fragment float4 alpha_fs(FIn in [[stage_in]]) {
    return float4(in.col, 0.5);
}

// bias_fs adds the first fragment constant to the color.
fragment float4 bias_fs(FIn in [[stage_in]], constant Vector& c [[buffer(0)]]) {
    return float4(in.col, 1.0) + c.v;
}

// table_fs returns the entry of the texel under the fragment from a table of 65536 bytes.
fragment float4 table_fs(FIn in [[stage_in]], constant Table& c [[buffer(0)]]) {
    uint2 p = uint2(in.position.xy);
    return c.entry[p.x + 64u * p.y];
}

// sample_fs reads a texture at the coordinate in the color.
fragment float4 sample_fs(FIn in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]]) {
    return t.sample(s, in.col.xy);
}

// sample_map_fs reads a texture at the coordinate in the color, scaled and moved by the first constant.
fragment float4 sample_map_fs(FIn in [[stage_in]], constant Vector& c [[buffer(0)]],
                              texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]]) {
    return t.sample(s, in.col.xy * c.v.xy + c.v.zw);
}

// sample_bias_fs reads a texture with a bias of 4 levels.
fragment float4 sample_bias_fs(FIn in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]]) {
    return t.sample(s, in.col.xy, bias(4.0));
}

// high_slot_fs adds the textures of the slots 3 and 15, and reads them with the samplers 5 and 15.
fragment float4 high_slot_fs(FIn in [[stage_in]], texture2d<float> a [[texture(3)]], sampler sa [[sampler(5)]],
                             texture2d<float> b [[texture(15)]], sampler sb [[sampler(15)]]) {
    return a.sample(sa, in.col.xy) + b.sample(sb, in.col.xy) + float4(0.0, 0.0, 0.5, 0.0);
}

// cube_fs reads a cube texture, which the device does not have.
fragment float4 cube_fs(FIn in [[stage_in]], texturecube<float> t [[texture(0)]], sampler s [[sampler(0)]]) {
    return t.sample(s, in.col);
}

// two_buffers_fs reads a second buffer, which no draw binds.
fragment float4 two_buffers_fs(FIn in [[stage_in]], constant Vector& a [[buffer(0)]], constant Vector& b [[buffer(1)]]) {
    return a.v + b.v;
}
`

// brokenMSL is a fragment function with a syntax error.
const brokenMSL = "fragment float4 broken_fs( { return float4(1.0); }"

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

// floatBytes packs the floats, little-endian.
func floatBytes(v ...float32) []byte {
	out := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(f))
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

// uvQuad returns the six vertices of the quad with the texture coordinate of each corner as its color:
// the middle of the texel (x, y) of the target has the coordinate ((x+0.5)/64, (y+0.5)/64).
func uvQuad() []drawVertex {
	corners := []drawVertex{{-1, -1, 0, 1, 0}, {1, -1, 1, 1, 0}, {-1, 1, 0, 0, 0}, {1, 1, 1, 0, 0}}
	return expandVertices(corners, quadIndices)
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

// newTestDevice opens the Metal device and closes it at the end of the test. A Mac that runs these
// tests has a Metal device, so no device is a failure and not a skip.
func newTestDevice(t *testing.T) *DeviceMetal {
	t.Helper()
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatalf("NewDeviceMetal: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// mustBuffer creates a buffer and closes it at the end of the test.
func mustBuffer(t *testing.T, d *DeviceMetal, desc gpu3d.BufferDesc) *bufferMetal {
	t.Helper()
	b, err := d.NewBuffer(desc)
	if err != nil {
		t.Fatalf("NewBuffer(%+v): %v", desc, err)
	}
	t.Cleanup(b.Close)
	return b.(*bufferMetal)
}

// mustTexture creates a texture and closes it at the end of the test.
func mustTexture(t *testing.T, d *DeviceMetal, desc gpu3d.TextureDesc) *textureMetal {
	t.Helper()
	tex, err := d.NewTexture(desc)
	if err != nil {
		t.Fatalf("NewTexture(%+v): %v", desc, err)
	}
	t.Cleanup(tex.Close)
	return tex.(*textureMetal)
}

// mustPipeline creates a pipeline and closes it at the end of the test.
func mustPipeline(t *testing.T, d *DeviceMetal, desc gpu3d.PipelineDesc) *pipelineMetal {
	t.Helper()
	p, err := d.NewPipeline(desc)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	t.Cleanup(p.Close)
	return p.(*pipelineMetal)
}

// pipelineDesc returns the descriptor of the test layout with the functions vs and fs of testMSL, for a
// target of gpu3d.FormatRGBA8 without a depth target.
func pipelineDesc(vs, fs string) gpu3d.PipelineDesc {
	return gpu3d.PipelineDesc{
		VertexSource:   testMSL,
		FragmentSource: testMSL,
		VertexEntry:    vs,
		FragmentEntry:  fs,
		Attributes: []gpu3d.Attribute{
			{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
			{Slot: 1, Buffer: 1, Offset: 0, Format: gpu3d.FormatRGB32F},
		},
		Blend:        gpu3d.Blend{WriteMask: 15},
		TargetFormat: gpu3d.FormatRGBA8,
	}
}

// drawPipelineDesc returns the descriptor of the test layout with the fragment function fs.
func drawPipelineDesc(fs string) gpu3d.PipelineDesc {
	return pipelineDesc("draw_vs", fs)
}

// triangleBindings binds vb to two vertex buffer slots. The positions start at byte 0 and the colors
// start at byte 8 of each 20-byte vertex.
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

// clearTexture clears tex to c and fails the test on an error.
func clearTexture(t *testing.T, tex gpu3d.Texture, c [4]float32) {
	t.Helper()
	if err := tex.Clear(c); err != nil {
		t.Fatal(err)
	}
}

// newDrawTarget creates a 64 x 64 render target of format f and clears it to drawClear.
func newDrawTarget(t *testing.T, d *DeviceMetal, f gpu3d.Format) *textureMetal {
	t.Helper()
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: f, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
	clearTexture(t, tex, drawClear)
	return tex
}

// newDepthTarget creates a 64 x 64 depth target with the usage, and clears it to the depth z and the
// stencil s.
func newDepthTarget(t *testing.T, d *DeviceMetal, usage gpu3d.Usage, z float32, s uint8) *textureMetal {
	t.Helper()
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatD24S8, Usage: usage})
	if err := tex.ClearDepthStencil(gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: z, S: s}); err != nil {
		t.Fatal(err)
	}
	return tex
}

// newVertexBuffer creates a vertex buffer that holds vs.
func newVertexBuffer(t *testing.T, d *DeviceMetal, vs []drawVertex) *bufferMetal {
	t.Helper()
	b := mustBuffer(t, d, gpu3d.BufferDesc{Size: 20 * len(vs), Usage: gpu3d.UsageVertex})
	if err := b.Update(0, vertexBytes(vs)); err != nil {
		t.Fatal(err)
	}
	return b
}

// floatBuffer creates a vertex buffer that holds the floats.
func floatBuffer(t *testing.T, d *DeviceMetal, v ...float32) *bufferMetal {
	t.Helper()
	b := mustBuffer(t, d, gpu3d.BufferDesc{Size: 4 * len(v), Usage: gpu3d.UsageVertex})
	if err := b.Update(0, floatBytes(v...)); err != nil {
		t.Fatal(err)
	}
	return b
}

// newIndexBuffer creates an index buffer. The indexes start at byte off, and each index has size bytes.
// The bytes before off are 0.
func newIndexBuffer(t *testing.T, d *DeviceMetal, idx []uint32, size, off int) *bufferMetal {
	t.Helper()
	b := mustBuffer(t, d, gpu3d.BufferDesc{Size: off + size*len(idx), Usage: gpu3d.UsageIndex})
	if err := b.Update(off, packIndices(idx, size)); err != nil {
		t.Fatal(err)
	}
	return b
}

// readTexture returns the rectangle r of tex with rows of stride bytes.
func readTexture(t *testing.T, tex gpu3d.Texture, r image.Rectangle, stride int) []byte {
	t.Helper()
	p, err := tex.Read(r, stride)
	if err != nil {
		t.Fatalf("Read(%v, %d): %v", r, stride, err)
	}
	return p
}

// readAll returns every texel of a draw target with rows of 4 * drawSize bytes.
func readAll(t *testing.T, tex gpu3d.Texture) []byte {
	t.Helper()
	return readTexture(t, tex, image.Rect(0, 0, drawSize, drawSize), 4*drawSize)
}

// mustDraw runs c and fails the test on an error.
func mustDraw(t *testing.T, d *DeviceMetal, c gpu3d.DrawCall) {
	t.Helper()
	if err := d.Draw(c); err != nil {
		t.Fatalf("Draw: %v", err)
	}
}

// requireImage fails the test when a texel of got differs from want(x, y) by more than tolerance in a
// channel. The alpha byte must match exactly.
func requireImage(t *testing.T, what string, got []byte, want func(x, y int) [4]byte, tolerance int) {
	t.Helper()
	if len(got) != 4*drawSize*drawSize {
		t.Fatalf("%s: got %d bytes, want %d", what, len(got), 4*drawSize*drawSize)
	}
	for y := range drawSize {
		for x := range drawSize {
			i := 4 * (y*drawSize + x)
			w := want(x, y)
			for ch := range 4 {
				tol := tolerance
				if ch == 3 {
					tol = 0
				}
				if diff := int(got[i+ch]) - int(w[ch]); diff < -tol || diff > tol {
					t.Fatalf("%s: texel (%d, %d) is %v, want %v within %d", what, x, y, got[i:i+4], w, tolerance)
				}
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

// triangleColor returns the barycentric weights of the pixel center (x, y) in the test triangle. The
// weights are the red, green, and blue shares of the color. The flag reports whether the pixel center is
// inside the triangle.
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
	target *textureMetal
	pipe   *pipelineMetal
	vb     *bufferMetal // the triangle, 60 bytes
	ib     *bufferMetal // indexes 0, 1, 2 as 16-bit values
}

// newDrawFixture creates a cleared target, a pipeline from desc, the triangle, and its indexes.
func newDrawFixture(t *testing.T, d *DeviceMetal, desc gpu3d.PipelineDesc) *drawFixture {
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

// requireMetalError fails the test unless err is an error of the package.
func requireMetalError(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", what)
	}
	if !strings.HasPrefix(err.Error(), "metal: ") && !strings.HasPrefix(err.Error(), "gpu3d: ") {
		t.Fatalf("%s: error %q has no package prefix", what, err)
	}
}

func TestDeviceContract(t *testing.T) {
	d := newTestDevice(t)
	if d.AdapterName() == "" {
		t.Error("AdapterName is empty")
	}
	t.Logf("adapter %q", d.AdapterName())
	if got := d.ShaderLanguage(); got != gpu3d.ShaderMSL {
		t.Errorf("ShaderLanguage = %d, want gpu3d.ShaderMSL", got)
	}
	if !d.RequiresVertexBoundsCheck() {
		t.Error("RequiresVertexBoundsCheck = false, want true")
	}
	if err := d.Lost(); err != nil {
		t.Errorf("Lost of a new device: %v", err)
	}
}

// TestDeviceTextureMemoryBytes checks the estimate of the GPU memory: 8 bytes for each texel of a depth
// texture, and the estimate of gpu3d for a color texture.
func TestDeviceTextureMemoryBytes(t *testing.T) {
	d := newTestDevice(t)
	for _, c := range []struct {
		desc gpu3d.TextureDesc
		want int
	}{
		{gpu3d.TextureDesc{Width: 256, Height: 256, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil}, 256 * 256 * 8},
		{gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil}, 128 * 128 * 8},
		{gpu3d.TextureDesc{Width: 2048, Height: 2048, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled}, 2048 * 2048 * 8},
		{gpu3d.TextureDesc{Width: 256, Height: 256, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled}, 256 * 256 * 4},
		{gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatR8, Usage: gpu3d.UsageSampled}, gpu3d.MinResourceBytes},
		{gpu3d.TextureDesc{Width: 256, Height: 256, Format: gpu3d.FormatRGBA16F, Usage: gpu3d.UsageRenderTarget}, 256 * 256 * 8},
	} {
		got := d.TextureMemoryBytes(c.desc)
		if got != c.want {
			t.Errorf("TextureMemoryBytes(%+v) = %d, want %d", c.desc, got, c.want)
		}
		if got < c.desc.MemoryBytes() {
			t.Errorf("TextureMemoryBytes(%+v) = %d, below TextureDesc.MemoryBytes %d", c.desc, got, c.desc.MemoryBytes())
		}
	}
}

func TestDeviceCloseTwice(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	d.Close()
	if err := d.Lost(); err != nil {
		t.Errorf("Lost after Close = %v, want nil", err)
	}
}

func TestDeviceTwo(t *testing.T) {
	a, b := newTestDevice(t), newTestDevice(t)
	ta := newDrawTarget(t, a, gpu3d.FormatRGBA8)
	tb := newDrawTarget(t, b, gpu3d.FormatRGBA8)
	clearTexture(t, tb, [4]float32{1, 0, 0, 1})
	requireImage(t, "first device", readAll(t, ta), uniform(clearTexel), 0)
	requireImage(t, "second device", readAll(t, tb), uniform([4]byte{255, 0, 0, 255}), 0)

	// A resource of one device is no resource of the other.
	p := mustPipeline(t, a, drawPipelineDesc("draw_fs"))
	vb := newVertexBuffer(t, a, triangleVertices)
	err := b.Draw(baseCall(tb, p, triangleBindings(vb), 3))
	if err == nil || !strings.Contains(err.Error(), "DrawCall.Pipeline is not an open pipeline of this device") {
		t.Errorf("Draw with the pipeline of another device: %v", err)
	}
	err = a.Draw(baseCall(tb, p, triangleBindings(vb), 3))
	if err == nil || !strings.Contains(err.Error(), "DrawCall.Target is not an open texture of this device") {
		t.Errorf("Draw into the target of another device: %v", err)
	}
}

// TestDeviceClosed checks that each call on a closed device gives an error and that each resource
// still closes.
func TestDeviceClosed(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatal(err)
	}
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	mustDraw(t, d, f.call(3))
	other := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	d.Close()

	closed := "metal: device is closed"
	check := func(what string, err error) {
		t.Helper()
		if err == nil || err.Error() != closed {
			t.Errorf("%s on a closed device: %v, want %q", what, err, closed)
		}
	}
	_, err = d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	check("NewBuffer", err)
	_, err = d.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	check("NewTexture", err)
	_, err = d.NewPipeline(drawPipelineDesc("draw_fs"))
	check("NewPipeline", err)
	check("Draw", d.Draw(f.call(3)))
	check("CopyTexture", d.CopyTexture(gpu3d.TextureCopy{Src: f.target, Dst: other, SrcRect: image.Rect(0, 0, 1, 1)}))
	check("Buffer.Update", f.vb.Update(0, []byte{1}))
	check("Texture.Update", f.target.Update(image.Rect(0, 0, 1, 1), make([]byte, 4), 4))
	check("Texture.Clear", f.target.Clear([4]float32{}))
	_, err = f.target.Read(image.Rect(0, 0, 1, 1), 4)
	check("Texture.Read", err)
	if err := d.Lost(); err != nil {
		t.Errorf("Lost after Close = %v, want nil", err)
	}
	// The cleanups of the test close each resource after the device.
}

// TestDeviceLost makes a command buffer of the device fail and checks that each call returns the same
// limited error, that a read returns no texel, and that Close ends the loss.
func TestDeviceLost(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	mustDraw(t, d, f.call(3))

	// The text of an error of Metal comes from a driver. It can be long, and no rule keeps it valid.
	message := "GPU \x00restart\x1b[31m\xff\xfe\r\n\ttab " + strings.Repeat("ë", 4096)
	d.fail(&mtlError{domain: mtlCommandBufferErrorDomain, code: mtlCommandBufferErrorInternal, message: message})
	// A second failure does not replace the first one.
	d.fail(&mtlError{domain: mtlCommandBufferErrorDomain, code: mtlCommandBufferErrorTimeout, message: "later"})

	lost := d.Lost()
	if lost == nil {
		t.Fatal("Lost = nil after a failed command buffer")
	}
	text := lost.Error()
	t.Logf("Lost: %.120q...", text)
	if !strings.HasPrefix(text, "metal: the device is lost: metal: GPU restart[31m") || !strings.Contains(text, "\n\ttab ") {
		t.Errorf("Lost = %.120q, want the text of the first failure without its control characters", text)
	}
	if strings.Contains(text, "later") {
		t.Error("Lost names the second failure")
	}
	if len(text) > maxErrorBytes || len(text) < maxErrorBytes-4 {
		t.Errorf("Lost has %d bytes, want at most %d and a cut near it", len(text), maxErrorBytes)
	}
	if !utf8.ValidString(text) {
		t.Error("Lost is not valid UTF-8")
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			t.Fatalf("Lost holds the control character %q", r)
		}
	}

	same := func(what string, err error) {
		t.Helper()
		if err != lost {
			t.Errorf("%s on a lost device: %v, want the error of Lost", what, err)
		}
	}
	same("Lost", d.Lost())
	_, err = d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	same("NewBuffer", err)
	_, err = d.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	same("NewTexture", err)
	_, err = d.NewPipeline(drawPipelineDesc("draw_fs"))
	same("NewPipeline", err)
	same("Draw", d.Draw(f.call(3)))
	same("Buffer.Update", f.vb.Update(0, []byte{1}))
	same("Texture.Update", f.target.Update(image.Rect(0, 0, 1, 1), make([]byte, 4), 4))
	same("Texture.Clear", f.target.Clear([4]float32{}))
	p, err := f.target.Read(image.Rect(0, 0, 1, 1), 4)
	same("Texture.Read", err)
	if p != nil {
		t.Errorf("Read on a lost device returned %d bytes", len(p))
	}

	d.Close()
	if err := d.Lost(); err != nil {
		t.Errorf("Lost after Close = %v, want nil", err)
	}
}

// TestDeviceLostAtRead checks that a read whose command buffer fails returns no texel. The device is
// ready when the read starts, and the failure comes with the wait of the read, as that of a command
// buffer does.
func TestDeviceLostAtRead(t *testing.T) {
	d := newTestDevice(t)
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	requireImage(t, "target", readAll(t, target), uniform(clearTexel), 0)
	d.afterWait = func() { d.fail(packageError("test failure")) }
	p, err := target.Read(image.Rect(0, 0, 4, 4), 16)
	if err == nil || p != nil {
		t.Fatalf("Read = %d bytes, %v, want no bytes and an error", len(p), err)
	}
	if lost := d.Lost(); lost != err || !strings.Contains(err.Error(), "metal: the device is lost: metal: test failure") {
		t.Errorf("Read returned %v, Lost returns %v, want one error of the loss", err, lost)
	}
}

// TestDeviceEncoderMerge checks that consecutive draws with one target share one render pass, and what
// ends the pass.
func TestDeviceEncoderMerge(t *testing.T) {
	d := newTestDevice(t)
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	other := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	// The reads commit the commands of the fixture, so the counts start at 0.
	readAll(t, f.target)
	readAll(t, other)
	if d.cb.id != 0 || d.encoders != 0 || d.draws != 0 {
		t.Fatalf("after a read: command buffer %v, %d encoders, %d draws, want none", d.cb.id != 0, d.encoders, d.draws)
	}

	for range 10 {
		mustDraw(t, d, f.call(3))
	}
	if d.encoders != 1 || d.pass.draws != 10 || d.draws != 10 {
		t.Fatalf("10 draws: %d encoders, %d draws in the pass, %d draws, want 1, 10, 10", d.encoders, d.pass.draws, d.draws)
	}
	enc := d.pass.enc.id

	// A draw that paints nothing, and a refused draw, do not end the pass.
	mustDraw(t, d, f.call(0))
	bad := f.call(3)
	bad.VertexBuffers = bad.VertexBuffers[:1]
	if err := d.Draw(bad); err == nil {
		t.Fatal("a draw without its second vertex buffer passed")
	}
	// A clear of a texture that the pass does not draw into waits, and the pass stays open.
	clearTexture(t, other, drawClear)
	if d.pass.enc.id != enc || d.encoders != 1 {
		t.Fatalf("the pass ended: %d encoders", d.encoders)
	}

	// A draw into another target starts a second pass.
	c := f.call(3)
	c.Target = other
	mustDraw(t, d, c)
	if d.encoders != 2 || d.pass.draws != 1 || d.pass.target != other {
		t.Fatalf("draw into another target: %d encoders, %d draws in the pass, want 2 and 1", d.encoders, d.pass.draws)
	}
	// A clear of the target of the pass ends the pass, and the next draw clears with its load action.
	clearTexture(t, other, drawClear)
	if d.pass.enc.id != 0 {
		t.Fatal("a clear of the target left the pass open")
	}
	mustDraw(t, d, c)
	if d.encoders != 3 {
		t.Fatalf("draw after a clear: %d encoders, want 3", d.encoders)
	}
	// An update of a texture needs a blit encoder, which ends the pass. Two updates share the encoder.
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	for range 2 {
		if err := tex.Update(image.Rect(0, 0, 4, 4), make([]byte, 64), 16); err != nil {
			t.Fatal(err)
		}
	}
	if d.pass.enc.id != 0 || d.blit.id == 0 || d.encoders != 4 {
		t.Fatalf("two updates: pass open %v, blit open %v, %d encoders, want a blit encoder and 4", d.pass.enc.id != 0, d.blit.id != 0, d.encoders)
	}

	requireImage(t, "first target", readAll(t, f.target), triangleWant(false), 2)
	requireImage(t, "second target", readAll(t, other), triangleWant(false), 2)
}

// TestDeviceEncoderDrawLimit checks that a pass takes at most maxEncoderDraws draws and that a command
// buffer takes at most maxCommandDraws.
func TestDeviceEncoderDrawLimit(t *testing.T) {
	d := newTestDevice(t)
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	readAll(t, f.target)
	serial := d.serial
	for i := range maxCommandDraws - 1 {
		mustDraw(t, d, f.call(3))
		if want := i/maxEncoderDraws + 1; d.encoders != want {
			t.Fatalf("draw %d: %d encoders, want %d", i, d.encoders, want)
		}
		if d.pass.draws > maxEncoderDraws {
			t.Fatalf("draw %d: the pass has %d draws", i, d.pass.draws)
		}
	}
	if d.serial != serial {
		t.Fatalf("%d draws committed the command buffer", maxCommandDraws-1)
	}
	mustDraw(t, d, f.call(3))
	if d.serial != serial+1 || d.cb.id != 0 || d.draws != 0 {
		t.Fatalf("draw %d: serial %d, want %d and no open command buffer", maxCommandDraws, d.serial, serial+1)
	}
	requireImage(t, "target", readAll(t, f.target), triangleWant(false), 2)
}

// TestDeviceEncoderLimit checks that a command buffer takes at most maxCommandEncoders encoders, and
// that at most maxInflight command buffers are in flight.
func TestDeviceEncoderLimit(t *testing.T) {
	d := newTestDevice(t)
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	other := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	readAll(t, f.target)
	readAll(t, other)
	serial := d.serial
	targets := []*textureMetal{f.target, other}
	for i := range 20 * maxCommandEncoders {
		c := f.call(3)
		c.Target = targets[i%2]
		mustDraw(t, d, c)
		if d.encoders > maxCommandEncoders {
			t.Fatalf("draw %d: %d encoders", i, d.encoders)
		}
		if len(d.inflight) > maxInflight {
			t.Fatalf("draw %d: %d command buffers in flight", i, len(d.inflight))
		}
		if want := serial + uint64(i/maxCommandEncoders); d.serial != want {
			t.Fatalf("draw %d: serial %d, want %d", i, d.serial, want)
		}
	}
	requireImage(t, "first target", readAll(t, f.target), triangleWant(false), 2)
	requireImage(t, "second target", readAll(t, other), triangleWant(false), 2)
	if len(d.inflight) != 0 || d.done != d.serial-1 {
		t.Errorf("after a read: %d command buffers in flight, done %d, serial %d", len(d.inflight), d.done, d.serial)
	}
}

// TestDevicePendingBytes checks that the bytes that the GPU frees later commit the command buffer at
// maxPendingBytes: closed resources that a command uses, replaced buffers, and staging buffers.
func TestDevicePendingBytes(t *testing.T) {
	d := newTestDevice(t)
	const size = 16 << 20
	big := gpu3d.TextureDesc{Width: 2048, Height: 2048, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget}
	p := mustPipeline(t, d, drawPipelineDesc("draw_fs"))
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)

	t.Run("closed textures in use", func(t *testing.T) {
		serial := d.serial
		for i := range 4 {
			tex, err := d.NewTexture(big)
			if err != nil {
				t.Fatal(err)
			}
			// The pass of the first clear uses the texture.
			withAutoreleasePool(func() {
				if err := d.resolve(tex.(*textureMetal)); err != nil {
					t.Fatal(err)
				}
			})
			before := d.pendingBytes
			tex.Close()
			if i < 3 && d.pendingBytes != before+size {
				t.Fatalf("texture %d: %d pending bytes, want %d", i, d.pendingBytes, before+size)
			}
		}
		if d.pendingBytes != 0 || d.serial == serial {
			t.Errorf("4 closed textures: %d pending bytes, serial %d from %d, want a commit", d.pendingBytes, d.serial, serial)
		}
	})
	t.Run("closed resources without a use", func(t *testing.T) {
		readAll(t, target)
		for range 8 {
			tex, err := d.NewTexture(big)
			if err != nil {
				t.Fatal(err)
			}
			tex.Close()
			buf, err := d.NewBuffer(gpu3d.BufferDesc{Size: size, Usage: gpu3d.UsageVertex})
			if err != nil {
				t.Fatal(err)
			}
			buf.Close()
		}
		if d.pendingBytes != 0 {
			t.Errorf("%d pending bytes for resources that no command uses", d.pendingBytes)
		}
	})
	t.Run("replaced buffers", func(t *testing.T) {
		readAll(t, target)
		serial := d.serial
		vb := mustBuffer(t, d, gpu3d.BufferDesc{Size: size, Usage: gpu3d.UsageVertex})
		if err := vb.Update(0, vertexBytes(triangleVertices)); err != nil {
			t.Fatal(err)
		}
		if d.pendingBytes != 0 {
			t.Fatalf("an update of an idle buffer counts %d bytes", d.pendingBytes)
		}
		for i := range 4 {
			mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 3))
			if err := vb.Update(0, vertexBytes(triangleVertices)); err != nil {
				t.Fatal(err)
			}
			if i < 3 && d.pendingBytes < (i+1)*size {
				t.Fatalf("update %d: %d pending bytes, want at least %d", i, d.pendingBytes, (i+1)*size)
			}
		}
		if d.pendingBytes != 0 || d.serial == serial {
			t.Errorf("4 replaced buffers: %d pending bytes, serial %d from %d, want a commit", d.pendingBytes, d.serial, serial)
		}
	})
	t.Run("texture updates", func(t *testing.T) {
		readAll(t, target)
		serial := d.serial
		tex := mustTexture(t, d, big)
		data := make([]byte, size)
		for i := range 4 {
			if err := tex.Update(tex.bounds(), data, 4*2048); err != nil {
				t.Fatal(err)
			}
			if i < 3 && d.pendingBytes != (i+1)*size {
				t.Fatalf("update %d: %d pending bytes, want %d", i, d.pendingBytes, (i+1)*size)
			}
		}
		if d.pendingBytes != 0 || d.serial == serial {
			t.Errorf("4 updates: %d pending bytes, serial %d from %d, want a commit", d.pendingBytes, d.serial, serial)
		}
	})
}

// TestDevicePendingMemory closes or updates many textures or buffers without a read, and checks that the
// memory of the device and of the process stays below a limit. Without the commits at maxPendingBytes
// and the wait at maxInflight, the staging buffers and the replaced buffers of the commands in flight
// would grow with the count: each case would take 4 GiB or more.
//
// The limit is above the bound of the device, which is maxPendingBytes for each of the maxInflight
// command buffers in flight and for the open one, 256 MiB. Metal frees the memory of a released buffer
// later, on a thread of its own, so the process holds more than that for a moment. The measured peaks
// are up to 560 MiB, and they do not grow with the count.
func TestDevicePendingMemory(t *testing.T) {
	const (
		size  = 16 << 20
		limit = 1024 // MiB
	)
	big := gpu3d.TextureDesc{Width: 2048, Height: 2048, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget}
	thin := gpu3d.TextureDesc{Width: 1, Height: 8192, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget}
	depth := gpu3d.TextureDesc{Width: 2048, Height: 2048, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil}
	vertices := gpu3d.BufferDesc{Size: size, Usage: gpu3d.UsageVertex}
	update := func(desc gpu3d.TextureDesc) func(*testing.T, *DeviceMetal) func() {
		return func(t *testing.T, d *DeviceMetal) func() {
			row := desc.Width * desc.Format.Size()
			tex, data := mustTexture(t, d, desc), make([]byte, row*desc.Height)
			return func() {
				if err := tex.Update(tex.bounds(), data, row); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	// A cleared texture is in use by the pass of the clear when it closes.
	closeTexture := func(desc gpu3d.TextureDesc) func(*testing.T, *DeviceMetal) func() {
		return func(t *testing.T, d *DeviceMetal) func() {
			return func() {
				tex, err := d.NewTexture(desc)
				if err != nil {
					t.Fatal(err)
				}
				withAutoreleasePool(func() {
					if err := d.resolve(tex.(*textureMetal)); err != nil {
						t.Fatal(err)
					}
				})
				tex.Close()
			}
		}
	}
	for _, c := range []struct {
		name  string
		count int
		limit int // MiB
		start func(t *testing.T, d *DeviceMetal) func()
	}{
		{"closed textures", 256, limit, closeTexture(big)},
		{"closed thin textures", 8192, limit, closeTexture(thin)},
		{"closed depth textures", 256, limit, closeTexture(depth)},
		{"closed buffers", 256, limit, func(t *testing.T, d *DeviceMetal) func() {
			return func() { mustBufferNoCleanup(t, d, vertices).Close() }
		}},
		// A buffer that no command uses is free at its Close. Metal keeps up to 280 MiB of such buffers
		// for a moment, whatever their count is.
		{"closed small buffers", 200000, limit, func(t *testing.T, d *DeviceMetal) func() {
			return func() { mustBufferNoCleanup(t, d, gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex}).Close() }
		}},
		{"texture updates", 256, limit, update(big)},
		{"thin texture updates", 8192, limit, update(gpu3d.TextureDesc{Width: 1, Height: 8192, Format: gpu3d.FormatR8, Usage: gpu3d.UsageSampled})},
		{"buffer updates in use", 256, limit, func(t *testing.T, d *DeviceMetal) func() {
			p := mustPipeline(t, d, drawPipelineDesc("draw_fs"))
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			buf, data := mustBuffer(t, d, vertices), make([]byte, size)
			copy(data, vertexBytes(triangleVertices))
			return func() {
				if err := buf.Update(0, data); err != nil {
					t.Fatal(err)
				}
				mustDraw(t, d, baseCall(target, p, triangleBindings(buf), 3))
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newTestDevice(t)
			step := c.start(t, d)
			withAutoreleasePool(func() { _ = d.finish() })
			start, device, growth := physFootprint(t), d.dev.currentAllocatedSize(), uint64(0)
			for range c.count {
				step()
				if now := physFootprint(t); now > start {
					growth = max(growth, now-start)
				}
				if now := d.dev.currentAllocatedSize(); now > device {
					growth = max(growth, uint64(now-device))
				}
			}
			t.Logf("the memory grew by %d MiB", growth>>20)
			if growth>>20 > uint64(c.limit) {
				t.Fatalf("the memory grew by %d MiB, want at most %d MiB", growth>>20, c.limit)
			}
		})
	}
}

// mustBufferNoCleanup creates a buffer that the caller closes.
func mustBufferNoCleanup(t *testing.T, d *DeviceMetal, desc gpu3d.BufferDesc) gpu3d.Buffer {
	t.Helper()
	b, err := d.NewBuffer(desc)
	if err != nil {
		t.Fatalf("NewBuffer(%+v): %v", desc, err)
	}
	return b
}

// TestDeviceLifetime runs the work of one frame 1,000 times with new resources each time, and checks
// that Metal freed every object of them and that the memory of the device and of the process did not
// grow with them.
func TestDeviceLifetime(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatal(err)
	}
	const (
		iterations = 1000
		side       = 256
	)
	p := mustPipeline(t, d, drawPipelineDesc("sample_fs"))
	depthDesc := drawPipelineDesc("draw_fs")
	depthDesc.HasDepth = true
	depthPipe := mustPipeline(t, d, depthDesc)
	quad := newVertexBuffer(t, d, uvQuad())
	probe := newDeallocProbe(t, iterations*6+16)
	texels := make([]byte, side*side*4)
	for i := range texels {
		texels[i] = byte(i)
	}
	sampler := gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}

	frame := func(i int, watch bool) {
		target, err := d.NewTexture(gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
		if err != nil {
			t.Fatal(err)
		}
		depth, err := d.NewTexture(gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled})
		if err != nil {
			t.Fatal(err)
		}
		tex, err := d.NewTexture(gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		if err != nil {
			t.Fatal(err)
		}
		vb, err := d.NewBuffer(gpu3d.BufferDesc{Size: 20 * 6, Usage: gpu3d.UsageVertex})
		if err != nil {
			t.Fatal(err)
		}
		if watch {
			tm, dm := target.(*textureMetal), depth.(*textureMetal)
			for _, id := range []objc.ID{tm.tex.id, dm.tex.id, dm.view.id, tex.(*textureMetal).tex.id, vb.(*bufferMetal).buf.id} {
				probe.watch(id)
			}
		}
		if err := tex.Update(image.Rect(0, 0, side, side), texels, side*4); err != nil {
			t.Fatal(err)
		}
		if err := vb.Update(0, vertexBytes(uvQuad())); err != nil {
			t.Fatal(err)
		}
		call := baseCall(target, p, triangleBindings(quad), 6)
		call.Viewport = gpu3d.Viewport{W: side, H: side, MaxZ: 1}
		call.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: sampler}}
		mustDraw(t, d, call)
		// The second draw reads the buffer of the frame, which an update then replaces while the draw
		// waits for its commit.
		call = baseCall(target, depthPipe, triangleBindings(vb), 6)
		call.Viewport = gpu3d.Viewport{W: side, H: side, MaxZ: 1}
		call.DepthTarget = depth
		call.DepthStencil = gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareAlways}
		mustDraw(t, d, call)
		if err := vb.Update(0, vertexBytes(uvQuad())); err != nil {
			t.Fatal(err)
		}
		if watch {
			probe.watch(vb.(*bufferMetal).buf.id)
		}
		if i%16 == 15 {
			got := readTexture(t, target, image.Rect(0, 0, 2, 1), 8)
			// The second draw paints the texture coordinates over the texels of the first one.
			if got[2] != 0 || got[3] != 255 {
				t.Fatalf("iteration %d: the first texels are %v", i, got)
			}
		}
		vb.Close()
		tex.Close()
		depth.Close()
		target.Close()
	}

	// The first frames fill the caches of Metal, which are not a leak.
	for i := range 32 {
		frame(i, false)
	}
	withAutoreleasePool(func() { _ = d.finish() })
	runtime.GC()
	allocated, footprint := d.dev.currentAllocatedSize(), physFootprint(t)
	for i := range iterations {
		frame(i, true)
	}
	withAutoreleasePool(func() { _ = d.finish() })
	if err := d.Lost(); err != nil {
		t.Fatal(err)
	}

	// Metal frees a command buffer after its completion, on a thread of its own, so the last ones need
	// a moment.
	deadline := time.Now().Add(10 * time.Second)
	alive := probe.alive()
	for alive != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		alive = probe.alive()
	}
	if alive != 0 {
		t.Errorf("%d of %d objects are still alive", alive, probe.n)
	}
	if probe.n != iterations*6 {
		t.Errorf("the probe watched %d objects, want %d", probe.n, iterations*6)
	}
	// A leak of the textures alone would be 1000 * 256 * 256 * 16 bytes, 1000 MiB. Device memory
	// stays tight, while process footprint allows extra headroom for Go's -race shadow memory and
	// paravirtualized Metal proxy allocations.
	runtime.GC()
	const (
		deviceSlack    = 64 << 20
		footprintSlack = 256 << 20
	)
	allocatedNow, footprintNow := d.dev.currentAllocatedSize(), physFootprint(t)
	t.Logf("device memory %d -> %d bytes, process footprint %d -> %d bytes, %d objects freed",
		allocated, allocatedNow, footprint, footprintNow, probe.n-alive)
	if allocatedNow > allocated+deviceSlack {
		t.Errorf("the device memory grew from %d to %d bytes", allocated, allocatedNow)
	}
	if footprintNow > footprint+footprintSlack {
		t.Errorf("the process footprint grew from %d to %d bytes", footprint, footprintNow)
	}

	// Close frees what the device itself holds.
	own := newDeallocProbe(t, 8)
	for _, id := range []objc.ID{d.queue.id, d.zero.id, d.blank.tex.id, d.blankSampler.id, p.state.id} {
		own.watch(id)
	}
	p.Close()
	depthPipe.Close()
	quad.Close()
	d.Close()
	deadline = time.Now().Add(10 * time.Second)
	for own.alive() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := own.alive(); n != 0 {
		t.Errorf("%d of %d objects of the device are alive after Close", n, own.n)
	}
}

// TestLimitText checks the text of an error that the device passes on: valid UTF-8, no control
// character but newline and tab, and at most maxErrorBytes with whole characters.
func TestLimitText(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain", "plain"},
		{"a\x00b\x1bc\x7fd", "abcd"},
		{"line\n\ttab\r", "line\n\ttab"},
		{"bad \xff\xfe utf8", "bad \uFFFD utf8"},
		{strings.Repeat("x", maxErrorBytes+10), strings.Repeat("x", maxErrorBytes)},
		{strings.Repeat("x", maxErrorBytes-1) + "ë", strings.Repeat("x", maxErrorBytes-1)},
	} {
		if got := limitText(c.in); got != c.want {
			t.Errorf("limitText(%.20q...) = %.20q... (%d bytes), want %.20q... (%d bytes)", c.in, got, len(got), c.want, len(c.want))
		}
	}
	err := limitError(fmt.Errorf("wrapped: %w", gpu3d.ErrCompilerUnavailable))
	if !errors.Is(err, gpu3d.ErrCompilerUnavailable) {
		t.Error("limitError dropped gpu3d.ErrCompilerUnavailable")
	}
	inner := errors.New("inner")
	if err := limitError(fmt.Errorf("wrapped: %w", inner)); errors.Is(err, inner) {
		t.Error("limitError kept an error other than gpu3d.ErrCompilerUnavailable")
	}
}
