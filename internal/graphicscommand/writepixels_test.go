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

package graphicscommand_test

import (
	"image"
	"image/color"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
	etesting "github.com/ironpark/ggfx/internal/testing"
)

// flushQueue runs the queued commands, so that a test starts with an empty queue.
func flushQueue(t *testing.T) {
	t.Helper()
	if err := graphicscommand.FlushCommands(render.GraphicsDriver(), graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
}

// writeColor writes c to region of img.
func writeColor(img *graphicscommand.Image, region image.Rectangle, c color.RGBA) {
	img.WritePixels(render.GraphicsDriver(), graphics.NewManagedBytes(4*region.Dx()*region.Dy(), func(bs []byte) {
		for i := 0; i < len(bs); i += 4 {
			bs[i], bs[i+1], bs[i+2], bs[i+3] = c.R, c.G, c.B, c.A
		}
	}), region)
}

// copyRegion copies region of src to the same region of dst.
func copyRegion(dst, src *graphicscommand.Image, region image.Rectangle) {
	vs := make([]float32, 4*graphics.VertexFloatCount)
	x0, y0, x1, y1 := float32(region.Min.X), float32(region.Min.Y), float32(region.Max.X), float32(region.Max.Y)
	graphics.QuadVerticesFromDstAndSrc(vs, x0, y0, x1, y1, x0, y0, x1, y1, 1, 1, 1, 1)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*graphicscommand.Image{src}, vs, graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, region, [graphics.ShaderSrcImageCount]image.Rectangle{region}, nearestFilterShader, nil)
}

var clearFillShader = graphicscommand.NewShader(etesting.ShaderProgramFill(0, 0, 0, 0), "")

// clearRegion clears region of dst, as the atlas clears a freed slot.
func clearRegion(dst *graphicscommand.Image, region image.Rectangle) {
	vs := make([]float32, 4*graphics.VertexFloatCount)
	x0, y0, x1, y1 := float32(region.Min.X), float32(region.Min.Y), float32(region.Max.X), float32(region.Max.Y)
	graphics.QuadVerticesFromDstAndSrc(vs, x0, y0, x1, y1, 0, 0, 0, 0, 0, 0, 0, 0)
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*graphicscommand.Image{}, vs, graphics.QuadIndices(), graphicsdriver.BlendClear, graphicsdriver.RenderState{}, region, [graphics.ShaderSrcImageCount]image.Rectangle{}, clearFillShader, nil)
}

// pixelAt reads the pixel at (x, y) of img.
func pixelAt(t *testing.T, img *graphicscommand.Image, x, y int) color.RGBA {
	t.Helper()
	pix := make([]byte, 4)
	if err := img.ReadPixels(render.GraphicsDriver(), []graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(x, y, x+1, y+1)}}); err != nil {
		t.Fatal(err)
	}
	return color.RGBA{R: pix[0], G: pix[1], B: pix[2], A: pix[3]}
}

func slot(k int) image.Rectangle {
	return image.Rect(1+4*k, 1, 4+4*k, 4)
}

// Images written and drawn one after another, as a text renderer does with new glyphs, are
// uploaded in one command.
func TestWritePixelsJoinAcrossDraws(t *testing.T) {
	const w, h = 64, 8
	page := graphicscommand.NewImage(w, h, nil, "")
	dst := graphicscommand.NewImage(w, h, nil, "")
	clearRegion(page, image.Rect(0, 0, w, h))
	clearRegion(dst, image.Rect(0, 0, w, h))
	flushQueue(t)

	const n = 8
	for k := range n {
		writeColor(page, slot(k), color.RGBA{R: byte(k + 1), A: 0xff})
		copyRegion(dst, page, slot(k))
	}
	if got, writes := graphicscommand.QueuedWritePixelsCommandsForTesting(); got != 1 || writes != n {
		t.Errorf("write-pixels commands: got %d holding %d writes, want 1 holding %d", got, writes, n)
	}

	for k := range n {
		r := slot(k)
		if got, want := pixelAt(t, dst, r.Min.X+1, r.Min.Y+1), (color.RGBA{R: byte(k + 1), A: 0xff}); got != want {
			t.Errorf("dst at slot %d: got %v, want %v", k, got, want)
		}
	}
}

