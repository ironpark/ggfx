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

package render

import (
	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// QueryVulkanDRMInfo queries Linux Vulkan DRM render-node and format/modifier
// capabilities from the active graphics driver. Returns a zero VulkanDRMInfo
// before Init, after Terminate, or on non-Vulkan drivers.
func QueryVulkanDRMInfo() graphicsdriver.VulkanDRMInfo {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	if state.Load() != phaseRunning || !deviceReady.Load() || driver == nil {
		return graphicsdriver.VulkanDRMInfo{}
	}
	return graphicscommand.QueryVulkanDRMInfo(driver)
}

// NewExternalDMABufImage imports a Linux DMA-BUF into an unmanaged, non-atlased
// read-only render Image without CPU pixel caching.
func NewExternalDMABufImage(desc graphicsdriver.DMABufDesc, onRelease func()) (*Image, error) {
	return newExternalImage("NewExternalDMABufImage", func(g graphicsdriver.Graphics, onRel, onDealloc func()) (*atlas.Image, error) {
		return atlas.NewExternalDMABufImage(g, desc, onRel, onDealloc)
	}, onRelease)
}
