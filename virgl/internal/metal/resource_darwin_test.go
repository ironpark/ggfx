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
	"encoding/binary"
	"image"
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// colorFormats are the color formats of a texture, with the size of a texel.
var colorFormats = []struct {
	name   string
	format gpu3d.Format
	size   int
}{
	{"RGBA8", gpu3d.FormatRGBA8, 4},
	{"BGRA8", gpu3d.FormatBGRA8, 4},
	{"RGBX8", gpu3d.FormatRGBX8, 4},
	{"BGRX8", gpu3d.FormatBGRX8, 4},
	{"R8", gpu3d.FormatR8, 1},
	{"RGBA16F", gpu3d.FormatRGBA16F, 8},
}

// requireError fails the test unless err holds the text want.
func requireError(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: error %v, want one with %q", what, err, want)
	}
}

// depthPipeline returns a pipeline of scale_vs for a draw with a depth target. The vertex constants of
// a draw are the scale of the position and the depth.
func depthPipeline(t *testing.T, d *DeviceMetal, fs string) *pipelineMetal {
	t.Helper()
	desc := pipelineDesc("scale_vs", fs)
	desc.HasDepth = true
	return mustPipeline(t, d, desc)
}

// depthProbe tells what a depth texture holds: it draws a quad at one depth with one test and reads
// which texels the quad painted.
type depthProbe struct {
	t    *testing.T
	d    *DeviceMetal
	pipe *pipelineMetal
	quad *bufferMetal
}

func newDepthProbe(t *testing.T, d *DeviceMetal) *depthProbe {
	t.Helper()
	return &depthProbe{t: t, d: d, pipe: depthPipeline(t, d, "draw_fs"), quad: newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))}
}

// passes returns the image of a white quad at the depth z over black, drawn with the state ds, which
// must not write the depth or the stencil.
func (p *depthProbe) passes(depth *textureMetal, z float32, ds gpu3d.DepthStencil) []byte {
	p.t.Helper()
	target := newDrawTarget(p.t, p.d, gpu3d.FormatRGBA8)
	clearTexture(p.t, target, [4]float32{0, 0, 0, 1})
	c := baseCall(target, p.pipe, triangleBindings(p.quad), 6)
	c.DepthTarget = depth
	c.DepthStencil = ds
	c.VSConstants = floatBytes(1, 1, z, 0)
	mustDraw(p.t, p.d, c)
	return readAll(p.t, target)
}

// requireDepth fails the test unless every texel of r has a depth above lo and below hi. It tests no
// other texel.
func (p *depthProbe) requireDepth(what string, depth *textureMetal, r image.Rectangle, lo, hi float32) {
	p.t.Helper()
	// A quad at lo passes the test "less" where the stored depth is above lo.
	above := p.passes(depth, lo, gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareLess})
	below := p.passes(depth, hi, gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareGreater})
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if i := 4 * (y*drawSize + x); above[i] != 255 || below[i] != 255 {
				p.t.Fatalf("%s: the depth of texel (%d, %d) is not between %g and %g (above: %t, below: %t)",
					what, x, y, lo, hi, above[i] == 255, below[i] == 255)
			}
		}
	}
}

// requireStencil fails the test unless every texel of r has the stencil s, and every other texel has
// not.
func (p *depthProbe) requireStencil(what string, depth *textureMetal, r image.Rectangle, s uint8) {
	p.t.Helper()
	white, black := [4]byte{255, 255, 255, 255}, [4]byte{0, 0, 0, 255}
	equal := gpu3d.StencilFace{Func: gpu3d.CompareEqual}
	got := p.passes(depth, 0.5, gpu3d.DepthStencil{StencilTest: true, Front: equal, Back: equal, ReadMask: 255, StencilRef: s})
	requireImage(p.t, what+": stencil", got, inRect(r, white, black), 0)
}

