// Copyright 2014 Hajime Hoshi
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

package host

import (
	"errors"
	"image"
	"image/color"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/bridge"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// SurfaceTarget is what a surface presents to: an [NSView] for Metal, an [HWND] for DirectX, an
// [X11Window] or [WaylandSurface] for Vulkan (Zig Vulkan driver), a [GLWindow] for OpenGL on the
// desktop, a [RemoteTarget] for remote rendering, and a Canvas in the browser.
type SurfaceTarget interface {
	// surfaceDescriptor returns the typed descriptor passed to the graphics driver.
	surfaceDescriptor() graphicsdriver.SurfaceDescriptor
}

// NSView is an NSView pointer, the target of a Metal surface. The view renders the surface and
// nothing else: the surface becomes its layer. A window's content view is the usual one.
type NSView uintptr

func (v NSView) surfaceDescriptor() graphicsdriver.SurfaceDescriptor {
	return graphicsdriver.SurfaceDescriptor{
		Kind:   graphicsdriver.SurfaceKindNSView,
		NSView: graphicsdriver.NSView(v),
	}
}

// HWND is a Win32 window handle, the target of a DirectX surface.
type HWND uintptr

func (h HWND) surfaceDescriptor() graphicsdriver.SurfaceDescriptor {
	return graphicsdriver.SurfaceDescriptor{
		Kind: graphicsdriver.SurfaceKindHWND,
		HWND: graphicsdriver.HWND(h),
	}
}

// X11Window is an X11 Display* and Window XID, the target of a Vulkan surface on X11.
// Only the Zig Vulkan driver supports X11Window.
type X11Window struct {
	Display uintptr
	Window  uintptr
}

func (w X11Window) surfaceDescriptor() graphicsdriver.SurfaceDescriptor {
	return graphicsdriver.SurfaceDescriptor{
		Kind: graphicsdriver.SurfaceKindX11,
		X11: graphicsdriver.X11Window{
			Display: w.Display,
			Window:  w.Window,
		},
	}
}

// WaylandSurface is a wl_display* and wl_surface*, the target of a Vulkan surface on Wayland.
// Only the Zig Vulkan driver supports WaylandSurface.
type WaylandSurface struct {
	Display uintptr
	Surface uintptr
}

func (w WaylandSurface) surfaceDescriptor() graphicsdriver.SurfaceDescriptor {
	return graphicsdriver.SurfaceDescriptor{
		Kind: graphicsdriver.SurfaceKindWayland,
		Wayland: graphicsdriver.WaylandSurface{
			Display: w.Display,
			Surface: w.Surface,
		},
	}
}

// GLPresenter is a window's own OpenGL context. A frame is drawn in the [GLContext], which shares
// objects with it, and copied to it to be swapped.
type GLPresenter interface {
	MakeContextCurrent() error
	SwapInterval(interval int) error
	SwapBuffers() error
}

// GLWindow is the target of an OpenGL surface on the desktop: the window's own context.
type GLWindow struct {
	Context GLPresenter
}

func (w GLWindow) surfaceDescriptor() graphicsdriver.SurfaceDescriptor {
	return graphicsdriver.SurfaceDescriptor{
		Kind:        graphicsdriver.SurfaceKindGLPresenter,
		GLPresenter: w.Context,
	}
}

// Surface is a presentation target: a view's layer, a window's swap chain or its OpenGL context.
type Surface struct {
	surface *render.Surface
	screen  *ggfx.Image
}

// NewSurface makes a surface for target. transparent asks for a surface that composites with
// what is behind it. The Go DirectX driver returns an error for one; the Zig DirectX 12 driver
// makes one only for a window with WS_EX_NOREDIRECTIONBITMAP, through DirectComposition, and
// returns an error otherwise. NewSurface is called on the main thread, after [Init].
func NewSurface(target SurfaceTarget, transparent bool) (*Surface, error) {
	if target == nil {
		return nil, errors.New("host: target must not be nil")
	}
	desc := target.surfaceDescriptor()
	desc.Transparent = transparent
	s, err := render.NewSurface(desc)
	if err != nil {
		return nil, err
	}
	return &Surface{surface: s}, nil
}

// FramebufferSize returns the size in pixels of the drawing buffer behind s, and whether the
// graphics driver knows it. Only WebGL does, whose canvas decides it.
func (s *Surface) FramebufferSize() (width, height int, ok bool) {
	return s.surface.FramebufferSize()
}

// WindowState is what a surface's window is doing, which decides how graphics drivers present to it.
type WindowState struct {
	// LiveResizing is set while the user resizes the window, as NSView's inLiveResize reports it.
	// Metal then sizes its layer and presents on the main thread, through [Options.MainThread], so
	// that the new frame shows in the same Core Animation transaction as the new window size.
	LiveResizing bool

	// Fullscreen is set while the window is in macOS's fullscreen mode. Metal then presents to the
	// display directly rather than in step with Core Animation transactions.
	Fullscreen bool

	// Hidden is set while the window is not shown: ordered out, minimized, or unmapped, not merely
	// covered, which a window switcher still shows. Metal then lets go of the drawables it keeps
	// for the window (the first frame after draws it whole), Zig Vulkan skips swapchain acquire
	// and present, and OpenGL skips presenting the surface.
	Hidden bool
}

// SetWindowState tells s what its window is doing. A window system sets it before each frame
// drawn to s, on the goroutine that begins the frame; a surface whose state was never set is a
// window at rest. Metal, Zig Vulkan, and OpenGL honor Hidden; Metal also honors LiveResizing and
// Fullscreen.
func (s *Surface) SetWindowState(state WindowState) {
	s.surface.SetWindowState(state.LiveResizing, state.Fullscreen, state.Hidden)
}

// Kept reports whether the frame being drawn on s starts from the last, as
// [Frame.Screen] found: the screen holds what the last frame presented,
// whichever of the driver's buffers it is in, and only what changed since
// needs drawing over it. Else the screen is cleared, and the frame is
// drawn whole. A driver that cannot keep a frame always reports false;
// Metal can.
func (s *Surface) Kept() bool { return s.surface.Kept() }

// SetDamage tells s, while a frame is drawn to it, the parts of the frame
// in pixels that differ from the frame presented before it, for the
// present to show those alone and the compositor to read no more. Every
// pixel in them must be drawn. nil, the default each frame, presents all
// of the frame; a driver that cannot present a part does so too.
func (s *Surface) SetDamage(rects []image.Rectangle) { s.surface.SetDamage(rects) }

// NativeLoopKind identifies the compositor-side animation attached to a NativeLoop.
type NativeLoopKind = graphicsdriver.NativeLoopKind

const (
	NativeLoopRotate = graphicsdriver.NativeLoopRotate
	NativeLoopPulse  = graphicsdriver.NativeLoopPulse
	NativeLoopHop    = graphicsdriver.NativeLoopHop
)

// NativeLoop describes a system-composited looping visual presented as a
// compositor sublayer over the surface.
type NativeLoop = graphicsdriver.NativeLoop

// SupportsLoops reports whether s supports compositor-driven NativeLoops.
func (s *Surface) SupportsLoops() bool { return s.surface.SupportsLoops() }

// SetLoops sets the compositor-driven NativeLoops presented atomically with
// the current frame. Returns false when s does not support native loops.
func (s *Surface) SetLoops(loops []NativeLoop) bool { return s.surface.SetLoops(loops) }

// SupportsUnderlay reports whether s supports dynamic backing opacity (SetOpaque)
// for hole-punch native child views. It does not promise SyncNextPresent: callers must
// check that one's result.
func (s *Surface) SupportsUnderlay() bool { return s.surface.SupportsUnderlay() }

// SetOpaque updates s's target backing opacity (false punches a transparent hole
// for native underlay views behind s; true restores opaque compositing). On Metal
// the change lands in the same transaction as the next present. On DirectX with
// DirectComposition it applies from the next frame drawn to s after the call, so a
// frame already drawn but not yet presented keeps the old mode; the swapchain is
// recreated for that frame, and the window keeps showing the old one until the new
// one's first frame is ready.
func (s *Surface) SetOpaque(opaque bool) { s.surface.SetOpaque(opaque) }

// SyncNextPresent registers a one-shot hook fn to run on the main thread inside
// s's next presentation transaction (e.g. aligning a sibling WKWebView frame with
// the newly presented hole). Returns false, without running fn, when s does not
// support synchronized underlay presentation, or [Options.MainThread] is nil on
// Windows. The caller must then make the change by itself.
//
// On Windows DirectComposition, what fn changes with SetUnderlayVisualBounds shows
// together with the frame. The driver commits both at once after fn, so CommitDComp
// does nothing in fn and returns nil. fn must be registered before the driver starts the
// frame's drawing to s, which a flush in the middle of the frame can do: later on,
// SyncNextPresent returns false and fn never runs, unless the frame has an earlier hook
// and can wait for this one, too. Even after true, the frame and the change can, if
// rarely, show one refresh apart: if no other swapchain can be created for the frame, if
// the frame's drawing is left from a failed present, or while the compositor makes no
// frames or only a few per second, such as while the display is off or a remote session is
// disconnected.
//
// If the driver's commit fails, with a hook or without, the window keeps showing what it
// did, and the next present tries again, without running fn again. The flush returns the
// error from the third failure in a row of the same surface on, or at once if the device
// is lost. An app that draws only on demand might so keep showing the old frame until it
// draws again.
//
// Only the visual's position and clip are in step: a WebView2 whose size changes draws
// its content anew in another process, which can take longer.
//
// If s is not drawn in the frame, or its present fails, fn runs all the same, at the end
// of the next present of any surface. It is dropped if s is disposed first.
func (s *Surface) SyncNextPresent(fn func()) bool { return s.surface.SyncNextPresent(fn) }

// DCompDevice returns the Windows DirectComposition IDCompositionDevice pointer backing s,
// or 0 on platforms or drivers without DirectComposition underlay support. The pointer is
// borrowed: it is not AddRef'd and becomes invalid once s is disposed.
func (s *Surface) DCompDevice() uintptr {
	if s == nil {
		return 0
	}
	return s.surface.DCompDevice()
}

// CreateUnderlayVisual allocates an IDCompositionVisual attached to s's DirectComposition
// root container below the swapchain visual. Returns (0, errors.ErrUnsupported) on non-DComp drivers.
func (s *Surface) CreateUnderlayVisual() (uintptr, error) {
	if s == nil {
		return 0, errors.ErrUnsupported
	}
	return s.surface.CreateUnderlayVisual()
}

// SetUnderlayVisualBounds sets the surface-pixel bounds, optional surface-pixel clip (empty
// clips to bounds), and visibility of an underlay visual created by CreateUnderlayVisual.
// Returns errors.ErrUnsupported on non-DComp drivers.
func (s *Surface) SetUnderlayVisualBounds(visual uintptr, bounds, clip image.Rectangle, visible bool) error {
	if s == nil {
		return errors.ErrUnsupported
	}
	return s.surface.SetUnderlayVisualBounds(visual, bounds, clip, visible)
}

// SetUnderlayVisualBackground fills the visible bounds of visual, an underlay visual created by
// CreateUnderlayVisual, with an opaque solid background of the color c, directly behind the
// visual's own content. The background follows the bounds, clip and visibility that
// SetUnderlayVisualBounds sets, so it shows wherever the content is transparent or missing, such
// as before a video's first frame. A nil c removes the background.
//
// A non-nil c is converted with c.RGBA and its alpha is then dropped: the background is always
// opaque. As RGBA is alpha-premultiplied, an opaque color shows as it is and a translucent one
// as if it were drawn over opaque black.
//
// Like the other changes to an underlay visual, the change shows with the next CommitDComp, or,
// in a hook of SyncNextPresent, together with the frame.
//
// Returns errors.ErrUnsupported if s is nil, on non-DComp drivers, and on DComp drivers without
// underlay backgrounds, such as an older driver library.
func (s *Surface) SetUnderlayVisualBackground(visual uintptr, c color.Color) error {
	if s == nil {
		return errors.ErrUnsupported
	}
	return s.surface.SetUnderlayVisualBackground(visual, c)
}

// RemoveUnderlayVisual detaches visual from s's DirectComposition root visual and releases it.
// No-op on non-DComp drivers. Visuals are identified by pointer, and a later CreateUnderlayVisual
// may return the same address, so a removed visual must not be used again.
func (s *Surface) RemoveUnderlayVisual(visual uintptr) {
	if s == nil {
		return
	}
	s.surface.RemoveUnderlayVisual(visual)
}

// CommitDComp commits pending DirectComposition mutations on s's IDCompositionDevice.
// Returns errors.ErrUnsupported on non-DComp drivers. The driver also commits that device
// when it creates, resizes or recreates s's swapchain, which publishes uncommitted changes
// early, so changes that must appear together should be made back to back and committed at once,
// or in a hook of SyncNextPresent, where the driver commits them with the frame.
func (s *Surface) CommitDComp() error {
	if s == nil {
		return errors.ErrUnsupported
	}
	return s.surface.CommitDComp()
}

// Dispose deallocates the screen and releases s after the commands queued before it. A window
// system disposes a window's surface before it destroys the window.
func (s *Surface) Dispose() {
	if s.screen != nil {
		bridge.Image[*ggfx.Image]().DiscardPending(s.screen)
		s.screen = nil
	}
	s.surface.Dispose()
}

// DisposeSync deallocates the screen, releases s, and waits until GPU surface disposal has
// completed on the render thread before returning. It must be called outside a frame (panics
// between [BeginFrame] and [Frame.End], before it has any effect) and does not invoke [Options.MainThread], making it safe
// as a teardown barrier before destroying a native window or surface (such as a Wayland
// wl_surface or EGLSurface).
//
// In [Options.SingleThread] mode, DisposeSync must be called on the renderer's thread.
func (s *Surface) DisposeSync() error {
	render.CheckOutsideFrame("host: Surface.DisposeSync")
	if s.screen != nil {
		bridge.Image[*ggfx.Image]().DiscardPending(s.screen)
		s.screen = nil
	}
	return s.surface.DisposeSync()
}

// MotionProperty is what of a MotionLayer a MotionTrack moves.
type MotionProperty = graphicsdriver.MotionProperty

const (
	// MotionOpacity is the layer's opacity, 0 to 1.
	MotionOpacity = graphicsdriver.MotionOpacity
	// MotionTranslateX and MotionTranslateY move the layer, in physical pixels along the axes
	// of what holds it. Rotation and scale do not turn them.
	MotionTranslateX = graphicsdriver.MotionTranslateX
	MotionTranslateY = graphicsdriver.MotionTranslateY
	// MotionScale scales the layer about its anchor, both ways alike; MotionScaleX and
	// MotionScaleY one way each. A layer has either MotionScale or the two.
	MotionScale  = graphicsdriver.MotionScale
	MotionScaleX = graphicsdriver.MotionScaleX
	MotionScaleY = graphicsdriver.MotionScaleY
	// MotionRotate turns the layer about its anchor, in radians, clockwise on the screen.
	MotionRotate = graphicsdriver.MotionRotate
	// MotionFrame is which of the Frames of a layer of MotionFrames shows: the whole part of
	// the value, counted from 0. A track from 0 to the number of frames shows each for as long
	// as the others. It has no MotionBezier.
	MotionFrame = graphicsdriver.MotionFrame
)

// MotionEaseKind is how a MotionTrack gets from one value to the next.
type MotionEaseKind = graphicsdriver.MotionEaseKind

const (
	// MotionLinear goes at a constant rate.
	MotionLinear = graphicsdriver.MotionLinear
	// MotionStep keeps the earlier value until the later one's time, then jumps to it.
	MotionStep = graphicsdriver.MotionStep
	// MotionBezier goes as CSS's cubic-bezier(X1, Y1, X2, Y2) does.
	MotionBezier = graphicsdriver.MotionBezier
)

// MotionEase is the easing of one segment of a MotionTrack. The zero value is linear.
type MotionEase = graphicsdriver.MotionEase

// MotionTrack moves one property of a MotionLayer through its Values over its Duration.
type MotionTrack = graphicsdriver.MotionTrack

// MotionContentKind is what a MotionLayer shows.
type MotionContentKind = graphicsdriver.MotionContentKind

const (
	// MotionNone shows nothing: a layer that only holds others.
	MotionNone = graphicsdriver.MotionNone
	// MotionRect is a rectangle of a color, with rounded corners.
	MotionRect = graphicsdriver.MotionRect
	// MotionSprite is premultiplied RGBA pixels, named by an ID and a version.
	MotionSprite = graphicsdriver.MotionSprite
	// MotionImage is an image the GPU drew. No driver shows one yet: see MotionCaps.Images.
	MotionImage = graphicsdriver.MotionImage
	// MotionFrames is premultiplied RGBA pictures of one size, shown one at a time as a track
	// of MotionFrame says: a flip book. See MotionCaps.Frames.
	MotionFrames = graphicsdriver.MotionFrames
)

// MotionContent is what a MotionLayer shows.
type MotionContent = graphicsdriver.MotionContent

// MotionLayer is something the system's compositor shows over a surface and moves by itself,
// while the app submits no GPU work: a spinner, a caret that blinks, a part of an animated
// picture.
type MotionLayer = graphicsdriver.MotionLayer

// MotionInsets gives the distances a MotionLayer's clip fades inward in physical pixels.
type MotionInsets = graphicsdriver.MotionInsets

const (
	// MaxMotionFrames is the most frames a layer of MotionFrames has.
	MaxMotionFrames = graphicsdriver.MaxMotionFrames
	// MaxMotionFramesSide is the most pixels, wide or high, of the one image a driver keeps
	// the frames of a layer in: see MotionFramesFit.
	MaxMotionFramesSide = graphicsdriver.MaxMotionFramesSide
)

// MotionFramesFit reports whether n frames of w by h pixels can be a layer of MotionFrames:
// SetMotionLayers refuses those that are too many or too large for one image.
func MotionFramesFit(w, h, n int) bool {
	_, ok := graphicsdriver.MotionFramesGrid(w, h, n)
	return ok
}

// MotionCommit is when a surface shows the motion layers it was given.
type MotionCommit = graphicsdriver.MotionCommit

const (
	// MotionWithFrame shows them with the surface's next presented frame, in one step with it.
	MotionWithFrame = graphicsdriver.MotionWithFrame
	// MotionNow shows them before SetMotionLayers returns, with no frame and no GPU work.
	MotionNow = graphicsdriver.MotionNow
)

// MotionCaps is what of motion layers a surface shows.
type MotionCaps = graphicsdriver.MotionCaps

// MotionCaps reports what of motion layers s shows now: nothing on a surface that shows none,
// or that is disposed of. It may be called from any goroutine.
func (s *Surface) MotionCaps() MotionCaps {
	if s == nil {
		return MotionCaps{}
	}
	return s.surface.MotionCaps()
}

// SetMotionLayers replaces the layers the compositor shows over s, the later in the list over
// the earlier, and the loops set with SetLoops, which are such layers. The list is all of them:
// a layer left out is gone, and one given again as it was goes on as it is. It reports false,
// and changes nothing, when s cannot show layers such as these, or they are not well formed.
// It may be called from any goroutine.
func (s *Surface) SetMotionLayers(layers []MotionLayer, commit MotionCommit) bool {
	if s == nil {
		return false
	}
	return s.surface.SetMotionLayers(layers, commit)
}

// HasMotionSprite reports whether s currently holds a GPU-resident sprite or flip book for
// (id, version) (both non-zero), so callers may omit CPU pixels (Sprite == nil or
// len(Frames) == 0) on subsequent SetMotionLayers calls. It reports false when id == 0,
// version == 0, s does not support resident sprites, or s is disposed. It may be called from
// any goroutine.
func (s *Surface) HasMotionSprite(id, version uint64) bool {
	if s == nil {
		return false
	}
	return s.surface.HasMotionSprite(id, version)
}

// MotionLayerFromLoop returns the motion layer that shows and moves as lp does, to give with
// other layers to SetMotionLayers. It reports false for a loop that shows nothing.
func MotionLayerFromLoop(lp NativeLoop) (MotionLayer, bool) {
	return graphicsdriver.MotionLayerFromLoop(&lp, time.Now())
}
