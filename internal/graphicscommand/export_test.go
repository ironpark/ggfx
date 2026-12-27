// Copyright 2024 The Ebitengine Authors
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
	"image"

	"github.com/ironpark/ggfx/internal/debug"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

type WritePixelsCommandArgs = writePixelsCommandArgs

func (i *Image) BufferedWritePixelsArgsForTesting() []WritePixelsCommandArgs {
	return i.bufferedWritePixelsArgs
}

func PrependPreservedUniforms(uniforms []uint32, dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, dstRegion image.Rectangle, srcRegions [graphics.ShaderSrcImageCount]image.Rectangle) []uint32 {
	return prependPreservedUniforms(uniforms, dst, srcs, dstRegion, srcRegions, false)
}

type CommandQueueForTesting = commandQueue

func (q *commandQueue) FlushForTesting(driver graphicsdriver.Graphics, mode graphicsdriver.FlushMode) error {
	return q.flush(driver, mode, debug.SwitchFrameLogger())
}

// AddUploadedBytesForTesting adds bytes as a write-pixels command uploads them, to be given back
// at the end of the frame.
func (q *commandQueue) AddUploadedBytesForTesting(bs []byte) {
	q.uploadedBytes = append(q.uploadedBytes, bs)
}

func (q *commandQueue) AllocUniformsForTesting(n int) {
	q.uint32sBuffer.alloc(n)
	q.updateUniformBufferBytes()
}

func (q *commandQueue) PendingResourcesForTesting() (uniforms, uploadedBytes int) {
	return q.uint32sBuffer.used, len(q.uploadedBytes)
}

// PoolForTesting puts a command that drew an image over regions clip
// regions in a pool, and reports what the command the pool hands back
// still holds: an image, and room for how many regions.
func PoolForTesting(regions int) (image bool, room int) {
	var p drawTrianglesCommandPool
	p.put(&drawTrianglesCommand{dst: &Image{}, dstRegions: make([]graphicsdriver.DstRegion, regions)})
	c := p.get()
	return c.dst != nil, cap(c.dstRegions)
}

// MinRetainedElements is the room a reused slice of the queue may always keep.
const MinRetainedElements = minRetainedElements

// NewCommandQueueManagerForTesting returns a fresh commandQueueManager for testing buffer seeding
// and growth across multiple queues.
func NewCommandQueueManagerForTesting() *commandQueueManager {
	return &commandQueueManager{}
}

func (c *commandQueueManager) EnqueueDrawTrianglesForTesting(dst *Image, vertices []float32, indices []uint32, blend graphicsdriver.Blend, dstRegion image.Rectangle, shader *Shader) {
	c.enqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, vertices, indices, blend, graphicsdriver.RenderState{}, dstRegion, [graphics.ShaderSrcImageCount]image.Rectangle{}, shader, nil, false)
}

func (c *commandQueueManager) EnqueueDrawQuadsForTesting(dst *Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, shader *Shader) {
	c.enqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, quads, blend, dstRegion, [graphics.ShaderSrcImageCount]image.Rectangle{}, shader, nil)
}

func (c *commandQueueManager) TrimForTesting() {
	c.trim()
}

func (c *commandQueueManager) FlushSyncForTesting(driver graphicsdriver.Graphics, mode graphicsdriver.FlushMode) error {
	prev := c.current
	if prev != nil {
		c.observeBuffers(len(prev.vertices), len(prev.indices), len(prev.quads))
	}
	c.current = c.getQueue()
	c.generation++
	if prev == nil {
		return nil
	}
	err := prev.flush(driver, mode, debug.SwitchFrameLogger())
	c.putCommandQueue(prev)
	return err
}

// SwitchQueueForTesting mimics an in-flight async flush by recording the current queue's peak,
// allocating a fresh queue from the manager, and returning the old queue to be finished later.
func (c *commandQueueManager) SwitchQueueForTesting() *commandQueue {
	prev := c.current
	if prev != nil {
		c.observeBuffers(len(prev.vertices), len(prev.indices), len(prev.quads))
	}
	c.current = c.getQueue()
	c.generation++
	return prev
}

func (c *commandQueueManager) FinishQueueForTesting(q *commandQueue, driver graphicsdriver.Graphics, mode graphicsdriver.FlushMode) error {
	if q == nil {
		return nil
	}
	err := q.flush(driver, mode, debug.SwitchFrameLogger())
	c.putCommandQueue(q)
	return err
}

