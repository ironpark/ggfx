// Copyright 2014 Hajime Hoshi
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
	"fmt"
	"image"
	"image/color"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/bridge"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// Image represents a rectangle set of pixels.
// The pixel format is alpha-premultiplied RGBA, or alpha only for an image made with
// [PixelFormatAlpha], which still reads and writes as RGBA through the image.Image interfaces.
// Image implements the standard image.Image and draw.Image interfaces.
type Image struct {
	// addr holds self to check copying.
	// See strings.Builder for similar examples.
	addr     *Image
	image    *render.Image
	original *Image

	// geom is an original image's bounds. It is valid only when the image is not a sub-image.
	// [Image.SetOrigin] replaces it with a new snapshot, so that a reader gets the bounds whole
	// without a lock, and each snapshot is an origin generation of the image.
	geom atomic.Pointer[imageGeometry]

	// bounds is a sub-image's region, in the coordinates of its original image's origin
	// generation originGeom. Both are valid only when the image is a sub-image and never change
	// until [Image.Recycle].
	bounds     image.Rectangle
	originGeom *imageGeometry

	// subImageCache is a cache for sub-images.
	// subImageCache is valid only when the image is not a sub-image.
	subImageCache map[image.Rectangle]*Image

	// subImageGCLastTick is the last tick when old sub images are removed from the cache.
	subImageGCLastTick int64

	// inSubImageCacheRegistry reports whether the image is registered in theSubImageCacheRegistry.
	// Protected by subImageCacheM.
	inSubImageCacheRegistry bool

	// subImageCacheM is a mutex for subImageCache, subImageGCLastTick, and inSubImageCacheRegistry.
	// subImageCache can be accessed from the image and its sub-images at the same time,
	// so the map must be protected by a mutex.
	subImageCacheM sync.Mutex

	// atime is the last access time.
	// atime needs to be an atomic value since a sub-image atime can be accessed from its original image.
	atime atomic.Int64

	// recyclable reports whether the image was created via [Image.RecyclableSubImage]
	// and can be returned to the pool via [Image.Recycle].
	recyclable bool

	// pending is the work ggfx's own packages deferred on the image, run before its next use (see
	// image_usage.go). It is valid only when the image is not a sub-image.
	pending bridge.Pending[*Image]

	// hasPending reports whether pending is not nil, readable without pendingM so that a use skips
	// the lock when there is nothing pending.
	hasPending atomic.Bool

	// pendingM is a mutex for pending.
	pendingM sync.Mutex

	// Do not add a 'buffering' member that are resolved lazily.
	// This tends to forget resolving the buffer easily (#2362).
}

func (i *Image) copyCheck() {
	if i.addr != i {
		panic("ggfx: illegal use of non-zero Image copied by value")
	}
}

func (i *Image) updateAccessTime() {
	i.atime.Store(render.Tick())
}

func (i *Image) isDisposed() bool {
	return i.image == nil
}

func (i *Image) isSubImage() bool {
	return i.original != nil
}

// imageGeometry is an immutable snapshot of an original image's bounds: an origin generation.
// [Image.SetOrigin] publishes a new one, even for an origin used before, and a sub-image keeps the
// one it was made under.
type imageGeometry struct {
	bounds image.Rectangle
}

func newImageGeometry(bounds image.Rectangle) *imageGeometry {
	return &imageGeometry{bounds: bounds}
}

// geometry returns the image's bounds and the origin of its *render.Image, the Min of its
// original image's bounds, from one snapshot.
//
// geometry panics if the image is disposed, or if it is a sub-image made before the last
// [Image.SetOrigin] of its original image: its coordinates are of an origin the image no longer
// has, and would address pixels outside the image, of other images sharing its texture.
func (i *Image) geometry() (bounds image.Rectangle, origin image.Point) {
	if i.isDisposed() {
		panic("ggfx: the image is already disposed")
	}
	if i.isSubImage() {
		if i.original.geom.Load() != i.originGeom {
			panic("ggfx: the sub-image is used after SetOrigin was called on its original image; make a new sub-image instead")
		}
		return i.bounds, i.originGeom.bounds.Min
	}
	b := i.geom.Load().bounds
	return b, b.Min
}

// positionOffsetF32 returns the offset that converts a position in the *Image coordinate to
// the *render.Image coordinate by addition.
//
// The offset is the negated origin, so adding it to x equals x - origin exactly.
func (i *Image) positionOffsetF32() (float32, float32) {
	_, origin := i.geometry()
	return -float32(origin.X), -float32(origin.Y)
}

