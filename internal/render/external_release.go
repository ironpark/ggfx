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
	return pollExternalReleases(true)
}

// pollExternalReleases is PollExternalReleases that flushes only with drain. The flush's error is
// recorded for the next BeginFrame, as it can be that of any command queued before.
func pollExternalReleases(drain bool) (pending int, err error) {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning || !deviceReady.Load() || driver == nil {
		return 0, nil
	}
	drainErr, err := atlas.PollExternalReleases(driver, drain)
	if drainErr != nil {
		setError(drainErr)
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
)

// After releaserIdleAfter without another deallocation, something holds the images for long, such
// as a sync_file that does not signal, and the releaser polls every releaserIdleDelay. They are
// variables for the tests.
var (
	releaserIdleAfter = time.Second
	releaserIdleDelay = 100 * time.Millisecond
)

// externalReleaser polls for the release of the deallocated external images, on a goroutine that
// lives while there is any. Without it, an app that draws only when it is given a new buffer would
// wait for one from a producer that waits for a buffer back.
type externalReleaser struct {
	mu      sync.Mutex
	running bool

	// deallocations counts the calls of notify, and wake has a value after one.
	deallocations uint64
	wake          chan struct{}
}

var theExternalReleaser = externalReleaser{wake: make(chan struct{}, 1)}

// notify tells of a deallocated external image. It does not block.
func (r *externalReleaser) notify() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deallocations++
	if r.running {
		select {
		case r.wake <- struct{}{}:
		default:
		}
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
		seen uint64
		done bool

		last   time.Time // when the last deallocation was seen
		pollAt time.Time
		delay  time.Duration

		// drainAt is from when the polls flush. Another deallocation puts it off only once a poll
		// has flushed, so that a stream of them does not put it off forever.
		drainAt time.Time
		drained = true
	)
	for {
		n, ok := r.next(seen, done)
		if !ok {
			return
		}
		done = false

		now := time.Now()
		if n != seen {
			if at := now.Add(releaserMinDelay); seen == 0 || at.Before(pollAt) {
				pollAt = at
			}
			if drained {
				drained, drainAt = false, now.Add(releaserDrainAfter)
			}
			seen, last, delay = n, now, releaserMinDelay
		}
		if wait := pollAt.Sub(now); wait > 0 {
			select {
			case <-time.After(wait):
			case <-r.wake:
				continue
			}
		}

		drain := !time.Now().Before(drainAt)
		pending, err := pollExternalReleases(drain)
		drained = drained || drain
		// A lost device will release nothing until it closes.
		done = pending == 0 || graphicscommand.IsTerminalError(err)

		// A goroutine that got to run late may not have flushed the last deallocation yet.
		if delay = min(2*delay, releaserMaxDelay); drained && time.Since(last) >= releaserIdleAfter {
			delay = releaserIdleDelay
		}
		pollAt = time.Now().Add(delay)
	}
}
