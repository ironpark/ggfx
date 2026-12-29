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
	"math"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

var (
	_ graphicsdriver.IOSurfaceImporter  = (*Graphics)(nil)
	_ graphicsdriver.D3DTextureImporter = (*Graphics)(nil)
)

func (g *Graphics) registerExternalRelease(onRelease func()) uint64 {
	if onRelease == nil {
		return 0
	}
	g.extReleaseMu.Lock()
	g.extReleaseNext++
	token := g.extReleaseNext
	if g.extReleases == nil {
		g.extReleases = make(map[uint64]func())
	}
	g.extReleases[token] = onRelease
	g.extReleaseMu.Unlock()
	return token
}

func (g *Graphics) unregisterExternalRelease(token uint64) {
	if token == 0 {
		return
	}
	g.extReleaseMu.Lock()
	delete(g.extReleases, token)
	g.extReleaseMu.Unlock()
}

func (g *Graphics) trackUntrackedExternalImage(id uint32) {
	g.extReleaseMu.Lock()
	if g.extUntrackedIDs == nil {
		g.extUntrackedIDs = make(map[uint32]struct{})
	}
	g.extUntrackedIDs[id] = struct{}{}
	g.extUntrackedCount.Store(int32(len(g.extUntrackedIDs)))
	g.extReleaseMu.Unlock()
}

func (g *Graphics) markUntrackedExternalDisposed(id uint32) {
	g.extReleaseMu.Lock()
	if _, ok := g.extUntrackedIDs[id]; ok {
		delete(g.extUntrackedIDs, id)
		g.extUntrackedCount.Store(int32(len(g.extUntrackedIDs)))
		g.extUntrackedPending = true
	}
	g.extReleaseMu.Unlock()
}

func (g *Graphics) clearUntrackedExternalPending() {
	g.extReleaseMu.Lock()
	g.extUntrackedPending = false
	g.extReleaseMu.Unlock()
}

// QueryIOSurfaceInfo implements graphicsdriver.IOSurfaceImporter.
// It is safe to call from any goroutine.
func (g *Graphics) QueryIOSurfaceInfo() graphicsdriver.IOSurfaceInfo {
	g.devMu.RLock()
	defer g.devMu.RUnlock()
	if g.closed.Load() || g.dev == 0 || !g.lib.hasMetalExternal() {
		return graphicsdriver.IOSurfaceInfo{}
	}

	var errBuf [256]byte
	info := MetalExternalInfo{StructSize: uint32(unsafe.Sizeof(MetalExternalInfo{}))}
	st := g.lib.metalExternalInfo(g.dev, &info, &errBuf[0], uintptr(len(errBuf)))
	if st != StatusOK || info.Available == 0 {
		return graphicsdriver.IOSurfaceInfo{}
	}

	n := int(min(info.FormatCount, uint32(ExternalMaxFormats)))
	var formats []uint32
	if n > 0 {
		formats = make([]uint32, n)
		copy(formats, info.Formats[:n])
	}
	return graphicsdriver.IOSurfaceInfo{
		Available:           true,
		PixelFormats:        formats,
		SupportsOpaque:      info.SupportsOpaque != 0,
		SupportsSharedEvent: info.SupportsSharedEvent != 0,
		MaxImageSize:        g.MaxImageSize(),
	}
}

// NewExternalIOSurfaceImage implements graphicsdriver.IOSurfaceImporter.
// Must be called on the render thread.
func (g *Graphics) NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	img, w, h, err := g.newExternalIOSurfaceImage(desc, onRelease)
	if err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return graphicsdriver.ExternalImageResult{Image: img, Width: w, Height: h}, nil
}

// newExternalIOSurfaceImage imports a surface of one plane, and returns its image and size.
func (g *Graphics) newExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	if g.closed.Load() {
		return nil, 0, 0, ErrClosed
	}
	if !g.lib.hasMetalExternal() {
		return nil, 0, 0, fmt.Errorf("%w: Metal IOSurface external image import is not available in this driver build", ErrUnsupported)
	}
	if g.dev == 0 {
		return nil, 0, 0, ErrClosed
	}
	if err := graphicsdriver.ValidateIOSurfaceDesc(desc); err != nil {
		return nil, 0, 0, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}

	abiDesc := IOSurfaceDesc{
		StructSize: uint32(unsafe.Sizeof(IOSurfaceDesc{})),
		Surface:    uint64(desc.Surface),
	}
	if desc.Opaque {
		abiDesc.Flags |= ExternalImageFlagOpaque
	}

	id := g.imageIDs.alloc()
	token := g.registerExternalRelease(onRelease)

	var outW, outH uint32
	g.errBuf[0] = 0
	st := g.lib.imageImportIOSurface(g.dev, id, &abiDesc, token, &outW, &outH, &g.errBuf[0], uintptr(len(g.errBuf)))
	if st != StatusOK {
		g.imageIDs.release(id)
		g.unregisterExternalRelease(token)
		return nil, 0, 0, statusToError("image_import_iosurface", st, g.errBuf[:])
	}
	if outW == 0 || outH == 0 || outW > math.MaxInt32 || outH > math.MaxInt32 {
		g.unregisterExternalRelease(token)
		g.trackUntrackedExternalImage(id)
		g.queueDisposeImage(id)
		return nil, 0, 0, fmt.Errorf("%w: image_import_iosurface returned invalid dimensions %dx%d", ErrInternal, outW, outH)
	}
	if token == 0 {
		g.trackUntrackedExternalImage(id)
	}

	w, h := int(outW), int(outH)
	return &Image{
		g:              g,
		id:             id,
		width:          w,
		height:         h,
		internalWidth:  w,
		internalHeight: h,
		format:         graphicsdriver.PixelFormatRGBA8,
		external:       true,
	}, w, h, nil
}

