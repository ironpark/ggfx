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

package graphicscommand

import (
	"errors"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// QueryVulkanDRMInfo queries Linux Vulkan DRM render-node and format/modifier
// capabilities from graphicsDriver. Returns a zero VulkanDRMInfo when the
// driver does not support Vulkan DMA-BUF import.
func QueryVulkanDRMInfo(graphicsDriver graphicsdriver.Graphics) graphicsdriver.VulkanDRMInfo {
	importer, ok := graphicsDriver.(graphicsdriver.DMABufImporter)
	if !ok {
		return graphicsdriver.VulkanDRMInfo{}
	}
	return importer.QueryVulkanDRMInfo()
}

// PollExternalReleases has graphicsDriver, on the render thread, collect the external images whose
// GPU use has ended and schedule their release callbacks. It does nothing for a driver that imports
// no external image.
func PollExternalReleases(graphicsDriver graphicsdriver.Graphics) error {
	poller, ok := graphicsDriver.(graphicsdriver.ExternalReleasePoller)
	if !ok {
		return nil
	}
	var err error
	if threadErr := runOnRenderThread(func() {
		err = poller.PollExternalReleases()
	}, true); threadErr != nil {
		return threadErr
	}
	return err
}

// SubmitWouldWait reports whether graphicsDriver, once the render thread has run what was queued for
// it, would wait for the GPU to run a batch.
func SubmitWouldWait(graphicsDriver graphicsdriver.Graphics) bool {
	poller, ok := graphicsDriver.(graphicsdriver.ExternalReleasePoller)
	if !ok {
		return false
	}
	var wait bool
	// A stopped render thread waits for nothing: the flush reports it.
	_ = runOnRenderThread(func() {
		wait = poller.SubmitWouldWait()
	}, true)
	return wait
}

// HasPendingDisposals reports whether a failed flush left disposals to the next one.
func HasPendingDisposals() bool {
	return theCommandQueueManager.hasPendingDisposals()
}

// IsTerminalError reports whether err means that the driver will run no command anymore.
func IsTerminalError(err error) bool {
	return isTerminalError(err)
}

// NewExternalDMABufImage synchronously imports a Linux DMA-BUF image on the
// render thread and returns a live, non-screen, RGBA8 Image proxy.
func NewExternalDMABufImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.DMABufDesc, onRelease func()) (*Image, error) {
	importer, ok := graphicsDriver.(graphicsdriver.DMABufImporter)
	if !ok {
		return nil, errors.ErrUnsupported
	}

	var drvImg graphicsdriver.Image
	var err error
	if threadErr := runOnRenderThread(func() {
		drvImg, err = importer.NewExternalDMABufImage(desc, onRelease)
	}, true); threadErr != nil {
		return nil, threadErr
	}
	if err != nil {
		return nil, err
	}

	return &Image{
		image:          drvImg,
		state:          proxyLive,
		width:          desc.Width,
		height:         desc.Height,
		internalWidth:  desc.Width,
		internalHeight: desc.Height,
		format:         graphicsdriver.PixelFormatRGBA8,
		attribute:      "dmabuf",
		id:             genNextImageID(),
	}, nil
}
