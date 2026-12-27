// Copyright 2023 The Ebitengine Authors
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
	"errors"
	"fmt"
	"image"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/debug"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
	shaderir "github.com/ironpark/ggfx/internal/shader"
	"github.com/ironpark/ggfx/internal/thread"
)

const (
	is32bit = 1 >> (^uint(0) >> 63)
	is64bit = 1 - is32bit

	// MaxVertexCount is the maximum number of vertices for one draw call.
	//
	// On 64bit architectures, this value is 2^32-1, as the index type is uint32.
	// This value cannot be exactly 2^32 especially with WebGL 2, as 2^32th vertex is not rendered correctly.
	// See https://registry.khronos.org/webgl/specs/latest/2.0/#5.18 .
	//
	// On 32bit architectures, this value is an adjusted number so that maxVertexFloatCount doesn't overflow int.
	MaxVertexCount = is64bit*math.MaxUint32 + is32bit*(math.MaxInt32/graphics.VertexFloatCount)

	maxVertexFloatCount = MaxVertexCount * graphics.VertexFloatCount
)

// FlushCommands executes queued commands with the given flush mode.
func FlushCommands(graphicsDriver graphicsdriver.Graphics, mode graphicsdriver.FlushMode) error {
	if err := theCommandQueueManager.flush(graphicsDriver, mode); err != nil {
		return err
	}
	return nil
}

// commandQueue is a command queue for drawing commands.
type commandQueue struct {
	// mgr is the manager that owns this queue, or nil for standalone queues in tests.
	mgr *commandQueueManager

	// commands is a queue of drawing commands.
	commands []command

	// vertices represents a vertices data in OpenGL's array buffer.
	vertices []float32
	indices  []uint32
	quads    []graphics.QuadInstance

	// Fallback expansion scratch used only when flushing drawQuadsCommand to drivers that do
	// not implement graphicsdriver.InstancedQuadDrawer. fbStaticIndices is monotonically populated
	// with [0,1,2,1,2,3, 4,5,6,5,6,7, ...] and reused without regeneration when nv == 0.
	fbVertices      []float32
	fbIndices       []uint32
	fbStaticIndices []uint32
	fbDstRegions    []graphicsdriver.DstRegion

	// fbMaxV, fbMaxI and fbMaxStatic record the largest fallback slice lengths used during the
	// flush in progress so resetCommands observes them into recent.Peak.
	fbMaxV      int
	fbMaxI      int
	fbMaxStatic int

	// verticesUse, indicesUse, quadsUse and fallback peak trackers hold how many elements the
	// flushes of recent frames held for standalone queues without a manager. Managed queues share
	// peaks in mgr.
	verticesUse        recent.Peak
	indicesUse         recent.Peak
	quadsUse           recent.Peak
	fbVerticesUse      recent.Peak
	fbIndicesUse       recent.Peak
	fbStaticIndicesUse recent.Peak

	tmpNumVertexFloats int
	tmpNumQuads        int

	// reportedBufferBytes and reportedUniformBytes are this queue's last contributions to the
	// global bufferBytes and uniformBufferBytes atomic counters.
	reportedBufferBytes  int64
	reportedUniformBytes int64

	// lastDstRegion and lastSrcRegions are the regions of the draw enqueued last, which the last
	// command holds when it is a draw (see sameRegionsAsLast).
	lastDstRegion  image.Rectangle
	lastSrcRegions [graphics.ShaderSrcImageCount]image.Rectangle

	// lastDrawUniforms is the uniform block of the draw command enqueued last, whose blocks a
	// new draw command's are compared with, for merging and for their versions.
	lastDrawUniforms []uint32

	// execVersions and execFlipsY are those of the draw command run last in the flush in progress;
	// zero versions before the first.
	execVersions graphicsdriver.UniformVersions
	execFlipsY   bool

	drawTrianglesCommandPool drawTrianglesCommandPool
	drawQuadsCommandPool     drawQuadsCommandPool
	writePixelsCommandPool   writePixelsCommandPool

	// uploadedBytes are the pixels the write-pixels commands uploaded, given back to the pool of
	// bytes at the end of the frame, and tmpPixelsArgs the scratch they are uploaded with.
	uploadedBytes [][]byte
	tmpPixelsArgs []graphicsdriver.PixelsArgs

	uint32sBuffer uint32sBuffer

	// flushDriver, flushMode, flushSync, flushLogger, flushBorrowed and flushKeepsErr are the
	// arguments of the flush in progress, flushErr its error when it is synchronous and does not
	// keep it, and runFlushFunc q.runFlush, bound once.
	flushDriver   graphicsdriver.Graphics
	flushMode     graphicsdriver.FlushMode
	flushSync     bool
	flushLogger   debug.FrameLogger
	flushBorrowed func(graphicsdriver.Graphics) error
	flushKeepsErr bool
	flushErr      error
	runFlushFunc  func()

	// flushBatchFailed reports whether the last flushWithBorrowed failed as a whole: its Begin or
	// End failed, a transactional driver rolled back a submission mid-flush, or a terminal error
	// stopped it. Errors of single commands that do not roll back the batch do not count.
	flushBatchFailed bool
}

// growSlice ensures s has room for add more elements. When growing, it steps geometrically (2x)
// and seeds at least to seed so new or shrunk queues allocate once instead of stepping through
// Go's ~1.25x append growth.
func growSlice[T any](s []T, add, seed int) []T {
	need := len(s) + add
	if need <= cap(s) {
		return s
	}
	target := max(need, 2*cap(s), seed, minRetainedElements)
	return slices.Grow(s, target-len(s))
}

func (q *commandQueue) vertexSeed() int {
	if q.mgr != nil {
		return q.mgr.vertexSeed()
	}
	return 0
}

func (q *commandQueue) indexSeed() int {
	if q.mgr != nil {
		return q.mgr.indexSeed()
	}
	return 0
}

func (q *commandQueue) quadSeed() int {
	if q.mgr != nil {
		return q.mgr.quadSeed()
	}
	return 0
}

func (q *commandQueue) fbVertexSeed() int {
	if q.mgr != nil {
		return q.mgr.fbVertexSeed()
	}
	return 0
}

func (q *commandQueue) fbIndexSeed() int {
	if q.mgr != nil {
		return q.mgr.fbIndexSeed()
	}
	return 0
}

func (q *commandQueue) fbStaticIndexSeed() int {
	if q.mgr != nil {
		return q.mgr.fbStaticIndexSeed()
	}
	return 0
}

func (q *commandQueue) updateBufferBytes() {
	if q.mgr != &theCommandQueueManager {
		return
	}
	cur := int64(cap(q.vertices))*4 + int64(cap(q.indices))*4 + int64(cap(q.quads))*graphics.QuadInstanceBytes +
		int64(cap(q.fbVertices))*4 + int64(cap(q.fbIndices))*4 + int64(cap(q.fbStaticIndices))*4
	if diff := cur - q.reportedBufferBytes; diff != 0 {
		bufferBytes.Add(diff)
		q.reportedBufferBytes = cur
	}
}

func (q *commandQueue) updateUniformBufferBytes() {
	if q.mgr != &theCommandQueueManager {
		return
	}
	cur := int64(cap(q.uint32sBuffer.buf)) * 4
	if diff := cur - q.reportedUniformBytes; diff != 0 {
		uniformBufferBytes.Add(diff)
		q.reportedUniformBytes = cur
	}
}

const (
	// indicesSIMDMinCount matches graphics.simdMinCount: smaller index slices always take the
	// scalar path in graphics.OffsetIndices, so copying and adding offset in a single pass avoids
	// traversing the slice twice.
	indicesSIMDMinCount = 16
	hasIndicesSIMD      = graphics.UseSIMD
)

func (q *commandQueue) appendIndices(indices []uint32, offset uint32) {
	if len(indices) == 0 {
		return
	}
	n := len(q.indices)
	if n+len(indices) > cap(q.indices) {
		q.indices = growSlice(q.indices, len(indices), q.indexSeed())
		q.updateBufferBytes()
	}
	if offset == 0 {
		q.indices = append(q.indices, indices...)
		return
	}
	if hasIndicesSIMD && len(indices) >= indicesSIMDMinCount {
		q.indices = append(q.indices, indices...)
		graphics.OffsetIndices(q.indices[n:], offset)
		return
	}
	dst := q.indices[n : n+len(indices)]
	_ = dst[len(indices)-1]
	for i, idx := range indices {
		dst[i] = idx + offset
	}
	q.indices = q.indices[:n+len(indices)]
}

// maxVertexFloatCountLimit and maxQuadCountLimit default to the architectural buffer limits and
// may be lowered temporarily by tests in this package to exercise chunk splitting without
// allocating gigabytes of memory.
var (
	maxVertexFloatCountLimit = maxVertexFloatCount
	maxQuadCountLimit        = maxQuadCount
)

// mustUseDifferentVertexBuffer reports whether a different vertex buffer must be used.
func mustUseDifferentVertexBuffer(nextNumVertexFloats int) bool {
	return nextNumVertexFloats < 0 || nextNumVertexFloats > maxVertexFloatCountLimit
}

// EnqueueDrawTrianglesCommand enqueues a drawing-image command.
func (q *commandQueue) EnqueueDrawTrianglesCommand(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	q.enqueueDrawTriangles(dst, srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms, false)
}

