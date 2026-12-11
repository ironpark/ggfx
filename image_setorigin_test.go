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

package ggfx_test

import (
	"fmt"
	"image"
	"image/color"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/ggfx"
)

const staleSubImagePanic = "sub-image is used after SetOrigin"

// mustPanicStale runs f and fails unless it panics with the stale sub-image message.
func mustPanicStale(t *testing.T, name string, f func()) {
	t.Helper()
	defer func() {
		t.Helper()
		r := recover()
		if r == nil {
			t.Errorf("%s: no panic, want a stale sub-image panic", name)
			return
		}
		if !strings.Contains(fmt.Sprint(r), staleSubImagePanic) {
			t.Errorf("%s: panic %q, want one containing %q", name, fmt.Sprint(r), staleSubImagePanic)
		}
	}()
	f()
}

// newNeighbors makes managed images that share the atlas page of the images made around them,
// each painted with a color of its own, and returns a check that their pixels are unchanged.
//
// The neighbors are painted by a draw, not by Fill, and read back without being drawn from, so
// that they stay on a destination page with the images drawn to around them and the check reads
// what the GPU holds, not what a CPU cache of a fill remembers.
func newNeighbors(t *testing.T, n, size int) func() {
	t.Helper()
	type neighbor struct {
		img *ggfx.Image
		clr color.RGBA
	}
	ns := make([]neighbor, n)
	for k := range ns {
		ns[k] = neighbor{img: ggfx.NewImage(size, size), clr: color.RGBA{G: 0xff, B: byte(k), A: 0xff}}
		paint(ns[k].img, ns[k].clr)
	}
	return func() {
		t.Helper()
		pix := make([]byte, 4*size*size)
		for k, nb := range ns {
			nb.img.ReadPixels(pix)
			for p := 0; p < len(pix); p += 4 {
				if got := (color.RGBA{pix[p], pix[p+1], pix[p+2], pix[p+3]}); got != nb.clr {
					t.Fatalf("neighbor %d pixel (%d, %d) = %v, want %v: a write escaped its image", k, (p/4)%size, (p/4)/size, got, nb.clr)
				}
			}
		}
	}
}

// paintShader outputs its vertices' color.
var paintShader = sync.OnceValue(func() *ggfx.Shader {
	sh, err := ggfx.NewShader([]byte(`fn fragment(v: Vertex) -> vec4f {
	return v.color;
}
`))
	if err != nil {
		panic(err)
	}
	return sh
})

// paint covers img with clr by a draw on the GPU from no source image, which places img on a
// destination atlas page now and leaves no CPU cache of its pixels.
func paint(img *ggfx.Image, clr color.Color) {
	b := img.Bounds()
	op := &ggfx.DrawRectShaderOptions{Blend: ggfx.BlendCopy}
	op.GeoM.Translate(float64(b.Min.X), float64(b.Min.Y))
	op.ColorScale.ScaleWithColor(clr)
	img.DrawRectShader(b.Dx(), b.Dy(), paintShader(), op)
}

// TestSetOriginStaleSubImageCannotWriteOutside is the repro of a sub-image kept across SetOrigin
// writing into the pixels of other images on the shared atlas page: its old-coordinate bounds,
// less the new origin, lay outside its image.
func TestSetOriginStaleSubImageCannotWriteOutside(t *testing.T) {
	before := newNeighbors(t, 16, 16)
	a := ggfx.NewImage(16, 16)
	paint(a, color.Transparent)
	after := newNeighbors(t, 16, 16)

	sub := a.SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image)
	a.SetOrigin(image.Pt(-50, 0))
	// A draw from no source image leaves a where it is on its page, among the neighbors.
	mustPanicStale(t, "DrawRectShader", func() { paint(sub, color.RGBA{R: 0xff, A: 0xff}) })
	mustPanicStale(t, "Fill", func() { sub.Fill(color.RGBA{R: 0xff, A: 0xff}) })

	before()
	after()
}

