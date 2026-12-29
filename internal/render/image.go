// Copyright 2022 The Ebiten Authors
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
	"cmp"
	"fmt"
	"image"
	"slices"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

// panicOnErrorOnReadingPixels indicates whether reading pixels panics on an error or not.
// This value is set only on testing.
var panicOnErrorOnReadingPixels bool

func SetPanicOnErrorOnReadingPixelsForTesting(value bool) {
	panicOnErrorOnReadingPixels = value
}

// lastImageID is the last ID given to an image.
var lastImageID atomic.Int64

// Image is an image of the renderer: an atlas image, the pixels of it kept on the CPU for reads and
// for writes of single pixels, and the smaller copies of it a scaled-down draw samples.
type Image struct {
	// img is the image itself, the mipmap's level 0.
	img *atlas.Image

	width     int
	height    int
	imageType atlas.ImageType
	format    graphicsdriver.PixelFormat

	// readable reports whether a screen image can be a rendering source (see CanBeSource).
	readable bool

	// external reports whether this image wraps an externally imported GPU texture
	// (such as a Linux DMA-BUF, macOS IOSurface, or Windows Direct3D shared texture)
	// that is read-only, non-atlased, and bypasses pixelCache.
	external bool

	// nv12 reports whether the image is an external image of two planes of YCbCr, NV12 (see
	// IsNV12): uvWidth x uvHeight is then the size of its chroma plane, and yuvMatrix and yuvRange
	// are how it is converted to RGB. None of them changes once the image is made.
	nv12              bool
	uvWidth, uvHeight int
	yuvMatrix         graphicsdriver.YUVMatrix
	yuvRange          graphicsdriver.YUVRange

	// id determines the order to lock mu among multiple images.
	id int64

	// mu protects the members below and img.
	//
	// A ggfx.Image and its sub-images share one Image, so operations on an image and its
	// sub-images are serialized here even when they come from multiple goroutines (#3515).
	mu sync.Mutex

	// cache is the CPU-side cache of img's pixels.
	cache pixelCache

	// levels are the mipmap levels above 0, by level. A level is the format of the image: a
	// linear-filtered draw of an A8 image into another stores the filtered alpha.
	levels map[int]mipmapLevel

	// lastBlend is the lastly-used blend for a draw to the image.
	lastBlend graphicsdriver.Blend

	// inLevelsRegistry reports whether the image is in theLevelsRegistry.
	inLevelsRegistry bool

	// inPixelCacheRegistry reports whether the image is in thePixelCacheRegistry.
	inPixelCacheRegistry bool

	// hasScreenWritePixels reports whether a screen image received a multi-pixel WritePixels
	// that graphicscommand buffered and has not yet been flushed by a draw in this frame.
	hasScreenWritePixels bool

	// disposed reports whether a screen image was permanently replaced or its surface disposed.
	disposed atomic.Bool
}

// levelsSweepInterval is how many frames apart dropUnusedMipmapLevels looks at the images. A level
// goes recent.Window to recent.Window+levelsSweepInterval frames after its last draw.
const levelsSweepInterval = recent.Window / 4

// pixelCacheSweepInterval is how many frames apart dropUnusedPixelCaches looks at the images.
const pixelCacheSweepInterval = recent.Window / 4

// theLevelsRegistry holds the images whose mipmaps hold levels, so that levels not drawn from for a
// while are dropped (see dropUnusedMipmapLevels). It holds them weakly: an image no one holds is
// not kept for its levels.
var theLevelsRegistry weakRegistry[Image]

// thePixelCacheRegistry holds the images whose pixel caches hold clean tiles, so that tiles not
// accessed for a while are dropped (see dropUnusedPixelCaches).
var thePixelCacheRegistry weakRegistry[Image]

// registerLevels adds i to theLevelsRegistry if its mipmap holds levels. i's mutex must be held.
func (i *Image) registerLevels() {
	if i.inLevelsRegistry || len(i.levels) == 0 {
		return
	}
	i.inLevelsRegistry = true
	theLevelsRegistry.add(i)
}

// unregisterLevels removes i from theLevelsRegistry. i's mutex must be held.
func (i *Image) unregisterLevels() {
	if !i.inLevelsRegistry {
		return
	}
	i.inLevelsRegistry = false
	theLevelsRegistry.removeValue(i)
}

