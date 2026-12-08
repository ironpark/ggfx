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

package directx

import (
	"image"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/gpu3d"
)

// copyUsage is the usage of each texture of the copy tests.
const copyUsage = gpu3d.UsageRenderTarget | gpu3d.UsageSampled

// copyFill is the RGBA color of each destination texel before a copy.
var copyFill = [4]byte{30, 60, 90, 120}

// copySource is the RGBA color of source texel (x, y). The four channels differ for each texel, so a
// copy from a wrong row, a wrong column, or a wrong channel gives a wrong byte.
func copySource(x, y int) [4]byte {
	return [4]byte{byte(4 * x), byte(4 * y), byte(7*x + 3*y), byte(255 - 2*x - y)}
}

// bgraFormat reports whether the bytes of f are in B, G, R, A order.
func bgraFormat(f gpu3d.Format) bool {
	return f == gpu3d.FormatBGRA8 || f == gpu3d.FormatBGRX8
}

// storedTexel returns the bytes of the RGBA color c in a texel of format f. Read returns 255 in the X
// byte of an X format.
func storedTexel(f gpu3d.Format, c [4]byte) [4]byte {
	if unusedAlpha(f) {
		c[3] = 255
	}
	if bgraFormat(f) {
		c[0], c[2] = c[2], c[0]
	}
	return c
}

// newCopyTexture creates a 64 x 64 texture of format f with copyUsage. Each texel holds color(x, y)
// in the byte order of f.
func newCopyTexture(t *testing.T, d *Device3D, f gpu3d.Format, color func(x, y int) [4]byte) *texture3D {
	t.Helper()

	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: f, Usage: copyUsage})
	p := make([]byte, 4*drawSize*drawSize)
	for y := range drawSize {
		for x := range drawSize {
			c := color(x, y)
			if bgraFormat(f) {
				c[0], c[2] = c[2], c[0]
			}
			copy(p[4*(y*drawSize+x):], c[:])
		}
	}
	if err := tex.Update(image.Rect(0, 0, drawSize, drawSize), p, 4*drawSize); err != nil {
		t.Fatalf("Update: %v", err)
	}
	return tex
}

// copiedImage returns the read of a destination of format f after the copy c: the source color inside
// the destination rectangle, and copyFill outside it.
func copiedImage(f gpu3d.Format, c gpu3d.TextureCopy) func(x, y int) [4]byte {
	dst := c.DstRect()
	return func(x, y int) [4]byte {
		if !image.Pt(x, y).In(dst) {
			return storedTexel(f, copyFill)
		}
		sx := c.SrcRect.Min.X + x - dst.Min.X
		sy := c.SrcRect.Min.Y + y - dst.Min.Y
		if c.FlipY {
			sy = c.SrcRect.Max.Y - 1 - (y - dst.Min.Y)
		}
		return storedTexel(f, copySource(sx, sy))
	}
}

// fillColor returns copyFill for each texel.
func fillColor(_, _ int) [4]byte { return copyFill }

// runCopy copies the rectangle r of a new texture of format src to the origin at of a new texture of
// format dst. The read of the destination must equal copiedImage.
func runCopy(t *testing.T, d *Device3D, src, dst gpu3d.Format, r image.Rectangle, at image.Point, flip bool) {
	t.Helper()

	s := newCopyTexture(t, d, src, copySource)
	o := newCopyTexture(t, d, dst, fillColor)
	c := gpu3d.TextureCopy{Src: s, Dst: o, SrcRect: r, DstOrigin: at, FlipY: flip}
	if err := d.CopyTexture(c); err != nil {
		t.Fatalf("CopyTexture: %v", err)
	}
	requireImage(t, "destination", readAll(t, o), copiedImage(dst, c), 0)
}

