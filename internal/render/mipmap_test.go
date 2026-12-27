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

package render

import (
	"image"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func TestMipmapLevelFromDistance(t *testing.T) {
	testCases := []struct {
		name string
		dx0  float32
		dy0  float32
		dx1  float32
		dy1  float32
		sx0  float32
		sy0  float32
		sx1  float32
		sy1  float32
		want int
	}{
		{
			name: "same size",
			dx0:  0, dy0: 0, dx1: 100, dy1: 100,
			sx0: 0, sy0: 0, sx1: 100, sy1: 100,
			want: 0,
		},
		{
			name: "scale 0.5",
			dx0:  0, dy0: 0, dx1: 50, dy1: 50,
			sx0: 0, sy0: 0, sx1: 100, sy1: 100,
			want: 0,
		},
		{
			name: "scale 0.01",
			dx0:  0, dy0: 0, dx1: 10, dy1: 10,
			sx0: 0, sy0: 0, sx1: 100, sy1: 100,
			want: 3,
		},
		{
			name: "extremely small scale",
			dx0:  0, dy0: 0, dx1: 1e-7, dy1: 1e-7,
			sx0: 0, sy0: 0, sx1: 4096, sy1: 4096,
			want: 6,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := mipmapLevelFromDistance(tc.dx0, tc.dy0, tc.dx1, tc.dy1, tc.sx0, tc.sy0, tc.sx1, tc.sy1)
			if got != tc.want {
				t.Errorf("mipmapLevelFromDistance: got: %d, want: %d", got, tc.want)
			}
		})
	}
}

func TestQuadUsesMipmap(t *testing.T) {
	cos45 := float32(math.Cos(math.Pi / 4))
	sin45 := float32(math.Sin(math.Pi / 4))
	testCases := []struct {
		name       string
		w, h       float32
		a, b, c, d float32
		tx, ty     float32
		want       bool
	}{
		{"identity", 64, 64, 1, 0, 0, 1, 0, 0, false},
		{"scale 0.9", 64, 64, 0.9, 0, 0, 0.9, 0, 0, false},
		{"scale 0.6", 64, 64, 0.6, 0, 0, 0.6, 0, 0, false},
		{"scale 0.5 no snap shrink", 64, 64, 0.5, 0, 0, 0.5, 0, 0, false},
		{"3x3 scale 0.5 translate 0.25 snaps to level 1", 3, 3, 0.5, 0, 0, 0.5, 0.25, 0.25, true},
		{"16x16 scale 0.49 snaps up to 8px (level 0)", 16, 16, 0.49, 0, 0, 0.49, 0, 0, false},
		{"scale 0.49", 64, 64, 0.49, 0, 0, 0.49, 0, 0, true},
		{"scale 0.25", 64, 64, 0.25, 0, 0, 0.25, 0, 0, true},
		{"non-uniform 0.4x1.0", 64, 64, 0.4, 0, 0, 1.0, 0, 0, false},
		{"non-uniform 1.0x0.4", 64, 64, 1.0, 0, 0, 0.4, 0, 0, false},
		{"non-uniform 0.4x0.45", 64, 64, 0.4, 0, 0, 0.45, 0, 0, true},
		{"rotated 45 deg at 0.6", 64, 64, 0.6 * cos45, -0.6 * sin45, 0.6 * sin45, 0.6 * cos45, 0, 0, false},
		{"rotated 45 deg at 0.49", 64, 64, 0.49 * cos45, -0.49 * sin45, 0.49 * sin45, 0.49 * cos45, 0, 0, true},
		{"reflected at 0.6", 64, 64, -0.6, 0, 0, 0.6, 64, 0, false},
		{"reflected at 0.49", 64, 64, -0.49, 0, 0, 0.49, 64, 0, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var vs [4 * graphics.VertexFloatCount]float32
			graphics.QuadVerticesFromSrcAndMatrix(vs[:], 0, 0, tc.w, tc.h, tc.a, tc.b, tc.c, tc.d, tc.tx, tc.ty, 1, 1, 1, 1)
			if got := QuadUsesMipmap(vs[:]); got != tc.want {
				t.Errorf("QuadUsesMipmap(%s) = %v, want %v", tc.name, got, tc.want)
			}
			if tc.b == 0 && tc.c == 0 {
				q := graphics.QuadInstanceFromSrcAndScale(0, 0, tc.w, tc.h, tc.a, tc.d, tc.tx, tc.ty, 1, 1, 1, 1)
				if got := QuadInstanceUsesMipmap(q); got != tc.want {
					t.Errorf("QuadInstanceUsesMipmap(%s) = %v, want %v", tc.name, got, tc.want)
				}
			}
		})
	}
}

