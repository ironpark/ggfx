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
	"errors"
	"fmt"
	"image"
	"math"
	"strings"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

// ErrInvalidProxyState is returned when a graphics command targets an image or shader whose
// driver resource is not live (uninitialized, creation failed, or already disposed).
var ErrInvalidProxyState = errors.New("graphicscommand: invalid proxy state")

// proxyState tracks the render-thread lifecycle of a graphicscommand Image or Shader proxy.
type proxyState uint8

const (
	proxyUninit proxyState = iota
	proxyLive
	proxyFailed
	proxyDisposed
)

// command represents a drawing command.
//
// A command for drawing that is created when Image functions are called like DrawTriangles,
// or Fill.
// A command is not immediately executed after created. Instead, it is queued after created,
// and executed only when necessary.
type command interface {
	fmt.Stringer

	Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error
	NeedsSync() bool
}

type drawTrianglesCommandPool struct {
	pool []*drawTrianglesCommand
}

func (p *drawTrianglesCommandPool) get() *drawTrianglesCommand {
	if len(p.pool) == 0 {
		return &drawTrianglesCommand{}
	}
	v := p.pool[len(p.pool)-1]
	p.pool[len(p.pool)-1] = nil
	p.pool = p.pool[:len(p.pool)-1]
	return v
}

// pooledDstRegions is the most regions a pooled command keeps room for.
// A merged command can gather thousands of clip regions in one frame; were
// its slice kept, every pooled command would come to hold the largest
// frame's, and the pool would grow for as long as the app ran.
const (
	pooledDstRegions   = 64
	pooledDrawCommands = 8192
)

// put keeps v for reuse, holding nothing of the frame it drew: not its
// images, which could then not be released, nor a large slice of regions.
func (p *drawTrianglesCommandPool) put(v *drawTrianglesCommand) {
	if len(p.pool) >= pooledDrawCommands {
		return
	}
	regions := v.dstRegions[:0]
	if cap(regions) > pooledDstRegions {
		regions = nil
	}
	*v = drawTrianglesCommand{dstRegions: regions}
	p.pool = append(p.pool, v)
}

func (p *drawTrianglesCommandPool) trim() {
	clear(p.pool)
	p.pool = nil
}

// drawTrianglesCommand represents a drawing command to draw an image on another image.
type drawTrianglesCommand struct {
	dst             *Image
	srcs            [graphics.ShaderSrcImageCount]*Image
	numVertexFloats int
	blend           graphicsdriver.Blend
	renderState     graphicsdriver.RenderState
	dstRegions      []graphicsdriver.DstRegion
	shader          *Shader
	uniforms        []uint32
	firstCaller     string

	// sameInternalAsPrev and sameUserAsPrev report whether the uniform blocks equal those of the
	// draw command enqueued before, before either was flipped (see commandQueue.uniformVersions).
	sameInternalAsPrev bool
	sameUserAsPrev     bool

	// invalidateOnLoss reports whether dst's content depends on this draw taking effect, so dst is
	// invalidated when it does not (see Image.DrawTrianglesOrInvalidate). A command merged from
	// several draws has it when any of them had.
	invalidateOnLoss bool
}

