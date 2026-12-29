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

package render_test

import (
	"fmt"
	"image"
	"image/color"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// The tests of the API of ggfx for NV12 images are here, and not with the rest of its tests,
// for the driver they need: one that imports NV12 frames into textures of the platform's driver,
// which the renderer alone can put in place of it (see render.UseNV12TestDriver).

func newNV12Image(t *testing.T, d *render.NV12TestDriver, f *render.NV12TestFrame, m ggfx.YUVMatrix, r ggfx.YUVRange, onRelease func()) *ggfx.Image {
	t.Helper()
	img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: d.AddFrame(t, f), YUVMatrix: m, YUVRange: r}, onRelease)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// checkImage compares the pixels of img with want, given positions in img's bounds.
func checkImage(t *testing.T, what string, img *ggfx.Image, want func(x, y int) [4]byte, tolerance int) {
	t.Helper()
	b := img.Bounds()
	pix := make([]byte, 4*b.Dx()*b.Dy())
	img.ReadPixels(pix)
	var bad int
	for y := range b.Dy() {
		for x := range b.Dx() {
			g := [4]byte(pix[4*(y*b.Dx()+x):])
			e := want(b.Min.X+x, b.Min.Y+y)
			for k := range g {
				if d := int(g[k]) - int(e[k]); d < -tolerance || d > tolerance {
					if bad < 5 {
						t.Errorf("%s: pixel (%d, %d) is %v, want %v within %d", what, b.Min.X+x, b.Min.Y+y, g, e, tolerance)
					}
					bad++
					break
				}
			}
		}
	}
	if bad > 5 {
		t.Errorf("%s: %d of %d pixels are wrong", what, bad, b.Dx()*b.Dy())
	}
}

func reference(f *render.NV12TestFrame, m graphicsdriver.YUVMatrix, r graphicsdriver.YUVRange) *render.NV12Reference {
	return &render.NV12Reference{Frame: f, Matrix: m, Range: r, Region: image.Rect(0, 0, f.Width, f.Height), Scale: [2]float64{1, 1}}
}

func near(a, b [4]byte, tolerance int) bool {
	for k := range a {
		if d := int(a[k]) - int(b[k]); d < -tolerance || d > tolerance {
			return false
		}
	}
	return true
}

// The values of the API are those of the driver, which the constructors pass as they are.
func TestNV12PublicConstants(t *testing.T) {
	for _, c := range []struct{ got, want int }{
		{int(ggfx.YUVMatrixDefault), int(graphicsdriver.YUVMatrixDefault)},
		{int(ggfx.YUVMatrixBT601), int(graphicsdriver.YUVMatrixBT601)},
		{int(ggfx.YUVMatrixBT709), int(graphicsdriver.YUVMatrixBT709)},
		{int(ggfx.YUVMatrixBT2020), int(graphicsdriver.YUVMatrixBT2020)},
		{int(ggfx.YUVRangeDefault), int(graphicsdriver.YUVRangeDefault)},
		{int(ggfx.YUVRangeLimited), int(graphicsdriver.YUVRangeLimited)},
		{int(ggfx.YUVRangeFull), int(graphicsdriver.YUVRangeFull)},
	} {
		if c.got != c.want {
			t.Errorf("a constant of ggfx is %d, and that of the driver %d", c.got, c.want)
		}
	}
	// The zero values are the defaults.
	var desc ggfx.IOSurfaceDesc
	if desc.YUVMatrix != ggfx.YUVMatrixDefault || desc.YUVRange != ggfx.YUVRangeDefault {
		t.Error("the zero IOSurfaceDesc does not have the default matrix and range")
	}
	var d3d ggfx.D3DSharedTextureDesc
	var dma ggfx.DMABufDesc
	if d3d.YUVMatrix != ggfx.YUVMatrixDefault || d3d.YUVRange != ggfx.YUVRangeDefault || dma.YUVMatrix != ggfx.YUVMatrixDefault || dma.YUVRange != ggfx.YUVRangeDefault {
		t.Error("the zero D3DSharedTextureDesc or DMABufDesc does not have the default matrix and range")
	}
}