// A write to a freed slot that was cleared must not join a write before the clear: the clear
// would wipe it.
func TestWritePixelsAfterClearOfReusedSlot(t *testing.T) {
	const w, h = 64, 8
	page := graphicscommand.NewImage(w, h, nil, "")
	dst := graphicscommand.NewImage(w, h, nil, "")
	clearRegion(dst, image.Rect(0, 0, w, h))
	flushQueue(t)

	red := color.RGBA{R: 0xff, A: 0xff}
	green := color.RGBA{G: 0xff, A: 0xff}
	blue := color.RGBA{B: 0xff, A: 0xff}

	// Slot 0 holds red, drawn before the slot is freed.
	writeColor(page, slot(0), red)
	copyRegion(dst, page, slot(0))
	// Another image is written and drawn: its write is the pending one.
	writeColor(page, slot(1), green)
	copyRegion(dst, page, slot(1))
	// Slot 0 is freed and cleared, then reused for a blue image.
	clearRegion(page, slot(0))
	writeColor(page, slot(0), blue)
	copyRegion(dst, page, slot(0))

	if got, want := pixelAt(t, page, 2, 2), blue; got != want {
		t.Errorf("page at the reused slot: got %v, want %v", got, want)
	}
	if got, want := pixelAt(t, dst, 2, 2), blue; got != want {
		t.Errorf("dst at the reused slot: got %v, want %v", got, want)
	}
	if got, want := pixelAt(t, dst, 6, 2), green; got != want {
		t.Errorf("dst at slot 1: got %v, want %v", got, want)
	}
}

// A write to a region a draw read must not join a write before that draw: the draw would read the
// later pixels.
func TestWritePixelsWriteDrawWriteDraw(t *testing.T) {
	const w, h = 64, 8
	page := graphicscommand.NewImage(w, h, nil, "")
	dst0 := graphicscommand.NewImage(w, h, nil, "")
	dst1 := graphicscommand.NewImage(w, h, nil, "")
	clearRegion(dst0, image.Rect(0, 0, w, h))
	clearRegion(dst1, image.Rect(0, 0, w, h))
	flushQueue(t)

	red := color.RGBA{R: 0xff, A: 0xff}
	green := color.RGBA{G: 0xff, A: 0xff}

	writeColor(page, slot(0), red)
	copyRegion(dst0, page, slot(0))
	writeColor(page, slot(0), green)
	copyRegion(dst1, page, slot(0))
	if got, _ := graphicscommand.QueuedWritePixelsCommandsForTesting(); got != 2 {
		t.Errorf("write-pixels commands: got %d, want 2", got)
	}

	if got, want := pixelAt(t, dst0, 2, 2), red; got != want {
		t.Errorf("dst0: got %v, want %v", got, want)
	}
	if got, want := pixelAt(t, dst1, 2, 2), green; got != want {
		t.Errorf("dst1: got %v, want %v", got, want)
	}
}

// A write next to a region a draw read, past the pixel filtering may read beyond it, still joins
// the pending write; one within that pixel does not.
func TestWritePixelsNextToReadRegion(t *testing.T) {
	const w, h = 64, 8
	page := graphicscommand.NewImage(w, h, nil, "")
	dst := graphicscommand.NewImage(w, h, nil, "")
	flushQueue(t)

	c := color.RGBA{R: 0xff, A: 0xff}
	writeColor(page, image.Rect(1, 1, 4, 4), c)
	copyRegion(dst, page, image.Rect(1, 1, 4, 4))
	// (5, 1) is two pixels right of the read region: it joins.
	writeColor(page, image.Rect(5, 1, 8, 4), c)
	copyRegion(dst, page, image.Rect(5, 1, 8, 4))
	if got, _ := graphicscommand.QueuedWritePixelsCommandsForTesting(); got != 1 {
		t.Errorf("write-pixels commands after a write two pixels away: got %d, want 1", got)
	}
	// (8, 1) is right next to the last read region: a linear filter may read it.
	writeColor(page, image.Rect(8, 1, 10, 4), c)
	copyRegion(dst, page, image.Rect(8, 1, 10, 4))
	if got, _ := graphicscommand.QueuedWritePixelsCommandsForTesting(); got != 2 {
		t.Errorf("write-pixels commands after a write next to a read region: got %d, want 2", got)
	}
	flushQueue(t)
}

// writeRows writes c to the rows [y0, y1) of img, of width w.
func writeRows(img *graphicscommand.Image, w, y0, y1 int, c color.RGBA) {
	writeColor(img, image.Rect(0, y0, w, y1), c)
}

