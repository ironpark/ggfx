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
	"strings"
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

// A fake that no longer has the methods of the importers would not be one, without a word.
var (
	_ graphicsdriver.DMABufImporter     = (*importerDriver)(nil)
	_ graphicsdriver.DMABufImporter     = (*externalContractDriver)(nil)
	_ graphicsdriver.IOSurfaceImporter  = (*externalContractDriver)(nil)
	_ graphicsdriver.D3DTextureImporter = (*externalContractDriver)(nil)
)

func (d *importerDriver) NewExternalDMABufImage(desc graphicsdriver.DMABufDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	return graphicsdriver.ExternalImageResult{Image: &importedImage{d: d, onRelease: onRelease}, Width: desc.Width, Height: desc.Height}, nil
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

// externalContractDriver implements IOSurfaceImporter, D3DTextureImporter, DMABufImporter, and
// ExternalReleasePoller backed by graphicsdriver.ExternalReleaseDispatcher so contract tests can
// verify authoritative odd dimensions, nil-callback reclamation, and release retirement end to end.
type externalContractDriver struct {
	graphicsdriver.Graphics

	mu       sync.Mutex
	busy     bool
	retired  []*contractExternalImage
	live     map[*contractExternalImage]struct{}
	pollErr  error
	ioInfo   graphicsdriver.IOSurfaceInfo
	d3dInfo  graphicsdriver.D3DExternalInfo
	importW  int
	importH  int
	dispatch graphicsdriver.ExternalReleaseDispatcher

	disposals       atomic.Int64
	liveOSResources atomic.Int64
}

type contractExternalImage struct {
	d         *externalContractDriver
	width     int
	height    int
	pixels    []byte
	onRelease func()
	released  bool
}

func (i *contractExternalImage) releaseLocked() func() {
	if i.released {
		return nil
	}
	i.released = true
	delete(i.d.live, i)
	i.d.liveOSResources.Add(-1)
	fn := i.onRelease
	i.onRelease = nil
	return fn
}

func (i *contractExternalImage) Dispose() {
	i.d.mu.Lock()
	i.d.disposals.Add(1)
	if !i.d.busy {
		fn := i.releaseLocked()
		i.d.mu.Unlock()
		i.d.dispatch.DispatchOne(fn)
		return
	}
	i.d.retired = append(i.d.retired, i)
	i.d.mu.Unlock()
}

func (i *contractExternalImage) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	bounds := image.Rect(0, 0, i.width, i.height)
	for _, a := range args {
		if !a.Region.In(bounds) {
			return errors.New("contractExternalImage: ReadPixels region out of authoritative bounds")
		}
		for y := a.Region.Min.Y; y < a.Region.Max.Y; y++ {
			srcOff := (y*i.width + a.Region.Min.X) * 4
			dstOff := ((y - a.Region.Min.Y) * a.Region.Dx()) * 4
			copy(a.Pixels[dstOff:dstOff+a.Region.Dx()*4], i.pixels[srcOff:srcOff+a.Region.Dx()*4])
		}
	}
	return nil
}

func (i *contractExternalImage) WritePixels([]graphicsdriver.PixelsArgs) error {
	return errors.New("contractExternalImage: read-only external image")
}

func (i *contractExternalImage) ClearDepth(float32, image.Rectangle) error {
	return nil
}

func (d *externalContractDriver) newExternal(w, h int, onRelease func()) *contractExternalImage {
	pix := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			off := (y*w + x) * 4
			pix[off+0] = byte((x*7 + 1) & 0xff)
			pix[off+1] = byte((y*11 + 2) & 0xff)
			pix[off+2] = byte(((x + y) * 13) & 0xff)
			pix[off+3] = 0xff
		}
	}
	img := &contractExternalImage{
		d:         d,
		width:     w,
		height:    h,
		pixels:    pix,
		onRelease: onRelease,
	}
	d.mu.Lock()
	if d.live == nil {
		d.live = make(map[*contractExternalImage]struct{})
	}
	d.live[img] = struct{}{}
	d.liveOSResources.Add(1)
	d.mu.Unlock()
	return img
}

func (d *externalContractDriver) QueryVulkanDRMInfo() graphicsdriver.VulkanDRMInfo {
	return graphicsdriver.VulkanDRMInfo{}
}

func (d *externalContractDriver) NewExternalDMABufImage(desc graphicsdriver.DMABufDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	return graphicsdriver.ExternalImageResult{Image: d.newExternal(desc.Width, desc.Height, onRelease), Width: desc.Width, Height: desc.Height}, nil
}

func (d *externalContractDriver) QueryIOSurfaceInfo() graphicsdriver.IOSurfaceInfo {
	return d.ioInfo
}

