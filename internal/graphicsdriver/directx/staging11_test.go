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

	"github.com/ironpark/ggfx/internal/recent"
)

func TestStagingDimensions(t *testing.T) {
	tests := []struct {
		name         string
		curW, curH   int
		reqW, reqH   int
		wantW, wantH int
		wantPoolable bool
	}{
		{
			name:         "initial_small_allocation",
			curW:         0,
			curH:         0,
			reqW:         64,
			reqH:         32,
			wantW:        64,
			wantH:        32,
			wantPoolable: true,
		},
		{
			name:         "reuse_exact",
			curW:         64,
			curH:         32,
			reqW:         64,
			reqH:         32,
			wantW:        64,
			wantH:        32,
			wantPoolable: true,
		},
		{
			name:         "reuse_smaller",
			curW:         256,
			curH:         128,
			reqW:         64,
			reqH:         64,
			wantW:        256,
			wantH:        128,
			wantPoolable: true,
		},
		{
			name:         "monotonic_growth_width",
			curW:         64,
			curH:         128,
			reqW:         256,
			reqH:         32,
			wantW:        256,
			wantH:        128,
			wantPoolable: true,
		},
		{
			name:         "monotonic_growth_height",
			curW:         256,
			curH:         64,
			reqW:         32,
			reqH:         128,
			wantW:        256,
			wantH:        128,
			wantPoolable: true,
		},
		{
			name:         "exact_max_cap_is_poolable",
			curW:         0,
			curH:         0,
			reqW:         2048,
			reqH:         2048, // 2048*2048*4 = 16 MiB
			wantW:        2048,
			wantH:        2048,
			wantPoolable: true,
		},
		{
			name:         "over_max_cap_is_one_off",
			curW:         256,
			curH:         256,
			reqW:         4096,
			reqH:         1025, // > 16 MiB
			wantW:        4096,
			wantH:        1025,
			wantPoolable: false,
		},
		{
			name:         "monotonic_union_exceeds_cap_reallocates_to_req",
			curW:         4096,
			curH:         1024, // 16 MiB
			reqW:         512,
			reqH:         2048, // 4 MiB, but union 4096x2048 = 32 MiB > 16 MiB
			wantW:        512,
			wantH:        2048,
			wantPoolable: true,
		},
		{
			name:         "non_positive_request",
			curW:         64,
			curH:         64,
			reqW:         0,
			reqH:         32,
			wantW:        0,
			wantH:        32,
			wantPoolable: false,
		},
		{
			name:         "huge_request_no_overflow",
			curW:         64,
			curH:         64,
			reqW:         math.MaxInt32,
			reqH:         math.MaxInt32,
			wantW:        math.MaxInt32,
			wantH:        math.MaxInt32,
			wantPoolable: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotW, gotH, gotPoolable := stagingDimensions(tc.curW, tc.curH, tc.reqW, tc.reqH)
			if gotW != tc.wantW || gotH != tc.wantH || gotPoolable != tc.wantPoolable {
				t.Errorf("stagingDimensions(%d, %d, %d, %d) = (%d, %d, %v), want (%d, %d, %v)",
					tc.curW, tc.curH, tc.reqW, tc.reqH, gotW, gotH, gotPoolable, tc.wantW, tc.wantH, tc.wantPoolable)
			}
		})
	}
}

func TestShouldTrimStaging(t *testing.T) {
	t.Run("no_texture_never_trims", func(t *testing.T) {
		var wUse, hUse recent.Peak
		if shouldTrimStaging(0, 0, &wUse, &hUse) {
			t.Fatal("shouldTrimStaging(0, 0) = true, want false")
		}
		if shouldTrimStaging(64, 0, &wUse, &hUse) {
			t.Fatal("shouldTrimStaging(64, 0) = true, want false")
		}
	})

	t.Run("small_idle_texture_releases_completely_after_window", func(t *testing.T) {
		var wUse, hUse recent.Peak
		// 64x64 RGBA8 = 16 KiB, smaller than minStagingTextureBytes (64 KiB).
		wUse.ObserveNow(64)
		hUse.ObserveNow(64)
		if shouldTrimStaging(64, 64, &wUse, &hUse) {
			t.Fatal("freshly used small staging texture trimmed immediately")
		}

		// Stay warm within one window.
		for range recent.Window / 2 {
			recent.Advance()
			if shouldTrimStaging(64, 64, &wUse, &hUse) {
				t.Fatal("small staging texture trimmed before idle window expired")
			}
		}

		// After 2*Window frames with no ReadPixels, recent peaks reach 0 and even a tiny texture is freed.
		recent.AdvanceBy(2 * recent.Window)
		if !shouldTrimStaging(64, 64, &wUse, &hUse) {
			t.Fatal("idle small staging texture was not released after 2*recent.Window frames")
		}
	})

	t.Run("oversized_texture_shrinks_when_only_small_reads_continue", func(t *testing.T) {
		var wUse, hUse recent.Peak
		// Initial 1024x1024 read (4 MiB).
		wUse.ObserveNow(1024)
		hUse.ObserveNow(1024)
		if shouldTrimStaging(1024, 1024, &wUse, &hUse) {
			t.Fatal("staging texture trimmed while peak matches its size")
		}

		// Follow-up small reads (64x64 = 16 KiB) keep peak non-zero, but 4 MiB stays warm within Window.
		for range recent.Window / 2 {
			recent.Advance()
			wUse.ObserveNow(64)
			hUse.ObserveNow(64)
			if shouldTrimStaging(1024, 1024, &wUse, &hUse) {
				t.Fatal("oversized staging texture trimmed within recent.Window")
			}
		}

		// Once the 4 MiB spike ages out, 4 MiB > ShrinkFactor * max(16 KiB, 64 KiB) triggers trim.
		recent.AdvanceBy(2 * recent.Window)
		wUse.ObserveNow(64)
		hUse.ObserveNow(64)
		if !shouldTrimStaging(1024, 1024, &wUse, &hUse) {
			t.Fatal("oversized staging texture did not trim after spike aged out")
		}
	})

	t.Run("alternating_aspect_ratios_do_not_thrash", func(t *testing.T) {
		var wUse, hUse recent.Peak
		// ReadPixels(512, 64) + ReadPixels(64, 512) grow the pooled texture monotonically to 512x512 (1 MiB).
		for range 3 * recent.Window {
			recent.Advance()
			wUse.ObserveNow(512)
			hUse.ObserveNow(64)
			wUse.ObserveNow(64)
			hUse.ObserveNow(512)
			if shouldTrimStaging(512, 512, &wUse, &hUse) {
				t.Fatal("monotonically grown 512x512 staging texture thrashed on alternating aspect ratios")
			}
		}
	})

	t.Run("steady_active_texture_not_trimmed", func(t *testing.T) {
		var wUse, hUse recent.Peak
		// 256x256 = 256 KiB used every frame.
		for range 3 * recent.Window {
			recent.Advance()
			wUse.ObserveNow(256)
			hUse.ObserveNow(256)
			if shouldTrimStaging(256, 256, &wUse, &hUse) {
				t.Fatal("actively used staging texture should not trim")
			}
		}
	})
}
