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
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"slices"
	"sync"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

// Transport carries batches to the viewer. Its methods are called on the render thread, one at a
// time; the batch is the driver's to reuse once they return, so a transport copies what it keeps.
//
// A transport delivers every batch, in order, or fails. An error from either method is terminal
// for the driver: the batch may or may not have reached the viewer, so the app and the viewer no
// longer agree on which images, shaders, and screens exist, and nothing sent after it could be
// replayed correctly. The driver latches the first error as a *TransportError, which reports
// IsDeviceLost, sends nothing more, and returns it from every later call, so the renderer treats
// it as a lost device. A transport that can recover from a broken connection must do so inside
// the call (retry, reconnect and resend) and return an error only when it cannot.
type Transport interface {
	// Send ships a batch that ends a frame. present reports that it ends with a Present of the
	// screen. Send may block, as a transport that keeps the app from running ahead of the viewer
	// does.
	Send(batch []byte, present bool) error

	// ReadPixels ships the batch so far and blocks until the viewer has replayed it and read the
	// regions of image id into dsts, in the image's pixel format, rows tightly packed.
	ReadPixels(batch []byte, id uint32, regions []image.Rectangle, dsts [][]byte) error
}

// TransportError reports that the Transport failed to ship a batch, which loses the viewer for
// good: see Transport. It reports IsDeviceLost, the renderer's mark of a terminal driver error.
type TransportError struct {
	// Op is the Transport method that failed: "Send" or "ReadPixels".
	Op string
	// Err is what the Transport returned.
	Err error
}

func (e *TransportError) Error() string {
	return fmt.Sprintf("remote: the transport's %s failed, and the viewer is lost: %v", e.Op, e.Err)
}

func (e *TransportError) Unwrap() error { return e.Err }

// IsDeviceLost reports true: a lost batch cannot be recovered from.
func (e *TransportError) IsDeviceLost() bool { return true }

// Graphics is the app's side: a graphicsdriver.Graphics that encodes each call.
type Graphics struct {
	info     Info
	t        Transport
	e        enc
	batchUse recent.Peak
	next     uint32

	// surfacesM guards surfaces. NewSurface runs on the main thread while render operations run on
	// the render thread; each Surface's own damageM guards its cross-goroutine damage hints.
	surfacesM sync.Mutex
	surfaces  map[uint32]*Surface

	// lost is the first transport failure, latched for good (see Transport). Once set, void
	// methods encode nothing, error-returning methods and End return it, and the transport is not
	// called again. It is render-thread state, as the encoder is.
	lost *TransportError

	// Vertex/index tracking for mid-flush batch splits (flushSplit / ReadPixels). Fast path (no
	// split) stores only byte offsets inside g.e.b with zero copying; on an actual split, the
	// raw payload bytes are snapshotted and re-emitted before the next DrawTriangles.
	vertStart, vertEnd int
	idxStart, idxEnd   int
	hasVerts           bool
	needResendVerts    bool
	savedVerts         []byte
	savedIdxs          []byte

	// Render-thread scratch slices reused by snapshotSurfaces and finishBatch to avoid per-frame
	// allocations. Pointer slots in surfScratch are cleared after every use.
	surfScratch   []*Surface
	screenScratch []ScreenDesc

	// Per-batch uniform deduplication state (wire Version 3); reset in reset() on every batch
	// boundary (End, flushSplit, ReadPixels, discardBatch) while persisting across
	// FlushModeIntermediate within the same wire batch.
	lastInternalVer   uint64
	lastInternalDstID uint32
	lastUserVer       uint64
	lastUserShaderID  uint32
}

var _ graphicsdriver.Graphics = (*Graphics)(nil)

// NewGraphics returns a driver that answers its queries as info says and ships its batches
// through t.
func NewGraphics(info Info, t Transport) *Graphics {
	g := &Graphics{
		info:     info,
		t:        t,
		surfaces: map[uint32]*Surface{},
	}
	g.reset()
	return g
}

// reset starts the next batch, its header to be written when it is shipped.
func (g *Graphics) reset() {
	g.lastInternalVer = 0
	g.lastInternalDstID = 0
	g.lastUserVer = 0
	g.lastUserShaderID = 0
	const minRetainedBatch = 64 * 1024
	limit := max(g.batchUse.Max(), minRetainedBatch)
	if cap(g.e.b) > recent.ShrinkFactor*limit {
		g.e.b = make([]byte, HeaderSize, limit)
		return
	}
	g.e.b = slices.Grow(g.e.b[:0], HeaderSize)[:HeaderSize]
	clear(g.e.b)
}