func (c *drawTrianglesCommand) String() string {
	var blend string
	switch c.blend {
	case graphicsdriver.BlendSourceOver:
		blend = "(source-over)"
	case graphicsdriver.BlendClear:
		blend = "(clear)"
	case graphicsdriver.BlendCopy:
		blend = "(copy)"
	case graphicsdriver.BlendDestination:
		blend = "(destination)"
	case graphicsdriver.BlendSourceIn:
		blend = "(source-in)"
	case graphicsdriver.BlendDestinationIn:
		blend = "(destination-in)"
	case graphicsdriver.BlendSourceOut:
		blend = "(source-out)"
	case graphicsdriver.BlendDestinationOut:
		blend = "(destination-out)"
	case graphicsdriver.BlendSourceAtop:
		blend = "(source-atop)"
	case graphicsdriver.BlendDestinationAtop:
		blend = "(destination-atop)"
	case graphicsdriver.BlendXor:
		blend = "(xor)"
	case graphicsdriver.BlendLighter:
		blend = "(lighter)"
	default:
		blend = fmt.Sprintf("{src-rgb: %d, src-alpha: %d, dst-rgb: %d, dst-alpha: %d, op-rgb: %d, op-alpha: %d}",
			c.blend.BlendFactorSourceRGB,
			c.blend.BlendFactorSourceAlpha,
			c.blend.BlendFactorDestinationRGB,
			c.blend.BlendFactorDestinationAlpha,
			c.blend.BlendOperationRGB,
			c.blend.BlendOperationAlpha)
	}

	dst := fmt.Sprintf("%d", c.dst.id)
	if c.dst.screen {
		dst += " (screen)"
	} else if c.dst.attribute != "" {
		dst += " (" + c.dst.attribute + ")"
	}

	var srcstrs [graphics.ShaderSrcImageCount]string
	for i, src := range c.srcs {
		if src == nil {
			srcstrs[i] = "(nil)"
			continue
		}
		srcstrs[i] = fmt.Sprintf("%d", src.id)
		if src.screen {
			srcstrs[i] += " (screen)"
		} else if src.attribute != "" {
			srcstrs[i] += " (" + src.attribute + ")"
		}
	}

	shader := fmt.Sprintf("%d", c.shader.id)
	if c.shader.name != "" {
		shader += " (" + c.shader.name + ")"
	}

	str := fmt.Sprintf("draw-triangles: dst: %s <- src: [%s], num of dst regions: %d, num of indices: %d, blend: %s, shader: %s", dst, strings.Join(srcstrs[:], ", "), len(c.dstRegions), c.numIndices(), blend, shader)
	if c.firstCaller != "" {
		str += "\n  first-caller: " + c.firstCaller
	}
	return str
}

// Exec executes the drawTrianglesCommand.
func (c *drawTrianglesCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	if c.dst == nil || c.dst.state != proxyLive || c.dst.image == nil {
		return fmt.Errorf("%w: draw-triangles dst image is not live", ErrInvalidProxyState)
	}
	if c.shader == nil || c.shader.state != proxyLive || c.shader.shader == nil {
		return fmt.Errorf("%w: draw-triangles shader is not live", ErrInvalidProxyState)
	}
	for _, src := range c.srcs {
		if src != nil && (src.state != proxyLive || src.image == nil) {
			return fmt.Errorf("%w: draw-triangles src image is not live", ErrInvalidProxyState)
		}
	}

	flipsY := graphicsDriver.FlipsY()
	if c.dst.screen {
		flipsY = c.dst.screenFlipsY
	}
	// Every draw command takes its versions, drawn or not, as the next compares with it.
	versions := commandQueue.uniformVersions(c, flipsY)

	// TODO: Is it ok not to bind any framebuffer here?
	if len(c.dstRegions) == 0 {
		return nil
	}

	var imgs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	for i, src := range c.srcs {
		if src != nil {
			imgs[i] = src.image
		}
	}

	// The projection was enqueued with dst's top row at clip-space Y = -1, as merging needs it the
	// same for every draw to dst. Flip it here, where the driver is at hand, for a render target
	// whose rows go down from Y = 1. The terms are set, not negated, so a second run cannot undo it.
	// Flipped and unflipped blocks that were equal at enqueueing get different versions above.
	if c.shader.is3D() {
		p := c.uniforms[graphics.ProjectionMatrixUniformDwordIndex : graphics.ProjectionMatrixUniformDwordIndex+16]
		if flipsY {
			p[0] = math.Float32bits(1)
		} else {
			p[0] = math.Float32bits(-1)
		}
		if graphicsDriver.ClipSpaceDepthZeroToOne() {
			p[5] = math.Float32bits(1)
			p[10] = math.Float32bits(0)
		} else {
			p[5] = math.Float32bits(2)
			p[10] = math.Float32bits(-1)
		}
	} else if flipsY {
		p := c.uniforms[graphics.ProjectionMatrixUniformDwordIndex:]
		p[5] |= 1 << 31 // -2/dh: an IEEE float is negated by its sign bit alone.
		p[13] = math.Float32bits(1)
	}

	return graphicsDriver.DrawTriangles(c.dst.image, imgs, c.shader.shader, c.dstRegions, indexOffset, c.blend, c.renderState, c.uniforms, versions)
}