// The three constructors import NV12, convert it with the matrix and range of their descriptor,
// and refuse a descriptor whose matrix or range is no constant.
func TestNV12PublicConstructors(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	const w, h = 8, 6
	newFrame := func() *render.NV12TestFrame {
		return render.NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	}
	dmabuf := func(handle uintptr, m ggfx.YUVMatrix, r ggfx.YUVRange) ggfx.DMABufDesc {
		return ggfx.DMABufDesc{
			Width: w, Height: h, FourCC: graphicsdriver.DRMFormatNV12,
			Planes: []ggfx.DMABufPlane{
				{FD: int(handle), Stride: w},
				{FD: int(handle), Stride: w, Offset: w * h},
			},
			YUVMatrix: m, YUVRange: r,
		}
	}

	for name, imp := range map[string]func(f *render.NV12TestFrame, m ggfx.YUVMatrix, r ggfx.YUVRange) (*ggfx.Image, error){
		"IOSurface": func(f *render.NV12TestFrame, m ggfx.YUVMatrix, r ggfx.YUVRange) (*ggfx.Image, error) {
			return ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: d.AddFrame(t, f), YUVMatrix: m, YUVRange: r}, nil)
		},
		"D3D": func(f *render.NV12TestFrame, m ggfx.YUVMatrix, r ggfx.YUVRange) (*ggfx.Image, error) {
			return ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: d.AddFrame(t, f), YUVMatrix: m, YUVRange: r}, nil)
		},
		"DMABuf": func(f *render.NV12TestFrame, m ggfx.YUVMatrix, r ggfx.YUVRange) (*ggfx.Image, error) {
			return ggfx.NewExternalDMABufImage(dmabuf(d.AddFrame(t, f), m, r), nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, c := range []struct {
				m     ggfx.YUVMatrix
				r     ggfx.YUVRange
				wantM graphicsdriver.YUVMatrix
				wantR graphicsdriver.YUVRange
			}{
				{ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited},
				{ggfx.YUVMatrixBT601, ggfx.YUVRangeFull, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull},
				{ggfx.YUVMatrixBT2020, ggfx.YUVRangeLimited, graphicsdriver.YUVMatrixBT2020, graphicsdriver.YUVRangeLimited},
				{ggfx.YUVMatrixBT709, ggfx.YUVRangeFull, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeFull},
			} {
				f := newFrame()
				img, err := imp(f, c.m, c.r)
				if err != nil {
					t.Fatalf("matrix %d, range %d: %v", c.m, c.r, err)
				}
				defer img.Deallocate()
				if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
					t.Errorf("Bounds() = %v, want %v", got, image.Rect(0, 0, w, h))
				}
				// The format is that of what is read and drawn: there is no NV12 pixel format.
				if got := img.Format(); got != ggfx.PixelFormatRGBA {
					t.Errorf("Format() = %v, want PixelFormatRGBA", got)
				}
				ref := reference(f, c.wantM, c.wantR)
				checkImage(t, fmt.Sprintf("matrix %d, range %d", c.m, c.r), img, func(x, y int) [4]byte {
					return ref.At8(float64(x)+0.5, float64(y)+0.5)
				}, 1)
			}

			for _, c := range []struct {
				m ggfx.YUVMatrix
				r ggfx.YUVRange
			}{
				{ggfx.YUVMatrixBT2020 + 1, ggfx.YUVRangeDefault},
				{ggfx.YUVMatrixDefault, ggfx.YUVRangeFull + 1},
				{255, 255},
			} {
				before := d.PlaneDisposals()
				if img, err := imp(newFrame(), c.m, c.r); err == nil || img != nil {
					t.Errorf("matrix %d, range %d: the import gave %v, %v, want an error", c.m, c.r, img, err)
				}
				if n := d.PlaneDisposals() - before; n != 0 {
					t.Errorf("matrix %d, range %d: the import that failed disposed %d planes", c.m, c.r, n)
				}
			}
		})
	}

	// An NV12 DMA-BUF has two planes and an even size.
	for name, mutate := range map[string]func(*ggfx.DMABufDesc){
		"odd width":         func(desc *ggfx.DMABufDesc) { desc.Width = w - 1 },
		"odd height":        func(desc *ggfx.DMABufDesc) { desc.Height = h - 1 },
		"one plane":         func(desc *ggfx.DMABufDesc) { desc.Planes = desc.Planes[:1] },
		"short Y stride":    func(desc *ggfx.DMABufDesc) { desc.Planes[0].Stride = w - 1 },
		"short CbCr stride": func(desc *ggfx.DMABufDesc) { desc.Planes[1].Stride = w / 2 },
	} {
		desc := dmabuf(d.AddFrame(t, newFrame()), ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault)
		mutate(&desc)
		if img, err := ggfx.NewExternalDMABufImage(desc, nil); err == nil || img != nil {
			t.Errorf("an NV12 DMA-BUF with %s was imported: %v, %v", name, img, err)
		}
	}
}