func (g *Graphics) snapshotSurfaces() []*Surface {
	g.surfacesM.Lock()
	surfs := g.surfScratch[:0]
	for _, s := range g.surfaces {
		surfs = append(surfs, s)
	}
	g.surfacesM.Unlock()
	if len(surfs) > 1 {
		slices.SortFunc(surfs, func(a, b *Surface) int { return cmp.Compare(a.id, b.id) })
	}
	g.surfScratch = surfs
	return surfs
}

func (g *Graphics) clearSurfScratch() {
	clear(g.surfScratch)
	if cap(g.surfScratch) > 64 {
		g.surfScratch = nil
	} else {
		g.surfScratch = g.surfScratch[:0]
	}
}

// lostErr returns the latched transport failure, or nil. It returns a nil error interface, not a
// nil *TransportError, while the driver is not lost.
func (g *Graphics) lostErr() error {
	if g.lost == nil {
		return nil
	}
	return g.lost
}

// lose latches err, which the transport's op returned, unless a failure is latched already, and
// discards the batch being encoded. It returns the latched error.
func (g *Graphics) lose(op string, err error) error {
	if g.lost == nil {
		g.lost = &TransportError{Op: op, Err: err}
	}
	g.discardBatch()
	return g.lost
}

const maxRetainedSplitVertBytes = 64 * 1024

func (g *Graphics) clearVerts() {
	g.hasVerts = false
	g.needResendVerts = false
	g.vertStart, g.vertEnd = 0, 0
	g.idxStart, g.idxEnd = 0, 0
	if cap(g.savedVerts) > maxRetainedSplitVertBytes {
		g.savedVerts = nil
	} else {
		g.savedVerts = g.savedVerts[:0]
	}
	if cap(g.savedIdxs) > maxRetainedSplitVertBytes {
		g.savedIdxs = nil
	} else {
		g.savedIdxs = g.savedIdxs[:0]
	}
}

func (g *Graphics) snapshotVertsForSplit() {
	if !g.hasVerts {
		return
	}
	g.savedVerts = append(g.savedVerts[:0], g.e.b[g.vertStart:g.vertEnd]...)
	g.savedIdxs = append(g.savedIdxs[:0], g.e.b[g.idxStart:g.idxEnd]...)
	g.hasVerts = false
	g.needResendVerts = true
}

// discardBatch drops the batch being encoded and the damage recorded for it, without shipping it.
func (g *Graphics) discardBatch() {
	g.clearVerts()
	g.reset()
	surfs := g.snapshotSurfaces()
	for _, s := range surfs {
		s.touchedInBatch = false
		s.damageM.Lock()
		s.resetDamageLocked()
		s.damageM.Unlock()
	}
	g.clearSurfScratch()
}

// finishBatch writes the fixed header, appends the screen trailer for every surface referenced in
// this batch, resets touchedInBatch flags, and returns the finalized batch bytes. The caller must
// call g.reset() immediately after shipping the returned slice.
func (g *Graphics) finishBatch(surfs []*Surface) []byte {
	screens := g.screenScratch[:0]
	for _, s := range surfs {
		if s.touchedInBatch && s.screen != nil {
			screens = append(screens, ScreenDesc{
				SurfaceID: s.id,
				ScreenID:  s.screen.id,
				Width:     s.screen.width,
				Height:    s.screen.height,
			})
		}
		s.touchedInBatch = false
	}
	writeHeader(g.e.b)
	g.e.b = appendTrailer(g.e.b, screens)
	if cap(screens) > 64 {
		g.screenScratch = nil
	} else {
		g.screenScratch = screens[:0]
	}
	return g.e.b
}

// flushSplit ships the in-flight batch early without presenting so that a surface's draws stay
// paired with the exact screen size they were encoded against when that surface resizes or
// disposes mid-batch.
func (g *Graphics) flushSplit() error {
	if err := g.lostErr(); err != nil {
		return err
	}
	surfs := g.snapshotSurfaces()
	if len(g.e.b) <= HeaderSize {
		for _, s := range surfs {
			s.touchedInBatch = false
		}
		g.clearSurfScratch()
		return nil
	}
	g.snapshotVertsForSplit()
	g.batchUse.ObserveNow(len(g.e.b))
	batch := g.finishBatch(surfs)
	g.clearSurfScratch()
	err := g.t.Send(batch, false)
	g.reset()
	if err != nil {
		return g.lose("Send", err)
	}
	return nil
}