func (c *commandQueueManager) CurrentCapsForTesting() (vertices, indices int) {
	if c.current == nil {
		return 0, 0
	}
	return cap(c.current.vertices), cap(c.current.indices)
}

func (c *commandQueueManager) PooledCapsForTesting() [][3]int {
	c.pool.m.Lock()
	defer c.pool.m.Unlock()
	out := make([][3]int, len(c.pool.cache))
	for i, q := range c.pool.cache {
		out[i] = [3]int{cap(q.vertices), cap(q.indices), cap(q.uint32sBuffer.buf)}
	}
	return out
}

// BufferCapsForTesting reports the room the queue keeps for vertices,
// indices and uniforms.
func (q *commandQueue) BufferCapsForTesting() (vertices, indices, uniforms int) {
	return cap(q.vertices), cap(q.indices), cap(q.uint32sBuffer.buf)
}

// FallbackBufferCapsForTesting reports the capacities of the fallback quad buffers and the
// populated length of the static quad index slice.
func (q *commandQueue) FallbackBufferCapsForTesting() (fbV, fbI, fbStaticCap, fbStaticLen int) {
	return cap(q.fbVertices), cap(q.fbIndices), cap(q.fbStaticIndices), len(q.fbStaticIndices)
}

func (c *commandQueueManager) CurrentFallbackCapsForTesting() (fbV, fbI, fbStaticCap, fbStaticLen int) {
	if c.current == nil {
		return 0, 0, 0, 0
	}
	return c.current.FallbackBufferCapsForTesting()
}

type fakeDriverImage struct{ graphicsdriver.Image }

type fakeDriverShader struct{ graphicsdriver.Shader }

// NewFakeImageForTesting returns an image as if a driver had made it, for a
// queue flushed to a fake driver.
func NewFakeImageForTesting(width, height int) *Image {
	return &Image{image: fakeDriverImage{}, state: proxyLive, width: width, height: height}
}

// FakeForTesting returns a copy of s as if a driver had made it, for a
// queue flushed to a fake driver.
func (s *Shader) FakeForTesting() *Shader {
	return &Shader{shader: fakeDriverShader{}, state: proxyLive, ir: s.ir}
}

// QueuedWritePixelsCommandsForTesting reports how many write-pixels commands the current queue
// holds, and how many writes they hold in all.
func QueuedWritePixelsCommandsForTesting() (commands, writes int) {
	q := theCommandQueueManager.current
	if q == nil {
		return 0, 0
	}
	for _, c := range q.commands {
		if c, ok := c.(*writePixelsCommand); ok {
			commands++
			writes += len(c.args)
		}
	}
	return commands, writes
}

// syncCommand does nothing but make the flush of its queue synchronous.
type syncCommand struct{}

func (syncCommand) String() string { return "sync" }

func (syncCommand) Exec(*commandQueue, graphicsdriver.Graphics, int) error { return nil }

func (syncCommand) NeedsSync() bool { return true }

// EnqueueSyncForTesting makes the next flush wait for the render thread, so that a benchmark
// times the driver's work rather than overlapping it with the next frame's.
func EnqueueSyncForTesting() {
	theCommandQueueManager.enqueueCommand(syncCommand{})
}

// QueuePoolStatsForTesting returns the total capacity of q.commands and the total pooled command
// counts across the global commandQueueManager's current and pooled queues.
func QueuePoolStatsForTesting() (commandsCap, drawPoolLen, writePoolLen int) {
	return QueuePoolStats()
}

// NewFakeScreenImageForTesting returns a screen image as if a driver had made it for a surface
// whose FlipsY reports flipsY, for a queue flushed to a fake driver.
func NewFakeScreenImageForTesting(width, height int, flipsY bool) *Image {
	return &Image{image: fakeDriverImage{}, state: proxyLive, width: width, height: height, screen: true, screenFlipsY: flipsY}
}

// MaxPendingUploadBytes is how many bytes of written pixels the queue holds before a write
// flushes it.
const MaxPendingUploadBytes = maxPendingUploadBytes

// PendingUploadBytesForTesting reports the size of the pixels written since the last flush and not
// released yet.
func MaxPendingUploadBytesForTesting() int {
	return maxPendingUploadBytes
}

func PendingUploadBytesForTesting() int {
	return theCommandQueueManager.pendingUploadBytes
}

// GenerationForTesting reports how many times the queue was flushed.
func GenerationForTesting() uint64 {
	return theCommandQueueManager.generation
}
