// Copyright 2018 The Ebiten Authors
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
	"errors"
	"fmt"
	"image"
	"math"
	"math/bits"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/debug"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/packing"
	"github.com/ironpark/ggfx/internal/recent"
)

var (
	minSourceSize      = 0
	minDestinationSize = 0
	maxSize            = 0

	// a8Supported reports whether the driver makes PixelFormatA8 images. It is set at the first
	// BeginFrame. Where it is false, an A8 image is put on an RGBA8 backend, and its pixels are
	// expanded and extracted on the CPU.
	a8Supported = false
)

// baseCountToPutOnSourceBackend represents the base time duration when the image can be put onto an atlas.
// Actual time duration is increased in an exponential way for each usage as a rendering target.
const baseCountToPutOnSourceBackend = 10

func putImagesOnSourceBackend() {
	// The counter usedAsDestinationCount is updated at most once per frame (#2676).
	imagesUsedAsDestination.forEach(func(i *Image) {
		// i.backend can be nil after deallocate is called.
		if i.backend == nil {
			i.usedAsDestinationCount = 0
			return
		}
		// This counter is not updated when the backend is created in this frame.
		if !i.backendCreatedInThisFrame && i.usedAsDestinationCount < math.MaxInt {
			i.usedAsDestinationCount++
		}
		i.backendCreatedInThisFrame = false
	})
	imagesUsedAsDestination.clear()

	imagesToPutOnSourceBackend.forEach(func(i *Image) {
		// i.backend can be nil after deallocate is called.
		if i.backend == nil {
			i.usedAsSourceCount = 0
			return
		}
		if i.usedAsSourceCount < math.MaxInt {
			i.usedAsSourceCount++
		}
		if i.usedAsSourceCount >= baseCountToPutOnSourceBackend*(1<<uint(min(i.usedAsDestinationCount, 31))) {
			i.putOnSourceBackend()
			i.usedAsSourceCount = 0
		}
	})
	imagesToPutOnSourceBackend.clear()
}

// backend is a big texture atlas that can have multiple images.
// backend is a texture in GPU.
type backend struct {
	width  int
	height int

	// backendImage is an implementation backendImage stored in the GPU.
	backendImage *graphicscommand.Image

	// page is an atlas map. Each part is called a node.
	// If page is nil, the backend's image is isolated and not on an atlas.
	page *packing.Page

	// screen indicates whether this backend is used as a screen image or not.
	screen bool

	// surface is the presentation target of a screen backend, and nil otherwise.
	surface graphicsdriver.Surface

	// source reports whether this backend is mainly used a rendering source, but this is not 100%.
	//
	// If a non-source (destination) image is used as a source many times,
	// the image's backend might be turned into a source backend to optimize draw calls.
	//
	// source is always false when the image type is not ImageTypeRegular.
	source bool

	// format is the format of backendImage. Only images whose backend format is the same share a
	// page.
	format graphicsdriver.PixelFormat

	// hasDepth reports whether backendImage has an attached 32-bit float depth buffer.
	hasDepth bool

	// sourceInThisFrame reports whether this backend is used as a source in this frame.
	// sourceInThisFrame is reset every frame.
	sourceInThisFrame bool

	// images are the images on the page, and usedArea the pixels their nodes cover, for a page.
	images   []*imageImpl
	usedArea int64

	// lowSince is the frame since which the page has been mostly empty, or 0 (see compactPages).
	lowSince int64

	// sparseSince is the frame since which the page has been under half full among multiple pages
	// of the same kind, or 0 (see consolidatePages).
	sparseSince int64
}

// failed reports whether b's texture failed: the driver rejected or rolled back its creation, or
// its content was lost because a copy or write the atlas relies on did not take effect (see
// graphicscommand.Image.IsInvalidated). A failed backend never recovers, as its images' pixels are
// gone and the atlas has no other copy of them:
//   - nothing new is put on it, so new images go to a fresh page (see allocatePlacement);
//   - no image is moved off or within it, which would make a lost image look valid with blank
//     pixels; the images stay, report IsInvalidated, and a draw, write or read using them is
//     skipped with an error the flush (or ReadPixels) returns, until they are deallocated, and the
//     backend with the last of them.
func (b *backend) failed() bool {
	return b.backendImage != nil && b.backendImage.IsInvalidated()
}

// sharesLiveTexture reports whether i and src are on one live backend texture, which a draw from
// src to i must not be. Images on a failed backend are exempt: they are never moved apart (see
// backend.failed), and a draw between them is skipped with an error anyway.
func sharesLiveTexture(i, src *Image) bool {
	return i.backend.backendImage == src.backend.backendImage && !i.backend.failed()
}

func (b *backend) tryAlloc(width, height int) (*packing.Node, bool) {
	if b.page == nil {
		return nil, false
	}
	n := b.page.Alloc(width, height)
	if n == nil {
		// The page can't be extended anymore. Return as failure.
		return nil, false
	}

	pageW, pageH := b.page.Size()
	if w, h := b.backendImage.InternalSize(); pageW <= w && pageH <= h {
		return n, true
	}

	// Extend the image. A page is never a screen. Should the new texture or the copy to it fail,
	// the page fails with it (see backend.failed): its images are lost, and say so.
	newImg := graphicscommand.NewImageWithFormat(pageW, pageH, b.format, "")
	clearImage(newImg, image.Rect(0, 0, pageW, pageH))
	src := b.backendImage
	sw, sh := src.InternalSize()
	enqueueBlitRegion(newImg, src, blitRegion{
		src: image.Point{},
		dst: image.Point{},
		w:   sw,
		h:   sh,
	})
	src.Dispose()
	b.backendImage = newImg
	b.width = pageW
	b.height = pageH
	b.lowSince = 0
	b.sparseSince = 0

	return n, true
}

// blitRegion describes a single rectangular pixel copy from src to dst of size w x h.
type blitRegion struct {
	src image.Point
	dst image.Point
	w   int
	h   int
}

