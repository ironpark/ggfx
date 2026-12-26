// Copyright 2018 The Ebiten Authors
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

package atlas_test

import (
	"bytes"
	"image"
	"image/color"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/render"
	t "github.com/ironpark/ggfx/internal/testing"
)

const (
	minSourceImageSizeForTesting      = 1024
	minDestinationImageSizeForTesting = 256
	maxImageSizeForTesting            = 4096
)

func TestMain(m *testing.M) {
	atlas.SetImageSizeForTesting(minSourceImageSizeForTesting, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()
	t.MainInFrame(m)
}

func quadVertices(sw, sh, x, y int, scalex float32) []float32 {
	dx0 := float32(x)
	dy0 := float32(y)
	dx1 := float32(x) + float32(sw)*scalex
	dy1 := float32(y) + float32(sh)
	var sx0 float32
	var sy0 float32
	sx1 := float32(sw)
	sy1 := float32(sh)
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, dx0, dy0, dx1, dy1, sx0, sy0, sx1, sy1, 1, 1, 1, 1)
	return vs
}

const bigSize = 513

func TestEnsureIsolatedFromSourceBackend(t *testing.T) {
	// Create img1 and img2 with this size so that the next images are allocated
	// with non-upper-left location.
	img1 := atlas.NewImage(bigSize, 100, atlas.ImageTypeRegular)
	defer img1.Deallocate()
	// Ensure img1's region is allocated. The images below, img5 included, must be on its page.
	img1.AllocateOnFirstSourcePageForTesting()
	img1.WritePixels(render.GraphicsDriver(), make([]byte, 4*bigSize*100), image.Rect(0, 0, bigSize, 100))

	img2 := atlas.NewImage(100, bigSize, atlas.ImageTypeRegular)
	defer img2.Deallocate()
	img2.WritePixels(render.GraphicsDriver(), make([]byte, 4*100*bigSize), image.Rect(0, 0, 100, bigSize))

	const size = 32

	img3 := atlas.NewImage(size/2, size/2, atlas.ImageTypeRegular)
	defer img3.Deallocate()
	img3.WritePixels(render.GraphicsDriver(), make([]byte, (size/2)*(size/2)*4), image.Rect(0, 0, size/2, size/2))

	img4 := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer img4.Deallocate()

	img5 := atlas.NewImage(size/2, size/2, atlas.ImageTypeRegular)
	defer img5.Deallocate()

	pix := make([]byte, size*size*4)
	for j := range size {
		for i := range size {
			pix[4*(i+j*size)] = byte(i + j)
			pix[4*(i+j*size)+1] = byte(i + j)
			pix[4*(i+j*size)+2] = byte(i + j)
			pix[4*(i+j*size)+3] = byte(i + j)
		}
	}
	img4.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))

	const (
		dx0 = size / 4
		dy0 = size / 4
		dx1 = size * 3 / 4
		dy1 = size * 3 / 4
	)
	// img4.ensureIsolatedFromSource() should be called.
	vs := quadVertices(size/2, size/2, size/4, size/4, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, size, size)
	sr := image.Rect(0, 0, size/2, size/2)
	img4.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img3}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	if got, want := img4.IsOnSourceBackendForTesting(), false; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	// img5 is not allocated now, but is allocated at DrawTriangles.
	vs = quadVertices(0, 0, size/2, size/2, 1)
	dr = image.Rect(0, 0, size/2, size/2)
	sr = image.Rect(0, 0, size/2, size/2)
	img3.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img5}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	if got, want := img3.IsOnSourceBackendForTesting(), false; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	pix = make([]byte, 4*size*size)
	ok, err := img4.ReadPixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range size {
		for i := range size {
			r := pix[4*(size*j+i)]
			g := pix[4*(size*j+i)+1]
			b := pix[4*(size*j+i)+2]
			a := pix[4*(size*j+i)+3]
			got := color.RGBA{R: r, G: g, B: b, A: a}
			var want color.RGBA
			if i < dx0 || dx1 <= i || j < dy0 || dy1 <= j {
				c := byte(i + j)
				want = color.RGBA{R: c, G: c, B: c, A: c}
			}
			if got != want {
				t.Errorf("at(%d, %d): got: %v, want: %v", i, j, got, want)
			}
		}
	}

	// Check further drawing doesn't cause panic.
	// This bug was fixed by 03dcd948.
	vs = quadVertices(0, 0, size/2, size/2, 1)
	dr = image.Rect(0, 0, size, size)
	sr = image.Rect(0, 0, size/2, size/2)
	img4.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img3}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
}