// dropUnusedMipmapLevels drops the mipmap levels not drawn from for a while, of every image that
// holds some. It is a frame sweeper, and looks at the images only every levelsSweepInterval
// frames, as no level can expire sooner. No image's mutex may be held.
func dropUnusedMipmapLevels(now int64) {
	theLevelsRegistry.sweep(now, levelsSweepInterval, func(img *Image, p weak.Pointer[Image]) {
		img.mu.Lock()
		if !img.dropUnusedLevels(now) && img.inLevelsRegistry {
			img.inLevelsRegistry = false
			theLevelsRegistry.remove(p)
		}
		img.mu.Unlock()
	})
}

// registerPixelCache adds i to thePixelCacheRegistry if it is not already registered.
// i's mutex must be held.
func (i *Image) registerPixelCache() {
	if i.inPixelCacheRegistry {
		return
	}
	i.inPixelCacheRegistry = true
	thePixelCacheRegistry.add(i)
}

// unregisterPixelCache removes i from thePixelCacheRegistry. i's mutex must be held.
func (i *Image) unregisterPixelCache() {
	if !i.inPixelCacheRegistry {
		return
	}
	i.inPixelCacheRegistry = false
	thePixelCacheRegistry.removeValue(i)
}

// dropUnusedPixelCaches drops clean pixel-cache tiles not accessed for a while, of every image
// that holds some. Dirty tiles (needsWriteBack) and pending dots are never discarded.
// It is a frame sweeper; no image's mutex may be held.
func dropUnusedPixelCaches(now int64) {
	thePixelCacheRegistry.sweep(now, pixelCacheSweepInterval, func(img *Image, p weak.Pointer[Image]) {
		img.mu.Lock()
		if !img.cache.dropUnused(now) && img.inPixelCacheRegistry {
			img.inPixelCacheRegistry = false
			thePixelCacheRegistry.remove(p)
		}
		img.mu.Unlock()
	})
}

// NewImage returns an RGBA8 image.
func NewImage(width, height int, imageType atlas.ImageType) *Image {
	return NewImageWithFormat(width, height, imageType, graphicsdriver.PixelFormatRGBA8)
}

// NewImageWithFormat returns an image of the given pixel format. WritePixels and ReadPixels take
// pixels in that format.
func NewImageWithFormat(width, height int, imageType atlas.ImageType, format graphicsdriver.PixelFormat) *Image {
	i := newImage(atlas.NewImageWithFormat(width, height, imageType, format), width, height, imageType)
	i.format = format
	return i
}

// NewDepthImage returns an unmanaged image of the given pixel format with a 32-bit float depth buffer.
func NewDepthImage(width, height int, format graphicsdriver.PixelFormat) *Image {
	i := newImage(atlas.NewDepthImage(width, height, format), width, height, atlas.ImageTypeUnmanaged)
	i.format = format
	return i
}

// Format returns the image's pixel format.
func (i *Image) Format() graphicsdriver.PixelFormat {
	return i.format
}

// NewScreenImage returns the image presented on surface.
func NewScreenImage(width, height int, surface graphicsdriver.Surface) *Image {
	i := newImage(atlas.NewScreenImage(width, height, surface), width, height, atlas.ImageTypeScreen)
	i.readable = graphicscommand.ScreenReadable(surface)
	return i
}

// IsInvalidated reports whether i's backing image failed to be created, or its creation was
// rolled back with a failed command batch, so i can never be drawn to or presented and must be
// replaced. It is safe to call from any goroutine.
func (i *Image) IsInvalidated() bool {
	return i.img.IsInvalidated()
}

// InvalidateOnLostDraw makes i, an unmanaged image, invalidated once a DrawTriangles to it from now on
// does not take effect, such as in a frame that fails.
func (i *Image) InvalidateOnLostDraw() {
	i.img.InvalidateOnLostDraw()
}

// CanBeSource reports whether i can be a rendering source: every image can but a screen whose
// graphics driver cannot read it, or a disposed screen image.
func (i *Image) CanBeSource() bool {
	if i.disposed.Load() {
		return false
	}
	return i.imageType != atlas.ImageTypeScreen || i.readable
}

