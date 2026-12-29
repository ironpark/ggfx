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
	"bytes"
	"fmt"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/bridge"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// glyphs makes n small images of different sizes and colors, as a text's glyphs are, with a
// large one among them that cannot share their atlas.
func glyphs(n int) []*ggfx.Image {
	var imgs []*ggfx.Image
	for k := range n {
		w, h := 3+k%5, 4+k%7
		if k == n/2 {
			w, h = 2100, 9 // too large for the atlas the others share
		}
		img := ggfx.NewImage(w, h)
		pix := make([]byte, 4*w*h)
		for p := 0; p < len(pix); p += 4 {
			pix[p], pix[p+1], pix[p+2], pix[p+3] = byte(40*k), byte(255-p), byte(p*7), 0xff
		}
		img.WritePixels(pix)
		imgs = append(imgs, img)
	}
	return imgs
}

func TestDrawImagesPaintsWhatDrawImageDoes(t *testing.T) {
	for _, filter := range []ggfx.Filter{ggfx.FilterNearest, ggfx.FilterLinear} {
		testDrawImagesPaintsWhatDrawImageDoes(t, filter, 1, 1)
	}
}

func TestDrawImagesLinearShrinkMatchesDrawImage(t *testing.T) {
	scales := [][2]float64{
		{0.9, 0.9},
		{0.6, 0.6},
		{0.5, 0.5},
		{0.49, 0.49},
		{0.25, 0.25},
		{0.4, 0.9},
	}
	for _, sc := range scales {
		testDrawImagesPaintsWhatDrawImageDoes(t, ggfx.FilterLinear, sc[0], sc[1])
	}
}

// TestMipmapSelectionMatchesIndependentBaseline checks DrawImage and DrawImages against an
// independent level-0 / level-1 baseline, including cases where destination-pixel snapping
// reduces edge scale below 0.5 (e.g. a 3x3 source scaled by 0.5 and translated by 0.25),
// rotation, reflection, and non-uniform scaling.
func TestMipmapSelectionMatchesIndependentBaseline(t *testing.T) {
	// 1. 3x3 patterned source: top-left 2x2 is red, right/bottom border is blue.
	// Level 1 is 1x1 = average of the top-left 2x2 = pure red (no blue).
	// Level 0 (DisableMipmaps) samples the right/bottom blue border at (1, 1).
	src3 := ggfx.NewImage(3, 3)
	defer src3.Deallocate()
	pix3 := make([]byte, 4*3*3)
	for y := range 3 {
		for x := range 3 {
			off := 4 * (y*3 + x)
			if x < 2 && y < 2 {
				pix3[off], pix3[off+1], pix3[off+2], pix3[off+3] = 0xff, 0, 0, 0xff
			} else {
				pix3[off], pix3[off+1], pix3[off+2], pix3[off+3] = 0, 0, 0xff, 0xff
			}
		}
	}
	src3.WritePixels(pix3)

	var geo3 ggfx.GeoM
	geo3.Scale(0.5, 0.5)
	geo3.Translate(0.25, 0.25)

	draw3 := func(mode string) color.RGBA {
		dst := ggfx.NewImage(4, 4)
		defer dst.Deallocate()
		op := &ggfx.DrawImageOptions{GeoM: geo3, Filter: ggfx.FilterLinear}
		switch mode {
		case "level0":
			op.DisableMipmaps = true
			dst.DrawImage(src3, op)
		case "drawImage":
			dst.DrawImage(src3, op)
		case "drawImages":
			dst.DrawImages([]ggfx.ImageDraw{{Image: src3}}, op)
		}
		return dst.At(1, 1).(color.RGBA)
	}
	cLevel0 := draw3("level0")
	cDrawImage := draw3("drawImage")
	cDrawImages := draw3("drawImages")
	if cLevel0.B < 0x80 {
		t.Fatalf("level-0 baseline at (1,1) expected blue from 3x3 border, got %v", cLevel0)
	}
	// Level 1 of a 3x3 image is 1x1 pure red (no blue channel at all).
	if cDrawImage.B != 0 || cDrawImage.R == 0 || cDrawImage.R != cDrawImage.A {
		t.Errorf("DrawImage 3x3 scale(0.5)+translate(0.25) at (1,1) = %v, want pure red from mip level 1 (level 0 was %v)", cDrawImage, cLevel0)
	}
	if cDrawImages != cDrawImage {
		t.Errorf("DrawImages 3x3 scale(0.5)+translate(0.25) at (1,1) = %v, want %v", cDrawImages, cDrawImage)
	}

	// 2. 64x64 alternating red/blue checkerboard: level 1 is uniform purple ~(128,0,128,255),
	// whereas level 0 preserves strong red/blue contrast across samples.
	const sz = 64
	checker := ggfx.NewImage(sz, sz)
	defer checker.Deallocate()
	pixC := make([]byte, 4*sz*sz)
	for y := range sz {
		for x := range sz {
			off := 4 * (y*sz + x)
			if (x+y)%2 == 0 {
				pixC[off], pixC[off+1], pixC[off+2], pixC[off+3] = 0xff, 0, 0, 0xff
			} else {
				pixC[off], pixC[off+1], pixC[off+2], pixC[off+3] = 0, 0, 0xff, 0xff
			}
		}
	}
	checker.WritePixels(pixC)

	// Independent level-1 reference image made by explicit 0.5x linear downsample.
	level1Ref := ggfx.NewImage(sz/2, sz/2)
	defer level1Ref.Deallocate()
	{
		var op ggfx.DrawImageOptions
		op.GeoM.Scale(0.5, 0.5)
		op.Filter = ggfx.FilterLinear
		op.DisableMipmaps = true
		level1Ref.DrawImage(checker, &op)
	}

	makeGeo := func(sx, sy, rot, tx, ty float64) ggfx.GeoM {
		var g ggfx.GeoM
		g.Scale(sx, sy)
		if rot != 0 {
			g.Rotate(rot)
		}
		g.Translate(tx, ty)
		return g
	}
	cases := []struct {
		name       string
		geo        ggfx.GeoM
		wantMipmap bool
	}{
		{"scale 0.9", makeGeo(0.9, 0.9, 0, 4, 4), false},
		{"scale 0.6", makeGeo(0.6, 0.6, 0, 4, 4), false},
		{"scale 0.49", makeGeo(0.49, 0.49, 0, 4, 4), true},
		{"rotation 45 at 0.6", makeGeo(0.6, 0.6, math.Pi/4, 48, 4), false},
		{"rotation 45 at 0.4", makeGeo(0.4, 0.4, math.Pi/4, 48, 4), true},
		{"reflection at 0.6", makeGeo(-0.6, 0.6, 0, 60, 4), false},
		{"reflection at 0.4", makeGeo(-0.4, 0.4, 0, 60, 4), true},
		{"non-uniform 0.4x0.9", makeGeo(0.4, 0.9, 0, 4, 4), false},
		{"non-uniform 0.4x0.45", makeGeo(0.4, 0.45, 0, 4, 4), true},
	}

	const dstW, dstH = 96, 96
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			render := func(src *ggfx.Image, geo ggfx.GeoM, disableMip, batched bool) []byte {
				dst := ggfx.NewImage(dstW, dstH)
				defer dst.Deallocate()
				op := &ggfx.DrawImageOptions{GeoM: geo, Filter: ggfx.FilterLinear, DisableMipmaps: disableMip}
				if batched {
					dst.DrawImages([]ggfx.ImageDraw{{Image: src}}, op)
				} else {
					dst.DrawImage(src, op)
				}
				out := make([]byte, 4*dstW*dstH)
				dst.ReadPixels(out)
				return out
			}

			var baseline []byte
			if tc.wantMipmap {
				// Independent mip-level-1 baseline: draw the explicit half-res image scaled by 2x
				// before tc.geo, with mipmaps disabled.
				var g ggfx.GeoM
				g.Scale(2, 2)
				g.Concat(tc.geo)
				baseline = render(level1Ref, g, true, false)
			} else {
				baseline = render(checker, tc.geo, true, false)
			}

			gotSingle := render(checker, tc.geo, false, false)
			gotBatch := render(checker, tc.geo, false, true)
			for p := range baseline {
				if abs(int(gotSingle[p])-int(baseline[p])) > 2 {
					t.Fatalf("DrawImage differs from independent baseline at (%d,%d): got %v, want %v",
						p/4%dstW, p/4/dstW, gotSingle[p&^3:p&^3+4], baseline[p&^3:p&^3+4])
				}
				if abs(int(gotBatch[p])-int(baseline[p])) > 2 {
					t.Fatalf("DrawImages differs from independent baseline at (%d,%d): got %v, want %v",
						p/4%dstW, p/4/dstW, gotBatch[p&^3:p&^3+4], baseline[p&^3:p&^3+4])
				}
			}
		})
	}
}

