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

package atlas

import (
	"sync"

	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// externalRelease follows an external image with an onRelease callback from its deallocation to
// the call of onRelease, so that PollExternalReleases knows whether any is outstanding.
type externalRelease struct {
	// onDeallocate, if any, is called once the image is deallocated, or collected without being
	// deallocated. It must not block, nor call this package.
	onDeallocate func()

	// requested and released are guarded by externalReleasesM.
	requested bool
	released  bool
}

var (
	// externalReleasesM guards the variables below, and the state of every externalRelease. It is a
	// leaf lock: nothing else is locked under it.
	externalReleasesM sync.Mutex

	// pendingExternalReleases is how many external images were deallocated whose onRelease has not
	// been called.
	pendingExternalReleases int

	// deferredExternalDisposals is how many of them are deallocated by a deferred function that has
	// not run, and queuedExternalDisposal reports whether the command queue may hold the disposal
	// of one: either way, the driver does not know of the deallocation until the next flush.
	deferredExternalDisposals int
	queuedExternalDisposal    bool
)

// request records that the image is deallocated, by a deferred function if deferred is set. r can
// be nil, which is what an image without an onRelease has.
func (r *externalRelease) request(deferred bool) {
	if r == nil {
		return
	}
	externalReleasesM.Lock()
	first := !r.requested
	if first {
		r.requested = true
		if !r.released {
			pendingExternalReleases++
		}
		if deferred {
			deferredExternalDisposals++
		} else {
			queuedExternalDisposal = true
		}
	}
	externalReleasesM.Unlock()

	if first && r.onDeallocate != nil {
		r.onDeallocate()
	}
}

// undefer records that the deferred function that deallocates the image ran, and so queued its
// disposal.
func (r *externalRelease) undefer() {
	if r == nil {
		return
	}
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	// DiscardDeferred may have reset the count while the function was being run.
	deferredExternalDisposals = max(deferredExternalDisposals-1, 0)
	queuedExternalDisposal = true
}

// release records that the driver released the image. The driver also releases, when it closes, the
// images that were never deallocated.
func (r *externalRelease) release() {
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	if r.released {
		return
	}
	r.released = true
	if r.requested {
		pendingExternalReleases--
	}
}

// PendingExternalReleases returns how many external images were deallocated whose onRelease has not
// been called yet.
func PendingExternalReleases() int {
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	return pendingExternalReleases
}

func hasUnflushedExternalDisposals() bool {
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	return deferredExternalDisposals > 0 || queuedExternalDisposal
}

// externalDisposalsFlushed records that the command queue was flushed. backendsM must be held since
// before the flush, so that no disposal was queued meanwhile.
func externalDisposalsFlushed() {
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	queuedExternalDisposal = false
}

// forgetDeferredExternalDisposals records that the deferred functions were dropped.
func forgetDeferredExternalDisposals() {
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	deferredExternalDisposals = 0
}

// PollExternalReleases has the driver release the external images whose GPU use has ended, without
// waiting for the GPU. With drain, it first flushes the disposals the driver does not know of yet,
// unless a frame is open: its end flushes them.
//
// drainErr is the error of that flush, which can be of any command queued before it, and pollErr
// the driver's.
func PollExternalReleases(graphicsDriver graphicsdriver.Graphics, drain bool) (drainErr, pollErr error) {
	if PendingExternalReleases() == 0 {
		return nil, nil
	}
	if drain {
		drainErr = drainExternalDisposals(graphicsDriver)
	}
	return drainErr, graphicscommand.PollExternalReleases(graphicsDriver)
}

func drainExternalDisposals(graphicsDriver graphicsdriver.Graphics) error {
	backendsM.Lock()
	defer backendsM.Unlock()
	if inFrame || !hasUnflushedExternalDisposals() {
		return nil
	}
	return drainDisposals(graphicsDriver)
}
