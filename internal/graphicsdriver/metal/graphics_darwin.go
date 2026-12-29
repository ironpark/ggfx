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

package metal

import (
	"errors"
	"fmt"
	"image"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/ca"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
	"github.com/ironpark/ggfx/internal/recent"
)

var sel_supportsFamily = objc.RegisterName("supportsFamily:")

type Graphics struct {
	device mtl.Device

	// surfaces are the presentation targets, in creation order.
	surfacesMu sync.Mutex
	surfaces   []*Surface

	// runOnMainThread runs a function on the main thread synchronously. It is set at most once.
	runOnMainThread func(f func())

	colorSpace color.ColorSpace

	cq  mtl.CommandQueue
	cb  mtl.CommandBuffer
	rce mtl.RenderCommandEncoder

	// encoders is how many encoders cb has begun.
	encoders int

	// rceState is the state set on rce. It is zero whenever rce is.
	rceState rceState

	// gen is the current submission generation. It advances on every End so that buffers of
	// intermediate flushes are reclaimed as soon as their command buffers complete.
	gen int64

	// inFlight holds, oldest first, the command buffers and the buffers of the generations whose
	// command buffers may not have completed, so that they are not released or reused before.
	// spareFrames are records to reuse, so that a batch allocates none.
	inFlight    []*frameResources
	spareFrames []*frameResources

	// unusedBuffers keeps the buffers of completed generations for later batches to reuse.
	unusedBuffers bufferPool[mtl.Buffer]

	// uploadBuffer is the staging buffer WritePixels and large uniform uploads write into in
	// generation uploadGen, and uploadOffset where its free space begins.
	uploadBuffer mtl.Buffer
	uploadGen    int64
	uploadOffset uintptr

	lastDst *Image

	// readbackBuffer is the shared buffer ReadPixels copies pixels into, reused across reads, and
	// readbackPeak the recent peak of their sizes (see readbackSpace).
	readbackBuffer mtl.Buffer
	readbackPeak   recent.Peak

	vb               mtl.Buffer
	ib               mtl.Buffer
	qb               mtl.Buffer
	qbOffset         uintptr
	quadCount        int
	inlineQuads      [maxInlineQuads]graphics.QuadInstance
	inlineQuadCount  int
	usingInlineQuads bool
	inlineQuadsGen   uint64

	// Render-thread scratch slices reused across Begin/End/flushCommandBuffer so steady frames
	// make zero per-frame surface-snapshot/partition slice allocations. Cleared to nil elements
	// and zero length after each use so disposed Surfaces are never retained.
	surfacesBuf        []*Surface
	presentSurfacesBuf []*Surface
	withTxBuf          []*Surface
	nonTxBuf           []*Surface
	chainedBuf         []*Surface
	skippedBuf         []*Surface

	maxImageSize int

	// nextShaderID assigns each Shader a unique identity within g for encoder uniform caching.
	nextShaderID uint64

	// vertexStages are the shared vertex functions by texture count.
	vertexStages map[int]vertexStage

	// depthStencilStates caches Metal depth-stencil states by (DepthTest, DepthWrite).
	depthStencilStates map[depthStencilKey]mtl.DepthStencilState

	// depthClear* cache the depth-only fullscreen triangle pipeline used for sub-region ClearDepth.
	depthClearLib       mtl.Library
	depthClearVS        mtl.Function
	depthClearFS        mtl.Function
	depthClearPipelines map[mtl.PixelFormat]mtl.RenderPipelineState

	// transferLib and transferPipelines are the render passes that upload pixels, copy the last
	// frame into a kept drawable and read pixels back, which blits would otherwise do (see
	// transfer_darwin.go).
	transferLib       mtl.Library
	transferPipelines map[transferPipelineKey]mtl.RenderPipelineState
	// uploadParams and copyOffset hold the parameters a transfer draw passes by address, so that
	// passing them does not allocate.
	uploadParams uploadParams
	copyOffset   [2]int32

	// reusableRenderPass is a render-thread-owned MTLRenderPassDescriptor reused across render
	// passes so encoder creation does not allocate a new ObjC descriptor per pass.
	reusableRenderPass mtl.ReusableRenderPassDescriptor

	pool       cocoa.NSAutoreleasePool
	poolLocked bool

	// cbErr latches command buffer execution errors observed during internal flushes or buffer GC
	// until the next error-returning entry point (End, Trim, ReadPixels, or Close) reports them.
	cbErr error

	// cbStatusFn overrides cb.Status() in unit tests to inject CommandBufferStatusError.
	cbStatusFn func(mtl.CommandBuffer) mtl.CommandBufferStatus

	// forceBlitReadbackForTest forces ReadPixels to take the non-unified-memory blit path in tests.
	forceBlitReadbackForTest bool

	// External IOSurface image capability cache and GPU-retirement tracking. liveExternal are
	// the external images that are not disposed, and liveExternalBackings the backings they
	// refer to: one of an NV12 surface is that of two images.
	extInfoOnce          sync.Once
	extInfo              graphicsdriver.IOSurfaceInfo
	extClosed            atomic.Bool
	liveExternal         map[*Image]struct{}
	liveExternalBackings map[*externalResource]struct{}
	retiredExternal      []retiredExternal
	extDispatcher        graphicsdriver.ExternalReleaseDispatcher

	closed bool
}

// maxInlineQuads is the most QuadInstances that fit within Metal's 4096-byte SetVertexBytes limit
// (85 * 48 = 4080 bytes <= 4096).
const maxInlineQuads = graphicsdriver.MetalMaxInlineUniformBytes / graphics.QuadInstanceBytes

var (
	_ graphicsdriver.Graphics            = (*Graphics)(nil)
	_ graphicsdriver.InstancedQuadDrawer = (*Graphics)(nil)
	_ [0]struct{}                        = [maxInlineQuads - 85]struct{}{}
)

func boolToUintptr(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

type depthStencilKey struct {
	depthTest  graphicsdriver.DepthFunc
	depthWrite bool
}

var (
	systemDefaultDevice     mtl.Device
	systemDefaultDeviceErr  error
	systemDefaultDeviceOnce sync.Once
)

// createSystemDefaultDevice creates the device NewGraphics hands out. It runs at the first
// NewGraphics rather than at package initialization: linking this package must not open the GPU, as
// a process that draws through another driver (a remote app, see package remote) links it all the
// same. MTLCreateSystemDefaultDevice must be called on the main thread (#2147), which NewGraphics
// is: render.Init calls it, and Init is documented to run on the main thread.
func createSystemDefaultDevice() {
	deviceCreated.Store(true)
	d, err := mtl.CreateSystemDefaultDevice()
	if err != nil {
		systemDefaultDeviceErr = err
		return
	}
	systemDefaultDevice = d
}

// DeviceCreated reports whether this process has made its Metal device, which a process that
// draws through the remote driver never does; its tests check that it stays so.
func DeviceCreated() bool {
	return deviceCreated.Load()
}

var deviceCreated atomic.Bool

// NewGraphics creates an implementation of graphicsdriver.Graphics for Metal.
// The returned graphics value is nil iff the error is not nil.
func NewGraphics(colorSpace color.ColorSpace) (graphicsdriver.Graphics, error) {
	systemDefaultDeviceOnce.Do(createSystemDefaultDevice)

	// On old mac devices like iMac 2011, Metal is not supported (#779).
	// TODO: Is there a better way to check whether Metal is available or not?
	// It seems OK to call MTLCreateSystemDefaultDevice multiple times, so this should be fine.
	if systemDefaultDeviceErr != nil {
		return nil, fmt.Errorf("metal: mtl.CreateSystemDefaultDevice failed: %w", systemDefaultDeviceErr)
	}

	g := &Graphics{
		colorSpace: colorSpace,
		device:     systemDefaultDevice,
	}
	return g, nil
}

// drawableState tracks whether the surface's pending drawable (s.drawable or s.chained) started
// from a valid copy of last, from a full redraw, or from a lost keep.
type drawableState uint8

const (
	// drawableFresh means the pending drawable started with a full redraw (Kept() was false),
	// so when presented it is complete, but it replaced everything relative to any alternating
	// swap buffer (lastDamage must remain nil).
	drawableFresh drawableState = iota

	// drawableFromLast means the pending drawable started from a valid copy of last (or full
	// damage covering last), so when presented it is complete and s.damage describes what
	// changed since the previous complete frame.
	drawableFromLast

	// drawableIncomplete means Kept() told the frame it started from last, but startFrom could
	// not copy last (window hidden or size mismatch). The drawable was cleared and may hold
	// only partial damage, so it must never be recorded as last.
	drawableIncomplete
)

// Surface is a CAMetalLayer, the layer of one NSView.
type Surface struct {
	graphics *Graphics
	view     view

	// drawable is the drawable acquired for the current frame, and zero when none is. drawableTex
	// is its texture, taken when it is acquired: a drawable must not be asked once presented.
	// drawableTexW and drawableTexH cache drawableTex's immutable dimensions to avoid repeated
	// Width()/Height() objc_msgSend calls on every screen render pass.
	drawable     ca.MetalDrawable
	drawableTex  mtl.Texture
	drawableTexW int
	drawableTexH int
	// chained reports whether drawableTex is the view's swap chain's, for the current frame.
	chained bool

	// cleared reports whether the drawable has been cleared this frame. The first render pass on
	// a drawable clears it; later passes load what earlier ones drew, as an app draws to the screen
	// many times per frame.
	cleared bool

	// Invariant:
	//  1. last and any shown swap buffer eligible for partial-damage copying
	//     (previous && lastDamage != nil) are complete images of the scene at the current
	//     screen size, or are absent (last == 0, lastDamage == nil).
	//  2. Any pending drawable (s.drawable or s.chained) matches the current screen size;
	//     a resize or screen disposal discards the pending drawable and forgets last.
	//  3. Partial lastDamage is recorded only when a single logical frame started from last
	//     and presented without an intervening non-presenting End; if a pending drawable spans
	//     multiple logical frames, its pendingState is downgraded to drawableFresh so present
	//     leaves lastDamage == nil and the next acquire copies in full.
	//
	// last is the texture of the last complete drawable presented, retained while it is on the
	// screen, which it is until the next drawable is presented, and so intact for the next frame
	// to copy. keep is what Kept told the frame being built. pendingState is attached to the
	// currently pending drawable until it is presented or discarded (never cleared by Kept, so
	// an incomplete drawable stays marked across Flush(false) if the next frame does not redraw).
	// Kept runs on the goroutine that begins frames, the rest on the rendering thread, which a
	// flush waits for; mu orders them.
	mu           sync.Mutex
	last         mtl.Texture
	lastW        int
	lastH        int
	keep         bool
	pendingState drawableState

	// damage is what the frame being drawn changes, in pixels, as SetDamage told it, and
	// damaged whether it did: a frame that does not says nothing of what it changes. damageGen
	// increments on every SetDamage call.
	//
	// At Begin(), beginBatch() snapshots (damage, damaged, damageGen) into batchDamage /
	// batchDamaged / batchDamageGen (with batchActive = true) and records whether multiple
	// producer Kept() calls overlapped (batchMultiKept) while an async FlushModeEndFrame was
	// queued. This prevents a subsequent frame's SetDamage from making startFrom() skip copying
	// s.last, and prevents endFrameWithoutPresent() from wiping the newer frame's damage.
	//
	// Note: if an offscreen-only frame (which never called Kept()) is queued asynchronously via
	// FlushModeEndFrame and Frame N+1 calls SetDamage before Frame N's Begin() starts, Frame N's
	// End(FlushModeEndFrame) conservatively clears damage (safe fallback to a full copy, never
	// visual corruption) because SetDamage is invoked directly rather than via the command queue.
	//
	// lastDamage is what the frame on the screen changed of the one before it, nil for all of it.
	// A frame that changes all draws over all, and copies nothing of the last; one drawn into the
	// buffer that holds the frame before the last copies only what the last changed.
	damage           []image.Rectangle
	damaged          bool
	damageGen        uint64
	batchDamage      []image.Rectangle
	batchDamaged     bool
	batchDamageGen   uint64
	batchActive      bool
	pendingKeptCalls int
	frameUsedKept    bool
	batchMultiKept   bool
	lastDamage       []image.Rectangle

	syncPresent   bool
	syncHooks     []func()
	opaqueFlag    bool
	appliedOpaque bool
}

// SetDamage tells the surface what the frame being drawn changes of the last, in pixels.
func (s *Surface) SetDamage(rects []image.Rectangle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.damageGen++
	if rects == nil {
		s.damage = s.damage[:0]
		s.damaged = false
		return
	}
	s.damage = append(s.damage[:0], rects...)
	s.damaged = true
}

func coversRects(rects []image.Rectangle, damaged bool, w, h int) bool {
	if !damaged {
		return false
	}
	all := image.Rect(0, 0, w, h)
	for _, r := range rects {
		if all.In(r) {
			return true
		}
	}
	return false
}

// beginBatch snapshots producer damage and overlapping Kept() state at the start of a render
// batch on the render thread.
func (s *Surface) beginBatch() {
	s.mu.Lock()
	s.batchDamage = append(s.batchDamage[:0], s.damage...)
	s.batchDamaged = s.damaged
	s.batchDamageGen = s.damageGen
	s.batchActive = true
	s.batchMultiKept = s.pendingKeptCalls > 1
	s.mu.Unlock()
}

// endIntermediateBatch ends the render-batch damage snapshot for FlushModeIntermediate without
// retiring logical-frame damage, frameUsedKept, or pendingKeptCalls.
func (s *Surface) endIntermediateBatch() {
	s.mu.Lock()
	s.batchDamage = s.batchDamage[:0]
	s.batchDamaged = false
	s.batchActive = false
	s.batchMultiKept = false
	s.mu.Unlock()
}

// Kept reports whether the next frame starts from the last presented: when there is one, the
// next drawable is a copy of it, not cleared. A frame of another size makes a new screen image,
// and Kept is not asked then.
func (s *Surface) Kept() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keep = s.last != (mtl.Texture{})
	if s.keep {
		s.pendingKeptCalls++
		// Starting a new kept frame clears any unretired producer damage from an earlier async
		// frame so a frame that never calls SetDamage cannot inherit a previous frame's damage.
		s.damage, s.damaged = s.damage[:0], false
		s.damageGen++
	}
	return s.keep
}

