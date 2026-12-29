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
	"slices"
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

// externalFormats returns the first count of formats without those of nv12, which the driver
// never lists there, followed by nv12 if withNV12 is set: the caller is told of NV12 where the
// loaded driver both has the import for it and says its device supports it, and nowhere else.
func externalFormats(formats *[ExternalMaxFormats]uint32, count uint32, withNV12 bool, nv12 ...uint32) []uint32 {
	n := int(min(count, uint32(ExternalMaxFormats)))
	if n == 0 && !withNV12 {
		return nil
	}
	res := make([]uint32, 0, n+len(nv12))
	for _, f := range formats[:n] {
		if !slices.Contains(nv12, f) {
			res = append(res, f)
		}
	}
	if withNV12 {
		res = append(res, nv12...)
	}
	return res
}

// newExternalPlane returns the image of a plane the native driver registered as id.
func (g *Graphics) newExternalPlane(id uint32, width, height int) *Image {
	return &Image{
		g:              g,
		id:             id,
		width:          width,
		height:         height,
		internalWidth:  width,
		internalHeight: height,
		format:         graphicsdriver.PixelFormatRGBA8,
		external:       true,
	}
}

// disposeBogusExternalImage disposes an image the native driver registered as id and then
// described wrongly. The ID is not reused before the disposal has reached the driver, and the
// retirement is still polled for, so that the driver lets go of what it holds.
func (g *Graphics) disposeBogusExternalImage(id uint32) {
	g.trackUntrackedExternalImage(id)
	g.queueDisposeImage(id)
}

// finishExternalImport ends an import through a single-plane export, which returned st for id
// and token, and width x height as the size of the image. nv12Err is what the _nv12 export said
// of the same surface before, if the import was retried (see retryExternalImportSinglePlane),
// and nil otherwise.
func (g *Graphics) finishExternalImport(op string, st int32, id uint32, token uint64, width, height uint32, nv12Err error) (graphicsdriver.ExternalImageResult, error) {
	if st != StatusOK {
		// The driver registered neither the ID nor the token.
		g.imageIDs.release(id)
		g.unregisterExternalRelease(token)
		if st == StatusErrUnsupported && nv12Err != nil {
			// Neither export imports the surface. The _nv12 one takes every surface this one
			// does and NV12 too, so what it said is the reason.
			return graphicsdriver.ExternalImageResult{}, nv12Err
		}
		return graphicsdriver.ExternalImageResult{}, statusToError(op, st, g.errBuf[:])
	}
	if width == 0 || height == 0 || width > math.MaxInt32 || height > math.MaxInt32 {
		g.unregisterExternalRelease(token)
		g.disposeBogusExternalImage(id)
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: %s returned invalid dimensions %dx%d", ErrInternal, op, width, height)
	}
	if token == 0 {
		g.trackUntrackedExternalImage(id)
	}
	w, h := int(width), int(height)
	return graphicsdriver.ExternalImageResult{Image: g.newExternalPlane(id, w, h), Width: w, Height: h}, nil
}

// retryExternalImportSinglePlane prepares the retry, through the single-plane export, of an
// import the _nv12 export op answered StatusErrUnsupported: it gives back the chroma ID, which
// the single-plane export has no use for, and returns the error of the _nv12 export. The Y ID
// and the token, neither of which the driver registered, are for the retry.
//
// The _nv12 exports are in every driver that has them at all, whatever its backend, and answer
// StatusErrUnsupported for any surface, of one plane too, where the backend has no NV12 import
// of its own. The single-plane export still imports that surface. For a surface neither
// imports, the retry costs one more call and changes nothing.
func (g *Graphics) retryExternalImportSinglePlane(op string, uvID uint32) error {
	err := statusToError(op, StatusErrUnsupported, g.errBuf[:])
	g.imageIDs.release(uvID)
	g.errBuf[0] = 0
	return err
}

// checkExternalNV12Out reports what is wrong with the out of an _nv12 import that succeeded.
func checkExternalNV12Out(out *ExternalNV12Out) error {
	if out.Width == 0 || out.Height == 0 || out.Width > math.MaxInt32 || out.Height > math.MaxInt32 {
		return fmt.Errorf("invalid dimensions %dx%d", out.Width, out.Height)
	}
	if out.UVWidth == 0 && out.UVHeight == 0 {
		return nil
	}
	if out.UVWidth != (out.Width+1)/2 || out.UVHeight != (out.Height+1)/2 {
		return fmt.Errorf("invalid chroma dimensions %dx%d for %dx%d", out.UVWidth, out.UVHeight, out.Width, out.Height)
	}
	if out.YUVMatrix > yuvMatrixBT2020 {
		return fmt.Errorf("invalid YUV matrix %d", out.YUVMatrix)
	}
	if out.YUVRange > yuvRangeFull {
		return fmt.Errorf("invalid YUV range %d", out.YUVRange)
	}
	return nil
}

