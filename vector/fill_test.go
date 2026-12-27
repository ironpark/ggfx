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

package vector_test

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/vector"
)

func TestFillPathDoesNotRetainDestination(t *testing.T) {
	collected := make(chan struct{})
	func() {
		dst := ggfx.NewImage(16, 16)
		sub := dst.SubImage(image.Rect(4, 4, 12, 12)).(*ggfx.Image)
		var path vector.Path
		path.MoveTo(0, 0)
		path.LineTo(16, 0)
		path.LineTo(16, 16)
		path.Close()
		op := &vector.DrawPathOptions{}
		op.ColorScale.ScaleWithColor(color.White)
		vector.FillPath(sub, &path, nil, op)

		// The paths filled to a sub-image are pending in the original image's slot.
		if !vector.HasPendingPaths(dst) {
			t.Errorf("vector.HasPendingPaths(dst): got false, want true")
		}
		runtime.AddCleanup(dst, func(ch chan struct{}) { close(ch) }, collected)
	}()

	// The pending paths must not keep the destination alive.
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		select {
		case <-collected:
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the destination with pending paths was not collected")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFillPathPendingIsFlushedOnUse(t *testing.T) {
	dst := ggfx.NewImage(16, 16)
	defer dst.Deallocate()
	sub := dst.SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image)
	var path vector.Path
	path.MoveTo(0, 0)
	path.LineTo(16, 0)
	path.LineTo(16, 16)
	path.LineTo(0, 16)
	path.Close()
	op := &vector.DrawPathOptions{}
	op.ColorScale.ScaleWithColor(color.White)
	vector.FillPath(sub, &path, nil, op)
	if !vector.HasPendingPaths(dst) {
		t.Fatal("vector.HasPendingPaths(dst): got false, want true")
	}
	// A use of the original image fills the paths pending for its sub-image, and empties the slot.
	if got, want := dst.At(4, 4), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("dst.At(4, 4): got %v, want %v", got, want)
	}
	if got, want := dst.At(12, 12), (color.RGBA{}); got != want {
		t.Errorf("dst.At(12, 12): got %v, want %v", got, want)
	}
	if vector.HasPendingPaths(dst) {
		t.Error("vector.HasPendingPaths(dst) after a use: got true, want false")
	}
}

