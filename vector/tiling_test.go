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
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/vector"
)

// oracleOp represents a segment recorded for the independent CPU winding oracle.
type oracleOp struct {
	isQuad bool
	x1, y1 float64
	x2, y2 float64
}

type oracleSubPath struct {
	startX, startY float64
	ops            []oracleOp
}

// oraclePath records exact path operations in parallel with *vector.Path so tests can validate
// GPU stencil rasterization against an independent CPU winding-number oracle.
type oraclePath struct {
	path     vector.Path
	subPaths []oracleSubPath
}

func (o *oraclePath) MoveTo(x, y float32) {
	o.path.MoveTo(x, y)
	if len(o.subPaths) == 0 || len(o.subPaths[len(o.subPaths)-1].ops) > 0 {
		o.subPaths = append(o.subPaths, oracleSubPath{})
	}
	sp := &o.subPaths[len(o.subPaths)-1]
	sp.startX, sp.startY = float64(x), float64(y)
}

func (o *oraclePath) LineTo(x, y float32) {
	o.path.LineTo(x, y)
	if len(o.subPaths) == 0 {
		o.subPaths = append(o.subPaths, oracleSubPath{startX: float64(x), startY: float64(y)})
	}
	sp := &o.subPaths[len(o.subPaths)-1]
	sp.ops = append(sp.ops, oracleOp{x1: float64(x), y1: float64(y)})
}

func (o *oraclePath) QuadTo(x1, y1, x2, y2 float32) {
	o.path.QuadTo(x1, y1, x2, y2)
	if len(o.subPaths) == 0 {
		o.subPaths = append(o.subPaths, oracleSubPath{startX: float64(x1), startY: float64(y1)})
	}
	sp := &o.subPaths[len(o.subPaths)-1]
	sp.ops = append(sp.ops, oracleOp{
		isQuad: true,
		x1:     float64(x1),
		y1:     float64(y1),
		x2:     float64(x2),
		y2:     float64(y2),
	})
}

func (o *oraclePath) Close() {
	o.path.Close()
	if len(o.subPaths) == 0 {
		return
	}
	sp := &o.subPaths[len(o.subPaths)-1]
	if len(sp.ops) > 0 {
		sp.ops = append(sp.ops, oracleOp{x1: sp.startX, y1: sp.startY})
	}
}

func (o *oraclePath) AddRect(x0, y0, x1, y1 float32, cw bool) {
	o.MoveTo(x0, y0)
	if cw {
		o.LineTo(x1, y0)
		o.LineTo(x1, y1)
		o.LineTo(x0, y1)
	} else {
		o.LineTo(x0, y1)
		o.LineTo(x1, y1)
		o.LineTo(x1, y0)
	}
	o.Close()
}

// pointSegmentDistSq returns the squared distance from (px, py) to segment (x0, y0)-(x1, y1).
func pointSegmentDistSq(px, py, x0, y0, x1, y1 float64) float64 {
	dx, dy := x1-x0, y1-y0
	l2 := dx*dx + dy*dy
	if l2 == 0 {
		return (px-x0)*(px-x0) + (py-y0)*(py-y0)
	}
	t := ((px-x0)*dx + (py-y0)*dy) / l2
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	cx, cy := x0+t*dx, y0+t*dy
	return (px-cx)*(px-cx) + (py-cy)*(py-cy)
}

// lineWinding returns the +X horizontal ray winding contribution of segment (x0, y0)->(x1, y1)
// at sample (sx, sy), and reports whether (sx, sy) is within eps of the segment.
func lineWinding(sx, sy, x0, y0, x1, y1, eps float64) (int, bool) {
	near := pointSegmentDistSq(sx, sy, x0, y0, x1, y1) <= eps*eps
	if y0 <= sy && y1 > sy {
		t := (sy - y0) / (y1 - y0)
		if x0+t*(x1-x0) > sx {
			return 1, near
		}
	} else if y1 <= sy && y0 > sy {
		t := (sy - y0) / (y1 - y0)
		if x0+t*(x1-x0) > sx {
			return -1, near
		}
	}
	return 0, near
}

// quadDistSq computes the minimum squared distance from (sx, sy) to quadratic Bezier (x0,y0)-(x1,y1)-(x2,y2).
func quadDistSq(sx, sy, x0, y0, x1, y1, x2, y2 float64) float64 {
	eval := func(t float64) float64 {
		mt := 1 - t
		dx := mt*mt*x0 + 2*mt*t*x1 + t*t*x2 - sx
		dy := mt*mt*y0 + 2*mt*t*y1 + t*t*y2 - sy
		return dx*dx + dy*dy
	}
	const samples = 16
	bestT := 0.0
	bestD := eval(0)
	for k := 1; k <= samples; k++ {
		t := float64(k) / samples
		if d := eval(t); d < bestD {
			bestD = d
			bestT = t
		}
	}
	lo := max(0.0, bestT-1.0/samples)
	hi := min(1.0, bestT+1.0/samples)
	for range 20 {
		m1 := lo + (hi-lo)/3
		m2 := hi - (hi-lo)/3
		if eval(m1) < eval(m2) {
			hi = m2
		} else {
			lo = m1
		}
	}
	return eval(0.5 * (lo + hi))
}

