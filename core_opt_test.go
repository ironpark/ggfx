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

package ggfx

import (
	"image"
	"image/color"
	"runtime"
	"sync"
	"testing"
	"weak"

	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/render"
)

func subImageRegistryContains(img *Image) bool {
	p := weak.Make(img)
	theSubImageCacheRegistry.mu.Lock()
	_, ok := theSubImageCacheRegistry.entries[p]
	theSubImageCacheRegistry.mu.Unlock()
	return ok
}

func subImageRegistryLen() int {
	theSubImageCacheRegistry.mu.Lock()
	n := len(theSubImageCacheRegistry.entries)
	theSubImageCacheRegistry.mu.Unlock()
	return n
}

func TestDrawScratchQuadRetentionAndTrim(t *testing.T) {
	// Test retention for >2048 quad batches across multiple frames without dropping backing slices.
	s := new(drawScratch)
	dummyImg := NewImage(4, 4)
	defer dummyImg.Deallocate()

	const largeBatch = 6000
	qi := s.ensureQuadInstances(largeBatch)
	qs := s.ensureQuadSources(largeBatch)
	qr := s.ensureQuadRegions(largeBatch)
	for k := range qs {
		qs[k] = dummyImg.image
	}
	qiPtr := &qi[0]
	qsPtr := &qs[0]
	qrPtr := &qr[0]

	// Trim directly (bypassing sync.Pool so we inspect the exact same drawScratch instance).
	trimAll := func(s *drawScratch) {
		s.vertices = trimScratchRecent(s.vertices, &s.verticesUse, minPooledScratch, maxPooledVertices)
		s.indices = trimScratchRecent(s.indices, &s.indicesUse, minPooledScratch, maxPooledIndices)
		clear(s.quadSources)
		s.quadInstances = trimScratchRecent(s.quadInstances, &s.quadInstancesUse, minPooledQuads, maxPooledQuads)
		s.quadSources = trimScratchRecent(s.quadSources, &s.quadSourcesUse, minPooledQuads, maxPooledQuads)
		s.quadRegions = trimScratchRecent(s.quadRegions, &s.quadRegionsUse, minPooledQuads, maxPooledQuads)
	}

	trimAll(s)

	if cap(s.quadInstances) < largeBatch || cap(s.quadSources) < largeBatch || cap(s.quadRegions) < largeBatch {
		t.Fatalf("expected >2048 quad scratch to be retained, got caps (%d, %d, %d)",
			cap(s.quadInstances), cap(s.quadSources), cap(s.quadRegions))
	}
	// Verify pointer references in retained quadSources backing array were cleared to nil.
	fullSources := s.quadSources[:cap(s.quadSources)]
	for k, p := range fullSources {
		if p != nil {
			t.Fatalf("quadSources[%d] not cleared before reuse: %v", k, p)
		}
	}

	// Repeated >2048 batches across several frames must reuse the exact same backing arrays.
	for range 5 {
		recent.AdvanceBy(5)
		qi2 := s.ensureQuadInstances(largeBatch)
		qs2 := s.ensureQuadSources(largeBatch)
		qr2 := s.ensureQuadRegions(largeBatch)
		if &qi2[0] != qiPtr || &qs2[0] != qsPtr || &qr2[0] != qrPtr {
			t.Fatalf("expected backing arrays to be reused for steady %d-quad batches", largeBatch)
		}
		trimAll(s)
	}

	// After > 2*recent.Window ticks with only small batches, the oversized slices must be trimmed.
	recent.AdvanceBy(2*recent.Window + 1)
	_ = s.ensureQuadInstances(64)
	_ = s.ensureQuadSources(64)
	_ = s.ensureQuadRegions(64)
	trimAll(s)
	if s.quadInstances != nil || s.quadSources != nil || s.quadRegions != nil {
		t.Fatalf("expected oversized quad scratch to trim to nil after quiet window, got caps (%d, %d, %d)",
			cap(s.quadInstances), cap(s.quadSources), cap(s.quadRegions))
	}

	// A spike exceeding maxPooledQuads must be dropped immediately.
	_ = s.ensureQuadInstances(maxPooledQuads + 1)
	_ = s.ensureQuadSources(maxPooledQuads + 1)
	_ = s.ensureQuadRegions(maxPooledQuads + 1)
	trimAll(s)
	if s.quadInstances != nil || s.quadSources != nil || s.quadRegions != nil {
		t.Fatalf("expected >maxPooledQuads spike to drop immediately, got caps (%d, %d, %d)",
			cap(s.quadInstances), cap(s.quadSources), cap(s.quadRegions))
	}

	// End-to-end DrawImages with >2048 quads renders accurately.
	src := NewImage(2, 2)
	defer src.Deallocate()
	green := color.RGBA{G: 0xff, A: 0xff}
	src.Fill(green)
	dst := NewImage(64, 64)
	defer dst.Deallocate()
	draws := make([]ImageDraw, 2500)
	for k := range draws {
		draws[k] = ImageDraw{Image: src, X: float64((k % 32) * 2), Y: float64(((k / 32) % 32) * 2)}
	}
	dst.DrawImages(draws, nil)
	if got := dst.At(0, 0).(color.RGBA); got != green {
		t.Fatalf("DrawImages(2500 quads) dst.At(0,0) = %v, want %v", got, green)
	}
	if got := dst.At(62, 62).(color.RGBA); got != green {
		t.Fatalf("DrawImages(2500 quads) dst.At(62,62) = %v, want %v", got, green)
	}
}