func (g *Graphics) newID() uint32 {
	g.next++
	if g.next == 0 {
		g.next++
	}
	return g.next
}

func (g *Graphics) Initialize() error            { return nil }
func (g *Graphics) ColorSpace() color.ColorSpace { return color.ColorSpace(g.info.ColorSpace) }
func (g *Graphics) Begin() error {
	g.clearVerts()
	return g.lostErr()
}
func (g *Graphics) MaxImageSize() int             { return g.info.MaxImageSize }
func (g *Graphics) FlipsY() bool                  { return g.info.FlipsY }
func (g *Graphics) ClipSpaceDepthZeroToOne() bool { return true }

// Capabilities reports the remote driver's immutable capabilities.
// Remote encoding does not support 3D shaders or depth/cull state.
func (g *Graphics) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            g.MaxImageSize(),
		FlipsY:                  g.FlipsY(),
		ClipSpaceDepthZeroToOne: g.ClipSpaceDepthZeroToOne(),
		NeedsClearingScreen:     g.NeedsClearingScreen(),
		SupportsA8:              g.info.A8,
		Supports3D:              false,
	}
}

// Trim releases oversized idle batch and damage scratch buffers.
func (g *Graphics) Trim() error {
	g.batchUse = recent.Peak{}
	if len(g.e.b) <= HeaderSize {
		g.e.b = make([]byte, HeaderSize)
	}
	if !g.needResendVerts {
		g.savedVerts = nil
		g.savedIdxs = nil
	}
	surfs := g.snapshotSurfaces()
	for _, s := range surfs {
		s.damageM.Lock()
		if len(s.damage) == 0 && cap(s.damage) > 0 {
			s.damage = nil
		}
		s.damageM.Unlock()
	}
	g.clearSurfScratch()
	g.surfScratch = nil
	g.screenScratch = nil
	return nil
}

// Close releases encoder scratch buffers idempotently. A latched transport failure stays latched.
func (g *Graphics) Close() error {
	g.e.b = nil
	g.clearVerts()
	g.savedVerts = nil
	g.savedIdxs = nil
	g.surfScratch = nil
	g.screenScratch = nil
	g.lastInternalVer = 0
	g.lastInternalDstID = 0
	g.lastUserVer = 0
	g.lastUserShaderID = 0
	g.surfacesM.Lock()
	surfs := make([]*Surface, 0, len(g.surfaces))
	for _, s := range g.surfaces {
		surfs = append(surfs, s)
	}
	clear(g.surfaces)
	g.surfacesM.Unlock()
	for _, s := range surfs {
		s.screen = nil
		s.drawn = false
		s.createdOnWire = false
		s.touchedInBatch = false
		s.damageM.Lock()
		s.damage = nil
		s.damaged = false
		s.damageAll = false
		s.pendingKept = false
		s.damageM.Unlock()
	}
	return nil
}

// NeedsClearingScreen reports true: the viewer's target holds the last frame, which a frame the
// app does not draw over (the first one at a new size) must not show.
func (g *Graphics) NeedsClearingScreen() bool { return true }

func (g *Graphics) SupportsPixelFormat(format graphicsdriver.PixelFormat) bool {
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		return true
	case graphicsdriver.PixelFormatA8:
		return g.info.A8
	}
	return false
}

