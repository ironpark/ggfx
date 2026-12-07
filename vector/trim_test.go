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

package vector_test

import (
	"image/color"
	"math"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/render"
	"github.com/ironpark/ggfx/vector"
)

func runTrimInVectorTest(t *testing.T) {
	t.Helper()
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	if err := render.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := render.Trim(); err != nil {
		t.Fatalf("render.Trim: %v", err)
	}
	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
}

// TestTrimReclaimsFillAndUtilScratch verifies §3: Trim reclaims both fillPaths global scratch
// slices (theVertices, theIndices, theRenderingBounds, theContained) and util scratch slices
// (theCachedVerticesForUtil, theCachedIndicesForUtil), including when StencilBytes() == 0.
func TestTrimReclaimsFillAndUtilScratch(t *testing.T) {
	dst := ggfx.NewImage(128, 128)
	defer dst.Deallocate()

	// 1. Exercise FillPath with a large batch of paths to grow fillPaths scratch and stencil caches.
	var p vector.Path
	for i := range 300 {
		x := float32((i % 20) * 6)
		y := float32((i / 20) * 6)
		p.Reset()
		p.MoveTo(x+1, y+1)
		p.LineTo(x+5, y+1)
		p.LineTo(x+5, y+5)
		p.LineTo(x+1, y+5)
		p.Close()
		vector.FillPath(dst, &p, nil, &vector.DrawPathOptions{AntiAlias: true})
	}
	// Force flush of pending vector paths by reading a pixel.
	_ = dst.At(2, 2)

	vCap, iCap, rbCap, cCap, _, _ := vector.ScratchCapsForTesting()
	if vCap == 0 || iCap == 0 || rbCap == 0 || cCap == 0 {
		t.Fatalf("expected non-zero fill scratch caps after FillPath, got v=%d i=%d rb=%d c=%d", vCap, iCap, rbCap, cCap)
	}

	runTrimInVectorTest(t)

	if got := vector.StencilBytes(); got != 0 {
		t.Errorf("StencilBytes() after Trim = %d, want 0", got)
	}
	vCap, iCap, rbCap, cCap, _, _ = vector.ScratchCapsForTesting()
	if vCap != 0 || iCap != 0 || rbCap != 0 || cCap != 0 {
		t.Errorf("fill scratch caps after Trim = (v=%d, i=%d, rb=%d, c=%d), want all 0", vCap, iCap, rbCap, cCap)
	}

	// 2. With StencilBytes() == 0, grow ONLY util scratch via non-AA FillCircle/StrokeCircle.
	if got := vector.StencilBytes(); got != 0 {
		t.Fatalf("precondition failed: StencilBytes() = %d, want 0", got)
	}
	vector.FillCircle(dst, 64, 64, 50, color.RGBA{R: 0x10, G: 0x80, B: 0x40, A: 0xff}, false)
	vector.StrokeCircle(dst, 64, 64, 40, 4, color.RGBA{R: 0xff, G: 0x20, B: 0x10, A: 0xff}, false)

	if got := vector.StencilBytes(); got != 0 {
		t.Fatalf("non-AA circles should keep StencilBytes() == 0, got %d", got)
	}
	_, _, _, _, uvCap, uiCap := vector.ScratchCapsForTesting()
	if uvCap == 0 || uiCap == 0 {
		t.Fatalf("expected non-zero util scratch caps after non-AA circles, got uv=%d ui=%d", uvCap, uiCap)
	}

	// Trim must reclaim util scratch even though StencilBytes() == 0.
	runTrimInVectorTest(t)

	_, _, _, _, uvCap, uiCap = vector.ScratchCapsForTesting()
	if uvCap != 0 || uiCap != 0 {
		t.Errorf("util scratch caps after Trim (with StencilBytes()==0) = (uv=%d, ui=%d), want 0, 0", uvCap, uiCap)
	}

	// 3. Verify both FillPath and non-AA FillCircle still draw accurately after Trim.
	dst.Clear()
	wantFill := color.RGBA{R: 0x22, G: 0x44, B: 0x88, A: 0xff}
	var rectPath vector.Path
	rectPath.MoveTo(10, 10)
	rectPath.LineTo(40, 10)
	rectPath.LineTo(40, 40)
	rectPath.LineTo(10, 40)
	rectPath.Close()
	var cs ggfx.ColorScale
	cs.ScaleWithColor(wantFill)
	vector.FillPath(dst, &rectPath, nil, &vector.DrawPathOptions{ColorScale: cs, AntiAlias: true})

	wantCircle := color.RGBA{R: 0xcc, G: 0x33, B: 0x11, A: 0xff}
	vector.FillCircle(dst, 90, 90, 20, wantCircle, false)

	if got := dst.At(25, 25).(color.RGBA); got != wantFill {
		t.Errorf("post-Trim FillPath pixel = %v, want %v", got, wantFill)
	}
	if got := dst.At(90, 90).(color.RGBA); got != wantCircle {
		t.Errorf("post-Trim FillCircle pixel = %v, want %v", got, wantCircle)
	}
	// Also test a path with a quadratic curve to ensure bezier + stencil buffers work post-Trim.
	var arcPath vector.Path
	arcPath.Arc(64, 25, 10, 0, 2*math.Pi, vector.Clockwise)
	vector.FillPath(dst, &arcPath, nil, &vector.DrawPathOptions{ColorScale: cs, AntiAlias: true})
	if got := dst.At(64, 25).(color.RGBA); got != wantFill {
		t.Errorf("post-Trim curved FillPath pixel = %v, want %v", got, wantFill)
	}
}
