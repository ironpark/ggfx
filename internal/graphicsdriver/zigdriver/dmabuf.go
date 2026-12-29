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

var (
	_ graphicsdriver.DMABufImporter        = (*Graphics)(nil)
	_ graphicsdriver.ExternalReleasePoller = (*Graphics)(nil)
)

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
	if st != StatusOK {
		g.devMu.RUnlock()
		return graphicsdriver.VulkanDRMInfo{}
	}

	var mods []VulkanDRMModifier
	if info.Available != 0 && info.ModifierCount > 0 {
		mods = make([]VulkanDRMModifier, info.ModifierCount)
		info2 := VulkanDRMInfo{StructSize: uint32(unsafe.Sizeof(VulkanDRMInfo{}))}
		st = g.lib.vulkanDRMInfo(g.dev, &info2, &mods[0], uint32(len(mods)), &errBuf[0], uintptr(len(errBuf)))
		if st != StatusOK {
			g.devMu.RUnlock()
			return graphicsdriver.VulkanDRMInfo{}
		}
		info = info2
		if info.Available == 0 {
			mods = nil
		} else if int(info.ModifierCount) < len(mods) {
			mods = mods[:info.ModifierCount]
		}
	}
	nv12Mods := g.vulkanDRMNV12Modifiers(errBuf[:])
	g.devMu.RUnlock()

	if info.Available == 0 && len(nv12Mods) == 0 {
		return graphicsdriver.VulkanDRMInfo{}
	}

	res := graphicsdriver.VulkanDRMInfo{
		Available: true,
	}
	if info.HasRender != 0 {
		res.RenderMajor = info.RenderMajor
		res.RenderMinor = info.RenderMinor
		res.RenderNode = resolveDRMRenderNode(info.RenderMajor, info.RenderMinor)
	}
	if len(mods) > 0 || len(nv12Mods) > 0 {
		res.Modifiers = make(map[uint32][]uint64, 5)
	}
	for _, m := range mods {
		// NV12 is not ggfx_vulkan_drm_info's to list: it is reported below or not at all.
		if m.FourCC == drmFormatNV12 {
			continue
		}
		if _, exists := res.Modifiers[m.FourCC]; !exists {
			res.Formats = append(res.Formats, m.FourCC)
		}
		res.Modifiers[m.FourCC] = append(res.Modifiers[m.FourCC], m.Modifier)
	}
	if len(nv12Mods) > 0 {
		res.Formats = append(res.Formats, drmFormatNV12)
		res.Modifiers[drmFormatNV12] = nv12Mods
	}
	return res
}

// vulkanDRMNV12Modifiers returns the modifiers the device imports NV12 with, or nil if the
// loaded driver cannot both list and import them, as a v0.20 one cannot, or its device imports
// none. A failure of the query is no failure of QueryVulkanDRMInfo: NV12 is then left out.
// The caller holds devMu.
func (g *Graphics) vulkanDRMNV12Modifiers(errBuf []byte) []uint64 {
	if g.lib.fnVulkanDRMNV12Info == 0 || g.lib.fnImageImportDMABufNV12 == 0 {
		return nil
	}
	var count uint32
	if st := g.lib.vulkanDRMNV12Info(g.dev, nil, 0, &count, &errBuf[0], uintptr(len(errBuf))); st != StatusOK {
		return nil
	}
	// The count is asked for again with each buffer, which is grown if it is too small by then.
	for range 4 {
		if count == 0 {
			return nil
		}
		mods := make([]uint64, count)
		var total uint32
		if st := g.lib.vulkanDRMNV12Info(g.dev, &mods[0], count, &total, &errBuf[0], uintptr(len(errBuf))); st != StatusOK {
			return nil
		}
		if total <= count {
			return mods[:total:total]
		}
		count = total
	}
	return nil
}

