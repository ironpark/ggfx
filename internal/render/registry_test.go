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
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

type testCacheEntity struct {
	mu         sync.Mutex
	registered bool
	used       int64
	hasItem    bool
}

func (e *testCacheEntity) register(r *weakRegistry[testCacheEntity], now int64) {
	e.mu.Lock()
	e.hasItem = true
	e.used = now
	if !e.registered {
		e.registered = true
		r.add(e)
	}
	e.mu.Unlock()
}

// TestWeakRegistryABARaceDeterministic verifies that holding entity.mu across
// clearing the registered flag and deleting from the registry eliminates the ABA
// re-registration loss bug that occurred when deletion happened after entity.mu unlock.
func TestWeakRegistryABARaceDeterministic(t *testing.T) {
	var reg weakRegistry[testCacheEntity]
	e := &testCacheEntity{}
	e.register(&reg, 10)

	if !reg.contains(e) {
		t.Fatalf("entity not found in registry after initial register")
	}

	enteredVisit := make(chan struct{})
	proceedSweep := make(chan struct{})
	reRegDone := make(chan struct{})

	// Start a sweep that will expire e at now=100.
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		reg.sweep(100, 0, func(v *testCacheEntity, p weak.Pointer[testCacheEntity]) {
			v.mu.Lock()
			close(enteredVisit)
			<-proceedSweep
			if v.hasItem && 100-v.used > recent.Window {
				v.hasItem = false
			}
			if !v.hasItem && v.registered {
				v.registered = false
				reg.remove(p)
			}
			v.mu.Unlock()
		})
	}()

	// Wait until sweep holds e.mu, then launch a concurrent re-registration that
	// blocks on e.mu and runs immediately after sweep unlocks e.mu.
	<-enteredVisit
	go func() {
		defer close(reRegDone)
		e.register(&reg, 105)
	}()

	close(proceedSweep)
	<-sweepDone
	<-reRegDone

	// Because unregister happened atomically under e.mu -> reg.mu before e.mu unlocked,
	// the concurrent re-registration MUST be preserved in reg.
	e.mu.Lock()
	registered := e.registered
	hasItem := e.hasItem
	e.mu.Unlock()
	if !registered || !hasItem {
		t.Fatalf("expected re-registered entity to remain active: registered=%v hasItem=%v", registered, hasItem)
	}
	if !reg.contains(e) {
		t.Fatalf("ABA race detected: re-registered entity was lost from weakRegistry")
	}

	// Next idle sweep must find and expire the re-registered entity.
	reg.sweep(200, 0, func(v *testCacheEntity, p weak.Pointer[testCacheEntity]) {
		v.mu.Lock()
		if v.hasItem && 200-v.used > recent.Window {
			v.hasItem = false
		}
		if !v.hasItem && v.registered {
			v.registered = false
			reg.remove(p)
		}
		v.mu.Unlock()
	})

	if reg.len() != 0 {
		t.Fatalf("expected registry to be empty after second sweep, got len=%d", reg.len())
	}
}

// TestWeakRegistryDeadPointerCleanup verifies that garbage-collected entities are
// pruned in a batch after the sweep loop without keeping them alive.
func TestWeakRegistryDeadPointerCleanup(t *testing.T) {
	var reg weakRegistry[testCacheEntity]

	func() {
		for range 16 {
			e := &testCacheEntity{}
			e.register(&reg, 1)
		}
	}()

	if reg.len() != 16 {
		t.Fatalf("expected 16 entries before GC, got %d", reg.len())
	}

	for range 20 {
		runtime.GC()
		reg.sweep(100, 0, func(v *testCacheEntity, p weak.Pointer[testCacheEntity]) {
			// Do not unregister live entities here; only dead pointers should be deleted.
		})
		if reg.len() == 0 {
			break
		}
		runtime.Gosched()
	}

	if got := reg.len(); got != 0 {
		t.Fatalf("expected dead weak pointers to be pruned after GC + sweep, remaining=%d", got)
	}
}