func TestBufferNew(t *testing.T) {
	d := newTestDevice(t)
	for _, usage := range []gpu3d.Usage{gpu3d.UsageVertex, gpu3d.UsageIndex, gpu3d.UsageVertex | gpu3d.UsageIndex} {
		for _, size := range []int{1, 3, 16, 4096, 1 << 20} {
			b := mustBuffer(t, d, gpu3d.BufferDesc{Size: size, Usage: usage})
			mem := b.buf.bytes()
			if len(mem) != size {
				t.Fatalf("buffer of %d bytes has %d bytes", size, len(mem))
			}
			if i := bytes.IndexFunc(mem, func(r rune) bool { return r != 0 }); i >= 0 {
				t.Fatalf("new buffer of %d bytes has a byte other than 0 at %d", size, i)
			}
		}
	}
	for _, usage := range []gpu3d.Usage{gpu3d.UsageConstant, gpu3d.UsageConstant | gpu3d.UsageVertex} {
		_, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: usage})
		requireError(t, "NewBuffer with UsageConstant", err, "metal: buffer with UsageConstant is not supported")
	}
	if _, err := d.NewBuffer(gpu3d.BufferDesc{Size: 0, Usage: gpu3d.UsageVertex}); err == nil {
		t.Error("NewBuffer of 0 bytes passed")
	}
	if _, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16}); err == nil {
		t.Error("NewBuffer without a usage passed")
	}
}

func TestBufferUpdate(t *testing.T) {
	d := newTestDevice(t)
	b := mustBuffer(t, d, gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	if err := b.Update(4, []byte{1, 2, 3, 4, 5}); err != nil {
		t.Fatal(err)
	}
	if err := b.Update(15, []byte{9}); err != nil {
		t.Fatal(err)
	}
	if err := b.Update(16, nil); err != nil {
		t.Errorf("Update of no bytes at the end: %v", err)
	}
	want := []byte{0, 0, 0, 0, 1, 2, 3, 4, 5, 0, 0, 0, 0, 0, 0, 9}
	if got := b.buf.bytes(); !bytes.Equal(got, want) {
		t.Errorf("buffer = %v, want %v", got, want)
	}
	requireError(t, "negative offset", b.Update(-1, []byte{1}), "metal: buffer offset -1 is negative")
	requireError(t, "past the end", b.Update(15, []byte{1, 2}), "metal: 2 bytes at offset 15 are outside the 16 byte buffer")
	requireError(t, "offset past the end", b.Update(17, nil), "outside the 16 byte buffer")
	requireError(t, "largest offset", b.Update(int(^uint(0)>>1), []byte{1}), "outside the 16 byte buffer")
	if got := b.buf.bytes(); !bytes.Equal(got, want) {
		t.Errorf("a refused update changed the buffer to %v", got)
	}

	b.Close()
	b.Close()
	requireError(t, "Update after Close", b.Update(0, []byte{1}), "metal: buffer is closed")
}

// TestBufferUpdateInUse checks that a draw reads the bytes that its buffer had when the draw was
// encoded, also when updates follow in the same render pass, and that an update of a buffer in use does
// not end the pass.
func TestBufferUpdateInUse(t *testing.T) {
	d := newTestDevice(t)
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	p := mustPipeline(t, d, drawPipelineDesc("draw_fs"))
	colors := [][3]float32{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}, {1, 1, 0}}
	vb := mustBuffer(t, d, gpu3d.BufferDesc{Size: 120, Usage: gpu3d.UsageVertex})
	readAll(t, target)
	var first mtlBuffer
	for i, rgb := range colors {
		if err := vb.Update(0, vertexBytes(quadList(rgb))); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = vb.buf
		} else if vb.buf == first {
			t.Fatalf("update %d wrote the buffer that an encoded draw reads", i)
		}
		c := baseCall(target, p, triangleBindings(vb), 6)
		c.Viewport = gpu3d.Viewport{X: float32(16 * i), W: 16, H: drawSize, MaxZ: 1}
		mustDraw(t, d, c)
	}
	if d.encoders != 1 || d.pass.draws != len(colors) {
		t.Errorf("%d encoders and %d draws in the pass, want 1 and %d", d.encoders, d.pass.draws, len(colors))
	}
	// A part of the bytes changes: the color of the last vertex alone. The draws before keep theirs.
	if err := vb.Update(5*20+8, floatBytes(0, 0, 0)); err != nil {
		t.Fatal(err)
	}
	requireImage(t, "four draws of one buffer", readAll(t, target), func(x, _ int) [4]byte {
		rgb := colors[x/16]
		return [4]byte{round255(float64(rgb[0])), round255(float64(rgb[1])), round255(float64(rgb[2])), 255}
	}, 0)

	// The command buffer of the draws completed, so the next update writes the buffer in place, and it
	// kept the bytes outside the last update.
	buf := vb.buf
	if err := vb.Update(0, vertexBytes(quadList([3]float32{1, 1, 0})[:1])); err != nil {
		t.Fatal(err)
	}
	if vb.buf != buf {
		t.Error("an update of an idle buffer replaced the buffer")
	}
	want := vertexBytes(quadList([3]float32{1, 1, 0}))
	copy(want[5*20+8:], floatBytes(0, 0, 0))
	if got := vb.buf.bytes(); !bytes.Equal(got, want) {
		t.Error("the replaced buffer does not hold the bytes of the updates")
	}
}