func TestReputOnSourceBackend(t *testing.T) {
	const size = 16

	img0 := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer img0.Deallocate()
	img0.WritePixels(render.GraphicsDriver(), make([]byte, 4*size*size), image.Rect(0, 0, size, size))

	img1 := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer img1.Deallocate()
	img1.WritePixels(render.GraphicsDriver(), make([]byte, 4*size*size), image.Rect(0, 0, size, size))
	if got, want := img1.IsOnSourceBackendForTesting(), true; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	img2 := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer img2.Deallocate()
	pix := make([]byte, 4*size*size)
	for j := range size {
		for i := range size {
			pix[4*(i+j*size)] = byte(i + j)
			pix[4*(i+j*size)+1] = byte(i + j)
			pix[4*(i+j*size)+2] = byte(i + j)
			pix[4*(i+j*size)+3] = byte(i + j)
		}
	}
	img2.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))

	// Create an unmanaged image. This should always be on a non-source backend.
	img3 := atlas.NewImage(size, size, atlas.ImageTypeUnmanaged)
	defer img3.Deallocate()
	img3.WritePixels(render.GraphicsDriver(), make([]byte, 4*size*size), image.Rect(0, 0, size, size))
	if got, want := img3.IsOnSourceBackendForTesting(), false; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	// Use img1 as a render target.
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, size, size)
	sr := image.Rect(0, 0, size, size)
	// Render onto img1. The count should not matter.
	for range 5 {
		vs := quadVertices(size, size, 0, 0, 1)
		img1.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img2}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		if got, want := img1.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}

	// Use img1 as a render source.
	// Use the doubled count since img1 was on a texture atlas and became an isolated image once.
	// Then, img1 requires longer time to recover to be on a texture atlas again.
	for range atlas.BaseCountToPutOnSourceBackend * 2 {
		atlas.PutImagesOnSourceBackendForTesting()
		vs := quadVertices(size, size, 0, 0, 1)
		img0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img1}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		if got, want := img1.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}
	// Finally, img1 is on a source backend.
	atlas.PutImagesOnSourceBackendForTesting()
	vs := quadVertices(size, size, 0, 0, 1)
	img0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img1}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	if got, want := img1.IsOnSourceBackendForTesting(), true; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	atlas.PutImagesOnSourceBackendForTesting()

	pix = make([]byte, 4*size*size)
	ok, err := img1.ReadPixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range size {
		for i := range size {
			want := color.RGBA{R: byte(i + j), G: byte(i + j), B: byte(i + j), A: byte(i + j)}
			r := pix[4*(size*j+i)]
			g := pix[4*(size*j+i)+1]
			b := pix[4*(size*j+i)+2]
			a := pix[4*(size*j+i)+3]
			got := color.RGBA{R: r, G: g, B: b, A: a}
			if got != want {
				t.Errorf("At(%d, %d): got: %v, want: %v", i, j, got, want)
			}
		}
	}

	vs = quadVertices(size, size, 0, 0, 1)
	img0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img1}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	if got, want := img1.IsOnSourceBackendForTesting(), true; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	pix = make([]byte, 4*size*size)
	ok, err = img1.ReadPixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range size {
		for i := range size {
			want := color.RGBA{R: byte(i + j), G: byte(i + j), B: byte(i + j), A: byte(i + j)}
			r := pix[4*(size*j+i)]
			g := pix[4*(size*j+i)+1]
			b := pix[4*(size*j+i)+2]
			a := pix[4*(size*j+i)+3]
			got := color.RGBA{R: r, G: g, B: b, A: a}
			if got != want {
				t.Errorf("At(%d, %d): got: %v, want: %v", i, j, got, want)
			}
		}
	}

	// Use img1 as a render target again. The count should not matter.
	for range 5 {
		vs := quadVertices(size, size, 0, 0, 1)
		img1.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img2}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		if got, want := img1.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}

	// Use img1 as a render source, but call WritePixels.
	// Now use 4x count as img1 became an isolated image again.
	for range atlas.BaseCountToPutOnSourceBackend * 4 {
		atlas.PutImagesOnSourceBackendForTesting()
		img1.WritePixels(render.GraphicsDriver(), make([]byte, 4*size*size), image.Rect(0, 0, size, size))
		vs := quadVertices(size, size, 0, 0, 1)
		img0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img1}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		if got, want := img1.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}
	atlas.PutImagesOnSourceBackendForTesting()

	// img1 is not on an atlas due to WritePixels.
	vs = quadVertices(size, size, 0, 0, 1)
	img0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img1}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	if got, want := img1.IsOnSourceBackendForTesting(), false; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	// Use img3 as a render source. As img3 is unmanaged, img3 is never on an atlas.
	for range atlas.BaseCountToPutOnSourceBackend * 2 {
		atlas.PutImagesOnSourceBackendForTesting()
		vs := quadVertices(size, size, 0, 0, 1)
		img0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img3}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		if got, want := img3.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}

	runtime.GC()
}

