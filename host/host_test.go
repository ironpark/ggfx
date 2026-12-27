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

package host_test

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
	"github.com/ironpark/ggfx/internal/bridge"
	ecolor "github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver/remote/fakedriver"
	"github.com/ironpark/ggfx/internal/render"
	etesting "github.com/ironpark/ggfx/internal/testing"
	"github.com/ironpark/ggfx/vector"
)

const subprocessEnv = "GGFX_HOST_TEST_SUBPROCESS"

// noBrowserDOM is set on js/wasm when running outside a browser (e.g. Node.js via go_js_wasm_exec)
// where no WebGL canvas can be created.
var noBrowserDOM bool

func init() {
	runtime.LockOSThread()
}

func requireDriver(t *testing.T) {
	t.Helper()
	if noBrowserDOM {
		t.Skip("WebGL tests require a browser DOM")
	}
}

func setupGLContextIfNeeded() error {
	if host.CurrentDriver().Library == host.GraphicsLibraryOpenGL && runtime.GOOS != "js" {
		c, err := etesting.NewGLContext()
		if err != nil {
			return fmt.Errorf("host_test: OpenGL context: %w", err)
		}
		host.SetGLContext(c)
	}
	return nil
}

func TestMain(m *testing.M) {
	switch os.Getenv(subprocessEnv) {
	case "lifecycle":
		// Subprocess drives Init/Terminate itself.
		os.Exit(m.Run())
	default:
		if err := host.Init(nil); err != nil {
			panic(err)
		}
		ok, err := newCanvasSurface()
		if err != nil {
			panic(err)
		}
		noBrowserDOM = !ok
		if err := setupGLContextIfNeeded(); err != nil {
			panic(err)
		}
		code := m.Run()
		if err := host.Terminate(); err != nil {
			panic(err)
		}
		os.Exit(code)
	}
}

func runWithTimeout(t *testing.T, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("timed out after %v (deadlock?)", d)
	}
}

func runSubprocess(t *testing.T, mode, testName string) {
	t.Helper()
	if runtime.GOOS == "js" {
		t.Skip("subprocess test is not supported on js/wasm")
	}
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), subprocessEnv+"="+mode)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subprocess %s (%s) failed: %v\n%s", mode, testName, err, string(out))
	}
}

// TestReadPixelsBetweenFrames verifies C-Q1: calling At / RGBA64At / ReadPixels after Frame.End
// (both before and after host.Flush) on the frame-driving goroutine completes synchronously with
// the right pixels instead of deadlocking waiting for another BeginFrame, and concurrent uncached
// reads overlap frames safely.
func TestReadPixelsBetweenFrames(t *testing.T) {
	requireDriver(t)
	img := ggfx.NewImage(16, 16)
	defer img.Deallocate()

	red := color.RGBA{R: 0xff, G: 0x00, B: 0x00, A: 0xff}
	green := color.RGBA{R: 0x00, G: 0xff, B: 0x00, A: 0xff}
	blue := color.RGBA{R: 0x00, G: 0x00, B: 0xff, A: 0xff}

	// 1 & 2. Run the entire BeginFrame -> Fill -> End -> At/ReadPixels -> Flush -> deferred Fill -> At
	// sequence on a single worker goroutine under a timeout so the frame-driving goroutine itself
	// performs every read.
	runWithTimeout(t, 10*time.Second, func() {
		f, err := host.BeginFrame()
		if err != nil {
			t.Errorf("BeginFrame: %v", err)
			return
		}
		img.Fill(red)
		if err := f.End(); err != nil {
			t.Errorf("End: %v", err)
			return
		}

		if got := img.At(4, 4).(color.RGBA); got != red {
			t.Errorf("At after Frame.End: got %v, want %v", got, red)
		}
		pix := make([]byte, 4*16*16)
		img.ReadPixels(pix)
		got := color.RGBA{R: pix[0], G: pix[1], B: pix[2], A: pix[3]}
		if got != red {
			t.Errorf("ReadPixels after Frame.End: got %v, want %v", got, red)
		}

		if _, err := host.Flush(false); err != nil {
			t.Errorf("Flush: %v", err)
			return
		}
		img.Fill(green)
		if got := img.At(8, 8).(color.RGBA); got != green {
			t.Errorf("At after deferred Fill between frames: got %v, want %v", got, green)
		}
	})

	// 3. Concurrent BeginFrame/Fill/End/Flush on one goroutine while another reads uncached pixels
	// (every frame invalidates the pixel cache tile via Fill so real GPU readbacks overlap frames).
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	img.Fill(blue)
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	readReq := make(chan struct{}, 1)
	readRes := make(chan color.RGBA, 1)
	stop := make(chan struct{})
	var coldReads atomic.Int64
	var loggedUnexpected atomic.Bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-readReq:
				got := img.At(2, 2).(color.RGBA)
				coldReads.Add(1)
				select {
				case readRes <- got:
				case <-stop:
					return
				}
			default:
				got := img.At(2, 2).(color.RGBA)
				if got != blue && got != red && !loggedUnexpected.Swap(true) {
					t.Errorf("concurrent At: got %v, want %v or %v", got, blue, red)
				}
			}
		}
	}()

	const overlapIters = 10
	for iter := range overlapIters {
		f, err := host.BeginFrame()
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
		want := red
		if iter%2 == 1 {
			want = blue
		}
		img.Fill(want)
		if err := f.End(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
		// Trigger a cold read right after Fill invalidated the pixel cache and Frame.End ended
		// the frame, overlapping with Flush on half the iterations and waiting after End on others.
		readReq <- struct{}{}
		var got color.RGBA
		if iter%2 == 0 {
			got = <-readRes
		}
		if _, err := host.Flush(false); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
		if iter%2 == 1 {
			got = <-readRes
		}
		if got != want {
			t.Errorf("iter %d: concurrent At after Fill(%v): got %v, want %v", iter, want, got, want)
		}
	}
	close(stop)
	wg.Wait()
	if n := coldReads.Load(); n != overlapIters {
		t.Errorf("concurrent reader completed %d post-invalidation reads, want %d", n, overlapIters)
	}
}

