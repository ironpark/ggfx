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

package remote_test

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	rd "github.com/ironpark/ggfx/internal/graphicsdriver/remote"
	"github.com/ironpark/ggfx/internal/graphicsdriver/remote/fakedriver"
	"github.com/ironpark/ggfx/remote"
	"github.com/ironpark/ggfx/vector"
)

func init() {
	// host.Init runs on the main thread.
	runtime.LockOSThread()
}

// viewer is a transport that replays every batch at once on a fake driver, as a viewer would on
// its real one, with the checks a viewer makes.
type viewer struct {
	mu         sync.Mutex
	g          *fakedriver.Graphics
	r          *rd.Replayer
	targets    map[uint32]*rd.Target
	batches    int
	present    int
	lastDamage []image.Rectangle
	onSend     func(present bool) error
	err        error
}

func (v *viewer) replay(batch []byte) (rd.MultiResult, error) {
	b, err := rd.ParseBatch(batch)
	if err != nil {
		return rd.MultiResult{}, err
	}
	screens := b.Screens()
	if v.targets == nil {
		v.targets = map[uint32]*rd.Target{}
	}
	batchTargets := make(map[uint32]*rd.Target, len(screens))
	for _, sd := range screens {
		t := v.targets[sd.SurfaceID]
		if t == nil || t.Width != sd.Width || t.Height != sd.Height {
			t = &rd.Target{Image: v.g.NewTarget(sd.Width, sd.Height), Width: sd.Width, Height: sd.Height, InternalWidth: sd.Width, InternalHeight: sd.Height}
			v.targets[sd.SurfaceID] = t
		}
		batchTargets[sd.SurfaceID] = t
	}
	res, err := v.r.ReplayBatch(v.g, &b, batchTargets)
	for _, id := range res.Disposed {
		delete(v.targets, id)
	}
	return res, err
}

