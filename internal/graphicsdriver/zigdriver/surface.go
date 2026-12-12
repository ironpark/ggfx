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
	"runtime"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// Surface implements graphicsdriver.Surface and optional surface capabilities
// (KeptSurface, KeptResetter, DamagedSurface, WindowStateSurface, ReadableSurface, LoopedSurface),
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
			b := sp.Bounds()
			if b.Empty() || sp.Stride < b.Dx()*4 || len(sp.Pix) < (b.Dy()-1)*sp.Stride+b.Dx()*4 {
				// A sprite with no pixels shows nothing.
				continue
			}
			n.Sprite = unsafe.Pointer(&sp.Pix[0])
			n.SpriteWidth = uint32(b.Dx())
			n.SpriteHeight = uint32(b.Dy())
			n.SpriteStride = uint32(sp.Stride)
		}
		native = append(native, n)
	}
	st := s.g.lib.surfaceSetLoops(s.g.dev, s.id, native)
	runtime.KeepAlive(loops)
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

// Dispose implements graphicsdriver.Surface. Called on the render thread.
func (s *Surface) Dispose() {
	if !s.disposed.CompareAndSwap(false, true) {
		return
	}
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
