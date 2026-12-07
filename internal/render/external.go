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
	if dst == nil {
		return atlas.DrawExternally(g, nil, f)
	}
	if dst.format != graphicsdriver.PixelFormatRGBA8 {
		return errors.New("render: DrawExternally draws to an RGBA image alone")
	}
	// Pixels written to dst but not yet to the GPU go first, as for any draw.
	dst.mu.Lock()
	defer dst.mu.Unlock()
	if dst.disposed.Load() {
		return errors.New("render: destination image is disposed")
	}
	dst.cache.writeBackPixelsIfNeeded(dst.img)
	defer func() {
		// Invalidate CPU pixel cache and mipmaps regardless of whether atlas.DrawExternally
		// succeeded or failed, since f may have partially mutated dst.
		dst.cache.reset()
		dst.markLevelsDirty()
	}()

	return atlas.DrawExternally(g, dst.img, f)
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
