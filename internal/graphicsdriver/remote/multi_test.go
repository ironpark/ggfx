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

package remote

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"math"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/remote/fakedriver"
	"github.com/ironpark/ggfx/internal/shader"
)

// TestMultiSurfaceUniformRetargetingAndSelectivePresent verifies that drawing two differently
// sized surfaces in one batch assigns distinct driver internal uniform versions (avoiding
// projection aliasing), that a subsequent draw to only one surface omits the idle sibling from
// the trailer and presents, and that single-surface wrappers return ErrMultiSurface.
func TestMultiSurfaceUniformRetargetingAndSelectivePresent(t *testing.T) {
	rec := &recorder{}
	g := NewGraphics(testInfo, rec)

	s1, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 1})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 2})
	if err != nil {
		t.Fatal(err)
	}
	sc1, err := s1.NewScreenImage(800, 600)
	if err != nil {
		t.Fatal(err)
	}
	sc2, err := s2.NewScreenImage(300, 200)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := shader.Compile([]byte(userShader), graphics.ShaderSrcImageCount)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	vs, is := quads(1)
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	// Draw both surfaces with identical app UniformVersions (1, 1): Replayer must assign distinct
	// driver internal versions because surface 1 (800x600) and surface 2 (300x200) retarget to
	// different projection matrices.
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	if err := g.DrawTriangles(sc1, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 100, 100), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 800, 600, 1), graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc2, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 50, 50), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 300, 200, 1), graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	s1.(*Surface).SetDamage([]image.Rectangle{image.Rect(0, 0, 100, 100)})
	s2.(*Surface).SetDamage([]image.Rectangle{image.Rect(0, 0, 50, 50)})
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}

	// Frame 2: draw ONLY to surface 2; surface 1 stays idle.
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc2, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(10, 10, 20, 20), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 300, 200, 1), graphicsdriver.UniformVersions{Internal: 2, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}

	if len(rec.batches) != 2 {
		t.Fatalf("got %d batches, want 2", len(rec.batches))
	}

	// Single-surface helpers must reject a 2-surface batch with ErrMultiSurface.
	if _, err := ParseHeader(rec.batches[0]); !errors.Is(err, ErrMultiSurface) {
		t.Fatalf("ParseHeader on 2-surface batch = %v, want ErrMultiSurface", err)
	}

	drv := &versionCaptureDriver{Graphics: fakedriver.New()}
	r := NewReplayer()
	defer r.Dispose()

	if _, _, err := r.ScreenSize(rec.batches[0], drv.MaxImageSize()); !errors.Is(err, ErrMultiSurface) {
		t.Fatalf("ScreenSize on 2-surface batch = %v, want ErrMultiSurface", err)
	}
	if _, err := r.Replay(drv, rec.batches[0], nil); !errors.Is(err, ErrMultiSurface) {
		t.Fatalf("Replay on 2-surface batch = %v, want ErrMultiSurface", err)
	}

	screens1, err := r.ScreenSizes(rec.batches[0], drv.MaxImageSize())
	if err != nil {
		t.Fatal(err)
	}
	if len(screens1) != 2 || screens1[0].SurfaceID != 1 || screens1[0].Width != 800 || screens1[0].Height != 600 ||
		screens1[1].SurfaceID != 2 || screens1[1].Width != 300 || screens1[1].Height != 200 {
		t.Fatalf("batch 0 ScreenSizes = %+v, want [1:800x600, 2:300x200]", screens1)
	}
	t1 := newTargetForSize(drv.Graphics, 800, 600)
	t2 := newTargetForSize(drv.Graphics, 300, 200)
	defer t1.Image.Dispose()
	defer t2.Image.Dispose()

	res1, err := r.ReplayMulti(drv, rec.batches[0], map[uint32]*Target{1: t1, 2: t2})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Draws != 2 || len(res1.Presents) != 2 {
		t.Fatalf("batch 0 MultiResult = %+v, want 2 draws and 2 presents", res1)
	}
	if len(drv.seen) != 2 {
		t.Fatalf("driver saw %d draws, want 2", len(drv.seen))
	}
	if drv.seen[0].Internal == drv.seen[1].Internal {
		t.Errorf("surface 1 (800x600) and surface 2 (300x200) aliased internal uniform version %d", drv.seen[0].Internal)
	}
	if !slices.Equal(res1.Presents[0].Damage, []image.Rectangle{image.Rect(0, 0, 100, 100)}) ||
		!slices.Equal(res1.Presents[1].Damage, []image.Rectangle{image.Rect(0, 0, 50, 50)}) {
		t.Errorf("unexpected presents damage: %+v", res1.Presents)
	}

	// Batch 1 only touches surface 2: ScreenSizes must omit idle surface 1 and ReplayMulti must
	// succeed with ONLY surface 2's target supplied.
	screens2, err := r.ScreenSizes(rec.batches[1], drv.MaxImageSize())
	if err != nil {
		t.Fatal(err)
	}
	if len(screens2) != 1 || screens2[0].SurfaceID != 2 {
		t.Fatalf("batch 1 ScreenSizes = %+v, want only surface 2", screens2)
	}
	res2, err := r.ReplayMulti(drv, rec.batches[1], map[uint32]*Target{2: t2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Presents) != 1 || res2.Presents[0].SurfaceID != 2 || res2.Presents[0].Damage != nil {
		t.Fatalf("batch 1 Presents = %+v, want surface 2 full damage", res2.Presents)
	}
}

