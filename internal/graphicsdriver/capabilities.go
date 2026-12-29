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

package graphicsdriver

import (
	"image"
	"image/color"
	"time"

	"github.com/ironpark/ggfx/internal/graphics"
)

// Optional capabilities implemented by Graphics drivers.
//
// Centralizing these interfaces in package graphicsdriver defines the exact
// extension contract between the renderer (internal/render, internal/graphicscommand)
// and any backend implementation (Go or native/Zig).

// MainThreadRunner is an optional capability for drivers that need to dispatch
// UI/layer mutations onto the OS main thread synchronously (e.g. Metal during live resize, and
// the hooks of UnderlaySurface.SyncNextPresent).
type MainThreadRunner interface {
	SetMainThreadRunner(func(func()))
}

// GLContextSetter is an optional capability for desktop OpenGL drivers that require
// a hidden shared drawing context before Initialize.
type GLContextSetter interface {
	SetDrawingContext(interface{ MakeContextCurrent() error })
}

// ESReporter is an optional capability for OpenGL drivers to report whether they
// use OpenGL ES rather than desktop OpenGL.
type ESReporter interface {
	IsES() bool
}

// DirectCompositionReporter is an optional capability for Windows drivers to report
// whether they present via DirectComposition (allowing windows without a redirection surface).
type DirectCompositionReporter interface {
	SupportsDirectComposition() bool
}

// OcclusionReporter is an optional capability for drivers to report whether the last
// presentation targeted an occluded swap chain and returned without waiting for vsync.
type OcclusionReporter interface {
	IsOccluded() bool
}

// MemoryStats is what a driver holds on the GPU, in bytes and counts, as the driver counts it.
type MemoryStats struct {
	// DeviceAllocatedBytes is all the graphics API says the device has allocated for the
	// process (Metal's currentAllocatedSize), or 0 when the API does not say.
	DeviceAllocatedBytes int64
	// ImageBytes are the textures of the live offscreen images, depth attachments included.
	ImageBytes int64
	Images     int
	// ReleasedImageBytes are the textures of disposed images that a submission the driver has
	// not reclaimed yet may still hold: an upper bound.
	ReleasedImageBytes int64
	// PooledBufferBytes are the idle buffers kept for reuse.
	PooledBufferBytes int64
	PooledBuffers     int
	// InFlightBufferBytes are the buffers of submissions the driver has not reclaimed yet, as
	// of the last submission.
	InFlightBufferBytes int64
	InFlightBuffers     int
	InFlightSubmissions int
	// UploadArenaBytes is the buffer vertices and pixels are written into for the driver.
	UploadArenaBytes int64
	// ReadbackBufferBytes is the buffer kept for reading pixels back.
	ReadbackBufferBytes int64
	// CommandBuffers counts the command buffers committed to the GPU since the device was
	// created.
	CommandBuffers int64
}

// MemoryReporter is an optional capability for drivers that count what they hold on the GPU.
type MemoryReporter interface {
	// MemoryStats reports the counts, and false when there are none to report (a closed
	// device, a backend that does not count). It is safe to call from any goroutine.
	MemoryStats() (MemoryStats, bool)
}

// ForcedFrameFinisher is an optional capability for pipelined drivers (e.g. DirectX 12)
// to synchronize a frame forced while the main loop is blocked (such as during live resize).
type ForcedFrameFinisher interface {
	FinishForcedFrame() error
}

// FramebufferSizer is an optional capability for drivers whose backing canvas decides
// the drawing framebuffer size (WebGL).
type FramebufferSizer interface {
	ScreenFramebufferSize() (width, height int)
}

// ContextCloser is an optional capability for drivers whose GPU/API context is
// thread-affine to the render thread (such as OpenGL) and must release context-bound
// resources on the render thread before the render thread stops and Graphics.Close
// runs on the caller (main) thread.
type ContextCloser interface {
	CloseContext() error
}

// Optional capabilities implemented by Surface instances.

// KeptSurface is an optional capability for a surface that can preserve the previously
// presented frame as the starting contents of the next frame instead of clearing it.
type KeptSurface interface {
	// Kept reports whether the next frame starts from the last presented frame,
	// and prepares the surface accordingly.
	Kept() bool
}

// KeptResetter is an optional capability for a KeptSurface that lets the renderer clear
// any latched per-frame kept flag (for example, when a surface is minimized or restored
// fresh without an intervening present or flush) so the next acquired drawable starts fresh
// instead of copying the last presented frame.
type KeptResetter interface {
	ResetKept()
}

// DamagedSurface is an optional capability for a surface that supports partial-frame
// damage hints for presentation or kept-frame copies.
type DamagedSurface interface {
	// SetDamage records the regions (in pixels) changed by the frame being drawn;
	// nil indicates the entire surface may have changed.
	SetDamage(rects []image.Rectangle)
}

// WindowStateSurface is an optional capability for a surface that reacts to window
// lifecycle transitions (live resize, fullscreen, hidden).
type WindowStateSurface interface {
	SetWindowState(liveResizing, fullscreen, hidden bool)
}

// ReadableSurface is an optional capability for a surface whose screen image can be
// sampled as a rendering source within the same frame.
type ReadableSurface interface {
	Readable() bool
}

// NativeLoopKind identifies the compositor-side animation attached to a NativeLoop.
type NativeLoopKind uint8

