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
	"errors"
	"image"
	"sync"
	"sync/atomic"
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

type readCountingImage struct {
	graphicsdriver.Image
	drv *readCountingDriver
}

func (i *readCountingImage) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	i.drv.mu.Lock()
	i.drv.readCalls = append(i.drv.readCalls, len(args))
	injectErr := i.drv.failNextRead
	i.drv.failNextRead = nil
	i.drv.mu.Unlock()
	if injectErr != nil {
		return injectErr
	}
	return i.Image.ReadPixels(args)
}

type readCountingDriver struct {
	graphicsdriver.Graphics
	mu           sync.Mutex
	readCalls    []int
	failNextRead error
}

func unwrapReadCountingImage(img graphicsdriver.Image) graphicsdriver.Image {
	if r, ok := img.(*readCountingImage); ok {
		return r.Image
	}
	return img
}

func (g *readCountingDriver) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	img, err := g.Graphics.NewImage(width, height, format)
	if err != nil {
		return nil, err
	}
	return &readCountingImage{Image: img, drv: g}, nil
}

func (g *readCountingDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	for i, src := range srcs {
		srcs[i] = unwrapReadCountingImage(src)
	}
	return g.Graphics.DrawTriangles(unwrapReadCountingImage(dst), srcs, shader, dstRegions, indexOffset, blend, renderState, uniforms, versions)
}

func (g *readCountingDriver) resetReads() []int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.readCalls
	g.readCalls = nil
	return out
}

func (g *readCountingDriver) setNextReadErr(err error) {
	g.mu.Lock()
	g.failNextRead = err
	g.mu.Unlock()
}

