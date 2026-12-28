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

// externalRelease follows an external image from its deallocation to the driver's release
// notification (even when the caller passed a nil onRelease), so that PollExternalReleases knows
// whether any deallocated external image still awaits GPU retirement and native resource cleanup.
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

	// pendingExternalReleases is how many external images were deallocated whose GPU retirement
	// release has not been completed yet.
	pendingExternalReleases int

	// queuedExternalDisposal reports whether the command queue may hold the disposal of an external
	// image, which the driver does not know of until the next flush.
	queuedExternalDisposal bool
)

// request records that the image is deallocated, or is to be by a deferred function. r can be nil,
// which is what a non-external image has.
func (r *externalRelease) request() {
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
	}
	externalReleasesM.Unlock()

	if first && r.onDeallocate != nil {
		r.onDeallocate()
	}
}

// queued records that the disposal of the image was queued.
func (r *externalRelease) queued() {
	if r == nil {
		return
	}
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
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

// PendingExternalReleases returns how many external images were deallocated whose GPU retirement
// release has not completed yet.
func PendingExternalReleases() int {
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	return pendingExternalReleases
}

// hasUnflushedExternalDisposals reports whether a flush may tell the driver of the disposal of an
// external image. An asynchronous flush that failed leaves its disposals to the next one.
func hasUnflushedExternalDisposals() bool {
	externalReleasesM.Lock()
	queued := queuedExternalDisposal
	externalReleasesM.Unlock()
	return queued || hasDeferredReleases() || graphicscommand.HasPendingDisposals()
}

// externalDisposalsFlushed records that the command queue was flushed. backendsM must be held since
// before the flush, so that no disposal was queued meanwhile.
func externalDisposalsFlushed() {
	externalReleasesM.Lock()
	defer externalReleasesM.Unlock()
	queuedExternalDisposal = false
}

// PollExternalReleases has the driver release the external images whose GPU use has ended, without
// waiting for the GPU. With drain, it first flushes the disposals the driver does not know of yet,
// unless a frame is open, whose end flushes them, or the flush would wait for the GPU, which leaves
// them to a later poll.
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
	// The render thread may be waiting for the GPU in a flush queued before: ask without holding
	// backendsM first, not to hold up the drawing for as long.
	if !hasUnflushedExternalDisposals() || graphicscommand.SubmitWouldWait(graphicsDriver) {
		return nil
	}

	backendsM.Lock()
	defer backendsM.Unlock()
	// A frame may have been flushed meanwhile.
	if inFrame || !hasUnflushedExternalDisposals() || graphicscommand.SubmitWouldWait(graphicsDriver) {
		return nil
	}
	return drainDisposals(graphicsDriver)
}