// TestSetOriginInvalidatesSubImages checks that every use of a sub-image made before the last
// SetOrigin of its original image panics, as a destination and as a source, and that one made
// after it, or kept across a SetOrigin that does not move the origin, works.
func TestSetOriginInvalidatesSubImages(t *testing.T) {
	sh, err := ggfx.NewShader([]byte(`fn fragment(v: Vertex) -> vec4f {
	return v.color;
}
`))
	if err != nil {
		t.Fatal(err)
	}
	dst := ggfx.NewImage(32, 32)
	vs := []ggfx.Vertex{
		{DstX: 0, DstY: 0, SrcX: 0, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 4, DstY: 0, SrcX: 4, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 0, DstY: 4, SrcX: 0, SrcY: 4, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
	}
	is := []uint16{0, 1, 2}

	uses := []struct {
		name string
		f    func(sub *ggfx.Image)
	}{
		{"Bounds", func(sub *ggfx.Image) { _ = sub.Bounds() }},
		{"SubImage", func(sub *ggfx.Image) { _ = sub.SubImage(image.Rect(0, 0, 2, 2)) }},
		{"RecyclableSubImage", func(sub *ggfx.Image) { sub.RecyclableSubImage(image.Rect(0, 0, 2, 2)).Recycle() }},
		{"Fill", func(sub *ggfx.Image) { sub.Fill(color.White) }},
		{"Clear", func(sub *ggfx.Image) { sub.Clear() }},
		{"ClearDepth", func(sub *ggfx.Image) { sub.ClearDepth(1) }},
		{"WritePixels", func(sub *ggfx.Image) { sub.WritePixels(make([]byte, 4*8*8)) }},
		{"ReadPixels", func(sub *ggfx.Image) { sub.ReadPixels(make([]byte, 4*8*8)) }},
		{"At", func(sub *ggfx.Image) { _ = sub.At(1, 1) }},
		{"RGBA64At", func(sub *ggfx.Image) { _ = sub.RGBA64At(1, 1) }},
		{"Set", func(sub *ggfx.Image) { sub.Set(1, 1, color.White) }},
		{"SetRGBA64", func(sub *ggfx.Image) { sub.SetRGBA64(1, 1, color.RGBA64{A: 0xffff}) }},
		{"DrawImage dst", func(sub *ggfx.Image) { sub.DrawImage(dst, nil) }},
		{"DrawImage src", func(sub *ggfx.Image) { dst.DrawImage(sub, nil) }},
		{"DrawImages dst", func(sub *ggfx.Image) { sub.DrawImages([]ggfx.ImageDraw{{Image: dst}}, nil) }},
		{"DrawImages src", func(sub *ggfx.Image) { dst.DrawImages([]ggfx.ImageDraw{{Image: sub}}, nil) }},
		{"DrawTriangles dst", func(sub *ggfx.Image) { sub.DrawTriangles(vs, is, dst, nil) }},
		{"DrawTriangles src", func(sub *ggfx.Image) { dst.DrawTriangles(vs, is, sub, nil) }},
		{"DrawTrianglesShader dst", func(sub *ggfx.Image) { sub.DrawTrianglesShader(vs, is, sh, nil) }},
		{"DrawTrianglesShader src", func(sub *ggfx.Image) {
			op := &ggfx.DrawTrianglesShaderOptions{}
			op.Images[0] = sub
			dst.DrawTrianglesShader(vs, is, sh, op)
		}},
		{"DrawRectShader dst", func(sub *ggfx.Image) { sub.DrawRectShader(4, 4, sh, nil) }},
		{"DrawRectShader src", func(sub *ggfx.Image) {
			op := &ggfx.DrawRectShaderOptions{}
			op.Images[0] = sub
			dst.DrawRectShader(8, 8, sh, op)
		}},
	}

	subOf := map[string]func(a *ggfx.Image) *ggfx.Image{
		"SubImage":           func(a *ggfx.Image) *ggfx.Image { return a.SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image) },
		"RecyclableSubImage": func(a *ggfx.Image) *ggfx.Image { return a.RecyclableSubImage(image.Rect(0, 0, 8, 8)) },
		"SubImage of SubImage": func(a *ggfx.Image) *ggfx.Image {
			return a.SubImage(image.Rect(0, 0, 12, 12)).(*ggfx.Image).SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image)
		},
	}

	for kind, newSub := range subOf {
		for _, u := range uses {
			t.Run(kind+"/"+u.name, func(t *testing.T) {
				before := newNeighbors(t, 16, 16)
				a := ggfx.NewImage(16, 16)
				paint(a, color.Transparent)
				after := newNeighbors(t, 16, 16)

				sub := newSub(a)
				a.SetOrigin(image.Pt(-50, 0))
				mustPanicStale(t, "after a move", func() { u.f(sub) })

				// Setting the origin back makes a new generation too: sub stays stale.
				a.SetOrigin(image.Pt(0, 0))
				mustPanicStale(t, "after the origin is set back", func() { u.f(sub) })

				// A sub-image made now works, and so does one kept across a SetOrigin
				// that does not move the origin.
				fresh := newSub(a)
				a.SetOrigin(image.Pt(0, 0))
				u.f(fresh)

				before()
				after()
			})
		}
	}
}

