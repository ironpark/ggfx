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
	"image"
	"image/color"
	"math"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/vector"
)

func rectPaths(rects ...image.Rectangle) ([]*vector.Path, []image.Rectangle) {
	var paths []*vector.Path
	var bounds []image.Rectangle
	for _, r := range rects {
		var p vector.Path
		p.MoveTo(float32(r.Min.X), float32(r.Min.Y))
		p.LineTo(float32(r.Max.X), float32(r.Min.Y))
		p.LineTo(float32(r.Max.X), float32(r.Max.Y))
		p.LineTo(float32(r.Min.X), float32(r.Max.Y))
		p.Close()
		paths = append(paths, &p)
		bounds = append(bounds, image.Rect(-1<<20, -1<<20, 1<<20, 1<<20))
	}
	return paths, bounds
}

var (
	hidpiScreen = image.Rect(0, 0, 2880, 1800)
	largeRect   = image.Rect(0, 0, 2880, 1800)
	smallRect   = image.Rect(10, 10, 110, 110)
)

func TestStencilAtlasShrinksAfterSmallerUse(t *testing.T) {
	a := vector.NewStencilAtlas()
	defer a.Dispose()

	setRects(a, hidpiScreen, largeRect)
	large := a.Bytes()
	if s := a.ImageSizes()[0]; s.X < 2*largeRect.Dx() || s.Y < largeRect.Dy() {
		t.Fatalf("image size: got %v, want at least %v", s, image.Pt(2*largeRect.Dx(), largeRect.Dy()))
	}

	for range 3 * vector.AtlasRecentWindow {
		a.Advance(1)
		setRects(a, hidpiScreen, smallRect)
	}
	if got, want := a.Allocations(), 2; got != want {
		t.Errorf("allocations: got %d, want %d", got, want)
	}
	if s := a.ImageSizes()[0]; s.X > 512 || s.Y > 512 {
		t.Errorf("image size after small fills: got %v, want at most 512x512", s)
	}
	if got := a.Bytes(); got*100 > large {
		t.Errorf("bytes: got %d after small fills, want less than 1%% of %d", got, large)
	}
}

func TestStencilAtlasKeepsSizeWithinWindow(t *testing.T) {
	a := vector.NewStencilAtlas()
	defer a.Dispose()

	setRects(a, hidpiScreen, largeRect)
	sizes := a.ImageSizes()
	for range vector.AtlasRecentWindow - 1 {
		a.Advance(1)
		setRects(a, hidpiScreen, smallRect)
	}
	if got, want := a.Allocations(), 1; got != want {
		t.Errorf("allocations: got %d, want %d", got, want)
	}
	if got := a.ImageSizes(); got[0] != sizes[0] {
		t.Errorf("image size: got %v, want %v", got[0], sizes[0])
	}
}

func TestStencilAtlasNoThrash(t *testing.T) {
	for _, period := range []int64{0, 1, 2, vector.AtlasRecentWindow / 2, vector.AtlasRecentWindow} {
		a := vector.NewStencilAtlas()
		// Alternate within a frame, or every period frames.
		for i := range 20 * vector.AtlasRecentWindow {
			r := smallRect
			if (period == 0 && i%2 == 0) || (period > 0 && int64(i)%period == 0) {
				r = largeRect
			}
			setRects(a, hidpiScreen, r)
			if period > 0 {
				a.Advance(1)
			}
		}
		if got, want := a.Allocations(), 1; got != want {
			t.Errorf("period %d: allocations: got %d, want %d", period, got, want)
		}
		a.Dispose()
	}
}

func TestStencilAtlasFreesUnusedImages(t *testing.T) {
	a := vector.NewStencilAtlas()
	defer a.Dispose()

	// Each path is too large to share an atlas image with another.
	dst := image.Rect(0, 0, 4093, 4093)
	three := []image.Rectangle{
		image.Rect(0, 0, 2100, 2100),
		image.Rect(100, 100, 2200, 2200),
		image.Rect(200, 200, 2300, 2300),
	}
	setRectsNoAA(a, dst, three...)
	if got, want := a.ActiveImageCount(), 3; got != want {
		t.Fatalf("active images: got %d, want %d", got, want)
	}

	// Alternating counts keep the images.
	for i := range 4 * vector.AtlasRecentWindow {
		a.Advance(1)
		if i%10 == 0 {
			setRectsNoAA(a, dst, three...)
		} else {
			setRectsNoAA(a, dst, three[0])
		}
		if got, want := len(a.ImageSizes()), 3; got != want {
			t.Fatalf("kept images while alternating: got %d, want %d", got, want)
		}
	}
	if got, want := a.Allocations(), 3; got != want {
		t.Errorf("allocations while alternating: got %d, want %d", got, want)
	}

	for range 3 * vector.AtlasRecentWindow {
		a.Advance(1)
		setRectsNoAA(a, dst, three[0])
	}
	if got, want := len(a.ImageSizes()), 1; got != want {
		t.Errorf("kept images: got %d, want %d", got, want)
	}
}

func TestStencilAtlasIdleFramesAge(t *testing.T) {
	a := vector.NewStencilAtlas()
	defer a.Dispose()

	setRects(a, hidpiScreen, largeRect)
	// Frames without any fill count as time too.
	a.Advance(3 * vector.AtlasRecentWindow)
	setRects(a, hidpiScreen, smallRect)
	if s := a.ImageSizes()[0]; s.X > 512 || s.Y > 512 {
		t.Errorf("image size: got %v, want at most 512x512", s)
	}
}