func fillBusyFrame(dst, src *ggfx.Image) {
	var p vector.Path
	p.MoveTo(10, 10)
	p.LineTo(110, 20)
	p.LineTo(90, 110)
	p.LineTo(20, 90)
	p.Close()
	vector.FillPath(dst, &p, nil, &vector.DrawPathOptions{AntiAlias: true})

	vs := make([]ggfx.Vertex, 2000)
	is := make([]uint32, 3000)
	for i := range 1000 {
		base := uint32(i % 1998)
		is[3*i], is[3*i+1], is[3*i+2] = base, base+1, base+2
	}
	for range 20 {
		dst.DrawTriangles(vs, is, src, nil)
	}
}

// TestTrimReleasesCaches verifies C-P6: host.Trim releases idle caches (including vector stencil
// caches via the registered frame sweeper and oversized command-queue buffers) without needing
// hundreds of idle Flush calls.
func TestTrimReleasesCaches(t *testing.T) {
	requireDriver(t)
	dst := ggfx.NewImage(128, 128)
	defer dst.Deallocate()
	src := ggfx.NewImage(64, 64)
	defer src.Deallocate()
	src.Fill(color.White)

	f, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	fillBusyFrame(dst, src)
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}

	if got := vector.StencilBytes(); got == 0 {
		t.Fatalf("expected non-zero vector.StencilBytes() after FillPath, got 0")
	}
	var before ggfx.DebugInfo
	ggfx.ReadDebugInfo(&before)

	if err := host.Trim(); err != nil {
		t.Fatalf("host.Trim: %v", err)
	}

	if got := vector.StencilBytes(); got != 0 {
		t.Errorf("vector.StencilBytes() after host.Trim() = %d, want 0", got)
	}
	var after ggfx.DebugInfo
	ggfx.ReadDebugInfo(&after)
	if after.QueueBufferBytes >= before.QueueBufferBytes/2 {
		t.Errorf("QueueBufferBytes after host.Trim() = %d (was %d), want < %d", after.QueueBufferBytes, before.QueueBufferBytes, before.QueueBufferBytes/2)
	}

	// Verify drawing still works normally after Trim.
	f, err = host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	dst.Fill(color.RGBA{R: 0x33, G: 0x66, B: 0x99, A: 0xff})
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}
	if got, want := dst.At(1, 1).(color.RGBA), (color.RGBA{R: 0x33, G: 0x66, B: 0x99, A: 0xff}); got != want {
		t.Errorf("pixel after Trim + redraw = %v, want %v", got, want)
	}
}

// TestTrimAfterEndWithoutFlush verifies that calling host.Trim directly after Frame.End (without
// an intervening host.Flush) drains the pending queue BEFORE advancing the idle clock so the
// busy frame's vertex/index, uniform, and upload-pool buffers are all released.
func TestTrimAfterEndWithoutFlush(t *testing.T) {
	requireDriver(t)
	dst := ggfx.NewImage(128, 128)
	defer dst.Deallocate()
	src := ggfx.NewImage(64, 64)
	defer src.Deallocate()
	src.Fill(color.White)

	upload := ggfx.NewImage(1024, 1024)
	defer upload.Deallocate()
	uploadPixels := make([]byte, 4*1024*1024)

	shader, err := ggfx.NewShader([]byte(`
struct Uniforms {
	data: array<vec4f, 128>,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn fragment(v: Vertex) -> vec4f {
	return u.data[0];
}
`))
	if err != nil {
		t.Fatal(err)
	}
	defer shader.Deallocate()

	f, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	fillBusyFrame(dst, src)
	upload.WritePixels(uploadPixels)
	var uniformData [128 * 4]float32
	u := shader.NewUniforms()
	for i := range 256 {
		uniformData[0] = float32(i) / 255
		u.SetSlice("data", uniformData[:])
		dst.DrawRectShader(16, 16, shader, &ggfx.DrawRectShaderOptions{
			Uniforms: u,
		})
	}
	if err := f.End(); err != nil {
		t.Fatal(err)
	}

	var before ggfx.DebugInfo
	ggfx.ReadDebugInfo(&before)
	if before.QueueBufferBytes == 0 {
		t.Fatalf("expected non-zero QueueBufferBytes after busy Frame.End")
	}
	uniformBefore := graphicscommand.UniformBufferBytes()
	if uniformBefore < 512*1024 {
		t.Fatalf("expected UniformBufferBytes >= 512 KiB after varying-uniform draws, got %d", uniformBefore)
	}

	// No host.Flush before Trim.
	if err := host.Trim(); err != nil {
		t.Fatalf("host.Trim after End without Flush: %v", err)
	}

	if got := vector.StencilBytes(); got != 0 {
		t.Errorf("vector.StencilBytes() after End->Trim = %d, want 0", got)
	}
	var after ggfx.DebugInfo
	ggfx.ReadDebugInfo(&after)
	if after.QueueBufferBytes >= before.QueueBufferBytes/2 {
		t.Errorf("QueueBufferBytes after End->Trim = %d (was %d), want < %d", after.QueueBufferBytes, before.QueueBufferBytes, before.QueueBufferBytes/2)
	}
	if uniformAfter := graphicscommand.UniformBufferBytes(); uniformAfter >= uniformBefore/2 {
		t.Errorf("UniformBufferBytes after End->Trim = %d (was %d), want < %d", uniformAfter, uniformBefore, uniformBefore/2)
	}
	if poolAfter := graphics.BytesPoolBytes(); poolAfter != 0 {
		t.Errorf("BytesPoolBytes after End->Trim = %d, want 0", poolAfter)
	}
}

// TestTrimConcurrentWithReadPixels verifies that host.Trim serializes command-queue buffer
// trimming with concurrent between-frame uncached reads under -race.
func TestTrimConcurrentWithReadPixels(t *testing.T) {
	requireDriver(t)
	// Ensure the driver is initialized.
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	img := ggfx.NewImage(32, 32)
	defer img.Deallocate()
	c1 := color.RGBA{R: 0xaa, G: 0x11, B: 0x22, A: 0xff}
	c2 := color.RGBA{R: 0x22, G: 0xbb, B: 0x44, A: 0xff}
	img.Fill(c1)
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	started := make(chan struct{})
	stop := make(chan struct{})
	var reads atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(started)
		buf := make([]byte, 4*32*32)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				want := c1
				if i%2 == 1 {
					want = c2
				}
				img.Fill(want)
				if got := img.At(5, 5).(color.RGBA); got != want {
					t.Errorf("concurrent At during Trim: got %v, want %v", got, want)
					return
				}
				img.ReadPixels(buf)
				got := color.RGBA{R: buf[0], G: buf[1], B: buf[2], A: buf[3]}
				if got != want {
					t.Errorf("concurrent ReadPixels during Trim: got %v, want %v", got, want)
					return
				}
				reads.Add(1)
			}
		}
	}()

	<-started
	for range 15 {
		if err := host.Trim(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("host.Trim: %v", err)
		}
		runtime.Gosched()
	}
	close(stop)
	wg.Wait()
	if reads.Load() == 0 {
		t.Errorf("expected concurrent uncached reads during Trim")
	}
}