func (c *drawTrianglesCommand) NeedsSync() bool {
	return false
}

func (c *drawTrianglesCommand) numVertices() int {
	return c.numVertexFloats
}

func (c *drawTrianglesCommand) numIndices() int {
	var nindices int
	for _, dstRegion := range c.dstRegions {
		nindices += dstRegion.IndexCount
	}
	return nindices
}

// canMergeWithoutUniforms reports whether a draw to dst from srcs with blend, renderState and shader
// can be merged with c as far as those go: it can when its uniforms are c's too.
func (c *drawTrianglesCommand) canMergeWithoutUniforms(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, shader *Shader) bool {
	return c.shader == shader && c.dst == dst && c.srcs == srcs && c.blend == blend && c.renderState == renderState
}

type drawQuadsCommandPool struct {
	pool []*drawQuadsCommand
}

func (p *drawQuadsCommandPool) get() *drawQuadsCommand {
	if len(p.pool) == 0 {
		return &drawQuadsCommand{}
	}
	v := p.pool[len(p.pool)-1]
	p.pool[len(p.pool)-1] = nil
	p.pool = p.pool[:len(p.pool)-1]
	return v
}

func (p *drawQuadsCommandPool) put(v *drawQuadsCommand) {
	if len(p.pool) >= pooledDrawCommands {
		return
	}
	regions := v.dstRegions[:0]
	if cap(regions) > pooledDstRegions {
		regions = nil
	}
	*v = drawQuadsCommand{dstRegions: regions}
	p.pool = append(p.pool, v)
}

func (p *drawQuadsCommandPool) trim() {
	clear(p.pool)
	p.pool = nil
}

// drawQuadsCommand represents a drawing command for axis-aligned instanced quads.
type drawQuadsCommand struct {
	dst         *Image
	srcs        [graphics.ShaderSrcImageCount]*Image
	blend       graphicsdriver.Blend
	dstRegions  []graphicsdriver.QuadDstRegion
	shader      *Shader
	uniforms    []uint32
	firstCaller string

	sameInternalAsPrev bool
	sameUserAsPrev     bool
}

func (c *drawQuadsCommand) String() string {
	return fmt.Sprintf("draw-quads: dst: %d, num of dst regions: %d, num of quads: %d, shader: %d", c.dst.id, len(c.dstRegions), c.numQuads(), c.shader.id)
}

func (c *drawQuadsCommand) numQuads() int {
	var n int
	for _, r := range c.dstRegions {
		n += r.QuadCount
	}
	return n
}

func (c *drawQuadsCommand) canMergeWithoutUniforms(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, blend graphicsdriver.Blend, shader *Shader) bool {
	return c.shader == shader && c.dst == dst && c.srcs == srcs && c.blend == blend
}

func (c *drawQuadsCommand) NeedsSync() bool {
	return false
}

// Exec is unused directly; commandQueue invokes execInstanced or execFallback depending on driver capability.
func (c *drawQuadsCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	return c.execFallback(commandQueue, graphicsDriver, indexOffset)
}

