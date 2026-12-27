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

package atlas_test

import (
	"image"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/render"
)

// compactTestImages makes n images of w x h on one source page, each with pixels of its own. The
// page is the one of the image page, or a new one if page is nil, and never one an earlier test left.
func compactTestImages(t *testing.T, page *atlas.Image, format graphicsdriver.PixelFormat, n, w, h int) []*atlas.Image {
	t.Helper()
	bpp := format.BytesPerPixel()
	imgs := make([]*atlas.Image, n)
	for k := range imgs {
		img := atlas.NewImageWithFormat(w, h, atlas.ImageTypeRegular, format)
		if page == nil {
			img.AllocateOnNewSourcePageForTesting()
			page = img
		} else {
			img.AllocateOnBackendOfForTesting(page)
		}
		pix := make([]byte, bpp*w*h)
		for i := range pix {
			pix[i] = compactTestPixel(k, i)
		}
		img.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))
		imgs[k] = img
	}
	for _, img := range imgs {
		if !img.SharesBackendForTesting(page) {
			t.Fatalf("the images are not on one page")
		}
	}
	return imgs
}

func compactTestPixel(k, i int) byte { return byte(k*37 + i*5 + 1) }

func checkCompactTestImage(t *testing.T, img *atlas.Image, format graphicsdriver.PixelFormat, k, w, h int) {
	t.Helper()
	got := make([]byte, format.BytesPerPixel()*w*h)
	if _, err := img.ReadPixels(render.GraphicsDriver(), got, image.Rect(0, 0, w, h)); err != nil {
		t.Fatal(err)
	}
	for i, g := range got {
		if want := compactTestPixel(k, i); g != want {
			t.Fatalf("image %d, byte %d: got %d, want %d", k, i, g, want)
		}
	}
}

// compactTestClock is the last frame the compaction checks of these tests began at. A page outlives
// a test, and remembers the frame it was first seen mostly empty at, so the frames these tests give
// only go forward, whatever order the tests run in. They start far after the frame clock, which
// stays put while the tests run in one frame.
var compactTestClock int64 = 1 << 30

// compactTestFrames returns a frame to begin a run of compaction checks at, a hundred windows after
// the last one, so a run can use the frames up to there.
func compactTestFrames() int64 {
	compactTestClock += 100 * recent.Window
	return compactTestClock
}

// compactPageAfterWindow is compactAfterWindow for img's page alone.
func compactPageAfterWindow(img *atlas.Image) {
	start := compactTestFrames()
	img.CompactPageForTesting(start)
	img.CompactPageForTesting(start + recent.Window)
}

// compactAfterWindow runs the compaction check as a page that stays as it is would see it over a
// whole window of frames.
func compactAfterWindow() {
	start := compactTestFrames()
	atlas.CompactPagesForTesting(start)
	atlas.CompactPagesForTesting(start + recent.Window)
}

// A page whose images mostly went is compacted: it shrinks, and the images left keep their pixels
// and stay usable.
func TestCompactPage(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		t.Run(format.String(), func(t *testing.T) {
			const n, w, h = 600, 30, 20
			imgs := compactTestImages(t, nil, format, n, w, h)
			oldW, oldH := imgs[0].BackendSizeForTesting()

			// Keep one image in 20.
			var kept []int
			for k, img := range imgs {
				if k%20 == 7 {
					kept = append(kept, k)
					continue
				}
				img.Deallocate()
			}
			defer func() {
				for _, k := range kept {
					imgs[k].Deallocate()
				}
			}()
			first := imgs[kept[0]]
			if tracked, nodes := first.BackendUsedAreaForTesting(); tracked != nodes {
				t.Fatalf("used area: tracked %d, the nodes cover %d", tracked, nodes)
			}

			compactPageAfterWindow(first)

			newW, newH := first.BackendSizeForTesting()
			if newW*newH*2 > oldW*oldH {
				t.Errorf("page after compaction: %dx%d, want at most half of %dx%d", newW, newH, oldW, oldH)
			}
			if tracked, nodes := first.BackendUsedAreaForTesting(); tracked != nodes {
				t.Errorf("used area after compaction: tracked %d, the nodes cover %d", tracked, nodes)
			}
			for _, k := range kept {
				if !imgs[k].SharesBackendForTesting(first) {
					t.Errorf("image %d left the page", k)
				}
				checkCompactTestImage(t, imgs[k], format, k, w, h)
			}

			// The images can still be drawn from, freed, and their places reused.
			dst := atlas.NewImageWithFormat(w, h, atlas.ImageTypeRegular, format)
			defer dst.Deallocate()
			vs := quadVertices(w, h, 0, 0, 1)
			dr := image.Rect(0, 0, w, h)
			dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{imgs[kept[1]]}, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{dr}, atlas.NearestFilterShader(), nil)
			checkCompactTestImage(t, dst, format, kept[1], w, h)

			imgs[kept[2]].Deallocate()
			kept = append(kept[:2], kept[3:]...)
			more := compactTestImages(t, first, format, 3, w, h)
			for k, img := range more {
				defer img.Deallocate()
				checkCompactTestImage(t, img, format, k, w, h)
			}
			for _, k := range kept {
				checkCompactTestImage(t, imgs[k], format, k, w, h)
			}
		})
	}
}

