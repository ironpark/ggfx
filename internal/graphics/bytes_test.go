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

import (
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/internal/recent"
)

func TestBytesPoolBestFit(t *testing.T) {
	var p bytesPool
	p.put(make([]byte, 1<<20))
	p.put(make([]byte, 4096))
	p.put(make([]byte, 1024))

	// A small request takes neither the 1 MiB nor the 4 KiB array, too large for it.
	if bs := cached(&p, 140); bs != nil {
		t.Errorf("getFromCache(140): got an array of cap %d, want none", cap(bs))
	}
	if bs := cached(&p, 300); cap(bs) != 1024 {
		t.Errorf("getFromCache(300): got cap %d, want 1024", cap(bs))
	}
	if bs := cached(&p, 3000); cap(bs) != 4096 {
		t.Errorf("getFromCache(3000): got cap %d, want 4096", cap(bs))
	}
	if got, want := p.total, 1<<20; got != want {
		t.Errorf("total: got %d, want %d", got, want)
	}
}

func TestBytesPoolCountsCapacity(t *testing.T) {
	var p bytesPool
	p.put(make([]byte, 10, 1<<20))
	if got, want := p.total, 1<<20; got != want {
		t.Errorf("total: got %d, want %d", got, want)
	}
}

func TestBytesPoolLimit(t *testing.T) {
	var p bytesPool
	// An array larger than the limit is never kept.
	p.put(make([]byte, 16<<20))
	if p.count != 0 {
		t.Errorf("a 16 MiB array was kept")
	}
	for range 4 {
		p.put(make([]byte, 3<<20))
	}
	if p.total > maxPooledBytes {
		t.Errorf("total: got %d, want at most %d", p.total, maxPooledBytes)
	}
}

func TestBytesPoolAgesOut(t *testing.T) {
	var p bytesPool
	bs := p.getBytes(1 << 20)
	p.put(bs)
	if p.total == 0 {
		t.Fatalf("the array was not kept")
	}
	advanceFrame(&p)
	if p.total == 0 {
		t.Fatalf("the array was given back in the frame that used it")
	}
	for range 2 * recent.Window {
		advanceFrame(&p)
	}
	if p.total != 0 {
		t.Errorf("total after %d idle frames: got %d, want 0", 2*recent.Window, p.total)
	}
}

// A frame of many small uploads finds all its arrays in the pool the next frame.
func TestBytesPoolManySmall(t *testing.T) {
	var p bytesPool
	const n = 500
	sizes := func(k int) int { return 100 + k%40 }
	var bs [][]byte
	for k := range n {
		bs = append(bs, p.getBytes(sizes(k)))
	}
	for _, b := range bs {
		p.put(b)
	}
	advanceFrame(&p)
	for k := range n {
		if got := cached(&p, sizes(k)); got == nil {
			t.Fatalf("upload %d of %d bytes: no array in the pool", k, sizes(k))
		}
	}
}

// The pool drops the arrays given back longest ago, not the ones in use: an array given back every
// frame stays while older ones go.
func TestBytesPoolTrimsOldest(t *testing.T) {
	var p bytesPool
	for range 60 {
		p.put(make([]byte, 0, 256))
	}
	for range 3 * recent.Window {
		bs := p.getBytes(5000)
		p.put(bs)
		advanceFrame(&p)
	}
	if got := cached(&p, 5000); got == nil {
		t.Errorf("the array given back every frame was dropped")
	}
	if p.count != 0 {
		t.Errorf("arrays left: got %d, want 0", p.count)
	}
}

func TestBytesPoolMultipleAdvanceSameFrame(t *testing.T) {
	var p bytesPool
	recent.Advance()

	// Two allocations in the same frame separated by an advanceFrame must accumulate rather than
	// dropping the first half's peak before trimming.
	a := p.getBytes(1 << 20)
	p.put(a)
	p.advanceFrame()

	b := p.getBytes(1 << 20)
	c := p.getBytes(1 << 20)
	p.put(b)
	p.put(c)
	p.advanceFrame()

	if p.total < 2<<20 {
		t.Errorf("total after two advanceFrame calls in one frame: got %d, want at least %d", p.total, 2<<20)
	}
}

// advanceFrame ends a frame for p, as the frame loop and the command queue do.
func advanceFrame(p *bytesPool) {
	recent.Advance()
	p.advanceFrame()
}

// cached returns what p.getFromCache returns from its pool.
func cached(p *bytesPool, size int) []byte {
	bs, _ := p.getFromCache(size)
	return bs
}

