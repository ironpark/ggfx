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

package virgl

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
)

// newIndexFixture returns the decoder and the device of newDrawFixture. The resource 4 is bound as the
// index buffer. It holds the bytes before, and then idx with size bytes for each index.
func newIndexFixture(t *testing.T, before int, size uint32, idx ...uint32) (*Decoder, *drawDevice) {
	t.Helper()
	dec, dev := newDrawFixture(t, "")
	data := append(make([]byte, before), indexBytes(size, idx...)...)
	mustCreateResource(t, dec, bufArgs(4, uint32(len(data))))
	putBytes(t, dec, bufBox(4, 0, uint32(len(data))), data)
	mustSubmit(t, dec, setIndexBufferCmd(4, size, uint32(before)))
	return dec, dev
}

// TestDrawNegativeVertex checks the sum of an index and the index bias. Direct3D 11 leaves a draw with a sum
// below 0 undefined, so the decoder refuses it. It looks only at the indexes that the draw reads.
func TestDrawNegativeVertex(t *testing.T) {
	cases := []struct {
		name   string
		before int
		size   uint32
		idx    []uint32
		bias   int32
		text   string
	}{
		{"2 bytes, sum 0", 0, 2, []uint32{3, 1, 2}, -1, ""},
		{"2 bytes, sum -1", 0, 2, []uint32{3, 1, 2}, -2, "index 1 plus the index bias -2 is below 0"},
		{"4 bytes, sum 0", 0, 4, []uint32{70001, 70000, 70002}, -70000, ""},
		{"4 bytes, sum -1", 0, 4, []uint32{70001, 70000, 70002}, -70001, "index 70000 plus the index bias -70001 is below 0"},
		{"last index of the draw", 0, 2, []uint32{9, 9, 0}, -1, "index 0 plus the index bias -1 is below 0"},
		{"zeros before the draw", 4, 2, []uint32{3, 1, 2}, -1, ""},
		{"zero after the draw", 0, 2, []uint32{3, 1, 2, 0}, -1, ""},
		{"no bias", 0, 2, []uint32{0, 1, 2}, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newIndexFixture(t, c.before, c.size, c.idx...)
			err := dec.Submit(indexedDraw(3, c.bias))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				wantNoDraw(t, dev.draws)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			if call := dev.draws[0]; call.BaseVertex != int(c.bias) || call.IndexSize != int(c.size) || call.IndexOffset != c.before {
				t.Fatalf("bias %d size %d offset %d, want %d %d %d", call.BaseVertex, call.IndexSize, call.IndexOffset, c.bias, c.size, c.before)
			}
		})
	}
}

// TestDrawIndexEnd checks that a draw reads no index past the end of the index buffer.
func TestDrawIndexEnd(t *testing.T) {
	for _, size := range []uint32{2, 4} {
		dec, dev := newIndexFixture(t, 4, size, 0, 1, 2)
		mustSubmit(t, dec, indexedDraw(3, 0))
		wantCounts(t, dev, 1, 1)
		wantCommandErr(t, dec.Submit(indexedDraw(6, 0)), 0, "DRAW_VBO", "the indexes of the draw end at byte")
		wantCounts(t, dev, 1, 1)
	}
}

// TestDrawCutIndex checks a draw with the 2-byte index 65535. The device gets a new buffer with the same
// indexes in 4 bytes, and the decoder closes the buffer after the draw.
func TestDrawCutIndex(t *testing.T) {
	dec, dev := newIndexFixture(t, 4, 2, 65535, 1, 2)
	mustSubmit(t, dec, indexedDraw(3, -1))
	wantCounts(t, dev, 1, 1)
	call := dev.draws[0]
	if call.IndexSize != 4 || call.IndexOffset != 0 || call.BaseVertex != -1 || call.First != 0 || call.Count != 3 {
		t.Fatalf("size %d offset %d bias %d first %d count %d, want 4 0 -1 0 3",
			call.IndexSize, call.IndexOffset, call.BaseVertex, call.First, call.Count)
	}
	name := bufName(t, call.IndexBuffer)
	at := callIndex(dev.calls, name+" update off=0 data=ff ff 00 00 01 00 00 00 02 00 00 00")
	draw, end := callIndex(dev.calls, "draw first=0 count=3"), callIndex(dev.calls, name+" close")
	if at < 0 || draw < at || end < draw {
		t.Fatalf("calls %q: want the update of %s, the draw, and the close of %s", dev.calls, name, name)
	}
}

// TestDrawIndexOffset checks that the decoder refuses an index offset that is not a multiple of the index
// size. The values of the indexes do not change that.
func TestDrawIndexOffset(t *testing.T) {
	for _, idx := range [][]uint32{{1, 2, 3}, {65535, 2, 3}} {
		dec, dev := newIndexFixture(t, 1, 2, idx...)
		wantCommandErr(t, dec.Submit(indexedDraw(3, 0)), 0, "DRAW_VBO", "the index offset 1 is not a multiple of the index size 2")
		wantNoDraw(t, dev.draws)
	}
}