// TestSingleThreadReadPixels verifies C-Q1 in SingleThread mode on the locked renderer OS thread
// (runs on both Metal and OpenGL when GGFX_GRAPHICS_LIBRARY=opengl is set).
func TestSingleThreadReadPixels(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestSingleThreadReadPixelsSubprocess")
}

// TestSingleThreadReadPixelsSubprocess runs the whole SingleThread lifecycle—Init, GL context
// setup, frames, pixel reads, Trim and Terminate—on one locked OS thread. Splitting Init/Terminate
// onto a different thread than BeginFrame would leave the GL context current on another thread
// when Terminate releases it, which EGL rejects with EGL_BAD_ACCESS.
func TestSingleThreadReadPixelsSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := host.Init(&host.Options{SingleThread: true}); err != nil {
		t.Fatalf("host.Init(SingleThread): %v", err)
	}
	defer func() {
		if err := host.Terminate(); err != nil {
			t.Errorf("host.Terminate: %v", err)
		}
	}()
	ok, err := newCanvasSurface()
	if err != nil {
		t.Fatal(err)
	}
	noBrowserDOM = !ok
	requireDriver(t)
	if err := setupGLContextIfNeeded(); err != nil {
		t.Fatal(err)
	}

	img := ggfx.NewImage(16, 16)
	defer img.Deallocate()
	red := color.RGBA{R: 0xff, G: 0x00, B: 0x00, A: 0xff}
	green := color.RGBA{R: 0x00, G: 0xff, B: 0x00, A: 0xff}

	f, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	img.Fill(red)
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if got := img.At(3, 3).(color.RGBA); got != red {
		t.Fatalf("SingleThread At after End: got %v, want %v", got, red)
	}
	pix := make([]byte, 4*16*16)
	img.ReadPixels(pix)
	if got := (color.RGBA{R: pix[0], G: pix[1], B: pix[2], A: pix[3]}); got != red {
		t.Fatalf("SingleThread ReadPixels after End: got %v, want %v", got, red)
	}

	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}
	img.Fill(green)
	if got := img.At(7, 7).(color.RGBA); got != green {
		t.Fatalf("SingleThread At after deferred Fill: got %v, want %v", got, green)
	}
	if err := host.Trim(); err != nil {
		t.Fatalf("SingleThread Trim: %v", err)
	}
}

// TestReadPixelsLifecycle verifies that reads before Init and after Terminate panic immediately
// without latching errors, and that a read after Init but before the first frame (or before
// SetGLContext on desktop OpenGL) fails with a clear error without initializing the driver.
func TestReadPixelsLifecycle(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestReadPixelsLifecycleSubprocess")
}

func TestReadPixelsLifecycleSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	expectPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("%s: expected panic, got none", name)
			}
			msg := fmt.Sprint(r)
			if !strings.Contains(msg, "before Init or after Terminate") {
				t.Fatalf("%s: unexpected panic %q", name, msg)
			}
		}()
		fn()
	}

	img := ggfx.NewImage(8, 8)
	buf := make([]byte, 4*8*8)

	// 1. Before Init: must panic immediately and NOT latch an error.
	expectPanic("At before Init", func() { _ = img.At(0, 0) })
	expectPanic("ReadPixels before Init", func() { img.ReadPixels(buf) })

	if err := host.Init(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := newCanvasSurface(); err != nil {
		t.Fatal(err)
	}

	// 2. After Init, before SetGLContext (on OpenGL) and before any frame: must fail cleanly
	// without initializing the driver or touching GL.
	if got := img.At(0, 0).(color.RGBA); got != (color.RGBA{}) {
		t.Fatalf("At before driver initialized: got %v, want zero", got)
	}

	// Now set GL context (if OpenGL). The first BeginFrame must surface the recorded error from
	// the uninitialized read (draining it), and the next BeginFrame must succeed normally.
	if err := setupGLContextIfNeeded(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.BeginFrame(); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("BeginFrame after uninitialized read: got err %v, want 'not initialized'", err)
	}

	// Subsequent frame succeeds cleanly (proving the earlier before-Init panic did not poison it
	// and the uninitialized read did not bind a bad GL context).
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("second BeginFrame: %v", err)
	}
	want := color.RGBA{R: 0x10, G: 0x20, B: 0x30, A: 0xff}
	img.Fill(want)
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if got := img.At(1, 1).(color.RGBA); got != want {
		t.Fatalf("At after valid frame: got %v, want %v", got, want)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}

	// 3. After Terminate: must panic immediately.
	if err := host.Terminate(); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	expectPanic("At after Terminate", func() { _ = img.At(0, 0) })
	expectPanic("ReadPixels after Terminate", func() { img.ReadPixels(buf) })
}

type noopGLPresenter struct{}

func (noopGLPresenter) MakeContextCurrent() error { return nil }
func (noopGLPresenter) SwapInterval(int) error    { return nil }
func (noopGLPresenter) SwapBuffers() error        { return nil }

// TestDisposeSync verifies host.Surface.DisposeSync across lifecycle states:
// before the first BeginFrame (including OpenGL before SetGLContext/Initialize),
// panicking when called inside a frame, normal post-frame disposal, and SingleThread mode.
func TestDisposeSync(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestDisposeSyncBeforeFirstFrameSubprocess")
	runSubprocess(t, "lifecycle", "TestDisposeSyncSingleThreadSubprocess")
}

func TestDisposeSyncBeforeFirstFrameSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Use OpenGL so host.NewSurface works headlessly with a mock GLPresenter and also exercises
	// the OpenGL End() initialized guard before SetGLContext / Initialize.
	if err := host.Init(&host.Options{GraphicsLibrary: host.GraphicsLibraryOpenGL}); err != nil {
		t.Skipf("OpenGL driver unavailable: %v", err)
	}
	defer host.Terminate()

	// Queue a pre-init image draw to verify DisposeSync before the first BeginFrame does not
	// prematurely flush uninitialized deferred image operations.
	img := ggfx.NewImage(8, 8)
	defer img.Deallocate()
	want := color.RGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xff}
	img.Fill(want)

	// 1. Create and DisposeSync a surface BEFORE SetGLContext and BEFORE the first BeginFrame.
	s1, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false)
	if err != nil {
		t.Fatalf("NewSurface before BeginFrame: %v", err)
	}
	if err := s1.DisposeSync(); err != nil {
		t.Fatalf("DisposeSync before first BeginFrame: %v", err)
	}

	// 2. Now set GL context and verify normal rendering + pre-init Fill still work.
	if err := setupGLContextIfNeeded(); err != nil {
		t.Skipf("headless OpenGL context unavailable: %v", err)
	}
	s2, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false)
	if err != nil {
		t.Fatalf("NewSurface after SetGLContext: %v", err)
	}
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	scr, ok := f.Screen(s2, 32, 32)
	if !ok || scr == nil {
		t.Fatalf("Screen(32, 32) = (%v, %v), want non-nil, true", scr, ok)
	}

	// 3. Calling DisposeSync inside a frame must panic before it has any effect: the screen and
	// the work pending on it are kept.
	var p vector.Path
	p.MoveTo(2, 2)
	p.LineTo(30, 2)
	p.LineTo(30, 30)
	p.Close()
	vector.FillPath(scr, &p, nil, &vector.DrawPathOptions{AntiAlias: true})
	hooks := bridge.Image[*ggfx.Image]()
	if hooks.Pending(scr) == nil {
		t.Fatal("expected pending vector paths on the screen before DisposeSync")
	}
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("DisposeSync inside frame: expected panic, got none")
			}
			if !strings.Contains(fmt.Sprint(r), "host: Surface.DisposeSync is called inside a frame") {
				t.Fatalf("DisposeSync inside frame: unexpected panic %q", fmt.Sprint(r))
			}
		}()
		_ = s2.DisposeSync()
	}()
	if hooks.Pending(scr) == nil {
		t.Fatal("DisposeSync inside frame discarded the screen's pending work before it panicked")
	}
	if again, ok := f.Screen(s2, 32, 32); !ok || again != scr {
		t.Fatalf("Screen after a panicking DisposeSync = (%p, %v), want the same screen %p", again, ok, scr)
	}

	if err := f.End(); err != nil {
		t.Fatalf("End: %v", err)
	}
	if err := s2.DisposeSync(); err != nil {
		t.Fatalf("DisposeSync after End: %v", err)
	}

	// Verify the pre-init deferred Fill survived and rendered cleanly.
	if got := img.At(2, 2).(color.RGBA); got != want {
		t.Fatalf("pre-init Fill pixel = %v, want %v", got, want)
	}
}

func TestDisposeSyncSingleThreadSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := host.Init(&host.Options{
		GraphicsLibrary: host.GraphicsLibraryOpenGL,
		SingleThread:    true,
	}); err != nil {
		t.Skipf("OpenGL driver unavailable: %v", err)
	}
	defer host.Terminate()

	// DisposeSync before first BeginFrame in SingleThread mode.
	s1, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false)
	if err != nil {
		t.Fatalf("NewSurface(SingleThread) before BeginFrame: %v", err)
	}
	if err := s1.DisposeSync(); err != nil {
		t.Fatalf("DisposeSync(SingleThread) before BeginFrame: %v", err)
	}

	if err := setupGLContextIfNeeded(); err != nil {
		t.Skipf("headless OpenGL context unavailable: %v", err)
	}
	s2, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false)
	if err != nil {
		t.Fatalf("NewSurface(SingleThread): %v", err)
	}
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame(SingleThread): %v", err)
	}
	scr, ok := f.Screen(s2, 16, 16)
	if !ok || scr == nil {
		t.Fatalf("Screen(SingleThread, 16, 16) = (%v, %v), want non-nil, true", scr, ok)
	}
	scr.Fill(color.RGBA{R: 0xff, A: 0xff})
	if err := f.End(); err != nil {
		t.Fatalf("End(SingleThread): %v", err)
	}
	if err := s2.DisposeSync(); err != nil {
		t.Fatalf("DisposeSync(SingleThread) after End: %v", err)
	}
}

// TestLifecycleAndScreenContract verifies BC-2 and orthogonal lifecycle contracts:
//   - Terminate before Init and repeated Terminate are idempotent and return nil.
//   - Pre-Init deferred image ops succeed while frame/surface calls return errors.
//   - ColorSpaceDefault resolves to ColorSpaceSRGB on all platforms (including darwin).
//   - Frame.Screen(s, 0, 0) returns (nil, false) and restores cleanly with Kept() == false.
//   - Negative sizes, nil/disposed Surface, and invalid/stale Frame tokens panic explicitly.
//   - Post-Terminate driver is nil and Init/BeginFrame/Flush/NewSurface return errors.
func TestLifecycleAndScreenContract(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestLifecycleAndScreenContractSubprocess")
}

func TestLifecycleAndScreenContractSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	assertPanicContains := func(name, substr string, fn func()) {
		t.Helper()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("%s: expected panic containing %q, got none", name, substr)
			}
			if !strings.Contains(fmt.Sprint(r), substr) {
				t.Fatalf("%s: panic = %q, want substring %q", name, fmt.Sprint(r), substr)
			}
		}()
		fn()
	}

	// 1. Terminate before Init is idempotent and returns nil without blocking later Init.
	if err := host.Terminate(); err != nil {
		t.Fatalf("Terminate before Init: %v", err)
	}
	if err := host.Terminate(); err != nil {
		t.Fatalf("second Terminate before Init: %v", err)
	}

	// 2. Uninitialized phase: deferred CPU/image ops work, while GPU frame/surface calls fail.
	preImg := ggfx.NewImage(8, 8)
	defer preImg.Deallocate()
	preImg.Fill(color.RGBA{R: 0xaa, G: 0xbb, B: 0xcc, A: 0xff})

	if _, err := host.BeginFrame(); err == nil {
		t.Fatal("BeginFrame before Init succeeded, want error")
	}
	if _, err := host.Flush(false); err == nil {
		t.Fatal("Flush before Init succeeded, want error")
	}
	if _, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false); err == nil {
		t.Fatal("NewSurface before Init succeeded, want error")
	}

	// 3. Init with default ColorSpace -> sRGB on all platforms (including darwin).
	if err := host.Init(nil); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if g := render.GraphicsDriver(); g != nil {
		if got := g.ColorSpace(); got != ecolor.ColorSpaceSRGB {
			t.Fatalf("ColorSpaceDefault resolved to %v, want ColorSpaceSRGB", got)
		}
	}
	if _, err := newCanvasSurface(); err != nil {
		t.Fatalf("newCanvasSurface: %v", err)
	}
	if err := setupGLContextIfNeeded(); err != nil {
		t.Fatalf("setupGLContextIfNeeded: %v", err)
	}

	// Verify deferred pre-Init fill survived into the first frame.
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	if err := f.End(); err != nil {
		t.Fatalf("End: %v", err)
	}
	if got, want := preImg.At(1, 1).(color.RGBA), (color.RGBA{R: 0xaa, G: 0xbb, B: 0xcc, A: 0xff}); got != want {
		t.Fatalf("pre-Init Fill pixel = %v, want %v", got, want)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// 4. Test Frame.Screen validation panics (nil surface, invalid frame token).
	var zeroFrame host.Frame
	assertPanicContains("zero Frame.Screen", "outside a frame", func() {
		_, _ = zeroFrame.Screen(nil, 16, 16)
	})
	assertPanicContains("stale Frame.Screen after End", "outside a frame", func() {
		_, _ = f.Screen(nil, 16, 16)
	})

	f2, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame 2: %v", err)
	}
	assertPanicContains("Screen nil surface", "must not be nil", func() {
		_, _ = f2.Screen(nil, 16, 16)
	})
	if err := f2.End(); err != nil {
		t.Fatalf("End 2: %v", err)
	}

	// 5. Terminate is idempotent, clears driver, and blocks subsequent Init/BeginFrame/Flush/NewSurface.
	if err := host.Terminate(); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if err := host.Terminate(); err != nil {
		t.Fatalf("second Terminate: %v", err)
	}
	if render.GraphicsDriver() != nil {
		t.Fatal("render.GraphicsDriver() != nil after Terminate")
	}
	if !render.Terminated() {
		t.Fatal("render.Terminated() = false after Terminate")
	}
	if err := host.Init(nil); err == nil {
		t.Fatal("Init after Terminate succeeded, want error")
	}
	if _, err := host.BeginFrame(); err == nil {
		t.Fatal("BeginFrame after Terminate succeeded, want error")
	}
	if _, err := host.Flush(false); err == nil {
		t.Fatal("Flush after Terminate succeeded, want error")
	}
	if _, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false); err == nil {
		t.Fatal("NewSurface after Terminate succeeded, want error")
	}
}

// TestScreenMinimizeRestoreAndPanics exercises host.Frame.Screen(0, 0) -> restore and
// negative / disposed surface panics using an OpenGL surface in a dedicated subprocess.
func TestScreenMinimizeRestoreAndPanics(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestScreenMinimizeRestoreAndPanicsSubprocess")
}

func TestScreenMinimizeRestoreAndPanicsSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := host.Init(&host.Options{GraphicsLibrary: host.GraphicsLibraryOpenGL}); err != nil {
		t.Skipf("OpenGL driver unavailable: %v", err)
	}
	defer func() {
		if err := host.Terminate(); err != nil {
			t.Errorf("Terminate: %v", err)
		}
	}()
	if err := setupGLContextIfNeeded(); err != nil {
		t.Skipf("headless OpenGL context unavailable: %v", err)
	}

	s, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false)
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}

	// Frame 1: normal 32x32 screen.
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame 1: %v", err)
	}
	scr1, ok := f.Screen(s, 32, 32)
	if !ok || scr1 == nil {
		t.Fatalf("Screen(32, 32) = (%v, %v), want non-nil, true", scr1, ok)
	}
	scr1.Fill(color.RGBA{R: 0xff, A: 0xff})
	if err := f.End(); err != nil {
		t.Fatalf("End 1: %v", err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush 1: %v", err)
	}

	// Frame 2: minimized (0, 0), (0, 32), (32, 0) all return (nil, false).
	f, err = host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame 2: %v", err)
	}
	for _, sz := range [][2]int{{0, 0}, {0, 32}, {32, 0}} {
		got, ok := f.Screen(s, sz[0], sz[1])
		if ok || got != nil {
			t.Fatalf("Screen(%d, %d) = (%v, %v), want (nil, false)", sz[0], sz[1], got, ok)
		}
		if s.Kept() {
			t.Fatalf("Kept() after Screen(%d, %d) = true, want false", sz[0], sz[1])
		}
	}
	// Negative sizes must panic.
	for _, sz := range [][2]int{{-1, 32}, {32, -1}, {-4, -4}} {
		func(w, h int) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("Screen(%d, %d): expected panic, got none", w, h)
				}
				if !strings.Contains(fmt.Sprint(r), "non-negative") {
					t.Fatalf("Screen(%d, %d): panic = %q, want 'non-negative'", w, h, fmt.Sprint(r))
				}
			}()
			_, _ = f.Screen(s, w, h)
		}(sz[0], sz[1])
	}
	if err := f.End(); err != nil {
		t.Fatalf("End 2: %v", err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush 2: %v", err)
	}

	// Frame 3: restore to 32x32 returns the kept ggfx.Image with Kept() == false.
	f, err = host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame 3: %v", err)
	}
	scr3, ok := f.Screen(s, 32, 32)
	if !ok || scr3 == nil {
		t.Fatalf("Screen(32, 32) restore = (%v, %v), want non-nil, true", scr3, ok)
	}
	if scr3 != scr1 {
		t.Fatalf("Screen(32, 32) after minimize replaced screen image, want preserved same-size screen")
	}
	if s.Kept() {
		t.Fatal("Kept() on restore frame = true, want false")
	}
	if err := f.End(); err != nil {
		t.Fatalf("End 3: %v", err)
	}
	if err := s.DisposeSync(); err != nil {
		t.Fatalf("DisposeSync: %v", err)
	}

	// Frame 4: disposed Surface panics on Screen.
	f, err = host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame 4: %v", err)
	}
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("Screen on disposed Surface: expected panic, got none")
			}
			if !strings.Contains(fmt.Sprint(r), "already disposed") {
				t.Fatalf("Screen on disposed Surface: panic = %q, want 'already disposed'", fmt.Sprint(r))
			}
		}()
		_, _ = f.Screen(s, 32, 32)
	}()
	if err := f.End(); err != nil {
		t.Fatalf("End 4: %v", err)
	}
}

