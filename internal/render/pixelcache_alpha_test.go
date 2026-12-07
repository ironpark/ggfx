// Copyright 2026 The Ebitengine Authors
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

package render_test

import (
	"bytes"
	"image"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

func readA8(t *testing.T, img *render.Image, r image.Rectangle) []byte {
	t.Helper()
	pix := make([]byte, r.Dx()*r.Dy())
	ok, err := img.ReadPixelsForTesting(pix, r)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	return pix
}

// TestA8Dots writes single alpha pixels, which are kept as dots and drawn to the GPU when the
// image is used.
func TestA8Dots(t *testing.T) {
	const w, h = 8, 8
	img := render.NewImageWithFormat(w, h, atlas.ImageTypeRegular, graphicsdriver.PixelFormatA8)
	defer img.Deallocate()
	if img.Format() != graphicsdriver.PixelFormatA8 {
		t.Fatalf("Format(): got %s", img.Format())
	}

	img.WritePixels(make([]byte, w*h), image.Rect(0, 0, w, h))
	dots := map[image.Point]byte{{1, 1}: 0x10, {3, 2}: 0x80, {7, 7}: 0xff}
	for p, a := range dots {
		img.WritePixels([]byte{a}, image.Rect(p.X, p.Y, p.X+1, p.Y+1))
	}
	// A dot reads back from the cache.
	if got := readA8(t, img, image.Rect(3, 2, 4, 3)); got[0] != 0x80 {
		t.Errorf("dot (3, 2): got %#x, want 0x80", got[0])
	}

	// Drawing from the image draws the dots to the GPU first.
	dst := render.NewImageWithFormat(w, h, atlas.ImageTypeRegular, graphicsdriver.PixelFormatA8)
	defer dst.Deallocate()
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 1, 1, 1, 1)
	r := image.Rect(0, 0, w, h)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*render.Image{img}, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, r, [graphics.ShaderSrcImageCount]image.Rectangle{r}, atlas.NearestFilterShader(), nil, true)

	want := make([]byte, w*h)
	for p, a := range dots {
		want[p.Y*w+p.X] = a
	}
	if got := readA8(t, dst, r); !bytes.Equal(got, want) {
		t.Errorf("drawn: got %v, want %v", got, want)
	}
	if got := readA8(t, img, r); !bytes.Equal(got, want) {
		t.Errorf("source: got %v, want %v", got, want)
	}
}

// TestA8Tiles reads and writes a part of an alpha image large enough to be cached in tiles.
func TestA8Tiles(t *testing.T) {
	// An A8 image is tiled from 4 times as many pixels as an RGBA one.
	const width = 2048
	height := render.MaxPixelsCacheSize/width + 1
	img := render.NewImageWithFormat(width, height, atlas.ImageTypeUnmanaged, graphicsdriver.PixelFormatA8)
	defer img.Deallocate()

	pix := make([]byte, width*height)
	for i := range pix {
		pix[i] = byte(i % 251)
	}
	img.WritePixels(pix, image.Rect(0, 0, width, height))

	r := image.Rect(250, height-10, 270, height)
	got := readA8(t, img, r)
	for j := range r.Dy() {
		for i := range r.Dx() {
			x, y := r.Min.X+i, r.Min.Y+j
			if want := pix[y*width+x]; got[j*r.Dx()+i] != want {
				t.Fatalf("(%d, %d): got %d, want %d", x, y, got[j*r.Dx()+i], want)
			}
		}
	}

	// A write to a cached tile updates the cache.
	img.WritePixels([]byte{1, 2}, image.Rect(255, height-1, 257, height))
	if got := readA8(t, img, image.Rect(255, height-1, 257, height)); !bytes.Equal(got, []byte{1, 2}) {
		t.Errorf("after a write: got %v, want [1 2]", got)
	}
}

// TestA8PixelCacheSweepAndPartialWrite verifies that clean A8 (bpp == 1) tiles are reclaimed by
// Trim while dirty A8 tiles and pending dots survive Trim, partial WritePixels, and re-reads.
func TestA8PixelCacheSweepAndPartialWrite(t *testing.T) {
	trimOutsideFrame := func() {
		t.Helper()
		if err := render.EndFrame(); err != nil {
			t.Fatalf("EndFrame: %v", err)
		}
		if err := render.Trim(); err != nil {
			t.Fatalf("Trim: %v", err)
		}
		if err := render.BeginFrame(); err != nil {
			t.Fatalf("BeginFrame: %v", err)
		}
	}

	const w, h = 16, 16
	img := render.NewImageWithFormat(w, h, atlas.ImageTypeRegular, graphicsdriver.PixelFormatA8)
	defer img.Deallocate()

	initPix := make([]byte, w*h)
	for i := range initPix {
		initPix[i] = byte(10 + i%200)
	}
	img.WritePixels(initPix, image.Rect(0, 0, w, h))

	// Pure read creates a clean A8 tile and registers it for idle sweep / Trim.
	if got := img.ReadPixel(3, 4); got[0] != initPix[4*w+3] {
		t.Fatalf("pure ReadPixel(3, 4) = %#x, want %#x", got[0], initPix[4*w+3])
	}
	if img.CachedPixelsSizeForTesting() != w*h {
		t.Fatalf("expected %d cached bytes for A8 image, got %d", w*h, img.CachedPixelsSizeForTesting())
	}

	// Trim must reclaim the clean A8 tile, and subsequent re-read must return exact alpha values.
	trimOutsideFrame()
	if got := img.CachedPixelsSizeForTesting(); got != 0 {
		t.Fatalf("expected 0 cached bytes after Trim on clean A8 tile, got %d", got)
	}
	if got := readA8(t, img, image.Rect(0, 0, w, h)); !bytes.Equal(got, initPix) {
		t.Fatalf("A8 pixels mismatch after clean tile sweep and re-read")
	}

	// Dirty the tile via WritePixel + partial WritePixels; Trim must NOT drop it.
	img.WritePixel(1, 1, [4]byte{0xfe})
	initPix[1*w+1] = 0xfe
	img.WritePixels([]byte{0x12, 0x34, 0x56, 0x78}, image.Rect(4, 4, 6, 6))
	initPix[4*w+4], initPix[4*w+5], initPix[5*w+4], initPix[5*w+5] = 0x12, 0x34, 0x56, 0x78

	trimOutsideFrame()
	if got := img.CachedPixelsSizeForTesting(); got != w*h {
		t.Fatalf("dirty A8 tile must survive Trim: got %d cached bytes, want %d", got, w*h)
	}

	// Draw from img to write back the dirty tile (dirty -> clean), then Trim must reclaim it.
	dst := render.NewImageWithFormat(w, h, atlas.ImageTypeRegular, graphicsdriver.PixelFormatA8)
	defer dst.Deallocate()
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 1, 1, 1, 1)
	r := image.Rect(0, 0, w, h)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*render.Image{img}, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, r, [graphics.ShaderSrcImageCount]image.Rectangle{r}, atlas.NearestFilterShader(), nil, true)

	trimOutsideFrame()
	if got := img.CachedPixelsSizeForTesting(); got != 0 {
		t.Fatalf("clean A8 tile after writeBack must be reclaimed by Trim: got %d", got)
	}

	if got := readA8(t, img, r); !bytes.Equal(got, initPix) {
		t.Fatalf("A8 source pixels corrupted after dirty->clean->Trim->re-read")
	}
	if got := readA8(t, dst, r); !bytes.Equal(got, initPix) {
		t.Fatalf("A8 drawn pixels corrupted after dirty writeBack")
	}
}