// ResetKept clears any latched per-frame kept flag without forgetting s.last, so the next
// acquired drawable starts fresh instead of copying s.last (for example, after Screen(0, 0)
// minimize/restore even when frames are merged without an intervening Flush).
func (s *Surface) ResetKept() {
	s.mu.Lock()
	s.keep = false
	s.pendingKeptCalls = 0
	s.frameUsedKept = false
	s.mu.Unlock()
}

func (s *Surface) drawableSize(tex mtl.Texture) (int, int) {
	if tex == s.drawableTex && s.drawableTexW > 0 && s.drawableTexH > 0 {
		return s.drawableTexW, s.drawableTexH
	}
	return tex.Width(), tex.Height()
}

func (s *Surface) lastSizeLocked() (int, int) {
	if s.lastW > 0 && s.lastH > 0 {
		return s.lastW, s.lastH
	}
	return s.last.Width(), s.last.Height()
}

// startFrom copies the last presented frame into tex, the drawable just acquired, and reports
// whether it did: when the frame being drawn was told it starts from the last, and that is the
// same size. It runs on the rendering thread and records the drawable's pendingState.
//
// previous reports that tex holds the frame before the last presented, so that only what the
// last changed is copied; a frame that changes all of it copies nothing.
func (s *Surface) startFrom(tex mtl.Texture, previous bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.keep {
		s.pendingState = drawableFresh
		return false
	}
	s.frameUsedKept = true
	if s.last == (mtl.Texture{}) {
		s.pendingState = drawableIncomplete
		return false
	}
	w, h := s.drawableSize(tex)
	if lw, lh := s.lastSizeLocked(); lw != w || lh != h {
		// A frame told it is kept would show what it did not draw over as cleared; that can only
		// be a resize, which makes a new screen image and is not kept. The next is drawn whole.
		s.forgetLastLocked()
		s.pendingState = drawableIncomplete
		return false
	}
	covers := false
	if s.batchActive {
		// When multiple Kept() calls overlapped before Begin(), batchDamage may already belong
		// to a newer frame; fall through to a conservative copy of s.last.
		if !s.batchMultiKept {
			covers = coversRects(s.batchDamage, s.batchDamaged, w, h)
		}
	} else {
		covers = coversRects(s.damage, s.damaged, w, h)
	}
	if covers {
		// It draws over all of it; what it starts from never shows.
		s.pendingState = drawableFromLast
		return true
	}
	copies := []image.Rectangle{image.Rect(0, 0, w, h)}
	if previous && s.lastDamage != nil {
		copies = s.lastDamage
	}
	g := s.graphics
	g.flushRenderCommandEncoderIfNeeded()
	if err := g.encodeTextureCopySized(s.last, tex, w, h, copies, image.Point{}); err != nil {
		// The drawable is drawn whole from a cleared start, and the error reported at the next End.
		g.cbErr = errors.Join(g.cbErr, err)
		s.pendingState = drawableIncomplete
		return false
	}
	s.pendingState = drawableFromLast
	return true
}

// presented keeps tex, the texture of the drawable just presented, as the frame the next one
// may start from. It runs on the rendering thread during synchronous FlushModePresent.
func (s *Surface) presented(tex mtl.Texture) {
	w, h := s.drawableSize(tex)
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.pendingState
	s.pendingState = drawableFresh
	s.keep = false
	s.pendingKeptCalls = 0
	s.frameUsedKept = false
	clearBatch := func() {
		s.damage, s.damaged = s.damage[:0], false
		s.damageGen++
		s.batchDamage, s.batchDamaged = s.batchDamage[:0], false
		s.batchActive = false
		s.batchMultiKept = false
	}
	if state == drawableIncomplete {
		// The drawable was told it started from last but could not copy it, so tex may hold only
		// partial damage over a cleared buffer. Drop last so the next frame redraws whole.
		s.forgetLastLocked()
		clearBatch()
		return
	}
	// Only record partial lastDamage if this drawable started from last and last was not
	// forgotten before presentation; a recovery or fresh frame replaced the whole scene
	// relative to any alternating swap buffer, so the next frame must copy all of tex.
	validDiff := state == drawableFromLast && s.last != (mtl.Texture{})
	tex.Retain()
	if s.last != (mtl.Texture{}) {
		s.last.Release()
	}
	s.last = tex
	s.lastW, s.lastH = w, h
	// What this frame changed is what the next, drawn into the buffer before it, copies.
	if validDiff && s.damaged && len(s.damage) > 0 && !coversRects(s.damage, s.damaged, w, h) {
		s.lastDamage = append(s.lastDamage[:0], s.damage...)
	} else {
		s.lastDamage = nil
	}
	clearBatch()
}

// endFrameWithoutPresent retires damage for any surface that did not present at a final End
// (FlushModeEndFrame, or FlushModePresent for surfaces that did not acquire a drawable or on
// the no-pending early return). If a drawable is still pending, subsequent logical frames may
// draw into it before it is presented, so downgrade drawableFromLast to drawableFresh to force
// lastDamage = nil on present. Note: s.keep is owned by producer-side Kept()/ResetKept() calls
// and must not be cleared here because End(FlushModeEndFrame) executes asynchronously on the
// render thread while the next frame's Screen() may have already latched s.keep = true.
// Likewise, on async FlushModeEndFrame (present == false), s.damage is retired only when no
// newer SetDamage or overlapping Kept() call arrived for the next frame.
func (s *Surface) endFrameWithoutPresent(present bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if (s.chained || s.drawable != (ca.MetalDrawable{})) && s.pendingState == drawableFromLast {
		s.pendingState = drawableFresh
	}
	if present || !s.batchActive || (s.damageGen == s.batchDamageGen && !s.batchMultiKept) {
		s.damage, s.damaged = s.damage[:0], false
		s.damageGen++
	}
	if present {
		s.pendingKeptCalls = 0
	} else if s.frameUsedKept && s.pendingKeptCalls > 0 {
		s.pendingKeptCalls--
	}
	s.frameUsedKept = false
	s.batchDamage, s.batchDamaged = s.batchDamage[:0], false
	s.batchActive = false
	s.batchMultiKept = false
}

// discardPendingResources releases any acquired-but-unpresented drawable or swap-chain slot
// owned by s without touching Graphics encoder state. Callers must serialize against active
// frames via view.stateMu (either on the render thread or while dropping == true && !inFrame).
func (s *Surface) discardPendingResources() {
	if s.chained {
		if s.view.chain != nil {
			s.view.chain.discardDrawing()
		}
		s.chained = false
		s.drawableTex = mtl.Texture{}
		s.drawableTexW, s.drawableTexH = 0, 0
		s.cleared = false
	}
	if s.drawable != (ca.MetalDrawable{}) {
		s.drawable.Release()
		s.drawable = ca.MetalDrawable{}
		s.drawableTex = mtl.Texture{}
		s.drawableTexW, s.drawableTexH = 0, 0
		s.cleared = false
	}
}

func (s *Surface) invalidateDrawableTextureInRCEState() {
	if s.graphics == nil || s.drawableTex == (mtl.Texture{}) {
		return
	}
	for k, t := range s.graphics.rceState.textures {
		if t == s.drawableTex {
			s.graphics.rceState.textures[k] = mtl.Texture{}
		}
	}
}

// discardPending drops any acquired-but-unpresented drawable or swap-chain slot.
// Must run on the rendering thread.
func (s *Surface) discardPending() {
	if s.graphics != nil && s.graphics.lastDst != nil && s.graphics.lastDst.surface == s {
		s.graphics.flushRenderCommandEncoderIfNeeded()
	}
	s.invalidateDrawableTextureInRCEState()
	s.discardPendingResources()
	s.view.clearPendingDrawable()
	s.view.dropIfHidden(s.resetKeptAndDamage)
}

func (s *Surface) resetKeptAndDamage() {
	s.mu.Lock()
	s.forgetLastLocked()
	s.keep = false
	s.pendingKeptCalls = 0
	s.frameUsedKept = false
	s.pendingState = drawableFresh
	s.batchDamage, s.batchDamaged = s.batchDamage[:0], false
	if !s.batchActive || (s.damageGen == s.batchDamageGen && !s.batchMultiKept) {
		s.damage, s.damaged = s.damage[:0], false
		s.damageGen++
	}
	s.mu.Unlock()
}

func (s *Surface) forgetLastLocked() {
	s.lastDamage = nil
	if s.last != (mtl.Texture{}) {
		s.last.Release()
		s.last = mtl.Texture{}
	}
	s.lastW, s.lastH = 0, 0
}

// NewSurface makes a layer the layer of the NSView described by desc. NewSurface must be
// called on the main thread.
func (g *Graphics) NewSurface(desc graphicsdriver.SurfaceDescriptor) (graphicsdriver.Surface, error) {
	if desc.Kind != graphicsdriver.SurfaceKindNSView {
		return nil, fmt.Errorf("metal: NewSurface needs SurfaceKindNSView but got %s", desc.Kind)
	}
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	nsView := desc.NSView
	transparent := desc.Transparent
	s := &Surface{graphics: g, opaqueFlag: !transparent, appliedOpaque: !transparent}
	s.view.runOnMainThread = g.runOnMainThread
	if err := s.view.initialize(g.device, g.colorSpace); err != nil {
		s.view.release()
		return nil, err
	}
	if s.view.chain != nil {
		s.view.chain.setOpaqueInitial(!transparent)
	} else {
		s.view.ml.SetOpaque(!transparent)
	}
	s.view.setNSView(uintptr(nsView))
	g.surfacesMu.Lock()
	g.surfaces = append(g.surfaces, s)
	g.surfacesMu.Unlock()
	return s, nil
}

// Readable reports that the screen image can be a rendering source. The texture a frame draws
// into, the swap chain's or a drawable's (the layer is not framebuffer only), is sampled as any
// other, and Metal orders a draw that reads it after the passes that wrote it before.
func (s *Surface) Readable() bool { return true }

func (s *Surface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	g := s.graphics
	resized := s.view.drawableWidth != width || s.view.drawableHeight != height
	if resized {
		s.discardPending()
	}
	s.mu.Lock()
	if resized {
		s.forgetLastLocked()
		s.pendingState = drawableFresh
		s.pendingKeptCalls = 0
		s.frameUsedKept = false
		s.batchDamage, s.batchDamaged = s.batchDamage[:0], false
		if !s.batchActive || (s.damageGen == s.batchDamageGen && !s.batchMultiKept) {
			s.damage, s.damaged = s.damage[:0], false
			s.damageGen++
		}
	}
	s.keep = false
	s.mu.Unlock()
	s.view.setDrawableSize(width, height)
	i := &Image{
		graphics: g,
		surface:  s,
		width:    width,
		height:   height,
		screen:   true,
	}
	return i, nil
}

// FlipsY reports true: a drawable's rows go down from clip-space Y = 1.
func (s *Surface) FlipsY() bool { return true }

// SetWindowState tells the surface what its window is doing: whether the user is resizing it,
// whether it is in the fullscreen mode, and whether it is hidden. The next frame takes it. A
// window hidden keeps no drawable, nor the last frame presented: the next frame is drawn whole.
func (s *Surface) SetWindowState(liveResizing, fullscreen, hidden bool) {
	if hidden {
		s.resetKeptAndDamage()
	}
	s.view.setWindowState(liveResizing, fullscreen, hidden, s.discardPendingResources)
}

// SupportsUnderlay implements graphicsdriver.UnderlaySurface.
// Requires a main-thread runner so native view hooks never touch NSViews off the main thread.
func (s *Surface) SupportsUnderlay() bool {
	if s.view.runOnMainThread == nil {
		return false
	}
	if s.view.chain != nil {
		return s.view.chain.alive()
	}
	s.view.stateMu.Lock()
	alive := !s.view.released && s.view.ml != (ca.MetalLayer{})
	s.view.stateMu.Unlock()
	return alive && s.view.shouldPresentWithTransaction()
}

// SetOpaque implements graphicsdriver.UnderlaySurface.
func (s *Surface) SetOpaque(opaque bool) {
	var chainChanged bool
	if s.view.chain != nil {
		chainChanged = s.view.chain.setOpaque(opaque)
	}
	s.mu.Lock()
	changed := s.opaqueFlag != opaque || chainChanged
	s.opaqueFlag = opaque
	if changed {
		s.syncPresent = true
	}
	s.mu.Unlock()
}

