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

// Package gpu3dtest holds the conformance tests of a gpu3d.Device. Each device runs the same tests, so
// the Direct3D 11 device, the Metal device, and the Vulkan device give the same result for one descriptor.
// A test uses only the interfaces of gpu3d, and it selects its shaders by Device.ShaderLanguage.
package gpu3dtest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"math"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// side is the width and the height of the targets of the suite, in texels.
const side = 64

// RunAll runs each conformance test as a subtest of t. newDevice opens a new device and fails t when it
// cannot. The suite closes each device that it opens. A subtest that fails names a contract of gpu3d
// that the device breaks.
func RunAll(t *testing.T, newDevice func(t *testing.T) gpu3d.Device) {
	t.Helper()
	cases := []struct {
		name string
		run  func(t *testing.T, f *fixture)
	}{
		{"DepthSample", testDepthSample},
		{"NoAlphaTargetBlend", testNoAlphaTargetBlend},
		{"WriteMaskAndStencilOps", testWriteMaskAndStencilOps},
		{"ConstantTail", testConstantTail},
		{"ZeroInit", testZeroInit},
		{"TextureStrideAndXAlpha", testTextureStrideAndXAlpha},
		{"CopyTexture", testCopyTexture},
		{"ClearPreservation", testClearPreservation},
		{"SamplerRules", testSamplerRules},
		{"ShortStride", testShortStride},
		{"SlantedLines", testSlantedLines},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.run(t, open(t, newDevice)) })
	}
	t.Run("ClosedSafety", func(t *testing.T) { testClosedSafety(t, newDevice) })
}

// fixture is one open device with the shaders of its language.
type fixture struct {
	d  gpu3d.Device
	sh shaderSet
}

// open opens a device for the test and closes it at the end of the test.
func open(t *testing.T, newDevice func(t *testing.T) gpu3d.Device) *fixture {
	t.Helper()
	d := newDevice(t)
	if d == nil {
		t.Fatal("newDevice returned no device")
	}
	t.Cleanup(d.Close)
	sh, err := shadersFor(d.ShaderLanguage())
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{d: d, sh: sh}
}

// The colors of the suite as floats and as RGBA8 texels.
var (
	black = [4]float32{0, 0, 0, 1}
	green = [4]float32{0, 1, 0, 1}

	blackTexel = [4]byte{0, 0, 0, 255}
	greenTexel = [4]byte{0, 255, 0, 255}

	// baseClear is the clear color of most targets. Its RGBA8 texel is baseTexel.
	baseClear = [4]float32{0.2, 0.4, 0.6, 0.8}
	baseTexel = [4]byte{51, 102, 153, 204}
)

// texture creates a texture and closes it at the end of the test.
func (f *fixture) texture(t *testing.T, w, h int, format gpu3d.Format, usage gpu3d.Usage) gpu3d.Texture {
	t.Helper()
	tex, err := f.d.NewTexture(gpu3d.TextureDesc{Width: w, Height: h, Format: format, Usage: usage})
	if err != nil {
		t.Fatalf("NewTexture of %d x %d texels, format %d, usage %#x: %v", w, h, format, usage, err)
	}
	t.Cleanup(tex.Close)
	return tex
}

// target creates a render target of side x side texels and clears it to c.
func (f *fixture) target(t *testing.T, format gpu3d.Format, c [4]float32) gpu3d.Texture {
	t.Helper()
	tex := f.texture(t, side, side, format, gpu3d.UsageRenderTarget)
	clearColor(t, tex, c)
	return tex
}

// clearColor clears tex to c.
func clearColor(t *testing.T, tex gpu3d.Texture, c [4]float32) {
	t.Helper()
	if err := tex.Clear(c); err != nil {
		t.Fatalf("Clear(%v): %v", c, err)
	}
}

// buffer creates a buffer of the usage that holds data, and closes it at the end of the test.
func (f *fixture) buffer(t *testing.T, data []byte, usage gpu3d.Usage) gpu3d.Buffer {
	t.Helper()
	b, err := f.d.NewBuffer(gpu3d.BufferDesc{Size: len(data), Usage: usage})
	if err != nil {
		t.Fatalf("NewBuffer of %d bytes, usage %#x: %v", len(data), usage, err)
	}
	t.Cleanup(b.Close)
	if err := b.Update(0, data); err != nil {
		t.Fatalf("Buffer.Update: %v", err)
	}
	return b
}

// desc returns the descriptor of a pipeline with the shaders vs and fs that draws into a target of the
// format. It writes each channel and blends nothing. The positions are slot 0 of buffer 0, and the
// colors are slot 1 of buffer 1.
func (f *fixture) desc(vs, fs string, target gpu3d.Format) gpu3d.PipelineDesc {
	return gpu3d.PipelineDesc{
		VertexSource:   vs,
		FragmentSource: fs,
		VertexEntry:    vertexEntry,
		FragmentEntry:  fragmentEntry,
		Attributes: []gpu3d.Attribute{
			{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
			{Slot: 1, Buffer: 1, Offset: 0, Format: gpu3d.FormatRGB32F},
		},
		Blend:        gpu3d.Blend{WriteMask: 15},
		TargetFormat: target,
	}
}

// pipeline creates a pipeline and closes it at the end of the test.
func (f *fixture) pipeline(t *testing.T, desc gpu3d.PipelineDesc) gpu3d.Pipeline {
	t.Helper()
	p, err := f.d.NewPipeline(desc)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// vertex is one vertex of the suite: a 2D position, then an RGB color. It has 20 bytes.
type vertex [5]float32

// vertexStride is the size of one vertex, in bytes.
const vertexStride = 20

// vertexBytes packs vs as records of 20 bytes, little-endian.
func vertexBytes(vs []vertex) []byte {
	out := make([]byte, 0, vertexStride*len(vs))
	for _, v := range vs {
		out = append(out, floatBytes(v[:]...)...)
	}
	return out
}

// floatBytes packs v as little-endian floats of 32 bits.
func floatBytes(v ...float32) []byte {
	out := make([]byte, 0, 4*len(v))
	for _, f := range v {
		out = binary.LittleEndian.AppendUint32(out, math.Float32bits(f))
	}
	return out
}

// quadCorners returns the corners of the rectangle from (x0, y0) to (x1, y1) in clip space, in the order
// lower left, lower right, upper left, upper right. Each corner has the color rgb.
func quadCorners(x0, y0, x1, y1 float32, rgb [3]float32) []vertex {
	corner := func(x, y float32) vertex { return vertex{x, y, rgb[0], rgb[1], rgb[2]} }
	return []vertex{corner(x0, y0), corner(x1, y0), corner(x0, y1), corner(x1, y1)}
}

// quadIndexes are the indexes of the two counterclockwise triangles of quadCorners.
var quadIndexes = []uint16{0, 1, 2, 2, 1, 3}

// quadList returns the six vertices of the two triangles of quadCorners.
func quadList(x0, y0, x1, y1 float32, rgb [3]float32) []vertex {
	corners := quadCorners(x0, y0, x1, y1, rgb)
	out := make([]vertex, len(quadIndexes))
	for i, k := range quadIndexes {
		out[i] = corners[k]
	}
	return out
}

// fullQuad creates a vertex buffer with the six vertices of a quad that covers the target.
func (f *fixture) fullQuad(t *testing.T, rgb [3]float32) gpu3d.Buffer {
	t.Helper()
	return f.buffer(t, vertexBytes(quadList(-1, -1, 1, 1, rgb)), gpu3d.UsageVertex)
}

// bindings binds vb to both vertex buffer slots. The positions start at byte 0 and the colors at byte 8
// of each vertex.
func bindings(vb gpu3d.Buffer) []gpu3d.VertexBuffer {
	return []gpu3d.VertexBuffer{
		{Buffer: vb, Stride: vertexStride, Offset: 0},
		{Buffer: vb, Stride: vertexStride, Offset: 8},
	}
}

// call returns a draw of count vertices of vb into the whole target.
func call(target gpu3d.Texture, p gpu3d.Pipeline, vb gpu3d.Buffer, count int) gpu3d.DrawCall {
	return gpu3d.DrawCall{
		Target:        target,
		Pipeline:      p,
		VertexBuffers: bindings(vb),
		Viewport:      gpu3d.Viewport{W: side, H: side, MaxZ: 1},
		Scissor:       image.Rect(0, 0, side, side),
		Count:         count,
	}
}

// draw runs c and fails the test on an error.
func (f *fixture) draw(t *testing.T, c gpu3d.DrawCall) {
	t.Helper()
	if err := f.d.Draw(c); err != nil {
		t.Fatalf("Draw: %v", err)
	}
}

// read returns the texels of the rectangle r of tex with rows of stride bytes.
func read(t *testing.T, tex gpu3d.Texture, r image.Rectangle, stride int) []byte {
	t.Helper()
	p, err := tex.Read(r, stride)
	if err != nil {
		t.Fatalf("Read(%v, %d): %v", r, stride, err)
	}
	return p
}

// readAll returns each texel of a texture of side x side texels of 4 bytes, without padding.
func readAll(t *testing.T, tex gpu3d.Texture) []byte {
	t.Helper()
	return read(t, tex, image.Rect(0, 0, side, side), 4*side)
}

// requireImage fails the test when a channel of a texel of got differs from want(x, y) by more than the
// tolerance. got holds side x side texels of 4 bytes.
func requireImage(t *testing.T, what string, got []byte, want func(x, y int) [4]byte, tolerance int) {
	t.Helper()
	if len(got) != 4*side*side {
		t.Fatalf("%s: %d bytes, want %d", what, len(got), 4*side*side)
	}
	for y := range side {
		for x := range side {
			i := 4 * (y*side + x)
			g, w := [4]byte(got[i:i+4]), want(x, y)
			for c := range g {
				if d := int(g[c]) - int(w[c]); d < -tolerance || d > tolerance {
					t.Fatalf("%s: texel (%d, %d) = %v, want %v with the tolerance %d", what, x, y, g, w, tolerance)
				}
			}
		}
	}
}

// requireBytes fails the test unless got equals want. It reports the first byte that differs.
func requireBytes(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d bytes, want %d", what, len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: byte %d is %#02x, want %#02x", what, i, got[i], want[i])
		}
	}
}

