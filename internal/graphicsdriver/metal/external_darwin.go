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

//go:build darwin && !ios

package metal

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
	"runtime"
	"slices"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// ErrInvalidArgument indicates that a Metal driver entry point received an invalid argument.
var ErrInvalidArgument = errors.New("metal: invalid argument")

var (
	_ graphicsdriver.IOSurfaceImporter     = (*Graphics)(nil)
	_ graphicsdriver.ExternalReleasePoller = (*Graphics)(nil)
)

// externalResource is the backing of one imported external IOSurface: its Metal textures, the
// IOSurface use count and CF reference, and the release callback. The images of the import refer
// to it, one for a surface of one plane and two, the Y and the chroma plane, for an NV12 surface,
// and it is released once, after all of them are disposed and the GPU is done with them.
// release() is idempotent and enforces the strict cleanup order: sampled view -> backing
// textures -> IOSurfaceDecrementUseCount -> CFRelease.
type externalResource struct {
	surface uintptr
	// texture is the texture of a surface of one plane, or of the Y plane of an NV12 surface.
	texture mtl.Texture
	// sampled is the opaque view of texture, for a surface of one plane imported as opaque.
	sampled mtl.Texture
	// uvTexture is the texture of the chroma plane of an NV12 surface.
	uvTexture mtl.Texture
	onRelease func()
	released  bool

	// planeRefs counts the images that are not disposed yet.
	planeRefs int
	// used tells that a command buffer read one of the textures, and maxUsedGen the latest
	// generation whose command buffers did.
	used       bool
	maxUsedGen int64
}

// markUsed records that a command buffer of generation gen reads a texture of r.
func (r *externalResource) markUsed(gen int64) {
	if r == nil {
		return
	}
	if !r.used || gen > r.maxUsedGen {
		r.maxUsedGen = gen
	}
	r.used = true
}

func (r *externalResource) release() func() {
	if r == nil || r.released {
		return nil
	}
	r.released = true
	if r.sampled != (mtl.Texture{}) {
		r.sampled.Release()
		r.sampled = mtl.Texture{}
	}
	if r.uvTexture != (mtl.Texture{}) {
		r.uvTexture.Release()
		r.uvTexture = mtl.Texture{}
	}
	if r.texture != (mtl.Texture{}) {
		r.texture.Release()
		r.texture = mtl.Texture{}
	}
	if r.surface != 0 {
		purego.SyscallN(ioSurface.decrementUseCount, r.surface)
		purego.SyscallN(ioSurface.cfRelease, r.surface)
		r.surface = 0
	}
	cb := r.onRelease
	r.onRelease = nil
	return cb
}

type retiredExternal struct {
	res       *externalResource
	retireGen int64
}

func (g *Graphics) initExternalInfo() {
	g.extInfoOnce.Do(func() {
		if g.device == (mtl.Device{}) || loadIOSurface() != nil {
			g.extInfo = graphicsdriver.IOSurfaceInfo{}
			return
		}
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		pool := cocoa.NSAutoreleasePool_new()
		defer pool.Release()

		g.extInfo = graphicsdriver.IOSurfaceInfo{
			Available: true,
			PixelFormats: []uint32{
				graphicsdriver.IOSurfacePixelFormatBGRA,
				graphicsdriver.IOSurfacePixelFormatRGBA,
				graphicsdriver.IOSurfacePixelFormatNV12Limited,
				graphicsdriver.IOSurfacePixelFormatNV12Full,
			},
			SupportsOpaque:      mtl.TextureSwizzleAvailable(),
			SupportsSharedEvent: false,
			MaxImageSize:        g.MaxImageSize(),
		}
	})
}

