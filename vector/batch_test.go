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

package vector_test

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/vector"
)

// The tests in this file check that rendering the paths contained in their bounds together, to the
// whole stencil atlas and to the destination in one call each, renders the same pixels as rendering
// every path one by one to its own stencil buffer and destination, as a clipped path is rendered.

// snap rounds v to a multiple of 1/16. A vertex on this grid, moved by the antialiasing sample
// offsets, which are multiples of 1/16 too, falls on the rasterizer's sub-pixel grid exactly. Then
// coverage cannot depend on how the vertex is rounded on its way to the GPU, and the two ways of
// rendering must agree on every pixel.
func snap(v float32) float32 {
	return float32(math.Round(float64(v)*16) / 16)
}

func randomColor(r *rand.Rand) color.Color {
	return color.NRGBA{R: uint8(r.IntN(256)), G: uint8(r.IntN(256)), B: uint8(r.IntN(256)), A: uint8(64 + r.IntN(192))}
}

func gridPolygon(r *rand.Rand, cx, cy, radius float32, n int) *vector.Path {
	var p vector.Path
	for i := range n {
		a := float64(i) / float64(n) * 2 * math.Pi
		rr := radius * (0.3 + 0.7*r.Float32())
		x, y := snap(cx+rr*float32(math.Cos(a))), snap(cy+rr*float32(math.Sin(a)))
		if i == 0 {
			p.MoveTo(x, y)
		} else {
			p.LineTo(x, y)
		}
	}
	p.Close()
	return &p
}

// gridCurves returns a path of lines and quadratic curves whose points are on the grid of snap.
func gridCurves(r *rand.Rand, cx, cy, radius float32, closed bool) *vector.Path {
	pt := func() (float32, float32) {
		return snap(cx + (r.Float32()*2-1)*radius), snap(cy + (r.Float32()*2-1)*radius)
	}
	var p vector.Path
	x, y := pt()
	p.MoveTo(x, y)
	for range 2 + r.IntN(6) {
		if r.IntN(3) == 0 {
			x, y := pt()
			p.LineTo(x, y)
			continue
		}
		x1, y1 := pt()
		x2, y2 := pt()
		p.QuadTo(x1, y1, x2, y2)
	}
	if closed {
		p.Close()
	}
	return &p
}

func fillPath(dst *ggfx.Image, p *vector.Path, clr color.Color, aa bool, rule vector.FillRule, blend ggfx.Blend) {
	op := &vector.DrawPathOptions{AntiAlias: aa, Blend: blend}
	op.ColorScale.ScaleWithColor(clr)
	vector.FillPath(dst, p, &vector.FillOptions{FillRule: rule}, op)
}

type batchScene struct {
	name string
	w, h int
	draw func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule)
}