func TestTextureNew(t *testing.T) {
	d := newTestDevice(t)
	for _, c := range []struct {
		name string
		desc gpu3d.TextureDesc
	}{
		{"unknown format", gpu3d.TextureDesc{Width: 4, Height: 4, Usage: gpu3d.UsageSampled}},
		{"vertex format", gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRG32F, Usage: gpu3d.UsageSampled}},
		{"zero width", gpu3d.TextureDesc{Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled}},
		{"too wide", gpu3d.TextureDesc{Width: 16385, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled}},
		{"no usage", gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8}},
		{"color with depth usage", gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageDepthStencil}},
		{"depth with target usage", gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageRenderTarget}},
	} {
		if tex, err := d.NewTexture(c.desc); err == nil {
			tex.Close()
			t.Errorf("%s: NewTexture passed", c.name)
		}
	}
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	tex.Close()
	tex.Close()
	requireError(t, "Clear after Close", tex.Clear([4]float32{}), "metal: texture is closed")
	_, err := tex.Read(image.Rect(0, 0, 1, 1), 4)
	requireError(t, "Read after Close", err, "metal: texture is closed")
	requireError(t, "Update after Close", tex.Update(image.Rect(0, 0, 1, 1), make([]byte, 4), 4), "metal: texture is closed")
}

// TestTextureZero checks that a new texture of each format and usage reads as zeros, and that a part
// of it that no update wrote stays zero. A texture without alpha reads the alpha 255.
func TestTextureZero(t *testing.T) {
	d := newTestDevice(t)
	for _, f := range colorFormats {
		for _, usage := range []gpu3d.Usage{gpu3d.UsageSampled, gpu3d.UsageRenderTarget, gpu3d.UsageRenderTarget | gpu3d.UsageSampled} {
			tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 37, Height: 19, Format: f.format, Usage: usage})
			zero := make([]byte, f.size)
			if unusedAlpha(f.format) {
				zero[3] = 255
			}
			check := func(what string, skip image.Rectangle) {
				t.Helper()
				got := readTexture(t, tex, tex.bounds(), 37*f.size)
				for y := range 19 {
					for x := range 37 {
						if image.Pt(x, y).In(skip) {
							continue
						}
						if texel := got[(y*37+x)*f.size:][:f.size]; !bytes.Equal(texel, zero) {
							t.Fatalf("%s usage %d, %s: texel (%d, %d) is %v, want %v", f.name, usage, what, x, y, texel, zero)
						}
					}
				}
			}
			check("new texture", image.Rectangle{})
			tex.Close()

			// An update of a part is the first command of a second texture.
			tex = mustTexture(t, d, gpu3d.TextureDesc{Width: 37, Height: 19, Format: f.format, Usage: usage})
			r := image.Rect(5, 3, 9, 6)
			data := bytes.Repeat([]byte{0x7f}, r.Dx()*r.Dy()*f.size)
			if err := tex.Update(r, data, r.Dx()*f.size); err != nil {
				t.Fatal(err)
			}
			check("after an update of a part", r)
			if got := readTexture(t, tex, r, r.Dx()*f.size); got[0] != 0x7f || got[len(got)-f.size] != 0x7f {
				t.Fatalf("%s: the updated part reads %v", f.name, got[:f.size])
			}
		}
	}
}