// TestDrawCutIndexKept checks the draws that keep the index buffer of the guest: 65535 outside the draw,
// and 65535 as a 4-byte index, which does not cut.
func TestDrawCutIndexKept(t *testing.T) {
	cases := []struct {
		name string
		size uint32
		idx  []uint32
	}{
		{"65534", 2, []uint32{65534, 1, 2}},
		{"65535 after the draw", 2, []uint32{0, 1, 2, 65535}},
		{"4 bytes", 4, []uint32{65535, 1, 2}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newIndexFixture(t, 0, c.size, c.idx...)
			mustSubmit(t, dec, indexedDraw(3, 0))
			call := dev.draws[0]
			if call.IndexSize != int(c.size) || countCalls(dev.calls, bufName(t, call.IndexBuffer)+" close") != 0 {
				t.Fatalf("size %d, calls %q: want the buffer of the guest with the size %d", call.IndexSize, dev.calls, c.size)
			}
		})
	}
}

// TestDrawCutIndexFailures checks that no failure of the device leaves the buffer of the wide indexes open.
func TestDrawCutIndexFailures(t *testing.T) {
	for _, op := range []string{"new-buffer", "buffer-update", "draw"} {
		t.Run(op, func(t *testing.T) {
			dec, dev := newIndexFixture(t, 0, 2, 0, 1, 2, 65535, 1, 2)
			mustSubmit(t, dec, indexedDraw(3, 0)) // creates the buffers of the guest
			open := dev.buffers
			dev.fail[op] = true
			wantCommandErr(t, dec.Submit(indexedDraw(6, 0)), 0, "DRAW_VBO", op)
			closed := 0
			for _, c := range dev.calls {
				if strings.HasPrefix(c, "buffer") && strings.HasSuffix(c, " close") {
					closed++
				}
			}
			if made := dev.buffers - open; closed != made {
				t.Fatalf("%d buffers made and %d closed: %q", made, closed, dev.calls)
			}
		})
	}
}

// TestDrawUnalignedVertices checks that the decoder refuses vertices that are not aligned to 4 bytes.
// Direct3D 11 leaves such a read undefined. OpenGL ES 2.0 permits each stride and each offset.
func TestDrawUnalignedVertices(t *testing.T) {
	cases := []struct {
		name string
		cmds []uint32
		text string
	}{
		{"stride 9", setVertexBuffersCmd([3]uint32{9, 0, 2}), "VertexBuffer.Stride 9 is not a multiple of 4"},
		{"stride 26", setVertexBuffersCmd([3]uint32{26, 0, 2}), "VertexBuffer.Stride 26 is not a multiple of 4"},
		{"offset 1", setVertexBuffersCmd([3]uint32{24, 1, 2}), "VertexBuffer.Offset 1 is not a multiple of 4"},
		{"element offset 10", flat(vertexElementsCmd(8,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{10, 0, 0, proto.FormatR32G32B32A32Float}),
			bindObjCmd(proto.ObjectVertexElements, 8)), "Attribute.Offset 10 is not a multiple of 4"},
		{"stride 28 and offset 4", setVertexBuffersCmd([3]uint32{28, 4, 2}), ""},
		{"stride 0", setVertexBuffersCmd([3]uint32{0, 0, 2}), ""},
		{"stride 9 and offset 1 of a buffer that no element reads", flat(
			vertexElementsCmd(8,
				[4]uint32{0, 0, 0, proto.FormatR32G32Float},
				[4]uint32{8, 0, 2, proto.FormatR32G32B32A32Float}),
			bindObjCmd(proto.ObjectVertexElements, 8),
			setVertexBuffersCmd([3]uint32{24, 0, 2}, [3]uint32{9, 1, 2}, [3]uint32{24, 0, 2})), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, c.cmds)
			err := dec.Submit(plainDraw(3))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				wantNoDraw(t, dev.draws)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
		})
	}
}

// wantNoDraw fails the test when a draw reached the device.
func wantNoDraw(t *testing.T, draws []gpu3d.DrawCall) {
	t.Helper()
	if len(draws) != 0 {
		t.Fatalf("%d draws after the refusal, want 0", len(draws))
	}
}

// TestIndexRange checks the smallest and the largest index, at each position of the list.
func TestIndexRange(t *testing.T) {
	for _, size := range []uint32{2, 4} {
		for i := range 3 {
			idx := []uint32{7, 7, 7}
			low, high := slices.Clone(idx), slices.Clone(idx)
			low[i], high[i] = 3, 65535
			if lo, hi := indexRange(indexBytes(size, low...), size); lo != 3 || hi != 7 {
				t.Errorf("size %d, %v: range %d to %d, want 3 to 7", size, low, lo, hi)
			}
			if lo, hi := indexRange(indexBytes(size, high...), size); lo != 7 || hi != 65535 {
				t.Errorf("size %d, %v: range %d to %d, want 7 to 65535", size, high, lo, hi)
			}
		}
	}
}

// indexBytes packs idx in little-endian order, with size bytes for each index.
func indexBytes(size uint32, idx ...uint32) []byte {
	var b []byte
	for _, v := range idx {
		for i := range size {
			b = append(b, byte(v>>(8*i)))
		}
	}
	return b
}
