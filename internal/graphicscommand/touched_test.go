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

package graphicscommand

import (
	"image"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
)

func TestTouchedSet(t *testing.T) {
	var s touchedSet
	// Cells of 256x16 pixels, as on a 16384x1024 page.
	s.reset(16384, 1024)
	if s.overlaps(image.Rect(0, 0, 16384, 1024)) {
		t.Errorf("an empty set overlaps")
	}

	s.add(image.Rect(10, 2, 20, 12))
	for _, tc := range []struct {
		r    image.Rectangle
		want bool
	}{
		{image.Rect(15, 5, 16, 6), true},
		// In the same cell, but apart: told apart by the regions.
		{image.Rect(22, 2, 30, 12), false},
		{image.Rect(20, 2, 30, 12), false},
		{image.Rect(19, 2, 30, 12), true},
		// In another cell.
		{image.Rect(300, 2, 310, 12), false},
		{image.Rect(0, 100, 16384, 200), false},
	} {
		if got := s.overlaps(tc.r); got != tc.want {
			t.Errorf("overlaps(%v): got %v, want %v", tc.r, got, tc.want)
		}
	}

	// Past maxTouchedRegions distinct regions, the cells answer alone: a region in a touched cell
	// overlaps. Add maxTouchedRegions-1 distinct 1x1 rects inside cell (0, 0) disjoint from
	// [22, 30) x [2, 12).
	distinctInCell0 := func(k int) image.Rectangle {
		x := 32 + (k % 200)
		y := 2 + (k / 200)
		return image.Rect(x, y, x+1, y+1)
	}
	for k := range maxTouchedRegions - 1 {
		s.add(distinctInCell0(k))
	}
	if s.overflowed {
		t.Fatalf("overflowed at %d distinct regions", maxTouchedRegions)
	}
	if s.overlaps(image.Rect(22, 2, 30, 12)) {
		t.Errorf("before overflow: disjoint rect in cell (0,0) unexpectedly overlapped")
	}
	s.add(distinctInCell0(maxTouchedRegions - 1))
	if !s.overflowed {
		t.Fatalf("not overflowed past %d distinct regions", maxTouchedRegions)
	}
	if !s.overlaps(image.Rect(22, 2, 30, 12)) {
		t.Errorf("overflowed: a region in a touched cell does not overlap")
	}
	if s.overlaps(image.Rect(300, 2, 310, 12)) {
		t.Errorf("overflowed: a region in an untouched cell overlaps")
	}

	// A reset set is empty again, and reuses its cells and rectTable.
	cells := s.cells
	rectTable := s.rectTable
	s.reset(64, 64)
	if s.cells != cells || s.rectTable != rectTable || s.overlaps(image.Rect(0, 0, 64, 64)) {
		t.Errorf("after reset: the set is not empty, or its backing tables were not reused")
	}
	if s.allTouched || s.overflowed || s.rectTableActive || s.hasLastRect {
		t.Errorf("after reset: stale flags set: allTouched=%v overflowed=%v rectTableActive=%v hasLastRect=%v",
			s.allTouched, s.overflowed, s.rectTableActive, s.hasLastRect)
	}
	s.add(image.Rect(63, 63, 65, 65))
	if !s.overlaps(image.Rect(63, 63, 64, 64)) {
		t.Errorf("a region at the image's corner does not overlap itself")
	}
}

