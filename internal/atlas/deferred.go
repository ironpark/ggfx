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
	"sync"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

type deferredOp uint8

const (
	deferredOpFunc deferredOp = iota
	deferredOpDrawTriangles
	deferredOpDrawQuads
	deferredOpDrawQuadInstances
	deferredOpDrawSameSourceQuadInstances
	deferredOpDrawQuad
	deferredOpClearDepth
	deferredOpWritePixels
)

type deferredDrawTriangles struct {
	dst         *Image
	srcs        [graphics.ShaderSrcImageCount]*Image
	shader      *Shader
	blend       graphicsdriver.Blend
	renderState graphicsdriver.RenderState
	dstRegion   image.Rectangle
	srcRegions  [graphics.ShaderSrcImageCount]image.Rectangle
	vOff, vLen  int
	iOff, iLen  int
	uOff, uLen  int
}

type deferredDrawQuads struct {
	dst          *Image
	shader       *Shader
	blend        graphicsdriver.Blend
	dstRegion    image.Rectangle
	imgOff, nImg int
	vOff, nV     int
	rOff, nR     int
}

type deferredDrawQuadInstances struct {
	dst          *Image
	shader       *Shader
	blend        graphicsdriver.Blend
	dstRegion    image.Rectangle
	imgOff, nImg int
	qOff, nQ     int
	rOff, nR     int
}

type deferredDrawSameSourceQuadInstances struct {
	dst       *Image
	src       *Image
	shader    *Shader
	blend     graphicsdriver.Blend
	dstRegion image.Rectangle
	srcRegion image.Rectangle
	qOff, nQ  int
}

type deferredDrawQuad struct {
	dst       *Image
	src       *Image
	shader    *Shader
	quad      graphics.QuadInstance
	blend     graphicsdriver.Blend
	dstRegion image.Rectangle
	srcRegion image.Rectangle
}

type deferredClearDepth struct {
	dst    *Image
	depth  float32
	region image.Rectangle
}

type deferredWritePixels struct {
	dst            *Image
	graphicsDriver graphicsdriver.Graphics
	region         image.Rectangle
	pOff, pLen     int
}

const (
	// Minimum retained capacities per slab while a deferredBatch is active.
	minRetainedDeferredOps      = 64
	minRetainedDeferredCmds     = 16
	minRetainedDeferredVertices = 1024
	minRetainedDeferredIndices  = 256
	minRetainedDeferredUniforms = 256
	minRetainedDeferredQuads    = 64
	minRetainedDeferredImages   = 64
	minRetainedDeferredRects    = 64
	minRetainedDeferredPixels   = 4096

	// Hard upper bounds on retained capacities across drains/discards so a one-off burst
	// (e.g. large texture upload or massive deferred batch) releases its backing array on reset.
	maxRetainedDeferredOps      = 16384
	maxRetainedDeferredCmds     = 8192
	maxRetainedDeferredVertices = 1 << 19 // 524,288 float32s (2 MiB)
	maxRetainedDeferredIndices  = 1 << 18 // 262,144 uint32s (1 MiB)
	maxRetainedDeferredUniforms = 1 << 16 // 65,536 uint32s (256 KiB)
	maxRetainedDeferredQuads    = 1 << 15 // 32,768 QuadInstances (1.5 MiB)
	maxRetainedDeferredImages   = 1 << 15 // 32,768 *Image pointers (256 KiB)
	maxRetainedDeferredRects    = 1 << 15 // 32,768 image.Rectangles (1 MiB)
	maxRetainedDeferredPixels   = 1 << 20 // 1 MiB

	// deferredShrinkFactor exceeds Go's append doubling + malloc size-class rounding
	// (~2.25x worst case) so a steady workload never thrashes across reset boundaries.
	deferredShrinkFactor = 3
)