// beginExternalNV12Import returns what an _nv12 import is called with besides its descriptor:
// two IDs, of which the driver registers the first alone for an image of one plane, and the
// token of onRelease, 0 for nil.
func (g *Graphics) beginExternalNV12Import(onRelease func()) (yID, uvID uint32, token uint64, out ExternalNV12Out) {
	yID = g.imageIDs.alloc()
	uvID = g.imageIDs.alloc()
	token = g.registerExternalRelease(onRelease)
	out = ExternalNV12Out{StructSize: uint32(unsafe.Sizeof(ExternalNV12Out{}))}
	g.errBuf[0] = 0
	return yID, uvID, token, out
}

// finishExternalNV12Import ends an import through an _nv12 export, which returned st and out
// for the IDs and the token of beginExternalNV12Import.
func (g *Graphics) finishExternalNV12Import(op string, st int32, yID, uvID uint32, token uint64, out *ExternalNV12Out) (graphicsdriver.ExternalImageResult, error) {
	return g.finishExternalNV12ImportChecked(op, st, yID, uvID, token, out, nil)
}

func (g *Graphics) finishExternalNV12ImportChecked(op string, st int32, yID, uvID uint32, token uint64, out *ExternalNV12Out, extraCheck func(*ExternalNV12Out) error) (graphicsdriver.ExternalImageResult, error) {
	if st != StatusOK {
		// The driver registered neither ID nor the token. The Y ID is released last, to be
		// the first one the next import takes.
		g.imageIDs.release(uvID)
		g.imageIDs.release(yID)
		g.unregisterExternalRelease(token)
		return graphicsdriver.ExternalImageResult{}, statusToError(op, st, g.errBuf[:])
	}

	// The driver registered the chroma ID if it says there is a chroma plane.
	nv12 := out.UVWidth != 0 || out.UVHeight != 0
	err := checkExternalNV12Out(out)
	if err == nil && extraCheck != nil {
		err = extraCheck(out)
	}
	if err != nil {
		// The driver reported StatusOK with a bogus or inconsistent out struct, so we cannot
		// trust out's UV dimensions to tell whether uvID was registered. Queue disposal of both
		// IDs (disposing an unregistered ID is a no-op in the replayer) and keep both pending
		// until flushed so neither can collide with a subsequent import.
		g.unregisterExternalRelease(token)
		g.disposeBogusExternalImage(yID)
		g.disposeBogusExternalImage(uvID)
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: %s returned %v", ErrInternal, op, err)
	}

	w, h := int(out.Width), int(out.Height)
	if token == 0 {
		g.trackUntrackedExternalImage(yID)
	}
	if !nv12 {
		g.imageIDs.release(uvID)
		return graphicsdriver.ExternalImageResult{Image: g.newExternalPlane(yID, w, h), Width: w, Height: h}, nil
	}
	// The two planes share one backing and one token, which the driver retires once both are
	// disposed: a nil onRelease has the disposal of either one polled for.
	if token == 0 {
		g.trackUntrackedExternalImage(uvID)
	}
	uvW, uvH := int(out.UVWidth), int(out.UVHeight)
	return graphicsdriver.ExternalImageResult{
		Image:     g.newExternalPlane(yID, w, h),
		UVImage:   g.newExternalPlane(uvID, uvW, uvH),
		Width:     w,
		Height:    h,
		UVWidth:   uvW,
		UVHeight:  uvH,
		YUVMatrix: graphicsdriver.YUVMatrix(out.YUVMatrix),
		YUVRange:  graphicsdriver.YUVRange(out.YUVRange),
	}, nil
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

	// A driver without the _nv12 import leaves the flags 0, where a reserved field was, and
	// one whose device imports no NV12 has the import and clears the flag.
	nv12 := g.lib.fnImageImportIOSurfaceNV12 != 0 && info.NV12Flags&externalNV12FlagSupported != 0
	return graphicsdriver.IOSurfaceInfo{
		Available: true,
		PixelFormats: externalFormats(&info.Formats, info.FormatCount, nv12,
			graphicsdriver.IOSurfacePixelFormatNV12Limited, graphicsdriver.IOSurfacePixelFormatNV12Full),
		SupportsOpaque:      info.SupportsOpaque != 0,
		SupportsSharedEvent: info.SupportsSharedEvent != 0,
		MaxImageSize:        g.MaxImageSize(),
	}
}