func (c *drawQuadsCommand) prepareExec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics) ([graphics.ShaderSrcImageCount]graphicsdriver.Image, graphicsdriver.UniformVersions, bool, error) {
	var imgs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	if c.dst == nil || c.dst.state != proxyLive || c.dst.image == nil {
		return imgs, graphicsdriver.UniformVersions{}, false, fmt.Errorf("%w: draw-quads dst image is not live", ErrInvalidProxyState)
	}
	if c.shader == nil || c.shader.state != proxyLive || c.shader.shader == nil {
		return imgs, graphicsdriver.UniformVersions{}, false, fmt.Errorf("%w: draw-quads shader is not live", ErrInvalidProxyState)
	}
	for _, src := range c.srcs {
		if src != nil && (src.state != proxyLive || src.image == nil) {
			return imgs, graphicsdriver.UniformVersions{}, false, fmt.Errorf("%w: draw-quads src image is not live", ErrInvalidProxyState)
		}
	}

	flipsY := graphicsDriver.FlipsY()
	if c.dst.screen {
		flipsY = c.dst.screenFlipsY
	}
	versions := commandQueue.uniformVersionsFlags(c.sameInternalAsPrev, c.sameUserAsPrev, flipsY)
	if len(c.dstRegions) == 0 {
		return imgs, versions, false, nil
	}

	for i, src := range c.srcs {
		if src != nil {
			imgs[i] = src.image
		}
	}
	if flipsY {
		p := c.uniforms[graphics.ProjectionMatrixUniformDwordIndex:]
		p[5] |= 1 << 31
		p[13] = math.Float32bits(1)
	}
	return imgs, versions, true, nil
}

func (c *drawQuadsCommand) execInstanced(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, iqd graphicsdriver.InstancedQuadDrawer, quadOffset int) error {
	imgs, versions, hasRegions, err := c.prepareExec(commandQueue, graphicsDriver)
	if err != nil || !hasRegions {
		return err
	}
	return iqd.DrawQuads(c.dst.image, imgs, c.shader.shader, c.dstRegions, quadOffset, c.blend, c.uniforms, versions)
}

func (c *drawQuadsCommand) execFallback(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	imgs, versions, hasRegions, err := c.prepareExec(commandQueue, graphicsDriver)
	if err != nil || !hasRegions {
		return err
	}
	regions := commandQueue.fbDstRegions[:0]
	for _, r := range c.dstRegions {
		regions = append(regions, graphicsdriver.DstRegion{
			Region:     r.Region,
			IndexCount: r.QuadCount * 6,
		})
	}
	commandQueue.fbDstRegions = regions[:0]
	return graphicsDriver.DrawTriangles(c.dst.image, imgs, c.shader.shader, regions, indexOffset, c.blend, graphicsdriver.RenderState{}, c.uniforms, versions)
}

// clearDepthCommand represents a command to clear an image's depth buffer in region.
type clearDepthCommand struct {
	dst    *Image
	depth  float32
	region image.Rectangle
}

func (c *clearDepthCommand) String() string {
	return fmt.Sprintf("clear-depth: dst: %d, depth: %g, region: %s", c.dst.id, c.depth, c.region)
}

func (c *clearDepthCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	if c.dst == nil || c.dst.state != proxyLive || c.dst.image == nil {
		return fmt.Errorf("%w: clear-depth dst image is not live", ErrInvalidProxyState)
	}
	if c.region.Empty() {
		return nil
	}
	return c.dst.image.ClearDepth(c.depth, c.region)
}

func (c *clearDepthCommand) NeedsSync() bool {
	return false
}

// writePixelsCommand represents a command to replace pixels of an image. It defines the content of
// its regions: when it does not take effect on a live image, the image is invalidated (see
// commandQueue.settleLoss).
type writePixelsCommand struct {
	dst  *Image
	args []writePixelsCommandArgs
	// bounds is the union of the regions of args, or more, and cells is a lazily-allocated
	// cell occupancy bitmask (see appendReplacing).
	bounds image.Rectangle
	cells  writeCells
}