func testDrawImagesPaintsWhatDrawImageDoes(t *testing.T, filter ggfx.Filter, sx, sy float64) {
	imgs := glyphs(24)
	var tint ggfx.ColorScale
	tint.Scale(0.5, 0.8, 1, 0.75)
	var geoM ggfx.GeoM
	geoM.Scale(sx, sy)
	geoM.Translate(3.25, 5.5)

	paint := func(batched bool) []byte {
		dst := ggfx.NewImage(160, 120)
		dst.Fill(color.RGBA{0x10, 0x20, 0x30, 0xff})
		// A sub-image, as a clipped canvas draws into.
		sub := dst.SubImage(image.Rect(4, 6, 150, 110)).(*ggfx.Image)
		var draws []ggfx.ImageDraw
		for k, img := range imgs {
			d := ggfx.ImageDraw{Image: img, X: float64(k%8) * 17.5, Y: float64(k/8) * 31}
			if k%3 == 0 {
				d.ColorScale = tint
			}
			draws = append(draws, d)
		}
		op := &ggfx.DrawImageOptions{GeoM: geoM, Filter: filter}
		if batched {
			sub.DrawImages(draws, op)
		} else {
			for _, d := range draws {
				o := *op
				o.GeoM.Reset()
				o.GeoM.Translate(d.X, d.Y)
				o.GeoM.Concat(geoM)
				o.ColorScale = d.ColorScale
				sub.DrawImage(d.Image, &o)
			}
		}
		pix := make([]byte, 4*160*120)
		dst.ReadPixels(pix)
		return pix
	}
	// Linear filtering may differ by one between two paints of DrawImage itself, as GPUs round
	// (see sameColors).
	want := paint(false)
	got := paint(true)
	if !bytes.Equal(got, want) {
		for p := range want {
			if abs(int(got[p])-int(want[p])) > 1 {
				t.Fatalf("filter %d: pixel %d,%d differs: got %v, want %v", filter, p/4%160, p/4/160, got[p&^3:p&^3+4], want[p&^3:p&^3+4])
			}
		}
	}
}