var gridScenes = []batchScene{
	{"polygons", 257, 199, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		for range 60 {
			fillPath(dst, gridPolygon(r, r.Float32()*257, r.Float32()*199, 5+r.Float32()*50, 3+r.IntN(14)), randomColor(r), aa, rule, ggfx.BlendSourceOver)
		}
	}},
	{"curves", 240, 240, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		for i := range 60 {
			fillPath(dst, gridCurves(r, r.Float32()*240, r.Float32()*240, 10+r.Float32()*60, i%3 != 0), randomColor(r), aa, rule, ggfx.BlendSourceOver)
		}
	}},
	// Paths across the destination's edges, which are rendered one by one, between paths contained
	// in it, which are rendered together. Overlapping opaque paths show their order.
	{"clipped", 160, 120, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		for i := range 80 {
			cx, cy := 40+r.Float32()*80, 30+r.Float32()*60
			if i%3 == 0 {
				cx, cy = -40+r.Float32()*240, -40+r.Float32()*200
			}
			clr := randomColor(r)
			if i%4 == 0 {
				clr = color.RGBA{R: uint8(r.IntN(256)), G: uint8(r.IntN(256)), B: 0x80, A: 0xff}
			}
			fillPath(dst, gridCurves(r, cx, cy, 10+r.Float32()*60, true), clr, aa, rule, ggfx.BlendSourceOver)
		}
	}},
	// Paths drawn to sub-images of the destination between paths drawn to the destination itself.
	{"subimages", 300, 260, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		dst.Fill(color.RGBA{0x10, 0x20, 0x30, 0xff})
		subs := []*ggfx.Image{
			dst,
			dst.SubImage(image.Rect(37, 53, 241, 219)).(*ggfx.Image),
			dst.SubImage(image.Rect(150, 10, 290, 150)).(*ggfx.Image),
		}
		for i := range 90 {
			sub := subs[i%len(subs)]
			if i%7 == 0 {
				sub = subs[0]
			}
			b := sub.Bounds()
			cx := float32(b.Min.X) + r.Float32()*float32(b.Dx()+40) - 20
			cy := float32(b.Min.Y) + r.Float32()*float32(b.Dy()+40) - 20
			fillPath(sub, gridPolygon(r, cx, cy, 5+r.Float32()*45, 3+r.IntN(8)), randomColor(r), aa, rule, ggfx.BlendSourceOver)
		}
	}},
	// Paths across sub-images' edges with blends that change the destination where the source is
	// zero, for which a quad's pixels past the sub-image must be left out, not drawn with zero.
	{"subimage blends", 240, 200, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		dst.Fill(color.RGBA{0x30, 0x50, 0x70, 0xff})
		subs := []*ggfx.Image{
			dst,
			dst.SubImage(image.Rect(17, 23, 141, 119)).(*ggfx.Image),
			dst.SubImage(image.Rect(100, 60, 230, 190)).(*ggfx.Image),
		}
		blends := []ggfx.Blend{ggfx.BlendCopy, ggfx.BlendSourceOver, ggfx.BlendClear, ggfx.BlendXor}
		for i := range 80 {
			sub := subs[r.IntN(len(subs))]
			b := sub.Bounds()
			cx := float32(b.Min.X) + r.Float32()*float32(b.Dx()+40) - 20
			cy := float32(b.Min.Y) + r.Float32()*float32(b.Dy()+40) - 20
			fillPath(sub, gridCurves(r, cx, cy, 3+r.Float32()*35, true), randomColor(r), aa, rule, blends[(i/5)%len(blends)])
		}
	}},
	// Changing the blend flushes the paths so far, so every flush renders a few paths.
	{"blends", 180, 180, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		dst.Fill(color.RGBA{0x40, 0x40, 0x40, 0xff})
		blends := []ggfx.Blend{ggfx.BlendLighter, ggfx.BlendCopy, ggfx.BlendSourceOver, ggfx.BlendXor}
		for i := range 40 {
			fillPath(dst, gridPolygon(r, r.Float32()*180, r.Float32()*180, 10+r.Float32()*40, 6), randomColor(r), aa, rule, blends[(i/3)%len(blends)])
		}
	}},
	// Self-intersecting stars with holes, where the fill rules differ.
	{"stars", 200, 200, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		for k := range 9 {
			var p vector.Path
			cx, cy := float32(35+(k%3)*65), float32(35+(k/3)*65)
			n := 5 + 2*k
			for i := range n {
				a := float64(i*(n/2)) / float64(n) * 2 * math.Pi
				x, y := snap(cx+30*float32(math.Cos(a))), snap(cy+30*float32(math.Sin(a)))
				if i == 0 {
					p.MoveTo(x, y)
				} else {
					p.LineTo(x, y)
				}
			}
			p.Close()
			p.MoveTo(cx-8.25, cy-8.25)
			p.LineTo(cx-8.25, cy+8.25)
			p.LineTo(cx+8.25, cy+8.25)
			p.LineTo(cx+8.25, cy-8.25)
			p.Close()
			fillPath(dst, &p, color.RGBA{uint8(25 * k), 0x80, 0xff - uint8(20*k), 0xff}, aa, rule, ggfx.BlendSourceOver)
		}
	}},
	// Paths smaller than a pixel, and degenerate paths.
	{"tiny", 64, 64, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		for range 120 {
			var p vector.Path
			x, y := snap(r.Float32()*64), snap(r.Float32()*64)
			p.MoveTo(x, y)
			p.LineTo(x+snap(r.Float32()*1.5), y+snap(r.Float32()*0.4))
			p.LineTo(x+snap(r.Float32()*0.4), y+snap(r.Float32()*1.7))
			p.Close()
			fillPath(dst, &p, randomColor(r), aa, rule, ggfx.BlendSourceOver)
		}
		var p vector.Path
		p.MoveTo(10, 10)
		fillPath(dst, &p, color.White, aa, rule, ggfx.BlendSourceOver)
		var q vector.Path
		q.MoveTo(5, 5)
		q.LineTo(30, 30)
		q.Close()
		fillPath(dst, &q, color.White, aa, rule, ggfx.BlendSourceOver)
		fillPath(dst, &vector.Path{}, color.White, aa, rule, ggfx.BlendSourceOver)
	}},
	// Self-intersecting stars with alternating fill rules and antialiasing in the same batch.
	{"mixed rules and aa", 240, 200, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		sub := dst.SubImage(image.Rect(20, 20, 220, 180)).(*ggfx.Image)
		for k := range 24 {
			var p vector.Path
			cx, cy := snap(30+r.Float32()*180), snap(30+r.Float32()*140)
			if k%2 == 0 {
				const n = 5
				for i := range n {
					a := float64(i*(n/2)) / float64(n) * 2 * math.Pi
					x, y := snap(cx+24*float32(math.Cos(a))), snap(cy+24*float32(math.Sin(a)))
					if i == 0 {
						p.MoveTo(x, y)
					} else {
						p.LineTo(x, y)
					}
				}
				p.Close()
			} else {
				p = *gridCurves(r, cx, cy, 24, true)
			}
			d := dst
			if k%3 == 0 {
				d = sub
			}
			rRule := rule
			if k%2 == 1 {
				if rule == vector.FillRuleNonZero {
					rRule = vector.FillRuleEvenOdd
				} else {
					rRule = vector.FillRuleNonZero
				}
			}
			rAA := aa
			if (k/2)%2 == 1 {
				rAA = !aa
			}
			fillPath(d, &p, randomColor(r), rAA, rRule, ggfx.BlendSourceOver)
		}
	}},
	// Enough large paths to need several atlas images; see TestFillPathBatchingSceneUsesAtlasImages.
	{"many", 300, 300, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		for range manyPathCount {
			fillPath(dst, manyPath(r), randomColor(r), aa, rule, ggfx.BlendSourceOver)
		}
	}},
}