// uniform returns a function that gives c for each texel.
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

// requireError fails the test unless err is an error.
func requireError(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: no error", what)
	}
}

// nearest returns a sampler with nearest filters, the wrap w for each coordinate, and the range of levels
// that a guest sends without a mipmap.
func nearest(w gpu3d.Wrap) gpu3d.SamplerDesc {
	return gpu3d.SamplerDesc{WrapS: w, WrapT: w, WrapR: w, MaxLOD: 1000}
}

// testDepthSample clears a depth texture to 0.25 and samples it. The sample is (0.25, 0, 0, 1), as the
// contract of gpu3d.FormatD24S8 tells. A device that gives the depth in each color channel, as Metal does
// for a depth format without a view, fails here.
func testDepthSample(t *testing.T, f *fixture) {
	depth := f.texture(t, side, side, gpu3d.FormatD24S8, gpu3d.UsageDepthStencil|gpu3d.UsageSampled)
	if err := depth.ClearDepthStencil(gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.25, S: 0xff}); err != nil {
		t.Fatalf("ClearDepthStencil: %v", err)
	}
	target := f.target(t, gpu3d.FormatRGBA8, baseClear)
	c := call(target, f.pipeline(t, f.desc(f.sh.plainVS, f.sh.sampleFS, gpu3d.FormatRGBA8)), f.fullQuad(t, [3]float32{}), 6)
	c.FSTextures = []gpu3d.TextureBinding{{Texture: depth, Sampler: nearest(gpu3d.WrapClampToEdge)}}
	f.draw(t, c)
	got := readAll(t, target)
	for i := 0; i < len(got); i += 4 {
		// 0.25 is the byte 63.75. The other channels have no rounding.
		if p := got[i : i+4]; p[0] < 63 || p[0] > 65 || p[1] != 0 || p[2] != 0 || p[3] != 255 {
			t.Fatalf("sampled depth: texel (%d, %d) = %v, want (64, 0, 0, 255), the depth in red only",
				i/4%side, i/4/side, p)
		}
	}
}

// blendSource is the source color of the blend tests, and blendSourceTexel is its RGBA8 texel.
var (
	blendSource      = [4]float32{0.4, 0.2, 0.8, 1}
	blendSourceTexel = [4]byte{102, 51, 204, 255}
)

// stored returns the bytes that Read gives for the RGBA color c in a texel of format f. FormatBGRA8 and
// FormatBGRX8 hold the bytes in B, G, R order, the X formats read the alpha 255, and FormatR8 has only
// the red byte. The result holds f.Size() bytes.
func stored(f gpu3d.Format, c [4]byte) []byte {
	switch f {
	case gpu3d.FormatR8:
		return []byte{c[0]}
	case gpu3d.FormatRGBX8:
		return []byte{c[0], c[1], c[2], 255}
	case gpu3d.FormatBGRA8:
		return []byte{c[2], c[1], c[0], c[3]}
	case gpu3d.FormatBGRX8:
		return []byte{c[2], c[1], c[0], 255}
	}
	return c[:]
}

// requireUniform fails the test unless each texel of a target of side x side texels of format f holds
// the bytes of the RGBA color c, with a tolerance of 1.
func requireUniform(t *testing.T, what string, tex gpu3d.Texture, f gpu3d.Format, c [4]byte) {
	t.Helper()
	n := f.Size()
	got := read(t, tex, image.Rect(0, 0, side, side), n*side)
	want := stored(f, c)
	for i := 0; i < len(got); i += n {
		for k := range n {
			if d := int(got[i+k]) - int(want[k]); d < -1 || d > 1 {
				t.Fatalf("%s: texel (%d, %d) = %v, want %v with the tolerance 1",
					what, i/n%side, i/n/side, got[i:i+n], want)
			}
		}
	}
}

// testNoAlphaTargetBlend blends with the destination alpha into targets with and without alpha. A target of
// FormatRGBX8, FormatBGRX8, or FormatR8 stores no alpha, so its destination alpha reads as 1: DST_ALPHA
// is 1, INV_DST_ALPHA is 0, and the color factor SRC_ALPHA_SATURATE is 0. Each target is clear to the
// alpha 0 before the draw, so a device that reads the stored byte gives the other result. A FormatRGBA8
// target with the alpha 0 gives that other result on purpose.
func testNoAlphaTargetBlend(t *testing.T, f *fixture) {
	vb := f.fullQuad(t, [3]float32{})
	zero := [4]byte{0, 0, 0, 255}
	factors := []struct {
		name    string
		factor  uint8
		noAlpha [4]byte // result on a target without alpha
		alpha0  [4]byte // result on a target with the stored alpha 0
	}{
		{"DST_ALPHA", gpu3d.BlendDstAlpha, blendSourceTexel, zero},
		{"INV_DST_ALPHA", gpu3d.BlendInvDstAlpha, zero, blendSourceTexel},
		{"SRC_ALPHA_SATURATE", gpu3d.BlendSrcAlphaSaturate, zero, blendSourceTexel},
	}
	formats := []struct {
		name   string
		format gpu3d.Format
		alpha  bool
	}{
		{"RGBX8", gpu3d.FormatRGBX8, false},
		{"BGRX8", gpu3d.FormatBGRX8, false},
		{"R8", gpu3d.FormatR8, false},
		{"RGBA8", gpu3d.FormatRGBA8, true},
		{"BGRA8", gpu3d.FormatBGRA8, true},
	}
	for _, c := range factors {
		for _, tf := range formats {
			t.Run(c.name+"/"+tf.name, func(t *testing.T) {
				// The factor scales the source color, and the destination color is dropped. The alpha is the
				// source alpha 1.
				desc := f.desc(f.sh.plainVS, f.sh.constantFS, tf.format)
				desc.Blend = gpu3d.Blend{
					Enable: true,
					SrcRGB: c.factor, DstRGB: gpu3d.BlendZero,
					SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero,
					WriteMask: 15,
				}
				target := f.target(t, tf.format, [4]float32{0.2, 0.4, 0.6, 0})
				dc := call(target, f.pipeline(t, desc), vb, 6)
				dc.FSConstants = floatBytes(blendSource[:]...)
				f.draw(t, dc)
				want := c.noAlpha
				if tf.alpha {
					want = c.alpha0
				}
				requireUniform(t, "blended target", target, tf.format, want)
			})
		}
	}
}

// depthFixture holds a color target, a depth target of the same size, and a pipeline that draws a quad
// over the target at the depth of a vertex constant in the color of a fragment constant. The quad is
// counterclockwise and the pipeline has FrontCCW, so the quad is a front face.
type depthFixture struct {
	f      *fixture
	target gpu3d.Texture
	depth  gpu3d.Texture
	pipe   gpu3d.Pipeline
	quad   gpu3d.Buffer
}

// newDepthFixture creates the fixture. The color target is clear to black. The depth target has the
// usage, and it is not clear: it holds what NewTexture gives.
func newDepthFixture(t *testing.T, f *fixture, usage gpu3d.Usage) *depthFixture {
	t.Helper()
	desc := f.desc(f.sh.depthVS, f.sh.constantFS, gpu3d.FormatRGBA8)
	desc.FrontCCW = true
	desc.HasDepth = true
	return &depthFixture{
		f:      f,
		target: f.target(t, gpu3d.FormatRGBA8, black),
		depth:  f.texture(t, side, side, gpu3d.FormatD24S8, usage),
		pipe:   f.pipeline(t, desc),
		quad:   f.fullQuad(t, [3]float32{}),
	}
}

// draw draws the quad at the depth z in the color c with the state s.
func (df *depthFixture) draw(t *testing.T, z float32, c [4]float32, s gpu3d.DepthStencil) {
	t.Helper()
	dc := call(df.target, df.pipe, df.quad, 6)
	dc.VSConstants = floatBytes(z, 0, 0, 0)
	dc.FSConstants = floatBytes(c[:]...)
	dc.DepthTarget = df.depth
	dc.DepthStencil = s
	df.f.draw(t, dc)
}

// clear clears the parts of the depth target that c selects.
func (df *depthFixture) clear(t *testing.T, c gpu3d.DepthStencilClear) {
	t.Helper()
	if err := df.depth.ClearDepthStencil(c); err != nil {
		t.Fatalf("ClearDepthStencil(%+v): %v", c, err)
	}
}