// enqueueDrawTriangles enqueues a drawing-image command. invalidateOnLoss makes dst invalidated if
// the draw does not take effect (see Image.DrawTrianglesOrInvalidate).
func (q *commandQueue) enqueueDrawTriangles(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32, invalidateOnLoss bool) {
	if len(vertices) > maxVertexFloatCountLimit {
		panic(fmt.Sprintf("graphicscommand: len(vertices) must equal to or less than %d but was %d", maxVertexFloatCountLimit, len(vertices)))
	}

	var split bool
	if len(vertices) > maxVertexFloatCountLimit-q.tmpNumVertexFloats {
		q.tmpNumVertexFloats = 0
		split = true
	}

	// Assume that all the image sizes are same.
	// Assume that the images are packed from the front in the slice srcs.
	if len(q.vertices)+len(vertices) > cap(q.vertices) {
		q.vertices = growSlice(q.vertices, len(vertices), q.vertexSeed())
		q.updateBufferBytes()
	}
	q.vertices = append(q.vertices, vertices...)
	q.appendIndices(indices, uint32(q.tmpNumVertexFloats/graphics.VertexFloatCount))
	q.tmpNumVertexFloats += len(vertices)

	// TODO: If dst is the screen, reorder the command to be the last.
	var last *drawTrianglesCommand
	if !split && 0 < len(q.commands) {
		if c, ok := q.commands[len(q.commands)-1].(*drawTrianglesCommand); ok && c.canMergeWithoutUniforms(dst, srcs, blend, renderState, shader) {
			last = c
		}
	}

	// Whether the user's block is the last draw command's tells both whether the draw merges and,
	// if it does not, whether its block keeps that command's version.
	prevUniforms := q.lastDrawUniforms
	sameUser := prevUniforms != nil && slices.Equal(prevUniforms[graphics.PreservedUniformDwordCount:], uniforms)

	// Most draws that merge are told so by what the uniforms are made from, without making them.
	if last != nil && sameUser && q.sameRegionsAsLast(shader, dstRegion, srcRegions) {
		q.mergeIntoLast(last, len(vertices), len(indices), dstRegion, invalidateOnLoss)
		return
	}
	q.lastDstRegion = dstRegion
	q.lastSrcRegions = srcRegions

	// prependPreservedUniforms not only prepends values to the given slice but also creates a new slice.
	// Allocating a new slice is necessary to make EnqueueDrawTrianglesCommand safe so far.
	// Only internal uniform members reachable by shader are populated; unread dwords are left zero
	// so draws that differ only in regions the shader cannot see compare equal and merge.
	mask := shader.internalUniformMask()
	uniforms = q.prependPreservedUniforms(uniforms, dst, srcs, dstRegion, srcRegions, shader.is3D(), mask)

	sameInternal := prevUniforms != nil && slices.Equal(prevUniforms[:graphics.PreservedUniformDwordCount], uniforms[:graphics.PreservedUniformDwordCount])
	if last != nil && sameUser && sameInternal {
		q.mergeIntoLast(last, len(vertices), len(indices), dstRegion, invalidateOnLoss)
		// The merged command keeps the last command's uniforms, which are equal.
		q.uint32sBuffer.free(uniforms)
		return
	}

	c := q.drawTrianglesCommandPool.get()
	c.dst = dst
	c.srcs = srcs
	c.numVertexFloats = len(vertices)
	c.blend = blend
	c.renderState = renderState
	c.dstRegions = append(c.dstRegions[:0], graphicsdriver.DstRegion{
		Region:     dstRegion,
		IndexCount: len(indices),
	})
	c.shader = shader
	c.uniforms = uniforms
	c.sameInternalAsPrev = sameInternal
	c.sameUserAsPrev = sameUser
	c.invalidateOnLoss = invalidateOnLoss
	c.firstCaller = ""
	if debug.IsDebug {
		file, line, typ := debug.FirstCaller()
		switch typ {
		case debug.CallerTypeRegular:
			c.firstCaller = fmt.Sprintf("%s:%d", file, line)
		case debug.CallerTypeInternal:
			c.firstCaller = fmt.Sprintf("%s:%d (internal)", file, line)
		}
	}
	q.commands = append(q.commands, c)
	q.lastDrawUniforms = c.uniforms
}

// maxQuadCount is capped by both the 32-bit instanced quad buffer byte limit and the fallback
// expanded vertex float limit so a single drawQuadsCommand always fits in a fallback chunk
// without overflowing int on 32-bit targets.
const maxQuadCount = min(math.MaxUint32/graphics.QuadInstanceBytes, maxVertexFloatCount/(4*graphics.VertexFloatCount))

func mustUseDifferentQuadBuffer(nextNumQuads int) bool {
	return nextNumQuads < 0 || nextNumQuads > maxQuadCountLimit
}

// EnqueueDrawQuadsCommand enqueues an index-free instanced quad drawing command.
func (q *commandQueue) EnqueueDrawQuadsCommand(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	if len(quads) == 0 {
		return
	}
	if len(quads) > maxQuadCountLimit {
		panic(fmt.Sprintf("graphicscommand: len(quads) must be <= %d but was %d", maxQuadCountLimit, len(quads)))
	}

	var split bool
	if len(quads) > maxQuadCountLimit-q.tmpNumQuads {
		q.tmpNumQuads = 0
		split = true
	}

	if len(q.quads)+len(quads) > cap(q.quads) {
		q.quads = growSlice(q.quads, len(quads), q.quadSeed())
		q.updateBufferBytes()
	}
	q.quads = append(q.quads, quads...)
	q.tmpNumQuads += len(quads)

	var last *drawQuadsCommand
	if !split && 0 < len(q.commands) {
		if c, ok := q.commands[len(q.commands)-1].(*drawQuadsCommand); ok && c.canMergeWithoutUniforms(dst, srcs, blend, shader) {
			last = c
		}
	}

	prevUniforms := q.lastDrawUniforms
	sameUser := prevUniforms != nil && slices.Equal(prevUniforms[graphics.PreservedUniformDwordCount:], uniforms)

	if last != nil && sameUser && q.sameRegionsAsLast(shader, dstRegion, srcRegions) {
		q.mergeIntoLastQuads(last, len(quads), dstRegion)
		return
	}
	q.lastDstRegion = dstRegion
	q.lastSrcRegions = srcRegions

	mask := shader.internalUniformMask()
	uniforms = q.prependPreservedUniforms(uniforms, dst, srcs, dstRegion, srcRegions, false, mask)

	sameInternal := prevUniforms != nil && slices.Equal(prevUniforms[:graphics.PreservedUniformDwordCount], uniforms[:graphics.PreservedUniformDwordCount])
	if last != nil && sameUser && sameInternal {
		q.mergeIntoLastQuads(last, len(quads), dstRegion)
		q.uint32sBuffer.free(uniforms)
		return
	}

	c := q.drawQuadsCommandPool.get()
	c.dst = dst
	c.srcs = srcs
	c.blend = blend
	c.dstRegions = append(c.dstRegions[:0], graphicsdriver.QuadDstRegion{
		Region:    dstRegion,
		QuadCount: len(quads),
	})
	c.shader = shader
	c.uniforms = uniforms
	c.sameInternalAsPrev = sameInternal
	c.sameUserAsPrev = sameUser
	c.firstCaller = ""
	if debug.IsDebug {
		file, line, typ := debug.FirstCaller()
		switch typ {
		case debug.CallerTypeRegular:
			c.firstCaller = fmt.Sprintf("%s:%d", file, line)
		case debug.CallerTypeInternal:
			c.firstCaller = fmt.Sprintf("%s:%d (internal)", file, line)
		}
	}
	q.commands = append(q.commands, c)
	q.lastDrawUniforms = c.uniforms
}

func (q *commandQueue) mergeIntoLastQuads(last *drawQuadsCommand, quads int, dstRegion image.Rectangle) {
	if r := &last.dstRegions[len(last.dstRegions)-1]; r.Region == dstRegion {
		r.QuadCount += quads
		return
	}
	last.dstRegions = append(last.dstRegions, graphicsdriver.QuadDstRegion{
		Region:    dstRegion,
		QuadCount: quads,
	})
}

// sameRegionsAsLast reports whether a draw with shader and the given regions has the internal
// uniform block of the last command, which draws to the same destination from the same sources
// with shader: it does when the draw enqueued last, whose block is the last command's, had the
// same regions, as far as shader reads them. It may report false for equal blocks.
func (q *commandQueue) sameRegionsAsLast(shader *Shader, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle) bool {
	mask := shader.internalUniformMask()
	if mask&shaderir.InternalUniformDstOrigin != 0 && q.lastDstRegion.Min != dstRegion.Min {
		return false
	}
	if mask&shaderir.InternalUniformDstSize != 0 && q.lastDstRegion.Size() != dstRegion.Size() {
		return false
	}
	if mask&(shaderir.InternalUniformSrcOrigins|shaderir.InternalUniformSrcSizes) != 0 {
		checkOrigin := mask&shaderir.InternalUniformSrcOrigins != 0
		checkSize := mask&shaderir.InternalUniformSrcSizes != 0
		for k := range srcRegions {
			if checkOrigin && q.lastSrcRegions[k].Min != srcRegions[k].Min {
				return false
			}
			if checkSize && q.lastSrcRegions[k].Size() != srcRegions[k].Size() {
				return false
			}
		}
	}
	return true
}

// uniformVersions returns the versions of the blocks of c, the next draw command run in the flush
// in progress, whose Y flip is flipsY. A block keeps the version of the draw command run before
// it when it was equal to that command's at enqueueing and the flip, which only the internal
// block takes, is the same.
func (q *commandQueue) uniformVersions(c *drawTrianglesCommand, flipsY bool) graphicsdriver.UniformVersions {
	return q.uniformVersionsFlags(c.sameInternalAsPrev, c.sameUserAsPrev, flipsY)
}

func (q *commandQueue) uniformVersionsFlags(sameInternal, sameUser, flipsY bool) graphicsdriver.UniformVersions {
	v := q.execVersions
	if v.Internal == 0 || !sameInternal || flipsY != q.execFlipsY {
		v.Internal = graphicsdriver.NewUniformVersion()
	}
	if v.User == 0 || !sameUser {
		v.User = graphicsdriver.NewUniformVersion()
	}
	q.execVersions = v
	q.execFlipsY = flipsY
	return v
}

// mergeIntoLast adds the vertices and indices appended last to last, the last command.
func (q *commandQueue) mergeIntoLast(last *drawTrianglesCommand, vertexFloats, indices int, dstRegion image.Rectangle, invalidateOnLoss bool) {
	last.numVertexFloats += vertexFloats
	// The merged draws run or fail as one, so dst depends on the whole command when it depends on any.
	last.invalidateOnLoss = last.invalidateOnLoss || invalidateOnLoss
	if r := &last.dstRegions[len(last.dstRegions)-1]; r.Region == dstRegion {
		r.IndexCount += indices
		return
	}
	last.dstRegions = append(last.dstRegions, graphicsdriver.DstRegion{
		Region:     dstRegion,
		IndexCount: indices,
	})
}

// Enqueue enqueues a drawing command other than a draw-triangles command.
//
// For a draw-triangles command, use EnqueueDrawTrianglesCommand.
func (q *commandQueue) Enqueue(command command) {
	// TODO: If dst is the screen, reorder the command to be the last.
	q.commands = append(q.commands, command)
}

// Flush flushes the command queue.
func (q *commandQueue) Flush(graphicsDriver graphicsdriver.Graphics, mode graphicsdriver.FlushMode) error {
	return q.flushQueued(graphicsDriver, mode, false, nil, false)
}