// adjustedBounds returns the image's bounds in the *render.Image coordinate.
func (i *Image) adjustedBounds() image.Rectangle {
	b, origin := i.geometry()
	if b.Empty() {
		return image.Rectangle{}
	}
	return b.Sub(origin)
}

// Bounds returns the bounds of the image.
//
// Bounds implements the standard image.Image's Bounds.
//
// Bounds panics if the image is disposed, or if it is a sub-image made before the last
// [Image.SetOrigin] of its original image.
func (i *Image) Bounds() image.Rectangle {
	b, _ := i.geometry()
	return b
}

// SetOrigin moves the image's logical origin to origin while preserving its
// width, height, and pixel contents. Its Bounds become
// image.Rect(origin.X, origin.Y, origin.X+w, origin.Y+h).
//
// SetOrigin is intended for reusing a pooled offscreen image at different
// coordinates without allocating a new GPU texture. It must only be called on
// a non-disposed original image (not a sub-image); it panics otherwise.
//
// A call that changes the origin invalidates every sub-image made from the image before it,
// including those of [Image.RecyclableSubImage]: any later use of one of them but
// [Image.Recycle] panics, even after the origin is set back. Make new sub-images after SetOrigin.
// Reading the bounds is safe while SetOrigin runs on another goroutine, and the region a use
// draws to, writes or reads never leaves the image. Positions a caller computed for one origin
// are still taken in whichever origin the use sees, so a use racing SetOrigin is the caller's
// to avoid.
func (i *Image) SetOrigin(origin image.Point) {
	i.copyCheck()
	if i.isDisposed() {
		panic("ggfx: the image is already disposed")
	}
	if i.isSubImage() {
		panic("ggfx: SetOrigin cannot be called on a sub-image")
	}
	if i.geom.Load().bounds.Min == origin {
		return
	}
	// The pending work was recorded in the current origin's coordinates.
	i.flushPending()

	i.subImageCacheM.Lock()
	defer i.subImageCacheM.Unlock()
	b := i.geom.Load().bounds
	if b.Min == origin {
		return
	}
	i.clearSubImageCacheLocked()
	i.geom.Store(newImageGeometry(b.Sub(b.Min).Add(origin)))
}

// CanBeSource reports whether the image can be the source of a draw, such as the image given to
// [Image.DrawImage]. Every image can but a screen whose graphics driver cannot sample it: the
// screen of a Metal surface can, and a draw from it reads what the frame drew to it before. A
// sub-image answers for its image. A disposed image cannot.
func (i *Image) CanBeSource() bool {
	return !i.isDisposed() && i.image.CanBeSource()
}

// ColorModel returns the color model of the image.
//
// ColorModel implements the standard image.Image's ColorModel.
func (i *Image) ColorModel() color.Model {
	return color.RGBAModel
}

// Deallocate clears the image and deallocates the internal state of the image.
// Even after Deallocate is called, the image is still available.
// In this case, the image's internal state is allocated again.
//
// Usually, you don't have to call Deallocate since the internal state is automatically released by GC.
// However, if you are sure that the image is no longer used but not sure how this image object is referred,
// you can call Deallocate to make sure that the internal state is deallocated.
//
// If the image is a sub-image, Deallocate does nothing.
//
// If the image is disposed, Deallocate does nothing.
//
// An external image from [NewExternalDMABufImage] is the exception: Deallocate releases it
// for good, and it is not allocated again. Draws from it afterwards draw nothing.
func (i *Image) Deallocate() {
	i.copyCheck()

	if i.isDisposed() {
		return
	}
	if i.isSubImage() {
		return
	}
	i.clearSubImageCache()
	i.discardPending()
	i.image.Deallocate()
}

// discardPending cancels the image's pending work, if any, without running it. The work empties
// the slot itself under its own lock so that pooled state is safely returned.
func (i *Image) discardPending() {
	i = originalImage(i)
	if p := i.pendingWork(); p != nil {
		p.DiscardPending(i)
	}
}

// MaxImageSize returns the device-dependent maximum width and height of an image in pixels.
//
// MaxImageSize returns 0 before the graphics driver is initialized.
func MaxImageSize() int {
	return atlas.MaxImageSize()
}