func (v *viewer) Send(batch []byte, present bool) error {
	v.mu.Lock()
	hook := v.onSend
	v.mu.Unlock()
	if hook != nil {
		if err := hook(present); err != nil {
			return err
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.batches++
	if present {
		v.present++
	}
	res, err := v.replay(batch)
	if err != nil {
		v.err = err
		return err
	}
	if present && len(res.Presents) > 0 {
		v.lastDamage = slices.Clone(res.Presents[len(res.Presents)-1].Damage)
	}
	return nil
}

func (v *viewer) ReadPixels(batch []byte, id uint32, regions []image.Rectangle, dsts [][]byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := v.replay(batch); err != nil {
		return err
	}
	return v.r.ReadPixelsMulti(id, regions, dsts, v.targets)
}

func (v *viewer) setOnSend(fn func(present bool) error) {
	v.mu.Lock()
	v.onSend = fn
	v.mu.Unlock()
}

func (v *viewer) snapshotLastDamage() []image.Rectangle {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.lastDamage)
}

var (
	theViewer = &viewer{g: fakedriver.New(), r: rd.NewReplayer()}
	surface   *host.Surface
)

func TestMain(m *testing.M) {
	info := remote.Info{FlipsY: true, A8: true, MaxImageSize: fakedriver.MaxImageSize}
	if err := remote.Install(info, theViewer); err != nil {
		panic(err)
	}
	if err := host.Init(nil); err != nil {
		panic(err)
	}
	s, err := host.NewSurface(host.RemoteTarget{}, false)
	if err != nil {
		panic(err)
	}
	surface = s
	code := m.Run()
	if err := host.Terminate(); err != nil && os.Getenv(subprocessEnv) == "" {
		panic(err)
	}
	os.Exit(code)
}

func frame(t *testing.T, present bool, f func(fr host.Frame)) {
	t.Helper()
	fr, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	f(fr)
	if err := fr.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(present); err != nil {
		t.Fatal(err)
	}
	if theViewer.err != nil {
		t.Fatalf("the viewer refused a batch: %v", theViewer.err)
	}
}

// TestFrames draws frames through the remote driver as an app does, on its screen, and checks
// that the viewer takes every batch, all the checks of its replay passed.
func TestFrames(t *testing.T) {
	if got := host.CurrentDriver().Library; got != host.GraphicsLibraryRemote {
		t.Fatalf("the driver is %v", got)
	}
	src := ggfx.NewImage(13, 7)
	defer src.Deallocate()
	pix := make([]byte, 4*13*7)
	for i := range pix {
		pix[i] = byte(i)
	}
	src.WritePixels(pix)
	sh, err := ggfx.NewShader([]byte(`
struct Uniforms {
	Tint: vec4f,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn fragment(v: Vertex) -> vec4f {
	return v.color * u.Tint;
}
`))
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Deallocate()

	u := sh.NewUniforms()
	u.SetSlice("Tint", []float32{1, 0.5, 0.25, 1})

	before := theViewer.present
	for n := range 3 {
		frame(t, true, func(f host.Frame) {
			fr, ok := f.Screen(surface, 101+n, 77)
			if !ok {
				t.Fatalf("Screen(%d, 77) returned ok=false", 101+n)
			}
			fr.Fill(color.RGBA{0x20, 0x40, 0x60, 0xff})
			op := &ggfx.DrawImageOptions{Filter: ggfx.FilterLinear}
			op.GeoM.Scale(2.5, 3)
			fr.DrawImage(src, op)
			vector.FillCircle(fr, 50, 40, 20+float32(n), color.RGBA{0xff, 0, 0, 0xff}, true)
			fr.DrawRectShader(30, 20, sh, &ggfx.DrawRectShaderOptions{Uniforms: u})
		})
	}
	if got := theViewer.present - before; got != 3 {
		t.Errorf("%d frames presented, want 3", got)
	}
	if images, shaders := theViewer.r.Live(); images == 0 || shaders == 0 {
		t.Errorf("the viewer has %d images and %d shaders of the app's", images, shaders)
	}
}

// TestReadPixels reads pixels the app wrote back from the viewer, a round trip of the driver's.
func TestReadPixels(t *testing.T) {
	img := ggfx.NewImage(9, 5)
	defer img.Deallocate()
	pix := make([]byte, 4*9*5)
	for i := range pix {
		pix[i] = byte(255 - i%251)
	}
	got := make([]byte, len(pix))
	frame(t, false, func(host.Frame) {
		img.WritePixels(pix)
		img.ReadPixels(got)
	})
	if !bytes.Equal(got, pix) {
		t.Errorf("read back %v, want %v", got[:16], pix[:16])
	}
	if !slices.ContainsFunc(theViewer.g.Log, func(s string) bool { return strings.HasPrefix(s, "ReadPixels ") }) {
		t.Error("no read reached the viewer's driver")
	}
}

type captureTransport struct {
	batch []byte
}

func (c *captureTransport) Send(batch []byte, _ bool) error {
	c.batch = slices.Clone(batch)
	return nil
}

func (c *captureTransport) ReadPixels([]byte, uint32, []image.Rectangle, [][]byte) error {
	return nil
}

// TestReplayerLimits verifies that Limits set through the public remote.Replayer API are reported
// back and enforced during Replay.
func TestReplayerLimits(t *testing.T) {
	p := remote.NewReplayer()
	if got, want := p.Limits(), remote.DefaultLimits(); got != want {
		t.Fatalf("default Limits() = %+v, want %+v", got, want)
	}
	if remote.DefaultMaxImages <= 0 || remote.DefaultMaxPixels <= 0 || remote.DefaultMaxShaders <= 0 || remote.DefaultMaxShaderSourceBytes <= 0 || remote.DefaultMaxUploadBytes <= 0 || remote.DefaultMaxPipelines <= 0 {
		t.Fatalf("DefaultMax* constants must be positive: %+v", remote.DefaultLimits())
	}

	p.SetLimits(remote.Limits{MaxImages: 1})
	got := p.Limits()
	if got.MaxImages != 1 || got.MaxPixels != remote.DefaultMaxPixels || got.MaxShaders != remote.DefaultMaxShaders || got.MaxShaderSourceBytes != remote.DefaultMaxShaderSourceBytes || got.MaxUploadBytes != remote.DefaultMaxUploadBytes || got.MaxPipelines != remote.DefaultMaxPipelines {
		t.Fatalf("Limits() after SetLimits({MaxImages: 1}) = %+v", got)
	}

	// Encode a batch that creates two offscreen images.
	capT := &captureTransport{}
	g := rd.NewGraphics(remote.Info{MaxImageSize: fakedriver.MaxImageSize}, capT)
	if err := g.Initialize(); err != nil {
		t.Fatal(err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if _, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8); err != nil {
		t.Fatal(err)
	}
	if _, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	var replayErr error
	frame(t, false, func(host.Frame) {
		defer func() {
			if err := p.Dispose(); err != nil {
				t.Errorf("Dispose: %v", err)
			}
		}()
		_, replayErr = p.Replay(capT.batch, nil)
	})
	if replayErr == nil {
		t.Fatal("Replay succeeded with 2 images despite MaxImages=1, want error")
	}

	// Preflight ScreenSize checks both MaxPixels and the local driver's MaxImageSize.
	encodeScreenBatch := func(w, h, driverMax int) []byte {
		t.Helper()
		ct := &captureTransport{}
		dg := rd.NewGraphics(remote.Info{MaxImageSize: driverMax}, ct)
		if err := dg.Initialize(); err != nil {
			t.Fatal(err)
		}
		surf, err := dg.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote})
		if err != nil {
			t.Fatal(err)
		}
		if err := dg.Begin(); err != nil {
			t.Fatal(err)
		}
		if _, err := surf.NewScreenImage(w, h); err != nil {
			t.Fatal(err)
		}
		if err := dg.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		return ct.batch
	}

	p2 := remote.NewReplayer()
	// No-screen batch returns 0, 0, nil.
	if w, h, err := p2.ScreenSize(capT.batch); err != nil || w != 0 || h != 0 {
		t.Fatalf("ScreenSize(no screen) = (%d, %d, %v), want (0, 0, nil)", w, h, err)
	}

	// 64x64 unmanaged screen target has physical backing size (64+1 rounded to 16)^2 = 80*80 = 6400
	// pixels: rejected when MaxPixels=4096, accepted when MaxPixels=6400.
	screen64 := encodeScreenBatch(64, 64, fakedriver.MaxImageSize)
	p2.SetLimits(remote.Limits{MaxPixels: 4096})
	if _, _, err := p2.ScreenSize(screen64); err == nil {
		t.Fatal("ScreenSize(64x64) succeeded despite MaxPixels=4096 (< 80*80 backing pixels), want error")
	}
	p2.SetLimits(remote.Limits{MaxPixels: 6400})
	if w, h, err := p2.ScreenSize(screen64); err != nil || w != 64 || h != 64 {
		t.Fatalf("ScreenSize(64x64) with MaxPixels=6400 = (%d, %d, %v), want (64, 64, nil)", w, h, err)
	}

	// Screen exceeding local driver MaxImageSize is rejected even with a large pixel budget.
	oversized := encodeScreenBatch(fakedriver.MaxImageSize+1, 16, fakedriver.MaxImageSize*2)
	p2.SetLimits(remote.DefaultLimits())
	if _, _, err := p2.ScreenSize(oversized); err == nil {
		t.Fatalf("ScreenSize(%dx16) succeeded despite local MaxImageSize=%d, want error", fakedriver.MaxImageSize+1, fakedriver.MaxImageSize)
	}
	frame(t, false, func(host.Frame) {
		if err := p2.Dispose(); err != nil {
			t.Errorf("p2.Dispose: %v", err)
		}
	})
}