// TestMultiSurfaceDrawThenResizeAndDisposeSplit verifies:
//   - Drawing to a surface then resizing it within the same frame splits the batch so each
//     batch's trailer matches its draws 1:1.
//   - Drawing to a surface then disposing it splits and ships opDisposeSurface, returning the
//     disposed surface ID in MultiResult.Disposed and releasing its MaxPixels charge.
//   - Disposing a surface before its first NewScreenImage emits no opDisposeSurface.
func TestMultiSurfaceDrawThenResizeAndDisposeSplit(t *testing.T) {
	rec := &recorder{}
	g := NewGraphics(testInfo, rec)

	s1, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 1})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 2})
	if err != nil {
		t.Fatal(err)
	}
	// Surface 3 created and immediately disposed before any NewScreenImage -> must NOT emit
	// opDisposeSurface (otherwise Replayer would error with "no surface 3").
	s3, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 3})
	if err != nil {
		t.Fatal(err)
	}
	s3.Dispose()

	sc1, err := s1.NewScreenImage(32, 32)
	if err != nil {
		t.Fatal(err)
	}
	sc2, err := s2.NewScreenImage(32, 32)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := shader.Compile([]byte(userShader), graphics.ShaderSrcImageCount)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	vs, is := quads(1)
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image

	// Draw to s1 and s2, then resize s2 mid-batch (dispose old sc2 + NewScreenImage(64, 64))
	// and draw to resized s2 before End.
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc1, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 32, 32, 1), graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc2, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 32, 32, 1), graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	sc2.Dispose()
	sc2Big, err := s2.NewScreenImage(64, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc2Big, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 32, 32), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 64, 64, 1), graphicsdriver.UniformVersions{Internal: 2, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}

	// Now draw to s2Big and immediately dispose s2 before End(FlushModeEndFrame).
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc2Big, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 64, 64, 1), graphicsdriver.UniformVersions{Internal: 3, User: 1}); err != nil {
		t.Fatal(err)
	}
	sc2Big.Dispose()
	s2.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	// Replay every emitted batch dynamically using ScreenSizes.
	fake := fakedriver.New()
	r := NewReplayer()
	defer r.Dispose()
	targets := map[uint32]*Target{}
	defer func() {
		for _, tgt := range targets {
			tgt.Image.Dispose()
		}
	}()
	var allDisposed []uint32
	for idx, b := range rec.batches {
		screens, err := r.ScreenSizes(b, fake.MaxImageSize())
		if err != nil {
			t.Fatalf("batch %d ScreenSizes: %v", idx, err)
		}
		batchTargets := make(map[uint32]*Target, len(screens))
		for _, sd := range screens {
			tgt := targets[sd.SurfaceID]
			if tgt == nil || tgt.Width != sd.Width || tgt.Height != sd.Height {
				if tgt != nil {
					tgt.Image.Dispose()
				}
				tgt = newTargetForSize(fake, sd.Width, sd.Height)
				targets[sd.SurfaceID] = tgt
			}
			batchTargets[sd.SurfaceID] = tgt
		}
		res, err := r.ReplayMulti(fake, b, batchTargets)
		if err != nil {
			t.Fatalf("batch %d ReplayMulti: %v", idx, err)
		}
		allDisposed = append(allDisposed, res.Disposed...)
	}
	if !slices.Equal(allDisposed, []uint32{2}) {
		t.Errorf("Disposed surfaces = %v, want [2]", allDisposed)
	}
	// Verify surface 1 is still charged and surface 2's pixels were released.
	if r.totalScreenPixels != int64(targets[1].InternalWidth*targets[1].InternalHeight) {
		t.Errorf("totalScreenPixels = %d, want surface 1 alone (%d)",
			r.totalScreenPixels, targets[1].InternalWidth*targets[1].InternalHeight)
	}
}

