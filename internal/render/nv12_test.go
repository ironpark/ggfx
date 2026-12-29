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

package render

import (
	"fmt"
	"image"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func importNV12(t *testing.T, d *NV12TestDriver, f *NV12TestFrame, m graphicsdriver.YUVMatrix, r graphicsdriver.YUVRange, onRelease func()) *Image {
	t.Helper()
	img, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: d.AddFrame(t, f), YUVMatrix: m, YUVRange: r}, onRelease)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// checkPixels compares the w x h pixels of got with want, each channel within tolerance.
func checkPixels(t *testing.T, what string, got []byte, w, h int, want func(x, y int) [4]byte, tolerance int) {
	t.Helper()
	var bad int
	for y := range h {
		for x := range w {
			g := [4]byte(got[4*(y*w+x):])
			e := want(x, y)
			for k := range g {
				if d := int(g[k]) - int(e[k]); d < -tolerance || d > tolerance {
					if bad < 5 {
						t.Errorf("%s: pixel (%d, %d) is %v, want %v within %d", what, x, y, g, e, tolerance)
					}
					bad++
					break
				}
			}
		}
	}
	if bad > 5 {
		t.Errorf("%s: %d of %d pixels are wrong", what, bad, w*h)
	}
}

func nearestRef(f *NV12TestFrame, m graphicsdriver.YUVMatrix, r graphicsdriver.YUVRange) *NV12Reference {
	return &NV12Reference{
		Frame:  f,
		Matrix: m,
		Range:  r,
		Region: image.Rect(0, 0, f.Width, f.Height),
	}
}

func TestNV12ImportMetadata(t *testing.T) {
	d := UseNV12TestDriver(t, false)

	const (
		def     = graphicsdriver.YUVMatrixDefault
		bt601   = graphicsdriver.YUVMatrixBT601
		bt709   = graphicsdriver.YUVMatrixBT709
		bt2020  = graphicsdriver.YUVMatrixBT2020
		rdef    = graphicsdriver.YUVRangeDefault
		limited = graphicsdriver.YUVRangeLimited
		full    = graphicsdriver.YUVRangeFull
	)
	for _, c := range []struct {
		name         string
		foundM, reqM graphicsdriver.YUVMatrix
		foundR, reqR graphicsdriver.YUVRange
		wantM        graphicsdriver.YUVMatrix
		wantR        graphicsdriver.YUVRange
	}{
		{name: "nothing found, nothing asked", wantM: bt709, wantR: limited},
		{name: "found", foundM: bt601, foundR: full, wantM: bt601, wantR: full},
		{name: "asked", reqM: bt2020, reqR: full, wantM: bt2020, wantR: full},
		{name: "asked over found", foundM: bt601, foundR: full, reqM: bt709, reqR: limited, wantM: bt709, wantR: limited},
		{name: "matrix asked, range found", foundM: bt601, foundR: full, reqM: bt2020, wantM: bt2020, wantR: full},
		{name: "range asked, matrix found", foundM: bt601, foundR: limited, reqR: full, wantM: bt601, wantR: full},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := NewNV12TestFrame(6, 4, c.foundM, c.foundR)
			imports := map[string]func() (*Image, error){
				"IOSurface": func() (*Image, error) {
					return NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: d.AddFrame(t, f), YUVMatrix: c.reqM, YUVRange: c.reqR}, nil)
				},
				"D3D": func() (*Image, error) {
					return NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: d.AddFrame(t, f), YUVMatrix: c.reqM, YUVRange: c.reqR}, nil)
				},
				"DMABuf": func() (*Image, error) {
					return NewExternalDMABufImage(graphicsdriver.DMABufDesc{
						Width: f.Width, Height: f.Height, FourCC: graphicsdriver.DRMFormatNV12, SyncFileFD: -1,
						Planes: []graphicsdriver.DMABufPlane{
							{FD: int(d.AddFrame(t, f)), Stride: uint32(f.Width)},
							{FD: 0, Stride: uint32(f.Width)},
						},
						YUVMatrix: c.reqM, YUVRange: c.reqR,
					}, nil)
				},
			}
			for name, imp := range imports {
				img, err := imp()
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				defer img.Deallocate()
				if !img.IsNV12() {
					t.Errorf("%s: IsNV12() = false", name)
				}
				if m, r := img.YUVMeta(); m != c.wantM || r != c.wantR {
					t.Errorf("%s: YUVMeta() = %d, %d, want %d, %d", name, m, r, c.wantM, c.wantR)
				}
				if w, h := img.Size(); w != 6 || h != 4 {
					t.Errorf("%s: Size() = %d, %d, want 6, 4", name, w, h)
				}
				if w, h := img.UVSize(); w != 3 || h != 2 {
					t.Errorf("%s: UVSize() = %d, %d, want 3, 2", name, w, h)
				}
				// The format of the image is that of what is drawn and read from it.
				if got := img.Format(); got != graphicsdriver.PixelFormatRGBA8 {
					t.Errorf("%s: Format() = %v, want RGBA8", name, got)
				}
				if !img.CanBeSource() {
					t.Errorf("%s: CanBeSource() = false", name)
				}
				if got, want := img.NV12Uniforms(image.Rect(0, 0, 6, 4)), graphicsdriver.NV12Uniforms(c.wantM, c.wantR, image.Rect(0, 0, 6, 4), 3, 2); got != want {
					t.Errorf("%s: NV12Uniforms = %v, want %v", name, got, want)
				}
			}
		})
	}

	// An image that is not NV12 has none of it.
	rgba := NewImage(4, 4, atlas.ImageTypeUnmanaged)
	defer rgba.Deallocate()
	if rgba.IsNV12() {
		t.Error("an RGBA image is NV12")
	}
	if w, h := rgba.UVSize(); w != 0 || h != 0 {
		t.Errorf("UVSize() of an RGBA image = %d, %d, want 0, 0", w, h)
	}
	if m, r := rgba.YUVMeta(); m != def || r != rdef {
		t.Errorf("YUVMeta() of an RGBA image = %d, %d, want the defaults", m, r)
	}
}