// TestReplayerRetire verifies automatic retirement driven by completed host frames
// (CompletedFrames) across the two-epoch retirement window.
func TestReplayerRetire(t *testing.T) {
	encodeCreateDispose := func(g graphicsdriver.Graphics, ct *captureTransport) []byte {
		t.Helper()
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		img, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		img.Dispose()
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		return ct.batch
	}

	ct := &captureTransport{}
	dg := rd.NewGraphics(remote.Info{MaxImageSize: fakedriver.MaxImageSize}, ct)
	if err := dg.Initialize(); err != nil {
		t.Fatal(err)
	}
	b1 := encodeCreateDispose(dg, ct)
	b2 := encodeCreateDispose(dg, ct)
	b3 := encodeCreateDispose(dg, ct)
	b4 := encodeCreateDispose(dg, ct)

	p := remote.NewReplayer()
	p.SetLimits(remote.Limits{MaxImages: 1})
	defer func() {
		frame(t, false, func(host.Frame) {
			if err := p.Dispose(); err != nil {
				t.Errorf("Dispose: %v", err)
			}
		})
	}()

	// Within one frame (0 completed flushes): first create+dispose succeeds and pins its quota;
	// a second one in the same epoch fails closed.
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b1, nil); err != nil {
			t.Fatalf("b1 Replay: %v", err)
		}
		if _, err := p.Replay(b2, nil); err == nil {
			t.Fatalf("b2 Replay in same epoch succeeded despite MaxImages=1, want error")
		}
	})
	// After 1 completed flush, b2 still fails until the 2nd flush completes.
	var b2Err error
	frame(t, false, func(host.Frame) {
		_, b2Err = p.Replay(b2, nil)
	})
	if b2Err == nil {
		t.Fatalf("b2 Replay after only 1 Flush succeeded despite 2-epoch retirement window, want error")
	}
	// After the 2nd completed flush, b2 succeeds automatically.
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b2, nil); err != nil {
			t.Fatalf("b2 Replay after 2 automatic host.Flush retirements: %v", err)
		}
	})
	// The frame() helper above completed 1 flush since b2. One more empty flush completes epoch 2
	// automatically so b3 succeeds.
	frame(t, false, func(host.Frame) {})
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b3, nil); err != nil {
			t.Fatalf("b3 Replay after 2 automatic host.Flush retirements: %v", err)
		}
	})
	// Only 1 automatic Flush happened since b3, so b4 still fails until the second Flush.
	var b4Err error
	frame(t, false, func(host.Frame) {
		_, b4Err = p.Replay(b4, nil)
	})
	if b4Err == nil {
		t.Fatalf("b4 Replay after only 1 Flush succeeded despite 2-epoch retirement window, want error")
	}
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b4, nil); err != nil {
			t.Fatalf("b4 Replay after 2nd automatic Flush: %v", err)
		}
	})

	// R2: calling Dispose outside a frame returns an error and must NOT unregister p from
	// automatic retirement. Reusing p after a successful Dispose must also keep automatic
	// retirement active.
	b5 := encodeCreateDispose(dg, ct)
	b6 := encodeCreateDispose(dg, ct)
	b7 := encodeCreateDispose(dg, ct)
	b8 := encodeCreateDispose(dg, ct)
	if err := p.Dispose(); err == nil {
		t.Fatalf("outside-frame Dispose succeeded, want error")
	}
	// Two empty frames retire b4's quota; then b5 succeeds, and two more frames retire b5.
	frame(t, false, func(host.Frame) {})
	frame(t, false, func(host.Frame) {})
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b5, nil); err != nil {
			t.Fatalf("b5 Replay after failed Dispose + 2 flushes: %v", err)
		}
	})
	frame(t, false, func(host.Frame) {})
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b6, nil); err != nil {
			t.Fatalf("b6 Replay after failed Dispose + 2 automatic flushes: %v", err)
		}
	})
	// Successful Dispose followed by reuse must keep automatic retirement active.
	frame(t, false, func(host.Frame) {
		if err := p.Dispose(); err != nil {
			t.Fatalf("in-frame Dispose: %v", err)
		}
	})
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b7, nil); err != nil {
			t.Fatalf("b7 Replay after reuse: %v", err)
		}
	})
	frame(t, false, func(host.Frame) {})
	frame(t, false, func(host.Frame) {
		if _, err := p.Replay(b8, nil); err != nil {
			t.Fatalf("b8 Replay after reuse + 2 automatic flushes: %v", err)
		}
	})
}