// A later WritePixels to the second quad's image must not be hoisted ahead of a merged DrawImages.
func TestDrawImagesWritePixelsOrdering(t *testing.T) {
	red := color.RGBA{0xff, 0, 0, 0xff}
	green := color.RGBA{0, 0xff, 0, 0xff}
	blue := color.RGBA{0, 0, 0xff, 0xff}
	solid := func(c color.RGBA) []byte {
		pix := make([]byte, 4*8*8)
		for i := 0; i < len(pix); i += 4 {
			pix[i], pix[i+1], pix[i+2], pix[i+3] = c.R, c.G, c.B, c.A
		}
		return pix
	}
	img0 := ggfx.NewImage(8, 8)
	img1 := ggfx.NewImage(8, 8)
	img0.WritePixels(solid(red))
	img1.WritePixels(solid(green))

	dst := ggfx.NewImage(32, 16)
	dst.DrawImages([]ggfx.ImageDraw{
		{Image: img0, X: 0, Y: 0},
		{Image: img1, X: 16, Y: 0},
	}, nil)
	// Overwrite img1 after DrawImages in the same frame; dst must still keep green.
	img1.WritePixels(solid(blue))

	if got := dst.At(4, 4).(color.RGBA); got != red {
		t.Errorf("quad 0: got %v, want %v", got, red)
	}
	if got := dst.At(20, 4).(color.RGBA); got != green {
		t.Errorf("quad 1: got %v, want %v (later WritePixels was hoisted ahead of DrawImages)", got, green)
	}
}

// Drawing a shrunk sub-image with FilterLinear + AddressClampToZero scales srcRegions with mipmaps.
func TestDrawTrianglesMipmapClampToZeroSubImage(t *testing.T) {
	sheet := ggfx.NewImage(64, 64)
	red := color.RGBA{0xff, 0, 0, 0xff}
	sub := sheet.SubImage(image.Rect(32, 32, 64, 64)).(*ggfx.Image)
	sub.Fill(red)

	dst := ggfx.NewImage(16, 16)
	vs := []ggfx.Vertex{
		{DstX: 0, DstY: 0, SrcX: 32, SrcY: 32, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 8, DstY: 0, SrcX: 64, SrcY: 32, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 0, DstY: 8, SrcX: 32, SrcY: 64, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 8, DstY: 8, SrcX: 64, SrcY: 64, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
	}
	dst.DrawTriangles(vs, []uint16{0, 1, 2, 1, 2, 3}, sub, &ggfx.DrawTrianglesOptions{
		Filter:  ggfx.FilterLinear,
		Address: ggfx.AddressClampToZero,
	})
	if got := dst.At(4, 4).(color.RGBA); got != red {
		t.Errorf("dst.At(4, 4) = %v, want %v", got, red)
	}
}

type unreadableTestSurface struct{}

func (unreadableTestSurface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	return render.GraphicsDriver().NewImage(width, height, graphicsdriver.PixelFormatRGBA8)
}

func (unreadableTestSurface) FlipsY() bool { return false }
func (unreadableTestSurface) Dispose()     {}

// TestDrawImagesAtomicPreValidation verifies that DrawImages validates every entry before drawing
// any of them (including in the mipmap fallback path), so a nil, disposed, self, or unreadable
// screen entry later in the slice never leaves earlier entries partially rendered.
func TestDrawImagesAtomicPreValidation(t *testing.T) {
	valid := ggfx.NewImage(16, 16)
	defer valid.Deallocate()
	valid.Fill(color.RGBA{R: 0xff, A: 0xff})

	disposed := &ggfx.Image{}

	unreadableRenderScr := render.NewScreenImage(16, 16, unreadableTestSurface{})
	defer unreadableRenderScr.Dispose()
	unreadableScreen := bridge.Image[*ggfx.Image]().ScreenImage(nil, unreadableRenderScr)
	if unreadableScreen.CanBeSource() {
		t.Fatal("unreadableScreen.CanBeSource() = true, want false")
	}

	var shrinkGeo ggfx.GeoM
	shrinkGeo.Scale(0.25, 0.25)

	cases := []struct {
		name      string
		makeDraws func(dst *ggfx.Image) []ggfx.ImageDraw
		opts      *ggfx.DrawImageOptions
		want      string
	}{
		{
			name:      "second entry nil",
			makeDraws: func(*ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: nil}} },
			want:      "draws[1].Image to DrawImages must not be nil",
		},
		{
			name:      "second entry disposed",
			makeDraws: func(*ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: disposed}} },
			want:      "draws[1].Image to DrawImages must not be disposed",
		},
		{
			name:      "second entry self",
			makeDraws: func(dst *ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: dst}} },
			want:      "draws[1].Image to DrawImages must be different from the receiver",
		},
		{
			name: "second entry self sub-image",
			makeDraws: func(dst *ggfx.Image) []ggfx.ImageDraw {
				return []ggfx.ImageDraw{{Image: valid}, {Image: dst.SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image)}}
			},
			want: "draws[1].Image to DrawImages must be different from the receiver",
		},
		{
			name:      "second entry unreadable screen",
			makeDraws: func(*ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: unreadableScreen}} },
			want:      "draws[1].Image to DrawImages cannot be used as a rendering source",
		},
		{
			name:      "mipmap fallback with second entry nil",
			makeDraws: func(*ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: nil}} },
			opts:      &ggfx.DrawImageOptions{GeoM: shrinkGeo, Filter: ggfx.FilterLinear},
			want:      "draws[1].Image to DrawImages must not be nil",
		},
		{
			name:      "mipmap fallback with second entry disposed",
			makeDraws: func(*ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: disposed}} },
			opts:      &ggfx.DrawImageOptions{GeoM: shrinkGeo, Filter: ggfx.FilterLinear},
			want:      "draws[1].Image to DrawImages must not be disposed",
		},
		{
			name:      "mipmap fallback with second entry self",
			makeDraws: func(dst *ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: dst}} },
			opts:      &ggfx.DrawImageOptions{GeoM: shrinkGeo, Filter: ggfx.FilterLinear},
			want:      "draws[1].Image to DrawImages must be different from the receiver",
		},
		{
			name:      "mipmap fallback with second entry unreadable screen",
			makeDraws: func(*ggfx.Image) []ggfx.ImageDraw { return []ggfx.ImageDraw{{Image: valid}, {Image: unreadableScreen}} },
			opts:      &ggfx.DrawImageOptions{GeoM: shrinkGeo, Filter: ggfx.FilterLinear},
			want:      "draws[1].Image to DrawImages cannot be used as a rendering source",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := ggfx.NewImage(16, 16)
			defer dst.Deallocate()
			draws := tc.makeDraws(dst)

			var panicked any
			func() {
				defer func() { panicked = recover() }()
				dst.DrawImages(draws, tc.opts)
			}()
			if panicked == nil {
				t.Fatalf("expected panic containing %q, got none", tc.want)
			}
			if !strings.Contains(fmt.Sprint(panicked), tc.want) {
				t.Fatalf("panic = %q, want substring %q", fmt.Sprint(panicked), tc.want)
			}
			// Destination must remain completely transparent (no partial render of entry 0).
			if got := dst.At(2, 2).(color.RGBA); got != (color.RGBA{}) {
				t.Fatalf("partial render occurred before panic: dst.At(2, 2) = %v, want transparent", got)
			}
		})
	}
}

