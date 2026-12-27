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

package graphics

import "unsafe"

// QuadInstanceFloatCount is the number of float32 elements in one QuadInstance.
const QuadInstanceFloatCount = 12

// QuadInstanceBytes is the size of one QuadInstance in bytes (48 bytes, 16-byte aligned).
const QuadInstanceBytes = QuadInstanceFloatCount * 4

// QuadInstance describes one axis-aligned textured quad for index-free instanced rendering.
// Its corner positions match QuadVerticesFromSrcAndMatrix bit for bit so GPU vertex expansion
// via vertex_id (0..3) produces identical output to 4 expanded vertices + 6 indices while using
// 4.5x less memory and no index buffer.
type QuadInstance struct {
	DstX0, DstY0, DstX1, DstY1     float32
	SrcX0, SrcY0, SrcX1, SrcY1     float32
	ColorR, ColorG, ColorB, ColorA float32
}

var _ [unsafe.Sizeof(QuadInstance{}) - QuadInstanceBytes]struct{}
var _ [QuadInstanceBytes - unsafe.Sizeof(QuadInstance{})]struct{}

// QuadInstanceFromSrcAndScale builds a QuadInstance for an axis-aligned transform (b == 0, c == 0)
// matching QuadVerticesFromSrcAndMatrix(dst, sx0, sy0, sx1, sy1, a, 0, 0, d, tx, ty, cr, cg, cb, ca).
func QuadInstanceFromSrcAndScale(sx0, sy0, sx1, sy1, a, d, tx, ty, cr, cg, cb, ca float32) QuadInstance {
	x := sx1 - sx0
	y := sy1 - sy0
	return QuadInstance{
		DstX0:  adjustDestinationPixel(tx),
		DstY0:  adjustDestinationPixel(ty),
		DstX1:  adjustDestinationPixel(a*x + tx),
		DstY1:  adjustDestinationPixel(d*y + ty),
		SrcX0:  sx0,
		SrcY0:  sy0,
		SrcX1:  sx1,
		SrcY1:  sy1,
		ColorR: cr,
		ColorG: cg,
		ColorB: cb,
		ColorA: ca,
	}
}

// quadSIMDMinCount is the minimum number of QuadInstances for which SIMD translation beats Go.
const quadSIMDMinCount = 4

// TranslateQuadInstances adds (dx, dy) to every destination corner and (sx, sy) to every source
// corner of quads in place.
func TranslateQuadInstances(quads []QuadInstance, dx, dy, sx, sy float32) {
	if len(quads) == 0 || (dx == 0 && dy == 0 && sx == 0 && sy == 0) {
		return
	}
	if useSIMD && len(quads) >= quadSIMDMinCount {
		offset := [8]float32{dx, dy, dx, dy, sx, sy, sx, sy}
		translateQuadInstancesSIMD(&quads[0], len(quads), &offset)
		return
	}
	translateQuadInstancesGeneric(quads, dx, dy, sx, sy)
}

func translateQuadInstancesGeneric(quads []QuadInstance, dx, dy, sx, sy float32) {
	for i := range quads {
		q := &quads[i]
		q.DstX0 += dx
		q.DstY0 += dy
		q.DstX1 += dx
		q.DstY1 += dy
		q.SrcX0 += sx
		q.SrcY0 += sy
		q.SrcX1 += sx
		q.SrcY1 += sy
	}
}

// ExpandQuadInstances expands quads into 4 * VertexFloatCount floats per quad in dst, matching the
// vertex layout produced by QuadVerticesFromSrcAndMatrix with zero custom attributes.
// len(dst) must be at least len(quads) * 4 * VertexFloatCount.
func ExpandQuadInstances(dst []float32, quads []QuadInstance) {
	const quadFloats = 4 * VertexFloatCount
	if len(quads) == 0 {
		return
	}
	_ = dst[len(quads)*quadFloats-1]
	for k, q := range quads {
		v := dst[k*quadFloats : (k+1)*quadFloats]
		// Vertex 0: top-left
		v[0], v[1] = q.DstX0, q.DstY0
		v[2], v[3] = q.SrcX0, q.SrcY0
		v[4], v[5], v[6], v[7] = q.ColorR, q.ColorG, q.ColorB, q.ColorA
		v[8], v[9], v[10], v[11] = 0, 0, 0, 0
		// Vertex 1: top-right
		v[12], v[13] = q.DstX1, q.DstY0
		v[14], v[15] = q.SrcX1, q.SrcY0
		v[16], v[17], v[18], v[19] = q.ColorR, q.ColorG, q.ColorB, q.ColorA
		v[20], v[21], v[22], v[23] = 0, 0, 0, 0
		// Vertex 2: bottom-left
		v[24], v[25] = q.DstX0, q.DstY1
		v[26], v[27] = q.SrcX0, q.SrcY1
		v[28], v[29], v[30], v[31] = q.ColorR, q.ColorG, q.ColorB, q.ColorA
		v[32], v[33], v[34], v[35] = 0, 0, 0, 0
		// Vertex 3: bottom-right
		v[36], v[37] = q.DstX1, q.DstY1
		v[38], v[39] = q.SrcX1, q.SrcY1
		v[40], v[41], v[42], v[43] = q.ColorR, q.ColorG, q.ColorB, q.ColorA
		v[44], v[45], v[46], v[47] = 0, 0, 0, 0
	}
}