// Size returns the image's size in pixels.
func (i *Image) Size() (width, height int) {
	return i.width, i.height
}

func newImage(img *atlas.Image, width, height int, imageType atlas.ImageType) *Image {
	i := &Image{
		img:       img,
		width:     width,
		height:    height,
		imageType: imageType,
		id:        lastImageID.Add(1),
		lastBlend: graphicsdriver.BlendSourceOver,
	}
	i.cache.init(i, width, height, img.Format().BytesPerPixel())
	return i
}

// imagesLocker locks the mutexes of a destination image and its source images.
//
// The mutexes are locked in the order of the image IDs, so that two draws in the opposite
// directions cannot deadlock each other.
type imagesLocker struct {
	imgs  [graphics.ShaderSrcImageCount + 1]*Image
	count int
}

func (l *imagesLocker) lock(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image) {
	// Most draws have one source. Order the two by id as the sort below does, without sorting.
	if onlyFirst(srcs) {
		src := srcs[0]
		switch {
		case src == nil || src == dst:
			l.imgs[0] = dst
			l.count = 1
		case dst.id < src.id:
			l.imgs[0], l.imgs[1] = dst, src
			l.count = 2
		default:
			l.imgs[0], l.imgs[1] = src, dst
			l.count = 2
		}
		for _, img := range l.imgs[:l.count] {
			img.mu.Lock()
		}
		return
	}

	l.imgs[0] = dst
	copy(l.imgs[1:], srcs[:])

	// Sorting gathers the nil sources at the end, and puts duplicates next to each other.
	// One Image is shared by an image and its sub-images, so a source can be the same as the
	// destination or another source, and locking the same mutex twice would deadlock.
	slices.SortFunc(l.imgs[:], func(a, b *Image) int {
		switch {
		case a == b:
			return 0
		case a == nil:
			return 1
		case b == nil:
			return -1
		default:
			return cmp.Compare(a.id, b.id)
		}
	})
	imgs := slices.Compact(l.imgs[:])
	if imgs[len(imgs)-1] == nil {
		imgs = imgs[:len(imgs)-1]
	}

	l.count = len(imgs)
	for _, img := range imgs {
		img.mu.Lock()
	}
}

// onlyFirst reports whether srcs has no image but the first.
func onlyFirst(srcs [graphics.ShaderSrcImageCount]*Image) bool {
	for _, src := range srcs[1:] {
		if src != nil {
			return false
		}
	}
	return true
}

func (l *imagesLocker) unlock() {
	for _, img := range slices.Backward(l.imgs[:l.count]) {
		img.mu.Unlock()
	}
}

func (i *Image) Deallocate() {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.external {
		if i.disposed.Swap(true) {
			return
		}
		i.deallocateLevels()
		i.unregisterLevels()
		i.img.Deallocate()
		return
	}
	if i.disposed.Load() {
		return
	}
	i.deallocateLevels()
	i.unregisterLevels()
	i.img.Deallocate()
	i.cache.deallocate()
	i.unregisterPixelCache()
}

// Dispose permanently deallocates i so that subsequent operations on it are no-ops and never
// re-allocate its backend. Used when a screen image is replaced on resize or its surface disposed.
func (i *Image) Dispose() {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.disposed.Swap(true) {
		return
	}
	i.deallocateLevels()
	i.unregisterLevels()
	i.img.Deallocate()
	i.cache.deallocate()
	i.unregisterPixelCache()
}

// DrawTriangles draws triangles from srcs. It changes vertices in place: copying them is the
// caller's.
func (i *Image) DrawTriangles(srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *atlas.Shader, uniforms []uint32, canSkipMipmap bool) {
	var l imagesLocker
	l.lock(i, srcs)
	defer l.unlock()

	i.drawTriangles(srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms, canSkipMipmap)
}

