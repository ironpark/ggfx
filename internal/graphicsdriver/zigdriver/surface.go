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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

type frameTrackFixup struct {
	trackIdx int
	valOff   int
	timeOff  int
	hasTimes bool
}

// motionScratch holds reusable buffers for Surface.SetMotionLayers so steady-state calls avoid
// heap allocations. Pointer-bearing slices are cleared immediately after each call.
type motionScratch struct {
	ids         map[uint64]struct{}
	layers      []MotionLayer
	extended    []motionLayerWithFade
	tracks      []MotionTrack
	eases       []MotionEase
	frames      []MotionFramePixels
	frameVals   []float32
	frameTimes  []float32
	frameAts    []float64
	frameFixups []frameTrackFixup
}

func (sc *motionScratch) reset() {
	if sc.ids != nil {
		clear(sc.ids)
	}
	clear(sc.layers)
	sc.layers = sc.layers[:0]
	clear(sc.extended)
	sc.extended = sc.extended[:0]
	clear(sc.tracks)
	sc.tracks = sc.tracks[:0]
	sc.eases = sc.eases[:0]
	clear(sc.frames)
	sc.frames = sc.frames[:0]
	sc.frameVals = sc.frameVals[:0]
	sc.frameTimes = sc.frameTimes[:0]
	sc.frameAts = sc.frameAts[:0]
	sc.frameFixups = sc.frameFixups[:0]
}

// Surface implements graphicsdriver.Surface and optional surface capabilities
// (KeptSurface, KeptResetter, DamagedSurface, WindowStateSurface, ReadableSurface, LoopedSurface,
// MotionSurface),
// honoring the SurfaceCaps flags reported by the active native backend.
type Surface struct {
	g        *Graphics
	id       uint64
	caps     SurfaceCaps
	disposed atomic.Bool

	// Protected by g.surfacesMu. damageRects is reused across frames;
	// damageFull records that the caller passed nil (the whole surface).
	damageDirty bool
	damageFull  bool
	damageRects []image.Rectangle

	// Protected by motionMu. Reused across SetMotionLayers calls.
	motionMu      sync.Mutex
	motionScratch motionScratch
}

var (
	_ graphicsdriver.Surface                = (*Surface)(nil)
	_ graphicsdriver.KeptSurface            = (*Surface)(nil)
	_ graphicsdriver.KeptResetter           = (*Surface)(nil)
	_ graphicsdriver.DamagedSurface         = (*Surface)(nil)
	_ graphicsdriver.WindowStateSurface     = (*Surface)(nil)
	_ graphicsdriver.UnderlaySurface        = (*Surface)(nil)
	_ graphicsdriver.DCompSurface           = (*Surface)(nil)
	_ graphicsdriver.DCompBackgroundSurface = (*Surface)(nil)
	_ graphicsdriver.ReadableSurface        = (*Surface)(nil)
	_ graphicsdriver.LoopedSurface          = (*Surface)(nil)
	_ graphicsdriver.MotionSurface          = (*Surface)(nil)
)

func toABISurfaceDesc(backend uint32, desc graphicsdriver.SurfaceDescriptor) (SurfaceDesc, error) {
	if err := desc.Validate(); err != nil {
		return SurfaceDesc{}, err
	}

	var kind uint32
	var h1, h2 uint64

	switch desc.Kind {
	case graphicsdriver.SurfaceKindNSView:
		if backend != BackendMetal && backend != BackendNull {
			return SurfaceDesc{}, fmt.Errorf("%w: NSView surface requires Metal backend", ErrUnsupported)
		}
		kind = SurfaceKindNSView
		h1 = uint64(desc.NSView)
	case graphicsdriver.SurfaceKindHWND:
		if backend != BackendDX12 && backend != BackendNull {
			return SurfaceDesc{}, fmt.Errorf("%w: HWND surface requires DX12 backend", ErrUnsupported)
		}
		kind = SurfaceKindHWND
		h1 = uint64(desc.HWND)
	case graphicsdriver.SurfaceKindX11:
		if backend != BackendVulkan && backend != BackendNull {
			return SurfaceDesc{}, fmt.Errorf("%w: X11 surface requires Vulkan backend", ErrUnsupported)
		}
		kind = SurfaceKindX11
		h1 = uint64(desc.X11.Display)
		h2 = uint64(desc.X11.Window)
	case graphicsdriver.SurfaceKindWayland:
		if backend != BackendVulkan && backend != BackendNull {
			return SurfaceDesc{}, fmt.Errorf("%w: Wayland surface requires Vulkan backend", ErrUnsupported)
		}
		kind = SurfaceKindWayland
		h1 = uint64(desc.Wayland.Display)
		h2 = uint64(desc.Wayland.Surface)
	default:
		return SurfaceDesc{}, fmt.Errorf("%w: surface kind %s is not supported", ErrUnsupported, desc.Kind)
	}

	var flags uint32
	if desc.Transparent {
		flags |= SurfaceFlagTransparent
	}

	return SurfaceDesc{
		StructSize: uint32(unsafe.Sizeof(SurfaceDesc{})),
		Kind:       kind,
		Flags:      flags,
		Handle1:    h1,
		Handle2:    h2,
	}, nil
}