// QueryIOSurfaceInfo implements graphicsdriver.IOSurfaceImporter. Safe to call from any goroutine.
func (g *Graphics) QueryIOSurfaceInfo() graphicsdriver.IOSurfaceInfo {
	if g.extClosed.Load() {
		return graphicsdriver.IOSurfaceInfo{}
	}
	g.initExternalInfo()
	if g.extClosed.Load() || !g.extInfo.Available {
		return graphicsdriver.IOSurfaceInfo{}
	}
	return graphicsdriver.IOSurfaceInfo{
		Available:           true,
		PixelFormats:        slices.Clone(g.extInfo.PixelFormats),
		SupportsOpaque:      g.extInfo.SupportsOpaque,
		SupportsSharedEvent: g.extInfo.SupportsSharedEvent,
		MaxImageSize:        g.extInfo.MaxImageSize,
	}
}

// NewExternalIOSurfaceImage implements graphicsdriver.IOSurfaceImporter.
//
// A 'BGRA' or 'RGBA' surface gives one image. A '420v' or '420f' surface (NV12) gives two, its Y
// plane and its chroma plane, over one backing, with the matrix its "IOSurfaceYCbCrMatrix" value
// names, if any, and the range of its pixel format.
func (g *Graphics) NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if g.closed {
		return graphicsdriver.ExternalImageResult{}, errors.New("metal: graphics driver is closed")
	}

	// Import runs outside Begin/End, so pin the OS thread and manage a local autorelease pool.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	if err := loadIOSurface(); err != nil {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("metal: IOSurface framework unavailable: %w", errors.ErrUnsupported)
	}

	s := desc.Surface
	if s == 0 {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: IOSurface handle must be non-zero", ErrInvalidArgument)
	}
	if err := graphicsdriver.ValidateYUVOptions(desc.YUVMatrix, desc.YUVRange); err != nil {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}

	cfTypeID, _, _ := purego.SyscallN(ioSurface.cfGetTypeID, s)
	ioTypeID, _, _ := purego.SyscallN(ioSurface.getTypeID)
	if cfTypeID != ioTypeID {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("%w: CFTypeID %d is not IOSurface (%d)", ErrInvalidArgument, cfTypeID, ioTypeID)
	}

	// The pixel format tells which of the two layouts the surface is checked against, before
	// anything of the layout is: the top-level element of an NV12 surface is not 4 bytes.
	pfRaw, _, _ := purego.SyscallN(ioSurface.getPixelFormat, s)
	pf := uint32(pfRaw)
	switch pf {
	case graphicsdriver.IOSurfacePixelFormatNV12Limited, graphicsdriver.IOSurfacePixelFormatNV12Full:
		return g.importNV12IOSurface(s, pf, onRelease)
	}
	img, w, h, err := g.importSinglePlaneIOSurface(desc, pf, onRelease)
	if err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return graphicsdriver.ExternalImageResult{Image: img, Width: w, Height: h}, nil
}