func TestNV12PublicReadback(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)

	for _, size := range []image.Point{{16, 10}, {7, 5}} {
		f := render.NewNV12TestFrame(size.X, size.Y, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeDefault)
		img := newNV12Image(t, d, f, ggfx.YUVMatrixDefault, ggfx.YUVRangeFull, nil)
		defer img.Deallocate()
		ref := reference(f, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull)
		want := func(x, y int) [4]byte { return ref.At8(float64(x)+0.5, float64(y)+0.5) }

		checkImage(t, "ReadPixels", img, want, 1)
		for y := range size.Y {
			for x := range size.X {
				e := want(x, y)
				c, ok := img.At(x, y).(color.RGBA)
				if !ok {
					t.Fatalf("At(%d, %d) is a %T, want a color.RGBA", x, y, img.At(x, y))
				}
				if g := [4]byte{c.R, c.G, c.B, c.A}; !near(g, e, 1) || c.A != 0xff {
					t.Fatalf("At(%d, %d) = %v, want %v within 1, opaque", x, y, g, e)
				}
				c64 := img.RGBA64At(x, y)
				if g := [4]byte{byte(c64.R >> 8), byte(c64.G >> 8), byte(c64.B >> 8), byte(c64.A >> 8)}; !near(g, e, 1) || c64.A != 0xffff {
					t.Fatalf("RGBA64At(%d, %d) = %v, want %v within 1, opaque", x, y, c64, e)
				}
			}
		}
		// Outside the image.
		for _, p := range []image.Point{{-1, 0}, {0, -1}, {size.X, 0}, {0, size.Y}} {
			if c := img.At(p.X, p.Y).(color.RGBA); c != (color.RGBA{}) {
				t.Errorf("At(%d, %d), outside the image, = %v, want zeros", p.X, p.Y, c)
			}
			if c := img.RGBA64At(p.X, p.Y); c != (color.RGBA64{}) {
				t.Errorf("RGBA64At(%d, %d), outside the image, = %v, want zeros", p.X, p.Y, c)
			}
		}

		// A sub-image reads its pixels, in the coordinates of the image.
		for _, r := range []image.Rectangle{
			image.Rect(1, 1, size.X-1, size.Y-1),
			image.Rect(size.X/2, 0, size.X, size.Y/2+1),
			image.Rect(size.X-1, size.Y-1, size.X, size.Y),
		} {
			sub := img.SubImage(r).(*ggfx.Image)
			if got := sub.Bounds(); got != r {
				t.Errorf("Bounds() of SubImage(%v) = %v", r, got)
			}
			if got := sub.Format(); got != ggfx.PixelFormatRGBA {
				t.Errorf("Format() of a sub-image = %v, want PixelFormatRGBA", got)
			}
			checkImage(t, fmt.Sprintf("ReadPixels of SubImage(%v)", r), sub, want, 1)
			c := sub.At(r.Min.X, r.Min.Y).(color.RGBA)
			if g := [4]byte{c.R, c.G, c.B, c.A}; !near(g, want(r.Min.X, r.Min.Y), 1) {
				t.Errorf("At of SubImage(%v) at its origin = %v, want %v", r, g, want(r.Min.X, r.Min.Y))
			}
			// A sub-image has none of the pixels around it.
			if c := sub.At(r.Min.X-1, r.Min.Y).(color.RGBA); r.Min.X > 0 && c != (color.RGBA{}) {
				t.Errorf("At of SubImage(%v) before its origin = %v, want zeros", r, c)
			}
		}
	}
	if n := d.PlaneReads(); n != 0 {
		t.Errorf("%d reads of a plane were tried", n)
	}
}

