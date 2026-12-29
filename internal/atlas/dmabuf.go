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

	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// NewExternalDMABufImage imports a Linux DMA-BUF into an isolated, unmanaged,
// non-atlased atlas Image. onRelease (optional) is invoked after Deallocate
// once the GPU finishes using the imported image. onDeallocate (optional) is called when the image
// is deallocated or collected: someone must poll for the release from then on (see
// PollExternalReleases). It must not block, nor call this package.
func NewExternalDMABufImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.DMABufDesc, onRelease, onDeallocate func()) (*Image, error) {
	if _, ok := graphicsDriver.(graphicsdriver.DMABufImporter); !ok {
		return nil, errors.ErrUnsupported
	}
	return NewExternalImage(graphicsDriver, func(wrappedRelease func()) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
		return graphicscommand.NewExternalDMABufImage(graphicsDriver, desc, wrappedRelease)
	}, onRelease, onDeallocate)
}
