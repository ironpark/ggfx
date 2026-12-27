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
	"errors"
	"image"
	"image/color"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	rd "github.com/ironpark/ggfx/internal/graphicsdriver/remote"
	"github.com/ironpark/ggfx/internal/shader"
	"github.com/ironpark/ggfx/remote"
)

// TestMultiSurfaceHostFrames draws to two remote host surfaces in one frame and disposes the
// second surface cleanly, verifying end-to-end host -> remote driver -> Replayer.ReplayMulti.
func TestMultiSurfaceHostFrames(t *testing.T) {
	s2, err := host.NewSurface(host.RemoteTarget{ID: 2}, false)
	if err != nil {
		t.Fatalf("NewSurface(ID: 2) failed: %v", err)
	}
	// Duplicate active ID must fail.
	if _, err := host.NewSurface(host.RemoteTarget{ID: 2}, false); err == nil {
		t.Fatal("duplicate NewSurface(ID: 2) succeeded, want error")
	}

	frame(t, true, func(f host.Frame) {
		fr1, ok := f.Screen(surface, 120, 80)
		if !ok {
			t.Fatal("Screen(surface 1) returned ok=false")
		}
		fr1.Fill(color.RGBA{0x10, 0x20, 0x30, 0xff})

		fr2, ok := f.Screen(s2, 60, 40)
		if !ok {
			t.Fatal("Screen(surface 2) returned ok=false")
		}
		fr2.Fill(color.RGBA{0x80, 0x40, 0x20, 0xff})
	})

	// Second frame draws ONLY to surface 2; surface 1 stays untouched.
	frame(t, true, func(f host.Frame) {
		fr2, ok := f.Screen(s2, 60, 40)
		if !ok {
			t.Fatal("Screen(surface 2) frame 2 returned ok=false")
		}
		fr2.Fill(color.RGBA{0x20, 0x90, 0x40, 0xff})
	})

	// Dispose surface 2 and flush non-presenting frame so opDisposeSurface runs.
	s2.Dispose()
	frame(t, false, func(host.Frame) {})

	theViewer.mu.Lock()
	_, stillPresent := theViewer.targets[2]
	theViewer.mu.Unlock()
	if stillPresent {
		t.Errorf("surface 2 target still present in viewer after Dispose")
	}
}