// flushQueued runs the queue on the render thread. It returns the flush's error with those of
// earlier asynchronous flushes, unless keepErr is set: then it returns nothing, and its error
// stays, with whether the batch failed as a whole, for the next flush to return, as an
// asynchronous flush's does.
func (q *commandQueue) flushQueued(graphicsDriver graphicsdriver.Graphics, mode graphicsdriver.FlushMode, forceSync bool, borrowed func(graphicsdriver.Graphics) error, keepErr bool) error {
	mgr := q.mgr
	if mgr == nil {
		mgr = &theCommandQueueManager
	}

	if termErr := mgr.loadTerminalErr(); termErr != nil {
		// A terminal error is permanently latched: never invoke the dead driver again.
		// Pending disposals were already discarded when terminalErr was latched; settle
		// this detached queue locally so proxies fail, ManagedBytes release, and callbacks abort.
		q.resetCommands(mode, 0, nil, true)
		mgr.putCommandQueue(q)
		if keepErr {
			return nil
		}
		return joinTerminalErr(mgr.drainAsyncErr(), termErr)
	}

	// Disable asynchronous rendering when presenting, as vsync is on and asynchronous rendering
	// causes a rendering delay (#2822).
	// Also synchronize when a prior async error is latched or pending disposals are waiting so
	// callers observe errors promptly and recovery disposals complete in order.
	sync := forceSync || mode == graphicsdriver.FlushModePresent || mgr.hasAsyncErr() || mgr.hasPendingDisposals()
	if !sync {
		for _, c := range q.commands {
			if c.NeedsSync() {
				sync = true
				break
			}
		}
	}

	// The flush's arguments are kept in q rather than captured by a closure, so that a flush
	// allocates nothing. q is not touched by anyone else until it is put back in the pool.
	q.flushDriver = graphicsDriver
	q.flushMode = mode
	q.flushSync = sync
	q.flushLogger = debug.SwitchFrameLogger()
	q.flushBorrowed = borrowed
	q.flushKeepsErr = keepErr
	q.flushErr = nil
	if q.runFlushFunc == nil {
		q.runFlushFunc = q.runFlush
	}
	if threadErr := runOnRenderThread(q.runFlushFunc, sync); threadErr != nil {
		// runFlush never executed because the render thread is stopped. Discard any carried
		// disposals (the render thread has exited so no concurrent access is possible), latch the
		// terminal error, and settle the unsubmitted queue now so proxies transition to failed,
		// ManagedBytes are released, and callbacks abort.
		logger := q.flushLogger
		q.flushDriver = nil
		q.flushLogger = nil
		q.flushBorrowed = nil
		q.flushErr = nil
		if logger != nil {
			logger.Flush()
		}
		_ = mgr.takePendingDisposals()
		mgr.latchTerminalErr(threadErr)
		q.resetCommands(mode, 0, nil, true)
		mgr.putCommandQueue(q)
		if keepErr {
			// The terminal error is latched: every later flush returns it.
			return nil
		}
		return joinTerminalErr(mgr.drainAsyncErr(), threadErr)
	}

	if sync {
		err := q.flushErr
		q.flushErr = nil
		mgr.putCommandQueue(q)
		return err
	}

	if keepErr {
		return nil
	}
	err := mgr.drainAsyncErr()
	if termErr := mgr.loadTerminalErr(); termErr != nil {
		return joinTerminalErr(err, termErr)
	}
	return err
}

func joinTerminalErr(priorErr, termErr error) error {
	if priorErr == nil {
		return termErr
	}
	if termErr == nil || errors.Is(priorErr, termErr) {
		return priorErr
	}
	return errors.Join(priorErr, termErr)
}

// isTerminalError reports whether err represents a terminal device/thread loss where the driver
// can no longer execute commands or disposals.
func isTerminalError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, thread.ErrThreadStopped) {
		return true
	}
	return hasDeviceLostError(err)
}

func hasDeviceLostError(err error) bool {
	if err == nil {
		return false
	}
	if dl, ok := err.(interface{ IsDeviceLost() bool }); ok && dl.IsDeviceLost() {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return hasDeviceLostError(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if hasDeviceLostError(e) {
				return true
			}
		}
	}
	return false
}

// runFlush runs the flush Flush set up, on the render thread.
func (q *commandQueue) runFlush() {
	mgr := q.mgr
	if mgr == nil {
		mgr = &theCommandQueueManager
	}
	driver, mode, sync, logger, borrowed, keepErr := q.flushDriver, q.flushMode, q.flushSync, q.flushLogger, q.flushBorrowed, q.flushKeepsErr
	q.flushDriver, q.flushLogger, q.flushBorrowed = nil, nil, nil
	defer logger.Flush()

	var priorErr error
	var priorBatchFailed bool
	if sync {
		priorErr, priorBatchFailed = mgr.drainAsyncErrState()
	}

	// Never run a borrowed body (ReadPixels buffer write or RunExternal callback) after a prior
	// asynchronous batch failed as a whole; settle or run the detached prefix queue so
	// lifecycle/disposals are preserved. A prior batch whose failed commands were only skipped
	// does not stop it: those commands affect only their own proxies (§0.1), and their errors
	// are still returned with the borrowed flush's.
	if priorBatchFailed {
		borrowed = nil
	}

	termErr := mgr.loadTerminalErr()
	if termErr == nil && isTerminalError(priorErr) {
		if q.mgr != nil {
			_ = q.mgr.takePendingDisposals()
		}
		mgr.latchTerminalErr(priorErr)
		termErr = mgr.loadTerminalErr()
	}

	var err error
	batchFailed := true
	if termErr != nil {
		if q.mgr != nil {
			_ = q.mgr.takePendingDisposals()
		}
		q.resetCommands(mode, 0, nil, true)
		err = joinTerminalErr(priorErr, termErr)
	} else {
		flushErr := q.flushWithBorrowed(driver, mode, logger, borrowed)
		batchFailed = q.flushBatchFailed
		err = errors.Join(priorErr, flushErr)
		if isTerminalError(flushErr) {
			if q.mgr != nil {
				_ = q.mgr.takePendingDisposals()
			}
			mgr.latchTerminalErr(flushErr)
		} else if isTerminalError(err) {
			if q.mgr != nil {
				_ = q.mgr.takePendingDisposals()
			}
			mgr.latchTerminalErr(err)
		}
	}

	if err != nil {
		if sync && !keepErr {
			q.flushErr = err
			return
		}
		if termErr == nil || !mgr.hasAsyncErr() {
			mgr.storeAsyncErr(err, batchFailed || priorBatchFailed)
		}
	} else if mode != graphicsdriver.FlushModeIntermediate {
		completedFrames.Add(1)
	}

	if !sync {
		mgr.putCommandQueue(q)
	}
}

// resetCommands releases commands and buffers after a flush, whether it succeeded or failed.
// Commands at index >= executedCount did not execute, which happens only when the batch failed as
// a whole (Begin failed, or a terminal error stopped it; a command's own recoverable error does not
// stop the others), and are settled according to §0.1 / §2.2(1):
//   - unexecuted newImageCommand / newShaderCommand transition their proxy to proxyFailed;
//   - unexecuted dispose* commands on live resources (plus unexecDisposals from earlier batches)
//     are carried forward in pendingDisposals unless terminal is true;
//   - unexecuted writePixelsCommand release any untaken ManagedBytes;
//   - unexecuted content-defining commands invalidate their live destination unless terminal is
//     true (see commandLost);
//   - unexecuted callbackCommand complete so ordering gates cannot deadlock.
func (q *commandQueue) resetCommands(mode graphicsdriver.FlushMode, executedCount int, unexecDisposals []command, terminal bool) {
	if !terminal && q.mgr != nil && len(unexecDisposals) > 0 {
		q.mgr.appendPendingDisposals(unexecDisposals...)
	}

	// Release the commands explicitly (#1803).
	// Apparently, the part of a slice between len and cap-1 still holds references.
	// Then, resetting the length by [:0] doesn't release the references.
	for i, c := range q.commands {
		unexecuted := i >= executedCount
		if unexecuted && !terminal {
			// A terminal error leaves the driver dead: nothing may be released through it.
			if dst := contentDefiningDst(c); dst != nil {
				dst.markContentLost()
			}
		}
		switch c := c.(type) {
		case *drawTrianglesCommand:
			q.drawTrianglesCommandPool.put(c)
		case *drawQuadsCommand:
			q.drawQuadsCommandPool.put(c)
		case *writePixelsCommand:
			c.releaseUntakenPixels()
			// An image's pendingWrite may still point to c, but it is not used once the
			// queue's generation has passed.
			q.writePixelsCommandPool.put(c)
		case *newImageCommand:
			if unexecuted && c.result != nil && c.result.state == proxyUninit {
				c.result.markFailed()
			}
		case *newShaderCommand:
			if unexecuted && c.result != nil && c.result.state == proxyUninit {
				c.result.markFailed()
			}
		case *disposeImageCommand:
			if unexecuted && !terminal && q.mgr != nil && c.target != nil && c.target.state == proxyLive {
				q.mgr.appendPendingDisposals(c)
			}
		case *disposeShaderCommand:
			if unexecuted && !terminal && q.mgr != nil && c.target != nil && c.target.state == proxyLive {
				q.mgr.appendPendingDisposals(c)
			}
		case *disposeSurfaceCommand:
			if unexecuted && !terminal && q.mgr != nil && c.surface != nil && !c.done {
				q.mgr.appendPendingDisposals(c)
			}
		case *callbackCommand:
			// Complete any unexecuted callback when a flush fails early and drops the queue so
			// ordering gates (e.g. Surface resize) cannot stick shut forever, signaling aborted=true.
			if !c.done {
				c.done = true
				c.f(true)
			}
		}
		q.commands[i] = nil
	}
	q.commands = q.commands[:0]
	q.lastDrawUniforms = nil
	q.tmpNumVertexFloats = 0
	q.tmpNumQuads = 0
	// No command refers to the vertices, indices or quads any more, and the driver has copied them.
	fbMaxV, fbMaxI, fbMaxStatic := q.fbMaxV, q.fbMaxI, q.fbMaxStatic
	q.fbMaxV, q.fbMaxI, q.fbMaxStatic = 0, 0, 0
	if q.mgr != nil {
		if fbMaxV > 0 || fbMaxI > 0 || fbMaxStatic > 0 {
			q.mgr.observeFallbackBuffers(fbMaxV, fbMaxI, fbMaxStatic)
		}
		vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak := q.mgr.bufferLimits()
		q.vertices = shrinkToLimit(q.vertices, vLimit)
		q.indices = shrinkToLimit(q.indices, iLimit)
		q.quads = shrinkToLimit(q.quads, qLimit)
		q.fbVertices = shrinkFallbackToLimit(q.fbVertices, fbvPeak)
		q.fbIndices = shrinkFallbackToLimit(q.fbIndices, fbiPeak)
		q.fbStaticIndices = shrinkStaticIndicesToLimit(q.fbStaticIndices, fbsPeak)
		q.updateBufferBytes()
	} else {
		q.vertices = shrinkToRecentUseWindow(q.vertices, &q.verticesUse, BufferPeakWindow)
		q.indices = shrinkToRecentUseWindow(q.indices, &q.indicesUse, BufferPeakWindow)
		q.quads = shrinkToRecentUseWindow(q.quads, &q.quadsUse, BufferPeakWindow)
		q.fbVerticesUse.ObserveNowWindow(fbMaxV, BufferPeakWindow)
		q.fbIndicesUse.ObserveNowWindow(fbMaxI, BufferPeakWindow)
		q.fbStaticIndicesUse.ObserveNowWindow(fbMaxStatic, BufferPeakWindow)
		q.fbVertices = shrinkFallbackToLimit(q.fbVertices, q.fbVerticesUse.Max())
		q.fbIndices = shrinkFallbackToLimit(q.fbIndices, q.fbIndicesUse.Max())
		q.fbStaticIndices = shrinkStaticIndicesToLimit(q.fbStaticIndices, q.fbStaticIndicesUse.Max())
	}
	q.fbDstRegions = keepSmall(q.fbDstRegions, pooledDstRegions)

	// Return uploaded bytes on every flush (including intermediate flushes) so headless
	// ReadPixels loops and external replays do not leak buffers.
	for i, bs := range q.uploadedBytes {
		graphics.PutBytes(bs)
		q.uploadedBytes[i] = nil
	}
	q.uploadedBytes = keepSmall(q.uploadedBytes, 4*maxKeptWrites)

	if mode != graphicsdriver.FlushModeIntermediate {
		q.uint32sBuffer.reset()
		q.updateUniformBufferBytes()
		// The frame's upload bytes are back in the pool.
		graphics.AdvanceBytesPoolFrame()
	} else {
		q.uint32sBuffer.rewind()
	}
}