// A page is not compacted while its images use a quarter of it or more, nor before it has been
// mostly empty for a whole window.
func TestCompactPageNotEarly(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	const n, w, h = 600, 30, 20
	format := graphicsdriver.PixelFormatRGBA8
	imgs := compactTestImages(t, nil, format, n, w, h)
	defer func() {
		for _, img := range imgs {
			if img != nil {
				img.Deallocate()
			}
		}
	}()
	// imgs[1] stays to the end, so the page can be looked at through it.
	used := func() int64 {
		u, _ := imgs[1].BackendUsedAreaForTesting()
		return u
	}

	oldW, oldH := imgs[1].BackendSizeForTesting()
	area := int64(oldW) * int64(oldH)
	if used()*4 < area {
		t.Fatalf("page %dx%d: used %d before any image went, want a quarter or more", oldW, oldH, used())
	}

	// Free images while a quarter of the page or more stays used: the page stays.
	before := used()
	imgs[0].Deallocate()
	imgs[0] = nil
	each := before - used()
	freed := 1
	for k := 2; k < n && (used()-each)*4 >= area; k += 2 {
		imgs[k].Deallocate()
		imgs[k] = nil
		freed++
	}
	if used()*4 < area {
		t.Fatalf("page %dx%d: used %d after %d images went, want a quarter or more", oldW, oldH, used(), freed)
	}
	compactPageAfterWindow(imgs[1])
	if gotW, gotH := imgs[1].BackendSizeForTesting(); gotW != oldW || gotH != oldH {
		t.Errorf("page used %d of %dx%d after a window: %dx%d, want %dx%d", used(), oldW, oldH, gotW, gotH, oldW, oldH)
	}

	// Free most: the page stays until a window passes.
	for k, img := range imgs {
		if img != nil && k%20 != 1 {
			img.Deallocate()
			imgs[k] = nil
		}
	}
	if used()*4 >= area {
		t.Fatalf("page %dx%d: used %d after most images went, want less than a quarter", oldW, oldH, used())
	}
	start := compactTestFrames()
	imgs[1].CompactPageForTesting(start)
	imgs[1].CompactPageForTesting(start + recent.Window - 1)
	if gotW, gotH := imgs[1].BackendSizeForTesting(); gotW != oldW || gotH != oldH {
		t.Errorf("page mostly empty for less than a window: %dx%d, want %dx%d", gotW, gotH, oldW, oldH)
	}
	imgs[1].CompactPageForTesting(start + recent.Window)
	if gotW, gotH := imgs[1].BackendSizeForTesting(); gotW*gotH*2 > oldW*oldH {
		t.Errorf("page mostly empty for a window: %dx%d, want it compacted", gotW, gotH)
	}
	for k, img := range imgs {
		if img != nil {
			checkCompactTestImage(t, img, format, k, w, h)
		}
	}

	// A page at its minimum size is never compacted, however empty.
	for k, img := range imgs {
		if img != nil && k != 1 {
			img.Deallocate()
			imgs[k] = nil
		}
	}
	compactPageAfterWindow(imgs[1])
	compactPageAfterWindow(imgs[1])
	if gotW, gotH := imgs[1].BackendSizeForTesting(); gotW*gotH < 256*256 {
		t.Errorf("page: %dx%d, want at least the minimum 256x256", gotW, gotH)
	}
	checkCompactTestImage(t, imgs[1], format, 1, w, h)
}