// An import with an invalid matrix or range gives no image, and releases nothing: the frame is
// still the caller's.
func TestNV12ImportRejectsInvalidYUVOptions(t *testing.T) {
	d := UseNV12TestDriver(t, false)
	f := NewNV12TestFrame(4, 4, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)

	var released atomic.Int64
	for _, desc := range []graphicsdriver.IOSurfaceDesc{
		{Surface: d.AddFrame(t, f), YUVMatrix: graphicsdriver.YUVMatrixBT2020 + 1},
		{Surface: d.AddFrame(t, f), YUVRange: graphicsdriver.YUVRangeFull + 1},
	} {
		img, err := NewExternalIOSurfaceImage(desc, func() { released.Add(1) })
		if err == nil || img != nil {
			t.Errorf("NewExternalIOSurfaceImage(%+v) = %v, %v, want an error", desc, img, err)
		}
	}
	if n := d.PlaneDisposals(); n != 0 {
		t.Errorf("%d planes were disposed by imports that failed", n)
	}
	if n := released.Load(); n != 0 {
		t.Errorf("onRelease was called %d times by imports that failed", n)
	}
}

func TestNV12ReadPixels(t *testing.T) {
	d := UseNV12TestDriver(t, false)

	for _, c := range []struct {
		w, h int
		m    graphicsdriver.YUVMatrix
		r    graphicsdriver.YUVRange
	}{
		{16, 16, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited},
		{32, 18, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull},
		{20, 12, graphicsdriver.YUVMatrixBT2020, graphicsdriver.YUVRangeLimited},
		{18, 34, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeFull},
		{22, 6, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeLimited},
		{8, 8, graphicsdriver.YUVMatrixBT2020, graphicsdriver.YUVRangeFull},
		// Odd sizes, as an IOSurface may have: the last column and row have a chroma texel of
		// their own.
		{5, 3, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited},
		{17, 9, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull},
		{2, 2, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited},
		{1, 1, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeFull},
	} {
		t.Run(fmt.Sprintf("%dx%d/matrix%d/range%d", c.w, c.h, c.m, c.r), func(t *testing.T) {
			f := NewNV12TestFrame(c.w, c.h, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
			img := importNV12(t, d, f, c.m, c.r, nil)
			defer img.Deallocate()
			ref := nearestRef(f, c.m, c.r)
			want := func(x, y int) [4]byte { return ref.At8(float64(x)+0.5, float64(y)+0.5) }

			// The whole image.
			pix := make([]byte, 4*c.w*c.h)
			img.ReadPixels(pix, image.Rect(0, 0, c.w, c.h))
			checkPixels(t, "ReadPixels of the image", pix, c.w, c.h, want, 1)

			// Its alpha is 1.
			for k := 3; k < len(pix); k += 4 {
				if pix[k] != 0xff {
					t.Fatalf("the alpha of pixel %d is %#x, want 0xff", k/4, pix[k])
				}
			}

			// Regions of it, at even and odd origins.
			for _, r := range []image.Rectangle{
				image.Rect(1, 1, c.w, c.h),
				image.Rect(0, 0, (c.w+1)/2, (c.h+1)/2),
				image.Rect(c.w/2, c.h/2, c.w, c.h),
				image.Rect(c.w-1, c.h-1, c.w, c.h),
				image.Rect(c.w/3, 0, c.w/3+1, c.h),
			} {
				if r.Empty() {
					continue
				}
				part := make([]byte, 4*r.Dx()*r.Dy())
				img.ReadPixels(part, r)
				checkPixels(t, fmt.Sprintf("ReadPixels of %v", r), part, r.Dx(), r.Dy(), func(x, y int) [4]byte {
					return want(r.Min.X+x, r.Min.Y+y)
				}, 1)
			}

			// A region that is not all in the image: transparent black around it.
			out := image.Rect(-2, -1, c.w+3, c.h+2)
			part := make([]byte, 4*out.Dx()*out.Dy())
			for k := range part {
				part[k] = 0xee
			}
			img.ReadPixels(part, out)
			checkPixels(t, fmt.Sprintf("ReadPixels of %v", out), part, out.Dx(), out.Dy(), func(x, y int) [4]byte {
				p := image.Pt(out.Min.X+x, out.Min.Y+y)
				if !p.In(image.Rect(0, 0, c.w, c.h)) {
					return [4]byte{}
				}
				return want(p.X, p.Y)
			}, 1)
			away := make([]byte, 4*2*2)
			for k := range away {
				away[k] = 0xee
			}
			img.ReadPixels(away, image.Rect(c.w+5, c.h+5, c.w+7, c.h+7))
			for k, v := range away {
				if v != 0 {
					t.Fatalf("byte %d of a region outside the image is %#x, want 0", k, v)
				}
			}

			// Pixel by pixel.
			for _, p := range []image.Point{{0, 0}, {c.w - 1, 0}, {0, c.h - 1}, {c.w - 1, c.h - 1}, {c.w / 2, c.h / 2}} {
				got := img.ReadPixel(p.X, p.Y)
				checkPixels(t, fmt.Sprintf("ReadPixel(%d, %d)", p.X, p.Y), got[:], 1, 1, func(int, int) [4]byte { return want(p.X, p.Y) }, 1)
			}
			for _, p := range []image.Point{{-1, 0}, {0, -1}, {c.w, 0}, {0, c.h}} {
				if got := img.ReadPixel(p.X, p.Y); got != [4]byte{} {
					t.Errorf("ReadPixel(%d, %d), outside the image, = %v, want zeros", p.X, p.Y, got)
				}
			}

			// Nothing of an external image is cached: the next frame of the producer is not known.
			if n := img.CachedPixelsSizeForTesting(); n != 0 {
				t.Errorf("%d bytes of pixels of an NV12 image are cached", n)
			}
		})
	}

	// The planes are not read: there is no RGBA in them. Every read was a draw.
	if n := d.PlaneReads(); n != 0 {
		t.Errorf("%d reads of a plane were tried", n)
	}
	if d.Draws() == 0 {
		t.Error("no read drew from the planes")
	}
}

// The matrix and the range of an image are what its pixels are converted with.
func TestNV12ReadPixelsUsesTheMatrixOfTheImage(t *testing.T) {
	d := UseNV12TestDriver(t, false)

	type key struct {
		m graphicsdriver.YUVMatrix
		r graphicsdriver.YUVRange
	}
	// One saturated color, in every block.
	const y, cb, cr = 120, 90, 200
	got := map[key][4]byte{}
	for m := graphicsdriver.YUVMatrixBT601; m <= graphicsdriver.YUVMatrixBT2020; m++ {
		for r := graphicsdriver.YUVRangeLimited; r <= graphicsdriver.YUVRangeFull; r++ {
			f := NewNV12TestFrame(4, 4, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
			for by := range 2 {
				for bx := range 2 {
					f.SetBlock(bx, by, y, cb, cr)
				}
			}
			img := importNV12(t, d, f, m, r, nil)
			defer img.Deallocate()
			p := img.ReadPixel(1, 2)
			want := nearestRef(f, m, r).At8(1.5, 2.5)
			checkPixels(t, fmt.Sprintf("matrix %d, range %d", m, r), p[:], 1, 1, func(int, int) [4]byte { return want }, 1)
			got[key{m, r}] = p
		}
	}
	for a, pa := range got {
		for b, pb := range got {
			if a == b {
				continue
			}
			var diff int
			for k := range 3 {
				d := int(pa[k]) - int(pb[k])
				diff += max(d, -d)
			}
			if diff < 4 {
				t.Errorf("%v and %v convert (%d, %d, %d) alike: %v and %v", a, b, y, cb, cr, pa, pb)
			}
		}
	}

	// Black, white and a gray, with the limited and the full range.
	for _, c := range []struct {
		r     graphicsdriver.YUVRange
		y     byte
		want  byte
		named string
	}{
		{graphicsdriver.YUVRangeLimited, 16, 0, "limited black"},
		{graphicsdriver.YUVRangeLimited, 235, 255, "limited white"},
		{graphicsdriver.YUVRangeLimited, 126, 128, "limited gray"},
		{graphicsdriver.YUVRangeLimited, 0, 0, "limited below black"},
		{graphicsdriver.YUVRangeLimited, 255, 255, "limited above white"},
		{graphicsdriver.YUVRangeFull, 0, 0, "full black"},
		{graphicsdriver.YUVRangeFull, 255, 255, "full white"},
		{graphicsdriver.YUVRangeFull, 128, 128, "full gray"},
	} {
		f := NewNV12TestFrame(2, 2, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
		f.SetBlock(0, 0, c.y, 128, 128)
		img := importNV12(t, d, f, graphicsdriver.YUVMatrixBT709, c.r, nil)
		defer img.Deallocate()
		p := img.ReadPixel(0, 0)
		checkPixels(t, c.named, p[:], 1, 1, func(int, int) [4]byte { return [4]byte{c.want, c.want, c.want, 0xff} }, 1)
	}
}

func TestNV12ReadPixelsOutsideAFrame(t *testing.T) {
	for _, singleThread := range []bool{false, true} {
		t.Run(fmt.Sprintf("singleThread=%t", singleThread), func(t *testing.T) {
			d := UseNV12TestDriver(t, singleThread)
			f := NewNV12TestFrame(18, 10, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull)
			var released atomic.Int64
			img := importNV12(t, d, f, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault, func() { released.Add(1) })
			ref := nearestRef(f, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull)
			want := func(x, y int) [4]byte { return ref.At8(float64(x)+0.5, float64(y)+0.5) }

			if err := EndFrame(); err != nil {
				t.Fatal(err)
			}
			pix := make([]byte, 4*18*10)
			// More than once: each read makes, draws to, reads and frees an image of its own.
			for range 3 {
				clear(pix)
				img.ReadPixels(pix, image.Rect(0, 0, 18, 10))
				checkPixels(t, "ReadPixels outside a frame", pix, 18, 10, want, 1)
			}
			p := img.ReadPixel(17, 9)
			checkPixels(t, "ReadPixel outside a frame", p[:], 1, 1, func(int, int) [4]byte { return want(17, 9) }, 1)

			// And in the next frame.
			if err := BeginFrame(); err != nil {
				t.Fatal(err)
			}
			clear(pix)
			img.ReadPixels(pix, image.Rect(0, 0, 18, 10))
			checkPixels(t, "ReadPixels in the next frame", pix, 18, 10, want, 1)

			if n := released.Load(); n != 0 {
				t.Errorf("onRelease was called %d times for an image that is in use", n)
			}
			img.Deallocate()
			if err := EndFrame(); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "onRelease", func() bool {
				if _, err := PollExternalReleases(); err != nil {
					t.Fatal(err)
				}
				return released.Load() == 1
			})
			if n := d.PlaneDisposals(); n != 2 {
				t.Errorf("%d planes were disposed, want 2", n)
			}
		})
	}
}

// drawNV12 draws the positions [s0, s1) of src, whose source region is sr, to all of a new image
// of the size dstSize with the NV12 shader of filter and address, and returns what was drawn.
func drawNV12(t *testing.T, src *Image, sr image.Rectangle, s0, s1 [2]float32, dstSize image.Point, filter builtinshader.Filter, address builtinshader.Address) []byte {
	t.Helper()
	dst := NewImage(dstSize.X, dstSize.Y, atlas.ImageTypeUnmanaged)
	defer dst.Deallocate()

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, float32(dstSize.X), float32(dstSize.Y), s0[0], s0[1], s1[0], s1[1], 1, 1, 1, 1)
	u := src.NV12Uniforms(sr)
	dst.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{src},
		vs,
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		image.Rect(0, 0, dstSize.X, dstSize.Y),
		[graphics.ShaderSrcImageCount]image.Rectangle{sr},
		atlas.NV12Shader(filter, address),
		u[:],
		true,
	)
	pix := make([]byte, 4*dstSize.X*dstSize.Y)
	dst.ReadPixels(pix, image.Rect(0, 0, dstSize.X, dstSize.Y))
	return pix
}