func logCommand(logger debug.FrameLogger, c command) {
	str := c.String()
	for {
		head, tail, ok := strings.Cut(str, "\n")
		logger.FrameLogf("  %s\n", head)
		if !ok {
			break
		}
		str = tail
	}
}

// flush must be called on the render thread.
func (q *commandQueue) flush(graphicsDriver graphicsdriver.Graphics, mode graphicsdriver.FlushMode, logger debug.FrameLogger) error {
	return q.flushWithBorrowed(graphicsDriver, mode, logger, nil)
}

// flushWithBorrowed executes any carried-over disposals, q.commands, and an optional borrowed
// tail operation on the render thread inside a single Begin/End batch.
//
// Failures follow §0.1. A recoverable error of one command affects only that command and the
// proxies that depend on it: a failed creation fails its own proxy alone, and a command whose
// destination, sources or shader are not live is skipped without calling the driver. The batch
// goes on with the next command, and the commands' errors are returned joined once it ends; the
// index, vertex and quad offsets advance past a skipped draw as if it had run. Only a terminal
// error, or a failure of Begin or End, fails the batch as a whole (see flushBatchFailed).
//
// A content-defining command, a write-pixels command or a draw enqueued with
// Image.DrawTrianglesOrInvalidate, that does not take effect invalidates its destination (see
// commandLost), so that no image is left looking valid without the content it was given. That
// includes those of a batch a transactional driver rolled back (see settleRollback).
func (q *commandQueue) flushWithBorrowed(graphicsDriver graphicsdriver.Graphics, mode graphicsdriver.FlushMode, logger debug.FrameLogger, borrowed func(graphicsdriver.Graphics) error) (err error) {
	q.flushBatchFailed = false

	var pending []command
	if q.mgr != nil {
		pending = q.mgr.takePendingDisposals()
	}

	// Complete the frame even when no commands remain after an intermediate flush.
	if len(pending) == 0 && len(q.commands) == 0 && borrowed == nil && mode == graphicsdriver.FlushModeIntermediate {
		return nil
	}

	disposalExecIdx := 0
	cmdExecIdx := 0
	var pendingCallbacks []*callbackCommand
	abortPendingCallbacks := func() {
		for _, cb := range pendingCallbacks {
			if !cb.done {
				cb.done = true
				cb.f(true)
			}
		}
		clear(pendingCallbacks)
		pendingCallbacks = pendingCallbacks[:0]
	}
	// cmdErrs are the recoverable errors of single commands, which the batch runs without.
	var cmdErrs []error
	// batchFailed reports whether Begin or End failed, or a terminal error stopped the batch;
	// batchRolledBack reports whether a transactional driver rolled back a submission mid-flush;
	// endFailed reports whether End failed after every command had been given to the driver.
	var batchFailed, batchRolledBack, endFailed bool
	defer func() {
		terminal := isTerminalError(err)
		if err != nil && !terminal {
			if q.settleRollback(q.commands[:cmdExecIdx], endFailed, nil) {
				batchRolledBack = true
			}
		}
		q.flushBatchFailed = batchFailed || batchRolledBack || terminal
		if !q.flushBatchFailed {
			// The batch was submitted: commit collected callbacks in command order. Those of a
			// failed or rolled-back batch are aborted immediately on rollback or by resetCommands.
			for _, cb := range pendingCallbacks {
				if !cb.done {
					cb.done = true
					cb.f(false)
				}
			}
		}
		var unexecDisposals []command
		if disposalExecIdx < len(pending) {
			unexecDisposals = pending[disposalExecIdx:]
		}
		q.resetCommands(mode, cmdExecIdx, unexecDisposals, terminal)
	}()

	es := q.indices
	vs := q.vertices
	qs := q.quads
	logger.FrameLogf("Graphics commands:\n")

	// The first draw command compares with none run (see uniformVersions).
	q.execVersions = graphicsdriver.UniformVersions{}
	q.execFlipsY = false

	if err = graphicsDriver.Begin(); err != nil {
		batchFailed = true
		return err
	}

	defer func() {
		// Call End even if an error causes, or the graphics driver's state might be stale (#2388).
		if graphicsErr := graphicsDriver.End(mode); graphicsErr != nil {
			batchFailed = true
			endFailed = true
			err = errors.Join(err, graphicsErr)
		}
	}()

	flushes.Add(1)
	commandsRun.Add(int64(len(pending) + len(q.commands)))
	verticesSent.Add(int64(len(q.vertices)/graphics.VertexFloatCount + len(q.quads)*4))

	for i, c := range pending {
		e := c.Exec(q, graphicsDriver, 0)
		disposalExecIdx = i + 1
		if e != nil {
			cmdErrs = append(cmdErrs, e)
			if isTerminalError(e) {
				batchFailed = true
				return joinErrs(cmdErrs)
			}
			if q.settleRollback(nil, false, e) {
				batchRolledBack = true
			}
			continue
		}
		if debug.IsDebug {
			logCommand(logger, c)
		}
	}

	iqd, useInstanced := graphicsDriver.(graphicsdriver.InstancedQuadDrawer)
	if useInstanced {
		useInstanced = graphicsDriver.Capabilities().SupportsInstancedQuads
	}

	cs := q.commands
	baseIdx := 0
	// triEnqV mirrors enqueueDrawTriangles's tmpNumVertexFloats across chunks so we know the
	// enqueue-time vertex float base of every drawTrianglesCommand and can rebase indices when a
	// quad-triggered split separates triangle draws that shared one enqueue-time vertex run.
	triEnqV := 0
	for len(cs) > 0 {
		var nv int
		var ne int
		var nq int
		var nc int
		var chunkTriBase int
		var hasChunkTri bool
		for _, c := range cs {
			switch c := c.(type) {
			case *drawTrianglesCommand:
				v := c.numVertices()
				enqSplit := v > maxVertexFloatCountLimit-triEnqV
				if enqSplit && hasChunkTri {
					goto chunkReady
				}
				usedV := nv
				if !useInstanced {
					usedV += nq * 4 * graphics.VertexFloatCount
				}
				if nc > 0 && v > maxVertexFloatCountLimit-usedV {
					goto chunkReady
				}
				if enqSplit {
					triEnqV = 0
				}
				if !hasChunkTri && (v > 0 || c.numIndices() > 0) {
					chunkTriBase = triEnqV
					hasChunkTri = true
				}
				triEnqV += v
				nv += v
				ne += c.numIndices()
			case *drawQuadsCommand:
				qCount := c.numQuads()
				if useInstanced {
					if nc > 0 && qCount > maxQuadCountLimit-nq {
						goto chunkReady
					}
				} else {
					usedV := nv + nq*4*graphics.VertexFloatCount
					addV := qCount * 4 * graphics.VertexFloatCount
					if nc > 0 && addV > maxVertexFloatCountLimit-usedV {
						goto chunkReady
					}
				}
				nq += qCount
			}
			nc++
		}
	chunkReady:
		// A buffer the driver does not take skips the chunk's draws that read it, as their
		// sources would be missing; the chunk's other commands still run.
		var trianglesErr, quadsErr error
		var chunkVS []float32
		var chunkES []uint32
		var chunkQS []graphics.QuadInstance
		quadIndexOffset := ne
		if useInstanced {
			if 0 < ne {
				chunkVS, chunkES = vs[:nv], es[:ne]
				if chunkTriBase > 0 {
					graphics.OffsetIndices(chunkES, -uint32(chunkTriBase/graphics.VertexFloatCount))
				}
				trianglesErr = graphicsDriver.SetVertices(chunkVS, chunkES)
				es = es[ne:]
			}
			if 0 < nv {
				vs = vs[nv:]
			}
			if 0 < nq {
				chunkQS = qs[:nq]
				quadsErr = iqd.SetQuadInstances(chunkQS)
				qs = qs[nq:]
			}
		} else if nq == 0 {
			if 0 < ne {
				chunkVS, chunkES = vs[:nv], es[:ne]
				if chunkTriBase > 0 {
					graphics.OffsetIndices(chunkES, -uint32(chunkTriBase/graphics.VertexFloatCount))
				}
				trianglesErr = graphicsDriver.SetVertices(chunkVS, chunkES)
				es = es[ne:]
			}
			if 0 < nv {
				vs = vs[nv:]
			}
		} else {
			// Fallback path for drivers without InstancedQuadDrawer: keep triangle vertices
			// at [0..nv) (rebasing indices if a prior quad-induced split advanced vs), and
			// append expanded quad vertices after nv with generated quad indices appended after
			// es[:ne). When nv == 0 && ne == 0, reuse monotonically-populated static quad indices.
			totalV := nv + nq*4*graphics.VertexFloatCount
			totalE := ne + nq*6
			if cap(q.fbVertices) < totalV {
				q.fbVertices = growSlice(q.fbVertices[:0], totalV, q.fbVertexSeed())
				q.updateBufferBytes()
			}
			q.fbVertices = q.fbVertices[:totalV]
			if nv > 0 {
				copy(q.fbVertices[:nv], vs[:nv])
				vs = vs[nv:]
			}
			graphics.ExpandQuadInstances(q.fbVertices[nv:], qs[:nq])
			qs = qs[nq:]
			q.fbMaxV = max(q.fbMaxV, totalV)
			if nv == 0 && ne == 0 {
				q.ensureStaticQuadIndices(nq)
				chunkES = q.fbStaticIndices[:totalE]
				q.fbMaxStatic = max(q.fbMaxStatic, totalE)
			} else {
				if cap(q.fbIndices) < totalE {
					q.fbIndices = growSlice(q.fbIndices[:0], totalE, q.fbIndexSeed())
					q.updateBufferBytes()
				}
				q.fbIndices = q.fbIndices[:totalE]
				if ne > 0 {
					copy(q.fbIndices[:ne], es[:ne])
					if chunkTriBase > 0 {
						graphics.OffsetIndices(q.fbIndices[:ne], -uint32(chunkTriBase/graphics.VertexFloatCount))
					}
					es = es[ne:]
				}
				baseV := uint32(nv / graphics.VertexFloatCount)
				fillQuadIndices(q.fbIndices[ne:], baseV, nq)
				chunkES = q.fbIndices
				q.fbMaxI = max(q.fbMaxI, totalE)
			}
			chunkVS = q.fbVertices
			// The quads' vertices are in the triangles' buffer: both fail with it.
			trianglesErr = graphicsDriver.SetVertices(chunkVS, chunkES)
			quadsErr = trianglesErr
		}
		if trianglesErr != nil {
			cmdErrs = append(cmdErrs, trianglesErr)
		}
		if quadsErr != nil && useInstanced {
			cmdErrs = append(cmdErrs, quadsErr)
		}
		if isTerminalError(trianglesErr) || isTerminalError(quadsErr) {
			cmdExecIdx = baseIdx
			batchFailed = true
			return joinErrs(cmdErrs)
		}
		if trianglesErr != nil && q.settleRollback(q.commands[:baseIdx], false, trianglesErr) {
			batchRolledBack = true
			abortPendingCallbacks()
			q.execVersions = graphicsdriver.UniformVersions{}
		}
		if quadsErr != nil && useInstanced && q.settleRollback(q.commands[:baseIdx], false, quadsErr) {
			batchRolledBack = true
			abortPendingCallbacks()
			q.execVersions = graphicsdriver.UniformVersions{}
			if len(chunkES) > 0 && trianglesErr == nil {
				if reErr := graphicsDriver.SetVertices(chunkVS, chunkES); reErr != nil {
					trianglesErr = reErr
					cmdErrs = append(cmdErrs, reErr)
					if isTerminalError(reErr) {
						cmdExecIdx = baseIdx
						batchFailed = true
						return joinErrs(cmdErrs)
					}
				}
			}
		}

		var indexOffset int
		var quadOffset int
		for i, c := range cs[:nc] {
			var e error
			// skipped reports whether the command did not run as its vertices or quads are missing,
			// whose error is already recorded.
			var skipped bool
			switch c := c.(type) {
			case *drawTrianglesCommand:
				if trianglesErr != nil {
					skipped = true
				} else {
					e = c.Exec(q, graphicsDriver, indexOffset)
				}
				indexOffset += c.numIndices()
			case *drawQuadsCommand:
				if quadsErr != nil {
					skipped = true
				} else if useInstanced {
					e = c.execInstanced(q, graphicsDriver, iqd, quadOffset)
				} else {
					e = c.execFallback(q, graphicsDriver, quadIndexOffset)
				}
				quadOffset += c.numQuads()
				quadIndexOffset += c.numQuads() * 6
			case *callbackCommand:
				pendingCallbacks = append(pendingCallbacks, c)
				e = c.Exec(q, graphicsDriver, indexOffset)
			default:
				e = c.Exec(q, graphicsDriver, indexOffset)
			}
			cmdExecIdx = baseIdx + i + 1
			if skipped {
				q.commandLost(c)
				continue
			}
			if e != nil {
				cmdErrs = append(cmdErrs, e)
				if isTerminalError(e) {
					batchFailed = true
					return joinErrs(cmdErrs)
				}
				q.commandLost(c)
				// A command's error may also tell of a submission a transactional driver had to
				// make early and that it rolled back, with the commands before this one.
				if q.settleRollback(q.commands[:baseIdx+i], false, e) {
					batchRolledBack = true
					abortPendingCallbacks()
					q.execVersions = graphicsdriver.UniformVersions{}
					if i+1 < nc {
						var needVertices, needQuads bool
						for _, rem := range cs[i+1 : nc] {
							switch rem.(type) {
							case *drawTrianglesCommand:
								needVertices = true
							case *drawQuadsCommand:
								if useInstanced {
									needQuads = true
								} else {
									needVertices = true
								}
							}
						}
						if needVertices && len(chunkES) > 0 && trianglesErr == nil {
							if reErr := graphicsDriver.SetVertices(chunkVS, chunkES); reErr != nil {
								trianglesErr = reErr
								if !useInstanced && nq > 0 {
									quadsErr = reErr
								}
								cmdErrs = append(cmdErrs, reErr)
								if isTerminalError(reErr) {
									batchFailed = true
									return joinErrs(cmdErrs)
								}
							}
						}
						if needQuads && len(chunkQS) > 0 && quadsErr == nil {
							if reErr := iqd.SetQuadInstances(chunkQS); reErr != nil {
								quadsErr = reErr
								cmdErrs = append(cmdErrs, reErr)
								if isTerminalError(reErr) {
									batchFailed = true
									return joinErrs(cmdErrs)
								}
								// If SetQuadInstances triggered a transactional rollback after
								// SetVertices succeeded, the uploaded vertices were lost with the
								// rolled-back batch too.
								if needVertices && trianglesErr == nil && q.settleRollback(nil, false, reErr) {
									trianglesErr = reErr
								}
							}
						}
					}
				}
				continue
			}
			if debug.IsDebug {
				logCommand(logger, c)
			}
		}
		baseIdx += nc
		cs = cs[nc:]
	}

	if borrowed != nil && !batchRolledBack {
		if e := borrowed(graphicsDriver); e != nil {
			cmdErrs = append(cmdErrs, e)
			if isTerminalError(e) {
				batchFailed = true
			} else {
				// The borrowed body (ReadPixels) may submit first; a transactional driver that
				// rolled that submission back took this flush's earlier commands with it.
				if q.settleRollback(q.commands[:baseIdx], false, e) {
					batchRolledBack = true
					abortPendingCallbacks()
				}
			}
		}
	}

	return joinErrs(cmdErrs)
}