// enqueueBlitRegion copies a single rectangle from src to dst via BlendCopy with
// NearestFilterShader. graphicscommand.(*Image).DrawTriangles flushes buffered WritePixels on
// both src and dst prior to the draw and records region hazards on both.
//
// The copy moves images the atlas has already recorded at their new place, so it is enqueued with
// DrawTrianglesOrInvalidate: if it does not take effect, dst fails (see backend.failed) instead of
// holding blank images that look valid.
func enqueueBlitRegion(dst, src *graphicscommand.Image, r blitRegion) {
	if r.w <= 0 || r.h <= 0 {
		return
	}
	if dst == src {
		panic("atlas: enqueueBlitRegion: dst and src must be different")
	}
	if dst.Format() != src.Format() {
		panic(fmt.Sprintf("atlas: enqueueBlitRegion: format mismatch (%s -> %s)", src.Format(), dst.Format()))
	}
	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(
		vs[:],
		float32(r.dst.X), float32(r.dst.Y), float32(r.dst.X+r.w), float32(r.dst.Y+r.h),
		float32(r.src.X), float32(r.src.Y), float32(r.src.X+r.w), float32(r.src.Y+r.h),
		1, 1, 1, 1,
	)
	dr := image.Rect(r.dst.X, r.dst.Y, r.dst.X+r.w, r.dst.Y+r.h)
	sr := image.Rect(r.src.X, r.src.Y, r.src.X+r.w, r.src.Y+r.h)
	dst.DrawTrianglesOrInvalidate(
		[graphics.ShaderSrcImageCount]*graphicscommand.Image{src},
		vs[:],
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		dr,
		[graphics.ShaderSrcImageCount]image.Rectangle{sr},
		NearestFilterShader().ensureShader(),
		nil,
	)
}

// enqueueBlitRegions copies multiple rectangles from src to dst in a single batched draw call.
// Caller must hold backendsM (guards quadIndices).
func enqueueBlitRegions(dst, src *graphicscommand.Image, regions []blitRegion) {
	if len(regions) == 0 {
		return
	}
	if len(regions) == 1 {
		enqueueBlitRegion(dst, src, regions[0])
		return
	}
	if dst == src {
		panic("atlas: enqueueBlitRegions: dst and src must be different")
	}
	if dst.Format() != src.Format() {
		panic(fmt.Sprintf("atlas: enqueueBlitRegions: format mismatch (%s -> %s)", src.Format(), dst.Format()))
	}
	vs := make([]float32, 0, 4*graphics.VertexFloatCount*len(regions))
	var dr, sr image.Rectangle
	count := 0
	for _, r := range regions {
		if r.w <= 0 || r.h <= 0 {
			continue
		}
		base := len(vs)
		vs = vs[:base+4*graphics.VertexFloatCount]
		graphics.QuadVerticesFromDstAndSrc(
			vs[base:],
			float32(r.dst.X), float32(r.dst.Y), float32(r.dst.X+r.w), float32(r.dst.Y+r.h),
			float32(r.src.X), float32(r.src.Y), float32(r.src.X+r.w), float32(r.src.Y+r.h),
			1, 1, 1, 1,
		)
		dstRect := image.Rect(r.dst.X, r.dst.Y, r.dst.X+r.w, r.dst.Y+r.h)
		srcRect := image.Rect(r.src.X, r.src.Y, r.src.X+r.w, r.src.Y+r.h)
		if count == 0 {
			dr = dstRect
			sr = srcRect
		} else {
			dr = dr.Union(dstRect)
			sr = sr.Union(srcRect)
		}
		count++
	}
	if count == 0 {
		return
	}
	// As in enqueueBlitRegion, dst fails if the copy does not take effect.
	dst.DrawTrianglesOrInvalidate(
		[graphics.ShaderSrcImageCount]*graphicscommand.Image{src},
		vs,
		indicesForQuads(count),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		dr,
		[graphics.ShaderSrcImageCount]image.Rectangle{sr},
		NearestFilterShader().ensureShader(),
		nil,
	)
}

func (b *backend) clear(region image.Rectangle) {
	if b.backendImage == nil || b.failed() {
		return
	}
	clearImage(b.backendImage, region)
}

// clearImage clears region of dst, which the atlas then relies on being transparent, as the
// padding of the images it puts there: dst fails if the clear does not take effect.
func clearImage(dst *graphicscommand.Image, region image.Rectangle) {
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, float32(region.Min.X), float32(region.Min.Y), float32(region.Max.X), float32(region.Max.Y), 0, 0, 0, 0, 0, 0, 0, 0)
	is := graphics.QuadIndices()
	dst.DrawTrianglesOrInvalidate([graphics.ShaderSrcImageCount]*graphicscommand.Image{}, vs, is, graphicsdriver.BlendClear, graphicsdriver.RenderState{}, region, [graphics.ShaderSrcImageCount]image.Rectangle{}, clearShader().ensureShader(), nil)
}

var (
	// backendsM is a mutex for critical sections of the backend and packing.Node objects.
	backendsM sync.Mutex

	// inFrame indicates whether the current state is in between BeginFrame and EndFrame or not.
	// If inFrame is false, function calls on an image should be deferred until the next BeginFrame.
	inFrame bool

	inited atomic.Bool

	// theBackends is a set of atlases.
	theBackends []*backend

	imagesToPutOnSourceBackend = imageSmallSet{id: 0}

	imagesUsedAsDestination = imageSmallSet{id: 1}
)

// ImageType represents the type of an image.
type ImageType int

const (
	// ImageTypeRegular is a regular image, that can be on a big texture atlas (backend).
	ImageTypeRegular ImageType = iota

	// ImageTypeScreen is a screen image that is not on an atlas.
	// A screen image is also unmanaged.
	ImageTypeScreen

	// ImageTypeUnmanaged is an unmanaged image that is not on an atlas.
	ImageTypeUnmanaged
)

// Image is a rectangle pixel set that might be on an atlas.
type Image struct {
	*imageImpl

	// setPos holds 1-based positions in imagesToPutOnSourceBackend (0) and
	// imagesUsedAsDestination (1); 0 means absent.
	setPos [2]int

	cleanup runtime.Cleanup
}

type imageImpl struct {
	width     int
	height    int
	imageType ImageType
	depth     bool

	// format is the format the image was made with, and the format of the pixels of WritePixels
	// and ReadPixels. Its backend's format is the same, or RGBA8 where the driver lacks it (see
	// backendFormat).
	format graphicsdriver.PixelFormat

	// invalidateOnLostDraw reports whether a draw that is lost invalidates the image (see
	// InvalidateOnLostDraw).
	invalidateOnLostDraw bool

	// surface is the presentation target of a screen image, and nil otherwise.
	surface graphicsdriver.Surface

	backend                   *backend
	backendCreatedInThisFrame bool

	// release follows the release of an external image. It is nil for any other.
	release *externalRelease

	// nv12 reports whether the image is an NV12 external image: backend is then its Y plane, and
	// uvBackend its chroma plane, uvWidth x uvHeight texels. It never changes.
	nv12              bool
	uvWidth, uvHeight int

	// yuvMatrix and yuvRange are how an NV12 image is converted to RGB. They never change.
	yuvMatrix graphicsdriver.YUVMatrix
	yuvRange  graphicsdriver.YUVRange

	// uvBackend is the chroma plane of an NV12 image, and nil for any other, and once the image is
	// deallocated. The image owns it as it owns backend: no Image, cleanup or deferred function
	// of its own stands for it, and releaseBackend disposes the two together, so that neither
	// can outlive the other, whatever deallocates the image and whatever is discarded meanwhile.
	uvBackend *backend

	node *packing.Node

	// pageIndex is the image's index in its page's images, while it is on a page.
	pageIndex int

	// usedAsSourceCount represents how long the image is used as a rendering source and kept not modified with
	// DrawTriangles.
	// In the current implementation, if an image is being modified by DrawTriangles, the image is separated from
	// a backend image for an atlas by ensureIsolatedFromSource.
	//
	// The type is int64 instead of int to avoid overflow when comparing the limitation.
	//
	// usedAsSourceCount is increased if the image is used as a rendering source, or set to 0 if the image is
	// modified.
	//
	// WritePixels doesn't affect this value since WritePixels can be done on images on an atlas.
	usedAsSourceCount int64

	// usedAsDestinationCount represents how many times an image is used as a rendering destination at DrawTriangles.
	// usedAsDestinationCount affects the calculation when to put the image onto a texture atlas again.
	//
	// usedAsDestinationCount is not reset while the image is alive.
	usedAsDestinationCount int
}