// Each of the nine shaders draws what the reference in Go does, from the whole image and from a
// region of it, at its size and scaled up. The textures of the planes are larger than the planes
// and the frame has other pixels around the region: a tap that is not clamped shows.
func TestNV12Shaders(t *testing.T) {
	d := UseNV12TestDriver(t, false)

	filters := map[string]builtinshader.Filter{
		"nearest":   builtinshader.FilterNearest,
		"linear":    builtinshader.FilterLinear,
		"pixelated": builtinshader.FilterPixelated,
	}
	addresses := map[string]builtinshader.Address{
		"unsafe":      builtinshader.AddressUnsafe,
		"clamptozero": builtinshader.AddressClampToZero,
		"repeat":      builtinshader.AddressRepeat,
	}
	type frame struct {
		w, h    int
		regions []image.Rectangle
	}
	for _, fr := range []frame{
		{16, 12, []image.Rectangle{image.Rect(0, 0, 16, 12), image.Rect(3, 1, 12, 8), image.Rect(4, 2, 10, 8), image.Rect(5, 5, 6, 6)}},
		{9, 7, []image.Rectangle{image.Rect(0, 0, 9, 7), image.Rect(1, 2, 8, 7), image.Rect(8, 6, 9, 7)}},
	} {
		const m, r = graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeLimited
		f := NewNV12TestFrame(fr.w, fr.h, m, r)
		img := importNV12(t, d, f, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault, nil)
		defer img.Deallocate()

		for filterName, filter := range filters {
			for addressName, address := range addresses {
				// The nearest filter has one tap, at the position of the fragment: a scale that
				// puts one on the edge between two texels has no one answer.
				scales := []float64{1, 2, 2.5, 3}
				if filter == builtinshader.FilterNearest {
					scales = []float64{1, 2, 3}
				}
				for _, sr := range fr.regions {
					for _, scale := range scales {
						name := fmt.Sprintf("%dx%d/%s/%s/%v/x%g", fr.w, fr.h, filterName, addressName, sr, scale)
						// How far past the region the draw goes: an unsafe draw stays in it.
						margin := 3
						if address == builtinshader.AddressUnsafe {
							margin = 0
						}
						src := sr.Inset(-margin)
						dstSize := image.Pt(int(float64(src.Dx())*scale), int(float64(src.Dy())*scale))
						sx, sy := float64(src.Dx())/float64(dstSize.X), float64(src.Dy())/float64(dstSize.Y)

						pix := drawNV12(t, img, sr,
							[2]float32{float32(src.Min.X), float32(src.Min.Y)},
							[2]float32{float32(src.Max.X), float32(src.Max.Y)},
							dstSize, filter, address)

						ref := &NV12Reference{Frame: f, Matrix: m, Range: r, Region: sr, Filter: filter, Address: address, Scale: [2]float64{1 / sx, 1 / sy}}
						checkPixels(t, name, pix, dstSize.X, dstSize.Y, func(x, y int) [4]byte {
							return ref.At8(float64(src.Min.X)+(float64(x)+0.5)*sx, float64(src.Min.Y)+(float64(y)+0.5)*sy)
						}, 2)
					}
				}
			}
		}
	}
	d.CheckFaults(t)
}

