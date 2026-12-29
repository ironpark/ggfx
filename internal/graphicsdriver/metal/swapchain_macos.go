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

//go:build darwin && !ios

package metal

import (
	"errors"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/ca"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// A CAMetalLayer keeps its drawables, two at the least, each a whole window of memory: 59 MB
// for a window filling a 5K display. A UI shows the same frame for minutes, and needs only the
// one on the screen meanwhile. The swap chain draws into IOSurfaces of its own instead, two, and
// shows them as a plain layer's contents; once no frame has come for swapIdle, the one not on
// the screen is made purgeable, out of the process's footprint, until the next frame takes it
// back. What it held is no loss: a frame starts from a copy of the one on the screen (see Kept).

// swapIdle is how long the swap chain waits for a frame before it lets the buffer not on the
// screen go.
const swapIdle = 250 * time.Millisecond

// useSwapChain reports whether surfaces draw into a swap chain of their own rather than a
// CAMetalLayer's drawables. GGFX_METAL_SWAPCHAIN=0 turns it off.
var useSwapChain = os.Getenv("GGFX_METAL_SWAPCHAIN") != "0"

// swapBuffer is one IOSurface of a swap chain and the texture drawn into it.
type swapBuffer struct {
	surface  uintptr // IOSurfaceRef, 0 when not made
	tex      mtl.Texture
	volatile bool // made purgeable while idle
	// shown reports that the buffer holds a frame it showed whole: with
	// the other on the screen, the frame before that one.
	shown bool
}

// swapChain is the IOSurfaces a surface draws into, and the layer that shows them. acquire and
// present run on the rendering thread, idle on a timer's goroutine and drop on the main thread;
// mu orders them.
type swapChain struct {
	layer      objc.ID // a CALayer
	device     mtl.Device
	colorSpace uintptr // the CFString naming the IOSurfaces' color space

	mu               sync.Mutex
	width, height    int
	bufs             [2]swapBuffer
	front            int // the buffer on the screen, or -1
	drawing          int // the buffer the frame draws into, or -1
	dropped          bool
	released         bool
	opaqueFlag       bool
	appliedOpaque    bool
	appliedOpaqueSet bool
	opaqueSets       int // test counter for setOpaque: sends
	idleTimer        *time.Timer
	motion           motionManager
	// onScreen is whether the layer shows a frame of the chain: from the first present shown
	// until the chain is dropped.
	onScreen bool
}

// setMotion records the compositor-driven layers the chain shows over its buffers from now, the
// moment that now names. With MotionWithFrame they are applied in the next present's
// CATransaction, in one step with the frame; with MotionNow in a transaction of their own before
// setMotion returns, unless the chain shows nothing yet, or no more, when they wait for the first
// present as well. It reports false once c is released.
func (c *swapChain) setMotion(layers []graphicsdriver.MotionLayer, commit graphicsdriver.MotionCommit, now time.Time) bool {
	if loadCALoops() != nil {
		return false
	}
	hostNow := caCurrentMediaTime()
	if commit == graphicsdriver.MotionNow {
		// A transaction and autorelease pool belong to the thread they began on, and any
		// goroutine may be here.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()
	}
	ok, applied := c.setMotionLocked(layers, commit, hostNow, now)
	if applied {
		// The calling thread may have no run loop to commit its implicit transaction.
		ca.FlushTransaction()
	}
	return ok
}

// setMotionLocked is setMotion under the chain's lock, which it lets go of whatever happens.
// applied is whether a transaction was committed.
func (c *swapChain) setMotionLocked(layers []graphicsdriver.MotionLayer, commit graphicsdriver.MotionCommit, hostNow float64, now time.Time) (ok, applied bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released {
		return false, false
	}
	if !c.motion.setPending(layers, hostNow, now) {
		return false, false
	}
	// A chain whose frame is not on the layer yet, or no more, has nothing to show layers over.
	if commit == graphicsdriver.MotionNow && !c.dropped && c.onScreen && c.front >= 0 && c.layer != 0 {
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_begin)
		cocoa.MsgSend1(objc.ID(class_CATransaction), sel_setDisableActions, 1)
		c.motion.applyLocked(c.layer, c.width, c.height, c.colorSpace)
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_commit)
		applied = true
	}
	return true, applied
}

// hasMotionSprite reports whether c currently holds a resident sprite or flip book for
// (id, version) in its pending layers or GPU caches.
func (c *swapChain) hasMotionSprite(id, version uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released {
		return false
	}
	return c.motion.hasSprite(id, version)
}

