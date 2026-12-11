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

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
	"github.com/ironpark/ggfx/internal/shader"
)

// pixelModel is what an image's pixels should be, row by row from the top, bpp bytes each.
type pixelModel struct {
	w, h, bpp int
	pix       []byte
}

func (m *pixelModel) write(r image.Rectangle, src []byte) {
	n := r.Dx() * m.bpp
	for y := r.Min.Y; y < r.Max.Y; y++ {
		copy(m.pix[(y*m.w+r.Min.X)*m.bpp:], src[(y-r.Min.Y)*n:(y-r.Min.Y+1)*n])
	}
}

// patternPixels returns distinct bytes for a region of n bytes, seeded so that regions differ.
func patternPixels(n, seed int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7 + seed*31 + 1)
	}
	return p
}

func readAll(t *testing.T, img graphicsdriver.Image, w, h, bpp int) []byte {
	t.Helper()
	got := make([]byte, w*h*bpp)
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, w, h)}}); err != nil {
		t.Fatal(err)
	}
	return got
}

func comparePixels(t *testing.T, got []byte, m *pixelModel) {
	t.Helper()
	var bad int
	for y := range m.h {
		for x := range m.w {
			o := (y*m.w + x) * m.bpp
			if !bytes.Equal(got[o:o+m.bpp], m.pix[o:o+m.bpp]) {
				if bad < 8 {
					t.Errorf("pixel (%d, %d) = %v, want %v", x, y, got[o:o+m.bpp], m.pix[o:o+m.bpp])
				}
				bad++
			}
		}
	}
	if bad > 0 {
		t.Errorf("%d of %d pixels differ", bad, m.w*m.h)
	}
}

// TestWritePixelsRegions checks that uploads land exactly in their regions, at non-zero origins of
// a non-square image, with odd widths whose rows are not 16-byte multiples, several regions to a
// call and a guard around each that must stay as it was.
func TestWritePixelsRegions(t *testing.T) {
	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		t.Run(format.String(), func(t *testing.T) {
			g := newTestGraphics(t)
			if !g.SupportsPixelFormat(format) {
				t.Skipf("%s is not supported", format)
			}
			if err := g.Begin(); err != nil {
				t.Fatal(err)
			}
			defer g.End(graphicsdriver.FlushModeEndFrame)

			const w, h = 37, 23
			img, err := g.NewImage(w, h, format)
			if err != nil {
				t.Fatal(err)
			}
			defer img.Dispose()
			bpp := format.BytesPerPixel()
			m := &pixelModel{w: w, h: h, bpp: bpp, pix: make([]byte, w*h*bpp)}

			all := image.Rect(0, 0, w, h)
			guard := patternPixels(w*h*bpp, 0)
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: guard, Region: all}}); err != nil {
				t.Fatal(err)
			}
			m.write(all, guard)

			calls := [][]image.Rectangle{
				{image.Rect(1, 2, 2, 3), image.Rect(3, 5, 6, 9), image.Rect(30, 1, 35, 4)},
				{image.Rect(7, 11, 10, 22)},
				{image.Rect(36, 22, 37, 23), image.Rect(0, 0, 0, 0), image.Rect(11, 13, 24, 14), image.Rect(0, 17, 5, 22)},
			}
			for i, rects := range calls {
				args := make([]graphicsdriver.PixelsArgs, len(rects))
				for j, r := range rects {
					args[j] = graphicsdriver.PixelsArgs{Pixels: patternPixels(r.Dx()*r.Dy()*bpp, 10*i+j+1), Region: r}
					m.write(r, args[j].Pixels)
				}
				if err := img.WritePixels(args); err != nil {
					t.Fatal(err)
				}
			}
			comparePixels(t, readAll(t, img, w, h, bpp), m)
		})
	}
}

// TestWritePixelsWholeTexture checks an upload that covers the whole texture, which the render
// pass does not load, and that every byte value survives the trip through the shader unchanged.
func TestWritePixelsWholeTexture(t *testing.T) {
	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		t.Run(format.String(), func(t *testing.T) {
			g := newTestGraphics(t)
			if !g.SupportsPixelFormat(format) {
				t.Skipf("%s is not supported", format)
			}
			if err := g.Begin(); err != nil {
				t.Fatal(err)
			}
			defer g.End(graphicsdriver.FlushModeEndFrame)

			const w, h = 32, 32
			if graphics.InternalImageSize(w) != w || graphics.InternalImageSize(h) != h {
				t.Fatalf("%dx%d is not a whole texture", w, h)
			}
			img, err := g.NewImage(w, h, format)
			if err != nil {
				t.Fatal(err)
			}
			defer img.Dispose()
			bpp := format.BytesPerPixel()
			for pass := range 2 {
				pix := make([]byte, w*h*bpp)
				for i := range pix {
					pix[i] = byte(i + 101*pass)
				}
				if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, w, h)}}); err != nil {
					t.Fatal(err)
				}
				if got := readAll(t, img, w, h, bpp); !bytes.Equal(got, pix) {
					t.Errorf("pass %d: read back differs from what was written", pass)
				}
			}
		})
	}
}