// TestMultiSurfaceMaxPixelsAndTrailerValidation checks multi-surface MaxPixels enforcement,
// ReadPixelsMulti on a secondary screen, and rejection of malformed v2 trailers/opcodes.
func TestMultiSurfaceMaxPixelsAndTrailerValidation(t *testing.T) {
	fake := fakedriver.New()
	r := NewReplayer()
	defer r.Dispose()
	// 32x32 unmanaged target has 48x48 = 2304 backing pixels; allow two 32x32 screens (4608 px)
	// but not three.
	r.SetLimits(Limits{MaxPixels: 2 * 48 * 48})

	var b1 enc
	b1.startBatch()
	b1.u8(opNewScreenImage)
	b1.u32(1)
	b1.u32(1)
	b1.u32(32)
	b1.u32(32)
	b1.u8(opNewScreenImage)
	b1.u32(2)
	b1.u32(2)
	b1.u32(32)
	b1.u32(32)
	b1.finishBatch(
		ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 32, Height: 32},
		ScreenDesc{SurfaceID: 2, ScreenID: 2, Width: 32, Height: 32},
	)
	t1 := newTargetForSize(fake, 32, 32)
	t2 := newTargetForSize(fake, 32, 32)
	defer t1.Image.Dispose()
	defer t2.Image.Dispose()
	if _, err := r.ReplayMulti(fake, b1.b, map[uint32]*Target{1: t1, 2: t2}); err != nil {
		t.Fatalf("2 surfaces within MaxPixels failed: %v", err)
	}

	// ReadPixelsMulti on surface 2's screen image must read from t2.
	wantPx := []byte{10, 20, 30, 255}
	if err := t2.Image.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: wantPx, Region: image.Rect(5, 6, 6, 7)}}); err != nil {
		t.Fatal(err)
	}
	gotPx := make([]byte, 4)
	if err := r.ReadPixelsMulti(2, []image.Rectangle{image.Rect(5, 6, 6, 7)}, [][]byte{gotPx}, map[uint32]*Target{2: t2}); err != nil {
		t.Fatalf("ReadPixelsMulti on surface 2 failed: %v", err)
	}
	if !bytes.Equal(gotPx, wantPx) {
		t.Errorf("ReadPixelsMulti got %v, want %v", gotPx, wantPx)
	}

	// Adding a 3rd 32x32 surface while 1 and 2 are active must fail both ScreenSizes and ReplayMulti.
	var b3 enc
	b3.startBatch()
	b3.u8(opNewScreenImage)
	b3.u32(3)
	b3.u32(3)
	b3.u32(32)
	b3.u32(32)
	b3.finishBatch(ScreenDesc{SurfaceID: 3, ScreenID: 3, Width: 32, Height: 32})
	if _, err := r.ScreenSizes(b3.b, fake.MaxImageSize()); err == nil {
		t.Fatal("ScreenSizes accepted 3rd surface exceeding MaxPixels")
	}
	t3 := newTargetForSize(fake, 32, 32)
	defer t3.Image.Dispose()
	if _, err := r.ReplayMulti(fake, b3.b, map[uint32]*Target{3: t3}); err == nil {
		t.Fatal("ReplayMulti accepted 3rd surface exceeding MaxPixels")
	}

	// Disposing surface 2 frees its pixel budget so surface 3 now fits.
	var dispose2 enc
	dispose2.startBatch()
	dispose2.u8(opDisposeImage)
	dispose2.u32(2)
	dispose2.u8(opDisposeSurface)
	dispose2.u32(2)
	dispose2.finishBatch()
	resD, err := r.ReplayMulti(fake, dispose2.b, nil)
	if err != nil {
		t.Fatalf("dispose surface 2 failed: %v", err)
	}
	if !slices.Equal(resD.Disposed, []uint32{2}) {
		t.Fatalf("Disposed = %v, want [2]", resD.Disposed)
	}
	if _, err := r.ScreenSizes(b3.b, fake.MaxImageSize()); err != nil {
		t.Fatalf("ScreenSizes for surface 3 after disposing surface 2 failed: %v", err)
	}
	if _, err := r.ReplayMulti(fake, b3.b, map[uint32]*Target{3: t3}); err != nil {
		t.Fatalf("ReplayMulti for surface 3 after disposing surface 2 failed: %v", err)
	}

	// Malformed trailers and opcodes must be rejected.
	t.Run("RejectsMalformed", func(t *testing.T) {
		var unsorted enc
		unsorted.startBatch()
		unsorted.finishBatch(
			ScreenDesc{SurfaceID: 2, ScreenID: 2, Width: 16, Height: 16},
			ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 16, Height: 16},
		)
		if _, err := ParseBatch(unsorted.b); err == nil {
			t.Error("ParseBatch accepted unsorted trailer surface IDs")
		}

		var dupSurf enc
		dupSurf.startBatch()
		dupSurf.finishBatch(
			ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 16, Height: 16},
			ScreenDesc{SurfaceID: 1, ScreenID: 2, Width: 16, Height: 16},
		)
		if _, err := ParseBatch(dupSurf.b); err == nil {
			t.Error("ParseBatch accepted duplicate trailer surface IDs")
		}

		var zeroSurf enc
		zeroSurf.startBatch()
		zeroSurf.finishBatch(ScreenDesc{SurfaceID: 0, ScreenID: 1, Width: 16, Height: 16})
		if _, err := ParseBatch(zeroSurf.b); err == nil {
			t.Error("ParseBatch accepted SurfaceID 0 in trailer")
		}

		var dupNewScreen enc
		dupNewScreen.startBatch()
		dupNewScreen.u8(opNewScreenImage)
		dupNewScreen.u32(1)
		dupNewScreen.u32(10)
		dupNewScreen.u32(16)
		dupNewScreen.u32(16)
		dupNewScreen.u8(opNewScreenImage)
		dupNewScreen.u32(1)
		dupNewScreen.u32(11)
		dupNewScreen.u32(16)
		dupNewScreen.u32(16)
		dupNewScreen.finishBatch(ScreenDesc{SurfaceID: 1, ScreenID: 11, Width: 16, Height: 16})
		r2 := NewReplayer()
		t16 := newTargetForSize(fake, 16, 16)
		defer t16.Image.Dispose()
		if _, err := r2.ReplayMulti(fake, dupNewScreen.b, map[uint32]*Target{1: t16}); err == nil {
			t.Error("ReplayMulti accepted duplicate opNewScreenImage for same surface in one batch")
		}
		r2.Dispose()

		// Overflow screen dimensions in trailer.
		var overflow enc
		overflow.startBatch()
		overflow.finishBatch(ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: math.MaxInt32, Height: math.MaxInt32})
		r3 := NewReplayer()
		if _, err := r3.ScreenSizes(overflow.b, 0); err == nil {
			t.Error("ScreenSizes accepted MaxInt32xMaxInt32")
		}

		// Duplicate ScreenID across distinct surfaces in trailer.
		var dupScreen enc
		dupScreen.startBatch()
		dupScreen.finishBatch(
			ScreenDesc{SurfaceID: 1, ScreenID: 5, Width: 16, Height: 16},
			ScreenDesc{SurfaceID: 2, ScreenID: 5, Width: 16, Height: 16},
		)
		if _, err := ParseBatch(dupScreen.b); err == nil {
			t.Error("ParseBatch accepted duplicate ScreenID across distinct surfaces")
		}
	})
}

// trailerBatch returns an empty batch whose trailer lists n surfaces 1..n, with screen ids
// screenID(i) for surface i+1.
func trailerBatch(n int, screenID func(i int) uint32) []byte {
	screens := make([]ScreenDesc, n)
	for i := range screens {
		screens[i] = ScreenDesc{SurfaceID: uint32(i + 1), ScreenID: screenID(i), Width: 16, Height: 16}
	}
	var e enc
	e.startBatch()
	e.finishBatch(screens...)
	return e.b
}