// importSinglePlaneIOSurface imports the IOSurface of desc, whose pixel format is pf, as a
// surface of one plane, and returns its image and size.
func (g *Graphics) importSinglePlaneIOSurface(desc graphicsdriver.IOSurfaceDesc, pf uint32, onRelease func()) (graphicsdriver.Image, int, int, error) {
	s := desc.Surface

	planeCount, _, _ := purego.SyscallN(ioSurface.getPlaneCount, s)
	if planeCount != 0 {
		return nil, 0, 0, fmt.Errorf("metal: planar IOSurface (planeCount=%d, format=0x%08x) is not supported: %w", planeCount, pf, errors.ErrUnsupported)
	}

	wRaw, _, _ := purego.SyscallN(ioSurface.getWidth, s)
	hRaw, _, _ := purego.SyscallN(ioSurface.getHeight, s)
	maxSize := uint64(g.MaxImageSize())
	if wRaw == 0 || hRaw == 0 || uint64(wRaw) > maxSize || uint64(hRaw) > maxSize {
		return nil, 0, 0, fmt.Errorf("%w: IOSurface dimensions %dx%d out of range [1, %d]", ErrInvalidArgument, wRaw, hRaw, maxSize)
	}
	w, h := int(wRaw), int(hRaw)

	bpe, _, _ := purego.SyscallN(ioSurface.getBytesPerElement, s)
	if bpe != 4 {
		return nil, 0, 0, fmt.Errorf("%w: IOSurface bytesPerElement %d must be 4", ErrInvalidArgument, bpe)
	}
	elemW, _, _ := purego.SyscallN(ioSurface.getElementWidth, s)
	elemH, _, _ := purego.SyscallN(ioSurface.getElementHeight, s)
	if elemW != 1 || elemH != 1 {
		return nil, 0, 0, fmt.Errorf("%w: IOSurface element size %dx%d must be 1x1", ErrInvalidArgument, elemW, elemH)
	}

	bpr, _, _ := purego.SyscallN(ioSurface.bytesPerRow, s)
	minBPR := uint64(w) * 4
	if uint64(bpr) < minBPR {
		return nil, 0, 0, fmt.Errorf("%w: IOSurface bytesPerRow %d < width*4 (%d)", ErrInvalidArgument, bpr, minBPR)
	}

	allocSize, _, _ := purego.SyscallN(ioSurface.getAllocSize, s)
	hi, minAlloc := bits.Mul64(uint64(bpr), uint64(h))
	if hi != 0 || uint64(allocSize) < minAlloc {
		return nil, 0, 0, fmt.Errorf("%w: IOSurface allocSize %d < bytesPerRow*height (%d)", ErrInvalidArgument, allocSize, minAlloc)
	}

	var mtlPF mtl.PixelFormat
	var swapRB bool
	switch pf {
	case graphicsdriver.IOSurfacePixelFormatBGRA:
		mtlPF = mtl.PixelFormatBGRA8UNorm
		swapRB = true
	case graphicsdriver.IOSurfacePixelFormatRGBA:
		mtlPF = mtl.PixelFormatRGBA8UNorm
		swapRB = false
	default:
		return nil, 0, 0, fmt.Errorf("metal: unsupported IOSurface pixel format 0x%08x: %w", pf, errors.ErrUnsupported)
	}

	if desc.Opaque && !mtl.TextureSwizzleAvailable() {
		return nil, 0, 0, fmt.Errorf("metal: Opaque IOSurface requires MTLTextureSwizzle: %w", errors.ErrUnsupported)
	}

	// Retain and pin surface use count before creating Metal textures; roll back through the
	// same release() helper on any error without invoking onRelease.
	purego.SyscallN(ioSurface.cfRetain, s)
	purego.SyscallN(ioSurface.incrementUseCount, s)
	res := &externalResource{
		surface:   s,
		onRelease: onRelease,
		planeRefs: 1,
	}
	ok := false
	defer func() {
		if !ok {
			res.onRelease = nil
			res.release()
		}
	}()

	usage := mtl.TextureUsageShaderRead
	if desc.Opaque {
		usage |= mtl.TextureUsagePixelFormatView
	}
	tex := g.device.NewTextureWithIOSurface(mtl.TextureDescriptor{
		TextureType: mtl.TextureType2D,
		PixelFormat: mtlPF,
		Width:       w,
		Height:      h,
		StorageMode: textureStorageMode(g.device),
		Usage:       usage,
	}, s, 0)
	if tex == (mtl.Texture{}) {
		return nil, 0, 0, fmt.Errorf("metal: NewTextureWithIOSurface(%dx%d, format=0x%08x) failed", w, h, pf)
	}
	res.texture = tex

	if desc.Opaque {
		sampled := tex.NewTextureViewWithSwizzle(mtlPF, mtl.TextureType2D, mtl.TextureSwizzleChannels{
			Red:   mtl.TextureSwizzleRed,
			Green: mtl.TextureSwizzleGreen,
			Blue:  mtl.TextureSwizzleBlue,
			Alpha: mtl.TextureSwizzleOne,
		})
		if sampled == (mtl.Texture{}) {
			return nil, 0, 0, fmt.Errorf("metal: NewTextureViewWithSwizzle(%dx%d) for opaque IOSurface failed", w, h)
		}
		if sampled == tex {
			return nil, 0, 0, fmt.Errorf("metal: NewTextureViewWithSwizzle(%dx%d) returned alias of backing texture", w, h)
		}
		res.sampled = sampled
	}

	img := &Image{
		graphics:       g,
		width:          w,
		height:         h,
		format:         graphicsdriver.PixelFormatRGBA8,
		texture:        res.texture,
		sampled:        res.sampled,
		external:       true,
		extResource:    res,
		extSwapRB:      swapRB,
		extForceOpaque: desc.Opaque,
	}
	g.trackExternal(res, img)
	ok = true
	return img, w, h, nil
}