// At its size, a draw with any filter is the image: the linear filter of an NV12 image is exact
// at 1:1, as that of an RGBA image is.
func TestNV12FiltersAgreeAtFullSize(t *testing.T) {
	d := UseNV12TestDriver(t, false)
	const w, h = 13, 11
	f := NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeFull)
	img := importNV12(t, d, f, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault, nil)
	defer img.Deallocate()

	ref := nearestRef(f, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeFull)
	for filter := builtinshader.Filter(0); filter < builtinshader.FilterCount; filter++ {
		for address := builtinshader.Address(0); address < builtinshader.AddressCount; address++ {
			pix := drawNV12(t, img, image.Rect(0, 0, w, h), [2]float32{0, 0}, [2]float32{w, h}, image.Pt(w, h), filter, address)
			checkPixels(t, fmt.Sprintf("filter %d, address %d", filter, address), pix, w, h, func(x, y int) [4]byte {
				return ref.At8(float64(x)+0.5, float64(y)+0.5)
			}, 1)
		}
	}
}

// The color of the vertices scales what is drawn, as it does that of an RGBA image.
func TestNV12VertexColor(t *testing.T) {
	d := UseNV12TestDriver(t, false)
	const w, h = 8, 6
	f := NewNV12TestFrame(w, h, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited)
	img := importNV12(t, d, f, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault, nil)
	defer img.Deallocate()

	dst := NewImage(w, h, atlas.ImageTypeUnmanaged)
	defer dst.Deallocate()
	vs := make([]float32, 4*graphics.VertexFloatCount)
	// Half transparent, premultiplied, and with no blue.
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 0.5, 0.25, 0, 0.5)
	sr := image.Rect(0, 0, w, h)
	u := img.NV12Uniforms(sr)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{img}, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, sr,
		[graphics.ShaderSrcImageCount]image.Rectangle{sr}, atlas.NV12Shader(builtinshader.FilterNearest, builtinshader.AddressUnsafe), u[:], true)
	pix := make([]byte, 4*w*h)
	dst.ReadPixels(pix, sr)

	ref := nearestRef(f, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited)
	checkPixels(t, "a draw with a color", pix, w, h, func(x, y int) [4]byte {
		c := ref.At(float64(x)+0.5, float64(y)+0.5)
		return [4]byte{byte(c[0]*0.5*255 + 0.5), byte(c[1]*0.25*255 + 0.5), 0, 128}
	}, 1)
}