// NewSurface implements graphicsdriver.Graphics. Called on the OS main thread.
func (g *Graphics) NewSurface(desc graphicsdriver.SurfaceDescriptor) (graphicsdriver.Surface, error) {
	if g.closed.Load() {
		return nil, ErrClosed
	}

	sd, err := toABISurfaceDesc(g.caps.Backend, desc)
	if err != nil {
		return nil, err
	}

	var handle uint64
	var scaps SurfaceCaps

	g.devMu.RLock()
	defer g.devMu.RUnlock()
	if g.closed.Load() || g.dev == 0 {
		return nil, ErrClosed
	}

	g.mainErrMu.Lock()
	g.mainErrBuf[0] = 0
	st := g.lib.surfaceCreate(g.dev, &sd, &handle, &scaps, &g.mainErrBuf[0], uintptr(len(g.mainErrBuf)))
	runtime.KeepAlive(&sd)
	runtime.KeepAlive(&handle)
	runtime.KeepAlive(&scaps)
	err = statusToError("surface_create", st, g.mainErrBuf[:])
	g.mainErrMu.Unlock()
	if err != nil {
		return nil, err
	}
	if handle == 0 {
		return nil, fmt.Errorf("%w: surface_create returned null surface handle", ErrInternal)
	}

	s := &Surface{
		g:    g,
		id:   handle,
		caps: scaps,
	}
	g.surfacesMu.Lock()
	g.surfaces = append(g.surfaces, s)
	g.surfacesMu.Unlock()
	return s, nil
}

// NewScreenImage implements graphicsdriver.Surface. Called on the render thread.
func (s *Surface) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	if s.g.closed.Load() {
		return nil, ErrClosed
	}
	if s.disposed.Load() {
		return nil, ErrUnknownHandle
	}
	graphicsdriver.CheckSize("zigdriver", width, height, s.g.MaxImageSize())

	id := s.g.imageIDs.alloc()
	cur := s.g.ring.cur()
	cur.encodeNewScreenImage(id, s.id, uint32(width), uint32(height))
	img := &Image{
		g:              s.g,
		id:             id,
		width:          width,
		height:         height,
		internalWidth:  width,
		internalHeight: height,
		format:         graphicsdriver.PixelFormatRGBA8,
		screen:         true,
	}
	cur.createdImages = append(cur.createdImages, img)
	return img, nil
}

// FlipsY implements graphicsdriver.Surface.
func (s *Surface) FlipsY() bool {
	return s.caps.Flags&SurfaceCapFlagFlipsY != 0
}

// Readable implements graphicsdriver.ReadableSurface.
func (s *Surface) Readable() bool {
	return s.caps.Flags&SurfaceCapFlagReadable != 0
}

// Kept implements graphicsdriver.KeptSurface.
func (s *Surface) Kept() bool {
	if s.caps.Flags&SurfaceCapFlagKept == 0 || s.disposed.Load() {
		return false
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return false
	}
	return s.g.lib.surfaceKept(s.g.dev, s.id) != 0
}

// ResetKept implements graphicsdriver.KeptResetter.
func (s *Surface) ResetKept() {
	if s.caps.Flags&SurfaceCapFlagKept == 0 || s.disposed.Load() {
		return
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return
	}
	s.g.lib.surfaceResetKept(s.g.dev, s.id)
}

// SetDamage implements graphicsdriver.DamagedSurface.
func (s *Surface) SetDamage(rects []image.Rectangle) {
	if s.caps.Flags&SurfaceCapFlagDamage == 0 || s.disposed.Load() || s.g.closed.Load() {
		return
	}
	s.g.surfacesMu.Lock()
	s.damageFull = rects == nil
	s.damageRects = s.damageRects[:0]
	for _, r := range rects {
		r = r.Canon()
		if r.Min.X < 0 {
			r.Min.X = 0
		}
		if r.Min.Y < 0 {
			r.Min.Y = 0
		}
		if r.Empty() {
			continue
		}
		s.damageRects = append(s.damageRects, r)
	}
	s.damageDirty = true
	s.g.surfacesMu.Unlock()
}