// ensureStaticQuadIndices ensures q.fbStaticIndices is populated for at least nq quads.
func (q *commandQueue) ensureStaticQuadIndices(nq int) {
	need := nq * 6
	have := len(q.fbStaticIndices)
	if need <= have {
		return
	}
	if need > cap(q.fbStaticIndices) {
		q.fbStaticIndices = growSlice(q.fbStaticIndices, need-have, q.fbStaticIndexSeed())
		q.updateBufferBytes()
	}
	q.fbStaticIndices = q.fbStaticIndices[:need]
	startQuad := have / 6
	fillQuadIndices(q.fbStaticIndices[have:], uint32(4*startQuad), nq-startQuad)
}

func fillQuadIndices(dst []uint32, baseV uint32, nq int) {
	if nq <= 0 {
		return
	}
	_ = dst[6*nq-1]
	for k := range nq {
		b := baseV + uint32(4*k)
		off := 6 * k
		dst[off] = b
		dst[off+1] = b + 1
		dst[off+2] = b + 2
		dst[off+3] = b + 1
		dst[off+4] = b + 2
		dst[off+5] = b + 3
	}
}

// joinErrs returns the error of errs: nil for none, the error itself for one, or else them joined.
func joinErrs(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		return errors.Join(errs...)
	}
}

// commandLost settles c, a command that did not take effect, whether it was skipped or the driver
// failed it. The next draw does not take its uniform versions from a draw that did not run, and a
// content-defining command invalidates its live destination: a write-pixels command, or a draw
// enqueued with Image.DrawTrianglesOrInvalidate. Other draws only miss from their destination.
func (q *commandQueue) commandLost(c command) {
	switch c := c.(type) {
	case *drawTrianglesCommand:
		q.execVersions = graphicsdriver.UniformVersions{}
		if c.invalidateOnLoss && c.dst != nil {
			c.dst.markContentLost()
		}
	case *drawQuadsCommand:
		q.execVersions = graphicsdriver.UniformVersions{}
	case *writePixelsCommand:
		if len(c.args) > 0 && c.dst != nil {
			c.dst.markContentLost()
		}
	}
}

// contentDefiningDst returns the destination of c if c defines content of it (see commandLost).
func contentDefiningDst(c command) *Image {
	switch c := c.(type) {
	case *drawTrianglesCommand:
		if c.invalidateOnLoss {
			return c.dst
		}
	case *writePixelsCommand:
		if len(c.args) > 0 {
			return c.dst
		}
	}
	return nil
}

// uncommittedResource is graphicsdriver.UncommittedImage for any driver resource, such as a
// shader, whose creation a transactional driver commits with its batch.
type uncommittedResource interface {
	CreateFailed() bool
}

// batchRollbackReporter is implemented by a driver error telling whether the driver discarded
// every command it had been given since its last successful submission.
type batchRollbackReporter interface {
	BatchRolledBack() bool
}

// settleRollback settles executed, commands a failed batch gave to the driver, for a transactional
// driver: one whose images report graphicsdriver.UncommittedImage, and which rolls back the whole
// batch it fails to submit, with everything the batch created, wrote and drew.
//
// A creation the driver reports rolled back fails its proxy. When the batch was rolled back, which
// endFailed or a cmdErr reporting it (see batchRollbackReporter) or a creation found rolled back
// tells, every live destination of a content-defining command in executed is invalidated too, as
// its content is no longer what was written there. As a command's error does not tell which of
// executed were submitted before, all of them are taken to be lost: an image may be invalidated
// whose content survived, but none is left looking valid without its content. A Go driver, whose
// images are not uncommitted, rolls nothing back, and nothing is settled for it.
func (q *commandQueue) settleRollback(executed []command, endFailed bool, cmdErr error) bool {
	if cmdErr != nil && errors.Is(cmdErr, ErrInvalidProxyState) {
		// The command was skipped before it reached the driver.
		return false
	}
	rolledBack := endFailed
	if cmdErr != nil {
		var r batchRollbackReporter
		if errors.As(cmdErr, &r) && r.BatchRolledBack() {
			rolledBack = true
		}
	}
	for _, c := range executed {
		switch c := c.(type) {
		case *newImageCommand:
			if c.result == nil || c.result.state != proxyLive || c.result.image == nil {
				continue
			}
			// Images committed by an earlier submission report CreateFailed() == false and stay live.
			if u, ok := c.result.image.(graphicsdriver.UncommittedImage); ok && u.CreateFailed() {
				c.result.markFailed()
				rolledBack = true
			}
		case *newShaderCommand:
			if c.result == nil || c.result.state != proxyLive || c.result.shader == nil {
				continue
			}
			// A driver shader may report its rolled-back creation the same way as an image.
			if u, ok := c.result.shader.(uncommittedResource); ok && u.CreateFailed() {
				c.result.markFailed()
				rolledBack = true
			}
		}
	}
	if !rolledBack {
		return false
	}
	for _, c := range executed {
		dst := contentDefiningDst(c)
		if dst == nil || dst.state != proxyLive {
			continue
		}
		if _, ok := dst.image.(graphicsdriver.UncommittedImage); ok {
			dst.markContentLost()
		}
	}
	return true
}