func TestDeallocateDiscardsPendingAndReturnsToPool(t *testing.T) {
	var path vector.Path
	path.MoveTo(0, 0)
	path.LineTo(16, 0)
	path.LineTo(16, 16)
	path.LineTo(0, 16)
	path.Close()

	op := &vector.DrawPathOptions{AntiAlias: true}
	op.ColorScale.ScaleWithColor(color.White)

	// 1. Deallocate on original image must cancel pending paths with zero GPU draws.
	dst := ggfx.NewImage(16, 16)
	defer dst.Deallocate()
	vector.FillPath(dst, &path, nil, op)
	if !vector.HasPendingPaths(dst) {
		t.Fatal("HasPendingPaths(dst) before Deallocate = false, want true")
	}

	// Disable GC briefly to verify the discarded *fillPathsState is actually returned to the pool
	// and reused on the next FillPath.
	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	addrBefore := vector.PendingStateAddr(dst)
	if addrBefore == 0 {
		t.Fatal("PendingStateAddr(dst) = 0, want non-zero")
	}

	drawsBefore := vector.DrawCallCount()
	dst.Deallocate()
	if got := vector.DrawCallCount(); got != drawsBefore {
		t.Errorf("Deallocate triggered %d vector draw call(s), want 0", got-drawsBefore)
	}
	if vector.HasPendingPaths(dst) {
		t.Error("HasPendingPaths(dst) after Deallocate = true, want false")
	}
	// Pixels must remain transparent because pending paths were discarded, not flushed.
	if got, want := dst.At(8, 8), (color.RGBA{}); got != want {
		t.Errorf("dst.At(8, 8) after Deallocate = %v, want %v", got, want)
	}

	// Reusing dst after Deallocate must get a clean pooled state. Under -race, sync.Pool.Put
	// drops ~25% of items intentionally, so check over multiple consecutive FillPath/Deallocate
	// cycles that a discarded *fillPathsState address is reused from theFillPathsStatesPool.
	reused := false
	prevAddr := addrBefore
	for range 32 {
		vector.FillPath(dst, &path, nil, op)
		curAddr := vector.PendingStateAddr(dst)
		if curAddr == prevAddr {
			reused = true
		}
		prevAddr = curAddr
		dst.Deallocate()
	}
	if !reused {
		t.Errorf("discarded fillPathsState was never returned to pool for reuse across 32 cycles")
	}

	// Verify f.reset() cleared discarded paths so a pooled state reused by another image does not
	// leak the discarded path into the new destination.
	dstOther := ggfx.NewImage(16, 16)
	defer dstOther.Deallocate()
	redOp := &vector.DrawPathOptions{AntiAlias: true}
	redOp.ColorScale.ScaleWithColor(color.RGBA{0xff, 0, 0, 0xff})
	vector.FillPath(dst, &path, nil, redOp)
	dst.Deallocate()
	var small vector.Path
	small.MoveTo(0, 0)
	small.LineTo(4, 0)
	small.LineTo(4, 4)
	small.LineTo(0, 4)
	small.Close()
	greenOp := &vector.DrawPathOptions{AntiAlias: true}
	greenOp.ColorScale.ScaleWithColor(color.RGBA{0, 0xff, 0, 0xff})
	vector.FillPath(dstOther, &small, nil, greenOp)
	if got, want := dstOther.At(2, 2), (color.RGBA{0, 0xff, 0, 0xff}); got != want {
		t.Errorf("dstOther.At(2, 2) = %v, want %v", got, want)
	}
	if got, want := dstOther.At(12, 12), (color.RGBA{}); got != want {
		t.Errorf("dstOther.At(12, 12) = %v, want %v (discarded path leaked through pool)", got, want)
	}

	// 2. Sub-image Deallocate is a no-op and must NOT discard the parent's pending paths.
	sub := dst.SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image)
	vector.FillPath(sub, &path, nil, op)
	sub.Deallocate()
	if !vector.HasPendingPaths(dst) {
		t.Fatal("sub.Deallocate() discarded parent's pending paths")
	}
	if got, want := dst.At(4, 4), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("dst.At(4, 4) after sub.Deallocate = %v, want %v", got, want)
	}

	// 3. Bridge DiscardPending hook cancels pending paths directly and is safe under contention.
	vector.FillPath(dst, &path, nil, op)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vector.DiscardPendingForTesting(dst)
		}()
	}
	wg.Wait()
	if vector.HasPendingPaths(dst) {
		t.Error("HasPendingPaths(dst) after concurrent DiscardPending = true, want false")
	}
}