func TestTouchedSetDeduplication(t *testing.T) {
	var s touchedSet
	s.reset(4096, 4096)

	// Consecutive identical touches short-circuit via lastRect and do not inflate regions.
	r0 := image.Rect(10, 10, 20, 20)
	for range 2000 {
		s.add(r0)
	}
	if len(s.regions) != 1 || s.overflowed {
		t.Fatalf("repeated identical rect: len(regions)=%d overflowed=%v, want 1/false", len(s.regions), s.overflowed)
	}

	// Cycling over 64 distinct glyph rects 50 times (3200 touches > maxTouchedRegions) misses
	// lastRect on every call, activates rectTable, deduplicates to 64, and preserves exact overlaps.
	s.reset(4096, 4096)
	glyphs := make([]image.Rectangle, 64)
	for i := range glyphs {
		x := 2 + (i%8)*6
		y := 2 + (i/8)*6
		glyphs[i] = image.Rect(x, y, x+4, y+4)
	}
	for range 50 {
		for _, g := range glyphs {
			s.add(g)
		}
	}
	if len(s.regions) != len(glyphs) || s.overflowed || !s.rectTableActive {
		t.Fatalf("cycled glyphs: len(regions)=%d overflowed=%v rectTableActive=%v; want %d/false/true",
			len(s.regions), s.overflowed, s.rectTableActive, len(glyphs))
	}
	// A gap between glyphs in cell (0, 0) must still report false (no premature overflow!).
	if s.overlaps(image.Rect(50, 50, 54, 54)) {
		t.Errorf("disjoint rect in cell (0,0) reported overlap despite deduplication")
	}
	if !s.overlaps(image.Rect(2, 2, 4, 4)) {
		t.Errorf("touched glyph rect did not report overlap")
	}

	// Fill exactly maxTouchedRegions distinct rects in disjoint cells so rectTable stays inactive,
	// then re-add an existing rect: must lazily backfill rectTable, deduplicate, and NOT overflow.
	s.reset(4096, 4096)
	rects := make([]image.Rectangle, maxTouchedRegions)
	for i := range maxTouchedRegions {
		cx := i % 64
		cy := i / 64
		rects[i] = image.Rect(cx*64+1, cy*64+1, cx*64+5, cy*64+5)
		s.add(rects[i])
	}
	if s.rectTableActive || s.overflowed || len(s.regions) != maxTouchedRegions {
		t.Fatalf("at %d disjoint-cell rects: rectTableActive=%v overflowed=%v len=%d",
			maxTouchedRegions, s.rectTableActive, s.overflowed, len(s.regions))
	}
	// Duplicate of rect 0 must backfill rectTable and NOT overflow.
	s.add(rects[0])
	if !s.rectTableActive || s.overflowed || len(s.regions) != maxTouchedRegions {
		t.Fatalf("duplicate at capacity: rectTableActive=%v overflowed=%v len=%d; want true/false/%d",
			s.rectTableActive, s.overflowed, len(s.regions), maxTouchedRegions)
	}
	// A genuinely new 1025th distinct rect must trigger overflow.
	s.add(image.Rect(10, 10, 14, 14))
	if !s.overflowed {
		t.Fatalf("expected overflow on %dth distinct rect", maxTouchedRegions+1)
	}
}

func TestTouchedSetAllTouched(t *testing.T) {
	var s touchedSet
	s.reset(256, 128)

	// addAll marks full image touched in O(1) without touching cells or regions.
	s.addAll()
	if !s.allTouched || s.cellsDirty || len(s.regions) != 0 {
		t.Fatalf("after addAll: allTouched=%v cellsDirty=%v len(regions)=%d; want true/false/0",
			s.allTouched, s.cellsDirty, len(s.regions))
	}
	if !s.overlaps(image.Rect(10, 10, 20, 20)) {
		t.Error("allTouched did not overlap in-bounds rect")
	}
	if s.overlaps(image.Rectangle{}) {
		t.Error("allTouched overlapped empty rect")
	}
	if s.overlaps(image.Rect(300, 0, 310, 10)) {
		t.Error("allTouched overlapped out-of-bounds rect")
	}
	// Further adds are O(1) no-ops.
	s.add(image.Rect(1, 1, 5, 5))
	if len(s.regions) != 0 || s.cellsDirty {
		t.Errorf("add after addAll mutated regions (%d) or cellsDirty (%v)", len(s.regions), s.cellsDirty)
	}

	// Partial touch followed by full-image add must still clear cells on reset.
	s.reset(256, 128)
	s.add(image.Rect(0, 0, 4, 4))
	if !s.cellsDirty {
		t.Fatal("partial add did not set cellsDirty")
	}
	s.add(image.Rect(-1, -1, 257, 129))
	if !s.allTouched {
		t.Fatal("full-image add did not set allTouched")
	}
	s.reset(256, 128)
	if s.allTouched || s.cellsDirty || s.overlaps(image.Rect(0, 0, 4, 4)) {
		t.Errorf("reset after partial+full touch left stale state: allTouched=%v cellsDirty=%v overlaps=%v",
			s.allTouched, s.cellsDirty, s.overlaps(image.Rect(0, 0, 4, 4)))
	}
}