func TestNV12PublicDrawImage(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	const w, h = 12, 10
	const m, r = graphicsdriver.YUVMatrixBT2020, graphicsdriver.YUVRangeLimited
	f := render.NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	img := newNV12Image(t, d, f, ggfx.YUVMatrixBT2020, ggfx.YUVRangeLimited, nil)
	defer img.Deallocate()

	filters := map[ggfx.Filter]builtinshader.Filter{
		ggfx.FilterNearest:   builtinshader.FilterNearest,
		ggfx.FilterLinear:    builtinshader.FilterLinear,
		ggfx.FilterPixelated: builtinshader.FilterPixelated,
	}

	t.Run("translated", func(t *testing.T) {
		for filter, shaderFilter := range filters {
			dst := ggfx.NewImage(w+6, h+5)
			defer dst.Deallocate()
			dst.Fill(color.RGBA{R: 0x40, A: 0xff})
			op := &ggfx.DrawImageOptions{Filter: filter}
			op.GeoM.Translate(3, 2)
			dst.DrawImage(img, op)

			ref := reference(f, m, r)
			ref.Filter = shaderFilter
			checkImage(t, fmt.Sprintf("filter %d", filter), dst, func(x, y int) [4]byte {
				if !image.Pt(x, y).In(image.Rect(3, 2, 3+w, 2+h)) {
					return [4]byte{0x40, 0, 0, 0xff}
				}
				// Opaque: nothing of what was there is left.
				return ref.At8(float64(x-3)+0.5, float64(y-2)+0.5)
			}, 1)
		}
	})

	t.Run("scaled", func(t *testing.T) {
		for filter, shaderFilter := range filters {
			for _, scale := range []float64{2, 3} {
				dst := ggfx.NewImage(int(w*scale), int(h*scale))
				defer dst.Deallocate()
				op := &ggfx.DrawImageOptions{Filter: filter}
				op.GeoM.Scale(scale, scale)
				dst.DrawImage(img, op)

				ref := reference(f, m, r)
				ref.Filter = shaderFilter
				ref.Scale = [2]float64{scale, scale}
				checkImage(t, fmt.Sprintf("filter %d, x%g", filter, scale), dst, func(x, y int) [4]byte {
					return ref.At8((float64(x)+0.5)/scale, (float64(y)+0.5)/scale)
				}, 2)
			}
		}
	})

	// A draw that shrinks the image reads it as it is: there are no mipmaps of an NV12 image.
	t.Run("shrunk", func(t *testing.T) {
		dst := ggfx.NewImage(w/2, h/2)
		defer dst.Deallocate()
		op := &ggfx.DrawImageOptions{Filter: ggfx.FilterLinear}
		op.GeoM.Scale(0.5, 0.5)
		dst.DrawImage(img, op)

		ref := reference(f, m, r)
		ref.Filter = builtinshader.FilterLinear
		checkImage(t, "half the size", dst, func(x, y int) [4]byte {
			return ref.At8((float64(x)+0.5)*2, (float64(y)+0.5)*2)
		}, 2)
	})

	t.Run("color scale and blend", func(t *testing.T) {
		dst := ggfx.NewImage(w, h)
		defer dst.Deallocate()
		dst.Fill(color.RGBA{B: 0x80, A: 0xff})
		op := &ggfx.DrawImageOptions{}
		op.ColorScale.ScaleAlpha(0.5)
		dst.DrawImage(img, op)

		ref := reference(f, m, r)
		checkImage(t, "half transparent over blue", dst, func(x, y int) [4]byte {
			c := ref.At(float64(x)+0.5, float64(y)+0.5)
			over := func(src, dst float64) byte { return byte((src*0.5+dst*0.5)*255 + 0.5) }
			return [4]byte{over(c[0], 0), over(c[1], 0), over(c[2], float64(0x80)/255), 0xff}
		}, 2)
	})

	// A sub-image is drawn from its own pixels alone, in luma and in chroma: scaled up with the
	// linear filter, its edge does not take the color of the pixels around it.
	t.Run("sub-image", func(t *testing.T) {
		for _, sr := range []image.Rectangle{image.Rect(2, 2, 8, 6), image.Rect(3, 1, 10, 8), image.Rect(5, 5, 6, 6)} {
			for filter, shaderFilter := range filters {
				const scale = 3
				sub := img.SubImage(sr).(*ggfx.Image)
				dst := ggfx.NewImage(sr.Dx()*scale, sr.Dy()*scale)
				defer dst.Deallocate()
				op := &ggfx.DrawImageOptions{Filter: filter}
				op.GeoM.Scale(scale, scale)
				dst.DrawImage(sub, op)

				ref := &render.NV12Reference{Frame: f, Matrix: m, Range: r, Region: sr, Filter: shaderFilter, Scale: [2]float64{scale, scale}}
				checkImage(t, fmt.Sprintf("SubImage(%v), filter %d", sr, filter), dst, func(x, y int) [4]byte {
					return ref.At8(float64(sr.Min.X)+(float64(x)+0.5)/scale, float64(sr.Min.Y)+(float64(y)+0.5)/scale)
				}, 2)
			}
		}
	})
	if n := d.PlaneReads(); n != 0 {
		t.Errorf("%d reads of a plane were tried", n)
	}
}