func TestNoOpFillAndStrokeDoNotInstallOrFlushPending(t *testing.T) {
	dst := ggfx.NewImage(32, 32)
	defer dst.Deallocate()
	emptySub := dst.SubImage(image.Rect(0, 0, 0, 0)).(*ggfx.Image)

	var valid vector.Path
	valid.MoveTo(2, 2)
	valid.LineTo(14, 2)
	valid.LineTo(14, 14)
	valid.LineTo(2, 14)
	valid.Close()

	var emptyPath vector.Path
	var moveOnly vector.Path
	moveOnly.MoveTo(5, 5)

	copyOp := &vector.DrawPathOptions{AntiAlias: true, Blend: ggfx.BlendCopy}
	copyOp.ColorScale.ScaleWithColor(color.White)

	runNoOps := func() {
		vector.FillPath(dst, nil, nil, copyOp)
		vector.FillPath(dst, &emptyPath, nil, copyOp)
		vector.FillPath(dst, &moveOnly, nil, copyOp)
		vector.FillPath(emptySub, &valid, nil, copyOp)

		vector.StrokePath(dst, nil, &vector.StrokeOptions{Width: 2}, copyOp)
		vector.StrokePath(dst, &valid, nil, copyOp)
		vector.StrokePath(dst, &valid, &vector.StrokeOptions{Width: 0}, copyOp)
		vector.StrokePath(dst, &valid, &vector.StrokeOptions{Width: -3}, copyOp)
		vector.StrokePath(dst, &valid, &vector.StrokeOptions{Width: float32(math.NaN())}, copyOp)
		vector.StrokePath(dst, &valid, &vector.StrokeOptions{Width: float32(math.Inf(1))}, copyOp)
		vector.StrokePath(dst, &emptyPath, &vector.StrokeOptions{Width: 2}, copyOp)
		vector.StrokePath(emptySub, &valid, &vector.StrokeOptions{Width: 2}, copyOp)
	}

	// 1. On a clean dst, none of the no-ops may install pending state.
	runNoOps()
	if vector.HasPendingPaths(dst) {
		t.Fatal("no-op FillPath/StrokePath installed pending state on clean dst")
	}

	// 2. With an existing BlendSourceOver batch pending, no-ops with BlendCopy must neither
	// flush the existing batch nor alter its pending state.
	overOp := &vector.DrawPathOptions{AntiAlias: true, Blend: ggfx.BlendSourceOver}
	overOp.ColorScale.ScaleWithColor(color.White)
	vector.FillPath(dst, &valid, nil, overOp)
	if !vector.HasPendingPaths(dst) {
		t.Fatal("HasPendingPaths(dst) = false after valid FillPath")
	}
	addrBefore := vector.PendingStateAddr(dst)
	drawsBefore := vector.DrawCallCount()

	runNoOps()

	if !vector.HasPendingPaths(dst) {
		t.Error("no-op with different blend cleared pending state")
	}
	if got := vector.PendingStateAddr(dst); got != addrBefore {
		t.Errorf("PendingStateAddr changed from %#x to %#x on no-op", addrBefore, got)
	}
	if got := vector.DrawCallCount(); got != drawsBefore {
		t.Errorf("no-op with different blend flushed pending batch (%d draw calls)", got-drawsBefore)
	}
	if got, want := dst.At(8, 8), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("dst.At(8, 8) = %v, want %v", got, want)
	}
}