// TestQuadInstanceUsesMipmapCrossCheck verifies [core_api_render-O3]: QuadInstanceUsesMipmap
// matches ExpandQuadInstances + QuadUsesMipmap bit for bit across regular scales, [0.5, 1.0),
// flipped/negative axes, tiny/fractional/subnormal/overflow/underflow spans, NaN/Inf/zero edges,
// and a randomized sweep.
func TestQuadInstanceUsesMipmapCrossCheck(t *testing.T) {
	check := func(name string, q graphics.QuadInstance) {
		t.Helper()
		var vs [4 * graphics.VertexFloatCount]float32
		graphics.ExpandQuadInstances(vs[:], []graphics.QuadInstance{q})
		want := QuadUsesMipmap(vs[:])
		got := QuadInstanceUsesMipmap(q)
		if got != want {
			t.Errorf("%s: QuadInstanceUsesMipmap(%+v) = %v, want %v", name, q, got, want)
		}
	}

	// 1. Regular scales, [0.5, 1.0) boundary, and snapped QuadInstanceFromSrcAndScale cases.
	scales := []float32{
		2.0, 1.0, 0.999, 0.9, 0.75, math.Nextafter32(0.5, 1), 0.5, math.Nextafter32(0.5, 0),
		0.499, 0.49, 0.25, 0.24, 0.1, 0.01, -0.6, -0.5, -0.49, -0.25, 0,
	}
	sizes := []float32{1, 2, 3, 4, 7, 15, 16, 64, 103}
	offsets := []float32{0, 0.25, 0.5, -10.25}
	for _, w := range sizes {
		for _, h := range sizes {
			for _, sx := range scales {
				for _, sy := range []float32{sx, 1.0, 0.49, -0.49} {
					for _, tx := range offsets {
						q := graphics.QuadInstanceFromSrcAndScale(0, 0, w, h, sx, sy, tx, tx, 1, 1, 1, 1)
						check("scale-grid", q)
					}
				}
			}
		}
	}

	// 2. Explicit edge cases: flips, tiny/fractional/subnormal, underflow, overflow, NaN, Inf, zero.
	posInf := float32(math.Inf(1))
	negInf := float32(math.Inf(-1))
	nan := float32(math.NaN())
	negZero := float32(math.Copysign(0, -1))

	edgeCases := []struct {
		name string
		q    graphics.QuadInstance
	}{
		{"zero dst and src", graphics.QuadInstance{}},
		{"negZero dst and src", graphics.QuadInstance{DstX0: negZero, DstY0: negZero, DstX1: negZero, DstY1: negZero, SrcX0: negZero, SrcY0: negZero, SrcX1: negZero, SrcY1: negZero}},
		{"zero src X", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: 5, SrcY0: 0, SrcX1: 5, SrcY1: 10}},
		{"zero src Y", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: 0, SrcY0: 5, SrcX1: 10, SrcY1: 5}},
		{"zero dst X", graphics.QuadInstance{DstX0: 2, DstY0: 0, DstX1: 2, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"zero dst Y", graphics.QuadInstance{DstX0: 0, DstY0: 2, DstX1: 1, DstY1: 2, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"flipped src X and Y", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 10, DstY1: 10, SrcX0: 40, SrcY0: 40, SrcX1: 0, SrcY1: 0}},
		{"flipped dst X and Y", graphics.QuadInstance{DstX0: 10, DstY0: 10, DstX1: 0, DstY1: 0, SrcX0: 0, SrcY0: 0, SrcX1: 40, SrcY1: 40}},
		{"fractional src < 1 (w=0)", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 0.1, DstY1: 0.1, SrcX0: 0, SrcY0: 0, SrcX1: 0.5, SrcY1: 0.5}},
		{"fractional src just below 1", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 0.1, DstY1: 0.1, SrcX0: 0, SrcY0: 0, SrcX1: math.Nextafter32(1, 0), SrcY1: math.Nextafter32(1, 0)}},
		{"src span 1.0 (w=1)", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 0.1, DstY1: 0.1, SrcX0: 0, SrcY0: 0, SrcX1: 1.0, SrcY1: 1.0}},
		{"src span 1.9999999 (w=1)", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 0.1, DstY1: 0.1, SrcX0: 0, SrcY0: 0, SrcX1: math.Nextafter32(2, 0), SrcY1: math.Nextafter32(2, 0)}},
		{"src span 2.0 (w=2)", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 0.5, DstY1: 0.5, SrcX0: 0, SrcY0: 0, SrcX1: 2.0, SrcY1: 2.0}},
		{"src span 1x10", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 0.1, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 1.5, SrcY1: 10}},
		{"src span 10x1", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 0.1, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 1.5}},
		{"exact 0.25 squared scale", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 5, DstY1: 5, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"just below 0.25 squared scale", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: math.Nextafter32(5, 0), DstY1: math.Nextafter32(5, 0), SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"tiny sx2 underflows to 0", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1e-26, DstY1: 1e-26, SrcX0: 0, SrcY0: 0, SrcX1: 1e-25, SrcY1: 1e-25}},
		{"tiny dx2 underflows to 0, sx2 subnormal", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1e-23, DstY1: 1e-23, SrcX0: 0, SrcY0: 0, SrcX1: 1e-22, SrcY1: 1e-22}},
		{"subnormal dx2, normal sx2", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1e-20, DstY1: 1e-20, SrcX0: 0, SrcY0: 0, SrcX1: 1e-19, SrcY1: 1e-19}},
		{"sx2 overflows to +Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1e19, DstY1: 1e19, SrcX0: 0, SrcY0: 0, SrcX1: 1e20, SrcY1: 1e20}},
		{"both dx2 and sx2 overflow to +Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 2e19, DstY1: 2e19, SrcX0: 0, SrcY0: 0, SrcX1: 1e20, SrcY1: 1e20}},
		{"diagonal sx2+sy2 overflows to +Inf while X/Y finite", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 3e18, DstY1: 3e18, SrcX0: 0, SrcY0: 0, SrcX1: 1.5e19, SrcY1: 1.5e19}},
		{"diagonal dx2+dy2 overflows to +Inf while X/Y finite", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1.5e19, DstY1: 1.5e19, SrcX0: 0, SrcY0: 0, SrcX1: 1.8e19, SrcY1: 1.8e19}},
		{"dst span overflows to +Inf", graphics.QuadInstance{DstX0: -3e38, DstY0: 0, DstX1: 3e38, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 100, SrcY1: 100}},
		{"src span overflows to +Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: -3e38, SrcY0: 0, SrcX1: 3e38, SrcY1: 100}},
		{"DstX0=+Inf", graphics.QuadInstance{DstX0: posInf, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"DstY0=-Inf", graphics.QuadInstance{DstX0: 0, DstY0: negInf, DstX1: 1, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"DstX1=+Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: posInf, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"DstY1=NaN", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: nan, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"SrcX0=+Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: posInf, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"SrcY0=NaN", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: 0, SrcY0: nan, SrcX1: 10, SrcY1: 10}},
		{"SrcX1=-Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: negInf, SrcY1: 10}},
		{"SrcY1=+Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: posInf}},
		{"DstX0=DstX1=+Inf", graphics.QuadInstance{DstX0: posInf, DstY0: 0, DstX1: posInf, DstY1: 1, SrcX0: 0, SrcY0: 0, SrcX1: 10, SrcY1: 10}},
		{"SrcX0=SrcX1=+Inf", graphics.QuadInstance{DstX0: 0, DstY0: 0, DstX1: 1, DstY1: 1, SrcX0: posInf, SrcY0: 0, SrcX1: posInf, SrcY1: 10}},
	}
	for _, tc := range edgeCases {
		t.Run(tc.name, func(t *testing.T) {
			check(tc.name, tc.q)
		})
	}

	// 3. Deterministic randomized sweep across diverse scales, signs, magnitudes, and special floats.
	rng := rand.New(rand.NewPCG(0x14c0de, 0x9e3779b97f4a7c15))
	special := []float32{0, negZero, 1, -1, 0.5, -0.5, 1e-22, 1e-19, 1e19, 1.5e19, 3e38, posInf, negInf, nan}
	randCoord := func() float32 {
		switch rng.IntN(6) {
		case 0:
			return special[rng.IntN(len(special))]
		case 1:
			return float32((rng.Float64()*2 - 1) * 1024)
		case 2:
			return float32(rng.Float64() * 3)
		case 3:
			exp := rng.IntN(70) - 35
			return float32((rng.Float64()*2 - 1) * math.Pow10(exp))
		default:
			return float32(rng.IntN(513) - 256)
		}
	}
	for range 5000 {
		q := graphics.QuadInstance{
			DstX0: randCoord(),
			DstY0: randCoord(),
			DstX1: randCoord(),
			DstY1: randCoord(),
			SrcX0: randCoord(),
			SrcY0: randCoord(),
			SrcX1: randCoord(),
			SrcY1: randCoord(),
		}
		check("random", q)
	}
}

func TestClampMipmapLevelForRegion(t *testing.T) {
	testCases := []struct {
		name     string
		r        image.Rectangle
		srcW     int
		srcH     int
		reqLevel int
		want     int
	}{
		{"full even parent", image.Rect(0, 0, 64, 64), 64, 64, 4, 4},
		{"full 3x3 parent keeps L=1 (3%2=1 <= 1)", image.Rect(0, 0, 3, 3), 3, 3, 1, 1},
		{"full odd parent keeps L=2", image.Rect(0, 0, 5, 5), 5, 5, 2, 2},
		{"full odd parent clamps when level empty", image.Rect(0, 0, 5, 5), 5, 5, 4, 2},
		{"full 15x15 rejects bleeding L=2 (15%4=3 > 2) and falls back to L=1", image.Rect(0, 0, 15, 15), 15, 15, 2, 1},
		{"full 7x7 rejects bleeding L=2 (7%4=3 > 2) and falls back to L=1", image.Rect(0, 0, 7, 7), 7, 7, 2, 1},
		{"full 103x103 rejects bleeding L=2 (103%4=3 > 2) and falls back to L=1", image.Rect(0, 0, 103, 103), 103, 103, 2, 1},
		{"full 103x103 keeps safe L=4 (103%16=7 <= 8)", image.Rect(0, 0, 103, 103), 103, 103, 4, 4},
		{"full 102x102 keeps safe L=2 (102%4=2 <= 2)", image.Rect(0, 0, 102, 102), 102, 102, 2, 2},
		{"full 101x101 keeps safe L=2 (101%4=1 <= 2)", image.Rect(0, 0, 101, 101), 101, 101, 2, 2},
		{"full 1x1 parent falls back to 0", image.Rect(0, 0, 1, 1), 1, 1, 2, 0},
		{"unused empty sentinel preserved", image.Rectangle{}, 16, 16, 3, 3},
		{"strict sub odd tail [4,5) in 5x5", image.Rect(4, 0, 5, 5), 5, 5, 1, 0},
		{"strict sub [0,5)x[0,4) in 5x5", image.Rect(0, 0, 5, 4), 5, 5, 1, 0},
		{"strict sub aligned prefix [0,4) in 5x5", image.Rect(0, 0, 4, 4), 5, 5, 3, 2},
		{"strict sub partial alignment [2,18) in 32x32", image.Rect(2, 2, 18, 18), 32, 32, 3, 1},
		{"strict sub [12,16,20,24) in 52x24", image.Rect(12, 16, 20, 24), 52, 24, 3, 2},
		{"strict sub negative min rejected", image.Rect(-2, 0, 8, 8), 16, 16, 2, 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := clampMipmapLevelForRegion(tc.r, tc.srcW, tc.srcH, tc.reqLevel)
			if got != tc.want {
				t.Errorf("clampMipmapLevelForRegion(%v, %dx%d, %d) = %d, want %d", tc.r, tc.srcW, tc.srcH, tc.reqLevel, got, tc.want)
			}
			if got > 0 {
				scaled := scaleMipmapRegion(tc.r, got, sizeForLevel(tc.srcW, got), sizeForLevel(tc.srcH, got))
				if tc.r.Empty() {
					if !scaled.Empty() {
						t.Errorf("empty sentinel scaled to non-empty %v", scaled)
					}
				} else if scaled.Empty() {
					t.Errorf("non-empty region %v scaled to empty at level %d", tc.r, got)
				}
			}
		})
	}
}

func TestFullOddParentMipmapBehaviorPreserved(t *testing.T) {
	src := NewImage(5, 5, atlas.ImageTypeRegular)
	defer src.Deallocate()
	pix := make([]byte, 4*5*5)
	for i := 0; i < len(pix); i += 4 {
		pix[i] = 0x20
		pix[i+1] = 0x80
		pix[i+2] = 0x40
		pix[i+3] = 0xff
	}
	src.WritePixels(pix, image.Rect(0, 0, 5, 5))

	dst := NewImage(1, 1, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(vs[:], 0, 0, 1, 1, 0, 0, 5, 5, 1, 1, 1, 1)
	dr := image.Rect(0, 0, 1, 1)
	sr := [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 5, 5)}
	dst.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{src},
		vs[:],
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		dr,
		sr,
		atlas.LinearFilterShader(),
		nil,
		false,
	)

	// Full parent image must still generate and register mipmap levels.
	src.mu.Lock()
	hasLevels := len(src.levels) > 0
	src.mu.Unlock()
	if !hasLevels {
		t.Fatalf("expected full 5x5 parent to generate mipmap level on 1x1 downscale")
	}

	got := dst.ReadPixel(0, 0)
	if err := drainError(); err != nil {
		t.Fatalf("ReadPixel recorded error: %v", err)
	}
	if got[1] == 0 || got[3] == 0 {
		t.Fatalf("full 5x5 parent downscale produced empty pixel %v", got)
	}
}

