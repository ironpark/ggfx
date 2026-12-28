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

package metal

import (
	"bytes"
	"fmt"
)

const (
	// ringAlign is the alignment of each block of the constant ring, in bytes. It is the largest
	// alignment that a GPU of a Mac needs for the offset of a buffer of constants, so one layout fits
	// Apple silicon and Intel.
	ringAlign = 256
	// ringChunkBytes is the size of one chunk of the constant ring.
	ringChunkBytes = 1 << 20
	// maxConstantBytes is the largest block of shader constants: the limit of gpu3d.DrawCall.
	maxConstantBytes = 65536
	// maxFreeChunks is the largest number of chunks that the ring keeps for the next use. It releases
	// each chunk above that when the GPU read it.
	maxFreeChunks = 4
)

// alignUp returns n rounded up to a multiple of align, which is a power of two.
func alignUp(n, align int) int {
	return (n + align - 1) &^ (align - 1)
}

// ringChunk is one buffer of mtlStorageModeShared of the constant ring. The blocks of the draws fill it
// from the start.
type ringChunk struct {
	buf mtlBuffer
	mem []byte // the contents of buf
	off int    // the first free byte, a multiple of ringAlign
	// serial is the number of the last command buffer that reads a block of the chunk. The chunk takes
	// a new block at a used offset only after that command buffer completed.
	serial uint64
}

// ringBlock is a block of constants in a chunk.
type ringBlock struct {
	chunk *ringChunk
	off   int // byte offset in the chunk
	size  int // bytes that the shader reads
	used  int // the first bytes of the block, which hold constants of a draw; the rest is 0
}

// constantRing holds the constants of the draws that the GPU did not run yet. A draw gets a new block
// for the constants of each stage, because the GPU reads a buffer of mtlStorageModeShared when it runs
// the draw, not when the draw is encoded.
//
// The ring fills one chunk after the other. A full chunk waits until the GPU ran the last command buffer
// that reads it, and then it is free for new blocks. No block is written again before that.
type constantRing struct {
	dev   mtlDevice
	alloc func(n int) (mtlBuffer, []byte, error)
	cur   *ringChunk   // the chunk that takes the next block, or nil
	full  []*ringChunk // chunks without room that a command buffer can still read
	free  []*ringChunk // chunks that no command buffer reads
	// last holds the newest block of each stage: 0 for the vertex stage, 1 for the fragment stage. A
	// draw with the same constants takes it again. It is a block of cur.
	last [2]ringBlock
}

// block returns a block of size bytes with the first bytes of data, and zeros after them, for a command
// buffer with the number serial. Size is 1 to maxConstantBytes. The second result is the number of new
// bytes that the block takes in the ring, which is 0 when the draw before had the same constants of the
// stage.
func (r *constantRing) block(stage int, data []byte, size int, serial uint64) (ringBlock, int, error) {
	data = data[:min(len(data), size)]
	if last := r.last[stage]; last.chunk != nil && last.size == size && last.used == len(data) &&
		bytes.Equal(last.chunk.mem[last.off:last.off+last.used], data) {
		last.chunk.serial = serial
		return last, 0, nil
	}
	n := alignUp(size, ringAlign)
	if r.cur == nil || r.cur.off+n > len(r.cur.mem) {
		if err := r.nextChunk(); err != nil {
			return ringBlock{}, 0, err
		}
	}
	c := r.cur
	b := ringBlock{chunk: c, off: c.off, size: size, used: len(data)}
	// The chunk can hold the constants of an older draw here, so the whole block is written.
	clear(c.mem[c.off+copy(c.mem[c.off:], data) : c.off+n])
	c.off += n
	c.serial = serial
	r.last[stage] = b
	return b, n, nil
}

// nextChunk makes a free chunk or a new chunk the current one. The chunk before it joins the full ones.
func (r *constantRing) nextChunk() error {
	if r.cur != nil {
		r.full = append(r.full, r.cur)
		r.cur = nil
	}
	r.last = [2]ringBlock{}
	if n := len(r.free); n > 0 {
		r.cur, r.free = r.free[n-1], r.free[:n-1]
		r.cur.off = 0
		return nil
	}
	var (
		buf mtlBuffer
		mem []byte
	)
	if r.alloc != nil {
		var err error
		buf, mem, err = r.alloc(ringChunkBytes)
		if err != nil {
			return err
		}
	} else {
		buf = r.dev.newBufferWithLength(ringChunkBytes, mtlResourceStorageModeShared)
		mem = buf.bytes()
		if mem == nil {
			buf.release()
			return fmt.Errorf("metal: cannot create a constant buffer of %d bytes", ringChunkBytes)
		}
	}
	r.cur = &ringChunk{buf: buf, mem: mem}
	return nil
}

// reclaim frees the chunks that the GPU finished with: each command buffer up to the number done
// completed. It keeps at most maxFreeChunks free chunks and releases the others. The current chunk
// starts again at its first byte when no command buffer reads it.
func (r *constantRing) reclaim(done uint64) {
	kept := r.full[:0]
	for _, c := range r.full {
		switch {
		case c.serial > done:
			kept = append(kept, c)
		case len(r.free) < maxFreeChunks:
			r.free = append(r.free, c)
		default:
			c.buf.release()
		}
	}
	clear(r.full[len(kept):])
	r.full = kept
	if r.cur != nil && r.cur.off > 0 && r.cur.serial <= done {
		r.cur.off = 0
		r.last = [2]ringBlock{}
	}
}

// release releases every chunk. Close of the device calls it after the GPU ran every command buffer.
func (r *constantRing) release() {
	if r.cur != nil {
		r.cur.buf.release()
	}
	for _, c := range r.full {
		c.buf.release()
	}
	for _, c := range r.free {
		c.buf.release()
	}
	*r = constantRing{dev: r.dev}
}