// TestFillAfterStencilShrink fills a large path, and then small ones over many frames, through
// the shared stencil atlas, and checks the pixels and that the stencil atlas shrank.
func TestFillAfterStencilShrink(t *testing.T) {
	const w, h = 2000, 1200
	dst := ggfx.NewImage(w, h)
	defer dst.Deallocate()

	vector.FillRect(dst, 0, 0, w, h, color.White, true)
	if got, want := dst.At(w-1, h-1), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Fatalf("large fill: got %v, want %v", got, want)
	}
	large := vector.StencilBytes()
	if large < 4*2*w*h {
		t.Fatalf("stencil bytes after a large fill: got %d, want at least %d", large, 4*2*w*h)
	}

	red := color.RGBA{0xff, 0, 0, 0xff}
	for i := range 3 * vector.AtlasRecentWindow {
		x := float32(i % 100 * 16)
		vector.FillRect(dst, x, 16, 16, 16, red, true)
		if got := dst.At(int(x)+8, 24); got != red {
			t.Fatalf("small fill %d: got %v, want %v", i, got, red)
		}
		// Frames are the stencil atlas's clock.
		if err := vector.NextFrame(); err != nil {
			t.Fatal(err)
		}
	}
	if got := vector.StencilBytes(); got*10 > large {
		t.Errorf("stencil bytes after small fills: got %d, want less than a tenth of %d", got, large)
	}

	vector.FillRect(dst, 0, 0, w, h, color.Black, true)
	if got, want := dst.At(w-1, h-1), (color.RGBA{0, 0, 0, 0xff}); got != want {
		t.Errorf("large fill after shrinking: got %v, want %v", got, want)
	}
}

func setRects(a *vector.StencilAtlas, dst image.Rectangle, rects ...image.Rectangle) {
	paths, bounds := rectPaths(rects...)
	a.SetPaths(dst, paths, bounds, true)
}

func setRectsNoAA(a *vector.StencilAtlas, dst image.Rectangle, rects ...image.Rectangle) {
	paths, bounds := rectPaths(rects...)
	a.SetPaths(dst, paths, bounds, false)
}

// TestRoundUpAtlasSize checks the sizes against the powers of 1.5 they are computed as with
// floating point, which is exact for sizes this small.
func TestRoundUpAtlasSize(t *testing.T) {
	for size := range 1 << 17 {
		want := 16
		if size >= 16 {
			want = int(math.Ceil(math.Pow(1.5, math.Ceil(math.Log(float64(size))/math.Log(1.5)))))
		}
		if got := vector.RoundUpAtlasSize(size); got != want {
			t.Fatalf("RoundUpAtlasSize(%d): got %d, want %d", size, got, want)
		}
	}
}

func TestStencilAtlasRowHeightResetsOnNewRow(t *testing.T) {
	// One tall row (2048px) followed by many short paths (32px) must fit on a single 4093x4093
	// atlas image because subsequent rows reset their height to 32px instead of keeping 2048px.
	dst := image.Rect(0, 0, 4093, 4093)
	var rects []image.Rectangle
	// Fill row 0 with two 2048x2048 regions.
	rects = append(rects, image.Rect(0, 0, 2048, 2048), image.Rect(0, 0, 2048, 2048))
	// Add 100 short 1024x32 regions (4 per row -> 25 rows * 32px = 800px, total height 2848 <= 4093).
	for range 100 {
		rects = append(rects, image.Rect(0, 0, 1024, 32))
	}
	a := vector.NewStencilAtlas()
	defer a.Dispose()
	setRectsNoAA(a, dst, rects...)
	if got := a.ActiveImageCount(); got != 1 {
		t.Errorf("ActiveImageCount = %d, want 1 (rows should not keep previous tall row height)", got)
	}
}

// TestStencilAtlasRegionsNotGrownWhenAllCached verifies that once transient atlas images expire,
// steady-state flushes where all paths hit the stencil cache do not grow or allocate atlasRegions.
func TestStencilAtlasRegionsNotGrownWhenAllCached(t *testing.T) {
	vector.ResetStencilCache()
	vector.ResetStencilAtlas()

	dst := ggfx.NewImage(256, 256)
	defer dst.Deallocate()

	paths := make([]*vector.Path, 30)
	for i := range paths {
		var p vector.Path
		x := float32(8 + (i%6)*36)
		y := float32(8 + (i/6)*40)
		p.MoveTo(x, y)
		p.LineTo(x+24, y)
		p.LineTo(x+12, y+24)
		p.Close()
		paths[i] = &p
	}

	drawAll := func() {
		for _, p := range paths {
			fillPath(dst, p, color.White, true, vector.FillRuleNonZero, ggfx.BlendSourceOver)
		}
		dst.At(0, 0)
	}

	// Warm twice so all 30 paths are admitted into the stencil cache.
	drawAll()
	drawAll()

	// Advance past AtlasRecentWindow while keeping cached paths alive so the transient atlas
	// expires and releases its atlasRegions backing slice.
	for i := range 2*vector.AtlasRecentWindow + 10 {
		if err := vector.NextFrame(); err != nil {
			t.Fatal(err)
		}
		if i%10 == 0 {
			drawAll()
		}
	}
	if got := vector.StencilAtlasRegionsCap(); got != 0 {
		t.Fatalf("StencilAtlasRegionsCap after atlas expiry = %d, want 0", got)
	}

	// Steady-state cached flush must leave atlasRegions capacity at 0 with 1 draw call and 0 switches.
	d0, s0 := vector.DrawCallCount(), vector.RenderTargetSwitchCount()
	drawAll()
	if got := vector.StencilAtlasRegionsCap(); got != 0 {
		t.Errorf("StencilAtlasRegionsCap after steady-state cached flush = %d, want 0", got)
	}
	if d, s := vector.DrawCallCount()-d0, vector.RenderTargetSwitchCount()-s0; d != 1 || s != 0 {
		t.Errorf("steady-state cached flush: got %d draws and %d switches, want 1 and 0", d, s)
	}
}
