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

// NewExternalImage synchronously runs importFn on the render thread and wraps the driver image it
// gives in a live, non-screen, RGBA8 Image proxy of the authoritative size importFn returns,
// without InternalImageSize rounding.
//
// For an NV12 image (see graphicsdriver.ExternalImageResult) importFn gives two driver images:
// yImg is the proxy of the Y plane, of the image's size, and uvImg that of the chroma plane, of
// its own. uvImg is nil for an image of one plane. The two proxies are disposed separately, and
// the driver releases their shared backing after both are. yuvMatrix and yuvRange are those the
// result reports, which a caller resolves against what it asked for (see
// graphicsdriver.ResolveYUVOptions); they are the defaults for an image of one plane.
//
// A result that is not a valid one is disposed, both images of it, and reported as an error.
func NewExternalImage(importFn func() (graphicsdriver.ExternalImageResult, error), attribute string) (yImg, uvImg *Image, yuvMatrix graphicsdriver.YUVMatrix, yuvRange graphicsdriver.YUVRange, err error) {
	var res graphicsdriver.ExternalImageResult
	if threadErr := runOnRenderThread(func() {
		res, err = importFn()
		if err != nil {
			// A driver that fails gives no image. One that gives some anyway has them disposed.
			res.Dispose()
			res = graphicsdriver.ExternalImageResult{}
			return
		}
		if err = validateExternalImageResult(res); err != nil {
			res.Dispose()
			res = graphicsdriver.ExternalImageResult{}
		}
	}, true); threadErr != nil {
		return nil, nil, 0, 0, threadErr
	}
	if err != nil {
		return nil, nil, 0, 0, err
	}

	yImg = newExternalImageProxy(res.Image, res.Width, res.Height, attribute)
	if !res.IsNV12() {
		return yImg, nil, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault, nil
	}
	uvImg = newExternalImageProxy(res.UVImage, res.UVWidth, res.UVHeight, attribute+"-uv")
	return yImg, uvImg, res.YUVMatrix, res.YUVRange, nil
}

// validateExternalImageResult reports what is wrong with the result of an import that succeeded.
func validateExternalImageResult(res graphicsdriver.ExternalImageResult) error {
	if res.Image == nil || res.Width <= 0 || res.Height <= 0 {
		return fmt.Errorf("graphicscommand: external image import returned invalid dimensions %dx%d", res.Width, res.Height)
	}
	if !res.IsNV12() {
		return nil
	}
	if res.UVImage == res.Image {
		return errors.New("graphicscommand: external NV12 image import returned one image for both planes")
	}
	// The chroma plane is half the size, rounded up: the shaders read it at half a luma position.
	if res.UVWidth != (res.Width+1)/2 || res.UVHeight != (res.Height+1)/2 {
		return fmt.Errorf("graphicscommand: external NV12 image import returned a %dx%d chroma plane for a %dx%d image", res.UVWidth, res.UVHeight, res.Width, res.Height)
	}
	if err := graphicsdriver.ValidateYUVOptions(res.YUVMatrix, res.YUVRange); err != nil {
		return fmt.Errorf("graphicscommand: external NV12 image import returned invalid color metadata: %w", err)
	}
	return nil
}

func newExternalImageProxy(drvImg graphicsdriver.Image, width, height int, attribute string) *Image {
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
	}
}

// NewExternalIOSurfaceImage synchronously imports a macOS IOSurface image on the render thread
// and returns a live, non-screen, RGBA8 Image proxy sized to the surface's authoritative
// dimensions, and for an NV12 surface the proxy of its chroma plane as well, with the matrix and
// range it is converted to RGB with (see NewExternalImage).
func NewExternalIOSurfaceImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.IOSurfaceDesc, onRelease func()) (yImg, uvImg *Image, yuvMatrix graphicsdriver.YUVMatrix, yuvRange graphicsdriver.YUVRange, err error) {
	importer, ok := graphicsDriver.(graphicsdriver.IOSurfaceImporter)
	if !ok {
		return nil, nil, 0, 0, errors.ErrUnsupported
	}
	return newResolvedExternalImage(desc.YUVMatrix, desc.YUVRange, func() (graphicsdriver.ExternalImageResult, error) {
		return importer.NewExternalIOSurfaceImage(desc, onRelease)
	}, "iosurface")
}

// NewExternalD3DTextureImage synchronously imports a Windows Direct3D shared texture on the render
// thread and returns a live, non-screen, RGBA8 Image proxy sized to the texture's authoritative
// dimensions, and for an NV12 texture the proxy of its chroma plane as well, with the matrix and
// range it is converted to RGB with (see NewExternalImage).
func NewExternalD3DTextureImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (yImg, uvImg *Image, yuvMatrix graphicsdriver.YUVMatrix, yuvRange graphicsdriver.YUVRange, err error) {
	importer, ok := graphicsDriver.(graphicsdriver.D3DTextureImporter)
	if !ok {
		return nil, nil, 0, 0, errors.ErrUnsupported
	}
	return newResolvedExternalImage(desc.YUVMatrix, desc.YUVRange, func() (graphicsdriver.ExternalImageResult, error) {
		return importer.NewExternalD3DTextureImage(desc, onRelease)
	}, "d3d")
}

// newResolvedExternalImage is NewExternalImage with the matrix and range of an NV12 image resolved:
// what the descriptor asked for (reqM, reqR), else what the import found, else what the defaults
// stand for (see graphicsdriver.ResolveYUVOptions).
func newResolvedExternalImage(reqM graphicsdriver.YUVMatrix, reqR graphicsdriver.YUVRange, importFn func() (graphicsdriver.ExternalImageResult, error), attribute string) (yImg, uvImg *Image, yuvMatrix graphicsdriver.YUVMatrix, yuvRange graphicsdriver.YUVRange, err error) {
	yImg, uvImg, detM, detR, err := NewExternalImage(importFn, attribute)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if uvImg == nil {
		return yImg, nil, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault, nil
	}
	yuvMatrix, yuvRange = graphicsdriver.ResolveYUVOptions(reqM, reqR, detM, detR)
	return yImg, uvImg, yuvMatrix, yuvRange, nil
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
