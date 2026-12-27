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
)

const (
	// touchedGridSize is how many cells a side of an image's touchedSet grid has.
	touchedGridSize = 64

	// maxTouchedRegions is the most distinct regions a touchedSet keeps exactly. Past it, the grid
	// alone answers, conservatively.
	maxTouchedRegions = 1024

	// touchedRectTableSize is a power of two >= 2*maxTouchedRegions so the open-addressed
	// deduplication table keeps load factor <= 0.5 and always has empty slots.
	touchedRectTableSize      = 2 * maxTouchedRegions
	touchedRectTableMask      = touchedRectTableSize - 1
	touchedRectTableThreshold = 8

	// writeCellsThreshold is the number of buffered/pending writes past which appendReplacing
	// activates a 64x64 cell occupancy bitmask to skip O(N) scans for disjoint uploads.
	writeCellsThreshold = 8
)

// touchedSet is the set of regions of an image commands read or drew into. It answers whether a
// region overlaps any of them: a grid of cells over the image tells most regions apart cheaply, and
// only a region in a cell something touched is checked against the regions themselves.
type touchedSet struct {
	// cells has a bit for each cell some region overlaps, a row of the grid a word.
	cells *[touchedGridSize]uint64
	// width and height are the image dimensions passed to reset.
	width, height int
	// cellW and cellH are the size of a cell in pixels.
	cellW, cellH int

	regions []image.Rectangle

	// lastRect caches the most recently added region for O(1) duplicate short-circuiting.
	lastRect    image.Rectangle
	hasLastRect bool

	// rectTable is a lazily-allocated open-addressed hash table holding 1-based indices into
	// regions so exact duplicate rectangles do not inflate regions or trigger premature overflow.
	rectTable       *[touchedRectTableSize]uint16
	rectTableActive bool

	// allTouched reports that the entire image has been touched, short-circuiting add and
	// overlaps in O(1).
	allTouched bool
	// cellsDirty reports whether any bit was set in cells since the last reset.
	cellsDirty bool
	// overflowed reports whether distinct regions past maxTouchedRegions were not kept.
	overflowed bool
	// empty reports whether nothing was added since the last reset.
	empty bool
}

// reset empties the set, for an image of width x height pixels.
func (t *touchedSet) reset(width, height int) {
	if t.cells == nil {
		t.cells = new([touchedGridSize]uint64)
	} else if t.cellsDirty {
		clear(t.cells[:])
		t.cellsDirty = false
	}
	if t.rectTableActive {
		clear(t.rectTable[:])
		t.rectTableActive = false
	}
	t.width = width
	t.height = height
	t.cellW = max((width+touchedGridSize-1)/touchedGridSize, 1)
	t.cellH = max((height+touchedGridSize-1)/touchedGridSize, 1)
	t.regions = t.regions[:0]
	t.lastRect = image.Rectangle{}
	t.hasLastRect = false
	t.allTouched = false
	t.overflowed = false
	t.empty = true
}

// addAll marks the entire image as touched in O(1).
func (t *touchedSet) addAll() {
	t.empty = false
	t.allTouched = true
}

// cellRange returns the cells r overlaps, as the first and last column and row, or false if it
// overlaps none.
func (t *touchedSet) cellRange(r image.Rectangle) (x0, y0, x1, y1 int, ok bool) {
	r = r.Intersect(image.Rect(0, 0, t.cellW*touchedGridSize, t.cellH*touchedGridSize))
	if r.Empty() {
		return 0, 0, 0, 0, false
	}
	return r.Min.X / t.cellW, r.Min.Y / t.cellH, (r.Max.X - 1) / t.cellW, (r.Max.Y - 1) / t.cellH, true
}

// rowMask returns the bits of the columns x0 to x1.
func rowMask(x0, x1 int) uint64 {
	return (^uint64(0) >> (touchedGridSize - 1 - (x1 - x0))) << x0
}

func hashRect(r image.Rectangle) uint64 {
	h := uint64(uint32(r.Min.X)) | (uint64(uint32(r.Min.Y)) << 32)
	h ^= (uint64(uint32(r.Max.X)) | (uint64(uint32(r.Max.Y)) << 32)) * 0x9e3779b97f4a7c15
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	return h
}

func (t *touchedSet) initRectTable() {
	if t.rectTable == nil {
		t.rectTable = new([touchedRectTableSize]uint16)
	}
	t.rectTableActive = true
	for i, tr := range t.regions {
		t.insertRectTable(tr, uint16(i+1))
	}
}

func (t *touchedSet) insertRectTable(r image.Rectangle, entry uint16) {
	pos := uint32(hashRect(r)) & touchedRectTableMask
	for t.rectTable[pos] != 0 {
		pos = (pos + 1) & touchedRectTableMask
	}
	t.rectTable[pos] = entry
}