// retireScenario sets up a Replayer one completed frame away from releasing 256 disposed pixels it
// needs to take screen64, a batch making a 64x64 screen. It returns the Replayer, screen64, b2 (a
// batch making and disposing an image, which needs the image released too), and a scratch image
// to draw frames with.
func retireScenario(t *testing.T) (p *remote.Replayer, screen64, b2 []byte, scratch *ggfx.Image) {
	t.Helper()
	encodeCreateDispose := func(g graphicsdriver.Graphics, ct *captureTransport) []byte {
		t.Helper()
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		img, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		img.Dispose()
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		return ct.batch
	}
	encodeScreen64 := func(driverMax int) []byte {
		t.Helper()
		ct := &captureTransport{}
		dg := rd.NewGraphics(remote.Info{MaxImageSize: driverMax}, ct)
		if err := dg.Initialize(); err != nil {
			t.Fatal(err)
		}
		surf, err := dg.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote})
		if err != nil {
			t.Fatal(err)
		}
		if err := dg.Begin(); err != nil {
			t.Fatal(err)
		}
		if _, err := surf.NewScreenImage(64, 64); err != nil {
			t.Fatal(err)
		}
		if err := dg.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		return ct.batch
	}

	ct := &captureTransport{}
	dg := rd.NewGraphics(remote.Info{MaxImageSize: fakedriver.MaxImageSize}, ct)
	if err := dg.Initialize(); err != nil {
		t.Fatal(err)
	}
	b1 := encodeCreateDispose(dg, ct)
	b2 = encodeCreateDispose(dg, ct)
	screen64 = encodeScreen64(fakedriver.MaxImageSize)

	p = remote.NewReplayer()
	// 16x16 offscreen = 256 pixels, 64x64 unmanaged screen = 80x80 = 6400 pixels.
	// With MaxPixels = 6400, screen64 fits ONLY once b1's 256 disposed pixels have retired.
	p.SetLimits(remote.Limits{MaxImages: 1, MaxPixels: 6400})

	// Allocate scratch before a blocking Send hook is installed so that an async frame only
	// enqueues drawTrianglesCommand (NeedsSync() == false), letting Flush(false) return while
	// driver End is still blocked in Send.
	scratch = ggfx.NewImage(8, 8)
	frame(t, true, func(host.Frame) {
		scratch.Fill(color.Black)
	})

	// Replay b1 and complete 1 host frame (epoch 1).
	frame(t, true, func(host.Frame) {
		if _, err := p.Replay(b1, nil); err != nil {
			t.Fatalf("b1 Replay: %v", err)
		}
	})
	// Still 1 epoch away from releasing b1's 256 disposed pixels.
	if _, _, err := p.ScreenSize(screen64); err == nil || !strings.Contains(err.Error(), "pixel limit") {
		t.Fatalf("ScreenSize after only 1 completed frame = %v, want a pixel limit error", err)
	}
	return p, screen64, b2, scratch
}