// stencilTest returns the state of a stencil test with the same face on both sides and the masks 0xff.
func stencilTest(face gpu3d.StencilFace, ref uint8) gpu3d.DepthStencil {
	return gpu3d.DepthStencil{StencilTest: true, Front: face, Back: face, ReadMask: 0xff, WriteMask: 0xff, StencilRef: ref}
}

// equalTo returns the stencil test that passes where the stored value is v. It changes no value.
func equalTo(v uint8) gpu3d.DepthStencil {
	return stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareEqual}, v)
}

// requireStencil fails the test unless the stencil of each texel is want. It draws green where the
// stencil equals want, and then where it equals another value. The draws change no depth and no stencil.
func (df *depthFixture) requireStencil(t *testing.T, what string, want uint8) {
	t.Helper()
	clearColor(t, df.target, black)
	df.draw(t, 0, green, equalTo(want))
	requireImage(t, fmt.Sprintf("%s: stencil equal to %#02x", what, want), readAll(t, df.target), uniform(greenTexel), 0)
	clearColor(t, df.target, black)
	df.draw(t, 0, green, equalTo(want^0x80))
	requireImage(t, fmt.Sprintf("%s: stencil equal to %#02x", what, want^0x80), readAll(t, df.target), uniform(blackTexel), 0)
}

// requireDepth fails the test unless the depth of each texel is z, within 0.02. A draw with LESS passes
// just below z and fails just above it. The draws change no depth and no stencil.
func (df *depthFixture) requireDepth(t *testing.T, what string, z float32) {
	t.Helper()
	less := gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareLess}
	clearColor(t, df.target, black)
	df.draw(t, z-0.02, green, less)
	requireImage(t, fmt.Sprintf("%s: a draw below the depth %g", what, z), readAll(t, df.target), uniform(greenTexel), 0)
	clearColor(t, df.target, black)
	df.draw(t, z+0.02, green, less)
	requireImage(t, fmt.Sprintf("%s: a draw above the depth %g", what, z), readAll(t, df.target), uniform(blackTexel), 0)
}

// maskSource is the source color of the write mask tests, and maskSourceTexel is its RGBA8 texel.
var (
	maskSource      = [4]float32{0.8, 0.6, 0.4, 0.2}
	maskSourceTexel = [4]byte{204, 153, 102, 51}
)

// stencilOps lists each stencil operation with its result for the stored values 0x00 and 0xff and the
// reference 0x5a.
var stencilOps = []struct {
	name     string
	op       uint8
	from0    uint8
	from0xff uint8
}{
	{"KEEP", gpu3d.StencilKeep, 0x00, 0xff},
	{"ZERO", gpu3d.StencilZero, 0x00, 0x00},
	{"REPLACE", gpu3d.StencilReplace, 0x5a, 0x5a},
	{"INCR", gpu3d.StencilIncr, 0x01, 0xff},
	{"DECR", gpu3d.StencilDecr, 0x00, 0xfe},
	{"INCR_WRAP", gpu3d.StencilIncrWrap, 0x01, 0x00},
	{"DECR_WRAP", gpu3d.StencilDecrWrap, 0xff, 0xfe},
	{"INVERT", gpu3d.StencilInvert, 0xff, 0x00},
}

// testWriteMaskAndStencilOps tests the two states whose numbers differ between gpu3d and a device. Bit 0
// of Blend.WriteMask is red and bit 3 is alpha, and the mask applies with the blend off too. Each stencil
// operation has its virgl number, so StencilInvert is 7.
func testWriteMaskAndStencilOps(t *testing.T, f *fixture) {
	vb := f.fullQuad(t, [3]float32{})
	masked := func(mask uint8) [4]byte {
		want := baseTexel
		for c := range want {
			if mask&(1<<c) != 0 {
				want[c] = maskSourceTexel[c]
			}
		}
		return want
	}
	replace := gpu3d.Blend{
		Enable: true,
		SrcRGB: gpu3d.BlendOne, DstRGB: gpu3d.BlendZero,
		SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero,
	}
	for _, format := range []gpu3d.Format{gpu3d.FormatRGBA8, gpu3d.FormatBGRA8} {
		for _, mask := range []uint8{1, 2, 4, 8, 0, 15, 1 | 8, 2 | 4} {
			for _, blend := range []gpu3d.Blend{{}, replace} {
				t.Run(fmt.Sprintf("format %d/mask %#x/blend %v", format, mask, blend.Enable), func(t *testing.T) {
					desc := f.desc(f.sh.plainVS, f.sh.constantFS, format)
					desc.Blend = blend
					desc.Blend.WriteMask = mask
					target := f.target(t, format, baseClear)
					dc := call(target, f.pipeline(t, desc), vb, 6)
					dc.FSConstants = floatBytes(maskSource[:]...)
					f.draw(t, dc)
					requireUniform(t, "masked target", target, format, masked(mask))
				})
			}
		}
	}

	t.Run("stencil operations", func(t *testing.T) {
		df := newDepthFixture(t, f, gpu3d.UsageDepthStencil)
		positions := []struct {
			name  string
			state func(op uint8) gpu3d.DepthStencil
		}{
			{"fail", func(op uint8) gpu3d.DepthStencil {
				return stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareNever, FailOp: op}, 0x5a)
			}},
			{"depth fail", func(op uint8) gpu3d.DepthStencil {
				s := stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareAlways, DepthFailOp: op}, 0x5a)
				s.DepthTest, s.DepthFunc = true, gpu3d.CompareNever
				return s
			}},
			{"pass", func(op uint8) gpu3d.DepthStencil {
				return stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: op}, 0x5a)
			}},
		}
		for _, p := range positions {
			for _, c := range stencilOps {
				for _, from := range []uint8{0x00, 0xff} {
					want := c.from0
					if from == 0xff {
						want = c.from0xff
					}
					df.clear(t, gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.5, S: from})
					df.draw(t, 0.5, black, p.state(c.op))
					df.requireStencil(t, fmt.Sprintf("%s %s from %#02x", p.name, c.name, from), want)
				}
			}
		}
	})

	t.Run("stencil masks", func(t *testing.T) {
		df := newDepthFixture(t, f, gpu3d.UsageDepthStencil)
		df.clear(t, gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 1, S: 0xf0})
		s := stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace}, 0x5a)
		s.WriteMask = 0x0f
		df.draw(t, 0, black, s)
		df.requireStencil(t, "REPLACE with the write mask 0x0f", 0xfa)
		for _, c := range []struct {
			ref, mask uint8
			pass      bool
		}{
			{0xfa, 0xff, true},
			{0xf0, 0xff, false},
			{0xff, 0xf0, true},
			{0x0a, 0x0f, true},
			{0x0b, 0x0f, false},
			{0x00, 0x00, true},
		} {
			s := equalTo(c.ref)
			s.ReadMask = c.mask
			clearColor(t, df.target, black)
			df.draw(t, 0, green, s)
			want := blackTexel
			if c.pass {
				want = greenTexel
			}
			requireImage(t, fmt.Sprintf("reference %#02x with the read mask %#02x", c.ref, c.mask),
				readAll(t, df.target), uniform(want), 0)
		}
	})
}

// onesBytes returns n bytes that hold the float 1 in each word.
func onesBytes(n int) []byte {
	return bytes.Repeat(floatBytes(1), n/4)
}

// testConstantTail draws three times with one pipeline whose fragment shader reads 4096 vectors of
// constants. The draws give 65536 bytes, then 16 bytes, then no constants. A constant that a draw does not
// give reads as 0, also where an earlier draw gave a value.
func testConstantTail(t *testing.T, f *fixture) {
	p := f.pipeline(t, f.desc(f.sh.plainVS, f.sh.tableFS, gpu3d.FormatRGBA8))
	vb := f.fullQuad(t, [3]float32{})
	target := f.target(t, gpu3d.FormatRGBA8, baseClear)
	draw := func(constants []byte) {
		t.Helper()
		c := call(target, p, vb, 6)
		c.FSConstants = constants
		f.draw(t, c)
	}
	white := [4]byte{255, 255, 255, 255}

	// The first draw sets all 4096 vectors, so the last vector, of the pixel (63, 63), reaches the shader.
	draw(onesBytes(65536))
	requireImage(t, "65536 bytes of ones", readAll(t, target), uniform(white), 0)

	// The second draw sets only the first vector, of the pixel (0, 0). Each other vector reads 0.
	draw(onesBytes(16))
	requireImage(t, "16 bytes of ones", readAll(t, target), inRect(image.Rect(0, 0, 1, 1), white, [4]byte{}), 0)

	// A draw without constants reads 0 from each vector.
	draw(nil)
	requireImage(t, "no constants", readAll(t, target), uniform([4]byte{}), 0)
}

