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
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// byteFormats are the four formats of four bytes, which a copy converts.
var byteFormats = []struct {
	name   string
	format gpu3d.Format
	bgra   bool // the bytes are B, G, R, A
	alpha  bool // the fourth byte is alpha
}{
	{"RGBA8", gpu3d.FormatRGBA8, false, true},
	{"BGRA8", gpu3d.FormatBGRA8, true, true},
	{"RGBX8", gpu3d.FormatRGBX8, false, false},
	{"BGRX8", gpu3d.FormatBGRX8, true, false},
}

// copyColor returns the color of texel (x, y) of the image with the seed, as R, G, B, A. Each texel
// of an image, and each image, has another color.
func copyColor(x, y, seed int) [4]byte {
	return [4]byte{byte(10 + 20*x + seed), byte(20 + 30*y + seed), byte(5 + x + 8*y + seed), byte(100 + x + y + seed)}
}

// copyImage returns the bytes of the image with the seed for a texture of w by h texels, in the byte
// order of a format.
func copyImage(w, h, seed int, bgra bool) []byte {
	out := make([]byte, 0, 4*w*h)
	for y := range h {
		for x := range w {
			c := orderTexel(copyColor(x, y, seed), bgra)
			out = append(out, c[:]...)
		}
	}
	return out
}

// newCopyTexture returns a texture of the format and the usage that holds the image with the seed.
func newCopyTexture(t *testing.T, d *DeviceMetal, w, h int, format gpu3d.Format, bgra bool, usage gpu3d.Usage, seed int) *textureMetal {
	t.Helper()
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: w, Height: h, Format: format, Usage: usage})
	if err := tex.Update(tex.bounds(), copyImage(w, h, seed, bgra), 4*w); err != nil {
		t.Fatal(err)
	}
	return tex
}

// TestCopyTexture copies between each pair of the formats of four bytes, with a flip and without one,
// a part and the whole texture. The copy keeps the color whatever the byte orders are, and it keeps
// the texels outside the destination rectangle. A copy from a format without alpha to a format with
// alpha is an error.
func TestCopyTexture(t *testing.T) {
	d := newTestDevice(t)
	const usage = gpu3d.UsageRenderTarget | gpu3d.UsageSampled
	for _, src := range byteFormats {
		for _, dst := range byteFormats {
			for _, flip := range []bool{false, true} {
				for _, c := range []struct {
					name   string
					dw, dh int
					rect   image.Rectangle
					origin image.Point
				}{
					{"part", 12, 9, image.Rect(1, 1, 6, 5), image.Pt(3, 2)},
					{"whole", 8, 6, image.Rect(0, 0, 8, 6), image.Pt(0, 0)},
					{"one texel", 12, 9, image.Rect(7, 5, 8, 6), image.Pt(11, 8)},
				} {
					name := fmt.Sprintf("%s to %s, flip %t, %s", src.name, dst.name, flip, c.name)
					s := newCopyTexture(t, d, 8, 6, src.format, src.bgra, usage, 0)
					dt := newCopyTexture(t, d, c.dw, c.dh, dst.format, dst.bgra, usage, 77)
					err := d.CopyTexture(gpu3d.TextureCopy{Src: s, Dst: dt, SrcRect: c.rect, DstOrigin: c.origin, FlipY: flip})
					if !src.alpha && dst.alpha {
						requireError(t, name, err, "writes alpha from an unused byte")
						s.Close()
						dt.Close()
						continue
					}
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					got := readTexture(t, dt, dt.bounds(), 4*c.dw)
					dstRect := c.rect.Sub(c.rect.Min).Add(c.origin)
					for y := range c.dh {
						for x := range c.dw {
							want := copyColor(x, y, 77)
							if p := image.Pt(x, y); p.In(dstRect) {
								sx, sy := c.rect.Min.X+x-c.origin.X, c.rect.Min.Y+y-c.origin.Y
								if flip {
									sy = c.rect.Max.Y - 1 - (y - c.origin.Y)
								}
								want = copyColor(sx, sy, 0)
							}
							if !dst.alpha {
								want[3] = 255
							}
							want = orderTexel(want, dst.bgra)
							if texel := [4]byte(got[4*(y*c.dw+x):]); texel != want {
								t.Fatalf("%s: texel (%d, %d) is %v, want %v", name, x, y, texel, want)
							}
						}
					}
					// The copy does not change its source.
					if got := readTexture(t, s, s.bounds(), 32); !src.alpha {
						if got[3] != 255 || got[0] != copyImage(8, 6, 0, src.bgra)[0] {
							t.Fatalf("%s: the source changed", name)
						}
					} else if !bytes.Equal(got, copyImage(8, 6, 0, src.bgra)) {
						t.Fatalf("%s: the source changed", name)
					}
					s.Close()
					dt.Close()
				}
			}
		}
	}
}