// The chroma of a sub-image is that of its pixels: a block of another color next to it does not
// show at its edge, with any filter.
func TestNV12SubImageDoesNotBleed(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	const w, h = 8, 8
	f := render.NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	// Gray everywhere, but for the blocks right of and below the 4x4 pixels at the origin, which
	// are of a saturated color.
	for by := range h / 2 {
		for bx := range w / 2 {
			if bx < 2 && by < 2 {
				f.SetBlock(bx, by, 126, 128, 128)
			} else {
				f.SetBlock(bx, by, 81, 90, 240)
			}
		}
	}
	img := newNV12Image(t, d, f, ggfx.YUVMatrixBT709, ggfx.YUVRangeLimited, nil)
	defer img.Deallocate()
	sub := img.SubImage(image.Rect(0, 0, 4, 4)).(*ggfx.Image)

	for _, filter := range []ggfx.Filter{ggfx.FilterNearest, ggfx.FilterLinear, ggfx.FilterPixelated} {
		const scale = 4
		dst := ggfx.NewImage(4*scale, 4*scale)
		defer dst.Deallocate()
		op := &ggfx.DrawImageOptions{Filter: filter}
		op.GeoM.Scale(scale, scale)
		dst.DrawImage(sub, op)
		checkImage(t, fmt.Sprintf("filter %d", filter), dst, func(int, int) [4]byte { return [4]byte{128, 128, 128, 0xff} }, 2)

		// And the whole image does have the other color there.
		whole := ggfx.NewImage(w*scale, h*scale)
		defer whole.Deallocate()
		whole.DrawImage(img, op)
		c := whole.At(6*scale, 6*scale).(color.RGBA)
		if near([4]byte{c.R, c.G, c.B, c.A}, [4]byte{128, 128, 128, 0xff}, 16) {
			t.Fatalf("filter %d: the color of the other blocks is the gray %v", filter, c)
		}
	}
}

