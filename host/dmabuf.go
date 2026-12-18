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
	Formats     []uint32
	Modifiers   map[uint32][]uint64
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