// monoQuadWinding computes the +X horizontal ray winding contribution of a y-monotonic quadratic
// Bezier curve (x0,y0)-(x1,y1)-(x2,y2) at (sx, sy).
func monoQuadWinding(sx, sy, x0, y0, x1, y1, x2, y2, eps float64) (int, bool) {
	near := false
	minX := min(x0, x1, x2) - eps
	maxX := max(x0, x1, x2) + eps
	minY := min(y0, y1, y2) - eps
	maxY := max(y0, y1, y2) + eps
	if sx >= minX && sx <= maxX && sy >= minY && sy <= maxY {
		if quadDistSq(sx, sy, x0, y0, x1, y1, x2, y2) <= eps*eps {
			near = true
		}
	}

	var dir int
	if y0 <= sy && y2 > sy {
		dir = 1
	} else if y2 <= sy && y0 > sy {
		dir = -1
	} else {
		return 0, near
	}

	// Because the sub-curve is y-monotonic, y(t) == sy has a unique root in [0, 1].
	lo, hi := 0.0, 1.0
	for range 60 {
		mid := 0.5 * (lo + hi)
		mt := 1 - mid
		ym := mt*mt*y0 + 2*mt*mid*y1 + mid*mid*y2
		if (dir == 1 && ym < sy) || (dir == -1 && ym > sy) {
			lo = mid
		} else {
			hi = mid
		}
	}
	t := 0.5 * (lo + hi)
	mt := 1 - t
	xc := mt*mt*x0 + 2*mt*t*x1 + t*t*x2
	if math.Abs(xc-sx) <= eps {
		near = true
	}
	if xc > sx {
		return dir, near
	}
	return 0, near
}

// quadWinding splits a quadratic Bezier at its y-extremum (if any) into y-monotonic sub-curves
// and returns the exact +X ray winding contribution at (sx, sy).
func quadWinding(sx, sy, x0, y0, x1, y1, x2, y2, eps float64) (int, bool) {
	denom := y0 - 2*y1 + y2
	if denom != 0 {
		if t := (y0 - y1) / denom; t > 0 && t < 1 {
			mt := 1 - t
			x01, y01 := mt*x0+t*x1, mt*y0+t*y1
			x12, y12 := mt*x1+t*x2, mt*y1+t*y2
			xm, ym := mt*x01+t*x12, mt*y01+t*y12
			w1, n1 := monoQuadWinding(sx, sy, x0, y0, x01, y01, xm, ym, eps)
			w2, n2 := monoQuadWinding(sx, sy, xm, ym, x12, y12, x2, y2, eps)
			return w1 + w2, n1 || n2
		}
	}
	return monoQuadWinding(sx, sy, x0, y0, x1, y1, x2, y2, eps)
}

// windingAt computes the signed winding number of o at point (sx, sy) and reports whether
// (sx, sy) lies within eps of any segment or curve boundary (or horizontal vertex line).
func (o *oraclePath) windingAt(sx, sy, eps float64) (int, bool) {
	var total int
	var near bool
	for _, sp := range o.subPaths {
		if len(sp.ops) == 0 {
			continue
		}
		cx, cy := sp.startX, sp.startY
		if math.Abs(cy-sy) <= eps {
			near = true
		}
		for _, op := range sp.ops {
			var w int
			var n bool
			if op.isQuad {
				w, n = quadWinding(sx, sy, cx, cy, op.x1, op.y1, op.x2, op.y2, eps)
				cx, cy = op.x2, op.y2
			} else {
				w, n = lineWinding(sx, sy, cx, cy, op.x1, op.y1, eps)
				cx, cy = op.x1, op.y1
			}
			total += w
			near = near || n
			if math.Abs(cy-sy) <= eps {
				near = true
			}
		}
		if cx != sp.startX || cy != sp.startY {
			w, n := lineWinding(sx, sy, cx, cy, sp.startX, sp.startY, eps)
			total += w
			near = near || n
		}
	}
	return total, near
}

// expectedAlpha returns the expected white-on-transparent alpha byte at pixel (px, py)
// and whether all samples were cleanly away from path boundaries (certain == true).
func (o *oraclePath) expectedAlpha(px, py int, aa bool, rule vector.FillRule, offsets [][2]float64) (uint8, bool) {
	// 1/64 px safely clears GPU 8-bit (1/256 px) subpixel snapping and clip-space NDC rounding.
	const eps = 1.0 / 64.0
	sampleHit := func(sx, sy float64) (int, bool) {
		w, near := o.windingAt(sx, sy, eps)
		var hit int
		switch rule {
		case vector.FillRuleNonZero:
			if w != 0 {
				hit = 1
			}
		case vector.FillRuleEvenOdd:
			if w < 0 {
				w = -w
			}
			if w%2 == 1 {
				hit = 1
			}
		}
		return hit, !near
	}
	if !aa {
		hit, certain := sampleHit(float64(px)+0.5, float64(py)+0.5)
		return uint8(hit * 255), certain
	}
	var hits int
	certain := true
	for _, off := range offsets {
		h, ok := sampleHit(float64(px)+0.5-off[0], float64(py)+0.5-off[1])
		hits += h
		certain = certain && ok
	}
	return uint8(math.Round(float64(hits) / float64(len(offsets)) * 255)), certain
}

func renderPathWithLimit(bounds, clip image.Rectangle, p *vector.Path, aa bool, rule vector.FillRule, limit int) []byte {
	vector.ResetStencilCache()
	vector.ResetStencilAtlas()
	vector.SetMaxStencilImageSizeForTesting(limit)
	defer vector.SetMaxStencilImageSizeForTesting(0)

	dst := ggfx.NewImageWithOptions(bounds, nil)
	defer dst.Deallocate()

	target := dst
	if !clip.Empty() && clip != bounds {
		target = dst.SubImage(clip).(*ggfx.Image)
	}
	fillPath(target, p, color.White, aa, rule, ggfx.BlendSourceOver)

	pix := make([]byte, 4*bounds.Dx()*bounds.Dy())
	dst.ReadPixels(pix)

	if limit > 0 {
		for _, s := range vector.StencilCachePageSizes() {
			if s.X > limit || s.Y > limit {
				panic(fmt.Sprintf("stencil cache page %v exceeds limit %d", s, limit))
			}
		}
		for _, s := range vector.StencilAtlasImageSizes() {
			if s.X > limit || s.Y > limit {
				panic(fmt.Sprintf("stencil atlas image %v exceeds limit %d", s, limit))
			}
		}
	}
	return pix
}