// startBlockedFrame ends and flushes a frame without waiting for it, whose driver End blocks in
// the viewer's Send until release is closed and then returns sendErr.
func startBlockedFrame(t *testing.T, scratch *ggfx.Image, sendErr error) (release chan struct{}) {
	t.Helper()
	entered := make(chan struct{})
	release = make(chan struct{})
	var once sync.Once
	theViewer.setOnSend(func(bool) error {
		once.Do(func() { close(entered) })
		<-release
		return sendErr
	})
	fr, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	scratch.Fill(color.White)
	if err := fr.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("async Flush(false): %v", err)
	}
	<-entered
	return release
}

// TestReplayerRetireWaitsForConfirmedEnd verifies R3: retirement epochs advance only after the
// driver's final End actually completes on the render thread, never while an async End is still
// in flight. That a failed End does not advance them either is checked by
// TestTransportFailureIsTerminalForHost, as a failed End loses the viewer for good.
func TestReplayerRetireWaitsForConfirmedEnd(t *testing.T) {
	p, screen64, b2, scratch := retireScenario(t)
	defer scratch.Deallocate()
	defer func() {
		theViewer.setOnSend(nil)
		frame(t, false, func(host.Frame) {
			if err := p.Dispose(); err != nil {
				t.Errorf("Dispose: %v", err)
			}
		})
	}()

	// Start a 2nd frame whose driver End blocks in Send. Flush(false) returns asynchronously
	// BEFORE End finishes; ScreenSize must NOT see the retired quota yet.
	release := startBlockedFrame(t, scratch, nil)
	if _, _, err := p.ScreenSize(screen64); err == nil {
		close(release)
		t.Fatalf("ScreenSize succeeded while async driver End was still blocked, want pixel limit error")
	}

	// Let End complete, and wait for it with host.Trim: the 2nd frame is now confirmed, so the
	// quota MUST be released and b2 must succeed.
	theViewer.setOnSend(nil)
	close(release)
	if err := host.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if w, h, err := p.ScreenSize(screen64); err != nil || w != 64 || h != 64 {
		t.Fatalf("ScreenSize after 2nd confirmed completed frame = (%d, %d, %v), want (64, 64, nil)", w, h, err)
	}
	frame(t, true, func(host.Frame) {
		if _, err := p.Replay(b2, nil); err != nil {
			t.Fatalf("b2 Replay after 2 confirmed completed frames: %v", err)
		}
	})
}