// relocate moves an already-allocated image onto a new placement (excluding forbiddenBackends,
// with the requested source role) via a direct low-level blit. It preserves i.imageImpl, its
// cleanup registration, and usedAsDestinationCount without allocating a temporary *Image or
// touching imagesUsedAsDestination / imagesToPutOnSourceBackend.
func (i *Image) relocate(forbiddenBackends []*backend, asSource bool) {
	oldBackend := i.backend
	if oldBackend == nil {
		panic("atlas: relocate requires an allocated image")
	}
	newBackend, newNode := i.allocatePlacement(forbiddenBackends, asSource, oldBackend.format)
	if newBackend == oldBackend {
		panic("atlas: relocate chose the same backend")
	}

	srcOrigin := i.regionWithPadding().Min
	var dstOrigin image.Point
	if newNode != nil {
		dstOrigin = newNode.Region().Min
	}
	enqueueBlitRegion(newBackend.backendImage, oldBackend.backendImage, blitRegion{
		src: srcOrigin,
		dst: dstOrigin,
		w:   i.width,
		h:   i.height,
	})

	i.releaseBackend()

	i.backend = newBackend
	i.node = newNode
	if newNode != nil {
		newBackend.addImage(i.imageImpl)
	}
}

func (i *imageImpl) isOnAtlas() bool {
	return i.node != nil
}

func (i *Image) isOnSourceBackend() bool {
	if i.backend == nil {
		return false
	}
	return i.backend.source
}

func (i *Image) resetUsedAsSourceCount() {
	i.usedAsSourceCount = 0
	imagesToPutOnSourceBackend.remove(i)
}

func (i *imageImpl) paddingSize() int {
	if i.imageType == ImageTypeRegular {
		return 1
	}
	return 0
}

func (i *Image) ensureIsolatedFromSource(backends []*backend) {
	i.resetUsedAsSourceCount()

	// imagesUsedAsDestination affects the counter usedAsDestination.
	// The larger this counter is, the harder it is for the image to be transferred to the source backend.
	imagesUsedAsDestination.add(i)

	if i.backend == nil {
		// `sourceInThisFrame` of `backends` should be true, so `backends` should be in `bs`.
		var bs []*backend
		for _, b := range theBackends {
			if b.sourceInThisFrame {
				bs = append(bs, b)
			}
		}
		i.allocate(bs, false)
		i.backendCreatedInThisFrame = true
		return
	}

	if !i.isOnAtlas() || i.backend.failed() {
		// An image on a failed backend stays there (see backend.failed).
		return
	}

	// Check if i has the same backend as the given backends.
	if !slices.ContainsFunc(backends, func(b *backend) bool {
		return i.backend == b
	}) {
		return
	}

	// Allocate on a backend isolated from i.backend and every backend used as a source in this frame.
	// `sourceInThisFrame` of `backends` should be true, so `backends` should be in `bs`.
	bs := []*backend{i.backend}
	for _, b := range theBackends {
		if b.sourceInThisFrame {
			bs = append(bs, b)
		}
	}
	i.relocate(bs, false)
	i.backendCreatedInThisFrame = false
}

func (i *Image) putOnSourceBackend() {
	if i.backend == nil {
		i.allocate(nil, true)
		return
	}

	if i.isOnSourceBackend() || i.backend.failed() {
		// An image on a failed backend stays there (see backend.failed).
		return
	}

	if !i.canBePutOnAtlas() {
		panic("atlas: putOnSourceBackend cannot be called on a image that cannot be on an atlas")
	}

	if i.imageType != ImageTypeRegular {
		panic(fmt.Sprintf("atlas: the image type must be ImageTypeRegular but %d", i.imageType))
	}

	i.relocate(nil, true)
	i.usedAsSourceCount = 0

	if !i.isOnSourceBackend() {
		panic("atlas: i must be on a source backend but not")
	}
}

func (i *imageImpl) regionWithPadding() image.Rectangle {
	if i.backend == nil {
		panic("atlas: backend must not be nil: not allocated yet?")
	}
	if !i.isOnAtlas() {
		return image.Rect(0, 0, i.width+i.paddingSize(), i.height+i.paddingSize()).Intersect(image.Rect(0, 0, i.backend.width, i.backend.height))
	}
	// A node at the right or the bottom edge of the page sticks out of the backend image by its padding.
	return i.node.Region().Intersect(image.Rect(0, 0, i.backend.width, i.backend.height))
}

// DrawTriangles draws triangles with the given image.
//
// The vertex floats are:
//
//	0: Destination X in pixels
//	1: Destination Y in pixels
//	2: Source X in pixels (the upper-left is (0, 0))
//	3: Source Y in pixels
//	4: Color R [0.0-1.0]
//	5: Color G
//	6: Color B
//	7: Color A
//	8: Custom0
//	9: Custom1
//	10: Custom2
//	11: Custom3
func (i *Image) DrawTriangles(srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		deferDrawTriangles(i, srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms)
		return
	}

	i.drawTriangles(srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms)
}

