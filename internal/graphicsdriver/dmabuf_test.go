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

package graphicsdriver

import (
	"math"
	"testing"
)

func TestIsSupportedDMABufFourCC(t *testing.T) {
	supported := []uint32{
		DRMFormatARGB8888,
		DRMFormatXRGB8888,
		DRMFormatABGR8888,
		DRMFormatXBGR8888,
		DRMFormatNV12,
	}
	for _, cc := range supported {
		if !IsSupportedDMABufFourCC(cc) {
			t.Errorf("IsSupportedDMABufFourCC(0x%08x) = false, want true", cc)
		}
	}
	for _, cc := range []uint32{0, 0x3132564E /* NV21 */, 0x30313050 /* P010 */, 0x30335241 /* AR30 */, 0xFFFFFFFF} {
		if IsSupportedDMABufFourCC(cc) {
			t.Errorf("IsSupportedDMABufFourCC(0x%08x) = true, want false", cc)
		}
	}
}

func TestValidateDMABufDesc(t *testing.T) {
	valid := func() DMABufDesc {
		return DMABufDesc{
			Width:      640,
			Height:     480,
			FourCC:     DRMFormatARGB8888,
			SyncFileFD: -1,
			Planes: []DMABufPlane{
				{FD: 7, Stride: 640 * 4, Offset: 0, Modifier: 0},
			},
		}
	}

	if err := ValidateDMABufDesc(valid(), 4096); err != nil {
		t.Fatalf("valid single-plane desc failed: %v", err)
	}

	// Valid multi-plane with explicit modifier and sync_file.
	multi := valid()
	multi.FourCC = DRMFormatXBGR8888
	multi.SyncFileFD = 9
	multi.Planes = []DMABufPlane{
		{FD: 7, Stride: 640 * 4, Offset: 0, Modifier: 0x0100000000000001},
		{FD: 8, Stride: 64, Offset: 640 * 480 * 4, Modifier: 0x0100000000000001},
	}
	if err := ValidateDMABufDesc(multi, 4096); err != nil {
		t.Fatalf("valid multi-plane desc failed: %v", err)
	}

	badCases := []struct {
		name    string
		maxSize int
		mutate  func(*DMABufDesc)
	}{
		{"zero_width", 4096, func(d *DMABufDesc) { d.Width = 0 }},
		{"neg_height", 4096, func(d *DMABufDesc) { d.Height = -1 }},
		{"exceeds_max_width", 512, func(d *DMABufDesc) {}},
		{"exceeds_max_height", 640, func(d *DMABufDesc) { d.Height = 641 }},
		{"unsupported_fourcc", 4096, func(d *DMABufDesc) { d.FourCC = 0x30335241 /* AR30 */ }},
		{"nv12_fourcc_with_rgba_layout", 4096, func(d *DMABufDesc) { d.FourCC = DRMFormatNV12 }},
		{"invalid_sync_fd_neg2", 4096, func(d *DMABufDesc) { d.SyncFileFD = -2 }},
		{"invalid_sync_fd_overflow", 4096, func(d *DMABufDesc) { d.SyncFileFD = math.MaxInt32 + 1 }},
		{"no_planes", 4096, func(d *DMABufDesc) { d.Planes = nil }},
		{"too_many_planes", 4096, func(d *DMABufDesc) {
			d.Planes = make([]DMABufPlane, DMABufMaxPlanes+1)
			for i := range d.Planes {
				d.Planes[i] = DMABufPlane{FD: i + 1, Stride: 640 * 4}
			}
		}},
		{"neg_plane_fd", 4096, func(d *DMABufDesc) { d.Planes[0].FD = -1 }},
		{"plane0_stride_too_small", 4096, func(d *DMABufDesc) { d.Planes[0].Stride = 640*4 - 1 }},
		{"aux_plane_zero_stride", 4096, func(d *DMABufDesc) {
			d.Planes = append(d.Planes, DMABufPlane{FD: 8, Stride: 0, Modifier: 0})
		}},
		{"implicit_modifier", 4096, func(d *DMABufDesc) { d.Planes[0].Modifier = DRMFormatModInvalid }},
		{"mismatched_modifier", 4096, func(d *DMABufDesc) {
			d.Planes = append(d.Planes, DMABufPlane{FD: 8, Stride: 64, Modifier: 1})
		}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			d := valid()
			tc.mutate(&d)
			if err := ValidateDMABufDesc(d, tc.maxSize); err == nil {
				t.Errorf("ValidateDMABufDesc(%+v, max=%d) = nil, want error", d, tc.maxSize)
			}
		})
	}
}

