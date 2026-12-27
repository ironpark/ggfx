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
	"image"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

// TestFillInstancedDrawQuad verifies [core_api_render-O2]: render.Image.Fill draws via instanced
// DrawQuad for RGBA8 and A8 targets, honors sub-regions, preserves pending pixel writes outside
// the filled sub-region, maintains opaque BlendSourceOver batching (#2817), and clears pixelCache.
func TestFillInstancedDrawQuad(t *testing.T) {
	dst := NewImage(16, 16, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	// Initial lastBlend is BlendSourceOver; opaque fill keeps BlendSourceOver for batching.
	dst.Fill(1, 0, 0, 1, image.Rect(0, 0, 16, 16))
	dst.mu.Lock()
	if dst.lastBlend != graphicsdriver.BlendSourceOver {
		dst.mu.Unlock()
		t.Fatalf("opaque Fill changed lastBlend to %v, want BlendSourceOver", dst.lastBlend)
	}
	dst.mu.Unlock()
	if got, want := dst.ReadPixel(2, 2), [4]byte{0xff, 0, 0, 0xff}; got != want {
		t.Fatalf("full red Fill pixel(2,2) = %v, want %v", got, want)
	}

	// Pending dot outside the filled sub-region must be written back before the sub-region fill.
	dst.WritePixel(1, 1, [4]byte{0, 0, 0xff, 0xff})
	dst.Fill(0, 1, 0, 1, image.Rect(4, 4, 12, 12))
	if got, want := dst.ReadPixel(1, 1), [4]byte{0, 0, 0xff, 0xff}; got != want {
		t.Fatalf("pending dot outside sub-region Fill = %v, want %v", got, want)
	}
	if got, want := dst.ReadPixel(8, 8), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Fatalf("sub-region green Fill pixel(8,8) = %v, want %v", got, want)
	}
	if got, want := dst.ReadPixel(14, 14), [4]byte{0xff, 0, 0, 0xff}; got != want {
		t.Fatalf("untouched pixel outside sub-region Fill = %v, want %v", got, want)
	}

	// Translucent fill must use BlendCopy (replacing existing pixels instead of blending over).
	dst.Fill(0, 0, 0.5, 0.5, image.Rect(4, 4, 12, 12))
	dst.mu.Lock()
	if dst.lastBlend != graphicsdriver.BlendCopy {
		dst.mu.Unlock()
		t.Fatalf("translucent Fill lastBlend = %v, want BlendCopy", dst.lastBlend)
	}
	dst.mu.Unlock()
	gotHalf := dst.ReadPixel(8, 8)
	if gotHalf[0] != 0 || gotHalf[1] != 0 || gotHalf[2] < 0x7e || gotHalf[2] > 0x81 || gotHalf[3] < 0x7e || gotHalf[3] > 0x81 {
		t.Fatalf("translucent BlendCopy Fill pixel(8,8) = %v, want ~[0 0 128 128]", gotHalf)
	}

	// A8 image fill stores the alpha channel.
	alphaImg := NewImageWithFormat(8, 8, atlas.ImageTypeRegular, graphicsdriver.PixelFormatA8)
	defer alphaImg.Deallocate()
	alphaImg.Fill(0, 0, 0, 1, image.Rect(0, 0, 8, 8))
	if got := alphaImg.ReadPixel(3, 3); got[0] != 0xff {
		t.Fatalf("A8 Fill(a=1) pixel(3,3) = %v, want alpha 0xff", got)
	}
	alphaImg.Fill(1, 1, 1, 0, image.Rect(2, 2, 6, 6))
	if got := alphaImg.ReadPixel(3, 3); got[0] != 0x00 {
		t.Fatalf("A8 Fill(a=0) sub-region pixel(3,3) = %v, want alpha 0x00", got)
	}
	if got := alphaImg.ReadPixel(0, 0); got[0] != 0xff {
		t.Fatalf("A8 outside sub-region pixel(0,0) = %v, want alpha 0xff", got)
	}
}

