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
	"runtime"

	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// NewExternalDMABufImage imports a Linux DMA-BUF into an isolated, unmanaged,
// non-atlased atlas Image. onRelease (optional) is invoked after Deallocate
// once the GPU finishes using the imported image. onDeallocate (optional) is called when the image
// is deallocated or collected, if onRelease is non-nil: someone must poll for the release from
// then on (see PollExternalReleases). It must not block, nor call this package.
func NewExternalDMABufImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.DMABufDesc, onRelease, onDeallocate func()) (*Image, error) {
	if !inited.Load() {
		backendsM.Lock()
		err := initialize(graphicsDriver)
		backendsM.Unlock()
		if err != nil {
			return nil, err
		}
	}

	var release *externalRelease
	if onRelease != nil {
		release = &externalRelease{onDeallocate: onDeallocate}
		f := onRelease
		onRelease = func() {
			release.release()
			f()
		}
	}

	cmdImg, err := graphicscommand.NewExternalDMABufImage(graphicsDriver, desc, onRelease)
	if err != nil {
		return nil, err
	}

	b := &backend{
		width:        desc.Width,
		height:       desc.Height,
		backendImage: cmdImg,
		format:       graphicsdriver.PixelFormatRGBA8,
	}
	i := &Image{
		imageImpl: &imageImpl{
			width:     desc.Width,
			height:    desc.Height,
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
