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
	"errors"
	"fmt"
	"math"
)

// DMABufMaxPlanes is the maximum number of memory planes in a DMA-BUF image descriptor.
const DMABufMaxPlanes = 4

// DRMFormatModInvalid is DRM_FORMAT_MOD_INVALID ((1ULL << 56) - 1), signaling implicit
// modifier negotiation rather than an explicit DRM format modifier. Import refuses it:
// without an explicit modifier the buffer's layout cannot be described to the GPU.
const DRMFormatModInvalid uint64 = 0x00ffffffffffffff

// Supported DRM FourCC pixel formats for external DMA-BUF import (matching drm_fourcc.h).
const (
	DRMFormatARGB8888 uint32 = 'A' | ('R' << 8) | ('2' << 16) | ('4' << 24)
	DRMFormatXRGB8888 uint32 = 'X' | ('R' << 8) | ('2' << 16) | ('4' << 24)
	DRMFormatABGR8888 uint32 = 'A' | ('B' << 8) | ('2' << 16) | ('4' << 24)
	DRMFormatXBGR8888 uint32 = 'X' | ('B' << 8) | ('2' << 16) | ('4' << 24)

	// DRMFormatNV12 is 8-bit 4:2:0 in two planes: Y, then interleaved Cb, Cr at half the size.
	DRMFormatNV12 uint32 = 'N' | ('V' << 8) | ('1' << 16) | ('2' << 24) // 0x3231564e
)

// DMABufPlane describes one memory plane of a Linux DMA-BUF image.
type DMABufPlane struct {
	FD       int
	Stride   uint32
	Offset   uint32
	Modifier uint64
}

// DMABufDesc describes a Linux DMA-BUF image to import into the GPU driver.
type DMABufDesc struct {
	Width      int
	Height     int
	FourCC     uint32
	SyncFileFD int // -1 if none
	Planes     []DMABufPlane

	// YUVMatrix and YUVRange are how a DRM_FORMAT_NV12 buffer is converted to RGB. Any other
	// buffer ignores them, but they must be valid.
	YUVMatrix YUVMatrix
	YUVRange  YUVRange
}

// VulkanDRMInfo reports the Linux Vulkan device's DRM render node and supported
// DMA-BUF formats and modifiers.
type VulkanDRMInfo struct {
	Available   bool
	RenderNode  string
	RenderMajor int64
	RenderMinor int64
	Formats     []uint32
	Modifiers   map[uint32][]uint64
}

// DMABufImporter is implemented by graphics drivers that can query Linux Vulkan DRM
// capabilities and import external DMA-BUF images.
type DMABufImporter interface {
	QueryVulkanDRMInfo() VulkanDRMInfo

	// NewExternalDMABufImage imports desc and returns the backing image, or the two of an NV12
	// buffer, together with its pixel dimensions. Must be called on the render thread. On error,
	// onRelease is not registered or called.
	NewExternalDMABufImage(desc DMABufDesc, onRelease func()) (ExternalImageResult, error)
}

// ExternalReleasePoller is implemented by graphics drivers that import external images. A driver
// also collects the releases whenever it submits work; the poll is for when nothing is submitted.
type ExternalReleasePoller interface {
	// PollExternalReleases collects the disposed external images the GPU has finished using and
	// schedules their release callbacks, without waiting for the GPU or for the callbacks. It is
	// called on the render thread, possibly between two batches of a frame.
	PollExternalReleases() error

	// SubmitWouldWait reports whether running a batch now would first wait for the GPU to finish an
	// earlier frame. It is called on the render thread.
	SubmitWouldWait() bool
}

// IsSupportedDMABufFourCC reports whether fourcc is supported for external DMA-BUF import, by a
// driver that imports every format ggfx knows of: what a driver imports is what its VulkanDRMInfo
// lists.
func IsSupportedDMABufFourCC(fourcc uint32) bool {
	switch fourcc {
	case DRMFormatARGB8888, DRMFormatXRGB8888, DRMFormatABGR8888, DRMFormatXBGR8888, DRMFormatNV12:
		return true
	default:
		return false
	}
}