func (d *externalContractDriver) NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if err := graphicsdriver.ValidateIOSurfaceDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return graphicsdriver.ExternalImageResult{Image: d.newExternal(d.importW, d.importH, onRelease), Width: d.importW, Height: d.importH}, nil
}

func (d *externalContractDriver) QueryD3DExternalInfo() graphicsdriver.D3DExternalInfo {
	return d.d3dInfo
}

func (d *externalContractDriver) NewExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if err := graphicsdriver.ValidateD3DSharedTextureDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return graphicsdriver.ExternalImageResult{Image: d.newExternal(d.importW, d.importH, onRelease), Width: d.importW, Height: d.importH}, nil
}

func (d *externalContractDriver) PollExternalReleases() error {
	d.mu.Lock()
	if d.pollErr != nil {
		err := d.pollErr
		d.mu.Unlock()
		return err
	}
	if d.busy {
		d.mu.Unlock()
		return nil
	}
	var cbs []func()
	for _, img := range d.retired {
		if fn := img.releaseLocked(); fn != nil {
			cbs = append(cbs, fn)
		}
	}
	d.retired = nil
	d.mu.Unlock()

	d.dispatch.Dispatch(cbs)
	return nil
}

func (d *externalContractDriver) SubmitWouldWait() bool { return false }

func (d *externalContractDriver) setGPU(busy bool, pollErr error) {
	d.mu.Lock()
	d.busy = busy
	d.pollErr = pollErr
	d.mu.Unlock()
}

func useExternalContractDriver(t *testing.T, singleThread bool, w, h int) *externalContractDriver {
	t.Helper()
	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}
	if err := Flush(false); err != nil {
		t.Fatal(err)
	}

	lifecycleM.Lock()
	realDriver, realSingleThread := driver, options.SingleThread
	d := &externalContractDriver{
		Graphics: realDriver,
		importW:  w,
		importH:  h,
		ioInfo: graphicsdriver.IOSurfaceInfo{
			Available:           true,
			PixelFormats:        []uint32{graphicsdriver.IOSurfacePixelFormatBGRA, graphicsdriver.IOSurfacePixelFormatRGBA},
			SupportsOpaque:      true,
			SupportsSharedEvent: false,
			MaxImageSize:        4096,
		},
		d3dInfo: graphicsdriver.D3DExternalInfo{
			Available:             true,
			D3DVersion:            12,
			AdapterLUIDLow:        0x12345678,
			AdapterLUIDHigh:       0x00000001,
			DXGIFormats:           []uint32{graphicsdriver.DXGIFormatB8G8R8A8UNorm, graphicsdriver.DXGIFormatB8G8R8X8UNorm, graphicsdriver.DXGIFormatR8G8B8A8UNorm},
			SupportsFence:         true,
			SupportsOpaqueSwizzle: true,
			MaxImageSize:          4096,
		},
	}
	storeDriverLocked(d)
	options.SingleThread = singleThread
	isSingleThread.Store(singleThread)
	lifecycleM.Unlock()

	t.Cleanup(func() {
		d.setGPU(false, nil)
		waitFor(t, "every contract external image to be released", func() bool {
			pending, err := PollExternalReleases()
			if err != nil {
				t.Errorf("PollExternalReleases: %v", err)
			}
			return pending == 0 && !releaserRunning()
		})
		d.dispatch.Wait()
		lifecycleM.Lock()
		storeDriverLocked(realDriver)
		options.SingleThread = realSingleThread
		isSingleThread.Store(realSingleThread)
		lifecycleM.Unlock()
		if !inFrame.Load() {
			if err := BeginFrame(); err != nil {
				t.Errorf("BeginFrame: %v", err)
			}
		}
	})
	return d
}

// unsupportedExternalDriver wraps graphicsdriver.Graphics without implementing IOSurfaceImporter
// or D3DTextureImporter.
type unsupportedExternalDriver struct {
	graphicsdriver.Graphics
}

