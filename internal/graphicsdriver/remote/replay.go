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

package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"slices"
	"sync"

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/shader"
)

// Default resource limits for a Replayer.
const (
	DefaultMaxImages            = 1024
	DefaultMaxPixels            = 128 << 20 // 128M logical backing pixels (~512 MiB of RGBA8)
	DefaultMaxShaders           = 256
	DefaultMaxShaderSourceBytes = 1 << 20              // 1 MiB total WGSL source across all live shaders
	DefaultMaxUploadBytes       = 4 * DefaultMaxPixels // 512 MiB pixel-write + synthetic-clear payload per two-epoch window
	DefaultMaxPipelines         = 1024
)

// Limits bounds the logical budget of resources one Replayer may let an app make the viewer hold
// or stage across a two-epoch retirement window. Any zero or negative field uses the corresponding
// DefaultMax* value.
//
// These limits are a logical budget, not a measured physical GPU or OS memory cap:
//   - MaxImages counts all live image IDs tracked by the Replayer (both offscreen images and
//     logical screen image IDs) plus disposed offscreen images awaiting retirement.
//   - MaxPixels counts the combined backing pixel area of all active screen targets (via
//     graphics.UnmanagedInternalImageSize in ScreenSize/ScreenSizes preflight and using the
//     actual Target.InternalWidth*Target.InternalHeight in Replay/ReplayMulti) plus live and
//     pending-retirement offscreen images.
//   - MaxShaders and MaxShaderSourceBytes count live shaders plus disposed shaders awaiting
//     retirement. MaxShaderSourceBytes (default 1 MiB) is the total across all live and
//     pending-retirement shaders combined, not a per-shader cap; there is no compile-time
//     deadline on shader compilation. Shader sources are additionally subject to the
//     untrusted-shader size limits documented in docs/shaders.md (enforced via
//     shader.CompileUntrusted).
//   - MaxPipelines counts distinct (shader, blend, destination pixel format) combinations drawn
//     with, as a logical bound on pipeline objects the app can cause the driver to build (not
//     measured driver pipeline memory); pipeline counts are released with the shader after
//     retirement.
//   - MaxUploadBytes caps aggregate payload bytes of explicit opWritePixels calls and synthetic
//     opNewImage clears across the active two-epoch retirement window. It does not measure
//     backend staging alignment/padding, vertex/index buffer uploads, or uniform uploads. With
//     the defaults, clearing and filling a single 8192×8192 RGBA8 image (2 × 256 MiB = 512 MiB)
//     uses the entire default upload allowance for two epochs; hosts expecting larger uploads
//     should size MaxUploadBytes accordingly.
//
// Callers MUST call (*Replayer).Retire once after each ended or presented host frame to credit
// resources disposed and upload payloads staged since the call before last (a two-flush delay).
// This approximates but does not prove backend GPU reclamation (for example, D3D12 frees a
// frame slot's deferred objects only when that slot comes round again, and Metal retains
// unfinished command-buffer generations until the GPU signals completion). Until Retire is
// called, disposed resources remain charged so a host that never calls Retire fails closed;
// Dispose releases all charges.
//
// In addition to these limits, a Replayer may lazily allocate at most one internal
// InternalImageSize(1)×InternalImageSize(1) (16×16) RGBA8 placeholder texture to bind for
// shader source slots left unbound by a draw. This fixed per-Replayer overhead is not
// counted against MaxImages, MaxPixels, or MaxUploadBytes so a stream at its configured cap
// does not fail merely for leaving a conditional source slot unbound; it is freed on Dispose.
type Limits struct {
	MaxImages            int
	MaxPixels            int64
	MaxShaders           int
	MaxShaderSourceBytes int
	// MaxUploadBytes bounds aggregate payload bytes of opWritePixels and synthetic opNewImage
	// clears across the active two-epoch window (excluding backend staging rounding, vertex/index
	// uploads, and uniform uploads).
	MaxUploadBytes int64
	// MaxPipelines bounds distinct (shader, blend, destination pixel format) combinations drawn
	// with across live and pending-retirement shaders.
	MaxPipelines int
}

// DefaultLimits returns the generous default resource limits for a Replayer.
func DefaultLimits() Limits {
	return Limits{
		MaxImages:            DefaultMaxImages,
		MaxPixels:            DefaultMaxPixels,
		MaxShaders:           DefaultMaxShaders,
		MaxShaderSourceBytes: DefaultMaxShaderSourceBytes,
		MaxUploadBytes:       DefaultMaxUploadBytes,
		MaxPipelines:         DefaultMaxPipelines,
	}
}

func resolveLimits(l Limits) Limits {
	d := DefaultLimits()
	if l.MaxImages > 0 {
		d.MaxImages = l.MaxImages
	}
	if l.MaxPixels > 0 {
		d.MaxPixels = l.MaxPixels
	}
	if l.MaxShaders > 0 {
		d.MaxShaders = l.MaxShaders
	}
	if l.MaxShaderSourceBytes > 0 {
		d.MaxShaderSourceBytes = l.MaxShaderSourceBytes
	}
	if l.MaxUploadBytes > 0 {
		d.MaxUploadBytes = l.MaxUploadBytes
	}
	if l.MaxPipelines > 0 {
		d.MaxPipelines = l.MaxPipelines
	}
	return d
}

// Target is the viewer's image that the app's screen draws go to: an offscreen image of the
// driver's whose top-left Width by Height pixels are the screen, and which draws at its internal
// size.
type Target struct {
	Image                         graphicsdriver.Image
	Width, Height                 int
	InternalWidth, InternalHeight int
}

// Result is what a single-surface batch did.
type Result struct {
	// Presented reports that the batch ended with a present of the screen.
	Presented bool
	// Damage is what the present changed, in the screen's pixels; nil is all of it.
	Damage []image.Rectangle
	// Draws counts the draw calls the batch made.
	Draws int
}

// SurfacePresent describes one surface presented by a multi-surface batch.
type SurfacePresent struct {
	SurfaceID uint32
	// Damage is what the present changed, in the surface's pixels; nil is all of it.
	Damage []image.Rectangle
}

// MultiResult is what a multi-surface batch did.
type MultiResult struct {
	// Presents lists every surface that ended with an opPresent in this batch.
	Presents []SurfacePresent
	// Disposed lists every surface disposed by opDisposeSurface in this batch.
	Disposed []uint32
	// Draws counts the draw calls the batch made across all targets.
	Draws int
}

type replayedSurface struct {
	activeScreenID uint32
	screenPixels   int64 // physical backing pixels of the active screen target for this surface
}

type replayedImage struct {
	img           graphicsdriver.Image // nil for a screen, which is its surface's replay target
	width, height int
	pixels        int64 // internal texture pixel count (0 for a screen)
	format        graphicsdriver.PixelFormat
	screen        bool
	surfaceID     uint32 // non-zero iff screen is true
}

// bounds returns the pixels of i a driver call may touch: those of its texture, which is of the
// image's internal size, but for the screen, which is the target's top-left width by height.
func (i *replayedImage) bounds() image.Rectangle {
	if i.screen {
		return image.Rect(0, 0, i.width, i.height)
	}
	return image.Rect(0, 0, graphics.InternalImageSize(i.width), graphics.InternalImageSize(i.height))
}

type pipelineKey struct {
	blend  graphicsdriver.Blend
	format graphicsdriver.PixelFormat
}

type replayedShader struct {
	shader          graphicsdriver.Shader
	program         *shader.Program
	seq             uint64
	sourceBytes     int
	usedTextures    uint8
	hasLastPipeline bool
	lastPipeline    pipelineKey
	pipelines       map[pipelineKey]struct{}
}

// retiredCharges holds resource charges from disposed resources and staged uploads accumulated
// during one retirement epoch.
type retiredCharges struct {
	images      int
	pixels      int64
	shaders     int
	shaderBytes int64
	pipelines   int
	uploadBytes int64
}

// Replayer runs one app's batches on the viewer's driver. Each app gets its own: the ids are the
// app's, and Dispose frees what one app made when it goes away. Replay, ReadPixels, and Dispose
// must still run on the render thread inside a command batch of the viewer's; Replayer serializes
// its internal state with a mutex so Retire (and inspection methods such as ScreenSize or Limits)
// may be called concurrently from another goroutine.
type Replayer struct {
	mu       sync.Mutex
	images   map[uint32]*replayedImage
	shaders  map[uint32]*replayedShader
	surfaces map[uint32]*replayedSurface
	emptyImg graphicsdriver.Image // lazily created 16x16 transparent image for unbound shader slots

	limits            Limits
	livePixels        int64 // backing pixels of live offscreen images
	totalScreenPixels int64 // sum of physical backing pixels across all active screen targets
	liveShaderBytes   int64
	livePipelines     int
	nextShaderSeq     uint64

	// Two-epoch retirement ring: curEpoch holds charges from disposed resources and staged uploads
	// since the last Retire call; prevEpoch holds charges from the epoch before that. Callers must
	// call Retire once after each ended/presented host frame to release prevEpoch.
	curEpoch  retiredCharges
	prevEpoch retiredCharges

	// Last uniform versions seen in the current Replay batch. Issuing a fresh driver-side version
	// whenever the (app version, shader, target surface) tuple changes prevents an untrusted stream
	// from aliasing uniform blocks across shaders or differently sized screens, or colliding with
	// the viewer's own versions.
	lastInternalApp     uint64
	lastInternalShader  uint64
	lastInternalSurface uint32 // 0 for offscreen, surfaceID for screen targets
	lastInternalDriver  uint64

	lastUserApp    uint64
	lastUserShader uint64
	lastUserDriver uint64

	// vertices and indices are the counts the last SetVertices gave, which draws are checked
	// against.
	vertices, indices int

	// Scratch slices reused across replayed commands to avoid per-draw allocations.
	regions     []graphicsdriver.DstRegion
	retargetBuf []uint32
	pixelsArgs  []graphicsdriver.PixelsArgs

	// Reusable per-batch multi-surface scratch map (cleared before ReplayBatch returns).
	batchSurfaces map[uint32]batchSurface

	// Bump-allocated index scratch arena for opSetVertices. Slices are disjoint within a batch
	// (an overflow allocates a fresh backing slice so earlier pinned slices remain intact) and
	// released via ReleaseBatchScratch after the viewer's Begin..End batch completes.
	indexArena          []uint32
	indexArenaUse       recent.Peak
	indexArenaBatchUsed int

	// Per-batch cached raw (pre-retarget) uniform blocks for wire Version 3 deduplication.
	// Reset at the start of every ReplayBatch and in Dispose.
	hasLastInternalUniform bool
	hasLastUserUniform     bool
	lastInternalUniform    [graphics.PreservedUniformDwordCount]uint32
	lastUserUniform        []uint32
	uniformScratch         []uint32
}