// NewImage returns an empty image.
//
// If width or height is less than 1, NewImage panics.
// If width or height is more than [MaxImageSize], NewImage panics when the image is used.
//
// NewImage should be called only when necessary.
// For example, avoid calling NewImage every frame.
// Reusing the same image by Clear is much more efficient than creating a new image.
//
// NewImage panics once host.Terminate was called.
func NewImage(width, height int) *Image {
	return newImage(image.Rect(0, 0, width, height), atlas.ImageTypeRegular, PixelFormatRGBA, false)
}

// NewImageOptions represents options for NewImage.
type NewImageOptions struct {
	// Unmanaged represents whether the image is unmanaged or not.
	// The default (zero) value is false, that means the image is managed.
	//
	// An unmanaged image is never on an internal automatic texture atlas.
	// A regular image with both sides at most 1024 px shares an internal texture atlas, located
	// automatically by ggfx; larger regular images get their own texture.
	// Unmanaged is useful when you want finer controls over the image for performance and memory reasons.
	Unmanaged bool

	// Format is the image's pixel format. The default (zero) value is PixelFormatRGBA.
	// See [PixelFormatAlpha].
	Format PixelFormat

	// Depth specifies whether the image has a 32-bit float depth buffer attachment.
	// When Depth is true, the image is always allocated as an isolated unmanaged render target
	// (never placed on an internal texture atlas) and its depth buffer can be cleared with
	// [Image.ClearDepth] and tested/written via [DrawTrianglesShaderOptions].
	Depth bool
}

// NewImageWithOptions returns an empty image with the given bounds and the options.
//
// If width or height is less than 1, NewImageWithOptions panics.
// If width or height is more than [MaxImageSize], NewImageWithOptions panics when the image is used.
//
// The rendering origin position is (0, 0) of the given bounds.
// If DrawImage is called on a new image created by NewImageOptions,
// for example, the center of scaling and rotating is (0, 0), that might not be an upper-left position.
//
// If options is nil, the default setting is used.
//
// NewImageWithOptions should be called only when necessary.
// For example, avoid calling NewImageWithOptions every frame.
// Reusing the same image by Clear is much more efficient than creating a new image.
//
// NewImageWithOptions panics once host.Terminate was called.
func NewImageWithOptions(bounds image.Rectangle, options *NewImageOptions) *Image {
	imageType := atlas.ImageTypeRegular
	format := PixelFormatRGBA
	var depth bool
	if options != nil {
		if options.Unmanaged || options.Depth {
			imageType = atlas.ImageTypeUnmanaged
		}
		format = options.Format
		depth = options.Depth
	}
	return newImage(bounds, imageType, format, depth)
}

// What ggfx/host, ggfx/vector and ggfx/remote need of Image that is not exported goes through the
// bridge: host makes the Image of a surface's screen, vector runs its pending fills when an image
// is used, and remote replays an app's draws onto an image of the viewer's.
func init() {
	bridge.SetImageHooks(&bridge.ImageHooks[*Image]{
		ScreenImage: func(cur *Image, img *render.Image) *Image {
			if cur != nil && cur.image == img {
				return cur
			}
			width, height := img.Size()
			i := &Image{image: img}
			i.geom.Store(newImageGeometry(image.Rect(0, 0, width, height)))
			i.addr = i
			return i
		},
		Original:       originalImage,
		SetPending:     (*Image).setPending,
		Pending:        (*Image).pendingWork,
		ClearPending:   (*Image).clearPending,
		DiscardPending: (*Image).discardPending,
		Render:         func(i *Image) *render.Image { return originalImage(i).image },
	})
}

func newImage(bounds image.Rectangle, imageType atlas.ImageType, format PixelFormat, depth bool) *Image {
	if render.Terminated() {
		panic("ggfx: NewImage cannot be called after Terminate")
	}

	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 {
		panic(fmt.Sprintf("ggfx: width at NewImage must be positive but %d", width))
	}
	if height <= 0 {
		panic(fmt.Sprintf("ggfx: height at NewImage must be positive but %d", height))
	}
	if format != PixelFormatRGBA && format != PixelFormatAlpha {
		panic(fmt.Sprintf("ggfx: unknown pixel format %d at NewImage", int(format)))
	}

	i := &Image{}
	if depth {
		i.image = render.NewDepthImage(width, height, graphicsdriver.PixelFormat(format))
	} else {
		i.image = render.NewImageWithFormat(width, height, imageType, graphicsdriver.PixelFormat(format))
	}
	i.geom.Store(newImageGeometry(bounds))
	i.addr = i
	return i
}

