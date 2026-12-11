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
	"cmp"
	"fmt"
	"image"
	"slices"

	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/packing"
	"github.com/ironpark/ggfx/internal/recent"
)

// A page grows as images come, but gives its room back only once all of them have gone. A page
// whose images use less than 1/compactUsageDivisor of it for recent.Window frames on end is
// compacted: its images are copied, packed anew, to a page of their own size, which must be at
// most 1/compactShrinkDivisor of the old one, and the old page is disposed of.
//
// Pages are compacted only at the start of a frame, before anything is drawn in it, so no image is
// in the middle of being drawn from or into. A page compacted moves no image to another page: the
// backend keeps its images, with a new texture and new places on it.
const (
	compactUsageDivisor     = 4
	compactShrinkDivisor    = 2
	consolidateUsageDivisor = 2
)

// addImage records that i was put on the page b.
func (b *backend) addImage(i *imageImpl) {
	i.pageIndex = len(b.images)
	b.images = append(b.images, i)
	r := i.node.Region()
	b.usedArea += int64(r.Dx()) * int64(r.Dy())
}

// removeImage records that i left the page b.
func (b *backend) removeImage(i *imageImpl) {
	k := i.pageIndex
	if k >= len(b.images) || b.images[k] != i {
		return
	}
	last := len(b.images) - 1
	b.images[k] = b.images[last]
	b.images[k].pageIndex = k
	b.images[last] = nil
	b.images = b.images[:last]
	r := i.node.Region()
	b.usedArea -= int64(r.Dx()) * int64(r.Dy())
}

// minPageSize returns the width and height a source or a destination page starts at.
func minPageSize(source bool) int {
	if source {
		return minSourceSize
	}
	return minDestinationSize
}

// initialPageSize returns the size a new page starts at to hold an image of w x h pixels, its
// padding included: the minimum size, doubled until the image fits. It reports false if the image
// does not fit a page of maxPageSize.
func initialPageSize(source bool, w, h int) (width, height int, ok bool) {
	pageMax := maxPageSize()
	minSize := min(minPageSize(source), pageMax)
	width, height = minSize, minSize
	for w > width {
		if width >= pageMax {
			return 0, 0, false
		}
		width *= 2
	}
	for h > height {
		if height >= pageMax {
			return 0, 0, false
		}
		height *= 2
	}
	return width, height, true
}

// compactPages consolidates sparse sibling pages and compacts any remaining pages that have been
// mostly empty since recent.Window frames before now. It must be called with backendsM locked,
// between the frame's start and its first draw.
func compactPages(now int64) {
	consolidatePages(now)
	// compact changes no backend's place in theBackends.
	for _, b := range theBackends {
		// A failed page keeps its images where they are (see backend.failed).
		if b.page == nil || b.backendImage == nil || b.screen || b.failed() {
			continue
		}
		area := int64(b.width) * int64(b.height)
		minSize := int64(min(minPageSize(b.source), maxPageSize()))
		if b.usedArea*compactUsageDivisor >= area || area <= minSize*minSize {
			b.lowSince = 0
			continue
		}
		if b.lowSince == 0 {
			b.lowSince = now
			continue
		}
		if now-b.lowSince < recent.Window {
			continue
		}
		// Whether or not the page is compacted, look at it again only a window later.
		b.lowSince = now
		b.compact()
	}
}

// Scratch storage for consolidatePages, guarded by backendsM.
// Elements are cleared before returning so no *backend pointer stays pinned for GC.
var (
	consolidateGroups  [4][]*backend
	consolidateRemoved []*backend
	consolidateTargets []*backend
)

func pageGroupIndex(source bool, format graphicsdriver.PixelFormat) int {
	idx := 0
	if source {
		idx |= 1
	}
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		// bit 1 = 0
	case graphicsdriver.PixelFormatA8:
		idx |= 2
	default:
		panic(fmt.Sprintf("atlas: unknown pixel format %d", format))
	}
	return idx
}

// consolidatePages merges sparse atlas pages of the same (source, format) group into sibling
// pages that already have free space, disposing emptied GPU textures without growing any sibling.
// It must be called with backendsM locked, between the frame's start and its first draw.
func consolidatePages(now int64) {
	defer func() {
		for g := range consolidateGroups {
			clear(consolidateGroups[g][:cap(consolidateGroups[g])])
			consolidateGroups[g] = consolidateGroups[g][:0]
		}
		clear(consolidateRemoved[:cap(consolidateRemoved)])
		consolidateRemoved = consolidateRemoved[:0]
		clear(consolidateTargets[:cap(consolidateTargets)])
		consolidateTargets = consolidateTargets[:0]
	}()

	hasAny := false
	for _, b := range theBackends {
		// A failed page neither gives nor takes images (see backend.failed).
		if b.page == nil || b.backendImage == nil || b.screen || b.failed() {
			continue
		}
		g := pageGroupIndex(b.source, b.format)
		consolidateGroups[g] = append(consolidateGroups[g], b)
		hasAny = true
	}
	if !hasAny {
		return
	}

	for g := range consolidateGroups {
		pages := consolidateGroups[g]
		if len(pages) == 0 {
			continue
		}
		if len(pages) < 2 {
			pages[0].sparseSince = 0
			continue
		}
		for _, b := range pages {
			area := int64(b.width) * int64(b.height)
			if b.usedArea*consolidateUsageDivisor < area {
				if b.sparseSince == 0 {
					b.sparseSince = now
				}
			} else {
				b.sparseSince = 0
			}
		}
		// Try draining the sparsest pages first so the fewest images are moved.
		slices.SortFunc(pages, func(a, b *backend) int {
			return cmp.Compare(a.usedArea, b.usedArea)
		})
		for i, src := range pages {
			if slices.Contains(consolidateRemoved, src) || len(src.images) == 0 {
				continue
			}
			if src.sparseSince == 0 || now-src.sparseSince < recent.Window {
				continue
			}
			targets := consolidateTargets[:0]
			for j, dst := range pages {
				if j == i || slices.Contains(consolidateRemoved, dst) || dst.backendImage == nil || dst.page == nil {
					continue
				}
				if dst.page.Overhang() != src.page.Overhang() {
					continue
				}
				targets = append(targets, dst)
			}
			consolidateTargets = targets
			if len(targets) == 0 {
				continue
			}
			if drainPageInto(src, targets) {
				consolidateRemoved = append(consolidateRemoved, src)
			} else {
				src.sparseSince = now
			}
		}
	}

	if len(consolidateRemoved) == 0 {
		return
	}
	theBackends = slices.DeleteFunc(theBackends, func(b *backend) bool {
		return slices.Contains(consolidateRemoved, b)
	})
}

