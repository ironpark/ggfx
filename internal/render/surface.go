// Copyright 2026 The Ebiten Authors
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

package render

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// Surface is a presentation target: a window's layer or swap chain, or its OpenGL context.
type Surface struct {
	surface   atomic.Pointer[graphicsdriver.Surface]
	screen    *Image
	kept      bool // the frame being drawn starts from the last
	minimized bool // last Screen call observed zero width or height; next non-zero frame must start fresh

	// resizeGen increments whenever the screen image is replaced on a size change or failure
	// recovery; disposedGen advances on the render thread only when the ordered callback queued
	// after the replacement completes without abort. If the flush aborts before the callback runs,
	// recreateScreen is latched so the next Screen(w, h) call (even at the same size) keeps
	// kept = false and recreates s.screen instead of reusing a proxyFailed image.
	resizeGen      uint64
	disposedGen    atomic.Uint64
	recreateScreen atomic.Bool
}

func newSurface(surf graphicsdriver.Surface) *Surface {
	s := &Surface{}
	if surf != nil {
		s.surface.Store(&surf)
	}
	return s
}

func (s *Surface) driverSurface() graphicsdriver.Surface {
	if s == nil {
		return nil
	}
	if p := s.surface.Load(); p != nil {
		return *p
	}
	return nil
}

// NewSurface makes a surface for the native target described by desc. In the browser, the first
// surface creates the driver for its canvas. desc.Transparent asks for a surface that composites
// with what is behind it. NewSurface must be called on the main thread, after Init.
func NewSurface(desc graphicsdriver.SurfaceDescriptor) (*Surface, error) {
	lifecycleM.RLock()
	if state.Load() != phaseRunning {
		lifecycleM.RUnlock()
		return nil, errors.New("render: NewSurface is called before Init or after Terminate")
	}
	if err := desc.Validate(); err != nil {
		lifecycleM.RUnlock()
		return nil, err
	}
	g := driver
	if g == nil {
		lifecycleM.RUnlock()
		lifecycleM.Lock()
		defer lifecycleM.Unlock()
		if state.Load() != phaseRunning {
			return nil, errors.New("render: NewSurface is called before Init or after Terminate")
		}
		if driver == nil {
			created, err := newGraphicsDriverForSurface(desc, &options)
			if err != nil {
				return nil, err
			}
			setDriver(created)
		}
		s, err := driver.NewSurface(desc)
		if err != nil {
			return nil, err
		}
		return newSurface(s), nil
	}
	defer lifecycleM.RUnlock()
	s, err := g.NewSurface(desc)
	if err != nil {
		return nil, err
	}
	return newSurface(s), nil
}

// IsDisposed reports whether s is nil or has been disposed.
func (s *Surface) IsDisposed() bool {
	return s.driverSurface() == nil
}

// Screen returns the image presented on s, width by height pixels, and whether the surface is
// drawable for this frame. A size other than the last one replaces the image, and the old one is
// deallocated. Screen is called once a frame, between BeginFrame and EndFrame: it clears the image
// when the graphics driver does not keep it cleared.
//
// When width == 0 or height == 0 (for example, while a window is minimized), Screen returns
// (nil, false) without disposing the existing screen image, and marks s so that the next non-zero
// restore frame starts with Kept() == false, full damage, and a cleared screen.
//
// Negative dimensions, a nil or disposed Surface, or a call outside an open frame panics.
func (s *Surface) Screen(width, height int) (*Image, bool) {
	if s == nil {
		panic("render: Screen surface must not be nil")
	}
	surf := s.driverSurface()
	if surf == nil {
		panic("render: Screen surface is already disposed")
	}
	if width < 0 || height < 0 {
		panic(fmt.Sprintf("render: Screen size must be non-negative, got (%d, %d)", width, height))
	}
	g, running, _ := runningDriver()
	if !running || g == nil {
		panic("render: Screen is called before Init or after Terminate")
	}
	if !inFrame.Load() {
		panic("render: Screen is called outside a frame")
	}
	if width == 0 || height == 0 {
		s.kept = false
		s.minimized = true
		if r, ok := surf.(graphicsdriver.KeptResetter); ok {
			r.ResetKept()
		}
		return nil, false
	}

	wasMinimized := s.minimized
	s.minimized = false

	// A screen whose creation was aborted (recreateScreen) or whose proxy failed on any path
	// (IsInvalidated) can never be drawn or presented: replace it even at the same size, and make
	// the driver drop what it keeps of the last frame, which the new screen does not continue.
	recreate := s.recreateScreen.Swap(false)
	if s.screen != nil && s.screen.IsInvalidated() {
		recreate = true
	}
	replaced := false
	if s.screen != nil && (recreate || s.screen.width != width || s.screen.height != height) {
		s.screen.Dispose()
		s.screen = nil
		replaced = true
		if recreate {
			if r, ok := surf.(graphicsdriver.KeptResetter); ok {
				r.ResetKept()
			}
		}
	}
	s.kept = false
	created := false
	if s.screen == nil {
		s.screen = NewScreenImage(width, height, surf)
		created = true
	} else if !wasMinimized && s.disposedGen.Load() >= s.resizeGen {
		if k, ok := surf.(graphicsdriver.KeptSurface); ok {
			s.kept = k.Kept()
		}
	}
	if wasMinimized {
		if r, ok := surf.(graphicsdriver.KeptResetter); ok {
			r.ResetKept()
		}
		s.SetDamage(nil)
	}
	// A frame that starts from the last is drawn over it, not afresh.
	// Newly created screens are cleared by atlas when allocated, so on drivers with
	// NeedsClearingScreen() == false we still must clear reused screens whenever !s.kept
	// (such as after minimize, an unpresented frame, or an in-flight resize).
	if !s.kept && (!created || g.NeedsClearingScreen()) {
		s.screen.Clear()
	}
	if replaced {
		s.resizeGen++
		gen := s.resizeGen
		atlas.EnqueueCallback(func(aborted bool) {
			if aborted {
				s.recreateScreen.Store(true)
				return
			}
			for cur := s.disposedGen.Load(); gen > cur; cur = s.disposedGen.Load() {
				if s.disposedGen.CompareAndSwap(cur, gen) {
					break
				}
			}
		})
	} else if created {
		atlas.EnqueueCallback(func(aborted bool) {
			if aborted {
				s.recreateScreen.Store(true)
			}
		})
	}
	recordFrameScreen(s.screen)
	return s.screen, true
}

