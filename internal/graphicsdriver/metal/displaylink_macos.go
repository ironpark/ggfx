// Copyright 2025 The Ebitengine Authors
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
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/ca"
)

func (v *view) initDisplayLink() error {
	return v.initCADisplayLink()
}

var (
	cvDisplayLinkCreateWithActiveCGDisplays func(displayLinkOut *uintptr) int32
	cvDisplayLinkSetOutputCallback          func(displayLink uintptr, callback uintptr, userInfo uintptr) int32
	cvDisplayLinkSetCurrentCGDisplay        func(displayLink uintptr, displayID uint32) int32
	cvDisplayLinkStart                      func(displayLink uintptr) int32
	cvDisplayLinkStop                       func(displayLink uintptr) int32
	cvDisplayLinkRelease                    func(displayLink uintptr)
)

func init() {
	coreVideo, err := purego.Dlopen("/System/Library/Frameworks/CoreVideo.framework/CoreVideo", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		panic(err)
	}
	purego.RegisterLibFunc(&cvDisplayLinkCreateWithActiveCGDisplays, coreVideo, "CVDisplayLinkCreateWithActiveCGDisplays")
	purego.RegisterLibFunc(&cvDisplayLinkSetOutputCallback, coreVideo, "CVDisplayLinkSetOutputCallback")
	purego.RegisterLibFunc(&cvDisplayLinkSetCurrentCGDisplay, coreVideo, "CVDisplayLinkSetCurrentCGDisplay")
	purego.RegisterLibFunc(&cvDisplayLinkStart, coreVideo, "CVDisplayLinkStart")
	purego.RegisterLibFunc(&cvDisplayLinkStop, coreVideo, "CVDisplayLinkStop")
	purego.RegisterLibFunc(&cvDisplayLinkRelease, coreVideo, "CVDisplayLinkRelease")
}

var displayLinkOutputCallbackPtr = purego.NewCallback(displayLinkOutputCallback)

func (v *view) initCADisplayLink() error {
	// TODO: CVDisplayLink APIs are deprecated in macOS 10.15 and later.
	// Use new APIs like NSView.displayLink(target:selector:).
	var displayLinkRef uintptr
	if ret := cvDisplayLinkCreateWithActiveCGDisplays(&displayLinkRef); ret != kCVReturnSuccess {
		// Failed to get the display link, so proceed without it.
		return nil
	}
	var handle viewHandle
	pacer := newDisplayPacer(
		func() int32 { return cvDisplayLinkStart(displayLinkRef) },
		func() int32 { return cvDisplayLinkStop(displayLinkRef) },
		func() {
			// CVDisplayLinkStop returns after any in-flight output callback finishes,
			// so releasing the display link and deleting the handle here is safe.
			cvDisplayLinkRelease(displayLinkRef)
			deleteViewHandle(handle)
		},
	)
	handle = newViewHandle(pacer)
	if ret := cvDisplayLinkSetOutputCallback(displayLinkRef, displayLinkOutputCallbackPtr, uintptr(handle)); ret != kCVReturnSuccess {
		cvDisplayLinkRelease(displayLinkRef)
		deleteViewHandle(handle)
		return nil
	}
	v.pacer = pacer
	v.displayLink = displayLinkRef
	return nil
}

// releaseDisplayLink releases the display link created at initCADisplayLink.
func (v *view) releaseDisplayLink() {
	if v.pacer == nil {
		return
	}
	v.stopFollowingScreen()
	v.pacer.release()
}

var (
	screenFollowOnce sync.Once

	class_NSNotificationCenter objc.Class
	class_NSOperationQueue     objc.Class

	sel_defaultCenter                       = objc.RegisterName("defaultCenter")
	sel_mainQueue                           = objc.RegisterName("mainQueue")
	sel_addObserverForNameObjectQueueBlock  = objc.RegisterName("addObserverForName:object:queue:usingBlock:")
	sel_removeObserver                      = objc.RegisterName("removeObserver:")
	sel_object                              = objc.RegisterName("object")
	sel_window                              = objc.RegisterName("window")
	sel_screen                              = objc.RegisterName("screen")
	sel_deviceDescription                   = objc.RegisterName("deviceDescription")
	sel_objectForKey                        = objc.RegisterName("objectForKey:")
	sel_unsignedIntValue                    = objc.RegisterName("unsignedIntValue")
	nsWindowDidChangeScreenNotificationName objc.ID
	nsScreenNumberKey                       objc.ID
)

func loadScreenFollow() {
	screenFollowOnce.Do(func() {
		class_NSNotificationCenter = objc.GetClass("NSNotificationCenter")
		class_NSOperationQueue = objc.GetClass("NSOperationQueue")
		// The values of AppKit's NSWindowDidChangeScreenNotification and of the NSScreenNumber
		// device description key are their names. Retained for the process's lifetime.
		nsWindowDidChangeScreenNotificationName = cocoa.NSString_alloc().InitWithUTF8String("NSWindowDidChangeScreenNotification").ID
		nsScreenNumberKey = cocoa.NSString_alloc().InitWithUTF8String("NSScreenNumber").ID
	})
}

// windowDisplayID returns the CGDirectDisplayID of the screen showing window, and false when it
// is on no screen. It runs on the main thread, with window alive.
func windowDisplayID(window objc.ID) (uint32, bool) {
	if window == 0 {
		return 0, false
	}
	screen := window.Send(sel_screen)
	if screen == 0 {
		return 0, false
	}
	desc := screen.Send(sel_deviceDescription)
	if desc == 0 {
		return 0, false
	}
	num := desc.Send(sel_objectForKey, nsScreenNumberKey)
	if num == 0 {
		return 0, false
	}
	return objc.Send[uint32](num, sel_unsignedIntValue), true
}