// End ships the batch at the end of a frame. An intermediate flush ships nothing: the viewer
// replays a frame's commands in order all the same, and one batch a frame costs least.
func (g *Graphics) End(mode graphicsdriver.FlushMode) error {
	g.clearVerts()
	if err := g.lostErr(); err != nil {
		g.discardBatch()
		return err
	}
	if mode == graphicsdriver.FlushModeIntermediate {
		return nil
	}
	surfs := g.snapshotSurfaces()
	anyPresent := false
	// Retire any recorded damage on every surface at every final End, even when the batch is
	// header-only and returns early, so an unpresented frame's hint cannot leak into a later
	// presentation.
	for _, s := range surfs {
		present := mode == graphicsdriver.FlushModePresent && s.screen != nil && s.drawn
		s.damageM.Lock()
		if present {
			anyPresent = true
			g.e.u8(opPresent)
			g.e.u32(s.id)
			g.e.u32(s.screen.id)
			if s.damageAll || s.pendingKept || !s.damaged {
				g.e.u32(allDamaged)
			} else {
				g.e.u32(uint32(len(s.damage)))
				for _, r := range s.damage {
					g.e.rect(r)
				}
			}
			s.drawn = false
			s.touchedInBatch = true
		}
		if mode == graphicsdriver.FlushModePresent {
			s.resetDamageLocked()
		} else if s.screen != nil && s.drawn {
			// FlushModeEndFrame leaves unpresented screen draws in s.screen for a later present.
			// Keep accumulated partial damage so subsequent frames union with it, and promote an
			// unpresented full-screen update (pendingKept or no SetDamage) to damageAll so a later
			// frame's partial SetDamage cannot narrow it. When !s.drawn, do not reset damage here
			// because Flush(false) can run FlushModeEndFrame asynchronously after the app goroutine
			// has already recorded the next frame's damage.
			if !s.damageAll && (s.pendingKept || !s.damaged) {
				s.setDamageAllLocked()
			}
		}
		s.damageM.Unlock()
	}
	if !anyPresent && len(g.e.b) == HeaderSize {
		for _, s := range surfs {
			s.touchedInBatch = false
		}
		g.clearSurfScratch()
		return nil
	}
	g.batchUse.ObserveNow(len(g.e.b))
	batch := g.finishBatch(surfs)
	g.clearSurfScratch()
	err := g.t.Send(batch, anyPresent)
	g.reset()
	if err != nil {
		return g.lose("Send", err)
	}
	return nil
}

func (s *Surface) resetDamageLocked() {
	if cap(s.damage) > 64 {
		s.damage = nil
	} else {
		s.damage = s.damage[:0]
	}
	s.damaged = false
	s.damageAll = false
	s.pendingKept = false
}

func (s *Surface) setDamageAllLocked() {
	if cap(s.damage) > 64 {
		s.damage = nil
	} else {
		s.damage = s.damage[:0]
	}
	s.damaged = false
	s.damageAll = true
	s.pendingKept = false
}

func (g *Graphics) SetVertices(vertices []float32, indices []uint32) error {
	if err := g.lostErr(); err != nil {
		return err
	}
	g.e.b = slices.Grow(g.e.b, 1+7+4*len(vertices)+7+4*len(indices))
	g.e.u8(opSetVertices)
	g.e.f32s(vertices)
	g.vertEnd = len(g.e.b)
	g.vertStart = g.vertEnd - 4*len(vertices)
	g.e.u32s(indices)
	g.idxEnd = len(g.e.b)
	g.idxStart = g.idxEnd - 4*len(indices)
	g.hasVerts = true
	g.needResendVerts = false
	return nil
}

func (g *Graphics) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	if err := g.lostErr(); err != nil {
		return nil, err
	}
	if width < 1 || height < 1 || width > g.info.MaxImageSize || height > g.info.MaxImageSize {
		return nil, fmt.Errorf("remote: image size %dx%d out of range [1, %d]", width, height, g.info.MaxImageSize)
	}
	if !g.SupportsPixelFormat(format) {
		return nil, fmt.Errorf("remote: unsupported pixel format %s", format)
	}
	i := &Image{g: g, id: g.newID(), width: width, height: height, format: format}
	g.e.u8(opNewImage)
	g.e.u32(i.id)
	g.e.u32(uint32(width))
	g.e.u32(uint32(height))
	g.e.u8(uint8(format))
	return i, nil
}

func (g *Graphics) NewDepthImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return nil, errors.New("remote: depth images are not supported")
}

// NewSurface returns a surface for a viewer window. desc.Kind must be SurfaceKindRemote;
// desc.RemoteID identifies the surface (0 defaults to 1).
func (g *Graphics) NewSurface(desc graphicsdriver.SurfaceDescriptor) (graphicsdriver.Surface, error) {
	if desc.Kind != graphicsdriver.SurfaceKindRemote {
		return nil, fmt.Errorf("remote: NewSurface needs SurfaceKindRemote but got %s", desc.Kind)
	}
	if desc.Transparent {
		return nil, errors.New("remote: a transparent window is not supported")
	}
	id := desc.RemoteID
	if id == 0 {
		id = 1
	}
	g.surfacesM.Lock()
	defer g.surfacesM.Unlock()
	if g.surfaces == nil {
		g.surfaces = map[uint32]*Surface{}
	}
	if _, exists := g.surfaces[id]; exists {
		return nil, fmt.Errorf("remote: surface %d already exists", id)
	}
	if len(g.surfaces) >= MaxSurfaces {
		return nil, fmt.Errorf("remote: more than %d surfaces", MaxSurfaces)
	}
	s := &Surface{g: g, id: id}
	g.surfaces[id] = s
	return s, nil
}