// An NV12 image is a source of DrawTriangles with an NV12 shader alone: the fast paths for quads
// draw with the RGBA shaders, and have no place for the chroma plane.
func TestNV12SourceGuards(t *testing.T) {
	d := UseNV12TestDriver(t, false)
	f := NewNV12TestFrame(8, 8, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	nv12 := importNV12(t, d, f, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault, nil)
	defer nv12.Deallocate()
	rgba := NewImage(8, 8, atlas.ImageTypeUnmanaged)
	defer rgba.Deallocate()
	dst := NewImage(8, 8, atlas.ImageTypeUnmanaged)
	defer dst.Deallocate()

	r := image.Rect(0, 0, 8, 8)
	shader := atlas.NV12Shader(builtinshader.FilterNearest, builtinshader.AddressUnsafe)
	u := nv12.NV12Uniforms(r)
	draw := func(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image) {
		vs := make([]float32, 4*graphics.VertexFloatCount)
		graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
		dst.DrawTriangles(srcs, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, r,
			[graphics.ShaderSrcImageCount]image.Rectangle{r, r}, shader, u[:], true)
	}

	before := d.Draws()
	for name, c := range map[string]struct {
		op   func()
		want string
	}{
		"DrawQuad": {func() {
			dst.DrawQuad(nv12, graphics.QuadInstance{}, graphicsdriver.BlendSourceOver, r, r, nil)
		}, "render: Image.DrawQuad: an NV12 external image cannot be drawn as a quad"},
		"DrawQuads": {func() {
			dst.DrawQuads([]*Image{rgba, nv12}, make([]float32, 2*4*graphics.VertexFloatCount), graphicsdriver.BlendSourceOver, r, []image.Rectangle{r, r}, nil)
		}, "render: Image.DrawQuads: an NV12 external image cannot be drawn as a quad"},
		"DrawQuadInstances": {func() {
			dst.DrawQuadInstances([]*Image{rgba, nv12}, []graphics.QuadInstance{{}, {}}, graphicsdriver.BlendSourceOver, r, []image.Rectangle{r, r}, nil)
		}, "render: Image.DrawQuadInstances: an NV12 external image cannot be drawn as a quad"},
		"DrawTriangles with an NV12 image as its second source": {func() {
			draw(dst, [graphics.ShaderSrcImageCount]*Image{rgba, nv12})
		}, "an NV12 external image must be the first source"},
		"DrawTriangles with a second source": {func() {
			draw(dst, [graphics.ShaderSrcImageCount]*Image{nv12, rgba})
		}, "the second source must be free for the chroma plane"},
		"DrawTriangles to an NV12 image": {func() {
			draw(nv12, [graphics.ShaderSrcImageCount]*Image{rgba})
		}, "external"},
		"WritePixels": {func() {
			nv12.WritePixels(make([]byte, 4*8*8), r)
		}, "external"},
		"Fill": {func() {
			nv12.Fill(1, 0, 0, 1, r)
		}, "external"},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				msg := fmt.Sprint(recover())
				if !strings.Contains(msg, c.want) {
					t.Errorf("panicked with %q, want a panic with %q", msg, c.want)
				}
			}()
			c.op()
		})
	}
	// A panic holds no lock: the images are still usable, and nothing was drawn.
	draw(dst, [graphics.ShaderSrcImageCount]*Image{nv12})
	pix := make([]byte, 4*8*8)
	dst.ReadPixels(pix, r)
	ref := nearestRef(f, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited)
	checkPixels(t, "a draw after the panics", pix, 8, 8, func(x, y int) [4]byte { return ref.At8(float64(x)+0.5, float64(y)+0.5) }, 1)
	if n := d.Draws() - before; n != 1 {
		t.Errorf("%d draws reached the driver, want the last one alone", n)
	}
}