// testZeroInit verifies that a new resource holds zeros: a buffer, a color texture of each usage, and a
// depth and stencil texture. A device can give a new resource the memory of a closed one, so the test
// fills and closes resources of the same size first.
func testZeroInit(t *testing.T, f *fixture) {
	t.Run("vertex buffer", func(t *testing.T) {
		// The positions come from one buffer and the colors from a new buffer without an update.
		f.dirtyBuffers(t, 6*12, gpu3d.UsageVertex)
		positions := f.buffer(t, vertexBytes(quadList(-1, -1, 1, 1, [3]float32{1, 1, 1})), gpu3d.UsageVertex)
		colors, err := f.d.NewBuffer(gpu3d.BufferDesc{Size: 6 * 12, Usage: gpu3d.UsageVertex})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(colors.Close)
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		c := call(target, f.pipeline(t, f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8)), positions, 6)
		c.VertexBuffers[1] = gpu3d.VertexBuffer{Buffer: colors, Stride: 12}
		f.draw(t, c)
		requireImage(t, "colors of a new buffer", readAll(t, target), uniform(blackTexel), 0)
	})

	t.Run("index buffer", func(t *testing.T) {
		// The update leaves the first index as NewBuffer gave it. The quad is whole only when that index is 0.
		f.dirtyBuffers(t, 2*len(quadIndexes), gpu3d.UsageIndex)
		corners := f.buffer(t, vertexBytes(quadCorners(-1, -1, 1, 1, [3]float32{0, 1, 0})), gpu3d.UsageVertex)
		indexes, err := f.d.NewBuffer(gpu3d.BufferDesc{Size: 2 * len(quadIndexes), Usage: gpu3d.UsageIndex})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(indexes.Close)
		var tail []byte
		for _, i := range quadIndexes[1:] {
			tail = binary.LittleEndian.AppendUint16(tail, i)
		}
		if err := indexes.Update(2, tail); err != nil {
			t.Fatalf("Buffer.Update at byte 2: %v", err)
		}
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		c := call(target, f.pipeline(t, f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8)), corners, len(quadIndexes))
		c.IndexBuffer, c.IndexSize = indexes, 2
		f.draw(t, c)
		requireImage(t, "quad with the first index of a new buffer", readAll(t, target), uniform(greenTexel), 0)
	})

	colors := []struct {
		name   string
		format gpu3d.Format
	}{
		{"RGBA8", gpu3d.FormatRGBA8},
		{"BGRA8", gpu3d.FormatBGRA8},
		{"RGBX8", gpu3d.FormatRGBX8},
		{"BGRX8", gpu3d.FormatBGRX8},
		{"R8", gpu3d.FormatR8},
		{"RGBA16F", gpu3d.FormatRGBA16F},
	}
	usages := []struct {
		name  string
		usage gpu3d.Usage
	}{
		{"sampled", gpu3d.UsageSampled},
		{"target", gpu3d.UsageRenderTarget},
		{"sampled target", gpu3d.UsageSampled | gpu3d.UsageRenderTarget},
	}
	for _, c := range colors {
		for _, u := range usages {
			t.Run("texture/"+c.name+"/"+u.name, func(t *testing.T) {
				n := c.format.Size()
				full := image.Rect(0, 0, side, side)
				// Each cycle fills a texture and closes it, so the device can use its memory again.
				ones := bytes.Repeat([]byte{0xff}, n*side*side)
				for i := range 4 {
					dirty, err := f.d.NewTexture(gpu3d.TextureDesc{Width: side, Height: side, Format: c.format, Usage: u.usage})
					if err != nil {
						t.Fatalf("cycle %d: %v", i, err)
					}
					if err := dirty.Update(full, ones, n*side); err != nil {
						t.Fatalf("cycle %d: Update: %v", i, err)
					}
					dirty.Close()
				}
				want := make([]byte, n*side*side)
				if c.format == gpu3d.FormatRGBX8 || c.format == gpu3d.FormatBGRX8 {
					// Read gives 255 for the unused byte of each texel.
					for i := 3; i < len(want); i += 4 {
						want[i] = 255
					}
				}
				tex := f.texture(t, side, side, c.format, u.usage)
				requireBytes(t, "new texture", read(t, tex, full, n*side), want)
			})
		}
	}

	t.Run("sampled texture in a draw", func(t *testing.T) {
		tex := f.texture(t, 4, 4, gpu3d.FormatRGBA8, gpu3d.UsageSampled)
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		c := call(target, f.pipeline(t, f.desc(f.sh.plainVS, f.sh.sampleFS, gpu3d.FormatRGBA8)), f.fullQuad(t, [3]float32{}), 6)
		c.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: nearest(gpu3d.WrapClampToEdge)}}
		f.draw(t, c)
		requireImage(t, "sample of a new texture", readAll(t, target), uniform([4]byte{}), 0)
	})

	t.Run("depth and stencil", func(t *testing.T) {
		// Each cycle clears a depth texture to the depth 1 and the stencil 0xff and closes it.
		for i := range 4 {
			dirty, err := f.d.NewTexture(gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatD24S8,
				Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled})
			if err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
			if err := dirty.ClearDepthStencil(gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 1, S: 0xff}); err != nil {
				t.Fatalf("cycle %d: ClearDepthStencil: %v", i, err)
			}
			dirty.Close()
		}
		df := newDepthFixture(t, f, gpu3d.UsageDepthStencil|gpu3d.UsageSampled)

		// The depth 0 equals the depth of a new texture, and no depth is less than it.
		df.draw(t, 0, green, gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareEqual})
		requireImage(t, "a draw at the depth 0 with EQUAL", readAll(t, df.target), uniform(greenTexel), 0)
		clearColor(t, df.target, black)
		df.draw(t, 0.01, green, gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareLEqual})
		requireImage(t, "a draw at the depth 0.01 with LEQUAL", readAll(t, df.target), uniform(blackTexel), 0)
		df.requireStencil(t, "new texture", 0)

		// A sample of the new depth is (0, 0, 0, 1).
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		c := call(target, f.pipeline(t, f.desc(f.sh.plainVS, f.sh.sampleFS, gpu3d.FormatRGBA8)), df.quad, 6)
		c.FSTextures = []gpu3d.TextureBinding{{Texture: df.depth, Sampler: nearest(gpu3d.WrapClampToEdge)}}
		f.draw(t, c)
		requireImage(t, "sample of a new depth texture", readAll(t, target), uniform(blackTexel), 0)
	})
}

// dirtyBuffers creates four buffers of n bytes of 0xff with the usage and closes them, so the device can
// give their memory to the next buffer of that size.
func (f *fixture) dirtyBuffers(t *testing.T, n int, usage gpu3d.Usage) {
	t.Helper()
	ones := bytes.Repeat([]byte{0xff}, n)
	for i := range 4 {
		b, err := f.d.NewBuffer(gpu3d.BufferDesc{Size: n, Usage: usage})
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		if err := b.Update(0, ones); err != nil {
			t.Fatalf("cycle %d: Update: %v", i, err)
		}
		b.Close()
	}
}

