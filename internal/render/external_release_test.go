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
	"bytes"
	"errors"
	"image"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// importerDriver wraps a driver with imports of external images that hold no GPU resource. The
// test plays the GPU: a disposed image is released by the first poll after finishGPU.
type importerDriver struct {
	graphicsdriver.Graphics

	mu       sync.Mutex
	busy     bool
	disposed []func()
	retired  chan func()

	disposals atomic.Int64
	ends      atomic.Int64
	pollErr   error

	// The next Begin waits for beginGate to be closed, if it is set.
	beginGate atomic.Pointer[chan struct{}]

	// beginErr and endErr are what the next Begin and End return, once.
	beginErr  atomic.Pointer[error]
	endErr    atomic.Pointer[error]
	wouldWait atomic.Bool
}

type importedImage struct {
	graphicsdriver.Image
	d         *importerDriver
	onRelease func()
}

func (i *importedImage) Dispose() {
	i.d.mu.Lock()
	defer i.d.mu.Unlock()
	i.d.disposed = append(i.d.disposed, i.onRelease)
	i.d.disposals.Add(1)
}

func (d *importerDriver) Begin() error {
	if gate := d.beginGate.Swap(nil); gate != nil {
		<-*gate
	}
	if err := d.beginErr.Swap(nil); err != nil {
		return *err
	}
	return d.Graphics.Begin()
}

func (d *importerDriver) SubmitWouldWait() bool {
	return d.wouldWait.Load()
}

func (d *importerDriver) End(mode graphicsdriver.FlushMode) error {
	d.ends.Add(1)
	if err := d.endErr.Swap(nil); err != nil {
		return errors.Join(*err, d.Graphics.End(mode))
	}
	return d.Graphics.End(mode)
}

func (d *importerDriver) QueryVulkanDRMInfo() graphicsdriver.VulkanDRMInfo {
	return graphicsdriver.VulkanDRMInfo{}
}

func (d *importerDriver) NewExternalDMABufImage(desc graphicsdriver.DMABufDesc, onRelease func()) (graphicsdriver.Image, error) {
	return &importedImage{d: d, onRelease: onRelease}, nil
}

func (d *importerDriver) PollExternalReleases() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pollErr != nil {
		return d.pollErr
	}
	if d.busy {
		return nil
	}
	// As the Zig driver does, the callbacks run one by one off the render thread.
	for _, f := range d.disposed {
		d.retired <- f
	}
	d.disposed = nil
	return nil
}

func (d *importerDriver) setGPU(busy bool, pollErr error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.busy = busy
	d.pollErr = pollErr
}

// useImporterDriver puts an importerDriver in place of the driver, outside a frame, until the test
// ends.
func useImporterDriver(t *testing.T, singleThread bool) *importerDriver {
	t.Helper()
	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}
	if err := Flush(false); err != nil {
		t.Fatal(err)
	}

	lifecycleM.Lock()
	realDriver, realSingleThread := driver, options.SingleThread
	d := &importerDriver{Graphics: realDriver, retired: make(chan func(), 1024)}
	storeDriverLocked(d)
	options.SingleThread = singleThread
	isSingleThread.Store(singleThread)
	lifecycleM.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for f := range d.retired {
			f()
		}
	}()

	t.Cleanup(func() {
		d.setGPU(false, nil)
		waitFor(t, "every image to be released", func() bool {
			pending, err := PollExternalReleases()
			if err != nil {
				t.Errorf("PollExternalReleases: %v", err)
			}
			return pending == 0 && !releaserRunning()
		})
		lifecycleM.Lock()
		storeDriverLocked(realDriver)
		options.SingleThread = realSingleThread
		isSingleThread.Store(realSingleThread)
		lifecycleM.Unlock()
		close(d.retired)
		<-done
		if !inFrame.Load() {
			if err := BeginFrame(); err != nil {
				t.Errorf("BeginFrame: %v", err)
			}
		}
	})
	return d
}