const manyPathCount = 800

func manyPath(r *rand.Rand) *vector.Path {
	return gridPolygon(r, 145+r.Float32()*10, 145+r.Float32()*10, 60+r.Float32()*80, 3+r.IntN(20))
}

// renderBoth renders a scene with and without batching and returns the pixels of each. Both start
// with an empty stencil cache, so their paths' stencil buffers are at the same places.
func renderBoth(s batchScene, seed uint64, aa bool, rule vector.FillRule) (batched, unbatched []byte) {
	render := func(disabled bool) []byte {
		vector.ResetStencilCache()
		vector.SetBatchingDisabled(disabled)
		defer vector.SetBatchingDisabled(false)
		dst := ggfx.NewImage(s.w, s.h)
		defer dst.Deallocate()
		s.draw(dst, rand.New(rand.NewPCG(seed, 1)), aa, rule)
		pix := make([]byte, 4*s.w*s.h)
		dst.ReadPixels(pix)
		return pix
	}
	return render(false), render(true)
}

// diffPixels returns the positions of the pixels that differ, up to limit.
func diffPixels(a, b []byte, w, limit int) []string {
	var diffs []string
	for i := 0; i < len(a); i += 4 {
		if [4]byte(a[i:i+4]) == [4]byte(b[i:i+4]) {
			continue
		}
		if len(diffs) < limit {
			diffs = append(diffs, fmt.Sprintf("(%d, %d): %v != %v", (i/4)%w, (i/4)/w, a[i:i+4], b[i:i+4]))
		} else {
			diffs = append(diffs, "...")
			break
		}
	}
	return diffs
}