func (q *commandQueue) prependPreservedUniforms(uniforms []uint32, dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, is3D bool, mask shaderir.InternalUniformMask) []uint32 {
	origUniforms := uniforms
	uniforms = q.uint32sBuffer.alloc(len(origUniforms) + graphics.PreservedUniformDwordCount)
	q.updateUniformBufferBytes()
	copy(uniforms[graphics.PreservedUniformDwordCount:], origUniforms)
	return prependPreservedUniformsMasked(uniforms, dst, srcs, dstRegion, srcRegions, is3D, mask)
}

func prependPreservedUniforms(uniforms []uint32, dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, is3D bool) []uint32 {
	return prependPreservedUniformsMasked(uniforms, dst, srcs, dstRegion, srcRegions, is3D, shaderir.InternalUniformAll)
}

func prependPreservedUniformsMasked(uniforms []uint32, dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, is3D bool, mask shaderir.InternalUniformMask) []uint32 {
	// The layout is documented at graphics.PreservedUniformDwordCount.
	// uint32sBuffer.alloc does not zero-initialize reused memory, so clear the preserved prefix first.
	preserved := uniforms[:graphics.PreservedUniformDwordCount]
	clear(preserved)

	var dw, dh int
	if mask&shaderir.InternalUniformDstTextureSize != 0 || (!is3D && mask&shaderir.InternalUniformProjection != 0) {
		dw, dh = dst.InternalSize()
	}

	if mask&shaderir.InternalUniformDstTextureSize != 0 {
		preserved[graphics.DstTextureSizeUniformDwordIndex] = math.Float32bits(float32(dw))
		preserved[graphics.DstTextureSizeUniformDwordIndex+1] = math.Float32bits(float32(dh))
	}

	if mask&shaderir.InternalUniformDstOrigin != 0 {
		preserved[graphics.DstRegionOriginUniformDwordIndex] = math.Float32bits(float32(dstRegion.Min.X))
		preserved[graphics.DstRegionOriginUniformDwordIndex+1] = math.Float32bits(float32(dstRegion.Min.Y))
	}

	if mask&shaderir.InternalUniformDstSize != 0 {
		preserved[graphics.DstRegionSizeUniformDwordIndex] = math.Float32bits(float32(dstRegion.Dx()))
		preserved[graphics.DstRegionSizeUniformDwordIndex+1] = math.Float32bits(float32(dstRegion.Dy()))
	}

	if mask&shaderir.InternalUniformSrcTextureSizes != 0 {
		for i, src := range srcs {
			if src != nil {
				w, h := src.InternalSize()
				idx := graphics.SourceTextureSizeUniformDwordIndex + 4*i
				preserved[idx] = math.Float32bits(float32(w))
				preserved[idx+1] = math.Float32bits(float32(h))
			}
		}
	}

	if mask&shaderir.InternalUniformSrcOrigins != 0 {
		for i, r := range srcRegions {
			idx := graphics.SourceImageRegionOriginUniformDwordIndex + 4*i
			preserved[idx] = math.Float32bits(float32(r.Min.X))
			preserved[idx+1] = math.Float32bits(float32(r.Min.Y))
		}
	}

	if mask&shaderir.InternalUniformSrcSizes != 0 {
		for i, r := range srcRegions {
			idx := graphics.SourceImageRegionSizeUniformDwordIndex + 4*i
			preserved[idx] = math.Float32bits(float32(r.Dx()))
			preserved[idx+1] = math.Float32bits(float32(r.Dy()))
		}
	}

	// The projection matrix maps texture pixels to clip space, column-major: the top row to Y = -1.
	// drawTrianglesCommand.Exec flips it for a driver whose render target for dst has its rows go
	// down (see graphicsdriver.Graphics.FlipsY). Draws to one destination get the same matrix,
	// which merging them needs.
	// For 3D shaders, Exec fills p[0], p[5], p[10] with clip-space Y/Z adjustments; write a
	// distinct canonical sentinel here so 2D and 3D draws never compare equal for uniform versioning.
	if mask&shaderir.InternalUniformProjection != 0 {
		p := preserved[graphics.ProjectionMatrixUniformDwordIndex : graphics.ProjectionMatrixUniformDwordIndex+16]
		if is3D {
			p[0] = math.Float32bits(1)
			p[5] = math.Float32bits(1)
			p[10] = math.Float32bits(0)
		} else {
			p[0] = math.Float32bits(2 / float32(dw))
			p[5] = math.Float32bits(2 / float32(dh))
			p[10] = math.Float32bits(1)
			p[12] = math.Float32bits(-1)
			p[13] = math.Float32bits(-1)
			p[15] = math.Float32bits(1)
		}
	}

	return uniforms
}

// Confirm the concrete value of graphics.PreservedUniformDwordCount.
var _ [0]struct{} = [graphics.PreservedUniformDwordCount - 72]struct{}{}

type commandQueuePool struct {
	cache []*commandQueue
	m     sync.Mutex
}

func (c *commandQueuePool) get() *commandQueue {
	c.m.Lock()
	defer c.m.Unlock()

	if len(c.cache) == 0 {
		return &commandQueue{}
	}

	q := c.cache[len(c.cache)-1]
	c.cache[len(c.cache)-1] = nil
	c.cache = c.cache[:len(c.cache)-1]
	return q
}

func (c *commandQueuePool) put(queue *commandQueue) {
	c.m.Lock()
	defer c.m.Unlock()

	c.cache = append(c.cache, queue)
}

type commandQueueManager struct {
	pool    commandQueuePool
	current *commandQueue

	// peakM guards verticesUse, indicesUse, quadsUse and fallback peak trackers, which track the
	// recent peak across all queues so new or shrunk queues seed their capacity in one allocation.
	peakM              sync.Mutex
	verticesUse        recent.Peak
	indicesUse         recent.Peak
	quadsUse           recent.Peak
	fbVerticesUse      recent.Peak
	fbIndicesUse       recent.Peak
	fbStaticIndicesUse recent.Peak

	// generation counts the flushes, so that an image can tell whether a command it enqueued is
	// still in the current queue.
	generation uint64

	// bufferedImages are the images that buffered writes since the last flush that enqueued them
	// (see enqueueBufferedWrites and detach).
	bufferedImages []*Image

	// pendingUploadBytes is the size of the pixels written and not given to a flush yet: those
	// buffered in images and those of the write-pixels commands of the current queue.
	pendingUploadBytes int

	// asyncErr holds the error reported by an asynchronous flush until the next flush drains it.
	asyncErr atomic.Pointer[asyncError]

	// terminalErr permanently latches the first terminal error (device lost or render thread
	// stopped). Once set, subsequent flushes never invoke the driver again.
	terminalErr atomic.Pointer[error]

	// pendingDisposals holds unexecuted dispose* commands carried forward from failed batches so
	// live driver resources do not leak on recoverable errors. Owned by the render thread.
	pendingDisposals     []command
	pendingDisposalCount atomic.Int32

	// lastPoolSweep is the recent.Now tick when idle pooled queues were last trimmed.
	lastPoolSweep atomic.Int64
}

var theCommandQueueManager commandQueueManager

func (c *commandQueueManager) getQueue() *commandQueue {
	q := c.pool.get()
	q.mgr = c
	return q
}

func (c *commandQueueManager) observeBuffers(vertices, indices, quads int) {
	c.peakM.Lock()
	c.verticesUse.ObserveNowWindow(vertices, BufferPeakWindow)
	c.indicesUse.ObserveNowWindow(indices, BufferPeakWindow)
	c.quadsUse.ObserveNowWindow(quads, BufferPeakWindow)
	c.peakM.Unlock()
}

func (c *commandQueueManager) observeFallbackBuffers(fbVertices, fbIndices, fbStaticIndices int) {
	c.peakM.Lock()
	c.fbVerticesUse.ObserveNowWindow(fbVertices, BufferPeakWindow)
	c.fbIndicesUse.ObserveNowWindow(fbIndices, BufferPeakWindow)
	c.fbStaticIndicesUse.ObserveNowWindow(fbStaticIndices, BufferPeakWindow)
	c.peakM.Unlock()
}

func (c *commandQueueManager) bufferLimits() (vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak int) {
	c.peakM.Lock()
	now := recent.Now()
	c.verticesUse.AdvanceToWindow(now, BufferPeakWindow)
	c.indicesUse.AdvanceToWindow(now, BufferPeakWindow)
	c.quadsUse.AdvanceToWindow(now, BufferPeakWindow)
	c.fbVerticesUse.AdvanceToWindow(now, BufferPeakWindow)
	c.fbIndicesUse.AdvanceToWindow(now, BufferPeakWindow)
	c.fbStaticIndicesUse.AdvanceToWindow(now, BufferPeakWindow)
	vLimit = max(c.verticesUse.Max(), minRetainedElements)
	iLimit = max(c.indicesUse.Max(), minRetainedElements)
	qLimit = max(c.quadsUse.Max(), minRetainedElements)
	fbvPeak = c.fbVerticesUse.Max()
	fbiPeak = c.fbIndicesUse.Max()
	fbsPeak = c.fbStaticIndicesUse.Max()
	c.peakM.Unlock()
	return vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak
}

func (c *commandQueueManager) vertexSeed() int {
	c.peakM.Lock()
	c.verticesUse.AdvanceToWindow(recent.Now(), BufferPeakWindow)
	peak := c.verticesUse.Max()
	c.peakM.Unlock()
	if peak == 0 {
		return 0
	}
	return retainedFor(peak)
}

func (c *commandQueueManager) indexSeed() int {
	c.peakM.Lock()
	c.indicesUse.AdvanceToWindow(recent.Now(), BufferPeakWindow)
	peak := c.indicesUse.Max()
	c.peakM.Unlock()
	if peak == 0 {
		return 0
	}
	return retainedFor(peak)
}

