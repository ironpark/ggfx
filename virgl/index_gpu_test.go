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
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// TestDrawVertex65535 draws a quad whose first corner is the vertex 65535, the largest 2-byte index, on each
// device. Direct3D 11 takes the 2-byte index 65535 as the end of a primitive, in a list too, so the draw
// lost the corner and moved each index after it to another triangle. OpenGL ES 2.0 has no such index.
func TestDrawVertex65535(t *testing.T) {
	forEachGPUDevice(t, func(t *testing.T, d gpu3d.Device) {
		for _, bias := range []int32{0, -1} {
			dec := newDecoder(d)
			t.Cleanup(dec.Close)
			setupUintScene(t, dec)
			const n = 65536
			corner := n - 1 + int(bias)
			data := bytes.Repeat(uintVertex(5, 5), n)
			copy(data, bytes.Join([][]byte{uintVertex(1, -1), uintVertex(-1, 1), uintVertex(1, 1)}, nil))
			copy(data[corner*uintStride:], uintVertex(-1, -1))
			mustCreateResource(t, dec, bufArgs(8, uint32(len(data))))
			putBytes(t, dec, bufBox(8, 0, uint32(len(data))), data)
			b := uint32(-bias)
			idx := indexBytes(2, n-1, b, 1+b, 1+b, b, 2+b)
			mustCreateResource(t, dec, bufArgs(9, uint32(len(idx))))
			putBytes(t, dec, bufBox(9, 0, uint32(len(idx))), idx)
			mustSubmit(t, dec, flat(
				setVertexBuffersCmd([3]uint32{uintStride, 0, 8}),
				setIndexBufferCmd(9, 2, 0),
				indexedDraw(6, bias)))
			wantImage(t, "quad with the vertex 65535", readScene(t, dec), 8, func(_, _ int) [4]byte { return uintColor }, 0)
		}
	})
}

// uintVertex returns one vertex of the layout of uintVertices at (x, y), with the unsigned shorts 40 and 80.
func uintVertex(x, y float32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, math.Float32bits(x))
	b = binary.LittleEndian.AppendUint32(b, math.Float32bits(y))
	b = binary.LittleEndian.AppendUint16(b, 40)
	return binary.LittleEndian.AppendUint16(b, 80)
}