func (i *Image) drawTriangles(srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	// An NV12 image is drawn from its two planes, as the NV12 shaders read them: its Y plane is
	// source 0, and its chroma plane, which the image owns and no caller has a handle of, goes to
	// source 1 here. The planes are looked up now, with backendsM held, in a frame or as a deferred
	// draw runs, so that the two are those of one and the same allocation.
	var uv *backend
	if src := srcs[0]; src != nil && src.nv12 && srcs[1] == nil {
		if src.uvBackend == nil {
			// The image was deallocated, for good: there is nothing to draw from, and no blank
			// image to allocate in its place as for an image that is not external.
			return
		}
		uv = src.uvBackend
	}

	backends := make([]*backend, 0, len(srcs))
	for _, src := range srcs {
		if src == nil {
			continue
		}
		if src.backend == nil {
			// It is possible to spcify i.backend as a forbidden backend, but this might prevent a good allocation for a source image.
			// If the backend becomes the same as i's, i's backend will be changed at ensureIsolatedFromSource.
			src.allocate(nil, src.imageType == ImageTypeRegular)
		}
		backends = append(backends, src.backend)
		src.backend.sourceInThisFrame = true
	}

	i.ensureIsolatedFromSource(backends)

	for _, src := range srcs {
		// Compare i and source images after ensuring i is not on an atlas, or
		// i and a source image might share the same atlas even though i != src.
		if src != nil && sharesLiveTexture(i, src) {
			panic("atlas: Image.DrawTriangles: source must be different from the receiver")
		}
	}

	r := i.regionWithPadding()
	// TODO: Check if dstRegion does not to violate the region.
	dstRegion = dstRegion.Add(r.Min)

	if !shader.Is3D() {
		var srMin image.Point
		if srcs[0] != nil {
			srMin = srcs[0].regionWithPadding().Min
		}
		if r.Min.X|r.Min.Y|srMin.X|srMin.Y != 0 {
			dx, dy := float32(r.Min.X), float32(r.Min.Y)

			// Without a source, leave the source positions untouched with -0.
			oxf, oyf := float32(math.Copysign(0, -1)), float32(math.Copysign(0, -1))
			if srcs[0] != nil {
				oxf, oyf = float32(srMin.X), float32(srMin.Y)
			}
			graphics.TranslateVertices(vertices, dx, dy, oxf, oyf)
		}
	}

	var imgs [graphics.ShaderSrcImageCount]*graphicscommand.Image
	for i, src := range srcs {
		if src == nil {
			continue
		}

		// A source region can be deliberately empty when this is not needed in order to avoid unexpected
		// performance issue (#1293).
		// TODO: This should no longer be needed but is kept just in case. Remove this later.
		if !srcRegions[i].Empty() {
			r := src.regionWithPadding()
			srcRegions[i] = srcRegions[i].Add(r.Min)
		}
		imgs[i] = src.backend.backendImage
		if !src.isOnSourceBackend() && src.canBePutOnAtlas() {
			// src might already registered, but assigning it again is not harmful.
			imagesToPutOnSourceBackend.add(src)
		}
	}
	if uv != nil {
		imgs[1] = uv.backendImage
		srcRegions[1] = nv12ChromaRegion(srcRegions[0], uv.width, uv.height)
		uv.sourceInThisFrame = true
	}

	if i.invalidateOnLostDraw {
		i.backend.backendImage.DrawTrianglesOrInvalidate(imgs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader.ensureShader(), uniforms)
		return
	}
	i.backend.backendImage.DrawTriangles(imgs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader.ensureShader(), uniforms)
}

// ClearDepth clears the image's depth buffer in region to depth.
// If the image does not have a depth buffer or region is empty, ClearDepth is a no-op.
func (i *Image) ClearDepth(depth float32, region image.Rectangle) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !i.depth || region.Empty() {
		return
	}

	if !inFrame {
		deferClearDepth(i, depth, region)
		return
	}

	i.clearDepth(depth, region)
}

func (i *Image) clearDepth(depth float32, region image.Rectangle) {
	if !i.depth || region.Empty() {
		return
	}
	region = region.Intersect(image.Rect(0, 0, i.width, i.height))
	if region.Empty() {
		return
	}
	if i.backend == nil {
		i.allocate(nil, false)
		i.backendCreatedInThisFrame = true
	}
	if !i.isOnAtlas() && image.Rect(0, 0, i.width, i.height).In(region) {
		// Clearing the entire logical image on an unmanaged depth backend expands to the full
		// backing texture so drivers take their fast full-attachment depth clear path.
		iw, ih := i.backend.backendImage.InternalSize()
		i.backend.backendImage.ClearDepth(depth, image.Rect(0, 0, iw, ih))
		return
	}
	r := i.regionWithPadding()
	i.backend.backendImage.ClearDepth(depth, region.Add(r.Min))
}

// WritePixels replaces the pixels on the image. graphicsDriver, which may be nil before the driver
// is made, is the driver the queue is flushed to once the pixels written reach a limit (see
// graphicscommand.Image.WritePixels).
func (i *Image) WritePixels(graphicsDriver graphicsdriver.Graphics, pix []byte, region image.Rectangle) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		deferWritePixels(i, graphicsDriver, pix, region)
		return
	}

	i.writePixels(graphicsDriver, pix, region)
}

func (i *Image) writePixels(graphicsDriver graphicsdriver.Graphics, pix []byte, region image.Rectangle) {
	if l := i.format.BytesPerPixel() * region.Dx() * region.Dy(); len(pix) != l {
		panic(fmt.Sprintf("atlas: len(p) must be %d but %d", l, len(pix)))
	}
	if region.Empty() {
		return
	}

	i.resetUsedAsSourceCount()

	if i.backend == nil {
		// Allocate as a source as this image will likely be used as a source.
		i.allocate(nil, i.imageType == ImageTypeRegular)
	}

	r := i.regionWithPadding()

	// An A8 image on an RGBA8 backend (see backendFormat) is given its pixels as RGBA ones.
	expand := i.format == graphicsdriver.PixelFormatA8 && i.backend.format == graphicsdriver.PixelFormatRGBA8
	bpp := i.backend.format.BytesPerPixel()

	// The atlas keeps every image's padding transparent across page creation, extension,
	// compaction, consolidation, relocation, and node free, so upload only region itself.
	region = region.Add(r.Min)

	// Copy pixels in the case when pix is modified before the graphics command is executed.
	pix2 := graphics.NewManagedBytes(bpp*region.Dx()*region.Dy(), func(bs []byte) {
		if expand {
			graphics.ExpandAlpha(bs, pix)
			return
		}
		copy(bs, pix)
	})
	i.backend.backendImage.WritePixels(graphicsDriver, pix2, region)
}

func (i *Image) ReadPixels(graphicsDriver graphicsdriver.Graphics, pixels []byte, region image.Rectangle) (ok bool, err error) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		if graphicsDriver == nil || !inited.Load() {
			return false, errors.New("atlas: graphics driver is not initialized")
		}
		defer func() {
			for _, b := range theBackends {
				b.sourceInThisFrame = false
			}
		}()
	}

	// In the tests, BeginFrame might not be called often and then images might not be disposed (#2292).
	// To prevent memory leaks, flush the deferred functions here.
	flushDeferred()

	if l := i.format.BytesPerPixel() * region.Dx() * region.Dy(); len(pixels) != l {
		panic(fmt.Sprintf("atlas: len(pixels) must be %d but %d at ReadPixels", l, len(pixels)))
	}

	if i.backend == nil || i.backend.backendImage == nil {
		clear(pixels)
		return true, nil
	}

	// An A8 image on an RGBA8 backend keeps the red channel, as a draw into an A8 image would.
	extract := i.format == graphicsdriver.PixelFormatA8 && i.backend.format == graphicsdriver.PixelFormatRGBA8
	dst := pixels
	if extract {
		dst = make([]byte, 4*len(pixels))
	}
	args := []graphicsdriver.PixelsArgs{
		{
			Pixels: dst,
			Region: region.Add(i.regionWithPadding().Min),
		},
	}
	if err := i.backend.backendImage.ReadPixels(graphicsDriver, args); err != nil {
		return false, err
	}
	if extract {
		graphics.ExtractChannel(pixels, dst, 0)
	}
	return true, nil
}