func TestConsolidateSparsePages(t *testing.T) {
	// The maximum size stays as it is: a page remembers the maximum it was made with, and the
	// pages compaction makes here outlive this test, holding the images that do.
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		t.Run(format.String(), func(t *testing.T) {
			const w, h = 250, 250
			bpp := format.BytesPerPixel()
			var imgs []*atlas.Image
			pageCount := func() int {
				var reps []*atlas.Image
			next:
				for _, img := range imgs {
					if img == nil {
						continue
					}
					for _, r := range reps {
						if img.SharesBackendForTesting(r) {
							continue next
						}
					}
					reps = append(reps, img)
				}
				return len(reps)
			}
			// Three pages of their own, with four 250x250 images on each.
			const pages, perPage = 3, 4
			for k := range pages * perPage {
				img := atlas.NewImageWithFormat(w, h, atlas.ImageTypeRegular, format)
				if k%perPage == 0 {
					img.AllocateOnNewSourcePageForTesting()
				} else {
					img.AllocateOnBackendOfForTesting(imgs[k-k%perPage])
				}
				pix := make([]byte, bpp*w*h)
				for i := range pix {
					pix[i] = compactTestPixel(k, i)
				}
				img.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))
				imgs = append(imgs, img)
			}
			defer func() {
				for _, img := range imgs {
					if img != nil {
						img.Deallocate()
					}
				}
			}()

			beforePages := pageCount()
			if beforePages < 3 {
				t.Fatalf("expected at least 3 pages before consolidation, got %d", beforePages)
			}
			beforeMem := atlas.TotalGPUImageMemoryUsageInBytes()

			// Free all but one image of each page, so the images left fit on fewer pages.
			for k, img := range imgs {
				if k%perPage != 0 {
					img.Deallocate()
					imgs[k] = nil
				}
			}

			compactAfterWindow()

			if after := pageCount(); after >= beforePages {
				t.Fatalf("expected sparse pages to consolidate: before=%d after=%d", beforePages, after)
			}
			if afterMem := atlas.TotalGPUImageMemoryUsageInBytes(); afterMem >= beforeMem {
				t.Fatalf("GPU memory did not drop: before=%d after=%d", beforeMem, afterMem)
			}
			for k, img := range imgs {
				if img != nil {
					checkCompactTestImage(t, img, format, k, w, h)
				}
			}
		})
	}
}

// TestConsolidatePagesZeroAlloc verifies that steady-state consolidatePages allocates nothing
// across all 4 (source, format) page groups while leaving no *backend pointers pinned.
func TestConsolidatePagesZeroAlloc(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	// Create 2 pages in each (source, format) group so consolidatePages populates, sorts, and
	// inspects multiple groups without draining them (each page has >50% used area or hasn't
	// reached recent.Window yet).
	const side = 200 // 201*201 = 40401 > 256*256/2 = 32768 (not sparse)
	var imgs []*atlas.Image
	defer func() {
		for _, img := range imgs {
			img.Deallocate()
		}
	}()
	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		for range 2 {
			img := atlas.NewImageWithFormat(side, side, atlas.ImageTypeRegular, format)
			img.AllocateOnNewSourcePageForTesting()
			imgs = append(imgs, img)
		}
	}

	now := compactTestFrames()
	// Warm up backing capacity of scratch slices once.
	atlas.CompactPagesForTesting(now)

	allocs := testing.AllocsPerRun(100, func() {
		atlas.CompactPagesForTesting(now)
	})
	if allocs != 0 {
		t.Fatalf("CompactPagesForTesting (consolidatePages steady-state) allocated %.2f times/op, want 0", allocs)
	}
}

func BenchmarkConsolidatePages(b *testing.B) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	const side = 200
	var imgs []*atlas.Image
	defer func() {
		for _, img := range imgs {
			img.Deallocate()
		}
	}()
	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		for range 3 {
			img := atlas.NewImageWithFormat(side, side, atlas.ImageTypeRegular, format)
			img.AllocateOnNewSourcePageForTesting()
			imgs = append(imgs, img)
		}
	}

	now := compactTestFrames()
	atlas.CompactPagesForTesting(now)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		atlas.CompactPagesForTesting(now)
	}
}