// alive reports whether c is not released yet.
func (c *swapChain) alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.released
}

var (
	class_CALayer       = objc.GetClass("CALayer")
	class_CATransaction = objc.GetClass("CATransaction")

	sel_layer             = objc.RegisterName("layer")
	sel_retain            = objc.RegisterName("retain")
	sel_release           = objc.RegisterName("release")
	sel_setContents       = objc.RegisterName("setContents:")
	sel_setOpaque         = objc.RegisterName("setOpaque:")
	sel_begin             = objc.RegisterName("begin")
	sel_commit            = objc.RegisterName("commit")
	sel_setDisableActions = objc.RegisterName("setDisableActions:")
)

// ioSurface holds what the swap chain and external IOSurface import call in IOSurface and Core Foundation.
var ioSurface struct {
	once sync.Once
	err  error

	create, isInUse, setPurgeable, setValue         uintptr
	lock, unlock, baseAddress, bytesPerRow          uintptr
	getTypeID, getWidth, getHeight, getPixelFormat  uintptr
	getPlaneCount, getBytesPerElement, getAllocSize uintptr
	getElementWidth, getElementHeight               uintptr
	incrementUseCount, decrementUseCount            uintptr
	cfGetTypeID, cfRetain, cfRelease                uintptr
	dictCreate, dictSet, numCreate                  uintptr
	keyCallbacks, valueCallbacks                    uintptr
	kWidth, kHeight, kBytesPerElement               uintptr
	kPixelFormat, kColorSpace                       uintptr
	kSRGB, kDisplayP3                               uintptr

	// What the import of a bi-planar (NV12) surface reads of its planes.
	getWidthOfPlane, getHeightOfPlane                uintptr
	getBytesPerElementOfPlane, getBytesPerRowOfPlane uintptr
	getElementWidthOfPlane, getElementHeightOfPlane  uintptr

	// What tells the YCbCr matrix of a surface. These are optional: any may be zero, and the
	// matrix is then not known (see ioSurfaceYCbCrMatrix).
	copyValue, kYCbCrMatrix               uintptr
	cfStringGetTypeID, cfStringGetCString uintptr
}

const (
	purgeableNonVolatile = 0
	purgeableVolatile    = 1
	purgeableEmpty       = 2
	pixelFormatBGRA      = 0x42475241 // 'BGRA'
	cfNumberSInt32Type   = 3
)