const (
	// NativeLoopRotate spins the content continuously clockwise by 2π per Period.
	NativeLoopRotate NativeLoopKind = iota
	// NativeLoopPulse breathes opacity smoothly between 1 and MinOpacity over Period.
	NativeLoopPulse
	// NativeLoopHop translates vertically by HopPx and back over Period.
	NativeLoopHop
)

// NativeLoop describes a system-composited looping visual (such as a spinner or
// pulsing placeholder) presented as a compositor sublayer over the surface so
// the app submits no GPU work while only loops animate. Coordinates are in
// physical pixels with origin at top-left, matching SetDamage.
type NativeLoop struct {
	// ID stably identifies this loop across frames so existing sublayers and
	// animations can be updated in place on scroll or resize without hitching.
	ID uint64

	// Bounds is the visual's rectangle in physical pixels.
	Bounds image.Rectangle
	// Clip is the visible clip rectangle in physical pixels. Empty clips only to the surface bounds.
	Clip image.Rectangle
	// ClipRadius is the optional uniform corner radius of Clip in physical pixels.
	ClipRadius float32
	// Scale is physical pixels per logical point.
	Scale float64

	// Content is either a tinted alpha/RGBA sprite (when Sprite != nil, cached by
	// SpriteID + pixel size + Color) or a solid rounded rectangle (when Sprite == nil).
	// A Sprite with SpriteID 0 is identified by its pixel content.
	SpriteID     uint64
	Sprite       *image.RGBA
	Color        color.NRGBA
	CornerRadius float32

	// Motion parameters.
	Kind       NativeLoopKind
	Period     time.Duration
	Phase      time.Duration
	MinOpacity float32
	HopPx      float32
}

// LoopedSurface is an optional capability for a surface that presents
// compositor-driven NativeLoops atomically with each frame.
//
// SetLoops copies the loops and each Sprite's pixels; the caller may reuse or modify them as
// soon as it returns.
type LoopedSurface interface {
	SupportsLoops() bool
	SetLoops(loops []NativeLoop) bool
}

// UnderlaySurface is an optional capability for a surface whose backing compositor layer can
// dynamically toggle opacity (for hole-punch native child views), and may be able to
// synchronize a one-shot main-thread hook into the surface's next presentation transaction.
//
// SupportsUnderlay reports only the opacity part. SyncNextPresent reports per call whether
// the hook was accepted: Metal and DirectComposition surfaces accept it if there is a main-thread
// runner (and, for the Zig DirectX 12 driver, if the library has ggfx_finish_sync_present and
// ggfx_surface_try_sync_present). DirectComposition surfaces refuse it, and never run it, once the
// next present's frame has started in the shown swap chain, as it could then show without fn's changes.
type UnderlaySurface interface {
	SupportsUnderlay() bool
	SetOpaque(opaque bool)
	SyncNextPresent(fn func()) bool
}

// DCompSurface is an optional capability for a Windows DirectComposition surface that exposes
// its IDCompositionDevice and manages underlay IDCompositionVisual nodes inserted below the
// swapchain visual in the surface's root visual tree. In a hook of
// UnderlaySurface.SyncNextPresent, CommitDComp leaves the commit to the driver.
type DCompSurface interface {
	DCompDevice() uintptr
	CreateUnderlayVisual() (uintptr, error)
	SetUnderlayVisualBounds(visual uintptr, bounds, clip image.Rectangle, visible bool) error
	RemoveUnderlayVisual(visual uintptr)
	CommitDComp() error
}

// DCompBackgroundSurface is an optional capability for a DCompSurface that can display a solid
// opaque background directly behind an underlay visual. A nil c removes the background. A change
// shows with the next commit of the surface's IDCompositionDevice, as the other changes to an
// underlay visual do.
type DCompBackgroundSurface interface {
	SetUnderlayVisualBackground(visual uintptr, c color.Color) error
}

// Optional capabilities implemented by Image instances.

// UncommittedImage is an optional capability for a graphicsdriver.Image whose native
// creation is deferred into a command batch and committed at Graphics.End(mode).
// When End(mode) fails and rolls back the batch, CreateFailed reports true so the
// command queue can demote the image proxy from live to failed.
type UncommittedImage interface {
	CreateFailed() bool
}

// Compile-time assertions pinning the POD layout of the preserved internal uniform block
// and vertex format shared across all Go and native drivers.
var (
	_ [0]struct{} = [graphics.ShaderSrcImageCount - 4]struct{}{}
	_ [0]struct{} = [graphics.DstTextureSizeUniformDwordIndex - 0]struct{}{}
	_ [0]struct{} = [graphics.DstRegionOriginUniformDwordIndex - 2]struct{}{}
	_ [0]struct{} = [graphics.DstRegionSizeUniformDwordIndex - 4]struct{}{}
	_ [0]struct{} = [graphics.SourceTextureSizeUniformDwordIndex - 8]struct{}{}
	_ [0]struct{} = [graphics.SourceImageRegionOriginUniformDwordIndex - 24]struct{}{}
	_ [0]struct{} = [graphics.SourceImageRegionSizeUniformDwordIndex - 40]struct{}{}
	_ [0]struct{} = [graphics.ProjectionMatrixUniformDwordIndex - 56]struct{}{}
	_ [0]struct{} = [graphics.PreservedUniformDwordCount - 72]struct{}{}
)