// Kept reports whether the frame being drawn starts from the last, as the
// last Screen found: the screen holds what the last frame presented, and
// only what changed since needs drawing. Else it is cleared, for a frame
// drawn whole. Only a driver that can keep a frame reports true.
func (s *Surface) Kept() bool { return s.kept }

// SetDamage gives the parts of the frame being drawn, in pixels, that
// differ from the frame presented before it, so that the present shows
// those alone; nil, or a driver that cannot, presents all of it.
func (s *Surface) SetDamage(rects []image.Rectangle) {
	if d, ok := s.driverSurface().(graphicsdriver.DamagedSurface); ok {
		d.SetDamage(rects)
	}
}

// SupportsLoops reports whether s can present compositor-driven NativeLoops.
func (s *Surface) SupportsLoops() bool {
	if l, ok := s.driverSurface().(graphicsdriver.LoopedSurface); ok {
		return l.SupportsLoops()
	}
	return false
}

// MotionCaps reports what of motion layers s shows.
func (s *Surface) MotionCaps() graphicsdriver.MotionCaps {
	if m, ok := s.driverSurface().(graphicsdriver.MotionSurface); ok {
		return m.MotionCaps()
	}
	return graphicsdriver.MotionCaps{}
}

// SetMotionLayers replaces the compositor-driven layers s shows. It reports false, and changes
// nothing, when s cannot show them.
func (s *Surface) SetMotionLayers(layers []graphicsdriver.MotionLayer, commit graphicsdriver.MotionCommit) bool {
	if m, ok := s.driverSurface().(graphicsdriver.MotionSurface); ok {
		return m.SetMotionLayers(layers, commit)
	}
	return false
}

// HasMotionSprite reports whether s currently holds a GPU-resident sprite or flip book for
// (id, version). Reports false when s does not support resident sprites or is disposed.
func (s *Surface) HasMotionSprite(id, version uint64) bool {
	if m, ok := s.driverSurface().(graphicsdriver.MotionSurface); ok {
		return m.HasMotionSprite(id, version)
	}
	return false
}

// SetLoops sets the compositor-driven NativeLoops presented atomically with the
// current frame, returning false when the driver does not support them.
func (s *Surface) SetLoops(loops []graphicsdriver.NativeLoop) bool {
	if l, ok := s.driverSurface().(graphicsdriver.LoopedSurface); ok {
		return l.SetLoops(loops)
	}
	return false
}

// FramebufferSize returns the size of the drawing buffer behind s, and whether the driver knows
// it. Only WebGL does, whose canvas decides it.
func (s *Surface) FramebufferSize() (width, height int, ok bool) {
	g, ok := GraphicsDriver().(graphicsdriver.FramebufferSizer)
	if !ok {
		return 0, 0, false
	}
	width, height = g.ScreenFramebufferSize()
	return width, height, true
}

