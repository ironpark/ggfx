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

// cacheScenes are scenes whose paths the stencil cache sees again: in later flushes of a frame and
// in later frames, moved by whole pixels and by fractions, changed in place, and more of them than
// the cache holds.
var cacheScenes = []batchScene{
	{"frames", 260, 220, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		dst.Fill(color.RGBA{0x20, 0x20, 0x28, 0xff})
		icon := ggfx.NewImage(8, 8)
		defer icon.Deallocate()
		icon.Fill(color.RGBA{0x80, 0x80, 0x80, 0x80})
		sub := dst.SubImage(image.Rect(30, 20, 200, 170)).(*ggfx.Image)
		type shape struct {
			pts  []float32
			clr  color.Color
			quad bool
		}
		var shapes []shape
		for range 24 {
			cx, cy, rad := 40+r.Float32()*140, 40+r.Float32()*120, 4+r.Float32()*30
			var pts []float32
			for range 3 + r.IntN(6) {
				pts = append(pts, cx+(r.Float32()*2-1)*rad, cy+(r.Float32()*2-1)*rad)
			}
			shapes = append(shapes, shape{pts, randomColor(r), r.IntN(2) == 0})
		}
		build := func(p *vector.Path, s shape, dx, dy float32) {
			p.Reset()
			p.MoveTo(s.pts[0]+dx, s.pts[1]+dy)
			for k := 2; k+3 < len(s.pts); k += 4 {
				if s.quad {
					p.QuadTo(s.pts[k]+dx, s.pts[k+1]+dy, s.pts[k+2]+dx, s.pts[k+3]+dy)
				} else {
					p.LineTo(s.pts[k]+dx, s.pts[k+1]+dy)
					p.LineTo(s.pts[k+2]+dx, s.pts[k+3]+dy)
				}
			}
			p.Close()
		}
		var mutated vector.Path
		mutated.MoveTo(100, 100)
		mutated.LineTo(150, 110)
		mutated.LineTo(120, 160)
		mutated.Close()
		for frame := range 5 {
			var p vector.Path
			for i, s := range shapes {
				var dx, dy float32
				switch i % 4 {
				case 1:
					dx, dy = float32(frame*7), float32(frame*3)
				case 2:
					dx = float32(frame) * 0.25
				case 3:
					dx, dy = float32(frame%2)*13, float32(frame%3)*-9
				}
				build(&p, s, dx, dy)
				d := dst
				if i%3 == 0 {
					d = sub
				}
				fillPath(d, &p, s.clr, aa, rule, ggfx.BlendSourceOver)
				if i%5 == 4 {
					// Drawing to the destination flushes the fills so far.
					op := &ggfx.DrawImageOptions{}
					op.GeoM.Translate(float64(i*9), float64(frame*11))
					dst.DrawImage(icon, op)
				}
			}
			fillPath(dst, &mutated, color.RGBA{0xff, 0x40, 0x40, 0xc0}, aa, rule, ggfx.BlendSourceOver)
			// The same Path, changed after it was filled.
			mutated.LineTo(90+float32(frame*20), 180-float32(frame*5))
			mutated.Close()
			if err := vector.NextFrame(); err != nil {
				panic(err)
			}
		}
	}},
	{"strokes", 220, 200, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		const w, h = 220, 200
		type stroke struct {
			x, y, x1, y1, x2, y2, rad, width float32
		}
		var strokes []stroke
		for range 20 {
			strokes = append(strokes, stroke{r.Float32() * w, r.Float32() * h, r.Float32() * w, r.Float32() * h, r.Float32() * w, r.Float32() * h, 3 + r.Float32()*20, 0.5 + r.Float32()*5})
		}
		for frame := range 3 {
			for i, s := range strokes {
				var p vector.Path
				d := float32(frame * 5 * (i % 2))
				p.MoveTo(s.x+d, s.y)
				p.ArcTo(s.x1+d, s.y1, s.x2+d, s.y2, s.rad)
				p.Arc(s.x2+d, s.y2, s.rad, 0, math.Pi*1.5, vector.Clockwise)
				op := &vector.DrawPathOptions{AntiAlias: aa}
				op.ColorScale.ScaleWithColor(randomColor(r))
				vector.StrokePath(dst, &p, &vector.StrokeOptions{Width: s.width, LineJoin: vector.LineJoinRound, LineCap: vector.LineCapRound}, op)
			}
			if err := vector.NextFrame(); err != nil {
				panic(err)
			}
		}
	}},
	// Large distinct paths in several flushes per frame, more than the cache holds, over two
	// frames whose first flushes repeat.
	{"evict", 300, 300, func(dst *ggfx.Image, r *rand.Rand, aa bool, rule vector.FillRule) {
		icon := ggfx.NewImage(8, 8)
		defer icon.Deallocate()
		icon.Fill(color.White)
		seed := r.Uint64()
		for frame := range 2 {
			for flush := range 4 {
				rr := rand.New(rand.NewPCG(seed, uint64(flush%2+frame*flush)))
				for range 70 {
					fillPath(dst, gridPolygon(rr, 150+rr.Float32()*10, 150+rr.Float32()*10, 80+rr.Float32()*70, 3+rr.IntN(20)), randomColor(rr), aa, rule, ggfx.BlendSourceOver)
				}
				op := &ggfx.DrawImageOptions{}
				op.GeoM.Translate(float64(flush*20), float64(frame*20))
				dst.DrawImage(icon, op)
			}
			if err := vector.NextFrame(); err != nil {
				panic(err)
			}
		}
	}},
}