// QueryD3DExternalInfo implements graphicsdriver.D3DTextureImporter.
// It is safe to call from any goroutine.
func (g *Graphics) QueryD3DExternalInfo() graphicsdriver.D3DExternalInfo {
	g.devMu.RLock()
	defer g.devMu.RUnlock()
	if g.closed.Load() || g.dev == 0 || !g.lib.hasDX12External() {
		return graphicsdriver.D3DExternalInfo{}
	}

	var errBuf [256]byte
	info := DX12ExternalInfo{StructSize: uint32(unsafe.Sizeof(DX12ExternalInfo{}))}
	st := g.lib.dx12ExternalInfo(g.dev, &info, &errBuf[0], uintptr(len(errBuf)))
	if st != StatusOK || info.Available == 0 {
		return graphicsdriver.D3DExternalInfo{}
	}

	n := int(min(info.FormatCount, uint32(ExternalMaxFormats)))
	var formats []uint32
	if n > 0 {
		formats = make([]uint32, n)
		copy(formats, info.Formats[:n])
	}
	return graphicsdriver.D3DExternalInfo{
		Available:             true,
		D3DVersion:            12,
		AdapterLUIDLow:        info.AdapterLUIDLow,
		AdapterLUIDHigh:       info.AdapterLUIDHigh,
		DXGIFormats:           formats,
		SupportsFence:         info.SupportsFence != 0,
		SupportsOpaqueSwizzle: info.SupportsOpaqueSwizzle != 0,
		MaxImageSize:          g.MaxImageSize(),
	}
}

// NewExternalD3DTextureImage implements graphicsdriver.D3DTextureImporter.
// Must be called on the render thread.
func (g *Graphics) NewExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	img, w, h, err := g.newExternalD3DTextureImage(desc, onRelease)
	if err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return graphicsdriver.ExternalImageResult{Image: img, Width: w, Height: h}, nil
}

// newExternalD3DTextureImage imports a texture of one plane, and returns its image and size.
func (g *Graphics) newExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	if g.closed.Load() {
		return nil, 0, 0, ErrClosed
	}
	if !g.lib.hasDX12External() {
		return nil, 0, 0, fmt.Errorf("%w: Direct3D 12 shared texture external image import is not available in this driver build", ErrUnsupported)
	}
	if g.dev == 0 {
		return nil, 0, 0, ErrClosed
	}
	if err := graphicsdriver.ValidateD3DSharedTextureDesc(desc); err != nil {
		return nil, 0, 0, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}

	abiDesc := D3DTextureDesc{
		StructSize: uint32(unsafe.Sizeof(D3DTextureDesc{})),
		Handle:     uint64(desc.Handle),
		Fence:      uint64(desc.Fence),
		FenceValue: desc.FenceValue,
	}
	if desc.Opaque {
		abiDesc.Flags |= ExternalImageFlagOpaque
	}

	id := g.imageIDs.alloc()
	token := g.registerExternalRelease(onRelease)

	var outW, outH uint32
	g.errBuf[0] = 0
	st := g.lib.imageImportD3DTexture(g.dev, id, &abiDesc, token, &outW, &outH, &g.errBuf[0], uintptr(len(g.errBuf)))
	if st != StatusOK {
		g.imageIDs.release(id)
		g.unregisterExternalRelease(token)
		return nil, 0, 0, statusToError("image_import_d3d_texture", st, g.errBuf[:])
	}
	if outW == 0 || outH == 0 || outW > math.MaxInt32 || outH > math.MaxInt32 {
		g.unregisterExternalRelease(token)
		g.trackUntrackedExternalImage(id)
		g.queueDisposeImage(id)
		return nil, 0, 0, fmt.Errorf("%w: image_import_d3d_texture returned invalid dimensions %dx%d", ErrInternal, outW, outH)
	}
	if token == 0 {
		g.trackUntrackedExternalImage(id)
	}

	w, h := int(outW), int(outH)
	return &Image{
		g:              g,
		id:             id,
		width:          w,
		height:         h,
		internalWidth:  w,
		internalHeight: h,
		format:         graphicsdriver.PixelFormatRGBA8,
		external:       true,
	}, w, h, nil
}
