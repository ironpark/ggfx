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
		})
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
		{"full odd parent keeps L=2", image.Rect(0, 0, 5, 5), 5, 5, 2, 2},
		{"full odd parent clamps when level empty", image.Rect(0, 0, 5, 5), 5, 5, 4, 2},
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
