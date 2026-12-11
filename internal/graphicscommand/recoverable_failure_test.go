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

package graphicscommand

import (
	"errors"
	"image"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// offsetDriver is a faultDriver that records the offsets the draws are given, and draws
// instanced quads when instanced is true.
type offsetDriver struct {
	*faultDriver
	instanced bool

	mu sync.Mutex
	// draws are the draws in the order the driver got them: "t" for triangles at an index offset,
	// "q" for instanced quads at a quad offset.
	draws []offsetDraw
	// quadInstancesErr, when set, is returned once by SetQuadInstances.
	quadInstancesErr error
}

type offsetDraw struct {
	kind   string
	dst    int
	offset int
}

func newOffsetDriver(d *faultDriver, instanced bool) *offsetDriver {
	return &offsetDriver{faultDriver: d, instanced: instanced}
}

func (d *offsetDriver) Capabilities() graphicsdriver.DriverCapabilities {
	c := d.faultDriver.Capabilities()
	c.SupportsInstancedQuads = d.instanced
	return c
}

func (d *offsetDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, sh graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	err := d.faultDriver.DrawTriangles(dst, srcs, sh, dstRegions, indexOffset, blend, renderState, uniforms, versions)
	if err == nil {
		d.mu.Lock()
		d.draws = append(d.draws, offsetDraw{kind: "t", dst: dst.(*faultImage).id, offset: indexOffset})
		d.mu.Unlock()
	}
	return err
}

func (d *offsetDriver) SetQuadInstances(quads []graphics.QuadInstance) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.quadInstancesErr; err != nil {
		d.quadInstancesErr = nil
		return err
	}
	return nil
}

func (d *offsetDriver) DrawQuads(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.QuadDstRegion, quadOffset int, blend graphicsdriver.Blend, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	d.mu.Lock()
	d.draws = append(d.draws, offsetDraw{kind: "q", dst: dst.(*faultImage).id, offset: quadOffset})
	d.mu.Unlock()
	return nil
}

func (d *offsetDriver) takeDraws() []offsetDraw {
	d.mu.Lock()
	defer d.mu.Unlock()
	ds := d.draws
	d.draws = nil
	return ds
}

var _ graphicsdriver.InstancedQuadDrawer = (*offsetDriver)(nil)

func driverImageID(t *testing.T, img *Image) int {
	t.Helper()
	fi, ok := img.image.(*faultImage)
	if !ok {
		t.Fatalf("image %d has no live fault image (state %v)", img.id, img.state)
	}
	return fi.id
}

// drawQuad draws a 4x4 quad from sr of src (or none) to dst with sh.
func drawQuad(dst, src *Image, sr image.Rectangle, sh *Shader) {
	dst.DrawTriangles([graphics.ShaderSrcImageCount]*Image{src}, makeSimpleQuadVertices(4, 4), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, 4, 4), [graphics.ShaderSrcImageCount]image.Rectangle{sr}, sh, nil)
}

// copyQuad is drawQuad for a copy the caller relies on, as an atlas move is.
func copyQuad(dst, src *Image, sr image.Rectangle, sh *Shader) {
	dst.DrawTrianglesOrInvalidate([graphics.ShaderSrcImageCount]*Image{src}, makeSimpleQuadVertices(4, 4), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, 4, 4), [graphics.ShaderSrcImageCount]image.Rectangle{sr}, sh, nil)
}

// rejectedShader returns a shader whose creation the driver rejected, after a flush.
func rejectedShader(t *testing.T, drv *faultDriver) *Shader {
	t.Helper()
	rejected := errors.New("rejected shader")
	drv.setHooks(faultHooks{NewShader: func(*graphicsdriver.ShaderDescriptor) error { return rejected }})
	bad := NewShader(faultHarnessShaderIR(), "bad")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, rejected) {
		t.Fatalf("flush creating a rejected shader = %v, want %v", err, rejected)
	}
	drv.setHooks(faultHooks{})
	if !bad.IsFailed() {
		t.Fatal("rejected shader is not failed")
	}
	return bad
}

