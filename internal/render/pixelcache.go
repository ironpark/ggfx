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
	"maps"
	"sync"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

// maxPixelsCacheSize is the maximum size in bytes for caching the whole pixels of an image as a single tile.
// A pixel cache for an image whose whole pixel data exceeds this size is divided into multiple tiles,
// so that reading a small region does not require a whole-image allocation and a whole-image GPU read.
// 1 MiB (512x512 RGBA8) keeps whole-image caching fast for small images while limiting single-pixel
// reads on large images (such as 2048x2048) to a single 256x256 (256 KiB) tile.
const maxPixelsCacheSize = 4 * 512 * 512

// dividedTileSize is the width and height in pixels of a tile in a pixel cache divided into multiple tiles.
const dividedTileSize = 256

// maxUnusedPixelCacheTicks is how many ticks a clean tile may go unaccessed before dropUnused drops it.
const maxUnusedPixelCacheTicks = recent.Window

const (
	minPooledDotQuads = 256
	maxPooledDotQuads = 16384 // retains 10,000-dot auto-flush batches while capping pool memory
)

type dotQuadScratch struct {
	quads []graphics.QuadInstance
	use   recent.Peak
}

var dotQuadScratches = sync.Pool{New: func() any { return new(dotQuadScratch) }}

func getDotQuadScratch(n int) *dotQuadScratch {
	s := dotQuadScratches.Get().(*dotQuadScratch)
	if cap(s.quads) < n {
		s.quads = make([]graphics.QuadInstance, n)
	} else {
		s.quads = s.quads[:n]
	}
	return s
}

func putDotQuadScratch(s *dotQuadScratch) {
	s.quads = trimQuadScratch(s.quads, &s.use, minPooledDotQuads, maxPooledDotQuads)
	dotQuadScratches.Put(s)
}

// tile is a unit of cached pixels.
type tile struct {
	// pixels is cached pixels for ReadPixels.
	pixels []byte

	// needsWriteBack represents whether pixels include writes that are not applied to the GPU yet.
	// The pixels of a tile needing a write-back are the primary data of the pixels for ReadPixels.
	// Otherwise, the pixels are a copy of the GPU pixels.
	needsWriteBack bool

	// used is the frame tick the tile was last accessed.
	used int64
}

// pixelCache manages the CPU-side pixel data of an image.
type pixelCache struct {
	// owner is the render.Image owning this cache, used to register clean tiles for idle sweeping.
	owner *Image

	// width and height are the size of the image in pixels.
	width  int
	height int

	// bpp is the size of a pixel in bytes: 4 for RGBA8, 1 for A8.
	bpp int

	// dots is a buffer for drawing a lot of dots.
	// An entry in this map is the primary data of pixels for ReadPixels.
	// An entry never exists at a position whose tile is cached in tiles.
	// An entry's first bpp bytes are the pixel.
	dots map[image.Point][4]byte

	// tiles is cached pixels keyed by the tile index.
	tiles map[image.Point]*tile
}

// init initializes the cache for an image of the given size.
func (c *pixelCache) init(owner *Image, width, height, bpp int) {
	c.owner = owner
	c.width = width
	c.height = height
	c.bpp = bpp
}

// tileSize returns the width and height in pixels of a tile.
// For a small image, a single tile covers the whole image.
func (c *pixelCache) tileSize() (int, int) {
	if c.bpp*c.width*c.height > maxPixelsCacheSize {
		return dividedTileSize, dividedTileSize
	}
	return c.width, c.height
}

// tileIndex returns the index of the tile containing pos.
func (c *pixelCache) tileIndex(pos image.Point) image.Point {
	w, h := c.tileSize()
	return image.Point{X: pos.X / w, Y: pos.Y / h}
}

// tileRegion returns the region of the tile at idx, clipped by the image bounds.
func (c *pixelCache) tileRegion(idx image.Point) image.Rectangle {
	w, h := c.tileSize()
	r := image.Rect(idx.X*w, idx.Y*h, (idx.X+1)*w, (idx.Y+1)*h)
	return r.Intersect(image.Rect(0, 0, c.width, c.height))
}