func TestSubImageCacheSweepCadenceAndNilMap(t *testing.T) {
	img := NewImage(64, 64)
	defer img.Deallocate()

	t0 := render.Tick()
	r1 := image.Rect(0, 0, 8, 8)
	sub1 := img.SubImage(r1).(*Image)

	img.subImageCacheM.Lock()
	if img.subImageCache == nil || len(img.subImageCache) != 1 {
		img.subImageCacheM.Unlock()
		t.Fatalf("expected 1 cached sub-image, got %v", img.subImageCache)
	}
	if img.subImageGCLastTick != t0 {
		img.subImageCacheM.Unlock()
		t.Fatalf("subImageGCLastTick = %d, want %d", img.subImageGCLastTick, t0)
	}
	if !img.inSubImageCacheRegistry || !subImageRegistryContains(img) {
		img.subImageCacheM.Unlock()
		t.Fatalf("expected image to be registered in subImageCacheRegistry")
	}
	// Make sub1 artificially expired so we can observe whether a miss triggers a sweep.
	sub1.atime.Store(t0 - recent.Window - 10)
	img.subImageCacheM.Unlock()

	// Advance fewer than subImageSweepInterval ticks: miss must NOT sweep yet.
	recent.AdvanceBy(subImageSweepInterval - 1)
	r2 := image.Rect(8, 0, 16, 8)
	_ = img.SubImage(r2)

	img.subImageCacheM.Lock()
	if img.subImageGCLastTick != t0 {
		img.subImageCacheM.Unlock()
		t.Fatalf("sweep ran too early: subImageGCLastTick = %d, want %d", img.subImageGCLastTick, t0)
	}
	if _, stillCached := img.subImageCache[r1]; !stillCached {
		img.subImageCacheM.Unlock()
		t.Fatalf("expired r1 should not have been swept before subImageSweepInterval")
	}
	img.subImageCacheM.Unlock()

	// Advance 1 more tick to reach subImageSweepInterval: miss MUST sweep r1 and update last tick.
	tSweep := recent.AdvanceBy(1)
	r3 := image.Rect(16, 0, 24, 8)
	_ = img.SubImage(r3)

	img.subImageCacheM.Lock()
	if img.subImageGCLastTick != tSweep {
		img.subImageCacheM.Unlock()
		t.Fatalf("subImageGCLastTick = %d, want %d", img.subImageGCLastTick, tSweep)
	}
	if _, stillCached := img.subImageCache[r1]; stillCached {
		img.subImageCacheM.Unlock()
		t.Fatalf("expected expired r1 to be evicted at sweep interval")
	}
	if len(img.subImageCache) != 2 {
		img.subImageCacheM.Unlock()
		t.Fatalf("expected r2 and r3 to remain cached, got len=%d", len(img.subImageCache))
	}
	img.subImageCacheM.Unlock()

	// Advance past recent.Window so all entries expire, then sweep directly: map must become nil.
	tEmpty := recent.AdvanceBy(recent.Window + 1)
	img.subImageCacheM.Lock()
	img.sweepSubImageCacheLocked(tEmpty)
	isNil := img.subImageCache == nil
	img.subImageCacheM.Unlock()
	if !isNil {
		t.Fatalf("expected subImageCache map to be nil when sweep empties it")
	}

	// Next miss re-creates the map cleanly without losing registration.
	r4 := image.Rect(24, 0, 32, 8)
	_ = img.SubImage(r4)
	img.subImageCacheM.Lock()
	gotLen := len(img.subImageCache)
	inFlag := img.inSubImageCacheRegistry
	img.subImageCacheM.Unlock()
	if gotLen != 1 || !inFlag || !subImageRegistryContains(img) {
		t.Fatalf("after miss following empty sweep: len=%d inFlag=%v inReg=%v", gotLen, inFlag, subImageRegistryContains(img))
	}
}