// ReadPixelsMulti reads multiple regions of the image in a single driver ReadPixels call.
func (i *Image) ReadPixelsMulti(graphicsDriver graphicsdriver.Graphics, regions []image.Rectangle, dsts [][]byte) (ok bool, err error) {
	if len(regions) != len(dsts) {
		panic(fmt.Sprintf("atlas: len(regions) (%d) must equal len(dsts) (%d) at ReadPixelsMulti", len(regions), len(dsts)))
	}
	if len(regions) == 0 {
		return true, nil
	}

	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		if graphicsDriver == nil || !inited.Load() {
			return false, errors.New("atlas: graphics driver is not initialized")
		}
		defer func() {
			for _, b := range theBackends {
				b.sourceInThisFrame = false
			}
		}()
	}

	// In the tests, BeginFrame might not be called often and then images might not be disposed (#2292).
	// To prevent memory leaks, flush the deferred functions here.
	flushDeferred()

	bpp := i.format.BytesPerPixel()
	totalBytes := 0
	for k, region := range regions {
		if l := bpp * region.Dx() * region.Dy(); len(dsts[k]) != l {
			panic(fmt.Sprintf("atlas: len(dsts[%d]) must be %d but %d at ReadPixelsMulti", k, l, len(dsts[k])))
		}
		totalBytes += len(dsts[k])
	}

	if i.backend == nil || i.backend.backendImage == nil {
		for _, dst := range dsts {
			clear(dst)
		}
		return true, nil
	}

	origin := i.regionWithPadding().Min
	// An A8 image on an RGBA8 backend keeps the red channel, as a draw into an A8 image would.
	extract := i.format == graphicsdriver.PixelFormatA8 && i.backend.format == graphicsdriver.PixelFormatRGBA8
	args := make([]graphicsdriver.PixelsArgs, len(regions))
	if extract {
		staging := make([]byte, 4*totalBytes)
		off := 0
		for k, region := range regions {
			n := 4 * len(dsts[k])
			args[k] = graphicsdriver.PixelsArgs{
				Pixels: staging[off : off+n : off+n],
				Region: region.Add(origin),
			}
			off += n
		}
	} else {
		for k, region := range regions {
			args[k] = graphicsdriver.PixelsArgs{
				Pixels: dsts[k],
				Region: region.Add(origin),
			}
		}
	}

	if err := i.backend.backendImage.ReadPixels(graphicsDriver, args); err != nil {
		return false, err
	}
	if extract {
		for k, dst := range dsts {
			graphics.ExtractChannel(dst, args[k].Pixels, 0)
		}
	}
	return true, nil
}

// Deallocate deallocates the internal state.
// Even after this call, the image is still available as a new cleared image.
func (i *Image) Deallocate() {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		if i.release == nil {
			appendDeferred(func() {
				i.deallocate()
			})
			return
		}
		// The request comes last, for whoever it tells to find the function. By then another
		// goroutine may have run it, and the driver may have released the image.
		appendDeferredRelease(func() {
			i.deallocate()
			i.release.queued()
		})
		i.release.request()
		return
	}

	i.deallocate()
	i.release.queued()
	i.release.request()
}

func (i *Image) deallocate() {
	// i.cleanup is registered under backendsM in allocate.
	i.cleanup.Stop()
	imagesToPutOnSourceBackend.remove(i)
	imagesUsedAsDestination.remove(i)
	i.backendCreatedInThisFrame = false
	i.deallocateImpl()
}

// deferDeallocation deallocates i when the deferred functions run.
func (i *imageImpl) deferDeallocation() {
	if i.release == nil {
		appendDeferred(i.deallocateImpl)
		return
	}
	// The request comes last, for whoever it tells to find the function. By then another goroutine
	// may have run it, and the driver may have released the image.
	appendDeferredRelease(func() {
		i.deallocateImpl()
		i.release.queued()
	})
	i.release.request()
}

func (i *imageImpl) deallocateImpl() {
	i.usedAsSourceCount = 0
	i.usedAsDestinationCount = 0
	i.releaseBackend()
}

func (i *imageImpl) releaseBackend() {
	if i.backend == nil {
		// Not allocated yet.
		return
	}
	defer func() {
		i.backend = nil
		i.node = nil
	}()

	// The chroma plane of an NV12 image goes with its Y plane, here and nowhere else. The driver
	// releases what the two share once both are disposed.
	if uv := i.uvBackend; uv != nil {
		i.uvBackend = nil
		uv.backendImage.Dispose()
		uv.backendImage = nil
		removeBackend(uv)
	}

	if i.isOnAtlas() {
		i.backend.removeImage(i)
		i.backend.page.Free(i.node)
		if !i.backend.page.IsEmpty() {
			// As this part can be reused, this should be cleared explicitly.
			r := i.regionWithPadding()
			i.backend.clear(r)
			return
		}
	}

	i.backend.backendImage.Dispose()
	i.backend.backendImage = nil
	removeBackend(i.backend)
}

// removeBackend removes b, whose image is disposed, from theBackends.
func removeBackend(b *backend) {
	for idx, sh := range theBackends {
		if sh == b {
			copy(theBackends[idx:], theBackends[idx+1:])
			theBackends[len(theBackends)-1] = nil
			theBackends = theBackends[:len(theBackends)-1]
			return
		}
	}

	panic("atlas: backend not found at an image being deallocated")
}

// Initialize initializes the graphics driver's state and the sizes of the atlas, as the first
// BeginFrame does, if that has not happened yet: what the driver supports, such as MaxImageSize
// and A8 images, is known after it. On OpenGL the context must be set.
func Initialize(graphicsDriver graphicsdriver.Graphics) error {
	backendsM.Lock()
	defer backendsM.Unlock()
	return initialize(graphicsDriver)
}

// Inited reports whether the graphics driver and atlas sizes have been initialized.
func Inited() bool {
	return inited.Load()
}

// SupportsA8 reports whether the driver makes A8 images. It is false before the driver is
// initialized.
func SupportsA8() bool {
	backendsM.Lock()
	defer backendsM.Unlock()
	return a8Supported
}