func TestFlushPendingConcurrencyOrdering(t *testing.T) {
	// Disable stencil cache so every flush runs real stencil draws before cover draws,
	// widening the window where an early ClearPending would allow concurrent readers to race ahead.
	vector.SetStencilCacheDisabled(true)
	defer vector.SetStencilCacheDisabled(false)

	var rect vector.Path
	rect.MoveTo(4, 4)
	rect.LineTo(28, 4)
	rect.LineTo(28, 28)
	rect.LineTo(4, 28)
	rect.Close()

	// Extra curved paths on a separate region to make fillPaths do non-trivial stencil work
	// before enqueuing cover draws.
	var heavy vector.Path
	for i := range 8 {
		y := float32(36 + i*4)
		heavy.MoveTo(4, y)
		heavy.QuadTo(32, y+2, 60, y)
		heavy.LineTo(60, y+3)
		heavy.QuadTo(32, y+5, 4, y+3)
		heavy.Close()
	}

	var copyRect vector.Path
	copyRect.MoveTo(40, 4)
	copyRect.LineTo(60, 4)
	copyRect.LineTo(60, 24)
	copyRect.LineTo(40, 24)
	copyRect.Close()

	whiteOver := &vector.DrawPathOptions{AntiAlias: true, Blend: ggfx.BlendSourceOver}
	whiteOver.ColorScale.ScaleWithColor(color.White)

	redCopy := &vector.DrawPathOptions{AntiAlias: true, Blend: ggfx.BlendCopy}
	redCopy.ColorScale.ScaleWithColor(color.RGBA{0xff, 0, 0, 0xff})

	dst := ggfx.NewImage(64, 80)
	defer dst.Deallocate()
	sub := dst.SubImage(image.Rect(4, 4, 28, 28)).(*ggfx.Image)
	snap := ggfx.NewImage(64, 80)
	defer snap.Deallocate()

	wantWhite := color.RGBA{0xff, 0xff, 0xff, 0xff}

	// 1. Concurrent FlushPending (via ReadPixels/At/DrawImage) and blend-switch flush:
	// concurrent readers of dst or its sub-image must NEVER observe transparent/pre-fill pixels.
	for iter := range 40 {
		dst.Clear()
		snap.Clear()
		vector.FillPath(dst, &heavy, nil, whiteOver)
		vector.FillPath(dst, &rect, nil, whiteOver)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var readErr atomic.Pointer[string]

		wg.Add(3)
		// Goroutine 1: triggers flush (alternating between FlushPending and blend-switch).
		go func() {
			defer wg.Done()
			<-start
			if iter%2 == 0 {
				_ = dst.At(16, 16)
			} else {
				vector.FillPath(dst, &copyRect, nil, redCopy)
			}
		}()
		// Goroutine 2: reads pixel from sub-image.
		go func() {
			defer wg.Done()
			<-start
			if got := sub.At(16, 16).(color.RGBA); got != wantWhite {
				msg := fmt.Sprintf("sub.At(16,16) observed unflushed pixel: %v", got)
				readErr.CompareAndSwap(nil, &msg)
			}
		}()
		// Goroutine 3: draws dst into snap and reads snap.
		go func() {
			defer wg.Done()
			<-start
			snap.DrawImage(dst, nil)
			if got := snap.At(16, 16).(color.RGBA); got != wantWhite {
				msg := fmt.Sprintf("snap.DrawImage(dst) observed unflushed pixel: %v", got)
				readErr.CompareAndSwap(nil, &msg)
			}
		}()

		close(start)
		wg.Wait()
		if msg := readErr.Load(); msg != nil {
			t.Fatalf("iter %d: %s", iter, *msg)
		}
	}

	// 2. Concurrent FlushPending vs SetOrigin: SetOrigin must wait for in-flight flush to finish
	// before shifting origin, so the filled pixels end up at the shifted coordinates.
	for iter := range 20 {
		img := ggfx.NewImage(64, 80)
		vector.FillPath(img, &heavy, nil, whiteOver)
		vector.FillPath(img, &rect, nil, whiteOver)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = img.At(16, 16)
		}()
		go func() {
			defer wg.Done()
			<-start
			img.SetOrigin(image.Pt(100, 200))
		}()
		close(start)
		wg.Wait()

		if got := img.At(116, 216).(color.RGBA); got != wantWhite {
			img.Deallocate()
			t.Fatalf("SetOrigin iter %d: img.At(116, 216) = %v, want %v", iter, got, wantWhite)
		}
		img.Deallocate()
	}

	// 3. Stress concurrent FillPath (with blend switches), ReadPixels, DrawImage, Fill, and Deallocate.
	stressDst := ggfx.NewImage(64, 80)
	defer stressDst.Deallocate()
	stressSub := stressDst.SubImage(image.Rect(4, 4, 28, 28)).(*ggfx.Image)
	stressOut := ggfx.NewImage(64, 80)
	defer stressOut.Deallocate()

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pix := make([]byte, 4*24*24)
			for i := range 25 {
				switch (id + i) % 6 {
				case 0:
					vector.FillPath(stressDst, &rect, nil, whiteOver)
				case 1:
					vector.FillPath(stressSub, &copyRect, nil, redCopy)
				case 2:
					stressSub.ReadPixels(pix)
				case 3:
					stressOut.DrawImage(stressDst, nil)
				case 4:
					stressDst.Fill(color.RGBA{0x10, 0x20, 0x30, 0xff})
				case 5:
					stressDst.Deallocate()
				}
			}
		}(g)
	}
	wg.Wait()
}