// SyncNextPresent implements graphicsdriver.UnderlaySurface.
func (s *Surface) SyncNextPresent(fn func()) bool {
	if fn == nil || !s.SupportsUnderlay() {
		return false
	}
	s.mu.Lock()
	s.syncHooks = append(s.syncHooks, fn)
	s.syncPresent = true
	s.mu.Unlock()
	return true
}

func (s *Surface) takeSyncPresent() (bool, []func()) {
	s.mu.Lock()
	sync := s.syncPresent
	hooks := s.syncHooks
	s.syncPresent = false
	s.syncHooks = nil
	s.mu.Unlock()
	return sync, hooks
}

func (s *Surface) hasPendingMLOpaque() bool {
	s.view.stateMu.Lock()
	alive := !s.view.released && s.view.ml != (ca.MetalLayer{})
	s.view.stateMu.Unlock()
	if !alive {
		return false
	}
	s.mu.Lock()
	changed := s.appliedOpaque != s.opaqueFlag
	s.mu.Unlock()
	return changed
}

func (s *Surface) applyMLOpaqueIfChanged() bool {
	s.view.stateMu.Lock()
	ml := s.view.ml
	released := s.view.released
	s.view.stateMu.Unlock()
	if released || ml == (ca.MetalLayer{}) {
		return false
	}
	s.mu.Lock()
	want := s.opaqueFlag
	changed := s.appliedOpaque != want
	if changed {
		s.appliedOpaque = want
	}
	s.mu.Unlock()
	if !changed {
		return false
	}
	ml.SetOpaque(want)
	return true
}

func (s *Surface) hasPendingOpaque() bool {
	if s.view.chain != nil {
		return s.view.chain.hasPendingOpaque()
	}
	return s.hasPendingMLOpaque()
}

func (s *Surface) applyOpaqueInTransaction() bool {
	if s.view.chain != nil {
		return s.view.chain.applyOpaqueInTransaction()
	}
	return s.applyMLOpaqueIfChanged()
}

// runInCATransaction runs fn inside a Core Animation transaction with implicit actions disabled,
// pinning the OS thread and wrapping in a local NSAutoreleasePool. If fn returns true, it flushes
// the transaction immediately after commit.
func runInCATransaction(fn func() bool) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	cocoa.MsgSend0(objc.ID(class_CATransaction), sel_begin)
	shouldFlush := false
	defer func() {
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_commit)
		if shouldFlush {
			ca.FlushTransaction()
		}
	}()
	cocoa.MsgSend1(objc.ID(class_CATransaction), sel_setDisableActions, 1)
	shouldFlush = fn()
}

func (s *Surface) Dispose() {
	g := s.graphics
	if !s.view.beginRelease() {
		return
	}
	if g != nil && g.lastDst != nil && g.lastDst.surface == s {
		g.flushRenderCommandEncoderIfNeeded()
	}
	s.invalidateDrawableTextureInRCEState()
	s.discardPendingResources()
	s.mu.Lock()
	s.forgetLastLocked()
	s.keep = false
	s.pendingKeptCalls = 0
	s.frameUsedKept = false
	s.pendingState = drawableFresh
	s.damage, s.damaged = s.damage[:0], false
	s.damageGen++
	s.batchDamage, s.batchDamaged = s.batchDamage[:0], false
	s.batchActive = false
	s.batchMultiKept = false
	s.syncPresent = false
	s.syncHooks = nil
	s.mu.Unlock()
	s.view.releaseResources()
	g.surfacesMu.Lock()
	g.surfaces = slices.DeleteFunc(g.surfaces, func(t *Surface) bool { return t == s })
	g.surfacesMu.Unlock()
}

// texture returns the drawable's texture for the current frame, acquiring a drawable if needed.
// It returns a zero texture when no drawable is available.
func (s *Surface) texture() mtl.Texture {
	if s.drawableTex != (mtl.Texture{}) {
		w, h := s.drawableSize(s.drawableTex)
		if w != s.view.drawableWidth || h != s.view.drawableHeight {
			s.discardPending()
			s.mu.Lock()
			s.forgetLastLocked()
			s.pendingState = drawableFresh
			s.mu.Unlock()
		}
	}
	if c := s.view.chain; c != nil {
		if !s.chained {
			if !s.view.beginPendingDrawable() {
				return mtl.Texture{}
			}
			s.graphics.commitBeforeAcquire()
			s.view.waitForDisplayLinkOutputCallback()
			w, h := s.view.drawableWidth, s.view.drawableHeight
			tex, previous := c.acquire(w, h)
			if tex == (mtl.Texture{}) {
				s.view.clearPendingDrawable()
				s.view.dropIfHidden(s.resetKeptAndDamage)
				return mtl.Texture{}
			}
			s.chained, s.drawableTex = true, tex
			s.drawableTexW, s.drawableTexH = w, h
			s.cleared = s.startFrom(tex, previous)
			if err := s.graphics.gcBuffers(); err != nil {
				s.graphics.cbErr = errors.Join(s.graphics.cbErr, err)
			}
		}
		return s.drawableTex
	}
	if s.drawable == (ca.MetalDrawable{}) {
		if !s.view.beginPendingDrawable() {
			return mtl.Texture{}
		}
		s.graphics.commitBeforeAcquire()
		drawable := s.view.nextDrawable()
		if drawable == (ca.MetalDrawable{}) {
			s.view.clearPendingDrawable()
			s.view.dropIfHidden(s.resetKeptAndDamage)
			return mtl.Texture{}
		}
		// Keep the drawable alive across flushes that drain the autorelease pool without presenting (#3704).
		drawable.Retain()
		s.drawable = drawable
		s.drawableTex = drawable.Texture()
		if s.drawableTex != (mtl.Texture{}) {
			s.drawableTexW, s.drawableTexH = s.drawableTex.Width(), s.drawableTex.Height()
		} else {
			s.drawableTexW, s.drawableTexH = 0, 0
		}
		// A frame that starts from the last is not cleared.
		s.cleared = s.startFrom(s.drawableTex, false)
		// After nextDrawable, it is expected some command buffers are completed.
		if err := s.graphics.gcBuffers(); err != nil {
			s.graphics.cbErr = errors.Join(s.graphics.cbErr, err)
		}
	}
	return s.drawableTex
}

// commitBeforeAcquire commits the work encoded so far, the offscreen passes a frame draws before
// its screen, right before a surface takes the buffer the screen is drawn into: taking it can
// block, for the display link's next refresh and for the window server to let go of the buffer,
// and the GPU runs the committed work meanwhile. It is the one commit a frame makes per surface
// besides its end, a ReadPixels, and every maxEncodersPerCommandBuffer encoders: destination
// switches commit nothing.
func (g *Graphics) commitBeforeAcquire() {
	if g.cb == (mtl.CommandBuffer{}) {
		return
	}
	if err := g.flushCommandBufferIfNeeded(false); err != nil {
		g.cbErr = errors.Join(g.cbErr, err)
	}
}

func (g *Graphics) ColorSpace() color.ColorSpace {
	return g.colorSpace
}

func clearSurfacesBuf(buf []*Surface) []*Surface {
	clear(buf)
	return buf[:0]
}

func (g *Graphics) snapshotSurfaces() []*Surface {
	g.surfacesMu.Lock()
	defer g.surfacesMu.Unlock()
	if len(g.surfaces) == 0 {
		return nil
	}
	return append([]*Surface(nil), g.surfaces...)
}

func (g *Graphics) snapshotSurfacesInto(dst []*Surface) []*Surface {
	g.surfacesMu.Lock()
	n := len(g.surfaces)
	if cap(dst) < n {
		dst = make([]*Surface, n)
	} else {
		oldLen := len(dst)
		dst = dst[:n]
		if oldLen > n {
			clear(dst[n:oldLen])
		}
	}
	copy(dst, g.surfaces)
	g.surfacesMu.Unlock()
	return dst
}

func (g *Graphics) acquirePool() {
	if g.pool.ID != 0 {
		return
	}
	runtime.LockOSThread()
	g.pool = cocoa.NSAutoreleasePool_new()
	g.poolLocked = true
}

func (g *Graphics) releasePool() {
	if g.pool.ID != 0 {
		g.pool.Release()
		g.pool.ID = 0
	}
	if g.poolLocked {
		g.poolLocked = false
		runtime.UnlockOSThread()
	}
}

func (g *Graphics) Begin() error {
	// NSAutoreleasePool is OS-thread-local and required to release drawable correctly (#847).
	// Pin the OS thread for g.pool's lifetime so SingleThread/unlocked callers cannot migrate
	// threads before End()/Close() drains the pool.
	// https://developer.apple.com/library/archive/documentation/3DDrawing/Conceptual/MTLBestPracticesGuide/Drawables.html
	g.acquirePool()
	ok := false
	defer func() {
		if !ok {
			g.releasePool()
		}
	}()
	surfaces := g.snapshotSurfacesInto(g.surfacesBuf)
	for _, s := range surfaces {
		s.beginBatch()
		s.view.beginFrame()
		s.view.updatePresentationState()
	}
	g.surfacesBuf = clearSurfacesBuf(surfaces)
	ok = true
	return nil
}

func (g *Graphics) commandBufferStatus(cb mtl.CommandBuffer) mtl.CommandBufferStatus {
	if g.cbStatusFn != nil {
		return g.cbStatusFn(cb)
	}
	return cb.Status()
}

// commandBufferError reports that a committed command buffer completed with
// MTLCommandBufferStatusError. A GPU execution failure is terminal: IsDeviceLost reports true so
// graphicscommand latches device loss, matching the error classification of the Zig Metal backend.
type commandBufferError struct {
	err error
}

func (e *commandBufferError) Error() string {
	if e.err != nil {
		return "metal: command buffer execution failed: " + e.err.Error()
	}
	return "metal: command buffer execution failed"
}

func (e *commandBufferError) Unwrap() error { return e.err }

// IsDeviceLost implements the device-lost classification graphicscommand checks for.
func (e *commandBufferError) IsDeviceLost() bool { return true }

func (g *Graphics) commandBufferError(cb mtl.CommandBuffer) error {
	if cb == (mtl.CommandBuffer{}) || g.commandBufferStatus(cb) != mtl.CommandBufferStatusError {
		return nil
	}
	return &commandBufferError{err: cb.Error()}
}

func (g *Graphics) End(mode graphicsdriver.FlushMode) error {
	defer g.releasePool()

	surfaces := g.snapshotSurfacesInto(g.surfacesBuf)
	defer func() {
		g.surfacesBuf = clearSurfacesBuf(surfaces)
	}()
	priorErr := g.cbErr
	g.cbErr = nil
	flushErr := g.flushCommandBuffer(mode == graphicsdriver.FlushModePresent, surfaces)
	endOfFrame := mode != graphicsdriver.FlushModeIntermediate
	if endOfFrame {
		for _, s := range surfaces {
			if s.view.windowHidden.Load() && (s.chained || s.drawable != (ca.MetalDrawable{})) {
				s.discardPending()
			}
			s.endFrameWithoutPresent(mode == graphicsdriver.FlushModePresent)
		}
	} else {
		for _, s := range surfaces {
			s.endIntermediateBatch()
		}
	}
	for _, s := range surfaces {
		s.view.endFrameAndDropIfHidden(endOfFrame, s.discardPendingResources, s.resetKeptAndDamage)
	}
	g.vb = mtl.Buffer{}
	g.ib = mtl.Buffer{}
	g.qb = mtl.Buffer{}
	g.qbOffset = 0
	g.quadCount = 0
	g.inlineQuadCount = 0
	g.usingInlineQuads = false
	g.uploadBuffer = mtl.Buffer{}
	g.uploadOffset = 0
	g.gen++
	// Reclaim the resources for completed generations here, as a drawable is not always obtained.
	gcErr := g.gcBuffers()
	return errors.Join(priorErr, flushErr, gcErr)
}

// SetMainThreadRunner sets a function that runs the given function on the main thread synchronously.
//
// The runner must be able to run a function even while the main thread is blocked until the
// current frame ends, like during window resizing.
func (g *Graphics) SetMainThreadRunner(f func(func())) {
	g.runOnMainThread = f
	for _, s := range g.snapshotSurfaces() {
		s.view.runOnMainThread = f
	}
}

// frameResources are a generation's command buffers and the buffers its commands use.
type frameResources struct {
	gen     int64
	cbs     []mtl.CommandBuffer
	buffers []mtl.Buffer
}

// currentFrameResources returns the record of the current generation, adding one if needed.
func (g *Graphics) currentFrameResources() *frameResources {
	if n := len(g.inFlight); n > 0 && g.inFlight[n-1].gen == g.gen {
		return g.inFlight[n-1]
	}
	var r *frameResources
	if n := len(g.spareFrames); n > 0 {
		r = g.spareFrames[n-1]
		g.spareFrames[n-1] = nil
		g.spareFrames = g.spareFrames[:n-1]
	} else {
		r = &frameResources{}
	}
	r.gen = g.gen
	g.inFlight = append(g.inFlight, r)
	return r
}

