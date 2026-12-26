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

package atlas

import (
	"image"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
	"weak"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

// isolateDeferredForTest sets aside any pending deferred work from earlier tests (or GC cleanups)
// and restores it when t finishes, appending any stray closures queued during t.
func isolateDeferredForTest(t *testing.T) {
	t.Helper()

	// Collecting an image an earlier test left appends a deferred function, at any time. Let those
	// that are due do so now, and collect no more until the test ends.
	gcPercent := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(gcPercent) })
	collected := make(chan struct{})
	runtime.AddCleanup(new([]byte), func(ch chan struct{}) { close(ch) }, collected)
	runtime.GC()
	<-collected
	// The cleanups can run in any order, so wait a little for the others.
	time.Sleep(time.Millisecond)

	deferredM.Lock()
	savedActive, savedSpare := deferredActive, deferredSpare
	savedTerminated := deferredTerminated
	deferredActive, deferredSpare = nil, nil
	deferredTerminated = false
	deferredM.Unlock()

	t.Cleanup(func() {
		deferredM.Lock()
		extra := deferredActive
		if deferredSpare != nil {
			deferredSpare.clearAll()
		}
		deferredActive, deferredSpare = savedActive, savedSpare
		deferredTerminated = savedTerminated
		if extra != nil {
			if len(extra.funcs) > 0 && !deferredTerminated {
				b := ensureDeferredBatchLocked()
				for _, f := range extra.funcs {
					b.funcs = append(b.funcs, f)
					b.ops = append(b.ops, deferredOpFunc)
				}
			}
			extra.clearAll()
		}
		deferredM.Unlock()
	})
}

func countRetainedBatchPointers(b *deferredBatch) int {
	if b == nil {
		return 0
	}
	n := 0
	for _, c := range b.drawTriangles[:cap(b.drawTriangles)] {
		if c.dst != nil {
			n++
		}
		for _, s := range c.srcs {
			if s != nil {
				n++
			}
		}
		if c.shader != nil {
			n++
		}
	}
	for _, c := range b.drawQuads[:cap(b.drawQuads)] {
		if c.dst != nil {
			n++
		}
		if c.shader != nil {
			n++
		}
	}
	for _, c := range b.drawQuadInstances[:cap(b.drawQuadInstances)] {
		if c.dst != nil {
			n++
		}
		if c.shader != nil {
			n++
		}
	}
	for _, c := range b.drawQuad[:cap(b.drawQuad)] {
		if c.dst != nil {
			n++
		}
		if c.src != nil {
			n++
		}
		if c.shader != nil {
			n++
		}
	}
	for _, c := range b.clearDepth[:cap(b.clearDepth)] {
		if c.dst != nil {
			n++
		}
	}
	for _, c := range b.writePixels[:cap(b.writePixels)] {
		if c.dst != nil {
			n++
		}
		if c.graphicsDriver != nil {
			n++
		}
	}
	for _, f := range b.funcs[:cap(b.funcs)] {
		if f != nil {
			n++
		}
	}
	for _, img := range b.images[:cap(b.images)] {
		if img != nil {
			n++
		}
	}
	return n
}

// What DiscardDeferred drops is not run by the flush that follows, and is not kept.
func TestDiscardDeferredDropsWithoutRunning(t *testing.T) {
	isolateDeferredForTest(t)

	ran := false
	appendDeferred(func() { ran = true })
	DiscardDeferred()
	if n := DeferredFuncCountForTesting(); n != 0 {
		t.Fatalf("%d deferred calls kept after DiscardDeferred, want 0", n)
	}
	flushDeferred()
	if ran {
		t.Fatal("a discarded call ran at the next flush")
	}
}