func TestSubImageCacheDeallocateAndSetOriginClear(t *testing.T) {
	img := NewImage(32, 32)
	defer img.Deallocate()
	blue := color.RGBA{B: 0xff, A: 0xff}
	red := color.RGBA{R: 0xff, A: 0xff}
	img.Fill(blue)

	r1 := image.Rect(4, 4, 12, 12)
	sub := img.SubImage(r1).(*Image)
	if !subImageRegistryContains(img) {
		t.Fatalf("expected image in registry after SubImage")
	}

	// Deallocate must nil subImageCache and unregister without invalidating already-returned sub.
	img.Deallocate()

	img.subImageCacheM.Lock()
	cacheNil := img.subImageCache == nil
	inFlag := img.inSubImageCacheRegistry
	img.subImageCacheM.Unlock()
	if !cacheNil || inFlag || subImageRegistryContains(img) {
		t.Fatalf("after Deallocate: cacheNil=%v inFlag=%v inReg=%v, want true/false/false",
			cacheNil, inFlag, subImageRegistryContains(img))
	}

	// Already-returned handle stays usable after Deallocate.
	img.Fill(red)
	if got := sub.Bounds(); got != r1 {
		t.Fatalf("sub.Bounds() after Deallocate = %v, want %v", got, r1)
	}
	if got := sub.At(5, 5).(color.RGBA); got != red {
		t.Fatalf("sub.At(5, 5) after Deallocate = %v, want %v", got, red)
	}

	// Calling SubImage again re-populates cache and re-registers.
	_ = img.SubImage(r1)
	if !subImageRegistryContains(img) {
		t.Fatalf("expected image re-registered after SubImage post-Deallocate")
	}

	// SetOrigin must also nil subImageCache and unregister.
	img.SetOrigin(image.Pt(10, 20))
	img.subImageCacheM.Lock()
	cacheNil = img.subImageCache == nil
	inFlag = img.inSubImageCacheRegistry
	img.subImageCacheM.Unlock()
	if !cacheNil || inFlag || subImageRegistryContains(img) {
		t.Fatalf("after SetOrigin: cacheNil=%v inFlag=%v inReg=%v, want true/false/false",
			cacheNil, inFlag, subImageRegistryContains(img))
	}
}

func TestSubImageCacheIdleReclamationFlushAndTrim(t *testing.T) {
	// Ensure frame is always left open even if the test fails mid-way.
	inOpenFrame := true
	defer func() {
		if !inOpenFrame {
			if err := render.BeginFrame(); err != nil {
				t.Errorf("BeginFrame restore: %v", err)
			}
		}
	}()

	img := NewImage(32, 32)
	defer img.Deallocate()
	green := color.RGBA{G: 0xff, A: 0xff}
	yellow := color.RGBA{R: 0xff, G: 0xff, A: 0xff}
	img.Fill(green)

	r1 := image.Rect(2, 2, 10, 10)
	sub1 := img.SubImage(r1).(*Image)
	if !subImageRegistryContains(img) {
		t.Fatalf("expected image registered after SubImage")
	}

	// 1. Flush-driven idle reclamation: advance frames via Flush without calling SubImage.
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	inOpenFrame = false
	for range recent.Window + subImageSweepInterval + 2 {
		if err := render.Flush(false); err != nil {
			t.Fatalf("Flush: %v", err)
		}
	}
	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	inOpenFrame = true

	img.subImageCacheM.Lock()
	cacheNil := img.subImageCache == nil
	inFlag := img.inSubImageCacheRegistry
	img.subImageCacheM.Unlock()
	if !cacheNil || inFlag || subImageRegistryContains(img) {
		t.Fatalf("after idle Flushes: cacheNil=%v inFlag=%v inReg=%v, want true/false/false",
			cacheNil, inFlag, subImageRegistryContains(img))
	}

	// Already-returned sub1 must remain completely valid and usable.
	if got := sub1.Bounds(); got != r1 {
		t.Fatalf("sub1.Bounds() after Flush reclamation = %v, want %v", got, r1)
	}
	if got := sub1.At(4, 4).(color.RGBA); got != green {
		t.Fatalf("sub1.At(4, 4) after Flush reclamation = %v, want %v", got, green)
	}
	sub1.Fill(yellow)
	if got := img.At(4, 4).(color.RGBA); got != yellow {
		t.Fatalf("img.At(4, 4) after sub1.Fill = %v, want %v", got, yellow)
	}

	// 2. Trim-driven idle reclamation.
	r2 := image.Rect(12, 12, 20, 20)
	sub2 := img.SubImage(r2).(*Image)
	if !subImageRegistryContains(img) {
		t.Fatalf("expected image re-registered before Trim")
	}

	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame before Trim: %v", err)
	}
	inOpenFrame = false
	if err := render.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame after Trim: %v", err)
	}
	inOpenFrame = true

	img.subImageCacheM.Lock()
	cacheNil = img.subImageCache == nil
	inFlag = img.inSubImageCacheRegistry
	img.subImageCacheM.Unlock()
	if !cacheNil || inFlag || subImageRegistryContains(img) {
		t.Fatalf("after Trim: cacheNil=%v inFlag=%v inReg=%v, want true/false/false",
			cacheNil, inFlag, subImageRegistryContains(img))
	}

	// Already-returned sub2 must remain valid after Trim.
	if got := sub2.Bounds(); got != r2 {
		t.Fatalf("sub2.Bounds() after Trim = %v, want %v", got, r2)
	}
	if got := sub2.At(14, 14).(color.RGBA); got != green {
		t.Fatalf("sub2.At(14, 14) after Trim = %v, want %v", got, green)
	}
}