// TestTextureZeroDepth checks that a new depth texture has the depth 0 and the stencil 0.
func TestTextureZeroDepth(t *testing.T) {
	d := newTestDevice(t)
	probe := newDepthProbe(t, d)
	for _, usage := range []gpu3d.Usage{gpu3d.UsageDepthStencil, gpu3d.UsageDepthStencil | gpu3d.UsageSampled} {
		depth := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatD24S8, Usage: usage})
		all := depth.bounds()
		// The depth is 0: a quad at 0 passes "equal".
		got := probe.passes(depth, 0, gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareEqual})
		requireImage(t, "depth of a new texture", got, uniform([4]byte{255, 255, 255, 255}), 0)
		probe.requireStencil("new texture", depth, all, 0)
	}
}

// halfBytes packs values that a 16-bit float holds exactly: 0, and the powers of 2 from 1/1024 to 1024
// times 1 to 1.75 in steps of a quarter, with either sign.
func halfBytes(v ...float32) []byte {
	out := make([]byte, 2*len(v))
	for i, f := range v {
		bits := math.Float32bits(f)
		var h uint16
		if f != 0 {
			exp := int(bits>>23&0xff) - 127 + 15
			h = uint16(bits>>31)<<15 | uint16(exp)<<10 | uint16(bits>>13&0x3ff)
		}
		binary.LittleEndian.PutUint16(out[2*i:], h)
	}
	return out
}

// texelPattern returns w * h texels of size bytes with a different value in each byte.
func texelPattern(w, h, size, seed int) []byte {
	p := make([]byte, w*h*size)
	for i := range p {
		p[i] = byte(i*7 + i/251 + seed)
	}
	return p
}

// TestTextureUpdateRead writes and reads rectangles with strides that are no multiple of the texel
// size or of an alignment of Metal. The padding of a read is 0, and the padding of an update does not
// reach the texture.
func TestTextureUpdateRead(t *testing.T) {
	d := newTestDevice(t)
	for _, f := range colorFormats {
		t.Run(f.name, func(t *testing.T) {
			const w, h = 13, 7
			tex := mustTexture(t, d, gpu3d.TextureDesc{Width: w, Height: h, Format: f.format, Usage: gpu3d.UsageSampled})
			texels := texelPattern(w, h, f.size, 1)
			want := bytes.Clone(texels)
			if unusedAlpha(f.format) {
				for i := 3; i < len(want); i += 4 {
					want[i] = 255
				}
			}
			row := w * f.size
			for _, stride := range []int{row, row + 1, row + 3, row + 255, 4099} {
				// The padding of the update is 0xEE, which must not reach a texel or a read.
				data := bytes.Repeat([]byte{0xee}, stride*(h-1)+row)
				for y := range h {
					copy(data[y*stride:], texels[y*row:][:row])
				}
				clearTexture := mustTexture(t, d, gpu3d.TextureDesc{Width: w, Height: h, Format: f.format, Usage: gpu3d.UsageSampled})
				if err := clearTexture.Update(clearTexture.bounds(), data, stride); err != nil {
					t.Fatalf("Update with stride %d: %v", stride, err)
				}
				got := readTexture(t, clearTexture, clearTexture.bounds(), stride)
				if len(got) != stride*h {
					t.Fatalf("Read with stride %d returned %d bytes, want %d", stride, len(got), stride*h)
				}
				for y := range h {
					if line := got[y*stride:][:row]; !bytes.Equal(line, want[y*row:][:row]) {
						t.Fatalf("stride %d: row %d is %v, want %v", stride, y, line, want[y*row:][:row])
					}
					if pad := got[y*stride+row : (y+1)*stride]; bytes.ContainsFunc(pad, func(r rune) bool { return r != 0 }) {
						t.Fatalf("stride %d: the padding of row %d is not 0", stride, y)
					}
				}
				clearTexture.Close()
			}

			// A part of the texture, written and read at an offset.
			if err := tex.Update(tex.bounds(), texels, row); err != nil {
				t.Fatal(err)
			}
			r := image.Rect(3, 2, 8, 6)
			part := texelPattern(r.Dx(), r.Dy(), f.size, 99)
			stride := r.Dx()*f.size + 5
			data := make([]byte, stride*(r.Dy()-1)+r.Dx()*f.size)
			for y := range r.Dy() {
				copy(data[y*stride:], part[y*r.Dx()*f.size:][:r.Dx()*f.size])
			}
			if err := tex.Update(r, data, stride); err != nil {
				t.Fatal(err)
			}
			for y := range r.Dy() {
				copy(want[((r.Min.Y+y)*w+r.Min.X)*f.size:], part[y*r.Dx()*f.size:][:r.Dx()*f.size])
			}
			if unusedAlpha(f.format) {
				for i := 3; i < len(want); i += 4 {
					want[i] = 255
				}
			}
			if got := readTexture(t, tex, tex.bounds(), row); !bytes.Equal(got, want) {
				t.Fatalf("after an update of %v: got %v, want %v", r, got, want)
			}
			sub := image.Rect(2, 1, 11, 7)
			got := readTexture(t, tex, sub, sub.Dx()*f.size+2)
			for y := range sub.Dy() {
				line := got[y*(sub.Dx()*f.size+2):][:sub.Dx()*f.size]
				if wantLine := want[((sub.Min.Y+y)*w+sub.Min.X)*f.size:][:sub.Dx()*f.size]; !bytes.Equal(line, wantLine) {
					t.Fatalf("read of %v: row %d is %v, want %v", sub, y, line, wantLine)
				}
			}
			if empty, err := tex.Read(image.Rectangle{}, 0); err != nil || len(empty) != 0 {
				t.Errorf("Read of an empty rectangle: %d bytes, %v", len(empty), err)
			}
			if err := tex.Update(image.Rect(3, 3, 3, 9), nil, 0); err != nil {
				t.Errorf("Update of an empty rectangle: %v", err)
			}
		})
	}
}

