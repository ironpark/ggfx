// Copyright 2019 The Ebiten Authors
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
	"runtime"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/ca"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// setNSView makes the layer the layer of nsView, which renders it and nothing else. It is called
// once, on the main thread.
func (v *view) setNSView(nsView uintptr) {
	view := cocoa.NSView{ID: objc.ID(nsView)}
	if v.chain != nil {
		view.SetLayer(uintptr(v.chain.layer))
	} else {
		view.SetLayer(uintptr(v.ml.Layer()))
	}
	view.SetWantsLayer(true)
	// The layer content is updated by the drawable presentations, not by the view's display
	// mechanism. Keep AppKit from updating the layer content, especially when window resizing
	// starts. Otherwise, the layer content is reset and the window background is shown for a
	// moment (#3478).
	view.SetLayerContentsRedrawPolicy(cocoa.NSViewLayerContentsRedrawNever)
	v.followScreen(view.ID.Send(sel_window), mainOperationQueue())
}

const (
	storageMode         = mtl.StorageModeManaged
	resourceStorageMode = mtl.ResourceStorageModeManaged
)

func (v *view) initializeOS() error {
	if v.chain == nil {
		v.stateMu.Lock()
		ml := v.ml
		v.stateMu.Unlock()
		if ml != (ca.MetalLayer{}) {
			// Match updatePresentationState from initialization so windowed CAMetalLayer
			// surfaces report SupportsUnderlay() == true before frame 1 and avoid toggling
			// presentsWithTransaction on frame 1.
			presentsWithTransaction := !v.windowFullscreen.Load()
			if presentsWithTransaction {
				ml.SetPresentsWithTransaction(true)
				v.presentsWithTransaction.Store(true)
			}
		}
	}
	if err := v.initDisplayLink(); err != nil {
		return err
	}
	return nil
}

// release releases the resources created at initialize.
func (v *view) release() {
	if !v.beginRelease() {
		return
	}
	v.releaseResources()
}

// releaseResources releases the swap chain, display link, presented handler, and layer after
// beginRelease has transitioned v to released.
func (v *view) releaseResources() {
	if v.chain != nil {
		// v.chain itself stays: Surface.SetLoops and SupportsLoops read it from any goroutine
		// without a lock, and a released chain refuses everything under its own mutex.
		v.chain.release()
	}
	v.releaseDisplayLink()
	if v.presentedHandler != 0 {
		for start := time.Now(); v.queuedPresents.Load() > 0 && time.Since(start) < 100*time.Millisecond; {
			time.Sleep(time.Millisecond)
		}
		v.presentedHandler.Release()
		v.presentedHandler = 0
	}
	v.stateMu.Lock()
	ml := v.ml
	v.ml = ca.MetalLayer{}
	v.stateMu.Unlock()
	if ml != (ca.MetalLayer{}) {
		ml.Release()
	}
}

func (v *view) waitForDisplayLinkOutputCallback() {
	if v.pacer == nil {
		return
	}
	v.pacer.wait()
}

// dropDrawables makes the layer let go of the drawables it keeps, the one on the screen too,
// for a window no longer shown: a layer lets go of its drawables when its drawable size changes,
// and allocates new ones of the size the next frame gives it again. What the window showed is
// gone, and the next frame draws it whole (see Surface.SetWindowState). Callers must serialize
// this via view.stateMu (dropping == true) so it never races with an active frame or release.
func (v *view) dropDrawables() {
	if v.dropHook != nil {
		v.dropHook()
	}
	if v.chain != nil {
		v.chain.drop()
		return
	}
	v.stateMu.Lock()
	ml := v.ml
	v.stateMu.Unlock()
	if ml != (ca.MetalLayer{}) {
		// CATransaction and NSAutoreleasePool are OS-thread-local; dropDrawables may run on
		// arbitrary caller goroutines via SetWindowState(hidden=true) or on the render thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()

		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_begin)
		cocoa.MsgSend1(objc.ID(class_CATransaction), sel_setDisableActions, 1)
		ml.SetDrawableSize(1, 1)
		cocoa.MsgSend0(objc.ID(class_CATransaction), sel_commit)
		// dropDrawables may run on a thread with no NSRunLoop to commit implicit transactions.
		ca.FlushTransaction()

		// The layer no longer has the size recorded at setDrawableSize: mark it dirty so the next
		// drawable acquisition restores it. This is independent of drawablesDropped, which only
		// tracks whether the current hide generation still needs a drop and is cleared as soon as
		// a frame takes a drawable (beginPendingDrawable), before applyDrawableSizeIfNeeded runs.
		v.stateMu.Lock()
		if v.drawableWidth > 0 && v.drawableHeight > 0 {
			v.drawableSizeDirty = true
		}
		v.stateMu.Unlock()
	}
}