// compareTiledWithRefAndOracle verifies both:
//  1. Every pixel whose samples are away from path boundaries (certain == true) has exact 0 diff
//     between tiled and untiled GPU output AND agrees with the independent CPU winding oracle.
//  2. Even on boundary pixels where a sample lies within eps of a diagonal/curved edge (where
//     different stencil texture widths can round clip-space NDC by 1 ULP), tiled and untiled
//     never disagree by more than 1 AA sample (32/255 for AA) and never exhibit a winding break.
func compareTiledWithRefAndOracle(t *testing.T, tiled, ref []byte, bounds, clip image.Rectangle, o *oraclePath, aa bool, rule vector.FillRule, requireBitExact bool) {
	t.Helper()
	if requireBitExact {
		if diffs := diffPixels(tiled, ref, bounds.Dx(), 5); len(diffs) > 0 {
			t.Fatalf("tiled vs untiled differ: %v", diffs)
		}
	}
	offsets := vector.AASampleOffsets()
	w := bounds.Dx()
	activeClip := bounds
	if !clip.Empty() {
		activeClip = bounds.Intersect(clip)
	}
	var checked, boundaryDiffs int
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			off := 4 * ((y-bounds.Min.Y)*w + (x - bounds.Min.X))
			got := [4]byte(tiled[off : off+4])
			wantRef := [4]byte(ref[off : off+4])
			if !image.Pt(x, y).In(activeClip) {
				if got != ([4]byte{}) || wantRef != ([4]byte{}) {
					t.Fatalf("pixel (%d,%d) outside clip %v: tiled=%v ref=%v, want zero", x, y, activeClip, got, wantRef)
				}
				continue
			}
			wantA, certain := o.expectedAlpha(x, y, aa, rule, offsets)
			if certain {
				checked++
				if got != wantRef {
					t.Fatalf("certain pixel (%d,%d) aa=%t rule=%d: tiled=%v != ref=%v (oracle alpha=%d)", x, y, aa, rule, got, wantRef, wantA)
				}
				diff := int(got[3]) - int(wantA)
				if diff < 0 {
					diff = -diff
				}
				// Allow 1 LSB difference from float rounding of k/8*255.
				if diff > 1 {
					t.Fatalf("oracle mismatch at (%d,%d) aa=%t rule=%d: got=%v, want alpha=%d", x, y, aa, rule, got, wantA)
				}
				continue
			}
			if got != wantRef {
				boundaryDiffs++
				if aa {
					// Clip-space rounding across texture widths can flip at most 1/8 sample on a boundary.
					diff := int(got[3]) - int(wantRef[3])
					if diff < 0 {
						diff = -diff
					}
					if diff > 33 {
						t.Fatalf("boundary pixel (%d,%d) aa=true rule=%d: tiled=%v vs ref=%v exceeds 1 AA sample (diff=%d)", x, y, rule, got, wantRef, diff)
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatalf("oracle checked 0 certain pixels")
	}
	// Sanity bound: only isolated pixels with a sample right on a curve/diagonal edge may differ.
	if boundaryDiffs > max(16, (bounds.Dx()*bounds.Dy())/200) {
		t.Fatalf("too many boundary diffs (%d) for %v", boundaryDiffs, bounds)
	}
}

// TestTilingLargeRectInteriorTile verifies that a large rectangle whose outline lies strictly
// outside an interior tile preserves winding == 1 inside that interior tile (never clipped or
// re-closed at tile boundaries) across NonZero/EvenOdd and AA/non-AA.
func TestTilingLargeRectInteriorTile(t *testing.T) {
	bounds := image.Rect(0, 0, 380, 300)
	var o oraclePath
	o.AddRect(10, 10, 370, 290, true)

	for _, limit := range []int{64, 128, 130} {
		for _, aa := range []bool{false, true} {
			for _, rule := range []vector.FillRule{vector.FillRuleNonZero, vector.FillRuleEvenOdd} {
				t.Run(fmt.Sprintf("limit=%d/aa=%t/rule=%d", limit, aa, rule), func(t *testing.T) {
					ref := renderPathWithLimit(bounds, bounds, &o.path, aa, rule, 0)
					tiled := renderPathWithLimit(bounds, bounds, &o.path, aa, rule, limit)
					compareTiledWithRefAndOracle(t, tiled, ref, bounds, bounds, &o, aa, rule, true)
					// Spot-check interior tile strictly disjoint from all 4 rectangle edges.
					for y := 140; y < 200; y += 13 {
						for x := 140; x < 240; x += 13 {
							off := 4 * (y*bounds.Dx() + x)
							if [4]byte(tiled[off:off+4]) != [4]byte{255, 255, 255, 255} {
								t.Fatalf("interior tile pixel (%d,%d) = %v, want white", x, y, tiled[off:off+4])
							}
						}
					}
				})
			}
		}
	}
}

// TestTilingComplexWindingAndCurves verifies holes, opposite-winding subpaths, same-direction
// overlaps, self-intersecting stars, and quadratic Bezier curves across tile boundaries, sub-image
// clips, and non-zero destination origins.
func TestTilingComplexWindingAndCurves(t *testing.T) {
	buildComplex := func() *oraclePath {
		var o oraclePath
		// Outer CW rectangle spanning many tiles.
		o.AddRect(12, 12, 308, 244, true)
		// Inner CCW hole spanning multiple tiles.
		o.AddRect(60, 48, 180, 196, false)
		// Inner-inner CW island inside the hole.
		o.AddRect(92, 84, 148, 160, true)
		// Same-direction (CW) overlapping rectangle on the right: NonZero -> filled (w=2),
		// EvenOdd -> hole (w=2 mod 2 == 0).
		o.AddRect(196, 44, 284, 204, true)
		// Self-intersecting 5-point star with snapped vertices across tile seams.
		const cx, cy, rad = 160.0, 128.0, 108.0
		for i := range 5 {
			a := float64(i*2) / 5.0 * 2 * math.Pi
			x := snap(float32(cx + rad*math.Cos(a)))
			y := snap(float32(cy + rad*math.Sin(a)))
			if i == 0 {
				o.MoveTo(x, y)
			} else {
				o.LineTo(x, y)
			}
		}
		o.Close()
		// Curved almond shape using quadratic Beziers crossing multiple tile seams.
		o.MoveTo(24, 128)
		o.QuadTo(160, -24, 296, 128)
		o.QuadTo(160, 280, 24, 128)
		o.Close()
		return &o
	}

	o := buildComplex()
	cases := []struct {
		name   string
		bounds image.Rectangle
		clip   image.Rectangle
		limit  int
	}{
		{"full/limit=96", image.Rect(0, 0, 320, 256), image.Rect(0, 0, 320, 256), 96},
		{"full/limit=128", image.Rect(0, 0, 320, 256), image.Rect(0, 0, 320, 256), 128},
		{"subimage/limit=96", image.Rect(0, 0, 320, 256), image.Rect(37, 29, 271, 217), 96},
		{"nonzero-origin/limit=110", image.Rect(-20, -16, 300, 240), image.Rect(-20, -16, 300, 240), 110},
	}

	// First verify nested holes and opposite/same-winding rectangles bit-exact across all pixels.
	var rectNested oraclePath
	rectNested.AddRect(12, 12, 308, 244, true)  // outer CW
	rectNested.AddRect(60, 48, 180, 196, false) // inner CCW hole
	rectNested.AddRect(92, 84, 148, 160, true)  // inner-inner CW island
	rectNested.AddRect(196, 44, 284, 204, true) // same-direction CW overlap (NonZero=fill, EvenOdd=hole)
	for _, aa := range []bool{false, true} {
		for _, rule := range []vector.FillRule{vector.FillRuleNonZero, vector.FillRuleEvenOdd} {
			t.Run(fmt.Sprintf("nested-rects/aa=%t/rule=%d", aa, rule), func(t *testing.T) {
				b := image.Rect(0, 0, 320, 256)
				ref := renderPathWithLimit(b, b, &rectNested.path, aa, rule, 0)
				tiled := renderPathWithLimit(b, b, &rectNested.path, aa, rule, 96)
				compareTiledWithRefAndOracle(t, tiled, ref, b, b, &rectNested, aa, rule, true)
			})
		}
	}

	for _, tc := range cases {
		for _, aa := range []bool{false, true} {
			for _, rule := range []vector.FillRule{vector.FillRuleNonZero, vector.FillRuleEvenOdd} {
				t.Run(fmt.Sprintf("%s/aa=%t/rule=%d", tc.name, aa, rule), func(t *testing.T) {
					ref := renderPathWithLimit(tc.bounds, tc.clip, &o.path, aa, rule, 0)
					tiled := renderPathWithLimit(tc.bounds, tc.clip, &o.path, aa, rule, tc.limit)
					compareTiledWithRefAndOracle(t, tiled, ref, tc.bounds, tc.clip, o, aa, rule, false)
				})
			}
		}
	}
}

// TestTileStencilReusedAcrossPathsAndFlushes checks that tiled paths share one tile stencil image
// across paths and flushes, rather than making one per tiled path, and that a path drawn after
// another left its stencil buffers in it is drawn exactly as on a new image. Trim releases it.
func TestTileStencilReusedAcrossPathsAndFlushes(t *testing.T) {
	bounds := image.Rect(0, 0, 320, 256)
	const limit = 96

	// a winds both ways and has curves; b covers all of a's tiles, leaving every stencil buffer
	// written.
	var a, b oraclePath
	a.AddRect(12, 12, 308, 244, true)
	a.AddRect(60, 48, 180, 196, false)
	a.MoveTo(24, 128)
	a.QuadTo(160, -24, 296, 128)
	a.QuadTo(160, 280, 24, 128)
	a.Close()
	b.AddRect(0, 0, 320, 256, true)
	b.AddRect(40, 40, 280, 216, true)

	render := func(p *vector.Path, aa bool) []byte {
		dst := ggfx.NewImageWithOptions(bounds, nil)
		defer dst.Deallocate()
		fillPath(dst, p, color.White, aa, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		pix := make([]byte, 4*bounds.Dx()*bounds.Dy())
		dst.ReadPixels(pix) // flushes the fill
		return pix
	}

	vector.SetMaxStencilImageSizeForTesting(limit)
	defer vector.SetMaxStencilImageSizeForTesting(0)
	for _, aa := range []bool{false, true} {
		t.Run(fmt.Sprintf("aa=%t", aa), func(t *testing.T) {
			vector.ResetStencilCache()
			vector.ResetStencilAtlas()
			_, allocs0 := vector.TileStencilForTesting()

			fresh := render(&a.path, aa)
			_ = render(&b.path, aa)
			reused := render(&a.path, aa)
			if diffs := diffPixels(reused, fresh, bounds.Dx(), 5); len(diffs) > 0 {
				t.Fatalf("a path drawn on the reused tile stencil differs from one drawn on a new one: %v", diffs)
			}

			size, allocs := vector.TileStencilForTesting()
			if got := allocs - allocs0; got != 1 {
				t.Errorf("tile stencil images made for 3 tiled paths in 3 flushes = %d, want 1", got)
			}
			want := image.Pt(limit, limit)
			if size != want {
				t.Errorf("kept tile stencil image is %v, want %v", size, want)
			}
			if got := vector.StencilBytes(); got < 4*int64(want.X*want.Y) {
				t.Errorf("StencilBytes() = %d, want it to count the %v tile stencil image", got, want)
			}

			runTrimInVectorTest(t)
			if size, _ := vector.TileStencilForTesting(); size != (image.Point{}) {
				t.Errorf("tile stencil image after Trim is %v, want none", size)
			}
			if got := vector.StencilBytes(); got != 0 {
				t.Errorf("StencilBytes() after Trim = %d, want 0", got)
			}
		})
	}
}

// TestTilingPreservesBlendOrderWithNormalPaths checks that tiled paths interleaved with normal
// cached/batched paths in the same flush preserve exact painter's-order blending.
func TestTilingPreservesBlendOrderWithNormalPaths(t *testing.T) {
	const w, h = 260, 200
	drawMixed := func(limit int, blend ggfx.Blend) []byte {
		vector.ResetStencilCache()
		vector.ResetStencilAtlas()
		vector.SetMaxStencilImageSizeForTesting(limit)
		defer vector.SetMaxStencilImageSizeForTesting(0)

		dst := ggfx.NewImage(w, h)
		defer dst.Deallocate()
		dst.Fill(color.RGBA{0x10, 0x20, 0x30, 0xff})

		// P0: small normal path (contained, non-tiled).
		var p0 vector.Path
		p0.MoveTo(20, 20)
		p0.LineTo(68, 20)
		p0.LineTo(68, 68)
		p0.LineTo(20, 68)
		p0.Close()
		fillPath(dst, &p0, color.NRGBA{0xff, 0x20, 0x20, 0xc0}, true, vector.FillRuleNonZero, blend)

		// P1: huge tiled path overlapping P0 and P2.
		var p1 vector.Path
		p1.MoveTo(10, 10)
		p1.LineTo(250, 10)
		p1.LineTo(250, 190)
		p1.LineTo(10, 190)
		p1.Close()
		fillPath(dst, &p1, color.NRGBA{0x20, 0xd0, 0x40, 0x80}, true, vector.FillRuleNonZero, blend)

		// P2: small normal path on top of P1.
		var p2 vector.Path
		p2.MoveTo(40, 40)
		p2.LineTo(88, 40)
		p2.LineTo(88, 88)
		p2.LineTo(40, 88)
		p2.Close()
		fillPath(dst, &p2, color.NRGBA{0x20, 0x40, 0xff, 0xc0}, true, vector.FillRuleNonZero, blend)

		// P3: second huge tiled curved path on top of P2.
		var p3 vector.Path
		p3.MoveTo(16, 100)
		p3.QuadTo(130, 0, 244, 100)
		p3.QuadTo(130, 200, 16, 100)
		p3.Close()
		fillPath(dst, &p3, color.NRGBA{0xff, 0xe0, 0x20, 0xa0}, true, vector.FillRuleEvenOdd, blend)

		// P4: final small normal path on top of P3.
		var p4 vector.Path
		p4.MoveTo(110, 80)
		p4.LineTo(150, 80)
		p4.LineTo(150, 120)
		p4.LineTo(110, 120)
		p4.Close()
		fillPath(dst, &p4, color.NRGBA{0xff, 0xff, 0xff, 0xe0}, true, vector.FillRuleNonZero, blend)

		pix := make([]byte, 4*w*h)
		dst.ReadPixels(pix)
		return pix
	}

	for _, blend := range []ggfx.Blend{ggfx.BlendSourceOver, ggfx.BlendLighter} {
		ref := drawMixed(0, blend)
		tiled := drawMixed(128, blend)
		// Verify all interior overlap regions (P0/P1, P1/P2, P1/P3, P3/P4) are bit-exact, and at
		// most a handful of isolated curve-boundary pixels differ by <= 1 AA sample (1/8 of alpha).
		checkPts := [][2]int{{30, 30}, {55, 55}, {130, 100}, {180, 100}, {220, 40}}
		for _, pt := range checkPts {
			off := 4 * (pt[1]*w + pt[0])
			if [4]byte(tiled[off:off+4]) != [4]byte(ref[off:off+4]) {
				t.Fatalf("blend=%v overlap point %v: tiled=%v != ref=%v", blend, pt, tiled[off:off+4], ref[off:off+4])
			}
		}
		var diffCount int
		for i := 0; i < len(ref); i += 4 {
			if [4]byte(tiled[i:i+4]) == [4]byte(ref[i:i+4]) {
				continue
			}
			diffCount++
			for c := range 4 {
				d := int(tiled[i+c]) - int(ref[i+c])
				if d < 0 {
					d = -d
				}
				if d > 24 {
					t.Fatalf("blend=%v pixel (%d,%d) ch=%d: tiled=%v vs ref=%v exceeds 1 AA sample", blend, (i/4)%w, (i/4)/w, c, tiled[i:i+4], ref[i:i+4])
				}
			}
		}
		if diffCount > 8 {
			t.Errorf("blend=%v: too many differing pixels (%d) between tiled and untiled", blend, diffCount)
		}
	}
}

// TestTargetFirstStencilLoopMinimizesSwitches verifies that when a single flush renders curved
// paths across multiple stencil atlas images, each stencil image is bound once for both fill and
// bezier passes rather than switching across all images twice.
func TestTargetFirstStencilLoopMinimizesSwitches(t *testing.T) {
	vector.ResetStencilCache()
	vector.ResetStencilAtlas()
	vector.SetStencilCacheDisabled(true)
	defer vector.SetStencilCacheDisabled(false)
	// Force small atlas images (256x256) so 4 contained curved paths of size 112x224 (224x224 AA)
	// each occupy their own atlas image (4 atlas images total).
	vector.SetMaxStencilImageSizeForTesting(256)
	defer vector.SetMaxStencilImageSizeForTesting(0)

	dst := ggfx.NewImage(256, 256)
	defer dst.Deallocate()

	for i := range 4 {
		var p vector.Path
		x0 := float32(10 + i*2)
		p.MoveTo(x0, 10)
		p.QuadTo(x0+100, 10, x0+100, 110)
		p.QuadTo(x0+100, 210, x0, 210)
		p.Close()
		fillPath(dst, &p, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
	}

	s0 := vector.RenderTargetSwitchCount()
	dst.At(0, 0)
	switches := vector.RenderTargetSwitchCount() - s0

	atlasCount := len(vector.StencilAtlasImageSizes())
	if atlasCount < 3 {
		t.Fatalf("expected at least 3 atlas images for multi-target test, got %d", atlasCount)
	}
	// Target-first loop: dst -> img0 (fill+bezier) -> img1 (fill+bezier) -> ... -> dst = atlasCount + 1 switches.
	// Old shader-first loop would take 2*atlasCount + 1 switches.
	if want := atlasCount + 1; switches != want {
		t.Errorf("RenderTargetSwitchCount = %d for %d curved stencil images, want %d", switches, atlasCount, want)
	}
}

// TestStencilAtlasNoThrashMixed5KAndSmallTargets verifies M-4: alternating vector fills between a
// large 5K target (> defaultMaxStencilImageSize = 4093) and a small 256x256 offscreen target
// within the same frame or across frames must not destroy and reallocate the stencil atlas image
// on every alternation, while still shrinking once large draws cease for the idle window.
func TestStencilAtlasNoThrashMixed5KAndSmallTargets(t *testing.T) {
	vector.SetMaxStencilImageSizeForTesting(8192)
	defer vector.SetMaxStencilImageSizeForTesting(0)

	target5K := image.Rect(0, 0, 5008, 2800)
	targetSmall := image.Rect(0, 0, 256, 256)
	rect5K := image.Rect(0, 0, 5008, 2800)
	rectSmall := image.Rect(16, 16, 144, 144)

	for _, sameFrame := range []bool{true, false} {
		name := "across-frames"
		if sameFrame {
			name = "same-frame"
		}
		t.Run(name, func(t *testing.T) {
			a := vector.NewStencilAtlas()
			defer a.Dispose()

			for i := range 4 * vector.AtlasRecentWindow {
				setRectsNoAA(a, target5K, rect5K)
				if !sameFrame {
					a.Advance(1)
				}
				setRectsNoAA(a, targetSmall, rectSmall)
				if sameFrame && i%2 == 1 {
					a.Advance(1)
				} else if !sameFrame {
					a.Advance(1)
				}
			}
			if got := a.Allocations(); got != 1 {
				t.Fatalf("allocations while alternating 5K and 256x256 targets = %d, want 1 (no GPU texture thrashing)", got)
			}
			sizes := a.ImageSizes()
			if len(sizes) != 1 || sizes[0].X < 5008 || sizes[0].X > 8192 || sizes[0].Y < 2800 || sizes[0].Y > 8192 {
				t.Fatalf("atlas image sizes during mixed draws = %v, want single image covering 5008x2800 within 8192", sizes)
			}

			// Once 5K draws stop for 3*AtlasRecentWindow frames, the atlas must still shrink down.
			for range 3 * vector.AtlasRecentWindow {
				a.Advance(1)
				setRectsNoAA(a, targetSmall, rectSmall)
			}
			if got := a.Allocations(); got != 2 {
				t.Errorf("allocations after shrinking to 256x256 = %d, want 2", got)
			}
			if s := a.ImageSizes()[0]; s.X > 512 || s.Y > 512 {
				t.Errorf("atlas size after 5K ceased = %v, want <= 512x512", s)
			}
		})
	}
}

// FuzzVectorGeometryAndTiling fuzzes multi-subpath polygons, holes, opposite windings,
// self-intersections, and quadratic Bezier curves under small tile limits, asserting exact
// pixel equivalence against untiled rendering and consistency with the CPU winding oracle.
func FuzzVectorGeometryAndTiling(f *testing.F) {
	f.Add([]byte{1, 0, 3, 20, 20, 140, 20, 140, 110, 20, 110, 50, 40, 50, 90, 110, 90, 110, 40}, uint8(0), true, uint8(0))
	f.Add([]byte{2, 1, 4, 10, 10, 150, 10, 150, 120, 10, 120, 30, 64, 80, 5, 130, 64, 80, 122}, uint8(1), true, uint8(1))
	f.Add([]byte{0, 2, 5, 5, 5, 155, 120, 5, 120, 155, 5, 80, 10, 80, 118}, uint8(1), false, uint8(2))
	f.Add([]byte{3, 3, 2, 16, 16, 144, 16, 144, 112, 16, 112, 40, 40, 120, 40, 120, 88, 40, 88}, uint8(0), true, uint8(3))

	limits := []int{64, 96, 128, 160}
	f.Fuzz(func(t *testing.T, data []byte, ruleByte uint8, aa bool, limitIdx uint8) {
		if len(data) < 6 {
			return
		}
		const w, h = 160, 128
		bounds := image.Rect(0, 0, w, h)
		limit := limits[int(limitIdx)%len(limits)]
		rule := vector.FillRuleNonZero
		if ruleByte&1 == 1 {
			rule = vector.FillRuleEvenOdd
		}

		// Optionally exercise a sub-image clip.
		clip := bounds
		pos := 0
		nextByte := func() byte {
			b := data[pos%len(data)]
			pos++
			return b
		}
		coord := func(maxV int) float32 {
			// Snap to 1/4 pixel grid in [-8, maxV+8] so GPU rasterization is deterministic
			// across tile translations while still exercising fractional & out-of-bounds geometry.
			v := float32(int(nextByte())%(4*(maxV+16)))/4.0 - 8.0
			return snap(v)
		}

		if nextByte()&7 == 0 {
			x0 := int(nextByte()) % (w / 2)
			y0 := int(nextByte()) % (h / 2)
			x1 := x0 + 16 + int(nextByte())%(w-x0-16)
			y1 := y0 + 16 + int(nextByte())%(h-y0-16)
			clip = image.Rect(x0, y0, x1, y1)
		}

		var o oraclePath
		// Always include one spanning outer contour half the time so interior tiles are exercised.
		if nextByte()&1 == 0 {
			cw := nextByte()&1 == 0
			o.AddRect(6, 6, float32(w-6), float32(h-6), cw)
		}

		subCount := 1 + int(nextByte())%3
		for range subCount {
			sx, sy := coord(w), coord(h)
			o.MoveTo(sx, sy)
			opCount := 2 + int(nextByte())%5
			for range opCount {
				if nextByte()&1 == 0 {
					o.LineTo(coord(w), coord(h))
				} else {
					o.QuadTo(coord(w), coord(h), coord(w), coord(h))
				}
			}
			o.Close()
		}

		ref := renderPathWithLimit(bounds, clip, &o.path, aa, rule, 0)
		tiled := renderPathWithLimit(bounds, clip, &o.path, aa, rule, limit)
		compareTiledWithRefAndOracle(t, tiled, ref, bounds, clip, &o, aa, rule, false)
	})
}

// TestCoverQuadClippedToUnroundedVisibleBounds verifies that cover quads for non-16-aligned paths
// are clipped to exact unrounded path visible bounds rather than 16px-rounded rendering bounds,
// preventing up to 15px corruption outside path.Bounds() under destination-modifying blends and
// keeping untiled and tiled rendering identical.
func TestCoverQuadClippedToUnroundedVisibleBounds(t *testing.T) {
	const w, h = 100, 100
	bg := color.RGBA{0x20, 0x40, 0x80, 0xff}
	fg := color.RGBA{0xc0, 0x30, 0x10, 0xff}

	// 20x20 rect at (10,10)-(30,30): 16px-rounded rendering bounds would be 32x32 extending to (42,42).
	var p vector.Path
	p.MoveTo(10, 10)
	p.LineTo(30, 10)
	p.LineTo(30, 30)
	p.LineTo(10, 30)
	p.Close()

	blends := []struct {
		name  string
		blend ggfx.Blend
	}{
		{"BlendCopy", ggfx.BlendCopy},
		{"BlendClear", ggfx.BlendClear},
		{"BlendSourceIn", ggfx.BlendSourceIn},
		{"BlendDestinationIn", ggfx.BlendDestinationIn},
		{"BlendDestinationAtop", ggfx.BlendDestinationAtop},
	}

	render := func(blend ggfx.Blend, aa bool, limit int, clip image.Rectangle) []byte {
		vector.ResetStencilCache()
		vector.ResetStencilAtlas()
		vector.SetMaxStencilImageSizeForTesting(limit)
		defer vector.SetMaxStencilImageSizeForTesting(0)

		dst := ggfx.NewImage(w, h)
		defer dst.Deallocate()
		dst.Fill(bg)
		target := dst
		if !clip.Empty() {
			target = dst.SubImage(clip).(*ggfx.Image)
		}
		fillPath(target, &p, fg, aa, vector.FillRuleNonZero, blend)
		pix := make([]byte, 4*w*h)
		dst.ReadPixels(pix)
		return pix
	}

	outsidePts := [][2]int{
		{9, 15}, {15, 9},
		{30, 15}, {31, 15}, {41, 15},
		{15, 30}, {15, 31}, {15, 41},
		{30, 30}, {35, 35}, {41, 41},
	}

	for _, tc := range blends {
		for _, aa := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/aa=%t", tc.name, aa), func(t *testing.T) {
				// limit=16 forces tiling for both AA (40x20 > 16) and non-AA (20x20 > 16).
				untiled := render(tc.blend, aa, 0, image.Rectangle{})
				tiled := render(tc.blend, aa, 16, image.Rectangle{})

				if diffs := diffPixels(untiled, tiled, w, 5); len(diffs) > 0 {
					t.Errorf("untiled and tiled pixels differ: %v", diffs)
				}
				for _, pt := range outsidePts {
					off := 4 * (pt[1]*w + pt[0])
					got := color.RGBA{untiled[off], untiled[off+1], untiled[off+2], untiled[off+3]}
					if got != bg {
						t.Errorf("untiled pixel (%d,%d) outside path.Bounds() = %v, want background %v", pt[0], pt[1], got, bg)
					}
					gotT := color.RGBA{tiled[off], tiled[off+1], tiled[off+2], tiled[off+3]}
					if gotT != bg {
						t.Errorf("tiled pixel (%d,%d) outside path.Bounds() = %v, want background %v", pt[0], pt[1], gotT, bg)
					}
				}
			})
		}
	}

	// Also verify sub-image clipping with non-16-aligned clipped bounds under BlendCopy.
	subClip := image.Rect(15, 15, 28, 28) // visible bounds = 13x13
	untiledSub := render(ggfx.BlendCopy, true, 0, subClip)
	tiledSub := render(ggfx.BlendCopy, true, 8, subClip)
	if diffs := diffPixels(untiledSub, tiledSub, w, 5); len(diffs) > 0 {
		t.Errorf("sub-image untiled and tiled pixels differ: %v", diffs)
	}
	for _, pt := range [][2]int{{14, 20}, {20, 14}, {28, 20}, {20, 28}, {29, 29}} {
		off := 4 * (pt[1]*w + pt[0])
		got := color.RGBA{untiledSub[off], untiledSub[off+1], untiledSub[off+2], untiledSub[off+3]}
		if got != bg {
			t.Errorf("sub-image pixel (%d,%d) outside clip = %v, want background %v", pt[0], pt[1], got, bg)
		}
	}
}

// TestTilingEmptyTileSkippingAndBlends verifies that sparse large tiled paths skip empty tiles
// cleanly (avoiding stencil clears, stencil draws, and zero-preserving cover draws), handle
// bezier-only overlapping tiles accurately, and match untiled rendering across destination-
// preserving and destination-modifying blends.
func TestTilingEmptyTileSkippingAndBlends(t *testing.T) {
	const w, h = 384, 384
	const limit = 64
	bg := color.RGBA{0x18, 0x32, 0x64, 0xff}
	fg := color.RGBA{0xe0, 0x40, 0x20, 0xff}

	// Sparse path spanning (8,8)-(376,376) across 6x6=36 (non-AA) or 12x6=72 (AA) tiles:
	// - Small triangle at top-left corner (8,8)-(36,36)
	// - Small curved arc at bottom-right corner (340,340)-(376,376) whose quad control point
	//   bulges into an adjacent tile missed by the fan triangle
	var sparse vector.Path
	sparse.MoveTo(8, 8)
	sparse.LineTo(36, 8)
	sparse.LineTo(22, 36)
	sparse.Close()
	sparse.MoveTo(340, 368)
	sparse.QuadTo(324, 316, 376, 368)
	sparse.LineTo(376, 376)
	sparse.LineTo(340, 376)
	sparse.Close()

	render := func(blend ggfx.Blend, aa bool, lim int) ([]byte, int, int) {
		vector.ResetStencilCache()
		vector.ResetStencilAtlas()
		vector.SetMaxStencilImageSizeForTesting(lim)
		defer vector.SetMaxStencilImageSizeForTesting(0)

		dst := ggfx.NewImage(w, h)
		defer dst.Deallocate()
		dst.Fill(bg)
		d0, s0 := vector.DrawCallCount(), vector.RenderTargetSwitchCount()
		fillPath(dst, &sparse, fg, aa, vector.FillRuleNonZero, blend)
		pix := make([]byte, 4*w*h)
		dst.ReadPixels(pix)
		return pix, vector.DrawCallCount() - d0, vector.RenderTargetSwitchCount() - s0
	}

	// Under BlendSourceOver with limit=64 (AA tile=32x64 -> 12x6=72 tiles), almost all tiles are
	// empty and skipped completely; draw calls must be far below 72.
	_, drawsAA, _ := render(ggfx.BlendSourceOver, true, limit)
	if drawsAA >= 30 {
		t.Errorf("sparse tiled AA BlendSourceOver draw calls = %d, want < 30 (72 total tiles, most empty)", drawsAA)
	}
	_, drawsNoAA, _ := render(ggfx.BlendSourceOver, false, limit)
	if drawsNoAA >= 18 {
		t.Errorf("sparse tiled non-AA BlendSourceOver draw calls = %d, want < 18 (36 total tiles, most empty)", drawsNoAA)
	}

	blends := []struct {
		name  string
		blend ggfx.Blend
	}{
		{"BlendSourceOver", ggfx.BlendSourceOver},
		{"BlendLighter", ggfx.BlendLighter},
		{"BlendCopy", ggfx.BlendCopy},
		{"BlendClear", ggfx.BlendClear},
		{"BlendDestinationIn", ggfx.BlendDestinationIn},
		{"BlendSourceIn", ggfx.BlendSourceIn},
		{"BlendDestinationAtop", ggfx.BlendDestinationAtop},
	}

	for _, tc := range blends {
		for _, aa := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/aa=%t", tc.name, aa), func(t *testing.T) {
				ref, _, _ := render(tc.blend, aa, 0)
				tiled, _, _ := render(tc.blend, aa, limit)
				// Interior of both shapes and all empty tiles must match exactly; allow at most
				// a handful of 1-AA-sample boundary differences on the curved/diagonal edges.
				var diffCount int
				for i := 0; i < len(ref); i += 4 {
					if [4]byte(tiled[i:i+4]) == [4]byte(ref[i:i+4]) {
						continue
					}
					diffCount++
					x, y := (i/4)%w, (i/4)/w
					// Empty middle tiles must be bit-exact (zero diffs).
					if x >= 64 && x < 300 && y >= 64 && y < 300 {
						t.Fatalf("empty tile pixel (%d,%d) differs: tiled=%v ref=%v", x, y, tiled[i:i+4], ref[i:i+4])
					}
					if !aa {
						t.Fatalf("non-AA pixel (%d,%d) differs: tiled=%v ref=%v", x, y, tiled[i:i+4], ref[i:i+4])
					}
				}
				if diffCount > 8 {
					t.Errorf("too many boundary diffs (%d) between tiled and untiled", diffCount)
				}
			})
		}
	}
}