// deferredBatch holds out-of-frame operations in contiguous typed command and data slabs so
// steady-state deferred draws incur zero per-call heap allocations while preserving exact FIFO
// execution order and full isolation from caller slice mutations.
type deferredBatch struct {
	ops []deferredOp

	drawTriangles               []deferredDrawTriangles
	drawQuads                   []deferredDrawQuads
	drawQuadInstances           []deferredDrawQuadInstances
	drawSameSourceQuadInstances []deferredDrawSameSourceQuadInstances
	drawQuad                    []deferredDrawQuad
	clearDepth                  []deferredClearDepth
	writePixels                 []deferredWritePixels
	funcs                       []func()

	vertices []float32
	indices  []uint32
	uniforms []uint32
	quads    []graphics.QuadInstance
	images   []*Image
	rects    []image.Rectangle
	pixels   []byte

	opsUse                         recent.Peak
	drawTrianglesUse               recent.Peak
	drawQuadsUse                   recent.Peak
	drawQuadInstancesUse           recent.Peak
	drawSameSourceQuadInstancesUse recent.Peak
	drawQuadUse                    recent.Peak
	clearDepthUse                  recent.Peak
	writePixelsUse                 recent.Peak
	funcsUse                       recent.Peak
	verticesUse                    recent.Peak
	indicesUse                     recent.Peak
	uniformsUse                    recent.Peak
	quadsUse                       recent.Peak
	imagesUse                      recent.Peak
	rectsUse                       recent.Peak
	pixelsUse                      recent.Peak

	// lastActiveFrame is the recent.Now() frame tick when this batch last held queued work.
	lastActiveFrame int64
}

var (
	deferredActive     *deferredBatch
	deferredSpare      *deferredBatch
	deferredReleases   []func()
	deferredTerminated bool

	// deferredM guards deferredActive, deferredSpare, deferredReleases, and deferredTerminated.
	// It is a leaf lock (never acquires backendsM) so GC cleanups can enqueue without blocking
	// on frame or driver operations. Lock order is always backendsM -> deferredM.
	deferredM sync.Mutex
)

func ensureDeferredBatchLocked() *deferredBatch {
	if deferredActive == nil {
		if deferredSpare != nil {
			deferredActive = deferredSpare
			deferredSpare = nil
		} else {
			deferredActive = new(deferredBatch)
		}
	}
	return deferredActive
}

func resetDeferredSlice[T any](s []T, use *recent.Peak, minRetained, maxRetained int) []T {
	n := len(s)
	if cap(s) > maxRetained {
		use.ObserveNow(min(n, maxRetained))
		return nil
	}
	use.ObserveNow(n)
	limit := max(use.Max(), minRetained)
	if cap(s) > deferredShrinkFactor*limit {
		return nil
	}
	return s[:0]
}

func resetDeferredPtrSlice[T any](s []T, use *recent.Peak, minRetained, maxRetained int) []T {
	clear(s)
	return resetDeferredSlice(s, use, minRetained, maxRetained)
}

// reset clears every reference in b so no *Image, *Shader, graphics driver, or closure stays
// pinned for GC, resets all lengths to zero, and drops oversized slabs above their recent peaks
// or hard retention caps.
func (b *deferredBatch) reset() {
	b.ops = resetDeferredSlice(b.ops, &b.opsUse, minRetainedDeferredOps, maxRetainedDeferredOps)

	b.drawTriangles = resetDeferredPtrSlice(b.drawTriangles, &b.drawTrianglesUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)
	b.drawQuads = resetDeferredPtrSlice(b.drawQuads, &b.drawQuadsUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)
	b.drawQuadInstances = resetDeferredPtrSlice(b.drawQuadInstances, &b.drawQuadInstancesUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)
	b.drawSameSourceQuadInstances = resetDeferredPtrSlice(b.drawSameSourceQuadInstances, &b.drawSameSourceQuadInstancesUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)
	b.drawQuad = resetDeferredPtrSlice(b.drawQuad, &b.drawQuadUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)
	b.clearDepth = resetDeferredPtrSlice(b.clearDepth, &b.clearDepthUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)
	b.writePixels = resetDeferredPtrSlice(b.writePixels, &b.writePixelsUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)
	b.funcs = resetDeferredPtrSlice(b.funcs, &b.funcsUse, minRetainedDeferredCmds, maxRetainedDeferredCmds)

	b.vertices = resetDeferredSlice(b.vertices, &b.verticesUse, minRetainedDeferredVertices, maxRetainedDeferredVertices)
	b.indices = resetDeferredSlice(b.indices, &b.indicesUse, minRetainedDeferredIndices, maxRetainedDeferredIndices)
	b.uniforms = resetDeferredSlice(b.uniforms, &b.uniformsUse, minRetainedDeferredUniforms, maxRetainedDeferredUniforms)
	b.quads = resetDeferredSlice(b.quads, &b.quadsUse, minRetainedDeferredQuads, maxRetainedDeferredQuads)
	b.images = resetDeferredPtrSlice(b.images, &b.imagesUse, minRetainedDeferredImages, maxRetainedDeferredImages)
	b.rects = resetDeferredSlice(b.rects, &b.rectsUse, minRetainedDeferredRects, maxRetainedDeferredRects)
	b.pixels = resetDeferredSlice(b.pixels, &b.pixelsUse, minRetainedDeferredPixels, maxRetainedDeferredPixels)

	b.lastActiveFrame = recent.Now()
}