func TestExtend(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	const w0, h0 = 100, 100
	img0 := atlas.NewImage(w0, h0, atlas.ImageTypeRegular)
	defer img0.Deallocate()
	img0.AllocateOnNewSourcePageForTesting()
	if bw, bh := img0.BackendSizeForTesting(); bw != 256 || bh != 256 {
		t.Fatalf("initial isolated source page size = (%d, %d), want (256, 256)", bw, bh)
	}

	p0 := make([]byte, 4*w0*h0)
	for i := range w0 * h0 {
		p0[4*i] = byte(i)
		p0[4*i+1] = byte(i)
		p0[4*i+2] = byte(i)
		p0[4*i+3] = byte(i)
	}
	img0.WritePixels(render.GraphicsDriver(), p0, image.Rect(0, 0, w0, h0))

	const w1, h1 = 257, 100
	img1 := atlas.NewImage(w1, h1, atlas.ImageTypeRegular)
	defer img1.Deallocate()
	img1.AllocateOnBackendOfForTesting(img0)
	if !img0.SharesBackendForTesting(img1) {
		t.Fatalf("expected img1 to extend and share img0's backend")
	}
	if bw, bh := img0.BackendSizeForTesting(); bw < 512 || bh < 256 {
		t.Fatalf("extended source page size = (%d, %d), want >= (512, 256)", bw, bh)
	}

	p1 := make([]byte, 4*w1*h1)
	for i := range w1 * h1 {
		p1[4*i] = byte(i)
		p1[4*i+1] = byte(i)
		p1[4*i+2] = byte(i)
		p1[4*i+3] = byte(i)
	}
	img1.WritePixels(render.GraphicsDriver(), p1, image.Rect(0, 0, w1, h1))

	pix0 := make([]byte, 4*w0*h0)
	ok, err := img0.ReadPixels(render.GraphicsDriver(), pix0, image.Rect(0, 0, w0, h0))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range h0 {
		for i := range w0 {
			r := pix0[4*(w0*j+i)]
			g := pix0[4*(w0*j+i)+1]
			b := pix0[4*(w0*j+i)+2]
			a := pix0[4*(w0*j+i)+3]
			got := color.RGBA{R: r, G: g, B: b, A: a}
			c := byte(i + w0*j)
			want := color.RGBA{R: c, G: c, B: c, A: c}
			if got != want {
				t.Errorf("at(%d, %d): got: %v, want: %v", i, j, got, want)
			}
		}
	}

	pix1 := make([]byte, 4*w1*h1)
	ok, err = img1.ReadPixels(render.GraphicsDriver(), pix1, image.Rect(0, 0, w1, h1))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range h1 {
		for i := range w1 {
			r := pix1[4*(w1*j+i)]
			g := pix1[4*(w1*j+i)+1]
			b := pix1[4*(w1*j+i)+2]
			a := pix1[4*(w1*j+i)+3]
			got := color.RGBA{R: r, G: g, B: b, A: a}
			c := byte(i + w1*j)
			want := color.RGBA{R: c, G: c, B: c, A: c}
			if got != want {
				t.Errorf("at(%d, %d): got: %v, want: %v", i, j, got, want)
			}
		}
	}
}

func TestWritePixelsAfterDrawTriangles(t *testing.T) {
	const w, h = 256, 256
	src := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer src.Deallocate()
	dst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	pix := make([]byte, 4*w*h)
	for i := range w * h {
		pix[4*i] = byte(i)
		pix[4*i+1] = byte(i)
		pix[4*i+2] = byte(i)
		pix[4*i+3] = byte(i)
	}
	src.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))

	vs := quadVertices(w, h, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, w, h)
	sr := image.Rect(0, 0, w, h)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	dst.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))

	pix = make([]byte, 4*w*h)
	ok, err := dst.ReadPixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range h {
		for i := range w {
			r := pix[4*(w*j+i)]
			g := pix[4*(w*j+i)+1]
			b := pix[4*(w*j+i)+2]
			a := pix[4*(w*j+i)+3]
			got := color.RGBA{R: r, G: g, B: b, A: a}
			c := byte(i + w*j)
			want := color.RGBA{R: c, G: c, B: c, A: c}
			if got != want {
				t.Errorf("at(%d, %d): got %v, want: %v", i, j, got, want)
			}
		}
	}
}

// Issue #887
func TestSmallImages(t *testing.T) {
	const w, h = 4, 8
	src := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer src.Deallocate()
	dst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	pix := make([]byte, 4*w*h)
	for i := range w * h {
		pix[4*i] = 0xff
		pix[4*i+1] = 0xff
		pix[4*i+2] = 0xff
		pix[4*i+3] = 0xff
	}
	src.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))

	vs := quadVertices(w, h, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, w, h)
	sr := image.Rect(0, 0, w, h)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)

	pix = make([]byte, 4*w*h)
	ok, err := dst.ReadPixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range h {
		for i := range w {
			r := pix[4*(w*j+i)]
			a := pix[4*(w*j+i)+3]
			if got, want := r, byte(0xff); got != want {
				t.Errorf("at(%d, %d) red: got: %d, want: %d", i, j, got, want)
			}
			if got, want := a, byte(0xff); got != want {
				t.Errorf("at(%d, %d) alpha: got: %d, want: %d", i, j, got, want)
			}
		}
	}
}

// Issue #887
func TestLongImages(t *testing.T) {
	const w, h = 1, 6
	src := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer src.Deallocate()

	const dstW, dstH = 256, 256
	dst := atlas.NewImage(dstW, dstH, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	pix := make([]byte, 4*w*h)
	for i := range w * h {
		pix[4*i] = 0xff
		pix[4*i+1] = 0xff
		pix[4*i+2] = 0xff
		pix[4*i+3] = 0xff
	}
	src.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))

	const scale = 120
	vs := quadVertices(w, h, 0, 0, scale)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, dstW, dstH)
	sr := image.Rect(0, 0, w, h)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)

	pix = make([]byte, 4*dstW*dstH)
	ok, err := dst.ReadPixels(render.GraphicsDriver(), pix, image.Rect(0, 0, dstW, dstH))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range h {
		for i := range w * scale {
			r := pix[4*(dstW*j+i)]
			a := pix[4*(dstW*j+i)+3]
			if got, want := r, byte(0xff); got != want {
				t.Errorf("at(%d, %d) red: got: %d, want: %d", i, j, got, want)
			}
			if got, want := a, byte(0xff); got != want {
				t.Errorf("at(%d, %d) alpha: got: %d, want: %d", i, j, got, want)
			}
		}
	}
}