// NewReplayer returns the replayer of a new app with DefaultLimits.
func NewReplayer() *Replayer {
	return &Replayer{
		images:   map[uint32]*replayedImage{},
		shaders:  map[uint32]*replayedShader{},
		surfaces: map[uint32]*replayedSurface{},
		limits:   DefaultLimits(),
	}
}

// SetLimits sets the resource limits enforced on subsequent operations. Any zero or negative
// field uses the corresponding default limit.
func (r *Replayer) SetLimits(limits Limits) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.limits = resolveLimits(limits)
}

// Limits returns the resource limits currently enforced by r.
func (r *Replayer) Limits() Limits {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.limits
}

// Retire advances the retirement epoch by one host flush. Call it once after each ended or
// presented host frame: charges for resources disposed (images, pixels, shaders, shader source
// bytes, pipelines) and upload payloads staged since the call before last are credited after
// two host flushes. This two-flush window approximates but does not prove backend reclamation
// (for example, D3D12 frees a frame slot's deferred objects only when that slot comes round
// again, and Metal holds unfinished command-buffer generations). Until Retire is called,
// disposed resources remain charged against Limits so a host that never calls Retire fails
// closed; Dispose releases all charges.
//
// Retire is safe to call concurrently with Replay, ScreenSize, and Dispose on the same Replayer.
func (r *Replayer) Retire() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prevEpoch = r.curEpoch
	r.curEpoch = retiredCharges{}
}

func (r *Replayer) pendingImages() int   { return r.curEpoch.images + r.prevEpoch.images }
func (r *Replayer) pendingPixels() int64 { return r.curEpoch.pixels + r.prevEpoch.pixels }
func (r *Replayer) pendingShaders() int  { return r.curEpoch.shaders + r.prevEpoch.shaders }
func (r *Replayer) pendingShaderBytes() int64 {
	return r.curEpoch.shaderBytes + r.prevEpoch.shaderBytes
}
func (r *Replayer) pendingPipelines() int   { return r.curEpoch.pipelines + r.prevEpoch.pipelines }
func (r *Replayer) epochUploadBytes() int64 { return r.curEpoch.uploadBytes + r.prevEpoch.uploadBytes }

// internalSize64 rounds x up to a multiple of 16 in checked int64, matching
// graphics.InternalImageSize without risking 32-bit int overflow.
func internalSize64(x int64) (int64, bool) {
	const grain = 16
	if x <= 0 || x > math.MaxInt64-(grain-1) {
		return 0, false
	}
	return ((x + grain - 1) / grain) * grain, true
}

func checkedMul64(a, b int64) (int64, bool) {
	if a <= 0 || b <= 0 || a > math.MaxInt64/b {
		return 0, false
	}
	return a * b, true
}

func backingPixels64(w, h int) (int64, bool) {
	iw, ok := internalSize64(int64(w))
	if !ok {
		return 0, false
	}
	ih, ok := internalSize64(int64(h))
	if !ok {
		return 0, false
	}
	return checkedMul64(iw, ih)
}

// unmanagedScreenAxes64 computes the backing texture dimensions that the viewer allocates for
// an unmanaged w×h screen target via graphics.UnmanagedInternalImageSize, guarding against
// int overflow on 32-bit platforms before calling the helper.
func unmanagedScreenAxes64(w, h, maxImageSize int) (iw, ih int64, ok bool) {
	const maxSafeInput = math.MaxInt - 16
	if w <= 0 || h <= 0 || w > maxSafeInput || h > maxSafeInput || maxImageSize > maxSafeInput {
		return 0, 0, false
	}
	return int64(graphics.UnmanagedInternalImageSize(w, maxImageSize)),
		int64(graphics.UnmanagedInternalImageSize(h, maxImageSize)),
		true
}

func (r *Replayer) screenBackingPixels(w, h, maxImageSize int) (int64, error) {
	if maxImageSize > 0 && (w > maxImageSize || h > maxImageSize) {
		return 0, fmt.Errorf("remote: screen of %dx%d exceeds max image size %d", w, h, maxImageSize)
	}
	iw, ih, ok := unmanagedScreenAxes64(w, h, maxImageSize)
	if !ok {
		return 0, fmt.Errorf("remote: screen of %dx%d exceeds live pixel limit (%d)", w, h, r.limits.MaxPixels)
	}
	if maxImageSize > 0 && (iw > int64(maxImageSize) || ih > int64(maxImageSize)) {
		return 0, fmt.Errorf("remote: screen of %dx%d (%dx%d physical) exceeds max image size %d", w, h, iw, ih, maxImageSize)
	}
	pixels, ok := checkedMul64(iw, ih)
	if !ok {
		return 0, fmt.Errorf("remote: screen of %dx%d exceeds live pixel limit (%d)", w, h, r.limits.MaxPixels)
	}
	return pixels, nil
}

// ScreenSizes parses batch's header and screen trailer and validates every referenced screen's
// size as CheckScreens does. Callers should call this before allocating screen targets for
// ReplayMulti. It returns nil, nil when the batch references no screens.
func (r *Replayer) ScreenSizes(batch []byte, maxImageSize int) ([]ScreenDesc, error) {
	b, err := ParseBatch(batch)
	if err != nil {
		return nil, err
	}
	if err := r.CheckScreens(&b, maxImageSize); err != nil {
		return nil, err
	}
	return b.Screens(), nil
}

// CheckScreens validates every screen b references against maxImageSize (when > 0) and r's live
// pixel budget (together with r's live and pending-retirement offscreen images and untouched
// active screens, using graphics.UnmanagedInternalImageSize). Callers should call this before
// allocating screen targets for ReplayBatch.
func (r *Replayer) CheckScreens(b *Batch, maxImageSize int) error {
	screens := b.Screens()
	if len(screens) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	budget := r.limits.MaxPixels - r.livePixels - r.pendingPixels()
	// Subtract all existing charges for surfaces named in screens first so multi-surface
	// resizes are checked independently of SurfaceID order (e.g., surface 1 growing while
	// surface 2 shrinks).
	projected := r.totalScreenPixels
	for _, sd := range screens {
		if existing := r.surfaces[sd.SurfaceID]; existing != nil {
			projected -= existing.screenPixels
		}
	}
	for _, sd := range screens {
		px, err := r.screenBackingPixels(sd.Width, sd.Height, maxImageSize)
		if err != nil {
			return err
		}
		if projected > budget || px > budget-projected {
			return fmt.Errorf("remote: screen of %dx%d exceeds live pixel limit (%d)", sd.Width, sd.Height, r.limits.MaxPixels)
		}
		projected += px
	}
	return nil
}

// ScreenSize is the single-surface wrapper over ScreenSizes. It returns 0, 0, nil when the batch
// names no screen, and ErrMultiSurface when the batch references more than one surface.
func (r *Replayer) ScreenSize(batch []byte, maxImageSize int) (width, height int, err error) {
	screens, err := r.ScreenSizes(batch, maxImageSize)
	if err != nil {
		return 0, 0, err
	}
	if len(screens) == 0 {
		return 0, 0, nil
	}
	if len(screens) > 1 {
		return 0, 0, ErrMultiSurface
	}
	return screens[0].Width, screens[0].Height, nil
}

// Live returns how many images and shaders the app has on the viewer's side.
func (r *Replayer) Live() (images, shaders int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, i := range r.images {
		if !i.screen {
			images++
		}
	}
	return images, len(r.shaders)
}

func (r *Replayer) internalVersion(app, shaderSeq uint64, surfaceID uint32) uint64 {
	if r.lastInternalDriver == 0 || r.lastInternalApp != app || r.lastInternalShader != shaderSeq || r.lastInternalSurface != surfaceID {
		r.lastInternalApp = app
		r.lastInternalShader = shaderSeq
		r.lastInternalSurface = surfaceID
		r.lastInternalDriver = graphicsdriver.NewUniformVersion()
	}
	return r.lastInternalDriver
}

func (r *Replayer) userVersion(app, shaderSeq uint64) uint64 {
	if r.lastUserDriver == 0 || r.lastUserApp != app || r.lastUserShader != shaderSeq {
		r.lastUserApp = app
		r.lastUserShader = shaderSeq
		r.lastUserDriver = graphicsdriver.NewUniformVersion()
	}
	return r.lastUserDriver
}