// ensureTile returns the cached tile at idx, loading it from the GPU and merging any pending dots
// within it if it is not yet cached.
func (c *pixelCache) ensureTile(img *atlas.Image, graphicsDriver graphicsdriver.Graphics, idx image.Point) (*tile, error) {
	if t, ok := c.tiles[idx]; ok {
		t.used = recent.Now()
		return t, nil
	}
	r := c.tileRegion(idx)
	pix := make([]byte, c.bpp*r.Dx()*r.Dy())
	if _, err := img.ReadPixels(graphicsDriver, pix, r); err != nil {
		return nil, err
	}
	t := &tile{
		pixels: pix,
		used:   recent.Now(),
	}
	// Merge the dots in this tile into the tile and delete them.
	for pos, clr := range c.dots {
		if !pos.In(r) {
			continue
		}
		i := c.bpp * ((pos.Y-r.Min.Y)*r.Dx() + (pos.X - r.Min.X))
		copy(t.pixels[i:i+c.bpp], clr[:c.bpp])
		t.needsWriteBack = true
		delete(c.dots, pos)
	}
	if c.tiles == nil {
		c.tiles = map[image.Point]*tile{}
	}
	c.tiles[idx] = t
	if !t.needsWriteBack && c.owner != nil {
		c.owner.registerPixelCache()
	}
	return t, nil
}

// readPixel returns the raw bytes of the pixel at (x, y) without heap-allocating a slice.
func (c *pixelCache) readPixel(img *atlas.Image, graphicsDriver graphicsdriver.Graphics, x, y int) ([4]byte, error) {
	pos := image.Point{X: x, Y: y}
	if clr, ok := c.dots[pos]; ok {
		return clr, nil
	}

	idx := c.tileIndex(pos)
	t, err := c.ensureTile(img, graphicsDriver, idx)
	if err != nil {
		return [4]byte{}, err
	}
	r := c.tileRegion(idx)
	off := c.bpp * ((y-r.Min.Y)*r.Dx() + (x - r.Min.X))
	var clr [4]byte
	if c.bpp == 1 {
		clr[0] = t.pixels[off]
	} else {
		clr[0] = t.pixels[off]
		clr[1] = t.pixels[off+1]
		clr[2] = t.pixels[off+2]
		clr[3] = t.pixels[off+3]
	}
	return clr, nil
}

// readPixels reads the pixels in region into pixels, loading all uncached tiles intersecting
// region in a single batched GPU ReadPixelsMulti round-trip.
func (c *pixelCache) readPixels(img *atlas.Image, graphicsDriver graphicsdriver.Graphics, pixels []byte, region image.Rectangle) error {
	if region.Empty() {
		return nil
	}
	if region.Dx() == 1 && region.Dy() == 1 {
		if clr, ok := c.dots[region.Min]; ok {
			copy(pixels, clr[:c.bpp])
			return nil
		}
	}

	// Do not call writeBackPixelsIfNeeded here. This would slow (image/draw).Draw.
	// See TestImageDrawOver.

	minTile := c.tileIndex(region.Min)
	maxTile := c.tileIndex(region.Max.Sub(image.Point{X: 1, Y: 1}))

	var (
		stackIdxs    [16]image.Point
		stackRegions [16]image.Rectangle
		stackDsts    [16][]byte
	)
	missingIdxs := stackIdxs[:0]
	missingRegions := stackRegions[:0]
	missingDsts := stackDsts[:0]

	for ty := minTile.Y; ty <= maxTile.Y; ty++ {
		for tx := minTile.X; tx <= maxTile.X; tx++ {
			idx := image.Point{X: tx, Y: ty}
			if _, ok := c.tiles[idx]; ok {
				continue
			}
			r := c.tileRegion(idx)
			missingIdxs = append(missingIdxs, idx)
			missingRegions = append(missingRegions, r)
			missingDsts = append(missingDsts, make([]byte, c.bpp*r.Dx()*r.Dy()))
		}
	}

	now := recent.Now()
	if len(missingIdxs) > 0 {
		if _, err := img.ReadPixelsMulti(graphicsDriver, missingRegions, missingDsts); err != nil {
			return err
		}
		if c.tiles == nil {
			c.tiles = make(map[image.Point]*tile, len(missingIdxs))
		}
		for k, idx := range missingIdxs {
			c.tiles[idx] = &tile{
				pixels: missingDsts[k],
				used:   now,
			}
		}
		// Merge all pending dots falling into any newly loaded tile in a single pass.
		// Previously cached tiles never have entries in c.dots.
		if len(c.dots) > 0 {
			for pos, clr := range c.dots {
				idx := c.tileIndex(pos)
				t, ok := c.tiles[idx]
				if !ok {
					continue
				}
				r := c.tileRegion(idx)
				off := c.bpp * ((pos.Y-r.Min.Y)*r.Dx() + (pos.X - r.Min.X))
				copy(t.pixels[off:off+c.bpp], clr[:c.bpp])
				t.needsWriteBack = true
				delete(c.dots, pos)
			}
		}
		if c.owner != nil {
			for _, idx := range missingIdxs {
				if !c.tiles[idx].needsWriteBack {
					c.owner.registerPixelCache()
					break
				}
			}
		}
	}

	for ty := minTile.Y; ty <= maxTile.Y; ty++ {
		for tx := minTile.X; tx <= maxTile.X; tx++ {
			idx := image.Point{X: tx, Y: ty}
			t := c.tiles[idx]
			t.used = now
			r := c.tileRegion(idx)
			ir := r.Intersect(region)
			lineWidth := c.bpp * ir.Dx()
			for y := ir.Min.Y; y < ir.Max.Y; y++ {
				srcX := c.bpp * ((y-r.Min.Y)*r.Dx() + (ir.Min.X - r.Min.X))
				dstX := c.bpp * ((y-region.Min.Y)*region.Dx() + (ir.Min.X - region.Min.X))
				copy(pixels[dstX:dstX+lineWidth], t.pixels[srcX:srcX+lineWidth])
			}
		}
	}

	return nil
}