// DisposeSurface disposes surface on the render thread, after every command queued before it,
// deferring until the next BeginFrame when called outside a frame.
func DisposeSurface(surface graphicsdriver.Surface) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		if !inited.Load() {
			// Before the first BeginFrame, no atlas backends or screen images exist yet, so
			// surface disposal has no ordering dependency on deferred image operations (which
			// cannot run until initialize() sets atlas sizes). Enqueue directly so
			// DrainDisposals can flush it safely before initialization.
			graphicscommand.DisposeSurface(surface)
			return
		}
		appendDeferred(func() {
			graphicscommand.DisposeSurface(surface)
		})
		return
	}
	graphicscommand.DisposeSurface(surface)
}

// EnqueueCallback runs f on the render thread in command order after every atlas operation made
// so far, deferring until the next BeginFrame when called outside a frame. f receives
// aborted=false when executed in order, or aborted=true when the command queue is discarded
// before f can run.
func EnqueueCallback(f func(aborted bool)) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		appendDeferred(func() {
			graphicscommand.EnqueueCallback(f)
		})
		return
	}
	graphicscommand.EnqueueCallback(f)
}

// initialize is Initialize with backendsM held.
func initialize(graphicsDriver graphicsdriver.Graphics) error {
	if inited.Load() {
		return nil
	}
	if err := graphicscommand.InitializeGraphicsDriverState(graphicsDriver); err != nil {
		return err
	}
	if len(theBackends) != 0 {
		panic("atlas: all the images must be not on an atlas before initialization")
	}

	// min*Size and maxSize can already be set for testings.
	if minSourceSize == 0 {
		// A source page starts small, as an app's first images are often a few small ones,
		// and grows as images come (see backend.tryAlloc).
		minSourceSize = 256
	}
	if minDestinationSize == 0 {
		minDestinationSize = 16
	}
	caps, err := graphicscommand.Capabilities(graphicsDriver)
	if err != nil {
		return err
	}
	if maxSize == 0 {
		maxSize = floorPowerOf2(caps.MaxImageSize)
	}
	a8Supported = caps.SupportsA8
	inited.Store(true)
	return nil
}

// MaxImageSize returns the maximum width and height of an image in pixels.
// MaxImageSize returns 0 before the graphics driver is ready.
func MaxImageSize() int {
	backendsM.Lock()
	defer backendsM.Unlock()
	return maxSize
}

// NewImage returns an RGBA8 image.
func NewImage(width, height int, imageType ImageType) *Image {
	return NewImageWithFormat(width, height, imageType, graphicsdriver.PixelFormatRGBA8)
}

// NewImageWithFormat returns an image of the given pixel format. WritePixels and ReadPixels take
// pixels in that format.
//
// An A8 image is on an A8 backend, never sharing a page with RGBA8 images, where the driver
// supports A8. Elsewhere it is on an RGBA8 backend like any other image, its pixels expanded to
// (a, a, a, a) when written and their red channel taken when read: the same as the GPU would do
// for white coverage.
func NewImageWithFormat(width, height int, imageType ImageType, format graphicsdriver.PixelFormat) *Image {
	if imageType == ImageTypeScreen {
		panic("atlas: use NewScreenImage for a screen image")
	}
	format.BytesPerPixel() // Panics on an unknown format.
	// Actual allocation is done lazily, and the lock is not needed.
	return &Image{
		imageImpl: &imageImpl{
			width:     width,
			height:    height,
			imageType: imageType,
			format:    format,
		},
	}
}

// NewDepthImage returns an unmanaged image of the given pixel format with a 32-bit float depth
// buffer attachment. It is never placed on an internal texture atlas.
func NewDepthImage(width, height int, format graphicsdriver.PixelFormat) *Image {
	format.BytesPerPixel() // Panics on an unknown format.
	return &Image{
		imageImpl: &imageImpl{
			width:     width,
			height:    height,
			imageType: ImageTypeUnmanaged,
			depth:     true,
			format:    format,
		},
	}
}

// Format returns the format the image was made with.
func (i *Image) Format() graphicsdriver.PixelFormat {
	return i.format
}

// backendFormat returns the format of the backend an image of format is put on.
func backendFormat(format graphicsdriver.PixelFormat) graphicsdriver.PixelFormat {
	if format == graphicsdriver.PixelFormatA8 && !a8Supported {
		return graphicsdriver.PixelFormatRGBA8
	}
	return format
}

// NewScreenImage returns a screen image presented on surface.
//
// A screen image is never packed on an atlas: it has its own backend, which NewScreenImage
// allocates at once (deferred to the next BeginFrame outside a frame) instead of at the first
// draw. The screen's creation is then queued in command order with whatever the caller queues
// right after it, such as disposing the previous screen and a callback watching the creation's
// batch (see EnqueueCallback), so no intermediate flush can run such a callback before the
// batch that creates the screen.
func NewScreenImage(width, height int, surface graphicsdriver.Surface) *Image {
	if surface == nil {
		panic("atlas: a screen image needs a surface")
	}
	i := &Image{
		imageImpl: &imageImpl{
			width:     width,
			height:    height,
			imageType: ImageTypeScreen,
			surface:   surface,
		},
	}

	backendsM.Lock()
	defer backendsM.Unlock()
	if !inFrame {
		appendDeferred(func() {
			i.allocateScreen()
		})
		return i
	}
	i.allocateScreen()
	return i
}

// allocateScreen allocates the backend of screen image i unless it already has one.
// Caller must hold backendsM inside a frame.
func (i *Image) allocateScreen() {
	if i.backend != nil {
		return
	}
	i.allocate(nil, false)
	i.backendCreatedInThisFrame = true
}

// IsInvalidated reports whether i's backend failed (see backend.failed): its image failed to be
// created, its creation was rolled back with a failed command batch, or its content was lost, so
// i's pixels are gone, it can never be drawn to, read or presented, and it must be replaced. An
// image without a backend yet is not invalidated.
func (i *Image) IsInvalidated() bool {
	backendsM.Lock()
	defer backendsM.Unlock()
	return i.backend != nil && i.backend.backendImage != nil && i.backend.backendImage.IsInvalidated()
}

// InvalidateOnLostDraw makes i invalidated once a DrawTriangles to it from now on does not take
// effect, such as in a batch that fails. It is for an image that is drawn once and kept: otherwise it
// would look valid without the draw. i must be unmanaged, as an image on a page would invalidate
// the others there.
func (i *Image) InvalidateOnLostDraw() {
	backendsM.Lock()
	defer backendsM.Unlock()
	if i.imageType != ImageTypeUnmanaged {
		panic("atlas: InvalidateOnLostDraw is for an unmanaged image")
	}
	i.invalidateOnLostDraw = true
}