// nv12Layout is what the planes of an NV12 IOSurface must be for it to be imported: w x h bytes
// of Y, then uvW x uvH pairs of Cb, Cr, with uvW == (w+1)/2 and uvH == (h+1)/2.
type nv12Layout struct {
	w, h     int
	uvW, uvH int
}

// ioSurfacePlane is what IOSurface tells of one plane of a surface.
type ioSurfacePlane struct {
	w, h, bpe, bpr, elemW, elemH uint64
}

// ioSurfaceNV12Info is what IOSurface tells of a surface that is checked as an NV12 one: y and
// uv are its planes 0 and 1, read only if it has exactly those two.
type ioSurfaceNV12Info struct {
	planeCount uint64
	w, h       uint64
	allocSize  uint64
	y, uv      ioSurfacePlane
}

func readIOSurfaceNV12Info(s uintptr) ioSurfaceNV12Info {
	get := func(fn uintptr) uint64 {
		r, _, _ := purego.SyscallN(fn, s)
		return uint64(r)
	}
	plane := func(index uintptr) ioSurfacePlane {
		get := func(fn uintptr) uint64 {
			r, _, _ := purego.SyscallN(fn, s, index)
			return uint64(r)
		}
		return ioSurfacePlane{
			w:     get(ioSurface.getWidthOfPlane),
			h:     get(ioSurface.getHeightOfPlane),
			bpe:   get(ioSurface.getBytesPerElementOfPlane),
			bpr:   get(ioSurface.getBytesPerRowOfPlane),
			elemW: get(ioSurface.getElementWidthOfPlane),
			elemH: get(ioSurface.getElementHeightOfPlane),
		}
	}
	info := ioSurfaceNV12Info{
		planeCount: get(ioSurface.getPlaneCount),
		w:          get(ioSurface.getWidth),
		h:          get(ioSurface.getHeight),
		allocSize:  get(ioSurface.getAllocSize),
	}
	if info.planeCount == 2 {
		info.y = plane(0)
		info.uv = plane(1)
	}
	return info
}

// layout checks every bit of the layout of a '420v' or '420f' surface that a texture of one of
// its planes relies on, and returns the sizes of the two textures: Metal aborts the process,
// rather than fail, on a surface whose planes are not what the textures' formats and sizes say.
// maxSize is the largest width and height of a texture.
func (info ioSurfaceNV12Info) layout(maxSize uint64) (nv12Layout, error) {
	if info.planeCount != 2 {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface planeCount %d must be 2", ErrInvalidArgument, info.planeCount)
	}
	w, h := info.w, info.h
	if w == 0 || h == 0 || w > maxSize || h > maxSize {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface dimensions %dx%d out of range [1, %d]", ErrInvalidArgument, w, h, maxSize)
	}
	// The chroma plane covers a last odd column and row: a surface that drops them, with a
	// plane of w/2 x h/2, has no chroma there to sample.
	uvW, uvH := (w+1)/2, (h+1)/2

	y := info.y
	if y.w != w || y.h != h {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface Y plane %dx%d must be %dx%d", ErrInvalidArgument, y.w, y.h, w, h)
	}
	if y.elemW != 1 || y.elemH != 1 {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface Y plane element size %dx%d must be 1x1", ErrInvalidArgument, y.elemW, y.elemH)
	}
	if y.bpe != 1 {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface Y plane bytesPerElement %d must be 1", ErrInvalidArgument, y.bpe)
	}
	if y.bpr < w {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface Y plane bytesPerRow %d < width (%d)", ErrInvalidArgument, y.bpr, w)
	}

	uv := info.uv
	if uv.w != uvW || uv.h != uvH {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface CbCr plane %dx%d must be %dx%d for a %dx%d surface", ErrInvalidArgument, uv.w, uv.h, uvW, uvH, w, h)
	}
	if uv.elemW != 1 || uv.elemH != 1 {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface CbCr plane element size %dx%d must be 1x1", ErrInvalidArgument, uv.elemW, uv.elemH)
	}
	if uv.bpe != 2 {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface CbCr plane bytesPerElement %d must be 2", ErrInvalidArgument, uv.bpe)
	}
	if uv.bpr < uvW*2 {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface CbCr plane bytesPerRow %d < width*2 (%d)", ErrInvalidArgument, uv.bpr, uvW*2)
	}

	// The allocation holds both planes. Neither product nor their sum may wrap.
	hiY, yBytes := bits.Mul64(y.bpr, y.h)
	hiUV, uvBytes := bits.Mul64(uv.bpr, uv.h)
	minAlloc, carry := bits.Add64(yBytes, uvBytes, 0)
	if hiY != 0 || hiUV != 0 || carry != 0 || info.allocSize < minAlloc {
		return nv12Layout{}, fmt.Errorf("%w: NV12 IOSurface allocSize %d < the bytes of its planes (%d*%d + %d*%d)", ErrInvalidArgument, info.allocSize, y.bpr, y.h, uv.bpr, uv.h)
	}

	return nv12Layout{w: int(w), h: int(h), uvW: int(uvW), uvH: int(uvH)}, nil
}