func (g *Graphics) NewShader(desc *graphicsdriver.ShaderDescriptor) (graphicsdriver.Shader, error) {
	if err := g.lostErr(); err != nil {
		return nil, err
	}
	if desc == nil || desc.WGSL == nil {
		return nil, errors.New("remote: the shader descriptor has no WGSL source to send")
	}
	if desc.Is3D {
		return nil, errors.New("remote: 3D shaders are not supported")
	}
	s := &Shader{g: g, id: g.newID()}
	g.e.u8(opNewShader)
	g.e.u32(s.id)
	g.e.u32(uint32(desc.TextureCount))
	g.e.bytes(desc.WGSL)
	return s, nil
}

func idOf(i graphicsdriver.Image) uint32 {
	if i == nil {
		return 0
	}
	return i.(*Image).id
}

func (g *Graphics) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, sh graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if err := g.lostErr(); err != nil {
		return err
	}
	if renderState != (graphicsdriver.RenderState{}) {
		return errors.New("remote: 3D depth/cull render state is not supported")
	}
	if g.needResendVerts {
		g.e.b = slices.Grow(g.e.b, 1+7+len(g.savedVerts)+7+len(g.savedIdxs))
		g.e.u8(opSetVertices)
		g.e.bytes(g.savedVerts)
		g.vertEnd = len(g.e.b)
		g.vertStart = g.vertEnd - len(g.savedVerts)
		g.e.bytes(g.savedIdxs)
		g.idxEnd = len(g.e.b)
		g.idxStart = g.idxEnd - len(g.savedIdxs)
		g.hasVerts = true
		g.needResendVerts = false
	}
	d := dst.(*Image)
	if d.screen && d.surface != nil {
		d.surface.drawn = true
		d.surface.touchedInBatch = true
	}
	shID := sh.(*Shader).id
	var uFlags uint8
	if len(uniforms) >= graphics.PreservedUniformDwordCount {
		if versions.Internal != 0 && g.lastInternalVer == versions.Internal && g.lastInternalDstID == d.id {
			uFlags |= drawUniformReuseInternal
		}
		if versions.User != 0 && g.lastUserVer == versions.User && g.lastUserShaderID == shID {
			uFlags |= drawUniformReuseUser
		}
	}
	nRegions := len(dstRegions)
	const headerLen = 1 + 4 + 4*graphics.ShaderSrcImageCount + 4 + 4
	fixedLen := headerLen + 20*nRegions + 27
	var uniformBytes int
	switch uFlags {
	case 0:
		uniformBytes = 7 + 4*len(uniforms)
	case drawUniformReuseInternal:
		uniformBytes = 7 + 4*(len(uniforms)-graphics.PreservedUniformDwordCount)
	case drawUniformReuseUser:
		uniformBytes = 7 + 4*graphics.PreservedUniformDwordCount
	}
	g.e.b = slices.Grow(g.e.b, fixedLen+uniformBytes)

	start := len(g.e.b)
	b := g.e.b[start : start+fixedLen]
	b[0] = opDrawTriangles
	binary.LittleEndian.PutUint32(b[1:], d.id)
	p := 5
	for _, s := range srcs {
		binary.LittleEndian.PutUint32(b[p:], idOf(s))
		p += 4
	}
	binary.LittleEndian.PutUint32(b[p:], shID)
	binary.LittleEndian.PutUint32(b[p+4:], uint32(nRegions))
	p += 8
	for _, r := range dstRegions {
		binary.LittleEndian.PutUint32(b[p:], uint32(int32(r.Region.Min.X)))
		binary.LittleEndian.PutUint32(b[p+4:], uint32(int32(r.Region.Min.Y)))
		binary.LittleEndian.PutUint32(b[p+8:], uint32(int32(r.Region.Max.X)))
		binary.LittleEndian.PutUint32(b[p+12:], uint32(int32(r.Region.Max.Y)))
		binary.LittleEndian.PutUint32(b[p+16:], uint32(r.IndexCount))
		p += 20
	}
	binary.LittleEndian.PutUint32(b[p:], uint32(indexOffset))
	b[p+4] = uint8(blend.BlendFactorSourceRGB)
	b[p+5] = uint8(blend.BlendFactorSourceAlpha)
	b[p+6] = uint8(blend.BlendFactorDestinationRGB)
	b[p+7] = uint8(blend.BlendFactorDestinationAlpha)
	b[p+8] = uint8(blend.BlendOperationRGB)
	b[p+9] = uint8(blend.BlendOperationAlpha)
	b[p+10] = uFlags
	binary.LittleEndian.PutUint64(b[p+11:], versions.Internal)
	binary.LittleEndian.PutUint64(b[p+19:], versions.User)
	g.e.b = g.e.b[:start+fixedLen]
	switch uFlags {
	case 0:
		g.e.u32s(uniforms)
	case drawUniformReuseInternal:
		g.e.u32s(uniforms[graphics.PreservedUniformDwordCount:])
	case drawUniformReuseUser:
		g.e.u32s(uniforms[:graphics.PreservedUniformDwordCount])
	case drawUniformKnownFlags:
		// Both blocks reused; omit uniform array.
	}
	if len(uniforms) >= graphics.PreservedUniformDwordCount {
		if versions.Internal != 0 {
			g.lastInternalVer = versions.Internal
			g.lastInternalDstID = d.id
		} else {
			g.lastInternalVer = 0
			g.lastInternalDstID = 0
		}
		if versions.User != 0 {
			g.lastUserVer = versions.User
			g.lastUserShaderID = shID
		} else {
			g.lastUserVer = 0
			g.lastUserShaderID = 0
		}
	}
	return nil
}