// testTextureStrideAndXAlpha updates and reads a texture with rows that are not a multiple of the texel
// size apart. Update reads only the texels of each row, and Read fills the bytes between two rows with 0.
// A read of FormatRGBX8 or FormatBGRX8 gives the alpha 255 for each texel, whatever byte the texture
// stores.
func testTextureStrideAndXAlpha(t *testing.T, f *fixture) {
	const width, height = 8, 5
	full := image.Rect(0, 0, width, height)
	for _, u := range []struct {
		name  string
		usage gpu3d.Usage
	}{{"sampled", gpu3d.UsageSampled}, {"target", gpu3d.UsageRenderTarget}} {
		t.Run("stride/"+u.name, func(t *testing.T) {
			tex := f.texture(t, width, height, gpu3d.FormatRGBA8, u.usage)
			model := make([]byte, 4*width*height)

			// The source rows of 3 texels are 13 bytes apart. The byte after each row is 0xee, and the last
			// row has no such byte: the source ends with its last texel.
			const srcStride = 13
			r := image.Rect(2, 1, 5, 4)
			src := bytes.Repeat([]byte{0xee}, srcStride*(r.Dy()-1)+4*r.Dx())
			for y := range r.Dy() {
				for x := range r.Dx() {
					texel := []byte{byte(10*y + x + 1), byte(40 + 10*y + x), byte(80 + 10*y + x), byte(120 + 10*y + x)}
					copy(src[y*srcStride+4*x:], texel)
					copy(model[4*((r.Min.Y+y)*width+r.Min.X+x):], texel)
				}
			}
			if err := tex.Update(r, src, srcStride); err != nil {
				t.Fatalf("Update with the stride %d: %v", srcStride, err)
			}

			// Rows of 37 bytes hold 32 bytes of texels and 5 bytes of padding, which Read sets to 0.
			const readStride = 4*width + 5
			want := make([]byte, readStride*height)
			for y := range height {
				copy(want[y*readStride:], model[4*y*width:4*(y+1)*width])
			}
			requireBytes(t, "whole texture with the stride 37", read(t, tex, full, readStride), want)

			// A read of the rectangle with its own row length has no padding.
			var dense []byte
			for y := r.Min.Y; y < r.Max.Y; y++ {
				dense = append(dense, model[4*(y*width+r.Min.X):4*(y*width+r.Max.X)]...)
			}
			requireBytes(t, "updated rectangle without padding", read(t, tex, r, 4*r.Dx()), dense)

			// One texel at the far corner, with a stride of 1 KiB.
			corner := image.Rect(width-1, height-1, width, height)
			wantCorner := make([]byte, 1024)
			copy(wantCorner, model[len(model)-4:])
			requireBytes(t, "far corner with the stride 1024", read(t, tex, corner, 1024), wantCorner)
		})
	}

	t.Run("R8 stride", func(t *testing.T) {
		tex := f.texture(t, width, height, gpu3d.FormatR8, gpu3d.UsageSampled)
		const srcStride = 11 // 8 texels of one byte and 3 bytes that Update does not read
		src := bytes.Repeat([]byte{0xee}, srcStride*(height-1)+width)
		want := make([]byte, 9*height)
		for y := range height {
			for x := range width {
				src[y*srcStride+x] = byte(1 + y*width + x)
				want[9*y+x] = byte(1 + y*width + x)
			}
		}
		if err := tex.Update(full, src, srcStride); err != nil {
			t.Fatalf("Update with the stride %d: %v", srcStride, err)
		}
		requireBytes(t, "whole texture with the stride 9", read(t, tex, full, 9), want)
	})

	for _, c := range []struct {
		name   string
		format gpu3d.Format
	}{{"RGBX8", gpu3d.FormatRGBX8}, {"BGRX8", gpu3d.FormatBGRX8}} {
		t.Run("X alpha/"+c.name, func(t *testing.T) {
			// The update stores the unused byte 0x40 in each texel. Read gives 255 in its place, and the
			// padding of each row is 0.
			tex := f.texture(t, 4, 4, c.format, gpu3d.UsageSampled|gpu3d.UsageRenderTarget)
			src := make([]byte, 0, 64)
			for i := range 16 {
				src = append(src, byte(10+i), byte(60+i), byte(110+i), 0x40)
			}
			if err := tex.Update(image.Rect(0, 0, 4, 4), src, 16); err != nil {
				t.Fatalf("Update: %v", err)
			}
			const stride = 21
			want := make([]byte, stride*4)
			for i := range 16 {
				copy(want[i/4*stride+4*(i%4):], []byte{src[4*i], src[4*i+1], src[4*i+2], 255})
			}
			requireBytes(t, "read after an update", read(t, tex, image.Rect(0, 0, 4, 4), stride), want)

			// A clear with the alpha 0 reads as the alpha 255 too.
			clearColor(t, tex, [4]float32{0.2, 0.4, 0.6, 0})
			got := read(t, tex, image.Rect(1, 1, 3, 4), stride)
			if len(got) != stride*3 {
				t.Fatalf("read after a clear: %d bytes, want %d", len(got), stride*3)
			}
			texel := stored(c.format, [4]byte{51, 102, 153, 0})
			for y := range 3 {
				row := got[y*stride : (y+1)*stride]
				for x := range 2 {
					for k, w := range texel {
						tolerance := 1
						if k == 3 {
							tolerance = 0
						}
						if d := int(row[4*x+k]) - int(w); d < -tolerance || d > tolerance {
							t.Fatalf("read after a clear: texel (%d, %d) = %v, want %v", x, y, row[4*x:4*x+4], texel)
						}
					}
				}
				requireBytes(t, fmt.Sprintf("padding of row %d after a clear", y), row[8:], make([]byte, stride-8))
			}
		})
	}
}

// copyFill is the RGBA color of each destination texel before a copy.
var copyFill = [4]byte{30, 60, 90, 120}

// copySource is the RGBA color of the source texel (x, y). The four channels differ for each texel, so a
// copy from a wrong row, a wrong column, or a wrong channel gives a wrong byte.
func copySource(x, y int) [4]byte {
	return [4]byte{byte(4 * x), byte(4 * y), byte(7*x + 3*y), byte(255 - 2*x - y)}
}

// bgra reports whether the bytes of f are in B, G, R order.
func bgra(f gpu3d.Format) bool {
	return f == gpu3d.FormatBGRA8 || f == gpu3d.FormatBGRX8
}

// copyTexture creates a texture of side x side texels of format f that a copy can read and write. Each
// texel holds color(x, y) in the byte order of f, with its alpha in the fourth byte.
func (f *fixture) copyTexture(t *testing.T, format gpu3d.Format, color func(x, y int) [4]byte) gpu3d.Texture {
	t.Helper()
	tex := f.texture(t, side, side, format, gpu3d.UsageRenderTarget|gpu3d.UsageSampled)
	p := make([]byte, 0, 4*side*side)
	for y := range side {
		for x := range side {
			c := color(x, y)
			if bgra(format) {
				c[0], c[2] = c[2], c[0]
			}
			p = append(p, c[:]...)
		}
	}
	if err := tex.Update(image.Rect(0, 0, side, side), p, 4*side); err != nil {
		t.Fatalf("Update: %v", err)
	}
	return tex
}

// copied returns the read of a destination of format f after the copy c: the source color inside the
// destination rectangle, and copyFill outside it.
func copied(f gpu3d.Format, c gpu3d.TextureCopy) func(x, y int) [4]byte {
	dst := c.DstRect()
	return func(x, y int) [4]byte {
		if !image.Pt(x, y).In(dst) {
			return [4]byte(stored(f, copyFill))
		}
		sx := c.SrcRect.Min.X + x - dst.Min.X
		sy := c.SrcRect.Min.Y + y - dst.Min.Y
		if c.FlipY {
			sy = c.SrcRect.Max.Y - 1 - (y - dst.Min.Y)
		}
		return [4]byte(stored(f, copySource(sx, sy)))
	}
}

// testCopyTexture copies rectangles between the formats of four bytes. A copy keeps each texel outside
// the destination rectangle. FlipY turns the rows around, and a copy between FormatRGBA8 and FormatBGRA8
// keeps the colors, so it swaps the bytes. A copy into an X format is valid. A copy from an X format into
// a format with alpha is refused, and the destination keeps its texels.
func testCopyTexture(t *testing.T, f *fixture) {
	fill := func(int, int) [4]byte { return copyFill }
	cases := []struct {
		name     string
		src, dst gpu3d.Format
		flip     bool
	}{
		{"RGBA8", gpu3d.FormatRGBA8, gpu3d.FormatRGBA8, false},
		{"BGRA8", gpu3d.FormatBGRA8, gpu3d.FormatBGRA8, false},
		{"A into X", gpu3d.FormatRGBA8, gpu3d.FormatRGBX8, false},
		{"X into X", gpu3d.FormatBGRX8, gpu3d.FormatBGRX8, false},
		{"X into the other X", gpu3d.FormatRGBX8, gpu3d.FormatBGRX8, false},
		{"flip", gpu3d.FormatRGBA8, gpu3d.FormatRGBA8, true},
		{"BGRA8 into RGBA8", gpu3d.FormatBGRA8, gpu3d.FormatRGBA8, false},
		{"RGBA8 into BGRA8", gpu3d.FormatRGBA8, gpu3d.FormatBGRA8, false},
		{"BGRA8 into RGBA8 with a flip", gpu3d.FormatBGRA8, gpu3d.FormatRGBA8, true},
		{"RGBA8 into BGRX8", gpu3d.FormatRGBA8, gpu3d.FormatBGRX8, false},
		{"flip into X", gpu3d.FormatRGBA8, gpu3d.FormatRGBX8, true},
	}
	boxes := []struct {
		name string
		r    image.Rectangle
		at   image.Point
	}{
		{"inner box", image.Rect(12, 16, 36, 36), image.Pt(8, 4)},
		{"far corners", image.Rect(0, 0, 21, 13), image.Pt(43, 51)},
		{"one texel", image.Rect(63, 63, 64, 64), image.Pt(0, 0)},
	}
	for _, c := range cases {
		for _, b := range boxes {
			t.Run(c.name+"/"+b.name, func(t *testing.T) {
				src := f.copyTexture(t, c.src, copySource)
				dst := f.copyTexture(t, c.dst, fill)
				cp := gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: b.r, DstOrigin: b.at, FlipY: c.flip}
				if err := f.d.CopyTexture(cp); err != nil {
					t.Fatalf("CopyTexture: %v", err)
				}
				requireImage(t, "destination", readAll(t, dst), copied(c.dst, cp), 0)
				requireImage(t, "source after the copy", readAll(t, src), func(x, y int) [4]byte {
					return [4]byte(stored(c.src, copySource(x, y)))
				}, 0)
			})
		}
	}

	box := image.Rect(12, 16, 36, 36)
	refused := []struct {
		name     string
		src, dst gpu3d.Format
		flip     bool
	}{
		{"X into A", gpu3d.FormatRGBX8, gpu3d.FormatRGBA8, false},
		{"X into A of the other order", gpu3d.FormatBGRX8, gpu3d.FormatRGBA8, false},
		{"X into A with a flip", gpu3d.FormatRGBX8, gpu3d.FormatBGRA8, true},
	}
	for _, c := range refused {
		t.Run("refused/"+c.name, func(t *testing.T) {
			src := f.copyTexture(t, c.src, copySource)
			dst := f.copyTexture(t, c.dst, fill)
			err := f.d.CopyTexture(gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: box, FlipY: c.flip})
			if err == nil {
				t.Fatal("CopyTexture from an X format into a format with alpha: no error")
			}
			requireImage(t, "destination after the refusal", readAll(t, dst), func(int, int) [4]byte {
				return [4]byte(stored(c.dst, copyFill))
			}, 0)

			// The device continues: the same destination takes a copy from a source with alpha.
			alpha := f.copyTexture(t, c.dst, copySource)
			ok := gpu3d.TextureCopy{Src: alpha, Dst: dst, SrcRect: box, DstOrigin: image.Pt(8, 4), FlipY: c.flip}
			if err := f.d.CopyTexture(ok); err != nil {
				t.Fatalf("CopyTexture after the refusal: %v", err)
			}
			requireImage(t, "destination after a valid copy", readAll(t, dst), copied(c.dst, ok), 0)
		})
	}
}

