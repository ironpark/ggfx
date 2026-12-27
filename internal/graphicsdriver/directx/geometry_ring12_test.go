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

package directx

import (
	"math"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/recent"
)

func TestAlignUpGeometryRing(t *testing.T) {
	for _, tc := range []struct {
		in, want uint64
	}{
		{0, 0},
		{1, 16},
		{15, 16},
		{16, 16},
		{17, 32},
		{graphics.QuadInstanceBytes, graphics.QuadInstanceBytes},
		{minGeometryRingSize, minGeometryRingSize},
		{maxGeometryRingBytes - 1, maxGeometryRingBytes},
		{maxGeometryRingBytes, maxGeometryRingBytes},
		{math.MaxUint32, uint64(math.MaxUint32) + 1},
		{math.MaxUint64 - 16, math.MaxUint64 - 15},
		{math.MaxUint64 - 15, math.MaxUint64 - 15},
		{math.MaxUint64 - 14, math.MaxUint64},
		{math.MaxUint64, math.MaxUint64},
	} {
		if got := alignUpGeometryRing(tc.in); got != tc.want {
			t.Errorf("alignUpGeometryRing(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestNextGeometryRingSize(t *testing.T) {
	for _, tc := range []struct {
		cur, req, want uint64
	}{
		{0, 48, minGeometryRingSize},
		{0, minGeometryRingSize, minGeometryRingSize},
		{0, minGeometryRingSize + 16, minGeometryRingSize + 16},
		{minGeometryRingSize, 48, 2 * minGeometryRingSize},
		{maxGeometryRingBytes / 2, 48, maxGeometryRingBytes},
		{maxGeometryRingBytes, 48, maxGeometryRingBytes},
		{1 << 63, 48, maxGeometryRingBytes},
		{math.MaxUint64, 48, maxGeometryRingBytes},
		{minGeometryRingSize, maxGeometryRingBytes + 64, maxGeometryRingBytes + 64},
	} {
		if got := nextGeometryRingSize(tc.cur, tc.req); got != tc.want {
			t.Errorf("nextGeometryRingSize(%d, %d) = %d, want %d", tc.cur, tc.req, got, tc.want)
		}
	}
}

func TestGeometryRingHasRoom(t *testing.T) {
	// Zero-byte requests always fit.
	if !geometryRingHasRoom(0, 0, 0, 0) {
		t.Fatal("0-byte request should always have room")
	}

	// Empty slot fits initial allocation.
	if !geometryRingHasRoom(0, 0, 0, 48) {
		t.Fatal("empty slot should fit 48-byte request")
	}

	// Fast path inside an existing buffer, including exact boundary and alignment rounding.
	if !geometryRingHasRoom(minGeometryRingSize, minGeometryRingSize-16, 0, 12) {
		t.Fatal("12-byte request (aligns to 16) should fit in exact remaining 16 bytes")
	}
	if !geometryRingHasRoom(maxGeometryRingBytes, maxGeometryRingBytes-16, 0, 16) {
		t.Fatal("exact remaining 16 bytes in max ring should fit")
	}
	if geometryRingHasRoom(maxGeometryRingBytes, maxGeometryRingBytes-16, 0, 17) {
		t.Fatal("17-byte request (aligns to 32) in max ring must trigger drain")
	}
	if geometryRingHasRoom(maxGeometryRingBytes, maxGeometryRingBytes-12, 0, 12) {
		t.Fatal("unaligned offset near end of max ring must not overflow remaining space")
	}

	// Growth within budget retires active buffer when offset > 0.
	if !geometryRingHasRoom(minGeometryRingSize, minGeometryRingSize, 0, 48) {
		t.Fatal("64 KiB full ring should grow to 128 KiB within 16 MiB budget")
	}
	// Budget exhaustion when retired + active + next growth exceeds 16 MiB.
	const half = maxGeometryRingBytes / 2
	if geometryRingHasRoom(half, half, half-minGeometryRingSize, 48) {
		t.Fatal("ring at 15.94 MiB must drain instead of growing past 16 MiB")
	}
	// Unused buffer (offset == 0) is replaced in place rather than retired.
	if !geometryRingHasRoom(half, 0, 0, half+1024) {
		t.Fatal("empty 8 MiB buffer should grow in place to 16 MiB")
	}

	// Oversized single batch (> 16 MiB): rejected while slot has live/retired bytes,
	// allowed once drained empty, and follow-up draw triggers drain to free it.
	const oversized = maxGeometryRingBytes + 4096
	if geometryRingHasRoom(minGeometryRingSize, 64, 0, oversized) {
		t.Fatal("oversized request must drain when active buffer has live bytes")
	}
	if geometryRingHasRoom(0, 0, minGeometryRingSize, oversized) {
		t.Fatal("oversized request must drain when retiredBytes > 0")
	}
	if !geometryRingHasRoom(minGeometryRingSize, 0, 0, oversized) {
		t.Fatal("oversized request must be allowed when slot is empty")
	}
	if geometryRingHasRoom(oversized, oversized, 0, 16) {
		t.Fatal("follow-up request after oversized buffer must trigger drain")
	}

	// Overflow safety near MaxUint64.
	if geometryRingHasRoom(math.MaxUint64, math.MaxUint64-16, 0, 32) {
		t.Fatal("must reject near-MaxUint64 offset/size overflow")
	}
	if geometryRingHasRoom(0, 0, 0, math.MaxUint64) {
		t.Fatal("must reject needBytes overflowing alignment")
	}
	if geometryRingHasRoom(minGeometryRingSize, 16, math.MaxUint64, 16) {
		t.Fatal("must reject retiredBytes overflowing budget on fast path")
	}
	if geometryRingHasRoom(minGeometryRingSize, minGeometryRingSize, math.MaxUint64, 16) {
		t.Fatal("must reject retiredBytes overflowing budget on growth path")
	}
}

func TestShouldReleaseGeometryRing(t *testing.T) {
	if shouldReleaseGeometryRing(0, 0, nil) {
		t.Fatal("empty ring should not report release")
	}

	const oversized = maxGeometryRingBytes + 1024
	if !shouldReleaseGeometryRing(oversized, oversized, nil) {
		t.Fatal("oversized ring must be released on mid-frame reset (use == nil)")
	}
	var p1 recent.Peak
	if !shouldReleaseGeometryRing(oversized, oversized, &p1) {
		t.Fatal("oversized ring must be released on frame-end reset")
	}

	const bigRing = 4 * 1024 * 1024
	if shouldReleaseGeometryRing(bigRing, 1024, nil) {
		t.Fatal("normal ring must stay warm on mid-frame reset (use == nil)")
	}

	var shrinkPeak recent.Peak
	if shouldReleaseGeometryRing(bigRing, bigRing, &shrinkPeak) {
		t.Fatal("ring matching current peak should not shrink")
	}
	for range recent.Window / 2 {
		recent.Advance()
		if shouldReleaseGeometryRing(bigRing, 1024, &shrinkPeak) {
			t.Fatal("ring should remain warm within recent.Window")
		}
	}
	recent.AdvanceBy(2 * recent.Window)
	if !shouldReleaseGeometryRing(bigRing, 1024, &shrinkPeak) {
		t.Fatal("over-provisioned ring should shrink after 2*recent.Window small frames")
	}
	if shouldReleaseGeometryRing(minGeometryRingSize, 64, &shrinkPeak) {
		t.Fatal("ring at minGeometryRingSize should never shrink further")
	}
}