// TestPixelCacheReadPixelsBatchedSingleRoundTrip verifies [core_api_render-O1]: reading across
// multiple uncached tiles issues a single batched ReadPixelsMulti driver round-trip, merges
// pending dots in a single pass, preserves error atomicity when ReadPixels fails, and supports
// both RGBA8 and A8 multi-tile images.
func TestPixelCacheReadPixelsBatchedSingleRoundTrip(t *testing.T) {
	realDriver := GraphicsDriver()
	restoreAfterFaultInjection(t, realDriver)
	commitAtlasMaintenance(t, realDriver)

	drv := &readCountingDriver{Graphics: realDriver}
	swapDriverForTesting(drv)

	t.Run("RGBA8_SingleRoundTripAndDotMerge", func(t *testing.T) {
		const w, h = 1024, 512 // 4x2 = 8 tiles of 256x256
		img := NewImage(w, h, atlas.ImageTypeUnmanaged)
		defer img.Deallocate()

		// Write distinct GPU colors in several tiles.
		img.Fill(0.25, 0.5, 0.75, 1, image.Rect(0, 0, w, h))
		patch := make([]byte, 4*4*4)
		for i := 0; i < len(patch); i += 4 {
			patch[i], patch[i+1], patch[i+2], patch[i+3] = 0x10, 0x20, 0x30, 0xff
		}
		img.WritePixels(patch, image.Rect(300, 100, 304, 104)) // tile (1,0)
		img.WritePixels(patch, image.Rect(600, 300, 604, 304)) // tile (2,1)

		// Add pending dots across multiple tiles, including one outside the upcoming read region.
		dot10 := [4]byte{0xff, 0x11, 0x22, 0xff}
		dot21 := [4]byte{0x33, 0xff, 0x44, 0xff}
		dotOutside := [4]byte{0x55, 0x66, 0xff, 0xff}
		img.WritePixel(310, 110, dot10)      // tile (1,0), inside read region
		img.WritePixel(610, 310, dot21)      // tile (2,1), inside read region
		img.WritePixel(900, 400, dotOutside) // tile (3,1), outside read region

		// Pre-cache tile (0,0) alone.
		drv.resetReads()
		_ = img.ReadPixel(0, 0)
		if calls := drv.resetReads(); len(calls) != 1 || calls[0] != 1 {
			t.Fatalf("pre-cache ReadPixel(0,0) driver calls = %v, want [1]", calls)
		}

		// Read across 6 tiles (0..2 x 0..1): tile (0,0) is cached, so exactly 5 tiles are missing.
		region := image.Rect(100, 50, 700, 400)
		got := make([]byte, 4*region.Dx()*region.Dy())
		if ok, err := img.ReadPixelsForTesting(got, region); !ok || err != nil {
			t.Fatalf("ReadPixelsForTesting: ok=%v err=%v", ok, err)
		}
		if calls := drv.resetReads(); len(calls) != 1 || calls[0] != 5 {
			t.Fatalf("batched 6-tile read (1 cached, 5 missing) driver ReadPixels calls = %v, want [5]", calls)
		}

		pixelAt := func(x, y int) [4]byte {
			off := 4 * ((y-region.Min.Y)*region.Dx() + (x - region.Min.X))
			return [4]byte{got[off], got[off+1], got[off+2], got[off+3]}
		}
		if px := pixelAt(301, 101); px != ([4]byte{0x10, 0x20, 0x30, 0xff}) {
			t.Fatalf("GPU patch pixel(301,101) = %v, want [16 32 48 255]", px)
		}
		if px := pixelAt(601, 301); px != ([4]byte{0x10, 0x20, 0x30, 0xff}) {
			t.Fatalf("GPU patch pixel(601,301) = %v, want [16 32 48 255]", px)
		}
		if px := pixelAt(310, 110); px != dot10 {
			t.Fatalf("merged dot(310,110) = %v, want %v", px, dot10)
		}
		if px := pixelAt(610, 310); px != dot21 {
			t.Fatalf("merged dot(610,310) = %v, want %v", px, dot21)
		}

		img.mu.Lock()
		_, hasDot10 := img.cache.dots[image.Pt(310, 110)]
		_, hasDot21 := img.cache.dots[image.Pt(610, 310)]
		remDot, hasOutside := img.cache.dots[image.Pt(900, 400)]
		dirty10 := img.cache.tiles[image.Pt(1, 0)].needsWriteBack
		dirty20 := img.cache.tiles[image.Pt(2, 0)].needsWriteBack
		dirty21 := img.cache.tiles[image.Pt(2, 1)].needsWriteBack
		img.mu.Unlock()
		if hasDot10 || hasDot21 {
			t.Fatalf("merged dots still present in c.dots: dot10=%v dot21=%v", hasDot10, hasDot21)
		}
		if !hasOutside || remDot != dotOutside {
			t.Fatalf("outside dot(900,400) = (%v, %v), want (%v, true)", remDot, hasOutside, dotOutside)
		}
		if !dirty10 || !dirty21 || dirty20 {
			t.Fatalf("tile dirty flags: (1,0)=%v (2,1)=%v (2,0)=%v, want true, true, false", dirty10, dirty21, dirty20)
		}
		if !thePixelCacheRegistry.contains(img) {
			t.Fatalf("expected img with clean loaded tiles to be registered in thePixelCacheRegistry")
		}
	})

	t.Run("ErrorAtomicity", func(t *testing.T) {
		const w, h = 1024, 512
		img := NewImage(w, h, atlas.ImageTypeUnmanaged)
		defer img.Deallocate()
		img.Fill(0, 1, 0, 1, image.Rect(0, 0, w, h))

		dotA := [4]byte{0xaa, 0xbb, 0xcc, 0xff}
		dotB := [4]byte{0xdd, 0xee, 0xff, 0xff}
		img.WritePixel(10, 10, dotA)  // tile (0,0)
		img.WritePixel(300, 10, dotB) // tile (1,0)

		injected := errors.New("injected ReadPixelsMulti failure")
		drv.setNextReadErr(injected)

		region := image.Rect(0, 0, 512, 256)
		buf := make([]byte, 4*region.Dx()*region.Dy())
		if ok, err := img.ReadPixelsForTesting(buf, region); ok || !errors.Is(err, injected) {
			t.Fatalf("ReadPixelsForTesting with injected error = (%v, %v), want (false, %v)", ok, err, injected)
		}

		// On error, zero tiles may be inserted and all pending dots must remain intact.
		img.mu.Lock()
		tilesLen := len(img.cache.tiles)
		dotsLen := len(img.cache.dots)
		inReg := img.inPixelCacheRegistry
		img.mu.Unlock()
		if tilesLen != 0 {
			t.Fatalf("after failed ReadPixelsMulti: len(tiles) = %d, want 0", tilesLen)
		}
		if dotsLen != 2 {
			t.Fatalf("after failed ReadPixelsMulti: len(dots) = %d, want 2", dotsLen)
		}
		if inReg {
			t.Fatalf("after failed ReadPixelsMulti: image unexpectedly registered in pixel cache registry")
		}

		// Retry must succeed and preserve both dots and GPU background.
		drv.resetReads()
		if ok, err := img.ReadPixelsForTesting(buf, region); !ok || err != nil {
			t.Fatalf("retry ReadPixelsForTesting: ok=%v err=%v", ok, err)
		}
		if calls := drv.resetReads(); len(calls) != 1 || calls[0] != 2 {
			t.Fatalf("retry 2-tile read driver calls = %v, want [2]", calls)
		}
		pixelAt := func(x, y int) [4]byte {
			off := 4 * (y*region.Dx() + x)
			return [4]byte{buf[off], buf[off+1], buf[off+2], buf[off+3]}
		}
		if px := pixelAt(10, 10); px != dotA {
			t.Fatalf("retry dotA(10,10) = %v, want %v", px, dotA)
		}
		if px := pixelAt(300, 10); px != dotB {
			t.Fatalf("retry dotB(300,10) = %v, want %v", px, dotB)
		}
		if px := pixelAt(20, 20); px != ([4]byte{0, 0xff, 0, 0xff}) {
			t.Fatalf("retry GPU background(20,20) = %v, want green", px)
		}
	})

	t.Run("A8_SingleRoundTripAndDotMerge", func(t *testing.T) {
		// 1024x1280 A8 = 1,310,720 bytes > maxPixelsCacheSize (1 MiB) -> 4x5 tiles of 256x256.
		const w, h = 1024, 1280
		img := NewImageWithFormat(w, h, atlas.ImageTypeUnmanaged, graphicsdriver.PixelFormatA8)
		defer img.Deallocate()

		img.Fill(0, 0, 0, 1, image.Rect(0, 0, w, h))
		patch := make([]byte, 4*4)
		for i := range patch {
			patch[i] = 0x55
		}
		img.WritePixels(patch, image.Rect(260, 260, 264, 264)) // tile (1,1)
		img.WritePixel(120, 120, [4]byte{0x22})                // tile (0,0)
		img.WritePixel(300, 300, [4]byte{0x77})                // tile (1,1)

		drv.resetReads()
		region := image.Rect(100, 100, 400, 400) // spans 4 tiles: (0,0), (1,0), (0,1), (1,1)
		got := make([]byte, region.Dx()*region.Dy())
		if ok, err := img.ReadPixelsForTesting(got, region); !ok || err != nil {
			t.Fatalf("A8 ReadPixelsForTesting: ok=%v err=%v", ok, err)
		}
		if calls := drv.resetReads(); len(calls) != 1 || calls[0] != 4 {
			t.Fatalf("A8 4-tile read driver calls = %v, want [4]", calls)
		}

		alphaAt := func(x, y int) byte {
			return got[(y-region.Min.Y)*region.Dx()+(x-region.Min.X)]
		}
		if a := alphaAt(105, 105); a != 0xff {
			t.Fatalf("A8 background(105,105) = 0x%02x, want 0xff", a)
		}
		if a := alphaAt(261, 261); a != 0x55 {
			t.Fatalf("A8 GPU patch(261,261) = 0x%02x, want 0x55", a)
		}
		if a := alphaAt(120, 120); a != 0x22 {
			t.Fatalf("A8 merged dot(120,120) = 0x%02x, want 0x22", a)
		}
		if a := alphaAt(300, 300); a != 0x77 {
			t.Fatalf("A8 merged dot(300,300) = 0x%02x, want 0x77", a)
		}
	})
}