func TestFillPathBatchingIsExact(t *testing.T) {
	for _, s := range gridScenes {
		for _, aa := range []bool{false, true} {
			for _, rule := range []vector.FillRule{vector.FillRuleNonZero, vector.FillRuleEvenOdd} {
				for seed := range uint64(2) {
					t.Run(fmt.Sprintf("%s/aa=%t/rule=%d/seed=%d", s.name, aa, rule, seed), func(t *testing.T) {
						batched, unbatched := renderBoth(s, seed, aa, rule)
						if diffs := diffPixels(batched, unbatched, s.w, 5); len(diffs) > 0 {
							t.Errorf("batched and unbatched pixels differ: %v", diffs)
						}
					})
				}
			}
		}
	}
}

// TestFillPathBatchingSceneUsesAtlasImages checks that the scene "many" covers what it is for: its
// paths are contained, and they are on more than one atlas image.
func TestFillPathBatchingSceneUsesAtlasImages(t *testing.T) {
	r := rand.New(rand.NewPCG(0, 1))
	var paths []*vector.Path
	var bounds []image.Rectangle
	dstBounds := image.Rect(0, 0, 300, 300)
	for range manyPathCount {
		paths = append(paths, manyPath(r))
		bounds = append(bounds, dstBounds)
		randomColor(r)
	}
	for _, aa := range []bool{false, true} {
		images := map[int]bool{}
		var contained int
		for _, region := range vector.AtlasRegions(dstBounds, paths, bounds, aa) {
			images[region.ImageIndex] = true
			if region.Contained {
				contained++
			}
		}
		if len(images) < 2 {
			t.Errorf("aa=%t: the paths are on %d atlas image(s), want 2 or more", aa, len(images))
		}
		if contained < manyPathCount*9/10 {
			t.Errorf("aa=%t: %d paths are contained, want most of %d", aa, contained, manyPathCount)
		}
	}
}

// TestFillPathBatchingWithGeneratedPaths compares the two ways of rendering for strokes, circles,
// arcs and cubic curves, whose points the package computes. An edge passing within a rounding
// error of a pixel center can change that pixel's coverage, so a few isolated pixels may differ.
func TestFillPathBatchingWithGeneratedPaths(t *testing.T) {
	const w, h = 220, 200
	s := batchScene{"generated", w, h, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		for i := range 40 {
			x, y := r.Float32()*w, r.Float32()*h
			switch i % 4 {
			case 0:
				var p, s vector.Path
				p.MoveTo(x, y)
				p.CubicTo(r.Float32()*w, r.Float32()*h, r.Float32()*w, r.Float32()*h, r.Float32()*w, r.Float32()*h)
				p.ArcTo(r.Float32()*w, r.Float32()*h, r.Float32()*w, r.Float32()*h, 5+r.Float32()*20)
				s.AddStroke(&p, &vector.AddStrokeOptions{StrokeOptions: vector.StrokeOptions{
					Width: 0.5 + r.Float32()*8, LineJoin: vector.LineJoin(i % 3), LineCap: vector.LineCap(i % 3), MiterLimit: 4,
				}})
				fillPath(dst, &s, randomColor(r), aa, vector.FillRuleNonZero, ggfx.BlendSourceOver)
			case 1:
				var p vector.Path
				p.Arc(x, y, 3+r.Float32()*30, 0, 2*math.Pi, vector.Clockwise)
				fillPath(dst, &p, randomColor(r), aa, rule, ggfx.BlendSourceOver)
			case 2:
				var p vector.Path
				p.MoveTo(x, y)
				p.CubicTo(r.Float32()*w, r.Float32()*h, r.Float32()*w, r.Float32()*h, x+10, y+10)
				p.Close()
				fillPath(dst, &p, randomColor(r), aa, rule, ggfx.BlendSourceOver)
			case 3:
				var p, s vector.Path
				p.MoveTo(x, y)
				p.LineTo(r.Float32()*w, r.Float32()*h)
				p.LineTo(r.Float32()*w, r.Float32()*h)
				s.AddStroke(&p, &vector.AddStrokeOptions{StrokeOptions: vector.StrokeOptions{Width: 0.3 + r.Float32()*3}})
				fillPath(dst, &s, randomColor(r), aa, vector.FillRuleNonZero, ggfx.BlendSourceOver)
			}
		}
	}}
	for _, aa := range []bool{false, true} {
		for _, rule := range []vector.FillRule{vector.FillRuleNonZero, vector.FillRuleEvenOdd} {
			t.Run(fmt.Sprintf("aa=%t/rule=%d", aa, rule), func(t *testing.T) {
				batched, unbatched := renderBoth(s, 7, aa, rule)
				if diffs := diffPixels(batched, unbatched, w, 3); len(diffs) > 3 {
					t.Errorf("more than a few pixels differ: %v", diffs)
				}
			})
		}
	}
}