func TestDeferredResetClearsAllPointersAndAllowsGC(t *testing.T) {
	isolateDeferredForTest(t)

	dst := NewImage(8, 8, ImageTypeRegular)
	src := NewImage(8, 8, ImageTypeRegular)
	sh := NewShader(nil, "dummy")
	wDst := weak.Make(dst)
	wSrc := weak.Make(src)
	wSh := weak.Make(sh)

	dr := image.Rect(0, 0, 8, 8)
	deferDrawTriangles(dst, [graphics.ShaderSrcImageCount]*Image{src}, make([]float32, 48), []uint32{0, 1, 2, 1, 2, 3}, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{dr}, sh, []uint32{7, 8})
	deferDrawQuads(dst, []*Image{src}, make([]float32, 48), graphicsdriver.BlendCopy, dr, []image.Rectangle{dr}, sh)
	deferDrawQuadInstances(dst, []*Image{src}, make([]graphics.QuadInstance, 2), graphicsdriver.BlendCopy, dr, []image.Rectangle{dr, dr}, sh)
	deferDrawQuad(dst, src, graphics.QuadInstance{}, graphicsdriver.BlendCopy, dr, dr, sh)
	deferClearDepth(dst, 1.0, dr)
	deferWritePixels(dst, nil, make([]byte, 16), dr)
	appendDeferred(func() { _ = dst })

	DiscardDeferred()

	deferredM.Lock()
	activePtrs := countRetainedBatchPointers(deferredActive)
	sparePtrs := countRetainedBatchPointers(deferredSpare)
	keptVertCap := 0
	keptQuadCap := 0
	if deferredActive != nil {
		keptVertCap = cap(deferredActive.vertices)
		keptQuadCap = cap(deferredActive.quads)
	}
	deferredM.Unlock()

	if activePtrs != 0 || sparePtrs != 0 {
		t.Fatalf("retained pointers after DiscardDeferred: active=%d spare=%d, want 0", activePtrs, sparePtrs)
	}
	if keptVertCap == 0 || keptQuadCap == 0 {
		t.Fatalf("expected steady-state slab capacity to be retained: vertCap=%d quadCap=%d", keptVertCap, keptQuadCap)
	}

	dst, src, sh = nil, nil, nil
	for range 20 {
		runtime.GC()
		if wDst.Value() == nil && wSrc.Value() == nil && wSh.Value() == nil {
			break
		}
	}
	if wDst.Value() != nil || wSrc.Value() != nil || wSh.Value() != nil {
		t.Fatalf("DiscardDeferred pinned objects: dst=%v src=%v shader=%v", wDst.Value() != nil, wSrc.Value() != nil, wSh.Value() != nil)
	}
}

func TestDeferredPanicDuringFlushClearsPointers(t *testing.T) {
	isolateDeferredForTest(t)

	dst := NewImage(8, 8, ImageTypeRegular)
	src := NewImage(8, 8, ImageTypeRegular)
	sh := NewShader(nil, "dummy")
	dr := image.Rect(0, 0, 8, 8)

	appendDeferred(func() { panic("boom") })
	// Queued after the panicking op; must still be cleared on unwind.
	deferDrawTriangles(dst, [graphics.ShaderSrcImageCount]*Image{src}, make([]float32, 48), []uint32{0, 1, 2}, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{dr}, sh, nil)
	deferDrawQuadInstances(dst, []*Image{src}, make([]graphics.QuadInstance, 1), graphicsdriver.BlendCopy, dr, []image.Rectangle{dr}, sh)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		flushDeferred()
	}()
	if recovered != "boom" {
		t.Fatalf("recover() = %v, want %q", recovered, "boom")
	}

	deferredM.Lock()
	activePtrs := countRetainedBatchPointers(deferredActive)
	sparePtrs := countRetainedBatchPointers(deferredSpare)
	opsLen := 0
	if deferredActive != nil {
		opsLen = len(deferredActive.ops)
	}
	deferredM.Unlock()

	if opsLen != 0 || activePtrs != 0 || sparePtrs != 0 {
		t.Fatalf("after panic in flushDeferred: opsLen=%d activePtrs=%d sparePtrs=%d, want all 0", opsLen, activePtrs, sparePtrs)
	}
}