// Writes to an image that is not drawn are uploaded once the pixels written reach the limit,
// rather than held in Go memory until the image is first drawn, and come out in order.
func TestWritePixelsPendingBytesBounded(t *testing.T) {
	const w, rows = 1024, 64
	const stripBytes = 4 * w * rows
	const strips = 4 * graphicscommand.MaxPendingUploadBytes / stripBytes
	img := graphicscommand.NewImage(w, strips*rows, nil, "")
	flushQueue(t)

	gen := graphicscommand.GenerationForTesting()
	for k := range strips {
		writeRows(img, w, k*rows, (k+1)*rows, color.RGBA{R: byte(k + 1), A: 0xff})
		if got, limit := graphicscommand.PendingUploadBytesForTesting(), graphicscommand.MaxPendingUploadBytes; got >= limit {
			t.Fatalf("after strip %d: pending upload bytes = %d, want < %d", k, got, limit)
		}
	}
	if flushes := graphicscommand.GenerationForTesting() - gen; flushes < 3 {
		t.Errorf("flushes while writing %d bytes: got %d, want at least 3", strips*stripBytes, flushes)
	}

	for k := range strips {
		if got, want := pixelAt(t, img, k%w, k*rows+rows/2), (color.RGBA{R: byte(k + 1), A: 0xff}); got != want {
			t.Errorf("strip %d: got %v, want %v", k, got, want)
		}
	}
}