func releaserRunning() bool {
	theExternalReleaser.mu.Lock()
	defer theExternalReleaser.mu.Unlock()
	return theExternalReleaser.running
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func mustImport(t *testing.T, onRelease func()) *Image {
	t.Helper()
	img, err := NewExternalDMABufImage(graphicsdriver.DMABufDesc{Width: 4, Height: 4}, onRelease)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// An app that draws only when it is given a buffer renders nothing between the deallocation of the
// one and the arrival of the next, which the producer may hold back until the first is released.
func TestExternalImageIsReleasedWithoutAFrame(t *testing.T) {
	d := useImporterDriver(t, false)
	d.setGPU(true, nil)

	var released atomic.Int64
	img := mustImport(t, func() { released.Add(1) })
	if releaserRunning() {
		t.Error("the releaser runs for an image that is not deallocated")
	}
	img.Deallocate()

	waitFor(t, "the disposal to reach the driver", func() bool { return d.disposals.Load() == 1 })
	if n := released.Load(); n != 0 {
		t.Fatalf("onRelease was called %d times while the GPU used the image", n)
	}

	d.setGPU(false, nil)
	waitFor(t, "onRelease", func() bool { return released.Load() == 1 })
	waitFor(t, "the releaser to stop", func() bool { return !releaserRunning() })
}

func TestExternalImageIsReleasedWhenCollected(t *testing.T) {
	useImporterDriver(t, false)

	var released atomic.Int64
	func() { mustImport(t, func() { released.Add(1) }) }()
	waitFor(t, "onRelease", func() bool {
		runtime.GC()
		return released.Load() == 1
	})
}

// onRelease may import the next buffer, and deallocate another.
func TestOnReleaseMayImport(t *testing.T) {
	useImporterDriver(t, false)

	const n = 5
	var released atomic.Int64
	var onRelease func()
	onRelease = func() {
		if released.Add(1) < n {
			mustImport(t, onRelease).Deallocate()
		}
	}
	mustImport(t, onRelease).Deallocate()
	waitFor(t, "every onRelease", func() bool { return released.Load() == n })
}

func TestPollExternalReleasesSingleThread(t *testing.T) {
	d := useImporterDriver(t, true)
	d.setGPU(true, nil)

	if pending, err := PollExternalReleases(); pending != 0 || err != nil {
		t.Fatalf("PollExternalReleases with no image = %d, %v, want 0, nil", pending, err)
	}

	var released atomic.Int64
	img := mustImport(t, func() { released.Add(1) })
	img.Deallocate()
	img.Deallocate()
	if releaserRunning() {
		t.Fatal("the releaser runs though the render thread is the caller's")
	}
	if n := d.disposals.Load(); n != 0 {
		t.Fatalf("%d disposals reached the driver before the poll", n)
	}

	pending, err := PollExternalReleases()
	if pending != 1 || err != nil {
		t.Fatalf("PollExternalReleases while the GPU uses the image = %d, %v, want 1, nil", pending, err)
	}
	if n := d.disposals.Load(); n != 1 {
		t.Fatalf("%d disposals reached the driver, want 1", n)
	}

	// The driver knows of the disposal: polling again submits nothing.
	ends := d.ends.Load()
	if _, err := PollExternalReleases(); err != nil {
		t.Fatal(err)
	}
	if got := d.ends.Load(); got != ends {
		t.Errorf("a poll with nothing to flush ended %d batches", got-ends)
	}

	d.setGPU(false, nil)
	if _, err := PollExternalReleases(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "onRelease", func() bool { return released.Load() == 1 })
	if pending, err := PollExternalReleases(); pending != 0 || err != nil {
		t.Fatalf("PollExternalReleases after onRelease = %d, %v, want 0, nil", pending, err)
	}
}

// Inside a frame, a poll neither panics nor cuts the frame's commands in two.
func TestPollExternalReleasesInsideAFrame(t *testing.T) {
	d := useImporterDriver(t, true)

	var released atomic.Int64
	img := mustImport(t, func() { released.Add(1) })
	if err := BeginFrame(); err != nil {
		t.Fatal(err)
	}
	dst := NewImage(4, 4, 0)
	dst.Fill(1, 1, 1, 1, image.Rect(0, 0, 4, 4))
	img.Deallocate()

	ends := d.ends.Load()
	if pending, err := PollExternalReleases(); pending != 1 || err != nil {
		t.Fatalf("PollExternalReleases inside a frame = %d, %v, want 1, nil", pending, err)
	}
	if got := d.ends.Load(); got != ends {
		t.Errorf("a poll inside a frame ended %d batches", got-ends)
	}

	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}
	if err := Flush(false); err != nil {
		t.Fatal(err)
	}
	// The loop's flush, once it has run, took the disposal along, so the poll only collects.
	graphicscommand.Sync()
	ends = d.ends.Load()
	if _, err := PollExternalReleases(); err != nil {
		t.Fatal(err)
	}
	if got := d.ends.Load(); got != ends {
		t.Errorf("a poll after the frame's flush ended %d batches", got-ends)
	}
	waitFor(t, "onRelease", func() bool { return released.Load() == 1 })
}

func TestReleaserOutlivesAPollError(t *testing.T) {
	d := useImporterDriver(t, false)
	d.setGPU(false, errors.New("injected poll failure"))

	var released atomic.Int64
	mustImport(t, func() { released.Add(1) }).Deallocate()
	waitFor(t, "the disposal to reach the driver", func() bool { return d.disposals.Load() == 1 })
	time.Sleep(2 * releaserMaxDelay)
	if !releaserRunning() {
		t.Fatal("the releaser stopped at a recoverable error")
	}

	d.setGPU(false, nil)
	waitFor(t, "onRelease", func() bool { return released.Load() == 1 })
}

// The flush of the releaser can return the error of what the app drew before, which the app has to
// hear of, whatever error the releaser ran into before.
func TestReleaserRecordsEveryFlushError(t *testing.T) {
	d := useImporterDriver(t, false)
	d.setGPU(false, errors.New("injected poll failure"))
	mustImport(t, nopRelease).Deallocate()
	waitFor(t, "the disposal to reach the driver", func() bool { return d.disposals.Load() == 1 })
	time.Sleep(2 * releaserMaxDelay)

	endErr := errors.New("injected End failure")
	d.endErr.Store(&endErr)
	mustImport(t, nopRelease).Deallocate()
	t.Cleanup(func() { theErr.Store(nil) })
	waitFor(t, "the flush's error to be recorded", func() bool { return errors.Is(loadError(), endErr) })
}

func nopRelease() {}

// The flush of a frame may fail after it returned, and leave its disposals to the next flush, which
// an app that waits for a buffer back does not make.
func TestExternalImageIsReleasedAfterAFailedAsyncFlush(t *testing.T) {
	d := useImporterDriver(t, false)
	t.Cleanup(func() { theErr.Store(nil) })
	// The releaser must not flush before the frame's flush has failed.
	d.wouldWait.Store(true)

	var released atomic.Int64
	img := mustImport(t, func() { released.Add(1) })
	if err := BeginFrame(); err != nil {
		t.Fatal(err)
	}
	// A new atlas page would make the flush synchronous, which would wait for beginGate forever.
	commitAtlasMaintenance(t, d)
	img.Deallocate()
	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}
	beginErr := errors.New("injected Begin failure")
	d.beginErr.Store(&beginErr)
	// An asynchronous flush that fails before Flush returns would have its error returned.
	gate := make(chan struct{})
	d.beginGate.Store(&gate)
	err := Flush(false)
	close(gate)
	d.wouldWait.Store(false)
	if err != nil {
		t.Fatalf("Flush = %v, want nil from an asynchronous flush", err)
	}
	waitFor(t, "onRelease", func() bool { return released.Load() == 1 })
	// The releaser records the error only after it has polled.
	waitFor(t, "the flush's error to be recorded", func() bool { return errors.Is(loadError(), beginErr) })
}