// DrawImages draws NV12 images and RGBA ones as DrawImage would each of them.
func TestNV12PublicDrawImages(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	const w, h = 8, 6
	f0 := render.NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull)
	f1 := render.NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited)
	for by := range h / 2 {
		for bx := range w / 2 {
			f1.SetBlock(bx, by, byte(40+20*bx+9*by), byte(60+30*bx), byte(200-25*by))
		}
	}
	nv0 := newNV12Image(t, d, f0, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault, nil)
	defer nv0.Deallocate()
	nv1 := newNV12Image(t, d, f1, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault, nil)
	defer nv1.Deallocate()
	rgba := ggfx.NewImage(w, h)
	defer rgba.Deallocate()
	rgba.Fill(color.RGBA{R: 0x20, G: 0x80, B: 0xe0, A: 0xff})

	draws := []ggfx.ImageDraw{
		{Image: rgba, X: 0, Y: 0},
		{Image: nv0, X: 10, Y: 0},
		{Image: rgba, X: 20, Y: 0},
		{Image: nv1, X: 0, Y: 8},
		{Image: nv0.SubImage(image.Rect(2, 2, 6, 5)).(*ggfx.Image), X: 10, Y: 8},
		{Image: nv1, X: 20, Y: 8},
	}
	draws[1].ColorScale.ScaleAlpha(1)
	draws[5].ColorScale.Scale(0.5, 0.5, 0.5, 0.5)

	for _, c := range []struct {
		name    string
		filter  ggfx.Filter
		a, b    float64 // the scale and what is added to the positions
		draws   []ggfx.ImageDraw
		wantNV0 image.Point // where the pixel (0, 0) of nv0 is drawn
	}{
		{"mixed", ggfx.FilterNearest, 1, 0, draws, image.Pt(10, 0)},
		{"mixed, translated", ggfx.FilterLinear, 1, 3, draws, image.Pt(13, 3)},
		{"mixed, scaled", ggfx.FilterNearest, 2, 1, draws, image.Pt(21, 1)},
		{"NV12 alone", ggfx.FilterNearest, 1, 0, draws[1:2], image.Pt(10, 0)},
		{"RGBA first", ggfx.FilterNearest, 1, 0, draws[:2], image.Pt(10, 0)},
	} {
		t.Run(c.name, func(t *testing.T) {
			const dw, dh = 64, 40
			op := &ggfx.DrawImageOptions{Filter: c.filter}
			op.GeoM.Scale(c.a, c.a)
			op.GeoM.Translate(c.b, c.b)

			got := ggfx.NewImage(dw, dh)
			defer got.Deallocate()
			before := d.Draws()
			got.DrawImages(c.draws, op)
			gotPix := make([]byte, 4*dw*dh)
			got.ReadPixels(gotPix)
			var nv12Draws int
			for _, dr := range c.draws {
				if dr.Image != rgba {
					nv12Draws++
				}
			}
			if n := d.Draws() - before; n != nv12Draws {
				t.Errorf("%d draws from planes reached the driver, want %d", n, nv12Draws)
			}

			// What DrawImage draws, one by one.
			want := ggfx.NewImage(dw, dh)
			defer want.Deallocate()
			for _, dr := range c.draws {
				each := &ggfx.DrawImageOptions{Filter: c.filter}
				each.GeoM.Translate(dr.X, dr.Y)
				each.GeoM.Scale(c.a, c.a)
				each.GeoM.Translate(c.b, c.b)
				each.ColorScale = dr.ColorScale
				want.DrawImage(dr.Image, each)
			}
			wantPix := make([]byte, 4*dw*dh)
			want.ReadPixels(wantPix)
			checkImage(t, "DrawImages", got, func(x, y int) [4]byte { return [4]byte(wantPix[4*(y*dw+x):]) }, 1)

			// And the pixels of the NV12 image are where they are drawn, converted.
			ref := reference(f0, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull)
			p := got.At(c.wantNV0.X, c.wantNV0.Y).(color.RGBA)
			if e := ref.At8(0.5, 0.5); !near([4]byte{p.R, p.G, p.B, p.A}, e, 2) {
				t.Errorf("the pixel at %v is %v, want the first of the NV12 image, %v", c.wantNV0, p, e)
			}
			_ = gotPix
		})
	}

	// A draw that cannot be drawn panics before any of them is drawn.
	t.Run("validated first", func(t *testing.T) {
		dst := ggfx.NewImage(32, 16)
		defer dst.Deallocate()
		before := d.Draws()
		func() {
			defer func() {
				if recover() == nil {
					t.Error("DrawImages of an image on itself did not panic")
				}
			}()
			dst.DrawImages([]ggfx.ImageDraw{{Image: nv0}, {Image: dst}}, nil)
		}()
		if n := d.Draws() - before; n != 0 {
			t.Errorf("%d draws were made before the panic", n)
		}
		checkImage(t, "the destination", dst, func(int, int) [4]byte { return [4]byte{} }, 0)
	})
}