// TestDevice3DCopyTexture copies the box of the scene copysub, and a box at the far corners, between the
// 8-bit formats. A copy in one format group uses CopySubresourceRegion. A flip or a swap of R and B
// uses the built-in draw. Each destination texel must equal its source texel.
func TestDevice3DCopyTexture(t *testing.T) {
	cases := []struct {
		name     string
		src, dst gpu3d.Format
		flip     bool
	}{
		{"RGBA8", gpu3d.FormatRGBA8, gpu3d.FormatRGBA8, false},
		{"BGRA8", gpu3d.FormatBGRA8, gpu3d.FormatBGRA8, false},
		{"RGBA8 into RGBX8", gpu3d.FormatRGBA8, gpu3d.FormatRGBX8, false},
		{"BGRX8 into BGRX8", gpu3d.FormatBGRX8, gpu3d.FormatBGRX8, false},
		{"flip", gpu3d.FormatRGBA8, gpu3d.FormatRGBA8, true},
		{"swap", gpu3d.FormatBGRA8, gpu3d.FormatRGBA8, false},
		{"swap the other way", gpu3d.FormatRGBA8, gpu3d.FormatBGRA8, false},
		{"swap and flip", gpu3d.FormatBGRA8, gpu3d.FormatRGBA8, true},
		{"swap into BGRX8", gpu3d.FormatRGBA8, gpu3d.FormatBGRX8, false},
		{"flip into RGBX8", gpu3d.FormatRGBA8, gpu3d.FormatRGBX8, true},
	}
	boxes := []struct {
		name string
		r    image.Rectangle
		at   image.Point
	}{
		{"copysub box", image.Rect(12, 16, 36, 36), image.Pt(8, 4)},
		{"far corners", image.Rect(0, 0, 21, 13), image.Pt(43, 51)},
		{"one texel", image.Rect(63, 63, 64, 64), image.Pt(0, 0)},
	}
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, c := range cases {
			for _, b := range boxes {
				t.Run(c.name+"/"+b.name, func(t *testing.T) {
					runCopy(t, d, c.src, c.dst, b.r, b.at, c.flip)
				})
			}
		}
	})
}

// TestDevice3DCopyTextureErrors refuses each copy that the device cannot run, with the reason. The
// destination keeps its texels, and a valid copy after the refusals runs.
func TestDevice3DCopyTextureErrors(t *testing.T) {
	d := newTestDevice3D(t)
	t.Cleanup(d.Close)
	other := newTestDevice3D(t)
	t.Cleanup(other.Close)

	src := newCopyTexture(t, d, gpu3d.FormatRGBA8, copySource)
	dst := newCopyTexture(t, d, gpu3d.FormatRGBA8, fillColor)
	xsrc := newCopyTexture(t, d, gpu3d.FormatRGBX8, copySource)
	r8 := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatR8, Usage: copyUsage})
	depth := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatD24S8,
		Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled})
	sampledOnly := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8,
		Usage: gpu3d.UsageSampled})
	targetOnly := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatBGRA8,
		Usage: gpu3d.UsageRenderTarget})
	foreign := newCopyTexture(t, other, gpu3d.FormatRGBA8, copySource)
	closed := newCopyTexture(t, d, gpu3d.FormatRGBA8, copySource)
	closed.Close()
	small := mustTexture(t, d, gpu3d.TextureDesc{Width: 16, Height: 8, Format: gpu3d.FormatRGBA8, Usage: copyUsage})

	box := image.Rect(12, 16, 36, 36)
	cases := []struct {
		name string
		c    gpu3d.TextureCopy
		text string
	}{
		{"nil source", gpu3d.TextureCopy{Dst: dst, SrcRect: box}, "gpu3d: TextureCopy.Src is nil"},
		{"one texture", gpu3d.TextureCopy{Src: dst, Dst: dst, SrcRect: box}, "TextureCopy.Dst is TextureCopy.Src"},
		{"source outside", gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(50, 0, 70, 8)},
			"directx: TextureCopy.SrcRect (50,0)-(70,8) is outside the source (0,0)-(64,64)"},
		{"destination outside", gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: box, DstOrigin: image.Pt(60, 60)},
			"directx: the destination rectangle (60,60)-(84,80) is outside the destination (0,0)-(64,64)"},
		{"destination smaller", gpu3d.TextureCopy{Src: src, Dst: small, SrcRect: image.Rect(0, 0, 16, 9)},
			"directx: the destination rectangle (0,0)-(16,9) is outside the destination (0,0)-(16,8)"},
		{"X into A", gpu3d.TextureCopy{Src: xsrc, Dst: dst, SrcRect: box}, "writes alpha from an unused byte"},
		{"R8 into RGBA8", gpu3d.TextureCopy{Src: r8, Dst: dst, SrcRect: box}, "is not supported"},
		{"depth source", gpu3d.TextureCopy{Src: depth, Dst: dst, SrcRect: box}, "copy source format 12 is not a color format"},
		{"foreign source", gpu3d.TextureCopy{Src: foreign, Dst: dst, SrcRect: box},
			"directx: TextureCopy.Src is not an open texture of this device"},
		{"closed source", gpu3d.TextureCopy{Src: closed, Dst: dst, SrcRect: box},
			"directx: TextureCopy.Src is not an open texture of this device"},
		{"flip into a sampled texture", gpu3d.TextureCopy{Src: src, Dst: sampledOnly, SrcRect: box, FlipY: true},
			"directx: TextureCopy.Dst has no UsageRenderTarget, which a flip or a swap needs"},
		{"swap from a target texture", gpu3d.TextureCopy{Src: targetOnly, Dst: dst, SrcRect: box},
			"directx: TextureCopy.Src has no UsageSampled, which a flip or a swap needs"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := d.CopyTexture(c.c)
			if err == nil || !strings.Contains(err.Error(), c.text) {
				t.Fatalf("CopyTexture: error %v, want the text %q", err, c.text)
			}
			requireImage(t, "destination after the refusal", readAll(t, dst), uniform(copyFill), 0)
		})
	}
	ok := gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: box, DstOrigin: image.Pt(8, 4), FlipY: true}
	if err := d.CopyTexture(ok); err != nil {
		t.Fatalf("CopyTexture after the refusals: %v", err)
	}
	requireImage(t, "destination", readAll(t, dst), copiedImage(gpu3d.FormatRGBA8, ok), 0)

	// A copy in one format group needs no view, so a sampled texture can be its destination.
	direct := gpu3d.TextureCopy{Src: src, Dst: sampledOnly, SrcRect: box}
	if err := d.CopyTexture(direct); err != nil {
		t.Fatalf("CopyTexture into a sampled texture: %v", err)
	}
}