// One rejected creation fails only its own proxy: a creation queued after it in the same batch,
// and every later batch, are unaffected, and a later draw with the failed shader is skipped
// alone, with the batch going on (§0.1).
func TestRecoverableFailureDoesNotCascade(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver
	dst := NewImage(4, 4, nil, "dst")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	// Frame N: a shader is rejected; an image queued after it must still be created.
	rejected := errors.New("rejected shader")
	drv.setHooks(faultHooks{NewShader: func(*graphicsdriver.ShaderDescriptor) error { return rejected }})
	bad := NewShader(faultHarnessShaderIR(), "bad")
	other := NewImage(4, 4, nil, "other")
	var cbAborted atomic.Bool
	var cbRan atomic.Bool
	EnqueueCallback(func(aborted bool) { cbRan.Store(true); cbAborted.Store(aborted) })
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, rejected) {
		t.Fatalf("frame N: err = %v, want %v", err, rejected)
	}
	drv.setHooks(faultHooks{})
	if bad.state != proxyFailed || !bad.IsFailed() {
		t.Errorf("frame N: rejected shader state = %v, IsFailed = %v, want proxyFailed, true", bad.state, bad.IsFailed())
	}
	if other.state != proxyLive || other.IsInvalidated() {
		t.Errorf("frame N: image created after the rejected shader: state = %v, want proxyLive", other.state)
	}
	if !cbRan.Load() || cbAborted.Load() {
		t.Errorf("frame N: callback ran = %v aborted = %v, want true, false: a command's error does not fail the batch", cbRan.Load(), cbAborted.Load())
	}

	// Frame N+1: a draw with the failed shader, then unrelated creations and a draw.
	drawsBefore := drv.drawTrianglesCalls.Load()
	drawQuad(dst, nil, image.Rectangle{}, bad)
	other2 := NewImage(4, 4, nil, "other2")
	good := NewShader(faultHarnessShaderIR(), "good")
	drawQuad(other2, nil, image.Rectangle{}, good)
	err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate)
	if !errors.Is(err, ErrInvalidProxyState) {
		t.Fatalf("frame N+1: err = %v, want %v", err, ErrInvalidProxyState)
	}
	if other2.state != proxyLive || good.state != proxyLive {
		t.Errorf("frame N+1: other2 = %v, good = %v, want both proxyLive", other2.state, good.state)
	}
	if got := drv.drawTrianglesCalls.Load() - drawsBefore; got != 1 {
		t.Errorf("frame N+1: driver draws = %d, want 1 (the failed shader's draw skipped, the next one run)", got)
	}
	// A plain draw that is skipped does not invalidate its destination.
	if dst.state != proxyLive || dst.IsInvalidated() {
		t.Errorf("frame N+1: destination of a skipped plain draw: state = %v, want proxyLive", dst.state)
	}

	// Frame N+2: without the failed shader, nothing fails.
	drawQuad(dst, nil, image.Rectangle{}, good)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("frame N+2: err = %v, want nil", err)
	}
}

// A failed command in the middle of a batch must not drop the commands after it: an atlas move
// (copy, then dispose of the old page) queued after it must copy before the old page is disposed,
// at the index offset it would have had had the failed draw run.
func TestMidBatchFailureKeepsAtlasMoves(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := newOffsetDriver(h.driver, false)
	oldPage := NewImage(4, 4, nil, "oldPage")
	other := NewImage(4, 4, nil, "other")
	target := NewImage(8, 8, nil, "target")
	good := NewShader(faultHarnessShaderIR(), "good")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	bad := rejectedShader(t, h.driver)
	oldID, targetID := driverImageID(t, oldPage), driverImageID(t, target)
	drv.takeDraws()
	h.driver.clearEvents()

	drawQuad(other, nil, image.Rectangle{}, bad)            // a failing app draw: 6 indices
	copyQuad(target, oldPage, image.Rect(0, 0, 4, 4), good) // the atlas move's copy
	oldPage.Dispose()                                       // the old page's release
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Fatalf("batch with a failing draw: err = %v, want %v", err, ErrInvalidProxyState)
	}

	draws := drv.takeDraws()
	if want := []offsetDraw{{kind: "t", dst: targetID, offset: 6}}; !slices.Equal(draws, want) {
		t.Errorf("driver draws = %v, want %v (the copy, at the offset past the skipped draw)", draws, want)
	}
	copyAt, disposeAt := -1, -1
	for k, ev := range h.driver.eventsSnapshot() {
		switch {
		case ev.Op == "DrawTriangles" && ev.ImageID == targetID && ev.Err == nil:
			copyAt = k
		case ev.Op == "DisposeImage" && ev.ImageID == oldID:
			disposeAt = k
		}
	}
	if copyAt < 0 || disposeAt < 0 || copyAt > disposeAt {
		t.Errorf("copy at event %d, old page disposed at event %d: want the copy first", copyAt, disposeAt)
	}
	if target.state != proxyLive || target.IsInvalidated() {
		t.Errorf("move target: state = %v, invalidated = %v, want live", target.state, target.IsInvalidated())
	}
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("next flush: %v", err)
	}
}