// TestTerminateInFrameDiscardsPendingPaths verifies that calling host.Terminate while a frame is
// open discards pending vector paths queued on frameScreens so pooled states are returned before
// clearing frameScreens, and that post-Terminate external/limit calls return errors cleanly.
func TestTerminateInFrameDiscardsPendingPaths(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestTerminateInFrameDiscardsPendingPathsSubprocess")
}

func TestTerminateInFrameDiscardsPendingPathsSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := host.Init(&host.Options{GraphicsLibrary: host.GraphicsLibraryOpenGL}); err != nil {
		t.Skipf("OpenGL driver unavailable: %v", err)
	}
	if err := setupGLContextIfNeeded(); err != nil {
		_ = host.Terminate()
		t.Skipf("headless OpenGL context unavailable: %v", err)
	}

	s, err := host.NewSurface(host.GLWindow{Context: noopGLPresenter{}}, false)
	if err != nil {
		_ = host.Terminate()
		t.Fatalf("NewSurface: %v", err)
	}
	f, err := host.BeginFrame()
	if err != nil {
		_ = host.Terminate()
		t.Fatalf("BeginFrame: %v", err)
	}
	scr, ok := f.Screen(s, 32, 32)
	if !ok || scr == nil {
		_ = host.Terminate()
		t.Fatalf("Screen(32, 32) = (%v, %v), want non-nil, true", scr, ok)
	}

	// Queue a vector fill on the screen image without ending the frame.
	var p vector.Path
	p.MoveTo(2, 2)
	p.LineTo(30, 2)
	p.LineTo(30, 30)
	p.LineTo(2, 30)
	p.Close()
	vector.FillPath(scr, &p, nil, &vector.DrawPathOptions{AntiAlias: true})
	hooks := bridge.Image[*ggfx.Image]()
	if hooks.Pending(scr) == nil {
		_ = host.Terminate()
		t.Fatal("expected pending vector paths on screen before Terminate")
	}

	// Terminate mid-frame without calling f.End().
	if err := host.Terminate(); err != nil {
		t.Fatalf("Terminate mid-frame: %v", err)
	}
	if hooks.Pending(scr) != nil {
		t.Fatal("Pending(scr) != nil after mid-frame Terminate, want nil")
	}
	if _, _, err := render.DriverLimits(); err == nil {
		t.Fatal("DriverLimits after Terminate succeeded, want error")
	}
	if err := render.DrawExternally(nil, nil); err == nil {
		t.Fatal("DrawExternally after Terminate succeeded, want error")
	}
}

// TestEndAfterTerminateInFrame verifies that a frame open when Terminate is called still ends
// with Frame.End, as a deferred End does, which returns the error of a frame ended after
// Terminate rather than panicking as an End outside a frame; and that the frame is then over.
func TestEndAfterTerminateInFrame(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestEndAfterTerminateInFrameSubprocess")
}

func TestEndAfterTerminateInFrameSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := host.Init(&host.Options{GraphicsLibrary: host.GraphicsLibraryOpenGL}); err != nil {
		t.Skipf("OpenGL driver unavailable: %v", err)
	}
	if err := setupGLContextIfNeeded(); err != nil {
		_ = host.Terminate()
		t.Skipf("headless OpenGL context unavailable: %v", err)
	}
	f, err := host.BeginFrame()
	if err != nil {
		_ = host.Terminate()
		t.Fatalf("BeginFrame: %v", err)
	}
	if err := host.Terminate(); err != nil {
		t.Fatalf("Terminate mid-frame: %v", err)
	}

	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("End after Terminate panicked: %v", r)
			}
		}()
		err := f.End()
		if err == nil || !strings.Contains(err.Error(), "after Terminate") {
			t.Fatalf("End after Terminate = %v, want the error of a frame ended after Terminate", err)
		}
	}()

	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "End is called outside a frame") {
				t.Fatalf("second End after Terminate: panic %v, want one of an End outside a frame", r)
			}
		}()
		_ = f.End()
	}()
}

// TestTrimReclaimsCommandPools verifies §3 end-to-end through host.Trim:
//   - command-queue q.commands backing slice, drawTrianglesCommandPool, and writePixelsCommandPool
//     are all reclaimed;
//   - vector stencil caches and subsequent non-AA + AA vector drawing continue working cleanly.
func TestTrimReclaimsCommandPools(t *testing.T) {
	requireDriver(t)
	dst := ggfx.NewImage(128, 128)
	defer dst.Deallocate()
	src := ggfx.NewImage(32, 32)
	defer src.Deallocate()
	src.Fill(color.White)

	f, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	fillBusyFrame(dst, src)
	// Generate non-merging draw commands and write-pixels commands to populate both command pools.
	pix := make([]byte, 4*32*32)
	for i := range 32 {
		op := &ggfx.DrawImageOptions{}
		if i%2 == 1 {
			op.Blend = ggfx.BlendCopy
		}
		dst.DrawImage(src, op)
		src.WritePixels(pix)
	}
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}

	cmdCapBefore, drawPoolBefore, writePoolBefore := graphicscommand.QueuePoolStats()
	if cmdCapBefore == 0 || drawPoolBefore == 0 || writePoolBefore == 0 {
		t.Fatalf("expected non-zero command pool stats before Trim, got cmdCap=%d drawPool=%d writePool=%d",
			cmdCapBefore, drawPoolBefore, writePoolBefore)
	}

	if err := host.Trim(); err != nil {
		t.Fatalf("host.Trim: %v", err)
	}

	cmdCapAfter, drawPoolAfter, writePoolAfter := graphicscommand.QueuePoolStats()
	if cmdCapAfter != 0 || drawPoolAfter != 0 || writePoolAfter != 0 {
		t.Errorf("command pool stats after host.Trim = (cmdCap=%d, drawPool=%d, writePool=%d), want 0/0/0",
			cmdCapAfter, drawPoolAfter, writePoolAfter)
	}
	if got := vector.StencilBytes(); got != 0 {
		t.Errorf("vector.StencilBytes() after host.Trim = %d, want 0", got)
	}

	// Verify drawing (including non-AA FillCircle with StencilBytes()==0) works after Trim and a
	// second Trim reclaims the newly created pools again.
	f, err = host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	want := color.RGBA{R: 0x40, G: 0x90, B: 0x20, A: 0xff}
	vector.FillCircle(dst, 64, 64, 48, want, false)
	if err := f.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatal(err)
	}
	if got := dst.At(64, 64).(color.RGBA); got != want {
		t.Errorf("FillCircle pixel after Trim = %v, want %v", got, want)
	}
	if err := host.Trim(); err != nil {
		t.Fatalf("second host.Trim: %v", err)
	}
	cmdCapAfter, drawPoolAfter, writePoolAfter = graphicscommand.QueuePoolStats()
	if cmdCapAfter != 0 || drawPoolAfter != 0 || writePoolAfter != 0 {
		t.Errorf("command pool stats after second host.Trim = (cmdCap=%d, drawPool=%d, writePool=%d), want 0/0/0",
			cmdCapAfter, drawPoolAfter, writePoolAfter)
	}
}

