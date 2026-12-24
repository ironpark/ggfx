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

package render_test

import (
	"image/color"
	"os"
	"os/exec"
	"runtime"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/render"
	"github.com/ironpark/ggfx/vector"
)

// fillPolygon fills a polygon about w pixels wide and 40 pixels high to dst, which covers (8, 20).
// kind tells one polygon from another.
func fillPolygon(dst *ggfx.Image, w, kind int) {
	var p vector.Path
	p.MoveTo(1, 1)
	p.LineTo(float32(w)-1, 2+float32(kind)/8)
	p.LineTo(float32(w)-2, 39)
	p.LineTo(2, 38)
	p.Close()
	op := &vector.DrawPathOptions{AntiAlias: true}
	op.ColorScale.ScaleWithColor(color.White)
	vector.FillPath(dst, &p, nil, op)
}

// A frame that fails must not lose for good what vector keeps on the GPU between the frames.
func TestVectorAfterLostFrame(t *testing.T) {
	wide := ggfx.MaxImageSize()/2 + 16
	for _, tc := range []struct {
		name string
		w, h int
		// before draws the frames before the one that is lost, whose draws are lost.
		before []func(dst *ggfx.Image)
		lost   func(dst *ggfx.Image)
		// after draws the i-th frame after that.
		after func(dst *ggfx.Image, i int)
	}{
		{
			name: "atlas",
			w:    900, h: 48,
			lost: func(dst *ggfx.Image) { fillPolygon(dst, 900, 0) },
			// A path filled again would be on a cache page instead.
			after: func(dst *ggfx.Image, i int) { fillPolygon(dst, 900, 1+i) },
		},
		{
			name: "new cache page",
			w:    300, h: 48,
			before: []func(dst *ggfx.Image){func(dst *ggfx.Image) { fillPolygon(dst, 300, 1) }},
			lost:   func(dst *ggfx.Image) { fillPolygon(dst, 300, 1) },
			after:  func(dst *ggfx.Image, _ int) { fillPolygon(dst, 300, 1) },
		},
		{
			name: "kept cache page",
			w:    200, h: 48,
			before: []func(dst *ggfx.Image){
				func(dst *ggfx.Image) { fillPolygon(dst, 200, 2) },
				func(dst *ggfx.Image) { fillPolygon(dst, 200, 2); fillPolygon(dst, 200, 3) },
			},
			lost:  func(dst *ggfx.Image) { fillPolygon(dst, 200, 3) },
			after: func(dst *ggfx.Image, _ int) { fillPolygon(dst, 200, 3) },
		},
		{
			name: "tiles",
			w:    wide, h: 48,
			lost:  func(dst *ggfx.Image) { fillPolygon(dst, wide, 4) },
			after: func(dst *ggfx.Image, _ int) { fillPolygon(dst, wide, 4) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := ggfx.NewImage(tc.w, tc.h)
			defer dst.Deallocate()
			dst.Fill(color.Black)
			for _, f := range tc.before {
				f(dst)
				render.NextFrameForTesting(t)
			}
			// What the frame's start queued is not to be lost with it.
			dst.At(0, 0)

			tc.lost(dst)
			// The use of dst fills the paths pending for it.
			ggfx.NewImage(tc.w, tc.h).DrawImage(dst, nil)
			render.LoseFrameForTesting(t)

			for i := range 2 {
				dst.Fill(color.Black)
				tc.after(dst, i)
				if got, want := dst.At(8, 20), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
					t.Errorf("frame %d after the lost one: got: %v, want: %v", i+1, got, want)
				}
				render.NextFrameForTesting(t)
			}
		})
	}
}

// The first frame makes the images that the packages draw their fills from.
func TestFillsAfterLostFirstFrame(t *testing.T) {
	const env = "GGFX_TEST_LOSE_FIRST_FRAME"
	if os.Getenv(env) == "" {
		if runtime.GOOS == "js" {
			t.Skip("no process of its own can be started")
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestFillsAfterLostFirstFrame$", "-test.v")
		cmd.Env = append(os.Environ(), env+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
		return
	}

	render.LoseFrameForTesting(t)
	want := color.RGBA{0xff, 0xff, 0xff, 0xff}
	for i := range 2 {
		dst := ggfx.NewImage(16, 16)
		dst.Fill(color.White)
		if got := dst.At(8, 8); got != want {
			t.Errorf("frame %d after the lost one: Fill: got: %v, want: %v", i+1, got, want)
		}
		dst.Fill(color.Black)
		vector.FillRect(dst, 0, 0, 16, 16, color.White, false)
		if got := dst.At(8, 8); got != want {
			t.Errorf("frame %d after the lost one: FillRect: got: %v, want: %v", i+1, got, want)
		}
		render.NextFrameForTesting(t)
	}
}