func TestDeallocateImmediately(t *testing.T) {
	// This tests ClearPixels is called but WritePixels is not called.

	img0 := atlas.NewImage(16, 16, atlas.ImageTypeRegular)
	img0.EnsureIsolatedFromSourceForTesting(nil)
	defer img0.Deallocate()

	img1 := atlas.NewImage(16, 16, atlas.ImageTypeRegular)
	img1.EnsureIsolatedFromSourceForTesting(nil)
	defer img1.Deallocate()

	// img0 and img1 should share the same backend in 99.9999% possibility.
}

// Issue #1028
func TestExtendWithBigImage(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	img0 := atlas.NewImage(1, 1, atlas.ImageTypeRegular)
	defer img0.Deallocate()
	img0.AllocateOnNewSourcePageForTesting()
	if bw, bh := img0.BackendSizeForTesting(); bw != 256 || bh != 256 {
		t.Fatalf("initial isolated source page size = (%d, %d), want (256, 256)", bw, bh)
	}
	want0 := []byte{0x12, 0x34, 0x56, 0xff}
	img0.WritePixels(render.GraphicsDriver(), want0, image.Rect(0, 0, 1, 1))

	img1 := atlas.NewImage(257, 257, atlas.ImageTypeRegular)
	defer img1.Deallocate()
	img1.AllocateOnBackendOfForTesting(img0)
	if !img0.SharesBackendForTesting(img1) {
		t.Fatalf("expected img1 to extend and share img0's backend")
	}
	if bw, bh := img0.BackendSizeForTesting(); bw < 512 || bh < 512 {
		t.Fatalf("extended source page size = (%d, %d), want >= (512, 512)", bw, bh)
	}
	img1.WritePixels(render.GraphicsDriver(), make([]byte, 4*257*257), image.Rect(0, 0, 257, 257))

	got0 := make([]byte, 4)
	if ok, err := img0.ReadPixels(render.GraphicsDriver(), got0, image.Rect(0, 0, 1, 1)); err != nil || !ok {
		t.Fatalf("ReadPixels after extend: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got0, want0) {
		t.Errorf("img0 pixel after extend = %v, want %v", got0, want0)
	}
}

// TestSmallMaxImageSize verifies that when the driver's max image size is smaller than the default
// minimum source page size (256), page allocation and compaction clamp the minimum to maxSize.
func TestSmallMaxImageSize(t *testing.T) {
	atlas.SetImageSizeForTesting(256, 16, 128)
	defer atlas.ResetImageSizeForTesting()

	img := atlas.NewImage(64, 64, atlas.ImageTypeRegular)
	defer img.Deallocate()
	img.AllocateOnNewSourcePageForTesting()

	bw, bh := img.BackendSizeForTesting()
	if bw != 128 || bh != 128 {
		t.Fatalf("backend size with max=128 = (%d, %d), want (128, 128)", bw, bh)
	}

	want := make([]byte, 4*64*64)
	for i := 0; i < len(want); i += 4 {
		want[i], want[i+1], want[i+2], want[i+3] = 0xaa, 0x55, 0x22, 0xff
	}
	img.WritePixels(render.GraphicsDriver(), want, image.Rect(0, 0, 64, 64))
	got := make([]byte, len(want))
	if ok, err := img.ReadPixels(render.GraphicsDriver(), got, image.Rect(0, 0, 64, 64)); err != nil || !ok {
		t.Fatalf("ReadPixels: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("pixels mismatch on 128x128 clamped page")
	}

	// Compaction must also clamp its minimum size cleanly without panicking or growing past max.
	now := recent.Now()
	img.CompactPageForTesting(now)
	img.CompactPageForTesting(now + recent.Window)
	if bw, bh := img.BackendSizeForTesting(); bw > 128 || bh > 128 {
		t.Errorf("backend size after compact = (%d, %d), want <= (128, 128)", bw, bh)
	}
}

// Issue #1217
func TestMaxImageSize(t *testing.T) {
	img0 := atlas.NewImage(1, 1, atlas.ImageTypeRegular)
	defer img0.Deallocate()
	paddingSize := img0.PaddingSizeForTesting()

	// This tests that a too-big image is allocated correctly.
	s := maxImageSizeForTesting - 2*paddingSize
	img1 := atlas.NewImage(s, s, atlas.ImageTypeRegular)
	defer img1.Deallocate()
	img1.WritePixels(render.GraphicsDriver(), make([]byte, 4*s*s), image.Rect(0, 0, s, s))
}

// Issue #1217 (disabled)
func Disable_TestMinImageSize(t *testing.T) {
	// The backend cannot be reset. If this is necessary, sync the state with the images (#1756).
	// ResetBackendsForTesting()

	// This tests that extending a backend works correctly.
	// Though the image size is minimum size of the backend, extending the backend happens due to the paddings.
	s := minSourceImageSizeForTesting
	img := atlas.NewImage(s, s, atlas.ImageTypeRegular)
	defer img.Deallocate()
	img.WritePixels(render.GraphicsDriver(), make([]byte, 4*s*s), image.Rect(0, 0, s, s))
}

func TestMaxImageSizeJust(t *testing.T) {
	s := maxImageSizeForTesting
	// An image of the maximum size fits a backend image of the same size: its padding, if any, sticks
	// out of the page.
	for _, imageType := range []atlas.ImageType{atlas.ImageTypeRegular, atlas.ImageTypeUnmanaged} {
		img := atlas.NewImage(s, s, imageType)
		defer img.Deallocate()
		img.WritePixels(render.GraphicsDriver(), make([]byte, 4*s*s), image.Rect(0, 0, s, s))
		if w, h := img.BackendSizeForTesting(); w != s || h != s {
			t.Errorf("backend size for the image type %d: got: (%d, %d), want: (%d, %d)", imageType, w, h, s, s)
		}
	}
}

func TestMaxImageSizeExceeded(t *testing.T) {
	// This tests that a too-big image is allocated correctly.
	s := maxImageSizeForTesting
	img := atlas.NewImage(s+1, s, atlas.ImageTypeRegular)
	defer img.Deallocate()

	defer func() {
		if err := recover(); err == nil {
			t.Errorf("WritePixels must panic but not")
		}
	}()

	img.WritePixels(render.GraphicsDriver(), make([]byte, 4*(s+1)*s), image.Rect(0, 0, s+1, s))
}

// Issue #1421
func TestDeallocatedAndReputOnSourceBackend(t *testing.T) {
	const size = 16

	src := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src2 := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer src2.Deallocate()
	dst := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	// Use src as a render target so that src is not on an atlas.
	vs := quadVertices(size, size, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, size, size)
	sr := image.Rect(0, 0, size, size)
	src.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src2}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	if got, want := src.IsOnSourceBackendForTesting(), false; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	// Use src as a render source.
	for range atlas.BaseCountToPutOnSourceBackend / 2 {
		atlas.PutImagesOnSourceBackendForTesting()
		vs := quadVertices(size, size, 0, 0, 1)
		dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		if got, want := src.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}

	// Before PutImagesOnSourceBackendForTesting, deallocate the image.
	src.Deallocate()

	// Confirm that PutImagesOnSourceBackendForTesting doesn't panic.
	atlas.PutImagesOnSourceBackendForTesting()
}

// Issue #1456
func TestImageIsNotReputOnSourceBackendWithoutUsingAsSource(t *testing.T) {
	const size = 16

	src := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src2 := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer src2.Deallocate()
	dst := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	// Use src as a render target so that src is not on an atlas.
	vs := quadVertices(size, size, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, size, size)
	sr := image.Rect(0, 0, size, size)

	// Use src2 as a rendering target, and make src2 on a destination backend.
	//
	// Call DrawTriangles multiple times.
	// The number of DrawTriangles doesn't matter as long as these are called in one frame.
	for range 2 {
		src2.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	}
	if got, want := src2.IsOnSourceBackendForTesting(), false; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	// Update the count without using src2 as a rendering source.
	// This should not affect whether src2 is on an atlas or not.
	for range atlas.BaseCountToPutOnSourceBackend {
		atlas.PutImagesOnSourceBackendForTesting()
		if got, want := src2.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}

	// Update the count with using src2 as a rendering source.
	for range atlas.BaseCountToPutOnSourceBackend {
		atlas.PutImagesOnSourceBackendForTesting()
		vs := quadVertices(size, size, 0, 0, 1)
		dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src2}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		if got, want := src2.IsOnSourceBackendForTesting(), false; got != want {
			t.Errorf("got: %v, want: %v", got, want)
		}
	}

	atlas.PutImagesOnSourceBackendForTesting()
	if got, want := src2.IsOnSourceBackendForTesting(), true; got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

func TestImageWritePixelsModify(t *testing.T) {
	for _, typ := range []atlas.ImageType{atlas.ImageTypeRegular, atlas.ImageTypeUnmanaged} {
		const size = 16
		img := atlas.NewImage(size, size, typ)
		defer img.Deallocate()
		pix := make([]byte, 4*size*size)
		for j := range size {
			for i := range size {
				pix[4*(i+j*size)] = byte(i + j)
				pix[4*(i+j*size)+1] = byte(i + j)
				pix[4*(i+j*size)+2] = byte(i + j)
				pix[4*(i+j*size)+3] = byte(i + j)
			}
		}
		img.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))

		// Modify pix after WritePixels.
		for j := range size {
			for i := range size {
				pix[4*(i+j*size)] = 0
				pix[4*(i+j*size)+1] = 0
				pix[4*(i+j*size)+2] = 0
				pix[4*(i+j*size)+3] = 0
			}
		}

		// Check the pixels are the original ones.
		pix = make([]byte, 4*size*size)
		ok, err := img.ReadPixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Fatal("ReadPixels failed")
		}
		for j := range size {
			for i := range size {
				want := color.RGBA{R: byte(i + j), G: byte(i + j), B: byte(i + j), A: byte(i + j)}
				r := pix[4*(size*j+i)]
				g := pix[4*(size*j+i)+1]
				b := pix[4*(size*j+i)+2]
				a := pix[4*(size*j+i)+3]
				got := color.RGBA{R: r, G: g, B: b, A: a}
				if got != want {
					t.Errorf("Type: %d, At(%d, %d): got: %v, want: %v", typ, i, j, got, want)
				}
			}
		}
	}
}

