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
	"errors"
	"fmt"
	"math/bits"
	"runtime"
	"slices"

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

// externalResource owns the Metal textures, IOSurface use count + CF reference, and release
// callback for one imported external IOSurface image. release() is idempotent and enforces the
// strict cleanup order: sampled view -> backing texture -> IOSurfaceDecrementUseCount -> CFRelease.
type externalResource struct {
	surface   uintptr
	texture   mtl.Texture
	sampled   mtl.Texture
	onRelease func()
	released  bool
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
func (g *Graphics) NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	img, w, h, err := g.newExternalIOSurfaceImage(desc, onRelease)
	if err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return graphicsdriver.ExternalImageResult{Image: img, Width: w, Height: h}, nil
}

// newExternalIOSurfaceImage imports a surface of one plane, and returns its image and size.
func (g *Graphics) newExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	if g.closed {
		return nil, 0, 0, errors.New("metal: graphics driver is closed")
	}

	// Import runs outside Begin/End, so pin the OS thread and manage a local autorelease pool.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	if err := loadIOSurface(); err != nil {
		return nil, 0, 0, fmt.Errorf("metal: IOSurface framework unavailable: %w", errors.ErrUnsupported)
	}

	s := desc.Surface
	if s == 0 {
		return nil, 0, 0, fmt.Errorf("%w: IOSurface handle must be non-zero", ErrInvalidArgument)
	}

	cfTypeID, _, _ := purego.SyscallN(ioSurface.cfGetTypeID, s)
	ioTypeID, _, _ := purego.SyscallN(ioSurface.getTypeID)
	if cfTypeID != ioTypeID {
		return nil, 0, 0, fmt.Errorf("%w: CFTypeID %d is not IOSurface (%d)", ErrInvalidArgument, cfTypeID, ioTypeID)
	}

	planeCount, _, _ := purego.SyscallN(ioSurface.getPlaneCount, s)
	if planeCount != 0 {
		return nil, 0, 0, fmt.Errorf("metal: planar IOSurface (planeCount=%d) is not supported: %w", planeCount, errors.ErrUnsupported)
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

	pfRaw, _, _ := purego.SyscallN(ioSurface.getPixelFormat, s)
	pf := uint32(pfRaw)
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
	if g.liveExternal == nil {
		g.liveExternal = map[*Image]struct{}{}
	}
	g.liveExternal[img] = struct{}{}
	ok = true
	return img, w, h, nil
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

// drainAllExternalOnClose releases all remaining retired and live external images after
// waitAndDrainInFlight completes, and dispatches all remaining callbacks without blocking on them.
func (g *Graphics) drainAllExternalOnClose() {
	var callbacks []func()
	for _, entry := range g.retiredExternal {
		if cb := entry.res.release(); cb != nil {
			callbacks = append(callbacks, cb)
		}
	}
	clear(g.retiredExternal)
	g.retiredExternal = nil

	for img := range g.liveExternal {
		img.texture = mtl.Texture{}
		img.sampled = mtl.Texture{}
		res := img.extResource
		img.extResource = nil
		if cb := res.release(); cb != nil {
			callbacks = append(callbacks, cb)
		}
		delete(g.liveExternal, img)
	}
	g.liveExternal = nil

	if len(callbacks) > 0 {
		g.extDispatcher.Dispatch(callbacks)
	}
}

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
	if !i.extUsed || g == nil {
		cb := res.release()
		if g != nil && cb != nil {
			g.extDispatcher.DispatchOne(cb)
		}
		return
	}
	g.retiredExternal = append(g.retiredExternal, retiredExternal{
		res:       res,
		retireGen: i.extLastUsedGen,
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