// displayOfWindow is windowDisplayID, replaced in tests.
var displayOfWindow = windowDisplayID

// mainOperationQueue returns the main operation queue, which runs notification blocks on the main
// thread.
func mainOperationQueue() objc.ID {
	loadScreenFollow()
	if class_NSOperationQueue == 0 {
		return 0
	}
	return objc.ID(class_NSOperationQueue).Send(sel_mainQueue)
}

// followScreen points the display link at the display showing window, the view's window, now and
// whenever the window moves to another screen, so that frames pace to that display's refresh
// rather than the main display's when displays of different refresh rates are attached.
// CoreVideo's default is the first active display, which stays when the view is in no window yet
// at setNSView. It runs on the main thread, once, from setNSView. The notification block runs on
// queue (the main queue; 0, in tests, runs it on the posting thread) and messages only the window
// posting the notification, which is alive while it posts: the driver does not own the NSView or
// its window, and a host may destroy them as soon as a queued Dispose is issued.
func (v *view) followScreen(window, queue objc.ID) {
	if v.pacer == nil || v.displayLink == 0 || window == 0 {
		return
	}
	loadScreenFollow()
	if class_NSNotificationCenter == 0 {
		return
	}
	v.screenChanged(window)
	v.screenBlock = objc.NewBlock(func(_ objc.Block, note objc.ID) {
		v.screenChanged(note.Send(sel_object))
	})
	center := objc.ID(class_NSNotificationCenter).Send(sel_defaultCenter)
	// Observing window alone; the notification center does not retain it.
	obs := center.Send(sel_addObserverForNameObjectQueueBlock, nsWindowDidChangeScreenNotificationName, window, queue, v.screenBlock)
	obs.Send(sel_retain)
	v.screenObserver = obs
}

// screenChanged points the display link at the display showing window. Under the pacer's lock a
// released view's display link, which the pacer's release frees, is never touched.
func (v *view) screenChanged(window objc.ID) {
	v.pacer.locked(func() {
		if id, ok := displayOfWindow(window); ok {
			cvDisplayLinkSetCurrentCGDisplay(v.displayLink, id)
		}
	})
}

// stopFollowingScreen removes the screen change observer followScreen added. It runs on any
// thread.
func (v *view) stopFollowingScreen() {
	if v.screenObserver == 0 {
		return
	}
	center := objc.ID(class_NSNotificationCenter).Send(sel_defaultCenter)
	center.Send(sel_removeObserver, v.screenObserver)
	v.screenObserver.Send(sel_release)
	v.screenObserver = 0
	// The notification center holds a copy of its own while the observer is registered.
	v.screenBlock.Release()
	v.screenBlock = 0
}

// displayLinkOutputCallback is the callback function for CVDisplayLink.
// The signature matches CVDisplayLinkOutputCallback:
// CVReturn (*CVDisplayLinkOutputCallback)(CVDisplayLinkRef displayLink, const CVTimeStamp *inNow, const CVTimeStamp *inOutputTime, CVOptionFlags flagsIn, CVOptionFlags *flagsOut, void *displayLinkContext)
func displayLinkOutputCallback(displayLink uintptr, inNow, inOutputTime uintptr, flagsIn uint64, flagsOut *uint64, displayLinkContext uintptr) int32 {
	p := viewHandle(displayLinkContext).Value()
	if p == nil {
		return 0
	}
	p.onCallback()
	return 0
}

// updatePresentationState takes the window state the window system last set (see setWindowState)
// for the frame. This must be called at the beginning of a frame.
func (v *view) updatePresentationState() {
	v.liveResizing.Store(v.windowLiveResizing.Load())

	if v.chain != nil {
		return
	}

	// presentsWithTransaction is enabled unless the window is in the fullscreen mode (#1745,
	// #1974). Toggling presentsWithTransaction drops the current layer content immediately and
	// irrecoverably, showing the window background for a moment (#3478). The property must not
	// be toggled at the beginning of window resizing, so it is kept enabled during the entire
	// windowed lifetime instead.
	presentsWithTransaction := !v.windowFullscreen.Load()
	if v.presentsWithTransaction.Load() != presentsWithTransaction {
		if presentsWithTransaction {
			// Wait until all the drawables queued for asynchronous presentation are presented.
			// Otherwise, a pending presentation can replace the layer content after the first
			// transaction-synced presentation, and a stale frame is shown for a moment.
			for start := time.Now(); v.queuedPresents.Load() > 0 && time.Since(start) < 100*time.Millisecond; {
				time.Sleep(time.Millisecond)
			}
		}
		v.stateMu.Lock()
		ml := v.ml
		released := v.released
		v.stateMu.Unlock()
		if released || ml == (ca.MetalLayer{}) {
			return
		}
		set := func() {
			ml.SetPresentsWithTransaction(presentsWithTransaction)
		}
		if v.runOnMainThread != nil {
			v.runOnMainThread(set)
		} else {
			set()
		}
		v.presentsWithTransaction.Store(presentsWithTransaction)
	}
}

func (v *view) nextDrawable() ca.MetalDrawable {
	v.applyDrawableSizeIfNeeded()
	v.waitForDisplayLinkOutputCallback()

	v.stateMu.Lock()
	ml := v.ml
	released := v.released
	v.stateMu.Unlock()
	if released || ml == (ca.MetalLayer{}) {
		return ca.MetalDrawable{}
	}

	d, err := ml.NextDrawable()
	if err != nil {
		// Drawable is nil. This can happen at the initial state. Let's wait and see.
		return ca.MetalDrawable{}
	}
	return d
}
