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
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// A source page that starts small grows as images come, and keeps the pixels of the images it
// held, for RGBA8 and A8 pages alike.
func TestGrowSmallSourcePage(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		t.Run(format.String(), func(t *testing.T) {
			bpp := format.BytesPerPixel()
			// 120 images of 30x30 and their paddings take more than a 256x256 page.
			const n, w, h = 120, 30, 30
			pixel := func(k, x, y int) byte { return byte(k*31 + x*7 + y*3 + 1) }

			imgs := make([]*atlas.Image, n)
			for k := range imgs {
				img := atlas.NewImageWithFormat(w, h, atlas.ImageTypeRegular, format)
				defer img.Deallocate()
				// Use a page of the test's own: the pages earlier tests left might have room.
				if k == 0 {
					img.AllocateOnNewSourcePageForTesting()
				} else {
					img.AllocateOnBackendOfForTesting(imgs[0])
				}
				pix := make([]byte, bpp*w*h)
				for y := range h {
					for x := range w {
						for c := range bpp {
							pix[bpp*(y*w+x)+c] = pixel(k, x, y)
						}
					}
				}
				img.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))
				imgs[k] = img
			}

			if bw, bh := imgs[0].BackendSizeForTesting(); bw*bh <= 256*256 {
				t.Errorf("the first image's page is %dx%d, want it grown past 256x256", bw, bh)
			}
			if !imgs[0].SharesBackendForTesting(imgs[n-1]) {
				t.Errorf("the first and the last image are on different pages, want the page grown")
			}

			for k, img := range imgs {
				got := make([]byte, bpp*w*h)
				if _, err := img.ReadPixels(render.GraphicsDriver(), got, image.Rect(0, 0, w, h)); err != nil {
					t.Fatal(err)
				}
				for y := range h {
					for x := range w {
						for c := range bpp {
							if g, want := got[bpp*(y*w+x)+c], pixel(k, x, y); g != want {
								t.Fatalf("image %d at (%d, %d)[%d]: got %d, want %d", k, x, y, c, g, want)
							}
						}
					}
				}
			}
		})
	}
}