func currentGoroutineHeader() string {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	line, _, _ := strings.Cut(string(buf[:n]), "\n")
	return line
}

type trimAndCloseProbeDriver struct {
	*fakedriver.Graphics
	mu                       sync.Mutex
	events                   []string
	trimErr                  error
	closeContextErr          error
	closeErr                 error
	initGoroutine            string
	trimGoroutine            string
	closeContextGoroutine    string
	closeGoroutine           string
	closeContextCalls        int
	closeCalls               int
	liveImagesAtCloseContext int
	liveImagesAtClose        int
}

func (d *trimAndCloseProbeDriver) Initialize() error {
	d.mu.Lock()
	d.initGoroutine = currentGoroutineHeader()
	d.events = append(d.events, "Initialize")
	d.mu.Unlock()
	return d.Graphics.Initialize()
}

func (d *trimAndCloseProbeDriver) Trim() error {
	d.mu.Lock()
	d.trimGoroutine = currentGoroutineHeader()
	d.events = append(d.events, "Trim")
	err := d.trimErr
	d.mu.Unlock()
	_ = d.Graphics.Trim()
	return err
}

func (d *trimAndCloseProbeDriver) CloseContext() error {
	d.mu.Lock()
	d.closeContextCalls++
	d.closeContextGoroutine = currentGoroutineHeader()
	d.liveImagesAtCloseContext, _ = d.Graphics.Live()
	d.events = append(d.events, "CloseContext")
	err := d.closeContextErr
	d.mu.Unlock()
	return err
}

func (d *trimAndCloseProbeDriver) Close() error {
	d.mu.Lock()
	d.closeCalls++
	d.closeGoroutine = currentGoroutineHeader()
	d.liveImagesAtClose, _ = d.Graphics.Live()
	d.events = append(d.events, "Close")
	err := d.closeErr
	d.mu.Unlock()
	_ = d.Graphics.Close()
	return err
}

// TestTrimAndTerminateEndToEndPropagation verifies BC-3, §3, and Astra M11 end-to-end through
// host.Trim and host.Terminate using a probe driver injected via render.SetDriver:
//   - host.Trim invokes driver.Trim on the render thread and propagates errors to the caller.
//   - host.Terminate drains disposals, runs ContextCloser.CloseContext on the render thread,
//     stops the render thread, and then invokes driver.Close on the caller (main) thread,
//     propagating errors from both and remaining idempotent on subsequent calls.
func TestTrimAndTerminateEndToEndPropagation(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	runSubprocess(t, "lifecycle", "TestTrimAndTerminateEndToEndPropagationSubprocess")
}