// writePixel writes a single pixel to the cache without heap-allocating a slice.
func (c *pixelCache) writePixel(img *atlas.Image, x, y int, clr [4]byte) {
	pos := image.Point{X: x, Y: y}
	idx := c.tileIndex(pos)
	// If the tile at the position is cached, update this instead of adding an entry to dots.
	if t, ok := c.tiles[idx]; ok {
		r := c.tileRegion(idx)
		i := c.bpp * ((y-r.Min.Y)*r.Dx() + (x - r.Min.X))
		if c.bpp == 1 {
			t.pixels[i] = clr[0]
		} else {
			t.pixels[i] = clr[0]
			t.pixels[i+1] = clr[1]
			t.pixels[i+2] = clr[2]
			t.pixels[i+3] = clr[3]
		}
		t.needsWriteBack = true
		t.used = recent.Now()
		delete(c.dots, pos)
		return
	}

	if c.dots == nil {
		c.dots = map[image.Point][4]byte{}
	}
	c.dots[pos] = clr

	if len(c.dots) >= 10000 {
		c.writeBackPixelsIfNeeded(img)
	}
}

// writePixels updates the cache for a write to region, and writes the pixels to the GPU if necessary.
func (c *pixelCache) writePixels(img *atlas.Image, pix []byte, region image.Rectangle) {
	if region.Empty() {
		return
	}

	// Writing one pixel is a special case.
	// Do not write pixels in GPU, as (image/draw).Image's functions might call WritePixels with pixels one by one.
	if region.Dx() == 1 && region.Dy() == 1 {
		var clr [4]byte
		copy(clr[:], pix)
		c.writePixel(img, region.Min.X, region.Min.Y, clr)
		return
	}

	// If a tile is cached, this indicates ReadPixels was called and might be called again later.
	// Keep and update the cached pixels in this case.
	if len(c.tiles) > 0 {
		now := recent.Now()
		var becameClean bool
		updateTile := func(idx image.Point, t *tile) {
			r := c.tileRegion(idx)
			ir := r.Intersect(region)
			if ir.Empty() {
				return
			}
			lineWidth := c.bpp * ir.Dx()
			for y := ir.Min.Y; y < ir.Max.Y; y++ {
				dstX := c.bpp * ((y-r.Min.Y)*r.Dx() + (ir.Min.X - r.Min.X))
				srcX := c.bpp * ((y-region.Min.Y)*region.Dx() + (ir.Min.X - region.Min.X))
				copy(t.pixels[dstX:dstX+lineWidth], pix[srcX:srcX+lineWidth])
			}
			t.used = now
			// If region completely covers this tile, all pixels in the tile are being uploaded to
			// the GPU below so no further write-back is needed. Otherwise, pixels outside region
			// remain unsynced (see TestUnsyncedPixels).
			if r.In(region) && t.needsWriteBack {
				t.needsWriteBack = false
				becameClean = true
			}
		}

		minTile := c.tileIndex(region.Min)
		maxTile := c.tileIndex(region.Max.Sub(image.Point{X: 1, Y: 1}))
		regionTiles := (maxTile.X - minTile.X + 1) * (maxTile.Y - minTile.Y + 1)
		if regionTiles < len(c.tiles) {
			for ty := minTile.Y; ty <= maxTile.Y; ty++ {
				for tx := minTile.X; tx <= maxTile.X; tx++ {
					idx := image.Point{X: tx, Y: ty}
					if t, ok := c.tiles[idx]; ok {
						updateTile(idx, t)
					}
				}
			}
		} else {
			for idx, t := range c.tiles {
				updateTile(idx, t)
			}
		}
		if becameClean && c.owner != nil {
			c.owner.registerPixelCache()
		}
	}

	// Even if no tile is cached, do not create a new tile.
	// It is in theory possible to copy the argument pixels, but this tends to consume a lot of memory.
	// Avoid this unless ReadPixels is called.

	// Remove entries in the dots buffer that are overwritten by this writePixels call.
	if len(c.dots) > 0 {
		maps.DeleteFunc(c.dots, func(pos image.Point, _ [4]byte) bool {
			return pos.In(region)
		})
	}

	img.WritePixels(uploadDriver(), pix, region)
}

