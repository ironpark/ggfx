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

package atlas

import (
	"runtime"
	"runtime/debug"
	"slices"
	"time"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

const (
	BaseCountToPutOnSourceBackend = baseCountToPutOnSourceBackend
)

func PutImagesOnSourceBackendForTesting() {
	putImagesOnSourceBackend()
}

var (
	oldMinSourceSize      int
	oldMinDestinationSize int
	oldMaxSize            int
)

func SetImageSizeForTesting(minSource, minDestination, max int) {
	oldMinSourceSize = minSourceSize
	oldMinDestinationSize = minDestinationSize
	oldMaxSize = maxSize

	minSourceSize = minSource
	minDestinationSize = minDestination
	maxSize = max
}

func ResetImageSizeForTesting() {
	minSourceSize = oldMinSourceSize
	minDestinationSize = oldMinDestinationSize
	maxSize = oldMaxSize
}

func (i *Image) PaddingSizeForTesting() int {
	return i.paddingSize()
}

func (i *Image) BackendSizeForTesting() (int, int) {
	backendsM.Lock()
	defer backendsM.Unlock()
	if i.backend == nil {
		return 0, 0
	}
	return i.backend.width, i.backend.height
}

func (i *Image) IsOnSourceBackendForTesting() bool {
	backendsM.Lock()
	defer backendsM.Unlock()
	return i.isOnSourceBackend()
}

func (i *Image) IsOnAtlasForTesting() bool {
	backendsM.Lock()
	defer backendsM.Unlock()
	return i.isOnAtlas()
}

func (i *Image) EnsureIsolatedFromSourceForTesting(backends []*backend) {
	backendsM.Lock()
	defer backendsM.Unlock()
	i.ensureIsolatedFromSource(backends)
}

// AllocateOnNewSourcePageForTesting allocates i on a brand-new source page isolated from all
// currently live backends.
func (i *Image) AllocateOnNewSourcePageForTesting() {
	backendsM.Lock()
	defer backendsM.Unlock()
	forbidden := slices.Clone(theBackends)
	i.allocate(forbidden, true)
}

// AllocateOnFirstSourcePageForTesting allocates i on a brand-new source page, and makes it the
// first page an allocation looks for room on: the images allocated next go there as long as they
// fit, whatever pages earlier tests left.
func (i *Image) AllocateOnFirstSourcePageForTesting() {
	i.AllocateOnNewSourcePageForTesting()
	backendsM.Lock()
	defer backendsM.Unlock()
	idx := slices.Index(theBackends, i.backend)
	copy(theBackends[1:idx+1], theBackends[:idx])
	theBackends[0] = i.backend
}

// AllocateOnBackendOfForTesting allocates i as a source forbidding every live backend except
// other's, so i extends other's page when it does not fit the current size.
func (i *Image) AllocateOnBackendOfForTesting(other *Image) {
	backendsM.Lock()
	defer backendsM.Unlock()
	var forbidden []*backend
	for _, b := range theBackends {
		if b != other.backend {
			forbidden = append(forbidden, b)
		}
	}
	i.allocate(forbidden, true)
}

// AllocateOnBackendsOfForTesting allocates i as a source forbidding every live backend except
// those of allowed, so tests can exercise allocate's two-pass selection across specific pages
// without interference from unrelated pre-existing backends.
func (i *Image) AllocateOnBackendsOfForTesting(allowed ...*Image) {
	backendsM.Lock()
	defer backendsM.Unlock()
	var forbidden []*backend
	for _, b := range theBackends {
		keep := false
		for _, a := range allowed {
			if a != nil && b == a.backend {
				keep = true
				break
			}
		}
		if !keep {
			forbidden = append(forbidden, b)
		}
	}
	i.allocate(forbidden, true)
}

// ResetDeferredTerminatedForTesting exits auto-discard mode so tests can restore package state
// after exercising TerminateDeferred.
func ResetDeferredTerminatedForTesting() {
	deferredM.Lock()
	deferredTerminated = false
	deferredM.Unlock()
}

var FlushDeferredForTesting = flushDeferred

var FloorPowerOf2 = floorPowerOf2

func DeferredFuncCountForTesting() int {
	deferredM.Lock()
	defer deferredM.Unlock()
	if deferredActive == nil {
		return 0
	}
	return len(deferredActive.ops)
}

func BackendCountForTesting() int {
	backendsM.Lock()
	defer backendsM.Unlock()
	return len(theBackends)
}

func ClearShaderForTesting() *Shader {
	return clearShader()
}

// SetA8SupportedForTesting sets whether new A8 images are put on A8 backends, as if the driver
// did or did not support A8, and returns a function that restores the previous setting.
func SetA8SupportedForTesting(supported bool) (restore func()) {
	backendsM.Lock()
	defer backendsM.Unlock()
	old := a8Supported
	a8Supported = supported
	return func() {
		backendsM.Lock()
		defer backendsM.Unlock()
		a8Supported = old
	}
}

func A8SupportedForTesting() bool {
	backendsM.Lock()
	defer backendsM.Unlock()
	return a8Supported
}

// BackendFormatForTesting returns the format of the image's backend, or false if the image is not
// allocated.
func (i *Image) BackendFormatForTesting() (graphicsdriver.PixelFormat, bool) {
	backendsM.Lock()
	defer backendsM.Unlock()
	if i.backend == nil {
		return 0, false
	}
	return i.backend.format, true
}

// SharesBackendForTesting reports whether i and j are on the same backend.
func (i *Image) SharesBackendForTesting(j *Image) bool {
	backendsM.Lock()
	defer backendsM.Unlock()
	return i.backend != nil && i.backend == j.backend
}

// CompactPagesForTesting runs the page compaction as the frame now would begin.
func CompactPagesForTesting(now int64) {
	backendsM.Lock()
	defer backendsM.Unlock()
	compactPages(now)
}

// CompactPageForTesting runs the page compaction as the frame now would begin, as if i's page were
// the only one, so the pages earlier tests left neither take its images nor give it theirs.
func (i *Image) CompactPageForTesting(now int64) {
	backendsM.Lock()
	defer backendsM.Unlock()
	all := theBackends
	defer func() { theBackends = all }()
	theBackends = []*backend{i.backend}
	compactPages(now)
}

// BackendUsedAreaForTesting returns the pixels the images on i's page cover, as the page tracks
// them, and as the page's nodes cover them.
func (i *Image) BackendUsedAreaForTesting() (tracked, nodes int64) {
	backendsM.Lock()
	defer backendsM.Unlock()
	if i.backend == nil || i.backend.page == nil {
		return 0, 0
	}
	nodes, _ = i.backend.page.UsedArea()
	return i.backend.usedArea, nodes
}

// ConsolidateScratchRetainedPointersForTesting counts non-nil *backend pointers anywhere in the
// full backing capacity ([0:cap]) of consolidatePages' scratch slices, and returns the backing
// capacity of consolidateTargets.
func ConsolidateScratchRetainedPointersForTesting() (groups, removed, targets, targetCap int) {
	backendsM.Lock()
	defer backendsM.Unlock()
	for g := range consolidateGroups {
		for _, b := range consolidateGroups[g][:cap(consolidateGroups[g])] {
			if b != nil {
				groups++
			}
		}
	}
	for _, b := range consolidateRemoved[:cap(consolidateRemoved)] {
		if b != nil {
			removed++
		}
	}
	for _, b := range consolidateTargets[:cap(consolidateTargets)] {
		if b != nil {
			targets++
		}
	}
	return groups, removed, targets, cap(consolidateTargets)
}

func (i *Image) BackendLowAndSparseSinceForTesting() (lowSince, sparseSince int64) {
	backendsM.Lock()
	defer backendsM.Unlock()
	if i.backend == nil {
		return 0, 0
	}
	return i.backend.lowSince, i.backend.sparseSince
}

func QuadIndicesStatsForTesting() (capLen, maxCount int) {
	backendsM.Lock()
	defer backendsM.Unlock()
	return cap(quadIndices), quadIndicesMax
}

// IsolateBackendsForTesting temporarily sets aside all currently live backends so a test can
// exercise atlas.Trim / compactPages deterministically without interference from backends left
// behind by earlier tests. Call the returned restore function after deallocating test images.
func IsolateBackendsForTesting() (restore func()) {
	// Drain due GC cleanups and flush any already-queued deferred deallocations while their
	// backends are still in theBackends, and pause automatic GC until theBackends is restored so
	// no cleanup for a set-aside backend can fire mid-test.
	gcPercent := debug.SetGCPercent(-1)
	collected := make(chan struct{})
	runtime.AddCleanup(new([]byte), func(ch chan struct{}) { close(ch) }, collected)
	runtime.GC()
	<-collected
	time.Sleep(time.Millisecond)

	backendsM.Lock()
	flushDeferred()
	saved := theBackends
	theBackends = nil
	backendsM.Unlock()
	return func() {
		backendsM.Lock()
		flushDeferred()
		theBackends = append(saved, theBackends...)
		backendsM.Unlock()
		debug.SetGCPercent(gcPercent)
	}
}