// TestConsolidateSparsePagesPreservesBufferedWrites ensures that buffered WritePixels pending
// on a source page are flushed before enqueueBlitRegions copies them to a sibling page.
func TestConsolidateSparsePagesPreservesBufferedWrites(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	const w, h = 100, 100
	format := graphicsdriver.PixelFormatRGBA8
	bpp := format.BytesPerPixel()

	p0 := atlas.NewImageWithFormat(w, h, atlas.ImageTypeRegular, format)
	defer p0.Deallocate()
	p0.AllocateOnNewSourcePageForTesting()

	p1 := atlas.NewImageWithFormat(w, h, atlas.ImageTypeRegular, format)
	defer p1.Deallocate()
	p1.AllocateOnNewSourcePageForTesting()

	// Write pixels WITHOUT flushing/reading before consolidation so writes remain buffered.
	pix0 := make([]byte, bpp*w*h)
	pix1 := make([]byte, bpp*w*h)
	for i := range pix0 {
		pix0[i] = compactTestPixel(3, i)
		pix1[i] = compactTestPixel(7, i)
	}
	p0.WritePixels(render.GraphicsDriver(), pix0, image.Rect(0, 0, w, h))
	p1.WritePixels(render.GraphicsDriver(), pix1, image.Rect(0, 0, w, h))

	if p0.SharesBackendForTesting(p1) {
		t.Fatal("p0 and p1 unexpectedly share a backend before consolidation")
	}

	compactAfterWindow()

	if !p0.SharesBackendForTesting(p1) {
		t.Fatal("expected sparse p0 and p1 to consolidate onto one page")
	}
	checkCompactTestImage(t, p0, format, 3, w, h)
	checkCompactTestImage(t, p1, format, 7, w, h)
}

// TestConsolidatePagesClearsFullBackingCapacity verifies that after consolidatePages shrinks
// len(consolidateTargets) across iterations as pages are drained, zero non-nil *backend pointers
// remain anywhere in [0:cap] (including [len:cap]) of consolidateGroups, consolidateRemoved, or
// consolidateTargets.
func TestConsolidatePagesClearsFullBackingCapacity(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	// Create 4 sparse 256x256 pages each holding one 100x100 image (all 4 fit on a single page).
	// During consolidation, consolidateTargets shrinks across iterations (e.g. len 3 -> 2 -> 1
	// while cap >= 3), exercising [len:cap] clearing.
	const numPages = 4
	imgs := make([]*atlas.Image, numPages)
	for i := range imgs {
		img := atlas.NewImageWithFormat(100, 100, atlas.ImageTypeRegular, graphicsdriver.PixelFormatRGBA8)
		img.AllocateOnNewSourcePageForTesting()
		imgs[i] = img
	}
	defer func() {
		for _, img := range imgs {
			img.Deallocate()
		}
	}()

	compactAfterWindow()

	groups, removed, targets, targetCap := atlas.ConsolidateScratchRetainedPointersForTesting()
	if targetCap < numPages-1 {
		t.Fatalf("consolidateTargets cap = %d, want >= %d to exercise [len:cap] clearing", targetCap, numPages-1)
	}
	if groups != 0 || removed != 0 || targets != 0 {
		t.Fatalf("consolidatePages left non-nil *backend pointers in backing capacity: groups=%d removed=%d targets=%d", groups, removed, targets)
	}
}

func TestEndFrameIfInFrameBeforeDrainDisposals(t *testing.T) {
	drv := render.GraphicsDriver()
	if err := atlas.EndFrameIfInFrame(drv); err != nil {
		t.Fatalf("first EndFrameIfInFrame: %v", err)
	}
	defer func() {
		if err := atlas.BeginFrame(drv); err != nil {
			t.Fatalf("restore BeginFrame: %v", err)
		}
	}()
	if err := atlas.EndFrameIfInFrame(drv); err != nil {
		t.Fatalf("second EndFrameIfInFrame (outside frame): %v", err)
	}
	if err := atlas.DrainDisposals(drv); err != nil {
		t.Fatalf("DrainDisposals after EndFrameIfInFrame: %v", err)
	}
}