// A copy the caller relies on that cannot run invalidates its destination instead of leaving it
// looking valid without the copied pixels; the rest of the batch still runs.
func TestSkippedCopyInvalidatesDestination(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver
	src := NewImage(4, 4, nil, "src")
	target := NewImage(8, 8, nil, "target")
	bystander := NewImage(8, 8, nil, "bystander")
	good := NewShader(faultHarnessShaderIR(), "good")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	bad := rejectedShader(t, drv)
	live := drv.liveImages.Load()

	copyQuad(target, src, image.Rect(0, 0, 4, 4), bad)
	copyQuad(bystander, src, image.Rect(0, 0, 4, 4), good)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Fatalf("err = %v, want %v", err, ErrInvalidProxyState)
	}
	if !target.IsInvalidated() || target.state != proxyFailed {
		t.Errorf("destination of a lost copy: state = %v, invalidated = %v, want proxyFailed, true", target.state, target.IsInvalidated())
	}
	if got := drv.liveImages.Load(); got != live-1 {
		t.Errorf("live driver images = %d, want %d (the invalidated image's released)", got, live-1)
	}
	if bystander.state != proxyLive || src.state != proxyLive {
		t.Errorf("bystander = %v, src = %v, want both proxyLive", bystander.state, src.state)
	}

	// The invalidated image errors on access; disposing it is a no-op.
	drawQuad(target, nil, image.Rectangle{}, good)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Fatalf("draw to an invalidated image: err = %v, want %v", err, ErrInvalidProxyState)
	}
	target.Dispose()
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("disposing an invalidated image: %v", err)
	}
}

// Skipped draws keep the offsets of the draws after them in a merged buffer, for both index and
// instanced quad offsets, and a buffer the driver does not take skips only the draws that read it.
func TestSkippedDrawsKeepOffsets(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := newOffsetDriver(h.driver, true)
	a := NewImage(8, 8, nil, "a")
	b := NewImage(8, 8, nil, "b")
	good := NewShader(faultHarnessShaderIR(), "good")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	bad := rejectedShader(t, h.driver)
	bID := driverImageID(t, b)
	drv.takeDraws()

	quads := func(n int) []graphics.QuadInstance { return make([]graphics.QuadInstance, n) }
	drawQuads := func(dst *Image, n int, sh *Shader) {
		dst.DrawQuads([graphics.ShaderSrcImageCount]*Image{}, quads(n), graphicsdriver.BlendSourceOver, image.Rect(0, 0, 8, 8), [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
	}

	drawQuads(a, 3, bad)
	drawQuad(a, nil, image.Rectangle{}, bad)
	drawQuads(b, 2, good)
	drawQuad(b, nil, image.Rectangle{}, good)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidProxyState) {
		t.Fatalf("err = %v, want %v", err, ErrInvalidProxyState)
	}
	if got, want := drv.takeDraws(), []offsetDraw{{kind: "q", dst: bID, offset: 3}, {kind: "t", dst: bID, offset: 6}}; !slices.Equal(got, want) {
		t.Errorf("draws = %v, want %v", got, want)
	}

	// The quad instances are rejected: the quads are skipped, the triangles and the other
	// commands still run, and the batch commits its callbacks.
	quadsErr := errors.New("quad instances rejected")
	drv.mu.Lock()
	drv.quadInstancesErr = quadsErr
	drv.mu.Unlock()
	drawQuads(a, 2, good)
	drawQuad(b, nil, image.Rectangle{}, good)
	var aborted, ran atomic.Bool
	EnqueueCallback(func(ab bool) { ran.Store(true); aborted.Store(ab) })
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, quadsErr) {
		t.Fatalf("err = %v, want %v", err, quadsErr)
	}
	if got, want := drv.takeDraws(), []offsetDraw{{kind: "t", dst: bID, offset: 0}}; !slices.Equal(got, want) {
		t.Errorf("draws after rejected quad instances = %v, want %v", got, want)
	}
	if !ran.Load() || aborted.Load() {
		t.Errorf("callback ran = %v aborted = %v, want true, false", ran.Load(), aborted.Load())
	}
	if a.state != proxyLive {
		t.Errorf("destination of skipped plain quads: state = %v, want proxyLive", a.state)
	}

	// The vertices are rejected: the triangles are skipped, the quads still drawn.
	verticesErr := errors.New("vertices rejected")
	var once atomic.Bool
	h.driver.setHooks(faultHooks{SetVertices: func([]float32, []uint32) error {
		if once.CompareAndSwap(false, true) {
			return verticesErr
		}
		return nil
	}})
	drawQuad(a, nil, image.Rectangle{}, good)
	drawQuads(b, 4, good)
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); !errors.Is(err, verticesErr) {
		t.Fatalf("err = %v, want %v", err, verticesErr)
	}
	if got, want := drv.takeDraws(), []offsetDraw{{kind: "q", dst: bID, offset: 0}}; !slices.Equal(got, want) {
		t.Errorf("draws after rejected vertices = %v, want %v", got, want)
	}
}