func TestPowerOf2(t *testing.T) {
	testCases := []struct {
		In  int
		Out int
	}{
		{
			In:  1023,
			Out: 512,
		},
		{
			In:  1024,
			Out: 1024,
		},
		{
			In:  1025,
			Out: 1024,
		},
		{
			In:  10000,
			Out: 8192,
		},
		{
			In:  16384,
			Out: 16384,
		},
		{
			In:  1,
			Out: 1,
		},
		{
			In:  0,
			Out: 0,
		},
		{
			In:  -1,
			Out: 0,
		},
	}

	for _, tc := range testCases {
		got := atlas.FloorPowerOf2(tc.In)
		want := tc.Out
		if got != want {
			t.Errorf("packing.FloorPowerOf2(%d): got: %d, want: %d", tc.In, got, want)
		}
	}
}

func TestDestinationCountOverflow(t *testing.T) {
	const w, h = 256, 256
	src := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer src.Deallocate()
	dst0 := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst0.Deallocate()
	dst1 := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst1.Deallocate()

	vs := quadVertices(w, h, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, w, h)
	sr := image.Rect(0, 0, w, h)

	// Use dst0 as a destination for a while.
	for range 31 {
		dst0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		atlas.PutImagesOnSourceBackendForTesting()
	}

	// Use dst0 as a source for a while.
	// As dst0 is used as a destination too many times (31 is a maximum), dst0's backend should never be a source backend.
	for i := range 100 {
		dst1.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{dst0}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		atlas.PutImagesOnSourceBackendForTesting()
		if dst0.IsOnSourceBackendForTesting() {
			t.Errorf("dst0 cannot be on a source backend: %d", i)
		}
	}
}