func TestQueryAndImportUnsupportedExternalDrivers(t *testing.T) {
	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}
	if err := Flush(false); err != nil {
		t.Fatal(err)
	}
	lifecycleM.Lock()
	realDriver := driver
	storeDriverLocked(&unsupportedExternalDriver{Graphics: realDriver})
	lifecycleM.Unlock()
	t.Cleanup(func() {
		lifecycleM.Lock()
		storeDriverLocked(realDriver)
		lifecycleM.Unlock()
		if !inFrame.Load() {
			if err := BeginFrame(); err != nil {
				t.Errorf("BeginFrame: %v", err)
			}
		}
	})

	if info := QueryIOSurfaceInfo(); info.Available {
		t.Fatalf("QueryIOSurfaceInfo() on unsupported driver = %+v, want Available=false", info)
	}
	if info := QueryD3DExternalInfo(); info.Available {
		t.Fatalf("QueryD3DExternalInfo() on unsupported driver = %+v, want Available=false", info)
	}

	called := false
	if _, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 1}, func() { called = true }); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("NewExternalIOSurfaceImage on unsupported driver = %v, want ErrUnsupported", err)
	}
	if _, err := NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 1}, func() { called = true }); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("NewExternalD3DTextureImage on unsupported driver = %v, want ErrUnsupported", err)
	}
	if called {
		t.Fatal("onRelease must not be called when import returns ErrUnsupported")
	}
}

func TestExternalIOSurfaceAndD3DAuthoritativeDimensions(t *testing.T) {
	const (
		oddW = 17
		oddH = 9
	)
	d := useExternalContractDriver(t, false, oddW, oddH)

	ioInfo := QueryIOSurfaceInfo()
	if !ioInfo.Available || !ioInfo.SupportsOpaque || ioInfo.SupportsSharedEvent || ioInfo.MaxImageSize != 4096 {
		t.Fatalf("QueryIOSurfaceInfo() = %+v", ioInfo)
	}
	d3dInfo := QueryD3DExternalInfo()
	if !d3dInfo.Available || d3dInfo.D3DVersion != 12 || d3dInfo.AdapterLUIDLow != 0x12345678 || d3dInfo.AdapterLUIDHigh != 1 || !d3dInfo.SupportsFence || !d3dInfo.SupportsOpaqueSwizzle {
		t.Fatalf("QueryD3DExternalInfo() = %+v", d3dInfo)
	}

	for _, tc := range []struct {
		name     string
		importFn func(onRelease func()) (*Image, error)
	}{
		{"IOSurface", func(onRelease func()) (*Image, error) {
			return NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0x1001, Opaque: true}, onRelease)
		}},
		{"D3D", func(onRelease func()) (*Image, error) {
			return NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x2002, Fence: 0x3003, FenceValue: 7, Opaque: true}, onRelease)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var released atomic.Int64
			img, err := tc.importFn(func() { released.Add(1) })
			if err != nil {
				t.Fatalf("import failed: %v", err)
			}

			w, h := img.Size()
			if w != oddW || h != oddH {
				t.Fatalf("img.Size() = (%d, %d), want (%d, %d)", w, h, oddW, oddH)
			}

			// Verify no InternalImageSize rounding occurred in atlas/graphicscommand backends.
			stats := atlas.ReadBackendStats(nil)
			foundExact := false
			for _, s := range stats {
				if s.Width == oddW && s.Height == oddH {
					if s.InternalWidth != oddW || s.InternalHeight != oddH {
						t.Fatalf("backend internal size = (%d, %d), want exact (%d, %d) without InternalImageSize rounding", s.InternalWidth, s.InternalHeight, oddW, oddH)
					}
					if s.Atlas {
						t.Fatal("external image backend must not be placed on an atlas")
					}
					foundExact = true
					break
				}
			}
			if !foundExact {
				t.Fatalf("did not find %dx%d external backend in %+v", oddW, oddH, stats)
			}

			// Read bottom-right pixel at (16, 8) and full 17x9 region.
			gotPix := img.ReadPixel(oddW-1, oddH-1)
			wantPix := [4]byte{byte(((oddW-1)*7 + 1) & 0xff), byte(((oddH-1)*11 + 2) & 0xff), byte((((oddW - 1) + (oddH - 1)) * 13) & 0xff), 0xff}
			if gotPix != wantPix {
				t.Fatalf("ReadPixel(%d, %d) = %v, want %v", oddW-1, oddH-1, gotPix, wantPix)
			}
			full := make([]byte, oddW*oddH*4)
			img.ReadPixels(full, image.Rect(0, 0, oddW, oddH))
			off := ((oddH-1)*oddW + (oddW - 1)) * 4
			if [4]byte(full[off:off+4]) != wantPix {
				t.Fatalf("ReadPixels full bottom-right = %v, want %v", full[off:off+4], wantPix)
			}

			// DrawExternally into external image must fail with neutralized error.
			if err := DrawExternally(img, func(graphicsdriver.Graphics, *atlas.ExternalTarget) error { return nil }); err == nil || !strings.Contains(err.Error(), "external image") {
				t.Fatalf("DrawExternally(external) = %v, want error containing %q", err, "external image")
			}

			// ClearDepth on an external image must stay a no-op (not panic).
			img.ClearDepth(1.0, image.Rect(0, 0, oddW, oddH))

			// Immediate Deallocate without draw must flush and reclaim OS resource + invoke onRelease.
			img.Deallocate()
			waitFor(t, "onRelease after immediate Deallocate", func() bool { return released.Load() == 1 })
			waitFor(t, "OS resource count to return to 0", func() bool { return d.liveOSResources.Load() == 0 })
		})
	}
}