func TestDrawValidationPanics(t *testing.T) {
	dst := ggfx.NewImage(8, 8)
	defer dst.Deallocate()
	src := ggfx.NewImage(8, 8)
	defer src.Deallocate()
	sh, err := ggfx.NewShader([]byte(`fn fragment(v: Vertex) -> vec4f { return v.color; }`))
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Dispose()

	vs := []ggfx.Vertex{{DstX: 0, DstY: 0}, {DstX: 8, DstY: 0}, {DstX: 0, DstY: 8}}
	is := []uint16{0, 1, 2}

	cases := []struct {
		name string
		want string
		fn   func()
	}{
		{"DrawImage nil", "must not be nil", func() { dst.DrawImage(nil, nil) }},
		{"DrawImage invalid filter negative", "invalid Filter", func() { dst.DrawImage(src, &ggfx.DrawImageOptions{Filter: ggfx.Filter(-1)}) }},
		{"DrawImage invalid filter high", "invalid Filter", func() { dst.DrawImage(src, &ggfx.DrawImageOptions{Filter: ggfx.Filter(99)}) }},
		{"DrawImages invalid filter", "invalid Filter", func() {
			dst.DrawImages([]ggfx.ImageDraw{{Image: src}}, &ggfx.DrawImageOptions{Filter: ggfx.Filter(99)})
		}},
		{"DrawTriangles invalid filter", "invalid Filter", func() { dst.DrawTriangles(vs, is, src, &ggfx.DrawTrianglesOptions{Filter: ggfx.Filter(-1)}) }},
		{"DrawTriangles invalid address", "invalid Address", func() { dst.DrawTriangles(vs, is, src, &ggfx.DrawTrianglesOptions{Address: ggfx.Address(99)}) }},
		{"DrawRectShader nil shader", "must not be nil", func() { dst.DrawRectShader(8, 8, nil, nil) }},
		{"DrawTrianglesShader nil shader", "must not be nil", func() { dst.DrawTrianglesShader(vs, is, nil, nil) }},
		{"DrawTrianglesShader invalid DepthFunc", "invalid DepthFunc", func() {
			dst.DrawTrianglesShader(vs, is, sh, &ggfx.DrawTrianglesShaderOptions{DepthTest: ggfx.DepthFunc(99)})
		}},
		{"DrawTrianglesShader invalid CullMode", "invalid CullMode", func() {
			dst.DrawTrianglesShader(vs, is, sh, &ggfx.DrawTrianglesShaderOptions{CullMode: ggfx.CullMode(99)})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("%s: expected panic containing %q, got none", tc.name, tc.want)
				}
				if !strings.Contains(fmt.Sprint(r), tc.want) {
					t.Fatalf("%s: panic = %q, want substring %q", tc.name, fmt.Sprint(r), tc.want)
				}
			}()
			tc.fn()
		})
	}
}

func BenchmarkDrawImagesGlyphs(b *testing.B) {
	imgs := glyphs(80)
	dst := ggfx.NewImage(800, 200)
	draws := make([]ggfx.ImageDraw, len(imgs))
	for k, img := range imgs {
		draws[k] = ggfx.ImageDraw{Image: img, X: float64(k * 9)}
	}
	op := &ggfx.DrawImageOptions{}
	b.Run("DrawImage", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			for _, d := range draws {
				o := *op
				o.GeoM.Translate(d.X, d.Y)
				dst.DrawImage(d.Image, &o)
			}
			if i%16 == 15 {
				flushDraws(b, dst)
			}
		}
	})
	b.Run("DrawImages", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			dst.DrawImages(draws, op)
			if i%16 == 15 {
				flushDraws(b, dst)
			}
		}
	})
}

func BenchmarkFillDeferredSteady(b *testing.B) {
	const batchSize = 256
	dst := ggfx.NewImage(64, 64)
	defer dst.Deallocate()
	var clr color.Color = color.RGBA{R: 0x30, G: 0x60, B: 0x90, A: 0xff}

	if err := render.EndFrame(); err != nil {
		b.Fatalf("EndFrame: %v", err)
	}
	b.Cleanup(func() {
		render.DiscardDeferred()
		if err := render.BeginFrame(); err != nil {
			b.Errorf("BeginFrame cleanup: %v", err)
		}
	})

	for range batchSize {
		dst.Fill(clr)
	}
	render.DiscardDeferred()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		dst.Fill(clr)
		if i%batchSize == batchSize-1 {
			b.StopTimer()
			render.DiscardDeferred()
			b.StartTimer()
		}
	}
}