type writePixelsCommandArgs struct {
	pixels graphics.ManagedBytes
	region image.Rectangle
}

func (c *writePixelsCommand) String() string {
	var args []string
	for _, a := range c.args {
		args = append(args, fmt.Sprintf("region: %s", a.region.String()))
	}
	return fmt.Sprintf("write-pixels: dst: %d, args: %s", c.dst.id, strings.Join(args, ", "))
}

// releaseUntakenPixels releases any ManagedBytes still held by c that were never taken by Exec.
func (c *writePixelsCommand) releaseUntakenPixels() {
	for i := range c.args {
		if c.args[i].pixels.Len() > 0 {
			c.args[i].pixels.Release()
		}
	}
}

// Exec executes the writePixelsCommand.
func (c *writePixelsCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	if len(c.args) == 0 {
		return nil
	}
	if c.dst == nil || c.dst.state != proxyLive || c.dst.image == nil {
		c.releaseUntakenPixels()
		return fmt.Errorf("%w: write-pixels dst image is not live", ErrInvalidProxyState)
	}
	// No driver keeps args once WritePixels returns, so the queue's scratch is reused.
	args := commandQueue.tmpPixelsArgs[:0]
	for i := range c.args {
		pix := c.args[i].pixels.Take()
		// Keep upload bytes alive until the frame's commands have been submitted.
		commandQueue.uploadedBytes = append(commandQueue.uploadedBytes, pix)
		args = append(args, graphicsdriver.PixelsArgs{
			Pixels: pix,
			Region: c.args[i].region,
		})
	}
	err := c.dst.image.WritePixels(args)
	clear(args)
	commandQueue.tmpPixelsArgs = keepSmall(args, maxKeptWrites)
	return err
}

// maxKeptWrites is the most writes a reused slice of writes keeps room for. A larger one, from a
// rare burst of writes, is dropped rather than kept for good.
const maxKeptWrites = 512

// keepSmall returns s emptied, or nil if it has room for more than limit elements.
func keepSmall[T any](s []T, limit int) []T {
	if cap(s) > limit {
		return nil
	}
	return s[:0]
}

// writePixelsCommandPool is a pool of write-pixels commands, which keep the room of their args.
type writePixelsCommandPool struct {
	pool []*writePixelsCommand
}

func (p *writePixelsCommandPool) get() *writePixelsCommand {
	if len(p.pool) == 0 {
		return &writePixelsCommand{}
	}
	c := p.pool[len(p.pool)-1]
	p.pool[len(p.pool)-1] = nil
	p.pool = p.pool[:len(p.pool)-1]
	return c
}

func (p *writePixelsCommandPool) put(c *writePixelsCommand) {
	if len(p.pool) >= 256 {
		return
	}
	c.dst = nil
	c.bounds = image.Rectangle{}
	clear(c.args)
	c.args = keepSmall(c.args, maxKeptWrites)
	if c.args == nil {
		c.cells.drop()
	} else {
		c.cells.reset()
	}
	p.pool = append(p.pool, c)
}

func (p *writePixelsCommandPool) trim() {
	clear(p.pool)
	p.pool = nil
}

func (c *writePixelsCommand) NeedsSync() bool {
	return false
}

// disposeImageCommand represents a command to dispose an image.
type disposeImageCommand struct {
	target *Image
}

func (c *disposeImageCommand) String() string {
	return fmt.Sprintf("dispose-image: target: %d", c.target.id)
}

// Exec executes the disposeImageCommand.
func (c *disposeImageCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	if c.target == nil || c.target.state != proxyLive {
		return nil
	}
	if c.target.image != nil {
		c.target.image.Dispose()
		c.target.image = nil
	}
	c.target.state = proxyDisposed
	return nil
}

func (c *disposeImageCommand) NeedsSync() bool {
	return false
}

// disposeShaderCommand represents a command to dispose a shader.
type disposeShaderCommand struct {
	target *Shader
}

