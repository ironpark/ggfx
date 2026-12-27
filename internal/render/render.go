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

// Package render is the renderer: the graphics driver, the images drawn with it, and
// the frames they are drawn in. It knows nothing of windows. The atlas and the command queue
// under it are process-wide, and so is its state.
package render

import (
	"bytes"
	"context"
	"errors"
	"image"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

var (
	// driver is the graphics driver. It is set once, before any frame: by Init, or in the browser
	// by the first NewSurface, as WebGL draws to the canvas it is created for.
	driver graphicsdriver.Graphics
	// activeDriver mirrors driver for lock-free reads from pixelCache (which holds img.mu and
	// therefore cannot acquire lifecycleM). Updated under lifecycleM.Lock in setDriver and
	// cleared in Terminate before closing the driver.
	activeDriver atomic.Pointer[graphicsdriver.Graphics]
	// isSingleThread mirrors options.SingleThread for lock-free checks in uploadDriver.
	isSingleThread atomic.Bool
	library        atomic.Int32

	// options are what Init was given, kept for a driver NewSurface creates.
	options Options

	// frameScreensM is a leaf lock protecting frameScreens, the screen images returned by
	// Surface.Screen in the active frame whose pending pixelCache writes must be flushed before
	// atlas.EndFrame.
	frameScreensM sync.Mutex
	frameScreens  []*Image

	// Orthogonal lifecycle axes:
	//  1. state: process lifecycle phase (phaseUninitialized -> phaseRunning -> phaseTerminating -> phaseTerminated).
	//  2. deviceReady: whether the graphics driver and its required context (e.g. WebGL canvas,
	//     desktop OpenGL drawing context) are ready for frame/GPU operations.
	//  3. inFrame: whether a frame is currently open between BeginFrame and EndFrame.
	state       atomic.Int32
	deviceReady atomic.Bool
	inFrame     atomic.Bool

	// lifecycleM is the outermost lifecycle lock serializing Init/Terminate/SetGLContext against
	// synchronous between-frame reads, Trim, DrainDisposals, and driver queries. Callbacks and
	// main-thread dispatches must never wait on lifecycleM.
	lifecycleM sync.RWMutex

	// stopRenderThread stops the render thread Init started, and renderThreadDone is closed
	// when it has stopped. Both are nil when the render thread is the caller's.
	stopRenderThread context.CancelFunc
	renderThreadDone chan struct{}

	theErr atomic.Pointer[error]

	// whiteImage is the source a fill draws from. BeginFrame replaces it once it is lost.
	whiteImage atomic.Pointer[Image]
)

const (
	phaseUninitialized int32 = iota
	phaseRunning
	phaseTerminating
	phaseTerminated
)

func init() {
	library.Store(int32(GraphicsLibraryUnknown))

	whiteImage.Store(newWhiteImage(atlas.ImageTypeRegular))
}

func newWhiteImage(imageType atlas.ImageType) *Image {
	img := NewImage(3, 3, imageType)
	// As a white image is used at Fill, use WritePixels instead.
	img.WritePixels(bytes.Repeat([]byte{0xff}, 4*img.width*img.height), image.Rect(0, 0, img.width, img.height))
	return img
}

// restoreWhiteImage replaces the white image if it is lost, as any image on an atlas page is whose
// texture was created in a batch that failed. An app can replace its own images, but not this one,
// without which no fill draws anything. The lost one is left to the garbage collector, as another
// goroutine might be drawing from it.
func restoreWhiteImage() {
	if whiteImage.Load().IsInvalidated() {
		whiteImage.Store(newWhiteImage(atlas.ImageTypeRegular))
	}
}

// Options are what Init is given.
type Options struct {
	// GraphicsLibrary is the graphics library to draw with. GraphicsLibraryAuto chooses one, and
	// the GGFX_GRAPHICS_LIBRARY environment variable can name one then.
	GraphicsLibrary GraphicsLibrary

	ColorSpace color.ColorSpace

	// SingleThread makes the caller's goroutine run the graphics commands, instead of a thread
	// of the renderer's own. The browser always runs them so: Init ignores a false SingleThread
	// there.
	SingleThread bool

	// MainThread runs a function on the OS main thread and returns when it has run. Metal sets
	// the layer's properties through it while a window is resized by the user. Nil runs the
	// function on the calling goroutine.
	MainThread func(func())
}

// Init creates the graphics driver and starts the render thread. It is called once, before
// anything is drawn: images can be made and drawn to before, but they are not rendered until a
// frame after Init. Init must be called on the main thread.
//
// In the browser, the driver is created by the first NewSurface instead, for the canvas it is
// given.
func Init(o *Options) error {
	lifecycleM.Lock()
	defer lifecycleM.Unlock()

	if p := state.Load(); p != phaseUninitialized {
		if p == phaseTerminating || p == phaseTerminated {
			return errors.New("render: Init cannot be called after Terminate")
		}
		return errors.New("render: Init is called twice")
	}
	g, lib, err := newGraphicsDriver(o.GraphicsLibrary, o)
	if err != nil {
		return err
	}
	options = *o
	options.SingleThread = o.SingleThread || forceSingleThread
	isSingleThread.Store(options.SingleThread)
	if g != nil {
		setDriver(g)
	}
	library.Store(int32(lib))

	if !options.SingleThread {
		graphicscommand.SetOSThreadAsRenderThread()
		ctx, cancel := context.WithCancel(context.Background())
		stopRenderThread = cancel
		renderThreadDone = make(chan struct{})
		go func() {
			defer close(renderThreadDone)
			graphicscommand.LoopRenderThread(ctx)
		}()
	}
	state.Store(phaseRunning)
	return nil
}

// storeDriverLocked updates driver and its atomic mirror activeDriver.
// Caller must hold lifecycleM.Lock.
func storeDriverLocked(g graphicsdriver.Graphics) {
	driver = g
	if g != nil {
		activeDriver.Store(&g)
	} else {
		activeDriver.Store(nil)
	}
}

// uploadDriver returns the graphics driver for pixel-upload auto-flushing without acquiring
// lifecycleM (preserving the lifecycleM -> img.mu lock hierarchy). It returns nil outside
// phaseRunning, before deviceReady, or in SingleThread mode so background WritePixels calls
// cannot synchronously execute GPU commands on the caller's thread or race with Terminate.
func uploadDriver() graphicsdriver.Graphics {
	if state.Load() != phaseRunning || !deviceReady.Load() || isSingleThread.Load() {
		return nil
	}
	if p := activeDriver.Load(); p != nil {
		return *p
	}
	return nil
}

func recordFrameScreen(img *Image) {
	if img == nil {
		return
	}
	frameScreensM.Lock()
	if !slices.Contains(frameScreens, img) {
		frameScreens = append(frameScreens, img)
	}
	frameScreensM.Unlock()
}

func clearFrameScreens() {
	frameScreensM.Lock()
	clear(frameScreens)
	frameScreens = frameScreens[:0]
	frameScreensM.Unlock()
}

func flushFrameScreens() {
	var stackBuf [4]*Image
	var screens []*Image
	frameScreensM.Lock()
	if len(frameScreens) > 0 {
		screens = append(stackBuf[:0], frameScreens...)
		clear(frameScreens)
		frameScreens = frameScreens[:0]
	}
	frameScreensM.Unlock()
	for _, screen := range screens {
		screen.flushPixelCache()
	}
}

// setDriver makes g the graphics driver. Caller must hold lifecycleM.Lock.
func setDriver(g graphicsdriver.Graphics) {
	if r, ok := g.(graphicsdriver.MainThreadRunner); ok && options.MainThread != nil {
		r.SetMainThreadRunner(options.MainThread)
	}
	storeDriverLocked(g)
	// Desktop OpenGL is not device-ready until SetGLContext binds its drawing context.
	// WebGL creates its driver from the first canvas surface and needs no SetGLContext.
	if _, needsGLContext := g.(graphicsdriver.GLContextSetter); !needsGLContext || runtime.GOOS == "js" {
		deviceReady.Store(true)
	}
}

// Terminate drains queued commands and disposals, closes the graphics driver, and stops the
// render thread. Nothing is rendered after it. A window system calls it before it destroys the
// context or the windows the commands draw to.
//
// Terminate is idempotent: calling it before Init or more than once returns nil.
func Terminate() error {
	lifecycleM.Lock()
	defer lifecycleM.Unlock()

	if !state.CompareAndSwap(phaseRunning, phaseTerminating) {
		return nil
	}
	activeDriver.Store(nil)
	clearFrameScreens()

	var errs []error
	if err := atlas.EndFrameIfInFrame(driver); err != nil {
		errs = append(errs, err)
	}
	inFrame.Store(false)
	if driver != nil {
		if err := atlas.DrainDisposals(driver); err != nil {
			errs = append(errs, err)
		}
		if err := graphicscommand.PrepareCloseDriver(driver); err != nil {
			errs = append(errs, err)
		}
	}
	graphicscommand.Terminate()
	if stopRenderThread != nil {
		stopRenderThread()
		<-renderThreadDone
		stopRenderThread = nil
		renderThreadDone = nil
	}
	if driver != nil {
		if err := driver.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	atlas.TerminateDeferred()
	storeDriverLocked(nil)
	deviceReady.Store(false)
	state.Store(phaseTerminated)
	return errors.Join(errs...)
}

// Terminated reports whether Terminate has completed.
func Terminated() bool {
	return state.Load() == phaseTerminated
}

// SetGLContext sets the OpenGL context everything is drawn in on the desktop. It shares objects
// with every surface's context and is never presented. A window system that uses OpenGL creates
// it after Init, with what IsOpenGLES reports, and sets it before the first frame.
func SetGLContext(c interface{ MakeContextCurrent() error }) {
	lifecycleM.Lock()
	defer lifecycleM.Unlock()

	if state.Load() != phaseRunning {
		return
	}
	if setter, ok := driver.(graphicsdriver.GLContextSetter); ok {
		setter.SetDrawingContext(c)
		deviceReady.Store(c != nil)
	}
}

// GraphicsDriver returns the graphics driver, or nil before Init or after Terminate.
func GraphicsDriver() graphicsdriver.Graphics {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	return driver
}

// Library returns the graphics library in use, or GraphicsLibraryUnknown before Init.
func Library() GraphicsLibrary {
	return GraphicsLibrary(library.Load())
}

// DriverImplementation returns the active graphics driver implementation: "go", "zig", or
// "remote" for the remote driver; or "" before Init.
func DriverImplementation() string {
	if v, ok := driverImpl.Load().(string); ok {
		return v
	}
	return ""
}

// runningDriver snapshots the graphics driver and readiness flags under lifecycleM.RLock
// for callers that cannot hold lifecycleM across blocking render-thread / main-thread waits.
func runningDriver() (g graphicsdriver.Graphics, running bool, ready bool) {
	lifecycleM.RLock()
	running = state.Load() == phaseRunning
	ready = deviceReady.Load()
	g = driver
	lifecycleM.RUnlock()
	return g, running, ready
}

// DriverMemory reports what the graphics driver holds on the GPU, and false before Init or
// with a driver that does not count it.
func DriverMemory() (graphicsdriver.MemoryStats, bool) {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	r, ok := driver.(graphicsdriver.MemoryReporter)
	if !ok {
		return graphicsdriver.MemoryStats{}, false
	}
	return r.MemoryStats()
}

// IsOpenGLES reports whether the OpenGL driver draws with OpenGL ES, which decides the context a
// window system creates for it. It is false for the other drivers.
func IsOpenGLES() bool {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	g, ok := driver.(graphicsdriver.ESReporter)
	return ok && g.IsES()
}

// SupportsDirectComposition reports whether the DirectX driver presents through
// DirectComposition, so that a window can be created without a redirection surface (#3489).
func SupportsDirectComposition() bool {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	d, ok := driver.(graphicsdriver.DirectCompositionReporter)
	return ok && d.SupportsDirectComposition()
}

// Occluded reports whether the last present went to a swap chain nothing of which is visible,
// and so returned without waiting for the display.
func Occluded() bool {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	o, ok := driver.(graphicsdriver.OcclusionReporter)
	return ok && o.IsOccluded()
}

// Flush runs the graphics commands queued in the frames since the last flush, and presents every
// surface whose screen was drawn to when present is set. It ends a frame: it advances the frame
// clock, recent.Now, and runs the frame sweepers.
func Flush(present bool) error {
	g, running, ready := runningDriver()
	if !running {
		return errors.New("render: Flush is called before Init or after Terminate")
	}
	if !ready || g == nil {
		return errors.New("render: graphics device is not ready")
	}
	if inFrame.Load() {
		panic("render: Flush is called inside a frame")
	}
	sweep(recent.Advance())
	if err := atlas.FlushCommands(g, present); err != nil {
		return err
	}
	runPostFlushHooks()
	return nil
}

// CheckOutsideFrame panics if a frame is open, naming op, prefixed with its package, as the
// operation that must be called outside one. An operation calls it before any of its effects, so
// that a misplaced call leaves nothing half done.
func CheckOutsideFrame(op string) {
	if inFrame.Load() {
		panic(op + " is called inside a frame")
	}
}

// DrainDisposals flushes queued disposals synchronously on the render thread without running Trim
// or advancing the frame clock. Must be called outside a frame.
func DrainDisposals() error {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		return nil
	}
	if inFrame.Load() {
		panic("render: inFrame must be false in DrainDisposals")
	}
	err := atlas.DrainDisposals(driver)
	if err != nil {
		setError(err)
	}
	return err
}

// Trim releases cached resources that age by frame count (mipmap levels, registered frame sweepers
// such as vector stencil caches, atlas pages, command-queue staging buffers, and upload byte pools)
// as if a long idle had elapsed. Must be called outside a frame.
func Trim() error {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		return nil
	}
	if inFrame.Load() {
		panic("render: Trim must be called outside a frame")
	}

	drainErr := atlas.DrainForTrim(driver)

	const minAdvance = 2*graphicscommand.BufferPeakWindow + recent.Window
	cur := recent.Now()
	target := ((cur+minAdvance)/recent.Window + 1) * recent.Window
	now := recent.AdvanceBy(target - cur)

	sweep(now)
	trimErr := atlas.Trim(driver, now)
	err := errors.Join(drainErr, trimErr)
	if err != nil {
		setError(err)
	}
	return err
}

