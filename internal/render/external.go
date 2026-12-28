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
	"cmp"
	"errors"
	"slices"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// overrideDriver is the driver Init uses instead of the platform's, set by SetDriver. The remote
// driver is one: it is not the platform's, and nothing of the platform is to be opened for it.
var overrideDriver struct {
	g   graphicsdriver.Graphics
	lib GraphicsLibrary
}

// SetDriver makes Init use g, reported as lib, instead of the platform's driver. It is called
// before Init.
func SetDriver(g graphicsdriver.Graphics, lib GraphicsLibrary) error {
	lifecycleM.Lock()
	defer lifecycleM.Unlock()

	if state.Load() != phaseUninitialized {
		return errors.New("render: SetDriver is called after Init")
	}
	overrideDriver.g, overrideDriver.lib = g, lib
	return nil
}

// DrawExternally runs f on the render thread with the driver, after every draw made so far, and
// waits for it: see atlas.DrawExternally. dst, nil or an unmanaged RGBA image, is given to f as
// its target; what f draws to it replaces what this side knew of its pixels and its mipmaps. It
// must be called inside a frame.
func DrawExternally(dst *Image, f func(g graphicsdriver.Graphics, target *atlas.ExternalTarget) error) error {
	if dst == nil {
		return DrawExternallyMulti(nil, func(g graphicsdriver.Graphics, _ []*atlas.ExternalTarget) error {
			return f(g, nil)
		})
	}
	return DrawExternallyMulti([]*Image{dst}, func(g graphicsdriver.Graphics, targets []*atlas.ExternalTarget) error {
		return f(g, targets[0])
	})
}

// DrawExternallyMulti runs f on the render thread with the driver and multiple distinct unmanaged
// RGBA8 destination images. It acquires lifecycleM.RLock followed by each destination's mu in
// ascending Image.id order (matching Image.DrawQuads) to avoid AB-BA deadlocks, flushes pending
// CPU pixel caches beforehand, and invalidates all caches and mipmaps afterward.
func DrawExternallyMulti(dsts []*Image, f func(g graphicsdriver.Graphics, targets []*atlas.ExternalTarget) error) error {
	// Acquire lifecycleM.RLock outside dst.mu to preserve the lock hierarchy
	// (lifecycleM -> img.mu) and serialize against Terminate closing/clearing driver.
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		return errors.New("render: DrawExternally is called before Init or after Terminate")
	}
	if !deviceReady.Load() || driver == nil {
		return errors.New("render: DrawExternally is called before graphics driver is ready")
	}
	g := driver
	if len(dsts) == 0 {
		return atlas.DrawExternallyMulti(g, nil, f)
	}
	for _, dst := range dsts {
		if dst == nil {
			return errors.New("render: DrawExternallyMulti destination image is nil")
		}
		if dst.format != graphicsdriver.PixelFormatRGBA8 {
			return errors.New("render: DrawExternally draws to an RGBA image alone")
		}
		if dst.external {
			return errors.New("render: DrawExternally cannot draw into an external image")
		}
	}

	// Lock destinations in strictly ascending Image.id order to match Image.DrawQuads and prevent
	// both AB-BA and self-deadlock on duplicate destinations.
	sorted := slices.Clone(dsts)
	slices.SortFunc(sorted, func(a, b *Image) int { return cmp.Compare(a.id, b.id) })
	for i := 1; i < len(sorted); i++ {
		if sorted[i] == sorted[i-1] {
			return errors.New("render: DrawExternallyMulti duplicate destination image")
		}
	}
	for _, dst := range sorted {
		dst.mu.Lock()
	}
	defer func() {
		for _, dst := range slices.Backward(sorted) {
			dst.mu.Unlock()
		}
	}()
	for _, dst := range sorted {
		if dst.disposed.Load() {
			return errors.New("render: destination image is disposed")
		}
	}
	// Pixels written to each dst but not yet to the GPU go first, as for any draw.
	for _, dst := range sorted {
		dst.cache.writeBackPixelsBeforeReset(dst.img)
	}
	defer func() {
		// Invalidate CPU pixel cache and mipmaps regardless of whether atlas.DrawExternallyMulti
		// succeeded or failed, since f may have partially mutated any dst.
		for _, dst := range sorted {
			dst.cache.reset()
			dst.markLevelsDirty()
		}
	}()

	atlasDsts := make([]*atlas.Image, len(dsts))
	for i, dst := range dsts {
		atlasDsts[i] = dst.img
	}
	return atlas.DrawExternallyMulti(g, atlasDsts, f)
}