// TestPixelCacheDotsInstancedFlush verifies [core_api_render-O7]: pixelCache.dots flushes via
// pooled QuadInstance scratch and DrawSameSourceQuadInstances with exact BlendCopy semantics for
// RGBA8 and A8, 10,000+ dot auto-flushing, deferred out-of-frame flushing, whiteImage recovery,
// and scratch peak retention/trimming.
func TestPixelCacheDotsInstancedFlush(t *testing.T) {
	t.Run("RGBA8_BlendCopyAndCoords", func(t *testing.T) {
		img := NewImage(32, 32, atlas.ImageTypeRegular)
		defer img.Deallocate()
		img.Fill(1, 1, 1, 1, image.Rect(0, 0, 32, 32))

		dots := map[image.Point][4]byte{
			{0, 0}:   {0xff, 0x00, 0x00, 0xff}, // top-left opaque
			{31, 0}:  {0x00, 0xff, 0x00, 0xff}, // top-right opaque
			{0, 31}:  {0x00, 0x00, 0xff, 0xff}, // bottom-left opaque
			{31, 31}: {0x40, 0x20, 0x10, 0x80}, // bottom-right translucent (BlendCopy replaces white!)
			{15, 16}: {0x00, 0x00, 0x00, 0x00}, // interior transparent (BlendCopy clears white!)
		}
		for pt, clr := range dots {
			img.WritePixel(pt.X, pt.Y, clr)
		}
		img.flushPixelCache()

		img.mu.Lock()
		dotsLeft := len(img.cache.dots)
		img.mu.Unlock()
		if dotsLeft != 0 {
			t.Fatalf("len(dots) after flushPixelCache = %d, want 0", dotsLeft)
		}
		for pt, want := range dots {
			if got := img.ReadPixel(pt.X, pt.Y); got != want {
				t.Fatalf("dot%v = %v, want %v", pt, got, want)
			}
		}
		if got, want := img.ReadPixel(10, 10), [4]byte{0xff, 0xff, 0xff, 0xff}; got != want {
			t.Fatalf("non-dot pixel(10,10) = %v, want %v", got, want)
		}
	})

	t.Run("A8_DotsFlush", func(t *testing.T) {
		img := NewImageWithFormat(16, 16, atlas.ImageTypeRegular, graphicsdriver.PixelFormatA8)
		defer img.Deallocate()
		img.Fill(0, 0, 0, 0.5, image.Rect(0, 0, 16, 16))

		img.WritePixel(1, 2, [4]byte{0x00})
		img.WritePixel(3, 4, [4]byte{0x42})
		img.WritePixel(15, 15, [4]byte{0xff})
		img.flushPixelCache()

		if got := img.ReadPixel(1, 2)[0]; got != 0x00 {
			t.Fatalf("A8 dot(1,2) = 0x%02x, want 0x00", got)
		}
		if got := img.ReadPixel(3, 4)[0]; got != 0x42 {
			t.Fatalf("A8 dot(3,4) = 0x%02x, want 0x42", got)
		}
		if got := img.ReadPixel(15, 15)[0]; got != 0xff {
			t.Fatalf("A8 dot(15,15) = 0x%02x, want 0xff", got)
		}
		if got := img.ReadPixel(8, 8)[0]; got < 0x7e || got > 0x81 {
			t.Fatalf("A8 non-dot(8,8) = 0x%02x, want ~0x80", got)
		}
	})

	t.Run("Over10000DotsAutoFlush", func(t *testing.T) {
		const w, h = 128, 128
		img := NewImage(w, h, atlas.ImageTypeRegular)
		defer img.Deallocate()

		const count = 10500
		for k := range count {
			x := k % w
			y := k / w
			img.WritePixel(x, y, [4]byte{byte(x), byte(y), byte((x + y) & 0xff), 0xff})
		}
		img.flushPixelCache()

		got := make([]byte, 4*w*h)
		img.ReadPixels(got, image.Rect(0, 0, w, h))
		if err := drainError(); err != nil {
			t.Fatalf("ReadPixels: %v", err)
		}
		for k := range count {
			x := k % w
			y := k / w
			off := 4 * (y*w + x)
			want := [4]byte{byte(x), byte(y), byte((x + y) & 0xff), 0xff}
			px := [4]byte{got[off], got[off+1], got[off+2], got[off+3]}
			if px != want {
				t.Fatalf("10500-dot pixel(%d,%d) = %v, want %v", x, y, px, want)
			}
		}
		// Unwritten pixel past 10,500 must remain transparent.
		lastOff := 4 * ((h-1)*w + (w - 1))
		if px := [4]byte{got[lastOff], got[lastOff+1], got[lastOff+2], got[lastOff+3]}; px != ([4]byte{}) {
			t.Fatalf("unwritten pixel(%d,%d) = %v, want zero", w-1, h-1, px)
		}
	})

	t.Run("DeferredOutOfFrameDotsFlush", func(t *testing.T) {
		if err := EndFrame(); err != nil {
			t.Fatalf("EndFrame: %v", err)
		}
		defer func() {
			if !inFrame.Load() {
				if err := BeginFrame(); err != nil {
					t.Fatalf("restore BeginFrame: %v", err)
				}
			}
		}()

		img := NewImage(16, 16, atlas.ImageTypeRegular)
		defer img.Deallocate()
		img.WritePixel(2, 3, [4]byte{0x12, 0x34, 0x56, 0xff})
		img.WritePixel(7, 9, [4]byte{0xab, 0xcd, 0xef, 0xff})
		// Flush outside a frame -> exercises atlas.deferDrawSameSourceQuadInstances.
		img.flushPixelCache()

		if err := BeginFrame(); err != nil {
			t.Fatalf("BeginFrame: %v", err)
		}
		if got, want := img.ReadPixel(2, 3), [4]byte{0x12, 0x34, 0x56, 0xff}; got != want {
			t.Fatalf("deferred dot(2,3) = %v, want %v", got, want)
		}
		if got, want := img.ReadPixel(7, 9), [4]byte{0xab, 0xcd, 0xef, 0xff}; got != want {
			t.Fatalf("deferred dot(7,9) = %v, want %v", got, want)
		}
	})

	t.Run("WhiteImageRecoveryAfterLostFrame", func(t *testing.T) {
		LoseFrameForTesting(t)
		img := NewImage(16, 16, atlas.ImageTypeRegular)
		defer img.Deallocate()
		img.WritePixel(4, 5, [4]byte{0xff, 0x80, 0x40, 0xff})
		img.flushPixelCache()
		if got, want := img.ReadPixel(4, 5), [4]byte{0xff, 0x80, 0x40, 0xff}; got != want {
			t.Fatalf("post-lost-frame dot(4,5) = %v, want %v", got, want)
		}
	})

	t.Run("ScratchPeakTrimAndSteadyStateAllocs", func(t *testing.T) {
		// Verify peak retention, hard-cap drop, and idle shrink on dotQuadScratch.
		s := &dotQuadScratch{quads: make([]graphics.QuadInstance, 10000)}
		s.quads = trimQuadScratch(s.quads, &s.use, minPooledDotQuads, maxPooledDotQuads)
		if cap(s.quads) != 10000 || len(s.quads) != 0 {
			t.Fatalf("10000-dot scratch after trim = len %d cap %d, want len 0 cap 10000", len(s.quads), cap(s.quads))
		}

		// Steady-state 10,000-dot scratch get/put reuses the pooled backing array without re-allocating.
		// Warm the pool with a 10,000-dot scratch and verify reuse within the same goroutine.
		dotQuadScratches.Put(s)
		var reused atomic.Int32
		for range 10 {
			gs := getDotQuadScratch(10000)
			if cap(gs.quads) >= 10000 {
				reused.Add(1)
			}
			putDotQuadScratch(gs)
		}
		if reused.Load() != 10 {
			t.Fatalf("reused count = %d, want 10", reused.Load())
		}

		// Steady-state dot flush must avoid allocating per-flush vertex/index/quad slices.
		allocImg := NewImage(64, 64, atlas.ImageTypeRegular)
		defer allocImg.Deallocate()
		allocImg.Fill(0, 0, 0, 1, image.Rect(0, 0, 64, 64))
		// Warm up map buckets, command queue, and dotQuadScratches.
		for range 3 {
			for x := range 64 {
				allocImg.WritePixel(x, 0, [4]byte{0xff, 0, 0, 0xff})
			}
			allocImg.flushPixelCache()
		}
		allocs := testing.AllocsPerRun(20, func() {
			for x := range 64 {
				allocImg.WritePixel(x, 0, [4]byte{0xff, 0, 0, 0xff})
			}
			allocImg.flushPixelCache()
		})
		if allocs > 0 {
			t.Fatalf("steady-state 64-dot instanced flush allocated %.1f allocs/run, want 0", allocs)
		}

		// Exceeding maxPooledDotQuads drops immediately.
		over := &dotQuadScratch{quads: make([]graphics.QuadInstance, maxPooledDotQuads+1)}
		over.quads = trimQuadScratch(over.quads, &over.use, minPooledDotQuads, maxPooledDotQuads)
		if over.quads != nil {
			t.Fatalf("oversized dotQuadScratch cap = %d, want nil", cap(over.quads))
		}

		// Advancing past 2*recent.Window with small uses shrinks the 10,000-cap buffer.
		s2 := &dotQuadScratch{quads: make([]graphics.QuadInstance, 10000)}
		s2.quads = trimQuadScratch(s2.quads, &s2.use, minPooledDotQuads, maxPooledDotQuads)
		recent.AdvanceBy(2*recent.Window + 2)
		s2.quads = trimQuadScratch(s2.quads[:8], &s2.use, minPooledDotQuads, maxPooledDotQuads)
		if s2.quads != nil {
			t.Fatalf("idle dotQuadScratch cap = %d, want nil", cap(s2.quads))
		}
	})
}