// clearAll clears every reference in b and drops all slab backing arrays.
func (b *deferredBatch) clearAll() {
	clear(b.drawTriangles)
	clear(b.drawQuads)
	clear(b.drawQuadInstances)
	clear(b.drawSameSourceQuadInstances)
	clear(b.drawQuad)
	clear(b.clearDepth)
	clear(b.writePixels)
	clear(b.funcs)
	clear(b.images)
	*b = deferredBatch{}
}

func (b *deferredBatch) flush() {
	var (
		funcIdx  int
		dtIdx    int
		dqIdx    int
		dqiIdx   int
		dssqiIdx int
		d1Idx    int
		cdIdx    int
		wpIdx    int
	)
	for _, op := range b.ops {
		switch op {
		case deferredOpFunc:
			b.funcs[funcIdx]()
			funcIdx++
		case deferredOpDrawTriangles:
			cmd := &b.drawTriangles[dtIdx]
			dtIdx++
			var vs []float32
			if cmd.vLen > 0 {
				vs = b.vertices[cmd.vOff : cmd.vOff+cmd.vLen : cmd.vOff+cmd.vLen]
			}
			var is []uint32
			if cmd.iLen > 0 {
				is = b.indices[cmd.iOff : cmd.iOff+cmd.iLen : cmd.iOff+cmd.iLen]
			}
			var us []uint32
			if cmd.uLen > 0 {
				us = b.uniforms[cmd.uOff : cmd.uOff+cmd.uLen : cmd.uOff+cmd.uLen]
			}
			cmd.dst.drawTriangles(cmd.srcs, vs, is, cmd.blend, cmd.renderState, cmd.dstRegion, cmd.srcRegions, cmd.shader, us)
		case deferredOpDrawQuads:
			cmd := &b.drawQuads[dqIdx]
			dqIdx++
			var srcs []*Image
			if cmd.nImg > 0 {
				srcs = b.images[cmd.imgOff : cmd.imgOff+cmd.nImg : cmd.imgOff+cmd.nImg]
			}
			var vs []float32
			if cmd.nV > 0 {
				vs = b.vertices[cmd.vOff : cmd.vOff+cmd.nV : cmd.vOff+cmd.nV]
			}
			var rects []image.Rectangle
			if cmd.nR > 0 {
				rects = b.rects[cmd.rOff : cmd.rOff+cmd.nR : cmd.rOff+cmd.nR]
			}
			cmd.dst.drawQuads(srcs, vs, cmd.blend, cmd.dstRegion, rects, cmd.shader)
		case deferredOpDrawQuadInstances:
			cmd := &b.drawQuadInstances[dqiIdx]
			dqiIdx++
			var srcs []*Image
			if cmd.nImg > 0 {
				srcs = b.images[cmd.imgOff : cmd.imgOff+cmd.nImg : cmd.imgOff+cmd.nImg]
			}
			var qs []graphics.QuadInstance
			if cmd.nQ > 0 {
				qs = b.quads[cmd.qOff : cmd.qOff+cmd.nQ : cmd.qOff+cmd.nQ]
			}
			var rects []image.Rectangle
			if cmd.nR > 0 {
				rects = b.rects[cmd.rOff : cmd.rOff+cmd.nR : cmd.rOff+cmd.nR]
			}
			cmd.dst.drawQuadInstances(srcs, qs, cmd.blend, cmd.dstRegion, rects, cmd.shader)
		case deferredOpDrawSameSourceQuadInstances:
			cmd := &b.drawSameSourceQuadInstances[dssqiIdx]
			dssqiIdx++
			var qs []graphics.QuadInstance
			if cmd.nQ > 0 {
				qs = b.quads[cmd.qOff : cmd.qOff+cmd.nQ : cmd.qOff+cmd.nQ]
			}
			cmd.dst.drawSameSourceQuadInstances(cmd.src, qs, cmd.blend, cmd.dstRegion, cmd.srcRegion, cmd.shader)
		case deferredOpDrawQuad:
			cmd := &b.drawQuad[d1Idx]
			d1Idx++
			cmd.dst.drawQuad(cmd.src, cmd.quad, cmd.blend, cmd.dstRegion, cmd.srcRegion, cmd.shader)
		case deferredOpClearDepth:
			cmd := &b.clearDepth[cdIdx]
			cdIdx++
			cmd.dst.clearDepth(cmd.depth, cmd.region)
		case deferredOpWritePixels:
			cmd := &b.writePixels[wpIdx]
			wpIdx++
			var pix []byte
			if cmd.pLen > 0 {
				pix = b.pixels[cmd.pOff : cmd.pOff+cmd.pLen : cmd.pOff+cmd.pLen]
			}
			cmd.dst.writePixels(cmd.graphicsDriver, pix, cmd.region)
		default:
			panic("atlas: unknown deferred op")
		}
	}
}