func (g *Graphics) gcBuffers() error {
	var errs []error
	kept := g.inFlight[:0]
loop:
	for _, r := range g.inFlight {
		if r.gen == g.gen {
			kept = append(kept, r)
			continue
		}

		// Check if all command buffers for the generation have finished (completed or errored).
		for _, cb := range r.cbs {
			if g.commandBufferStatus(cb) < mtl.CommandBufferStatusCompleted {
				kept = append(kept, r)
				continue loop
			}
		}
		for i, cb := range r.cbs {
			if err := g.commandBufferError(cb); err != nil {
				errs = append(errs, err)
			}
			cb.Release()
			r.cbs[i] = mtl.CommandBuffer{}
		}
		r.cbs = r.cbs[:0]

		for i, b := range r.buffers {
			g.unusedBuffers.put(b, b.Length(), r.gen)
			r.buffers[i] = mtl.Buffer{}
		}
		r.buffers = r.buffers[:0]
		g.spareFrames = append(g.spareFrames, r)
	}
	clear(g.inFlight[len(kept):])
	g.inFlight = kept

	g.unusedBuffers.evict(g.gen, mtl.Buffer.Release)
	g.reclaimRetiredExternal()
	return errors.Join(errs...)
}

func (g *Graphics) ensureCommandBuffer() {
	if g.cb != (mtl.CommandBuffer{}) {
		return
	}
	g.cb = g.cq.CommandBuffer()
	g.encoders = 0
	r := g.currentFrameResources()
	r.cbs = append(r.cbs, g.cb)
	g.cb.Retain()
}

// maxEncodersPerCommandBuffer is how many encoders a command buffer begins before it is committed
// and another takes its place. A frame commits its command buffer at its end, but one that
// switches destinations or uploads tens of thousands of times would otherwise build a command
// buffer the GPU runs out of shared memory for.
const maxEncodersPerCommandBuffer = 512

// encoderCommandBuffer returns the command buffer the next encoder begins in, committing the
// current one first if it has begun maxEncodersPerCommandBuffer. No encoder may be open.
func (g *Graphics) encoderCommandBuffer() mtl.CommandBuffer {
	if g.cb != (mtl.CommandBuffer{}) && g.encoders >= maxEncodersPerCommandBuffer {
		if err := g.flushCommandBufferIfNeeded(false); err != nil {
			g.cbErr = errors.Join(g.cbErr, err)
		}
	}
	g.ensureCommandBuffer()
	g.encoders++
	return g.cb
}

func textureStorageMode(d mtl.Device) mtl.StorageMode {
	if d.HasUnifiedMemory {
		return mtl.StorageModeShared
	}
	return storageMode
}

func bufferResourceOptions(d mtl.Device) mtl.ResourceOptions {
	if d.HasUnifiedMemory {
		return mtl.ResourceStorageModeShared
	}
	return resourceStorageMode
}

func (g *Graphics) availableBuffer(length uintptr) mtl.Buffer {
	g.ensureCommandBuffer()

	newBuf, ok := g.unusedBuffers.get(length)
	if !ok {
		size := recent.NextPowerOf2(length)
		if size == 0 {
			return mtl.Buffer{}
		}
		newBuf = g.device.NewBufferWithLength(size, bufferResourceOptions(g.device))
		if newBuf == (mtl.Buffer{}) {
			return mtl.Buffer{}
		}
	}

	r := g.currentFrameResources()
	r.buffers = append(r.buffers, newBuf)
	return newBuf
}

func (g *Graphics) SetVertices(vertices []float32, indices []uint32) error {
	if len(vertices) == 0 || len(indices) == 0 {
		return nil
	}
	vbSize := unsafe.Sizeof(float32(0)) * uintptr(len(vertices))
	ibSize := unsafe.Sizeof(uint32(0)) * uintptr(len(indices))

	vb := g.availableBuffer(vbSize)
	if vb == (mtl.Buffer{}) {
		return fmt.Errorf("metal: NewBufferWithLength(%d) failed for vertices", vbSize)
	}
	g.vb = vb
	g.vb.CopyToContents(unsafe.Pointer(&vertices[0]), vbSize)

	ib := g.availableBuffer(ibSize)
	if ib == (mtl.Buffer{}) {
		return fmt.Errorf("metal: NewBufferWithLength(%d) failed for indices", ibSize)
	}
	g.ib = ib
	g.ib.CopyToContents(unsafe.Pointer(&indices[0]), ibSize)

	return nil
}

func (g *Graphics) SetQuadInstances(quads []graphics.QuadInstance) error {
	if len(quads) == 0 {
		g.qb = mtl.Buffer{}
		g.qbOffset = 0
		g.quadCount = 0
		g.inlineQuadCount = 0
		g.usingInlineQuads = false
		return nil
	}
	if len(quads) <= maxInlineQuads {
		copy(g.inlineQuads[:len(quads)], quads)
		g.inlineQuadCount = len(quads)
		g.quadCount = len(quads)
		g.usingInlineQuads = true
		g.inlineQuadsGen++
		g.qb = mtl.Buffer{}
		g.qbOffset = 0
		return nil
	}
	qbSize := uintptr(len(quads)) * graphics.QuadInstanceBytes
	buf, offset := g.uploadSpace(qbSize, uploadAlignment)
	if buf == (mtl.Buffer{}) {
		g.qb = mtl.Buffer{}
		g.qbOffset = 0
		g.quadCount = 0
		g.inlineQuadCount = 0
		g.usingInlineQuads = false
		return fmt.Errorf("metal: allocating quad instance buffer (%d bytes) failed", qbSize)
	}
	dstBuf := unsafe.Slice((*byte)(buf.Contents()), offset+qbSize)
	srcBuf := unsafe.Slice((*byte)(unsafe.Pointer(&quads[0])), qbSize)
	copy(dstBuf[offset:], srcBuf)
	buf.DidModifyRange(offset, qbSize)
	g.qb = buf
	g.qbOffset = offset
	g.quadCount = len(quads)
	g.inlineQuadCount = 0
	g.usingInlineQuads = false
	return nil
}

// drainSkippedUnderlay applies pending underlay opacity changes and drains SyncNextPresent
// hooks for surfaces that did not present a drawable on a FlushModePresent frame.
func (g *Graphics) drainSkippedUnderlay(surfaces []*Surface) {
	for _, s := range surfaces {
		syncP, hooks := s.takeSyncPresent()
		pendingOpaque := s.hasPendingOpaque()
		if !syncP && !pendingOpaque && len(hooks) == 0 {
			continue
		}
		if s.view.runOnMainThread != nil {
			s.view.runOnMainThread(func() {
				runInCATransaction(func() bool {
					applied := s.applyOpaqueInTransaction()
					for _, fn := range hooks {
						fn()
					}
					return applied || len(hooks) > 0
				})
			})
		} else if pendingOpaque {
			runInCATransaction(func() bool {
				return s.applyOpaqueInTransaction()
			})
		}
	}
}

func (g *Graphics) flushCommandBufferIfNeeded(present bool) error {
	if !present {
		return g.flushCommandBuffer(false, nil)
	}
	surfaces := g.snapshotSurfacesInto(g.presentSurfacesBuf)
	defer func() {
		g.presentSurfacesBuf = clearSurfacesBuf(surfaces)
	}()
	return g.flushCommandBuffer(true, surfaces)
}

func (g *Graphics) flushCommandBuffer(present bool, surfaces []*Surface) error {
	if g.cb == (mtl.CommandBuffer{}) {
		if g.rce != (mtl.RenderCommandEncoder{}) {
			panic("metal: render command encoder must be empty if command buffer is empty")
		}
		if !present {
			return nil
		}
		var hasPending bool
		for _, s := range surfaces {
			if s.chained || s.drawable != (ca.MetalDrawable{}) {
				hasPending = true
				break
			}
		}
		if !hasPending {
			g.drainSkippedUnderlay(surfaces)
			return nil
		}
		// An intermediate flush (e.g. ReadPixels) already committed the draws to the screen;
		// create a command buffer so the pending drawable/swap-buffer is still presented.
		g.ensureCommandBuffer()
	}

	g.flushRenderCommandEncoderIfNeeded()

	cb := g.cb
	withTransaction := g.withTxBuf[:0]
	nonTransaction := g.nonTxBuf[:0]
	chained := g.chainedBuf[:0]
	skipped := g.skippedBuf[:0]
	defer func() {
		g.withTxBuf = clearSurfacesBuf(withTransaction)
		g.nonTxBuf = clearSurfacesBuf(nonTransaction)
		g.chainedBuf = clearSurfacesBuf(chained)
		g.skippedBuf = clearSurfacesBuf(skipped)
	}()
	if present {
		for _, s := range surfaces {
			if s.chained {
				chained = append(chained, s)
				continue
			}
			if s.drawable == (ca.MetalDrawable{}) {
				skipped = append(skipped, s)
				continue
			}
			if s.view.shouldPresentWithTransaction() {
				// The drawable must be presented after the command buffer is committed and scheduled.
				withTransaction = append(withTransaction, s)
			} else {
				s.view.presentDrawable(cb, s.drawable)
				nonTransaction = append(nonTransaction, s)
			}
		}
	}

	cb.Commit()

	cbWaited := false
	for _, s := range withTransaction {
		syncP, hooks := s.takeSyncPresent()
		if (syncP || len(hooks) > 0 || s.view.liveResizing.Load() || s.hasPendingMLOpaque()) && s.view.runOnMainThread != nil {
			// Wait on the render thread so AppKit's main thread is never stalled on GPU execution.
			if !cbWaited {
				cb.WaitUntilCompleted()
				cbWaited = true
			}
			s.view.runOnMainThread(func() {
				runInCATransaction(func() bool {
					s.applyMLOpaqueIfChanged()
					s.drawable.Present()
					for _, fn := range hooks {
						fn()
					}
					return true
				})
			})
		} else {
			if s.view.runOnMainThread == nil {
				s.applyMLOpaqueIfChanged()
			}
			s.view.presentDrawableWithTransaction(cb, s.drawable)
		}
	}

	for _, s := range chained {
		syncP, hooks := s.takeSyncPresent()
		var onMainThread func(func())
		if s.view.liveResizing.Load() || syncP || len(hooks) > 0 || s.view.chain.hasPendingOpaque() {
			onMainThread = s.view.runOnMainThread
		}
		if onMainThread == nil {
			hooks = nil
		}
		s.view.chain.presentWithHooks(cb, onMainThread, hooks)
		s.presented(s.drawableTex)
		s.chained, s.drawableTex = false, mtl.Texture{}
		s.drawableTexW, s.drawableTexH = 0, 0
		s.view.clearPendingDrawable()
	}

	g.cb = mtl.CommandBuffer{}

	for _, s := range withTransaction {
		s.presented(s.drawableTex)
		s.drawable.Release()
		s.drawable, s.drawableTex = ca.MetalDrawable{}, mtl.Texture{}
		s.drawableTexW, s.drawableTexH = 0, 0
		s.view.clearPendingDrawable()
	}

	for _, s := range nonTransaction {
		// Non-transaction CAMetalLayer fallback: apply opacity changes and flush any hooks on
		// the main thread (or flush an explicit CATransaction on the render thread when no
		// main-thread runner is installed).
		syncP, hooks := s.takeSyncPresent()
		pendingOpaque := s.hasPendingMLOpaque()
		if s.view.runOnMainThread != nil && (syncP || pendingOpaque || len(hooks) > 0) {
			s.view.runOnMainThread(func() {
				runInCATransaction(func() bool {
					applied := s.applyMLOpaqueIfChanged()
					for _, fn := range hooks {
						fn()
					}
					return applied || len(hooks) > 0
				})
			})
		} else if pendingOpaque {
			runInCATransaction(func() bool {
				return s.applyMLOpaqueIfChanged()
			})
		}
		s.presented(s.drawableTex)
		s.drawable.Release()
		s.drawable, s.drawableTex = ca.MetalDrawable{}, mtl.Texture{}
		s.drawableTexW, s.drawableTexH = 0, 0
		s.view.clearPendingDrawable()
	}

	// Drain pending opacity/hooks ONLY for surfaces that skipped presenting on this frame so
	// re-entrant hooks queued during present are preserved for the next frame.
	if present && len(skipped) > 0 {
		g.drainSkippedUnderlay(skipped)
	}

	return g.commandBufferError(cb)
}

// SupportsPixelFormat reports PixelFormatA8 where a texture can have a swizzle: an R8Unorm texture
// sampled as RRRR.
func (g *Graphics) SupportsPixelFormat(format graphicsdriver.PixelFormat) bool {
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		return true
	case graphicsdriver.PixelFormatA8:
		return mtl.TextureSwizzleAvailable()
	}
	return false
}

// mtlPixelFormat returns the Metal pixel format of an offscreen image of format.
func mtlPixelFormat(format graphicsdriver.PixelFormat) mtl.PixelFormat {
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		return mtl.PixelFormatRGBA8UNorm
	case graphicsdriver.PixelFormatA8:
		return mtl.PixelFormatR8UNorm
	}
	panic(fmt.Sprintf("metal: unexpected pixel format %s", format))
}

func (g *Graphics) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, false)
}

func (g *Graphics) NewDepthImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, true)
}

