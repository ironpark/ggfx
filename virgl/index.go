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
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// cutIndex is the 2-byte index that ends a primitive in Direct3D 11, also in a list. OpenGL ES 2.0 has no
// such index, so there it names the vertex 65535. The largest 4-byte index ends a primitive too. Only vertices
// with the stride 0 have that number, and the decoder leaves such a draw as it is.
const cutIndex = 0xFFFF

// wideIndexSize is the size in bytes of the indexes that replace 2-byte indexes with a cutIndex.
const wideIndexSize = 4

// drawIndexes verifies the indexes of the draw p. It refuses an offset that is not aligned to the index size,
// and indexes that end past the buffer. It also refuses a vertex below 0, which Direct3D 11 leaves undefined.
// The result is nil when the device can read the indexes from the buffer of the guest. Otherwise one of them
// is cutIndex, and the result holds them all.
func (d *Decoder) drawIndexes(p drawArgs) ([]byte, error) {
	ib := d.ctx.cur().indexBuffer
	if ib.offset%ib.size != 0 {
		return nil, fmt.Errorf("virgl: the index offset %d is not a multiple of the index size %d", ib.offset, ib.size)
	}
	data, err := d.res.bufferData(ib.resource)
	if err != nil {
		return nil, err
	}
	end := uint64(ib.offset) + uint64(ib.size)*uint64(p.count)
	if end > uint64(len(data)) {
		return nil, fmt.Errorf("virgl: the indexes of the draw end at byte %d, the index buffer has %d bytes", end, len(data))
	}
	idx := data[ib.offset:end]
	if ib.size != 2 && p.bias >= 0 {
		return nil, nil
	}
	lo, hi := indexRange(idx, ib.size)
	if int64(lo)+int64(p.bias) < 0 {
		return nil, fmt.Errorf("virgl: index %d plus the index bias %d is below 0", lo, p.bias)
	}
	if ib.size == 2 && hi == cutIndex {
		return idx, nil
	}
	return nil, nil
}

// indexRange returns the smallest and the largest index of b. Each index has size bytes, 2 or 4.
func indexRange(b []byte, size uint32) (lo, hi uint32) {
	lo = math.MaxUint32
	if size == 2 {
		for ; len(b) >= 2; b = b[2:] {
			v := uint32(binary.LittleEndian.Uint16(b))
			lo, hi = min(lo, v), max(hi, v)
		}
		return lo, hi
	}
	for ; len(b) >= 4; b = b[4:] {
		v := binary.LittleEndian.Uint32(b)
		lo, hi = min(lo, v), max(hi, v)
	}
	return lo, hi
}

// wideIndexBuffer returns a new index buffer with the 2-byte indexes idx in wideIndexSize bytes each. The
// caller closes it after the draw. A draw has at most maxDrawCount indexes, so the buffer has at most 4 MiB.
func (d *Decoder) wideIndexBuffer(idx []byte) (gpu3d.Buffer, error) {
	wide := make([]byte, 0, 2*len(idx))
	for ; len(idx) >= 2; idx = idx[2:] {
		wide = binary.LittleEndian.AppendUint32(wide, uint32(binary.LittleEndian.Uint16(idx)))
	}
	buf, err := d.dev.NewBuffer(gpu3d.BufferDesc{Size: len(wide), Usage: gpu3d.UsageIndex})
	if err != nil {
		return nil, fmt.Errorf("virgl: new index buffer: %w", err)
	}
	if err := buf.Update(0, wide); err != nil {
		buf.Close()
		return nil, fmt.Errorf("virgl: upload index buffer: %w", err)
	}
	return buf, nil
}