// validateShaderGlobals checks that every global variable reachable in p's compacted IR conforms
// to the ggfx shader contract: handle-space globals must be texture_2d<f32> at prelude source
// texture bindings 0..p.TextureCount-1, uniform globals must be the internal or user uniform
// block, private globals must be unbound, and no other address space (storage, immediate, etc.)
// is permitted. It returns the bitmask of source texture slots referenced by the shader.
func validateShaderGlobals(p *shader.Program) (uint8, error) {
	if p == nil || p.Module == nil {
		return 0, errors.New("remote: compiled shader has no IR module")
	}
	var mask uint8
	var seenInternal, seenUser bool
	for i := range p.Module.GlobalVariables {
		g := &p.Module.GlobalVariables[i]
		switch g.Space {
		case ir.SpacePrivate:
			if g.Binding != nil {
				return 0, fmt.Errorf("remote: private shader global %q has resource binding", g.Name)
			}
		case ir.SpaceUniform:
			if g.Binding == nil {
				return 0, fmt.Errorf("remote: uniform shader global %q has no binding", g.Name)
			}
			switch *g.Binding {
			case shader.InternalUniformBinding:
				if seenInternal {
					return 0, fmt.Errorf("remote: duplicate internal uniform binding on %q", g.Name)
				}
				seenInternal = true
			case shader.UserUniformBinding:
				if seenUser {
					return 0, fmt.Errorf("remote: duplicate user uniform binding on %q", g.Name)
				}
				seenUser = true
			default:
				return 0, fmt.Errorf("remote: shader uniform %q has disallowed binding (%d,%d)", g.Name, g.Binding.Group, g.Binding.Binding)
			}
		case ir.SpaceHandle:
			if g.Binding == nil {
				return 0, fmt.Errorf("remote: handle shader global %q has no binding", g.Name)
			}
			slot := -1
			for k := range p.TextureCount {
				if k < graphics.ShaderSrcImageCount && *g.Binding == shader.TextureBinding(k) {
					slot = k
					break
				}
			}
			if slot < 0 {
				return 0, fmt.Errorf("remote: shader resource %q has disallowed binding (%d,%d)", g.Name, g.Binding.Group, g.Binding.Binding)
			}
			if mask&(1<<slot) != 0 {
				return 0, fmt.Errorf("remote: duplicate shader texture binding for slot %d", slot)
			}
			if int(g.Type) >= len(p.Module.Types) {
				return 0, fmt.Errorf("remote: shader resource %q has invalid type handle", g.Name)
			}
			imgType, ok := p.Module.Types[g.Type].Inner.(ir.ImageType)
			if !ok || imgType.Dim != ir.Dim2D || imgType.Arrayed || imgType.Multisampled ||
				imgType.Class != ir.ImageClassSampled || imgType.SampledKind != ir.ScalarFloat {
				return 0, fmt.Errorf("remote: shader resource %q at slot %d must be texture_2d<f32>", g.Name, slot)
			}
			mask |= 1 << slot
		default:
			return 0, fmt.Errorf("remote: shader global %q uses disallowed address space %d", g.Name, g.Space)
		}
	}
	return mask, nil
}

const minIndexArena = 4096 // 16 KiB of uint32 indices

// ReleaseBatchScratch resets and optionally resizes r's per-batch index scratch arena after the
// viewer's graphics command batch (Begin..End) has completed and unpinned all index slices.
func (r *Replayer) ReleaseBatchScratch() {
	r.mu.Lock()
	defer r.mu.Unlock()
	used := r.indexArenaBatchUsed
	r.indexArenaBatchUsed = 0
	if cap(r.indexArena) == 0 && used == 0 {
		return
	}
	want := r.indexArenaUse.Capacity(cap(r.indexArena), used, minIndexArena)
	if want != cap(r.indexArena) {
		r.indexArena = make([]uint32, 0, want)
	} else {
		r.indexArena = r.indexArena[:0]
	}
}

// Replay runs a single-surface batch on g. It returns ErrMultiSurface if batch references more
// than one surface.
func (r *Replayer) Replay(g graphicsdriver.Graphics, batch []byte, target *Target) (Result, error) {
	b, err := ParseBatch(batch)
	if err != nil {
		return Result{}, err
	}
	screens := b.Screens()
	if len(screens) > 1 {
		return Result{}, ErrMultiSurface
	}
	var singleID uint32
	if len(screens) == 1 {
		singleID = screens[0].SurfaceID
	}
	var presentBuf [1]SurfacePresent
	mr, err := r.replayBatch(g, &b, singleID, target, nil, presentBuf[:0])
	res := Result{Draws: mr.Draws}
	if len(mr.Presents) > 0 {
		p := mr.Presents[len(mr.Presents)-1]
		res.Presented = true
		res.Damage = p.Damage
	}
	return res, err
}

// batchSurface consolidates all per-batch tracking for one surface inside ReplayBatch.
type batchSurface struct {
	target        *Target
	header        ScreenDesc
	targetPixels  int64
	hasHeader     bool
	newScreenSeen bool
	referenced    bool
}

// replayCtx carries per-ReplayBatch surface state with a zero-map fast path for 0/1 surfaces
// and a Replayer-owned reusable map for multi-surface batches.
type replayCtx struct {
	singleID uint32
	single   batchSurface
	multi    map[uint32]batchSurface
	owner    *Replayer
}

func (c *replayCtx) ensureMulti() map[uint32]batchSurface {
	if c.multi != nil {
		return c.multi
	}
	if c.owner.batchSurfaces == nil {
		c.owner.batchSurfaces = make(map[uint32]batchSurface, 4)
	}
	c.multi = c.owner.batchSurfaces
	if c.singleID != 0 {
		c.multi[c.singleID] = c.single
	}
	return c.multi
}

func (c *replayCtx) targetOf(surfaceID uint32) *Target {
	if c.multi == nil {
		if surfaceID == c.singleID {
			return c.single.target
		}
		return nil
	}
	return c.multi[surfaceID].target
}

func (c *replayCtx) headerOf(surfaceID uint32) (ScreenDesc, int64, bool) {
	if c.multi == nil {
		if surfaceID == c.singleID && c.single.hasHeader {
			return c.single.header, c.single.targetPixels, true
		}
		return ScreenDesc{}, 0, false
	}
	bs, ok := c.multi[surfaceID]
	if !ok || !bs.hasHeader {
		return ScreenDesc{}, 0, false
	}
	return bs.header, bs.targetPixels, true
}

func (c *replayCtx) hasNewScreenSeen(surfaceID uint32) bool {
	if c.multi == nil {
		return surfaceID == c.singleID && c.single.newScreenSeen
	}
	return c.multi[surfaceID].newScreenSeen
}

func (c *replayCtx) markNewScreenAndReferenced(surfaceID uint32) {
	if c.multi == nil {
		if c.singleID == 0 {
			c.singleID = surfaceID
		}
		if c.singleID == surfaceID {
			c.single.newScreenSeen = true
			c.single.referenced = true
			return
		}
	}
	m := c.ensureMulti()
	bs := m[surfaceID]
	bs.newScreenSeen = true
	bs.referenced = true
	m[surfaceID] = bs
}

func (c *replayCtx) markReferenced(surfaceID uint32) {
	if c.multi == nil {
		if c.singleID == 0 {
			c.singleID = surfaceID
		}
		if c.singleID == surfaceID {
			c.single.referenced = true
			return
		}
	}
	m := c.ensureMulti()
	bs := m[surfaceID]
	bs.referenced = true
	m[surfaceID] = bs
}

func (c *replayCtx) unmarkReferenced(surfaceID uint32) {
	if c.multi == nil {
		if c.singleID == surfaceID {
			c.single.referenced = false
		}
		return
	}
	if bs, ok := c.multi[surfaceID]; ok {
		bs.referenced = false
		c.multi[surfaceID] = bs
	}
}

// ReplayMulti parses batch and runs it on g as ReplayBatch does.
func (r *Replayer) ReplayMulti(g graphicsdriver.Graphics, batch []byte, targets map[uint32]*Target) (MultiResult, error) {
	b, err := ParseBatch(batch)
	if err != nil {
		return MultiResult{}, err
	}
	return r.ReplayBatch(g, &b, targets)
}

// ReplayBatchSingle runs a 0- or 1-surface parsed Batch on g against target without allocating a
// targets map. It returns ErrMultiSurface if b references more than one surface.
func (r *Replayer) ReplayBatchSingle(g graphicsdriver.Graphics, b *Batch, target *Target) (MultiResult, error) {
	screens := b.Screens()
	if len(screens) > 1 {
		return MultiResult{}, ErrMultiSurface
	}
	var singleID uint32
	if len(screens) == 1 {
		singleID = screens[0].SurfaceID
	}
	return r.replayBatch(g, b, singleID, target, nil, nil)
}

// ReplayBatch runs b on g, targeting the images in targets keyed by SurfaceID. targets may be
// nil or empty when the batch references no screens. A batch that fails a check returns an error:
// the operations before it have run, and the app's state on this side is then unreliable.
func (r *Replayer) ReplayBatch(g graphicsdriver.Graphics, b *Batch, targets map[uint32]*Target) (MultiResult, error) {
	screens := b.Screens()
	if len(screens) == 1 {
		sid := screens[0].SurfaceID
		return r.replayBatch(g, b, sid, targets[sid], nil, nil)
	}
	return r.replayBatch(g, b, 0, nil, targets, nil)
}