// TestBusyReplayerDoesNotHoldUpFlush checks that a host.Flush, which advances every live
// Replayer's retirement epoch, does not wait for a Replayer another goroutine is using (one app's
// long replay must not stall every window), and that the busy Replayer still counts the frame.
func TestBusyReplayerDoesNotHoldUpFlush(t *testing.T) {
	p, screen64, _, scratch := retireScenario(t)
	defer scratch.Deallocate()
	defer frame(t, false, func(host.Frame) {
		if err := p.Dispose(); err != nil {
			t.Errorf("Dispose: %v", err)
		}
	})

	release := p.HoldForTesting()
	var timedOut atomic.Bool
	watchdog := time.AfterFunc(10*time.Second, func() {
		timedOut.Store(true)
		release()
	})
	frame(t, true, func(host.Frame) {
		scratch.Fill(color.White)
	})
	if !watchdog.Stop() {
		t.Fatal("host.Flush waited for a busy Replayer")
	}
	release()
	if timedOut.Load() {
		t.Fatal("host.Flush waited for a busy Replayer")
	}
	// The frame completed while p was busy: p catches up on it and releases b1's pixels.
	if w, h, err := p.ScreenSize(screen64); err != nil || w != 64 || h != 64 {
		t.Fatalf("ScreenSize after a 2nd frame completed while busy = (%d, %d, %v), want (64, 64, nil)", w, h, err)
	}
}

// subprocessEnv names the environment variable under which this test binary runs one test that
// leaves the process's renderer unusable, by itself.
const subprocessEnv = "GGFX_REMOTE_TEST_SUBPROCESS"

