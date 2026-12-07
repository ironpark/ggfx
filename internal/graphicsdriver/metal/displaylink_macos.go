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
	"time"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/ca"
)

func (v *view) initDisplayLink() error {
	return v.initCADisplayLink()
}

var (
	cvDisplayLinkCreateWithActiveCGDisplays func(displayLinkOut *uintptr) int32
	cvDisplayLinkSetOutputCallback          func(displayLink uintptr, callback uintptr, userInfo uintptr) int32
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
	return nil
}

// releaseDisplayLink releases the display link created at initCADisplayLink.
func (v *view) releaseDisplayLink() {
	if v.pacer == nil {
		return
	}
	v.pacer.release()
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
	if v.presentsWithTransaction != presentsWithTransaction {
		if presentsWithTransaction {
			// Wait until all the drawables queued for asynchronous presentation are presented.
			// Otherwise, a pending presentation can replace the layer content after the first
			// transaction-synced presentation, and a stale frame is shown for a moment.
			for start := time.Now(); v.queuedPresents.Load() > 0 && time.Since(start) < 100*time.Millisecond; {
				time.Sleep(time.Millisecond)
			}
		}
		set := func() {
			v.ml.SetPresentsWithTransaction(presentsWithTransaction)
		}
		if v.runOnMainThread != nil {
			v.runOnMainThread(set)
		} else {
			set()
		}
		v.presentsWithTransaction = presentsWithTransaction
	}
}

func (v *view) nextDrawable() ca.MetalDrawable {
	v.applyDrawableSizeIfNeeded()
	v.waitForDisplayLinkOutputCallback()

	d, err := v.ml.NextDrawable()
	if err != nil {
		// Drawable is nil. This can happen at the initial state. Let's wait and see.
		return ca.MetalDrawable{}
	}
	return d
}
