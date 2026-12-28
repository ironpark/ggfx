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

package atlas

import (
	"errors"
	"image"
	"runtime"

	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// Size returns the image's logical size in pixels.
func (i *Image) Size() (int, int) {
	return i.width, i.height
}

// NewExternalImage imports an externally backed GPU texture into an isolated, unmanaged,
// non-atlased atlas Image using importFn.
//
// Even when onRelease is nil, NewExternalImage installs internal release tracking and passes a
// non-nil release wrapper to importFn so that Deallocate and GC cleanup flush disposals and let
// idle applications (via onDeallocate) and PollExternalReleases reclaim OS backing resources
// promptly once GPU reads retire.
//
// onDeallocate (optional) is called when the image is deallocated or collected: someone must poll
// for the release from then on (see PollExternalReleases). It must not block, nor call this package.
func NewExternalImage(
	graphicsDriver graphicsdriver.Graphics,
	importFn func(onRelease func()) (*graphicscommand.Image, error),
	onRelease, onDeallocate func(),
) (*Image, error) {
	if !inited.Load() {
		backendsM.Lock()
		err := initialize(graphicsDriver)
		backendsM.Unlock()
		if err != nil {
			return nil, err
		}
	}

	release := &externalRelease{onDeallocate: onDeallocate}
	userRelease := onRelease
	wrappedRelease := func() {
		release.release()
		if userRelease != nil {
			userRelease()
		}
	}

	cmdImg, err := importFn(wrappedRelease)
	if err != nil {
		return nil, err
	}

	w, h := cmdImg.Size()
	b := &backend{
		width:        w,
		height:       h,
		backendImage: cmdImg,
		format:       graphicsdriver.PixelFormatRGBA8,
	}
	i := &Image{
		imageImpl: &imageImpl{
			width:     w,
			height:    h,
			imageType: ImageTypeUnmanaged,
			format:    graphicsdriver.PixelFormatRGBA8,
			backend:   b,
			release:   release,
		},
	}

	backendsM.Lock()
	theBackends = append(theBackends, b)
	i.cleanup = runtime.AddCleanup(i, (*imageImpl).cleanup, i.imageImpl)
	backendsM.Unlock()

	return i, nil
}

// NewExternalIOSurfaceImage imports a macOS IOSurface into an isolated, unmanaged, non-atlased
// atlas Image sized to the surface's authoritative dimensions.
func NewExternalIOSurfaceImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.IOSurfaceDesc, onRelease, onDeallocate func()) (*Image, error) {
	if _, ok := graphicsDriver.(graphicsdriver.IOSurfaceImporter); !ok {
		return nil, errors.ErrUnsupported
	}
	return NewExternalImage(graphicsDriver, func(wrappedRelease func()) (*graphicscommand.Image, error) {
		return graphicscommand.NewExternalIOSurfaceImage(graphicsDriver, desc, wrappedRelease)
	}, onRelease, onDeallocate)
}

// NewExternalD3DTextureImage imports a Windows Direct3D shared texture into an isolated,
// unmanaged, non-atlased atlas Image sized to the texture's authoritative dimensions.
func NewExternalD3DTextureImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.D3DSharedTextureDesc, onRelease, onDeallocate func()) (*Image, error) {
	if _, ok := graphicsDriver.(graphicsdriver.D3DTextureImporter); !ok {
		return nil, errors.ErrUnsupported
	}
	return NewExternalImage(graphicsDriver, func(wrappedRelease func()) (*graphicscommand.Image, error) {
		return graphicscommand.NewExternalD3DTextureImage(graphicsDriver, desc, wrappedRelease)
	}, onRelease, onDeallocate)
}

// ExternalTarget is the driver's image of a destination of DrawExternally, as f sees it.
type ExternalTarget struct {
	Image graphicsdriver.Image
	// Origin is where the destination's top-left pixel is in Image.
	Origin image.Point
	// InternalWidth and InternalHeight are the size Image draws at.
	InternalWidth, InternalHeight int
}

// DrawExternally runs f on the render thread with the driver, after every draw queued so far, and
// waits for it. f makes its own driver calls, which a remote app's replay is; it may draw to dst,
// given to it as target, behind the back of every cache of dst's, which the caller resets. dst is
// nil or an image off the atlas, which stays where it is: a page would move it under f's draws.
// It must be called inside a frame.
func DrawExternally(graphicsDriver graphicsdriver.Graphics, dst *Image, f func(g graphicsdriver.Graphics, target *ExternalTarget) error) error {
	if dst == nil {
		return DrawExternallyMulti(graphicsDriver, nil, func(g graphicsdriver.Graphics, _ []*ExternalTarget) error {
			return f(g, nil)
		})
	}
	return DrawExternallyMulti(graphicsDriver, []*Image{dst}, func(g graphicsdriver.Graphics, targets []*ExternalTarget) error {
		return f(g, targets[0])
	})
}

// DrawExternallyMulti is like DrawExternally for multiple unmanaged destination images in one
// render-thread command-queue flush. targets matches dsts index-for-index.
func DrawExternallyMulti(graphicsDriver graphicsdriver.Graphics, dsts []*Image, f func(g graphicsdriver.Graphics, targets []*ExternalTarget) error) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		return errors.New("atlas: DrawExternally must be called inside a frame")
	}
	flushDeferred()

	if len(dsts) == 0 {
		return graphicscommand.RunExternalMulti(graphicsDriver, nil, func(g graphicsdriver.Graphics, _ []graphicsdriver.Image) error {
			return f(g, nil)
		})
	}

	for _, dst := range dsts {
		if dst != nil && dst.imageType != ImageTypeUnmanaged {
			return errors.New("atlas: DrawExternally draws to an unmanaged image alone")
		}
	}
	backends := make([]*graphicscommand.Image, len(dsts))
	origins := make([]image.Point, len(dsts))
	ws := make([]int, len(dsts))
	hs := make([]int, len(dsts))
	for i, dst := range dsts {
		if dst == nil {
			continue
		}
		// Allocated now if it is not yet, as a draw to it would be.
		dst.ensureIsolatedFromSource(nil)
		b := dst.backend.backendImage
		backends[i] = b
		origins[i] = dst.regionWithPadding().Min
		ws[i], hs[i] = b.InternalSize()
	}
	return graphicscommand.RunExternalMulti(graphicsDriver, backends, func(g graphicsdriver.Graphics, imgs []graphicsdriver.Image) error {
		targets := make([]*ExternalTarget, len(imgs))
		for i, img := range imgs {
			if img == nil {
				continue
			}
			targets[i] = &ExternalTarget{Image: img, Origin: origins[i], InternalWidth: ws[i], InternalHeight: hs[i]}
		}
		return f(g, targets)
	})
}