// TestWeakRegistryConcurrentSweepAndRegisterRace stresses concurrent registration,
// unregistration, and concurrent sweep calls (no shared scratch slice data race).
func TestWeakRegistryConcurrentSweepAndRegisterRace(t *testing.T) {
	var reg weakRegistry[testCacheEntity]
	const numEntities = 32
	entities := make([]*testCacheEntity, numEntities)
	for i := range entities {
		entities[i] = &testCacheEntity{}
	}

	var tick atomic.Int64
	tick.Store(1)

	var wg sync.WaitGroup
	// Mutator goroutines repeatedly register/refresh entities.
	for g := range 6 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iter := range 300 {
				e := entities[(worker*7+iter)%numEntities]
				now := tick.Add(1)
				e.register(&reg, now)
				if iter%11 == 0 {
					e.mu.Lock()
					e.hasItem = false
					if e.registered {
						e.registered = false
						reg.removeValue(e)
					}
					e.mu.Unlock()
				}
			}
		}(g)
	}

	// Multiple concurrent sweeper goroutines.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				now := tick.Load()
				reg.sweep(now, 0, func(v *testCacheEntity, p weak.Pointer[testCacheEntity]) {
					v.mu.Lock()
					if v.hasItem && now-v.used > 5 {
						v.hasItem = false
					}
					if !v.hasItem && v.registered {
						v.registered = false
						reg.remove(p)
					}
					v.mu.Unlock()
				})
			}
		}()
	}

	wg.Wait()

	// Verify 1:1 consistency between entity.registered and registry membership.
	for idx, e := range entities {
		e.mu.Lock()
		inFlag := e.registered
		inReg := reg.contains(e)
		e.mu.Unlock()
		if inFlag != inReg {
			t.Fatalf("entity %d state mismatch after stress: registered=%v, inRegistry=%v", idx, inFlag, inReg)
		}
	}

	// Final idle sweep must drain everything cleanly.
	farFuture := tick.Load() + 1000
	reg.sweep(farFuture, 0, func(v *testCacheEntity, p weak.Pointer[testCacheEntity]) {
		v.mu.Lock()
		v.hasItem = false
		if v.registered {
			v.registered = false
			reg.remove(p)
		}
		v.mu.Unlock()
	})
	if got := reg.len(); got != 0 {
		t.Fatalf("expected 0 entries after final sweep, got %d", got)
	}
}

// TestLevelsRegistryConcurrentRegisterAndSweepRace stresses concurrent mipmap draws
// (which build and register mipmap levels) against concurrent dropUnusedMipmapLevels calls.
func TestLevelsRegistryConcurrentRegisterAndSweepRace(t *testing.T) {
	const numImgs = 6
	srcs := make([]*Image, numImgs)
	dsts := make([]*Image, numImgs)
	for i := range numImgs {
		srcs[i] = NewImage(32, 32, atlas.ImageTypeRegular)
		defer srcs[i].Deallocate()
		srcs[i].WritePixels(make([]byte, 4*32*32), image.Rect(0, 0, 32, 32))

		dsts[i] = NewImage(8, 8, atlas.ImageTypeRegular)
		defer dsts[i].Deallocate()
	}

	var wg sync.WaitGroup
	// Concurrent drawers creating and refreshing mipmap levels.
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var vs [4 * graphics.VertexFloatCount]float32
			for iter := range 40 {
				idx := (worker + iter) % numImgs
				graphics.QuadVerticesFromDstAndSrc(vs[:], 0, 0, 8, 8, 0, 0, 32, 32, 1, 1, 1, 1)
				dsts[idx].DrawTriangles(
					[graphics.ShaderSrcImageCount]*Image{srcs[idx]},
					vs[:],
					graphics.QuadIndices(),
					graphicsdriver.BlendCopy,
					graphicsdriver.RenderState{},
					image.Rect(0, 0, 8, 8),
					[graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 32, 32)},
					atlas.LinearFilterShader(),
					nil,
					false,
				)
			}
		}(g)
	}

	// Concurrent sweepers running dropUnusedMipmapLevels.
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 60 {
				now := recent.AdvanceBy(levelsSweepInterval)
				dropUnusedMipmapLevels(now)
			}
		}()
	}

	wg.Wait()

	// Final idle sweep must drop all mipmap levels and unregister all sources.
	now := recent.AdvanceBy(maxUnusedLevelTicks + levelsSweepInterval + 1)
	dropUnusedMipmapLevels(now)

	for idx, src := range srcs {
		src.mu.Lock()
		nLevels := len(src.levels)
		inReg := src.inLevelsRegistry
		src.mu.Unlock()
		if nLevels != 0 || inReg {
			t.Errorf("src[%d] still has levels=%d inLevelsRegistry=%v after idle sweep", idx, nLevels, inReg)
		}
		if theLevelsRegistry.contains(src) {
			t.Errorf("src[%d] still present in theLevelsRegistry after idle sweep", idx)
		}
	}
}