func (c *disposeShaderCommand) String() string {
	return "dispose-shader: target"
}

// Exec executes the disposeShaderCommand.
func (c *disposeShaderCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	if c.target == nil || c.target.state != proxyLive {
		return nil
	}
	if c.target.shader != nil {
		c.target.shader.Dispose()
		c.target.shader = nil
	}
	c.target.state = proxyDisposed
	return nil
}

func (c *disposeShaderCommand) NeedsSync() bool {
	return false
}

// callbackCommand runs a function on the render thread in command order without forcing a sync.
type callbackCommand struct {
	f    func(aborted bool)
	done bool
}

func (c *callbackCommand) String() string {
	return "callback"
}

func (c *callbackCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	// Do not invoke c.f(false) here; commandQueue.flushWithBorrowed commits collected
	// callbacks only after graphicsDriver.End(mode) succeeds without error, and aborts
	// them with c.f(true) via resetCommands if the loop or End(mode) fails.
	return nil
}

func (c *callbackCommand) NeedsSync() bool {
	return false
}

// EnqueueCallback schedules f to run on the render thread after every command queued so far,
// without forcing a synchronous flush. f receives aborted=false when executed in command order,
// or aborted=true when the queue is discarded before f runs.
func EnqueueCallback(f func(aborted bool)) {
	theCommandQueueManager.enqueueCommand(&callbackCommand{f: f})
}

// newImageCommand represents a command to create an empty image with given width and height.
type newImageCommand struct {
	result    *Image
	width     int
	height    int
	format    graphicsdriver.PixelFormat
	depth     bool
	surface   graphicsdriver.Surface
	attribute string
}

func (c *newImageCommand) String() string {
	str := fmt.Sprintf("new-image: result: %d, width: %d, height: %d, format: %s, depth: %t, screen: %t", c.result.id, c.width, c.height, c.format, c.depth, c.surface != nil)
	if c.attribute != "" {
		str += ", attribute: " + c.attribute
	}
	return str
}

// Exec executes a newImageCommand.
func (c *newImageCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	var img graphicsdriver.Image
	var err error
	if c.surface != nil {
		img, err = c.surface.NewScreenImage(c.width, c.height)
	} else if c.depth {
		img, err = graphicsDriver.NewDepthImage(c.width, c.height, c.format)
	} else {
		img, err = graphicsDriver.NewImage(c.width, c.height, c.format)
	}
	if err != nil {
		c.result.markFailed()
		return err
	}
	if img == nil {
		c.result.markFailed()
		return fmt.Errorf("%w: new-image returned nil driver image", ErrInvalidProxyState)
	}
	c.result.image = img
	c.result.state = proxyLive
	return nil
}

func (c *newImageCommand) NeedsSync() bool {
	return true
}

// newShaderCommand is a command to create a shader.
type newShaderCommand struct {
	result *Shader
	ir     *shader.Program
}

func (c *newShaderCommand) String() string {
	return "new-shader"
}

// Exec executes a newShaderCommand.
func (c *newShaderCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	s, err := graphicsDriver.NewShader(c.ir.Descriptor())
	if err != nil {
		c.result.markFailed()
		return err
	}
	if s == nil {
		c.result.markFailed()
		return fmt.Errorf("%w: new-shader returned nil driver shader", ErrInvalidProxyState)
	}
	c.result.shader = s
	c.result.state = proxyLive
	return nil
}

func (c *newShaderCommand) NeedsSync() bool {
	return true
}

// InitializeGraphicsDriverState initialize the current graphics driver state.
func InitializeGraphicsDriverState(graphicsDriver graphicsdriver.Graphics) error {
	var err error
	if threadErr := runOnRenderThread(func() {
		err = graphicsDriver.Initialize()
	}, true); threadErr != nil {
		return threadErr
	}
	return err
}