// loadError returns the error a read of pixels ran into, if any.
func loadError() error {
	if err := theErr.Load(); err != nil {
		return *err
	}
	return nil
}

// setError records e, joined with the errors recorded before it.
func setError(e error) {
	if e == nil {
		return
	}
	for {
		oldErr := theErr.Load()
		var newErr error
		if oldErr != nil {
			newErr = errors.Join(*oldErr, e)
		} else {
			newErr = e
		}
		if theErr.CompareAndSwap(oldErr, &newErr) {
			break
		}
	}
}

// Tick returns the frame clock, recent.Now: the clock that the image GC, the glyph caches and every
// buffer that gives back unused room age by.
func Tick() int64 {
	return recent.Now()
}

// CompletedFrames returns the number of final (non-intermediate) flushes whose driver End has
// completed without error on the render thread.
func CompletedFrames() uint64 {
	return graphicscommand.CompletedFrames()
}

// drainError returns and clears the error a read of pixels ran into, if any.
func drainError() error {
	if err := theErr.Swap(nil); err != nil {
		return *err
	}
	return nil
}

// BeginFrame begins a frame. Screens are drawn between BeginFrame and EndFrame, which is called
// when BeginFrame succeeded. BeginFrame returns the error a read of pixels ran into, as the read
// itself cannot.
func BeginFrame() error {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		return errors.New("render: BeginFrame is called before Init or after Terminate")
	}
	if !deviceReady.Load() || driver == nil {
		return errors.New("render: graphics device is not ready")
	}
	if inFrame.Load() {
		panic("render: BeginFrame is called while already in a frame")
	}
	g := driver
	if err := atlas.BeginFrame(g); err != nil {
		return err
	}
	clearFrameScreens()
	inFrame.Store(true)
	if err := drainError(); err != nil {
		endErr := atlas.EndFrame(g)
		inFrame.Store(false)
		return errors.Join(err, endErr)
	}
	restoreWhiteImage()
	return nil
}

