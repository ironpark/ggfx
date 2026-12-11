// Copyright 2026 The Ebitengine Authors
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

package directx

import (
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// A Trim's shrink request must not resize a surface that the frame does not draw: the frame does
// not present it, so its window would show the discarded contents of the resized buffers. The
// fake COM objects are those of graphics12_windows_test.go.
func TestGraphics11ShrinkWaitsForDraw(t *testing.T) {
	fake := newFakeD3D12(t)
	// No device context: Begin and End must not need one to present what was drawn.
	g := &graphics11{graphicsInfra: &graphicsInfra{}}

	newSurface := func() *surface11 {
		s := &surface11{graphics: g, swapChain: newFakeSwapChain(g.graphicsInfra)}
		s.screenImage = &image11{graphics: g, width: 640, height: 480, screen: true, surface: s}
		g.surfaces = append(g.surfaces, s)
		return s
	}
	a := newSurface()
	b := newSurface()
	// Both screens have their back buffers; only b has a shrink pending.
	a.screenImage.texture = &_ID3D11Texture2D{}
	b.screenImage.texture = &_ID3D11Texture2D{}
	b.swapChain.shrinkRequested = true

	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	// What DrawTriangles does for a draw to a's screen.
	if err := g.beginSurfaceDraw(a); err != nil {
		t.Fatalf("beginSurfaceDraw: %v", err)
	}
	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatalf("End: %v", err)
	}

	if got := fake.resizes[swapChainKey(b.swapChain)]; got != 0 {
		t.Errorf("undrawn surface's swap chain resized %d times, want 0", got)
	}
	if !b.swapChain.shrinkRequested {
		t.Error("undrawn surface's pending shrink was consumed")
	}
	if got := fake.presents[swapChainKey(b.swapChain)]; got != 0 {
		t.Errorf("undrawn surface presented %d times, want 0", got)
	}
	if got := fake.presents[swapChainKey(a.swapChain)]; got != 1 {
		t.Errorf("drawn surface presented %d times, want 1", got)
	}
}