// SupportsLoops implements graphicsdriver.LoopedSurface: whether the native driver shows
// compositor-driven loops over this surface. Safe to call from any goroutine.
func (s *Surface) SupportsLoops() bool {
	if s.disposed.Load() {
		return false
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceSetLoops == 0 {
		return false
	}
	return s.g.lib.surfaceSupportsLoops(s.g.dev, s.id) != 0
}

// SetLoops implements graphicsdriver.LoopedSurface. The native driver copies the loops and
// their sprites' pixels before this returns and shows them with the surface's next present.
// It reports false when the surface shows no loops. Safe to call from any goroutine.
func (s *Surface) SetLoops(loops []graphicsdriver.NativeLoop) bool {
	if s.disposed.Load() {
		return false
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceSetLoops == 0 {
		return false
	}
	var native []NativeLoop
	if len(loops) > 0 {
		native = make([]NativeLoop, 0, len(loops))
	}
	for i := range loops {
		lp := &loops[i]
		n := NativeLoop{
			ID:           lp.ID,
			Bounds:       nativeRect(lp.Bounds),
			Clip:         nativeRect(lp.Clip),
			Scale:        lp.Scale,
			SpriteID:     lp.SpriteID,
			Color:        [4]uint8{lp.Color.R, lp.Color.G, lp.Color.B, lp.Color.A},
			ClipRadius:   lp.ClipRadius,
			CornerRadius: lp.CornerRadius,
			MinOpacity:   lp.MinOpacity,
			HopPx:        lp.HopPx,
		}
		switch lp.Kind {
		case graphicsdriver.NativeLoopRotate:
			n.Kind = NativeLoopRotate
		case graphicsdriver.NativeLoopPulse:
			n.Kind = NativeLoopPulse
		case graphicsdriver.NativeLoopHop:
			n.Kind = NativeLoopHop
		default:
			// A kind the native driver does not know is shown still.
			n.Kind = ^uint32(0)
		}
		if lp.Period > 0 {
			n.PeriodNs = uint64(lp.Period)
		}
		if lp.Phase > 0 {
			n.PhaseNs = uint64(lp.Phase)
		}
		if sp := lp.Sprite; sp != nil {
			pix, w, h, ok := nativeSprite(sp)
			if !ok {
				// A sprite with no pixels shows nothing.
				continue
			}
			n.Sprite, n.SpriteWidth, n.SpriteHeight, n.SpriteStride = pix, w, h, uint32(sp.Stride)
		}
		native = append(native, n)
	}
	st := s.g.lib.surfaceSetLoops(s.g.dev, s.id, native)
	runtime.KeepAlive(loops)
	return st == StatusOK
}

// nativeSprite returns where the pixels of sp within its bounds start and their size, or false
// for an image with no pixels, or fewer than its bounds say.
func nativeSprite(sp *image.RGBA) (pix unsafe.Pointer, w, h uint32, ok bool) {
	b := sp.Bounds()
	if b.Empty() || sp.Stride < b.Dx()*4 {
		return nil, 0, 0, false
	}
	first := sp.PixOffset(b.Min.X, b.Min.Y)
	if first < 0 || len(sp.Pix)-first < (b.Dy()-1)*sp.Stride+b.Dx()*4 {
		return nil, 0, 0, false
	}
	return unsafe.Pointer(&sp.Pix[first]), uint32(b.Dx()), uint32(b.Dy()), true
}

func packMotionColorRGBA(c color.NRGBA) uint32 {
	return uint32(c.R) | uint32(c.G)<<8 | uint32(c.B)<<16 | uint32(c.A)<<24
}

func motionTint(c color.NRGBA) color.NRGBA {
	if c == (color.NRGBA{}) {
		return color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	}
	return c
}

func finite32(a, b, c, d float32) bool {
	return !(math.IsNaN(float64(a)) || math.IsInf(float64(a), 0) ||
		math.IsNaN(float64(b)) || math.IsInf(float64(b), 0) ||
		math.IsNaN(float64(c)) || math.IsInf(float64(c), 0) ||
		math.IsNaN(float64(d)) || math.IsInf(float64(d), 0))
}

// MotionCaps implements graphicsdriver.MotionSurface: what of motion layers the native driver
// shows over this surface. Safe to call from any goroutine.
func (s *Surface) MotionCaps() graphicsdriver.MotionCaps {
	if s.disposed.Load() {
		return graphicsdriver.MotionCaps{}
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceSetMotionLayers == 0 {
		return graphicsdriver.MotionCaps{}
	}
	caps := s.g.lib.surfaceMotionCaps(s.g.dev, s.id)
	return graphicsdriver.MotionCaps{
		Tracks:          caps&MotionCapsTracks != 0,
		Images:          caps&MotionCapsImages != 0,
		CommitNow:       caps&MotionCapsCommitNow != 0,
		Frames:          caps&MotionCapsFrames != 0,
		ClipFade:        caps&MotionCapsClipFade != 0,
		ResidentSprites: caps&MotionCapsResidentSprites != 0 && s.g.lib.fnSurfaceHasMotionSprite != 0 && s.g.lib.fnSurfaceMotionFramesCount != 0,
	}
}

// HasMotionSprite implements graphicsdriver.MotionSurface: whether the native driver currently
// holds a GPU-resident sprite or flip book for (id, version) in this surface's pending layers or
// GPU caches. Safe to call from any goroutine.
func (s *Surface) HasMotionSprite(id, version uint64) bool {
	if id == 0 || version == 0 || s.disposed.Load() {
		return false
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceHasMotionSprite == 0 {
		return false
	}
	return s.g.lib.surfaceHasMotionSprite(s.g.dev, s.id, id, version) != 0
}

// SetMotionLayers implements graphicsdriver.MotionSurface. The native driver copies what it keeps
// of the layers before this returns, and shows them with the surface's next present or, with
// MotionNow, at once. It reports false, and changes nothing, when the surface cannot show layers
// such as these. Safe to call from any goroutine.
func (s *Surface) SetMotionLayers(layers []graphicsdriver.MotionLayer, commit graphicsdriver.MotionCommit) bool {
	if s.disposed.Load() {
		return false
	}
	var flags uint32
	switch commit {
	case graphicsdriver.MotionWithFrame:
	case graphicsdriver.MotionNow:
		flags = MotionCommitNow
	default:
		return false
	}

	if len(layers) == 0 {
		s.g.devMu.RLock()
		defer s.g.devMu.RUnlock()
		if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceSetMotionLayers == 0 {
			return false
		}
		return setNativeMotionLayers(s.g.lib, s.g.dev, s.id, []MotionLayer(nil), flags) == StatusOK
	}

	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if s.disposed.Load() {
		return false
	}

	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceSetMotionLayers == 0 {
		return false
	}
	var caps uint32
	if s.g.lib.fnSurfaceMotionCaps != 0 {
		caps = s.g.lib.surfaceMotionCaps(s.g.dev, s.id)
	}
	if caps == 0 {
		return false
	}
	if commit == graphicsdriver.MotionNow && caps&MotionCapsCommitNow == 0 {
		return false
	}

	sc := &s.motionScratch
	defer sc.reset()

	// Pass 1: validate layers and tracks (matching graphicsdriver.ValidMotionLayers), compute
	// required native capabilities, and total up flat scratch capacities without invoking
	// MotionFrameKeys twice.
	useMap := len(layers) > 16
	if useMap {
		if sc.ids == nil {
			sc.ids = make(map[uint64]struct{}, len(layers))
		} else {
			clear(sc.ids)
		}
	}
	var (
		required    uint32
		totalTracks int
		totalEases  int
		totalFrames int
	)
	for i := range layers {
		l := &layers[i]
		if l.Parent != 0 {
			if useMap {
				if _, ok := sc.ids[l.Parent]; !ok {
					return false
				}
			} else {
				found := false
				for k := range i {
					if layers[k].ID == l.Parent {
						found = true
						break
					}
				}
				if !found {
					return false
				}
			}
		}
		if l.ID != 0 {
			if useMap {
				if _, dup := sc.ids[l.ID]; dup {
					return false
				}
				sc.ids[l.ID] = struct{}{}
			} else {
				for k := range i {
					if layers[k].ID == l.ID {
						return false
					}
				}
			}
		}
		fade := l.ClipFade
		if !finite32(fade.Top, fade.Bottom, fade.Left, fade.Right) || min(fade.Top, fade.Bottom, fade.Left, fade.Right) < 0 {
			return false
		}
		if fade != (graphicsdriver.MotionInsets{}) {
			required |= MotionCapsClipFade
		}
		if !finite32(l.AnchorX, l.AnchorY, l.ClipRadius, l.Content.CornerRadius) || math.IsNaN(l.Scale) || math.IsInf(l.Scale, 0) {
			return false
		}
		switch l.Content.Kind {
		case graphicsdriver.MotionNone, graphicsdriver.MotionRect:
		case graphicsdriver.MotionSprite:
			if l.Content.Sprite == nil {
				if l.Content.SpriteID == 0 || l.Content.SpriteVersion == 0 {
					return false
				}
				required |= MotionCapsResidentSprites
			}
		case graphicsdriver.MotionFrames:
			required |= MotionCapsFrames
			if len(l.Content.Frames) == 0 {
				if l.Content.SpriteID == 0 || l.Content.SpriteVersion == 0 {
					return false
				}
				required |= MotionCapsResidentSprites
			} else {
				if !graphicsdriver.ValidMotionFrames(l.Content.Frames) {
					return false
				}
				totalFrames += len(l.Content.Frames)
			}
		default:
			// MotionImage (no native driver shows it yet) or unknown content kind.
			return false
		}
		var seen [graphicsdriver.MotionPropertyCount]bool
		for j := range l.Tracks {
			t := &l.Tracks[j]
			if int(t.Property) >= graphicsdriver.MotionPropertyCount || seen[t.Property] {
				return false
			}
			seen[t.Property] = true
			if !graphicsdriver.ValidMotionTrack(t) {
				return false
			}
			if t.Property == graphicsdriver.MotionFrame {
				if l.Content.Kind != graphicsdriver.MotionFrames {
					return false
				}
				for _, e := range t.Eases {
					if e.Kind == graphicsdriver.MotionBezier {
						return false
					}
				}
			} else if len(t.Values) > 1 && t.Eases != nil {
				totalEases += len(t.Eases)
			}
		}
		if seen[graphicsdriver.MotionScale] && (seen[graphicsdriver.MotionScaleX] || seen[graphicsdriver.MotionScaleY]) {
			return false
		}
		if len(l.Tracks) > 0 {
			required |= MotionCapsTracks
		}
		totalTracks += len(l.Tracks)
	}

	if required&MotionCapsResidentSprites != 0 && (s.g.lib.fnSurfaceHasMotionSprite == 0 || s.g.lib.fnSurfaceMotionFramesCount == 0) {
		return false
	}
	if caps&required != required {
		return false
	}

	// Pre-size flat scratch buffers so no backing array reallocates while pointers into it are
	// taken. MotionFrame key buffers may grow and are bound in a fixup pass afterwards.
	useExtended := caps&MotionCapsClipFade != 0
	if useExtended {
		if cap(sc.extended) < len(layers) {
			sc.extended = make([]motionLayerWithFade, len(layers))
		} else {
			sc.extended = sc.extended[:len(layers)]
		}
	} else {
		if cap(sc.layers) < len(layers) {
			sc.layers = make([]MotionLayer, len(layers))
		} else {
			sc.layers = sc.layers[:len(layers)]
		}
	}
	if cap(sc.tracks) < totalTracks {
		sc.tracks = make([]MotionTrack, 0, totalTracks)
	}
	if cap(sc.eases) < totalEases {
		sc.eases = make([]MotionEase, 0, totalEases)
	}
	if cap(sc.frames) < totalFrames {
		sc.frames = make([]MotionFramePixels, 0, totalFrames)
	}

	// Pass 2: encode layers and tracks into scratch buffers, invoking AppendMotionFrameKeys once
	// per MotionFrame track.
	now := time.Now()
	for i := range layers {
		l := &layers[i]
		var n *MotionLayer
		if useExtended {
			f := l.ClipFade
			sc.extended[i].ClipFade = [4]float32{f.Top, f.Bottom, f.Left, f.Right}
			n = &sc.extended[i].MotionLayer
		} else {
			n = &sc.layers[i]
		}
		*n = MotionLayer{
			ID:           l.ID,
			Parent:       l.Parent,
			Frame:        Rect{X0: int32(l.Frame.Min.X), Y0: int32(l.Frame.Min.Y), X1: int32(l.Frame.Max.X), Y1: int32(l.Frame.Max.Y)},
			Clip:         nativeRect(l.Clip),
			Scale:        l.Scale,
			AnchorX:      l.AnchorX,
			AnchorY:      l.AnchorY,
			ClipRadius:   l.ClipRadius,
			CornerRadius: l.Content.CornerRadius,
			Color:        [4]uint8{l.Content.Color.R, l.Content.Color.G, l.Content.Color.B, l.Content.Color.A},
		}
		frameCount := 0
		switch l.Content.Kind {
		case graphicsdriver.MotionNone:
			n.Content = MotionContentNone
		case graphicsdriver.MotionRect:
			n.Content = MotionContentRect
		case graphicsdriver.MotionSprite:
			if l.Content.Sprite == nil {
				n.Content = MotionContentSprite
				n.SpriteID, n.SpriteVersion = l.Content.SpriteID, l.Content.SpriteVersion
			} else if pix, w, h, ok := nativeSprite(l.Content.Sprite); ok {
				n.Content = MotionContentSprite
				n.SpriteID, n.SpriteVersion = l.Content.SpriteID, l.Content.SpriteVersion
				n.Sprite, n.SpriteWidth, n.SpriteHeight, n.SpriteStride = pix, w, h, uint32(l.Content.Sprite.Stride)
			}
		case graphicsdriver.MotionFrames:
			if len(l.Content.Frames) == 0 {
				n.Content = MotionContentFrames
				n.SpriteID, n.SpriteVersion = l.Content.SpriteID, l.Content.SpriteVersion
			} else {
				frameCount = len(l.Content.Frames)
				fStart := len(sc.frames)
				var fw, fh uint32
				allOK := true
				for _, f := range l.Content.Frames {
					pix, w, h, ok := nativeSprite(f)
					if !ok {
						allOK = false
						break
					}
					sc.frames = append(sc.frames, MotionFramePixels{Pixels: pix, Stride: uint32(f.Stride)})
					fw, fh = w, h
				}
				if allOK {
					n.Content = MotionContentFrames
					n.SpriteID, n.SpriteVersion = l.Content.SpriteID, l.Content.SpriteVersion
					n.Sprite, n.SpriteWidth, n.SpriteHeight, n.SpriteStride = unsafe.Pointer(&sc.frames[fStart]), fw, fh, uint32(frameCount)
				} else {
					clear(sc.frames[fStart:])
					sc.frames = sc.frames[:fStart]
				}
			}
		}
		if len(l.Tracks) == 0 {
			continue
		}
		first := len(sc.tracks)
		for j := range l.Tracks {
			t := &l.Tracks[j]
			if t.Property == graphicsdriver.MotionFrame {
				if frameCount == 0 {
					// Resident flip book: look in earlier layers of this call first, then query
					// the native surface for the resident book's frame count.
					tint := motionTint(l.Content.Color)
					for k := range i {
						prev := &layers[k]
						if prev.Content.Kind == graphicsdriver.MotionFrames &&
							len(prev.Content.Frames) > 0 &&
							prev.Content.SpriteID == l.Content.SpriteID &&
							prev.Content.SpriteVersion == l.Content.SpriteVersion &&
							motionTint(prev.Content.Color) == tint {
							var pn *MotionLayer
							if useExtended {
								pn = &sc.extended[k].MotionLayer
							} else {
								pn = &sc.layers[k]
							}
							if pn.Content == MotionContentFrames && pn.SpriteStride > 0 {
								frameCount = int(pn.SpriteStride)
								break
							}
						}
					}
					if frameCount == 0 {
						fc := s.g.lib.surfaceMotionFramesCount(s.g.dev, s.id, l.Content.SpriteID, l.Content.SpriteVersion, packMotionColorRGBA(l.Content.Color))
						if fc == 0 {
							return false
						}
						frameCount = int(fc)
					}
					n.SpriteStride = uint32(frameCount)
				}
				vStart := len(sc.frameVals)
				tStart := len(sc.frameTimes)
				var values, times []float32
				var ok bool
				sc.frameVals, sc.frameTimes, sc.frameAts, values, times, ok = graphicsdriver.AppendMotionFrameKeys(
					sc.frameVals, sc.frameTimes, sc.frameAts, t, frameCount,
				)
				if !ok {
					return false
				}
				if n.Content != MotionContentFrames {
					// Explicit frames lacking pixels show nothing and drop their MotionFrame track,
					// after still validating key count above.
					sc.frameVals = sc.frameVals[:vStart]
					sc.frameTimes = sc.frameTimes[:tStart]
					continue
				}
				nt := MotionTrack{
					Count:    uint32(len(values)),
					Property: uint8(t.Property),
				}
				if len(values) > 1 {
					if t.Alternate {
						nt.Flags |= MotionTrackAlternate
					}
					if t.Hold {
						nt.Flags |= MotionTrackHold
					}
					if t.KeepsPhase() {
						nt.Flags |= MotionTrackKeepPhase
					}
					nt.DurationNs = uint64(t.Duration)
					nt.Repeat = t.Repeat
					if !t.Begin.IsZero() {
						nt.BeginNs = int64(t.Begin.Sub(now))
					}
				}
				sc.frameFixups = append(sc.frameFixups, frameTrackFixup{
					trackIdx: len(sc.tracks),
					valOff:   vStart,
					timeOff:  tStart,
					hasTimes: times != nil,
				})
				sc.tracks = append(sc.tracks, nt)
				continue
			}
			nt := MotionTrack{
				Values:   unsafe.Pointer(&t.Values[0]),
				Count:    uint32(len(t.Values)),
				Property: uint8(t.Property),
			}
			if len(t.Values) > 1 {
				if t.Times != nil {
					nt.Times = unsafe.Pointer(&t.Times[0])
				}
				if t.Eases != nil {
					eStart := len(sc.eases)
					for _, e := range t.Eases {
						sc.eases = append(sc.eases, MotionEase{Kind: uint32(e.Kind), X1: e.X1, Y1: e.Y1, X2: e.X2, Y2: e.Y2})
					}
					nt.Eases = unsafe.Pointer(&sc.eases[eStart])
				}
				if t.Alternate {
					nt.Flags |= MotionTrackAlternate
				}
				if t.Hold {
					nt.Flags |= MotionTrackHold
				}
				if t.KeepsPhase() {
					nt.Flags |= MotionTrackKeepPhase
				}
				nt.DurationNs = uint64(t.Duration)
				nt.Repeat = t.Repeat
				if !t.Begin.IsZero() {
					nt.BeginNs = int64(t.Begin.Sub(now))
				}
			}
			sc.tracks = append(sc.tracks, nt)
		}
		if len(sc.tracks) > first {
			n.TrackCount = uint32(len(sc.tracks) - first)
			n.Tracks = unsafe.Pointer(&sc.tracks[first])
		}
	}

	// Pass 3: bind MotionFrame track value/time pointers after all appends to sc.frameVals /
	// sc.frameTimes have finished so pointers can never dangle across reallocations.
	for _, fx := range sc.frameFixups {
		tr := &sc.tracks[fx.trackIdx]
		tr.Values = unsafe.Pointer(&sc.frameVals[fx.valOff])
		if fx.hasTimes {
			tr.Times = unsafe.Pointer(&sc.frameTimes[fx.timeOff])
		}
	}

	var st int32
	if useExtended {
		st = setNativeMotionLayers(s.g.lib, s.g.dev, s.id, sc.extended, flags)
	} else {
		st = setNativeMotionLayers(s.g.lib, s.g.dev, s.id, sc.layers, flags)
	}
	runtime.KeepAlive(layers)
	runtime.KeepAlive(sc.tracks)
	runtime.KeepAlive(sc.eases)
	runtime.KeepAlive(sc.frames)
	runtime.KeepAlive(sc.frameVals)
	runtime.KeepAlive(sc.frameTimes)
	return st == StatusOK
}

// nativeRect is r as the native driver takes rectangles; an empty r is the zero Rect.
func nativeRect(r image.Rectangle) Rect {
	if r.Empty() {
		return Rect{}
	}
	return Rect{X0: int32(r.Min.X), Y0: int32(r.Min.Y), X1: int32(r.Max.X), Y1: int32(r.Max.Y)}
}

// SetWindowState implements graphicsdriver.WindowStateSurface.
func (s *Surface) SetWindowState(liveResizing, fullscreen, hidden bool) {
	if s.disposed.Load() {
		return
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return
	}
	var flags uint32
	if liveResizing {
		flags |= WindowStateLiveResizing
	}
	if fullscreen {
		flags |= WindowStateFullscreen
	}
	if hidden {
		flags |= WindowStateHidden
	}
	s.g.lib.surfaceSetWindowState(s.g.dev, s.id, flags)
}

// SupportsUnderlay implements graphicsdriver.UnderlaySurface.
// On Metal, requires a main-thread runner and per-surface atomic transaction support so
// hooks never run off the main thread or cross surface boundaries. On DX12 DirectComposition,
// underlay compositing needs neither and is queried directly; there SupportsUnderlay may be true
// while SyncNextPresent reports false.
func (s *Surface) SupportsUnderlay() bool {
	if s.disposed.Load() {
		return false
	}
	if s.g.caps.Backend == BackendMetal && !s.g.hasMainThreadRunner() {
		return false
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return false
	}
	if s.g.caps.Backend == BackendMetal && s.g.lib.fnPresentNextOnMainThread == 0 {
		return false
	}
	return s.g.lib.surfaceSupportsUnderlay(s.g.dev, s.id) != 0
}

// SetOpaque implements graphicsdriver.UnderlaySurface.
func (s *Surface) SetOpaque(opaque bool) {
	if s.disposed.Load() {
		return
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return
	}
	s.g.lib.surfaceSetOpaque(s.g.dev, s.id, opaque)
}

// SyncNextPresent implements graphicsdriver.UnderlaySurface.
func (s *Surface) SyncNextPresent(fn func()) bool {
	if fn == nil || s.disposed.Load() || !s.g.hasMainThreadRunner() {
		return false
	}
	// How the driver ends a present with hooks; a library might lack it.
	finish := s.g.lib.fnPresentNextOnMainThread
	if s.g.caps.Backend == BackendDX12 {
		finish = s.g.lib.fnFinishSyncPresent
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || finish == 0 || s.g.lib.surfaceSupportsUnderlay(s.g.dev, s.id) == 0 {
		return false
	}
	if s.g.caps.Backend == BackendDX12 {
		return s.g.tryAppendSyncPresentHook(s, fn)
	}
	if !s.g.appendSyncPresentHookIfLive(s, fn) {
		return false
	}
	s.g.lib.surfaceRequestMainThreadPresent(s.g.dev, s.id)
	return true
}

// DCompDevice implements graphicsdriver.DCompSurface.
func (s *Surface) DCompDevice() uintptr {
	if s.disposed.Load() {
		return 0
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceDCompDevice == 0 {
		return 0
	}
	return s.g.lib.surfaceDCompDevice(s.g.dev, s.id)
}

// CreateUnderlayVisual implements graphicsdriver.DCompSurface.
func (s *Surface) CreateUnderlayVisual() (uintptr, error) {
	if s.disposed.Load() {
		return 0, ErrUnknownHandle
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return 0, ErrClosed
	}
	if s.g.lib.fnSurfaceDCompCreateUnderlayVisual == 0 {
		return 0, ErrUnsupported
	}
	var vis uintptr
	s.g.mainErrMu.Lock()
	s.g.mainErrBuf[0] = 0
	st := s.g.lib.surfaceDCompCreateUnderlayVisual(s.g.dev, s.id, &vis, &s.g.mainErrBuf[0], uintptr(len(s.g.mainErrBuf)))
	err := statusToError("surface_dcomp_create_underlay_visual", st, s.g.mainErrBuf[:])
	s.g.mainErrMu.Unlock()
	if err != nil {
		return 0, err
	}
	return vis, nil
}

// SetUnderlayVisualBounds implements graphicsdriver.DCompSurface.
func (s *Surface) SetUnderlayVisualBounds(visual uintptr, bounds, clip image.Rectangle, visible bool) error {
	if s.disposed.Load() {
		return ErrUnknownHandle
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return ErrClosed
	}
	if s.g.lib.fnSurfaceDCompSetUnderlayVisualBounds == 0 {
		return ErrUnsupported
	}
	clip, visible = underlayClip(bounds, clip, visible)
	b := clampedRect(bounds)
	c := clampedRect(clip)
	// If an explicit clip intersected bounds non-emptily, but narrowing its edges to int32
	// collapsed either axis, hide the visual rather than passing a zero-size clip (which the
	// driver interprets as "no clip" and would expose the full bounds).
	if visible && !clip.Empty() && (c.X1 <= c.X0 || c.Y1 <= c.Y0) {
		visible = false
	}
	s.g.mainErrMu.Lock()
	s.g.mainErrBuf[0] = 0
	st := s.g.lib.surfaceDCompSetUnderlayVisualBounds(
		s.g.dev,
		s.id,
		visual,
		&b, &c,
		visible,
		&s.g.mainErrBuf[0],
		uintptr(len(s.g.mainErrBuf)),
	)
	err := statusToError("surface_dcomp_set_underlay_visual_bounds", st, s.g.mainErrBuf[:])
	s.g.mainErrMu.Unlock()
	return err
}

// SetUnderlayVisualBackground implements graphicsdriver.DCompBackgroundSurface. It returns
// ErrUnsupported with a driver library that is older than the export.
func (s *Surface) SetUnderlayVisualBackground(visual uintptr, c color.Color) error {
	// c.RGBA is the caller's code, so it runs before any lock is taken.
	hasColor, rgb := underlayBackgroundRGB(c)
	if s.disposed.Load() {
		return ErrUnknownHandle
	}
	if visual == 0 {
		return ErrInvalidArgument
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return ErrClosed
	}
	if s.g.lib.fnSurfaceDCompSetUnderlayVisualBackground == 0 {
		return ErrUnsupported
	}
	// The driver may paint and wait for the GPU in this call. Its message goes to a buffer of
	// its own instead of mainErrBuf, so that the other calls that share mainErrMu, such as
	// CommitDComp and a present on the main thread, do not wait for it.
	var errBuf [256]byte
	st := s.g.lib.surfaceDCompSetUnderlayVisualBackground(
		s.g.dev,
		s.id,
		visual,
		hasColor,
		rgb,
		&errBuf[0],
		uintptr(len(errBuf)),
	)
	return statusToError("surface_dcomp_set_underlay_visual_background", st, errBuf[:])
}

// RemoveUnderlayVisual implements graphicsdriver.DCompSurface.
func (s *Surface) RemoveUnderlayVisual(visual uintptr) {
	if visual == 0 || s.disposed.Load() {
		return
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceDCompRemoveUnderlayVisual == 0 {
		return
	}
	s.g.lib.surfaceDCompRemoveUnderlayVisual(s.g.dev, s.id, visual)
}

// CommitDComp implements graphicsdriver.DCompSurface.
func (s *Surface) CommitDComp() error {
	if s.disposed.Load() {
		return ErrUnknownHandle
	}
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 {
		return ErrClosed
	}
	if s.g.lib.fnSurfaceDCompCommit == 0 {
		return ErrUnsupported
	}
	s.g.mainErrMu.Lock()
	s.g.mainErrBuf[0] = 0
	st := s.g.lib.surfaceDCompCommit(s.g.dev, s.id, &s.g.mainErrBuf[0], uintptr(len(s.g.mainErrBuf)))
	err := statusToError("surface_dcomp_commit", st, s.g.mainErrBuf[:])
	s.g.mainErrMu.Unlock()
	return err
}

// Dispose implements graphicsdriver.Surface. Called on the render thread.
func (s *Surface) Dispose() {
	if !s.disposed.CompareAndSwap(false, true) {
		return
	}
	s.g.deleteSyncPresentHook(s.id)
	s.g.surfacesMu.Lock()
	for i, existing := range s.g.surfaces {
		if existing == s {
			s.g.surfaces = slices.Delete(s.g.surfaces, i, i+1)
			break
		}
	}
	s.damageDirty = false
	s.damageRects = nil
	s.g.surfacesMu.Unlock()

	s.motionMu.Lock()
	s.motionScratch = motionScratch{}
	s.motionMu.Unlock()

	if !s.g.closed.Load() {
		s.g.queueDisposeSurface(s.id)
	}
}

// underlayBackgroundRGB converts c to the driver's background color, 0x00RRGGBB. A nil c is no
// background. The components are those of c.RGBA narrowed to 8 bits, so they are alpha-premultiplied:
// a translucent color becomes what it looks like over opaque black. Each is cut to its byte, so
// that a color whose RGBA is out of range cannot set the bits above them, which the driver rejects.
func underlayBackgroundRGB(c color.Color) (hasColor bool, rgb uint32) {
	if c == nil {
		return false, 0
	}
	r, g, b, _ := c.RGBA()
	return true, uint32(uint8(r>>8))<<16 | uint32(uint8(g>>8))<<8 | uint32(uint8(b>>8))
}

// underlayClip intersects a non-empty clip with bounds before either is narrowed to int32, where
// the driver reads an empty clip as "no clip". A clip that misses bounds entirely hides the visual
// instead.
func underlayClip(bounds, clip image.Rectangle, visible bool) (image.Rectangle, bool) {
	if clip.Empty() {
		return image.Rectangle{}, visible
	}
	clip = clip.Intersect(bounds)
	if clip.Empty() {
		return image.Rectangle{}, false
	}
	return clip, visible
}

// clampedRect converts r to the ABI rect, clamping each edge to the int32 range so a rectangle far
// outside it stays far outside instead of wrapping around. An empty r becomes the zero rect.
func clampedRect(r image.Rectangle) Rect {
	if r.Empty() {
		return Rect{}
	}
	clamp := func(v int) int32 {
		return int32(min(max(v, math.MinInt32), math.MaxInt32))
	}
	return Rect{X0: clamp(r.Min.X), Y0: clamp(r.Min.Y), X1: clamp(r.Max.X), Y1: clamp(r.Max.Y)}
}