// Regression test for B1: drainPageInto must not reset dst.lowSince so atlas.Trim compacts
// an oversized surviving dst page immediately after absorbing a sparse src page when dst
// remains below 25% utilization.
func TestTrimCompactsOversizedDstAfterDrain(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()
	defer atlas.IsolateBackendsForTesting()()

	drv := render.GraphicsDriver()
	const dstW, dstH = 270, 100
	const srcW, srcH = 260, 100
	const format = graphicsdriver.PixelFormatRGBA8
	bpp := format.BytesPerPixel()

	// Build an oversized (>=1024x1024) destination page keeping one 270x100 image.
	dstKeep := atlas.NewImageWithFormat(dstW, dstH, atlas.ImageTypeRegular, format)
	defer dstKeep.Deallocate()
	dstKeep.AllocateOnNewSourcePageForTesting()
	dstPix := make([]byte, bpp*dstW*dstH)
	for i := range dstPix {
		dstPix[i] = compactTestPixel(11, i)
	}
	dstKeep.WritePixels(drv, dstPix, image.Rect(0, 0, dstW, dstH))

	fillers := make([]*atlas.Image, 12)
	for k := range fillers {
		img := atlas.NewImageWithFormat(250, 250, atlas.ImageTypeRegular, format)
		img.AllocateOnBackendOfForTesting(dstKeep)
		fillers[k] = img
	}
	oldW, oldH := dstKeep.BackendSizeForTesting()
	if oldW*oldH < 1024*1024 {
		t.Fatalf("dst page size = %dx%d, want >= 1024x1024", oldW, oldH)
	}
	for _, img := range fillers {
		img.Deallocate()
	}

	// Build a sparse 512x256 source page holding one 260x100 image (too wide for any 256x256
	// leftover page, and smaller usedArea than dstKeep so consolidatePages drains src into dst).
	srcKeep := atlas.NewImageWithFormat(srcW, srcH, atlas.ImageTypeRegular, format)
	defer srcKeep.Deallocate()
	srcKeep.AllocateOnNewSourcePageForTesting()
	srcPix := make([]byte, bpp*srcW*srcH)
	for i := range srcPix {
		srcPix[i] = compactTestPixel(23, i)
	}
	srcKeep.WritePixels(drv, srcPix, image.Rect(0, 0, srcW, srcH))
	if srcKeep.SharesBackendForTesting(dstKeep) {
		t.Fatal("srcKeep and dstKeep unexpectedly share a backend before Trim")
	}

	// Run Trim outside a frame, advancing the frame clock past recent.Window as render.Trim does.
	if err := atlas.EndFrameIfInFrame(drv); err != nil {
		t.Fatalf("EndFrameIfInFrame: %v", err)
	}
	reopened := false
	defer func() {
		if !reopened {
			if err := atlas.BeginFrame(drv); err != nil {
				t.Errorf("BeginFrame cleanup: %v", err)
			}
		}
	}()

	now := recent.AdvanceBy(2 * recent.Window)
	if err := atlas.Trim(drv, now); err != nil {
		t.Fatalf("atlas.Trim: %v", err)
	}

	if err := atlas.BeginFrame(drv); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	reopened = true

	if !srcKeep.SharesBackendForTesting(dstKeep) {
		t.Fatalf("srcKeep did not drain into dstKeep during Trim")
	}
	newW, newH := dstKeep.BackendSizeForTesting()
	if newW*newH*2 > oldW*oldH {
		t.Fatalf("surviving dst page was not compacted by Trim after absorbing src: got %dx%d, want at most half of %dx%d", newW, newH, oldW, oldH)
	}
	checkCompactTestImage(t, dstKeep, format, 11, dstW, dstH)
	checkCompactTestImage(t, srcKeep, format, 23, srcW, srcH)
}