// Surface is a viewer window. Its screen image is the viewer's target, which keeps the last
// frame, across a restart of the app too.
type Surface struct {
	g  *Graphics
	id uint32

	// Render-thread state.
	screen         *Image
	drawn          bool
	createdOnWire  bool
	touchedInBatch bool

	// damageM guards the accumulated damage hint for the next final End. Kept and SetDamage run
	// on the app goroutine while End runs on the render thread. Multiple logical frames can
	// coalesce into a single final End: multiple SetDamage calls union their rectangles, while
	// SetDamage(nil) or any Kept screen frame without a SetDamage call widens the batch to full
	// damage (damageAll). Every final End retires the recorded damage conservatively.
	damageM     sync.Mutex
	damage      []image.Rectangle
	damaged     bool
	damageAll   bool
	pendingKept bool
}

func (s *Surface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	g := s.g
	if err := g.lostErr(); err != nil {
		return nil, err
	}
	if width < 1 || height < 1 || width > g.info.MaxImageSize || height > g.info.MaxImageSize {
		return nil, fmt.Errorf("remote: screen size %dx%d out of range [1, %d]", width, height, g.info.MaxImageSize)
	}
	if s.touchedInBatch {
		if err := g.flushSplit(); err != nil {
			return nil, err
		}
	}
	i := &Image{g: g, surface: s, id: g.newID(), width: width, height: height, screen: true}
	g.e.u8(opNewScreenImage)
	g.e.u32(s.id)
	g.e.u32(i.id)
	g.e.u32(uint32(width))
	g.e.u32(uint32(height))
	replacing := s.createdOnWire
	s.screen = i
	s.drawn = false
	s.createdOnWire = true
	s.touchedInBatch = true
	// Clear stale partial or empty damage recorded on a prior screen. When replacing an existing
	// screen (resize/recreate), widen to damageAll so a coalesced partial SetDamage cannot narrow
	// the first presentation of the replacement screen.
	s.damageM.Lock()
	if replacing {
		s.setDamageAllLocked()
	} else {
		s.resetDamageLocked()
	}
	s.damageM.Unlock()
	return i, nil
}

// FlipsY reports the viewer's answer for an offscreen image: the target is one.
func (s *Surface) FlipsY() bool { return s.g.info.FlipsY }

func (s *Surface) Dispose() {
	g := s.g
	if g.lost == nil && s.createdOnWire && s.touchedInBatch {
		_ = g.flushSplit()
	}
	g.surfacesM.Lock()
	if g.surfaces[s.id] == s {
		delete(g.surfaces, s.id)
	}
	g.surfacesM.Unlock()
	if !s.createdOnWire || g.lost != nil {
		s.screen = nil
		s.drawn = false
		s.createdOnWire = false
		s.touchedInBatch = false
		return
	}
	g.e.u8(opDisposeSurface)
	g.e.u32(s.id)
	s.screen = nil
	s.drawn = false
	s.createdOnWire = false
	s.touchedInBatch = false
	// Ship opDisposeSurface immediately so host.Surface.DisposeSync completes transmission
	// before the caller sends CloseWindow or tears down the host window.
	_ = g.flushSplit()
}