func TestDiscardDeferredKeepsExternalDeallocations(t *testing.T) {
	useImporterDriver(t, false)

	var released atomic.Int64
	mustImport(t, func() { released.Add(1) }).Deallocate()
	DiscardDeferred()
	waitFor(t, "onRelease", func() bool { return released.Load() == 1 })
	waitFor(t, "the releaser to stop", func() bool { return !releaserRunning() })
}

func TestPollExternalReleasesDoesNotWaitForTheGPU(t *testing.T) {
	d := useImporterDriver(t, true)
	d.wouldWait.Store(true)

	mustImport(t, nopRelease).Deallocate()
	ends := d.ends.Load()
	if pending, err := PollExternalReleases(); pending != 1 || err != nil {
		t.Errorf("PollExternalReleases = %d, %v, want 1, nil", pending, err)
	}
	if got := d.ends.Load(); got != ends {
		t.Errorf("a poll ended %d batches that would have waited for the GPU", got-ends)
	}

	d.wouldWait.Store(false)
	waitFor(t, "the release", func() bool {
		pending, err := PollExternalReleases()
		return pending == 0 && err == nil
	})
}

// A releaser that polls seldom, for an image held for long, attends to a new deallocation at once.
func TestReleaserWakesUpForADeallocation(t *testing.T) {
	idleAfter, idleDelay := releaserIdleAfter, releaserIdleDelay
	releaserIdleAfter, releaserIdleDelay = 3*releaserMaxDelay, time.Hour
	t.Cleanup(func() { releaserIdleAfter, releaserIdleDelay = idleAfter, idleDelay })

	d := useImporterDriver(t, false)
	d.setGPU(true, nil)
	var released atomic.Int64
	onRelease := func() { released.Add(1) }
	mustImport(t, onRelease).Deallocate()
	time.Sleep(3 * releaserIdleAfter)

	d.setGPU(false, nil)
	mustImport(t, onRelease).Deallocate()
	waitFor(t, "every onRelease", func() bool { return released.Load() == 2 })
	stopIdleReleaser(t)
}