func TestAppendReplacing(t *testing.T) {
	arg := func(r image.Rectangle) writePixelsCommandArgs {
		return writePixelsCommandArgs{pixels: nil, region: r}
	}

	t.Run("basic bounds and disjoint skip", func(t *testing.T) {
		var args []writePixelsCommandArgs
		var bounds image.Rectangle
		var cells writeCells
		args = appendReplacing(args, &bounds, &cells, 64, 64, arg(image.Rect(0, 0, 2, 2)))
		args = appendReplacing(args, &bounds, &cells, 64, 64, arg(image.Rect(10, 0, 12, 2)))
		if got, want := bounds, image.Rect(0, 0, 12, 2); got != want {
			t.Errorf("bounds: got %v, want %v", got, want)
		}
		args = appendReplacing(args, &bounds, &cells, 64, 64, arg(image.Rect(0, 10, 2, 12)))
		if len(args) != 3 {
			t.Fatalf("len(args): got %d, want 3", len(args))
		}
		if cells.active {
			t.Errorf("cells activated prematurely at len=%d <= %d", len(args), writeCellsThreshold)
		}
	})

	t.Run("row-by-row atlas packing activates bitmask and replaces covered writes", func(t *testing.T) {
		const w, h = 4096, 4096
		var args []writePixelsCommandArgs
		var bounds image.Rectangle
		var cells writeCells
		savedPending := theCommandQueueManager.pendingUploadBytes
		t.Cleanup(func() { theCommandQueueManager.pendingUploadBytes = savedPending })

		makeArg := func(r image.Rectangle) writePixelsCommandArgs {
			n := 4 * r.Dx() * r.Dy()
			theCommandQueueManager.pendingUploadBytes += n
			return writePixelsCommandArgs{
				pixels: graphics.NewManagedBytes(n, func([]byte) {}),
				region: r,
			}
		}

		// Pack 16 rows x 32 cols = 512 disjoint 64x64 tiles (1 tile per grid cell).
		for row := range 16 {
			for col := range 32 {
				r := image.Rect(col*64, row*64, (col+1)*64, (row+1)*64)
				args = appendReplacing(args, &bounds, &cells, w, h, makeArg(r))
			}
		}
		if !cells.active {
			t.Fatal("cells bitmask did not activate past writeCellsThreshold")
		}
		if len(args) != 512 {
			t.Fatalf("len(args) = %d, want 512", len(args))
		}

		// Overwrite 4 tiles in a 128x128 block: those 4 must be removed and released.
		beforeBytes := theCommandQueueManager.pendingUploadBytes
		cover := image.Rect(0, 0, 128, 128)
		args = appendReplacing(args, &bounds, &cells, w, h, makeArg(cover))
		if len(args) != 512-4+1 {
			t.Fatalf("after 2x2 cover: len(args) = %d, want %d", len(args), 512-4+1)
		}
		// 4 * 64*64*4 replaced by 1 * 128*128*4 => net byte delta is 0.
		if got := theCommandQueueManager.pendingUploadBytes; got != beforeBytes {
			t.Errorf("pendingUploadBytes = %d, want %d", got, beforeBytes)
		}

		// Disjoint write OUTSIDE bounds while cells is active must still mark its bits so a
		// later cover of it succeeds.
		far := image.Rect(3000, 3000, 3064, 3064)
		args = appendReplacing(args, &bounds, &cells, w, h, makeArg(far))
		args = appendReplacing(args, &bounds, &cells, w, h, makeArg(far))
		if len(args) != 512-4+1+1 {
			t.Fatalf("covering write appended outside bounds failed: len(args) = %d, want %d", len(args), 510)
		}

		// Full-page overwrite replaces everything and resets cells.active.
		args = appendReplacing(args, &bounds, &cells, w, h, makeArg(image.Rect(0, 0, w, h)))
		if len(args) != 1 || cells.active {
			t.Fatalf("after full cover: len(args)=%d cells.active=%v, want 1/false", len(args), cells.active)
		}
		args[0].pixels.Release()
	})

	t.Run("same-cell disjoint tiles and edge image sizes", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			w, h int
		}{
			{"1x1", 1, 1},
			{"63x63", 63, 63},
			{"64x64", 64, 64},
			{"16384x1024", 16384, 1024},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var args []writePixelsCommandArgs
				var bounds image.Rectangle
				var cells writeCells
				// 12 tiny disjoint 1x1 writes all within [0..11] x [0..1] (same cell on large images,
				// out-of-bounds fallback on 1x1).
				for x := range 12 {
					args = appendReplacing(args, &bounds, &cells, tc.w, tc.h, arg(image.Rect(x, 0, x+1, 1)))
				}
				if len(args) != 12 {
					t.Fatalf("len(args) = %d, want 12", len(args))
				}
				// Cover [0..6) x [0..1): must remove the first 6 regardless of cell sizing or OOB fallback.
				args = appendReplacing(args, &bounds, &cells, tc.w, tc.h, arg(image.Rect(0, 0, 6, 1)))
				if len(args) != 7 {
					t.Fatalf("after partial cover: len(args) = %d, want 7", len(args))
				}
			})
		}
	})

	t.Run("pooled writePixelsCommand resets and drops cells cleanly", func(t *testing.T) {
		var pool writePixelsCommandPool
		c := pool.get()
		for row := range 4 {
			for col := range 4 {
				r := image.Rect(col*64, row*64, (col+1)*64, (row+1)*64)
				c.args = appendReplacing(c.args, &c.bounds, &c.cells, 4096, 4096, arg(r))
			}
		}
		if !c.cells.active || c.cells.cells == nil {
			t.Fatal("expected cells active before pool put")
		}
		savedPtr := c.cells.cells
		pool.put(c)

		c2 := pool.get()
		if c2 != c {
			t.Fatal("expected pooled command reuse")
		}
		if c2.cells.active || c2.cells.outOfBounds || c2.cells.cells != savedPtr {
			t.Errorf("after pool reuse: active=%v oob=%v ptrReused=%v, want false/false/true",
				c2.cells.active, c2.cells.outOfBounds, c2.cells.cells == savedPtr)
		}

		// Oversized args (> maxKeptWrites) drops both args and cells backing array.
		c2.args = make([]writePixelsCommandArgs, maxKeptWrites+1)
		pool.put(c2)
		c3 := pool.get()
		if c3.cells.cells != nil || c3.args != nil {
			t.Errorf("oversized command did not drop cells/args on pool put")
		}
	})
}