// testClearPreservation clears the depth and the stencil in turns. A clear of one part keeps the other
// part, and it ignores the value of the part that it does not select.
func testClearPreservation(t *testing.T, f *fixture) {
	df := newDepthFixture(t, f, gpu3d.UsageDepthStencil)
	steps := []struct {
		name  string
		clear gpu3d.DepthStencilClear
		z     float32 // depth after the clear
		s     uint8   // stencil after the clear
	}{
		{"both parts", gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.25, S: 0x5a}, 0.25, 0x5a},
		{"stencil only", gpu3d.DepthStencilClear{Stencil: true, Z: 0.9, S: 0x33}, 0.25, 0x33},
		{"depth only", gpu3d.DepthStencilClear{Depth: true, Z: 0.75, S: 0x77}, 0.75, 0x33},
		{"stencil only again", gpu3d.DepthStencilClear{Stencil: true, Z: 0.1, S: 0xc4}, 0.75, 0xc4},
		{"depth only again", gpu3d.DepthStencilClear{Depth: true, Z: 0.5, S: 0x01}, 0.5, 0xc4},
		{"both parts again", gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 1, S: 0}, 1, 0},
	}
	for _, s := range steps {
		df.clear(t, s.clear)
		df.requireDepth(t, s.name, s.z)
		df.requireStencil(t, s.name, s.s)
		// The checks draw, and a draw between two clears must not change what the next clear keeps.
		df.requireDepth(t, s.name+", second read", s.z)
	}

	// A clear of the color target keeps both parts of the depth target, and the depth clears keep the color.
	clearColor(t, df.target, baseClear)
	df.clear(t, gpu3d.DepthStencilClear{Stencil: true, S: 0x42})
	requireImage(t, "color target after a stencil clear", readAll(t, df.target), uniform(baseTexel), 1)
	df.requireDepth(t, "after the color clear", 1)
	df.requireStencil(t, "after the color clear", 0x42)
}

// sampleSide is the width and the height of the sampled textures, in texels.
const sampleSide = 4

// sampleTexels returns the 16 RGBA8 texels of the sampled texture. Each texel has distinct channels.
func sampleTexels() []byte {
	p := make([]byte, 0, 4*sampleSide*sampleSide)
	for i := range sampleSide * sampleSide {
		p = append(p, byte(10+15*i), byte(250-15*i), byte(5+7*i), byte(100+9*i))
	}
	return p
}

// sampleTexel returns the texel (tx, ty) of sampleTexels.
func sampleTexel(tx, ty int) [4]byte {
	return [4]byte(sampleTexels()[4*(ty*sampleSide+tx):])
}

// testSamplerRules tests the sampler states and the rectangles that a device can map in more than one
// way. The three border colors that each device has are accepted and drawn. A border color that no
// coordinate uses is ignored, and so is a LOD bias with equal filters, because a texture has one level.
// A viewport keeps its origin and its size outside the target, and only the scissor is cut to the target.
func testSamplerRules(t *testing.T, f *fixture) {
	tex := f.texture(t, sampleSide, sampleSide, gpu3d.FormatRGBA8, gpu3d.UsageSampled)
	if err := tex.Update(image.Rect(0, 0, sampleSide, sampleSide), sampleTexels(), 4*sampleSide); err != nil {
		t.Fatalf("Update: %v", err)
	}
	wide := f.pipeline(t, f.desc(f.sh.plainVS, f.sh.wideFS, gpu3d.FormatRGBA8))
	quad := f.fullQuad(t, [3]float32{})
	// sampled draws the texture with wideFS and the sampler s into a new target. Pixel (x, y) samples the
	// texel (x/8-2, y/8-2), which is outside the texture for the first and the last 16 pixels.
	sampled := func(t *testing.T, s gpu3d.SamplerDesc) []byte {
		t.Helper()
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		c := call(target, wide, quad, 6)
		c.FSTextures = []gpu3d.TextureBinding{{}, {Texture: tex, Sampler: s}}
		f.draw(t, c)
		return readAll(t, target)
	}
	inside := func(v int) bool { return v >= 0 && v < sampleSide }
	wrap := func(v int) int { return (v%sampleSide + sampleSide) % sampleSide }
	clamp := func(v int) int { return min(max(v, 0), sampleSide-1) }

	borders := []struct {
		name  string
		color [4]float32
		texel [4]byte
	}{
		{"transparent black", [4]float32{0, 0, 0, 0}, [4]byte{0, 0, 0, 0}},
		{"opaque black", [4]float32{0, 0, 0, 1}, [4]byte{0, 0, 0, 255}},
		{"opaque white", [4]float32{1, 1, 1, 1}, [4]byte{255, 255, 255, 255}},
	}
	for _, b := range borders {
		t.Run("border/"+b.name, func(t *testing.T) {
			s := nearest(gpu3d.WrapClampToBorder)
			s.Border = b.color
			requireImage(t, "border", sampled(t, s), func(x, y int) [4]byte {
				tx, ty := x/8-2, y/8-2
				if !inside(tx) || !inside(ty) {
					return b.texel
				}
				return sampleTexel(tx, ty)
			}, 0)
		})
		t.Run("border in one coordinate/"+b.name, func(t *testing.T) {
			s := nearest(gpu3d.WrapClampToEdge)
			s.WrapS, s.Border = gpu3d.WrapClampToBorder, b.color
			requireImage(t, "border in s", sampled(t, s), func(x, y int) [4]byte {
				tx, ty := x/8-2, y/8-2
				if !inside(tx) {
					return b.texel
				}
				return sampleTexel(tx, clamp(ty))
			}, 0)
		})
	}

	// No coordinate of a 2D texture reads this color: s and t do not clamp to the border, and r is not a
	// coordinate of the texture.
	unused := [4]float32{0.25, 0.5, 0.75, 0.5}
	t.Run("unused border color/repeat", func(t *testing.T) {
		s := nearest(gpu3d.WrapRepeat)
		s.Border = unused
		requireImage(t, "repeat", sampled(t, s), func(x, y int) [4]byte {
			return sampleTexel(wrap(x/8-2), wrap(y/8-2))
		}, 0)
	})
	t.Run("unused border color/clamp to edge", func(t *testing.T) {
		s := nearest(gpu3d.WrapClampToEdge)
		s.Border = unused
		requireImage(t, "clamp to edge", sampled(t, s), func(x, y int) [4]byte {
			return sampleTexel(clamp(x/8-2), clamp(y/8-2))
		}, 0)
	})
	t.Run("unused border color/border in r only", func(t *testing.T) {
		s := nearest(gpu3d.WrapRepeat)
		s.WrapR, s.Border = gpu3d.WrapClampToBorder, unused
		requireImage(t, "repeat with a border in r", sampled(t, s), func(x, y int) [4]byte {
			return sampleTexel(wrap(x/8-2), wrap(y/8-2))
		}, 0)
	})
	t.Run("LOD bias with equal filters", func(t *testing.T) {
		s := nearest(gpu3d.WrapClampToEdge)
		s.LODBias = 1.5
		requireImage(t, "nearest with a bias", sampled(t, s), func(x, y int) [4]byte {
			return sampleTexel(clamp(x/8-2), clamp(y/8-2))
		}, 0)
	})

	// The small quad covers a quarter of clip space around its center: x and y from -0.25 to 0.25.
	small := f.buffer(t, vertexBytes(quadList(-0.25, -0.25, 0.25, 0.25, [3]float32{0, 1, 0})), gpu3d.UsageVertex)
	viewports := []struct {
		name string
		vp   gpu3d.Viewport
		want image.Rectangle // pixels of the small quad
	}{
		// The viewport covers -32 to 96, so the quad covers 16 to 48. A viewport that is cut to the target
		// puts the quad at 24 to 40.
		{"negative origin and past the target", gpu3d.Viewport{X: -32, Y: -32, W: 128, H: 128, MaxZ: 1}, image.Rect(16, 16, 48, 48)},
		// The viewport covers -64 to 64, so the quad covers -16 to 16, and the target shows its part from 0.
		{"negative origin", gpu3d.Viewport{X: -64, Y: -64, W: 128, H: 128, MaxZ: 1}, image.Rect(0, 0, 16, 16)},
		// The viewport covers 0 to 256 in x and 32 to 96 in y, so the quad covers 96 to 160 in x: no pixel.
		{"quad past the target", gpu3d.Viewport{X: 0, Y: 32, W: 256, H: 64, MaxZ: 1}, image.Rectangle{}},
		// The viewport covers 32 to 96, so the quad covers 56 to 72, and the target shows its part to 64.
		{"past the target", gpu3d.Viewport{X: 32, Y: 32, W: 64, H: 64, MaxZ: 1}, image.Rect(56, 56, 64, 64)},
	}
	plain := f.pipeline(t, f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8))
	for _, c := range viewports {
		t.Run("viewport/"+c.name, func(t *testing.T) {
			target := f.target(t, gpu3d.FormatRGBA8, baseClear)
			dc := call(target, plain, small, 6)
			dc.Viewport = c.vp
			f.draw(t, dc)
			requireImage(t, "viewport", readAll(t, target), inRect(c.want, greenTexel, baseTexel), 0)
		})
	}

	scissorDesc := f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8)
	scissorDesc.Scissor = true
	scissored := f.pipeline(t, scissorDesc)
	whole := f.fullQuad(t, [3]float32{0, 1, 0})
	scissors := []struct {
		name string
		pipe gpu3d.Pipeline
		rect image.Rectangle
		want image.Rectangle // pixels that the quad over the target paints
	}{
		{"inside the target", scissored, image.Rect(10, 20, 30, 40), image.Rect(10, 20, 30, 40)},
		{"past the target", scissored, image.Rect(40, 48, 200, 300), image.Rect(40, 48, side, side)},
		{"larger than the target", scissored, image.Rect(0, 0, 8192, 8192), image.Rect(0, 0, side, side)},
		{"outside the target", scissored, image.Rect(100, 100, 200, 200), image.Rectangle{}},
		{"empty", scissored, image.Rect(5, 5, 5, 10), image.Rectangle{}},
		{"ignored without the scissor of the pipeline", plain, image.Rect(0, 0, 1, 1), image.Rect(0, 0, side, side)},
	}
	for _, c := range scissors {
		t.Run("scissor/"+c.name, func(t *testing.T) {
			target := f.target(t, gpu3d.FormatRGBA8, baseClear)
			dc := call(target, c.pipe, whole, 6)
			dc.Scissor = c.rect
			f.draw(t, dc)
			requireImage(t, "scissor", readAll(t, target), inRect(c.want, greenTexel, baseTexel), 0)
		})
	}

	t.Run("viewport and scissor", func(t *testing.T) {
		// The viewport puts the small quad at 16 to 48, and the scissor keeps the columns from 32.
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		dc := call(target, scissored, small, 6)
		dc.Viewport = gpu3d.Viewport{X: -32, Y: -32, W: 128, H: 128, MaxZ: 1}
		dc.Scissor = image.Rect(32, 0, 4096, 4096)
		f.draw(t, dc)
		requireImage(t, "viewport and scissor", readAll(t, target), inRect(image.Rect(32, 16, 48, 48), greenTexel, baseTexel), 0)
	})
}