// NewImageFromImage creates a new image with the given image (source).
//
// If source's width or height is less than 1, NewImageFromImage panics.
// If source's width or height is more than [MaxImageSize], NewImageFromImage panics when the image is used.
//
// NewImageFromImage should be called only when necessary.
// For example, avoid calling NewImageFromImage every frame.
// Reusing the same image by Clear and WritePixels is much more efficient than creating a new image.
//
// NewImageFromImage panics once host.Terminate was called.
//
// The returned image's upper-left position is always (0, 0). The source's bounds are not respected.
func NewImageFromImage(source image.Image) *Image {
	return NewImageFromImageWithOptions(source, nil)
}

// NewImageFromImageOptions represents options for NewImageFromImage.
type NewImageFromImageOptions struct {
	// Unmanaged represents whether the image is unmanaged or not.
	// The default (zero) value is false, that means the image is managed.
	//
	// An unmanaged image is never on an internal automatic texture atlas.
	// A regular image with both sides at most 1024 px shares an internal texture atlas, located
	// automatically by ggfx; larger regular images get their own texture.
	// Unmanaged is useful when you want finer controls over the image for performance and memory reasons.
	Unmanaged bool

	// PreserveBounds represents whether the new image's bounds are the same as the given image.
	// The default (zero) value is false, that means the new image's upper-left position is adjusted to (0, 0).
	PreserveBounds bool

	// Format is the new image's pixel format. The default (zero) value is PixelFormatRGBA.
	//
	// With PixelFormatAlpha, the new image takes the alpha channel of the source, whatever its
	// type: an *image.Alpha is copied as it is, and an *Image of PixelFormatRGBA is drawn
	// through a shader that keeps its alpha.
	Format PixelFormat
}

// NewImageFromImageWithOptions creates a new image with the given image (source) with the given options.
//
// If source's width or height is less than 1, NewImageFromImageWithOptions panics.
// If source's width or height is more than [MaxImageSize], NewImageFromImageWithOptions panics when the image is used.
//
// If options is nil, the default setting is used.
//
// NewImageFromImageWithOptions should be called only when necessary.
// For example, avoid calling NewImageFromImageWithOptions every frame.
// Reusing the same image by Clear and WritePixels is much more efficient than creating a new image.
//
// NewImageFromImageWithOptions panics once host.Terminate was called.
func NewImageFromImageWithOptions(source image.Image, options *NewImageFromImageOptions) *Image {
	if options == nil {
		options = &NewImageFromImageOptions{}
	}

	var r image.Rectangle
	if options.PreserveBounds {
		r = source.Bounds()
	} else {
		size := source.Bounds().Size()
		r = image.Rect(0, 0, size.X, size.Y)
	}
	i := NewImageWithOptions(r, &NewImageOptions{
		Unmanaged: options.Unmanaged,
		Format:    options.Format,
	})

	// If the given image is a *ggfx.Image, use DrawImage instead of reading pixels from the source.
	// This works even before the first frame.
	if source, ok := source.(*Image); ok {
		var geoM GeoM
		if options.PreserveBounds {
			b := source.Bounds()
			geoM.Translate(float64(b.Min.X), float64(b.Min.Y))
		}
		if options.Format == PixelFormatAlpha && source.Format() != PixelFormatAlpha {
			if !source.isDisposed() && source.image.IsNV12() {
				// NV12 images carry no alpha channel (always opaque 1.0); validate source
				// geometry (e.g. stale sub-image) and fill the alpha destination opaque directly
				// rather than routing through DrawRectShader, which rejects NV12 sources.
				_, _ = source.geometry()
				if !source.Bounds().Empty() {
					i.Fill(color.Alpha{A: 0xff})
				}
				return i
			}
			// A draw into an alpha image keeps red: draw the source's alpha as (a, a, a, a).
			size := source.Bounds().Size()
			op := &DrawRectShaderOptions{GeoM: geoM, Blend: BlendCopy}
			op.Images[0] = source
			i.DrawRectShader(size.X, size.Y, alphaShader(), op)
			return i
		}
		i.DrawImage(source, &DrawImageOptions{GeoM: geoM})
		return i
	}

	if options.Format == PixelFormatAlpha {
		i.WritePixels(imageToAlpha(source))
		return i
	}
	i.WritePixels(imageToBytes(source, true))
	return i
}
