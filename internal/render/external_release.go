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

package render

import (
	"sync"
	"time"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphicscommand"
)

// PollExternalReleases flushes the deallocations of external images the driver does not know of
// yet, unless a frame is open, and has the driver release the images the GPU has finished using.
// It waits neither for the GPU nor for the onRelease callbacks. pending is how many external
// images were deallocated whose onRelease has not been called yet.
func PollExternalReleases() (pending int, err error) {
	return pollExternalReleases(true, true)
}

// pollExternalReleases is PollExternalReleases that flushes only with drain. With record, the
// flush's error is recorded for the next BeginFrame, as it can be that of any command queued
// before.
func pollExternalReleases(drain, record bool) (pending int, err error) {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning || !deviceReady.Load() || driver == nil {
		return 0, nil
	}
	drainErr, err := atlas.PollExternalReleases(driver, drain)
	if drainErr != nil {
		if record {
			setError(drainErr)
		}
		err = drainErr
	}
	return atlas.PendingExternalReleases(), err
}

const (
	// The releaser polls after releaserMinDelay, then at intervals doubling up to
	// releaserMaxDelay. A frame at 60 Hz or more mostly collects the releases by itself first.
	releaserMinDelay = 4 * time.Millisecond
	releaserMaxDelay = 16 * time.Millisecond

	// The releaser leaves the disposals to the loop's own flush for releaserDrainAfter.
	releaserDrainAfter = 8 * time.Millisecond

	// After releaserIdleAfter without another deallocation, something holds the images for long,
	// such as a sync_file that does not signal, and the releaser polls every releaserIdleDelay.
	releaserIdleAfter = time.Second
	releaserIdleDelay = 100 * time.Millisecond
)

// externalReleaser polls for the release of the deallocated external images, on a goroutine that
// lives while there is any. Without it, an app that draws only when it is given a new buffer would
// wait for one from a producer that waits for a buffer back.
type externalReleaser struct {
	mu      sync.Mutex
	running bool

	// deallocations counts the calls of notify.
	deallocations uint64
}

var theExternalReleaser externalReleaser

// notify tells of a deallocated external image. It does not block.
func (r *externalReleaser) notify() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deallocations++
	if r.running {
		return
	}
	r.running = true
	go r.run()
}

// next returns the count of the deallocations, or false to end the goroutine: when done is set
// and there was no deallocation since the count was seen.
func (r *externalReleaser) next(seen uint64, done bool) (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if done && r.deallocations == seen {
		r.running = false
		return seen, false
	}
	return r.deallocations, true
}

func (r *externalReleaser) run() {
	var (
		seen     uint64
		since    time.Time
		delay    time.Duration
		done     bool
		recorded bool
	)
	for {
		n, ok := r.next(seen, done)
		if !ok {
			return
		}
		if n != seen {
			seen, since, delay = n, time.Now(), releaserMinDelay
		}
		time.Sleep(delay)

		elapsed := time.Since(since)
		pending, err := pollExternalReleases(elapsed >= releaserDrainAfter, !recorded)
		// One error is enough to tell of, and a lost device will release nothing until it closes.
		recorded = recorded || err != nil
		done = pending == 0 || graphicscommand.IsTerminalError(err)

		if delay = min(2*delay, releaserMaxDelay); elapsed >= releaserIdleAfter {
			delay = releaserIdleDelay
		}
	}
}