// An image is both of its planes, and is released once, after both are disposed.
func TestNV12SingleOwnerRelease(t *testing.T) {
	newFrame := func() *NV12TestFrame {
		return NewNV12TestFrame(6, 4, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
	}
	settle := func(t *testing.T, d *NV12TestDriver, released *atomic.Int64, want int64) {
		t.Helper()
		waitFor(t, "onRelease", func() bool {
			if _, err := PollExternalReleases(); err != nil {
				t.Fatal(err)
			}
			return released.Load() >= want
		})
		waitFor(t, "the releaser to stop", func() bool {
			pending, err := PollExternalReleases()
			return err == nil && pending == 0 && !releaserRunning()
		})
		if n := released.Load(); n != want {
			t.Errorf("onRelease was called %d times, want %d", n, want)
		}
		if n := d.Releases(); int64(n) != want {
			t.Errorf("the driver released %d frames, want %d", n, want)
		}
		if n := d.PlaneDisposals(); int64(n) != 2*want {
			t.Errorf("%d planes were disposed, want %d: Y and chroma of each image", n, 2*want)
		}
		d.CheckFaults(t)
	}

	t.Run("deallocated inside a frame", func(t *testing.T) {
		d := UseNV12TestDriver(t, false)
		var released atomic.Int64
		img := importNV12(t, d, newFrame(), 0, 0, func() { released.Add(1) })
		img.Deallocate()
		// Twice is once.
		img.Deallocate()
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
		settle(t, d, &released, 1)
	})

	t.Run("deallocated outside a frame, while the GPU uses it", func(t *testing.T) {
		d := UseNV12TestDriver(t, false)
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
		d.SetBusy(true)
		var released atomic.Int64
		img := importNV12frameless(t, d, newFrame(), func() { released.Add(1) })
		img.Deallocate()

		// No frame is rendered: the releaser takes both planes to the driver.
		waitFor(t, "both planes to be disposed", func() bool { return d.PlaneDisposals() == 2 })
		if n := released.Load(); n != 0 {
			t.Fatalf("onRelease was called %d times while the GPU used the image", n)
		}
		d.SetBusy(false)
		settle(t, d, &released, 1)
	})

	t.Run("drawn and deallocated in one frame", func(t *testing.T) {
		d := UseNV12TestDriver(t, false)
		f := newFrame()
		var released atomic.Int64
		img := importNV12(t, d, f, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull, func() { released.Add(1) })

		dst := NewImage(6, 4, atlas.ImageTypeUnmanaged)
		defer dst.Deallocate()
		r := image.Rect(0, 0, 6, 4)
		vs := make([]float32, 4*graphics.VertexFloatCount)
		graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 6, 4, 0, 0, 6, 4, 1, 1, 1, 1)
		u := img.NV12Uniforms(r)
		dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{img}, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, r,
			[graphics.ShaderSrcImageCount]image.Rectangle{r}, atlas.NV12Shader(builtinshader.FilterNearest, builtinshader.AddressUnsafe), u[:], true)
		// The draw is not flushed yet: it keeps both planes until it is.
		img.Deallocate()

		pix := make([]byte, 4*6*4)
		dst.ReadPixels(pix, r)
		ref := nearestRef(f, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeFull)
		checkPixels(t, "a draw from an image deallocated after it", pix, 6, 4, func(x, y int) [4]byte { return ref.At8(float64(x)+0.5, float64(y)+0.5) }, 1)

		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
		settle(t, d, &released, 1)
	})

	t.Run("deferred deallocation that is discarded", func(t *testing.T) {
		d := UseNV12TestDriver(t, false)
		var released atomic.Int64
		img := importNV12(t, d, newFrame(), 0, 0, func() { released.Add(1) })
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
		img.Deallocate()
		// What was deferred to the next frame is dropped, but for the releases.
		DiscardDeferred()
		settle(t, d, &released, 1)
	})

	t.Run("collected", func(t *testing.T) {
		d := UseNV12TestDriver(t, false)
		var released atomic.Int64
		func() { importNV12(t, d, newFrame(), 0, 0, func() { released.Add(1) }) }()
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "onRelease of a collected image", func() bool {
			runtime.GC()
			return released.Load() == 1
		})
		settle(t, d, &released, 1)
	})

	t.Run("no onRelease", func(t *testing.T) {
		d := UseNV12TestDriver(t, false)
		img := importNV12(t, d, newFrame(), 0, 0, nil)
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
		img.Deallocate()
		// The frame is released all the same: what the driver holds of it is.
		var released atomic.Int64
		waitFor(t, "the frame to be released", func() bool {
			released.Store(int64(d.Releases()))
			return d.Releases() == 1
		})
		settle(t, d, &released, 1)
	})

	t.Run("many images", func(t *testing.T) {
		d := UseNV12TestDriver(t, false)
		const n = 8
		var released atomic.Int64
		var each [n]atomic.Int64
		imgs := make([]*Image, n)
		for k := range imgs {
			imgs[k] = importNV12(t, d, newFrame(), 0, 0, func() {
				each[k].Add(1)
				released.Add(1)
			})
		}
		// Some inside the frame, the others outside.
		for k := 0; k < n; k += 2 {
			imgs[k].Deallocate()
		}
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
		for k := 1; k < n; k += 2 {
			imgs[k].Deallocate()
		}
		settle(t, d, &released, n)
		for k := range each {
			if c := each[k].Load(); c != 1 {
				t.Errorf("onRelease of image %d was called %d times", k, c)
			}
		}
	})

	t.Run("single thread", func(t *testing.T) {
		d := UseNV12TestDriver(t, true)
		f := newFrame()
		var released atomic.Int64
		img := importNV12(t, d, f, 0, 0, func() { released.Add(1) })
		p := img.ReadPixel(3, 2)
		want := nearestRef(f, graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited).At8(3.5, 2.5)
		checkPixels(t, "ReadPixel", p[:], 1, 1, func(int, int) [4]byte { return want }, 1)
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}

		d.SetBusy(true)
		img.Deallocate()
		// Nothing runs but on the goroutine of the app: a poll takes the planes to the driver.
		pending, err := PollExternalReleases()
		if pending != 1 || err != nil {
			t.Fatalf("PollExternalReleases while the GPU is busy = %d, %v, want 1, nil", pending, err)
		}
		if n := d.PlaneDisposals(); n != 2 {
			t.Fatalf("%d planes were disposed by the poll, want 2", n)
		}
		if n := released.Load(); n != 0 {
			t.Fatalf("onRelease was called %d times while the GPU used the image", n)
		}
		d.SetBusy(false)
		settle(t, d, &released, 1)
	})
}

