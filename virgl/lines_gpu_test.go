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

//go:build windows || darwin || (linux && (amd64 || arm64))

package virgl

import (
	"encoding/binary"
	"image"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
)

// pixelCenter returns the clip coordinates of the center of the pixel (x, y) in a target of 8 x 8 pixels.
func pixelCenter(x, y int) [2]float32 {
	return [2]float32{(float32(x)+0.5)/4 - 1, (float32(y)+0.5)/4 - 1}
}

// TestDrawLinesAndPoints draws line lists and point lists of one pixel, with and without indexes. Each
// line runs through pixel centers, so the set of pixels does not depend on a rounding rule.
func TestDrawLinesAndPoints(t *testing.T) {
	// The last pixel of a line stays clear, because the end of a line is not part of it.
	row := func(y, x0, x1 int) []image.Point {
		var p []image.Point
		for x := x0; x < x1; x++ {
			p = append(p, image.Pt(x, y))
		}
		return p
	}
	vertices := [][2]float32{
		pixelCenter(1, 2), pixelCenter(6, 2), // a line in row 2
		pixelCenter(0, 5), pixelCenter(4, 5), // a line in row 5
	}
	cases := []struct {
		name    string
		mode    uint32
		cull    uint32 // the cull bits of the rasterizer word S0
		indexed bool
		want    []image.Point
	}{
		{name: "lines", mode: 1, want: append(row(2, 1, 6), row(5, 0, 4)...)},
		{name: "indexed line", mode: 1, indexed: true, want: row(5, 0, 4)},
		{name: "lines with both faces culled", mode: 1, cull: 3 << 8, want: append(row(2, 1, 6), row(5, 0, 4)...)},
		{name: "points", mode: 0, want: []image.Point{{X: 1, Y: 2}, {X: 6, Y: 2}, {X: 0, Y: 5}, {X: 4, Y: 5}}},
		{name: "indexed points", mode: 0, indexed: true, want: []image.Point{{X: 0, Y: 5}, {X: 4, Y: 5}}},
		{name: "points with both faces culled", mode: 0, cull: 3 << 8, want: []image.Point{{X: 1, Y: 2}, {X: 6, Y: 2}, {X: 0, Y: 5}, {X: 4, Y: 5}}},
	}
	forEachGPUDevice(t, func(t *testing.T, d gpu3d.Device) {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				dec := newDecoder(d)
				t.Cleanup(dec.Close)
				mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 8))
				mustCreateResource(t, dec, bufArgs(2, 96))
				mustCreateResource(t, dec, bufArgs(3, 4))
				var words []uint32
				for _, v := range vertices {
					words = append(words, floatWords(v[0], v[1], 1, 0, 0, 1)...)
				}
				putBytes(t, dec, bufBox(2, 0, 96), wordsToBytes(words))
				putBytes(t, dec, bufBox(3, 0, 4), binary.LittleEndian.AppendUint16([]byte{2, 0}, 3))
				mustSubmit(t, dec, flat(
					surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm),
					framebufferCmd(0, 1),
					clearCmd(4, [4]float32{0, 0, 0, 1}),
					shaderCmd(2, proto.StageVertex, drawVS), bindStageCmd(2, proto.StageVertex),
					shaderCmd(3, proto.StageFragment, drawFS), bindStageCmd(3, proto.StageFragment),
					blendCmd(4, 0, blendTarget(false, 0, 0, 15)), bindObjCmd(proto.ObjectBlend, 4),
					rasterizerCmd(5, c.cull), bindObjCmd(proto.ObjectRasterizer, 5),
					dsaCmd(6, 0, 0), bindObjCmd(proto.ObjectDSA, 6),
					vertexElementsCmd(7,
						[4]uint32{0, 0, 0, proto.FormatR32G32Float},
						[4]uint32{8, 0, 0, proto.FormatR32G32B32A32Float}),
					bindObjCmd(proto.ObjectVertexElements, 7),
					viewportCmd(4, 4, 0.5, 4, 4, 0.5),
					setVertexBuffersCmd([3]uint32{24, 0, 2})))
				if c.indexed {
					mustSubmit(t, dec, flat(setIndexBufferCmd(3, 2, 0), drawCmd(0, 2, c.mode, 1, 1, 0, 0, 0, 0, 0, 0, 0)))
				} else {
					mustSubmit(t, dec, drawCmd(0, 4, c.mode, 0, 1, 0, 0, 0, 0, 0, 0, 0))
				}
				wantImage(t, c.name, readScene(t, dec), 8, func(x, y int) [4]byte {
					if slices.Contains(c.want, image.Pt(x, y)) {
						return [4]byte{255, 0, 0, 255}
					}
					return [4]byte{0, 0, 0, 255}
				}, 2)
			})
		}
	})
}