func (r *Replayer) replayBatch(g graphicsdriver.Graphics, b *Batch, singleID uint32, singleTarget *Target, targets map[uint32]*Target, presentsBuf []SurfacePresent) (res MultiResult, err error) {
	if b.ops == nil {
		return MultiResult{}, errors.New("remote: the batch was not parsed")
	}
	res.Presents = presentsBuf
	r.mu.Lock()
	defer r.mu.Unlock()
	var ctx replayCtx
	ctx.owner = r
	defer func() {
		if ctx.multi != nil {
			clear(ctx.multi)
		}
		// The checks are meant to keep every call the driver gets valid; a panic past them is
		// still the app's input, which must not take the viewer down.
		if e := recover(); e != nil {
			err = fmt.Errorf("remote: replaying the batch: %v", e)
		}
	}()
	screens := b.Screens()
	maxSize := g.MaxImageSize()
	budget := r.limits.MaxPixels - r.livePixels - r.pendingPixels()
	projectedExisting := r.totalScreenPixels
	if len(screens) == 1 {
		sd := screens[0]
		target := singleTarget
		if target == nil || target.Image == nil || target.Width != sd.Width || target.Height != sd.Height {
			return MultiResult{}, fmt.Errorf("remote: the batch draws to surface %d screen of %dx%d, which the target is not", sd.SurfaceID, sd.Width, sd.Height)
		}
		if sd.Width > maxSize || sd.Height > maxSize {
			return MultiResult{}, fmt.Errorf("remote: screen of %dx%d exceeds max image size %d", sd.Width, sd.Height, maxSize)
		}
		if target.InternalWidth < target.Width || target.InternalHeight < target.Height ||
			target.InternalWidth > maxSize || target.InternalHeight > maxSize {
			return MultiResult{}, fmt.Errorf("remote: target internal size %dx%d is invalid for screen %dx%d (max %d)", target.InternalWidth, target.InternalHeight, target.Width, target.Height, maxSize)
		}
		targetPixels, ok := checkedMul64(int64(target.InternalWidth), int64(target.InternalHeight))
		if !ok || targetPixels > budget {
			return MultiResult{}, fmt.Errorf("remote: screen target of %dx%d (%dx%d physical) exceeds live pixel limit (%d)", target.Width, target.Height, target.InternalWidth, target.InternalHeight, r.limits.MaxPixels)
		}
		ctx.singleID = sd.SurfaceID
		ctx.single = batchSurface{
			target:       target,
			header:       sd,
			targetPixels: targetPixels,
			hasHeader:    true,
		}
		if surf := r.surfaces[sd.SurfaceID]; surf != nil && surf.activeScreenID == sd.ScreenID {
			if sc := r.images[sd.ScreenID]; sc != nil && sc.screen && sc.surfaceID == sd.SurfaceID && sc.width == sd.Width && sc.height == sd.Height {
				projectedExisting -= surf.screenPixels
				if projectedExisting > budget || targetPixels > budget-projectedExisting {
					return MultiResult{}, fmt.Errorf("remote: screen target of %dx%d (%dx%d physical) exceeds live pixel limit (%d)", target.Width, target.Height, target.InternalWidth, target.InternalHeight, r.limits.MaxPixels)
				}
				r.totalScreenPixels += targetPixels - surf.screenPixels
				surf.screenPixels = targetPixels
			}
		}
	} else if len(screens) > 1 {
		m := ctx.ensureMulti()
		for _, sd := range screens {
			target := targets[sd.SurfaceID]
			if target == nil || target.Image == nil || target.Width != sd.Width || target.Height != sd.Height {
				return MultiResult{}, fmt.Errorf("remote: the batch draws to surface %d screen of %dx%d, which the target is not", sd.SurfaceID, sd.Width, sd.Height)
			}
			if sd.Width > maxSize || sd.Height > maxSize {
				return MultiResult{}, fmt.Errorf("remote: screen of %dx%d exceeds max image size %d", sd.Width, sd.Height, maxSize)
			}
			if target.InternalWidth < target.Width || target.InternalHeight < target.Height ||
				target.InternalWidth > maxSize || target.InternalHeight > maxSize {
				return MultiResult{}, fmt.Errorf("remote: target internal size %dx%d is invalid for screen %dx%d (max %d)", target.InternalWidth, target.InternalHeight, target.Width, target.Height, maxSize)
			}
			targetPixels, ok := checkedMul64(int64(target.InternalWidth), int64(target.InternalHeight))
			if !ok || targetPixels > budget {
				return MultiResult{}, fmt.Errorf("remote: screen target of %dx%d (%dx%d physical) exceeds live pixel limit (%d)", target.Width, target.Height, target.InternalWidth, target.InternalHeight, r.limits.MaxPixels)
			}
			m[sd.SurfaceID] = batchSurface{
				target:       target,
				header:       sd,
				targetPixels: targetPixels,
				hasHeader:    true,
			}
			if surf := r.surfaces[sd.SurfaceID]; surf != nil && surf.activeScreenID == sd.ScreenID {
				if sc := r.images[sd.ScreenID]; sc != nil && sc.screen && sc.surfaceID == sd.SurfaceID && sc.width == sd.Width && sc.height == sd.Height {
					projectedExisting -= surf.screenPixels
				}
			}
		}
		// Validate continuing surfaces' updated physical target pixels in a second pass after all
		// old continuing charges have been subtracted, making the budget check independent of
		// SurfaceID order.
		for _, sd := range screens {
			if surf := r.surfaces[sd.SurfaceID]; surf != nil && surf.activeScreenID == sd.ScreenID {
				if sc := r.images[sd.ScreenID]; sc != nil && sc.screen && sc.surfaceID == sd.SurfaceID && sc.width == sd.Width && sc.height == sd.Height {
					bs := m[sd.SurfaceID]
					if projectedExisting > budget || bs.targetPixels > budget-projectedExisting {
						return MultiResult{}, fmt.Errorf("remote: screen target of %dx%d (%dx%d physical) exceeds live pixel limit (%d)", bs.target.Width, bs.target.Height, bs.target.InternalWidth, bs.target.InternalHeight, r.limits.MaxPixels)
					}
					projectedExisting += bs.targetPixels
				}
			}
		}
		// Commit actual target pixel charges for surfaces continuing with the exact same active
		// ScreenID and dimensions. Untouched active surfaces and surfaces awaiting opNewScreenImage
		// keep their existing charges until opDisposeImage / opDisposeSurface / opNewScreenImage.
		for _, sd := range screens {
			if surf := r.surfaces[sd.SurfaceID]; surf != nil && surf.activeScreenID == sd.ScreenID {
				if sc := r.images[sd.ScreenID]; sc != nil && sc.screen && sc.surfaceID == sd.SurfaceID && sc.width == sd.Width && sc.height == sd.Height {
					tpx := m[sd.SurfaceID].targetPixels
					r.totalScreenPixels += tpx - surf.screenPixels
					surf.screenPixels = tpx
				}
			}
		}
	}
	// Reset vertex/index counts, uniform version state, and wire-v3 uniform dedup cache on each
	// Replay: between replays the viewer may overwrite buffers or resize targets.
	r.vertices, r.indices = 0, 0
	r.lastInternalDriver, r.lastUserDriver = 0, 0
	r.hasLastInternalUniform = false
	r.hasLastUserUniform = false
	r.lastUserUniform = r.lastUserUniform[:0]
	d := &dec{b: b.ops, p: HeaderSize}
	for d.more() {
		op := d.u8()
		if err := r.op(g, d, op, &ctx, &res); err != nil {
			return res, err
		}
		if d.err != nil {
			return res, d.err
		}
	}
	if d.err != nil {
		return res, d.err
	}
	// Validate that every screen in the batch trailer matches its surface's final active screen,
	// and that every surface referenced in the batch that remains active is present in the trailer.
	for _, sd := range screens {
		surf := r.surfaces[sd.SurfaceID]
		if surf == nil || surf.activeScreenID != sd.ScreenID {
			var gotID uint32
			if surf != nil {
				gotID = surf.activeScreenID
			}
			return res, fmt.Errorf("remote: batch trailer names surface %d screen %d (%dx%d), but active screen is %d", sd.SurfaceID, sd.ScreenID, sd.Width, sd.Height, gotID)
		}
		sc := r.images[sd.ScreenID]
		if sc == nil || sc.width != sd.Width || sc.height != sd.Height {
			return res, fmt.Errorf("remote: batch trailer screen (%d, %dx%d) does not match active screen on surface %d", sd.ScreenID, sd.Width, sd.Height, sd.SurfaceID)
		}
	}
	if ctx.multi == nil {
		if ctx.singleID != 0 && ctx.single.referenced && !ctx.single.hasHeader {
			if surf := r.surfaces[ctx.singleID]; surf != nil && surf.activeScreenID != 0 {
				return res, fmt.Errorf("remote: batch referenced active surface %d missing from screen trailer", ctx.singleID)
			}
		}
	} else {
		for surfaceID, bs := range ctx.multi {
			if bs.referenced && !bs.hasHeader {
				if surf := r.surfaces[surfaceID]; surf != nil && surf.activeScreenID != 0 {
					return res, fmt.Errorf("remote: batch referenced active surface %d missing from screen trailer", surfaceID)
				}
			}
		}
	}
	return res, nil
}

func (r *Replayer) newID(id uint32) error {
	if id == 0 {
		return errors.New("remote: id 0")
	}
	if _, ok := r.images[id]; ok {
		return fmt.Errorf("remote: id %d is taken", id)
	}
	if _, ok := r.shaders[id]; ok {
		return fmt.Errorf("remote: id %d is taken", id)
	}
	return nil
}

func (r *Replayer) image(id uint32) (*replayedImage, error) {
	i := r.images[id]
	if i == nil {
		return nil, fmt.Errorf("remote: no image %d", id)
	}
	return i, nil
}

// driverImage returns i's image of the driver's: the surface's target for its active screen.
func (r *Replayer) driverImage(id uint32, i *replayedImage, target *Target) (graphicsdriver.Image, *Target, error) {
	if !i.screen {
		return i.img, nil, nil
	}
	surf := r.surfaces[i.surfaceID]
	if surf == nil || id != surf.activeScreenID {
		var active uint32
		if surf != nil {
			active = surf.activeScreenID
		}
		return nil, nil, fmt.Errorf("remote: screen %d is not the active screen of surface %d (%d)", id, i.surfaceID, active)
	}
	if target == nil || target.Image == nil || target.Width != i.width || target.Height != i.height {
		return nil, nil, fmt.Errorf("remote: surface %d screen of %dx%d has no target of its size", i.surfaceID, i.width, i.height)
	}
	return target.Image, target, nil
}