// batchRolledBackError is a driver error telling that the driver discarded its whole batch.
type batchRolledBackError struct{}

func (batchRolledBackError) Error() string         { return "batch rolled back" }
func (batchRolledBackError) BatchRolledBack() bool { return true }

// A transactional driver that rolls back a whole batch loses every write and copy in it, not only
// the creations: their destinations are invalidated rather than left looking valid. A plain draw
// only misses from its destination.
func TestRolledBackBatchInvalidatesWrittenImages(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hooks func(endErr error) faultHooks
		// tail queues the command after the batch's content whose failure reports the rollback,
		// if the rollback is not reported by End.
		tail func(dst *Image)
	}{
		{
			name: "End",
			hooks: func(endErr error) faultHooks {
				return faultHooks{End: func(graphicsdriver.FlushMode) error { return endErr }}
			},
		},
		{
			name: "mid-flush submission",
			hooks: func(error) faultHooks {
				return faultHooks{WritePixels: func(img *faultImage, _ []graphicsdriver.PixelsArgs) error {
					if img.width == 2 {
						return batchRolledBackError{}
					}
					return nil
				}}
			},
			tail: func(dst *Image) {
				dst.WritePixels(nil, makeFilledManagedBytes(4*2*2, 3), image.Rect(0, 0, 2, 2))
				dst.flushBufferedWritePixels()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFaultHarness(t, false)
			drv := h.driver
			written := NewImage(4, 4, nil, "written")
			page := NewImage(8, 8, nil, "page")
			appTarget := NewImage(8, 8, nil, "app")
			trigger := NewImage(2, 2, nil, "trigger")
			sh := NewShader(faultHarnessShaderIR(), "sh")
			if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
				t.Fatal(err)
			}

			endErr := errors.New("batch rolled back at End")
			drv.setHooks(tc.hooks(endErr))
			written.WritePixels(drv, makeFilledManagedBytes(4*4*4, 1), image.Rect(0, 0, 4, 4))
			copyQuad(page, written, image.Rect(0, 0, 4, 4), sh)
			drawQuad(appTarget, nil, image.Rectangle{}, sh)
			if tc.tail != nil {
				tc.tail(trigger)
			}
			if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err == nil {
				t.Fatal("flush of a rolled-back batch succeeded")
			}
			drv.setHooks(faultHooks{})
			if !written.IsInvalidated() {
				t.Error("image written in the rolled-back batch is not invalidated")
			}
			if !page.IsInvalidated() {
				t.Error("destination of a copy in the rolled-back batch is not invalidated")
			}
			if appTarget.IsInvalidated() || appTarget.state != proxyLive {
				t.Errorf("destination of a plain draw: state = %v, want proxyLive", appTarget.state)
			}
		})
	}
}