// add adds r to the set.
func (t *touchedSet) add(r image.Rectangle) {
	if t.allTouched {
		return
	}
	if t.hasLastRect && r == t.lastRect {
		return
	}
	if r.Empty() {
		return
	}
	if t.width > 0 && t.height > 0 && r.Min.X <= 0 && r.Min.Y <= 0 && r.Max.X >= t.width && r.Max.Y >= t.height {
		t.empty = false
		t.allTouched = true
		return
	}
	x0, y0, x1, y1, ok := t.cellRange(r)
	if !ok {
		return
	}
	t.empty = false
	t.cellsDirty = true
	m := rowMask(x0, x1)
	alreadyHit := false
	for y := y0; y <= y1; y++ {
		if t.cells[y]&m != 0 {
			alreadyHit = true
		}
		t.cells[y] |= m
	}
	if t.overflowed {
		t.lastRect = r
		t.hasLastRect = true
		return
	}
	if alreadyHit {
		if !t.rectTableActive {
			if len(t.regions) <= touchedRectTableThreshold {
				for _, tr := range t.regions {
					if tr == r {
						t.lastRect = r
						t.hasLastRect = true
						return
					}
				}
			} else {
				t.initRectTable()
			}
		}
		if t.rectTableActive {
			pos := uint32(hashRect(r)) & touchedRectTableMask
			for {
				slot := t.rectTable[pos]
				if slot == 0 {
					break
				}
				if t.regions[slot-1] == r {
					t.lastRect = r
					t.hasLastRect = true
					return
				}
				pos = (pos + 1) & touchedRectTableMask
			}
			if len(t.regions) < maxTouchedRegions {
				t.regions = append(t.regions, r)
				t.rectTable[pos] = uint16(len(t.regions))
			} else {
				t.overflowed = true
			}
			t.lastRect = r
			t.hasLastRect = true
			return
		}
	}
	if len(t.regions) < maxTouchedRegions {
		t.regions = append(t.regions, r)
		if t.rectTableActive {
			t.insertRectTable(r, uint16(len(t.regions)))
		}
	} else {
		t.overflowed = true
	}
	t.lastRect = r
	t.hasLastRect = true
}

// overlaps reports whether r overlaps a region of the set. Past maxTouchedRegions distinct
// regions, it may report an overlap that is not.
func (t *touchedSet) overlaps(r image.Rectangle) bool {
	if t.empty || r.Empty() {
		return false
	}
	if t.allTouched {
		if t.width <= 0 || t.height <= 0 {
			return true
		}
		return r.Min.X < t.width && r.Min.Y < t.height && r.Max.X > 0 && r.Max.Y > 0
	}
	x0, y0, x1, y1, ok := t.cellRange(r)
	if !ok {
		return false
	}
	m := rowMask(x0, x1)
	hit := false
	for y := y0; y <= y1; y++ {
		if t.cells[y]&m != 0 {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}
	if t.overflowed {
		return true
	}
	for _, tr := range t.regions {
		if r.Overlaps(tr) {
			return true
		}
	}
	return false
}

// writeCells is a lazily-allocated 64x64 cell occupancy bitmask tracking grid cells touched by
// buffered or pending WritePixels uploads so disjoint uploads skip linear replacement scans in O(1).
type writeCells struct {
	cells        *[touchedGridSize]uint64
	cellW, cellH int
	active       bool
	outOfBounds  bool
}

func (c *writeCells) reset() {
	c.active = false
	c.outOfBounds = false
}

func (c *writeCells) drop() {
	c.cells = nil
	c.active = false
	c.outOfBounds = false
}

func (c *writeCells) activate(width, height int, args []writePixelsCommandArgs) {
	if c.cells == nil {
		c.cells = new([touchedGridSize]uint64)
	} else {
		clear(c.cells[:])
	}
	c.cellW = max((width+touchedGridSize-1)/touchedGridSize, 1)
	c.cellH = max((height+touchedGridSize-1)/touchedGridSize, 1)
	c.active = true
	c.outOfBounds = false
	for _, a := range args {
		c.mark(a.region)
	}
}

func (c *writeCells) cellRange(r image.Rectangle) (x0, y0, x1, y1 int, ok bool) {
	if r.Empty() {
		return 0, 0, 0, 0, false
	}
	if r.Min.X < 0 || r.Min.Y < 0 || r.Max.X > c.cellW*touchedGridSize || r.Max.Y > c.cellH*touchedGridSize {
		return 0, 0, 0, 0, false
	}
	return r.Min.X / c.cellW, r.Min.Y / c.cellH, (r.Max.X - 1) / c.cellW, (r.Max.Y - 1) / c.cellH, true
}

func (c *writeCells) mark(r image.Rectangle) {
	if r.Empty() {
		return
	}
	x0, y0, x1, y1, ok := c.cellRange(r)
	if !ok {
		c.outOfBounds = true
		return
	}
	m := rowMask(x0, x1)
	for y := y0; y <= y1; y++ {
		c.cells[y] |= m
	}
}

func (c *writeCells) overlapsAndMark(r image.Rectangle) bool {
	if r.Empty() {
		return false
	}
	x0, y0, x1, y1, ok := c.cellRange(r)
	if !ok {
		c.outOfBounds = true
		return true
	}
	m := rowMask(x0, x1)
	hit := c.outOfBounds
	for y := y0; y <= y1; y++ {
		if c.cells[y]&m != 0 {
			hit = true
		}
		c.cells[y] |= m
	}
	return hit
}