// TestPixelCachePureReadSweepAndTrim verifies Astra M6: pure reads (ReadPixel / ReadPixels)
// immediately register clean tiles in thePixelCacheRegistry, retain them while active, and
// release their memory (including nil-ing map buckets) on idle sweep and render.Trim().
func TestPixelCachePureReadSweepAndTrim(t *testing.T) {
	img := NewImage(64, 64, atlas.ImageTypeRegular)
	defer img.Deallocate()

	pix := make([]byte, 4*64*64)
	for y := range 64 {
		for x := range 64 {
			off := 4 * (y*64 + x)
			pix[off] = byte(x * 3)
			pix[off+1] = byte(y * 3)
			pix[off+2] = 0x55
			pix[off+3] = 0xff
		}
	}
	img.WritePixels(pix, image.Rect(0, 0, 64, 64))

	// Pure WritePixels without any read must not allocate tiles or register.
	img.mu.Lock()
	if len(img.cache.tiles) != 0 || img.inPixelCacheRegistry {
		img.mu.Unlock()
		t.Fatalf("unexpected cached tiles before any read")
	}
	img.mu.Unlock()

	// Pure single-pixel read (equivalent to ggfx.Image.At / RGBA64At).
	got := img.ReadPixel(10, 20)
	if err := drainError(); err != nil {
		t.Fatalf("ReadPixel error: %v", err)
	}
	want := [4]byte{30, 60, 0x55, 0xff}
	if got != want {
		t.Fatalf("ReadPixel(10, 20) = %v, want %v", got, want)
	}

	img.mu.Lock()
	inReg := img.inPixelCacheRegistry
	tileCount := len(img.cache.tiles)
	img.mu.Unlock()
	if !inReg || !thePixelCacheRegistry.contains(img) || tileCount != 1 {
		t.Fatalf("after pure read: inReg=%v inRegistry=%v tileCount=%d, want true/true/1",
			inReg, thePixelCacheRegistry.contains(img), tileCount)
	}

	// Advance within the idle window: clean tile must remain cached.
	now := recent.AdvanceBy(pixelCacheSweepInterval)
	dropUnusedPixelCaches(now)
	img.mu.Lock()
	if len(img.cache.tiles) != 1 || !img.inPixelCacheRegistry {
		img.mu.Unlock()
		t.Fatalf("clean tile should still be cached within idle window")
	}
	img.mu.Unlock()

	// Advance past maxUnusedPixelCacheTicks: idle sweep must drop the clean tile and nil maps.
	now = recent.AdvanceBy(maxUnusedPixelCacheTicks + pixelCacheSweepInterval + 1)
	dropUnusedPixelCaches(now)

	img.mu.Lock()
	tilesNil := img.cache.tiles == nil
	dotsNil := img.cache.dots == nil
	stillFlag := img.inPixelCacheRegistry
	img.mu.Unlock()
	if !tilesNil || !dotsNil || stillFlag || thePixelCacheRegistry.contains(img) {
		t.Fatalf("after idle sweep: tilesNil=%v dotsNil=%v inFlag=%v inRegistry=%v, want true/true/false/false",
			tilesNil, dotsNil, stillFlag, thePixelCacheRegistry.contains(img))
	}

	// Re-reading after sweep must reload exact pixels and re-register in thePixelCacheRegistry.
	got2 := img.ReadPixel(10, 20)
	if err := drainError(); err != nil {
		t.Fatalf("re-ReadPixel error: %v", err)
	}
	if got2 != want {
		t.Fatalf("re-ReadPixel(10, 20) = %v, want %v", got2, want)
	}
	if !thePixelCacheRegistry.contains(img) {
		t.Fatalf("expected image to be re-registered on re-read after sweep")
	}

	// render.Trim() must automatically reclaim clean pixel-cache tiles via the frame sweeper chain.
	if err := EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	if err := Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if err := BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}

	img.mu.Lock()
	afterTrimTilesNil := img.cache.tiles == nil
	afterTrimFlag := img.inPixelCacheRegistry
	img.mu.Unlock()
	if !afterTrimTilesNil || afterTrimFlag || thePixelCacheRegistry.contains(img) {
		t.Fatalf("after Trim(): tilesNil=%v inFlag=%v inRegistry=%v, want true/false/false",
			afterTrimTilesNil, afterTrimFlag, thePixelCacheRegistry.contains(img))
	}
	if got3 := img.ReadPixel(10, 20); got3 != want {
		t.Fatalf("ReadPixel after Trim() = %v, want %v", got3, want)
	}
}