// TestStencilCacheIsExact renders scenes three times in a row, reusing the cached stencil buffers, and
// again with every cached buffer cleared and drawn anew where it is: the pixels must be the same.
// (A path's pixels may depend on where its buffers are by a rounding error, as they do on the
// transient atlas, so the reference draws them at the same places.)
func TestStencilCacheIsExact(t *testing.T) {
	scenes := append(append([]batchScene{}, gridScenes...), cacheScenes...)
	for _, s := range scenes {
		for _, aa := range []bool{false, true} {
			for _, rule := range []vector.FillRule{vector.FillRuleNonZero, vector.FillRuleEvenOdd} {
				t.Run(fmt.Sprintf("%s/aa=%t/rule=%d", s.name, aa, rule), func(t *testing.T) {
					render := func(redrawn bool) []byte {
						vector.ResetStencilCache()
						vector.SetStencilCacheRedrawn(redrawn)
						defer vector.SetStencilCacheRedrawn(false)
						dst := ggfx.NewImage(s.w, s.h)
						defer dst.Deallocate()
						// The paths are cached the second time, and reused the third.
						for range 3 {
							s.draw(dst, rand.New(rand.NewPCG(1, 2)), aa, rule)
							if err := vector.NextFrame(); err != nil {
								t.Fatal(err)
							}
						}
						pix := make([]byte, 4*s.w*s.h)
						dst.ReadPixels(pix)
						return pix
					}
					if diffs := diffPixels(render(false), render(true), s.w, 5); len(diffs) > 0 {
						t.Errorf("reused and redrawn stencil buffers render different pixels: %v", diffs)
					}
				})
			}
		}
	}
}

