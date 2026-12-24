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
	"math"
	"runtime"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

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
}

var (
	_ graphicsdriver.Surface            = (*Surface)(nil)
	_ graphicsdriver.KeptSurface        = (*Surface)(nil)
	_ graphicsdriver.KeptResetter       = (*Surface)(nil)
	_ graphicsdriver.DamagedSurface     = (*Surface)(nil)
	_ graphicsdriver.WindowStateSurface = (*Surface)(nil)
	_ graphicsdriver.UnderlaySurface    = (*Surface)(nil)
	_ graphicsdriver.DCompSurface       = (*Surface)(nil)
	_ graphicsdriver.ReadableSurface    = (*Surface)(nil)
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

// nativeFrames returns frames as the native driver takes them, and the size of one. It reports
// false when a frame has not the pixels its bounds say.
func nativeFrames(frames []*image.RGBA) (native []MotionFramePixels, w, h uint32, ok bool) {
	native = make([]MotionFramePixels, len(frames))
	for i, f := range frames {
		pix, fw, fh, ok := nativeSprite(f)
		if !ok {
			return nil, 0, 0, false
		}
		native[i] = MotionFramePixels{Pixels: pix, Stride: uint32(f.Stride)}
		w, h = fw, fh
	}
	return native, w, h, true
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
		Tracks:    caps&MotionCapsTracks != 0,
		Images:    caps&MotionCapsImages != 0,
		CommitNow: caps&MotionCapsCommitNow != 0,
		Frames:    caps&MotionCapsFrames != 0,
		ClipFade:  caps&MotionCapsClipFade != 0,
	}
}

// SetMotionLayers implements graphicsdriver.MotionSurface. The native driver copies what it keeps
// of the layers before this returns, and shows them with the surface's next present or, with
// MotionNow, at once. It reports false, and changes nothing, when the surface cannot show layers
// such as these. Safe to call from any goroutine.
func (s *Surface) SetMotionLayers(layers []graphicsdriver.MotionLayer, commit graphicsdriver.MotionCommit) bool {
	if s.disposed.Load() || !graphicsdriver.ValidMotionLayers(layers) {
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
	s.g.devMu.RLock()
	defer s.g.devMu.RUnlock()
	if s.g.closed.Load() || s.g.dev == 0 || s.g.lib.fnSurfaceSetMotionLayers == 0 {
		return false
	}

	// The native layers point into the caller's slices and into these, all kept alive until
	// the call returns.
	var required uint32
	tracks := 0
	for i := range layers {
		if layers[i].ClipFade != (graphicsdriver.MotionInsets{}) {
			required |= MotionCapsClipFade
		}
		if layers[i].Content.Kind == graphicsdriver.MotionFrames {
			required |= MotionCapsFrames
		}
		tracks += len(layers[i].Tracks)
	}
	var caps uint32
	if len(layers) > 0 && s.g.lib.fnSurfaceMotionCaps != 0 {
		caps = s.g.lib.surfaceMotionCaps(s.g.dev, s.id)
	}
	if caps&required != required {
		return false
	}
	var (
		extended     []motionLayerWithFade
		native       []MotionLayer
		nativeTracks = make([]MotionTrack, 0, tracks)
		eases        [][]MotionEase
		// frames are the frames of the flip books, and frameKeys the values and times of
		// their tracks as a pass shows them.
		frames    [][]MotionFramePixels
		frameKeys [][]float32
	)
	if caps&MotionCapsClipFade != 0 {
		extended = make([]motionLayerWithFade, len(layers))
	} else if len(layers) > 0 {
		native = make([]MotionLayer, len(layers))
	}
	// A track's Begin is sent as its distance from now, which the driver reads on its own clock.
	now := time.Now()
	for i := range layers {
		l := &layers[i]
		var n *MotionLayer
		if extended != nil {
			f := l.ClipFade
			extended[i].ClipFade = [4]float32{f.Top, f.Bottom, f.Left, f.Right}
			n = &extended[i].MotionLayer
		} else {
			n = &native[i]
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
		switch l.Content.Kind {
		case graphicsdriver.MotionNone:
			n.Content = MotionContentNone
		case graphicsdriver.MotionRect:
			n.Content = MotionContentRect
		case graphicsdriver.MotionSprite:
			// A sprite with no pixels shows nothing.
			if pix, w, h, ok := nativeSprite(l.Content.Sprite); ok {
				n.Content = MotionContentSprite
				n.SpriteID, n.SpriteVersion = l.Content.SpriteID, l.Content.SpriteVersion
				n.Sprite, n.SpriteWidth, n.SpriteHeight, n.SpriteStride = pix, w, h, uint32(l.Content.Sprite.Stride)
			}
		case graphicsdriver.MotionFrames:
			// Frames without their pixels show nothing, as a sprite without its does.
			if fs, w, h, ok := nativeFrames(l.Content.Frames); ok {
				frames = append(frames, fs)
				n.Content = MotionContentFrames
				n.SpriteID, n.SpriteVersion = l.Content.SpriteID, l.Content.SpriteVersion
				n.Sprite, n.SpriteWidth, n.SpriteHeight, n.SpriteStride = unsafe.Pointer(&fs[0]), w, h, uint32(len(fs))
			}
		default:
			// An image, which no native driver shows yet.
			return false
		}
		if len(l.Tracks) == 0 {
			continue
		}
		first := len(nativeTracks)
		for j := range l.Tracks {
			t := &l.Tracks[j]
			if t.Property == graphicsdriver.MotionFrame {
				if n.Content != MotionContentFrames {
					continue
				}
				// The driver takes the frames a pass shows and when, not the values they are
				// the whole parts of.
				values, times, ok := graphicsdriver.MotionFrameKeys(t, len(l.Content.Frames))
				if !ok {
					return false
				}
				frameKeys = append(frameKeys, values, times)
				shown := *t
				shown.Values, shown.Times, shown.Eases = values, times, nil
				t = &shown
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
					es := make([]MotionEase, len(t.Eases))
					for k, e := range t.Eases {
						es[k] = MotionEase{Kind: uint32(e.Kind), X1: e.X1, Y1: e.Y1, X2: e.X2, Y2: e.Y2}
					}
					eases = append(eases, es)
					nt.Eases = unsafe.Pointer(&es[0])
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
			nativeTracks = append(nativeTracks, nt)
		}
		if len(nativeTracks) > first {
			n.TrackCount = uint32(len(nativeTracks) - first)
			n.Tracks = unsafe.Pointer(&nativeTracks[first])
		}
	}
	var st int32
	if extended != nil {
		st = setNativeMotionLayers(s.g.lib, s.g.dev, s.id, extended, flags)
	} else {
		st = setNativeMotionLayers(s.g.lib, s.g.dev, s.id, native, flags)
	}
	runtime.KeepAlive(layers)
	runtime.KeepAlive(nativeTracks)
	runtime.KeepAlive(eases)
	runtime.KeepAlive(frames)
	runtime.KeepAlive(frameKeys)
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
		return s.g.tryAppendSyncPresentHook(s.id, fn)
	}
	s.g.appendSyncPresentHook(s.id, fn)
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

	if !s.g.closed.Load() {
		s.g.queueDisposeSurface(s.id)
	}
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