// PrepareCloseDriver executes any render-thread-affine cleanup (ContextCloser.CloseContext)
// on the render thread while the thread and its drawing context are still alive, and drains
// previously queued render-thread tasks. Callers stop the render thread after PrepareCloseDriver
// and then invoke graphicsDriver.Close() on the caller (main) thread.
func PrepareCloseDriver(graphicsDriver graphicsdriver.Graphics) error {
	if graphicsDriver == nil {
		return nil
	}
	var err error
	if threadErr := runOnRenderThread(func() {
		if cc, ok := graphicsDriver.(graphicsdriver.ContextCloser); ok {
			err = cc.CloseContext()
		}
	}, true); threadErr != nil {
		return threadErr
	}
	return err
}

// Capabilities returns the immutable capabilities of graphicsDriver queried on the render thread.
// It must be called after InitializeGraphicsDriverState.
func Capabilities(graphicsDriver graphicsdriver.Graphics) (graphicsdriver.DriverCapabilities, error) {
	var caps graphicsdriver.DriverCapabilities
	if threadErr := runOnRenderThread(func() {
		caps = graphicsDriver.Capabilities()
	}, true); threadErr != nil {
		return graphicsdriver.DriverCapabilities{}, threadErr
	}
	return caps, nil
}

// ResetGraphicsDriverState resets the current graphics driver state.
// If the graphics driver doesn't have an API to reset, ResetGraphicsDriverState does nothing.
func ResetGraphicsDriverState(graphicsDriver graphicsdriver.Graphics) error {
	if r, ok := graphicsDriver.(graphicsdriver.Resetter); ok {
		var err error
		if threadErr := runOnRenderThread(func() {
			err = r.Reset()
		}, true); threadErr != nil {
			return threadErr
		}
		return err
	}
	return nil
}

// SupportsPixelFormat reports whether the driver can make images of format. It must be called
// after InitializeGraphicsDriverState.
func SupportsPixelFormat(graphicsDriver graphicsdriver.Graphics, format graphicsdriver.PixelFormat) bool {
	if format == graphicsdriver.PixelFormatRGBA8 {
		return true
	}
	var ok bool
	_ = runOnRenderThread(func() {
		ok = graphicsDriver.SupportsPixelFormat(format)
	}, true)
	return ok
}

// MaxImageSize returns the maximum size of an image.
func MaxImageSize(graphicsDriver graphicsdriver.Graphics) int {
	var size int
	_ = runOnRenderThread(func() {
		size = graphicsDriver.MaxImageSize()
	}, true)
	return size
}

// FinishForcedFrame waits for a frame forced while the main thread is blocked to finish.
// If the graphics driver doesn't have an API to wait, FinishForcedFrame does nothing.
func FinishForcedFrame(graphicsDriver graphicsdriver.Graphics) error {
	f, ok := graphicsDriver.(graphicsdriver.ForcedFrameFinisher)
	if !ok {
		return nil
	}

	// Run this on the render thread so that it is ordered after the frame's flush, which can be
	// asynchronous.
	var err error
	if threadErr := runOnRenderThread(func() {
		err = f.FinishForcedFrame()
	}, true); threadErr != nil {
		return threadErr
	}
	return err
}

// DisposeSurface disposes the surface on the rendering thread, after the commands queued so far.
func DisposeSurface(surface graphicsdriver.Surface) {
	theCommandQueueManager.enqueueCommand(&disposeSurfaceCommand{surface: surface})
}

type disposeSurfaceCommand struct {
	surface graphicsdriver.Surface
	done    bool
}

func (c *disposeSurfaceCommand) String() string {
	return "dispose-surface"
}

func (c *disposeSurfaceCommand) Exec(commandQueue *commandQueue, graphicsDriver graphicsdriver.Graphics, indexOffset int) error {
	if c.done || c.surface == nil {
		return nil
	}
	c.done = true
	c.surface.Dispose()
	return nil
}

func (c *disposeSurfaceCommand) NeedsSync() bool {
	return true
}