func (g *Graphics) newImage(width, height int, format graphicsdriver.PixelFormat, withDepth bool) (graphicsdriver.Image, error) {
	graphicsdriver.CheckSize("metal", width, height, g.MaxImageSize())
	iw := graphics.InternalImageSize(width)
	ih := graphics.InternalImageSize(height)
	td := mtl.TextureDescriptor{
		TextureType: mtl.TextureType2D,
		PixelFormat: mtlPixelFormat(format),
		Width:       iw,
		Height:      ih,
		// Offscreen textures are written and read back by the GPU (see WritePixels and
		// ReadPixels), so Private storage lets Apple Silicon use lossless framebuffer
		// compression and avoids Managed shadow copies on discrete GPUs.
		StorageMode: mtl.StorageModePrivate,
		Usage:       mtl.TextureUsageShaderRead | mtl.TextureUsageRenderTarget,
	}
	if format == graphicsdriver.PixelFormatA8 {
		td.Usage |= mtl.TextureUsagePixelFormatView
	}
	t := g.device.NewTextureWithDescriptor(td)
	if t == (mtl.Texture{}) {
		return nil, fmt.Errorf("metal: NewTextureWithDescriptor(%dx%d, %s) failed", width, height, format)
	}
	i := &Image{
		graphics: g,
		width:    width,
		height:   height,
		format:   format,
		texture:  t,
	}
	if format == graphicsdriver.PixelFormatA8 {
		// The texture is rendered into, so a draw stores the red channel, and sampled through a
		// view swizzled RRRR: premultiplied white of the stored alpha. A render target cannot be
		// swizzled itself.
		i.sampled = t.NewTextureViewWithSwizzle(mtl.PixelFormatR8UNorm, mtl.TextureType2D, mtl.TextureSwizzleChannels{
			Red:   mtl.TextureSwizzleRed,
			Green: mtl.TextureSwizzleRed,
			Blue:  mtl.TextureSwizzleRed,
			Alpha: mtl.TextureSwizzleRed,
		})
		if i.sampled == (mtl.Texture{}) {
			t.Release()
			return nil, fmt.Errorf("metal: NewTextureViewWithSwizzle(%dx%d) failed", width, height)
		}
	}
	if withDepth {
		dtd := mtl.TextureDescriptor{
			TextureType: mtl.TextureType2D,
			PixelFormat: mtl.PixelFormatDepth32Float,
			Width:       iw,
			Height:      ih,
			StorageMode: mtl.StorageModePrivate,
			Usage:       mtl.TextureUsageRenderTarget,
		}
		dt := g.device.NewTextureWithDescriptor(dtd)
		if dt == (mtl.Texture{}) {
			if i.sampled != (mtl.Texture{}) {
				i.sampled.Release()
			}
			t.Release()
			return nil, fmt.Errorf("metal: NewTextureWithDescriptor(%dx%d, Depth32Float) failed", width, height)
		}
		i.depthTexture = dt
		i.hasDepth = true
		i.pendingDepthClear = true
		i.clearDepth = 1.0
	}
	return i, nil
}

func depthFuncToMetal(f graphicsdriver.DepthFunc) mtl.CompareFunction {
	switch f {
	case graphicsdriver.DepthNone, graphicsdriver.DepthAlways:
		return mtl.CompareFunctionAlways
	case graphicsdriver.DepthLess:
		return mtl.CompareFunctionLess
	case graphicsdriver.DepthLessEqual:
		return mtl.CompareFunctionLessEqual
	case graphicsdriver.DepthGreater:
		return mtl.CompareFunctionGreater
	case graphicsdriver.DepthGreaterEqual:
		return mtl.CompareFunctionGreaterEqual
	case graphicsdriver.DepthEqual:
		return mtl.CompareFunctionEqual
	default:
		panic(fmt.Sprintf("metal: invalid depth func: %d", f))
	}
}

func cullModeToMetal(c graphicsdriver.CullMode) mtl.CullMode {
	switch c {
	case graphicsdriver.CullNone:
		return mtl.CullModeNone
	case graphicsdriver.CullBack:
		return mtl.CullModeBack
	case graphicsdriver.CullFront:
		return mtl.CullModeFront
	default:
		panic(fmt.Sprintf("metal: invalid cull mode: %d", c))
	}
}

func (g *Graphics) depthStencilState(key depthStencilKey) (mtl.DepthStencilState, error) {
	if dss, ok := g.depthStencilStates[key]; ok {
		return dss, nil
	}
	dss := g.device.NewDepthStencilStateWithDescriptor(mtl.DepthStencilDescriptor{
		DepthCompareFunction: depthFuncToMetal(key.depthTest),
		DepthWriteEnabled:    key.depthWrite,
	})
	if dss == (mtl.DepthStencilState{}) {
		return mtl.DepthStencilState{}, fmt.Errorf("metal: device.NewDepthStencilStateWithDescriptor(%+v) failed", key)
	}
	if g.depthStencilStates == nil {
		g.depthStencilStates = map[depthStencilKey]mtl.DepthStencilState{}
	}
	g.depthStencilStates[key] = dss
	return dss, nil
}

const depthClearMSL = `#include <metal_stdlib>
using namespace metal;
vertex float4 ggfx_clear_depth_vs(uint vid [[vertex_id]], constant float& depth [[buffer(3)]]) {
	float2 pos = float2((vid == 1) ? 3.0 : -1.0, (vid == 2) ? 3.0 : -1.0);
	return float4(pos, depth, 1.0);
}
fragment void ggfx_clear_depth_fs() {}
`

func (g *Graphics) depthClearPipeline(pix mtl.PixelFormat) (mtl.RenderPipelineState, error) {
	if rps, ok := g.depthClearPipelines[pix]; ok {
		return rps, nil
	}
	if g.depthClearVS == (mtl.Function{}) {
		lib, err := g.device.NewLibraryWithSource(depthClearMSL, mtl.CompileOptions{})
		if err != nil {
			return mtl.RenderPipelineState{}, fmt.Errorf("metal: device.MakeLibrary for depth clear failed: %w", err)
		}
		vs, err := lib.NewFunctionWithName("ggfx_clear_depth_vs")
		if err != nil {
			lib.Release()
			return mtl.RenderPipelineState{}, fmt.Errorf("metal: lib.MakeFunction for depth clear vs failed: %w", err)
		}
		fs, err := lib.NewFunctionWithName("ggfx_clear_depth_fs")
		if err != nil {
			vs.Release()
			lib.Release()
			return mtl.RenderPipelineState{}, fmt.Errorf("metal: lib.MakeFunction for depth clear fs failed: %w", err)
		}
		g.depthClearLib = lib
		g.depthClearVS = vs
		g.depthClearFS = fs
	}
	rpld := mtl.RenderPipelineDescriptor{
		VertexFunction:             g.depthClearVS,
		FragmentFunction:           g.depthClearFS,
		DepthAttachmentPixelFormat: mtl.PixelFormatDepth32Float,
	}
	rpld.ColorAttachments[0].PixelFormat = pix
	rpld.ColorAttachments[0].BlendingEnabled = false
	rpld.ColorAttachments[0].WriteMask = mtl.ColorWriteMaskNone

	rps, err := g.device.NewRenderPipelineStateWithDescriptor(rpld)
	if err != nil {
		return mtl.RenderPipelineState{}, fmt.Errorf("metal: device.NewRenderPipelineStateWithDescriptor for depth clear failed: %w", err)
	}
	if g.depthClearPipelines == nil {
		g.depthClearPipelines = map[mtl.PixelFormat]mtl.RenderPipelineState{}
	}
	g.depthClearPipelines[pix] = rps
	return rps, nil
}

func (g *Graphics) clearDepthRegion(dst *Image, depth float32, region image.Rectangle) error {
	rps, err := g.depthClearPipeline(dst.colorPixelFormat())
	if err != nil {
		return err
	}
	dk := depthStencilKey{
		depthTest:  graphicsdriver.DepthAlways,
		depthWrite: true,
	}
	dss, err := g.depthStencilState(dk)
	if err != nil {
		return err
	}

	// A render pass has one destination; passes to other destinations share the command buffer.
	if g.lastDst != dst {
		g.flushRenderCommandEncoderIfNeeded()
	}
	g.lastDst = dst

	if g.rce == (mtl.RenderCommandEncoder{}) {
		var rpd mtl.RenderPassDescriptor
		t := dst.mtlTexture()
		if t == (mtl.Texture{}) {
			return nil
		}
		rpd.ColorAttachments[0].LoadAction = mtl.LoadActionLoad
		rpd.ColorAttachments[0].StoreAction = mtl.StoreActionStore
		rpd.ColorAttachments[0].Texture = t
		rpd.ColorAttachments[0].ClearColor = mtl.ClearColor{}

		rpd.DepthAttachment.Texture = dst.depthTexture
		rpd.DepthAttachment.StoreAction = mtl.StoreActionStore
		if dst.pendingDepthClear {
			rpd.DepthAttachment.LoadAction = mtl.LoadActionClear
			rpd.DepthAttachment.ClearDepth = float64(dst.clearDepth)
			dst.pendingDepthClear = false
		} else {
			rpd.DepthAttachment.LoadAction = mtl.LoadActionLoad
		}
		rpd.StencilAttachment = mtl.RenderPassStencilAttachment{}

		g.rce = g.renderCommandEncoder(rpd)
	}

	st := &g.rceState
	if w, h := dst.internalSize(); st.viewportWidth != w || st.viewportHeight != h {
		g.rce.SetViewport(mtl.Viewport{
			OriginX: 0,
			OriginY: 0,
			Width:   float64(w),
			Height:  float64(h),
			ZNear:   0,
			ZFar:    1,
		})
		st.viewportWidth, st.viewportHeight = w, h
	}
	if st.pipeline != rps {
		g.rce.SetRenderPipelineState(rps)
		st.pipeline = rps
	}
	if !st.dssSet || st.dssKey != dk {
		g.rce.SetDepthStencilState(dss)
		st.dssKey = dk
		st.dssSet = true
	}
	if !st.cullSet || st.cullMode != graphicsdriver.CullNone {
		g.rce.SetCullMode(mtl.CullModeNone)
		st.cullMode = graphicsdriver.CullNone
		st.cullSet = true
	}
	if !st.scissorSet || st.scissor != region {
		g.rce.SetScissorRect(mtl.ScissorRect{
			X:      region.Min.X,
			Y:      region.Min.Y,
			Width:  region.Dx(),
			Height: region.Dy(),
		})
		st.scissor = region
		st.scissorSet = true
	}
	g.rce.SetVertexBytes(unsafe.Pointer(&depth), unsafe.Sizeof(depth), 3)
	g.rce.DrawPrimitives(mtl.PrimitiveTypeTriangle, 0, 3)
	return nil
}

func blendFactorToMetalBlendFactor(c graphicsdriver.BlendFactor) mtl.BlendFactor {
	switch c {
	case graphicsdriver.BlendFactorZero:
		return mtl.BlendFactorZero
	case graphicsdriver.BlendFactorOne:
		return mtl.BlendFactorOne
	case graphicsdriver.BlendFactorSourceColor:
		return mtl.BlendFactorSourceColor
	case graphicsdriver.BlendFactorOneMinusSourceColor:
		return mtl.BlendFactorOneMinusSourceColor
	case graphicsdriver.BlendFactorSourceAlpha:
		return mtl.BlendFactorSourceAlpha
	case graphicsdriver.BlendFactorOneMinusSourceAlpha:
		return mtl.BlendFactorOneMinusSourceAlpha
	case graphicsdriver.BlendFactorDestinationColor:
		return mtl.BlendFactorDestinationColor
	case graphicsdriver.BlendFactorOneMinusDestinationColor:
		return mtl.BlendFactorOneMinusDestinationColor
	case graphicsdriver.BlendFactorDestinationAlpha:
		return mtl.BlendFactorDestinationAlpha
	case graphicsdriver.BlendFactorOneMinusDestinationAlpha:
		return mtl.BlendFactorOneMinusDestinationAlpha
	case graphicsdriver.BlendFactorSourceAlphaSaturated:
		return mtl.BlendFactorSourceAlphaSaturated
	default:
		panic(fmt.Sprintf("metal: invalid blend factor: %d", c))
	}
}

func blendOperationToMetalBlendOperation(o graphicsdriver.BlendOperation) mtl.BlendOperation {
	switch o {
	case graphicsdriver.BlendOperationAdd:
		return mtl.BlendOperationAdd
	case graphicsdriver.BlendOperationSubtract:
		return mtl.BlendOperationSubtract
	case graphicsdriver.BlendOperationReverseSubtract:
		return mtl.BlendOperationReverseSubtract
	case graphicsdriver.BlendOperationMin:
		return mtl.BlendOperationMin
	case graphicsdriver.BlendOperationMax:
		return mtl.BlendOperationMax
	default:
		panic(fmt.Sprintf("metal: invalid blend operation: %d", o))
	}
}

// maxCommandBuffersInFlight caps the command queue's command buffers (Apple's default is 64) to
// keep the per-queue command buffer pool tight. Making a command buffer blocks once this many are
// committed and not completed (a completed one frees its slot even while still retained), so the
// cap holds as long as a frame commits few: a frame commits once per surface when it takes the
// screen's buffer (commitBeforeAcquire), once at its end, once per ReadPixels (which waits for its
// own), and once every maxEncodersPerCommandBuffer encoders; switching destinations commits
// nothing. With one or two surfaces that is 2-3 command buffers a frame, and 16 holds the 2-3
// frames ggfx keeps in flight.
const maxCommandBuffersInFlight = 16

func (g *Graphics) Initialize() error {
	g.cq = g.device.NewCommandQueueWithMaxCommandBufferCount(maxCommandBuffersInFlight)
	g.reusableRenderPass = mtl.NewReusableRenderPassDescriptor()
	g.initExternalInfo()
	return nil
}