// kCFStringEncodingUTF8 is the CFStringEncoding of UTF-8.
const kCFStringEncodingUTF8 = 0x08000100

// ioSurfaceYCbCrMatrix returns the YCbCr matrix the surface s names in its
// "IOSurfaceYCbCrMatrix" value, which a CVPixelBuffer's kCVImageBufferYCbCrMatrixKey attachment
// becomes, or YUVMatrixDefault when it names none, or one ggfx does not know, or when the value
// cannot be read.
//
// The value is a CFString that is compared as text: IOSurface exports the key and no constant of
// the matrices.
func ioSurfaceYCbCrMatrix(s uintptr) graphicsdriver.YUVMatrix {
	f := &ioSurface
	if f.copyValue == 0 || f.kYCbCrMatrix == 0 || f.cfStringGetTypeID == 0 || f.cfStringGetCString == 0 {
		return graphicsdriver.YUVMatrixDefault
	}
	v, _, _ := purego.SyscallN(f.copyValue, s, f.kYCbCrMatrix)
	if v == 0 {
		return graphicsdriver.YUVMatrixDefault
	}
	defer purego.SyscallN(f.cfRelease, v)

	typeID, _, _ := purego.SyscallN(f.cfGetTypeID, v)
	stringTypeID, _, _ := purego.SyscallN(f.cfStringGetTypeID)
	if typeID != stringTypeID {
		return graphicsdriver.YUVMatrixDefault
	}
	// A name that does not fit is none of those below.
	var buf [32]byte
	ok, _, _ := purego.SyscallN(f.cfStringGetCString, v, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), kCFStringEncodingUTF8)
	if ok&0xff == 0 {
		return graphicsdriver.YUVMatrixDefault
	}
	n := bytes.IndexByte(buf[:], 0)
	if n < 0 {
		return graphicsdriver.YUVMatrixDefault
	}
	switch string(buf[:n]) {
	case "ITU_R_601_4":
		return graphicsdriver.YUVMatrixBT601
	case "ITU_R_709_2":
		return graphicsdriver.YUVMatrixBT709
	case "ITU_R_2020":
		return graphicsdriver.YUVMatrixBT2020
	}
	return graphicsdriver.YUVMatrixDefault
}