// TestParseBatchTrailerBounds checks that a trailer is at most MaxSurfaces entries, and that a
// duplicate screen id is caught wherever it is in a full trailer. A hostile 80,000-entry trailer
// (1.28 MB) took ParseBatch about a second with a pairwise duplicate check, under the Replayer's
// lock, three times a replay.
func TestParseBatchTrailerBounds(t *testing.T) {
	distinct := func(i int) uint32 { return uint32(i + 1) }

	b, err := ParseBatch(trailerBatch(MaxSurfaces, distinct))
	if err != nil {
		t.Fatalf("ParseBatch of a full trailer of %d surfaces: %v", MaxSurfaces, err)
	}
	if got := len(b.Screens()); got != MaxSurfaces {
		t.Fatalf("ParseBatch returned %d screens, want %d", got, MaxSurfaces)
	}

	for _, n := range []int{MaxSurfaces + 1, 80_000} {
		if _, err := ParseBatch(trailerBatch(n, distinct)); err == nil {
			t.Errorf("ParseBatch accepted a trailer of %d surfaces, more than MaxSurfaces (%d)", n, MaxSurfaces)
		}
	}

	// The last entry repeats the first entry's screen id.
	dupLast := func(i int) uint32 {
		if i == MaxSurfaces-1 {
			return 1
		}
		return uint32(i + 1)
	}
	if _, err := ParseBatch(trailerBatch(MaxSurfaces, dupLast)); err == nil {
		t.Error("ParseBatch accepted a full trailer whose last screen id repeats the first")
	}

	// The app's driver refuses a surface past MaxSurfaces, so that its trailers stay parseable.
	g := NewGraphics(testInfo, &recorder{})
	for i := range MaxSurfaces {
		if _, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: uint32(i + 1)}); err != nil {
			t.Fatalf("NewSurface %d: %v", i+1, err)
		}
	}
	if _, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: MaxSurfaces + 1}); err == nil {
		t.Errorf("NewSurface made surface %d, more than MaxSurfaces", MaxSurfaces+1)
	}
}

// BenchmarkParseBatchTrailer measures ParseBatch over trailers of n surfaces, all distinct: the
// time per surface stays flat as n grows.
func BenchmarkParseBatchTrailer(b *testing.B) {
	for _, n := range []int{1, 16, 256, MaxSurfaces} {
		batch := trailerBatch(n, func(i int) uint32 { return uint32(i + 1) })
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ParseBatch(batch); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/surface")
		})
	}
}

// TestFlushSplitPreservesSetVertices verifies that when flushSplit fires mid-flush (e.g.
// resizing a drawn screen or disposing another surface inside a single Begin..End sequence where
// SetVertices was only called once), subsequent DrawTriangles re-emit opSetVertices cleanly.
func TestFlushSplitPreservesSetVertices(t *testing.T) {
	rec := &recorder{}
	g := NewGraphics(Info{MaxImageSize: 4096, A8: true}, rec)
	defer g.Close()

	s1, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 1})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 2})
	if err != nil {
		t.Fatal(err)
	}
	prog, err := shader.Compile([]byte(userShader), graphics.ShaderSrcImageCount)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	sc1, err := s1.NewScreenImage(32, 32)
	if err != nil {
		t.Fatal(err)
	}
	sc2, err := s2.NewScreenImage(32, 32)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	vs, is := quads(1)
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image

	// Single Begin..End with ONE SetVertices call spanning:
	// draw s1 -> resize s1 (triggers flushSplit #1) -> draw resized s1 (no new SetVertices!) ->
	// dispose s2 (triggers flushSplit #2) -> draw resized s1 again (no new SetVertices!).
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc1, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 32, 32, 1), graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	sc1.Dispose()
	sc1Big, err := s1.NewScreenImage(48, 48)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(sc1Big, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 48, 48, 1), graphicsdriver.UniformVersions{Internal: 2, User: 1}); err != nil {
		t.Fatal(err)
	}
	sc2.Dispose()
	s2.Dispose()
	if err := g.DrawTriangles(sc1Big, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		uniformsFor(prog, 48, 48, 1), graphicsdriver.UniformVersions{Internal: 3, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}

	fake := fakedriver.New()
	r := NewReplayer()
	defer r.Dispose()
	targets := map[uint32]*Target{}
	defer func() {
		for _, tgt := range targets {
			tgt.Image.Dispose()
		}
	}()
	totalDraws := 0
	for idx, b := range rec.batches {
		screens, err := r.ScreenSizes(b, fake.MaxImageSize())
		if err != nil {
			t.Fatalf("batch %d ScreenSizes: %v", idx, err)
		}
		batchTargets := make(map[uint32]*Target, len(screens))
		for _, sd := range screens {
			tgt := targets[sd.SurfaceID]
			if tgt == nil || tgt.Width != sd.Width || tgt.Height != sd.Height {
				if tgt != nil {
					tgt.Image.Dispose()
				}
				tgt = newTargetForSize(fake, sd.Width, sd.Height)
				targets[sd.SurfaceID] = tgt
			}
			batchTargets[sd.SurfaceID] = tgt
		}
		res, err := r.ReplayMulti(fake, b, batchTargets)
		if err != nil {
			t.Fatalf("batch %d ReplayMulti failed (lost SetVertices?): %v", idx, err)
		}
		totalDraws += res.Draws
	}
	if totalDraws != 3 {
		t.Fatalf("total replayed draws = %d, want 3", totalDraws)
	}
}

// TestSurfaceMapBoundedByMaxImages ensures untrusted streams cannot grow r.surfaces unboundedly
// by pairing opNewScreenImage + opDisposeImage across distinct surface IDs.
func TestSurfaceMapBoundedByMaxImages(t *testing.T) {
	fake := fakedriver.New()
	r := NewReplayer()
	defer r.Dispose()
	r.SetLimits(Limits{MaxImages: 4})

	for k := uint32(1); k <= 5; k++ {
		var b enc
		b.startBatch()
		b.u8(opNewScreenImage)
		b.u32(k)
		b.u32(1)
		b.u32(16)
		b.u32(16)
		b.u8(opDisposeImage)
		b.u32(1)
		b.finishBatch()
		_, err := r.ReplayMulti(fake, b.b, nil)
		if k <= 4 && err != nil {
			t.Fatalf("surface %d unexpectedly failed: %v", k, err)
		}
		if k == 5 && err == nil {
			t.Fatal("expected 5th surface to exceed MaxImages=4 limit")
		}
	}
}