// TestFillPathBatchingDrawCalls checks how many draw calls rendering paths takes.
func TestFillPathBatchingDrawCalls(t *testing.T) {
	// The paths are moved by different fractions of a pixel, so that the stencil cache holds each
	// of them rather than one for all.
	polygon := func(x, y float32) *vector.Path {
		x += y / 256
		var p vector.Path
		p.MoveTo(x, y)
		p.LineTo(x+10, y)
		p.LineTo(x+5, y+10)
		p.Close()
		return &p
	}
	curve := func(x, y float32) *vector.Path {
		x += y / 256
		var p vector.Path
		p.MoveTo(x, y)
		p.QuadTo(x+10, y, x+10, y+10)
		p.Close()
		return &p
	}
	const n = 50
	// With antialiasing, a path takes 8 samples in 2 stencil buffers, and a stencil pass draws each
	// stencil buffer of a path drawn alone.
	const buffers = 2

	// The stencil cache takes the paths filled a second time, which are drawn as the first time
	// but to the cache. Filling them a third time takes their colors only: in one call, or one call
	// per path drawn alone.
	tests := []struct {
		name  string
		draw  func(dst *ggfx.Image)
		want  int
		wantU int
	}{
		{
			name: "contained polygons",
			draw: func(dst *ggfx.Image) {
				for i := range n {
					fillPath(dst, polygon(float32(i*3%180), float32(i*7%180)), color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
				}
			},
			// The polygons, then the colors. No path has a curve.
			want:  2,
			wantU: n*buffers + n,
		},
		{
			name: "contained curves",
			draw: func(dst *ggfx.Image) {
				for i := range n {
					fillPath(dst, curve(float32(i*3%180), float32(i*7%180)), color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
				}
			},
			want:  3,
			wantU: n*buffers*2 + n,
		},
		{
			name: "a clipped polygon",
			draw: func(dst *ggfx.Image) {
				for i := range n {
					x, y := float32(i*3%180), float32(i*7%180)
					if i == n/2 {
						x = -5
					}
					fillPath(dst, polygon(x, y), color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
				}
			},
			// The clipped path's stencil buffers are drawn one by one. Its color is drawn with
			// the others.
			want:  1 + buffers + 1,
			wantU: n*buffers + n,
		},
		{
			name: "a polygon on a sub-image",
			draw: func(dst *ggfx.Image) {
				sub := dst.SubImage(image.Rect(20, 20, 120, 120)).(*ggfx.Image)
				for i := range n {
					d := dst
					if i == n/2 {
						d = sub
					}
					fillPath(d, polygon(float32(30+i*3%80), float32(30+i*7%80)), color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
				}
			},
			// The path on the sub-image is contained in it, so its stencil is drawn with the
			// others. Its color is drawn with the others too, its quad cut to the sub-image.
			want:  1 + 1,
			wantU: n*buffers + n,
		},
		{
			name: "without antialiasing",
			draw: func(dst *ggfx.Image) {
				for i := range n {
					fillPath(dst, curve(float32(i*3%180), float32(i*7%180)), color.White, false, vector.FillRuleNonZero, ggfx.BlendSourceOver)
				}
			},
			want:  3,
			wantU: n*2 + n,
		},
		{
			name: "alternating fill rules",
			draw: func(dst *ggfx.Image) {
				for i := range n {
					rule := vector.FillRuleNonZero
					if i%2 == 1 {
						rule = vector.FillRuleEvenOdd
					}
					fillPath(dst, curve(float32(i*3%180), float32(i*7%180)), color.White, true, rule, ggfx.BlendSourceOver)
				}
			},
			want:  3,
			wantU: n*buffers*2 + n,
		},
		{
			name: "alternating antialiasing",
			draw: func(dst *ggfx.Image) {
				for i := range n {
					fillPath(dst, curve(float32(i*3%180), float32(i*7%180)), color.White, i%2 == 0, vector.FillRuleNonZero, ggfx.BlendSourceOver)
				}
			},
			want:  3,
			wantU: (n/2)*buffers*2 + (n/2)*2 + n,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, disabled := range []bool{false, true} {
				vector.ResetStencilCache()
				vector.SetBatchingDisabled(disabled)
				dst := ggfx.NewImage(200, 200)
				var got [3]int
				for k := range got {
					tc.draw(dst)
					before := vector.DrawCallCount()
					// Using the destination renders the paths.
					dst.At(0, 0)
					got[k] = vector.DrawCallCount() - before
				}
				dst.Deallocate()
				vector.SetBatchingDisabled(false)

				want := [3]int{tc.want, tc.want, 1}
				if disabled {
					want = [3]int{tc.wantU, tc.wantU, n}
				}
				if got != want {
					t.Errorf("batching disabled=%t: got %v draw calls, filling three times, want %v", disabled, got, want)
				}
			}
		})
	}
}

// TestFillPathBatchingAlternatingRulesAndAA checks that alternating fill rules and antialiasing
// across cached paths stay in a single cover draw call with zero render-target switches, and
// render the exact same pixels as flushing after every path.
func TestFillPathBatchingAlternatingRulesAndAA(t *testing.T) {
	makeStar := func(cx, cy float32) *vector.Path {
		var p vector.Path
		const n = 5
		for i := range n {
			a := float64(i*(n/2)) / float64(n) * 2 * math.Pi
			x, y := snap(cx+18*float32(math.Cos(a))), snap(cy+18*float32(math.Sin(a)))
			if i == 0 {
				p.MoveTo(x, y)
			} else {
				p.LineTo(x, y)
			}
		}
		p.Close()
		return &p
	}

	const w, h = 200, 200
	star := makeStar(100, 100)

	cases := []struct {
		name string
		draw func(dst *ggfx.Image, flushEach bool)
	}{
		{
			name: "alternating fill rules",
			draw: func(dst *ggfx.Image, flushEach bool) {
				for i := range 40 {
					rule := vector.FillRuleNonZero
					if i%2 == 1 {
						rule = vector.FillRuleEvenOdd
					}
					clr := color.NRGBA{R: uint8(i * 6), G: 0x80, B: 0xff - uint8(i*6), A: 0x80}
					fillPath(dst, star, clr, true, rule, ggfx.BlendSourceOver)
					if flushEach {
						dst.At(0, 0)
					}
				}
			},
		},
		{
			name: "alternating antialiasing",
			draw: func(dst *ggfx.Image, flushEach bool) {
				for i := range 40 {
					clr := color.NRGBA{R: uint8(i * 6), G: 0xc0, B: 0x40, A: 0x80}
					fillPath(dst, star, clr, i%2 == 0, vector.FillRuleEvenOdd, ggfx.BlendSourceOver)
					if flushEach {
						dst.At(0, 0)
					}
				}
			},
		},
		{
			name: "alternating both",
			draw: func(dst *ggfx.Image, flushEach bool) {
				for i := range 40 {
					rule := vector.FillRuleNonZero
					if i%2 == 1 {
						rule = vector.FillRuleEvenOdd
					}
					clr := color.NRGBA{R: 0x40, G: uint8(i * 6), B: 0xff - uint8(i*6), A: 0x80}
					fillPath(dst, star, clr, (i/2)%2 == 0, rule, ggfx.BlendSourceOver)
					if flushEach {
						dst.At(0, 0)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vector.ResetStencilCache()
			dstBatched := ggfx.NewImage(w, h)
			defer dstBatched.Deallocate()
			// Warm the stencil cache once, then measure the steady-state flush.
			tc.draw(dstBatched, false)
			dstBatched.At(0, 0)
			dstBatched.Clear()

			d0, s0 := vector.DrawCallCount(), vector.RenderTargetSwitchCount()
			tc.draw(dstBatched, false)
			pixBatched := make([]byte, 4*w*h)
			dstBatched.ReadPixels(pixBatched)
			draws := vector.DrawCallCount() - d0
			switches := vector.RenderTargetSwitchCount() - s0
			if draws != 1 || switches != 0 {
				t.Errorf("steady state: got %d draw calls and %d switches, want 1 and 0", draws, switches)
			}

			vector.ResetStencilCache()
			dstRef := ggfx.NewImage(w, h)
			defer dstRef.Deallocate()
			tc.draw(dstRef, true)
			pixRef := make([]byte, 4*w*h)
			dstRef.ReadPixels(pixRef)
			if diffs := diffPixels(pixBatched, pixRef, w, 5); len(diffs) > 0 {
				t.Errorf("batched and per-path-flushed pixels differ: %v", diffs)
			}
		})
	}
}

// TestFillPathAtlasRegions checks the layout that batching relies on: regions do not overlap, the
// stencil buffers are the region or its halves, and a contained path lies in its rendering bounds.
// A contained path's triangles then cover no pixel center outside its stencil buffer, as its
// samples are offset by less than half a pixel.
func TestFillPathAtlasRegions(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	dstBounds := image.Rect(10, 20, 410, 320)
	var paths []*vector.Path
	var bounds []image.Rectangle
	for i := range 400 {
		cx, cy := 10+r.Float32()*400, 20+r.Float32()*300
		var p *vector.Path
		switch i % 5 {
		case 0:
			p = &vector.Path{}
		case 1:
			// Outside the destination.
			p = gridPolygon(r, -100, -100, 20, 5)
		default:
			p = gridCurves(r, cx, cy, 1+r.Float32()*120, true)
		}
		paths = append(paths, p)
		b := dstBounds
		if i%3 == 0 {
			b = image.Rect(50, 60, 250, 200)
		}
		bounds = append(bounds, b)
	}

	for _, aa := range []bool{false, true} {
		regions := vector.AtlasRegions(dstBounds, paths, bounds, aa)
		for i, ri := range regions {
			if ri.Region.Empty() {
				continue
			}
			rb := vector.PathRenderingBounds(dstBounds, paths[i], bounds[i])
			want := []image.Rectangle{ri.Region}
			if aa {
				left, right := ri.Region, ri.Region
				left.Max.X = left.Min.X + left.Dx()/2
				right.Min.X = left.Max.X
				want = []image.Rectangle{left, right}
			}
			if len(ri.StencilBuffers) != len(want) {
				t.Fatalf("aa=%t: path %d: got %d stencil buffers, want %d", aa, i, len(ri.StencilBuffers), len(want))
			}
			for k, sb := range ri.StencilBuffers {
				if sb != want[k] {
					t.Errorf("aa=%t: path %d: stencil buffer %d is %v, want %v", aa, i, k, sb, want[k])
				}
				if sb.Size() != rb.Size() {
					t.Errorf("aa=%t: path %d: stencil buffer %d has size %v, want the rendering bounds' %v", aa, i, k, sb.Size(), rb.Size())
				}
			}
			pb := paths[i].Bounds()
			if want := pb.In(bounds[i].Intersect(dstBounds)); ri.Contained != want {
				t.Errorf("aa=%t: path %d: contained is %t, want %t", aa, i, ri.Contained, want)
			}
			if ri.Contained && !pb.In(rb) {
				t.Errorf("aa=%t: path %d is contained, but its bounds %v are not in its rendering bounds %v", aa, i, pb, rb)
			}
			for j := i + 1; j < len(regions); j++ {
				rj := regions[j]
				if rj.ImageIndex == ri.ImageIndex && rj.Region.Overlaps(ri.Region) {
					t.Errorf("aa=%t: the regions of paths %d %v and %d %v overlap", aa, i, ri.Region, j, rj.Region)
				}
			}
		}
	}
}

// TestBlendNormalizationSharesBatch verifies that interleaving zero-value ggfx.Blend{},
// FillRect(..., true), partially-defaulted Blend, and explicit ggfx.BlendSourceOver shares a
// single batch (1 cover draw call, 0 render target switches in steady state) and renders the
// exact same pixels as flushing each path individually.
func TestBlendNormalizationSharesBatch(t *testing.T) {
	const w, h = 160, 120
	var tri vector.Path
	tri.MoveTo(20, 20)
	tri.LineTo(60, 20)
	tri.LineTo(40, 60)
	tri.Close()

	var quad vector.Path
	quad.MoveTo(80, 20)
	quad.QuadTo(130, 20, 130, 70)
	quad.LineTo(80, 70)
	quad.Close()

	partialDefault := ggfx.Blend{
		BlendFactorSourceRGB: ggfx.BlendFactorOne,
	}

	drawInterleaved := func(dst *ggfx.Image, flushEach bool) {
		for i := range 12 {
			clr := color.NRGBA{R: uint8(40 + i*15), G: uint8(200 - i*10), B: 0x80, A: 0xa0}
			switch i % 4 {
			case 0:
				fillPath(dst, &tri, clr, true, vector.FillRuleNonZero, ggfx.Blend{})
			case 1:
				fillPath(dst, &quad, clr, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
			case 2:
				vector.FillRect(dst, 30, 50, 40, 40, clr, true)
			case 3:
				fillPath(dst, &tri, clr, true, vector.FillRuleNonZero, partialDefault)
			}
			if flushEach {
				dst.At(0, 0)
			}
		}
	}

	vector.ResetStencilCache()
	vector.ResetStencilAtlas()
	dstBatched := ggfx.NewImage(w, h)
	defer dstBatched.Deallocate()
	// Warm the stencil cache twice so every path is cached.
	for range 2 {
		drawInterleaved(dstBatched, false)
		dstBatched.At(0, 0)
	}
	dstBatched.Clear()

	d0, s0 := vector.DrawCallCount(), vector.RenderTargetSwitchCount()
	drawInterleaved(dstBatched, false)
	pixBatched := make([]byte, 4*w*h)
	dstBatched.ReadPixels(pixBatched)
	draws := vector.DrawCallCount() - d0
	switches := vector.RenderTargetSwitchCount() - s0
	if draws != 1 || switches != 0 {
		t.Errorf("steady state interleaved default/BlendSourceOver: got %d draw calls and %d switches, want 1 and 0", draws, switches)
	}

	vector.ResetStencilCache()
	dstRef := ggfx.NewImage(w, h)
	defer dstRef.Deallocate()
	drawInterleaved(dstRef, true)
	pixRef := make([]byte, 4*w*h)
	dstRef.ReadPixels(pixRef)
	if diffs := diffPixels(pixBatched, pixRef, w, 5); len(diffs) > 0 {
		t.Errorf("interleaved default/BlendSourceOver pixels differ from per-path flush: %v", diffs)
	}
}