// TestTextureUpdateLimits checks the ranges of Update and Read, and the largest stride of an update,
// whose padding takes no memory of the device.
func TestTextureUpdateLimits(t *testing.T) {
	d := newTestDevice(t)
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 8, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	all := tex.bounds()
	data := make([]byte, 8*4*4)
	requireError(t, "outside", tex.Update(image.Rect(4, 0, 9, 4), data, 32), "metal: update rectangle (4,0)-(9,4) is outside the (0,0)-(8,4) texture")
	requireError(t, "negative", tex.Update(image.Rect(-1, 0, 4, 4), data, 32), "is outside the")
	requireError(t, "small stride", tex.Update(all, data, 31), "metal: update stride 31 is outside 32 to 16777216")
	requireError(t, "large stride", tex.Update(all, data, maxUpdateStride+1), "metal: update stride 16777217 is outside 32 to 16777216")
	requireError(t, "short data", tex.Update(all, data[:len(data)-1], 32), "metal: update data has 127 bytes, needs 128")
	requireError(t, "short data with a stride", tex.Update(all, data, 40), "metal: update data has 128 bytes, needs 152")

	_, err := tex.Read(image.Rect(0, 0, 9, 4), 36)
	requireError(t, "read outside", err, "metal: read rectangle (0,0)-(9,4) is outside the (0,0)-(8,4) texture")
	_, err = tex.Read(all, 31)
	requireError(t, "read with a small stride", err, "metal: read stride 31 is less than 32")
	_, err = tex.Read(all, maxReadBytes/4+1)
	requireError(t, "read above the limit", err, "metal: read of 4 rows with stride 16777217 is above 67108864 bytes")
	if got := readTexture(t, tex, all, 32); bytes.ContainsFunc(got, func(r rune) bool { return r != 0 }) {
		t.Error("a refused update changed the texture")
	}

	// The largest stride: 4 rows, 16 MiB apart. The staging buffer holds the 4 rows only.
	big := make([]byte, maxUpdateStride*3+32)
	for y := range 4 {
		for x := range 32 {
			big[y*maxUpdateStride+x] = byte(1 + 32*y + x)
		}
	}
	before := d.pendingBytes
	if err := tex.Update(all, big, maxUpdateStride); err != nil {
		t.Fatal(err)
	}
	if staged := d.pendingBytes - before; staged != 4*stagingAlign {
		t.Errorf("the update staged %d bytes, want %d", staged, 4*stagingAlign)
	}
	// The largest read: 4 rows of 16 MiB.
	got := readTexture(t, tex, all, maxReadBytes/4)
	if len(got) != maxReadBytes {
		t.Fatalf("Read returned %d bytes, want %d", len(got), maxReadBytes)
	}
	for y := range 4 {
		for x := range 32 {
			if b := got[y*(maxReadBytes/4)+x]; b != byte(1+32*y+x) {
				t.Fatalf("row %d byte %d is %d, want %d", y, x, b, byte(1+32*y+x))
			}
		}
	}

	depth := mustTexture(t, d, gpu3d.TextureDesc{Width: 8, Height: 4, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled})
	requireError(t, "Update of a depth texture", depth.Update(all, data, 32), "metal: Update of a depth texture is not supported")
	_, err = depth.Read(all, 32)
	requireError(t, "Read of a depth texture", err, "metal: Read of a depth texture is not supported")
	requireError(t, "Clear of a depth texture", depth.Clear([4]float32{}), "metal: Clear needs a texture with UsageRenderTarget")
	requireError(t, "Clear of a sampled texture", tex.Clear([4]float32{}), "metal: Clear needs a texture with UsageRenderTarget")
	requireError(t, "ClearDepthStencil of a color texture", tex.ClearDepthStencil(gpu3d.DepthStencilClear{Depth: true}), "metal: ClearDepthStencil needs a texture with UsageDepthStencil")
}