// TestForgedShrunkTrailerCannotBypassMaxPixels ensures a batch trailer declaring smaller size
// for an existing ScreenID cannot reduce surf.screenPixels before opcode execution.
func TestForgedShrunkTrailerCannotBypassMaxPixels(t *testing.T) {
	fake := fakedriver.New()
	r := NewReplayer()
	defer r.Dispose()
	// 64x64 unmanaged backing is 80x80 = 6400 px. Cap at 7000 px so an extra 64x64 offscreen
	// (4096 px) must be rejected.
	r.SetLimits(Limits{MaxPixels: 7000})

	t64 := newTargetForSize(fake, 64, 64)
	defer t64.Image.Dispose()
	var setup enc
	setup.startBatch()
	setup.u8(opNewScreenImage)
	setup.u32(1)
	setup.u32(1)
	setup.u32(64)
	setup.u32(64)
	setup.finishBatch(ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 64, Height: 64})
	if _, err := r.ReplayMulti(fake, setup.b, map[uint32]*Target{1: t64}); err != nil {
		t.Fatalf("setup failed: %v", err)
	}
	wantPixels := r.totalScreenPixels

	// Forged trailer shrinks ScreenID 1 to 16x16 and tries to allocate a 64x64 offscreen image.
	t16 := newTargetForSize(fake, 16, 16)
	defer t16.Image.Dispose()
	var attack enc
	attack.startBatch()
	attack.u8(opNewImage)
	attack.u32(99)
	attack.u32(64)
	attack.u32(64)
	attack.u8(uint8(graphicsdriver.PixelFormatRGBA8))
	attack.finishBatch(ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 16, Height: 16})
	if _, err := r.ReplayMulti(fake, attack.b, map[uint32]*Target{1: t16}); err == nil {
		t.Fatal("forged shrunk trailer bypassed MaxPixels")
	}
	if _, leaked := r.images[99]; leaked {
		t.Fatal("offscreen image 99 was allocated despite exceeding MaxPixels")
	}
	if r.totalScreenPixels != wantPixels {
		t.Fatalf("totalScreenPixels corrupted to %d, want %d", r.totalScreenPixels, wantPixels)
	}
}

// lossyTransport forwards batches to a viewer's Replayer on a fake driver, except that it fails
// (and drops) the batches fail picks.
type lossyTransport struct {
	fail  func(n int) bool // n counts the calls of either method, from 0
	calls int
	err   error

	g       *fakedriver.Graphics
	r       *Replayer
	replays []error
}

func newLossyTransport(err error, fail func(n int) bool) *lossyTransport {
	return &lossyTransport{fail: fail, err: err, g: fakedriver.New(), r: NewReplayer()}
}

func (l *lossyTransport) Send(batch []byte, present bool) error {
	n := l.calls
	l.calls++
	if l.fail(n) {
		return l.err
	}
	_, err := l.replay(batch)
	l.replays = append(l.replays, err)
	return nil
}

func (l *lossyTransport) replay(batch []byte) (map[uint32]*Target, error) {
	b, err := ParseBatch(batch)
	if err != nil {
		return nil, err
	}
	targets := map[uint32]*Target{}
	for _, sd := range b.Screens() {
		targets[sd.SurfaceID] = &Target{Image: l.g.NewTarget(sd.Width, sd.Height), Width: sd.Width, Height: sd.Height, InternalWidth: sd.Width, InternalHeight: sd.Height}
	}
	_, err = l.r.ReplayBatch(l.g, &b, targets)
	return targets, err
}

func (l *lossyTransport) ReadPixels(batch []byte, id uint32, regions []image.Rectangle, dsts [][]byte) error {
	n := l.calls
	l.calls++
	if l.fail(n) {
		return l.err
	}
	targets, err := l.replay(batch)
	l.replays = append(l.replays, err)
	if err != nil {
		return err
	}
	return l.r.ReadPixelsMulti(id, regions, dsts, targets)
}