// waitAndDrainInFlight flushes any open encoder/command buffer, waits for all in-flight command
// buffers to complete on the GPU, checks for execution errors, and releases them along with their
// transient buffers. Must run on the render thread inside an autorelease pool.
func (g *Graphics) waitAndDrainInFlight() error {
	var errs []error
	if g.cbErr != nil {
		errs = append(errs, g.cbErr)
		g.cbErr = nil
	}
	if err := g.flushCommandBufferIfNeeded(false); err != nil {
		errs = append(errs, err)
	}
	g.vb = mtl.Buffer{}
	g.ib = mtl.Buffer{}
	g.qb = mtl.Buffer{}
	g.qbOffset = 0
	g.quadCount = 0
	g.inlineQuadCount = 0
	g.usingInlineQuads = false
	g.uploadBuffer = mtl.Buffer{}
	g.uploadOffset = 0
	g.gen++

	for i, r := range g.inFlight {
		for j, cb := range r.cbs {
			if g.commandBufferStatus(cb) < mtl.CommandBufferStatusCompleted {
				cb.WaitUntilCompleted()
			}
			if err := g.commandBufferError(cb); err != nil {
				errs = append(errs, err)
			}
			cb.Release()
			r.cbs[j] = mtl.CommandBuffer{}
		}
		r.cbs = nil
		for j, b := range r.buffers {
			b.Release()
			r.buffers[j] = mtl.Buffer{}
		}
		r.buffers = nil
		g.inFlight[i] = nil
	}
	g.inFlight = nil
	clear(g.spareFrames)
	g.spareFrames = nil
	return errors.Join(errs...)
}

// Trim waits for in-flight command buffers to complete and releases all idle pooled buffers.
// Must be called on the render thread outside a frame.
func (g *Graphics) Trim() error {
	if g.closed {
		return nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if g.pool.ID == 0 {
		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()
	}
	drainErr := g.waitAndDrainInFlight()
	g.reclaimRetiredExternal()
	g.unusedBuffers.clear(mtl.Buffer.Release)
	g.releaseReadbackBuffer()
	return drainErr
}

// Close flushes any open encoder/command buffer, waits for GPU completion, and releases all
// driver-owned Metal resources (except the process-wide default MTLDevice). Close is idempotent.
func (g *Graphics) Close() error {
	if g.closed {
		return nil
	}
	g.closed = true
	g.extClosed.Store(true)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if g.pool.ID == 0 {
		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()
	} else {
		defer g.releasePool()
	}

	drainErr := g.waitAndDrainInFlight()
	g.drainAllExternalOnClose()
	g.unusedBuffers.clear(mtl.Buffer.Release)
	g.releaseReadbackBuffer()

	for _, s := range g.snapshotSurfaces() {
		s.Dispose()
	}
	g.surfacesBuf = nil
	g.presentSurfacesBuf = nil
	g.withTxBuf = nil
	g.nonTxBuf = nil
	g.chainedBuf = nil
	g.skippedBuf = nil

	for k, vs := range g.vertexStages {
		if vs.fn != (mtl.Function{}) {
			vs.fn.Release()
		}
		if vs.lib != (mtl.Library{}) {
			vs.lib.Release()
		}
		delete(g.vertexStages, k)
	}
	g.vertexStages = nil

	for k, dss := range g.depthStencilStates {
		if dss != (mtl.DepthStencilState{}) {
			dss.Release()
		}
		delete(g.depthStencilStates, k)
	}
	g.depthStencilStates = nil

	for k, rps := range g.depthClearPipelines {
		if rps != (mtl.RenderPipelineState{}) {
			rps.Release()
		}
		delete(g.depthClearPipelines, k)
	}
	g.depthClearPipelines = nil

	if g.depthClearVS != (mtl.Function{}) {
		g.depthClearVS.Release()
		g.depthClearVS = mtl.Function{}
	}
	if g.depthClearFS != (mtl.Function{}) {
		g.depthClearFS.Release()
		g.depthClearFS = mtl.Function{}
	}
	if g.depthClearLib != (mtl.Library{}) {
		g.depthClearLib.Release()
		g.depthClearLib = mtl.Library{}
	}
	g.releaseTransfer()
	if !g.reusableRenderPass.IsZero() {
		g.reusableRenderPass.Release()
	}
	if g.cq != (mtl.CommandQueue{}) {
		g.cq.Release()
		g.cq = mtl.CommandQueue{}
	}
	return drainErr
}

func (g *Graphics) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            g.MaxImageSize(),
		FlipsY:                  g.FlipsY(),
		ClipSpaceDepthZeroToOne: g.ClipSpaceDepthZeroToOne(),
		NeedsClearingScreen:     g.NeedsClearingScreen(),
		SupportsA8:              g.SupportsPixelFormat(graphicsdriver.PixelFormatA8),
		Supports3D:              true,
		SupportsInstancedQuads:  true,
	}
}

func (g *Graphics) renderCommandEncoder(rpd mtl.RenderPassDescriptor) mtl.RenderCommandEncoder {
	if g.reusableRenderPass.IsZero() {
		g.reusableRenderPass = mtl.NewReusableRenderPassDescriptor()
	}
	return g.encoderCommandBuffer().RenderCommandEncoderWithReusableDescriptor(&g.reusableRenderPass, rpd)
}

func (g *Graphics) flushRenderCommandEncoderIfNeeded() {
	if g.rce == (mtl.RenderCommandEncoder{}) {
		return
	}
	g.rce.EndEncoding()
	g.rce = mtl.RenderCommandEncoder{}
	g.rceState = rceState{}
	g.lastDst = nil
}

// rceState is the state set on a render command encoder, so that draw sets only what changed.
// A new encoder has no textures bound, which the zero textures match.
type rceState struct {
	viewportWidth      int
	viewportHeight     int
	vertexBuffer       mtl.Buffer
	vertexBufferOffset uintptr
	inlineQuadsBound   bool
	inlineQuadsGen     uint64
	textures           [graphics.ShaderSrcImageCount]mtl.Texture
	pipeline           mtl.RenderPipelineState
	scissor            image.Rectangle
	scissorSet         bool
	dssKey             depthStencilKey
	dssSet             bool
	cullMode           graphicsdriver.CullMode
	cullSet            bool
	winding            mtl.Winding
	windingSet         bool

	// The uniform blocks last set, which a draw does not send again: the projection, all the
	// vertex function reads of the internal block (for 2D), or internal version (for 3D), and
	// the versions, shader identities and byte sizes of the fragment/vertex blocks, 0 when none is set.
	vertexInternalSet       bool
	vertexInternalVersion   uint64
	projection              [16]uint32
	fragmentInternalVersion uint64
	fragmentInternalShader  uint64
	userVersion             uint64
	userShader              uint64
	userBytes               uintptr
	userVertexBound         bool
}

// prepareDraw sets up the render command encoder and all pipeline/buffer/uniform/texture state
// shared between DrawTriangles (instanced == false) and DrawQuads (instanced == true).
// It returns (false, nil) when a required screen source or destination drawable is unavailable.
func (g *Graphics) prepareDraw(dst *Image, srcs [graphics.ShaderSrcImageCount]*Image, shader *Shader, uniforms []uint32, versions graphicsdriver.UniformVersions, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, instanced bool) (bool, error) {
	if dst.external {
		return false, fmt.Errorf("%w: cannot draw into an external image", ErrInvalidArgument)
	}
	if len(uniforms) < graphics.PreservedUniformDwordCount {
		return false, fmt.Errorf("metal: uniforms length %d < %d", len(uniforms), graphics.PreservedUniformDwordCount)
	}

	// A screen read as a source takes its texture before an encoder begins: acquiring it can
	// encode a copy of the last frame (see startFrom). Without a drawable there is nothing to read.
	var srcTextures [graphics.ShaderSrcImageCount]mtl.Texture
	for i, src := range srcs {
		if src == nil {
			continue
		}
		srcTextures[i] = src.sampledTexture()
		if src.screen {
			if srcTextures[i] == (mtl.Texture{}) {
				return false, nil
			}
			// If a non-kept screen is sampled before any draw targeted it, clear it first so it
			// reads as transparent black rather than undefined swap-buffer pixels.
			if !src.surface.cleared {
				g.flushRenderCommandEncoderIfNeeded()
				var rpd mtl.RenderPassDescriptor
				rpd.ColorAttachments[0].LoadAction = mtl.LoadActionClear
				rpd.ColorAttachments[0].StoreAction = mtl.StoreActionStore
				rpd.ColorAttachments[0].Texture = srcTextures[i]
				rpd.ColorAttachments[0].ClearColor = mtl.ClearColor{}
				rpd.DepthAttachment = mtl.RenderPassDepthAttachment{}
				rpd.StencilAttachment = mtl.RenderPassStencilAttachment{}
				rce := g.renderCommandEncoder(rpd)
				rce.EndEncoding()
				src.surface.cleared = true
			}
		}
	}

	// A render pass has one destination. Passes to other destinations, the screen's or offscreen
	// images', share the command buffer: switching destinations commits nothing. The work encoded
	// before a frame takes its screen's buffer is committed when it takes it (see
	// Surface.texture), and the rest when the frame ends.
	if g.lastDst != dst {
		g.flushRenderCommandEncoderIfNeeded()
	}
	g.lastDst = dst

	if g.rce == (mtl.RenderCommandEncoder{}) {
		var rpd mtl.RenderPassDescriptor
		t := dst.mtlTexture()
		if t == (mtl.Texture{}) {
			return false, nil
		}

		// Even though the destination pixels are not used, mtl.LoadActionDontCare might cause glitches
		// (#1019). Always using mtl.LoadActionLoad is safe. A drawable is cleared by its first pass
		// of the frame only; mtlTexture acquired it above, so the flag is current.
		rpd.ColorAttachments[0].LoadAction = mtl.LoadActionLoad
		if dst.screen && !dst.surface.cleared {
			rpd.ColorAttachments[0].LoadAction = mtl.LoadActionClear
			dst.surface.cleared = true
		}

		// The store action should always be 'store' even for the screen (#1700).
		rpd.ColorAttachments[0].StoreAction = mtl.StoreActionStore
		rpd.ColorAttachments[0].Texture = t
		rpd.ColorAttachments[0].ClearColor = mtl.ClearColor{}

		if dst.hasDepth {
			rpd.DepthAttachment.Texture = dst.depthTexture
			rpd.DepthAttachment.StoreAction = mtl.StoreActionStore
			if dst.pendingDepthClear {
				rpd.DepthAttachment.LoadAction = mtl.LoadActionClear
				rpd.DepthAttachment.ClearDepth = float64(dst.clearDepth)
				dst.pendingDepthClear = false
			} else {
				rpd.DepthAttachment.LoadAction = mtl.LoadActionLoad
			}
		} else {
			rpd.DepthAttachment = mtl.RenderPassDepthAttachment{}
		}
		rpd.StencilAttachment = mtl.RenderPassStencilAttachment{}

		g.rce = g.renderCommandEncoder(rpd)
	}

	st := &g.rceState
	if w, h := dst.internalSize(); st.viewportWidth != w || st.viewportHeight != h {
		g.rce.SetViewport(mtl.Viewport{
			OriginX: 0,
			OriginY: 0,
			Width:   float64(w),
			Height:  float64(h),
			ZNear:   0,
			ZFar:    1,
		})
		st.viewportWidth, st.viewportHeight = w, h
	}

	// Buffer 0 is shared across DrawTriangles (g.vb), buffered DrawQuads (g.qb+g.qbOffset),
	// and inline DrawQuads (SetVertexBytes). Track inline vs buffer + offset so they never alias.
	if instanced {
		if g.usingInlineQuads {
			if !st.inlineQuadsBound || st.inlineQuadsGen != g.inlineQuadsGen {
				byteLen := uintptr(g.inlineQuadCount) * graphics.QuadInstanceBytes
				g.rce.SetVertexBytes(unsafe.Pointer(&g.inlineQuads[0]), byteLen, graphicsdriver.MetalVertexBufferIndex)
				st.vertexBuffer = mtl.Buffer{}
				st.vertexBufferOffset = 0
				st.inlineQuadsBound = true
				st.inlineQuadsGen = g.inlineQuadsGen
			}
		} else {
			if st.inlineQuadsBound || st.vertexBuffer != g.qb || st.vertexBufferOffset != g.qbOffset {
				g.rce.SetVertexBuffer(g.qb, int(g.qbOffset), graphicsdriver.MetalVertexBufferIndex)
				st.vertexBuffer = g.qb
				st.vertexBufferOffset = g.qbOffset
				st.inlineQuadsBound = false
			}
		}
	} else {
		if st.inlineQuadsBound || st.vertexBuffer != g.vb || st.vertexBufferOffset != 0 {
			g.rce.SetVertexBuffer(g.vb, 0, graphicsdriver.MetalVertexBufferIndex)
			st.vertexBuffer = g.vb
			st.vertexBufferOffset = 0
			st.inlineQuadsBound = false
		}
	}

	// The internal uniform block comes first, then the user's block. Both are already laid out as
	// the shader expects, the projection flipped for Metal's framebuffer (see FlipsY), and are sent
	// as given: Metal copies the bytes at the call.
	//
	// naga declares a buffer argument only for a block the function reads: the 2D vertex function
	// takes the internal block alone (and reads only projection), a 3D vertex function may read
	// any part of the internal block as well as the user uniform block, and the fragment function
	// takes the internal block only when FragmentReadsInternalUniforms.
	internal := (*[graphics.PreservedUniformDwordCount]uint32)(uniforms)
	const p = graphics.ProjectionMatrixUniformDwordIndex
	const internalSize = unsafe.Sizeof(*internal)
	projection := [16]uint32(internal[p : p+16])
	needVertexInternal := !st.vertexInternalSet || st.projection != projection
	if shader.desc.Is3D && (versions.Internal == 0 || st.vertexInternalVersion != versions.Internal) {
		needVertexInternal = true
	}
	if needVertexInternal {
		g.rce.SetVertexBytes(unsafe.Pointer(internal), internalSize, graphicsdriver.MetalInternalUniformBufferIndex)
		st.vertexInternalSet = true
		st.vertexInternalVersion = versions.Internal
		st.projection = projection
	}
	if shader.desc.FragmentReadsInternalUniforms &&
		(versions.Internal == 0 || st.fragmentInternalVersion != versions.Internal || st.fragmentInternalShader != shader.id) {
		g.rce.SetFragmentBytes(unsafe.Pointer(internal), internalSize, graphicsdriver.MetalInternalUniformBufferIndex)
		st.fragmentInternalVersion = versions.Internal
		st.fragmentInternalShader = shader.id
	}
	if user := uniforms[graphics.PreservedUniformDwordCount:]; len(user) > 0 {
		nbytes := unsafe.Sizeof(user[0]) * uintptr(len(user))
		needVertexUser := shader.desc.VertexReadsUserUniforms
		if versions.User == 0 || st.userVersion != versions.User || st.userBytes != nbytes || st.userShader != shader.id || (needVertexUser && !st.userVertexBound) {
			if nbytes <= graphicsdriver.MetalMaxInlineUniformBytes {
				ptr := unsafe.Pointer(unsafe.SliceData(user))
				g.rce.SetFragmentBytes(ptr, nbytes, graphicsdriver.MetalUserUniformBufferIndex)
				if needVertexUser {
					g.rce.SetVertexBytes(ptr, nbytes, graphicsdriver.MetalUserUniformBufferIndex)
				}
			} else {
				buf, offset := g.uploadSpace(nbytes, uniformBufferAlignment)
				if buf == (mtl.Buffer{}) {
					return false, fmt.Errorf("metal: allocating uniform buffer (%d bytes) failed", nbytes)
				}
				dstBuf := unsafe.Slice((*byte)(buf.Contents()), offset+nbytes)
				srcBuf := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(user))), nbytes)
				copy(dstBuf[offset:], srcBuf)
				buf.DidModifyRange(offset, nbytes)
				g.rce.SetFragmentBuffer(buf, int(offset), graphicsdriver.MetalUserUniformBufferIndex)
				if needVertexUser {
					g.rce.SetVertexBuffer(buf, int(offset), graphicsdriver.MetalUserUniformBufferIndex)
				}
			}
			st.userVersion = versions.User
			st.userBytes = nbytes
			st.userShader = shader.id
			st.userVertexBound = needVertexUser
		}
	}

	for i, t := range srcTextures {
		if st.textures[i] != t {
			g.rce.SetFragmentTexture(t, i)
			st.textures[i] = t
		}
		if src := srcs[i]; src != nil && src.external {
			src.extResource.markUsed(g.gen)
		}
	}

	var (
		rps mtl.RenderPipelineState
		err error
	)
	if instanced {
		rps, err = shader.QuadRenderPipelineState(dst.colorPixelFormat(), dst.depthPixelFormat(), blend)
	} else {
		rps, err = shader.RenderPipelineState(dst.colorPixelFormat(), dst.depthPixelFormat(), blend)
	}
	if err != nil {
		return false, err
	}
	if st.pipeline != rps {
		g.rce.SetRenderPipelineState(rps)
		st.pipeline = rps
	}

	if dst.hasDepth {
		dk := depthStencilKey{
			depthTest:  renderState.DepthTest,
			depthWrite: renderState.DepthWrite,
		}
		if !st.dssSet || st.dssKey != dk {
			dss, err := g.depthStencilState(dk)
			if err != nil {
				return false, err
			}
			g.rce.SetDepthStencilState(dss)
			st.dssKey = dk
			st.dssSet = true
		}
	}
	winding := mtl.WindingClockwise
	if shader.desc.Is3D {
		winding = mtl.WindingCounterClockwise
	}
	if !st.windingSet || st.winding != winding {
		g.rce.SetFrontFacingWinding(winding)
		st.winding = winding
		st.windingSet = true
	}
	if !st.cullSet || st.cullMode != renderState.CullMode {
		g.rce.SetCullMode(cullModeToMetal(renderState.CullMode))
		st.cullMode = renderState.CullMode
		st.cullSet = true
	}

	return true, nil
}