func (c *commandQueueManager) quadSeed() int {
	c.peakM.Lock()
	c.quadsUse.AdvanceToWindow(recent.Now(), BufferPeakWindow)
	peak := c.quadsUse.Max()
	c.peakM.Unlock()
	if peak == 0 {
		return 0
	}
	return retainedFor(peak)
}

func (c *commandQueueManager) fbVertexSeed() int {
	c.peakM.Lock()
	c.fbVerticesUse.AdvanceToWindow(recent.Now(), BufferPeakWindow)
	peak := c.fbVerticesUse.Max()
	c.peakM.Unlock()
	if peak == 0 {
		return 0
	}
	return retainedFor(peak)
}

func (c *commandQueueManager) fbIndexSeed() int {
	c.peakM.Lock()
	c.fbIndicesUse.AdvanceToWindow(recent.Now(), BufferPeakWindow)
	peak := c.fbIndicesUse.Max()
	c.peakM.Unlock()
	if peak == 0 {
		return 0
	}
	return retainedFor(peak)
}

func (c *commandQueueManager) fbStaticIndexSeed() int {
	c.peakM.Lock()
	c.fbStaticIndicesUse.AdvanceToWindow(recent.Now(), BufferPeakWindow)
	peak := c.fbStaticIndicesUse.Max()
	c.peakM.Unlock()
	if peak == 0 {
		return 0
	}
	return retainedFor(peak)
}

func (q *commandQueue) trimBuffers(vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak int, releaseFallback bool) {
	q.vertices = shrinkToLimit(q.vertices, vLimit)
	q.indices = shrinkToLimit(q.indices, iLimit)
	q.quads = shrinkToLimit(q.quads, qLimit)
	if releaseFallback {
		q.fbVertices = nil
		q.fbIndices = nil
		q.fbStaticIndices = nil
		q.fbDstRegions = nil
	} else {
		q.fbVertices = shrinkFallbackToLimit(q.fbVertices, fbvPeak)
		q.fbIndices = shrinkFallbackToLimit(q.fbIndices, fbiPeak)
		q.fbStaticIndices = shrinkStaticIndicesToLimit(q.fbStaticIndices, fbsPeak)
		q.fbDstRegions = keepSmall(q.fbDstRegions, pooledDstRegions)
	}
	q.updateBufferBytes()
	q.uint32sBuffer.reset()
	q.updateUniformBufferBytes()
	q.drawTrianglesCommandPool.trim()
	q.drawQuadsCommandPool.trim()
	q.writePixelsCommandPool.trim()
	if len(q.commands) == 0 && cap(q.commands) > 0 {
		q.commands = nil
	}
	if len(q.tmpPixelsArgs) == 0 && cap(q.tmpPixelsArgs) > 0 {
		q.tmpPixelsArgs = nil
	}
	if len(q.uploadedBytes) == 0 && cap(q.uploadedBytes) > 0 {
		q.uploadedBytes = nil
	}
}

// Trim shrinks idle command-queue vertex, index, uniform, command-slice, and command-pool buffers,
// and invokes graphicsDriver.Trim on the render thread when graphicsDriver is non-nil.
// Must be called while command-queue enqueueing and flushing are serialized (e.g. under atlas backendsM).
func Trim(graphicsDriver graphicsdriver.Graphics) error {
	var driverErr error
	if graphicsDriver != nil {
		if termErr := theCommandQueueManager.loadTerminalErr(); termErr != nil {
			driverErr = termErr
		} else if threadErr := runOnRenderThread(func() {
			driverErr = graphicsDriver.Trim()
		}, true); threadErr != nil {
			theCommandQueueManager.latchTerminalErr(threadErr)
			driverErr = threadErr
		} else if isTerminalError(driverErr) {
			theCommandQueueManager.latchTerminalErr(driverErr)
		}
	}
	theCommandQueueManager.trim()
	return driverErr
}

// FinalizeIdleUniforms records and clears pending uniform-buffer usage on every idle queue at the
// current frame clock, without issuing a driver EndFrame. Must be called under atlas backendsM
// after Sync (when no queue is in flight) and before Trim advances the idle clock.
func FinalizeIdleUniforms() {
	theCommandQueueManager.finalizeIdleUniforms()
}

// UniformBufferBytes returns the total capacity in bytes of uniform staging buffers across all
// command queues managed by the global command queue manager.
func UniformBufferBytes() int64 {
	return uniformBufferBytes.Load()
}

// QueuePoolStats returns the total q.commands capacity and pooled draw-triangles / write-pixels
// command counts across the global command queue manager's current and pooled queues.
func QueuePoolStats() (commandsCap, drawPoolLen, writePoolLen int) {
	if q := theCommandQueueManager.current; q != nil {
		commandsCap += cap(q.commands)
		drawPoolLen += len(q.drawTrianglesCommandPool.pool) + len(q.drawQuadsCommandPool.pool)
		writePoolLen += len(q.writePixelsCommandPool.pool)
	}
	theCommandQueueManager.pool.m.Lock()
	for _, q := range theCommandQueueManager.pool.cache {
		commandsCap += cap(q.commands)
		drawPoolLen += len(q.drawTrianglesCommandPool.pool) + len(q.drawQuadsCommandPool.pool)
		writePoolLen += len(q.writePixelsCommandPool.pool)
	}
	theCommandQueueManager.pool.m.Unlock()
	return commandsCap, drawPoolLen, writePoolLen
}

// DrainAsyncErr returns and clears any error reported by an asynchronous flush.
func DrainAsyncErr() error {
	return theCommandQueueManager.drainAsyncErr()
}

func (c *commandQueueManager) finalizeIdleUniforms() {
	if c.current != nil && len(c.current.commands) == 0 {
		c.current.uint32sBuffer.reset()
		c.current.updateUniformBufferBytes()
	}
	c.pool.m.Lock()
	for _, q := range c.pool.cache {
		q.uint32sBuffer.reset()
		q.updateUniformBufferBytes()
	}
	c.pool.m.Unlock()
}

func (c *commandQueueManager) trim() {
	vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak := c.bufferLimits()
	if c.current != nil && len(c.current.commands) == 0 {
		c.current.trimBuffers(vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak, true)
	}
	c.pool.m.Lock()
	for _, q := range c.pool.cache {
		q.trimBuffers(vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak, true)
	}
	c.pool.m.Unlock()
	c.lastPoolSweep.Store(recent.Now())
}

// sweepPoolIfNeeded periodically trims idle queues parked in the LIFO pool so an oversized
// queue at the bottom of the pool does not retain memory indefinitely during small frames.
func (c *commandQueueManager) sweepPoolIfNeeded() {
	now := recent.Now()
	last := c.lastPoolSweep.Load()
	if now-last < recent.Window {
		return
	}
	if !c.lastPoolSweep.CompareAndSwap(last, now) {
		return
	}
	vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak := c.bufferLimits()
	c.pool.m.Lock()
	for _, q := range c.pool.cache {
		q.trimBuffers(vLimit, iLimit, qLimit, fbvPeak, fbiPeak, fbsPeak, false)
	}
	c.pool.m.Unlock()
}

// asyncError is the error of asynchronous flushes not drained yet.
type asyncError struct {
	err error

	// batchFailed reports whether a batch failed as a whole (its Begin or End failed, or a terminal
	// error stopped it), rather than only some of its commands, which the rest of the batch ran
	// without (see commandQueue.flushWithBorrowed).
	batchFailed bool
}

func (c *commandQueueManager) storeAsyncErr(err error, batchFailed bool) {
	if err == nil {
		return
	}
	for {
		old := c.asyncErr.Load()
		next := &asyncError{err: err, batchFailed: batchFailed}
		if old != nil {
			next.err = errors.Join(old.err, err)
			next.batchFailed = old.batchFailed || batchFailed
		}
		if c.asyncErr.CompareAndSwap(old, next) {
			return
		}
	}
}

func (c *commandQueueManager) hasAsyncErr() bool {
	return c.asyncErr.Load() != nil
}

func (c *commandQueueManager) loadTerminalErr() error {
	if ep := c.terminalErr.Load(); ep != nil {
		return *ep
	}
	return nil
}

func (c *commandQueueManager) latchTerminalErr(err error) {
	if err == nil || !isTerminalError(err) {
		return
	}
	e := err
	c.terminalErr.CompareAndSwap(nil, &e)
}

func (c *commandQueueManager) hasPendingDisposals() bool {
	return c.pendingDisposalCount.Load() > 0
}

func (c *commandQueueManager) takePendingDisposals() []command {
	if len(c.pendingDisposals) == 0 {
		return nil
	}
	disposals := c.pendingDisposals
	c.pendingDisposals = nil
	c.pendingDisposalCount.Store(0)
	return disposals
}

func (c *commandQueueManager) appendPendingDisposals(cmds ...command) {
	if len(cmds) == 0 {
		return
	}
	c.pendingDisposals = append(c.pendingDisposals, cmds...)
	c.pendingDisposalCount.Store(int32(len(c.pendingDisposals)))
}

func (c *commandQueueManager) drainAsyncErr() error {
	err, _ := c.drainAsyncErrState()
	return err
}

// drainAsyncErrState is drainAsyncErr that also reports whether a batch failed as a whole.
func (c *commandQueueManager) drainAsyncErrState() (err error, batchFailed bool) {
	if ep := c.asyncErr.Swap(nil); ep != nil {
		return ep.err, ep.batchFailed
	}
	return nil, false
}

// newWritePixelsCommand returns a write-pixels command from the current queue's pool. The queue
// puts it back once it has run.
func (c *commandQueueManager) newWritePixelsCommand() *writePixelsCommand {
	if c.current == nil {
		c.current = c.getQueue()
	}
	return c.current.writePixelsCommandPool.get()
}

func (c *commandQueueManager) enqueueCommand(command command) {
	if c.current == nil {
		c.current = c.getQueue()
	}
	c.current.Enqueue(command)
}

// put can be called from any goroutines.
func (c *commandQueueManager) putCommandQueue(commandQueue *commandQueue) {
	c.pool.put(commandQueue)
	c.sweepPoolIfNeeded()
}

func (c *commandQueueManager) enqueueDrawTrianglesCommand(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32, invalidateOnLoss bool) {
	if c.current == nil {
		c.current = c.getQueue()
	}
	c.current.enqueueDrawTriangles(dst, srcs, vertices, indices, blend, renderState, dstRegion, srcRegions, shader, uniforms, invalidateOnLoss)
}