// TestReplayerReplayMultiAndDrawExternallyMulti exercises the public ggfx/remote.Replayer
// ReplayMulti path (which invokes render.DrawExternallyMulti -> atlas.DrawExternallyMulti ->
// graphicscommand.RunExternalMulti), including duplicate target rejection and ErrMultiSurface.
func TestReplayerReplayMultiAndDrawExternallyMulti(t *testing.T) {
	// Capture a genuine 2-surface batch from an isolated remote Graphics encoder.
	capT := &captureTransport{}
	info := remote.Info{FlipsY: true, A8: true, MaxImageSize: 4096}
	encG := rd.NewGraphics(info, capT)
	s1, err := encG.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 1})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := encG.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 2})
	if err != nil {
		t.Fatal(err)
	}
	sc1, err := s1.NewScreenImage(64, 48)
	if err != nil {
		t.Fatal(err)
	}
	sc2, err := s2.NewScreenImage(32, 32)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return v.color; }`))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := encG.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := encG.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	u := make([]uint32, graphics.PreservedUniformDwordCount+prog.UniformDwordCount)
	if err := encG.DrawTriangles(sc1, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u,
		graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := encG.DrawTriangles(sc2, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u,
		graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := encG.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	batch := capT.batch

	screens, err := remote.ScreenSizes(batch)
	if err != nil {
		t.Fatalf("remote.ScreenSizes: %v", err)
	}
	if len(screens) != 2 || screens[0].SurfaceID != 1 || screens[1].SurfaceID != 2 {
		t.Fatalf("remote.ScreenSizes = %+v, want surfaces 1 and 2", screens)
	}
	if _, _, err := remote.ScreenSize(batch); !errors.Is(err, remote.ErrMultiSurface) {
		t.Fatalf("remote.ScreenSize on 2-surface batch = %v, want ErrMultiSurface", err)
	}

	p := remote.NewReplayer()
	img1 := ggfx.NewImageWithOptions(image.Rect(0, 0, 64, 48), &ggfx.NewImageOptions{Unmanaged: true})
	img2 := ggfx.NewImageWithOptions(image.Rect(0, 0, 32, 32), &ggfx.NewImageOptions{Unmanaged: true})
	defer img1.Deallocate()
	defer img2.Deallocate()

	frame(t, false, func(host.Frame) {
		// Single-surface Replay must return ErrMultiSurface.
		if _, err := p.Replay(batch, img1); !errors.Is(err, remote.ErrMultiSurface) {
			t.Fatalf("p.Replay on 2-surface batch = %v, want ErrMultiSurface", err)
		}
		// Duplicate target image across two surfaces must be rejected (no self-deadlock).
		if _, err := p.ReplayMulti(batch, map[uint32]*ggfx.Image{1: img1, 2: img1}); err == nil {
			t.Fatal("p.ReplayMulti accepted duplicate image pointer for two surfaces")
		}
		// Valid multi-target ReplayMulti through DrawExternallyMulti.
		res, err := p.ReplayMulti(batch, map[uint32]*ggfx.Image{1: img1, 2: img2})
		if err != nil {
			t.Fatalf("p.ReplayMulti failed: %v", err)
		}
		if res.Draws != 2 || len(res.Presents) != 2 {
			t.Fatalf("p.ReplayMulti result = %+v, want 2 draws and 2 presents", res)
		}
		if err := p.Dispose(); err != nil {
			t.Fatalf("p.Dispose failed: %v", err)
		}
	})
}

// TestReplayerReadPixelsRejectsOffTrailerScreen verifies that the 1-surface fast path in
// ReadPixels and ReadPixelsMulti enforces SurfaceID matching and rejects reading an off-trailer
// surface's screen ID even when both surfaces have identical dimensions.
func TestReplayerReadPixelsRejectsOffTrailerScreen(t *testing.T) {
	capT := &captureTransport{}
	info := remote.Info{FlipsY: true, A8: true, MaxImageSize: 4096}
	encG := rd.NewGraphics(info, capT)
	s1, err := encG.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 1})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := encG.NewSurface(graphicsdriver.SurfaceDescriptor{Kind: graphicsdriver.SurfaceKindRemote, RemoteID: 2})
	if err != nil {
		t.Fatal(err)
	}
	sc1, err := s1.NewScreenImage(32, 32)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.NewScreenImage(32, 32); err != nil {
		t.Fatal(err)
	}
	prog, err := shader.CompileUser([]byte(`fn fragment(v: Vertex) -> vec4f { return v.color; }`))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := encG.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	if err := encG.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	setupBatch := capT.batch
	screens, err := remote.ScreenSizes(setupBatch)
	if err != nil || len(screens) != 2 {
		t.Fatalf("setup ScreenSizes = (%+v, %v), want 2 surfaces", screens, err)
	}
	screen1ID := screens[0].ScreenID
	screen2ID := screens[1].ScreenID

	// Build a repeatable draw batch whose trailer names ONLY surface 1 (draws to sc1 only).
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	if err := encG.SetVertices(vs, graphics.QuadIndices()); err != nil {
		t.Fatal(err)
	}
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	u := make([]uint32, graphics.PreservedUniformDwordCount+prog.UniformDwordCount)
	if err := encG.DrawTriangles(sc1, noSrcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}, 0,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u,
		graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatal(err)
	}
	if err := encG.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	surf1OnlyBatch := capT.batch

	p := remote.NewReplayer()
	img1 := ggfx.NewImageWithOptions(image.Rect(0, 0, 32, 32), &ggfx.NewImageOptions{Unmanaged: true})
	img2 := ggfx.NewImageWithOptions(image.Rect(0, 0, 32, 32), &ggfx.NewImageOptions{Unmanaged: true})
	defer img1.Deallocate()
	defer img2.Deallocate()
	img1.Fill(color.RGBA{0x11, 0x22, 0x33, 0xff})
	img2.Fill(color.RGBA{0x44, 0x55, 0x66, 0xff})

	var setupErr, singleOffErr, multiOffErr, matchErr error
	frame(t, false, func(host.Frame) {
		defer func() {
			if err := p.Dispose(); err != nil {
				t.Errorf("p.Dispose: %v", err)
			}
		}()
		if _, setupErr = p.ReplayMulti(setupBatch, map[uint32]*ggfx.Image{1: img1, 2: img2}); setupErr != nil {
			return
		}
		dst := make([]byte, 4)
		// Batch trailer names ONLY surface 1: reading surface 2's screen ID must be rejected
		// by both ReadPixels and ReadPixelsMulti.
		singleOffErr = p.ReadPixels(surf1OnlyBatch, img1, screen2ID, []image.Rectangle{image.Rect(0, 0, 1, 1)}, [][]byte{dst})
		multiOffErr = p.ReadPixelsMulti(surf1OnlyBatch, map[uint32]*ggfx.Image{1: img1, 2: img2}, screen2ID, []image.Rectangle{image.Rect(0, 0, 1, 1)}, [][]byte{dst})
		// Reading matching surface 1 screen ID must still succeed.
		matchErr = p.ReadPixels(surf1OnlyBatch, img1, screen1ID, []image.Rectangle{image.Rect(0, 0, 1, 1)}, [][]byte{dst})
	})
	if setupErr != nil {
		t.Fatalf("setup ReplayMulti: %v", setupErr)
	}
	if singleOffErr == nil {
		t.Fatal("ReadPixels accepted off-trailer surface 2 screen ID with surface 1 target")
	}
	if multiOffErr == nil {
		t.Fatal("ReadPixelsMulti accepted off-trailer surface 2 screen ID with surface 1 trailer")
	}
	if matchErr != nil {
		t.Fatalf("ReadPixels for matching surface 1 screen ID failed: %v", matchErr)
	}
}