const (
	// defaultMaxPageSize caps atlas page dimensions so a page stops doubling at 4096x4096
	// (or the driver maximum if smaller) instead of growing to the full driver limit.
	defaultMaxPageSize = 4096

	// defaultMaxAtlasImageSize is the largest side of a regular image that may share an atlas
	// page or be promoted onto a source page. Larger images get their own backend.
	defaultMaxAtlasImageSize = 1024
)

func maxPageSize() int {
	return min(maxSize, defaultMaxPageSize)
}

func maxAtlasImageSize() int {
	return min(maxPageSize(), defaultMaxAtlasImageSize)
}

func (i *Image) canBePutOnAtlas() bool {
	if minSourceSize == 0 || minDestinationSize == 0 || maxSize == 0 {
		panic("atlas: min*Size or maxSize must be initialized")
	}
	if i.imageType != ImageTypeRegular {
		return false
	}
	limit := maxAtlasImageSize()
	if i.width > limit || i.height > limit {
		return false
	}
	// A page keeps its first column and row empty, as the padding of the images at its left and
	// top edges (see packing.NewPage), so an image and its padding take at most maxPageSize.
	pageMax := maxPageSize()
	return i.width+i.paddingSize() <= pageMax && i.height+i.paddingSize() <= pageMax
}

func (i *imageImpl) cleanup() {
	// A function from finalizer must not be blocked, but disposing operation can be blocked.
	// Defer this operation until it becomes safe. (#913)
	i.deferDeallocation()
}

func (i *Image) allocate(forbiddenBackends []*backend, asSource bool) {
	if i.backend != nil {
		panic("atlas: the image is already allocated")
	}

	b, n := i.allocatePlacement(forbiddenBackends, asSource, backendFormat(i.format))
	i.cleanup = runtime.AddCleanup(i, (*imageImpl).cleanup, i.imageImpl)
	i.backend = b
	i.node = n
	if n != nil {
		b.addImage(i.imageImpl)
	}
}

func (i *Image) allocatePlacement(forbiddenBackends []*backend, asSource bool, format graphicsdriver.PixelFormat) (*backend, *packing.Node) {
	if i.imageType == ImageTypeScreen {
		// A screen image is a source only where the driver can read it (see
		// graphicscommand.ScreenReadable), and never on a source backend: asSource does not apply.
		// A screen image doesn't have a padding.
		b := &backend{
			width:        i.width,
			height:       i.height,
			backendImage: graphicscommand.NewImage(i.width, i.height, i.surface, ""),
			screen:       true,
			surface:      i.surface,
		}
		b.clear(image.Rect(0, 0, i.width, i.height))
		theBackends = append(theBackends, b)
		return b, nil
	}

	wp := i.width + i.paddingSize()
	hp := i.height + i.paddingSize()

	if !i.canBePutOnAtlas() {
		if i.width > maxSize || i.height > maxSize {
			panic(fmt.Sprintf("atlas: the image being put on an atlas is too big: width: %d, height: %d", i.width, i.height))
		}

		// An image off the atlas keeps an empty texel past its right and bottom edges, as one on
		// a page has its padding there: a linear filter at those edges reads one texel past the
		// image, and a texture as large as the image alone would be read out of its bounds,
		// which no API defines. Direct3D 12 reads alpha 1 there from an R8 texture whose view
		// maps every component to red. An image as large as a texture can be goes without.
		wp, hp := min(i.width+1, maxSize), min(i.height+1, maxSize)
		var backendImg *graphicscommand.Image
		if i.depth {
			backendImg = graphicscommand.NewDepthImage(wp, hp, format, "")
		} else {
			backendImg = graphicscommand.NewImageWithFormat(wp, hp, format, "")
		}
		b := &backend{
			width:        wp,
			height:       hp,
			backendImage: backendImg,
			source:       asSource,
			format:       format,
			hasDepth:     i.depth,
		}
		// Clear the whole texture, not the image alone, so that the texels past the image, which
		// the filter reads, are empty: Direct3D 12 leaves a new render target undefined.
		w := graphics.UnmanagedInternalImageSize(i.width, maxSize)
		h := graphics.UnmanagedInternalImageSize(i.height, maxSize)
		b.clear(image.Rect(0, 0, w, h))
		theBackends = append(theBackends, b)
		return b, nil
	}

	// Pass 1: try existing free space on any eligible page without extending it. A failed page
	// takes no image (see backend.failed).
	for _, b := range theBackends {
		if b.page == nil || b.source != asSource || b.format != format || b.failed() || slices.Contains(forbiddenBackends, b) {
			continue
		}
		if n := b.page.AllocNoExtend(wp, hp); n != nil {
			return b, n
		}
	}

	// Pass 2: no eligible page had free space; extend an eligible page if possible.
	for _, b := range theBackends {
		if b.page == nil || b.source != asSource || b.format != format || b.failed() || slices.Contains(forbiddenBackends, b) {
			continue
		}
		if n, ok := b.tryAlloc(wp, hp); ok {
			return b, n
		}
	}

	// The page keeps its first column and row empty, so the image and its padding must fit.
	width, height, ok := initialPageSize(asSource, wp, hp)
	if !ok {
		panic(fmt.Sprintf("atlas: the image being put on an atlas is too big: width: %d, height: %d", i.width, i.height))
	}

	// Only a regular image can be put on an atlas, so every image on this page has the same padding.
	page := packing.NewPage(width, height, maxPageSize(), i.paddingSize())
	b := &backend{
		width:        width,
		height:       height,
		backendImage: graphicscommand.NewImageWithFormat(width, height, format, ""),
		page:         page,
		source:       asSource,
		format:       format,
	}
	b.clear(image.Rect(0, 0, width, height))
	theBackends = append(theBackends, b)

	n := b.page.Alloc(wp, hp)
	if n == nil {
		panic("atlas: Alloc result must not be nil at allocate")
	}
	return b, n
}

func endFrameLocked() {
	inFrame = false
	for _, b := range theBackends {
		b.sourceInThisFrame = false
	}
	shrinkQuadIndices()
	shrinkDeferred()
}

func EndFrame(graphicsDriver graphicsdriver.Graphics) error {
	backendsM.Lock()
	defer backendsM.Unlock()
	defer func() {
		inFrame = false
	}()

	if !inFrame {
		panic("atlas: inFrame must be true in EndFrame")
	}

	endFrameLocked()

	return nil
}

// EndFrameIfInFrame ends the current frame if one is active and is a no-op otherwise.
// Callers performing teardown or recovery before DrainDisposals can call this to guarantee
// atlas is outside a frame without panicking when no frame is open.
func EndFrameIfInFrame(graphicsDriver graphicsdriver.Graphics) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		return nil
	}

	endFrameLocked()
	return nil
}