// drainPageInto tries to relocate every image on src into existing free space on targets without
// extending any target page. On success it copies all pixels, updates image ownership, disposes
// src's GPU texture, and returns true; on failure it rolls back all tentative allocations.
func drainPageInto(src *backend, targets []*backend) bool {
	imgs := slices.Clone(src.images)
	slices.SortFunc(imgs, func(a, b *imageImpl) int {
		ra, rb := a.node.Region(), b.node.Region()
		return cmp.Or(
			cmp.Compare(rb.Dy(), ra.Dy()),
			cmp.Compare(rb.Dx(), ra.Dx()),
			cmp.Compare(ra.Min.Y, rb.Min.Y),
			cmp.Compare(ra.Min.X, rb.Min.X),
		)
	})

	type placement struct {
		img  *imageImpl
		dst  *backend
		node *packing.Node
	}
	placed := make([]placement, 0, len(imgs))
	for _, img := range imgs {
		r := img.node.Region()
		var chosenDst *backend
		var chosenNode *packing.Node
		for _, dst := range targets {
			if n := dst.page.AllocNoExtend(r.Dx(), r.Dy()); n != nil {
				chosenDst = dst
				chosenNode = n
				break
			}
		}
		if chosenNode == nil {
			for _, pl := range placed {
				pl.dst.page.Free(pl.node)
			}
			return false
		}
		placed = append(placed, placement{img: img, dst: chosenDst, node: chosenNode})
	}

	// Copy images grouped by destination page in one batched draw per destination.
	var regions []blitRegion
	for _, dst := range targets {
		regions = regions[:0]
		for _, pl := range placed {
			if pl.dst != dst {
				continue
			}
			regions = append(regions, blitRegion{
				src: pl.img.node.Region().Min,
				dst: pl.node.Region().Min,
				w:   pl.img.width,
				h:   pl.img.height,
			})
		}
		if len(regions) > 0 {
			enqueueBlitRegions(dst.backendImage, src.backendImage, regions)
		}
	}

	for _, pl := range placed {
		pl.img.backend = pl.dst
		pl.img.node = pl.node
		pl.dst.addImage(pl.img)
		pl.dst.lowSince = 0
		pl.dst.sparseSince = 0
	}
	src.images = nil
	src.usedArea = 0
	src.backendImage.Dispose()
	src.backendImage = nil
	return true
}

// compact packs b's images anew on a page of their own size, if that is at most
// 1/compactShrinkDivisor of b's, and copies them there; otherwise it leaves b as it is.
func (b *backend) compact() {
	imgs := slices.Clone(b.images)
	// Pack the tallest first, then the widest; break ties by the places on the old page, so that
	// the order does not depend on the order the images came in.
	slices.SortFunc(imgs, func(a, b *imageImpl) int {
		ra, rb := a.node.Region(), b.node.Region()
		return cmp.Or(
			cmp.Compare(rb.Dy(), ra.Dy()),
			cmp.Compare(rb.Dx(), ra.Dx()),
			cmp.Compare(ra.Min.Y, rb.Min.Y),
			cmp.Compare(ra.Min.X, rb.Min.X),
		)
	})

	// Start as allocate does for the first image, at the minimum size grown to fit the largest.
	var maxW, maxH int
	for _, i := range imgs {
		r := i.node.Region()
		maxW, maxH = max(maxW, r.Dx()), max(maxH, r.Dy())
	}
	width, height, ok := initialPageSize(b.source, maxW, maxH)
	if !ok {
		return
	}
	// The new page has the old one's overhang: the padding of the images on it.
	page := packing.NewPage(width, height, maxPageSize(), b.page.Overhang())
	nodes := make([]*packing.Node, len(imgs))
	for k, i := range imgs {
		r := i.node.Region()
		n := page.Alloc(r.Dx(), r.Dy())
		if n == nil {
			return
		}
		nodes[k] = n
	}
	newW, newH := page.Size()
	if int64(newW)*int64(newH)*compactShrinkDivisor > int64(b.width)*int64(b.height) {
		return
	}

	newImg := graphicscommand.NewImageWithFormat(newW, newH, b.format, "")
	clearImage(newImg, image.Rect(0, 0, newW, newH))

	// Copy every image, without its padding, which the new page has cleared, in one draw.
	regions := make([]blitRegion, len(imgs))
	for k, i := range imgs {
		regions[k] = blitRegion{
			src: i.node.Region().Min,
			dst: nodes[k].Region().Min,
			w:   i.width,
			h:   i.height,
		}
	}
	enqueueBlitRegions(newImg, b.backendImage, regions)

	b.backendImage.Dispose()
	b.backendImage = newImg
	b.page = page
	b.width = newW
	b.height = newH
	for k, i := range imgs {
		i.node = nodes[k]
	}
	// The images keep their places in b.images, which imgs is a sorted copy of.
}