// Unit test for B4: extending a page in backend.tryAlloc must reset lowSince and sparseSince so
// a freshly grown page is not compacted or drained on the immediately following frame.
func TestExtendPageResetsLowAndSparseSince(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()
	defer atlas.IsolateBackendsForTesting()()

	// Create a 512x512 page with low utilization (< 25%) and a sibling page so both lowSince and
	// sparseSince get armed.
	anchor := atlas.NewImage(30, 30, atlas.ImageTypeRegular)
	defer anchor.Deallocate()
	anchor.AllocateOnNewSourcePageForTesting()

	fillers := make([]*atlas.Image, 4)
	for k := range fillers {
		img := atlas.NewImage(200, 200, atlas.ImageTypeRegular)
		img.AllocateOnBackendOfForTesting(anchor)
		fillers[k] = img
	}
	wBefore, hBefore := anchor.BackendSizeForTesting()
	if wBefore*hBefore < 512*512 {
		t.Fatalf("anchor page size = %dx%d, want >= 512x512", wBefore, hBefore)
	}
	for _, img := range fillers {
		img.Deallocate()
	}

	sibling := atlas.NewImage(30, 30, atlas.ImageTypeRegular)
	defer sibling.Deallocate()
	sibling.AllocateOnNewSourcePageForTesting()

	start := compactTestFrames()
	atlas.CompactPagesForTesting(start)

	lowBefore, sparseBefore := anchor.BackendLowAndSparseSinceForTesting()
	if lowBefore == 0 || sparseBefore == 0 {
		t.Fatalf("expected non-zero timers before extension: lowSince=%d sparseSince=%d", lowBefore, sparseBefore)
	}

	// Force tryAlloc to extend anchor's page to a larger texture by allocating an image wider
	// than the current page (or filling until it grows).
	growers := make([]*atlas.Image, 0, 8)
	defer func() {
		for _, img := range growers {
			img.Deallocate()
		}
	}()
	for {
		img := atlas.NewImage(wBefore, 64, atlas.ImageTypeRegular)
		img.AllocateOnBackendOfForTesting(anchor)
		growers = append(growers, img)
		gw, gh := anchor.BackendSizeForTesting()
		if gw > wBefore || gh > hBefore {
			break
		}
		if len(growers) >= 16 {
			t.Fatalf("failed to grow anchor page beyond %dx%d", wBefore, hBefore)
		}
	}

	lowAfter, sparseAfter := anchor.BackendLowAndSparseSinceForTesting()
	if lowAfter != 0 || sparseAfter != 0 {
		t.Fatalf("timers not reset after page extension: lowSince=%d sparseSince=%d, want 0, 0", lowAfter, sparseAfter)
	}

	// Advancing to start+recent.Window must NOT compact the just-extended page.
	gw, gh := anchor.BackendSizeForTesting()
	anchor.CompactPageForTesting(start + recent.Window)
	if gotW, gotH := anchor.BackendSizeForTesting(); gotW != gw || gotH != gh {
		t.Fatalf("just-extended page compacted immediately: got %dx%d, want %dx%d", gotW, gotH, gw, gh)
	}
}

// Unit test for B5: atlas.Trim must shrink quadIndices AFTER compactPages so compaction-grown
// quadIndices are released and quadIndicesMax is reset to 0.
func TestTrimShrinksCompactionQuadIndices(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()
	defer atlas.IsolateBackendsForTesting()()

	drv := render.GraphicsDriver()

	// Create 550 small 16x16 images (> 512 = recent.ShrinkFactor * minRetainedQuads) on one page,
	// then grow the page to >= 1024x1024 with temporary fillers so compaction packs all 550 into
	// 512x512 via a 550-quad enqueueBlitRegions call.
	const keepCount = 550
	kept := make([]*atlas.Image, keepCount)
	for k := range kept {
		img := atlas.NewImage(16, 16, atlas.ImageTypeRegular)
		if k == 0 {
			img.AllocateOnNewSourcePageForTesting()
		} else {
			img.AllocateOnBackendOfForTesting(kept[0])
		}
		kept[k] = img
	}
	defer func() {
		for _, img := range kept {
			img.Deallocate()
		}
	}()

	var fillers []*atlas.Image
	for {
		w, h := kept[0].BackendSizeForTesting()
		if w*h >= 1024*1024 {
			break
		}
		img := atlas.NewImage(250, 250, atlas.ImageTypeRegular)
		img.AllocateOnBackendOfForTesting(kept[0])
		fillers = append(fillers, img)
	}
	oldW, oldH := kept[0].BackendSizeForTesting()
	for _, img := range fillers {
		img.Deallocate()
	}

	if err := atlas.EndFrameIfInFrame(drv); err != nil {
		t.Fatalf("EndFrameIfInFrame: %v", err)
	}
	reopened := false
	defer func() {
		if !reopened {
			if err := atlas.BeginFrame(drv); err != nil {
				t.Errorf("BeginFrame cleanup: %v", err)
			}
		}
	}()

	now := recent.AdvanceBy(3 * recent.Window)
	if err := atlas.Trim(drv, now); err != nil {
		t.Fatalf("atlas.Trim: %v", err)
	}

	capLen, maxCount := atlas.QuadIndicesStatsForTesting()

	if err := atlas.BeginFrame(drv); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	reopened = true

	newW, newH := kept[0].BackendSizeForTesting()
	if newW*newH*2 > oldW*oldH {
		t.Fatalf("page did not compact during Trim: got %dx%d, want at most half of %dx%d", newW, newH, oldW, oldH)
	}
	if capLen != 0 || maxCount != 0 {
		t.Fatalf("quadIndices not released after Trim compaction: cap=%d quadIndicesMax=%d, want 0, 0", capLen, maxCount)
	}
}