func FuzzValidateDMABufDesc(f *testing.F) {
	f.Add(640, 480, DRMFormatARGB8888, -1, 1, 5, uint32(2560), uint32(0), uint64(0), 4096)
	f.Add(0, 0, uint32(0), -2, 0, -1, uint32(0), uint32(0), DRMFormatModInvalid, 1024)
	f.Add(1920, 1080, DRMFormatXRGB8888, 3, 2, 10, uint32(7680), uint32(4096), uint64(1), 8192)
	f.Add(1920, 1080, DRMFormatNV12, -1, 2, 10, uint32(1920), uint32(0), uint64(0), 8192)
	f.Add(1921, 1080, DRMFormatNV12, -1, 2, 10, uint32(1921), uint32(0), uint64(0), 8192)
	f.Add(1920, 1080, DRMFormatNV12, -1, 1, 10, uint32(960), uint32(0), uint64(0), 8192)

	f.Fuzz(func(t *testing.T, w, h int, fourcc uint32, syncFD, planeCount, fd int, stride, offset uint32, mod uint64, maxSize int) {
		var planes []DMABufPlane
		if planeCount > 0 && planeCount <= 8 {
			planes = make([]DMABufPlane, planeCount)
			for i := range planes {
				planes[i] = DMABufPlane{
					FD:       fd,
					Stride:   stride,
					Offset:   offset,
					Modifier: mod,
				}
			}
		}
		desc := DMABufDesc{
			Width:      w,
			Height:     h,
			FourCC:     fourcc,
			SyncFileFD: syncFD,
			Planes:     planes,
		}
		err := ValidateDMABufDesc(desc, maxSize)
		if err == nil {
			if desc.Width <= 0 || desc.Height <= 0 {
				t.Fatalf("accepted non-positive dimensions: %+v", desc)
			}
			if maxSize > 0 && (desc.Width > maxSize || desc.Height > maxSize) {
				t.Fatalf("accepted dimensions exceeding maxSize %d: %+v", maxSize, desc)
			}
			if !IsSupportedDMABufFourCC(desc.FourCC) {
				t.Fatalf("accepted unsupported FourCC: 0x%08x", desc.FourCC)
			}
			if len(desc.Planes) == 0 || len(desc.Planes) > DMABufMaxPlanes {
				t.Fatalf("accepted invalid plane count: %d", len(desc.Planes))
			}
			if desc.SyncFileFD < -1 {
				t.Fatalf("accepted invalid syncFD: %d", desc.SyncFileFD)
			}
			for _, p := range desc.Planes {
				if p.FD < 0 {
					t.Fatalf("accepted negative plane FD: %d", p.FD)
				}
			}
			if desc.FourCC == DRMFormatNV12 {
				if desc.Width%2 != 0 || desc.Height%2 != 0 {
					t.Fatalf("accepted odd NV12 dimensions: %+v", desc)
				}
				if len(desc.Planes) != 2 {
					t.Fatalf("accepted NV12 with %d planes", len(desc.Planes))
				}
				for idx, p := range desc.Planes {
					if uint64(p.Stride) < uint64(desc.Width) {
						t.Fatalf("accepted insufficient NV12 plane %d stride %d for width %d", idx, p.Stride, desc.Width)
					}
				}
			} else if uint64(desc.Planes[0].Stride) < uint64(desc.Width)*4 {
				t.Fatalf("accepted insufficient stride %d for width %d", desc.Planes[0].Stride, desc.Width)
			}
		}
	})
}