// TestSetOriginSubImageCoordinates checks that a sub-image made after SetOrigin addresses the
// pixels of its own region in the new coordinates.
func TestSetOriginSubImageCoordinates(t *testing.T) {
	before := newNeighbors(t, 16, 16)
	a := ggfx.NewImage(16, 16)
	paint(a, color.Transparent)
	after := newNeighbors(t, 16, 16)

	a.SetOrigin(image.Pt(-50, 7))
	if got, want := a.Bounds(), image.Rect(-50, 7, -34, 23); got != want {
		t.Fatalf("Bounds() = %v, want %v", got, want)
	}
	red := color.RGBA{R: 0xff, A: 0xff}
	sub := a.SubImage(image.Rect(-48, 9, -40, 100)).(*ggfx.Image)
	if got, want := sub.Bounds(), image.Rect(-48, 9, -40, 23); got != want {
		t.Fatalf("sub.Bounds() = %v, want %v", got, want)
	}
	paint(sub, red)

	a.SetOrigin(image.Pt(0, 0))
	for y := range 16 {
		for x := range 16 {
			want := color.RGBA{}
			if image.Pt(x, y).In(image.Rect(2, 2, 10, 16)) {
				want = red
			}
			if got := a.At(x, y).(color.RGBA); got != want {
				t.Fatalf("At(%d, %d) = %v, want %v", x, y, got, want)
			}
		}
	}
	before()
	after()
}

// TestSetOriginConcurrent races SetOrigin with reads of the bounds, sub-images and fills on the
// same image, under -race, and checks that no write leaves the image whichever generation a
// sub-image sees.
func TestSetOriginConcurrent(t *testing.T) {
	before := newNeighbors(t, 16, 16)
	a := ggfx.NewImage(16, 16)
	paint(a, color.Transparent)
	after := newNeighbors(t, 16, 16)

	const n = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for k := range n {
			a.SetOrigin(image.Pt(-50*(k%3), 17*(k%5)))
		}
	})
	wg.Go(func() {
		for range n {
			if b := a.Bounds(); b.Dx() != 16 || b.Dy() != 16 {
				t.Errorf("Bounds() = %v, want a 16x16 rectangle", b)
				return
			}
		}
	})
	wg.Go(func() {
		for range n {
			paint(a, color.RGBA{B: 0xff, A: 0xff})
		}
	})
	wg.Go(func() {
		for range n {
			// The sub-image might go stale before it is used: then the use panics. Either way
			// it writes nothing outside a.
			func() {
				defer func() {
					if r := recover(); r != nil && !strings.Contains(fmt.Sprint(r), staleSubImagePanic) {
						panic(r)
					}
				}()
				b := a.Bounds()
				sub := a.SubImage(image.Rect(b.Min.X, b.Min.Y, b.Min.X+8, b.Min.Y+8)).(*ggfx.Image)
				paint(sub, color.RGBA{R: 0xff, A: 0xff})
			}()
		}
	})
	wg.Wait()

	before()
	after()
}