// Without a driver, a write cannot flush the queue: the next flush takes its pixels.
func TestWritePixelsWithoutDriverWaitsForFlush(t *testing.T) {
	const w, h = 1024, 2048
	img := graphicscommand.NewImage(w, h, nil, "")
	flushQueue(t)

	region := image.Rect(0, 0, w, h)
	img.WritePixels(nil, graphics.NewManagedBytes(4*w*h, func(bs []byte) {
		for i := 0; i < len(bs); i += 4 {
			bs[i], bs[i+1], bs[i+2], bs[i+3] = 0, 0xff, 0, 0xff
		}
	}), region)
	if got, want := graphicscommand.PendingUploadBytesForTesting(), 4*w*h; got != want {
		t.Errorf("pending upload bytes: got %d, want %d", got, want)
	}
	flushQueue(t)
	if got := graphicscommand.PendingUploadBytesForTesting(); got != 0 {
		t.Errorf("pending upload bytes after a flush: got %d, want 0", got)
	}
	if got, want := pixelAt(t, img, 7, 1500), (color.RGBA{G: 0xff, A: 0xff}); got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A flush asked for between frames enqueues the writes of an image not drawn yet, so that they do
// not wait, with their pixels, for the image to be drawn.
func TestWritePixelsBufferedWritesDoNotOutliveIntermediateFlush(t *testing.T) {
	const w, h = 16, 16
	img := graphicscommand.NewImage(w, h, nil, "")
	flushQueue(t)

	writeColor(img, image.Rect(0, 0, w, h), color.RGBA{B: 0xff, A: 0xff})
	if got := len(img.BufferedWritePixelsArgsForTesting()); got != 1 {
		t.Fatalf("buffered writes before the flush: got %d, want 1", got)
	}
	flushQueue(t)
	if got := len(img.BufferedWritePixelsArgsForTesting()); got != 0 {
		t.Errorf("buffered writes after the flush: got %d, want 0", got)
	}
	if got := graphicscommand.PendingUploadBytesForTesting(); got != 0 {
		t.Errorf("pending upload bytes after the flush: got %d, want 0", got)
	}
	if got, want := pixelAt(t, img, 3, 3), (color.RGBA{B: 0xff, A: 0xff}); got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func endFrame(t *testing.T, mode graphicsdriver.FlushMode) {
	t.Helper()
	if err := graphicscommand.FlushCommands(render.GraphicsDriver(), mode); err != nil {
		t.Fatal(err)
	}
}

// A frame that draws nothing leaves the pixels written in it buffered instead of submitting them
// alone, frame after frame, until a frame draws: that frame's flush uploads them with its own work.
func TestWritePixelsWaitForAFrameThatDraws(t *testing.T) {
	const w, h = 16, 16
	for _, mode := range []graphicsdriver.FlushMode{graphicsdriver.FlushModeEndFrame, graphicsdriver.FlushModePresent} {
		img := graphicscommand.NewImage(w, h, nil, "")
		other := graphicscommand.NewImage(w, h, nil, "")
		gone := graphicscommand.NewImage(w, h, nil, "")
		dst := graphicscommand.NewImage(w, h, nil, "")
		flushQueue(t)
		deferred := graphicscommand.DeferredUploadFlushes()

		writeColor(img, image.Rect(0, 0, w, h), color.RGBA{B: 0xff, A: 0xff})
		writeColor(gone, image.Rect(0, 0, w, h), color.RGBA{R: 0xff, A: 0xff})
		endFrame(t, mode)
		if got := len(img.BufferedWritePixelsArgsForTesting()); got != 1 {
			t.Fatalf("mode %d: buffered writes after a frame that drew nothing: got %d, want 1", mode, got)
		}
		if got, want := graphicscommand.PendingUploadBytesForTesting(), 2*4*w*h; got != want {
			t.Errorf("mode %d: pending upload bytes: got %d, want %d", mode, got, want)
		}
		if got := graphicscommand.DeferredUploadFlushes() - deferred; got != 1 {
			t.Errorf("mode %d: deferred upload flushes: got %d, want 1", mode, got)
		}

		// More frames that draw nothing: later writes join the earlier, and an image disposed of
		// takes its writes with it.
		writeColor(img, image.Rect(0, 0, w, 4), color.RGBA{G: 0xff, A: 0xff})
		gone.Dispose()
		endFrame(t, mode)
		endFrame(t, mode)
		if got := len(img.BufferedWritePixelsArgsForTesting()); got != 2 {
			t.Fatalf("mode %d: buffered writes after more idle frames: got %d, want 2", mode, got)
		}
		if got, want := graphicscommand.PendingUploadBytesForTesting(), 4*w*h+4*w*4; got != want {
			t.Errorf("mode %d: pending upload bytes after the disposal: got %d, want %d", mode, got, want)
		}
		// Only frames with writes left count: the third had img's.
		if got := graphicscommand.DeferredUploadFlushes() - deferred; got != 3 {
			t.Errorf("mode %d: deferred upload flushes: got %d, want 3", mode, got)
		}

		// A frame that draws anything, here to another image, takes the writes along.
		writeColor(other, image.Rect(0, 0, w, h), color.RGBA{R: 0xff, G: 0xff, A: 0xff})
		copyRegion(dst, other, image.Rect(0, 0, w, h))
		endFrame(t, mode)
		if got := len(img.BufferedWritePixelsArgsForTesting()); got != 0 {
			t.Errorf("mode %d: buffered writes after a frame that drew: got %d, want 0", mode, got)
		}
		if got := graphicscommand.PendingUploadBytesForTesting(); got != 0 {
			t.Errorf("mode %d: pending upload bytes after a frame that drew: got %d, want 0", mode, got)
		}
		if got := graphicscommand.DeferredUploadFlushes() - deferred; got != 3 {
			t.Errorf("mode %d: deferred upload flushes after a frame that drew: got %d, want 3", mode, got)
		}
		if got, want := pixelAt(t, img, 3, 2), (color.RGBA{G: 0xff, A: 0xff}); got != want {
			t.Errorf("mode %d: the later write: got %v, want %v", mode, got, want)
		}
		if got, want := pixelAt(t, img, 3, 9), (color.RGBA{B: 0xff, A: 0xff}); got != want {
			t.Errorf("mode %d: the earlier write: got %v, want %v", mode, got, want)
		}
		if got, want := pixelAt(t, dst, 3, 3), (color.RGBA{R: 0xff, G: 0xff, A: 0xff}); got != want {
			t.Errorf("mode %d: the draw: got %v, want %v", mode, got, want)
		}
		for _, i := range []*graphicscommand.Image{img, other, dst} {
			i.Dispose()
		}
		flushQueue(t)
	}
}

// Pixels left by frames that drew nothing are drawn right when their image is, and read right.
func TestWritePixelsLeftByIdleFramesAreSeenByDrawAndRead(t *testing.T) {
	const w, h = 16, 16
	img := graphicscommand.NewImage(w, h, nil, "")
	dst := graphicscommand.NewImage(w, h, nil, "")
	flushQueue(t)

	writeColor(img, image.Rect(0, 0, w, h), color.RGBA{B: 0xff, A: 0xff})
	endFrame(t, graphicsdriver.FlushModePresent)
	// Read with the write still buffered.
	if got, want := pixelAt(t, img, 5, 5), (color.RGBA{B: 0xff, A: 0xff}); got != want {
		t.Errorf("read: got %v, want %v", got, want)
	}

	writeColor(img, image.Rect(0, 0, w, h), color.RGBA{R: 0xff, A: 0xff})
	endFrame(t, graphicsdriver.FlushModePresent)
	copyRegion(dst, img, image.Rect(0, 0, w, h))
	endFrame(t, graphicsdriver.FlushModePresent)
	if got, want := pixelAt(t, dst, 5, 5), (color.RGBA{R: 0xff, A: 0xff}); got != want {
		t.Errorf("draw: got %v, want %v", got, want)
	}
	img.Dispose()
	dst.Dispose()
	flushQueue(t)
}

// Frames that draw nothing hold at most maxPendingUploadBytes of pixels: the write that reaches it
// flushes them all.
func TestWritePixelsLeftByIdleFramesAreBounded(t *testing.T) {
	const w, h = 512, 512 // 1 MiB of pixels a write
	limit := graphicscommand.MaxPendingUploadBytesForTesting()
	imgs := make([]*graphicscommand.Image, 0, limit/(4*w*h)+1)
	flushQueue(t)
	for n := 0; n < cap(imgs); n++ {
		img := graphicscommand.NewImage(w, h, nil, "")
		imgs = append(imgs, img)
		writeColor(img, image.Rect(0, 0, w, h), color.RGBA{B: byte(n + 1), A: 0xff})
		if got := graphicscommand.PendingUploadBytesForTesting(); got >= limit {
			t.Fatalf("after write %d, %d bytes are pending, at or over the limit of %d", n, got, limit)
		}
		endFrame(t, graphicsdriver.FlushModePresent)
	}
	// The write that reached the limit flushed itself and every one before it; the one after it
	// waits again.
	for n, img := range imgs {
		want := 0
		if n == len(imgs)-1 {
			want = 1
		}
		if got := len(img.BufferedWritePixelsArgsForTesting()); got != want {
			t.Errorf("image %d buffers %d writes, want %d", n, got, want)
		}
	}
	for n, img := range imgs {
		if got, want := pixelAt(t, img, 1, 1), (color.RGBA{B: byte(n + 1), A: 0xff}); got != want {
			t.Errorf("image %d: got %v, want %v", n, got, want)
		}
		img.Dispose()
	}
	flushQueue(t)
}

// A write that reaches the limit flushes the queue with the writes buffered in every image, each
// after the draws that read the region it writes: a draw before a write still reads the pixels
// before it, and a draw after it the pixels it wrote.
func TestWritePixelsLimitFlushKeepsOrderWithDraws(t *testing.T) {
	const w, h = 64, 8
	page := graphicscommand.NewImage(w, h, nil, "")
	dst0 := graphicscommand.NewImage(w, h, nil, "")
	dst1 := graphicscommand.NewImage(w, h, nil, "")
	const bw, bh = 1024, 2048
	big := graphicscommand.NewImage(bw, bh, nil, "")
	clearRegion(dst0, image.Rect(0, 0, w, h))
	clearRegion(dst1, image.Rect(0, 0, w, h))
	flushQueue(t)

	red := color.RGBA{R: 0xff, A: 0xff}
	green := color.RGBA{G: 0xff, A: 0xff}
	blue := color.RGBA{B: 0xff, A: 0xff}

	writeColor(page, slot(0), red)
	copyRegion(dst0, page, slot(0))
	// Buffered: the draw above read slot 0, so this write cannot join the red one.
	writeColor(page, slot(0), green)
	// Buffered, and free to join the red write: no draw read slot 1.
	writeColor(page, slot(1), blue)

	gen := graphicscommand.GenerationForTesting()
	writeRows(big, bw, 0, bh, blue)
	if graphicscommand.GenerationForTesting() == gen {
		t.Fatalf("a write of %d bytes did not flush the queue", 4*bw*bh)
	}
	if got := len(page.BufferedWritePixelsArgsForTesting()); got != 0 {
		t.Errorf("writes still buffered in another image after the flush: %d", got)
	}
	copyRegion(dst1, page, slot(0))
	copyRegion(dst1, page, slot(1))

	if got, want := pixelAt(t, dst0, 2, 2), red; got != want {
		t.Errorf("dst0, drawn before the green write: got %v, want %v", got, want)
	}
	if got, want := pixelAt(t, dst1, 2, 2), green; got != want {
		t.Errorf("dst1, drawn after the green write: got %v, want %v", got, want)
	}
	if got, want := pixelAt(t, dst1, 6, 2), blue; got != want {
		t.Errorf("dst1 at slot 1: got %v, want %v", got, want)
	}
	if got, want := pixelAt(t, big, 100, 2000), blue; got != want {
		t.Errorf("big: got %v, want %v", got, want)
	}
}