// Issue #2729
func TestIteratingImagesToPutOnSourceBackend(t *testing.T) {
	const w, h = 16, 16
	src := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer src.Deallocate()
	srcs := make([]*atlas.Image, 10)
	for i := range srcs {
		srcs[i] = atlas.NewImage(w, h, atlas.ImageTypeRegular)
		defer srcs[i].Deallocate()
	}
	dst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	// Use srcs as destinations once.
	vs := quadVertices(w, h, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, w, h)
	sr := image.Rect(0, 0, w, h)
	for _, img := range srcs {
		img.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	}
	atlas.PutImagesOnSourceBackendForTesting()

	// Use srcs as sources. This will register an image to imagesToPutOnSourceBackend.
	// Check iterating the registered image works correctly.
	for range 100 {
		for _, src := range srcs {
			dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
		}
		atlas.PutImagesOnSourceBackendForTesting()
	}
}

func ensureGC() {
	// Use a pointer to avoid tinyalloc. A tinyalloc-ed object's finalizer might not called immediately.
	// See runtime/mfinal_test.go.
	x := new(unsafe.Pointer)
	ch := make(chan struct{})
	runtime.AddCleanup(x, func(_ struct{}) { close(ch) }, struct{}{})
	runtime.KeepAlive(x)
	runtime.GC()
	<-ch

	// Add a little sleep to wait for other finalizers.
	// TODO: Is there a better way?
	time.Sleep(time.Millisecond)
}

func TestGC(t *testing.T) {
	img := atlas.NewImage(16, 16, atlas.ImageTypeRegular)
	img.WritePixels(render.GraphicsDriver(), make([]byte, 4*16*16), image.Rect(0, 0, 16, 16))

	// Ensure other objects are GCed, as GC appends deferred functions for collected objects.
	ensureGC()

	// Get the difference of the number of deferred functions before and after img is GCed.
	c := atlas.DeferredFuncCountForTesting()
	runtime.KeepAlive(img)
	ensureGC()

	diff := atlas.DeferredFuncCountForTesting() - c
	if got, want := diff, 1; got != want {
		t.Errorf("got: %d, want: %d", got, want)
	}
}

func TestDallocateUnmanagedImageBackends(t *testing.T) {
	const w, h = 16, 16
	img0 := atlas.NewImage(w, h, atlas.ImageTypeUnmanaged)
	img1 := atlas.NewImage(w, h, atlas.ImageTypeUnmanaged)

	// Call DrawTriangles to ensure the images are on backends.
	vs := quadVertices(w, h, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, w, h)
	sr := image.Rect(0, 0, w, h)
	img0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{img1}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)

	// Get the difference of the number of backends before and after the images are deallocated.
	c := atlas.BackendCountForTesting()
	img0.Deallocate()
	img1.Deallocate()

	diff := c - atlas.BackendCountForTesting()
	if got, want := diff, 2; got != want {
		t.Errorf("got: %d, want: %d", got, want)
	}
}

// TODO: Add tests to extend image on an atlas out of the main loop

func TestImageSizeSameAsBackendSize(t *testing.T) {
	const size = maxImageSizeForTesting

	// Only a regular image has a padding and can be on an atlas. An image of the maximum size is
	// always alone on its backend, as a page fits such an image only when the page is empty.
	img := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer img.Deallocate()

	pix := make([]byte, 4*size*size)
	for j := range size {
		for i := range size {
			pix[4*(size*j+i)] = byte(i)
			pix[4*(size*j+i)+1] = byte(j)
			pix[4*(size*j+i)+2] = byte(i + j)
			pix[4*(size*j+i)+3] = 0xff
		}
	}
	img.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, size, size))

	// The padding sticks out of the backend image, and the backend image doesn't have to be extended
	// for the padding.
	if w, h := img.BackendSizeForTesting(); w != size || h != size {
		t.Errorf("got: (%d, %d), want: (%d, %d)", w, h, size, size)
	}

	// Read the pixels at the right and the bottom edges, where the contents reach the edges of the
	// backend image and no padding is written.
	const regionSize = 16
	region := image.Rect(size-regionSize, size-regionSize, size, size)
	readPix := make([]byte, 4*regionSize*regionSize)
	ok, err := img.ReadPixels(render.GraphicsDriver(), readPix, region)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ReadPixels failed")
	}
	for j := range regionSize {
		for i := range regionSize {
			idx := 4 * (regionSize*j + i)
			x, y := region.Min.X+i, region.Min.Y+j
			want := color.RGBA{R: byte(x), G: byte(y), B: byte(x + y), A: 0xff}
			got := color.RGBA{R: readPix[idx], G: readPix[idx+1], B: readPix[idx+2], A: readPix[idx+3]}
			if got != want {
				t.Errorf("at (%d, %d): got: %v, want: %v", x, y, got, want)
			}
		}
	}
}