// TestTextureUpdateBands writes and reads a texture whose texels need more than one staging buffer:
// 64 MiB, which is two bands of maxStagingBytes.
func TestTextureUpdateBands(t *testing.T) {
	d := newTestDevice(t)
	const side = 4096
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	data := make([]byte, side*side*4)
	for y := range side {
		for x := range side {
			binary.LittleEndian.PutUint32(data[(y*side+x)*4:], uint32(y*side+x)*2654435761)
		}
	}
	if err := tex.Update(tex.bounds(), data, side*4); err != nil {
		t.Fatal(err)
	}
	got := readTexture(t, tex, tex.bounds(), side*4)
	if !bytes.Equal(got, data) {
		for i := range got {
			if got[i] != data[i] {
				t.Fatalf("byte %d of row %d is %d, want %d", i%(side*4), i/(side*4), got[i], data[i])
			}
		}
	}
	// A column of one texel and every row: the pitch of the staging rows is far above their texels.
	col := image.Rect(side-1, 0, side, side)
	got = readTexture(t, tex, col, 4)
	for y := range side {
		if !bytes.Equal(got[4*y:4*y+4], data[(y*side+side-1)*4:][:4]) {
			t.Fatalf("texel (%d, %d) is %v", side-1, y, got[4*y:4*y+4])
		}
	}
}