func (g *Graphics) draw(dst *Image, dstRegions []graphicsdriver.DstRegion, srcs [graphics.ShaderSrcImageCount]*Image, indexOffset int, shader *Shader, uniforms []uint32, versions graphicsdriver.UniformVersions, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState) error {
	if dst.external {
		return fmt.Errorf("%w: cannot draw into an external image", ErrInvalidArgument)
	}
	var totalIndices int
	for _, r := range dstRegions {
		if r.IndexCount < 0 {
			return fmt.Errorf("metal: negative index count %d", r.IndexCount)
		}
		totalIndices += r.IndexCount
	}
	if totalIndices > 0 && (g.vb == (mtl.Buffer{}) || g.ib == (mtl.Buffer{})) {
		return fmt.Errorf("metal: DrawTriangles called with %d indices without vertex/index buffers set", totalIndices)
	}
	if totalIndices == 0 {
		return nil
	}

	ok, err := g.prepareDraw(dst, srcs, shader, uniforms, versions, blend, renderState, false)
	if err != nil || !ok {
		return err
	}

	st := &g.rceState
	for _, dstRegion := range dstRegions {
		if dstRegion.IndexCount == 0 {
			continue
		}
		if !st.scissorSet || st.scissor != dstRegion.Region {
			g.rce.SetScissorRect(mtl.ScissorRect{
				X:      dstRegion.Region.Min.X,
				Y:      dstRegion.Region.Min.Y,
				Width:  dstRegion.Region.Dx(),
				Height: dstRegion.Region.Dy(),
			})
			st.scissor = dstRegion.Region
			st.scissorSet = true
		}
		g.rce.DrawIndexedPrimitives(mtl.PrimitiveTypeTriangle, dstRegion.IndexCount, mtl.IndexTypeUInt32, g.ib, indexOffset*int(unsafe.Sizeof(uint32(0))))

		indexOffset += dstRegion.IndexCount
	}

	return nil
}

func (g *Graphics) drawQuads(dst *Image, dstRegions []graphicsdriver.QuadDstRegion, srcs [graphics.ShaderSrcImageCount]*Image, quadOffset int, shader *Shader, uniforms []uint32, versions graphicsdriver.UniformVersions, blend graphicsdriver.Blend) error {
	if dst.external {
		return fmt.Errorf("%w: cannot draw into an external image", ErrInvalidArgument)
	}
	if shader.desc.Is3D {
		return fmt.Errorf("metal: DrawQuads cannot be used with a 3D shader")
	}
	if quadOffset < 0 {
		return fmt.Errorf("metal: negative quad offset %d", quadOffset)
	}
	var totalQuads int
	for _, r := range dstRegions {
		if r.QuadCount < 0 {
			return fmt.Errorf("metal: negative quad count %d", r.QuadCount)
		}
		totalQuads += r.QuadCount
	}
	if totalQuads == 0 {
		return nil
	}
	if (!g.usingInlineQuads && g.qb == (mtl.Buffer{})) || (g.usingInlineQuads && g.inlineQuadCount == 0) {
		return fmt.Errorf("metal: DrawQuads called with %d quads without quad instances set", totalQuads)
	}
	if quadOffset > g.quadCount || totalQuads > g.quadCount-quadOffset {
		return fmt.Errorf("metal: DrawQuads range [%d, %d) exceeds uploaded quad count %d", quadOffset, quadOffset+totalQuads, g.quadCount)
	}

	ok, err := g.prepareDraw(dst, srcs, shader, uniforms, versions, blend, graphicsdriver.RenderState{}, true)
	if err != nil || !ok {
		return err
	}

	st := &g.rceState
	iw, ih := dst.internalSize()
	vpBounds := image.Rect(0, 0, iw, ih)
	for _, dstRegion := range dstRegions {
		if dstRegion.QuadCount == 0 {
			continue
		}
		scissor := dstRegion.Region.Intersect(vpBounds)
		if !scissor.Empty() {
			if !st.scissorSet || st.scissor != scissor {
				g.rce.SetScissorRect(mtl.ScissorRect{
					X:      scissor.Min.X,
					Y:      scissor.Min.Y,
					Width:  scissor.Dx(),
					Height: scissor.Dy(),
				})
				st.scissor = scissor
				st.scissorSet = true
			}
			g.rce.DrawPrimitivesInstanced(mtl.PrimitiveTypeTriangleStrip, 0, 4, dstRegion.QuadCount, quadOffset)
		}
		quadOffset += dstRegion.QuadCount
	}

	return nil
}

func (g *Graphics) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if shader == nil {
		return fmt.Errorf("metal: shader is nil")
	}

	var srcImages [graphics.ShaderSrcImageCount]*Image
	for i, src := range srcs {
		if src != nil {
			srcImages[i] = src.(*Image)
		}
	}

	return g.draw(dst.(*Image), dstRegions, srcImages, indexOffset, shader.(*Shader), uniforms, versions, blend, renderState)
}

func (g *Graphics) DrawQuads(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.QuadDstRegion, quadOffset int, blend graphicsdriver.Blend, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if shader == nil {
		return fmt.Errorf("metal: shader is nil")
	}

	var srcImages [graphics.ShaderSrcImageCount]*Image
	for i, src := range srcs {
		if src != nil {
			srcImages[i] = src.(*Image)
		}
	}

	return g.drawQuads(dst.(*Image), dstRegions, srcImages, quadOffset, shader.(*Shader), uniforms, versions, blend)
}

// FlipsY reports true: a texture's rows go down from clip-space Y = 1.
func (g *Graphics) FlipsY() bool {
	return true
}

// ClipSpaceDepthZeroToOne reports true: Metal clip-space Z is [0, 1].
func (g *Graphics) ClipSpaceDepthZeroToOne() bool {
	return true
}

func (g *Graphics) NeedsClearingScreen() bool {
	return false
}

func (g *Graphics) MaxImageSize() int {
	if g.maxImageSize != 0 {
		return g.maxImageSize
	}

	d := g.device

	// supportsFamily is available as of macOS 10.15+ and iOS 13.0+.
	// https://developer.apple.com/documentation/metal/mtldevice/3143473-supportsfamily
	if d.RespondsToSelector(sel_supportsFamily) {
		// https://developer.apple.com/metal/Metal-Feature-Set-Tables.pdf
		g.maxImageSize = 8192
		switch {
		case d.SupportsFamily(mtl.GPUFamilyApple3):
			g.maxImageSize = 16384
		case d.SupportsFamily(mtl.GPUFamilyMac2):
			g.maxImageSize = 16384
		}
		return g.maxImageSize
	}

	// supportsFeatureSet is deprecated but some old macOS/iOS versions support only this (#2553).
	switch {
	case d.SupportsFeatureSet(mtl.FeatureSet_iOS_GPUFamily5_v1):
		g.maxImageSize = 16384
	case d.SupportsFeatureSet(mtl.FeatureSet_iOS_GPUFamily4_v1):
		g.maxImageSize = 16384
	case d.SupportsFeatureSet(mtl.FeatureSet_iOS_GPUFamily3_v1):
		g.maxImageSize = 16384
	case d.SupportsFeatureSet(mtl.FeatureSet_iOS_GPUFamily2_v2):
		g.maxImageSize = 8192
	case d.SupportsFeatureSet(mtl.FeatureSet_iOS_GPUFamily2_v1):
		g.maxImageSize = 4096
	case d.SupportsFeatureSet(mtl.FeatureSet_iOS_GPUFamily1_v2):
		g.maxImageSize = 8192
	case d.SupportsFeatureSet(mtl.FeatureSet_iOS_GPUFamily1_v1):
		g.maxImageSize = 4096
	case d.SupportsFeatureSet(mtl.FeatureSet_tvOS_GPUFamily2_v1):
		g.maxImageSize = 16384
	case d.SupportsFeatureSet(mtl.FeatureSet_tvOS_GPUFamily1_v1):
		g.maxImageSize = 8192
	case d.SupportsFeatureSet(mtl.FeatureSet_macOS_GPUFamily1_v1):
		g.maxImageSize = 16384
	default:
		panic("metal: there is no supported feature set")
	}
	return g.maxImageSize
}

func (g *Graphics) NewShader(desc *graphicsdriver.ShaderDescriptor) (graphicsdriver.Shader, error) {
	s, err := newShader(g, g.device, desc)
	if err != nil {
		return nil, err
	}
	return s, nil
}

type Image struct {
	graphics *Graphics
	width    int
	height   int
	screen   bool
	surface  *Surface // non-nil iff screen
	format   graphicsdriver.PixelFormat
	texture  mtl.Texture
	// sampled is the view of texture that shaders sample, for an A8 image; zero for the others,
	// which are sampled as texture.
	sampled mtl.Texture

	// depthTexture is the 32-bit float depth attachment when hasDepth is true.
	depthTexture      mtl.Texture
	hasDepth          bool
	pendingDepthClear bool
	clearDepth        float32

	// External IOSurface image state (read-only, non-atlased, exact width/height). extResource
	// is the backing, which the two images of an NV12 surface share and which records the use
	// of its textures. extNV12Plane tells one of those two: texture is then the R8 texture of
	// the Y plane or the RG8 texture of the chroma plane, which only a shader makes pixels of.
	external       bool
	extResource    *externalResource
	extNV12Plane   bool
	extSwapRB      bool
	extForceOpaque bool
}