// setDrawableSize records the new drawable size. The size is applied to the layer at the next
// drawable acquisition (see applyDrawableSizeIfNeeded).
//
// Changing the layer's drawable size drops the current layer content, and the drop can reach the
// screen before the next drawable is presented, showing the window background for a moment.
// Applying the size right before the drawable acquisition minimizes that period (#3478).
func (v *view) setDrawableSize(width, height int) {
	v.stateMu.Lock()
	if v.drawableWidth == width && v.drawableHeight == height {
		v.stateMu.Unlock()
		return
	}
	v.drawableWidth = width
	v.drawableHeight = height
	v.drawableSizeDirty = true
	v.stateMu.Unlock()
}

// applyDrawableSizeIfNeeded applies the drawable size recorded at setDrawableSize to the layer.
func (v *view) applyDrawableSizeIfNeeded() {
	v.stateMu.Lock()
	v.waitNotDroppingLocked()
	if !v.drawableSizeDirty || v.released || v.ml == (ca.MetalLayer{}) {
		v.stateMu.Unlock()
		return
	}
	v.drawableSizeDirty = false
	w, h := v.drawableWidth, v.drawableHeight
	ml := v.ml
	v.stateMu.Unlock()

	// While the window is being resized by the user, update the property on the main thread, so
	// that the visual side effects of the property change are applied in the same Core Animation
	// transaction as the window bounds change and the drawable presentation. A property change
	// on the rendering thread belongs to that thread's implicit transaction, which is committed
	// at an undefined time and can blank the layer for a moment (#3478).
	set := func() {
		ml.SetDrawableSize(w, h)
	}
	if v.runOnMainThread != nil && v.liveResizing.Load() {
		v.runOnMainThread(set)
	} else {
		set()
	}
}

// shouldPresentWithTransaction reports whether a drawable must be presented in sync with
// Core Animation transactions. The state is initialized at initializeOS and updated at
// updatePresentationState.
func (v *view) shouldPresentWithTransaction() bool {
	return v.presentsWithTransaction.Load()
}

// presentDrawableWithTransaction presents the drawable in sync with Core Animation transactions.
// This must be called after the command buffer is committed.
func (v *view) presentDrawableWithTransaction(cb mtl.CommandBuffer, d ca.MetalDrawable) {
	// While the window is being resized by the user, present on the main thread. The window
	// bounds change belongs to the main thread's implicit transaction, and presenting there puts
	// the new layer content in the same transaction, so the new content and the new bounds are
	// applied atomically. This works since the main thread executes posted functions while it is
	// blocked until the frame rendering for the resizing ends.
	if v.liveResizing.Load() && v.runOnMainThread != nil {
		// Wait on the render thread until GPU rendering completes before dispatching to the
		// main thread, so AppKit's main thread is never stalled on GPU execution while the
		// transaction still presents only fully rendered content.
		cb.WaitUntilCompleted()
		v.runOnMainThread(func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			pool := cocoa.NSAutoreleasePool_new()
			defer pool.Release()

			d.Present()
			// Commit the transaction immediately so that the presented drawable is on the screen
			// before the next frame starts. Otherwise, presenting a drawable frees the previously
			// displayed drawable for reuse before the transaction is committed, and the next
			// frame can render into a drawable that is still on the screen.
			ca.FlushTransaction()
		})
		return
	}

	// https://developer.apple.com/documentation/quartzcore/cametallayer/1478157-presentswithtransaction
	//
	// While presentsWithTransaction is enabled, wait until the command buffer is scheduled and
	// then present the drawable directly.
	cb.WaitUntilScheduled()
	d.Present()
	// The rendering thread has no run loop, so an implicit transaction on this thread is not
	// committed automatically. Commit it explicitly.
	ca.FlushTransaction()
}

// presentDrawable registers the drawable presentation on the command buffer.
func (v *view) presentDrawable(cb mtl.CommandBuffer, d ca.MetalDrawable) {
	// Track the number of drawables queued for presentation. updatePresentationState uses the
	// count to wait until all the queued presentations finish before switching to
	// transaction-synced presentation.
	v.presentedHandlerOnce.Do(func() {
		// addPresentedHandler is available as of macOS 10.15.4.
		if !d.CanAddPresentedHandler() {
			return
		}
		v.presentedHandler = objc.NewBlock(func(block objc.Block, drawable objc.ID) {
			v.queuedPresents.Add(-1)
		})
	})
	if v.presentedHandler != 0 {
		v.queuedPresents.Add(1)
		d.AddPresentedHandler(v.presentedHandler)
	}
	cb.PresentDrawable(d)
}