func recycleDeferredBatch(b *deferredBatch) {
	b.reset()
	deferredM.Lock()
	if deferredTerminated {
		b.clearAll()
	} else if deferredActive == nil {
		deferredActive = b
	} else if deferredSpare == nil {
		deferredSpare = b
	}
	deferredM.Unlock()
}

func appendDeferred(f func()) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	b.funcs = append(b.funcs, f)
	b.ops = append(b.ops, deferredOpFunc)
}

func deferDrawTriangles(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	vOff, vLen := len(b.vertices), len(vertices)
	if vLen > 0 {
		b.vertices = append(b.vertices, vertices...)
	}
	iOff, iLen := len(b.indices), len(indices)
	if iLen > 0 {
		b.indices = append(b.indices, indices...)
	}
	uOff, uLen := len(b.uniforms), len(uniforms)
	if uLen > 0 {
		b.uniforms = append(b.uniforms, uniforms...)
	}
	b.drawTriangles = append(b.drawTriangles, deferredDrawTriangles{
		dst:         dst,
		srcs:        srcs,
		shader:      shader,
		blend:       blend,
		renderState: renderState,
		dstRegion:   dstRegion,
		srcRegions:  srcRegions,
		vOff:        vOff,
		vLen:        vLen,
		iOff:        iOff,
		iLen:        iLen,
		uOff:        uOff,
		uLen:        uLen,
	})
	b.ops = append(b.ops, deferredOpDrawTriangles)
}

func deferDrawQuads(dst *Image, srcs []*Image, vertices []float32, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *Shader) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	imgOff, nImg := len(b.images), len(srcs)
	if nImg > 0 {
		b.images = append(b.images, srcs...)
	}
	vOff, nV := len(b.vertices), len(vertices)
	if nV > 0 {
		b.vertices = append(b.vertices, vertices...)
	}
	rOff, nR := len(b.rects), len(srcRegions)
	if nR > 0 {
		b.rects = append(b.rects, srcRegions...)
	}
	b.drawQuads = append(b.drawQuads, deferredDrawQuads{
		dst:       dst,
		shader:    shader,
		blend:     blend,
		dstRegion: dstRegion,
		imgOff:    imgOff,
		nImg:      nImg,
		vOff:      vOff,
		nV:        nV,
		rOff:      rOff,
		nR:        nR,
	})
	b.ops = append(b.ops, deferredOpDrawQuads)
}

func deferDrawQuadInstances(dst *Image, srcs []*Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *Shader) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	imgOff, nImg := len(b.images), len(srcs)
	if nImg > 0 {
		b.images = append(b.images, srcs...)
	}
	qOff, nQ := len(b.quads), len(quads)
	if nQ > 0 {
		b.quads = append(b.quads, quads...)
	}
	rOff, nR := len(b.rects), len(srcRegions)
	if nR > 0 {
		b.rects = append(b.rects, srcRegions...)
	}
	b.drawQuadInstances = append(b.drawQuadInstances, deferredDrawQuadInstances{
		dst:       dst,
		shader:    shader,
		blend:     blend,
		dstRegion: dstRegion,
		imgOff:    imgOff,
		nImg:      nImg,
		qOff:      qOff,
		nQ:        nQ,
		rOff:      rOff,
		nR:        nR,
	})
	b.ops = append(b.ops, deferredOpDrawQuadInstances)
}

func deferDrawSameSourceQuadInstances(dst *Image, src *Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegion image.Rectangle, shader *Shader) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	qOff, nQ := len(b.quads), len(quads)
	if nQ > 0 {
		b.quads = append(b.quads, quads...)
	}
	b.drawSameSourceQuadInstances = append(b.drawSameSourceQuadInstances, deferredDrawSameSourceQuadInstances{
		dst:       dst,
		src:       src,
		shader:    shader,
		blend:     blend,
		dstRegion: dstRegion,
		srcRegion: srcRegion,
		qOff:      qOff,
		nQ:        nQ,
	})
	b.ops = append(b.ops, deferredOpDrawSameSourceQuadInstances)
}