// checkLost checks that err is the driver's latched transport failure wrapping cause.
func checkLost(t *testing.T, what string, err, cause error) {
	t.Helper()
	var te *TransportError
	if !errors.As(err, &te) {
		t.Fatalf("%s = %v, want a *TransportError", what, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("%s = %v, does not wrap the transport's error %v", what, err, cause)
	}
	if dl, ok := err.(interface{ IsDeviceLost() bool }); !ok || !dl.IsDeviceLost() {
		t.Fatalf("%s = %v, want an error reporting IsDeviceLost", what, err)
	}
}

// TestTransportFailureIsTerminal checks that a failed Send loses the viewer for good: a batch
// that made an image is lost, so a later batch using that image must never reach the viewer
// (where it would fail with "no image 1" and leave every later batch failing too). Every call
// after the failure returns the same terminal error, and the transport is not called again.
func TestTransportFailureIsTerminal(t *testing.T) {
	cause := errors.New("connection reset")
	tr := newLossyTransport(cause, func(n int) bool { return n == 0 })
	g := NewGraphics(Info{MaxImageSize: 4096}, tr)
	defer g.Close()

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	checkLost(t, "End of the lost batch", g.End(graphicsdriver.FlushModeEndFrame), cause)
	if len(g.e.b) != HeaderSize {
		t.Fatalf("the lost batch left %d bytes in the encoder", len(g.e.b)-HeaderSize)
	}

	pix := make([]byte, 4*16*16)
	for frame := range 3 {
		checkLost(t, "Begin", g.Begin(), cause)
		checkLost(t, "WritePixels", img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 16, 16)}}), cause)
		if _, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8); err == nil {
			t.Fatal("NewImage after the transport failed succeeded")
		} else {
			checkLost(t, "NewImage", err, cause)
		}
		checkLost(t, "SetVertices", g.SetVertices(make([]float32, graphics.VertexFloatCount), []uint32{0}), cause)
		checkLost(t, "ReadPixels", img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 16, 16)}}), cause)
		img.Dispose()
		checkLost(t, "End(Intermediate)", g.End(graphicsdriver.FlushModeIntermediate), cause)
		checkLost(t, "End(Present)", g.End(graphicsdriver.FlushModePresent), cause)
		if tr.calls != 1 {
			t.Fatalf("frame %d: the transport was called %d times, want only the failed call", frame, tr.calls)
		}
		if len(g.e.b) != HeaderSize {
			t.Fatalf("frame %d: the encoder kept %d bytes after the transport failed", frame, len(g.e.b)-HeaderSize)
		}
	}
	for i, err := range tr.replays {
		t.Errorf("the viewer replayed batch %d after the lost one: %v", i, err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	checkLost(t, "Begin after Close", g.Begin(), cause)
}

// TestTransportSplitAndReadPixelsFailuresAreTerminal checks that the transport failing in a
// mid-batch split (a screen's resize) or in a read of pixels latches the same terminal error.
func TestTransportSplitAndReadPixelsFailuresAreTerminal(t *testing.T) {
	cause := errors.New("viewer gone")

	t.Run("split", func(t *testing.T) {
		tr := newLossyTransport(cause, func(n int) bool { return n == 1 })
		g := NewGraphics(Info{MaxImageSize: 4096}, tr)
		defer g.Close()
		s, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.NewScreenImage(32, 32); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if _, err := s.NewScreenImage(48, 48); err != nil {
			t.Fatal(err)
		}
		// The surface is touched in this batch, so a resize splits it: the split's Send fails.
		_, err = s.NewScreenImage(64, 64)
		checkLost(t, "NewScreenImage over a failed split", err, cause)
		checkLost(t, "End", g.End(graphicsdriver.FlushModePresent), cause)
		if _, err := s.NewScreenImage(64, 64); err == nil {
			t.Fatal("NewScreenImage after the transport failed succeeded")
		}
		s.Dispose()
		if tr.calls != 2 {
			t.Fatalf("the transport was called %d times, want 2", tr.calls)
		}
		for i, err := range tr.replays {
			if err != nil {
				t.Errorf("the viewer failed batch %d: %v", i, err)
			}
		}
	})

	t.Run("ReadPixels", func(t *testing.T) {
		tr := newLossyTransport(cause, func(n int) bool { return n == 0 })
		g := NewGraphics(Info{MaxImageSize: 4096}, tr)
		defer g.Close()
		img, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		pix := make([]byte, 4*16*16)
		checkLost(t, "ReadPixels", img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 16, 16)}}), cause)
		checkLost(t, "End", g.End(graphicsdriver.FlushModeEndFrame), cause)
		if tr.calls != 1 {
			t.Fatalf("the transport was called %d times, want 1", tr.calls)
		}
	})
}

// TestReplayMultiFiltersOffTrailerTargets ensures ReplayMulti ignores caller-supplied targets
// that are not declared in the batch's screen trailer.
func TestReplayMultiFiltersOffTrailerTargets(t *testing.T) {
	drv := &versionCaptureDriver{Graphics: fakedriver.New()}
	r := NewReplayer()
	defer r.Dispose()

	t1 := newTargetForSize(drv.Graphics, 32, 32)
	t2 := newTargetForSize(drv.Graphics, 32, 32)
	defer t1.Image.Dispose()
	defer t2.Image.Dispose()

	prog, err := shader.Compile([]byte(userShader), graphics.ShaderSrcImageCount)
	if err != nil {
		t.Fatal(err)
	}
	wgsl := prog.Descriptor().WGSL
	var setup enc
	setup.startBatch()
	setup.u8(opNewScreenImage)
	setup.u32(1)
	setup.u32(1)
	setup.u32(32)
	setup.u32(32)
	setup.u8(opNewScreenImage)
	setup.u32(2)
	setup.u32(2)
	setup.u32(32)
	setup.u32(32)
	setup.u8(opNewShader)
	setup.u32(3)
	setup.u32(uint32(prog.Descriptor().TextureCount))
	setup.bytes(wgsl)
	setup.finishBatch(
		ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 32, Height: 32},
		ScreenDesc{SurfaceID: 2, ScreenID: 2, Width: 32, Height: 32},
	)
	if _, err := r.ReplayMulti(drv, setup.b, map[uint32]*Target{1: t1, 2: t2}); err != nil {
		t.Fatalf("setup failed: %v", err)
	}

	// Batch trailer names ONLY surface 1, but opcodes try to draw to surface 2 (screen ID 2)
	// while caller passed both {1: t1, 2: t2}.
	vs, is := quads(1)
	var offTrailer enc
	offTrailer.startBatch()
	offTrailer.u8(opSetVertices)
	offTrailer.f32s(vs)
	offTrailer.u32s(is)
	offTrailer.u8(opDrawTriangles)
	offTrailer.u32(2) // surface 2's screen!
	for range graphics.ShaderSrcImageCount {
		offTrailer.u32(0)
	}
	offTrailer.u32(3) // shader
	offTrailer.u32(1) // 1 region
	offTrailer.rect(image.Rect(0, 0, 16, 16))
	offTrailer.u32(6)
	offTrailer.u32(0) // indexOffset
	for range 6 {
		offTrailer.u8(uint8(graphicsdriver.BlendFactorOne))
	}
	offTrailer.u8(0) // uniform flags
	offTrailer.u64(1)
	offTrailer.u64(1)
	offTrailer.u32s(uniformsFor(prog, 32, 32, 1))
	offTrailer.finishBatch(ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 32, Height: 32})

	drawsBefore := len(drv.seen)
	if _, err := r.ReplayMulti(drv, offTrailer.b, map[uint32]*Target{1: t1, 2: t2}); err == nil {
		t.Fatal("ReplayMulti accepted draw to off-trailer surface 2")
	}
	if len(drv.seen) != drawsBefore {
		t.Fatalf("driver executed %d draw(s) against off-trailer target before rejecting", len(drv.seen)-drawsBefore)
	}
}