// importNV12IOSurface imports the '420v' or '420f' IOSurface s, whose pixel format is pf, as two
// images over one backing: the Y plane, an R8 texture, and the chroma plane, an RG8 texture of
// half the size, rounded up. The surface has no alpha, so that the Opaque of its descriptor says
// nothing of it.
func (g *Graphics) importNV12IOSurface(s uintptr, pf uint32, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	layout, err := readIOSurfaceNV12Info(s).layout(uint64(g.MaxImageSize()))
	if err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}

	yuvRange := graphicsdriver.YUVRangeLimited
	if pf == graphicsdriver.IOSurfacePixelFormatNV12Full {
		yuvRange = graphicsdriver.YUVRangeFull
	}
	yuvMatrix := ioSurfaceYCbCrMatrix(s)

	// Retain and pin surface use count before creating Metal textures; roll back through the
	// same release() helper on any error without invoking onRelease.
	purego.SyscallN(ioSurface.cfRetain, s)
	purego.SyscallN(ioSurface.incrementUseCount, s)
	res := &externalResource{
		surface:   s,
		onRelease: onRelease,
		planeRefs: 2,
	}
	ok := false
	defer func() {
		if !ok {
			res.onRelease = nil
			res.release()
		}
	}()

	res.texture = g.device.NewTextureWithIOSurface(mtl.TextureDescriptor{
		TextureType: mtl.TextureType2D,
		PixelFormat: mtl.PixelFormatR8UNorm,
		Width:       layout.w,
		Height:      layout.h,
		StorageMode: textureStorageMode(g.device),
		Usage:       mtl.TextureUsageShaderRead,
	}, s, 0)
	if res.texture == (mtl.Texture{}) {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("metal: NewTextureWithIOSurface(%dx%d, format=0x%08x, plane 0) failed", layout.w, layout.h, pf)
	}
	// A failure here releases the Y texture with the backing (see the deferred release above).
	res.uvTexture = g.device.NewTextureWithIOSurface(mtl.TextureDescriptor{
		TextureType: mtl.TextureType2D,
		PixelFormat: mtl.PixelFormatRG8UNorm,
		Width:       layout.uvW,
		Height:      layout.uvH,
		StorageMode: textureStorageMode(g.device),
		Usage:       mtl.TextureUsageShaderRead,
	}, s, 1)
	if res.uvTexture == (mtl.Texture{}) {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("metal: NewTextureWithIOSurface(%dx%d, format=0x%08x, plane 1) failed", layout.uvW, layout.uvH, pf)
	}

	yImg := &Image{
		graphics:     g,
		width:        layout.w,
		height:       layout.h,
		format:       graphicsdriver.PixelFormatRGBA8,
		texture:      res.texture,
		external:     true,
		extResource:  res,
		extNV12Plane: true,
	}
	uvImg := &Image{
		graphics:     g,
		width:        layout.uvW,
		height:       layout.uvH,
		format:       graphicsdriver.PixelFormatRGBA8,
		texture:      res.uvTexture,
		external:     true,
		extResource:  res,
		extNV12Plane: true,
	}
	g.trackExternal(res, yImg, uvImg)
	ok = true
	return graphicsdriver.ExternalImageResult{
		Image:     yImg,
		UVImage:   uvImg,
		Width:     layout.w,
		Height:    layout.h,
		UVWidth:   layout.uvW,
		UVHeight:  layout.uvH,
		YUVMatrix: yuvMatrix,
		YUVRange:  yuvRange,
	}, nil
}

// trackExternal records the backing res and the images over it as live, for Close to release
// what is not disposed by then.
func (g *Graphics) trackExternal(res *externalResource, imgs ...*Image) {
	if g.liveExternal == nil {
		g.liveExternal = map[*Image]struct{}{}
	}
	if g.liveExternalBackings == nil {
		g.liveExternalBackings = map[*externalResource]struct{}{}
	}
	g.liveExternalBackings[res] = struct{}{}
	for _, img := range imgs {
		g.liveExternal[img] = struct{}{}
	}
}

func (g *Graphics) minPendingGen() int64 {
	minGen := g.gen
	for _, r := range g.inFlight {
		if r.gen < minGen {
			minGen = r.gen
		}
	}
	return minGen
}

