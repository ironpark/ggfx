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

package host

import (
	"slices"

	"github.com/ironpark/ggfx/internal/render"
)

// VulkanDRMInfo describes the Linux Vulkan device's DRM render node and
// supported DMA-BUF pixel formats and DRM format modifiers.
type VulkanDRMInfo struct {
	Available   bool
	RenderNode  string // e.g. "/dev/dri/renderD128"
	RenderMajor int64
	RenderMinor int64
	// Formats are the DRM FourCC formats that can be imported, and Modifiers the DRM format
	// modifiers each can be imported with. DRM_FORMAT_NV12 (0x3231564e) is among them where the
	// driver and the device import NV12 (see [ggfx.DMABufDesc]).
	Formats   []uint32
	Modifiers map[uint32][]uint64
}

// PollReleases collects external images ([ggfx.NewExternalDMABufImage],
// [ggfx.NewExternalIOSurfaceImage], and [ggfx.NewExternalD3DTextureImage]) that were deallocated
// and that the GPU has finished using, releases their OS backing resources, and schedules their
// onRelease callbacks. It waits neither for the GPU nor for the callbacks. pending is how many
// deallocated external images have not yet finished GPU retirement (including those imported with
// a nil onRelease): while it is not 0, there is a reason to poll again.
//
// The renderer collects the releases by itself, so only an application that sets
// [Options.SingleThread] has to call PollReleases, on the renderer's thread, when it waits for a
// buffer back without rendering or trimming. Others can call it from any goroutine to have a
// buffer back sooner.
//
// Outside a frame, PollReleases first runs the graphics commands queued so far if a deallocation
// is among them. An error of theirs is returned and also recorded for the next [BeginFrame]. Inside
// a frame it only collects, as the flush that follows the frame runs its commands. It also only
// collects while running the commands would wait for the GPU to finish an earlier frame.
func PollReleases() (pending int, err error) {
	return render.PollExternalReleases()
}

// QueryVulkanDRMInfo reports the Linux Vulkan device's DRM render node and
// supported DMA-BUF formats and modifiers. Only modifiers the device can import
// and sample are listed; import needs VK_EXT_image_drm_format_modifier and
// VK_EXT_queue_family_foreign, so devices without them list none. It returns a zero VulkanDRMInfo
// (Available == false) before [Init], after [Terminate], or when the active
// graphics driver does not support Linux Vulkan DMA-BUF import.
func QueryVulkanDRMInfo() VulkanDRMInfo {
	info := render.QueryVulkanDRMInfo()
	if !info.Available {
		return VulkanDRMInfo{}
	}
	var mods map[uint32][]uint64
	if len(info.Modifiers) > 0 {
		mods = make(map[uint32][]uint64, len(info.Modifiers))
		for k, v := range info.Modifiers {
			mods[k] = slices.Clone(v)
		}
	}
	return VulkanDRMInfo{
		Available:   true,
		RenderNode:  info.RenderNode,
		RenderMajor: info.RenderMajor,
		RenderMinor: info.RenderMinor,
		Formats:     slices.Clone(info.Formats),
		Modifiers:   mods,
	}
}
