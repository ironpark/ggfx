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
	"fmt"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// Size returns the image's logical size in pixels.
func (i *Image) Size() (int, int) {
	return i.width, i.height
}

// QueryIOSurfaceInfo queries macOS IOSurface external import capabilities from graphicsDriver.
// Returns a zero IOSurfaceInfo when the driver does not support IOSurface import.
func QueryIOSurfaceInfo(graphicsDriver graphicsdriver.Graphics) graphicsdriver.IOSurfaceInfo {
	importer, ok := graphicsDriver.(graphicsdriver.IOSurfaceImporter)
	if !ok {
		return graphicsdriver.IOSurfaceInfo{}
	}
	return importer.QueryIOSurfaceInfo()
}

// QueryD3DExternalInfo queries Windows Direct3D shared texture import capabilities from
// graphicsDriver. Returns a zero D3DExternalInfo when the driver does not support D3D shared
// texture import.
func QueryD3DExternalInfo(graphicsDriver graphicsdriver.Graphics) graphicsdriver.D3DExternalInfo {
	importer, ok := graphicsDriver.(graphicsdriver.D3DTextureImporter)
	if !ok {
		return graphicsdriver.D3DExternalInfo{}
	}
	return importer.QueryD3DExternalInfo()
}

// NewExternalImage synchronously runs importFn on the render thread and wraps the resulting
// driver image in a live, non-screen, RGBA8 Image proxy using the authoritative (width, height)
// returned by importFn without InternalImageSize rounding.
func NewExternalImage(importFn func() (img graphicsdriver.Image, width, height int, err error), attribute string) (*Image, error) {
	var drvImg graphicsdriver.Image
	var width, height int
	var err error
	if threadErr := runOnRenderThread(func() {
		drvImg, width, height, err = importFn()
		if err == nil && (drvImg == nil || width <= 0 || height <= 0) {
			if drvImg != nil {
				drvImg.Dispose()
				drvImg = nil
			}
			err = fmt.Errorf("graphicscommand: external image import returned invalid dimensions %dx%d", width, height)
		}
	}, true); threadErr != nil {
		return nil, threadErr
	}
	if err != nil {
		return nil, err
	}

	return &Image{
		image:          drvImg,
		state:          proxyLive,
		width:          width,
		height:         height,
		internalWidth:  width,
		internalHeight: height,
		format:         graphicsdriver.PixelFormatRGBA8,
		attribute:      attribute,
		id:             genNextImageID(),
	}, nil
}

// NewExternalIOSurfaceImage synchronously imports a macOS IOSurface image on the render thread
// and returns a live, non-screen, RGBA8 Image proxy sized to the surface's authoritative dimensions.
func NewExternalIOSurfaceImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.IOSurfaceDesc, onRelease func()) (*Image, error) {
	importer, ok := graphicsDriver.(graphicsdriver.IOSurfaceImporter)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return NewExternalImage(func() (graphicsdriver.Image, int, int, error) {
		return importer.NewExternalIOSurfaceImage(desc, onRelease)
	}, "iosurface")
}

// NewExternalD3DTextureImage synchronously imports a Windows Direct3D shared texture on the render
// thread and returns a live, non-screen, RGBA8 Image proxy sized to the texture's authoritative
// dimensions.
func NewExternalD3DTextureImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (*Image, error) {
	importer, ok := graphicsDriver.(graphicsdriver.D3DTextureImporter)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return NewExternalImage(func() (graphicsdriver.Image, int, int, error) {
		return importer.NewExternalD3DTextureImage(desc, onRelease)
	}, "d3d")
}

// RunExternal runs f on the render thread with the driver, after every command queued so far, and
// waits for it. When dst is non-nil, its buffered pixel writes are flushed ahead of f, dst is
// verified to be live on the render thread, and its driver image is passed to f; when dst is nil,
// f receives nil as its image argument. f runs inside the driver's Begin and End, as the last
// operation of an intermediate flush: it may set vertices of its own, as no command of the queue
// runs after it in that batch.
func RunExternal(graphicsDriver graphicsdriver.Graphics, dst *Image, f func(graphicsdriver.Graphics, graphicsdriver.Image) error) error {
	if dst == nil {
		return RunExternalMulti(graphicsDriver, nil, func(g graphicsdriver.Graphics, _ []graphicsdriver.Image) error {
			return f(g, nil)
		})
	}
	return RunExternalMulti(graphicsDriver, []*Image{dst}, func(g graphicsdriver.Graphics, imgs []graphicsdriver.Image) error {
		return f(g, imgs[0])
	})
}

// RunExternalMulti is like RunExternal for multiple destination images in one command-queue flush.
// Each non-nil entry in dsts has its buffered pixel writes flushed ahead of f, is verified to be
// live on the render thread, and has its driver image passed at the same index in imgs.
func RunExternalMulti(graphicsDriver graphicsdriver.Graphics, dsts []*Image, f func(graphicsdriver.Graphics, []graphicsdriver.Image) error) error {
	// The flush enqueues the buffered writes of dsts, as of every image, ahead of f.
	return theCommandQueueManager.flushWithBorrowed(graphicsDriver, func(g graphicsdriver.Graphics) error {
		if len(dsts) == 0 {
			return f(g, nil)
		}
		imgs := make([]graphicsdriver.Image, len(dsts))
		for i, dst := range dsts {
			if dst == nil {
				continue
			}
			if dst.state != proxyLive || dst.image == nil {
				return fmt.Errorf("%w: run-external dst image is not live", ErrInvalidProxyState)
			}
			imgs[i] = dst.image
		}
		return f(g, imgs)
	})
}