// TestQuadScratchPeakRetentionAndTrim verifies [core_api_render-O4]: quadScratch retains
// >2048-element slices across frames within recent.Window, drops slices above hardLimit, shrinks
// oversized slices after idle frames, and DrawQuad/DrawQuads/DrawQuadInstances use
// writeBackPixelsBeforeReset for the destination without leaving stale pixel-cache registrations.
func TestQuadScratchPeakRetentionAndTrim(t *testing.T) {
	// 1. Unit test trimQuadScratch retention, idle shrinking, and hardLimit cap.
	var peak recent.Peak
	big := make([]*atlas.Image, 4096)
	retained := trimQuadScratch(big, &peak, minPooledQuadScratch, maxPooledQuadScratch)
	if cap(retained) != 4096 || len(retained) != 0 {
		t.Fatalf("trimQuadScratch(4096) = len %d cap %d, want len 0 cap 4096", len(retained), cap(retained))
	}

	// Exceeding hardLimit drops immediately.
	huge := make([]*atlas.Image, 0, maxPooledQuadScratch+1)
	if dropped := trimQuadScratch(huge, &peak, minPooledQuadScratch, maxPooledQuadScratch); dropped != nil {
		t.Fatalf("trimQuadScratch(>hardLimit) cap = %d, want nil", cap(dropped))
	}

	// Advance clock past 2*recent.Window with small uses; the 4096-cap slice must shrink to nil.
	recent.AdvanceBy(2*recent.Window + 2)
	smallUse := retained[:8]
	if shrunk := trimQuadScratch(smallUse, &peak, minPooledQuadScratch, maxPooledQuadScratch); shrunk != nil {
		t.Fatalf("trimQuadScratch after idle window = cap %d, want nil", cap(shrunk))
	}

	// 2. Destination writeBackPixelsBeforeReset in DrawQuad, DrawQuads, DrawQuadInstances.
	src := NewImage(8, 8, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.Fill(0, 1, 0, 1, image.Rect(0, 0, 8, 8))
	// Populate a clean tile on src so it is registered in thePixelCacheRegistry.
	_ = src.ReadPixel(0, 0)

	checkDstDraw := func(name string, draw func(dst *Image)) {
		t.Helper()
		dst := NewImage(16, 16, atlas.ImageTypeRegular)
		defer dst.Deallocate()
		dst.Fill(1, 0, 0, 1, image.Rect(0, 0, 16, 16))
		// Populate and dirty dst's tile at (0, 0).
		_ = dst.ReadPixel(0, 0)
		dst.WritePixel(0, 0, [4]byte{0, 0, 0xff, 0xff})

		draw(dst)

		dst.mu.Lock()
		inReg := dst.inPixelCacheRegistry
		tilesLeft := len(dst.cache.tiles)
		dst.mu.Unlock()
		if inReg || thePixelCacheRegistry.contains(dst) {
			t.Fatalf("%s: dst still registered in thePixelCacheRegistry after draw", name)
		}
		if tilesLeft != 0 {
			t.Fatalf("%s: dst still has %d cached tiles after draw", name, tilesLeft)
		}
		// Dirty pixel outside drawn region must have been written back before draw.
		if got, want := dst.ReadPixel(0, 0), [4]byte{0, 0, 0xff, 0xff}; got != want {
			t.Fatalf("%s: dirty pixel(0,0) = %v, want %v", name, got, want)
		}
		// Drawn region must show src green.
		if got, want := dst.ReadPixel(10, 10), [4]byte{0, 0xff, 0, 0xff}; got != want {
			t.Fatalf("%s: drawn pixel(10,10) = %v, want %v", name, got, want)
		}
	}

	q := graphics.QuadInstanceFromSrcAndScale(0, 0, 8, 8, 1, 1, 8, 8, 1, 1, 1, 1)
	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(vs[:], 8, 8, 16, 16, 0, 0, 8, 8, 1, 1, 1, 1)
	dr := image.Rect(8, 8, 16, 16)
	sr := image.Rect(0, 0, 8, 8)

	checkDstDraw("DrawQuad", func(dst *Image) {
		dst.DrawQuad(src, q, graphicsdriver.BlendCopy, dr, sr, atlas.NearestFilterShader())
	})
	checkDstDraw("DrawQuads", func(dst *Image) {
		dst.DrawQuads([]*Image{src}, vs[:], graphicsdriver.BlendCopy, dr, []image.Rectangle{sr}, atlas.NearestFilterShader())
	})
	checkDstDraw("DrawQuadInstances", func(dst *Image) {
		dst.DrawQuadInstances([]*Image{src}, []graphics.QuadInstance{q}, graphicsdriver.BlendCopy, dr, []image.Rectangle{sr}, atlas.NearestFilterShader())
	})

	// Source's clean tile registration must remain intact.
	if !thePixelCacheRegistry.contains(src) {
		t.Fatalf("source clean pixel cache registration was unexpectedly removed")
	}

	// 3. Large >2048-quad DrawQuadInstances batch works cleanly and preserves scratch across calls.
	const n = 2500
	srcs := make([]*Image, n)
	quads := make([]graphics.QuadInstance, n)
	regs := make([]image.Rectangle, n)
	for k := range n {
		srcs[k] = src
		quads[k] = graphics.QuadInstanceFromSrcAndScale(0, 0, 8, 8, 1, 1, 0, 0, 1, 1, 1, 1)
		regs[k] = sr
	}
	largeDst := NewImage(16, 16, atlas.ImageTypeRegular)
	defer largeDst.Deallocate()
	largeDst.DrawQuadInstances(srcs, quads, graphicsdriver.BlendCopy, image.Rect(0, 0, 16, 16), regs, atlas.NearestFilterShader())
	if got, want := largeDst.ReadPixel(4, 4), [4]byte{0, 0xff, 0, 0xff}; got != want {
		t.Fatalf("large DrawQuadInstances pixel(4,4) = %v, want %v", got, want)
	}
}

// TestPixelCacheWritePixelsClearsNeedsWriteBackOnFullTileOverwrite verifies [core_api_render-O5]:
// empty WritePixels returns early, partial WritePixels preserves needsWriteBack (TestUnsyncedPixels),
// full-tile WritePixels clears needsWriteBack and registers the clean tile for idle sweeping, and
// multi-tile WritePixels bounds iteration to intersecting tiles without disturbing unrelated tiles.
func TestPixelCacheWritePixelsClearsNeedsWriteBackOnFullTileOverwrite(t *testing.T) {
	// 1. Small single-tile image.
	small := NewImage(16, 16, atlas.ImageTypeRegular)
	defer small.Deallocate()

	// Empty region write is a safe no-op.
	small.WritePixels(nil, image.Rectangle{})

	// Dirty the single tile via 1x1 write + reading a different pixel (loading the tile and
	// merging the dot into it).
	small.WritePixel(0, 0, [4]byte{0xff, 0, 0, 0xff})
	_ = small.ReadPixel(1, 0)
	small.mu.Lock()
	t0 := small.cache.tiles[image.Point{}]
	t0Dirty := t0 != nil && t0.needsWriteBack
	inReg := small.inPixelCacheRegistry
	small.mu.Unlock()
	if !t0Dirty {
		t.Fatalf("expected single tile to be cached and dirty after dot merge")
	}
	if inReg {
		t.Fatalf("dirty-only image should not be registered in thePixelCacheRegistry")
	}

	// Partial overwrite must keep needsWriteBack == true.
	partial := make([]byte, 4*4*4)
	for i := 0; i < len(partial); i += 4 {
		partial[i+1] = 0x80
		partial[i+3] = 0xff
	}
	small.WritePixels(partial, image.Rect(2, 2, 6, 6))
	small.mu.Lock()
	t0Dirty = small.cache.tiles[image.Point{}].needsWriteBack
	small.mu.Unlock()
	if !t0Dirty {
		t.Fatalf("partial WritePixels erroneously cleared needsWriteBack")
	}

	// Full-tile overwrite must clear needsWriteBack and register for idle sweeping.
	full := make([]byte, 4*16*16)
	for i := 0; i < len(full); i += 4 {
		full[i+2] = 0xff
		full[i+3] = 0xff
	}
	small.WritePixels(full, image.Rect(0, 0, 16, 16))
	small.mu.Lock()
	t0Dirty = small.cache.tiles[image.Point{}].needsWriteBack
	inReg = small.inPixelCacheRegistry
	small.mu.Unlock()
	if t0Dirty {
		t.Fatalf("full-tile WritePixels left needsWriteBack = true, want false")
	}
	if !inReg {
		t.Fatalf("full-tile WritePixels did not register clean tile in thePixelCacheRegistry")
	}
	if !thePixelCacheRegistry.contains(small) {
		t.Fatalf("small missing from thePixelCacheRegistry after full-tile overwrite")
	}

	// Idle sweep must now be able to evict the clean tile without losing GPU pixels.
	now := recent.AdvanceBy(maxUnusedPixelCacheTicks + pixelCacheSweepInterval + 2)
	dropUnusedPixelCaches(now)
	small.mu.Lock()
	tilesAfterSweep := len(small.cache.tiles)
	small.mu.Unlock()
	if tilesAfterSweep != 0 {
		t.Fatalf("expected clean overwritten tile to be evicted on idle sweep, got %d tiles", tilesAfterSweep)
	}
	if got, want := small.ReadPixel(0, 0), [4]byte{0, 0, 0xff, 0xff}; got != want {
		t.Fatalf("GPU pixel(0,0) after idle eviction = %v, want %v", got, want)
	}

	// 2. Large multi-tile image (1024x512 -> 4x2 = 8 tiles of 256x256): exercises bounded tile
	// iteration (regionTiles=1 < len(c.tiles)=8) and selectively cleans only the covered tile.
	const lw, lh = 1024, 512
	large := NewImage(lw, lh, atlas.ImageTypeUnmanaged)
	defer large.Deallocate()

	// Cache all 8 tiles.
	buf := make([]byte, 4*lw*lh)
	large.ReadPixels(buf, image.Rect(0, 0, lw, lh))
	if err := drainError(); err != nil {
		t.Fatalf("large ReadPixels: %v", err)
	}
	large.mu.Lock()
	numTiles := len(large.cache.tiles)
	large.mu.Unlock()
	if numTiles != 8 {
		t.Fatalf("cached tile count = %d, want 8", numTiles)
	}

	// Dirty tiles (0,0) and (1,0).
	large.WritePixel(10, 10, [4]byte{0xff, 0, 0, 0xff})
	large.WritePixel(300, 10, [4]byte{0, 0xff, 0, 0xff})

	// Overwrite ONLY tile (1,0) completely ([256,512) x [0,256)).
	tilePix := make([]byte, 4*dividedTileSize*dividedTileSize)
	for i := 0; i < len(tilePix); i += 4 {
		tilePix[i] = 0x11
		tilePix[i+1] = 0x22
		tilePix[i+2] = 0x33
		tilePix[i+3] = 0xff
	}
	large.WritePixels(tilePix, image.Rect(dividedTileSize, 0, 2*dividedTileSize, dividedTileSize))

	large.mu.Lock()
	t00 := large.cache.tiles[image.Pt(0, 0)]
	t10 := large.cache.tiles[image.Pt(1, 0)]
	dirty00 := t00 != nil && t00.needsWriteBack
	dirty10 := t10 != nil && t10.needsWriteBack
	large.mu.Unlock()
	if !dirty00 {
		t.Fatalf("untouched dirty tile (0,0) had needsWriteBack cleared")
	}
	if dirty10 {
		t.Fatalf("fully overwritten tile (1,0) still has needsWriteBack = true, want false")
	}
	if got, want := large.ReadPixel(10, 10), [4]byte{0xff, 0, 0, 0xff}; got != want {
		t.Fatalf("tile (0,0) pixel(10,10) = %v, want %v", got, want)
	}
	if got, want := large.ReadPixel(300, 10), [4]byte{0x11, 0x22, 0x33, 0xff}; got != want {
		t.Fatalf("tile (1,0) pixel(300,10) = %v, want %v", got, want)
	}
}