// TestStencilCacheSteadyState checks that paths filled again, or moved by whole pixels, take only
// their colors: one draw call per flush, and no other render target than the destination.
func TestStencilCacheSteadyState(t *testing.T) {
	vector.ResetStencilCache()
	dst := ggfx.NewImage(400, 300)
	defer dst.Deallocate()
	r := rand.New(rand.NewPCG(7, 8))
	type item struct {
		sub  *ggfx.Image
		x, y float32
		seed uint64
	}
	var items []item
	for range 30 {
		x, y := r.IntN(300), r.IntN(200)
		items = append(items, item{dst.SubImage(image.Rect(x, y, x+100, y+100)).(*ggfx.Image), float32(x) + 50, float32(y) + 50, r.Uint64()})
	}
	fill := func(dx, dy float32) (draws, switches int) {
		d0, s0 := vector.DrawCallCount(), vector.RenderTargetSwitchCount()
		for _, it := range items {
			rr := rand.New(rand.NewPCG(it.seed, 0))
			fillPath(it.sub, gridCurves(rr, it.x+dx, it.y+dy, 20, true), color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		}
		dst.At(0, 0)
		return vector.DrawCallCount() - d0, vector.RenderTargetSwitchCount() - s0
	}
	// The paths are cached the second time they are filled.
	if d, s := fill(0, 0); d < 3 || s != 2 {
		t.Errorf("first fill: got %d draw calls and %d render target switches, want at least 3 and 2", d, s)
	}
	if d, s := fill(0, 0); d < 3 || s < 2 {
		t.Errorf("second fill: got %d draw calls and %d render target switches, want at least 3 and 2", d, s)
	}
	for _, tc := range []struct {
		name   string
		dx, dy float32
	}{
		{"again", 0, 0},
		{"next frame", 0, 0},
		{"moved by whole pixels", 3, -2},
	} {
		if tc.name == "next frame" {
			if err := vector.NextFrame(); err != nil {
				t.Fatal(err)
			}
		}
		if d, s := fill(tc.dx, tc.dy); d != 1 || s != 0 {
			t.Errorf("%s: got %d draw calls and %d render target switches, want 1 and 0", tc.name, d, s)
		}
	}
	// Moved by a fraction, every path is new, and goes to the transient atlas.
	if d, s := fill(0.5, 0); d < 3 || s != 2 {
		t.Errorf("moved by a fraction: got %d draw calls and %d render target switches, want at least 3 and 2", d, s)
	}
}

// TestStencilCacheBounds fills more large paths than the cache holds, and checks its size, and that
// it gives its pages back once no fill uses them.
func TestStencilCacheBounds(t *testing.T) {
	vector.ResetStencilCache()
	dst := ggfx.NewImage(600, 600)
	defer dst.Deallocate()
	r := rand.New(rand.NewPCG(9, 10))
	bytes := func() int64 {
		var n int64
		for _, s := range vector.StencilCachePageSizes() {
			n += 4 * int64(s.X) * int64(s.Y)
		}
		return n
	}
	for range 6 {
		// Each path is filled twice, which caches it.
		seed := r.Uint64()
		for range 2 {
			rr := rand.New(rand.NewPCG(seed, 0))
			for range 100 {
				fillPath(dst, gridPolygon(rr, 300, 300, 150+rr.Float32()*140, 5), color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
			}
			dst.At(0, 0)
		}
		if got := bytes(); got > vector.StencilCacheMaxBytes {
			t.Fatalf("got %d bytes of cache pages, want at most %d", got, vector.StencilCacheMaxBytes)
		}
	}
	for range 3 * vector.AtlasRecentWindow {
		if err := vector.NextFrame(); err != nil {
			t.Fatal(err)
		}
	}
	// A fill gives back the pages unused in the frames since.
	vector.FillRect(dst, 0, 0, 10, 10, color.White, true)
	dst.At(0, 0)
	if got := bytes(); got > 256*256*4 {
		t.Errorf("after idle frames: got %d bytes of cache pages, want at most one small page", got)
	}
}

// TestStencilsExpireWithoutFills checks that the stencil cache's pages and the atlas's images are
// given back once the frames stop filling, without another fill, and that filling again afterwards
// renders the pixels it did with them.
func TestStencilsExpireWithoutFills(t *testing.T) {
	s := cacheScenes[0]
	render := func() []byte {
		dst := ggfx.NewImage(s.w, s.h)
		defer dst.Deallocate()
		for range 3 {
			s.draw(dst, rand.New(rand.NewPCG(1, 2)), true, vector.FillRuleNonZero)
			if err := vector.NextFrame(); err != nil {
				t.Fatal(err)
			}
		}
		pix := make([]byte, 4*s.w*s.h)
		dst.ReadPixels(pix)
		return pix
	}

	idle := func() {
		for range 3 * vector.AtlasRecentWindow {
			if err := vector.NextFrame(); err != nil {
				t.Fatal(err)
			}
		}
		if n, b := len(vector.StencilCachePageSizes()), vector.StencilBytes(); n != 0 || b != 0 {
			t.Fatalf("after idle frames: got %d cache pages and %d stencil bytes, want none", n, b)
		}
	}

	// A path's pixels depend on where its stencil buffers are, so both renders start from no
	// stencils at all: what earlier tests left on the atlas would place the first one elsewhere.
	vector.ResetStencilCache()
	idle()
	want := render()
	if len(vector.StencilCachePageSizes()) == 0 || vector.StencilBytes() == 0 {
		t.Fatalf("after filling: got %d cache pages and %d stencil bytes, want some", len(vector.StencilCachePageSizes()), vector.StencilBytes())
	}
	idle()
	if diffs := diffPixels(render(), want, s.w, 5); len(diffs) > 0 {
		t.Errorf("filling after the stencils expired renders different pixels: %v", diffs)
	}
}

// TestStencilCacheKeyRetainedWhileChangingAndReleasedWhenIdle checks that the scratch key buffer
// is not discarded on every flush while no pages are cached, and is still released after idle
// frames once the recent window passes.
func TestStencilCacheKeyRetainedWhileChangingAndReleasedWhenIdle(t *testing.T) {
	vector.ResetStencilCache()

	// A 120-vertex polygon has a key of > 360 uint32 words, exceeding StencilCacheKeyRetainedLimit.
	const sides = 120
	buildChanging := func(i int, p *vector.Path) image.Rectangle {
		p.Reset()
		dx := float32(i%997) / 1994
		for k := range sides {
			a := float64(k) / float64(sides) * 2 * math.Pi
			x := 50 + dx + 30*float32(math.Cos(a))
			y := 50 + dx + 30*float32(math.Sin(a))
			if k == 0 {
				p.MoveTo(x, y)
			} else {
				p.LineTo(x, y)
			}
		}
		p.Close()
		return image.Rect(16, 16, 96, 96)
	}

	// Repeated transient flushes with no cached pages must not reallocate the scratch key buffer.
	if allocs := vector.StencilCacheKeyAllocs(50, buildChanging); allocs != 0 {
		t.Errorf("transient stencil key placements: got %v allocs/run, want 0", allocs)
	}
	if n := len(vector.StencilCachePageSizes()); n != 0 {
		t.Fatalf("got %d cache pages, want 0", n)
	}
	if got := vector.StencilCacheKeyCap(); got <= vector.StencilCacheKeyRetainedLimit {
		t.Fatalf("after changing flushes: key cap is %d, want > %d", got, vector.StencilCacheKeyRetainedLimit)
	}

	// After idle frames, sweepStencils must release the oversized key buffer even with zero GPU bytes.
	for range 3 * vector.AtlasRecentWindow {
		if err := vector.NextFrame(); err != nil {
			t.Fatal(err)
		}
	}
	if got := vector.StencilCacheKeyCap(); got != 0 {
		t.Errorf("after idle frames: key cap is %d, want 0", got)
	}
}

// TestStencilCachePinnedBudgetPreservesUnpinnedPages verifies that when pages already pinned by
// the current flush plus a newly requested page exceed stencilCacheMaxBytes, and no single
// unpinned victim page can be reused for the new size, existing unpinned pages are NOT churn-
// evicted before falling back to the transient atlas.
func TestStencilCachePinnedBudgetPreservesUnpinnedPages(t *testing.T) {
	vector.ResetStencilCache()
	vector.ResetStencilAtlas()

	dst := ggfx.NewImage(1024, 1600)
	defer dst.Deallocate()

	makeRect := func(x0, y0, x1, y1 float32) *vector.Path {
		var p vector.Path
		p.MoveTo(x0, y0)
		p.LineTo(x1, y0)
		p.LineTo(x1, y1)
		p.LineTo(x0, y1)
		p.Close()
		return &p
	}

	// Small unpinned path U: 32x32 AA -> 64x32 -> cached on a 256x256 page (0.25 MiB).
	pathU := makeRect(8, 8, 40, 40)
	// Two large pinned paths P1, P2: 1024x1600 AA -> 2048x1600 dedicated pages (~12.5 MiB each).
	// Make them distinct via slight horizontal inset so they get separate cache entries/pages.
	pathP1 := makeRect(0, 0, 1024, 1600)
	pathP2 := makeRect(0, 0, 1023.5, 1600)
	// Third large path P3: 1024x1400 AA -> 2048x1400 (~10.9 MiB).
	// Pinned (25.0 MiB) + P3 (10.9 MiB) = 35.9 MiB > 32 MiB, and U's 256x256 page cannot be reused.
	pathP3 := makeRect(0, 0, 1024, 1400)

	// Warm up U, P1, P2 twice so all three are cached (total ~25.25 MiB <= 32 MiB).
	for range 2 {
		fillPath(dst, pathU, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		fillPath(dst, pathP1, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		fillPath(dst, pathP2, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		dst.At(0, 0)
	}
	// Miss P3 once so it is admitted on its next fill.
	fillPath(dst, pathP3, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	dst.At(0, 0)

	pagesBefore := vector.StencilCachePageSizes()
	if len(pagesBefore) != 3 {
		t.Fatalf("expected 3 cached pages (U, P1, P2), got %v", pagesBefore)
	}

	// Flush P1 + P2 (pinning ~25 MiB) + P3 (admitted, needs ~10.9 MiB -> exceeds 32 MiB budget).
	dst.Clear()
	fillPath(dst, pathP1, color.RGBA{0x10, 0, 0, 0xff}, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	fillPath(dst, pathP2, color.RGBA{0, 0x20, 0, 0xff}, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	fillPath(dst, pathP3, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	if got, want := dst.At(512, 700), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Fatalf("P3 transient fallback pixel = %v, want %v", got, want)
	}

	// Verify pinnedBytes tracked P1 and P2 accurately.
	wantPinned := int64(2) * 4 * 2048 * 1600
	if got := vector.StencilCachePinnedBytes(); got != wantPinned {
		t.Errorf("StencilCachePinnedBytes = %d, want %d", got, wantPinned)
	}

	// Verify U's unpinned 256x256 page was NOT evicted.
	pagesAfter := vector.StencilCachePageSizes()
	if len(pagesAfter) != 3 {
		t.Fatalf("unpinned page was evicted on pinned-budget overflow: before=%v after=%v", pagesBefore, pagesAfter)
	}

	// Filling U again must be a steady-state cache hit (1 draw call, 0 render target switches).
	d0, s0 := vector.DrawCallCount(), vector.RenderTargetSwitchCount()
	fillPath(dst, pathU, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	dst.At(0, 0)
	if d, s := vector.DrawCallCount()-d0, vector.RenderTargetSwitchCount()-s0; d != 1 || s != 0 {
		t.Errorf("U after pinned-budget overflow: got %d draws and %d switches, want 1 and 0 (cache hit)", d, s)
	}
}

// TestStencilCacheRespectsMaxImageSize verifies that stencil cache page backing sizes never
// exceed the active maxStencilImageSize limit, including non-power-of-two limits.
func TestStencilCacheRespectsMaxImageSize(t *testing.T) {
	for _, limit := range []int{192, 300} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			vector.ResetStencilCache()
			vector.ResetStencilAtlas()
			vector.SetMaxStencilImageSizeForTesting(limit)
			defer vector.SetMaxStencilImageSizeForTesting(0)

			dst := ggfx.NewImage(400, 400)
			defer dst.Deallocate()

			var p vector.Path
			p.MoveTo(10, 10)
			p.LineTo(90, 10)
			p.LineTo(90, 90)
			p.LineTo(10, 90)
			p.Close()

			// Fill twice to admit and allocate a stencil cache page.
			for range 2 {
				fillPath(dst, &p, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
				dst.At(50, 50)
			}
			pages := vector.StencilCachePageSizes()
			if len(pages) == 0 {
				t.Fatalf("expected at least one cached page for small path")
			}
			for _, sz := range pages {
				if sz.X > limit || sz.Y > limit {
					t.Errorf("cached page size %v exceeds limit %d", sz, limit)
				}
			}
		})
	}
}

// TestStencilCacheSmallPathNotPackedOnOversizedPage verifies that a small path is never packed
// onto leftover space of a reused oversized dedicated page, so the oversized page can expire
// while the small path remains active.
func TestStencilCacheSmallPathNotPackedOnOversizedPage(t *testing.T) {
	vector.ResetStencilCache()
	vector.ResetStencilAtlas()

	dst := ggfx.NewImage(1024, 1600)
	defer dst.Deallocate()

	makeRect := func(x0, y0, x1, y1 float32) *vector.Path {
		var p vector.Path
		p.MoveTo(x0, y0)
		p.LineTo(x1, y0)
		p.LineTo(x1, y1)
		p.LineTo(x0, y1)
		p.Close()
		return &p
	}

	// 1. Cache oversized path A: 1024x1600 AA -> 2048x1600 dedicated page.
	pathA := makeRect(0, 0, 1024, 1600)
	for range 2 {
		fillPath(dst, pathA, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		dst.At(0, 0)
	}
	if pages := vector.StencilCachePageSizes(); len(pages) != 1 || pages[0] != image.Pt(2048, 1600) {
		t.Fatalf("after pathA: pages = %v, want [2048x1600]", pages)
	}

	// 2. Age pathA's page so it is eligible for reuse (pg.frame < now-1).
	for range 3 {
		if err := vector.NextFrame(); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Cache smaller oversized path B within ShrinkFactor area: 800x1200 AA -> 1600x1200.
	// It should reuse the 2048x1600 page, leaving free shelf/bottom space on it.
	pathB := makeRect(0, 0, 800, 1200)
	for range 2 {
		fillPath(dst, pathB, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		dst.At(0, 0)
	}
	if pages := vector.StencilCachePageSizes(); len(pages) != 1 || pages[0] != image.Pt(2048, 1600) {
		t.Fatalf("after pathB reuse: pages = %v, want [2048x1600]", pages)
	}

	// 4. Cache small path C (32x32 AA -> 64x32). It must allocate its own 256x256 page instead
	// of packing onto the leftover space of the 2048x1600 oversized page.
	pathC := makeRect(16, 16, 48, 48)
	for range 2 {
		fillPath(dst, pathC, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		dst.At(0, 0)
	}
	pages := vector.StencilCachePageSizes()
	if len(pages) != 2 {
		t.Fatalf("after small pathC: pages = %v, want 2 pages (oversized + small)", pages)
	}
	hasSmall := false
	for _, sz := range pages {
		if sz == image.Pt(256, 256) {
			hasSmall = true
		}
	}
	if !hasSmall {
		t.Fatalf("after small pathC: pages = %v, expected a 256x256 page for small path", pages)
	}

	// 5. Advance > 2*AtlasRecentWindow frames while continuing to draw ONLY small pathC.
	// The oversized 2048x1600 page must expire and be freed, leaving only the small 256x256 page.
	for i := range 2*vector.AtlasRecentWindow + 10 {
		if err := vector.NextFrame(); err != nil {
			t.Fatal(err)
		}
		if i%10 == 0 {
			fillPath(dst, pathC, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
			dst.At(32, 32)
		}
	}
	// One final draw of pathC ensures expire has run at the current frame.
	fillPath(dst, pathC, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	dst.At(32, 32)

	pagesAfter := vector.StencilCachePageSizes()
	if len(pagesAfter) != 1 || pagesAfter[0] != image.Pt(256, 256) {
		t.Errorf("after aging oversized page while drawing small pathC: pages = %v, want [(256,256)]", pagesAfter)
	}
}

// TestStencilCacheTrailingEmptySubPathHitsCache verifies that a path with a trailing empty
// sub-path (MoveTo with no drawing ops) produces the same stencil cache key and hits the cache
// of the identical path without the trailing MoveTo.
func TestStencilCacheTrailingEmptySubPathHitsCache(t *testing.T) {
	vector.ResetStencilCache()
	vector.ResetStencilAtlas()

	dst := ggfx.NewImage(128, 128)
	defer dst.Deallocate()

	var base vector.Path
	base.MoveTo(10, 10)
	base.LineTo(50, 10)
	base.LineTo(50, 50)
	base.LineTo(10, 50)
	base.Close()

	var withTrailing vector.Path
	withTrailing.AddPath(&base, nil)
	withTrailing.MoveTo(99, 99)

	// Warm base twice so it is cached.
	for range 2 {
		fillPath(dst, &base, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		dst.At(25, 25)
	}

	// Drawing withTrailing must hit base's cache entry (1 draw call, 0 render target switches).
	d0, s0 := vector.DrawCallCount(), vector.RenderTargetSwitchCount()
	fillPath(dst, &withTrailing, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	dst.At(25, 25)
	if d, s := vector.DrawCallCount()-d0, vector.RenderTargetSwitchCount()-s0; d != 1 || s != 0 {
		t.Errorf("path with trailing MoveTo: got %d draw calls and %d switches, want 1 and 0 (cache hit)", d, s)
	}
}