// TestWritePixelsOrdersWithDraws checks that an upload lands after the draws before it and
// before the draws after it, into the same image.
func TestWritePixelsOrdersWithDraws(t *testing.T) {
	g := newTestGraphics(t)
	prog, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return vec4f(0.0, 1.0, 0.0, 1.0); }`))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	defer g.End(graphicsdriver.FlushModeEndFrame)

	const w, h = 16, 16
	dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Dispose()
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Dispose()
	vs, is := fullQuadVertices(w, h)
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	u := makeInternalUniforms(prog, w, h)
	drawGreen := func(r image.Rectangle) {
		t.Helper()
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: r, IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
			t.Fatal(err)
		}
	}

	green := []byte{0, 255, 0, 255}
	red := []byte{255, 0, 0, 255}
	m := &pixelModel{w: w, h: h, bpp: 4, pix: make([]byte, 4*w*h)}
	fill := func(r image.Rectangle, c []byte) []byte {
		p := bytes.Repeat(c, r.Dx()*r.Dy())
		m.write(r, p)
		return p
	}

	drawGreen(image.Rect(0, 0, w, h))
	fill(image.Rect(0, 0, w, h), green)
	up := image.Rect(2, 2, 10, 10)
	if err := dst.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: fill(up, red), Region: up}}); err != nil {
		t.Fatal(err)
	}
	drawGreen(image.Rect(0, 0, 4, h))
	fill(image.Rect(0, 0, 4, h), green)

	comparePixels(t, readAll(t, dst, w, h, 4), m)
}

// TestKeptCopyBGRA checks the copy of the last frame into a kept drawable of the swap chain's
// format: all of it for a drawable of unknown content, only what the last frame changed for the
// one that holds the frame before, with what lies outside untouched.
func TestKeptCopyBGRA(t *testing.T) {
	g := newTestGraphics(t)
	const w, h = 24, 20
	mkTex := func(seed int) (mtl.Texture, []byte) {
		t.Helper()
		tex := g.device.NewTextureWithDescriptor(mtl.TextureDescriptor{
			TextureType: mtl.TextureType2D,
			PixelFormat: mtl.PixelFormatBGRA8UNorm,
			Width:       w,
			Height:      h,
			StorageMode: textureStorageMode(g.device),
			Usage:       mtl.TextureUsageRenderTarget | mtl.TextureUsageShaderRead,
		})
		if tex == (mtl.Texture{}) {
			t.Fatal("NewTextureWithDescriptor failed")
		}
		pix := patternPixels(4*w*h, seed)
		if err := tex.ReplaceRegion(mtl.RegionMake2D(0, 0, w, h), 0, pix, 4*w); err != nil {
			t.Fatal(err)
		}
		return tex, pix
	}
	read := func(tex mtl.Texture) []byte {
		t.Helper()
		img := &Image{graphics: g, width: w, height: h, format: graphicsdriver.PixelFormatRGBA8, texture: tex}
		return readAll(t, img, w, h, 4)
	}

	last, lastPix := mkTex(1)
	defer last.Release()
	full, fullPix := mkTex(2)
	defer full.Release()
	partial, partialPix := mkTex(3)
	defer partial.Release()

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	defer g.End(graphicsdriver.FlushModeEndFrame)

	s := &Surface{graphics: g}
	defer func() {
		s.mu.Lock()
		s.forgetLastLocked()
		s.mu.Unlock()
	}()
	s.presented(last)

	damage := []image.Rectangle{image.Rect(0, 0, 3, 2), image.Rect(5, 7, 17, 8), image.Rect(20, 15, 30, 30)}
	for _, tc := range []struct {
		name     string
		tex      mtl.Texture
		pix      []byte
		previous bool
		copied   []image.Rectangle
	}{
		{name: "full", tex: full, pix: fullPix, copied: []image.Rectangle{image.Rect(0, 0, w, h)}},
		{name: "partial", tex: partial, pix: partialPix, previous: true, copied: damage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.mu.Lock()
			s.lastDamage = damage
			s.mu.Unlock()
			if !s.Kept() {
				t.Fatal("Kept() = false, want true")
			}
			if !s.startFrom(tc.tex, tc.previous) {
				t.Fatal("startFrom = false, want true")
			}
			if g.cbErr != nil {
				t.Fatal(g.cbErr)
			}
			m := &pixelModel{w: w, h: h, bpp: 4, pix: bytes.Clone(tc.pix)}
			for _, r := range tc.copied {
				r = r.Intersect(image.Rect(0, 0, w, h))
				for y := r.Min.Y; y < r.Max.Y; y++ {
					o := 4 * (y*w + r.Min.X)
					copy(m.pix[o:o+4*r.Dx()], lastPix[o:o+4*r.Dx()])
				}
			}
			comparePixels(t, read(tc.tex), m)
		})
	}
}

// TestWritePixelsInterleavedImages checks uploads to several images, each its own render pass,
// interleaved in one command buffer.
func TestWritePixelsInterleavedImages(t *testing.T) {
	g := newTestGraphics(t)
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	defer g.End(graphicsdriver.FlushModeEndFrame)

	const n, w, h = 4, 9, 5
	var imgs [n]graphicsdriver.Image
	var models [n]*pixelModel
	for k := range imgs {
		img, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer img.Dispose()
		imgs[k] = img
		models[k] = &pixelModel{w: w, h: h, bpp: 4, pix: make([]byte, 4*w*h)}
	}
	for row := range h {
		for k, img := range imgs {
			r := image.Rect(0, row, w, row+1)
			p := patternPixels(4*w, 100*k+row)
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: p, Region: r}}); err != nil {
				t.Fatal(err)
			}
			models[k].write(r, p)
		}
	}
	for k, img := range imgs {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			comparePixels(t, readAll(t, img, w, h, 4), models[k])
		})
	}
}

// TestReadPixelsRegions checks reading regions back from a texture whose pixels the CPU wrote,
// several to a call, with odd widths and empty ones among them.
func TestReadPixelsRegions(t *testing.T) {
	for _, tc := range []struct {
		format graphicsdriver.PixelFormat
		pix    mtl.PixelFormat
	}{
		{graphicsdriver.PixelFormatRGBA8, mtl.PixelFormatRGBA8UNorm},
		{graphicsdriver.PixelFormatA8, mtl.PixelFormatR8UNorm},
	} {
		t.Run(tc.format.String(), func(t *testing.T) {
			g := newTestGraphics(t)
			if !g.device.HasUnifiedMemory {
				t.Skip("the CPU writes the texture directly only with unified memory")
			}
			const w, h = 29, 19
			bpp := tc.format.BytesPerPixel()
			tex := g.device.NewTextureWithDescriptor(mtl.TextureDescriptor{
				TextureType: mtl.TextureType2D,
				PixelFormat: tc.pix,
				Width:       w,
				Height:      h,
				StorageMode: mtl.StorageModeShared,
				Usage:       mtl.TextureUsageShaderRead | mtl.TextureUsageRenderTarget,
			})
			if tex == (mtl.Texture{}) {
				t.Fatal("NewTextureWithDescriptor failed")
			}
			defer tex.Release()
			m := &pixelModel{w: w, h: h, bpp: bpp, pix: patternPixels(w*h*bpp, 5)}
			if err := tex.ReplaceRegion(mtl.RegionMake2D(0, 0, w, h), 0, m.pix, w*bpp); err != nil {
				t.Fatal(err)
			}
			img := &Image{graphics: g, width: w, height: h, format: tc.format, texture: tex}

			rects := []image.Rectangle{
				image.Rect(3, 4, 4, 5),
				image.Rect(0, 0, 0, 0),
				image.Rect(20, 2, 29, 9),
				image.Rect(0, 0, 5, 3),
				image.Rect(7, 10, 18, 19),
				image.Rect(28, 18, 29, 19),
			}
			args := make([]graphicsdriver.PixelsArgs, len(rects))
			for k, r := range rects {
				args[k] = graphicsdriver.PixelsArgs{Pixels: make([]byte, r.Dx()*r.Dy()*bpp), Region: r}
			}
			if err := img.ReadPixels(args); err != nil {
				t.Fatal(err)
			}
			for k, r := range rects {
				want := make([]byte, 0, r.Dx()*r.Dy()*bpp)
				for y := r.Min.Y; y < r.Max.Y; y++ {
					want = append(want, m.pix[(y*w+r.Min.X)*bpp:(y*w+r.Max.X)*bpp]...)
				}
				if !bytes.Equal(args[k].Pixels, want) {
					t.Errorf("region %v = %v, want %v", r, args[k].Pixels, want)
				}
			}
			comparePixels(t, readAll(t, img, w, h, bpp), m)
		})
	}
}