// NewExternalDMABufImage implements graphicsdriver.DMABufImporter.
// Must be called on the render thread.
//
// A driver with ggfx_image_import_dmabuf_nv12 imports through it, whatever the format is: that
// gives the one image of a single-plane buffer and the two of an NV12 one. A driver without it,
// a v0.20 one, imports single-plane buffers alone, and so does one whose backend has the export
// and no NV12 import behind it (see retryExternalImportSinglePlane).
func (g *Graphics) NewExternalDMABufImage(desc graphicsdriver.DMABufDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if g.closed.Load() {
		return graphicsdriver.ExternalImageResult{}, ErrClosed
	}
	if !g.lib.hasDMABufExternal() {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: DMA-BUF external image import is not available in this driver build", ErrUnsupported)
	}
	if g.dev == 0 {
		return graphicsdriver.ExternalImageResult{}, ErrClosed
	}
	if err := graphicsdriver.ValidateDMABufDesc(desc, g.MaxImageSize()); err != nil {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	nv12Export := g.lib.fnImageImportDMABufNV12 != 0
	if !nv12Export && desc.FourCC == drmFormatNV12 {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: NV12 DMA-BUF import is not available in this driver build", ErrUnsupported)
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

	var (
		id      uint32
		token   uint64
		nv12Err error
	)
	if nv12Export {
		const op = "image_import_dmabuf_nv12"
		yID, uvID, tok, out := g.beginExternalNV12Import(onRelease)
		st := g.lib.imageImportDMABufNV12(g.dev, yID, uvID, &abiDesc, tok, &out, &g.errBuf[0], uintptr(len(g.errBuf)))
		// The single-plane export never takes NV12, so there is nothing to retry for it.
		if st != StatusErrUnsupported || desc.FourCC == drmFormatNV12 {
			wantNV12 := desc.FourCC == drmFormatNV12
			return g.finishExternalNV12ImportChecked(op, st, yID, uvID, tok, &out, func(o *ExternalNV12Out) error {
				if o.Width != abiDesc.Width || o.Height != abiDesc.Height {
					return fmt.Errorf("dimensions %dx%d mismatch descriptor %dx%d", o.Width, o.Height, abiDesc.Width, abiDesc.Height)
				}
				gotNV12 := o.UVWidth != 0 || o.UVHeight != 0
				if gotNV12 != wantNV12 {
					return fmt.Errorf("plane kind mismatch (got nv12=%v, want %v)", gotNV12, wantNV12)
				}
				return nil
			})
		}
		id, token, nv12Err = yID, tok, g.retryExternalImportSinglePlane(op, uvID)
	} else {
		id, token = g.imageIDs.alloc(), g.registerExternalRelease(onRelease)
		g.errBuf[0] = 0
	}

	// The single-plane export gives no size: the image has that of desc.
	st := g.lib.imageImportDMABuf(g.dev, id, &abiDesc, token, &g.errBuf[0], uintptr(len(g.errBuf)))
	return g.finishExternalImport("image_import_dmabuf", st, id, token, abiDesc.Width, abiDesc.Height, nv12Err)
}

// PollExternalReleases implements graphicsdriver.ExternalReleasePoller.
// Must be called on the render thread.
func (g *Graphics) PollExternalReleases() error {
	if g.closed.Load() {
		return ErrClosed
	}
	// The disposals of a failed batch wait in the slot for the next one, which an app that waits
	// for a buffer back may never submit.
	if len(g.pendingDisposeImages) > 0 && g.ring.cur().cmdCount > 0 && !g.SubmitWouldWait() {
		if err := g.submitCurrent(FlushIntermediate); err != nil {
			return err
		}
	}
	return g.pollRetiredExternalImages()
}

// SubmitWouldWait implements graphicsdriver.ExternalReleasePoller.
// Must be called on the render thread.
func (g *Graphics) SubmitWouldWait() bool {
	if g.closed.Load() || g.lib == nil || g.dev == 0 {
		return false
	}
	return g.lib.submitWouldWait(g.dev)
}

// pollRetiredExternalImages drains retired external image release tokens from the
// native driver and hands their registered Go callbacks to the release dispatcher.
// Must be called on the render thread.
func (g *Graphics) pollRetiredExternalImages() error {
	if g.lib == nil || g.lib.fnImageRetirePoll == 0 || g.dev == 0 {
		return nil
	}
	g.extReleaseMu.Lock()
	hasPending := len(g.extReleases) > 0 || g.extUntrackedPending
	g.extReleaseMu.Unlock()
	if !hasPending {
		return nil
	}

	var tokens [64]uint64
	var callbacks []func()
	var err error
	for {
		var count uint32
		g.errBuf[0] = 0
		st := g.lib.imageRetirePoll(g.dev, &tokens[0], uint32(len(tokens)), &count, &g.errBuf[0], uintptr(len(g.errBuf)))
		if st != StatusOK {
			err = statusToError("image_retire_poll", st, g.errBuf[:])
			break
		}
		if count == 0 {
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

	g.extDispatcher.Dispatch(callbacks)
	return err
}

// drainExternalReleases dispatches any remaining external image release callbacks
// after the native device has been destroyed and GPU use has fully retired. It does
// not wait for them: Close may run on the render thread, and a callback may call ggfx.
func (g *Graphics) drainExternalReleases() {
	g.extReleaseMu.Lock()
	clear(g.extUntrackedIDs)
	g.extUntrackedCount.Store(0)
	g.extUntrackedPending = false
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

	g.extDispatcher.Dispatch(callbacks)
}

// waitExternalReleases blocks until every release callback queued so far has returned.
// It must not be called from a release callback, or from inside a lock a callback may acquire.
func (g *Graphics) waitExternalReleases() {
	g.extDispatcher.Wait()
}
