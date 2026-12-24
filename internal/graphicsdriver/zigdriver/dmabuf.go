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
	pending := len(g.extReleases)
	g.extReleaseMu.Unlock()
	if pending == 0 {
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

	g.dispatchExternalReleases(callbacks)
	return err
}

// drainExternalReleases dispatches any remaining external image release callbacks
// after the native device has been destroyed and GPU use has fully retired. It does
// not wait for them: Close may run on the render thread, and a callback may call ggfx.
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

	g.dispatchExternalReleases(callbacks)
}

// dispatchExternalReleases queues release callbacks to run on a dispatcher goroutine,
// never on the render thread. The render thread polls retirements from inside frame
// submission and Trim, so a callback that called back into ggfx (for example to import
// the next decoded buffer) would wait on the render thread from the render thread and
// deadlock. Callbacks run one at a time, in the order they were queued (which is not
// retirement order: the native driver hands tokens back unordered).
func (g *Graphics) dispatchExternalReleases(callbacks []func()) {
	if len(callbacks) == 0 {
		return
	}
	g.extReleaseMu.Lock()
	g.extReleaseQueue = append(g.extReleaseQueue, callbacks...)
	if g.extReleaseIdle != nil {
		// A dispatcher goroutine is running and will pick these up.
		g.extReleaseMu.Unlock()
		return
	}
	idle := make(chan struct{})
	g.extReleaseIdle = idle
	g.extReleaseMu.Unlock()

	go g.runExternalReleases(idle)
}

func (g *Graphics) runExternalReleases(idle chan struct{}) {
	for {
		g.extReleaseMu.Lock()
		queue := g.extReleaseQueue
		g.extReleaseQueue = nil
		if len(queue) == 0 {
			g.extReleaseIdle = nil
			g.extReleaseMu.Unlock()
			close(idle)
			return
		}
		g.extReleaseMu.Unlock()

		for _, fn := range queue {
			fn()
		}
	}
}

// waitExternalReleases blocks until every release callback queued so far has returned.
// It must not be called from a release callback.
func (g *Graphics) waitExternalReleases() {
	g.extReleaseMu.Lock()
	idle := g.extReleaseIdle
	g.extReleaseMu.Unlock()
	if idle != nil {
		<-idle
	}
}