func BenchmarkDrawImagesDeferredSteady(b *testing.B) {
	const batchSize = 64
	imgs := glyphs(80)
	dst := ggfx.NewImage(800, 200)
	defer dst.Deallocate()
	draws := make([]ggfx.ImageDraw, len(imgs))
	for k, img := range imgs {
		draws[k] = ggfx.ImageDraw{Image: img, X: float64(k * 9)}
	}
	op := &ggfx.DrawImageOptions{}

	if err := render.EndFrame(); err != nil {
		b.Fatalf("EndFrame: %v", err)
	}
	b.Cleanup(func() {
		render.DiscardDeferred()
		if err := render.BeginFrame(); err != nil {
			b.Errorf("BeginFrame cleanup: %v", err)
		}
	})

	for range batchSize {
		dst.DrawImages(draws, op)
	}
	render.DiscardDeferred()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		dst.DrawImages(draws, op)
		if i%batchSize == batchSize-1 {
			b.StopTimer()
			render.DiscardDeferred()
			b.StartTimer()
		}
	}
}

// TestInstancedQuadsParityWithTriangles verifies pixel-exact parity between the index-free
// instanced quad fast path (DrawImage & DrawImages, both <= 85 inline and > 85 buffered batches,
// RGBA8 + A8 glyph sources, ColorScale tinting, negative flips, and interleaved DrawTriangles)
// and an independent DrawTriangles reference.
func TestInstancedQuadsParityWithTriangles(t *testing.T) {
	// RGBA8 source + A8 alpha glyph-like source.
	rgbaSrc := ggfx.NewImage(8, 8)
	defer rgbaSrc.Deallocate()
	rgbaPix := make([]byte, 8*8*4)
	for y := range 8 {
		for x := range 8 {
			off := (y*8 + x) * 4
			rgbaPix[off+0] = byte(40 + x*25)
			rgbaPix[off+1] = byte(30 + y*25)
			rgbaPix[off+2] = byte(200 - x*15)
			rgbaPix[off+3] = 255
		}
	}
	rgbaSrc.WritePixels(rgbaPix)

	alphaSrc := ggfx.NewImageWithOptions(image.Rect(0, 0, 8, 8), &ggfx.NewImageOptions{
		Unmanaged: true,
		Format:    ggfx.PixelFormatAlpha,
	})
	defer alphaSrc.Deallocate()
	alphaPix := make([]byte, 8*8)
	for y := range 8 {
		for x := range 8 {
			alphaPix[y*8+x] = byte((x + y*8) * 4)
		}
	}
	alphaSrc.WritePixels(alphaPix)

	const dstW, dstH = 256, 160
	var tint ggfx.ColorScale
	tint.Scale(0.9, 0.6, 0.3, 0.85)

	render := func(useTrianglesRef bool) []byte {
		dst := ggfx.NewImage(dstW, dstH)
		defer dst.Deallocate()
		dst.Fill(color.RGBA{0x12, 0x18, 0x22, 0xff})

		// 1. Large batch (> 85 quads to exercise buffered instanced path): 120 A8 glyphs.
		draws := make([]ggfx.ImageDraw, 120)
		for k := range draws {
			var cs ggfx.ColorScale
			if k%2 == 0 {
				cs = tint
			} else {
				cs.Scale(0.3, 0.8, 0.9, 1.0)
			}
			draws[k] = ggfx.ImageDraw{
				Image:      alphaSrc,
				X:          float64((k % 20) * 10),
				Y:          float64((k / 20) * 12),
				ColorScale: cs,
			}
		}
		if !useTrianglesRef {
			dst.DrawImages(draws, &ggfx.DrawImageOptions{Filter: ggfx.FilterNearest})
		} else {
			for _, d := range draws {
				cr, cg, cb, ca := d.ColorScale.R(), d.ColorScale.G(), d.ColorScale.B(), d.ColorScale.A()
				if cr == 0 && cg == 0 && cb == 0 && ca == 0 {
					cr, cg, cb, ca = 1, 1, 1, 1
				}
				x0, y0 := float32(d.X), float32(d.Y)
				x1, y1 := x0+8, y0+8
				vs := []ggfx.Vertex{
					{DstX: x0, DstY: y0, SrcX: 0, SrcY: 0, ColorR: cr, ColorG: cg, ColorB: cb, ColorA: ca},
					{DstX: x1, DstY: y0, SrcX: 8, SrcY: 0, ColorR: cr, ColorG: cg, ColorB: cb, ColorA: ca},
					{DstX: x0, DstY: y1, SrcX: 0, SrcY: 8, ColorR: cr, ColorG: cg, ColorB: cb, ColorA: ca},
					{DstX: x1, DstY: y1, SrcX: 8, SrcY: 8, ColorR: cr, ColorG: cg, ColorB: cb, ColorA: ca},
				}
				dst.DrawTriangles(vs, []uint16{0, 1, 2, 1, 2, 3}, alphaSrc, &ggfx.DrawTrianglesOptions{
					ColorScaleMode: ggfx.ColorScaleModePremultipliedAlpha,
					Filter:         ggfx.FilterNearest,
				})
			}
		}

		// 2. Interleaved DrawTriangles in the middle of the frame.
		// The triangle maps 30 pixels to 8 texels each way, so a texel edge falls every 3.75
		// pixels. At offsets of 10 and 100, columns 17 and 32 and rows 107 and 122 have their pixel
		// centers exactly on one, where nearest sampling rounds either way depending on where dst
		// is on the atlas. A 1/8 pixel offset keeps every pixel center off the texel edges.
		const o = 0.125
		triVerts := []ggfx.Vertex{
			{DstX: 10 + o, DstY: 100 + o, SrcX: 0, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
			{DstX: 40 + o, DstY: 100 + o, SrcX: 8, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
			{DstX: 25 + o, DstY: 130 + o, SrcX: 4, SrcY: 8, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		}
		dst.DrawTriangles(triVerts, []uint16{0, 1, 2}, rgbaSrc, &ggfx.DrawTrianglesOptions{
			ColorScaleMode: ggfx.ColorScaleModePremultipliedAlpha,
			Filter:         ggfx.FilterNearest,
		})

		// 3. Small batch (<= 85 quads) with horizontal flip (negative X scale) & sub-image.
		sub := rgbaSrc.SubImage(image.Rect(1, 1, 7, 7)).(*ggfx.Image)
		var flip ggfx.GeoM
		flip.Scale(-2, 2)
		flip.Translate(120, 96)
		if !useTrianglesRef {
			dst.DrawImage(sub, &ggfx.DrawImageOptions{GeoM: flip, Filter: ggfx.FilterNearest, ColorScale: tint})
		} else {
			vs := []ggfx.Vertex{
				{DstX: 120, DstY: 96, SrcX: 1, SrcY: 1, ColorR: 0.9, ColorG: 0.6, ColorB: 0.3, ColorA: 0.85},
				{DstX: 108, DstY: 96, SrcX: 7, SrcY: 1, ColorR: 0.9, ColorG: 0.6, ColorB: 0.3, ColorA: 0.85},
				{DstX: 120, DstY: 108, SrcX: 1, SrcY: 7, ColorR: 0.9, ColorG: 0.6, ColorB: 0.3, ColorA: 0.85},
				{DstX: 108, DstY: 108, SrcX: 7, SrcY: 7, ColorR: 0.9, ColorG: 0.6, ColorB: 0.3, ColorA: 0.85},
			}
			dst.DrawTriangles(vs, []uint16{0, 1, 2, 1, 2, 3}, rgbaSrc, &ggfx.DrawTrianglesOptions{
				ColorScaleMode: ggfx.ColorScaleModePremultipliedAlpha,
				Filter:         ggfx.FilterNearest,
			})
		}

		out := make([]byte, 4*dstW*dstH)
		dst.ReadPixels(out)
		return out
	}

	got := render(false)
	want := render(true)
	if !bytes.Equal(got, want) {
		for p := 0; p < len(want); p += 4 {
			if !bytes.Equal(got[p:p+4], want[p:p+4]) {
				t.Fatalf("pixel (%d,%d) mismatch: got %v, want %v", (p/4)%dstW, (p/4)/dstW, got[p:p+4], want[p:p+4])
			}
		}
	}
}

// TestDrawImageLinearSubUnitMergesDrawQuadBatch verifies O3: axis-aligned FilterLinear DrawImage
// calls that select mipmap level 0 (including [0.5, 1.0) scales, flips, non-uniform scales with
// one axis >= 0.5, and narrow 1px sources) stay on the DrawQuad fast path and merge into a single
// drawQuadsCommand with adjacent 1:1 DrawImage and DrawImages calls.
func TestDrawImageLinearSubUnitMergesDrawQuadBatch(t *testing.T) {
	src := ggfx.NewImageWithOptions(image.Rect(0, 0, 32, 32), &ggfx.NewImageOptions{Unmanaged: true})
	defer src.Deallocate()
	src.Fill(color.RGBA{R: 0x80, G: 0x40, B: 0xc0, A: 0xff})

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, 256, 64), &ggfx.NewImageOptions{Unmanaged: true})
	defer dst.Deallocate()
	dst.Fill(color.RGBA{A: 0xff})

	// Flush allocations and initial fills so only the measured draws count.
	var pixel [4]byte
	dst.SubImage(image.Rect(0, 0, 1, 1)).(*ggfx.Image).ReadPixels(pixel[:])

	var before ggfx.DebugInfo
	ggfx.ReadDebugInfo(&before)

	drawAt := func(sx, sy, tx, ty float64) {
		op := &ggfx.DrawImageOptions{Filter: ggfx.FilterLinear}
		op.GeoM.Scale(sx, sy)
		op.GeoM.Translate(tx, ty)
		dst.DrawImage(src, op)
	}

	// Interleave 1.0, [0.5, 1.0), flipped, non-uniform (>=0.5 on one axis), and DrawImages at 0.75.
	drawAt(1.0, 1.0, 0, 0)
	drawAt(0.9, 0.9, 36, 0)
	drawAt(0.75, 0.75, 70, 0)
	drawAt(0.6, 0.6, 100, 0)
	drawAt(0.5, 0.5, 125, 0)
	drawAt(-0.75, 0.75, 175, 0)
	drawAt(-0.6, -0.8, 205, 30)
	drawAt(0.4, 0.9, 210, 0)
	batchOp := &ggfx.DrawImageOptions{Filter: ggfx.FilterLinear}
	batchOp.GeoM.Scale(0.75, 0.75)
	batchOp.GeoM.Translate(0, 34)
	dst.DrawImages([]ggfx.ImageDraw{
		{Image: src, X: 0, Y: 0},
		{Image: src, X: 40, Y: 0},
		{Image: src, X: 80, Y: 0},
	}, batchOp)
	drawAt(1.0, 1.0, 100, 32)

	dst.SubImage(image.Rect(0, 0, 1, 1)).(*ggfx.Image).ReadPixels(pixel[:])

	var after ggfx.DebugInfo
	ggfx.ReadDebugInfo(&after)
	if got := after.Commands - before.Commands; got != 1 {
		t.Fatalf("interleaved FilterLinear [0.5, 1.0] DrawImage/DrawImages emitted %d commands, want 1 merged drawQuadsCommand", got)
	}

	// Narrow 1x16 source cannot generate level 1 (sizeForLevel(1, 1) == 0), so even at scale 0.25
	// it stays on DrawQuad and merges with a 1:1 draw of the same source.
	narrow := ggfx.NewImageWithOptions(image.Rect(0, 0, 1, 16), &ggfx.NewImageOptions{Unmanaged: true})
	defer narrow.Deallocate()
	narrow.Fill(color.RGBA{R: 0xff, G: 0xff, A: 0xff})
	narrow.SubImage(image.Rect(0, 0, 1, 1)).(*ggfx.Image).ReadPixels(pixel[:])

	ggfx.ReadDebugInfo(&before)
	narrowOp1 := &ggfx.DrawImageOptions{Filter: ggfx.FilterLinear}
	dst.DrawImage(narrow, narrowOp1)
	narrowOp2 := &ggfx.DrawImageOptions{Filter: ggfx.FilterLinear}
	narrowOp2.GeoM.Scale(0.25, 0.25)
	narrowOp2.GeoM.Translate(4, 0)
	dst.DrawImage(narrow, narrowOp2)
	dst.SubImage(image.Rect(0, 0, 1, 1)).(*ggfx.Image).ReadPixels(pixel[:])
	ggfx.ReadDebugInfo(&after)
	if got := after.Commands - before.Commands; got != 1 {
		t.Fatalf("narrow 1x16 FilterLinear scale 1.0 + 0.25 emitted %d commands, want 1 merged drawQuadsCommand", got)
	}
}

// TestDrawImageAndDrawImagesMipmapEdgeCases checks O3 parity across [0.5, 1.0), <0.5, flips,
// non-uniform, skewed, rotated, ColorScale/Blend/sub-image, and degenerate (zero/tiny/NaN/Inf)
// transforms for both DrawImage and DrawImages.
func TestDrawImageAndDrawImagesMipmapEdgeCases(t *testing.T) {
	const sz = 64
	checker := ggfx.NewImage(sz, sz)
	defer checker.Deallocate()
	pixC := make([]byte, 4*sz*sz)
	for y := range sz {
		for x := range sz {
			off := 4 * (y*sz + x)
			if (x+y)%2 == 0 {
				pixC[off], pixC[off+1], pixC[off+2], pixC[off+3] = 0xff, 0, 0, 0xff
			} else {
				pixC[off], pixC[off+1], pixC[off+2], pixC[off+3] = 0, 0, 0xff, 0xff
			}
		}
	}
	checker.WritePixels(pixC)

	level1Ref := ggfx.NewImage(sz/2, sz/2)
	defer level1Ref.Deallocate()
	{
		var op ggfx.DrawImageOptions
		op.GeoM.Scale(0.5, 0.5)
		op.Filter = ggfx.FilterLinear
		op.DisableMipmaps = true
		level1Ref.DrawImage(checker, &op)
	}

	var tint ggfx.ColorScale
	tint.Scale(0.8, 0.6, 0.9, 0.75)

	makeGeo := func(sx, sy, rot, skewX, skewY, tx, ty float64) ggfx.GeoM {
		var g ggfx.GeoM
		g.Scale(sx, sy)
		if skewX != 0 || skewY != 0 {
			g.Skew(skewX, skewY)
		}
		if rot != 0 {
			g.Rotate(rot)
		}
		g.Translate(tx, ty)
		return g
	}

	cases := []struct {
		name       string
		geo        ggfx.GeoM
		colorScale ggfx.ColorScale
		blend      ggfx.Blend
		wantMipmap bool
	}{
		{"scale 0.5 exact", makeGeo(0.5, 0.5, 0, 0, 0, 8, 8), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"scale 0.5001", makeGeo(0.5001, 0.5001, 0, 0, 0, 8, 8), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"scale 0.75 tinted BlendCopy", makeGeo(0.75, 0.75, 0, 0, 0, 8, 8), tint, ggfx.BlendCopy, false},
		{"scale 0.99", makeGeo(0.99, 0.99, 0, 0, 0, 4, 4), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"flip X 0.75", makeGeo(-0.75, 0.75, 0, 0, 0, 64, 8), tint, ggfx.BlendSourceOver, false},
		{"flip Y 0.75", makeGeo(0.75, -0.75, 0, 0, 0, 8, 64), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"flip XY 0.6", makeGeo(-0.6, -0.6, 0, 0, 0, 64, 64), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"flip XY 0.4 mipmap", makeGeo(-0.4, -0.4, 0, 0, 0, 48, 48), ggfx.ColorScale{}, ggfx.BlendSourceOver, true},
		{"non-uniform 0.9x0.4", makeGeo(0.9, 0.4, 0, 0, 0, 8, 8), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"skew 0.75", makeGeo(0.75, 0.75, 0, 0.25, 0.15, 8, 8), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"skew 0.35 mipmap", makeGeo(0.35, 0.35, 0, 0.25, 0.15, 16, 16), ggfx.ColorScale{}, ggfx.BlendSourceOver, true},
		{"rotate 0.7 at 0.6", makeGeo(0.6, 0.6, 0.7, 0, 0, 48, 8), ggfx.ColorScale{}, ggfx.BlendSourceOver, false},
		{"rotate 0.7 at 0.4 mipmap", makeGeo(0.4, 0.4, 0.7, 0, 0, 48, 8), ggfx.ColorScale{}, ggfx.BlendSourceOver, true},
	}

	const dstW, dstH = 96, 96
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paint := func(src *ggfx.Image, geo ggfx.GeoM, disableMip, batched bool) []byte {
				dst := ggfx.NewImage(dstW, dstH)
				defer dst.Deallocate()
				dst.Fill(color.RGBA{R: 0x10, G: 0x20, B: 0x30, A: 0xff})
				op := &ggfx.DrawImageOptions{
					GeoM:           geo,
					ColorScale:     tc.colorScale,
					Blend:          tc.blend,
					Filter:         ggfx.FilterLinear,
					DisableMipmaps: disableMip,
				}
				if batched {
					dst.DrawImages([]ggfx.ImageDraw{{Image: src, ColorScale: tc.colorScale}}, op)
				} else {
					dst.DrawImage(src, op)
				}
				out := make([]byte, 4*dstW*dstH)
				dst.ReadPixels(out)
				return out
			}

			var baseline []byte
			if tc.wantMipmap {
				var g ggfx.GeoM
				g.Scale(2, 2)
				g.Concat(tc.geo)
				baseline = paint(level1Ref, g, true, false)
			} else {
				baseline = paint(checker, tc.geo, true, false)
			}

			gotSingle := paint(checker, tc.geo, false, false)
			gotBatch := paint(checker, tc.geo, false, true)
			for p := range baseline {
				if abs(int(gotSingle[p])-int(baseline[p])) > 2 {
					t.Fatalf("DrawImage differs from baseline at (%d,%d): got %v, want %v",
						p/4%dstW, p/4/dstW, gotSingle[p&^3:p&^3+4], baseline[p&^3:p&^3+4])
				}
				if abs(int(gotBatch[p])-int(baseline[p])) > 2 {
					t.Fatalf("DrawImages differs from baseline at (%d,%d): got %v, want %v",
						p/4%dstW, p/4/dstW, gotBatch[p&^3:p&^3+4], baseline[p&^3:p&^3+4])
				}
			}
		})
	}

	// Sub-image source at scale 0.75 with FilterLinear must match DisableMipmaps: true pixel-for-pixel.
	t.Run("subImage 0.75", func(t *testing.T) {
		sub := checker.SubImage(image.Rect(8, 8, 40, 40)).(*ggfx.Image)
		var g ggfx.GeoM
		g.Scale(0.75, 0.75)
		g.Translate(4, 4)

		run := func(disableMip, batched bool) []byte {
			dst := ggfx.NewImage(48, 48)
			defer dst.Deallocate()
			op := &ggfx.DrawImageOptions{GeoM: g, Filter: ggfx.FilterLinear, DisableMipmaps: disableMip}
			if batched {
				dst.DrawImages([]ggfx.ImageDraw{{Image: sub}}, op)
			} else {
				dst.DrawImage(sub, op)
			}
			out := make([]byte, 4*48*48)
			dst.ReadPixels(out)
			return out
		}
		want := run(true, false)
		gotSingle := run(false, false)
		gotBatch := run(false, true)
		if !bytes.Equal(gotSingle, want) {
			t.Fatalf("DrawImage sub-image at 0.75 differed from DisableMipmaps baseline")
		}
		if !bytes.Equal(gotBatch, want) {
			t.Fatalf("DrawImages sub-image at 0.75 differed from DisableMipmaps baseline")
		}
	})

	// Degenerate scales (zero, tiny, NaN, Inf*0) must not panic or diverge between DrawImage and DrawImages.
	t.Run("degenerate scales", func(t *testing.T) {
		src := ggfx.NewImage(16, 16)
		defer src.Deallocate()
		src.Fill(color.RGBA{R: 0xff, A: 0xff})

		bg := color.RGBA{G: 0x40, A: 0xff}
		degen := []struct {
			name   string
			sx, sy float64
		}{
			{"zero", 0, 0},
			{"zero X", 0, 0.75},
			{"zero Y", 0.75, 0},
			{"tiny 1e-8", 1e-8, 1e-8},
			{"NaN X", math.NaN(), 1},
			{"NaN Y", 1, math.NaN()},
			{"NaN XY", math.NaN(), math.NaN()},
			{"Inf*0", math.Inf(1), 0},
		}
		for _, tc := range degen {
			t.Run(tc.name, func(t *testing.T) {
				var g ggfx.GeoM
				g.Scale(tc.sx, tc.sy)
				run := func(disableMip, batched bool) []byte {
					dst := ggfx.NewImage(16, 16)
					defer dst.Deallocate()
					dst.Fill(bg)
					op := &ggfx.DrawImageOptions{GeoM: g, Filter: ggfx.FilterLinear, DisableMipmaps: disableMip}
					if batched {
						dst.DrawImages([]ggfx.ImageDraw{{Image: src}}, op)
					} else {
						dst.DrawImage(src, op)
					}
					out := make([]byte, 4*16*16)
					dst.ReadPixels(out)
					return out
				}
				want := run(true, false)
				gotSingle := run(false, false)
				gotBatch := run(false, true)
				if !bytes.Equal(gotSingle, want) {
					t.Fatalf("DrawImage(%s) differed from DisableMipmaps baseline", tc.name)
				}
				if !bytes.Equal(gotBatch, want) {
					t.Fatalf("DrawImages(%s) differed from DisableMipmaps baseline", tc.name)
				}
			})
		}
	})
}