func TestTrimAndTerminateEndToEndPropagationSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	probe := &trimAndCloseProbeDriver{Graphics: fakedriver.New()}
	if err := render.SetDriver(probe, render.GraphicsLibraryAuto); err != nil {
		t.Fatalf("render.SetDriver: %v", err)
	}
	if err := host.Init(nil); err != nil {
		t.Fatalf("host.Init: %v", err)
	}

	// Run one frame so the driver initializes and creates a dedicated unmanaged image.
	img := ggfx.NewImageWithOptions(image.Rect(0, 0, 16, 16), &ggfx.NewImageOptions{Unmanaged: true})
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	img.Fill(color.White)
	if err := f.End(); err != nil {
		t.Fatalf("End: %v", err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	graphicscommand.Sync()
	liveBeforeDispose, _ := probe.Graphics.Live()

	// 1. host.Trim propagates driver.Trim() error.
	wantTrimErr := errors.New("injected driver trim error")
	probe.mu.Lock()
	probe.trimErr = wantTrimErr
	probe.mu.Unlock()
	if err := host.Trim(); !errors.Is(err, wantTrimErr) {
		t.Fatalf("host.Trim() err = %v, want %v", err, wantTrimErr)
	}
	// Clear trimErr and drain recorded error on BeginFrame.
	probe.mu.Lock()
	probe.trimErr = nil
	probe.mu.Unlock()
	if _, err := host.BeginFrame(); !errors.Is(err, wantTrimErr) {
		t.Fatalf("BeginFrame after Trim error = %v, want %v", err, wantTrimErr)
	}

	// 2. Deallocate img and verify Terminate drains disposals, runs CloseContext on the render
	// thread, stops the render thread, runs driver.Close on the caller (main) thread, and
	// propagates errors from both.
	img.Deallocate()
	wantCloseCtxErr := errors.New("injected driver close-context error")
	wantCloseErr := errors.New("injected driver close error")
	probe.mu.Lock()
	probe.closeContextErr = wantCloseCtxErr
	probe.closeErr = wantCloseErr
	probe.mu.Unlock()

	termErr := host.Terminate()
	if !errors.Is(termErr, wantCloseCtxErr) || !errors.Is(termErr, wantCloseErr) {
		t.Fatalf("host.Terminate() err = %v, want both %v and %v", termErr, wantCloseCtxErr, wantCloseErr)
	}
	// Repeated Terminate is idempotent and does not call CloseContext or Close again.
	if err := host.Terminate(); err != nil {
		t.Fatalf("second host.Terminate() err = %v, want nil", err)
	}

	probe.mu.Lock()
	defer probe.mu.Unlock()
	if probe.closeContextCalls != 1 {
		t.Fatalf("driver.CloseContext calls = %d, want 1", probe.closeContextCalls)
	}
	if probe.closeCalls != 1 {
		t.Fatalf("driver.Close calls = %d, want 1", probe.closeCalls)
	}
	callerG := currentGoroutineHeader()
	if probe.initGoroutine == "" || probe.initGoroutine == callerG {
		t.Fatalf("Initialize ran on %q (caller %q), want dedicated render thread", probe.initGoroutine, callerG)
	}
	if probe.trimGoroutine != probe.initGoroutine {
		t.Fatalf("driver.Trim ran on %q, want render thread %q", probe.trimGoroutine, probe.initGoroutine)
	}
	if probe.closeContextGoroutine != probe.initGoroutine {
		t.Fatalf("driver.CloseContext ran on %q, want render thread %q", probe.closeContextGoroutine, probe.initGoroutine)
	}
	if probe.closeGoroutine != callerG {
		t.Fatalf("driver.Close ran on %q, want caller (main) thread %q", probe.closeGoroutine, callerG)
	}
	if probe.liveImagesAtCloseContext != liveBeforeDispose-1 {
		t.Fatalf("live driver images at driver.CloseContext = %d (before dispose %d), want %d (DrainDisposals must run before CloseContext)",
			probe.liveImagesAtCloseContext, liveBeforeDispose, liveBeforeDispose-1)
	}
	if probe.liveImagesAtClose != liveBeforeDispose-1 {
		t.Fatalf("live driver images at driver.Close = %d (before dispose %d), want %d (DrainDisposals must run before Close)",
			probe.liveImagesAtClose, liveBeforeDispose, liveBeforeDispose-1)
	}
	wantEvents := []string{"Initialize", "Trim", "CloseContext", "Close"}
	if len(probe.events) != len(wantEvents) {
		t.Fatalf("driver events = %v, want %v", probe.events, wantEvents)
	}
	for i, w := range wantEvents {
		if probe.events[i] != w {
			t.Fatalf("driver event[%d] = %q, want %q (all=%v)", i, probe.events[i], w, probe.events)
		}
	}
}

// TestWritePixelsConcurrentWithLifecycleRace verifies [core_api_render-B4]: concurrent
// WritePixels and dirty-tile write-back from background goroutines racing with Init, frame
// rendering, and Terminate are data-race free in both multi-thread and SingleThread modes.
func TestWritePixelsConcurrentWithLifecycleRace(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	t.Run("MultiThread", func(t *testing.T) {
		runSubprocess(t, "lifecycle", "TestWritePixelsConcurrentWithLifecycleMultiThreadSubprocess")
	})
	t.Run("SingleThread", func(t *testing.T) {
		runSubprocess(t, "lifecycle", "TestWritePixelsConcurrentWithLifecycleSingleThreadSubprocess")
	})
}

func TestWritePixelsConcurrentWithLifecycleMultiThreadSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runWritePixelsConcurrentWithLifecycle(t, false)
}

func TestWritePixelsConcurrentWithLifecycleSingleThreadSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runWritePixelsConcurrentWithLifecycle(t, true)
}

func runWritePixelsConcurrentWithLifecycle(t *testing.T, singleThread bool) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := render.SetDriver(fakedriver.New(), render.GraphicsLibraryAuto); err != nil {
		t.Fatalf("render.SetDriver: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Pre-create images before Init so workers hammer WritePixels right across Init -> frames -> Terminate.
	imgs := make([]*ggfx.Image, 4)
	for idx := range imgs {
		imgs[idx] = ggfx.NewImage(32, 32)
	}
	// One larger image to also exercise the upload-threshold path during WritePixels.
	bigImg := ggfx.NewImage(1024, 1024)

	smallPix := make([]byte, 4*32*32)
	for i := 0; i < len(smallPix); i += 4 {
		smallPix[i] = 0x40
		smallPix[i+3] = 0xff
	}
	bigPix := make([]byte, 4*1024*1024)

	// Start worker goroutines BEFORE Init to race WritePixels against Init itself.
	for idx, img := range imgs {
		wg.Add(1)
		go func(id int, im *ggfx.Image) {
			defer wg.Done()
			dst := ggfx.NewImage(32, 32)
			defer dst.Deallocate()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				im.WritePixels(smallPix)
				im.Set(n%32, (n/32)%32, color.RGBA{R: 0xff, A: 0xff})
				// Drawing from im triggers pixelCache.writeBackPixels (dots + dirty tiles).
				dst.DrawImage(im, nil)
				if id == 0 && n%32 == 0 {
					bigImg.WritePixels(bigPix)
				}
			}
		}(idx, img)
	}

	// Let workers spin briefly before Init.
	time.Sleep(5 * time.Millisecond)

	if err := host.Init(&host.Options{SingleThread: singleThread}); err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("host.Init(SingleThread=%v): %v", singleThread, err)
	}

	// Run frames and read pixels (which populates cached tiles so concurrent Set + DrawImage
	// exercises dirty-tile write-back via pixelCache.writeBackPixels) while workers keep writing.
	for frame := range 10 {
		f, err := host.BeginFrame()
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("BeginFrame %d: %v", frame, err)
		}
		if frame == 2 {
			// Populate pixelCache tiles on the frame-driving thread (safe in SingleThread mode too).
			_ = imgs[0].At(0, 0)
			_ = imgs[1].At(0, 0)
		}
		if err := f.End(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("End %d: %v", frame, err)
		}
		if _, err := host.Flush(false); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Flush %d: %v", frame, err)
		}
		time.Sleep(time.Millisecond)
	}

	// Terminate WHILE workers are actively calling WritePixels and writeBackPixels.
	if err := host.Terminate(); err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("host.Terminate: %v", err)
	}

	// Keep hammering briefly after Terminate to verify post-Terminate WritePixels is race-free.
	time.Sleep(5 * time.Millisecond)
	close(stop)
	wg.Wait()

	for _, img := range imgs {
		img.Deallocate()
	}
	bigImg.Deallocate()
}