// importNV12frameless imports f outside a frame: its textures are made in one, which is ended.
func importNV12frameless(t *testing.T, d *NV12TestDriver, f *NV12TestFrame, onRelease func()) *Image {
	t.Helper()
	if err := BeginFrame(); err != nil {
		t.Fatal(err)
	}
	h := d.AddFrame(t, f)
	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}
	img, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: h}, onRelease)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// A deallocated image reads as nothing and draws nothing, and its planes are not given to the
// driver again.
func TestNV12DeallocatedImage(t *testing.T) {
	d := UseNV12TestDriver(t, false)
	img := importNV12(t, d, NewNV12TestFrame(6, 4, 0, 0), 0, 0, nil)
	r := image.Rect(0, 0, 6, 4)
	u := img.NV12Uniforms(r)
	img.Deallocate()

	if !img.IsNV12() {
		t.Error("IsNV12() of a deallocated image = false")
	}
	if w, h := img.UVSize(); w != 3 || h != 2 {
		t.Errorf("UVSize() of a deallocated image = %d, %d, want 3, 2", w, h)
	}

	before := d.Draws()
	dst := NewImage(6, 4, atlas.ImageTypeUnmanaged)
	defer dst.Deallocate()
	dst.Fill(0, 0, 1, 1, r)
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 6, 4, 0, 0, 6, 4, 1, 1, 1, 1)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{img}, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, r,
		[graphics.ShaderSrcImageCount]image.Rectangle{r}, atlas.NV12Shader(builtinshader.FilterNearest, builtinshader.AddressUnsafe), u[:], true)
	pix := make([]byte, 4*6*4)
	dst.ReadPixels(pix, r)
	checkPixels(t, "a draw from a deallocated image", pix, 6, 4, func(int, int) [4]byte { return [4]byte{0, 0, 0xff, 0xff} }, 0)
	if n := d.Draws() - before; n != 0 {
		t.Errorf("%d draws from a deallocated image reached the driver", n)
	}
}