func BenchmarkAppendReplacingAtlasPacking(b *testing.B) {
	const w, h = 4096, 4096
	rects := make([]image.Rectangle, 512)
	for row := range 16 {
		for col := range 32 {
			rects[row*32+col] = image.Rect(col*64, row*64, col*64+32, row*64+32)
		}
	}
	var args []writePixelsCommandArgs
	var bounds image.Rectangle
	var cells writeCells
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		args = args[:0]
		bounds = image.Rectangle{}
		cells.reset()
		for _, r := range rects {
			args = appendReplacing(args, &bounds, &cells, w, h, writePixelsCommandArgs{region: r})
		}
	}
}

func BenchmarkTouchedSetRepeatedGlyphs(b *testing.B) {
	glyphs := make([]image.Rectangle, 64)
	for i := range glyphs {
		x := 2 + (i%8)*6
		y := 2 + (i/8)*6
		glyphs[i] = image.Rect(x, y, x+4, y+4)
	}
	var s touchedSet
	s.reset(4096, 4096)
	// Warm up backing slices/tables once before timing steady state.
	for range 2 {
		for _, g := range glyphs {
			s.add(g)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		s.reset(4096, 4096)
		for range 32 {
			for _, g := range glyphs {
				s.add(g)
			}
		}
	}
}

func BenchmarkTouchedSetAllTouched(b *testing.B) {
	var s touchedSet
	s.reset(4096, 4096)
	s.addAll()
	r := image.Rect(100, 100, 132, 132)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		s.add(r)
		_ = s.overlaps(r)
	}
}
