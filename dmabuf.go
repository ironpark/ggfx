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

package ggfx

import (
	"errors"
	"image"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// DMABufPlane describes one memory plane of a Linux DMA-BUF image.
type DMABufPlane struct {
	FD       int
	Stride   uint32
	Offset   uint32
	Modifier uint64
}

// DMABufDesc describes a Linux DMA-BUF image to import via [NewExternalDMABufImage].
//
// Every plane must carry the same explicit DRM format modifier, one that
// [github.com/ironpark/ggfx/host.QueryVulkanDRMInfo] lists for FourCC with as many planes as
// the modifier defines; DRM_FORMAT_MOD_INVALID (implicit modifiers) is refused. All planes
// must live in one DMA-BUF object: planes in separate objects (disjoint) are refused.
//
// The caller retains ownership of all file descriptors in Planes and SyncFileFD and
// may close them once [NewExternalDMABufImage] returns.
type DMABufDesc struct {
	Width      int
	Height     int
	FourCC     uint32
	SyncFileFD int // -1 if none
	Planes     []DMABufPlane
}

// NewExternalDMABufImage imports a Linux DMA-BUF into an unmanaged, non-atlased
// *ggfx.Image. onRelease (optional) is invoked after Deallocate once GPU use retires.
//
// onRelease runs on a goroutine of its own, never on the render thread, one callback at
// a time and in no particular order. Unless the host runs with SingleThread, it may call
// ggfx functions (for example to import the next buffer). With [github.com/ironpark/ggfx/host.Options] SingleThread,
// operations that execute graphics commands—NewExternalDMABufImage among them—must run on
// the renderer's thread, so the callback must hand such work over to it instead. Callbacks still pending when the driver closes are run after
// its GPU device is destroyed, possibly after Close has returned.
func NewExternalDMABufImage(desc DMABufDesc, onRelease func()) (*Image, error) {
	if render.Terminated() {
		return nil, errors.New("ggfx: NewExternalDMABufImage cannot be called after Terminate")
	}

	drvPlanes := make([]graphicsdriver.DMABufPlane, len(desc.Planes))
	for i, p := range desc.Planes {
		drvPlanes[i] = graphicsdriver.DMABufPlane{
			FD:       p.FD,
			Stride:   p.Stride,
			Offset:   p.Offset,
			Modifier: p.Modifier,
		}
	}
	drvDesc := graphicsdriver.DMABufDesc{
		Width:      desc.Width,
		Height:     desc.Height,
		FourCC:     desc.FourCC,
		SyncFileFD: desc.SyncFileFD,
		Planes:     drvPlanes,
	}
	if err := graphicsdriver.ValidateDMABufDesc(drvDesc, 0); err != nil {
		return nil, err
	}

	rimg, err := render.NewExternalDMABufImage(drvDesc, onRelease)
	if err != nil {
		return nil, err
	}

	i := &Image{image: rimg}
	i.geom.Store(newImageGeometry(image.Rect(0, 0, desc.Width, desc.Height)))
	i.addr = i
	return i, nil
}