func TestDrawImagesStaleSubImagePanicsBeforeDrawing(t *testing.T) {
	src1 := ggfx.NewImage(8, 8)
	defer src1.Deallocate()
	src1.Fill(color.RGBA{R: 0xff, A: 0xff})

	parent := ggfx.NewImage(8, 8)
	defer parent.Deallocate()
	parent.Fill(color.RGBA{B: 0xff, A: 0xff})
	stale := parent.SubImage(image.Rect(0, 0, 4, 4)).(*ggfx.Image)
	parent.SetOrigin(image.Pt(1, 1))

	dst := ggfx.NewImage(16, 16)
	defer dst.Deallocate()
	bg := color.RGBA{G: 0x40, A: 0xff}
	dst.Fill(bg)

	// Trigger the drawImagesOneByOne fallback via linear downscale (mipmap path),
	// with a valid first entry and a stale sub-image second entry.
	var op ggfx.DrawImageOptions
	op.Filter = ggfx.FilterLinear
	op.GeoM.Scale(0.25, 0.25)

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		dst.DrawImages([]ggfx.ImageDraw{
			{Image: src1, X: 0, Y: 0},
			{Image: stale, X: 8, Y: 0},
		}, &op)
	}()
	if !panicked {
		t.Fatal("DrawImages with stale sub-image did not panic")
	}

	// Destination must remain completely untouched after recovering the panic.
	for y := range 16 {
		for x := range 16 {
			if got := dst.At(x, y).(color.RGBA); got != bg {
				t.Fatalf("pixel (%d,%d) = %v after recovered panic, want untouched %v", x, y, got, bg)
			}
		}
	}
}