// testShortStride draws a quad whose colors come from a vertex buffer with a stride below the 12 bytes of
// its attribute of the format gpu3d.FormatRGB32F, so the colors of two vertices share bytes. Vertex k reads
// its three floats at byte k times the stride. A device that fixes such a stride in its pipeline reads the
// stride of each buffer from PipelineDesc.StaticStrides, which PipelineDesc.StaticStrideMode turns on, and
// each other device reads it from the draw: both give the same picture.
//
// The quad has the vertices 1, 5, 9, and 13 through an index buffer, so their colors do not share a float.
// Each float between them is 0. A device that reads a color with another stride, such as 12 or 0, finds a 0
// in a corner, and the quad is not one color. Both pipelines exist before the first draw, so a device that
// keeps pipelines by their descriptor must keep the two strides apart.
func testShortStride(t *testing.T, f *fixture) {
	const colorFloats = 5*13 + 3 // floats that the last vertex reads with a stride of up to 20 bytes
	const positionStride = 8     // bytes of one position
	var (
		corners = [4]int{1, 5, 9, 13} // vertex of each corner of quadCorners
		color   = [3]float32{1, 0.6, 0.2}
		texel   = [4]byte{255, 153, 51, 255}
	)
	positions := make([]float32, 2*(corners[3]+1))
	for i, c := range quadCorners(-1, -1, 1, 1, [3]float32{}) {
		positions[2*corners[i]], positions[2*corners[i]+1] = c[0], c[1]
	}
	var indexes []byte
	for _, i := range quadIndexes {
		indexes = binary.LittleEndian.AppendUint16(indexes, uint16(corners[i]))
	}
	positionBuffer := f.buffer(t, floatBytes(positions...), gpu3d.UsageVertex)
	indexBuffer := f.buffer(t, indexes, gpu3d.UsageIndex)

	strides := []int{4, 8}
	pipelines := make([]gpu3d.Pipeline, len(strides))
	for i, stride := range strides {
		desc := f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8)
		// The mode fixes the stride of both buffers: the 8 bytes of a position, and the short stride.
		desc.StaticStrideMode = true
		desc.StaticStrides[0], desc.StaticStrides[1] = positionStride, stride
		pipelines[i] = f.pipeline(t, desc)
	}
	// The pipeline without a static stride has the same shaders. Its draw gives a stride that holds the color.
	plain := f.pipeline(t, f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8))

	draw := func(t *testing.T, p gpu3d.Pipeline, stride int) {
		t.Helper()
		colors := make([]float32, colorFloats)
		for _, k := range corners {
			copy(colors[k*stride/4:], color[:])
		}
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		c := call(target, p, positionBuffer, len(quadIndexes))
		c.VertexBuffers = []gpu3d.VertexBuffer{
			{Buffer: positionBuffer, Stride: positionStride},
			{Buffer: f.buffer(t, floatBytes(colors...), gpu3d.UsageVertex), Stride: stride},
		}
		c.IndexBuffer, c.IndexSize = indexBuffer, 2
		f.draw(t, c)
		requireImage(t, fmt.Sprintf("quad with a color stride of %d bytes", stride), readAll(t, target), uniform(texel), 1)
	}
	for i, stride := range strides {
		t.Run(fmt.Sprintf("stride %d", stride), func(t *testing.T) { draw(t, pipelines[i], stride) })
	}
	t.Run("stride 12 and 20 of the draw", func(t *testing.T) {
		draw(t, plain, 12)
		draw(t, plain, 20)
	})
	// A draw with a short stride after the draws of the other strides still reads its own stride.
	t.Run("stride 4 again", func(t *testing.T) { draw(t, pipelines[0], strides[0]) })
}

// segment is a line from the center of the pixel (x0, y0) to the center of the pixel (x1, y1) of a target.
type segment struct{ x0, y0, x1, y1 int }

// distance returns the distance from the center of the pixel (x, y) to the line s, in pixels.
func (s segment) distance(x, y int) float64 {
	ax, ay := float64(s.x0), float64(s.y0)
	dx, dy := float64(s.x1)-ax, float64(s.y1)-ay
	px, py := float64(x)-ax, float64(y)-ay
	u := min(max((px*dx+py*dy)/(dx*dx+dy*dy), 0), 1)
	return math.Hypot(px-u*dx, py-u*dy)
}

// testSlantedLines draws two lines that are not parallel to an axis, one that is longer in x and one that is
// longer in y. Each device draws a line that is one pixel wide, but the devices do not select the same
// pixels: Direct3D 11 and Metal take the pixels whose diamond the line leaves, and Vulkan permits that rule
// and the pixels of a rectangle around the line. So the test verifies what each rule gives:
//
//   - A pixel has the color of the line or the color of the target, and no blend of the two.
//   - The center of a pixel of a line is at most one pixel from the line.
//   - Between the two ends of a line, each column of the line that is longer in x, and each row of the line
//     that is longer in y, has one or two pixels of the line. So the line has no gap and is not thick.
//
// The pixels of the two ends are free, because the rules differ there. The lines pass no point in the middle
// between two pixel centers, where a rule could select either pixel. The first row of the target is the top
// of clip space, as for a triangle.
func testSlantedLines(t *testing.T, f *fixture) {
	lines := []segment{
		{8, 10, 56, 26},  // 3 pixels in x for each pixel in y
		{12, 31, 20, 55}, // 3 pixels in y for each pixel in x
	}
	var vs []vertex
	for _, l := range lines {
		for _, p := range [][2]int{{l.x0, l.y0}, {l.x1, l.y1}} {
			x, y := (float32(p[0])+0.5)/(side/2)-1, 1-(float32(p[1])+0.5)/(side/2)
			vs = append(vs, vertex{x, y, 0, 1, 0})
		}
	}
	desc := f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8)
	desc.Topology = gpu3d.TopologyLines
	target := f.target(t, gpu3d.FormatRGBA8, baseClear)
	c := call(target, f.pipeline(t, desc), f.buffer(t, vertexBytes(vs), gpu3d.UsageVertex), len(vs))
	c.Topology = gpu3d.TopologyLines
	f.draw(t, c)
	got := readAll(t, target)

	// lit reports whether the pixel has the color of the lines. Each other pixel has the color of the target.
	lit := func(x, y int) bool {
		switch texel := [4]byte(got[4*(y*side+x):]); texel {
		case greenTexel:
			return true
		case baseTexel:
			return false
		default:
			t.Fatalf("texel (%d, %d) = %v, want the color %v of a line or the color %v of the target", x, y, texel, greenTexel, baseTexel)
			return false
		}
	}
	for y := range side {
		for x := range side {
			if d := min(lines[0].distance(x, y), lines[1].distance(x, y)); lit(x, y) && d > 1 {
				t.Fatalf("texel (%d, %d) has the color of a line, and its center is %.2f pixels from the nearest line", x, y, d)
			}
		}
	}
	for i, l := range lines {
		// along is the coordinate in which the line is longer: x for the first line and y for the second.
		first, last, what := l.x0, l.x1, "column"
		if i == 1 {
			first, last, what = l.y0, l.y1, "row"
		}
		for along := first + 1; along < last; along++ {
			n := 0
			for across := range side {
				x, y := along, across
				if i == 1 {
					x, y = across, along
				}
				if l.distance(x, y) <= 1 && lit(x, y) {
					n++
				}
			}
			if n < 1 || n > 2 {
				t.Fatalf("line %d: the %s %d has %d pixels of the line, want 1 or 2", i, what, along, n)
			}
		}
	}
}