// DiscardDeferred drops what was drawn outside a frame and waits for the next BeginFrame, without
// running it. See host.DiscardDeferred.
func DiscardDeferred() {
	atlas.DiscardDeferred()
}

// EndFrame ends the frame BeginFrame began.
func EndFrame() error {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		return errors.New("render: EndFrame is called before Init or after Terminate")
	}
	if !inFrame.Load() {
		panic("render: EndFrame is called outside a frame")
	}
	g := driver
	defer inFrame.Store(false)
	flushFrameScreens()
	return atlas.EndFrame(g)
}

// FinishForcedFrame waits for a frame drawn and flushed while the main thread was blocked, as in
// a live resize on macOS, to be presented.
func FinishForcedFrame() error {
	g, running, ready := runningDriver()
	if !running {
		return errors.New("render: FinishForcedFrame is called before Init or after Terminate")
	}
	if !ready || g == nil {
		return errors.New("render: graphics device is not ready")
	}
	return graphicscommand.FinishForcedFrame(g)
}

func readPixels(img *Image, pixels []byte, region image.Rectangle) error {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		panic("render: ReadPixels cannot be called before Init or after Terminate")
	}
	if loadError() != nil {
		return nil
	}
	if !deviceReady.Load() || driver == nil || !atlas.Inited() {
		return errors.New("render: graphics driver is not initialized")
	}
	return img.readPixels(pixels, region)
}

func readPixel(img *Image, x, y int) ([4]byte, error) {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		panic("render: ReadPixels cannot be called before Init or after Terminate")
	}
	if loadError() != nil {
		return [4]byte{}, nil
	}
	if !deviceReady.Load() || driver == nil || !atlas.Inited() {
		return [4]byte{}, errors.New("render: graphics driver is not initialized")
	}
	return img.readPixel(x, y)
}