// TestTextureClear checks the clear of each format, a clear after a clear, and that an update of a part
// keeps the cleared texels.
func TestTextureClear(t *testing.T) {
	d := newTestDevice(t)
	color := [4]float32{1, 0.5, 0.25, 0.75}
	wants := map[gpu3d.Format][]byte{
		gpu3d.FormatRGBA8:   {255, 128, 64, 191},
		gpu3d.FormatBGRA8:   {64, 128, 255, 191},
		gpu3d.FormatRGBX8:   {255, 128, 64, 255},
		gpu3d.FormatBGRX8:   {64, 128, 255, 255},
		gpu3d.FormatR8:      {255},
		gpu3d.FormatRGBA16F: halfBytes(1, 0.5, 0.25, 0.75),
	}
	for _, f := range colorFormats {
		tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 9, Height: 5, Format: f.format, Usage: gpu3d.UsageRenderTarget})
		// The first clear never reaches the GPU: the second one replaces it.
		clearTexture(t, tex, [4]float32{0, 1, 0, 1})
		clearTexture(t, tex, color)
		got := readTexture(t, tex, tex.bounds(), 9*f.size)
		want := wants[f.format]
		for i := 0; i < len(got); i += f.size {
			if !bytes.Equal(got[i:i+f.size], want) {
				t.Fatalf("%s: texel %d is %v, want %v", f.name, i/f.size, got[i:i+f.size], want)
			}
		}
		// An update of one texel after a clear keeps the other texels.
		clearTexture(t, tex, [4]float32{0, 0, 0, 0})
		clearTexture(t, tex, color)
		one := bytes.Repeat([]byte{0x40}, f.size)
		if err := tex.Update(image.Rect(4, 2, 5, 3), one, f.size); err != nil {
			t.Fatal(err)
		}
		updated := bytes.Clone(one)
		if unusedAlpha(f.format) {
			updated[3] = 255
		}
		got = readTexture(t, tex, tex.bounds(), 9*f.size)
		for i := 0; i < len(got); i += f.size {
			w := want
			if i/f.size == 2*9+4 {
				w = updated
			}
			if !bytes.Equal(got[i:i+f.size], w) {
				t.Fatalf("%s after an update: texel %d is %v, want %v", f.name, i/f.size, got[i:i+f.size], w)
			}
		}
	}

	// A float target keeps a color outside 0 to 1.
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 2, Height: 2, Format: gpu3d.FormatRGBA16F, Usage: gpu3d.UsageRenderTarget})
	clearTexture(t, tex, [4]float32{-2, 0.5, 4, 1})
	if got, want := readTexture(t, tex, image.Rect(1, 1, 2, 2), 8), halfBytes(-2, 0.5, 4, 1); !bytes.Equal(got, want) {
		t.Errorf("float clear = %v, want %v", got, want)
	}
}

// TestClearDepthStencil checks that a clear of one part keeps the other part, for a clear that waits
// for its render pass and for one that follows a draw.
func TestClearDepthStencil(t *testing.T) {
	d := newTestDevice(t)
	probe := newDepthProbe(t, d)
	all := image.Rect(0, 0, drawSize, drawSize)
	for _, usage := range []gpu3d.Usage{gpu3d.UsageDepthStencil, gpu3d.UsageDepthStencil | gpu3d.UsageSampled} {
		depth := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatD24S8, Usage: usage})
		clearDS := func(c gpu3d.DepthStencilClear) {
			t.Helper()
			if err := depth.ClearDepthStencil(c); err != nil {
				t.Fatal(err)
			}
		}
		requireError(t, "no part", depth.ClearDepthStencil(gpu3d.DepthStencilClear{}), "gpu3d:")
		requireError(t, "depth above 1", depth.ClearDepthStencil(gpu3d.DepthStencilClear{Depth: true, Z: 1.5}), "gpu3d:")

		clearDS(gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.5, S: 7})
		probe.requireDepth("both", depth, all, 0.45, 0.55)
		probe.requireStencil("both", depth, all, 7)

		clearDS(gpu3d.DepthStencilClear{Depth: true, Z: 0.25, S: 99})
		probe.requireDepth("depth alone", depth, all, 0.2, 0.3)
		probe.requireStencil("depth alone", depth, all, 7)

		clearDS(gpu3d.DepthStencilClear{Stencil: true, Z: 0.9, S: 200})
		probe.requireDepth("stencil alone", depth, all, 0.2, 0.3)
		probe.requireStencil("stencil alone", depth, all, 200)

		// Two clears that wait together: the depth, then the stencil. Both reach the texture.
		clearDS(gpu3d.DepthStencilClear{Depth: true, Z: 0.75})
		clearDS(gpu3d.DepthStencilClear{Stencil: true, S: 3})
		probe.requireDepth("two clears", depth, all, 0.7, 0.8)
		probe.requireStencil("two clears", depth, all, 3)

		// A draw writes the depth and the stencil of the left half. A clear of the depth keeps that
		// stencil, and a clear of the stencil keeps the depth of the clear before.
		left := image.Rect(0, 0, drawSize/2, drawSize)
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		replace := gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace}
		c := baseCall(target, probe.pipe, triangleBindings(probe.quad), 6)
		c.DepthTarget = depth
		c.Viewport = gpu3d.Viewport{W: drawSize / 2, H: drawSize, MaxZ: 1}
		c.VSConstants = floatBytes(1, 1, 0.1, 0)
		c.DepthStencil = gpu3d.DepthStencil{
			DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareAlways,
			StencilTest: true, Front: replace, Back: replace, ReadMask: 255, WriteMask: 255, StencilRef: 42,
		}
		mustDraw(t, d, c)
		probe.requireDepth("after a draw", depth, left, 0.05, 0.15)
		probe.requireStencil("after a draw", depth, left, 42)
		mustDraw(t, d, c)
		// The pass of the draw is open when the clear comes.
		clearDS(gpu3d.DepthStencilClear{Depth: true, Z: 0.6})
		probe.requireDepth("depth after a draw", depth, all, 0.55, 0.65)
		probe.requireStencil("depth after a draw", depth, left, 42)
		clearDS(gpu3d.DepthStencilClear{Stencil: true, S: 9})
		probe.requireDepth("stencil after a draw", depth, all, 0.55, 0.65)
		probe.requireStencil("stencil after a draw", depth, all, 9)
	}
}

