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
	"errors"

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
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	if state.Load() != phaseRunning {
		return nil, errors.New("render: NewExternalDMABufImage is called before Init or after Terminate")
	}
	if !deviceReady.Load() || driver == nil {
		return nil, errors.New("render: graphics device is not ready")
	}
	// The releaser's goroutine cannot run graphics commands where the render thread is the caller's.
	var onDeallocate func()
	if !options.SingleThread {
		onDeallocate = theExternalReleaser.notify
	}
	atlasImg, err := atlas.NewExternalDMABufImage(driver, desc, onRelease, onDeallocate)
	if err != nil {
		return nil, err
	}
	return &Image{
		img:       atlasImg,
		width:     desc.Width,
		height:    desc.Height,
		imageType: atlas.ImageTypeUnmanaged,
		format:    graphicsdriver.PixelFormatRGBA8,
		external:  true,
		id:        lastImageID.Add(1),
		lastBlend: graphicsdriver.BlendSourceOver,
	}, nil
}