// TestFullNonPOTRegularMipmapNoAtlasNeighborBleed verifies [core_api_render-B5]: minifying full
// non-power-of-two regular images (15x15, 7x7, 103x103) at scale 0.24 with FilterLinear never
// bleeds past the 1px atlas padding into bright neighboring atlas images.
func TestFullNonPOTRegularMipmapNoAtlasNeighborBleed(t *testing.T) {
	sizes := []int{15, 7, 103}
	const scale = float32(0.24)

	makeNeighbors := func() []*Image {
		// Pack bright magenta regular images on both destination (Fill) and source (WritePixels)
		// atlas pages across sizes matching mipmap levels and base images.
		var out []*Image
		for _, sz := range []int{4, 8, 16, 32, 64} {
			pix := make([]byte, 4*sz*sz)
			for p := 0; p < len(pix); p += 4 {
				pix[p] = 0xff
				pix[p+1] = 0x00
				pix[p+2] = 0xff
				pix[p+3] = 0xff
			}
			for range 8 {
				dstNeighbor := NewImage(sz, sz, atlas.ImageTypeRegular)
				dstNeighbor.Fill(1, 0, 1, 1, image.Rect(0, 0, sz, sz))
				out = append(out, dstNeighbor)

				srcNeighbor := NewImage(sz, sz, atlas.ImageTypeRegular)
				srcNeighbor.WritePixels(pix, image.Rect(0, 0, sz, sz))
				out = append(out, srcNeighbor)
			}
		}
		return out
	}

	for _, sz := range sizes {
		t.Run(image.Pt(sz, sz).String(), func(t *testing.T) {
			before := makeNeighbors()
			defer func() {
				for _, n := range before {
					n.Deallocate()
				}
			}()

			src := NewImage(sz, sz, atlas.ImageTypeRegular)
			defer src.Deallocate()
			green := make([]byte, 4*sz*sz)
			for p := 0; p < len(green); p += 4 {
				green[p] = 0x00
				green[p+1] = 0x80
				green[p+2] = 0x00
				green[p+3] = 0xff
			}
			src.WritePixels(green, image.Rect(0, 0, sz, sz))

			dstW := int(math.Ceil(float64(sz)*float64(scale))) + 2
			dstH := dstW
			dst := NewImage(dstW, dstH, atlas.ImageTypeRegular)
			defer dst.Deallocate()

			drawOnce := func() {
				dst.Clear()
				var vs [4 * graphics.VertexFloatCount]float32
				graphics.QuadVerticesFromSrcAndMatrix(
					vs[:],
					0, 0, float32(sz), float32(sz),
					scale, 0, 0, scale, 0, 0,
					1, 1, 1, 1,
				)
				dr := image.Rect(0, 0, dstW, dstH)
				sr := [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, sz, sz)}
				dst.DrawTriangles(
					[graphics.ShaderSrcImageCount]*Image{src},
					vs[:],
					graphics.QuadIndices(),
					graphicsdriver.BlendCopy,
					graphicsdriver.RenderState{},
					dr,
					sr,
					atlas.LinearFilterShader(),
					nil,
					false,
				)
			}

			// First draw (triggers any mipmap level allocation on destination atlas page), then pack
			// bright magenta neighbors right after it in the same page, then draw again both in the
			// same frame and across a frame boundary.
			drawOnce()
			after := makeNeighbors()
			defer func() {
				for _, n := range after {
					n.Deallocate()
				}
			}()

			for pass := range 2 {
				if pass == 1 {
					NextFrameForTesting(t)
				}
				drawOnce()
				got := make([]byte, 4*dstW*dstH)
				dst.ReadPixels(got, image.Rect(0, 0, dstW, dstH))
				if err := drainError(); err != nil {
					t.Fatalf("pass %d: ReadPixels recorded error: %v", pass, err)
				}
				var hasGreen bool
				for y := range dstH {
					for x := range dstW {
						off := 4 * (y*dstW + x)
						r, g, b, a := got[off], got[off+1], got[off+2], got[off+3]
						if r > 0 || b > 0 {
							t.Fatalf("pass %d: atlas neighbor bleed at dst(%d,%d) = RGBA[%d %d %d %d] for %dx%d at scale %g",
								pass, x, y, r, g, b, a, sz, sz, scale)
						}
						if g > 0 && a > 0 {
							hasGreen = true
						}
					}
				}
				if !hasGreen {
					t.Fatalf("pass %d: rendered %dx%d output was completely empty", pass, sz, sz)
				}
			}
		})
	}
}

