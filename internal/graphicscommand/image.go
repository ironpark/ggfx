// Copyright 2016 Hajime Hoshi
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

package graphicscommand

import (
	"cmp"
	"fmt"
	"image"
	"slices"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/debug"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// Image represents an image that is implemented with OpenGL.
type Image struct {
	image          graphicsdriver.Image
	state          proxyState
	width          int
	height         int
	internalWidth  int
	internalHeight int
	screen         bool
	depth          bool

	// invalidated mirrors state == proxyFailed for readers off the render thread (see
	// IsInvalidated). It is set only by markFailed (directly or through markContentLost), on the
	// render thread, and never cleared: a failed proxy never becomes live again.
	invalidated atomic.Bool

	// format is the format of the image's pixels, and of the pixels of WritePixels and ReadPixels.
	format graphicsdriver.PixelFormat

	// readable reports whether the screen image can be a rendering source (see ScreenReadable).
	readable bool

	// screenFlipsY reports whether a draw to the screen image takes the projection with Y flipped
	// (see graphicsdriver.Surface.FlipsY).
	screenFlipsY bool

	// attribute is used only for logs.
	attribute string

	// id is an identifier for the image. This is used only when dumping the information.
	id int

	// bufferedWritePixelsArgs are the writes not enqueued yet, bufferedBounds the union of their
	// regions, or more, and bufferedCells a lazily-allocated cell occupancy bitmask for O(1)
	// disjoint checks once len(bufferedWritePixelsArgs) > writeCellsThreshold. No write stays
	// buffered past the next flush that gives the GPU work (see commandQueueManager.detach).
	bufferedWritePixelsArgs []writePixelsCommandArgs
	bufferedBounds          image.Rectangle
	bufferedCells           writeCells

	// listedForFlush reports whether the image is in the queue manager's bufferedImages.
	listedForFlush bool

	// pendingWrite is the last write-pixels command enqueued for the image, which later writes may
	// join while it is in the current queue, of generation pendingWriteGeneration. touched is the
	// regions of the image the commands enqueued after it read or draw into; a write that overlaps
	// none of them can join pendingWrite, as running it there instead of now changes nothing.
	pendingWrite           *writePixelsCommand
	pendingWriteGeneration uint64
	touched                touchedSet
}

var nextImageID atomic.Int64

func genNextImageID() int {
	return int(nextImageID.Add(1))
}

// markFailed demotes i to proxyFailed after its driver image could not be created (or its
// creation was discarded with the batch). It must be called on the render thread.
func (i *Image) markFailed() {
	i.image = nil
	i.state = proxyFailed
	i.invalidated.Store(true)
}

// markContentLost invalidates i, whose driver image is live but no longer holds what the commands
// queued for it say: a content-defining command for it (see writePixelsCommand and
// DrawTrianglesOrInvalidate) did not take effect. Its driver image is released, and i becomes
// failed like a proxy whose creation failed, so every later access reports an error instead of
// drawing stale or blank pixels. It must be called on the render thread with a live driver.
func (i *Image) markContentLost() {
	if i.state != proxyLive {
		return
	}
	if i.image != nil {
		i.image.Dispose()
	}
	i.markFailed()
}

// IsInvalidated reports whether i's driver image failed to be created, its creation was rolled
// back with a failed batch, or its content was lost because a content-defining command for it
// did not take effect, so i can never be drawn to or read again and must be replaced. It is safe
// to call from any goroutine.
func (i *Image) IsInvalidated() bool {
	return i.invalidated.Load()
}

// NewImage returns a new RGBA8 image. The pixel data just after NewImage is undetermined.
// A non-nil surface makes the image the screen image of that surface.
func NewImage(width, height int, surface graphicsdriver.Surface, attribute string) *Image {
	return newImage(width, height, graphicsdriver.PixelFormatRGBA8, false, surface, attribute)
}

// NewImageWithFormat returns a new offscreen image of the given pixel format, which the driver
// must support (see SupportsPixelFormat). The pixel data just after NewImageWithFormat is
// undetermined.
func NewImageWithFormat(width, height int, format graphicsdriver.PixelFormat, attribute string) *Image {
	return newImage(width, height, format, false, nil, attribute)
}

// NewDepthImage returns a new offscreen image of the given pixel format with a 32-bit float depth
// buffer attachment.
func NewDepthImage(width, height int, format graphicsdriver.PixelFormat, attribute string) *Image {
	return newImage(width, height, format, true, nil, attribute)
}

func newImage(width, height int, format graphicsdriver.PixelFormat, depth bool, surface graphicsdriver.Surface, attribute string) *Image {
	i := &Image{
		width:     width,
		height:    height,
		screen:    surface != nil,
		depth:     depth,
		format:    format,
		readable:  surface != nil && ScreenReadable(surface),
		id:        genNextImageID(),
		attribute: attribute,
	}
	if surface != nil {
		i.screenFlipsY = surface.FlipsY()
	}
	c := &newImageCommand{
		result:    i,
		width:     width,
		height:    height,
		format:    format,
		depth:     depth,
		surface:   surface,
		attribute: attribute,
	}
	theCommandQueueManager.enqueueCommand(c)
	return i
}

// Format returns the format of the image's pixels.
func (i *Image) Format() graphicsdriver.PixelFormat {
	return i.format
}

// ScreenReadable reports whether the screen image of surface can be a rendering source. Only a
// driver whose screen is a texture it can sample says so; the others' screens are never a source.
func ScreenReadable(surface graphicsdriver.Surface) bool {
	r, ok := surface.(graphicsdriver.ReadableSurface)
	return ok && r.Readable()
}

// flushBufferedWritePixels makes the buffered writes run before the commands enqueued after this
// call. The writes join the image's pending write-pixels command, earlier in the queue, when no
// command since it read or drew into their regions; otherwise they make a new command. Hoisting
// writes this way lets a renderer that creates an image and draws it right away, as a text
// renderer does with each glyph, upload many images in one command rather than one each, with
// the draws between them merged.
func (i *Image) flushBufferedWritePixels() {
	if len(i.bufferedWritePixelsArgs) == 0 {
		return
	}

	w, h := i.InternalSize()
	if i.canJoinPendingWrite() {
		c := i.pendingWrite
		for _, arg := range i.bufferedWritePixelsArgs {
			c.args = appendReplacing(c.args, &c.bounds, &c.cells, w, h, arg)
		}
	} else {
		c := theCommandQueueManager.newWritePixelsCommand()
		c.dst = i
		c.args = append(c.args, i.bufferedWritePixelsArgs...)
		c.bounds = i.bufferedBounds
		if i.bufferedCells.active {
			// Transfer the populated cell mask in O(1) so subsequent joins avoid rebuilding it.
			c.cells, i.bufferedCells = i.bufferedCells, c.cells
			i.bufferedCells.reset()
		} else {
			c.cells.reset()
		}
		theCommandQueueManager.enqueueCommand(c)

		i.pendingWrite = c
		i.pendingWriteGeneration = theCommandQueueManager.generation
		i.touched.reset(w, h)
	}

	clear(i.bufferedWritePixelsArgs)
	i.bufferedWritePixelsArgs = keepSmall(i.bufferedWritePixelsArgs, maxKeptWrites)
	i.bufferedBounds = image.Rectangle{}
	if i.bufferedWritePixelsArgs == nil {
		i.bufferedCells.drop()
	} else {
		i.bufferedCells.reset()
	}
}

// appendReplacing appends arg to args, the writes of one image in order, and releases and removes
// the writes before it whose regions arg's covers. bounds is the union of the regions of args, or
// more, and is kept so: when arg's region misses it, no write is covered, and none is looked at.
// When cells is non-nil and len(args) > writeCellsThreshold, a 64x64 cell occupancy bitmask skips
// the linear scan in O(1) for disjoint uploads. The writes of args are not run yet: the pixels
// released are taken off the pending upload bytes.
func appendReplacing(args []writePixelsCommandArgs, bounds *image.Rectangle, cells *writeCells, width, height int, arg writePixelsCommandArgs) []writePixelsCommandArgs {
	if len(args) > 0 && arg.region.Overlaps(*bounds) {
		needScan := true
		if cells != nil {
			if !cells.active && len(args) > writeCellsThreshold {
				cells.activate(width, height, args)
			}
			if cells.active {
				needScan = cells.overlapsAndMark(arg.region)
			}
		}
		if needScan {
			var cur int
			for i := range args {
				if args[i].region.In(arg.region) {
					if n := args[i].pixels.Len(); n > 0 {
						theCommandQueueManager.pendingUploadBytes -= n
						args[i].pixels.Release()
					}
					continue
				}
				if cur != i {
					args[cur] = args[i]
				}
				cur++
			}
			if cur != len(args) {
				clear(args[cur:])
				args = args[:cur]
			}
		}
	} else if cells != nil && cells.active {
		cells.mark(arg.region)
	}
	if len(args) == 0 {
		*bounds = arg.region
		if cells != nil && cells.active {
			cells.reset()
		}
	} else {
		*bounds = bounds.Union(arg.region)
	}
	return append(args, arg)
}

// hasPendingWrite reports whether the image's pending write-pixels command is still in the current
// queue, so that later writes may join it.
func (i *Image) hasPendingWrite() bool {
	return i.pendingWrite != nil && i.pendingWriteGeneration == theCommandQueueManager.generation
}

// canJoinPendingWrite reports whether the buffered writes can join the pending write-pixels
// command: it is still in the current queue, and no command after it read or drew into the
// buffered regions.
func (i *Image) canJoinPendingWrite() bool {
	if !i.hasPendingWrite() {
		return false
	}
	for _, arg := range i.bufferedWritePixelsArgs {
		if i.touched.overlaps(arg.region) {
			return false
		}
	}
	return true
}

// Touch records that a command enqueued now reads or draws into region of the image, so that
// later writes to overlapping regions cannot be hoisted ahead of it.
func (i *Image) Touch(region image.Rectangle) {
	i.touch(region)
}

// touch records that a command enqueued now reads or draws into region of the image, if a later
// write could otherwise join the pending write-pixels command before it. An empty region stands
// for the whole image.
func (i *Image) touch(region image.Rectangle) {
	if !i.hasPendingWrite() {
		return
	}
	if region.Empty() {
		i.touched.addAll()
		return
	}
	// Filtering may read a pixel past the region's edges.
	i.touched.add(region.Inset(-1))
}

// discardBufferedWritePixels drops the buffered writes, giving back their pixels.
func (i *Image) discardBufferedWritePixels() {
	for idx := range i.bufferedWritePixelsArgs {
		if n := i.bufferedWritePixelsArgs[idx].pixels.Len(); n > 0 {
			theCommandQueueManager.pendingUploadBytes -= n
			i.bufferedWritePixelsArgs[idx].pixels.Release()
		}
	}
	clear(i.bufferedWritePixelsArgs)
	i.bufferedWritePixelsArgs = nil
	i.bufferedBounds = image.Rectangle{}
	i.bufferedCells.reset()
}

func (i *Image) Dispose() {
	i.discardBufferedWritePixels()
	i.bufferedCells.drop()
	i.pendingWrite = nil
	i.touched = touchedSet{}
	c := &disposeImageCommand{
		target: i,
	}
	theCommandQueueManager.enqueueCommand(c)
}

func (i *Image) InternalSize() (int, int) {
	if i.screen {
		return i.width, i.height
	}
	if i.internalWidth == 0 {
		i.internalWidth = graphics.InternalImageSize(i.width)
	}
	if i.internalHeight == 0 {
		i.internalHeight = graphics.InternalImageSize(i.height)
	}
	return i.internalWidth, i.internalHeight
}

// DrawTriangles draws triangles with the given image.
//
// The vertex floats are:
//
//	0: Destination X in pixels
//	1: Destination Y in pixels
//	2: Source X in pixels
//	3: Source Y in pixels
//	4: Color R [0.0-1.0]
//	5: Color G
//	6: Color B
//	7: Color A
//	8: Custom0
//	9: Custom1
//	10: Custom2
//	11: Custom3
//
// The elements whose indices are 2 and 3 are used for the source image position.
//
// If the source image is not specified, i.e., the first element of srcs is nil, the
// elements for the source image position are passed as they are.
//
// If the draw cannot run, for example because its shader or a source failed, it is skipped and
// the flush reports the error; i keeps its other content.
func (i *Image) DrawTriangles(srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	i.drawTriangles(srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms, false)
}

// DrawTrianglesOrInvalidate is DrawTriangles for a draw that defines content the caller relies on,
// such as an atlas copying images between pages or clearing a region it hands out: if the draw
// does not take effect (it is skipped, the driver rejects it, or a transactional driver rolls back
// its batch), i is invalidated (see IsInvalidated) rather than left looking valid with stale or
// blank pixels.
func (i *Image) DrawTrianglesOrInvalidate(srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	i.drawTriangles(srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms, true)
}

func (i *Image) drawTriangles(srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32, invalidateOnLoss bool) {
	for _, src := range srcs {
		if src == nil {
			continue
		}
		if src.screen && !src.readable {
			panic("graphicscommand: the screen image cannot be the rendering source")
		}
		src.flushBufferedWritePixels()
	}
	i.flushBufferedWritePixels()

	touchSources(srcs, srcRegions, shader)
	i.touch(dstRegion)

	theCommandQueueManager.enqueueDrawTrianglesCommand(i, srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms, invalidateOnLoss)
}

// touchSources records the reads of a draw with shader from srcs. A shader that is not
// region-bounded (see NewRegionBoundedShader) may read anywhere on its source textures, as
// src0_unsafe_at and textureLoad can, so the whole of each source is recorded as read; otherwise
// only its region, widened for filtering.
func touchSources(srcs [graphics.ShaderSrcImageCount]*Image, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader) {
	bounded := shader != nil && shader.regionBounded
	for k, src := range srcs {
		if src == nil {
			continue
		}
		if bounded {
			src.touch(srcRegions[k])
		} else {
			src.touch(image.Rectangle{})
		}
	}
}

// DrawQuads draws axis-aligned quads via index-free instanced rendering (falling back transparently
// to DrawTriangles on drivers without graphicsdriver.InstancedQuadDrawer).
func (i *Image) DrawQuads(srcs [graphics.ShaderSrcImageCount]*Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	if len(quads) == 0 {
		return
	}
	for _, src := range srcs {
		if src == nil {
			continue
		}
		if src.screen && !src.readable {
			panic("graphicscommand: the screen image cannot be the rendering source")
		}
		src.flushBufferedWritePixels()
	}
	i.flushBufferedWritePixels()

	touchSources(srcs, srcRegions, shader)
	i.touch(dstRegion)

	theCommandQueueManager.enqueueDrawQuadsCommand(i, srcs, quads, blend, dstRegion, srcRegions, shader, uniforms)
}

// ClearDepth enqueues a depth buffer clear for region of the image. It is a no-op if the image
// has no depth buffer or region is empty.
func (i *Image) ClearDepth(depth float32, region image.Rectangle) {
	if !i.depth || region.Empty() {
		return
	}
	c := &clearDepthCommand{
		dst:    i,
		depth:  depth,
		region: region,
	}
	theCommandQueueManager.enqueueCommand(c)
}

// ReadPixels reads the image's pixels, in the image's format.
// ReadPixels returns an error when an error happens in the graphics driver.
func (i *Image) ReadPixels(graphicsDriver graphicsdriver.Graphics, args []graphicsdriver.PixelsArgs) error {
	// The flush enqueues the image's buffered writes ahead of the read.
	return theCommandQueueManager.flushWithBorrowed(graphicsDriver, func(graphicsdriver.Graphics) error {
		if i.state != proxyLive || i.image == nil {
			return fmt.Errorf("%w: read-pixels image is not live", ErrInvalidProxyState)
		}
		return i.image.ReadPixels(args)
	})
}

// WritePixels writes pixels in the image's format to region. It takes pixels, which it gives back
// once they are uploaded.
//
// The write is buffered, to join the image's other writes, until the image is next drawn or read
// or the queue is next flushed with work for the GPU: a frame that draws nothing leaves its writes
// buffered (see commandQueueManager.detach). Once the pixels written and not yet given to a flush
// reach maxPendingUploadBytes, WritePixels flushes the queue to graphicsDriver as an intermediate
// flush, so that large uploads give their pixels back promptly rather than at the end of the
// frame. A nil graphicsDriver, before the driver is made, leaves them to the next flush.
func (i *Image) WritePixels(graphicsDriver graphicsdriver.Graphics, pixels graphics.ManagedBytes, region image.Rectangle) {
	if got, want := pixels.Len(), i.format.BytesPerPixel()*region.Dx()*region.Dy(); got != want {
		panic(fmt.Sprintf("graphicscommand: len(pixels) must be %d but %d at WritePixels", want, got))
	}
	mgr := &theCommandQueueManager
	mgr.pendingUploadBytes += pixels.Len()
	// Release the previous pixels if the region is included by the new region.
	// Successive WritePixels calls might accumulate the pixels and never release,
	// especially when the image is unmanaged (#3036).
	w, h := i.InternalSize()
	i.bufferedWritePixelsArgs = appendReplacing(i.bufferedWritePixelsArgs, &i.bufferedBounds, &i.bufferedCells, w, h, writePixelsCommandArgs{
		pixels: pixels,
		region: region,
	})
	if !i.listedForFlush {
		i.listedForFlush = true
		mgr.bufferedImages = append(mgr.bufferedImages, i)
	}
	if graphicsDriver != nil && mgr.pendingUploadBytes >= maxPendingUploadBytes {
		mgr.flushUploads(graphicsDriver)
	}
}

func LogImagesInfo(images []*Image) {
	slices.SortFunc(images, func(a, b *Image) int {
		return cmp.Compare(a.id, b.id)
	})
	for _, i := range images {
		w, h := i.InternalSize()
		var attr string
		if i.attribute != "" {
			attr = " (" + i.attribute + ")"
		} else if i.screen {
			attr = " (screen)"
		}
		if i.format != graphicsdriver.PixelFormatRGBA8 {
			attr += " " + i.format.String()
		}
		debug.FrameLogf("  %d: (%d, %d)%s\n", i.id, w, h, attr)
	}
}