func TestNV12PublicDrawTriangles(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	const w, h = 10, 8
	const m, r = graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeLimited
	f := render.NewNV12TestFrame(w, h, m, r)
	img := newNV12Image(t, d, f, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault, nil)
	defer img.Deallocate()

	filters := map[ggfx.Filter]builtinshader.Filter{
		ggfx.FilterNearest:   builtinshader.FilterNearest,
		ggfx.FilterLinear:    builtinshader.FilterLinear,
		ggfx.FilterPixelated: builtinshader.FilterPixelated,
	}
	addresses := map[ggfx.Address]builtinshader.Address{
		ggfx.AddressUnsafe:      builtinshader.AddressUnsafe,
		ggfx.AddressClampToZero: builtinshader.AddressClampToZero,
		ggfx.AddressRepeat:      builtinshader.AddressRepeat,
	}
	for _, src := range []*ggfx.Image{img, img.SubImage(image.Rect(2, 1, 8, 7)).(*ggfx.Image), img.SubImage(image.Rect(3, 3, 8, 6)).(*ggfx.Image)} {
		sr := src.Bounds()
		for filter, shaderFilter := range filters {
			for address, shaderAddress := range addresses {
				// The positions of the source the draw covers: past the image, but for an
				// unsafe draw, which stays in it.
				margin := 3
				if address == ggfx.AddressUnsafe {
					margin = 0
				}
				from := sr.Inset(-margin)
				const scale = 2
				dw, dh := from.Dx()*scale, from.Dy()*scale
				dst := ggfx.NewImage(dw, dh)
				defer dst.Deallocate()

				vs := []ggfx.Vertex{
					{DstX: 0, DstY: 0, SrcX: float32(from.Min.X), SrcY: float32(from.Min.Y), ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: float32(dw), DstY: 0, SrcX: float32(from.Max.X), SrcY: float32(from.Min.Y), ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: 0, DstY: float32(dh), SrcX: float32(from.Min.X), SrcY: float32(from.Max.Y), ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: float32(dw), DstY: float32(dh), SrcX: float32(from.Max.X), SrcY: float32(from.Max.Y), ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
				}
				dst.DrawTriangles(vs, []uint16{0, 1, 2, 1, 2, 3}, src, &ggfx.DrawTrianglesOptions{Filter: filter, Address: address})

				ref := &render.NV12Reference{Frame: f, Matrix: m, Range: r, Region: sr, Filter: shaderFilter, Address: shaderAddress, Scale: [2]float64{scale, scale}}
				checkImage(t, fmt.Sprintf("%v, filter %d, address %d", sr, filter, address), dst, func(x, y int) [4]byte {
					return ref.At8(float64(from.Min.X)+(float64(x)+0.5)/scale, float64(from.Min.Y)+(float64(y)+0.5)/scale)
				}, 2)
			}
		}
	}

	// Outside the image, a draw with AddressClampToZero draws nothing, and leaves what was there.
	dst := ggfx.NewImage(4, 4)
	defer dst.Deallocate()
	dst.Fill(color.RGBA{G: 0xff, A: 0xff})
	vs := []ggfx.Vertex{
		{DstX: 0, DstY: 0, SrcX: w + 2, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 4, DstY: 0, SrcX: w + 6, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 0, DstY: 4, SrcX: w + 2, SrcY: 4, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 4, DstY: 4, SrcX: w + 6, SrcY: 4, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
	}
	dst.DrawTriangles(vs, []uint32{0, 1, 2, 1, 2, 3}, img, &ggfx.DrawTrianglesOptions{Address: ggfx.AddressClampToZero})
	checkImage(t, "a draw from outside the image", dst, func(int, int) [4]byte { return [4]byte{0, 0xff, 0, 0xff} }, 0)
}

// A shader of the user's reads its sources as they are, and those of an NV12 image are planes of
// YCbCr: the draw is refused, with what to do instead.
func TestNV12PublicShaderDrawsPanic(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	const w, h = 8, 8
	f := render.NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	nv12 := newNV12Image(t, d, f, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault, nil)
	defer nv12.Deallocate()
	rgba := ggfx.NewImage(w, h)
	defer rgba.Deallocate()
	dst := ggfx.NewImage(w, h)
	defer dst.Deallocate()

	shader, err := ggfx.NewShader([]byte(`
fn fragment(v: Vertex) -> vec4f {
	return src0_at(v.src_pos);
}
`))
	if err != nil {
		t.Fatal(err)
	}
	defer shader.Deallocate()

	vs := []ggfx.Vertex{
		{DstX: 0, DstY: 0, SrcX: 0, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: w, DstY: 0, SrcX: w, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 0, DstY: h, SrcX: 0, SrcY: h, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: w, DstY: h, SrcX: w, SrcY: h, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
	}
	is := []uint16{0, 1, 2, 1, 2, 3}
	sub := nv12.SubImage(image.Rect(0, 0, w, h)).(*ggfx.Image)

	before := d.Draws()
	for name, c := range map[string]struct {
		op   func()
		want string
	}{
		"DrawTrianglesShader, first image": {func() {
			dst.DrawTrianglesShader(vs, is, shader, &ggfx.DrawTrianglesShaderOptions{Images: [4]*ggfx.Image{nv12}})
		}, "ggfx: DrawTrianglesShader cannot sample an NV12 external image directly; draw it to an RGBA image first"},
		"DrawTrianglesShader, last image": {func() {
			dst.DrawTrianglesShader(vs, is, shader, &ggfx.DrawTrianglesShaderOptions{Images: [4]*ggfx.Image{rgba, nil, nil, nv12}})
		}, "ggfx: DrawTrianglesShader cannot sample an NV12 external image directly; draw it to an RGBA image first"},
		"DrawTrianglesShader, sub-image": {func() {
			dst.DrawTrianglesShader(vs, is, shader, &ggfx.DrawTrianglesShaderOptions{Images: [4]*ggfx.Image{rgba, sub}})
		}, "ggfx: DrawTrianglesShader cannot sample an NV12 external image directly; draw it to an RGBA image first"},
		"DrawRectShader, first image": {func() {
			dst.DrawRectShader(w, h, shader, &ggfx.DrawRectShaderOptions{Images: [4]*ggfx.Image{nv12}})
		}, "ggfx: DrawRectShader cannot sample an NV12 external image directly; draw it to an RGBA image first"},
		"DrawRectShader, second image": {func() {
			dst.DrawRectShader(w, h, shader, &ggfx.DrawRectShaderOptions{Images: [4]*ggfx.Image{rgba, nv12}})
		}, "ggfx: DrawRectShader cannot sample an NV12 external image directly; draw it to an RGBA image first"},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if got := fmt.Sprint(recover()); got != c.want {
					t.Errorf("panicked with %q, want %q", got, c.want)
				}
			}()
			c.op()
		})
	}
	if n := d.Draws() - before; n != 0 {
		t.Errorf("%d draws from planes reached the driver", n)
	}
	checkImage(t, "the destination", dst, func(int, int) [4]byte { return [4]byte{} }, 0)

	// What the panic says to do works: the image drawn to an RGBA one is a source of the shader.
	conv := ggfx.NewImage(w, h)
	defer conv.Deallocate()
	conv.DrawImage(nv12, nil)
	dst.DrawRectShader(w, h, shader, &ggfx.DrawRectShaderOptions{Images: [4]*ggfx.Image{conv}})
	ref := reference(f, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited)
	checkImage(t, "the shader's draw of the converted image", dst, func(x, y int) [4]byte {
		return ref.At8(float64(x)+0.5, float64(y)+0.5)
	}, 1)
}