// createClearedImage creates a driver image and zeroes its entire backing texture, disposing
// the native image (and charging the current retirement epoch for it) if clearing returns an
// error or panics before ownership transfers to r.images.
func (r *Replayer) createClearedImage(g graphicsdriver.Graphics, w, h, iw, ih int, f graphicsdriver.PixelFormat, pixels, clearBytes int64) (graphicsdriver.Image, error) {
	img, err := g.NewImage(w, h, f)
	if err != nil {
		return nil, err
	}
	owned := false
	defer func() {
		if !owned {
			r.curEpoch.images++
			r.curEpoch.pixels += pixels
			img.Dispose()
		}
	}()
	r.curEpoch.uploadBytes += clearBytes
	if err := clearImage(img, iw, ih, f.BytesPerPixel()); err != nil {
		return nil, err
	}
	owned = true
	return img, nil
}

func (r *Replayer) op(g graphicsdriver.Graphics, d *dec, op uint8, ctx *replayCtx, res *MultiResult) error {
	switch op {
	case opSetVertices:
		vertices := d.f32s()
		indices := d.u32s()
		if d.err != nil {
			return d.err
		}
		if len(vertices)%graphics.VertexFloatCount != 0 {
			return fmt.Errorf("remote: %d floats are not whole vertices", len(vertices))
		}
		n := uint32(len(vertices) / graphics.VertexFloatCount)
		if len(indices) == 0 {
			r.vertices, r.indices = int(n), 0
			return nil
		}
		// The batch may be memory the app can still write, such as a shared mapping, so the
		// indices are copied into a Replayer-owned arena slice before validation: the driver gets
		// exactly what was checked. Bump-allocating disjoint slices within r.indexArena (and
		// replacing the backing slice on overflow) keeps every earlier pinned slice valid until
		// the viewer's batch ends and ReleaseBatchScratch runs.
		if cap(r.indexArena)-len(r.indexArena) < len(indices) {
			r.indexArena = make([]uint32, 0, max(len(indices), minIndexArena))
		}
		start := len(r.indexArena)
		owned := r.indexArena[start : start+len(indices) : start+len(indices)]
		r.indexArena = r.indexArena[:start+len(indices)]
		r.indexArenaBatchUsed += len(indices)

		const indexChunk = 4096 // 16 KiB chunks fit in L1 cache for copy+validate in one pass
		for i := 0; i < len(indices); i += indexChunk {
			end := min(i+indexChunk, len(indices))
			chunk := owned[i:end]
			copy(chunk, indices[i:end])
			for _, idx := range chunk {
				if idx >= n {
					return fmt.Errorf("remote: index %d past %d vertices", idx, n)
				}
			}
		}
		r.vertices, r.indices = int(n), len(owned)
		return g.SetVertices(vertices, owned)

	case opNewImage:
		id, w, h, f := d.u32(), d.u32(), d.u32(), graphicsdriver.PixelFormat(d.u8())
		if d.err != nil {
			return d.err
		}
		if err := r.newID(id); err != nil {
			return err
		}
		if max := uint32(g.MaxImageSize()); w == 0 || h == 0 || w > max || h > max {
			return fmt.Errorf("remote: an image of %dx%d", w, h)
		}
		if (f != graphicsdriver.PixelFormatRGBA8 && f != graphicsdriver.PixelFormatA8) || !g.SupportsPixelFormat(f) {
			return fmt.Errorf("remote: pixel format %d", f)
		}
		if len(r.images)+r.pendingImages() >= r.limits.MaxImages {
			return fmt.Errorf("remote: live image limit (%d) exceeded", r.limits.MaxImages)
		}
		pixels, ok := backingPixels64(int(w), int(h))
		if !ok || pixels > r.limits.MaxPixels-r.livePixels-r.pendingPixels()-r.totalScreenPixels {
			return fmt.Errorf("remote: live pixel limit (%d) exceeded", r.limits.MaxPixels)
		}
		clearBytes, ok := checkedMul64(pixels, int64(f.BytesPerPixel()))
		if !ok || clearBytes > r.limits.MaxUploadBytes-r.epochUploadBytes() {
			return fmt.Errorf("remote: upload byte limit (%d) exceeded", r.limits.MaxUploadBytes)
		}
		iw, ih := graphics.InternalImageSize(int(w)), graphics.InternalImageSize(int(h))
		// Drivers do not guarantee zero-initialized GPU memory for NewImage (e.g., OpenGL passes
		// nil to TexImage2D, Metal and D3D11 leave contents undefined). Zero the entire backing
		// texture so an untrusted app cannot read stale viewer or other-app GPU memory.
		img, err := r.createClearedImage(g, int(w), int(h), iw, ih, f, pixels, clearBytes)
		if err != nil {
			return err
		}
		r.livePixels += pixels
		r.images[id] = &replayedImage{img: img, width: int(w), height: int(h), pixels: pixels, format: f}
		return nil

	case opNewScreenImage:
		surfaceID, id, w, h := d.u32(), d.u32(), d.u32(), d.u32()
		if d.err != nil {
			return d.err
		}
		if surfaceID == 0 {
			return errors.New("remote: surface id 0")
		}
		if ctx.hasNewScreenSeen(surfaceID) {
			return fmt.Errorf("remote: duplicate opNewScreenImage for surface %d in one batch", surfaceID)
		}
		if err := r.newID(id); err != nil {
			return err
		}
		if max := uint32(g.MaxImageSize()); w == 0 || h == 0 || w > max || h > max {
			return fmt.Errorf("remote: a screen of %dx%d", w, h)
		}
		if len(r.images)+r.pendingImages() >= r.limits.MaxImages {
			return fmt.Errorf("remote: live image limit (%d) exceeded", r.limits.MaxImages)
		}
		var newPixels int64
		if sd, tpx, ok := ctx.headerOf(surfaceID); ok && sd.ScreenID == id && sd.Width == int(w) && sd.Height == int(h) {
			newPixels = tpx
		} else {
			px, err := r.screenBackingPixels(int(w), int(h), g.MaxImageSize())
			if err != nil {
				return err
			}
			newPixels = px
		}
		surf := r.surfaces[surfaceID]
		var oldPixels int64
		if surf != nil {
			oldPixels = surf.screenPixels
		}
		if newPixels > r.limits.MaxPixels-r.livePixels-r.pendingPixels()-(r.totalScreenPixels-oldPixels) {
			return fmt.Errorf("remote: screen of %dx%d exceeds live pixel limit (%d)", w, h, r.limits.MaxPixels)
		}
		if surf == nil {
			if len(r.surfaces) >= r.limits.MaxImages {
				return fmt.Errorf("remote: more than %d live surfaces", r.limits.MaxImages)
			}
			surf = &replayedSurface{}
			r.surfaces[surfaceID] = surf
		}
		r.totalScreenPixels = r.totalScreenPixels - oldPixels + newPixels
		surf.screenPixels = newPixels
		surf.activeScreenID = id
		r.images[id] = &replayedImage{width: int(w), height: int(h), screen: true, surfaceID: surfaceID}
		ctx.markNewScreenAndReferenced(surfaceID)
		return nil

	case opDisposeImage:
		id := d.u32()
		if d.err != nil {
			return d.err
		}
		i, err := r.image(id)
		if err != nil {
			return err
		}
		img := i.img
		r.livePixels -= i.pixels
		delete(r.images, id)
		if i.screen {
			if surf := r.surfaces[i.surfaceID]; surf != nil && surf.activeScreenID == id {
				surf.activeScreenID = 0
				r.totalScreenPixels -= surf.screenPixels
				surf.screenPixels = 0
			}
		}
		if img != nil {
			r.curEpoch.images++
			r.curEpoch.pixels += i.pixels
			img.Dispose()
		}
		return nil

	case opDisposeSurface:
		surfaceID := d.u32()
		if d.err != nil {
			return d.err
		}
		if surfaceID == 0 {
			return errors.New("remote: surface id 0")
		}
		surf := r.surfaces[surfaceID]
		if surf == nil {
			return fmt.Errorf("remote: no surface %d", surfaceID)
		}
		r.totalScreenPixels -= surf.screenPixels
		surf.screenPixels = 0
		surf.activeScreenID = 0
		delete(r.surfaces, surfaceID)
		ctx.unmarkReferenced(surfaceID)
		res.Disposed = append(res.Disposed, surfaceID)
		return nil

	case opNewShader:
		id, textures := d.u32(), d.u32()
		src := d.bytes()
		if d.err != nil {
			return d.err
		}
		if err := r.newID(id); err != nil {
			return err
		}
		if textures > graphics.ShaderSrcImageCount {
			return fmt.Errorf("remote: a shader of %d textures", textures)
		}
		if len(r.shaders)+r.pendingShaders() >= r.limits.MaxShaders {
			return fmt.Errorf("remote: live shader limit (%d) exceeded", r.limits.MaxShaders)
		}
		if int64(len(src)) > int64(r.limits.MaxShaderSourceBytes)-r.liveShaderBytes-r.pendingShaderBytes() {
			return fmt.Errorf("remote: shader source byte limit (%d) exceeded", r.limits.MaxShaderSourceBytes)
		}
		owned := bytes.Clone(src)
		p, usedTextures, err := compileOwned(owned, int(textures))
		if err != nil {
			return err
		}
		desc := p.Descriptor()
		if _, isRemote := g.(*Graphics); isRemote && desc.WGSL == nil {
			// Nested remote-on-remote replay still needs the WGSL bytes for the downstream
			// remote encoder without retaining Program.Source in the process-wide cache.
			d := *desc
			d.WGSL = owned
			desc = &d
		}
		s, err := g.NewShader(desc)
		if err != nil {
			return err
		}
		r.nextShaderSeq++
		r.liveShaderBytes += int64(len(owned))
		r.shaders[id] = &replayedShader{
			shader:       s,
			program:      p,
			seq:          r.nextShaderSeq,
			sourceBytes:  len(owned),
			usedTextures: usedTextures,
		}
		return nil

	case opDisposeShader:
		id := d.u32()
		if d.err != nil {
			return d.err
		}
		s := r.shaders[id]
		if s == nil {
			return fmt.Errorf("remote: no shader %d", id)
		}
		sh := s.shader
		r.liveShaderBytes -= int64(s.sourceBytes)
		r.curEpoch.shaders++
		r.curEpoch.shaderBytes += int64(s.sourceBytes)
		nPipes := len(s.pipelines)
		r.livePipelines -= nPipes
		r.curEpoch.pipelines += nPipes
		delete(r.shaders, id)
		sh.Dispose()
		return nil

	case opWritePixels:
		id := d.u32()
		n := d.count(20)
		if d.err != nil {
			return d.err
		}
		i, err := r.image(id)
		if err != nil {
			return err
		}
		if i.screen {
			return errors.New("remote: pixels written to the screen")
		}
		args := r.pixelsArgs[:0]
		if cap(args) < n {
			args = make([]graphicsdriver.PixelsArgs, 0, n)
		}
		var uploadBytes int64
		for range n {
			region := d.rect()
			pix := d.bytes()
			if d.err != nil {
				clear(args)
				if cap(args) <= 256 {
					r.pixelsArgs = args[:0]
				} else {
					r.pixelsArgs = nil
				}
				return d.err
			}
			if err := checkPixels(i, region, len(pix)); err != nil {
				clear(args)
				if cap(args) <= 256 {
					r.pixelsArgs = args[:0]
				} else {
					r.pixelsArgs = nil
				}
				return err
			}
			if !region.Empty() {
				uploadBytes += int64(len(pix))
				args = append(args, graphicsdriver.PixelsArgs{Pixels: pix, Region: region})
			}
		}
		var writeErr error
		if len(args) > 0 {
			if uploadBytes > r.limits.MaxUploadBytes-r.epochUploadBytes() {
				writeErr = fmt.Errorf("remote: upload byte limit (%d) exceeded", r.limits.MaxUploadBytes)
			} else {
				r.curEpoch.uploadBytes += uploadBytes
				writeErr = i.img.WritePixels(args)
			}
		}
		clear(args)
		if cap(args) <= 256 {
			r.pixelsArgs = args[:0]
		} else {
			r.pixelsArgs = nil
		}
		return writeErr

	case opDrawTriangles:
		return r.draw(g, d, ctx, res)

	case opPresent:
		surfaceID := d.u32()
		id := d.u32()
		n := d.u32()
		if d.err != nil {
			return d.err
		}
		if surfaceID == 0 {
			return errors.New("remote: surface id 0")
		}
		i, err := r.image(id)
		if err != nil {
			return err
		}
		if !i.screen || i.surfaceID != surfaceID {
			return fmt.Errorf("remote: image %d presented for surface %d, which is not its screen", id, surfaceID)
		}
		if _, _, err := r.driverImage(id, i, ctx.targetOf(surfaceID)); err != nil {
			return err
		}
		ctx.markReferenced(surfaceID)
		var damage []image.Rectangle
		if n != allDamaged {
			if uint64(n)*16 > uint64(len(d.b)-d.p) {
				return errShort
			}
			bounds := image.Rect(0, 0, i.width, i.height)
			damage = make([]image.Rectangle, 0, n)
			for range n {
				if rect := d.rect().Intersect(bounds); !rect.Empty() {
					damage = append(damage, rect)
				}
			}
			if d.err != nil {
				return d.err
			}
		}
		replaced := false
		for k := range res.Presents {
			if res.Presents[k].SurfaceID == surfaceID {
				res.Presents[k].Damage = damage
				replaced = true
				break
			}
		}
		if !replaced {
			res.Presents = append(res.Presents, SurfacePresent{SurfaceID: surfaceID, Damage: damage})
		}
		return nil
	}
	return fmt.Errorf("remote: unknown operation %d at %d", op, d.p-1)
}