func deferDrawQuad(dst *Image, src *Image, quad graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegion image.Rectangle, shader *Shader) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	b.drawQuad = append(b.drawQuad, deferredDrawQuad{
		dst:       dst,
		src:       src,
		shader:    shader,
		quad:      quad,
		blend:     blend,
		dstRegion: dstRegion,
		srcRegion: srcRegion,
	})
	b.ops = append(b.ops, deferredOpDrawQuad)
}

func deferClearDepth(dst *Image, depth float32, region image.Rectangle) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	b.clearDepth = append(b.clearDepth, deferredClearDepth{
		dst:    dst,
		depth:  depth,
		region: region,
	})
	b.ops = append(b.ops, deferredOpClearDepth)
}

func deferWritePixels(dst *Image, graphicsDriver graphicsdriver.Graphics, pix []byte, region image.Rectangle) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	b := ensureDeferredBatchLocked()
	pOff, pLen := len(b.pixels), len(pix)
	if pLen > 0 {
		b.pixels = append(b.pixels, pix...)
	}
	b.writePixels = append(b.writePixels, deferredWritePixels{
		dst:            dst,
		graphicsDriver: graphicsDriver,
		region:         region,
		pOff:           pOff,
		pLen:           pLen,
	})
	b.ops = append(b.ops, deferredOpWritePixels)
}

// appendDeferredRelease defers f, which deallocates an external image, as appendDeferred does.
// DiscardDeferred keeps it: whoever made the image waits for its release.
func appendDeferredRelease(f func()) {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredTerminated {
		return
	}
	deferredReleases = append(deferredReleases, f)
}

func hasDeferredReleases() bool {
	deferredM.Lock()
	defer deferredM.Unlock()
	return len(deferredReleases) > 0
}

// TerminateDeferred switches the deferred queue into auto-discard mode and drops any currently
// queued closures. After renderer termination, late Deallocate calls or GC cleanups discard their
// deferred work immediately instead of accumulating closures indefinitely.
func TerminateDeferred() {
	deferredM.Lock()
	deferredTerminated = true
	if deferredActive != nil {
		deferredActive.clearAll()
		deferredActive = nil
	}
	if deferredSpare != nil {
		deferredSpare.clearAll()
		deferredSpare = nil
	}
	clear(deferredReleases)
	deferredReleases = nil
	deferredM.Unlock()
}

// DiscardDeferred drops the calls deferred until the next BeginFrame without running them: what
// they would have drawn, written or released is lost, but for the deallocations of external images.
// It is for a process that begins no frame, as a benchmark or a test with no renderer is, which
// would otherwise keep every draw it made.
func DiscardDeferred() {
	deferredM.Lock()
	if deferredActive != nil && len(deferredActive.ops) > 0 {
		deferredActive.reset()
	}
	deferredM.Unlock()
}

func flushDeferred() {
	deferredM.Lock()
	var b *deferredBatch
	if deferredActive != nil && len(deferredActive.ops) > 0 {
		b = deferredActive
		deferredActive = deferredSpare
		deferredSpare = nil
	}
	releases := deferredReleases
	if len(releases) > 0 {
		deferredReleases = nil
	}
	deferredM.Unlock()

	if b != nil {
		defer recycleDeferredBatch(b)
		b.flush()
	}
	if len(releases) > 0 {
		defer clear(releases)
		for _, f := range releases {
			f()
		}
	}
}

// shrinkDeferred drops idle deferred slab storage once no deferred work has run for recent.Window
// frames. Called at frame end.
func shrinkDeferred() {
	now := recent.Now()
	deferredM.Lock()
	if deferredActive != nil && len(deferredActive.ops) == 0 && now-deferredActive.lastActiveFrame >= recent.Window {
		deferredActive.clearAll()
		deferredActive = nil
	}
	if deferredSpare != nil && now-deferredSpare.lastActiveFrame >= recent.Window {
		deferredSpare.clearAll()
		deferredSpare = nil
	}
	deferredM.Unlock()
}

// trimDeferred immediately releases all empty deferred slab storage. Called from Trim.
func trimDeferred() {
	deferredM.Lock()
	if deferredActive != nil && len(deferredActive.ops) == 0 {
		deferredActive.clearAll()
		deferredActive = nil
	}
	if deferredSpare != nil {
		deferredSpare.clearAll()
		deferredSpare = nil
	}
	deferredM.Unlock()
}