// A per-command error in an asynchronous flush does not keep a later ReadPixels from reading: only
// a batch that failed as a whole does. The error is still reported.
func TestCommandErrorDoesNotSkipLaterReadPixels(t *testing.T) {
	h := newFaultHarness(t, true)
	drv := h.driver
	img := NewImage(4, 4, nil, "img")
	dst := NewImage(4, 4, nil, "dst")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	bad := rejectedShader(t, drv)

	drawQuad(dst, nil, image.Rectangle{}, bad)
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil && !errors.Is(err, ErrInvalidProxyState) {
		t.Fatalf("async flush: %v", err)
	}
	Sync()
	reads := drv.readPixelsCalls.Load()
	buf := make([]byte, 4*4*4)
	err := img.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: buf, Region: image.Rect(0, 0, 4, 4)}})
	if err != nil && !errors.Is(err, ErrInvalidProxyState) {
		t.Fatalf("ReadPixels: %v", err)
	}
	if got := drv.readPixelsCalls.Load() - reads; got != 1 {
		t.Errorf("driver reads = %d, want 1", got)
	}
}

// A buffered write must not be hoisted ahead of an earlier draw whose shader may read it: a
// shader that is not region-bounded may read its sources anywhere (src0_unsafe_at), while the
// built-in, region-bounded ones keep the fast path.
func TestBufferedWriteNotHoistedOverUnsafeRead(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newShader func() *Shader
		// joined reports whether the second write may join the first, ahead of the draw.
		joined bool
	}{
		{name: "user", newShader: func() *Shader { return NewShader(faultHarnessShaderIR(), "glow") }, joined: false},
		{name: "region-bounded", newShader: func() *Shader { return NewRegionBoundedShader(faultHarnessShaderIR(), "nearest") }, joined: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFaultHarness(t, false)
			drv := h.driver
			big := NewImage(64, 64, nil, "big")
			dst := NewImage(16, 16, nil, "dst")
			sh := tc.newShader()
			if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
				t.Fatal(err)
			}
			big.WritePixels(drv, makeFilledManagedBytes(4*4*4, 1), image.Rect(0, 0, 4, 4))
			drawQuad(dst, big, image.Rect(0, 0, 4, 4), sh)
			// Far outside the read region and its filter margin.
			big.WritePixels(drv, makeFilledManagedBytes(4*4*4, 2), image.Rect(6, 0, 10, 4))
			big.flushBufferedWritePixels()

			var kinds []string
			for _, c := range theCommandQueueManager.current.commands {
				switch c.(type) {
				case *writePixelsCommand:
					kinds = append(kinds, "write")
				case *drawTrianglesCommand:
					kinds = append(kinds, "draw")
				}
			}
			want := []string{"write", "draw", "write"}
			if tc.joined {
				want = []string{"write", "draw"}
			}
			if !slices.Equal(kinds, want) {
				t.Errorf("queued commands = %v, want %v", kinds, want)
			}
			if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A ReadPixels runs inside the flush that carries the commands queued before it. If the driver
// submits those commands first and has to roll that submission back, the images they wrote must
// be invalidated, as for a rollback reported by End or by a command.
func TestReadPixelsRollbackInvalidatesWrittenImages(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver
	written := NewImage(4, 4, nil, "written")
	page := NewImage(8, 8, nil, "page")
	src := NewImage(2, 2, nil, "src")
	sh := NewShader(faultHarnessShaderIR(), "sh")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	drv.setHooks(faultHooks{ReadPixels: func(*faultImage, []graphicsdriver.PixelsArgs) error {
		return batchRolledBackError{}
	}})
	written.WritePixels(drv, makeFilledManagedBytes(4*4*4, 1), image.Rect(0, 0, 4, 4))
	copyQuad(page, written, image.Rect(0, 0, 4, 4), sh)
	buf := make([]byte, 2*2*4)
	if err := src.ReadPixels(drv, []graphicsdriver.PixelsArgs{{Pixels: buf, Region: image.Rect(0, 0, 2, 2)}}); err == nil {
		t.Fatal("ReadPixels whose submission was rolled back succeeded")
	}
	drv.setHooks(faultHooks{})
	if !written.IsInvalidated() {
		t.Error("image written before the rolled-back ReadPixels is not invalidated")
	}
	if !page.IsInvalidated() {
		t.Error("destination of a copy before the rolled-back ReadPixels is not invalidated")
	}
}