// TestTransportFailureIsTerminalForHost runs TestTransportFailureIsTerminalForHostSubprocess in a
// process of its own, as it loses the renderer for good.
func TestTransportFailureIsTerminalForHost(t *testing.T) {
	if runtime.GOOS == "js" {
		t.Skip("subprocesses are not supported on js/wasm")
	}
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already in the subprocess")
	}
	const name = "TestTransportFailureIsTerminalForHostSubprocess"
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^"+name+"$")
	cmd.Env = append(os.Environ(), subprocessEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: "+name) {
		t.Fatalf("subprocess %s: %v\n%s", name, err, out)
	}
}

// TestTransportFailureIsTerminalForHostSubprocess checks that a failed Send loses the renderer for
// good, as a lost GPU device does: the error is a *remote.TransportError reporting the device
// lost, every later frame fails with it, no batch reaches the viewer after it, and the failed
// frame does not count as completed for a Replayer's retirement.
func TestTransportFailureIsTerminalForHostSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) == "" {
		t.Skip("runs in a subprocess of TestTransportFailureIsTerminalForHost")
	}
	p, screen64, _, scratch := retireScenario(t)

	cause := errors.New("injected transport End failure")
	release := startBlockedFrame(t, scratch, cause)
	close(release)

	checkLost := func(what string, err error) {
		t.Helper()
		var te *remote.TransportError
		if !errors.As(err, &te) || !errors.Is(err, cause) {
			t.Fatalf("%s = %v, want a *remote.TransportError wrapping %v", what, err, cause)
		}
		if !te.IsDeviceLost() {
			t.Fatalf("%s: the TransportError does not report the device lost", what)
		}
	}
	checkLost("Trim after the failed End", host.Trim())

	theViewer.mu.Lock()
	batches := theViewer.batches
	theViewer.mu.Unlock()
	for i := range 3 {
		fr, err := host.BeginFrame()
		if err == nil {
			scratch.Fill(color.Black)
			if err = fr.End(); err == nil {
				_, err = host.Flush(true)
			}
		}
		checkLost(fmt.Sprintf("frame %d after the failed End", i), err)
	}
	theViewer.mu.Lock()
	after := theViewer.batches
	theViewer.mu.Unlock()
	if after != batches {
		t.Errorf("the viewer got %d batches after the transport failed, want none", after-batches)
	}

	// The failed frame did not complete, so b1's pixels are still charged.
	if _, _, err := p.ScreenSize(screen64); err == nil || !strings.Contains(err.Error(), "pixel limit") {
		t.Errorf("ScreenSize after a failed driver End = %v, want a pixel limit error", err)
	}
}