// TestInvalidatedMipmapLevelRecovers verifies [core_api_render-B6]: if a mipmap level image
// becomes invalidated after a recoverable flush failure while the parent remains live, subsequent
// draws replace the invalidated level (both on clean and dirty paths) instead of permanently
// reusing the failed image.
func TestInvalidatedMipmapLevelRecovers(t *testing.T) {
	realDriver := GraphicsDriver()
	restoreAfterFaultInjection(t, realDriver)

	// Commit an unmanaged 64x64 parent so its backing image is live before injecting any failure;
	// its mipmap levels are also unmanaged and thus allocate fresh driver images that become
	// invalidated when the batch creating them fails at Begin.
	src := NewImage(64, 64, atlas.ImageTypeUnmanaged)
	defer src.Deallocate()
	src.Fill(0, 1, 0, 1, image.Rect(0, 0, 64, 64))
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame commit src: %v", err)
	}
	if err := Flush(false); err != nil {
		t.Fatalf("Flush commit src: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame after commit src: %v", err)
	}

	drawScaled := func(dst *Image, dstSize int) {
		var vs [4 * graphics.VertexFloatCount]float32
		graphics.QuadVerticesFromDstAndSrc(
			vs[:],
			0, 0, float32(dstSize), float32(dstSize),
			0, 0, 64, 64,
			1, 1, 1, 1,
		)
		dr := image.Rect(0, 0, dstSize, dstSize)
		sr := [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 64, 64)}
		dst.DrawTriangles(
			[graphics.ShaderSrcImageCount]*Image{src},
			vs[:],
			graphics.QuadIndices(),
			graphicsdriver.BlendCopy,
			graphicsdriver.RenderState{},
			dr,
			sr,
			atlas.LinearFilterShader(),
			nil,
			false,
		)
	}

	// 1. Clean path: fail the flush that creates levels 1 and 2 (64x64 -> 12x12 requests level 2).
	commitAtlasMaintenance(t, realDriver)
	failDrv := &failOnceBeginDriver{Graphics: realDriver}
	failDrv.failNext.Store(true)
	swapDriverForTesting(failDrv)

	dstFail := NewImage(12, 12, atlas.ImageTypeRegular)
	defer dstFail.Deallocate()
	drawScaled(dstFail, 12)
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame failing mipmap creation: %v", err)
	}
	if err := Flush(false); err == nil {
		t.Fatalf("expected injected Begin failure on mipmap creation flush, got nil")
	}
	swapDriverForTesting(realDriver)
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame recovery 1: %v", err)
	}

	if src.IsInvalidated() {
		t.Fatalf("committed parent src unexpectedly invalidated")
	}
	src.mu.Lock()
	lvl2Failed := src.levels[2].img != nil && src.levels[2].img.IsInvalidated()
	src.mu.Unlock()
	if !lvl2Failed {
		t.Fatalf("expected level 2 mipmap image to be invalidated after failed Begin flush")
	}

	dstRecoverClean := NewImage(12, 12, atlas.ImageTypeRegular)
	defer dstRecoverClean.Deallocate()
	drawScaled(dstRecoverClean, 12)
	if got, want := dstRecoverClean.ReadPixel(6, 6), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Fatalf("clean recovery pixel = %v, want %v", got, want)
	}
	if err := drainError(); err != nil {
		t.Fatalf("clean recovery ReadPixel error: %v", err)
	}
	src.mu.Lock()
	if src.levels[2].img == nil || src.levels[2].img.IsInvalidated() {
		src.mu.Unlock()
		t.Fatalf("level 2 mipmap image still invalidated after clean recovery")
	}
	src.mu.Unlock()

	// 2. Dirty path: fail creation of level 3 (64x64 -> 6x6 requests level 3), then mutate src
	// (marking levels dirty while level 3 is invalidated) and verify recovery renders the new color.
	commitAtlasMaintenance(t, realDriver)
	failDrv.failNext.Store(true)
	swapDriverForTesting(failDrv)

	dstFail3 := NewImage(6, 6, atlas.ImageTypeRegular)
	defer dstFail3.Deallocate()
	drawScaled(dstFail3, 6)
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame failing level 3: %v", err)
	}
	if err := Flush(false); err == nil {
		t.Fatalf("expected injected Begin failure on level 3 flush, got nil")
	}
	swapDriverForTesting(realDriver)
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame recovery 2: %v", err)
	}

	src.mu.Lock()
	lvl3Failed := src.levels[3].img != nil && src.levels[3].img.IsInvalidated()
	src.mu.Unlock()
	if !lvl3Failed {
		t.Fatalf("expected level 3 mipmap image to be invalidated after failed Begin flush")
	}

	// Mutate src -> marks level 3 dirty while its cached img is invalidated.
	src.Fill(0, 0, 1, 1, image.Rect(0, 0, 64, 64))
	dstRecoverDirty := NewImage(6, 6, atlas.ImageTypeRegular)
	defer dstRecoverDirty.Deallocate()
	drawScaled(dstRecoverDirty, 6)
	if got, want := dstRecoverDirty.ReadPixel(3, 3), [4]byte{0, 0, 0xff, 0xff}; got != want {
		t.Fatalf("dirty recovery pixel = %v, want %v", got, want)
	}
	if err := drainError(); err != nil {
		t.Fatalf("dirty recovery ReadPixel error: %v", err)
	}
	src.mu.Lock()
	if src.levels[3].img == nil || src.levels[3].img.IsInvalidated() {
		src.mu.Unlock()
		t.Fatalf("level 3 mipmap image still invalidated after dirty recovery")
	}
	src.mu.Unlock()
}