// TestMultiSurfaceBudgetOrderIndependent verifies remote_driver_common-B5:
// CheckScreens and ReplayBatch evaluate multi-surface pixel budgets independently of SurfaceID
// order when a lower-ID surface grows while a higher-ID surface shrinks within MaxPixels.
func TestMultiSurfaceBudgetOrderIndependent(t *testing.T) {
	fake := fakedriver.New()
	r := NewReplayer()
	defer r.Dispose()

	// 32x32 unmanaged backing is 48x48 = 2304 px; 64x64 unmanaged backing is 80x80 = 6400 px.
	// Exact combined budget for one 32x32 + one 64x64 surface = 8704 px.
	const px32 = 48 * 48
	const px64 = 80 * 80
	r.SetLimits(Limits{MaxPixels: px32 + px64})

	t1Small := newTargetForSize(fake, 32, 32)
	t2Big := newTargetForSize(fake, 64, 64)
	defer t1Small.Image.Dispose()
	defer t2Big.Image.Dispose()

	var setup enc
	setup.startBatch()
	setup.u8(opNewScreenImage)
	setup.u32(1)
	setup.u32(1)
	setup.u32(32)
	setup.u32(32)
	setup.u8(opNewScreenImage)
	setup.u32(2)
	setup.u32(2)
	setup.u32(64)
	setup.u32(64)
	setup.finishBatch(
		ScreenDesc{SurfaceID: 1, ScreenID: 1, Width: 32, Height: 32},
		ScreenDesc{SurfaceID: 2, ScreenID: 2, Width: 64, Height: 64},
	)
	if _, err := r.ReplayMulti(fake, setup.b, map[uint32]*Target{1: t1Small, 2: t2Big}); err != nil {
		t.Fatalf("initial setup failed: %v", err)
	}

	// Swap sizes in one batch: surface 1 (lower ID) grows to 64x64 while surface 2 (higher ID)
	// shrinks to 32x32. Ops shrink surface 2 first so intermediate totalScreenPixels never exceeds
	// budget, while trailer lists surface 1 before surface 2 (sorted ascending by SurfaceID).
	t1Big := newTargetForSize(fake, 64, 64)
	t2Small := newTargetForSize(fake, 32, 32)
	defer t1Big.Image.Dispose()
	defer t2Small.Image.Dispose()

	var swap enc
	swap.startBatch()
	swap.u8(opDisposeImage)
	swap.u32(2)
	swap.u8(opNewScreenImage)
	swap.u32(2)
	swap.u32(4)
	swap.u32(32)
	swap.u32(32)
	swap.u8(opDisposeImage)
	swap.u32(1)
	swap.u8(opNewScreenImage)
	swap.u32(1)
	swap.u32(3)
	swap.u32(64)
	swap.u32(64)
	swap.finishBatch(
		ScreenDesc{SurfaceID: 1, ScreenID: 3, Width: 64, Height: 64},
		ScreenDesc{SurfaceID: 2, ScreenID: 4, Width: 32, Height: 32},
	)
	if _, err := r.ScreenSizes(swap.b, fake.MaxImageSize()); err != nil {
		t.Fatalf("CheckScreens falsely rejected order-dependent multi-surface resize: %v", err)
	}
	if _, err := r.ReplayMulti(fake, swap.b, map[uint32]*Target{1: t1Big, 2: t2Small}); err != nil {
		t.Fatalf("ReplayMulti failed on multi-surface swap: %v", err)
	}

	// Also verify continuing-surface atomic physical target pixel swap in ReplayBatch:
	// surface 1 (lower ID) increases physical backing from 80x80 -> 96x80 (+1280 px) while
	// surface 2 (higher ID) shrinks physical backing from 48x48 -> 32x32 (-1280 px), keeping
	// total physical pixels at exact MaxPixels (7680 + 1024 = 8704).
	t1Wider := &Target{Image: fake.NewTarget(96, 80), Width: 64, Height: 64, InternalWidth: 96, InternalHeight: 80}
	t2Tighter := &Target{Image: fake.NewTarget(32, 32), Width: 32, Height: 32, InternalWidth: 32, InternalHeight: 32}
	defer t1Wider.Image.Dispose()
	defer t2Tighter.Image.Dispose()

	var cont enc
	cont.startBatch()
	cont.finishBatch(
		ScreenDesc{SurfaceID: 1, ScreenID: 3, Width: 64, Height: 64},
		ScreenDesc{SurfaceID: 2, ScreenID: 4, Width: 32, Height: 32},
	)
	if _, err := r.ReplayMulti(fake, cont.b, map[uint32]*Target{1: t1Wider, 2: t2Tighter}); err != nil {
		t.Fatalf("ReplayBatch falsely rejected order-dependent continuing-surface target swap: %v", err)
	}

	// Verify combined sizes exceeding MaxPixels are still rejected.
	var over enc
	over.startBatch()
	over.finishBatch(
		ScreenDesc{SurfaceID: 1, ScreenID: 3, Width: 64, Height: 64},
		ScreenDesc{SurfaceID: 2, ScreenID: 4, Width: 64, Height: 64},
	)
	if _, err := r.ScreenSizes(over.b, fake.MaxImageSize()); err == nil {
		t.Fatal("CheckScreens accepted two 64x64 screens exceeding MaxPixels")
	}
	t2Over := &Target{Image: fake.NewTarget(48, 48), Width: 32, Height: 32, InternalWidth: 48, InternalHeight: 48}
	defer t2Over.Image.Dispose()
	if _, err := r.ReplayMulti(fake, cont.b, map[uint32]*Target{1: t1Wider, 2: t2Over}); err == nil {
		t.Fatal("ReplayBatch accepted continuing-surface targets exceeding MaxPixels")
	}
}