func checkBytesPoolInvariants(t *testing.T, p *bytesPool) {
	t.Helper()
	total := 0
	count := 0
	for c := range p.classes {
		bk := &p.classes[c]
		if bk.head < 0 || bk.head > len(bk.buf) {
			t.Fatalf("class %d: invalid head=%d len=%d", c, bk.head, len(bk.buf))
		}
		if bk.head == len(bk.buf) && len(bk.buf) != 0 {
			t.Fatalf("class %d: empty bucket did not reset head/len: head=%d len=%d", c, bk.head, len(bk.buf))
		}
		for i := 0; i < bk.head; i++ {
			if bk.buf[i].bytes != nil || bk.buf[i].seq != 0 {
				t.Fatalf("class %d: dropped slot %d (< head %d) not cleared", c, i, bk.head)
			}
		}
		var prevSeq uint64
		for i := bk.head; i < len(bk.buf); i++ {
			if bk.buf[i].bytes == nil {
				t.Fatalf("class %d: live slot %d has nil bytes", c, i)
			}
			if bk.buf[i].seq <= prevSeq {
				t.Fatalf("class %d: non-monotonic seq at %d: %d <= %d", c, i, bk.buf[i].seq, prevSeq)
			}
			prevSeq = bk.buf[i].seq
			total += cap(bk.buf[i].bytes)
			count++
		}
		full := bk.buf[:cap(bk.buf)]
		for i := len(bk.buf); i < len(full); i++ {
			if full[i].bytes != nil || full[i].seq != 0 {
				t.Fatalf("class %d: spare slot %d (>= len %d) not cleared", c, i, len(bk.buf))
			}
		}
	}
	if total != p.total || count != p.count {
		t.Fatalf("accounting mismatch: got total=%d count=%d, tracked total=%d count=%d", total, count, p.total, p.count)
	}
}

func TestBytesPoolLazyHeadBurstAndCompaction(t *testing.T) {
	var p bytesPool
	const burst = maxPooledArrays * 4

	// Fill past maxPooledArrays with tagged 256-byte buffers so every put past 4096 evicts
	// the oldest buffer from the front via lazy-head advancement and periodic compaction.
	for i := range burst {
		buf := make([]byte, 4, 256)
		buf[0] = byte(i)
		buf[1] = byte(i >> 8)
		buf[2] = byte(i >> 16)
		buf[3] = byte(i >> 24)
		p.put(buf)
		if i%512 == 0 {
			checkBytesPoolInvariants(t, &p)
		}
	}
	checkBytesPoolInvariants(t, &p)

	if p.count != maxPooledArrays {
		t.Fatalf("p.count = %d, want %d", p.count, maxPooledArrays)
	}
	if p.total != maxPooledArrays*256 {
		t.Fatalf("p.total = %d, want %d", p.total, maxPooledArrays*256)
	}

	c := bytesClass(256)
	if cap(p.classes[c].buf) > 4*maxPooledArrays {
		t.Fatalf("bucket backing capacity grew unbounded: cap=%d", cap(p.classes[c].buf))
	}

	// Popping all retained entries via LIFO getFromCache must return the newest maxPooledArrays
	// entries in exact reverse order (burst-1 down to burst-maxPooledArrays).
	for k := range maxPooledArrays {
		bs := cached(&p, 256)
		if bs == nil {
			t.Fatalf("cached pop %d returned nil", k)
		}
		got := int(bs[0]) | int(bs[1])<<8 | int(bs[2])<<16 | int(bs[3])<<24
		want := burst - 1 - k
		if got != want {
			t.Fatalf("LIFO pop %d: got tag %d, want %d", k, got, want)
		}
	}
	checkBytesPoolInvariants(t, &p)
	if p.count != 0 || p.total != 0 {
		t.Fatalf("after draining pool: count=%d total=%d, want 0, 0", p.count, p.total)
	}
}

func TestBytesPoolMixedClassesAndNonPow2Stress(t *testing.T) {
	var p bytesPool
	sizes := []int{64, 100, 256, 300, 1024, 3000, 4096, 65536, 70000, 262144}

	for step := range 6000 {
		sz := sizes[step%len(sizes)]
		if step%3 != 0 {
			p.put(make([]byte, 0, sz))
		} else {
			_ = cached(&p, sz)
		}
		if step%1000 == 0 {
			advanceFrame(&p)
			checkBytesPoolInvariants(t, &p)
		}
	}
	checkBytesPoolInvariants(t, &p)
}

func TestManagedBytesValueTypeAndZeroAllocs(t *testing.T) {
	if got, want := unsafe.Sizeof(ManagedBytes{}), unsafe.Sizeof([]byte(nil)); got != want {
		t.Fatalf("sizeof(ManagedBytes) = %d, want %d (single slice header)", got, want)
	}

	// Double Release / Take on a zero or already-released value must be safe no-ops.
	var zero ManagedBytes
	if zero.Len() != 0 {
		t.Fatalf("zero.Len() = %d, want 0", zero.Len())
	}
	zero.Release()
	if bs := zero.Take(); bs != nil {
		t.Fatalf("zero.Take() = %v, want nil", bs)
	}

	// Warm the global pool for 256-byte buffers so subsequent calls hit the pool.
	warm := NewManagedBytes(256, func(bs []byte) { bs[0] = 42 })
	if warm.Len() != 256 {
		t.Fatalf("warm.Len() = %d, want 256", warm.Len())
	}
	warm.Release()
	warm.Release() // idempotent

	allocsRelease := testing.AllocsPerRun(100, func() {
		mb := NewManagedBytes(256, func(bs []byte) {
			bs[0] = 1
		})
		mb.Release()
	})
	if allocsRelease != 0 {
		t.Errorf("NewManagedBytes+Release pool hit allocs = %v, want 0", allocsRelease)
	}

	allocsTake := testing.AllocsPerRun(100, func() {
		mb := NewManagedBytes(256, func(bs []byte) {
			bs[0] = 2
		})
		bs := mb.Take()
		PutBytes(bs)
	})
	if allocsTake != 0 {
		t.Errorf("NewManagedBytes+Take+PutBytes pool hit allocs = %v, want 0", allocsTake)
	}
}