// Kept reports true: the viewer's target keeps the last frame. Recording a pending Kept frame
// ensures that if a screen frame omits SetDamage (defaulting to full-screen damage), any other
// frame coalesced into the same final End cannot narrow the emitted damage below full-screen.
func (s *Surface) Kept() bool {
	s.damageM.Lock()
	if s.pendingKept {
		// A previous Kept frame ended without calling SetDamage, so its changes cover the whole screen.
		s.damageAll = true
		s.damage = s.damage[:0]
		s.damaged = false
	}
	s.pendingKept = true
	s.damageM.Unlock()
	return true
}

// SetDamage records what the frame being drawn changes, for its Present. If damage from an
// earlier frame whose final End has not yet run is still recorded, SetDamage unions the
// rectangles conservatively; a nil slice marks the whole screen damaged.
func (s *Surface) SetDamage(rects []image.Rectangle) {
	s.damageM.Lock()
	defer s.damageM.Unlock()
	s.pendingKept = false
	if rects == nil {
		s.damageAll = true
		s.damage = s.damage[:0]
		s.damaged = false
		return
	}
	if s.damageAll {
		return
	}
	if s.damaged {
		s.damage = append(s.damage, rects...)
	} else {
		s.damage = append(s.damage[:0], rects...)
		s.damaged = true
	}
}

// Image is an image of the app's, made on the viewer's side by the replay.
type Image struct {
	g             *Graphics
	surface       *Surface
	id            uint32
	width, height int
	format        graphicsdriver.PixelFormat
	screen        bool
	disposed      bool
}

func (i *Image) Dispose() {
	if i.disposed {
		return
	}
	i.disposed = true
	g := i.g
	if g.lost == nil && i.screen && i.surface != nil && i.surface.touchedInBatch {
		_ = g.flushSplit()
	}
	if i.screen && i.surface != nil && i.surface.screen == i {
		i.surface.screen = nil
		i.surface.drawn = false
	}
	if g.lost != nil {
		return
	}
	g.e.u8(opDisposeImage)
	g.e.u32(i.id)
}

func (i *Image) WritePixels(args []graphicsdriver.PixelsArgs) error {
	g := i.g
	if err := g.lostErr(); err != nil {
		return err
	}
	total := 1 + 4 + 4
	for _, a := range args {
		total += 16 + 7 + len(a.Pixels)
	}
	g.e.b = slices.Grow(g.e.b, total)
	g.e.u8(opWritePixels)
	g.e.u32(i.id)
	g.e.u32(uint32(len(args)))
	for _, a := range args {
		g.e.rect(a.Region)
		g.e.bytes(a.Pixels)
	}
	return nil
}

// ReadPixels is a round trip: it ships the batch so far and waits for the viewer's answer.
func (i *Image) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	g := i.g
	if err := g.lostErr(); err != nil {
		return err
	}
	if i.screen && i.surface != nil {
		i.surface.touchedInBatch = true
	}
	regions := make([]image.Rectangle, len(args))
	dsts := make([][]byte, len(args))
	for k, a := range args {
		regions[k], dsts[k] = a.Region, a.Pixels
	}
	g.snapshotVertsForSplit()
	g.batchUse.ObserveNow(len(g.e.b))
	surfs := g.snapshotSurfaces()
	batch := g.finishBatch(surfs)
	g.clearSurfScratch()
	err := g.t.ReadPixels(batch, i.id, regions, dsts)
	g.reset()
	if err != nil {
		return g.lose("ReadPixels", err)
	}
	return nil
}

func (i *Image) ClearDepth(depth float32, region image.Rectangle) error {
	return nil
}

// Shader is a shader of the app's, compiled again on the viewer's side.
type Shader struct {
	g        *Graphics
	id       uint32
	disposed bool
}

func (s *Shader) Dispose() {
	if s.disposed {
		return
	}
	s.disposed = true
	g := s.g
	if g.lost != nil {
		return
	}
	g.e.u8(opDisposeShader)
	g.e.u32(s.id)
}