func checkPixels(i *replayedImage, region image.Rectangle, n int) error {
	if region.Min.X > region.Max.X || region.Min.Y > region.Max.Y {
		return fmt.Errorf("remote: inverted pixel region %v", region)
	}
	bounds := i.bounds()
	if region.Empty() {
		if n != 0 {
			return fmt.Errorf("remote: %d bytes of pixels for empty region %v, not 0", n, region)
		}
		return nil
	}
	if !region.In(bounds) {
		return fmt.Errorf("remote: pixels at %v, out of an image of %v", region, bounds)
	}
	want := uint64(i.format.BytesPerPixel()) * uint64(region.Dx()) * uint64(region.Dy())
	if n < 0 || uint64(n) != want {
		return fmt.Errorf("remote: %d bytes of pixels for %v, not %d", n, region, want)
	}
	return nil
}

func (r *Replayer) draw(g graphicsdriver.Graphics, d *dec, ctx *replayCtx, res *MultiResult) error {
	// Batch fixed header decode: dstID + 4*srcID + shaderID + regionCount = 28 bytes.
	const drawHeaderLen = 4 + 4*graphics.ShaderSrcImageCount + 4 + 4
	if !d.need(drawHeaderLen) {
		return d.err
	}
	hdr := d.b[d.p : d.p+drawHeaderLen]
	d.p += drawHeaderLen
	dstID := binary.LittleEndian.Uint32(hdr[0:])
	var srcIDs [graphics.ShaderSrcImageCount]uint32
	for k := range srcIDs {
		srcIDs[k] = binary.LittleEndian.Uint32(hdr[4+4*k:])
	}
	shaderID := binary.LittleEndian.Uint32(hdr[20:])
	nU32 := binary.LittleEndian.Uint32(hdr[24:])

	// Validate combined length of regions (20*n) + trailing fixed fields (27 bytes:
	// indexOffset u32 + 6 blend u8 + uniformFlags u8 + internalVer u64 + userVer u64)
	// before allocating regions or decoding individual fields.
	const drawTailFixed = 4 + 6 + 1 + 8 + 8
	needBody := 20*uint64(nU32) + drawTailFixed
	if needBody > uint64(len(d.b)-d.p) {
		d.err = errShort
		return d.err
	}
	n := int(nU32)

	dst, err := r.image(dstID)
	if err != nil {
		return err
	}
	var dstTargetIn *Target
	if dst.screen {
		dstTargetIn = ctx.targetOf(dst.surfaceID)
	}
	dstImg, dstTarget, err := r.driverImage(dstID, dst, dstTargetIn)
	if err != nil {
		return err
	}
	if dst.screen {
		ctx.markReferenced(dst.surfaceID)
	}
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	for k, id := range srcIDs {
		if id == 0 {
			continue
		}
		if id == dstID {
			return errors.New("remote: an image drawn to itself")
		}
		src, err := r.image(id)
		if err != nil {
			return err
		}
		if src.screen {
			return errors.New("remote: the screen used as a source")
		}
		srcs[k] = src.img
	}
	sh := r.shaders[shaderID]
	if sh == nil {
		return fmt.Errorf("remote: no shader %d", shaderID)
	}
	// A shader may reference a source slot conditionally (for example, vector's cover shader
	// branches across src0..src3) while the caller binds only the slots its vertices index.
	// Bind a 1x1 transparent placeholder for any nil slot the shader references so an untrusted
	// stream can never make the driver sample a nil texture.
	for k := range graphics.ShaderSrcImageCount {
		if sh.usedTextures&(1<<k) != 0 && srcs[k] == nil {
			empty, err := r.ensureEmptyImage(g)
			if err != nil {
				return err
			}
			srcs[k] = empty
		}
	}

	bounds := dst.bounds()
	regions := r.regions
	if cap(regions) < n {
		regions = make([]graphicsdriver.DstRegion, n)
		if cap(regions) <= 256 {
			r.regions = regions[:0]
		}
	} else {
		regions = regions[:n]
	}

	body := d.b[d.p : d.p+int(needBody)]
	d.p += int(needBody)
	p := 0
	var indices uint64
	for k := range regions {
		x0 := int(int32(binary.LittleEndian.Uint32(body[p:])))
		y0 := int(int32(binary.LittleEndian.Uint32(body[p+4:])))
		x1 := int(int32(binary.LittleEndian.Uint32(body[p+8:])))
		y1 := int(int32(binary.LittleEndian.Uint32(body[p+12:])))
		c := binary.LittleEndian.Uint32(body[p+16:])
		p += 20
		if x0 < bounds.Min.X || y0 < bounds.Min.Y || x1 > bounds.Max.X || y1 > bounds.Max.Y || x0 > x1 || y0 > y1 {
			return fmt.Errorf("remote: a draw to %v, out of an image of %v", image.Rect(x0, y0, x1, y1), bounds)
		}
		indices += uint64(c)
		if indices > uint64(r.indices) {
			return fmt.Errorf("remote: a draw of more indices than the %d set", r.indices)
		}
		regions[k] = graphicsdriver.DstRegion{
			Region:     image.Rectangle{Min: image.Pt(x0, y0), Max: image.Pt(x1, y1)},
			IndexCount: int(c),
		}
	}
	offset := uint64(binary.LittleEndian.Uint32(body[p:]))
	b0, b1, b2, b3 := body[p+4], body[p+5], body[p+6], body[p+7]
	b4, b5 := body[p+8], body[p+9]
	uFlags := body[p+10]
	internal := binary.LittleEndian.Uint64(body[p+11:])
	user := binary.LittleEndian.Uint64(body[p+19:])

	if uFlags&^drawUniformKnownFlags != 0 {
		return fmt.Errorf("remote: unknown draw uniform flags %#x", uFlags)
	}
	var wireUniforms []uint32
	if uFlags != drawUniformKnownFlags {
		wireUniforms = d.u32s()
		if d.err != nil {
			return d.err
		}
	}
	if offset > uint64(r.indices)-indices {
		return fmt.Errorf("remote: a draw from index %d past the %d set", offset, r.indices)
	}
	if graphicsdriver.BlendFactor(b0) > graphicsdriver.BlendFactorSourceAlphaSaturated {
		return fmt.Errorf("remote: blend factor %d", b0)
	}
	if graphicsdriver.BlendFactor(b1) > graphicsdriver.BlendFactorSourceAlphaSaturated {
		return fmt.Errorf("remote: blend factor %d", b1)
	}
	if graphicsdriver.BlendFactor(b2) > graphicsdriver.BlendFactorSourceAlphaSaturated {
		return fmt.Errorf("remote: blend factor %d", b2)
	}
	if graphicsdriver.BlendFactor(b3) > graphicsdriver.BlendFactorSourceAlphaSaturated {
		return fmt.Errorf("remote: blend factor %d", b3)
	}
	if graphicsdriver.BlendOperation(b4) > graphicsdriver.BlendOperationMax {
		return fmt.Errorf("remote: blend operation %d", b4)
	}
	if graphicsdriver.BlendOperation(b5) > graphicsdriver.BlendOperationMax {
		return fmt.Errorf("remote: blend operation %d", b5)
	}
	blend := graphicsdriver.Blend{
		BlendFactorSourceRGB:        graphicsdriver.BlendFactor(b0),
		BlendFactorSourceAlpha:      graphicsdriver.BlendFactor(b1),
		BlendFactorDestinationRGB:   graphicsdriver.BlendFactor(b2),
		BlendFactorDestinationAlpha: graphicsdriver.BlendFactor(b3),
		BlendOperationRGB:           graphicsdriver.BlendOperation(b4),
		BlendOperationAlpha:         graphicsdriver.BlendOperation(b5),
	}
	if internal == 0 || user == 0 {
		return fmt.Errorf("remote: uniform versions %d, %d", internal, user)
	}

	reuseInternal := uFlags&drawUniformReuseInternal != 0
	reuseUser := uFlags&drawUniformReuseUser != 0
	if reuseInternal && !r.hasLastInternalUniform {
		return errors.New("remote: draw reuses internal uniforms before any were sent in this batch")
	}
	if reuseUser && !r.hasLastUserUniform {
		return errors.New("remote: draw reuses user uniforms before any were sent in this batch")
	}
	userDwords := sh.program.UniformDwordCount
	if reuseUser && len(r.lastUserUniform) != userDwords {
		return fmt.Errorf("remote: reused user uniforms have %d dwords for a shader of %d", len(r.lastUserUniform), userDwords)
	}
	wantWire := 0
	if !reuseInternal {
		wantWire += graphics.PreservedUniformDwordCount
	}
	if !reuseUser {
		wantWire += userDwords
	}
	if len(wireUniforms) != wantWire {
		return fmt.Errorf("remote: %d dwords of uniforms for a shader of %d", len(wireUniforms), wantWire)
	}

	// Copy newly sent blocks into Replayer-owned raw (pre-retarget) cache before short-circuiting
	// zero-index draws so subsequent draws in the batch stay in sync with the encoder and never
	// alias the shared-memory wire buffer or retargeted screen uniforms.
	wirePos := 0
	if !reuseInternal {
		copy(r.lastInternalUniform[:], wireUniforms[:graphics.PreservedUniformDwordCount])
		r.hasLastInternalUniform = true
		wirePos = graphics.PreservedUniformDwordCount
	}
	if !reuseUser {
		if cap(r.lastUserUniform) < userDwords {
			r.lastUserUniform = make([]uint32, userDwords)
		} else {
			r.lastUserUniform = r.lastUserUniform[:userDwords]
		}
		copy(r.lastUserUniform, wireUniforms[wirePos:])
		r.hasLastUserUniform = true
		if cap(r.lastUserUniform) > 1024 && userDwords <= 256 {
			r.lastUserUniform = slices.Clone(r.lastUserUniform)
		}
	}

	if indices == 0 {
		// Short-circuit a validated all-zero draw so drivers never receive a draw call without
		// vertex/index buffers set.
		return nil
	}
	dstFormat := dst.format
	if dst.screen {
		dstFormat = graphicsdriver.PixelFormatRGBA8
	}
	pk := pipelineKey{blend: blend, format: dstFormat}
	if !sh.hasLastPipeline || sh.lastPipeline != pk {
		if _, ok := sh.pipelines[pk]; !ok {
			if r.livePipelines+r.pendingPipelines() >= r.limits.MaxPipelines {
				return fmt.Errorf("remote: pipeline limit (%d) exceeded", r.limits.MaxPipelines)
			}
			if sh.pipelines == nil {
				sh.pipelines = map[pipelineKey]struct{}{}
			}
			sh.pipelines[pk] = struct{}{}
			r.livePipelines++
		}
		sh.lastPipeline = pk
		sh.hasLastPipeline = true
	}

	totalDwords := graphics.PreservedUniformDwordCount + userDwords
	var uniforms []uint32
	var surfaceID uint32
	if dst.screen {
		surfaceID = dst.surfaceID
		if cap(r.retargetBuf) < totalDwords {
			r.retargetBuf = make([]uint32, totalDwords)
		}
		u := r.retargetBuf[:totalDwords]
		copy(u[:graphics.PreservedUniformDwordCount], r.lastInternalUniform[:])
		copy(u[graphics.PreservedUniformDwordCount:], r.lastUserUniform)
		r.applyRetarget(u, dstTarget)
		uniforms = u
		if cap(r.retargetBuf) > 1024 && totalDwords <= 256 {
			r.retargetBuf = nil
		}
	} else if !reuseInternal && !reuseUser {
		uniforms = wireUniforms
	} else {
		if cap(r.uniformScratch) < totalDwords {
			r.uniformScratch = make([]uint32, totalDwords)
		}
		u := r.uniformScratch[:totalDwords]
		copy(u[:graphics.PreservedUniformDwordCount], r.lastInternalUniform[:])
		copy(u[graphics.PreservedUniformDwordCount:], r.lastUserUniform)
		uniforms = u
		if cap(r.uniformScratch) > 1024 && totalDwords <= 256 {
			r.uniformScratch = nil
		}
	}
	versions := graphicsdriver.UniformVersions{
		Internal: r.internalVersion(internal, sh.seq, surfaceID),
		User:     r.userVersion(user, sh.seq),
	}
	res.Draws++
	return g.DrawTriangles(dstImg, srcs, sh.shader, regions, int(offset), blend, graphicsdriver.RenderState{}, uniforms, versions)
}