func loadIOSurface() error {
	s := &ioSurface
	s.once.Do(func() {
		libs := map[string]uintptr{}
		for _, path := range []string{
			"/System/Library/Frameworks/IOSurface.framework/IOSurface",
			"/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
			"/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
		} {
			lib, err := purego.Dlopen(path, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
			if err != nil {
				s.err = err
				return
			}
			libs[path] = lib
		}
		var errs []error
		fn := func(lib, name string) uintptr {
			p, err := purego.Dlsym(libs["/System/Library/Frameworks/"+lib+".framework/"+lib], name)
			if err != nil {
				errs = append(errs, err)
			}
			return p
		}
		// optional is fn for a symbol the loader does without: one that is missing is 0.
		optional := func(lib, name string) uintptr {
			p, err := purego.Dlsym(libs["/System/Library/Frameworks/"+lib+".framework/"+lib], name)
			if err != nil {
				return 0
			}
			return p
		}
		// A constant is a pointer to the CFString, which is what is passed.
		constant := func(lib, name string) uintptr {
			p := fn(lib, name)
			if p == 0 {
				return 0
			}
			return **(**uintptr)(unsafe.Pointer(&p))
		}
		s.create = fn("IOSurface", "IOSurfaceCreate")
		s.isInUse = fn("IOSurface", "IOSurfaceIsInUse")
		s.setPurgeable = fn("IOSurface", "IOSurfaceSetPurgeable")
		s.setValue = fn("IOSurface", "IOSurfaceSetValue")
		s.lock = fn("IOSurface", "IOSurfaceLock")
		s.unlock = fn("IOSurface", "IOSurfaceUnlock")
		s.baseAddress = fn("IOSurface", "IOSurfaceGetBaseAddress")
		s.bytesPerRow = fn("IOSurface", "IOSurfaceGetBytesPerRow")
		s.getTypeID = fn("IOSurface", "IOSurfaceGetTypeID")
		s.getWidth = fn("IOSurface", "IOSurfaceGetWidth")
		s.getHeight = fn("IOSurface", "IOSurfaceGetHeight")
		s.getPixelFormat = fn("IOSurface", "IOSurfaceGetPixelFormat")
		s.getPlaneCount = fn("IOSurface", "IOSurfaceGetPlaneCount")
		s.getBytesPerElement = fn("IOSurface", "IOSurfaceGetBytesPerElement")
		s.getAllocSize = fn("IOSurface", "IOSurfaceGetAllocSize")
		s.getElementWidth = fn("IOSurface", "IOSurfaceGetElementWidth")
		s.getElementHeight = fn("IOSurface", "IOSurfaceGetElementHeight")
		s.incrementUseCount = fn("IOSurface", "IOSurfaceIncrementUseCount")
		s.decrementUseCount = fn("IOSurface", "IOSurfaceDecrementUseCount")
		s.kWidth = constant("IOSurface", "kIOSurfaceWidth")
		s.kHeight = constant("IOSurface", "kIOSurfaceHeight")
		s.kBytesPerElement = constant("IOSurface", "kIOSurfaceBytesPerElement")
		s.kPixelFormat = constant("IOSurface", "kIOSurfacePixelFormat")
		s.kColorSpace = constant("IOSurface", "kIOSurfaceColorSpace")
		s.cfGetTypeID = fn("CoreFoundation", "CFGetTypeID")
		s.cfRetain = fn("CoreFoundation", "CFRetain")
		s.cfRelease = fn("CoreFoundation", "CFRelease")
		s.dictCreate = fn("CoreFoundation", "CFDictionaryCreateMutable")
		s.dictSet = fn("CoreFoundation", "CFDictionarySetValue")
		s.numCreate = fn("CoreFoundation", "CFNumberCreate")
		// The callbacks are structs, passed by their address.
		s.keyCallbacks = fn("CoreFoundation", "kCFTypeDictionaryKeyCallBacks")
		s.valueCallbacks = fn("CoreFoundation", "kCFTypeDictionaryValueCallBacks")
		s.kSRGB = constant("CoreGraphics", "kCGColorSpaceSRGB")
		s.kDisplayP3 = constant("CoreGraphics", "kCGColorSpaceDisplayP3")
		s.getWidthOfPlane = fn("IOSurface", "IOSurfaceGetWidthOfPlane")
		s.getHeightOfPlane = fn("IOSurface", "IOSurfaceGetHeightOfPlane")
		s.getBytesPerElementOfPlane = fn("IOSurface", "IOSurfaceGetBytesPerElementOfPlane")
		s.getBytesPerRowOfPlane = fn("IOSurface", "IOSurfaceGetBytesPerRowOfPlane")
		s.getElementWidthOfPlane = fn("IOSurface", "IOSurfaceGetElementWidthOfPlane")
		s.getElementHeightOfPlane = fn("IOSurface", "IOSurfaceGetElementHeightOfPlane")
		// The key is the one constant of the matrix IOSurface exports: the names of the matrices
		// (kIOSurfaceYCbCrMatrix_ITU_R_*) are not symbols of it, and are compared as text.
		s.copyValue = optional("IOSurface", "IOSurfaceCopyValue")
		if p := optional("IOSurface", "kIOSurfaceYCbCrMatrix"); p != 0 {
			s.kYCbCrMatrix = **(**uintptr)(unsafe.Pointer(&p))
		}
		s.cfStringGetTypeID = optional("CoreFoundation", "CFStringGetTypeID")
		s.cfStringGetCString = optional("CoreFoundation", "CFStringGetCString")
		s.err = errors.Join(errs...)
	})
	return s.err
}

// newSwapChain makes a swap chain for device, of colorSpace, and its layer.
func newSwapChain(device mtl.Device, colorSpace color.ColorSpace) (*swapChain, error) {
	if err := loadIOSurface(); err != nil {
		return nil, err
	}
	c := &swapChain{device: device, front: -1, drawing: -1, opaqueFlag: true, appliedOpaque: true, appliedOpaqueSet: true}
	switch colorSpace {
	case color.ColorSpaceDisplayP3:
		c.colorSpace = ioSurface.kDisplayP3
	default:
		c.colorSpace = ioSurface.kSRGB
	}
	c.layer = objc.ID(cocoa.MsgSend0(objc.ID(class_CALayer), sel_layer))
	cocoa.MsgSend0(c.layer, sel_retain)
	cocoa.MsgSend1(c.layer, sel_setOpaque, 1)
	c.opaqueSets++
	// The contents fill the layer, as a CAMetalLayer's drawable does: a frame is drawn at the
	// layer's size in pixels, and a frame of another, while the window is being resized, is
	// shown stretched until the next.
	return c, nil
}

// setOpaqueInitial sets the initial layer opacity during NewSurface on the main thread.
func (c *swapChain) setOpaqueInitial(opaque bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opaqueFlag = opaque
	if c.layer != 0 && (!c.appliedOpaqueSet || c.appliedOpaque != opaque) {
		cocoa.MsgSend1(c.layer, sel_setOpaque, boolToUintptr(opaque))
		c.opaqueSets++
	}
	c.appliedOpaque = opaque
	c.appliedOpaqueSet = true
}

// setOpaque records the target layer opacity, applied atomically in the next present's (or
// skipped-frame drain's) CATransaction. Reports whether the target opacity changed.
func (c *swapChain) setOpaque(opaque bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := c.opaqueFlag != opaque
	c.opaqueFlag = opaque
	return changed
}

// hasPendingOpaque reports whether c's layer has an unapplied opacity change.
func (c *swapChain) hasPendingOpaque() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.released && c.layer != 0 && (!c.appliedOpaqueSet || c.appliedOpaque != c.opaqueFlag)
}