// An NV12 image is read-only, as any external image is, and is released once.
func TestNV12PublicLifecycle(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	f := render.NewNV12TestFrame(8, 6, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	var released atomic.Int64
	img := newNV12Image(t, d, f, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault, func() { released.Add(1) })

	other := ggfx.NewImage(8, 6)
	defer other.Deallocate()
	for name, op := range map[string]func(){
		"DrawImage": func() { img.DrawImage(other, nil) },
		"Fill":      func() { img.Fill(color.White) },
		"Clear":     func() { img.Clear() },
		"Set":       func() { img.Set(0, 0, color.White) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s on an NV12 image did not panic", name)
				}
			}()
			op()
		}()
	}

	dst := ggfx.NewImage(8, 6)
	defer dst.Deallocate()
	dst.DrawImage(img, nil)
	sub := img.SubImage(image.Rect(2, 2, 6, 4)).(*ggfx.Image)
	img.Deallocate()
	img.Deallocate()

	// The draw made before is drawn.
	ref := reference(f, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited)
	checkImage(t, "a draw made before Deallocate", dst, func(x, y int) [4]byte { return ref.At8(float64(x)+0.5, float64(y)+0.5) }, 1)

	// A draw from the deallocated image, or from a sub-image of it, draws nothing.
	before := d.Draws()
	dst.Clear()
	dst.DrawImage(img, nil)
	dst.DrawImage(sub, nil)
	checkImage(t, "a draw from a deallocated image", dst, func(int, int) [4]byte { return [4]byte{} }, 0)
	if n := d.Draws() - before; n != 0 {
		t.Errorf("%d draws from a deallocated image reached the driver", n)
	}

	if err := render.EndFrame(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for released.Load() == 0 || d.PlaneDisposals() < 2 {
		if _, err := render.PollExternalReleases(); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("onRelease was called %d times and %d planes were disposed after 5s", released.Load(), d.PlaneDisposals())
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if n := released.Load(); n != 1 {
		t.Errorf("onRelease was called %d times, want 1", n)
	}
	if n := d.PlaneDisposals(); n != 2 {
		t.Errorf("%d planes were disposed, want 2", n)
	}
}

func TestNV12NewImageFromImageAlphaFormat(t *testing.T) {
	d := render.UseNV12TestDriver(t, false)
	f := render.NewNV12TestFrame(6, 4, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	img := newNV12Image(t, d, f, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault, nil)
	defer img.Deallocate()

	alphaImg := ggfx.NewImageFromImageWithOptions(img, &ggfx.NewImageFromImageOptions{
		Format: ggfx.PixelFormatAlpha,
	})
	defer alphaImg.Deallocate()
	if alphaImg.Format() != ggfx.PixelFormatAlpha {
		t.Fatalf("Format() = %v, want PixelFormatAlpha", alphaImg.Format())
	}
	pix := make([]byte, 6*4)
	alphaImg.ReadPixels(pix)
	for i, b := range pix {
		if b != 0xff {
			t.Fatalf("alpha pixel[%d] = %#x, want 0xff (opaque)", i, b)
		}
	}
}