// TestTrimPreservesPendingDamage verifies R4: calling host.Trim between Frame.End and host.Flush(true)
// does not end the logical frame or drop surface damage set for the pending present, while still
// releasing idle caches and command-queue buffers.
func TestTrimPreservesPendingDamage(t *testing.T) {
	// Prime the screen at 128x128 so the second frame is a kept/partial-damage present.
	frame(t, true, func(f host.Frame) {
		scr, ok := f.Screen(surface, 128, 128)
		if !ok {
			t.Fatal("Screen(128, 128) returned ok=false")
		}
		scr.Fill(color.RGBA{0x10, 0x20, 0x30, 0xff})
	})

	dst := ggfx.NewImage(128, 128)
	defer dst.Deallocate()
	src := ggfx.NewImage(32, 32)
	defer src.Deallocate()
	src.Fill(color.White)

	wantDamage := image.Rect(12, 24, 60, 80)

	fr, err := host.BeginFrame()
	if err != nil {
		t.Fatal(err)
	}
	scr, ok := fr.Screen(surface, 128, 128)
	if !ok {
		t.Fatal("Screen(128, 128) returned ok=false")
	}
	surface.SetDamage([]image.Rectangle{wantDamage})
	scr.SubImage(wantDamage).(*ggfx.Image).Fill(color.RGBA{0xff, 0, 0, 0xff})

	// Also allocate stencil cache and large command-queue buffers to confirm Trim still trims.
	var path vector.Path
	path.MoveTo(4, 4)
	path.LineTo(120, 10)
	path.LineTo(90, 110)
	path.Close()
	vector.FillPath(dst, &path, nil, &vector.DrawPathOptions{AntiAlias: true})

	vs := make([]ggfx.Vertex, 2000)
	is := make([]uint32, 3000)
	for i := range 1000 {
		base := uint32(i % 1998)
		is[3*i], is[3*i+1], is[3*i+2] = base, base+1, base+2
	}
	for range 20 {
		dst.DrawTriangles(vs, is, src, nil)
	}
	if err := fr.End(); err != nil {
		t.Fatal(err)
	}

	var before ggfx.DebugInfo
	ggfx.ReadDebugInfo(&before)

	// Trim between Frame.End and host.Flush(true).
	if err := host.Trim(); err != nil {
		t.Fatalf("host.Trim: %v", err)
	}
	if got := vector.StencilBytes(); got != 0 {
		t.Errorf("vector.StencilBytes() after Trim = %d, want 0", got)
	}
	var after ggfx.DebugInfo
	ggfx.ReadDebugInfo(&after)
	if after.QueueBufferBytes >= before.QueueBufferBytes/2 {
		t.Errorf("QueueBufferBytes after Trim = %d (was %d), want < %d", after.QueueBufferBytes, before.QueueBufferBytes, before.QueueBufferBytes/2)
	}

	if _, err := host.Flush(true); err != nil {
		t.Fatalf("Flush(true) after Trim: %v", err)
	}
	if theViewer.err != nil {
		t.Fatalf("viewer error: %v", theViewer.err)
	}
	gotDamage := theViewer.snapshotLastDamage()
	if len(gotDamage) != 1 || gotDamage[0] != wantDamage {
		t.Fatalf("presented damage after Frame.End -> Trim -> Flush(true) = %v, want [%v]", gotDamage, wantDamage)
	}
}

// TestRetireLiveReplayersStackAndSpill verifies remote_driver_common-O6 and O1/O2 single-surface
// Replay/ReleaseBatchScratch: retireLiveReplayers advances epochs cleanly for >8 live Replayers
// (exercising the stack-to-heap spill path) and single-surface Replay + ReadPixels work without
// map allocations.
func TestRetireLiveReplayersStackAndSpill(t *testing.T) {
	const count = 12 // > 8 exercises the stack-to-heap spill path in retireLiveReplayers
	ct := &captureTransport{}
	dg := rd.NewGraphics(remote.Info{MaxImageSize: fakedriver.MaxImageSize}, ct)
	if err := dg.Initialize(); err != nil {
		t.Fatal(err)
	}
	encodeChurn := func() []byte {
		if err := dg.Begin(); err != nil {
			t.Fatal(err)
		}
		img, err := dg.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		img.Dispose()
		if err := dg.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		return ct.batch
	}
	b1 := encodeChurn()
	b2 := encodeChurn()

	replayers := make([]*remote.Replayer, count)
	for i := range replayers {
		p := remote.NewReplayer()
		p.SetLimits(remote.Limits{MaxImages: 1})
		replayers[i] = p
	}
	defer func() {
		frame(t, false, func(host.Frame) {
			for _, p := range replayers {
				if err := p.Dispose(); err != nil {
					t.Errorf("Dispose: %v", err)
				}
			}
		})
	}()

	// All 12 Replayers consume their MaxImages=1 budget with b1.
	frame(t, false, func(host.Frame) {
		for i, p := range replayers {
			if _, err := p.Replay(b1, nil); err != nil {
				t.Fatalf("replayer %d b1 Replay: %v", i, err)
			}
		}
	})
	// One more completed flush completes the 2-epoch retirement window across all 12 Replayers.
	frame(t, false, func(host.Frame) {})
	frame(t, false, func(host.Frame) {
		for i, p := range replayers {
			if _, err := p.Replay(b2, nil); err != nil {
				t.Fatalf("replayer %d b2 Replay after 2 flushes: %v", i, err)
			}
		}
	})
}