// reclaimRetiredExternal releases retired external images whose retireGen is strictly older than
// both the open generation g.gen and every pending in-flight generation, and schedules their
// release callbacks off the render thread.
func (g *Graphics) reclaimRetiredExternal() {
	if len(g.retiredExternal) == 0 {
		return
	}
	minGen := g.minPendingGen()
	var callbacks []func()
	kept := g.retiredExternal[:0]
	for _, entry := range g.retiredExternal {
		if entry.retireGen < minGen {
			if cb := entry.res.release(); cb != nil {
				callbacks = append(callbacks, cb)
			}
			continue
		}
		kept = append(kept, entry)
	}
	clear(g.retiredExternal[len(kept):])
	g.retiredExternal = kept
	if len(callbacks) > 0 {
		g.extDispatcher.Dispatch(callbacks)
	}
}

// drainAllExternalOnClose releases all remaining retired and live external backings after
// waitAndDrainInFlight completes, each exactly once however many of its images are disposed, and
// dispatches all remaining callbacks without blocking on them.
func (g *Graphics) drainAllExternalOnClose() {
	var callbacks []func()
	for _, entry := range g.retiredExternal {
		if cb := entry.res.release(); cb != nil {
			callbacks = append(callbacks, cb)
		}
	}
	clear(g.retiredExternal)
	g.retiredExternal = nil

	// The images that are not disposed let go of their backing: a Dispose after Close does nothing.
	for img := range g.liveExternal {
		img.texture = mtl.Texture{}
		img.sampled = mtl.Texture{}
		img.extResource = nil
	}
	g.liveExternal = nil

	for res := range g.liveExternalBackings {
		res.planeRefs = 0
		if cb := res.release(); cb != nil {
			callbacks = append(callbacks, cb)
		}
	}
	g.liveExternalBackings = nil

	if len(callbacks) > 0 {
		g.extDispatcher.Dispatch(callbacks)
	}
}

// disposeExternal lets go of the backing of the external image i. The backing is released when
// the last of its images is disposed: at once if no command buffer ever read it, and otherwise
// after those of the generations that did complete.
func (i *Image) disposeExternal() {
	g := i.graphics
	if g != nil {
		for k, t := range g.rceState.textures {
			if (i.texture != (mtl.Texture{}) && t == i.texture) || (i.sampled != (mtl.Texture{}) && t == i.sampled) {
				g.rceState.textures[k] = mtl.Texture{}
			}
		}
		delete(g.liveExternal, i)
	}
	i.texture = mtl.Texture{}
	i.sampled = mtl.Texture{}
	res := i.extResource
	if res == nil {
		return
	}
	i.extResource = nil
	res.planeRefs--
	if res.planeRefs > 0 {
		// The other plane of an NV12 surface is not disposed yet, and the textures of both stay.
		return
	}
	if g != nil {
		delete(g.liveExternalBackings, res)
	}
	if !res.used || g == nil {
		cb := res.release()
		if g != nil && cb != nil {
			g.extDispatcher.DispatchOne(cb)
		}
		return
	}
	// The backing waits for the open generation, in which it is disposed, as well as for the
	// last one that read it: a disposal runs between Begin and End, so that the End of its own
	// frame is what lets go of a backing whose reads completed long ago.
	g.retiredExternal = append(g.retiredExternal, retiredExternal{
		res:       res,
		retireGen: max(g.gen, res.maxUsedGen),
	})
	g.reclaimRetiredExternal()
}

// PollExternalReleases implements graphicsdriver.ExternalReleasePoller.
func (g *Graphics) PollExternalReleases() error {
	if g.closed {
		return nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	if err := g.gcBuffers(); err != nil {
		g.cbErr = errors.Join(g.cbErr, err)
		return err
	}
	return nil
}

// SubmitWouldWait implements graphicsdriver.ExternalReleasePoller.
func (g *Graphics) SubmitWouldWait() bool {
	if g.closed {
		return false
	}
	var uncompleted int
	for _, r := range g.inFlight {
		for _, cb := range r.cbs {
			if g.commandBufferStatus(cb) < mtl.CommandBufferStatusCompleted {
				uncompleted++
				if uncompleted >= maxCommandBuffersInFlight {
					return true
				}
			}
		}
	}
	return false
}