// writeBackPixelsIfNeeded applies the pending pixel writes to the GPU and reports whether any
// dirty cached tile was written back via img.WritePixels.
// After writeBackPixelsIfNeeded, dots is cleared, but cached tiles might remain.
func (c *pixelCache) writeBackPixelsIfNeeded(img *atlas.Image) bool {
	return c.writeBackPixels(img, true)
}

// writeBackPixelsBeforeReset applies pending pixel writes immediately before a reset() that will
// discard all cached tiles, avoiding a redundant registry insertion that reset() would undo.
func (c *pixelCache) writeBackPixelsBeforeReset(img *atlas.Image) {
	c.writeBackPixels(img, false)
}

func (c *pixelCache) writeBackPixels(img *atlas.Image, registerClean bool) bool {
	var wroteTile bool
	if len(c.tiles) > 0 {
		now := recent.Now()
		for idx, t := range c.tiles {
			if !t.needsWriteBack {
				continue
			}
			img.WritePixels(uploadDriver(), t.pixels, c.tileRegion(idx))
			t.needsWriteBack = false
			t.used = now
			wroteTile = true
		}
		if registerClean && wroteTile && c.owner != nil {
			c.owner.registerPixelCache()
		}
	}

	if len(c.dots) == 0 {
		return wroteTile
	}

	l := len(c.dots)
	scratch := getDotQuadScratch(l)
	defer putDotQuadScratch(scratch)
	quads := scratch.quads

	var idx int
	for p, clr := range c.dots {
		dx := float32(p.X)
		dy := float32(p.Y)
		crf := float32(clr[0]) / 0xff
		cgf := float32(clr[1]) / 0xff
		cbf := float32(clr[2]) / 0xff
		caf := float32(clr[3]) / 0xff
		if c.bpp == 1 {
			// An alpha dot a is drawn as (a, a, a, a), which an A8 image stores as a.
			cgf, cbf, caf = crf, crf, crf
		}
		quads[idx] = graphics.QuadInstance{
			DstX0:  dx,
			DstY0:  dy,
			DstX1:  dx + 1,
			DstY1:  dy + 1,
			SrcX0:  1,
			SrcY0:  1,
			SrcX1:  2,
			SrcY1:  2,
			ColorR: crf,
			ColorG: cgf,
			ColorB: cbf,
			ColorA: caf,
		}
		idx++
	}

	// The white image is never modified after the initialization, so it has no writes pending.
	white := whiteImage.Load()
	dr := image.Rect(0, 0, c.width, c.height)
	sr := image.Rect(0, 0, white.width, white.height)
	img.DrawSameSourceQuadInstances(white.img, quads, graphicsdriver.BlendCopy, dr, sr, atlas.NearestFilterShader())

	clear(c.dots)
	return wroteTile
}

// reset clears the cached tiles, keeping the allocated capacity for reuse, and unregisters the
// owner from thePixelCacheRegistry so no empty entry lingers until the next sweep.
// The dots must be empty and no tile must need a write-back, as they are pending writes that must not be discarded.
func (c *pixelCache) reset() {
	if len(c.dots) > 0 {
		panic("render: the dots must be empty at reset")
	}
	for _, t := range c.tiles {
		if t.needsWriteBack {
			panic("render: no tile must need a write-back at reset")
		}
	}
	clear(c.tiles)
	if c.owner != nil {
		c.owner.unregisterPixelCache()
	}
}

// dropUnused releases clean cached tiles that have not been accessed for more than
// maxUnusedPixelCacheTicks ticks. Dirty tiles (needsWriteBack) and pending dots are never
// dropped. It reports whether any clean tile remains cached.
func (c *pixelCache) dropUnused(now int64) bool {
	var hasClean bool
	for idx, t := range c.tiles {
		if t.needsWriteBack {
			continue
		}
		if now-t.used <= maxUnusedPixelCacheTicks {
			hasClean = true
			continue
		}
		delete(c.tiles, idx)
	}
	if len(c.tiles) == 0 {
		c.tiles = nil
	}
	if len(c.dots) == 0 {
		c.dots = nil
	}
	return hasClean
}

// deallocate clears the cache, releasing the allocations.
func (c *pixelCache) deallocate() {
	c.dots = nil
	c.tiles = nil
}