// DriverLimits returns the largest image the driver makes, and whether it makes A8 images,
// initializing it as the first frame does if no frame has run yet. It is called after Init, and on
// OpenGL after the window system set its context.
func DriverLimits() (maxImageSize int, a8 bool, err error) {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()

	if state.Load() != phaseRunning {
		return 0, false, errors.New("render: DriverLimits is called before Init or after Terminate")
	}
	if !deviceReady.Load() || driver == nil {
		return 0, false, errors.New("render: DriverLimits is called before graphics driver is ready")
	}
	g := driver
	if err := atlas.Initialize(g); err != nil {
		return 0, false, err
	}
	return atlas.MaxImageSize(), atlas.SupportsA8(), nil
}

// QueryIOSurfaceInfo queries macOS IOSurface external import capabilities from the active graphics
// driver. Returns a zero IOSurfaceInfo before Init, after Terminate, or on non-Metal drivers.
func QueryIOSurfaceInfo() graphicsdriver.IOSurfaceInfo {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	if state.Load() != phaseRunning || !deviceReady.Load() || driver == nil {
		return graphicsdriver.IOSurfaceInfo{}
	}
	return graphicscommand.QueryIOSurfaceInfo(driver)
}

// QueryD3DExternalInfo queries Windows Direct3D shared texture import capabilities from the active
// graphics driver. Returns a zero D3DExternalInfo before Init, after Terminate, or on non-DirectX
// drivers.
func QueryD3DExternalInfo() graphicsdriver.D3DExternalInfo {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	if state.Load() != phaseRunning || !deviceReady.Load() || driver == nil {
		return graphicsdriver.D3DExternalInfo{}
	}
	return graphicscommand.QueryD3DExternalInfo(driver)
}

func newExternalImage(
	caller string,
	importFn func(g graphicsdriver.Graphics, onRelease, onDeallocate func()) (*atlas.Image, error),
	onRelease func(),
) (*Image, error) {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	if state.Load() != phaseRunning {
		return nil, errors.New("render: " + caller + " is called before Init or after Terminate")
	}
	if !deviceReady.Load() || driver == nil {
		return nil, errors.New("render: graphics device is not ready")
	}
	// The releaser's goroutine cannot run graphics commands where the render thread is the caller's.
	var onDeallocate func()
	if !options.SingleThread {
		onDeallocate = theExternalReleaser.notify
	}
	atlasImg, err := importFn(driver, onRelease, onDeallocate)
	if err != nil {
		return nil, err
	}
	w, h := atlasImg.Size()
	return &Image{
		img:       atlasImg,
		width:     w,
		height:    h,
		imageType: atlas.ImageTypeUnmanaged,
		format:    graphicsdriver.PixelFormatRGBA8,
		external:  true,
		id:        lastImageID.Add(1),
		lastBlend: graphicsdriver.BlendSourceOver,
	}, nil
}

// NewExternalIOSurfaceImage imports a macOS IOSurface into an unmanaged, non-atlased read-only
// render Image without CPU pixel caching, sized to the surface's authoritative dimensions.
func NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (*Image, error) {
	return newExternalImage("NewExternalIOSurfaceImage", func(g graphicsdriver.Graphics, onRel, onDealloc func()) (*atlas.Image, error) {
		return atlas.NewExternalIOSurfaceImage(g, desc, onRel, onDealloc)
	}, onRelease)
}

// NewExternalD3DTextureImage imports a Windows Direct3D shared texture into an unmanaged,
// non-atlased read-only render Image without CPU pixel caching, sized to the texture's
// authoritative dimensions.
func NewExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (*Image, error) {
	return newExternalImage("NewExternalD3DTextureImage", func(g graphicsdriver.Graphics, onRel, onDealloc func()) (*atlas.Image, error) {
		return atlas.NewExternalD3DTextureImage(g, desc, onRel, onDealloc)
	}, onRelease)
}