// TestDepthSample checks that a shader reads a depth texture as (D, 0, 0, 1).
func TestDepthSample(t *testing.T) {
	d := newTestDevice(t)
	depth := newDepthTarget(t, d, gpu3d.UsageDepthStencil|gpu3d.UsageSampled, 1, 0)
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	left := image.Rect(0, 0, drawSize/2, drawSize)

	// The left half gets the depth 0.25. A stencil of 255 must not show in the read.
	quad := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	replace := gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace}
	c := baseCall(target, depthPipeline(t, d, "draw_fs"), triangleBindings(quad), 6)
	c.DepthTarget = depth
	c.Viewport = gpu3d.Viewport{W: drawSize / 2, H: drawSize, MaxZ: 1}
	c.VSConstants = floatBytes(1, 1, 0.25, 0)
	c.DepthStencil = gpu3d.DepthStencil{
		DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareAlways,
		StencilTest: true, Front: replace, Back: replace, ReadMask: 255, WriteMask: 255, StencilRef: 255,
	}
	mustDraw(t, d, c)

	out := newDrawTarget(t, d, gpu3d.FormatRGBA16F)
	uv := newVertexBuffer(t, d, uvQuad())
	pdesc := drawPipelineDesc("sample_fs")
	pdesc.TargetFormat = gpu3d.FormatRGBA16F
	c = baseCall(out, mustPipeline(t, d, pdesc), triangleBindings(uv), 6)
	c.FSTextures = []gpu3d.TextureBinding{{Texture: depth, Sampler: gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}}}
	mustDraw(t, d, c)
	got := readTexture(t, out, out.bounds(), 8*drawSize)
	near, far := halfBytes(0.25, 0, 0, 1), halfBytes(1, 0, 0, 1)
	for y := range drawSize {
		for x := range drawSize {
			want := far
			if image.Pt(x, y).In(left) {
				want = near
			}
			if texel := got[(y*drawSize+x)*8:][:8]; !bytes.Equal(texel, want) {
				t.Fatalf("texel (%d, %d) is %v, want %v", x, y, texel, want)
			}
		}
	}

	// The depth target of a draw is no texture of the same draw, and a depth texture without
	// UsageSampled is no texture of a draw.
	c.DepthTarget = depth
	requireError(t, "depth target as a texture", d.Draw(c), "DrawCall.Pipeline has PipelineDesc.HasDepth false")
	plain := newDepthTarget(t, d, gpu3d.UsageDepthStencil, 1, 0)
	c.DepthTarget = nil
	c.FSTextures[0].Texture = plain
	requireError(t, "depth texture without UsageSampled", d.Draw(c), "metal: DrawCall.FSTextures[0].Texture has no UsageSampled")
}