// TestCopyTextureOtherFormats copies a texture of one byte and a texture of floats, which have no
// second byte order, with a flip and without one.
func TestCopyTextureOtherFormats(t *testing.T) {
	d := newTestDevice(t)
	const usage = gpu3d.UsageRenderTarget | gpu3d.UsageSampled
	for _, f := range []struct {
		name   string
		format gpu3d.Format
		size   int
	}{
		{"R8", gpu3d.FormatR8, 1},
		{"RGBA16F", gpu3d.FormatRGBA16F, 8},
	} {
		for _, flip := range []bool{false, true} {
			const w, h = 5, 4
			src := mustTexture(t, d, gpu3d.TextureDesc{Width: w, Height: h, Format: f.format, Usage: usage})
			data := make([]byte, 0, w*h*f.size)
			texel := func(x, y int) []byte {
				if f.size == 1 {
					return []byte{byte(1 + x + 16*y)}
				}
				return halfBytes(float32(x), -float32(y), 0.5, 1)
			}
			for y := range h {
				for x := range w {
					data = append(data, texel(x, y)...)
				}
			}
			if err := src.Update(src.bounds(), data, w*f.size); err != nil {
				t.Fatal(err)
			}
			dst := mustTexture(t, d, gpu3d.TextureDesc{Width: w, Height: h, Format: f.format, Usage: usage})
			r := image.Rect(1, 0, 4, 3)
			if err := d.CopyTexture(gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: r, DstOrigin: image.Pt(2, 1), FlipY: flip}); err != nil {
				t.Fatalf("%s, flip %t: %v", f.name, flip, err)
			}
			got := readTexture(t, dst, dst.bounds(), w*f.size)
			for y := range h {
				for x := range w {
					want := make([]byte, f.size) // a new texture is zeros
					if image.Pt(x, y).In(image.Rect(2, 1, 5, 4)) {
						sy := y - 1
						if flip {
							sy = 2 - (y - 1)
						}
						want = texel(x-1, sy)
					}
					if g := got[(y*w+x)*f.size:][:f.size]; !bytes.Equal(g, want) {
						t.Fatalf("%s, flip %t: texel (%d, %d) is %v, want %v", f.name, flip, x, y, g, want)
					}
				}
			}
		}
	}
}