// TestPixelCacheSweepPreservesDirtyTilesAndDots verifies that sweep/Trim never discards
// dirty tiles (needsWriteBack == true) or pending dots (len(dots) > 0), while safely
// releasing expired clean tiles and reclaiming dirty tiles once written back to GPU.
func TestPixelCacheSweepPreservesDirtyTilesAndDots(t *testing.T) {
	trimOutsideFrame := func() {
		t.Helper()
		if err := EndFrame(); err != nil {
			t.Fatalf("EndFrame: %v", err)
		}
		if err := Trim(); err != nil {
			t.Fatalf("Trim: %v", err)
		}
		if err := BeginFrame(); err != nil {
			t.Fatalf("BeginFrame: %v", err)
		}
	}

	// Large tiled image: 1024x512 RGBA8 (2 MiB > 1 MiB -> 256x256 tiles).
	img := NewImage(1024, 512, atlas.ImageTypeUnmanaged)
	defer img.Deallocate()

	cleanColor := [4]byte{0x10, 0x20, 0x30, 0xff}
	dirtyTileBase := [4]byte{0x40, 0x50, 0x60, 0xff}
	dirtyDotColor := [4]byte{0xaa, 0xbb, 0xcc, 0xff}
	partialColor := [4]byte{0x11, 0x99, 0xee, 0xff}
	pendingDotColor := [4]byte{0xde, 0xad, 0xbe, 0xff}

	// Write GPU pixels in tile (0,0) and tile (1,0).
	img.WritePixels([]byte{cleanColor[0], cleanColor[1], cleanColor[2], cleanColor[3], cleanColor[0], cleanColor[1], cleanColor[2], cleanColor[3]}, image.Rect(10, 10, 12, 11))
	img.WritePixels([]byte{dirtyTileBase[0], dirtyTileBase[1], dirtyTileBase[2], dirtyTileBase[3], dirtyTileBase[0], dirtyTileBase[1], dirtyTileBase[2], dirtyTileBase[3]}, image.Rect(300, 10, 302, 11))

	// 1. Pure read on tile (0,0) -> clean tile.
	if got := img.ReadPixel(10, 10); got != cleanColor {
		t.Fatalf("tile (0,0) initial read = %v, want %v", got, cleanColor)
	}
	// 2. Read tile (1,0) then WritePixel into it -> dirty tile (needsWriteBack == true).
	if got := img.ReadPixel(300, 10); got != dirtyTileBase {
		t.Fatalf("tile (1,0) initial read = %v, want %v", got, dirtyTileBase)
	}
	img.WritePixel(305, 10, dirtyDotColor)
	// Partial WritePixels overlapping dirty tile (1,0) must keep needsWriteBack == true.
	img.WritePixels([]byte{partialColor[0], partialColor[1], partialColor[2], partialColor[3], partialColor[0], partialColor[1], partialColor[2], partialColor[3]}, image.Rect(306, 10, 308, 11))
	// 3. WritePixel in uncached tile (2,1) -> pending dot in c.dots.
	img.WritePixel(600, 300, pendingDotColor)

	// Trim must drop ONLY clean tile (0,0) and preserve dirty tile (1,0) and pending dot.
	trimOutsideFrame()

	img.mu.Lock()
	_, hasCleanTile := img.cache.tiles[image.Pt(0, 0)]
	dirtyTile, hasDirtyTile := img.cache.tiles[image.Pt(1, 0)]
	dirtyNeedsWB := hasDirtyTile && dirtyTile.needsWriteBack
	dotsCount := len(img.cache.dots)
	img.mu.Unlock()

	if hasCleanTile {
		t.Fatalf("expected clean tile (0,0) to be dropped by Trim")
	}
	if !hasDirtyTile || !dirtyNeedsWB {
		t.Fatalf("expected dirty tile (1,0) with needsWriteBack=true to survive Trim (has=%v wb=%v)", hasDirtyTile, dirtyNeedsWB)
	}
	if dotsCount != 1 {
		t.Fatalf("expected pending dot to survive Trim, got len(dots)=%d", dotsCount)
	}

	// Draw from img to force writeBackPixelsIfNeeded: dirty tile (1,0) becomes clean and
	// pending dot at (600,300) is flushed to GPU; img must be registered as clean.
	dst := NewImage(16, 16, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(vs[:], 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	dst.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{img},
		vs[:],
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		image.Rect(0, 0, 16, 16),
		[graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 1024, 512)},
		atlas.NearestFilterShader(),
		nil,
		true,
	)

	img.mu.Lock()
	inRegAfterWB := img.inPixelCacheRegistry
	img.mu.Unlock()
	if !inRegAfterWB || !thePixelCacheRegistry.contains(img) {
		t.Fatalf("expected image to be registered in thePixelCacheRegistry after dirty->clean writeBack")
	}

	// Second Trim must now reclaim the clean tile (1,0) and nil both maps.
	trimOutsideFrame()

	img.mu.Lock()
	if img.cache.tiles != nil || img.cache.dots != nil || img.inPixelCacheRegistry {
		img.mu.Unlock()
		t.Fatalf("expected all tiles/dots cleared and unregistered after second Trim")
	}
	img.mu.Unlock()

	// Re-read every written coordinate from GPU to confirm zero data loss.
	if got := img.ReadPixel(10, 10); got != cleanColor {
		t.Fatalf("re-read (10,10) = %v, want %v", got, cleanColor)
	}
	if got := img.ReadPixel(300, 10); got != dirtyTileBase {
		t.Fatalf("re-read (300,10) = %v, want %v", got, dirtyTileBase)
	}
	if got := img.ReadPixel(305, 10); got != dirtyDotColor {
		t.Fatalf("re-read (305,10) = %v, want %v", got, dirtyDotColor)
	}
	if got := img.ReadPixel(306, 10); got != partialColor {
		t.Fatalf("re-read (306,10) = %v, want %v", got, partialColor)
	}
	if got := img.ReadPixel(600, 300); got != pendingDotColor {
		t.Fatalf("re-read (600,300) = %v, want %v", got, pendingDotColor)
	}
}