func TestDeferredMemoryBoundsShrinkAndTrim(t *testing.T) {
	isolateDeferredForTest(t)

	dst := NewImage(8, 8, ImageTypeRegular)
	dr := image.Rect(0, 0, 8, 8)

	// Burst above hard retention cap for vertices and pixels must release backing arrays on reset.
	bigVerts := make([]float32, maxRetainedDeferredVertices+1024)
	bigPix := make([]byte, maxRetainedDeferredPixels+1024)
	deferDrawTriangles(dst, [graphics.ShaderSrcImageCount]*Image{}, bigVerts, []uint32{0, 1, 2}, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, nil, nil)
	deferWritePixels(dst, nil, bigPix, dr)
	DiscardDeferred()

	deferredM.Lock()
	if deferredActive == nil {
		deferredM.Unlock()
		t.Fatal("deferredActive unexpectedly nil after DiscardDeferred")
	}
	vCap := cap(deferredActive.vertices)
	pCap := cap(deferredActive.pixels)
	iCap := cap(deferredActive.indices)
	deferredM.Unlock()

	if vCap != 0 {
		t.Errorf("oversized vertices slab retained cap=%d, want 0", vCap)
	}
	if pCap != 0 {
		t.Errorf("oversized pixels slab retained cap=%d, want 0", pCap)
	}
	if iCap == 0 {
		t.Errorf("normal-sized indices slab unexpectedly dropped")
	}

	// trimDeferred drops empty slabs immediately.
	trimDeferred()
	deferredM.Lock()
	if deferredActive != nil || deferredSpare != nil {
		deferredM.Unlock()
		t.Fatalf("trimDeferred did not release empty batches: active=%v spare=%v", deferredActive != nil, deferredSpare != nil)
	}
	deferredM.Unlock()

	// Idle shrink releases slabs once recent.Window frames elapse without deferred work.
	deferDrawQuad(dst, dst, graphics.QuadInstance{}, graphicsdriver.BlendCopy, dr, dr, nil)
	DiscardDeferred()
	recent.AdvanceBy(recent.Window)
	shrinkDeferred()
	deferredM.Lock()
	if deferredActive != nil || deferredSpare != nil {
		deferredM.Unlock()
		t.Fatalf("shrinkDeferred did not release idle batches: active=%v spare=%v", deferredActive != nil, deferredSpare != nil)
	}
	deferredM.Unlock()
}

func TestDeferredTerminateDropsAndIgnoresAllOps(t *testing.T) {
	isolateDeferredForTest(t)

	dst := NewImage(4, 4, ImageTypeRegular)
	dr := image.Rect(0, 0, 4, 4)
	deferDrawQuad(dst, dst, graphics.QuadInstance{}, graphicsdriver.BlendCopy, dr, dr, nil)
	TerminateDeferred()

	deferDrawTriangles(dst, [graphics.ShaderSrcImageCount]*Image{}, make([]float32, 48), []uint32{0, 1, 2}, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, nil, nil)
	deferDrawQuads(dst, []*Image{dst}, make([]float32, 48), graphicsdriver.BlendCopy, dr, []image.Rectangle{dr}, nil)
	deferDrawQuadInstances(dst, []*Image{dst}, make([]graphics.QuadInstance, 1), graphicsdriver.BlendCopy, dr, []image.Rectangle{dr}, nil)
	deferDrawQuad(dst, dst, graphics.QuadInstance{}, graphicsdriver.BlendCopy, dr, dr, nil)
	deferClearDepth(dst, 1.0, dr)
	deferWritePixels(dst, nil, make([]byte, 64), dr)
	appendDeferred(func() {})

	if n := DeferredFuncCountForTesting(); n != 0 {
		t.Fatalf("DeferredFuncCountForTesting() after TerminateDeferred = %d, want 0", n)
	}
	deferredM.Lock()
	if deferredActive != nil || deferredSpare != nil {
		deferredM.Unlock()
		t.Fatalf("batches non-nil after TerminateDeferred: active=%v spare=%v", deferredActive != nil, deferredSpare != nil)
	}
	deferredM.Unlock()
}

// TestDeferredFlushConcurrentAppendExercisesDoubleBuffer verifies that concurrent appends
// arriving while flushDeferred is replaying a detached batch (as GC cleanups do) use the spare
// batch cleanly with zero races and run on the subsequent flush.
func TestDeferredFlushConcurrentAppendExercisesDoubleBuffer(t *testing.T) {
	isolateDeferredForTest(t)

	var firstRan, nestedRan bool
	appendDeferred(func() {
		firstRan = true
		// Enqueue while flushDeferred has detached the active batch and unlocked deferredM.
		appendDeferred(func() {
			nestedRan = true
		})
	})

	flushDeferred()
	if !firstRan {
		t.Fatal("first deferred func did not run")
	}
	if nestedRan {
		t.Fatal("nested deferred func ran during the same flush instead of the next")
	}
	if n := DeferredFuncCountForTesting(); n != 1 {
		t.Fatalf("DeferredFuncCountForTesting() = %d, want 1", n)
	}

	flushDeferred()
	if !nestedRan {
		t.Fatal("nested deferred func did not run on the second flush")
	}

	deferredM.Lock()
	activePtrs := countRetainedBatchPointers(deferredActive)
	sparePtrs := countRetainedBatchPointers(deferredSpare)
	deferredM.Unlock()
	if activePtrs != 0 || sparePtrs != 0 {
		t.Fatalf("retained pointers after double-buffer flush: active=%d spare=%d, want 0", activePtrs, sparePtrs)
	}
}