func TestSubImageCacheDeadWeakPointerReclaimed(t *testing.T) {
	// Drain any prior entries so we have a clean baseline.
	now := recent.AdvanceBy(recent.Window + subImageSweepInterval + 1)
	sweepSubImageCaches(now)
	baseline := subImageRegistryLen()

	var ptrs []weak.Pointer[Image]
	func() {
		for range 16 {
			img := NewImage(8, 8)
			_ = img.SubImage(image.Rect(0, 0, 4, 4))
			ptrs = append(ptrs, weak.Make(img))
		}
	}()

	if got := subImageRegistryLen(); got < baseline+16 {
		t.Fatalf("expected at least %d registry entries before GC, got %d", baseline+16, got)
	}

	for range 30 {
		runtime.GC()
		now = recent.AdvanceBy(subImageSweepInterval)
		sweepSubImageCaches(now)
		alive := 0
		for _, p := range ptrs {
			if p.Value() != nil {
				alive++
			}
		}
		if alive == 0 {
			break
		}
		runtime.Gosched()
	}

	// One more sweep after all weak pointers are nil ensures dead entries are pruned.
	now = recent.AdvanceBy(subImageSweepInterval)
	sweepSubImageCaches(now)

	theSubImageCacheRegistry.mu.Lock()
	remainingDead := 0
	for _, p := range ptrs {
		if _, ok := theSubImageCacheRegistry.entries[p]; ok {
			remainingDead++
		}
	}
	theSubImageCacheRegistry.mu.Unlock()
	if remainingDead != 0 {
		t.Fatalf("expected all dead weak pointers to be pruned from registry, remaining=%d", remainingDead)
	}
}

func TestSubImageCacheConcurrentAccessAndSweepRace(t *testing.T) {
	const numImgs = 6
	imgs := make([]*Image, numImgs)
	for k := range imgs {
		imgs[k] = NewImage(32, 32)
		defer imgs[k].Deallocate()
	}

	var wg sync.WaitGroup
	// Concurrent SubImage / Deallocate / SetOrigin callers.
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iter := range 100 {
				img := imgs[(worker+iter)%numImgs]
				b := img.Bounds()
				r := image.Rect(b.Min.X+(iter%8), b.Min.Y+(worker%8), b.Min.X+16, b.Min.Y+16)
				_ = img.SubImage(r)
				if iter%17 == 0 {
					img.Deallocate()
				}
				if iter%23 == 0 {
					img.SetOrigin(image.Pt((iter%3)*4, (worker%3)*4))
				}
			}
		}(g)
	}

	// Concurrent frame sweepers.
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 80 {
				now := recent.AdvanceBy(subImageSweepInterval)
				sweepSubImageCaches(now)
			}
		}()
	}

	wg.Wait()

	// Final idle sweep must leave all test images unregistered with nil subImageCache.
	now := recent.AdvanceBy(recent.Window + subImageSweepInterval + 1)
	sweepSubImageCaches(now)

	for k, img := range imgs {
		img.subImageCacheM.Lock()
		cacheNil := img.subImageCache == nil
		inFlag := img.inSubImageCacheRegistry
		img.subImageCacheM.Unlock()
		if !cacheNil || inFlag || subImageRegistryContains(img) {
			t.Errorf("imgs[%d] after final sweep: cacheNil=%v inFlag=%v inReg=%v",
				k, cacheNil, inFlag, subImageRegistryContains(img))
		}
	}
}