// TestTileStencilReusedAcrossVaryingSizesAndShrinks verifies that theTileStencil tracks recent
// peak dimensions with roundUpAtlasSize so tiled paths of varying sizes reuse one stencil image
// without reallocating, and shrinks once large tiled paths age out.
func TestTileStencilReusedAcrossVaryingSizesAndShrinks(t *testing.T) {
	const limit = 256
	vector.ResetStencilCache()
	vector.ResetStencilAtlas()
	vector.SetMaxStencilImageSizeForTesting(limit)
	defer vector.SetMaxStencilImageSizeForTesting(0)

	dst := ggfx.NewImage(600, 400)
	defer dst.Deallocate()

	drawTiledRect := func(rw, rh float32) {
		var p vector.Path
		p.MoveTo(0, 0)
		p.LineTo(rw, 0)
		p.LineTo(rw, rh)
		p.LineTo(0, rh)
		p.Close()
		dst.Clear()
		fillPath(dst, &p, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		if got, want := dst.At(int(rw/2), int(rh/2)), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
			t.Fatalf("tiled rect (%vx%v) center pixel = %v, want %v", rw, rh, got, want)
		}
	}

	_, allocs0 := vector.TileStencilForTesting()
	// Start with a tall tiled path (500x200 AA -> needs tile stencil 256x200 -> rounded up to 256x256).
	drawTiledRect(500, 200)
	// Subsequent tiled paths with varying smaller heights (180, 140, 160, 120) must reuse the
	// same tile stencil image with zero extra allocations.
	for _, h := range []float32{180, 140, 160, 120, 195, 110} {
		drawTiledRect(500, h)
	}
	sizeLarge, allocs1 := vector.TileStencilForTesting()
	if got := allocs1 - allocs0; got != 1 {
		t.Fatalf("allocations across 7 varying tiled path sizes = %d, want 1", got)
	}
	if sizeLarge.X != limit || sizeLarge.Y < 200 {
		t.Fatalf("tile stencil size = %v, want width=%d height>=200", sizeLarge, limit)
	}

	// After 3*AtlasRecentWindow frames of short tiled paths (500x32 -> needs 256x32, area 8x
	// smaller than 256x256 > ShrinkFactor), theTileStencil must shrink down.
	for range 3 * vector.AtlasRecentWindow {
		if err := vector.NextFrame(); err != nil {
			t.Fatal(err)
		}
		drawTiledRect(500, 32)
	}
	sizeSmall, allocs2 := vector.TileStencilForTesting()
	if got := allocs2 - allocs1; got != 1 {
		t.Errorf("allocations to shrink tile stencil = %d, want 1", got)
	}
	if sizeSmall.Y >= sizeLarge.Y/2 {
		t.Errorf("tile stencil after small tiled paths = %v, expected height < %d", sizeSmall, sizeLarge.Y/2)
	}
}