// applyRetarget rewrites u's destination texture size and projection scale in place for target's
// internal size, keeping the Y sign bit.
func (r *Replayer) applyRetarget(u []uint32, target *Target) {
	w, h := float32(target.InternalWidth), float32(target.InternalHeight)
	u[graphics.DstTextureSizeUniformDwordIndex] = math.Float32bits(w)
	u[graphics.DstTextureSizeUniformDwordIndex+1] = math.Float32bits(h)
	p := u[graphics.ProjectionMatrixUniformDwordIndex:]
	p[0] = math.Float32bits(2 / w)
	p[5] = math.Float32bits(2/h) | p[5]&(1<<31)
}

// retarget returns a copy of uniforms written for a screen of the target's size rewritten for the
// target, which draws at its internal size: the destination's texture size and the scale of the
// projection, whose terms graphicscommand writes as 2/width and ±2/height (see
// prependPreservedUniforms there). The rest, in pixels of the destination, holds as it is.
func (r *Replayer) retarget(uniforms []uint32, target *Target) []uint32 {
	if cap(r.retargetBuf) < len(uniforms) {
		r.retargetBuf = make([]uint32, len(uniforms))
	}
	u := r.retargetBuf[:len(uniforms)]
	copy(u, uniforms)
	if cap(r.retargetBuf) > 1024 && len(uniforms) <= 256 {
		// Drop oversized scratch on subsequent smaller draws.
		r.retargetBuf = nil
	}
	r.applyRetarget(u, target)
	return u
}

// ReadPixels reads regions of the app's image id into dsts for a single-surface caller.
func (r *Replayer) ReadPixels(id uint32, regions []image.Rectangle, dsts [][]byte, target *Target) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readPixelsLocked(id, regions, dsts, 0, target, nil)
}

// ReadPixelsSingle reads regions of the app's image id into dsts against a single declared
// surface target without allocating a targets map. When id names a screen image, its surface must
// match surfaceID (when surfaceID != 0); otherwise the call fails rather than aliasing another
// surface's target.
func (r *Replayer) ReadPixelsSingle(id uint32, regions []image.Rectangle, dsts [][]byte, surfaceID uint32, target *Target) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readPixelsLocked(id, regions, dsts, surfaceID, target, nil)
}

// ReadPixelsMulti reads regions of the app's image id into dsts. It is called after the batch that
// came with the request was replayed.
func (r *Replayer) ReadPixelsMulti(id uint32, regions []image.Rectangle, dsts [][]byte, targets map[uint32]*Target) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readPixelsLocked(id, regions, dsts, 0, nil, targets)
}