// applyOpaqueInTransaction applies c.opaqueFlag to c.layer inside an active CATransaction if it
// differs from the last applied value. Reports whether the layer was mutated.
func (c *swapChain) applyOpaqueInTransaction() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released || c.layer == 0 {
		return false
	}
	if c.appliedOpaqueSet && c.appliedOpaque == c.opaqueFlag {
		return false
	}
	cocoa.MsgSend1(c.layer, sel_setOpaque, boolToUintptr(c.opaqueFlag))
	c.appliedOpaque = c.opaqueFlag
	c.appliedOpaqueSet = true
	c.opaqueSets++
	return true
}

// newBGRASurface makes an IOSurface of width by height BGRA pixels, whose colors are of the color
// space that the CFString colorSpace names. It returns 0 when none can be made; the caller
// releases what it returns.
func newBGRASurface(width, height int, colorSpace uintptr) uintptr {
	s := &ioSurface
	num := func(v int32) uintptr {
		r, _, _ := purego.SyscallN(s.numCreate, 0, cfNumberSInt32Type, uintptr(unsafe.Pointer(&v)))
		return r
	}
	dict, _, _ := purego.SyscallN(s.dictCreate, 0, 0, s.keyCallbacks, s.valueCallbacks)
	defer purego.SyscallN(s.cfRelease, dict)
	for _, kv := range [][2]uintptr{
		{s.kWidth, num(int32(width))},
		{s.kHeight, num(int32(height))},
		{s.kBytesPerElement, num(4)},
		{s.kPixelFormat, num(pixelFormatBGRA)},
	} {
		purego.SyscallN(s.dictSet, dict, kv[0], kv[1])
		purego.SyscallN(s.cfRelease, kv[1])
	}
	surface, _, _ := purego.SyscallN(s.create, dict)
	if surface != 0 {
		purego.SyscallN(s.setValue, surface, s.kColorSpace, colorSpace)
	}
	return surface
}

// newSurface makes an IOSurface of width by height pixels, and the texture drawn into it.
func (c *swapChain) newSurface(width, height int) (swapBuffer, bool) {
	s := &ioSurface
	surface := newBGRASurface(width, height, c.colorSpace)
	if surface == 0 {
		return swapBuffer{}, false
	}
	tex := c.device.NewTextureWithIOSurface(mtl.TextureDescriptor{
		TextureType: mtl.TextureType2D,
		PixelFormat: mtl.PixelFormatBGRA8UNorm,
		Width:       width,
		Height:      height,
		StorageMode: textureStorageMode(c.device),
		Usage:       mtl.TextureUsageRenderTarget | mtl.TextureUsageShaderRead,
	}, surface, 0)
	if tex == (mtl.Texture{}) {
		purego.SyscallN(s.cfRelease, surface)
		return swapBuffer{}, false
	}
	return swapBuffer{surface: surface, tex: tex}, true
}

// freeLocked lets go of buffer i.
func (c *swapChain) freeLocked(i int) {
	b := &c.bufs[i]
	if b.surface == 0 {
		return
	}
	b.tex.Release()
	purego.SyscallN(ioSurface.cfRelease, b.surface)
	*b = swapBuffer{}
}

