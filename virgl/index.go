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
	idx, size, err := d.indexData(p)
	if err != nil {
		return nil, err
	}
	if size != 2 && p.bias >= 0 {
		return nil, nil
	}
	lo, hi := indexRange(idx, size)
	if int64(lo)+int64(p.bias) < 0 {
		return nil, fmt.Errorf("virgl: index %d plus the index bias %d is below 0", lo, p.bias)
	}
	if size == 2 && hi == cutIndex {
		return idx, nil
	}
	return nil, nil
}

// indexData returns the bytes of the indexes that the draw p reads from the bound index buffer, and the size
// of one index. It refuses an offset that is not aligned to the index size, and indexes that end past the
// buffer. The caller must not change the bytes.
func (d *Decoder) indexData(p drawArgs) ([]byte, uint32, error) {
	ib := d.ctx.cur().indexBuffer
	if ib.offset%ib.size != 0 {
		return nil, 0, fmt.Errorf("virgl: the index offset %d is not a multiple of the index size %d", ib.offset, ib.size)
	}
	data, err := d.res.bufferData(ib.resource)
	if err != nil {
		return nil, 0, err
	}
	end := uint64(ib.offset) + uint64(ib.size)*uint64(p.count)
	if end > uint64(len(data)) {
		return nil, 0, fmt.Errorf("virgl: the indexes of the draw end at byte %d, the index buffer has %d bytes", end, len(data))
	}
	return data[ib.offset:end], ib.size, nil
}

// wideCutIndex is the 4-byte index that ends a primitive on each device. No vertex has that number in a draw
// that a device runs, so the draw reads no vertex for it.
const wideCutIndex = 0xFFFFFFFF

// checkVertexBounds refuses a draw that reads a vertex or an instance past the end of a vertex buffer. The
// decoder calls it only for a device that needs it, see gpu3d.Device.RequiresVertexBoundsCheck. Such a device
// does not promise zeros for an element outside its buffer, so the read could give the bytes of another
// resource. Direct3D 11 reads zeros there, and its draws do not get this check.
//
// The check reads the bytes of the guest that the device draws, before pipelineFor, so a refused draw
// translates and compiles no shader. Each element of elems reads the element number n of its vertex buffer:
//
//   - With the stride 0, each vertex reads the element 0.
//   - With a divisor d above 0, the instance i reads the element i / d, so n is (instances - 1) / d.
//   - Else n is the largest vertex of the draw: first + count - 1 without indexes, and the largest index plus
//     the index bias with them.
//
// The last byte that the element reads is at offset + stride * n + the offset of the element + the size of its
// format, and the buffer must hold it. All sums have 64 bits. buildDraw has verified that each element names a
// bound buffer.
func (d *Decoder) checkVertexBounds(sub *subContext, elems []vertexElement, p drawArgs) error {
	last, reads, err := d.lastVertex(p)
	if err != nil || !reads {
		return err
	}
	lastInstance := int64(max(p.instances, 1)) - 1
	for i, e := range elems {
		b := sub.vertexBuffers[e.buffer]
		data, err := d.res.bufferData(b.resource)
		if err != nil {
			return err
		}
		n := last
		switch divisor := int64(attributeDivisor(e.divisor)); {
		case b.stride == 0:
			n = 0
		case divisor > 0:
			n = lastInstance / divisor
		}
		end := int64(b.offset) + int64(b.stride)*n + int64(e.offset) + int64(e.format.Size())
		if end > int64(len(data)) {
			return fmt.Errorf("virgl: element %d reads vertex buffer %d to byte %d, the buffer has %d bytes", i, e.buffer, end, len(data))
		}
	}
	return nil
}

// lastVertex returns the largest vertex number that the draw p reads. The flag is false for a draw that reads
// no vertex: each of its indexes ends a primitive. With indexes, the largest index plus the index bias is the
// number. It refuses a sum below 0, as drawIndexes does, and a sum that is no vertex number of 32 bits.
//
// A 2-byte index 65535 is the vertex 65535, because draw gives the device 4-byte indexes for such a draw.
// So only the 4-byte index wideCutIndex names no vertex.
func (d *Decoder) lastVertex(p drawArgs) (last int64, reads bool, err error) {
	if p.count == 0 {
		return 0, false, nil
	}
	if !p.indexed {
		return int64(p.first) + int64(p.count) - 1, true, nil
	}
	idx, size, err := d.indexData(p)
	if err != nil {
		return 0, false, err
	}
	lo, hi, reads := vertexIndexRange(idx, size)
	if !reads {
		return 0, false, nil
	}
	if int64(lo)+int64(p.bias) < 0 {
		return 0, false, fmt.Errorf("virgl: index %d plus the index bias %d is below 0", lo, p.bias)
	}
	last = int64(hi) + int64(p.bias)
	if last > math.MaxUint32 {
		return 0, false, fmt.Errorf("virgl: index %d plus the index bias %d is above %d", hi, p.bias, uint32(math.MaxUint32))
	}
	return last, true, nil
}

// vertexIndexRange returns the smallest and the largest index of b that names a vertex. Each index has size
// bytes, 2 or 4. A 4-byte index wideCutIndex names no vertex. The flag is false when no index names one.
func vertexIndexRange(b []byte, size uint32) (lo, hi uint32, reads bool) {
	if size == 2 {
		lo, hi = indexRange(b, size)
		return lo, hi, len(b) >= 2
	}
	lo = math.MaxUint32
	for ; len(b) >= 4; b = b[4:] {
		v := binary.LittleEndian.Uint32(b)
		if v == wideCutIndex {
			continue
		}
		lo, hi, reads = min(lo, v), max(hi, v), true
	}
	return lo, hi, reads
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