func TestAtlasPageSizeCapped(t *testing.T) {
	driverMax := graphicscommand.MaxImageSize(render.GraphicsDriver())
	if driverMax < 8192 {
		t.Skipf("driver MaxImageSize = %d < 8192", driverMax)
	}
	atlas.SetImageSizeForTesting(256, 16, driverMax)
	defer atlas.ResetImageSizeForTesting()

	// Allocate enough 1024x1024 images (>16) to exceed a single 4096x4096 page.
	const n, side = 20, 1024
	imgs := make([]*atlas.Image, n)
	pix := make([]byte, 4*side*side)
	for k := range imgs {
		img := atlas.NewImage(side, side, atlas.ImageTypeRegular)
		defer img.Deallocate()
		img.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, side, side))
		imgs[k] = img
		if bw, bh := img.BackendSizeForTesting(); bw > 4096 || bh > 4096 {
			t.Fatalf("image %d placed on oversized page %dx%d, want <= 4096", k, bw, bh)
		}
	}
	// They must not all share one page since 20 * 1025^2 > 4096^2.
	allSame := true
	for _, img := range imgs[1:] {
		if !img.SharesBackendForTesting(imgs[0]) {
			allSame = false
			break
		}
	}
	if allSame {
		t.Error("all 20 1024x1024 images shared one page, expected a second page at the 4096 cap")
	}
}

func TestLargeImageNotOnAtlasOrPromoted(t *testing.T) {
	const w, h = 1025, 64
	src := atlas.NewImage(16, 16, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.WritePixels(render.GraphicsDriver(), make([]byte, 4*16*16), image.Rect(0, 0, 16, 16))

	dst0 := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst0.Deallocate()
	dst1 := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst1.Deallocate()

	vs := quadVertices(16, 16, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, w, h)
	sr := image.Rect(0, 0, 16, 16)
	dst0.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)
	dst1.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NearestFilterShader(), nil)

	if dst0.IsOnAtlasForTesting() {
		t.Error("1025x64 destination image was placed on an atlas page")
	}
	if dst0.SharesBackendForTesting(dst1) {
		t.Error("two 1025x64 destination images shared a backend")
	}

	// Using dst0 as a source many times must not promote it onto a source page.
	out := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer out.Deallocate()
	vsLarge := quadVertices(w, h, 0, 0, 1)
	for range atlas.BaseCountToPutOnSourceBackend * 4 {
		atlas.PutImagesOnSourceBackendForTesting()
		out.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{dst0}, vsLarge, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{dr}, atlas.NearestFilterShader(), nil)
	}
	atlas.PutImagesOnSourceBackendForTesting()
	if dst0.IsOnAtlasForTesting() || dst0.IsOnSourceBackendForTesting() {
		t.Errorf("1025x64 image promoted to source atlas: onAtlas=%v onSource=%v", dst0.IsOnAtlasForTesting(), dst0.IsOnSourceBackendForTesting())
	}

	// Verify pixels still round-trip on an image larger than the 4096 page cap (if driver allows).
	if driverMax := graphicscommand.MaxImageSize(render.GraphicsDriver()); driverMax >= 4096 {
		atlas.SetImageSizeForTesting(256, 16, driverMax)
		defer atlas.ResetImageSizeForTesting()
		bigW := min(driverMax, 5000)
		big := atlas.NewImage(bigW, 4, atlas.ImageTypeRegular)
		defer big.Deallocate()
		pix := make([]byte, 4*bigW*4)
		pix[0], pix[1], pix[2], pix[3] = 0x11, 0x22, 0x33, 0xff
		big.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, bigW, 4))
		got := make([]byte, 4)
		if _, err := big.ReadPixels(render.GraphicsDriver(), got, image.Rect(0, 0, 1, 1)); err != nil {
			t.Fatal(err)
		}
		if got[0] != 0x11 || got[1] != 0x22 || got[2] != 0x33 || got[3] != 0xff {
			t.Errorf("large image pixel (0,0) = %v, want [17 34 51 255]", got)
		}
	}
}