// mostInUseWait is how long acquire waits for the window server to finish with the buffer it is
// to draw into, which it may still read for the frame it shows until the next refresh.
const mostInUseWait = 20 * time.Millisecond

// acquire returns the texture the next frame draws into, width by height pixels: the buffer not
// on the screen. It returns a zero texture when there is none to be had. previous reports that
// the texture holds the frame shown before the one on the screen, so that only what that one
// changed need be copied to bring it up to it.
func (c *swapChain) acquire(width, height int) (tex mtl.Texture, previous bool) {
	c.mu.Lock()
	if c.released || width <= 0 || height <= 0 {
		c.mu.Unlock()
		return mtl.Texture{}, false
	}
	c.dropped = false
	if c.width != width || c.height != height {
		// The layer keeps what it shows until the first frame of the new size replaces it.
		c.freeLocked(0)
		c.freeLocked(1)
		c.width, c.height, c.front = width, height, -1
	}
	i := 0
	if c.front == 0 {
		i = 1
	}
	b := &c.bufs[i]
	if b.surface == 0 {
		nb, ok := c.newSurface(width, height)
		if !ok {
			c.mu.Unlock()
			return mtl.Texture{}, false
		}
		*b = nb
	}
	if b.volatile {
		// What the system took of it while idle is gone: the frame copies all of the one on the
		// screen over it.
		var old uint32
		purego.SyscallN(ioSurface.setPurgeable, b.surface, purgeableNonVolatile, uintptr(unsafe.Pointer(&old)))
		b.volatile = false
		if old == purgeableEmpty {
			b.shown = false
		}
	}
	previous = b.shown && c.front >= 0
	b.shown = false // drawn into from now on
	surf := b.surface
	tex = b.tex
	c.drawing = i
	purego.SyscallN(ioSurface.cfRetain, surf)
	c.mu.Unlock()

	// Wait for the window server without holding c.mu so drop() on the main thread does not stall.
	for start := time.Now(); time.Since(start) < mostInUseWait; time.Sleep(250 * time.Microsecond) {
		if r, _, _ := purego.SyscallN(ioSurface.isInUse, surf); r&0xff == 0 {
			break
		}
	}
	purego.SyscallN(ioSurface.cfRelease, surf)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released || c.drawing != i || c.bufs[i].surface != surf {
		return mtl.Texture{}, false
	}
	return tex, previous
}

// discardDrawing cancels an acquired-but-unpresented drawing buffer (e.g., on resize or screen
// disposal before present) so a subsequent acquire takes a fresh buffer at the new size.
func (c *swapChain) discardDrawing() {
	c.mu.Lock()
	c.drawing = -1
	c.mu.Unlock()
}

// present shows the buffer the frame drew into once cb, committed, is scheduled, or on the main
// thread once it is completed when the window is being resized, so that the new contents and the
// window's new bounds are shown together.
func (c *swapChain) present(cb mtl.CommandBuffer, onMainThread func(func())) {
	c.presentWithHooks(cb, onMainThread, nil)
}

