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

// This file has no platform suffix so that the D3D12 geometry ring sizing, budget, and shrink
// arithmetic is tested on every platform.

package directx

import (
	"math"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

const (
	// geometryRingAlignment is the 16-byte alignment used for sub-allocations in each per-frame
	// vertex, index, and quad-instance upload ring.
	geometryRingAlignment = 16

	// minGeometryRingSize is the minimum retained size of a per-frame geometry upload ring.
	minGeometryRingSize = graphicsdriver.MinVertexBufferBytes

	// maxGeometryRingBytes bounds each frame slot's persistently mapped geometry ring (active
	// buffer plus any outgrown retired buffers in the slot). A single batch exceeding this budget
	// is allowed once the slot is drained empty and is released immediately on the next reset.
	maxGeometryRingBytes = 16 * 1024 * 1024
)

// alignUpGeometryRing rounds x up to a multiple of geometryRingAlignment without uint64 overflow.
// If rounding up would overflow uint64, it saturates at math.MaxUint64.
func alignUpGeometryRing(x uint64) uint64 {
	if x == 0 {
		return 0
	}
	if x > math.MaxUint64-(geometryRingAlignment-1) {
		return math.MaxUint64
	}
	return (x + geometryRingAlignment - 1) &^ (geometryRingAlignment - 1)
}

// nextGeometryRingSize computes the next geometry ring buffer size for a request of size bytes
// without integer overflow. Ordinary requests grow geometrically up to maxGeometryRingBytes;
// oversized single-batch requests get an exact-size buffer.
func nextGeometryRingSize(curSize, size uint64) uint64 {
	if size > maxGeometryRingBytes {
		return size
	}
	doubled := curSize * 2
	if doubled < curSize {
		doubled = maxGeometryRingBytes
	}
	return min(max(doubled, size, minGeometryRingSize), maxGeometryRingBytes)
}

// shouldReleaseGeometryRing reports whether a geometry ring buffer of curSize bytes should be
// released on reset. Oversized buffers (> maxGeometryRingBytes) are always released immediately;
// normal buffers are released on frame-end reset (use != nil) once recent.Peak ages out.
func shouldReleaseGeometryRing(curSize, peak uint64, use *recent.Peak) bool {
	if curSize == 0 {
		return false
	}
	if curSize > maxGeometryRingBytes {
		if use != nil {
			use.ObserveNow(int(min(peak, maxGeometryRingBytes)))
		}
		return true
	}
	if use == nil {
		return false
	}
	clampedPeak := min(peak, maxGeometryRingBytes)
	want := min(uint64(use.Capacity(int(curSize), int(clampedPeak), minGeometryRingSize)), maxGeometryRingBytes)
	return want < curSize
}

// geometryRingHasRoom reports whether a geometry ring slot with buffer capacity size, current byte
// offset, and retiredBytes already pending release can serve a needBytes allocation without
// exceeding maxGeometryRingBytes. An empty slot (offset == 0 && retiredBytes == 0) always allows
// a single batch even if needBytes exceeds maxGeometryRingBytes (unless alignment overflows).
func geometryRingHasRoom(size, offset, retiredBytes, needBytes uint64) bool {
	if needBytes == 0 {
		return true
	}
	need := alignUpGeometryRing(needBytes)
	if need == math.MaxUint64 {
		return false
	}
	alignedOff := alignUpGeometryRing(offset)
	// Fast path: fits in remaining free room of the current non-oversized buffer without growing.
	if size > 0 && size <= maxGeometryRingBytes && retiredBytes <= maxGeometryRingBytes && alignedOff <= size && need <= size-alignedOff {
		return true
	}
	// Oversized single batch: allow only once the slot has been drained empty.
	if need > maxGeometryRingBytes {
		return offset == 0 && retiredBytes == 0
	}
	// Growing: if the current buffer has live data (offset > 0), it must stay in retired until the
	// GPU completes this slot; if offset == 0, alloc replaces the unused buffer in place.
	keptBytes := retiredBytes
	if offset > 0 {
		if size > maxGeometryRingBytes || keptBytes > maxGeometryRingBytes-size {
			return false
		}
		keptBytes += size
	}
	if keptBytes > maxGeometryRingBytes {
		return false
	}
	newSize := nextGeometryRingSize(size, need)
	return newSize <= maxGeometryRingBytes-keptBytes
}
