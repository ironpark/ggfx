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

package atlas_test

import (
	"bytes"
	"image"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

func TestDrawExternallyFlushesBufferedWritePixels(t *testing.T) {
	const w, h = 4, 4
	g := render.GraphicsDriver()
	dst := atlas.NewImage(w, h, atlas.ImageTypeUnmanaged)
	defer dst.Deallocate()

	// Buffer a CPU pixel write on dst, then immediately draw externally to dst.
	// RunExternal must flush buffered writes ahead of the external callback so
	// stale CPU pixels cannot overwrite the external render on a later read.
	red := bytes.Repeat([]byte{0xff, 0x00, 0x00, 0xff}, w*h)
	green := bytes.Repeat([]byte{0x00, 0xff, 0x00, 0xff}, w*h)

	dst.WritePixels(render.GraphicsDriver(), red, image.Rect(0, 0, w, h))
	if err := atlas.DrawExternally(g, dst, func(_ graphicsdriver.Graphics, target *atlas.ExternalTarget) error {
		if target == nil || target.Image == nil {
			t.Fatalf("expected non-nil ExternalTarget and Image")
		}
		region := image.Rect(target.Origin.X, target.Origin.Y, target.Origin.X+w, target.Origin.Y+h)
		return target.Image.WritePixels([]graphicsdriver.PixelsArgs{{
			Pixels: green,
			Region: region,
		}})
	}); err != nil {
		t.Fatalf("DrawExternally: %v", err)
	}

	got := make([]byte, w*h*4)
	ok, err := dst.ReadPixels(g, got, image.Rect(0, 0, w, h))
	if err != nil {
		t.Fatalf("ReadPixels: %v", err)
	}
	if !ok {
		t.Fatalf("ReadPixels returned ok=false, want true")
	}
	if !bytes.Equal(got, green) {
		t.Fatalf("pixels after DrawExternally = %x, want %x (stale buffered WritePixels overwrote external draw)", got[:16], green[:16])
	}
}

func TestDrawExternallyNilTargetAndNonUnmanagedError(t *testing.T) {
	g := render.GraphicsDriver()

	var gotNilTarget bool
	if err := atlas.DrawExternally(g, nil, func(_ graphicsdriver.Graphics, target *atlas.ExternalTarget) error {
		gotNilTarget = target == nil
		return nil
	}); err != nil {
		t.Fatalf("DrawExternally(nil): %v", err)
	}
	if !gotNilTarget {
		t.Errorf("DrawExternally(nil) did not pass nil ExternalTarget")
	}

	reg := atlas.NewImage(4, 4, atlas.ImageTypeRegular)
	defer reg.Deallocate()

	var called bool
	if err := atlas.DrawExternally(g, reg, func(_ graphicsdriver.Graphics, _ *atlas.ExternalTarget) error {
		called = true
		return nil
	}); err == nil {
		t.Errorf("DrawExternally on regular image succeeded, want error")
	}
	if called {
		t.Errorf("DrawExternally callback ran for non-unmanaged image")
	}
}