// Review M2 regression test: even when caller passes onRelease == nil, external images must still
// track disposal and reclaim native OS resources (IOSurface use count / COM handles) on Deallocate
// outside a frame (and on GC cleanup) without needing another frame to be rendered.
func TestExternalImageNilOnReleaseAutoReclaimed(t *testing.T) {
	t.Run("MultiThreadDeallocateOutsideFrame", func(t *testing.T) {
		d := useExternalContractDriver(t, false, 17, 9)
		d.setGPU(true, nil)

		ioImg, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		d3dImg, err := NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 2}, nil)
		if err != nil {
			t.Fatal(err)
		}
		dmaImg, err := NewExternalDMABufImage(graphicsdriver.DMABufDesc{Width: 4, Height: 4}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.liveOSResources.Load(); got != 3 {
			t.Fatalf("liveOSResources = %d, want 3", got)
		}

		ioImg.Deallocate()
		d3dImg.Deallocate()
		dmaImg.Deallocate()

		// Idle app renders no frame: theExternalReleaser must still flush all 3 disposals to driver.
		waitFor(t, "all 3 nil-callback disposals to reach driver", func() bool { return d.disposals.Load() == 3 })
		if got := d.liveOSResources.Load(); got != 3 {
			t.Fatalf("liveOSResources while GPU busy = %d, want 3", got)
		}

		d.setGPU(false, nil)
		waitFor(t, "all 3 nil-callback OS resources to be reclaimed", func() bool { return d.liveOSResources.Load() == 0 })
		waitFor(t, "releaser to stop", func() bool { return !releaserRunning() })
	})

	t.Run("MultiThreadGCCleanup", func(t *testing.T) {
		d := useExternalContractDriver(t, false, 17, 9)
		func() {
			if _, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 1}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 2}, nil); err != nil {
				t.Fatal(err)
			}
		}()
		waitFor(t, "GC cleanup of nil-callback external images to reclaim OS resources", func() bool {
			runtime.GC()
			return d.liveOSResources.Load() == 0 && d.disposals.Load() == 2
		})
	})

	t.Run("SingleThreadPollReleases", func(t *testing.T) {
		d := useExternalContractDriver(t, true, 17, 9)
		d.setGPU(true, nil)

		ioImg, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		d3dImg, err := NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 2}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ioImg.Deallocate()
		d3dImg.Deallocate()

		pending, err := PollExternalReleases()
		if pending != 2 || err != nil {
			t.Fatalf("PollExternalReleases while busy = (%d, %v), want (2, nil)", pending, err)
		}
		if d.disposals.Load() != 2 {
			t.Fatalf("disposals = %d, want 2", d.disposals.Load())
		}

		d.setGPU(false, nil)
		if _, err := PollExternalReleases(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "SingleThread nil-callback pending to drop to 0", func() bool {
			p, err := PollExternalReleases()
			return err == nil && p == 0 && d.liveOSResources.Load() == 0
		})
	})
}

func TestExternalIOSurfaceAndD3DReentrantImportInOnRelease(t *testing.T) {
	d := useExternalContractDriver(t, false, 17, 9)

	const chainLen = 4
	var ioCount, d3dCount atomic.Int64

	var ioRelease func()
	ioRelease = func() {
		if ioCount.Add(1) < chainLen {
			img, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: uintptr(ioCount.Load() + 1)}, ioRelease)
			if err != nil {
				t.Errorf("reentrant NewExternalIOSurfaceImage: %v", err)
				return
			}
			img.Deallocate()
		}
	}
	var d3dRelease func()
	d3dRelease = func() {
		if d3dCount.Add(1) < chainLen {
			img, err := NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: uintptr(d3dCount.Load() + 1)}, d3dRelease)
			if err != nil {
				t.Errorf("reentrant NewExternalD3DTextureImage: %v", err)
				return
			}
			img.Deallocate()
		}
	}

	img1, err := NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 1}, ioRelease)
	if err != nil {
		t.Fatal(err)
	}
	img2, err := NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 1}, d3dRelease)
	if err != nil {
		t.Fatal(err)
	}
	img1.Deallocate()
	img2.Deallocate()

	waitFor(t, "reentrant IOSurface and D3D chains to finish", func() bool {
		return ioCount.Load() == chainLen && d3dCount.Load() == chainLen && d.liveOSResources.Load() == 0
	})
}