// presentWithHooks presents the drawn IOSurface and runs hooks in FIFO order inside the same
// CATransaction on onMainThread, strictly AFTER releasing c.mu so hooks may safely call SetOpaque
// or other surface methods without deadlocking.
func (c *swapChain) presentWithHooks(cb mtl.CommandBuffer, onMainThread func(func()), hooks []func()) {
	c.mu.Lock()
	i := c.drawing
	c.drawing = -1
	if c.released || i < 0 || c.bufs[i].surface == 0 {
		c.mu.Unlock()
		if len(hooks) > 0 && onMainThread != nil {
			onMainThread(func() {
				runInCATransaction(func() bool {
					for _, fn := range hooks {
						fn()
					}
					return true
				})
			})
		}
		return
	}
	surface := c.bufs[i].surface
	layer := c.layer
	purego.SyscallN(ioSurface.cfRetain, surface)
	cocoa.MsgSend0(layer, sel_retain)
	c.bufs[i].shown = true
	c.front = i
	if c.idleTimer == nil {
		c.idleTimer = time.AfterFunc(swapIdle, c.idle)
	} else {
		c.idleTimer.Reset(swapIdle)
	}
	c.mu.Unlock()

	show := func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()
		defer func() {
			purego.SyscallN(ioSurface.cfRelease, surface)
			cocoa.MsgSend0(layer, sel_release)
		}()
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_begin)
		valid := false
		defer func() {
			cocoa.MsgSend0(objc.ID(class_CATransaction), sel_commit)
			if valid || len(hooks) > 0 {
				// The rendering thread has no run loop to commit its implicit transaction.
				ca.FlushTransaction()
			}
		}()
		cocoa.MsgSend1(objc.ID(class_CATransaction), sel_setDisableActions, 1)

		c.mu.Lock()
		valid = !c.released && !c.dropped && c.layer == layer && c.front == i && c.bufs[i].surface == surface
		if valid {
			if !c.appliedOpaqueSet || c.appliedOpaque != c.opaqueFlag {
				cocoa.MsgSend1(layer, sel_setOpaque, boolToUintptr(c.opaqueFlag))
				c.appliedOpaque = c.opaqueFlag
				c.appliedOpaqueSet = true
				c.opaqueSets++
			}
			cocoa.MsgSend1(layer, sel_setContents, surface)
			c.onScreen = true
			c.motion.applyLocked(layer, c.width, c.height, c.colorSpace)
		}
		c.mu.Unlock()

		// Run hooks outside c.mu so re-entrant calls (e.g. SetOpaque) cannot deadlock,
		// while still committing inside the exact same CATransaction.
		for _, fn := range hooks {
			fn()
		}
	}
	if onMainThread != nil {
		// Wait on the render thread for GPU completion before dispatching to AppKit's main
		// thread so the main thread is never stalled on GPU execution.
		cb.WaitUntilCompleted()
		onMainThread(show)
		return
	}
	cb.WaitUntilScheduled()
	show()
}

// idle makes the buffer not on the screen purgeable, out of the footprint, for no frame came
// for swapIdle.
func (c *swapChain) idle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.bufs {
		b := &c.bufs[i]
		if i == c.front || i == c.drawing || b.surface == 0 || b.volatile {
			continue
		}
		var old uint32
		purego.SyscallN(ioSurface.setPurgeable, b.surface, purgeableVolatile, uintptr(unsafe.Pointer(&old)))
		b.volatile = true
	}
}

// drop lets go of both buffers and what the layer shows, for a window no longer shown. It runs
// between frames on either the main thread, caller goroutine, or the rendering thread.
func (c *swapChain) drop() {
	c.mu.Lock()
	if c.released || c.drawing >= 0 {
		// A frame is being drawn; the window hides after it.
		c.mu.Unlock()
		return
	}
	c.dropped = true
	// CATransaction and NSAutoreleasePool are OS-thread-local; pin the thread and create a
	// local pool spanning begin, dropLayersLocked, commit, Metal texture releases, and flush.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	flushedLayer := false
	if c.layer != 0 {
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_begin)
		cocoa.MsgSend1(objc.ID(class_CATransaction), sel_setDisableActions, 1)
		cocoa.MsgSend1(c.layer, sel_setContents, 0)
		// The motion layers stay pending: the first present after the window returns shows them
		// again.
		c.motion.dropLayersLocked()
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_commit)
		flushedLayer = true
	}
	c.freeLocked(0)
	c.freeLocked(1)
	c.front = -1
	c.onScreen = false
	c.mu.Unlock()
	if flushedLayer {
		// drop may run on a thread with no NSRunLoop to commit implicit transactions.
		ca.FlushTransaction()
	}
}

// release lets go of everything the swap chain holds. It runs on the rendering thread (Dispose),
// the caller goroutine (Graphics.Close), or the main thread (a failed NewSurface).
func (c *swapChain) release() {
	// CATransaction and NSAutoreleasePool are OS-thread-local; pin the thread and create a
	// local pool spanning begin, clearLocked, commit, layer release, and flush.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	c.mu.Lock()
	c.released = true
	if c.idleTimer != nil {
		c.idleTimer.Stop()
	}
	c.freeLocked(0)
	c.freeLocked(1)
	c.front, c.drawing = -1, -1
	flushedLayer := false
	if c.layer != 0 {
		// The motion sublayers leave the layer, which the view may still show, in one transaction
		// without implicit animations, as drop and present change it.
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_begin)
		cocoa.MsgSend1(objc.ID(class_CATransaction), sel_setDisableActions, 1)
		c.motion.clearLocked()
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_commit)
		flushedLayer = true
		cocoa.MsgSend0(c.layer, sel_release)
		c.layer = 0
		c.appliedOpaqueSet = false
	}
	c.mu.Unlock()
	if flushedLayer {
		// The calling thread may have no NSRunLoop to commit implicit transactions.
		ca.FlushTransaction()
	}
}