// ValidateDMABufDesc validates a DMA-BUF descriptor before handing it to a native driver.
// If maxImageSize > 0, Width and Height must not exceed maxImageSize.
//
// A DRM_FORMAT_NV12 buffer has even dimensions and exactly two planes: Y, a byte a pixel, and
// interleaved Cb, Cr at half the size, two bytes a chroma texel. A row of either is Width bytes
// then, which the stride of each must hold.
func ValidateDMABufDesc(desc DMABufDesc, maxImageSize int) error {
	if err := ValidateYUVOptions(desc.YUVMatrix, desc.YUVRange); err != nil {
		return err
	}
	if desc.Width <= 0 || desc.Height <= 0 {
		return fmt.Errorf("graphicsdriver: invalid DMA-BUF dimensions %dx%d", desc.Width, desc.Height)
	}
	if uint64(desc.Width) > math.MaxUint32 || uint64(desc.Height) > math.MaxUint32 {
		return fmt.Errorf("graphicsdriver: DMA-BUF dimensions %dx%d exceed uint32 range", desc.Width, desc.Height)
	}
	if maxImageSize > 0 && (desc.Width > maxImageSize || desc.Height > maxImageSize) {
		return fmt.Errorf("graphicsdriver: DMA-BUF dimensions %dx%d exceed max image size %d", desc.Width, desc.Height, maxImageSize)
	}
	if !IsSupportedDMABufFourCC(desc.FourCC) {
		return fmt.Errorf("graphicsdriver: unsupported DMA-BUF FourCC 0x%08x", desc.FourCC)
	}
	if desc.SyncFileFD < -1 || desc.SyncFileFD > math.MaxInt32 {
		return fmt.Errorf("graphicsdriver: invalid DMA-BUF sync_file FD %d", desc.SyncFileFD)
	}
	if len(desc.Planes) == 0 || len(desc.Planes) > DMABufMaxPlanes {
		return fmt.Errorf("graphicsdriver: invalid DMA-BUF plane count %d (must be 1..%d)", len(desc.Planes), DMABufMaxPlanes)
	}

	nv12 := desc.FourCC == DRMFormatNV12
	minRowBytes := uint64(desc.Width) * 4
	if nv12 {
		if desc.Width%2 != 0 || desc.Height%2 != 0 {
			return fmt.Errorf("graphicsdriver: NV12 DMA-BUF dimensions %dx%d must be even", desc.Width, desc.Height)
		}
		if len(desc.Planes) != 2 {
			return fmt.Errorf("graphicsdriver: NV12 DMA-BUF needs 2 planes (Y, CbCr), not %d", len(desc.Planes))
		}
		// A row of the chroma plane is Width/2 texels of 2 bytes: Width bytes, as one of Y is.
		minRowBytes = uint64(desc.Width)
	}
	if minRowBytes > math.MaxUint32 {
		return errors.New("graphicsdriver: DMA-BUF row stride overflows uint32")
	}
	mod0 := desc.Planes[0].Modifier
	if mod0 == DRMFormatModInvalid {
		return errors.New("graphicsdriver: DMA-BUF import needs an explicit DRM format modifier, not DRM_FORMAT_MOD_INVALID")
	}
	for idx, p := range desc.Planes {
		if p.FD < 0 || p.FD > math.MaxInt32 {
			return fmt.Errorf("graphicsdriver: invalid DMA-BUF plane %d FD %d", idx, p.FD)
		}
		if p.Modifier != mod0 {
			return fmt.Errorf("graphicsdriver: DMA-BUF plane %d modifier 0x%x mismatches plane 0 modifier 0x%x", idx, p.Modifier, mod0)
		}
		if idx == 0 {
			if uint64(p.Stride) < minRowBytes {
				return fmt.Errorf("graphicsdriver: DMA-BUF plane 0 stride %d is smaller than row bytes %d", p.Stride, minRowBytes)
			}
		} else if nv12 {
			if uint64(p.Stride) < minRowBytes {
				return fmt.Errorf("graphicsdriver: NV12 DMA-BUF plane %d stride %d is smaller than row bytes %d", idx, p.Stride, minRowBytes)
			}
		} else if p.Stride == 0 {
			return fmt.Errorf("graphicsdriver: DMA-BUF plane %d stride must be non-zero", idx)
		}
	}
	return nil
}