// NewExternalIOSurfaceImage implements graphicsdriver.IOSurfaceImporter.
// Must be called on the render thread.
//
// A driver with ggfx_image_import_iosurface_nv12 imports through it, whatever the surface is:
// that gives the one image of a single-plane surface and the two of an NV12 one. A driver
// without it, a v0.20 one, imports single-plane surfaces alone, and reports no NV12 format.
// So does a driver whose backend has the export and no NV12 import behind it: see
// retryExternalImportSinglePlane.
func (g *Graphics) NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if g.closed.Load() {
		return graphicsdriver.ExternalImageResult{}, ErrClosed
	}
	if !g.lib.hasMetalExternal() {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: Metal IOSurface external image import is not available in this driver build", ErrUnsupported)
	}
	if g.dev == 0 {
		return graphicsdriver.ExternalImageResult{}, ErrClosed
	}
	if err := graphicsdriver.ValidateIOSurfaceDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}

	abiDesc := IOSurfaceDesc{
		StructSize: uint32(unsafe.Sizeof(IOSurfaceDesc{})),
		Surface:    uint64(desc.Surface),
	}
	if desc.Opaque {
		abiDesc.Flags |= ExternalImageFlagOpaque
	}

	var (
		id      uint32
		token   uint64
		nv12Err error
	)
	if g.lib.fnImageImportIOSurfaceNV12 != 0 {
		const op = "image_import_iosurface_nv12"
		yID, uvID, tok, out := g.beginExternalNV12Import(onRelease)
		st := g.lib.imageImportIOSurfaceNV12(g.dev, yID, uvID, &abiDesc, tok, &out, &g.errBuf[0], uintptr(len(g.errBuf)))
		if st != StatusErrUnsupported {
			return g.finishExternalNV12Import(op, st, yID, uvID, tok, &out)
		}
		id, token, nv12Err = yID, tok, g.retryExternalImportSinglePlane(op, uvID)
	} else {
		id, token = g.imageIDs.alloc(), g.registerExternalRelease(onRelease)
		g.errBuf[0] = 0
	}

	var outW, outH uint32
	st := g.lib.imageImportIOSurface(g.dev, id, &abiDesc, token, &outW, &outH, &g.errBuf[0], uintptr(len(g.errBuf)))
	return g.finishExternalImport("image_import_iosurface", st, id, token, outW, outH, nv12Err)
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

	// As in QueryIOSurfaceInfo: NV12 needs both the import and the flag of the device.
	nv12 := g.lib.fnImageImportD3DTextureNV12 != 0 && info.NV12Flags&externalNV12FlagSupported != 0
	return graphicsdriver.D3DExternalInfo{
		Available:             true,
		D3DVersion:            12,
		AdapterLUIDLow:        info.AdapterLUIDLow,
		AdapterLUIDHigh:       info.AdapterLUIDHigh,
		DXGIFormats:           externalFormats(&info.Formats, info.FormatCount, nv12, graphicsdriver.DXGIFormatNV12),
		SupportsFence:         info.SupportsFence != 0,
		SupportsOpaqueSwizzle: info.SupportsOpaqueSwizzle != 0,
		MaxImageSize:          g.MaxImageSize(),
	}
}

// NewExternalD3DTextureImage implements graphicsdriver.D3DTextureImporter.
// Must be called on the render thread.
//
// A driver with ggfx_image_import_d3d_texture_nv12 imports through it, whatever the texture is,
// and a driver without it single-plane textures alone, as in NewExternalIOSurfaceImage.
func (g *Graphics) NewExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if g.closed.Load() {
		return graphicsdriver.ExternalImageResult{}, ErrClosed
	}
	if !g.lib.hasDX12External() {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: Direct3D 12 shared texture external image import is not available in this driver build", ErrUnsupported)
	}
	if g.dev == 0 {
		return graphicsdriver.ExternalImageResult{}, ErrClosed
	}
	if err := graphicsdriver.ValidateD3DSharedTextureDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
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

	var (
		id      uint32
		token   uint64
		nv12Err error
	)
	if g.lib.fnImageImportD3DTextureNV12 != 0 {
		const op = "image_import_d3d_texture_nv12"
		yID, uvID, tok, out := g.beginExternalNV12Import(onRelease)
		st := g.lib.imageImportD3DTextureNV12(g.dev, yID, uvID, &abiDesc, tok, &out, &g.errBuf[0], uintptr(len(g.errBuf)))
		if st != StatusErrUnsupported {
			return g.finishExternalNV12Import(op, st, yID, uvID, tok, &out)
		}
		id, token, nv12Err = yID, tok, g.retryExternalImportSinglePlane(op, uvID)
	} else {
		id, token = g.imageIDs.alloc(), g.registerExternalRelease(onRelease)
		g.errBuf[0] = 0
	}

	var outW, outH uint32
	st := g.lib.imageImportD3DTexture(g.dev, id, &abiDesc, token, &outW, &outH, &g.errBuf[0], uintptr(len(g.errBuf)))
	return g.finishExternalImport("image_import_d3d_texture", st, id, token, outW, outH, nv12Err)
}
