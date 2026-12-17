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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"fmt"
	"slices"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

var _ graphicsdriver.DMABufImporter = (*Graphics)(nil)

const drmMajor = 226

func fallbackDRMRenderNode(major, minor int64) string {
	if major == drmMajor && minor >= 128 && minor < 256 {
		return fmt.Sprintf("/dev/dri/renderD%d", minor)
	}
	return ""
}

// QueryVulkanDRMInfo implements graphicsdriver.DMABufImporter.
// It is safe to call from any goroutine.
func (g *Graphics) QueryVulkanDRMInfo() graphicsdriver.VulkanDRMInfo {
	g.devMu.RLock()
	if g.closed.Load() || g.dev == 0 || g.lib == nil || g.lib.fnVulkanDRMInfo == 0 {
		g.devMu.RUnlock()
		return graphicsdriver.VulkanDRMInfo{}
	}

	var errBuf [256]byte
	info := VulkanDRMInfo{StructSize: uint32(unsafe.Sizeof(VulkanDRMInfo{}))}
	st := g.lib.vulkanDRMInfo(g.dev, &info, nil, 0, &errBuf[0], uintptr(len(errBuf)))
	if st != StatusOK || info.Available == 0 {
		g.devMu.RUnlock()
		return graphicsdriver.VulkanDRMInfo{}
	}

	var mods []VulkanDRMModifier
	if info.ModifierCount > 0 {
		mods = make([]VulkanDRMModifier, info.ModifierCount)
		info2 := VulkanDRMInfo{StructSize: uint32(unsafe.Sizeof(VulkanDRMInfo{}))}
		st = g.lib.vulkanDRMInfo(g.dev, &info2, &mods[0], uint32(len(mods)), &errBuf[0], uintptr(len(errBuf)))
		if st != StatusOK || info2.Available == 0 {
			g.devMu.RUnlock()
			return graphicsdriver.VulkanDRMInfo{}
		}
		info = info2
		if int(info.ModifierCount) < len(mods) {
			mods = mods[:info.ModifierCount]
		}
	}
	g.devMu.RUnlock()

	res := graphicsdriver.VulkanDRMInfo{
		Available: true,
	}
	if info.HasRender != 0 {
		res.RenderMajor = info.RenderMajor
		res.RenderMinor = info.RenderMinor
		res.RenderNode = resolveDRMRenderNode(info.RenderMajor, info.RenderMinor)
	}
	if len(mods) > 0 {
		res.Modifiers = make(map[uint32][]uint64, 4)
		for _, m := range mods {
			if _, exists := res.Modifiers[m.FourCC]; !exists {
				res.Formats = append(res.Formats, m.FourCC)
			}
			res.Modifiers[m.FourCC] = append(res.Modifiers[m.FourCC], m.Modifier)
		}
	}
	return res
}

// NewExternalDMABufImage implements graphicsdriver.DMABufImporter.
// Must be called on the render thread.
func (g *Graphics) NewExternalDMABufImage(desc graphicsdriver.DMABufDesc, onRelease func()) (graphicsdriver.Image, error) {
	if g.closed.Load() {
		return nil, ErrClosed
	}
	if g.lib == nil || g.lib.fnImageImportDMABuf == 0 {
		return nil, fmt.Errorf("%w: DMA-BUF external image import is not available in this driver build", ErrUnsupported)
	}
	if err := graphicsdriver.ValidateDMABufDesc(desc, g.MaxImageSize()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}

	var abiDesc DMABufDesc
	abiDesc.StructSize = uint32(unsafe.Sizeof(DMABufDesc{}))
	abiDesc.Width = uint32(desc.Width)
	abiDesc.Height = uint32(desc.Height)
	abiDesc.FourCC = desc.FourCC
	abiDesc.SyncFileFD = int32(desc.SyncFileFD)
	abiDesc.PlaneCount = uint32(len(desc.Planes))
	for i, p := range desc.Planes {
		abiDesc.Planes[i] = DMABufPlane{
			FD:       int32(p.FD),
			Stride:   p.Stride,
			Offset:   p.Offset,
			Modifier: p.Modifier,
		}
	}

	id := g.imageIDs.alloc()
	var token uint64
	if onRelease != nil {
		g.extReleaseMu.Lock()
		g.extReleaseNext++
		token = g.extReleaseNext
		if g.extReleases == nil {
			g.extReleases = make(map[uint64]func())
		}
		g.extReleases[token] = onRelease
		g.extReleaseMu.Unlock()
	}

	g.errBuf[0] = 0
	st := g.lib.imageImportDMABuf(g.dev, id, &abiDesc, token, &g.errBuf[0], uintptr(len(g.errBuf)))
	if st != StatusOK {
		g.imageIDs.release(id)
		if token != 0 {
			g.extReleaseMu.Lock()
			delete(g.extReleases, token)
			g.extReleaseMu.Unlock()
		}
		return nil, statusToError("image_import_dmabuf", st, g.errBuf[:])
	}

	return &Image{
		g:              g,
		id:             id,
		width:          desc.Width,
		height:         desc.Height,
		internalWidth:  desc.Width,
		internalHeight: desc.Height,
		format:         graphicsdriver.PixelFormatRGBA8,
		external:       true,
	}, nil
}

// pollRetiredExternalImages drains retired external image release tokens from the
// native driver and invokes their registered Go callbacks lock-free.
// Must be called on the render thread.
func (g *Graphics) pollRetiredExternalImages() {
	if g.lib == nil || g.lib.fnImageRetirePoll == 0 || g.dev == 0 {
		return
	}
	g.extReleaseMu.Lock()
	pending := len(g.extReleases)
	g.extReleaseMu.Unlock()
	if pending == 0 {
		return
	}

	var tokens [64]uint64
	var callbacks []func()
	for {
		var count uint32
		g.errBuf[0] = 0
		st := g.lib.imageRetirePoll(g.dev, &tokens[0], uint32(len(tokens)), &count, &g.errBuf[0], uintptr(len(g.errBuf)))
		if st != StatusOK || count == 0 {
			break
		}
		if int(count) > len(tokens) {
			count = uint32(len(tokens))
		}
		g.extReleaseMu.Lock()
		for _, tok := range tokens[:count] {
			if fn, ok := g.extReleases[tok]; ok {
				delete(g.extReleases, tok)
				callbacks = append(callbacks, fn)
			}
		}
		g.extReleaseMu.Unlock()
		if int(count) < len(tokens) {
			break
		}
	}

	for _, fn := range callbacks {
		fn()
	}
}

// drainExternalReleases invokes any remaining external image release callbacks
// after the native device has been destroyed and GPU use has fully retired.
func (g *Graphics) drainExternalReleases() {
	g.extReleaseMu.Lock()
	if len(g.extReleases) == 0 {
		g.extReleaseMu.Unlock()
		return
	}
	tokens := make([]uint64, 0, len(g.extReleases))
	for tok := range g.extReleases {
		tokens = append(tokens, tok)
	}
	slices.Sort(tokens)
	callbacks := make([]func(), 0, len(tokens))
	for _, tok := range tokens {
		callbacks = append(callbacks, g.extReleases[tok])
		delete(g.extReleases, tok)
	}
	g.extReleaseMu.Unlock()

	for _, fn := range callbacks {
		fn()
	}
}