func (i *Image) colorPixelFormat() mtl.PixelFormat {
	if i.screen {
		return i.surface.view.colorPixelFormat()
	}
	return mtlPixelFormat(i.format)
}

func (i *Image) depthPixelFormat() mtl.PixelFormat {
	if i.hasDepth {
		return mtl.PixelFormatDepth32Float
	}
	return 0
}

func (i *Image) ClearDepth(depth float32, region image.Rectangle) error {
	if !i.hasDepth || i.texture == (mtl.Texture{}) {
		return nil
	}
	iw, ih := i.internalSize()
	region = region.Intersect(image.Rect(0, 0, iw, ih))
	if region.Empty() {
		return nil
	}
	if image.Rect(0, 0, i.width, i.height).In(region) {
		if i.graphics.lastDst == i {
			i.graphics.flushRenderCommandEncoderIfNeeded()
		}
		i.pendingDepthClear = true
		i.clearDepth = depth
		return nil
	}
	return i.graphics.clearDepthRegion(i, depth, region)
}

func (i *Image) internalSize() (int, int) {
	if i.screen || i.external {
		return i.width, i.height
	}
	return graphics.InternalImageSize(i.width), graphics.InternalImageSize(i.height)
}

func (i *Image) Dispose() {
	if i.external {
		i.disposeExternal()
		return
	}
	g := i.graphics
	if g != nil && g.lastDst == i {
		g.flushRenderCommandEncoderIfNeeded()
		g.lastDst = nil
	}
	if i.screen && i.surface != nil {
		// Disposing a screen image (e.g., on resize, even if the next frame never draws)
		// retires any pending drawable and invalidates last so Kept() cannot report kept for
		// the old size.
		i.surface.discardPending()
		i.surface.resetKeptAndDamage()
		i.surface = nil
	}
	if g != nil {
		for k, t := range g.rceState.textures {
			if (i.texture != (mtl.Texture{}) && t == i.texture) || (i.sampled != (mtl.Texture{}) && t == i.sampled) {
				g.rceState.textures[k] = mtl.Texture{}
			}
		}
	}
	if i.sampled != (mtl.Texture{}) {
		i.sampled.Release()
		i.sampled = mtl.Texture{}
	}
	if i.depthTexture != (mtl.Texture{}) {
		i.depthTexture.Release()
		i.depthTexture = mtl.Texture{}
	}
	if i.texture != (mtl.Texture{}) {
		i.texture.Release()
		i.texture = mtl.Texture{}
	}
	i.hasDepth = false
	i.pendingDepthClear = false
}

func (i *Image) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	if i.screen {
		return fmt.Errorf("metal: ReadPixels cannot be called on the screen")
	}
	if i.extNV12Plane {
		// A plane holds Y or CbCr samples, not the RGBA8 pixels the image's format tells of.
		return fmt.Errorf("metal: ReadPixels cannot be called on a plane of an NV12 external image: %w", errors.ErrUnsupported)
	}
	if i.texture == (mtl.Texture{}) {
		return fmt.Errorf("metal: ReadPixels on a disposed image")
	}
	g := i.graphics

	// With unified memory a render pass copies each region into a linear texture over the
	// readback buffer rather than a blit (see transfer_darwin.go); such a texture's rows and
	// offset are aligned as the device asks.
	byRenderPass := g.device.HasUnifiedMemory && !g.forceBlitReadbackForTest
	readbackSrc := i.texture
	readbackFmt := i.texture.PixelFormat()
	if i.external {
		readbackSrc = i.sampledTexture()
		readbackFmt = mtl.PixelFormatRGBA8UNorm
	}
	align := uintptr(uploadAlignment)
	if byRenderPass {
		align = max(align, uintptr(g.device.MinimumLinearTextureAlignmentForPixelFormat(readbackFmt)))
	}
	bpp := i.format.BytesPerPixel()
	var totalLen uintptr
	for _, arg := range args {
		if got, want := len(arg.Pixels), bpp*arg.Region.Dx()*arg.Region.Dy(); got != want {
			return fmt.Errorf("metal: len(buf) must be %d but %d at ReadPixels", want, got)
		}
		if arg.Region.Empty() {
			continue
		}
		totalLen += alignUp(alignUp(uintptr(bpp*arg.Region.Dx()), align)*uintptr(arg.Region.Dy()), align)
	}

	var errs []error
	if g.cbErr != nil {
		errs = append(errs, g.cbErr)
		g.cbErr = nil
	}

	// The copies into the readback buffer close the current command buffer, after the work
	// encoded before it, rather than taking one of their own.
	var buf mtl.Buffer
	if totalLen > 0 {
		buf = g.readbackSpace(totalLen)
		if buf == (mtl.Buffer{}) {
			errs = append(errs, fmt.Errorf("metal: NewBufferWithLength(%d) failed at ReadPixels", totalLen))
		}
	}
	if buf != (mtl.Buffer{}) {
		g.flushRenderCommandEncoderIfNeeded()
		if byRenderPass {
			err := g.encodeReadback(readbackSrc, readbackFmt, buf, align, bpp, args)
			if i.external {
				i.extResource.markUsed(g.gen)
			}
			if err != nil {
				errs = append(errs, err)
				buf = mtl.Buffer{}
			}
		} else {
			g.encodeBlitReadback(i.texture, buf, align, bpp, args)
			if i.external {
				i.extResource.markUsed(g.gen)
			}
		}
	}
	if err := g.flushCommandBufferIfNeeded(false); err != nil {
		errs = append(errs, err)
	}
	if g.cb != (mtl.CommandBuffer{}) {
		panic("metal: command buffer must be empty at ReadPixels")
	}

	// Every command buffer committed so far, the copies' last, completes before the pixels are
	// read.
	for _, r := range g.inFlight {
		for _, cb := range r.cbs {
			if g.commandBufferStatus(cb) < mtl.CommandBufferStatusCompleted {
				cb.WaitUntilCompleted()
			}
			if err := g.commandBufferError(cb); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := errors.Join(errs...); err != nil || buf == (mtl.Buffer{}) {
		return err
	}

	src := unsafe.Slice((*byte)(buf.Contents()), totalLen)
	var o uintptr
	for _, arg := range args {
		if arg.Region.Empty() {
			continue
		}
		n := uintptr(bpp * arg.Region.Dx())
		bpr := alignUp(n, align)
		for y := range uintptr(arg.Region.Dy()) {
			copy(arg.Pixels[y*n:(y+1)*n], src[o+y*bpr:])
		}
		if i.external && !byRenderPass {
			graphicsdriver.FixupExternalReadbackRGBA(arg.Pixels, arg.Region.Dx(), arg.Region.Dy(), 0, i.extSwapRB, i.extForceOpaque)
		}
		o += alignUp(bpr*uintptr(arg.Region.Dy()), align)
	}
	return nil
}

// encodeBlitReadback encodes blits of the regions of args from src into buf, laid out as
// ReadPixels reads them. No encoder may be open.
func (g *Graphics) encodeBlitReadback(src mtl.Texture, buf mtl.Buffer, align uintptr, bpp int, args []graphicsdriver.PixelsArgs) {
	bce := g.encoderCommandBuffer().BlitCommandEncoder()
	var o uintptr
	for _, arg := range args {
		if arg.Region.Empty() {
			continue
		}
		dx, dy := arg.Region.Dx(), arg.Region.Dy()
		bpr := alignUp(uintptr(bpp*dx), align)
		bce.CopyFromTextureToBuffer(
			src,
			0,
			0,
			mtl.Origin{X: arg.Region.Min.X, Y: arg.Region.Min.Y},
			mtl.Size{Width: dx, Height: dy, Depth: 1},
			buf,
			int(o),
			int(bpr),
			0,
		)
		o += alignUp(bpr*uintptr(dy), align)
	}
	bce.EndEncoding()
}

// minReadbackBufferBytes is the least the readback buffer holds, so that small reads share one.
const minReadbackBufferBytes = 64 << 10

// readbackSpace returns the shared buffer ReadPixels copies length bytes into, reusing the one
// of the last read when it is large enough. A ReadPixels waits for its copies to complete before
// it returns, so the buffer is free again by the next. Its capacity follows the recent peak of
// reads (see recent.Peak.Capacity), so a rare large read gives its room back, and Trim and Close
// release it.
func (g *Graphics) readbackSpace(length uintptr) mtl.Buffer {
	capacity := 0
	if g.readbackBuffer != (mtl.Buffer{}) {
		capacity = int(g.readbackBuffer.Length())
	}
	want := g.readbackPeak.Capacity(capacity, int(length), minReadbackBufferBytes)
	if g.readbackBuffer != (mtl.Buffer{}) && want == capacity {
		return g.readbackBuffer
	}
	g.releaseReadbackBuffer()
	g.readbackBuffer = g.device.NewBufferWithLength(uintptr(want), mtl.ResourceStorageModeShared)
	return g.readbackBuffer
}

// releaseReadbackBuffer releases the readback buffer, if any. No command buffer may be copying
// into it.
func (g *Graphics) releaseReadbackBuffer() {
	if g.readbackBuffer != (mtl.Buffer{}) {
		g.readbackBuffer.Release()
		g.readbackBuffer = mtl.Buffer{}
	}
}

func (i *Image) WritePixels(args []graphicsdriver.PixelsArgs) error {
	if i.external {
		return fmt.Errorf("%w: WritePixels cannot be called on an external image", ErrInvalidArgument)
	}
	if i.screen {
		return fmt.Errorf("metal: WritePixels cannot be called on the screen")
	}
	if i.texture == (mtl.Texture{}) {
		return fmt.Errorf("metal: WritePixels on a disposed image")
	}
	g := i.graphics

	bpp := i.format.BytesPerPixel()
	var length uintptr
	for _, a := range args {
		if got, want := len(a.Pixels), bpp*a.Region.Dx()*a.Region.Dy(); got != want {
			return fmt.Errorf("metal: len(pixels) must be %d but %d at WritePixels", want, got)
		}
		length += alignUploadOffset(uintptr(len(a.Pixels)))
	}
	if length == 0 {
		return nil
	}

	g.flushRenderCommandEncoderIfNeeded()

	// Stage the pixels in a buffer, rows tightly packed, and draw them into the texture with a
	// render pass, which orders with draws as a blit would without the blit's cost in memory (see
	// transfer_darwin.go). Writing to the texture with ReplaceRegion instead would sync the pixel
	// data between CPU and GPU on the existing texture, which is inefficient (#1418). The buffer is
	// not reused until the frame's command buffers complete.
	buf, offset := g.uploadSpace(length, uploadAlignment)
	if buf == (mtl.Buffer{}) {
		return fmt.Errorf("metal: allocating staging buffer (%d bytes) failed", length)
	}
	contents := unsafe.Slice((*byte)(buf.Contents()), offset+length)
	o := offset
	for _, a := range args {
		copy(contents[o:], a.Pixels)
		o += alignUploadOffset(uintptr(len(a.Pixels)))
	}
	buf.DidModifyRange(offset, length)

	return g.encodeUpload(i, buf, offset, args)
}

// uploadAlignment is the alignment of a pixel upload's offset in the staging buffer, a multiple
// of every pixel's size.
const uploadAlignment = 16

// uniformBufferAlignment is the minimum offset alignment for constant-address-space buffers on
// macOS GPUs (256 bytes on Intel and AMD; Apple Silicon accepts smaller).
const uniformBufferAlignment = 256

func alignUp(n, align uintptr) uintptr {
	return (n + align - 1) &^ (align - 1)
}

func alignUploadOffset(n uintptr) uintptr {
	return alignUp(n, uploadAlignment)
}

// minUploadBufferBytes is the least a staging buffer for uploads holds, so that the uploads of a
// batch share a few buffers.
const minUploadBufferBytes = 256 << 10

// uploadSpace returns a staging buffer and an align-aligned offset in it with length bytes free
// for uploads. The space belongs to the current generation: the buffer is reused only after the
// generation's command buffers complete.
func (g *Graphics) uploadSpace(length, align uintptr) (mtl.Buffer, uintptr) {
	if g.uploadBuffer != (mtl.Buffer{}) && g.uploadGen == g.gen {
		offset := alignUp(g.uploadOffset, align)
		if offset >= g.uploadOffset && offset+length >= offset && offset+length <= g.uploadBuffer.Length() {
			g.uploadOffset = offset + length
			g.ensureCommandBuffer()
			return g.uploadBuffer, offset
		}
	}
	// availableBuffer ties the buffer to the current generation.
	buf := g.availableBuffer(max(length, minUploadBufferBytes))
	if buf == (mtl.Buffer{}) {
		return mtl.Buffer{}, 0
	}
	g.uploadBuffer = buf
	g.uploadGen = g.gen
	g.uploadOffset = length
	return buf, 0
}

// sampledTexture returns the texture shaders sample the image as.
func (i *Image) sampledTexture() mtl.Texture {
	if i.sampled != (mtl.Texture{}) {
		return i.sampled
	}
	return i.mtlTexture()
}

func (i *Image) mtlTexture() mtl.Texture {
	if i.screen {
		return i.surface.texture()
	}
	return i.texture
}