// drawTriangles must be called with the mutexes of the image and the source images locked.
func (i *Image) drawTriangles(srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *atlas.Shader, uniforms []uint32, canSkipMipmap bool) {
	if i.external {
		panic("render: cannot draw into an external image")
	}
	// An NV12 image is two planes, drawn from as sources 0 and 1 by one of the NV12 shaders, which
	// the caller draws with: it is the first source, and the second, where its chroma plane goes
	// (see atlas.Image.DrawTriangles), is free.
	for k, src := range srcs {
		if src == nil || !src.nv12 {
			continue
		}
		if k != 0 {
			panic("render: Image.DrawTriangles: an NV12 external image must be the first source")
		}
		if srcs[1] != nil {
			panic("render: Image.DrawTriangles: the second source must be free for the chroma plane of an NV12 external image")
		}
	}
	if i.disposed.Load() {
		return
	}
	for _, src := range srcs {
		if src != nil && src.disposed.Load() {
			return
		}
	}

	i.lastBlend = blend

	if len(indices) == 0 {
		return
	}

	// The level every source is drawn from: 0, the image itself, unless the draw shrinks the
	// first source and every mipmap-capable source's region is aligned for that level.
	var level int
	if !canSkipMipmap && srcs[0] != nil && !srcs[0].external && canUseMipmap(srcs[0].imageType) {
		level = mipmapLevelFor(vertices, indices)
		if level > 0 {
			readsSrcRegions := shader != nil && shader.Program() != nil && shader.Program().ReadsSrcRegions
			for k, src := range srcs {
				if src == nil || src.external || !canUseMipmap(src.imageType) {
					continue
				}
				level = clampMipmapLevelForMode(srcRegions[k], src.width, src.height, level, readsSrcRegions)
				if level == 0 {
					break
				}
			}
		}
	}

	var imgs [graphics.ShaderSrcImageCount]*atlas.Image
	var scaledSrc0 bool
	for k, src := range srcs {
		if src == nil {
			continue
		}
		if src == i {
			panic("render: Image.DrawTriangles: source images must be different from the receiver")
		}
		// src's pending pixel writes have to be applied to the GPU, but its cache doesn't have to
		// be cleared since src is not modified here.
		if !src.external {
			src.cache.writeBackPixelsIfNeeded(src.img)
		}
		imgs[k] = src.img
		if level == 0 || src.external || !canUseMipmap(src.imageType) {
			continue
		}
		if img := src.level(level); img != nil {
			imgs[k] = img
			srcRegions[k] = scaleMipmapRegion(srcRegions[k], level, sizeForLevel(src.width, level), sizeForLevel(src.height, level))
			if k == 0 {
				scaledSrc0 = true
			}
		}
	}
	if scaledSrc0 {
		s := float32(int(1) << level)
		for j := 0; j < len(vertices); j += graphics.VertexFloatCount {
			vertices[j+2] /= s
			vertices[j+3] /= s
		}
	}

	i.cache.writeBackPixelsBeforeReset(i.img)
	i.hasScreenWritePixels = false
	i.img.DrawTriangles(imgs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms)

	// After rendering, the pixel cache and the levels are no longer valid.
	i.cache.reset()
	i.markLevelsDirty()

	if level != 0 {
		for _, src := range srcs {
			if src != nil {
				src.registerLevels()
			}
		}
	}
}

// WritePixel replaces the single pixel at (x, y). For an A8 image, pix[0] is the alpha byte.
func (i *Image) WritePixel(x, y int, pix [4]byte) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.external {
		panic("render: cannot modify an external image")
	}
	if i.disposed.Load() {
		return
	}
	i.cache.writePixel(i.img, x, y, pix)
	i.markLevelsDirty()
}

// WritePixels replaces the pixels of region.
func (i *Image) WritePixels(pix []byte, region image.Rectangle) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.external {
		panic("render: cannot modify an external image")
	}
	if i.disposed.Load() {
		return
	}
	if l := i.cache.bpp * region.Dx() * region.Dy(); len(pix) != l {
		panic(fmt.Sprintf("render: len(pix) was %d but must be %d", len(pix), l))
	}
	i.cache.writePixels(i.img, pix, region)
	if i.imageType == atlas.ImageTypeScreen && !region.Empty() && (region.Dx() != 1 || region.Dy() != 1) {
		i.hasScreenWritePixels = true
	}
	i.markLevelsDirty()
}

