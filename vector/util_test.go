// Copyright 2023 The Ebitengine Authors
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
	t "github.com/ironpark/ggfx/internal/testing"
	"github.com/ironpark/ggfx/vector"
)

func TestMain(m *testing.M) {
	t.MainInFrame(m)
}

// Issue #2589
func TestLine0(t *testing.T) {
	dst := ggfx.NewImage(16, 16)
	vector.StrokeLine(dst, 0, 0, 0, 0, 2, color.White, true)
	if got, want := dst.At(0, 0), (color.RGBA{}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

// Issue #3270
func TestStrokeRectAntiAlias(t *testing.T) {
	dst := ggfx.NewImage(16, 16)
	vector.StrokeRect(dst, 0, 0, 16, 16, 2, color.White, true)
	if got, want := dst.At(5, 5), (color.RGBA{}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

// Issue #3330
func TestFillRectSubImage(t *testing.T) {
	dst := ggfx.NewImage(16, 16)

	dst2 := dst.SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image)
	vector.FillRect(dst2, 0, 0, 8, 8, color.White, true)
	if got, want := dst.At(5, 5), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst2.At(5, 5), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	dst3 := dst2.SubImage(image.Rect(4, 4, 8, 8)).(*ggfx.Image)
	vector.FillRect(dst3, 4, 4, 4, 4, color.Black, true)
	if got, want := dst.At(5, 5), (color.RGBA{0x00, 0x00, 0x00, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst2.At(5, 5), (color.RGBA{0x00, 0x00, 0x00, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst3.At(5, 5), (color.RGBA{0x00, 0x00, 0x00, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

// Issue #3330
func TestFillCircleSubImage(t *testing.T) {
	dst := ggfx.NewImage(16, 16)

	dst2 := dst.SubImage(image.Rect(0, 0, 8, 8)).(*ggfx.Image)
	vector.FillCircle(dst2, 4, 4, 4, color.White, true)
	if got, want := dst.At(5, 5), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst2.At(5, 5), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	dst3 := dst2.SubImage(image.Rect(4, 4, 8, 8)).(*ggfx.Image)
	vector.FillCircle(dst3, 6, 6, 4, color.Black, true)
	if got, want := dst.At(5, 5), (color.RGBA{0x00, 0x00, 0x00, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst2.At(5, 5), (color.RGBA{0x00, 0x00, 0x00, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst3.At(5, 5), (color.RGBA{0x00, 0x00, 0x00, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

func TestCircleVertexCount(t *testing.T) {
	tests := []struct {
		name   string
		radius float32
		want   int
	}{
		{
			name:   "negative",
			radius: -1,
		},
		{
			name: "zero",
		},
		{
			name:   "tiny positive",
			radius: 1e-6,
			want:   4,
		},
		{
			name:   "small",
			radius: 0.5,
			want:   4,
		},
		{
			name:   "ordinary",
			radius: 100,
			want:   315,
		},
		{
			name:   "huge",
			radius: 1e9,
			want:   8192,
		},
		{
			name:   "positive infinity",
			radius: float32(math.Inf(1)),
		},
		{
			name:   "negative infinity",
			radius: float32(math.Inf(-1)),
		},
		{
			name:   "NaN",
			radius: float32(math.NaN()),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := vector.CircleVertexCount(test.radius); got != test.want {
				t.Errorf("CircleVertexCount(%v): got %d, want %d", test.radius, got, test.want)
			}
		})
	}
}

// Issue #3357
func TestFillRects(t *testing.T) {
	dsts := []*ggfx.Image{
		ggfx.NewImage(1920, 1080),
		ggfx.NewImage(1920, 1080),
	}
	for _, dst := range dsts {
		defer dst.Deallocate()
	}

	for i, antialias := range []bool{true, false} {
		dst := dsts[i]
		vector.FillRect(dst, 593, -609, 1144, 1969, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
		vector.FillRect(dst, 613, -146, 1124, 446, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
		vector.FillRect(dst, 634, -80, 1103, 190, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
		vector.FillRect(dst, 634, 110, 1103, 190, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
		vector.FillRect(dst, 613, 300, 1124, 998, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
		vector.FillRect(dst, 634, 433, 1104, 865, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
		vector.FillRect(dst, 654, 495, 1084, 741, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
		vector.FillRect(dst, 674, 592, 1063, 644, color.RGBA{0x10, 0x00, 0x00, 0x10}, antialias)
	}

	got := dsts[0].At(800, 0)
	want := dsts[1].At(800, 0)
	if got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

// Issue #3377
func TestFillRectOnBigImage(t *testing.T) {
	dst := ggfx.NewImage(3000, 3000)
	defer dst.Deallocate()

	vector.FillRect(dst, 0, 0, 3000, 3000, color.White, true)
	if got, want := dst.At(0, 0), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst.At(2980, 0), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst.At(0, 2980), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
	if got, want := dst.At(2980, 2980), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

// nil options should be treated as the zero values, as FillPath does.
func TestStrokePathNilOptions(t *testing.T) {
	dst := ggfx.NewImage(16, 16)
	defer dst.Deallocate()

	var path vector.Path
	path.MoveTo(4, 4)
	path.LineTo(12, 12)
	vector.StrokePath(dst, &path, nil, nil)

	// A zero-width stroke renders nothing.
	if got, want := dst.At(8, 8), (color.RGBA{}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

func TestStrokePathKeepsSourcePath(t *testing.T) {
	dst := ggfx.NewImage(16, 16)
	defer dst.Deallocate()

	var path vector.Path
	path.MoveTo(1, 1)
	// A redundant line.
	path.LineTo(1, 1)
	path.LineTo(15, 1)
	// A cusp.
	path.QuadTo(15, 8, 15, 1)
	// A collinear curve.
	path.QuadTo(8, 1, 1, 1)
	path.Close()
	path.MoveTo(2, 2)
	// A single point.
	path.QuadTo(2, 2, 2, 2)

	// StrokePath must not modify the given path.
	want := vector.PathOperationsString(&path)
	vector.StrokePath(dst, &path, &vector.StrokeOptions{Width: 2}, nil)
	if got := vector.PathOperationsString(&path); got != want {
		t.Errorf("got:\n%v\nwant:\n%v", got, want)
	}
}

func TestStrokeCircleThickStrokeNonAntiAlias(t *testing.T) {
	dst := ggfx.NewImage(64, 64)
	defer dst.Deallocate()
	vector.StrokeCircle(dst, 32, 32, 10, 10, color.White, false)
	if got, want := dst.At(32, 32), (color.RGBA{}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}

	dst2 := ggfx.NewImage(64, 64)
	defer dst2.Deallocate()
	vector.StrokeCircle(dst2, 32, 32, 10, 20, color.White, false)
	if got, want := dst2.At(32, 32), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("got: %v, want: %v", got, want)
	}
}

func TestStrokePathNilAndDegenerateUtils(t *testing.T) {
	dst := ggfx.NewImage(32, 32)
	defer dst.Deallocate()

	// Must not panic on nil path.
	vector.StrokePath(dst, nil, &vector.StrokeOptions{Width: 4}, nil)

	// Degenerate non-AA strokes must draw nothing.
	vector.StrokeLine(dst, 4, 4, 28, 4, -2, color.White, false)
	vector.StrokeLine(dst, 4, 4, 28, 4, 0, color.White, false)
	vector.StrokeRect(dst, 16, 16, 0, 0, 4, color.White, false)
	vector.StrokeCircle(dst, 16, 16, 0, 4, color.White, false)
	vector.StrokeCircle(dst, 16, 16, -2, 8, color.White, false)
	for y := range 32 {
		for x := range 32 {
			if got := dst.At(x, y).(color.RGBA); got != (color.RGBA{}) {
				t.Fatalf("unexpected pixel at (%d, %d): %v", x, y, got)
			}
		}
	}

	// Negative width/height StrokeRect must normalize to the same stroked outline as positive.
	dstNeg := ggfx.NewImage(32, 32)
	defer dstNeg.Deallocate()
	dstPos := ggfx.NewImage(32, 32)
	defer dstPos.Deallocate()
	vector.StrokeRect(dstNeg, 24, 24, -16, -16, 2, color.White, false)
	vector.StrokeRect(dstPos, 8, 8, 16, 16, 2, color.White, false)
	for y := range 32 {
		for x := range 32 {
			if dstNeg.At(x, y) != dstPos.At(x, y) {
				t.Fatalf("StrokeRect negative mismatch at (%d,%d): got %v, want %v", x, y, dstNeg.At(x, y), dstPos.At(x, y))
			}
		}
	}
}

func TestNonAANumericalStabilityAndTinyCircles(t *testing.T) {
	nan := float32(math.NaN())
	posInf := float32(math.Inf(1))
	negInf := float32(math.Inf(-1))
	big := float32(3e38) // big + big overflows float32 to +Inf

	dst := ggfx.NewImage(32, 32)
	defer dst.Deallocate()

	// All non-finite and float32-overflowing non-AA calls must safely draw nothing without panic.
	badVals := []float32{nan, posInf, negInf}
	for _, bad := range badVals {
		vector.StrokeLine(dst, bad, 4, 28, 4, 2, color.White, false)
		vector.StrokeLine(dst, 4, bad, 28, 4, 2, color.White, false)
		vector.StrokeLine(dst, 4, 4, bad, 4, 2, color.White, false)
		vector.StrokeLine(dst, 4, 4, 28, bad, 2, color.White, false)
		vector.StrokeLine(dst, 4, 4, 28, 4, bad, color.White, false)

		vector.FillRect(dst, bad, 4, 10, 10, color.White, false)
		vector.FillRect(dst, 4, bad, 10, 10, color.White, false)
		vector.FillRect(dst, 4, 4, bad, 10, color.White, false)
		vector.FillRect(dst, 4, 4, 10, bad, color.White, false)

		vector.StrokeRect(dst, bad, 4, 10, 10, 2, color.White, false)
		vector.StrokeRect(dst, 4, bad, 10, 10, 2, color.White, false)
		vector.StrokeRect(dst, 4, 4, bad, 10, 2, color.White, false)
		vector.StrokeRect(dst, 4, 4, 10, bad, 2, color.White, false)
		vector.StrokeRect(dst, 4, 4, 10, 10, bad, color.White, false)

		vector.FillCircle(dst, bad, 16, 8, color.White, false)
		vector.FillCircle(dst, 16, bad, 8, color.White, false)
		vector.FillCircle(dst, 16, 16, bad, color.White, false)

		vector.StrokeCircle(dst, bad, 16, 8, 2, color.White, false)
		vector.StrokeCircle(dst, 16, bad, 8, 2, color.White, false)
		vector.StrokeCircle(dst, 16, 16, bad, 2, color.White, false)
		vector.StrokeCircle(dst, 16, 16, 8, bad, color.White, false)
	}

	// Intermediate float32 overflow cases: x+width, cx±r, r+strokeWidth/2, x1-x0.
	vector.StrokeLine(dst, -big, 16, big, 16, 4, color.White, false)
	vector.StrokeLine(dst, 16, -big, 16, big, 4, color.White, false)
	vector.FillRect(dst, big, 0, big, 10, color.White, false)
	vector.FillRect(dst, 0, big, 10, big, color.White, false)
	vector.FillRect(dst, 4, 4, 0, 10, color.White, false)
	vector.FillRect(dst, 4, 4, 10, 0, color.White, false)
	vector.StrokeRect(dst, big, 0, big, 10, 4, color.White, false)
	vector.StrokeRect(dst, -big, 0, -big, 10, 4, color.White, false)
	vector.StrokeRect(dst, 0, 0, big, 10, big, color.White, false)
	vector.FillCircle(dst, big, 16, big, color.White, false)
	vector.FillCircle(dst, -big, 16, big, color.White, false)
	vector.FillCircle(dst, 16, big, big, color.White, false)
	vector.StrokeCircle(dst, 16, 16, big, big, color.White, false)
	vector.StrokeCircle(dst, big, 16, big/2, big, color.White, false)

	for y := range 32 {
		for x := range 32 {
			if got := dst.At(x, y).(color.RGBA); got != (color.RGBA{}) {
				t.Fatalf("non-finite/overflow non-AA call drew pixel at (%d,%d): %v", x, y, got)
			}
		}
	}

	// Tiny positive circles must have >= 4 vertices and draw cleanly (r=0.8 covers center pixel).
	if got := vector.CircleVertexCount(math.SmallestNonzeroFloat32); got != 4 {
		t.Errorf("CircleVertexCount(SmallestNonzeroFloat32) = %d, want 4", got)
	}
	if got := vector.CircleVertexCount(0.5); got != 4 {
		t.Errorf("CircleVertexCount(0.5) = %d, want 4", got)
	}
	vector.FillCircle(dst, 16.5, 16.5, 0.8, color.White, false)
	if got, want := dst.At(16, 16), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("tiny non-AA FillCircle center pixel = %v, want %v", got, want)
	}

	dst2 := ggfx.NewImage(32, 32)
	defer dst2.Deallocate()
	vector.StrokeCircle(dst2, 16.5, 16.5, 0.4, 1.0, color.White, false)
	if got, want := dst2.At(16, 16), (color.RGBA{0xff, 0xff, 0xff, 0xff}); got != want {
		t.Errorf("tiny non-AA StrokeCircle center pixel = %v, want %v", got, want)
	}
}

func TestAntiAliasUtilGuardsAndThickStrokes(t *testing.T) {
	white := color.RGBA{0xff, 0xff, 0xff, 0xff}

	t.Run("AA StrokeCircle thick stroke solid center", func(t *testing.T) {
		for _, sw := range []float32{20, 24, 30} {
			dst := ggfx.NewImage(64, 64)
			vector.StrokeCircle(dst, 32, 32, 10, sw, color.White, true)
			for _, pt := range []image.Point{{32, 32}, {30, 30}, {34, 34}, {32, 24}, {40, 32}} {
				if got := dst.At(pt.X, pt.Y).(color.RGBA); got != white {
					t.Errorf("StrokeCircle(r=10, sw=%v, aa=true) at %v = %v, want %v", sw, pt, got, white)
				}
			}
			// Outer radius is 10 + sw/2, so 3 pixels past outer edge must remain empty.
			outX := 32 + int(10+sw/2) + 3
			if outX < 64 {
				if got := dst.At(outX, 32).(color.RGBA); got != (color.RGBA{}) {
					t.Errorf("StrokeCircle(r=10, sw=%v, aa=true) outside at (%d, 32) = %v, want empty", sw, outX, got)
				}
			}
			dst.Deallocate()
		}
	})

	t.Run("AA StrokeRect thick stroke solid center and negative size normalization", func(t *testing.T) {
		cases := []struct {
			name             string
			x, y, w, h, sw   float32
			normX, normY     float32
			normW, normH     float32
			centerX, centerY int
		}{
			{
				name: "sw > 2*w and sw > 2*h",
				x:    28, y: 28, w: 8, h: 8, sw: 24,
				normX: 28, normY: 28, normW: 8, normH: 8,
				centerX: 32, centerY: 32,
			},
			{
				name: "sw >= w only",
				x:    28, y: 20, w: 8, h: 24, sw: 10,
				normX: 28, normY: 20, normW: 8, normH: 24,
				centerX: 32, centerY: 32,
			},
			{
				name: "sw >= h only",
				x:    20, y: 28, w: 24, h: 8, sw: 10,
				normX: 20, normY: 28, normW: 24, normH: 8,
				centerX: 32, centerY: 32,
			},
			{
				name: "negative w and h thick stroke",
				x:    36, y: 36, w: -8, h: -8, sw: 24,
				normX: 28, normY: 28, normW: 8, normH: 8,
				centerX: 32, centerY: 32,
			},
		}
		for _, tc := range cases {
			dst := ggfx.NewImage(64, 64)
			ref := ggfx.NewImage(64, 64)
			vector.StrokeRect(dst, tc.x, tc.y, tc.w, tc.h, tc.sw, color.White, true)
			vector.StrokeRect(ref, tc.normX, tc.normY, tc.normW, tc.normH, tc.sw, color.White, true)

			if got := dst.At(tc.centerX, tc.centerY).(color.RGBA); got != white {
				t.Errorf("%s: center (%d, %d) = %v, want %v", tc.name, tc.centerX, tc.centerY, got, white)
			}
			for y := range 64 {
				for x := range 64 {
					if dst.At(x, y) != ref.At(x, y) {
						t.Fatalf("%s: pixel mismatch vs normalized at (%d, %d): got %v, want %v", tc.name, x, y, dst.At(x, y), ref.At(x, y))
					}
				}
			}
			dst.Deallocate()
			ref.Deallocate()
		}

		// Thin AA StrokeRect with negative width/height must match normalized positive rect.
		dstNeg := ggfx.NewImage(32, 32)
		defer dstNeg.Deallocate()
		dstPos := ggfx.NewImage(32, 32)
		defer dstPos.Deallocate()
		vector.StrokeRect(dstNeg, 24, 24, -16, -16, 2, color.White, true)
		vector.StrokeRect(dstPos, 8, 8, 16, 16, 2, color.White, true)
		for y := range 32 {
			for x := range 32 {
				if dstNeg.At(x, y) != dstPos.At(x, y) {
					t.Fatalf("thin AA StrokeRect negative mismatch at (%d, %d): got %v, want %v", x, y, dstNeg.At(x, y), dstPos.At(x, y))
				}
			}
		}
	})

	t.Run("AA invalid, non-positive, non-finite, and overflowing inputs draw nothing", func(t *testing.T) {
		nan := float32(math.NaN())
		posInf := float32(math.Inf(1))
		negInf := float32(math.Inf(-1))
		big := float32(3e38)

		dst := ggfx.NewImage(32, 32)
		defer dst.Deallocate()

		// Non-positive radii and degenerate inputs.
		vector.FillRect(dst, 4, 4, 0, 10, color.White, true)
		vector.FillRect(dst, 4, 4, 10, 0, color.White, true)
		vector.FillCircle(dst, 16, 16, 0, color.White, true)
		vector.FillCircle(dst, 16, 16, -10, color.White, true)
		vector.StrokeCircle(dst, 16, 16, 0, 4, color.White, true)
		vector.StrokeCircle(dst, 16, 16, -10, 4, color.White, true)
		vector.StrokeCircle(dst, 16, 16, 8, 0, color.White, true)
		vector.StrokeCircle(dst, 16, 16, 8, -4, color.White, true)
		vector.StrokeRect(dst, 16, 16, 0, 0, 4, color.White, true)
		vector.StrokeRect(dst, 8, 8, 16, 16, 0, color.White, true)
		vector.StrokeRect(dst, 8, 8, 16, 16, -4, color.White, true)

		// Non-finite inputs.
		for _, bad := range []float32{nan, posInf, negInf} {
			vector.FillRect(dst, bad, 4, 10, 10, color.White, true)
			vector.FillRect(dst, 4, bad, 10, 10, color.White, true)
			vector.FillRect(dst, 4, 4, bad, 10, color.White, true)
			vector.FillRect(dst, 4, 4, 10, bad, color.White, true)

			vector.FillCircle(dst, bad, 16, 8, color.White, true)
			vector.FillCircle(dst, 16, bad, 8, color.White, true)
			vector.FillCircle(dst, 16, 16, bad, color.White, true)

			vector.StrokeCircle(dst, bad, 16, 8, 2, color.White, true)
			vector.StrokeCircle(dst, 16, bad, 8, 2, color.White, true)
			vector.StrokeCircle(dst, 16, 16, bad, 2, color.White, true)
			vector.StrokeCircle(dst, 16, 16, 8, bad, color.White, true)

			vector.StrokeRect(dst, bad, 4, 10, 10, 2, color.White, true)
			vector.StrokeRect(dst, 4, bad, 10, 10, 2, color.White, true)
			vector.StrokeRect(dst, 4, 4, bad, 10, 2, color.White, true)
			vector.StrokeRect(dst, 4, 4, 10, bad, 2, color.White, true)
			vector.StrokeRect(dst, 4, 4, 10, 10, bad, color.White, true)
		}

		// Float32 overflow cases.
		vector.FillRect(dst, big, 0, big, 10, color.White, true)
		vector.FillRect(dst, 0, big, 10, big, color.White, true)
		vector.FillCircle(dst, big, 16, big, color.White, true)
		vector.FillCircle(dst, -big, 16, big, color.White, true)
		vector.FillCircle(dst, 16, big, big, color.White, true)
		vector.StrokeCircle(dst, 16, 16, big, big, color.White, true)
		vector.StrokeCircle(dst, big, 16, big/2, big, color.White, true)
		vector.StrokeRect(dst, big, 0, big, 10, 4, color.White, true)
		vector.StrokeRect(dst, -big, 0, -big, 10, 4, color.White, true)
		vector.StrokeRect(dst, 0, 0, big, 10, big, color.White, true)

		for y := range 32 {
			for x := range 32 {
				if got := dst.At(x, y).(color.RGBA); got != (color.RGBA{}) {
					t.Fatalf("AA guard failed: unexpected pixel at (%d, %d): %v", x, y, got)
				}
			}
		}
	})
}

func TestNonAACircleAccuracySmallAndLarge(t *testing.T) {
	white := color.RGBA{0xff, 0xff, 0xff, 0xff}

	t.Run("small circle fill and stroke", func(t *testing.T) {
		const (
			cx = 32.0
			cy = 32.0
			r  = 20.0
			sw = 6.0
		)
		fillDst := ggfx.NewImage(64, 64)
		defer fillDst.Deallocate()
		vector.FillCircle(fillDst, cx, cy, r, color.White, false)

		strokeDst := ggfx.NewImage(64, 64)
		defer strokeDst.Deallocate()
		vector.StrokeCircle(strokeDst, cx, cy, r, sw, color.White, false)

		if got := fillDst.At(32, 32).(color.RGBA); got != white {
			t.Errorf("small FillCircle center = %v, want %v", got, white)
		}
		if got := strokeDst.At(32, 32).(color.RGBA); got != (color.RGBA{}) {
			t.Errorf("small StrokeCircle center = %v, want empty", got)
		}

		for deg := 0; deg < 360; deg += 15 {
			rad := float64(deg) * math.Pi / 180
			cos, sin := math.Cos(rad), math.Sin(rad)

			// FillCircle: inside at r-2, outside at r+2.
			inX, inY := int(math.Floor(cx+(r-2)*cos)), int(math.Floor(cy+(r-2)*sin))
			if got := fillDst.At(inX, inY).(color.RGBA); got != white {
				t.Errorf("small FillCircle deg=%d interior (%d,%d) = %v, want %v", deg, inX, inY, got, white)
			}
			outX, outY := int(math.Floor(cx+(r+2)*cos)), int(math.Floor(cy+(r+2)*sin))
			if got := fillDst.At(outX, outY).(color.RGBA); got != (color.RGBA{}) {
				t.Errorf("small FillCircle deg=%d exterior (%d,%d) = %v, want empty", deg, outX, outY, got)
			}

			// StrokeCircle: ring at r, empty inside at r-sw/2-2, empty outside at r+sw/2+2.
			ringX, ringY := int(math.Floor(cx+r*cos)), int(math.Floor(cy+r*sin))
			if got := strokeDst.At(ringX, ringY).(color.RGBA); got != white {
				t.Errorf("small StrokeCircle deg=%d ring (%d,%d) = %v, want %v", deg, ringX, ringY, got, white)
			}
			holeX, holeY := int(math.Floor(cx+(r-sw/2-2)*cos)), int(math.Floor(cy+(r-sw/2-2)*sin))
			if got := strokeDst.At(holeX, holeY).(color.RGBA); got != (color.RGBA{}) {
				t.Errorf("small StrokeCircle deg=%d hole (%d,%d) = %v, want empty", deg, holeX, holeY, got)
			}
			extX, extY := int(math.Floor(cx+(r+sw/2+2)*cos)), int(math.Floor(cy+(r+sw/2+2)*sin))
			if got := strokeDst.At(extX, extY).(color.RGBA); got != (color.RGBA{}) {
				t.Errorf("small StrokeCircle deg=%d exterior (%d,%d) = %v, want empty", deg, extX, extY, got)
			}
		}
	})

	t.Run("large circle r=5000 (8192 vertices) boundary accuracy across all octants", func(t *testing.T) {
		const (
			r  = 5000.0
			sw = 10.0
		)
		if got := vector.CircleVertexCount(r); got != 8192 {
			t.Fatalf("CircleVertexCount(%v) = %d, want 8192", r, got)
		}

		// Position the r=5000 circle so each octant boundary point lands at (32, 32) on a 64x64 image,
		// verifying incremental rotation and periodic re-anchoring do not drift across 8192 vertices.
		for oct := range 8 {
			theta := float64(oct) * math.Pi / 4
			cos, sin := math.Cos(theta), math.Sin(theta)
			cx := float32(32.5 - r*cos)
			cy := float32(32.5 - r*sin)

			fillDst := ggfx.NewImage(64, 64)
			vector.FillCircle(fillDst, cx, cy, r, color.White, false)
			inX, inY := int(math.Floor(32.5-4*cos)), int(math.Floor(32.5-4*sin))
			outX, outY := int(math.Floor(32.5+4*cos)), int(math.Floor(32.5+4*sin))
			if got := fillDst.At(inX, inY).(color.RGBA); got != white {
				t.Errorf("large FillCircle oct=%d interior (%d,%d) = %v, want %v", oct, inX, inY, got, white)
			}
			if got := fillDst.At(outX, outY).(color.RGBA); got != (color.RGBA{}) {
				t.Errorf("large FillCircle oct=%d exterior (%d,%d) = %v, want empty", oct, outX, outY, got)
			}
			fillDst.Deallocate()

			strokeDst := ggfx.NewImage(64, 64)
			vector.StrokeCircle(strokeDst, cx, cy, r, sw, color.White, false)
			if got := strokeDst.At(32, 32).(color.RGBA); got != white {
				t.Errorf("large StrokeCircle oct=%d ring (32,32) = %v, want %v", oct, got, white)
			}
			holeX, holeY := int(math.Floor(32.5-9*cos)), int(math.Floor(32.5-9*sin))
			extX, extY := int(math.Floor(32.5+9*cos)), int(math.Floor(32.5+9*sin))
			if got := strokeDst.At(holeX, holeY).(color.RGBA); got != (color.RGBA{}) {
				t.Errorf("large StrokeCircle oct=%d hole (%d,%d) = %v, want empty", oct, holeX, holeY, got)
			}
			if got := strokeDst.At(extX, extY).(color.RGBA); got != (color.RGBA{}) {
				t.Errorf("large StrokeCircle oct=%d exterior (%d,%d) = %v, want empty", oct, extX, extY, got)
			}
			strokeDst.Deallocate()
		}
	})
}