// SetWindowState tells the surface what its window is doing, for the frames after it.
// Metal, Zig Vulkan, and OpenGL honor hidden; Metal also honors liveResizing and fullscreen.
func (s *Surface) SetWindowState(liveResizing, fullscreen, hidden bool) {
	if w, ok := s.driverSurface().(graphicsdriver.WindowStateSurface); ok {
		w.SetWindowState(liveResizing, fullscreen, hidden)
	}
}

// SupportsUnderlay reports whether the surface supports dynamic opacity for hole-punch native
// child views. Synchronized presentation hooks are a separate question: SyncNextPresent may
// still report false.
func (s *Surface) SupportsUnderlay() bool {
	if u, ok := s.driverSurface().(graphicsdriver.UnderlaySurface); ok {
		return u.SupportsUnderlay()
	}
	return false
}

// SetOpaque sets the surface's target compositor opacity, applied from the next present (in the
// same transaction on Metal, just before it on DirectComposition).
func (s *Surface) SetOpaque(opaque bool) {
	if u, ok := s.driverSurface().(graphicsdriver.UnderlaySurface); ok {
		u.SetOpaque(opaque)
	}
}

// SyncNextPresent schedules fn to run on the main thread inside the surface's next presentation
// transaction. Reports false when the surface does not support synchronized underlay presents.
func (s *Surface) SyncNextPresent(fn func()) bool {
	if u, ok := s.driverSurface().(graphicsdriver.UnderlaySurface); ok {
		return u.SyncNextPresent(fn)
	}
	return false
}

// DCompDevice returns the surface's IDCompositionDevice pointer on Windows DirectComposition
// drivers, or 0 on drivers without DirectComposition underlay support.
func (s *Surface) DCompDevice() uintptr {
	if d, ok := s.driverSurface().(graphicsdriver.DCompSurface); ok {
		return d.DCompDevice()
	}
	return 0
}

// CreateUnderlayVisual creates an IDCompositionVisual inserted below the surface's swapchain
// visual. Returns (0, errors.ErrUnsupported) on non-DComp surfaces.
func (s *Surface) CreateUnderlayVisual() (uintptr, error) {
	if d, ok := s.driverSurface().(graphicsdriver.DCompSurface); ok {
		return d.CreateUnderlayVisual()
	}
	return 0, errors.ErrUnsupported
}

// SetUnderlayVisualBounds updates the offset, clip rectangle, and visibility of an underlay
// visual created by CreateUnderlayVisual. Returns errors.ErrUnsupported on non-DComp surfaces.
func (s *Surface) SetUnderlayVisualBounds(visual uintptr, bounds, clip image.Rectangle, visible bool) error {
	if d, ok := s.driverSurface().(graphicsdriver.DCompSurface); ok {
		return d.SetUnderlayVisualBounds(visual, bounds, clip, visible)
	}
	return errors.ErrUnsupported
}

// SetUnderlayVisualBackground sets or, with a nil c, removes the opaque solid background shown
// directly behind an underlay visual created by CreateUnderlayVisual. Returns errors.ErrUnsupported
// on surfaces whose driver has no such background.
func (s *Surface) SetUnderlayVisualBackground(visual uintptr, c color.Color) error {
	if d, ok := s.driverSurface().(graphicsdriver.DCompBackgroundSurface); ok {
		return d.SetUnderlayVisualBackground(visual, c)
	}
	return errors.ErrUnsupported
}

// RemoveUnderlayVisual removes an underlay visual from the surface's DirectComposition root
// visual and releases it. No-op on non-DComp surfaces.
func (s *Surface) RemoveUnderlayVisual(visual uintptr) {
	if d, ok := s.driverSurface().(graphicsdriver.DCompSurface); ok {
		d.RemoveUnderlayVisual(visual)
	}
}

// CommitDComp commits pending DirectComposition visual tree changes for s under the driver's
// surface lock. Returns errors.ErrUnsupported on non-DComp surfaces.
func (s *Surface) CommitDComp() error {
	if d, ok := s.driverSurface().(graphicsdriver.DCompSurface); ok {
		return d.CommitDComp()
	}
	return errors.ErrUnsupported
}

// Dispose deallocates the screen and releases s once the commands queued before it ran.
func (s *Surface) Dispose() {
	if s == nil {
		return
	}
	p := s.surface.Swap(nil)
	if p == nil {
		return
	}
	if s.screen != nil {
		s.screen.Dispose()
		s.screen = nil
	}
	atlas.DisposeSurface(*p)
}

// DisposeSync deallocates the screen, releases s, and drains disposals synchronously on the
// render thread before returning. It panics inside a frame, before it has any effect.
func (s *Surface) DisposeSync() error {
	CheckOutsideFrame("render: Surface.DisposeSync")
	s.Dispose()
	return DrainDisposals()
}