// TestDevice3DCopyUnbinds runs a copy with the built-in draw. The copy leaves no render target, no
// shader resource, and no constant buffer bound in the pixel stage.
func TestDevice3DCopyUnbinds(t *testing.T) {
	d := newTestDevice3D(t)
	t.Cleanup(d.Close)
	runCopy(t, d, gpu3d.FormatBGRA8, gpu3d.FormatRGBA8, image.Rect(12, 16, 36, 36), image.Pt(8, 4), true)
	if rtv := boundRenderTarget(d); rtv != nil {
		t.Error("a render target stays bound after the copy")
	}
	if v := boundShaderResource(d, false); v != nil {
		t.Error("a shader resource stays bound in the pixel stage after the copy")
	}
	if cb := boundPixelConstants(d); cb != nil {
		t.Error("a constant buffer stays bound in the pixel stage after the copy")
	}
}

// TestDevice3DCopyShaders compiles the shaders of the built-in draw at the first flip or swap, and not
// for a copy in one format group. releaseCaches releases them, and the next flip compiles them again.
func TestDevice3DCopyShaders(t *testing.T) {
	d := newTestDevice3D(t)
	t.Cleanup(d.Close)
	box, at := image.Rect(12, 16, 36, 36), image.Pt(8, 4)

	runCopy(t, d, gpu3d.FormatRGBA8, gpu3d.FormatRGBX8, box, at, false)
	if d.copyShaders.vs != nil || d.copyShaders.ps != nil {
		t.Fatal("a copy in one format group compiled the shaders of the built-in draw")
	}
	runCopy(t, d, gpu3d.FormatRGBA8, gpu3d.FormatRGBA8, box, at, true)
	if d.copyShaders.vs == nil || d.copyShaders.ps == nil {
		t.Fatal("a flip did not compile the shaders of the built-in draw")
	}
	d.releaseCaches()
	if d.copyShaders.vs != nil || d.copyShaders.ps != nil {
		t.Fatal("releaseCaches kept the shaders of the built-in draw")
	}
	runCopy(t, d, gpu3d.FormatBGRA8, gpu3d.FormatRGBA8, box, at, true)
	if d.copyShaders.vs == nil || d.copyShaders.ps == nil {
		t.Fatal("the flip after releaseCaches did not compile the shaders again")
	}
}