// TestCopyTextureValidation checks the errors of a copy, and the usages that only a copy with a flip or
// a swap of the R and B bytes needs.
func TestCopyTextureValidation(t *testing.T) {
	d := newTestDevice(t)
	const both = gpu3d.UsageRenderTarget | gpu3d.UsageSampled
	rgba := newCopyTexture(t, d, 8, 6, gpu3d.FormatRGBA8, false, both, 0)
	other := newCopyTexture(t, d, 8, 6, gpu3d.FormatRGBA8, false, both, 1)
	sampled := newCopyTexture(t, d, 8, 6, gpu3d.FormatRGBA8, false, gpu3d.UsageSampled, 2)
	bgraSampled := newCopyTexture(t, d, 8, 6, gpu3d.FormatBGRA8, true, gpu3d.UsageSampled, 3)
	target := mustTexture(t, d, gpu3d.TextureDesc{Width: 8, Height: 6, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
	r8 := mustTexture(t, d, gpu3d.TextureDesc{Width: 8, Height: 6, Format: gpu3d.FormatR8, Usage: both})
	float := mustTexture(t, d, gpu3d.TextureDesc{Width: 8, Height: 6, Format: gpu3d.FormatRGBA16F, Usage: both})
	depth := mustTexture(t, d, gpu3d.TextureDesc{Width: 8, Height: 6, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled})
	closed := mustTexture(t, d, gpu3d.TextureDesc{Width: 8, Height: 6, Format: gpu3d.FormatRGBA8, Usage: both})
	closed.Close()
	all := image.Rect(0, 0, 8, 6)

	for _, c := range []struct {
		name string
		copy gpu3d.TextureCopy
		want string
	}{
		{"no source", gpu3d.TextureCopy{Dst: other, SrcRect: all}, "gpu3d: TextureCopy.Src is nil"},
		{"no destination", gpu3d.TextureCopy{Src: rgba, SrcRect: all}, "gpu3d: TextureCopy.Dst is nil"},
		{"one texture", gpu3d.TextureCopy{Src: rgba, Dst: rgba, SrcRect: all}, "gpu3d: TextureCopy.Dst is TextureCopy.Src"},
		{"empty rectangle", gpu3d.TextureCopy{Src: rgba, Dst: other, SrcRect: image.Rect(2, 2, 2, 4)}, "is empty"},
		{"closed source", gpu3d.TextureCopy{Src: closed, Dst: other, SrcRect: all}, "metal: TextureCopy.Src is not an open texture of this device"},
		{"closed destination", gpu3d.TextureCopy{Src: rgba, Dst: closed, SrcRect: all}, "metal: TextureCopy.Dst is not an open texture of this device"},
		{"depth source", gpu3d.TextureCopy{Src: depth, Dst: other, SrcRect: all}, "is not a color format"},
		{"depth destination", gpu3d.TextureCopy{Src: rgba, Dst: depth, SrcRect: all}, "is not a color format"},
		{"one byte to four", gpu3d.TextureCopy{Src: r8, Dst: other, SrcRect: all}, "is not supported"},
		{"four bytes to floats", gpu3d.TextureCopy{Src: rgba, Dst: float, SrcRect: all}, "is not supported"},
		{"source rectangle outside", gpu3d.TextureCopy{Src: rgba, Dst: other, SrcRect: image.Rect(4, 0, 9, 6)}, "metal: TextureCopy.SrcRect (4,0)-(9,6) is outside the source (0,0)-(8,6)"},
		{"destination rectangle outside", gpu3d.TextureCopy{Src: rgba, Dst: other, SrcRect: image.Rect(0, 0, 4, 4), DstOrigin: image.Pt(5, 3)}, "metal: the destination rectangle (5,3)-(9,7) is outside the destination (0,0)-(8,6)"},
		{"flip into a texture without the usage", gpu3d.TextureCopy{Src: rgba, Dst: sampled, SrcRect: all, FlipY: true}, "metal: TextureCopy.Dst has no UsageRenderTarget"},
		{"swap into a texture without the usage", gpu3d.TextureCopy{Src: rgba, Dst: bgraSampled, SrcRect: all}, "metal: TextureCopy.Dst has no UsageRenderTarget"},
		{"flip from a texture without the usage", gpu3d.TextureCopy{Src: target, Dst: other, SrcRect: all, FlipY: true}, "metal: TextureCopy.Src has no UsageSampled"},
	} {
		requireError(t, c.name, d.CopyTexture(c.copy), c.want)
	}
	// No refused copy changed a destination.
	if got := readTexture(t, other, all, 32); !bytes.Equal(got, copyImage(8, 6, 1, false)) {
		t.Error("a refused copy changed the destination")
	}
	if got := readTexture(t, sampled, all, 32); !bytes.Equal(got, copyImage(8, 6, 2, false)) {
		t.Error("a refused copy changed the destination without the usage")
	}

	// A copy without a flip between two textures of one byte order needs no usage.
	if err := d.CopyTexture(gpu3d.TextureCopy{Src: sampled, Dst: target, SrcRect: all}); err != nil {
		t.Fatalf("copy without a flip: %v", err)
	}
	if got := readTexture(t, target, all, 32); !bytes.Equal(got, copyImage(8, 6, 2, false)) {
		t.Error("the copy without a flip did not copy the texels")
	}
	if err := d.CopyTexture(gpu3d.TextureCopy{Src: target, Dst: sampled, SrcRect: image.Rect(0, 0, 2, 2), DstOrigin: image.Pt(6, 4)}); err != nil {
		t.Fatalf("copy into a sampled texture: %v", err)
	}
	want := copyImage(8, 6, 2, false)
	for y := range 2 {
		copy(want[4*((4+y)*8+6):], want[4*(y*8):][:8])
	}
	if got := readTexture(t, sampled, all, 32); !bytes.Equal(got, want) {
		t.Error("the copy into a sampled texture did not copy the texels")
	}
}

// TestCopyTextureOrder checks that a copy reads what the commands before it wrote, also a clear that
// waits and the draws of an open render pass, and that the draws after it do not change the copy.
func TestCopyTextureOrder(t *testing.T) {
	d := newTestDevice(t)
	p := mustPipeline(t, d, drawPipelineDesc("draw_fs"))
	tri := newVertexBuffer(t, d, triangleVertices)
	quad := newVertexBuffer(t, d, quadList([3]float32{1, 1, 1}))
	all := image.Rect(0, 0, drawSize, drawSize)
	flipped := func(want func(x, y int) [4]byte) func(x, y int) [4]byte {
		return func(x, y int) [4]byte { return want(x, drawSize-1-y) }
	}
	for _, flip := range []bool{false, true} {
		a, b := newDrawTarget(t, d, gpu3d.FormatRGBA8), newDrawTarget(t, d, gpu3d.FormatRGBA8)
		want := func(f func(x, y int) [4]byte) func(x, y int) [4]byte {
			if flip {
				return flipped(f)
			}
			return f
		}
		// The clear of the source waits when the copy comes.
		clearTexture(t, a, [4]float32{1, 0, 0, 1})
		if err := d.CopyTexture(gpu3d.TextureCopy{Src: a, Dst: b, SrcRect: all, FlipY: flip}); err != nil {
			t.Fatal(err)
		}
		requireImage(t, "copy of a cleared texture", readAll(t, b), uniform([4]byte{255, 0, 0, 255}), 0)

		// The pass of the triangle is open when the copy comes, and a draw follows the copy.
		clearTexture(t, a, drawClear)
		mustDraw(t, d, baseCall(a, p, triangleBindings(tri), 3))
		if err := d.CopyTexture(gpu3d.TextureCopy{Src: a, Dst: b, SrcRect: all, FlipY: flip}); err != nil {
			t.Fatal(err)
		}
		mustDraw(t, d, baseCall(a, p, triangleBindings(quad), 6))
		requireImage(t, "copy of a draw", readAll(t, b), want(triangleWant(false)), 2)
		requireImage(t, "source after the next draw", readAll(t, a), uniform(white), 0)

		// A copy into a part of a cleared destination keeps the clear around the part, and a draw into
		// the destination after the copy lies over it.
		clearTexture(t, b, [4]float32{0, 0, 1, 1})
		part := image.Rect(8, 8, 40, 24)
		if err := d.CopyTexture(gpu3d.TextureCopy{Src: a, Dst: b, SrcRect: part, DstOrigin: image.Pt(16, 32), FlipY: flip}); err != nil {
			t.Fatal(err)
		}
		c := baseCall(b, p, triangleBindings(tri), 3)
		mustDraw(t, d, c)
		requireImage(t, "copy into a cleared texture", readAll(t, b), func(x, y int) [4]byte {
			if _, inside := triangleColor(x, y); inside {
				return triangleWant(false)(x, y)
			}
			if image.Pt(x, y).In(image.Rect(16, 32, 48, 48)) {
				return white
			}
			return [4]byte{0, 0, 255, 255}
		}, 2)
	}
}

func TestCopyMap(t *testing.T) {
	for _, c := range []struct {
		copy gpu3d.TextureCopy
		want [3]int32
	}{
		{gpu3d.TextureCopy{SrcRect: image.Rect(0, 0, 4, 4)}, [3]int32{0, 0, 1}},
		{gpu3d.TextureCopy{SrcRect: image.Rect(3, 5, 9, 8), DstOrigin: image.Pt(1, 2)}, [3]int32{2, 3, 1}},
		{gpu3d.TextureCopy{SrcRect: image.Rect(3, 5, 9, 8), DstOrigin: image.Pt(10, 20)}, [3]int32{-7, -15, 1}},
		// With a flip, the first row of the destination rectangle reads the last row of the source one.
		{gpu3d.TextureCopy{SrcRect: image.Rect(3, 5, 9, 8), DstOrigin: image.Pt(1, 2), FlipY: true}, [3]int32{2, 9, -1}},
		{gpu3d.TextureCopy{SrcRect: image.Rect(0, 0, 4, 4), FlipY: true}, [3]int32{0, 3, -1}},
	} {
		b := copyMap(c.copy)
		var got [3]int32
		for i := range got {
			got[i] = int32(uint32(b[4*i]) | uint32(b[4*i+1])<<8 | uint32(b[4*i+2])<<16 | uint32(b[4*i+3])<<24)
		}
		if got != c.want {
			t.Errorf("copyMap(%+v) = %v, want %v", c.copy, got, c.want)
		}
	}
}
