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

package graphics_test

import (
	"math"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
)

func TestQuadInstanceMatchesExpandedVerticesBitForBit(t *testing.T) {
	cases := []struct {
		name           string
		sx0, sy0       float32
		sx1, sy1       float32
		a, d, tx, ty   float32
		dx, dy, sx, sy float32
		cr, cg, cb, ca float32
	}{
		{"identity", 0, 0, 16, 24, 1, 1, 10, 20, 4, 8, 2, 6, 1, 1, 1, 1},
		{"fractional", 3, 5, 19, 27, 1.5, 2.25, 10.35, -4.65, 12, 16, 32, 64, 0.25, 0.5, 0.75, 0.9},
		{"negative_flip", 1, 2, 17, 18, -1, -2, 40.2, 50.8, 0, 0, 10, 20, 0.8, 0.4, 0.2, 0.8},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var want [4 * graphics.VertexFloatCount]float32
			graphics.QuadVerticesFromSrcAndMatrix(want[:], tc.sx0, tc.sy0, tc.sx1, tc.sy1, tc.a, 0, 0, tc.d, tc.tx, tc.ty, tc.cr, tc.cg, tc.cb, tc.ca)
			graphics.TranslateVertices(want[:], tc.dx, tc.dy, tc.sx, tc.sy)

			q := graphics.QuadInstanceFromSrcAndScale(tc.sx0, tc.sy0, tc.sx1, tc.sy1, tc.a, tc.d, tc.tx, tc.ty, tc.cr, tc.cg, tc.cb, tc.ca)
			qs := []graphics.QuadInstance{q}
			graphics.TranslateQuadInstances(qs, tc.dx, tc.dy, tc.sx, tc.sy)

			var got [4 * graphics.VertexFloatCount]float32
			graphics.ExpandQuadInstances(got[:], qs)

			for i := range want {
				if math.Float32bits(got[i]) != math.Float32bits(want[i]) {
					t.Fatalf("float[%d]: got %v (%#x), want %v (%#x)", i, got[i], math.Float32bits(got[i]), want[i], math.Float32bits(want[i]))
				}
			}
		})
	}
}