func (r *Replayer) readPixelsLocked(id uint32, regions []image.Rectangle, dsts [][]byte, singleSurfaceID uint32, singleTarget *Target, targets map[uint32]*Target) error {
	i, err := r.image(id)
	if err != nil {
		return err
	}
	var target *Target
	if i.screen {
		if singleTarget != nil {
			if singleSurfaceID == 0 || i.surfaceID == singleSurfaceID {
				target = singleTarget
			}
		} else if targets != nil {
			target = targets[i.surfaceID]
		}
	}
	img, _, err := r.driverImage(id, i, target)
	if err != nil {
		return err
	}
	format := i.format
	if i.screen {
		format = graphicsdriver.PixelFormatRGBA8
	}
	if len(regions) != len(dsts) {
		return errors.New("remote: a read of pixels with as many regions as buffers")
	}
	args := make([]graphicsdriver.PixelsArgs, 0, len(regions))
	for k, region := range regions {
		if err := checkPixels(&replayedImage{width: i.width, height: i.height, format: format, screen: i.screen}, region, len(dsts[k])); err != nil {
			return err
		}
		if !region.Empty() {
			args = append(args, graphicsdriver.PixelsArgs{Pixels: dsts[k], Region: region})
		}
	}
	if len(args) == 0 {
		return nil
	}
	return img.ReadPixels(args)
}

// zeroPixels is a read-only zero buffer shared by clearImage to zero-initialize backing textures
// in strips without per-image heap allocations.
var zeroPixels [256 << 10]byte

// clearImage zeroes the entire iw×ih backing texture of img (at bpp bytes per pixel).
func clearImage(img graphicsdriver.Image, iw, ih, bpp int) error {
	rowBytes := bpp * iw
	if rowBytes <= 0 || ih <= 0 {
		return nil
	}
	stripH := len(zeroPixels) / rowBytes
	if stripH < 1 {
		row := make([]byte, rowBytes)
		for y := range ih {
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{{
				Pixels: row,
				Region: image.Rect(0, y, iw, y+1),
			}}); err != nil {
				return err
			}
		}
		return nil
	}
	args := make([]graphicsdriver.PixelsArgs, 0, (ih+stripH-1)/stripH)
	for y := 0; y < ih; y += stripH {
		h := min(stripH, ih-y)
		args = append(args, graphicsdriver.PixelsArgs{
			Pixels: zeroPixels[:rowBytes*h],
			Region: image.Rect(0, y, iw, y+h),
		})
	}
	return img.WritePixels(args)
}

// ensureEmptyImage returns a zero-initialized InternalImageSize(1)×InternalImageSize(1) RGBA8
// image owned by r, creating it on first use. Every driver backs NewImage with
// InternalImageSize×InternalImageSize texels, so sizing explicitly to InternalImageSize(1) and
// clearing the full square ensures no texel a shader can address is uninitialized.
func (r *Replayer) ensureEmptyImage(g graphicsdriver.Graphics) (graphicsdriver.Image, error) {
	if r.emptyImg != nil {
		return r.emptyImg, nil
	}
	side := graphics.InternalImageSize(1)
	img, err := g.NewImage(side, side, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		return nil, err
	}
	owned := false
	defer func() {
		if !owned {
			img.Dispose()
		}
	}()
	if err := clearImage(img, side, side, graphicsdriver.PixelFormatRGBA8.BytesPerPixel()); err != nil {
		return nil, err
	}
	owned = true
	r.emptyImg = img
	return img, nil
}

// Dispose frees every image and shader the app made. The screen is the viewer's and stays.
func (r *Replayer) Dispose() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, i := range r.images {
		if i.img != nil {
			i.img.Dispose()
		}
	}
	if r.emptyImg != nil {
		r.emptyImg.Dispose()
		r.emptyImg = nil
	}
	for _, s := range r.shaders {
		s.shader.Dispose()
	}
	clear(r.images)
	clear(r.shaders)
	clear(r.surfaces)
	r.livePixels = 0
	r.totalScreenPixels = 0
	r.liveShaderBytes = 0
	r.livePipelines = 0
	r.curEpoch = retiredCharges{}
	r.prevEpoch = retiredCharges{}
	r.lastInternalDriver, r.lastUserDriver = 0, 0
	r.lastInternalSurface = 0
	r.vertices, r.indices = 0, 0
	r.batchSurfaces = nil
	r.indexArena = nil
	r.indexArenaUse = recent.Peak{}
	r.indexArenaBatchUsed = 0
	r.hasLastInternalUniform = false
	r.hasLastUserUniform = false
	r.lastUserUniform = nil
	r.uniformScratch = nil
	r.retargetBuf = nil
	r.regions = nil
	r.pixelsArgs = nil
}

type cachedProgram struct {
	key          [32]byte
	program      *shader.Program
	usedTextures uint8
	bytes        int
	prev, next   *cachedProgram
}

// programs caches the programs compiled from the sources apps sent, so that an app's restart
// skips the parse and the validation of its shaders. The compiled programs are immutable.
// Eviction uses a bounded LRU list constrained by both entry count and estimated memory bytes.
var (
	programsM    sync.Mutex
	programs     = map[[32]byte]*cachedProgram{}
	programHead  *cachedProgram // most recently used
	programTail  *cachedProgram // least recently used
	programBytes int
)

const (
	// maxPrograms bounds the cache entry count across apps.
	maxPrograms = 512
	// maxCachedProgramSource skips global caching for oversized shader sources so a single
	// untrusted app cannot bloat the process-wide cache past Replayer.Dispose.
	maxCachedProgramSource = 64 << 10
	// maxCachedProgramEntryBytes caps the estimated source/IR cost of any single cached entry.
	maxCachedProgramEntryBytes = 256 << 10
	// maxCachedProgramBytes bounds the total estimated source/IR bytes across all cached programs.
	maxCachedProgramBytes = 4 << 20
)

func programCacheBytes(srcLen int, p *shader.Program) int {
	irBytes := 0
	if p != nil && p.Module != nil {
		m := p.Module
		irBytes = len(m.Types)*64 +
			len(m.Constants)*48 +
			len(m.GlobalVariables)*96 +
			len(m.Functions)*128 +
			len(m.EntryPoints)*128
		for i := range m.Functions {
			fn := &m.Functions[i]
			irBytes += len(fn.Expressions)*64 + len(fn.Body)*48 + len(fn.LocalVars)*64
		}
		for i := range m.EntryPoints {
			fn := &m.EntryPoints[i].Function
			irBytes += len(fn.Expressions)*64 + len(fn.Body)*48 + len(fn.LocalVars)*64
		}
	}
	return max(srcLen, irBytes, 1)
}

func unlinkProgramLocked(e *cachedProgram) {
	if e.prev != nil {
		e.prev.next = e.next
	} else if programHead == e {
		programHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else if programTail == e {
		programTail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func pushFrontProgramLocked(e *cachedProgram) {
	e.prev = nil
	e.next = programHead
	if programHead != nil {
		programHead.prev = e
	} else {
		programTail = e
	}
	programHead = e
}

func moveToFrontProgramLocked(e *cachedProgram) {
	if programHead == e {
		return
	}
	unlinkProgramLocked(e)
	pushFrontProgramLocked(e)
}

func evictTailProgramLocked() {
	tail := programTail
	if tail == nil {
		return
	}
	unlinkProgramLocked(tail)
	delete(programs, tail.key)
	programBytes -= tail.bytes
}

func compile(src []byte, textures int) (*shader.Program, uint8, error) {
	// Snapshot src into an owned slice before hashing or compiling: under a shared-memory
	// transport, src aliases the mutable batch buffer, and an untrusted app could otherwise
	// mutate it between hashing and WGSL compilation (TOCTOU cache poisoning across apps).
	return compileOwned(bytes.Clone(src), textures)
}

func compileOwned(owned []byte, textures int) (p *shader.Program, usedTextures uint8, err error) {
	h := sha256.New()
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], uint32(textures))
	h.Write(n[:])
	h.Write(owned)
	var k [32]byte
	h.Sum(k[:0])

	programsM.Lock()
	if cp, ok := programs[k]; ok {
		moveToFrontProgramLocked(cp)
		programsM.Unlock()
		return cp.program, cp.usedTextures, nil
	}
	programsM.Unlock()

	defer func() {
		if e := recover(); e != nil {
			p, usedTextures, err = nil, 0, fmt.Errorf("remote: compiling a shader: %v", e)
		}
	}()
	p, err = shader.CompileUntrusted(owned, textures)
	if err != nil {
		return nil, 0, err
	}
	// Validate shader globals before inserting into the process-wide cache so a rejected
	// shader can never occupy or evict valid entries shared across apps.
	usedTextures, err = validateShaderGlobals(p)
	if err != nil {
		return nil, 0, err
	}
	cost := programCacheBytes(len(owned), p)
	// Drop the WGSL source copy before Descriptor() is ever called: viewer backends translate
	// p.Module directly and never re-encode WGSL.
	p.Source = nil

	if len(owned) > maxCachedProgramSource || cost > maxCachedProgramEntryBytes {
		return p, usedTextures, nil
	}

	programsM.Lock()
	if cached, ok := programs[k]; ok {
		moveToFrontProgramLocked(cached)
		programsM.Unlock()
		return cached.program, cached.usedTextures, nil
	}
	for programTail != nil && (len(programs) >= maxPrograms || programBytes+cost > maxCachedProgramBytes) {
		evictTailProgramLocked()
	}
	entry := &cachedProgram{
		key:          k,
		program:      p,
		usedTextures: usedTextures,
		bytes:        cost,
	}
	programs[k] = entry
	pushFrontProgramLocked(entry)
	programBytes += cost
	programsM.Unlock()
	return p, usedTextures, nil
}