// flushPixelCache writes back any pending CPU-side pixel writes (dots or dirty cached tiles)
// to i's GPU backing image.
func (i *Image) flushPixelCache() {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.external || i.disposed.Load() {
		return
	}
	wroteTile := i.cache.writeBackPixelsIfNeeded(i.img)
	if i.imageType == atlas.ImageTypeScreen && (wroteTile || i.hasScreenWritePixels) {
		i.hasScreenWritePixels = false
		// Screen WritePixels uploads are buffered in graphicscommand and would be deferred past
		// Flush(true) when no other draw command was enqueued for the frame. Enqueue a no-op
		// callback so commandQueueManager.detach sees GPU work and uploads before present.
		atlas.EnqueueCallback(func(bool) {})
	}
}

// ReadPixel returns the raw bytes of the single pixel at (x, y). For an A8 image, the alpha byte
// is in the returned array's element 0.
func (i *Image) ReadPixel(x, y int) [4]byte {
	pix, err := readPixel(i, x, y)
	if err != nil {
		if panicOnErrorOnReadingPixels {
			panic(err)
		}
		setError(err)
		return [4]byte{}
	}
	return pix
}

func (i *Image) ReadPixels(pixels []byte, region image.Rectangle) {
	if err := readPixels(i, pixels, region); err != nil {
		if panicOnErrorOnReadingPixels {
			panic(err)
		}
		setError(err)
	}
}

func (i *Image) readPixel(x, y int) ([4]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.disposed.Load() {
		return [4]byte{}, nil
	}
	if i.external {
		var pix [4]byte
		if x < 0 || y < 0 || x >= i.width || y >= i.height {
			return pix, nil
		}
		if i.nv12 {
			err := i.readNV12Locked(pix[:], image.Rect(x, y, x+1, y+1))
			return pix, err
		}
		_, err := i.img.ReadPixels(driver, pix[:i.format.BytesPerPixel()], image.Rect(x, y, x+1, y+1))
		return pix, err
	}
	return i.cache.readPixel(i.img, driver, x, y)
}

func (i *Image) readPixels(pixels []byte, region image.Rectangle) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.disposed.Load() {
		clear(pixels)
		return nil
	}
	if i.external {
		if i.nv12 {
			return i.readNV12Locked(pixels, region)
		}
		_, err := i.img.ReadPixels(driver, pixels, region)
		return err
	}
	return i.cache.readPixels(i.img, driver, pixels, region)
}

// Clear clears the whole image.
func (i *Image) Clear() {
	i.Fill(0, 0, 0, 0, image.Rect(0, 0, i.width, i.height))
}

// ClearDepth clears the image's depth buffer in region to depth.
// It is a no-op if the image is disposed, region is empty, or the image has no depth buffer.
func (i *Image) ClearDepth(depth float32, region image.Rectangle) {
	if region.Empty() {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.disposed.Load() {
		return
	}
	i.img.ClearDepth(depth, region)
}

// Fill fills region with the premultiplied color (r, g, b, a). An A8 image keeps a.
func (i *Image) Fill(r, g, b, a float32, region image.Rectangle) {
	if i.format == graphicsdriver.PixelFormatA8 {
		// A draw into an A8 image stores red: draw (a, a, a, a).
		r, g, b = a, a, a
	}

	// The white image is not locked: it is never modified after the initialization, and a fill
	// skips mipmaps, so drawing from it cannot modify it.
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.external {
		panic("render: cannot modify an external image")
	}
	if i.disposed.Load() {
		return
	}

	white := whiteImage.Load()
	q := graphics.QuadInstanceFromSrcAndScale(
		1, 1, float32(white.width-1), float32(white.height-1),
		float32(i.width), float32(i.height), 0, 0,
		r, g, b, a,
	)

	blend := graphicsdriver.BlendCopy
	// If possible, use BlendSourceOver to encourage batching (#2817).
	if a == 1 && i.lastBlend == graphicsdriver.BlendSourceOver {
		blend = graphicsdriver.BlendSourceOver
	}
	i.lastBlend = blend

	sr := image.Rect(0, 0, white.width, white.height)
	i.cache.writeBackPixelsBeforeReset(i.img)
	i.hasScreenWritePixels = false
	i.img.DrawQuad(white.img, q, blend, region, sr, atlas.NearestFilterShader())
	i.cache.reset()
	i.markLevelsDirty()
}