// TestAllocateTwoPassPrefersSiblingFreeSpace verifies that allocate runs Pass 1 (AllocNoExtend)
// across all eligible pages before extending any page in Pass 2. When page 0 is full at 256x256
// and sibling page 1 has free space at 256x256, a new image must land on page 1 without growing
// page 0. Only once every eligible page lacks free space may Pass 2 extend a page.
func TestAllocateTwoPassPrefersSiblingFreeSpace(t *testing.T) {
	atlas.SetImageSizeForTesting(256, minDestinationImageSizeForTesting, maxImageSizeForTesting)
	defer atlas.ResetImageSizeForTesting()

	for _, format := range []graphicsdriver.PixelFormat{graphicsdriver.PixelFormatRGBA8, graphicsdriver.PixelFormatA8} {
		t.Run(format.String(), func(t *testing.T) {
			atlas.FlushDeferredForTesting()

			bpp := format.BytesPerPixel()
			const side = 120 // 120 + 1px padding = 121; 4 images fill a 256x256 page (2x2), 5th cannot fit without extending.
			makePix := func(tag byte) []byte {
				p := make([]byte, bpp*side*side)
				for i := range p {
					p[i] = tag + byte(i%17)
				}
				return p
			}

			// Page 0: allocate 4 images of 120x120 so page 0 stays 256x256 and has no room for a 5th.
			p0 := make([]*atlas.Image, 4)
			for k := range p0 {
				img := atlas.NewImageWithFormat(side, side, atlas.ImageTypeRegular, format)
				defer img.Deallocate()
				if k == 0 {
					img.AllocateOnNewSourcePageForTesting()
				} else {
					img.AllocateOnBackendOfForTesting(p0[0])
				}
				img.WritePixels(render.GraphicsDriver(), makePix(byte(10+k)), image.Rect(0, 0, side, side))
				p0[k] = img
			}
			if bw, bh := p0[0].BackendSizeForTesting(); bw != 256 || bh != 256 {
				t.Fatalf("page 0 initial size = %dx%d, want 256x256", bw, bh)
			}

			// Page 1: sibling page with 1 image of 120x120 (3 free slots remaining at 256x256).
			p1Anchor := atlas.NewImageWithFormat(side, side, atlas.ImageTypeRegular, format)
			defer p1Anchor.Deallocate()
			p1Anchor.AllocateOnNewSourcePageForTesting()
			p1Anchor.WritePixels(render.GraphicsDriver(), makePix(40), image.Rect(0, 0, side, side))
			if bw, bh := p1Anchor.BackendSizeForTesting(); bw != 256 || bh != 256 {
				t.Fatalf("page 1 initial size = %dx%d, want 256x256", bw, bh)
			}
			if p0[0].SharesBackendForTesting(p1Anchor) {
				t.Fatal("page 0 and page 1 unexpectedly share a backend")
			}

			// Allocation across {page 0, page 1}: Pass 1 must place these 3 images into page 1's free
			// space without extending page 0 (which precedes page 1 in theBackends).
			p1Rest := make([]*atlas.Image, 3)
			for k := range p1Rest {
				img := atlas.NewImageWithFormat(side, side, atlas.ImageTypeRegular, format)
				defer img.Deallocate()
				img.AllocateOnBackendsOfForTesting(p0[0], p1Anchor)
				img.WritePixels(render.GraphicsDriver(), makePix(byte(50+k)), image.Rect(0, 0, side, side))
				p1Rest[k] = img
				if bw, bh := p0[0].BackendSizeForTesting(); bw != 256 || bh != 256 {
					t.Fatalf("after alloc %d: page 0 grew to %dx%d despite free space on sibling page 1", k, bw, bh)
				}
				if !img.SharesBackendForTesting(p1Anchor) {
					t.Fatalf("after alloc %d: image did not land on sibling page 1", k)
				}
			}
			if bw, bh := p1Anchor.BackendSizeForTesting(); bw != 256 || bh != 256 {
				t.Fatalf("page 1 grew to %dx%d, want 256x256", bw, bh)
			}

			// Verify usedArea bookkeeping registered every image exactly once.
			if tracked, nodes := p0[0].BackendUsedAreaForTesting(); tracked != nodes {
				t.Errorf("page 0 usedArea mismatch: tracked=%d nodes=%d", tracked, nodes)
			}
			if tracked, nodes := p1Anchor.BackendUsedAreaForTesting(); tracked != nodes {
				t.Errorf("page 1 usedArea mismatch: tracked=%d nodes=%d", tracked, nodes)
			}

			// Now both page 0 and page 1 are full at 256x256: Pass 2 must extend page 0.
			overflow := atlas.NewImageWithFormat(side, side, atlas.ImageTypeRegular, format)
			defer overflow.Deallocate()
			overflow.AllocateOnBackendsOfForTesting(p0[0], p1Anchor)
			overflow.WritePixels(render.GraphicsDriver(), makePix(90), image.Rect(0, 0, side, side))
			if bw, bh := p0[0].BackendSizeForTesting(); bw*bh <= 256*256 {
				t.Errorf("after both pages filled: page 0 size = %dx%d, want grown past 256x256", bw, bh)
			}
			if !overflow.SharesBackendForTesting(p0[0]) {
				t.Errorf("overflow image did not land on extended page 0")
			}
			if tracked, nodes := p0[0].BackendUsedAreaForTesting(); tracked != nodes {
				t.Errorf("page 0 usedArea mismatch after extend: tracked=%d nodes=%d", tracked, nodes)
			}

			// Verify all pixels across both pages survived intact.
			checkPix := func(name string, img *atlas.Image, tag byte) {
				t.Helper()
				want := makePix(tag)
				got := make([]byte, len(want))
				if _, err := img.ReadPixels(render.GraphicsDriver(), got, image.Rect(0, 0, side, side)); err != nil {
					t.Fatalf("%s ReadPixels: %v", name, err)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("%s byte %d = %d, want %d", name, i, got[i], want[i])
					}
				}
			}
			for k, img := range p0 {
				checkPix("p0", img, byte(10+k))
			}
			checkPix("p1Anchor", p1Anchor, 40)
			for k, img := range p1Rest {
				checkPix("p1Rest", img, byte(50+k))
			}
			checkPix("overflow", overflow, 90)
		})
	}
}