// TestRelocatePreservesBufferedWritePixelsAndSingleCleanup verifies that direct low-level
// relocation (without moveTo or temporary *atlas.Image) preserves unflushed WritePixels,
// preserves usedArea invariants, and leaves only a single GC cleanup registered on the image.
func TestRelocatePreservesBufferedWritePixelsAndSingleCleanup(t *testing.T) {
	const size = 16
	src := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer src.Deallocate()
	srcPix := make([]byte, 4*size*size)
	for i := 0; i < len(srcPix); i += 4 {
		srcPix[i], srcPix[i+1], srcPix[i+2], srcPix[i+3] = 0x10, 0x20, 0x30, 0xff
	}
	src.WritePixels(render.GraphicsDriver(), srcPix, image.Rect(0, 0, size, size))

	// Allocate target on the same source page with buffered WritePixels (no flush before draw).
	target := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	targetPix := make([]byte, 4*size*size)
	for j := range size {
		for i := range size {
			idx := 4 * (j*size + i)
			targetPix[idx] = byte(i * 11)
			targetPix[idx+1] = byte(j * 13)
			targetPix[idx+2] = byte((i + j) * 7)
			targetPix[idx+3] = 0xff
		}
	}
	target.WritePixels(render.GraphicsDriver(), targetPix, image.Rect(0, 0, size, size))
	if !target.SharesBackendForTesting(src) {
		t.Fatal("expected target and src to share a source page before draw")
	}

	// Draw into the upper-left quarter of target from src: forces ensureIsolatedFromSource -> relocate.
	const half = size / 2
	vs := quadVertices(half, half, 0, 0, 1)
	is := graphics.QuadIndices()
	target.DrawTriangles(
		[graphics.ShaderSrcImageCount]*atlas.Image{src},
		vs, is,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		image.Rect(0, 0, half, half),
		[graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, half, half)},
		atlas.NearestFilterShader(), nil,
	)
	if target.IsOnSourceBackendForTesting() {
		t.Fatal("target remained on source backend after draw")
	}
	if tracked, nodes := target.BackendUsedAreaForTesting(); tracked != nodes {
		t.Fatalf("destination page usedArea mismatch after relocate: tracked=%d nodes=%d", tracked, nodes)
	}

	// Verify both the newly drawn quadrant and the buffered-WritePixels pixels outside it.
	got := make([]byte, 4*size*size)
	if ok, err := target.ReadPixels(render.GraphicsDriver(), got, image.Rect(0, 0, size, size)); err != nil || !ok {
		t.Fatalf("ReadPixels after isolate: ok=%v err=%v", ok, err)
	}
	for j := range size {
		for i := range size {
			idx := 4 * (j*size + i)
			gotC := color.RGBA{R: got[idx], G: got[idx+1], B: got[idx+2], A: got[idx+3]}
			var wantC color.RGBA
			if i < half && j < half {
				wantC = color.RGBA{R: 0x10, G: 0x20, B: 0x30, A: 0xff}
			} else {
				wantC = color.RGBA{R: byte(i * 11), G: byte(j * 13), B: byte((i + j) * 7), A: 0xff}
			}
			if gotC != wantC {
				t.Fatalf("pixel (%d,%d) after isolate: got %v, want %v", i, j, gotC, wantC)
			}
		}
	}

	// Promote target back to a source backend via putOnSourceBackend -> relocate.
	dst := atlas.NewImage(size, size, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	for range atlas.BaseCountToPutOnSourceBackend * 4 {
		atlas.PutImagesOnSourceBackendForTesting()
		vs2 := quadVertices(size, size, 0, 0, 1)
		dst.DrawTriangles(
			[graphics.ShaderSrcImageCount]*atlas.Image{target},
			vs2, is,
			graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
			image.Rect(0, 0, size, size),
			[graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, size, size)},
			atlas.NearestFilterShader(), nil,
		)
		if target.IsOnSourceBackendForTesting() {
			break
		}
	}
	if !target.IsOnSourceBackendForTesting() {
		t.Fatal("target was not promoted back to source backend")
	}
	if tracked, nodes := target.BackendUsedAreaForTesting(); tracked != nodes {
		t.Fatalf("source page usedArea mismatch after promote: tracked=%d nodes=%d", tracked, nodes)
	}

	// Drop target without Deallocate and confirm GC queues exactly 1 cleanup closure (no duplicates).
	ensureGC()
	before := atlas.DeferredFuncCountForTesting()
	runtime.KeepAlive(target)
	target = nil
	ensureGC()
	if diff := atlas.DeferredFuncCountForTesting() - before; diff != 1 {
		t.Errorf("GC deferred cleanup count after two relocations = %d, want 1", diff)
	}
	atlas.FlushDeferredForTesting()
}

func TestTerminateDeferredAutoDiscard(t *testing.T) {
	atlas.FlushDeferredForTesting()

	// Allocate an image, let GC enqueue its deferred cleanup, then terminate deferred queue.
	img1 := atlas.NewImage(4, 4, atlas.ImageTypeUnmanaged)
	img1.WritePixels(render.GraphicsDriver(), make([]byte, 4*4*4), image.Rect(0, 0, 4, 4))
	ensureGC()
	before := atlas.DeferredFuncCountForTesting()
	runtime.KeepAlive(img1)
	img1 = nil
	ensureGC()
	if atlas.DeferredFuncCountForTesting() <= before {
		t.Fatal("expected GC cleanup to enqueue deferred closure before TerminateDeferred")
	}

	// Flush img1 cleanly before entering terminated mode so its backend isn't leaked across tests.
	atlas.FlushDeferredForTesting()

	atlas.TerminateDeferred()
	defer atlas.ResetDeferredTerminatedForTesting()

	if n := atlas.DeferredFuncCountForTesting(); n != 0 {
		t.Fatalf("DeferredFuncCount after TerminateDeferred = %d, want 0", n)
	}

	// Subsequent GC cleanups must be discarded immediately rather than queued.
	img2 := atlas.NewImage(1, 1, atlas.ImageTypeUnmanaged)
	img2.WritePixels(render.GraphicsDriver(), make([]byte, 4), image.Rect(0, 0, 1, 1))
	runtime.KeepAlive(img2)
	img2 = nil
	ensureGC()

	if n := atlas.DeferredFuncCountForTesting(); n != 0 {
		t.Fatalf("DeferredFuncCount after GC in terminated mode = %d, want 0", n)
	}
}