// TestPixelCacheRegistryConcurrentAccessAndSweepRace stresses concurrent reads, writes,
// write-backs, and concurrent dropUnusedPixelCaches sweeps under -race.
func TestPixelCacheRegistryConcurrentAccessAndSweepRace(t *testing.T) {
	const numImgs = 4
	imgs := make([]*Image, numImgs)
	dst := NewImage(16, 16, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	for i := range numImgs {
		imgs[i] = NewImage(16, 16, atlas.ImageTypeRegular)
		defer imgs[i].Deallocate()
		imgs[i].WritePixels(make([]byte, 4*16*16), image.Rect(0, 0, 16, 16))
	}

	var wg sync.WaitGroup
	// Concurrent readers/writers exercising ensureTile, writePixel, writePixels, and writeBack.
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var vs [4 * graphics.VertexFloatCount]float32
			for iter := range 50 {
				img := imgs[(worker+iter)%numImgs]
				switch iter % 4 {
				case 0:
					_ = img.ReadPixel(iter%16, worker%16)
				case 1:
					img.WritePixel(iter%16, worker%16, [4]byte{byte(iter), byte(worker), 0x80, 0xff})
				case 2:
					img.WritePixels([]byte{1, 2, 3, 255, 4, 5, 6, 255}, image.Rect(0, 0, 2, 1))
				case 3:
					graphics.QuadVerticesFromDstAndSrc(vs[:], 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
					dst.DrawTriangles(
						[graphics.ShaderSrcImageCount]*Image{img},
						vs[:],
						graphics.QuadIndices(),
						graphicsdriver.BlendCopy,
						graphicsdriver.RenderState{},
						image.Rect(0, 0, 16, 16),
						[graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 16, 16)},
						atlas.NearestFilterShader(),
						nil,
						true,
					)
				}
			}
		}(g)
	}

	// Concurrent pixel-cache sweepers.
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 60 {
				now := recent.AdvanceBy(pixelCacheSweepInterval)
				dropUnusedPixelCaches(now)
			}
		}()
	}

	wg.Wait()
	if err := drainError(); err != nil {
		t.Fatalf("recorded read error during concurrency stress: %v", err)
	}
}