// stopIdleReleaser waits for the releaser to stop in a test with a long releaserIdleDelay. The poll
// that ran the last onRelease may still have counted the image, so that the releaser sleeps again.
func stopIdleReleaser(t *testing.T) {
	t.Helper()
	waitFor(t, "the releaser to stop", func() bool {
		if releaserRunning() {
			theExternalReleaser.notify()
		}
		return !releaserRunning()
	})
}

func TestReleaserFlushesBeforeItIdles(t *testing.T) {
	idleAfter, idleDelay := releaserIdleAfter, releaserIdleDelay
	// Every poll is as late as one of a goroutine that did not get to run for releaserIdleAfter.
	releaserIdleAfter, releaserIdleDelay = 0, time.Hour
	t.Cleanup(func() { releaserIdleAfter, releaserIdleDelay = idleAfter, idleDelay })

	useImporterDriver(t, false)
	var released atomic.Int64
	mustImport(t, func() { released.Add(1) }).Deallocate()
	waitFor(t, "onRelease", func() bool { return released.Load() == 1 })
	stopIdleReleaser(t)
}

type deviceLostError struct{}

func (deviceLostError) Error() string      { return "injected device loss" }
func (deviceLostError) IsDeviceLost() bool { return true }

func TestReleaserStopsAtALostDevice(t *testing.T) {
	d := useImporterDriver(t, false)
	d.setGPU(false, deviceLostError{})

	var released atomic.Int64
	mustImport(t, func() { released.Add(1) }).Deallocate()
	waitFor(t, "the releaser to stop", func() bool { return !releaserRunning() })
	if n := released.Load(); n != 0 {
		t.Fatalf("onRelease was called %d times", n)
	}
}

// TestFillAfterWhiteImageIsLost loses the white image in a frame that fails, as a compaction of its
// atlas page in that frame does.
func TestFillAfterWhiteImageIsLost(t *testing.T) {
	d := useImporterDriver(t, false)
	t.Cleanup(func() { theErr.Store(nil) })

	if err := BeginFrame(); err != nil {
		t.Fatal(err)
	}
	// An unmanaged image has a texture of its own, which this frame creates.
	whiteImage.Store(newWhiteImage(atlas.ImageTypeUnmanaged))
	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}
	beginErr := errors.New("injected Begin failure")
	d.beginErr.Store(&beginErr)
	if err := errors.Join(Flush(false), DrainDisposals()); !errors.Is(err, beginErr) {
		t.Fatalf("the failed frame's error is %v, want %v", err, beginErr)
	}
	theErr.Store(nil)
	if !whiteImage.Load().IsInvalidated() {
		t.Fatal("the white image is not lost")
	}

	if err := BeginFrame(); err != nil {
		t.Fatal(err)
	}
	img := NewImage(4, 4, atlas.ImageTypeRegular)
	defer img.Deallocate()
	img.Fill(1, 1, 1, 1, image.Rect(0, 0, 4, 4))
	got := make([]byte, 4)
	img.ReadPixels(got, image.Rect(1, 1, 2, 2))
	if want := []byte{0xff, 0xff, 0xff, 0xff}; !bytes.Equal(got, want) {
		t.Errorf("a filled pixel is %v, want %v", got, want)
	}
	if err := loadError(); err != nil {
		t.Errorf("the fill failed: %v", err)
	}
}