func FlushCommands(graphicsDriver graphicsdriver.Graphics, present bool) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if inFrame {
		panic("atlas: inFrame must be false in FlushCommands")
	}

	if debug.IsDebug {
		debug.FrameLogf("Internal image sizes:\n")
		imgs := make([]*graphicscommand.Image, 0, len(theBackends))
		for _, img := range theBackends {
			if img.backendImage == nil {
				continue
			}
			imgs = append(imgs, img.backendImage)
		}
		graphicscommand.LogImagesInfo(imgs)
	}

	mode := graphicsdriver.FlushModeEndFrame
	if present {
		mode = graphicsdriver.FlushModePresent
	}
	if err := graphicscommand.FlushCommands(graphicsDriver, mode); err != nil {
		return err
	}
	externalDisposalsFlushed()

	return nil
}

func floorPowerOf2(x int) int {
	if x <= 0 {
		return 0
	}
	return 1 << (bits.Len(uint(x)) - 1)
}

func BeginFrame(graphicsDriver graphicsdriver.Graphics) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if inFrame {
		panic("atlas: inFrame must be false in BeginFrame")
	}

	if err := initialize(graphicsDriver); err != nil {
		return err
	}

	inFrame = true

	flushDeferred()
	putImagesOnSourceBackend()

	compactPages(recent.Now())

	return nil
}

// DrainDisposals flushes deferred disposals and queued commands synchronously on the render thread
// without running a full Trim or advancing the idle clock. Must be called outside a frame.
//
// Unlike DrainForTrim, DrainDisposals also runs before the first BeginFrame (when !inited.Load()),
// because a surface created by host.NewSurface (e.g. a Vulkan VkSurfaceKHR) may be disposed before
// any frame is drawn.
func DrainDisposals(graphicsDriver graphicsdriver.Graphics) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if inFrame {
		panic("atlas: inFrame must be false in DrainDisposals")
	}
	if graphicsDriver == nil {
		return nil
	}
	return drainDisposals(graphicsDriver)
}

// drainDisposals is DrainDisposals with backendsM held.
func drainDisposals(graphicsDriver graphicsdriver.Graphics) error {
	if inited.Load() {
		flushDeferred()
		for _, b := range theBackends {
			b.sourceInThisFrame = false
		}
	}
	err := graphicscommand.FlushCommands(graphicsDriver, graphicsdriver.FlushModeIntermediate)
	graphicscommand.Sync()
	if err = errors.Join(err, graphicscommand.DrainAsyncErr()); err != nil {
		return err
	}
	externalDisposalsFlushed()
	return nil
}

// DrainForTrim flushes any deferred work and queued commands synchronously before Trim advances
// the idle clock, so pending draws and any in-flight asynchronous flush record their buffer usage
// against the pre-idle clock and return their queues to the pool. It uses FlushModeIntermediate so
// Trim never ends a logical frame or consumes pending surface damage before a subsequent Flush.
func DrainForTrim(graphicsDriver graphicsdriver.Graphics) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if inFrame || graphicsDriver == nil || !inited.Load() {
		return nil
	}
	flushDeferred()
	for _, b := range theBackends {
		b.sourceInThisFrame = false
	}
	err := graphicscommand.FlushCommands(graphicsDriver, graphicsdriver.FlushModeIntermediate)
	graphicscommand.Sync()
	// Record pending uniform and upload-pool usage at the pre-idle clock before Trim jumps the
	// clock forward, so the post-jump Trim shrinks them down to their idle limits.
	graphicscommand.FinalizeIdleUniforms()
	graphics.AdvanceBytesPoolFrame()
	return errors.Join(err, graphicscommand.DrainAsyncErr())
}

// Trim releases idle atlas resources and trims command-queue buffers as if a full idle window
// had elapsed at time now. Must be called outside a frame, after DrainForTrim and sweepers.
// It uses FlushModeIntermediate so it never ends a logical frame or consumes pending surface damage.
func Trim(graphicsDriver graphicsdriver.Graphics, now int64) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if inFrame {
		shrinkQuadIndices()
		return nil
	}
	if graphicsDriver == nil || !inited.Load() {
		shrinkQuadIndices()
		trimDeferred()
		err := graphicscommand.Trim(nil)
		graphics.AdvanceBytesPoolFrame()
		return err
	}
	flushDeferred()
	trimDeferred()
	for _, b := range theBackends {
		b.sourceInThisFrame = false
	}
	compactPages(now - recent.Window)
	compactPages(now)
	// enqueueBlitRegions synchronously copies indices into the command queue, so reset
	// quadIndicesMax before shrinking to release any quadIndices grown by compaction.
	quadIndicesMax = 0
	shrinkQuadIndices()
	err := graphicscommand.FlushCommands(graphicsDriver, graphicsdriver.FlushModeIntermediate)
	graphicscommand.Sync()
	err = errors.Join(err, graphicscommand.DrainAsyncErr())
	trimErr := graphicscommand.Trim(graphicsDriver)
	graphics.AdvanceBytesPoolFrame()
	return errors.Join(err, trimErr)
}

// depthBytesPerPixel is the size of a 32-bit float depth attachment pixel (D32_FLOAT).
const depthBytesPerPixel = 4

func TotalGPUImageMemoryUsageInBytes() int64 {
	backendsM.Lock()
	defer backendsM.Unlock()

	var sum int64
	for _, b := range theBackends {
		if b.backendImage == nil || b.failed() {
			continue
		}
		w, h := b.backendImage.InternalSize()
		bpp := int64(b.format.BytesPerPixel())
		if b.hasDepth {
			bpp += depthBytesPerPixel
		}
		sum += bpp * int64(w) * int64(h)
	}
	return sum
}

// BackendStats is one backend's GPU image: its size, the size the GPU keeps for it, and, for an
// atlas page, how much of it its images use.
type BackendStats struct {
	Width, Height                 int
	InternalWidth, InternalHeight int
	// Atlas reports whether the backend is a page images share; UsedArea and Images are then what
	// they cover and how many there are, else the backend is one image's alone.
	Atlas    bool
	Source   bool
	Screen   bool
	HasDepth bool
	Format   graphicsdriver.PixelFormat
	UsedArea int64
	Images   int
}

// ReadBackendStats appends every backend's stats to dst.
func ReadBackendStats(dst []BackendStats) []BackendStats {
	backendsM.Lock()
	defer backendsM.Unlock()
	for _, b := range theBackends {
		if b.backendImage == nil || b.failed() {
			continue
		}
		s := BackendStats{Width: b.width, Height: b.height, Source: b.source, Screen: b.screen, HasDepth: b.hasDepth, Format: b.format}
		s.InternalWidth, s.InternalHeight = b.backendImage.InternalSize()
		if b.page != nil {
			s.Atlas = true
			s.UsedArea, s.Images = b.usedArea, len(b.images)
		} else {
			s.UsedArea, s.Images = int64(b.width)*int64(b.height), 1
		}
		dst = append(dst, s)
	}
	return dst
}