func (c *commandQueueManager) enqueueDrawQuadsCommand(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle, shader *Shader, uniforms []uint32) {
	if c.current == nil {
		c.current = c.getQueue()
	}
	c.current.EnqueueDrawQuadsCommand(dst, srcs, quads, blend, dstRegion, srcRegions, shader, uniforms)
}

// maxPendingUploadBytes is how many bytes of written pixels the queue holds before a write flushes
// it (see Image.WritePixels). It is the most the pool of upload bytes keeps (graphics.ManagedBytes),
// so that the arrays of a flush can all go back to the pool. A flush ends the driver's command
// buffer, which costs far less than copying this many bytes twice, to the queue and to the GPU, and
// glyph and icon uploads, a few kilobytes a frame, never reach it.
const maxPendingUploadBytes = 8 << 20

// enqueueBufferedWrites enqueues the writes buffered in images, so that none outlives the flush
// ahead: an image written but not drawn yet would otherwise hold a copy of its pixels on top of its
// texture until it is drawn. The writes go after the commands queued so far, as none of those
// touched their images since they were written. The writes of an image that failed to be made are
// dropped rather than failing the flush: the image can never be drawn or read, and they could only
// be seen by drawing or reading it, which reports the failure.
func (c *commandQueueManager) enqueueBufferedWrites() {
	for k, img := range c.bufferedImages {
		if img.IsInvalidated() {
			img.discardBufferedWritePixels()
		} else {
			img.flushBufferedWritePixels()
		}
		img.listedForFlush = false
		c.bufferedImages[k] = nil
	}
	c.bufferedImages = keepSmall(c.bufferedImages, maxKeptWrites)
}

// keepBufferedWrites leaves the buffered writes in their images, forgetting the images that have
// none left: those drawn, disposed of or failed since they were written. It reports whether any
// write is left.
func (c *commandQueueManager) keepBufferedWrites() bool {
	kept := c.bufferedImages[:0]
	for _, img := range c.bufferedImages {
		if img.IsInvalidated() {
			img.discardBufferedWritePixels()
		}
		if len(img.bufferedWritePixelsArgs) == 0 {
			img.listedForFlush = false
			continue
		}
		kept = append(kept, img)
	}
	clear(c.bufferedImages[len(kept):])
	c.bufferedImages = kept
	return len(kept) > 0
}

// flushUploads flushes the queue as an intermediate flush, so that the pixels written are uploaded
// and given back now. Its caller has no error to return: the flush's error is kept, as an
// asynchronous flush's is, for the next flush to return. While an error is pending or the driver is
// lost, it leaves the pixels to the next flush, which reports the error.
func (c *commandQueueManager) flushUploads(graphicsDriver graphicsdriver.Graphics) {
	if c.hasAsyncErr() || c.loadTerminalErr() != nil {
		return
	}
	prev := c.detach(false)
	if prev == nil {
		return
	}
	_ = prev.flushQueued(graphicsDriver, graphicsdriver.FlushModeIntermediate, false, nil, true)
}

// submitsWork reports whether the current queue holds a command that gives the GPU work: a draw, a
// depth clear, a write of pixels, or a callback, which may do any of them. Making and disposing of
// images and shaders gives it none.
func (c *commandQueueManager) submitsWork() bool {
	if c.current == nil {
		return false
	}
	for _, cmd := range c.current.commands {
		switch cmd.(type) {
		case *drawTrianglesCommand, *drawQuadsCommand, *clearDepthCommand, *writePixelsCommand, *callbackCommand:
			return true
		}
	}
	return false
}

// detach enqueues the buffered writes, then unconditionally switches c.current to a fresh queue and
// advances c.generation so no queued commands can ever remain stranded in c.current across a flush
// or error path.
//
// With endOfFrame, a queue that gives the GPU no work leaves the writes buffered in their images,
// for the flush of a later frame that draws, the draw or read of their image, or
// maxPendingUploadBytes of them, whichever comes first. Uploading them now would be the frame's
// only submission, and on Apple silicon any submission makes the OS's GPU driver hold some 270 MB
// for the two seconds that follow: a window that draws nothing but keeps receiving pixels, say
// images decoded ahead of their use, would hold them for good.
func (c *commandQueueManager) detach(endOfFrame bool) *commandQueue {
	if endOfFrame && !c.submitsWork() && c.keepBufferedWrites() {
		deferredUploadFlushes.Add(1)
	} else {
		c.enqueueBufferedWrites()
		c.pendingUploadBytes = 0
	}
	prev := c.current
	if prev != nil {
		c.observeBuffers(len(prev.vertices), len(prev.indices), len(prev.quads))
	}
	c.current = c.getQueue()
	c.generation++
	return prev
}

func (c *commandQueueManager) flush(graphicsDriver graphicsdriver.Graphics, mode graphicsdriver.FlushMode) error {
	// An intermediate flush is asked for by something that wants the queue run now: a trim, a
	// drain. The end of a frame may leave uploads for a frame that draws.
	prev := c.detach(mode != graphicsdriver.FlushModeIntermediate)
	if prev == nil {
		prev = c.getQueue()
	}
	return prev.Flush(graphicsDriver, mode)
}

func (c *commandQueueManager) flushWithBorrowed(graphicsDriver graphicsdriver.Graphics, borrowed func(graphicsdriver.Graphics) error) error {
	prev := c.detach(false)
	if prev == nil {
		prev = c.getQueue()
	}
	return prev.flushQueued(graphicsDriver, graphicsdriver.FlushModeIntermediate, true, borrowed, false)
}

// uint32sBuffer is a reusable buffer to allocate []uint32.
type uint32sBuffer struct {
	buf []uint32

	// used is how many uint32s were allocated since the last reset, over all the arrays buf used.
	used int
	// use tracks used over recent frames.
	use recent.Peak
}

func (b *uint32sBuffer) alloc(n int) []uint32 {
	buf := b.buf
	if len(buf)+n > cap(buf) {
		buf = make([]uint32, 0, max(recent.NextPowerOf2(len(buf)+n), 16))
	}
	s := buf[len(buf) : len(buf)+n]
	b.buf = buf[:len(buf)+n]
	b.used += n
	return s
}

// free gives back s, the slice the last alloc returned, which must no longer be used. A slice
// that is not the last one allocated is left alone.
func (b *uint32sBuffer) free(s []uint32) {
	n := len(s)
	if n == 0 || n > len(b.buf) || &s[0] != &b.buf[len(b.buf)-n] {
		return
	}
	b.buf = b.buf[:len(b.buf)-n]
	b.used -= n
}

// rewind reuses the backing buffer after an intermediate flush without ending the frame's peak observation.
func (b *uint32sBuffer) rewind() {
	b.buf = b.buf[:0]
}

// reset frees all the allocated slices; it must be called only when none of them is used any more.
func (b *uint32sBuffer) reset() {
	b.use.ObserveNow(b.used)
	b.used = 0
	limit := max(b.use.Max(), minRetainedElements)
	if cap(b.buf) > recent.ShrinkFactor*limit {
		// Slices still held elsewhere keep the old array alive by themselves.
		b.buf = make([]uint32, 0, retainedFor(limit))
		return
	}
	b.buf = b.buf[:0]
}

// minRetainedElements is the room a reused slice may always keep. A slice larger than
// recent.ShrinkFactor times its recent peak gives its room back, down to a quarter more than the
// peak (see retainedFor).
const minRetainedElements = 4096

// BufferPeakWindow is how many ticks the command queue keeps its vertex and index buffer peaks,
// so a brief idle pause does not drop and regrow tens of megabytes of staging buffers.
const BufferPeakWindow = 10 * recent.Window

// shrinkToLimit returns s emptied, reallocating smaller if cap(s) exceeds ShrinkFactor*limit.
func shrinkToLimit[T any](s []T, limit int) []T {
	if cap(s) > recent.ShrinkFactor*limit {
		return make([]T, 0, retainedFor(limit))
	}
	return s[:0]
}

// shrinkFallbackToLimit shrinks an optional fallback scratch slice according to its recent peak,
// keeping nil slices unallocated and releasing the slice once its recent peak decays to zero.
func shrinkFallbackToLimit[T any](s []T, peak int) []T {
	if cap(s) == 0 {
		return s
	}
	if peak == 0 {
		return nil
	}
	return shrinkToLimit(s, max(peak, minRetainedElements))
}

// shrinkStaticIndicesToLimit shrinks a monotonically-populated static quad index slice without
// discarding its populated length when capacity is still within recent.ShrinkFactor of the peak.
func shrinkStaticIndicesToLimit(s []uint32, peak int) []uint32 {
	if cap(s) == 0 {
		return s
	}
	if peak == 0 {
		return nil
	}
	limit := max(peak, minRetainedElements)
	if cap(s) <= recent.ShrinkFactor*limit {
		return s
	}
	newCap := retainedFor(limit)
	keep := (min(len(s), newCap) / 6) * 6
	dst := make([]uint32, keep, newCap)
	copy(dst, s[:keep])
	return dst
}

// shrinkToRecentUseWindow records the use of s in use with the given window, and returns s emptied.
// If s has far more room than recent uses needed, the returned slice is a smaller one.
func shrinkToRecentUseWindow[T any](s []T, use *recent.Peak, window int64) []T {
	use.ObserveNowWindow(len(s), window)
	limit := max(use.Max(), minRetainedElements)
	return shrinkToLimit(s, limit)
}

// retainedFor is the room a reused slice keeps once shrunk, for a recent peak of limit.
func retainedFor(limit int) int { return limit + limit/4 }

// The queue's counts, for DebugInfo: they only grow, except for bufferBytes and
// uniformBufferBytes, which track the capacity of staging buffers kept between flushes.
var flushes, commandsRun, verticesSent, bufferBytes, uniformBufferBytes atomic.Int64

// deferredUploadFlushes counts the frames that ended with pixels written and nothing drawn (see
// commandQueueManager.detach).
var deferredUploadFlushes atomic.Int64

// completedFrames counts final (non-intermediate) flushes whose driver End returned without error
// on the render thread.
var completedFrames atomic.Uint64

// CompletedFrames returns the number of final (non-intermediate) flushes whose driver End has
// completed without error on the render thread.
func CompletedFrames() uint64 {
	return completedFrames.Load()
}

// DeferredUploadFlushes reports how many frames ended with pixels written and nothing drawn, and so
// left their uploads for a later frame instead of submitting them alone.
func DeferredUploadFlushes() int64 {
	return deferredUploadFlushes.Load()
}

// Counts reports how many flushes and commands have run and vertices been
// sent since the program started, and the bytes the queue keeps for
// vertices and indices.
func Counts() (flushCount, commands, vertices, buffers int64) {
	return flushes.Load(), commandsRun.Load(), verticesSent.Load(), bufferBytes.Load()
}