// testClosedSafety calls a closed buffer, a closed texture, a closed pipeline, and a closed device. Each
// call that needs the object returns an error and does not crash. Close is safe a second time, and in any
// order of the device and its resources. Lost tells only that the GPU removed the device, so it stays nil
// after Close.
func testClosedSafety(t *testing.T, newDevice func(t *testing.T) gpu3d.Device) {
	texel := image.Rect(0, 0, 1, 1)
	color := gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled}
	depth := gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil}
	bothParts := gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 1}
	// closedTexture fails the test unless each call of a closed texture returns an error.
	closedTexture := func(t *testing.T, what string, tex gpu3d.Texture, isDepth bool) {
		t.Helper()
		requireError(t, what+": Update", tex.Update(texel, []byte{1, 2, 3, 4}, 4))
		requireError(t, what+": Clear", tex.Clear([4]float32{}))
		requireError(t, what+": ClearDepthStencil", tex.ClearDepthStencil(bothParts))
		if _, err := tex.Read(texel, 4); err == nil && !isDepth {
			t.Errorf("%s: Read: no error", what)
		}
	}

	t.Run("resources", func(t *testing.T) {
		f := open(t, newDevice)
		target := f.target(t, gpu3d.FormatRGBA8, baseClear)
		vb := f.fullQuad(t, [3]float32{0, 1, 0})
		pipe := f.pipeline(t, f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8))
		samplePipe := f.pipeline(t, f.desc(f.sh.plainVS, f.sh.sampleFS, gpu3d.FormatRGBA8))
		depthDesc := f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8)
		depthDesc.HasDepth = true
		depthPipe := f.pipeline(t, depthDesc)

		closedBuffer, err := f.d.NewBuffer(gpu3d.BufferDesc{Size: 6 * vertexStride, Usage: gpu3d.UsageVertex | gpu3d.UsageIndex})
		if err != nil {
			t.Fatal(err)
		}
		closedBuffer.Close()
		requireError(t, "closed buffer: Update", closedBuffer.Update(0, []byte{1}))
		closedBuffer.Close()
		requireError(t, "buffer after the second Close: Update", closedBuffer.Update(0, []byte{1}))

		closedColor, err := f.d.NewTexture(color)
		if err != nil {
			t.Fatal(err)
		}
		closedColor.Close()
		closedTexture(t, "closed texture", closedColor, false)
		closedColor.Close()
		closedTexture(t, "texture after the second Close", closedColor, false)

		closedDepth, err := f.d.NewTexture(depth)
		if err != nil {
			t.Fatal(err)
		}
		closedDepth.Close()
		closedTexture(t, "closed depth texture", closedDepth, true)
		closedDepth.Close()

		closedPipe, err := f.d.NewPipeline(f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8))
		if err != nil {
			t.Fatal(err)
		}
		closedPipe.Close()
		closedPipe.Close()

		draws := []struct {
			name string
			call func() gpu3d.DrawCall
		}{
			{"closed target", func() gpu3d.DrawCall { return call(closedColor, pipe, vb, 6) }},
			{"closed pipeline", func() gpu3d.DrawCall { return call(target, closedPipe, vb, 6) }},
			{"closed vertex buffer", func() gpu3d.DrawCall { return call(target, pipe, closedBuffer, 6) }},
			{"closed index buffer", func() gpu3d.DrawCall {
				c := call(target, pipe, vb, 6)
				c.IndexBuffer, c.IndexSize = closedBuffer, 2
				return c
			}},
			{"closed texture of a slot", func() gpu3d.DrawCall {
				c := call(target, samplePipe, vb, 6)
				c.FSTextures = []gpu3d.TextureBinding{{Texture: closedColor, Sampler: nearest(gpu3d.WrapRepeat)}}
				return c
			}},
			{"closed depth target", func() gpu3d.DrawCall {
				c := call(target, depthPipe, vb, 6)
				c.DepthTarget = closedDepth
				c.DepthStencil = gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareAlways}
				return c
			}},
		}
		for _, c := range draws {
			requireError(t, "Draw with a "+c.name, f.d.Draw(c.call()))
		}
		live, err := f.d.NewTexture(color)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(live.Close)
		requireError(t, "CopyTexture from a closed texture", f.d.CopyTexture(gpu3d.TextureCopy{Src: closedColor, Dst: live, SrcRect: texel}))
		requireError(t, "CopyTexture into a closed texture", f.d.CopyTexture(gpu3d.TextureCopy{Src: live, Dst: closedColor, SrcRect: texel}))

		// No refused call changed the target, and the device still draws.
		requireImage(t, "target after the refusals", readAll(t, target), uniform(baseTexel), 1)
		f.draw(t, call(target, pipe, vb, 6))
		requireImage(t, "draw after the refusals", readAll(t, target), uniform(greenTexel), 0)
		if err := f.d.Lost(); err != nil {
			t.Errorf("Lost after the refusals: %v, want nil", err)
		}
	})

	t.Run("device", func(t *testing.T) {
		f := open(t, newDevice)
		d := f.d
		if err := d.Lost(); err != nil {
			t.Fatalf("Lost of a new device: %v, want nil", err)
		}
		name, lang, check := d.AdapterName(), d.ShaderLanguage(), d.RequiresVertexBoundsCheck()
		memory := d.TextureMemoryBytes(color)
		if memory < color.MemoryBytes() {
			t.Errorf("TextureMemoryBytes = %d, want at least %d", memory, color.MemoryBytes())
		}
		desc := f.desc(f.sh.plainVS, f.sh.colorFS, gpu3d.FormatRGBA8)

		// The cleanups of the test do not close these resources: the test closes them after the device.
		buf, err := d.NewBuffer(gpu3d.BufferDesc{Size: 6 * vertexStride, Usage: gpu3d.UsageVertex})
		if err != nil {
			t.Fatal(err)
		}
		if err := buf.Update(0, vertexBytes(quadList(-1, -1, 1, 1, [3]float32{0, 1, 0}))); err != nil {
			t.Fatal(err)
		}
		target, err := d.NewTexture(color)
		if err != nil {
			t.Fatal(err)
		}
		other, err := d.NewTexture(color)
		if err != nil {
			t.Fatal(err)
		}
		depthTex, err := d.NewTexture(depth)
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := d.NewPipeline(desc)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Draw(call(target, pipe, buf, 6)); err != nil {
			t.Fatalf("Draw before Close: %v", err)
		}

		d.Close()
		if err := d.Lost(); err != nil {
			t.Errorf("Lost after Close: %v, want nil", err)
		}
		if got := d.AdapterName(); got != name {
			t.Errorf("AdapterName after Close = %q, want %q", got, name)
		}
		if got := d.ShaderLanguage(); got != lang {
			t.Errorf("ShaderLanguage after Close = %d, want %d", got, lang)
		}
		if got := d.RequiresVertexBoundsCheck(); got != check {
			t.Errorf("RequiresVertexBoundsCheck after Close = %v, want %v", got, check)
		}
		if got := d.TextureMemoryBytes(color); got != memory {
			t.Errorf("TextureMemoryBytes after Close = %d, want %d", got, memory)
		}

		if b, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex}); err == nil {
			b.Close()
			t.Error("NewBuffer after Close: no error")
		}
		if tex, err := d.NewTexture(color); err == nil {
			tex.Close()
			t.Error("NewTexture after Close: no error")
		}
		if p, err := d.NewPipeline(desc); err == nil {
			p.Close()
			t.Error("NewPipeline after Close: no error")
		}
		requireError(t, "Draw after Close", d.Draw(call(target, pipe, buf, 6)))
		requireError(t, "CopyTexture after Close", d.CopyTexture(gpu3d.TextureCopy{Src: target, Dst: other, SrcRect: texel}))
		requireError(t, "Buffer.Update after Close of the device", buf.Update(0, []byte{1}))
		closedTexture(t, "texture after Close of the device", target, false)
		closedTexture(t, "depth texture after Close of the device", depthTex, true)

		// The resources close after their device, and each Close is safe a second time.
		for range 2 {
			pipe.Close()
			buf.Close()
			target.Close()
			other.Close()
			depthTex.Close()
			d.Close()
		}
		if err := d.Lost(); err != nil {
			t.Errorf("Lost after the second Close: %v, want nil", err)
		}
	})

	t.Run("two devices", func(t *testing.T) {
		// A device that closes leaves another device of the same adapter open.
		first, second := open(t, newDevice), open(t, newDevice)
		first.d.Close()
		target := second.target(t, gpu3d.FormatRGBA8, baseClear)
		second.draw(t, call(target, second.pipeline(t, second.desc(second.sh.plainVS, second.sh.colorFS, gpu3d.FormatRGBA8)),
			second.fullQuad(t, [3]float32{0, 1, 0}), 6))
		requireImage(t, "draw on the second device", readAll(t, target), uniform(greenTexel), 0)
	})
}