// TestParseBatchAndReplayCtxFastPaths verifies remote_driver_common-O2:
// ParseBatch zero-alloc single-surface path, small (2..8) linear duplicate scan, and large (>8)
// map duplicate scan, plus replayCtx lazy promotion and cleanup of Replayer.batchSurfaces.
func TestParseBatchAndReplayCtxFastPaths(t *testing.T) {
	// Duplicate ScreenID caught across linear (2, 8) and map (9) thresholds.
	for _, n := range []int{2, 8, 9} {
		dup := trailerBatch(n, func(i int) uint32 {
			if i == n-1 {
				return 1
			}
			return uint32(i + 1)
		})
		if _, err := ParseBatch(dup); err == nil {
			t.Errorf("ParseBatch(%d surfaces) accepted duplicate ScreenID", n)
		}
		okBatch := trailerBatch(n, func(i int) uint32 { return uint32(i + 1) })
		b, err := ParseBatch(okBatch)
		if err != nil || len(b.Screens()) != n {
			t.Fatalf("ParseBatch(%d distinct surfaces) = (%d, %v)", n, len(b.Screens()), err)
		}
	}

	// Single-surface ParseBatch allocates 0 bytes on the heap.
	single := trailerBatch(1, func(int) uint32 { return 7 })
	if allocs := testing.AllocsPerRun(50, func() {
		b, err := ParseBatch(single)
		screens := b.Screens()
		if err != nil || len(screens) != 1 || screens[0].ScreenID != 7 {
			t.Fatalf("unexpected ParseBatch(1): len=%d err=%v", len(screens), err)
		}
	}); allocs != 0 {
		t.Errorf("ParseBatch(1) allocs = %v, want 0", allocs)
	}

	// Lazy promotion: 0-surface trailer creating 2 surfaces in ops must promote replayCtx cleanly,
	// reject missing trailer entries, and clear Replayer.batchSurfaces on exit.
	fake := fakedriver.New()
	r := NewReplayer()
	defer r.Dispose()
	var twoUntrailed enc
	twoUntrailed.startBatch()
	twoUntrailed.u8(opNewScreenImage)
	twoUntrailed.u32(1)
	twoUntrailed.u32(1)
	twoUntrailed.u32(16)
	twoUntrailed.u32(16)
	twoUntrailed.u8(opNewScreenImage)
	twoUntrailed.u32(2)
	twoUntrailed.u32(2)
	twoUntrailed.u32(16)
	twoUntrailed.u32(16)
	twoUntrailed.finishBatch()
	if _, err := r.ReplayMulti(fake, twoUntrailed.b, nil); err == nil {
		t.Fatal("ReplayMulti accepted 2 active surfaces missing from trailer")
	}
	if len(r.batchSurfaces) != 0 {
		t.Errorf("r.batchSurfaces not cleared after ReplayBatch exit: len=%d", len(r.batchSurfaces))
	}

	// Cross-surface ReadPixelsSingle isolation: two same-sized surfaces (surface 1 screen=10,
	// surface 2 screen=20); requesting screen 20 with surfaceID=1 must be rejected rather than
	// reading surface 1's target pixels.
	t1 := newTargetForSize(fake, 32, 32)
	t2 := newTargetForSize(fake, 32, 32)
	defer t1.Image.Dispose()
	defer t2.Image.Dispose()
	want1 := []byte{11, 22, 33, 255}
	if err := t1.Image.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: want1, Region: image.Rect(0, 0, 1, 1)}}); err != nil {
		t.Fatal(err)
	}
	r2 := NewReplayer()
	defer r2.Dispose()
	var setup enc
	setup.startBatch()
	setup.u8(opNewScreenImage)
	setup.u32(1)
	setup.u32(10)
	setup.u32(32)
	setup.u32(32)
	setup.u8(opNewScreenImage)
	setup.u32(2)
	setup.u32(20)
	setup.u32(32)
	setup.u32(32)
	setup.finishBatch(
		ScreenDesc{SurfaceID: 1, ScreenID: 10, Width: 32, Height: 32},
		ScreenDesc{SurfaceID: 2, ScreenID: 20, Width: 32, Height: 32},
	)
	if _, err := r2.ReplayMulti(fake, setup.b, map[uint32]*Target{1: t1, 2: t2}); err != nil {
		t.Fatalf("setup failed: %v", err)
	}
	got := make([]byte, 4)
	if err := r2.ReadPixelsSingle(20, []image.Rectangle{image.Rect(0, 0, 1, 1)}, [][]byte{got}, 1, t1); err == nil {
		t.Fatal("ReadPixelsSingle accepted off-surface screen ID 20 with surface 1 target")
	}
	if err := r2.ReadPixelsSingle(10, []image.Rectangle{image.Rect(0, 0, 1, 1)}, [][]byte{got}, 1, t1); err != nil {
		t.Fatalf("ReadPixelsSingle for matching surface 1 screen failed: %v", err)
	}
	if !bytes.Equal(got, want1) {
		t.Fatalf("ReadPixelsSingle got %v, want %v", got, want1)
	}
}
