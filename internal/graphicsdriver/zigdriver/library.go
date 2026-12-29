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
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const maxSyscallArgs = 8

// syscallArgsPool holds argument buffers for purego.SyscallN. purego.SyscallN
// lets its variadic slice escape, so pooling the fixed-size array keeps every
// steady-state FFI call at 0 allocations.
var syscallArgsPool = sync.Pool{New: func() any { return new([maxSyscallArgs]uintptr) }}

func call0(fn uintptr) uintptr {
	r, _, _ := purego.SyscallN(fn)
	return r
}

//go:uintptrescapes
func call1(fn, a1 uintptr) uintptr {
	return callN(fn, 1, a1, 0, 0, 0, 0, 0, 0, 0)
}

//go:uintptrescapes
func call2(fn, a1, a2 uintptr) uintptr {
	return callN(fn, 2, a1, a2, 0, 0, 0, 0, 0, 0)
}

//go:uintptrescapes
func call3(fn, a1, a2, a3 uintptr) uintptr {
	return callN(fn, 3, a1, a2, a3, 0, 0, 0, 0, 0)
}

//go:uintptrescapes
func call4(fn, a1, a2, a3, a4 uintptr) uintptr {
	return callN(fn, 4, a1, a2, a3, a4, 0, 0, 0, 0)
}

//go:uintptrescapes
func call5(fn, a1, a2, a3, a4, a5 uintptr) uintptr {
	return callN(fn, 5, a1, a2, a3, a4, a5, 0, 0, 0)
}

//go:uintptrescapes
func call6(fn, a1, a2, a3, a4, a5, a6 uintptr) uintptr {
	return callN(fn, 6, a1, a2, a3, a4, a5, a6, 0, 0)
}

//go:uintptrescapes
func call7(fn, a1, a2, a3, a4, a5, a6, a7 uintptr) uintptr {
	return callN(fn, 7, a1, a2, a3, a4, a5, a6, a7, 0)
}

// No helper takes more than eight arguments, and no export may: purego passes stack arguments
// in 8-byte slots, while darwin/arm64 packs arguments smaller than 8 bytes on the stack, so a
// ninth argument narrower than a pointer would be read from the wrong place.
//
//go:uintptrescapes
func call8(fn, a1, a2, a3, a4, a5, a6, a7, a8 uintptr) uintptr {
	return callN(fn, 8, a1, a2, a3, a4, a5, a6, a7, a8)
}

func callN(fn uintptr, n int, a1, a2, a3, a4, a5, a6, a7, a8 uintptr) uintptr {
	buf := syscallArgsPool.Get().(*[maxSyscallArgs]uintptr)
	buf[0], buf[1], buf[2], buf[3], buf[4], buf[5], buf[6], buf[7] = a1, a2, a3, a4, a5, a6, a7, a8
	r, _, _ := purego.SyscallN(fn, buf[:n]...)
	syscallArgsPool.Put(buf)
	return r
}

// library holds resolved symbol addresses for the 17 exported C ABI v3 functions.
// Methods invoke each symbol directly via purego.SyscallN to avoid per-call
// reflection boxing allocations. Every parameter is strictly a pointer or
// 64-bit integer scalar (zigdriver targets amd64/arm64 only).
type library struct {
	path   string
	handle uintptr

	fnABIVersion            uintptr
	fnDeviceCreate          uintptr
	fnDeviceDestroy         uintptr
	fnSetMainThreadMode     uintptr
	fnDeviceTrim            uintptr
	fnSubmit                uintptr
	fnCreateShader          uintptr
	fnReadPixels            uintptr
	fnFinishForcedFrame     uintptr
	fnPresentOnMainThread   uintptr
	fnIsOccluded            uintptr
	fnSurfaceCreate         uintptr
	fnSurfaceSetWindowState uintptr
	fnSurfaceKept           uintptr
	fnSurfaceResetKept      uintptr
	fnDebugStats            uintptr
	fnAcquireUploadArena    uintptr

	// fnMemoryStats is ggfx_memory_stats, which a driver built before it was added lacks: 0 then.
	fnMemoryStats uintptr

	// fnSurfaceSupportsLoops and fnSurfaceSetLoops are ggfx_surface_supports_loops and
	// ggfx_surface_set_loops, which a driver built before they were added lacks: 0 then.
	fnSurfaceSupportsLoops uintptr
	fnSurfaceSetLoops      uintptr
	// fnSurfaceMotionCaps and fnSurfaceSetMotionLayers are ggfx_surface_motion_caps and
	// ggfx_surface_set_motion_layers, which a driver built before they were added lacks: 0 then.
	fnSurfaceMotionCaps      uintptr
	fnSurfaceSetMotionLayers uintptr
	// fnSurfaceHasMotionSprite and fnSurfaceMotionFramesCount are optional exports for
	// resident keyed motion sprites and flip books.
	fnSurfaceHasMotionSprite   uintptr
	fnSurfaceMotionFramesCount uintptr

	// Optional underlay & synchronized main-thread present exports.
	fnSurfaceSupportsUnderlay         uintptr
	fnSurfaceSetOpaque                uintptr
	fnSurfaceRequestMainThreadPresent uintptr
	fnPresentOnMainThreadNoFlush      uintptr
	fnPresentNextOnMainThread         uintptr

	// Optional Windows DX12 DirectComposition underlay exports (optional; discovered by symbol, the ABI version is unchanged).
	fnSurfaceDCompDevice                  uintptr
	fnSurfaceDCompCreateUnderlayVisual    uintptr
	fnSurfaceDCompSetUnderlayVisualBounds uintptr
	fnSurfaceDCompRemoveUnderlayVisual    uintptr
	fnSurfaceDCompCommit                  uintptr
	// fnSurfaceDCompSetUnderlayVisualBackground is newer than the five above and is looked up
	// apart from them: a library without it keeps them, and only the background is unsupported.
	fnSurfaceDCompSetUnderlayVisualBackground uintptr

	// Optional external image import & retirement exports (optional; discovered by symbol, the ABI version is unchanged).
	fnVulkanDRMInfo         uintptr
	fnImageImportDMABuf     uintptr
	fnMetalExternalInfo     uintptr
	fnImageImportIOSurface  uintptr
	fnDX12ExternalInfo      uintptr
	fnImageImportD3DTexture uintptr
	fnImageRetirePoll       uintptr
	fnSubmitWouldWait       uintptr
	fnFinishSyncPresent     uintptr

	// Optional NV12 external image exports, which a v0.20 driver does not have. Each import is
	// resolved only with the single-plane import beside it, and is tried before it when present.
	fnImageImportIOSurfaceNV12  uintptr
	fnImageImportD3DTextureNV12 uintptr
	fnImageImportDMABufNV12     uintptr
	fnVulkanDRMNV12Info         uintptr

	// fnSurfaceTrySyncPresent is 0 in a library that cannot tell whether a frame has started.
	fnSurfaceTrySyncPresent uintptr
}

type libSymbol struct {
	name string
	dst  *uintptr
}

// remainingSymbols returns the 16 non-version C ABI v3 symbols resolved only
// after ggfx_abi_version() has been verified against DriverABIVersion.
func (l *library) remainingSymbols() []libSymbol {
	return []libSymbol{
		{"ggfx_device_create", &l.fnDeviceCreate},
		{"ggfx_device_destroy", &l.fnDeviceDestroy},
		{"ggfx_device_set_main_thread_mode", &l.fnSetMainThreadMode},
		{"ggfx_device_trim", &l.fnDeviceTrim},
		{"ggfx_submit", &l.fnSubmit},
		{"ggfx_create_shader", &l.fnCreateShader},
		{"ggfx_read_pixels", &l.fnReadPixels},
		{"ggfx_finish_forced_frame", &l.fnFinishForcedFrame},
		{"ggfx_present_on_main_thread", &l.fnPresentOnMainThread},
		{"ggfx_device_is_occluded", &l.fnIsOccluded},
		{"ggfx_surface_create", &l.fnSurfaceCreate},
		{"ggfx_surface_set_window_state", &l.fnSurfaceSetWindowState},
		{"ggfx_surface_kept", &l.fnSurfaceKept},
		{"ggfx_surface_reset_kept", &l.fnSurfaceResetKept},
		{"ggfx_debug_stats", &l.fnDebugStats},
		{"ggfx_acquire_upload_arena", &l.fnAcquireUploadArena},
	}
}

func (l *library) abiVersion() uint32 {
	return uint32(call0(l.fnABIVersion))
}

func (l *library) deviceCreate(opts *DeviceOptions, outDev *uintptr, outCaps *DriverCaps, errBuf *byte, errCap uintptr) int32 {
	r := call5(l.fnDeviceCreate,
		uintptr(unsafe.Pointer(opts)),
		uintptr(unsafe.Pointer(outDev)),
		uintptr(unsafe.Pointer(outCaps)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(opts)
	runtime.KeepAlive(outDev)
	runtime.KeepAlive(outCaps)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) deviceDestroy(dev uintptr, errBuf *byte, errCap uintptr) int32 {
	r := call3(l.fnDeviceDestroy,
		dev,
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) setMainThreadMode(dev uintptr, mode uint32) {
	call2(l.fnSetMainThreadMode, dev, uintptr(mode))
}

func (l *library) deviceTrim(dev uintptr, errBuf *byte, errCap uintptr) int32 {
	r := call3(l.fnDeviceTrim,
		dev,
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) submit(dev uintptr, batch *Batch, flushMode uint32, outRes *SubmitResult, errBuf *byte, errCap uintptr) int32 {
	r := call6(l.fnSubmit,
		dev,
		uintptr(unsafe.Pointer(batch)),
		uintptr(flushMode),
		uintptr(unsafe.Pointer(outRes)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(batch)
	runtime.KeepAlive(outRes)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) createShader(dev uintptr, shaderID uint32, desc *ShaderDesc, errBuf *byte, errCap uintptr) int32 {
	r := call5(l.fnCreateShader,
		dev,
		uintptr(shaderID),
		uintptr(unsafe.Pointer(desc)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(desc)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) readPixels(dev uintptr, imageID uint32, regions *ReadRegion, regionCount uint32, errBuf *byte, errCap uintptr) int32 {
	r := call6(l.fnReadPixels,
		dev,
		uintptr(imageID),
		uintptr(unsafe.Pointer(regions)),
		uintptr(regionCount),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(regions)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) finishForcedFrame(dev uintptr, errBuf *byte, errCap uintptr) int32 {
	r := call3(l.fnFinishForcedFrame,
		dev,
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) presentOnMainThread(dev uintptr, errBuf *byte, errCap uintptr) int32 {
	r := call3(l.fnPresentOnMainThread,
		dev,
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) presentOnMainThreadNoFlush(dev uintptr, errBuf *byte, errCap uintptr) int32 {
	fn := l.fnPresentOnMainThreadNoFlush
	if fn == 0 {
		fn = l.fnPresentOnMainThread
	}
	r := call3(fn,
		dev,
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) presentNextOnMainThread(dev uintptr, flush bool, outSurface *uint64, errBuf *byte, errCap uintptr) int32 {
	var f uintptr
	if flush {
		f = 1
	}
	r := call5(l.fnPresentNextOnMainThread,
		dev,
		f,
		uintptr(unsafe.Pointer(outSurface)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outSurface)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) surfaceSupportsUnderlay(dev uintptr, surface uint64) uint32 {
	if l.fnSurfaceSupportsUnderlay == 0 {
		return 0
	}
	return uint32(call2(l.fnSurfaceSupportsUnderlay, dev, uintptr(surface)))
}

func (l *library) surfaceSetOpaque(dev uintptr, surface uint64, opaqueFlag bool) {
	if l.fnSurfaceSetOpaque == 0 {
		return
	}
	var v uintptr
	if opaqueFlag {
		v = 1
	}
	call3(l.fnSurfaceSetOpaque, dev, uintptr(surface), v)
}

func (l *library) surfaceRequestMainThreadPresent(dev uintptr, surface uint64) {
	if l.fnSurfaceRequestMainThreadPresent == 0 {
		return
	}
	call2(l.fnSurfaceRequestMainThreadPresent, dev, uintptr(surface))
}

func (l *library) surfaceTrySyncPresent(dev uintptr, surface uint64) bool {
	return l.fnSurfaceTrySyncPresent != 0 && uint32(call2(l.fnSurfaceTrySyncPresent, dev, uintptr(surface))) != 0
}

func (l *library) finishSyncPresent(dev uintptr, errBuf *byte, errCap uintptr) int32 {
	if l.fnFinishSyncPresent == 0 {
		return StatusErrUnsupported
	}
	r := call3(l.fnFinishSyncPresent, dev, uintptr(unsafe.Pointer(errBuf)), errCap)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) surfaceDCompDevice(dev uintptr, surface uint64) uintptr {
	if l.fnSurfaceDCompDevice == 0 {
		return 0
	}
	return call2(l.fnSurfaceDCompDevice, dev, uintptr(surface))
}

func (l *library) surfaceDCompCreateUnderlayVisual(dev uintptr, surface uint64, outVisual *uintptr, errBuf *byte, errCap uintptr) int32 {
	if l.fnSurfaceDCompCreateUnderlayVisual == 0 {
		return StatusErrUnsupported
	}
	r := call5(l.fnSurfaceDCompCreateUnderlayVisual,
		dev,
		uintptr(surface),
		uintptr(unsafe.Pointer(outVisual)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outVisual)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) surfaceDCompSetUnderlayVisualBounds(
	dev uintptr,
	surface uint64,
	visual uintptr,
	bounds, clip *Rect,
	visible bool,
	errBuf *byte,
	errCap uintptr,
) int32 {
	if l.fnSurfaceDCompSetUnderlayVisualBounds == 0 {
		return StatusErrUnsupported
	}
	var vis uintptr
	if visible {
		vis = 1
	}
	r := call8(l.fnSurfaceDCompSetUnderlayVisualBounds,
		dev,
		uintptr(surface),
		visual,
		uintptr(unsafe.Pointer(bounds)),
		uintptr(unsafe.Pointer(clip)),
		vis,
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(bounds)
	runtime.KeepAlive(clip)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

// surfaceDCompSetUnderlayVisualBackground sets (hasColor) or removes the background behind visual.
// rgb is 0x00RRGGBB. The call may wait for the GPU, so errBuf must not be a buffer that other
// calls share under a lock.
func (l *library) surfaceDCompSetUnderlayVisualBackground(
	dev uintptr,
	surface uint64,
	visual uintptr,
	hasColor bool,
	rgb uint32,
	errBuf *byte,
	errCap uintptr,
) int32 {
	if l.fnSurfaceDCompSetUnderlayVisualBackground == 0 {
		return StatusErrUnsupported
	}
	var has uintptr
	if hasColor {
		has = 1
	}
	r := call7(l.fnSurfaceDCompSetUnderlayVisualBackground,
		dev,
		uintptr(surface),
		visual,
		has,
		uintptr(rgb),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) surfaceDCompRemoveUnderlayVisual(dev uintptr, surface uint64, visual uintptr) {
	if l.fnSurfaceDCompRemoveUnderlayVisual == 0 {
		return
	}
	call3(l.fnSurfaceDCompRemoveUnderlayVisual, dev, uintptr(surface), visual)
}

func (l *library) surfaceDCompCommit(dev uintptr, surface uint64, errBuf *byte, errCap uintptr) int32 {
	if l.fnSurfaceDCompCommit == 0 {
		return StatusErrUnsupported
	}
	r := call4(l.fnSurfaceDCompCommit,
		dev,
		uintptr(surface),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) vulkanDRMInfo(dev uintptr, outInfo *VulkanDRMInfo, outMods *VulkanDRMModifier, modCap uint32, errBuf *byte, errCap uintptr) int32 {
	if l.fnVulkanDRMInfo == 0 {
		return StatusErrUnsupported
	}
	r := call6(l.fnVulkanDRMInfo,
		dev,
		uintptr(unsafe.Pointer(outInfo)),
		uintptr(unsafe.Pointer(outMods)),
		uintptr(modCap),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outInfo)
	runtime.KeepAlive(outMods)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) imageImportDMABuf(dev uintptr, imageID uint32, desc *DMABufDesc, releaseToken uint64, errBuf *byte, errCap uintptr) int32 {
	if l.fnImageImportDMABuf == 0 {
		return StatusErrUnsupported
	}
	r := call6(l.fnImageImportDMABuf,
		dev,
		uintptr(imageID),
		uintptr(unsafe.Pointer(desc)),
		uintptr(releaseToken),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(desc)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) hasDMABufExternal() bool {
	return l != nil && l.fnImageImportDMABuf != 0 && l.fnImageRetirePoll != 0
}

func (l *library) hasMetalExternal() bool {
	return l != nil && l.fnMetalExternalInfo != 0 && l.fnImageImportIOSurface != 0 && l.fnImageRetirePoll != 0
}

func (l *library) hasDX12External() bool {
	return l != nil && l.fnDX12ExternalInfo != 0 && l.fnImageImportD3DTexture != 0 && l.fnImageRetirePoll != 0
}

func (l *library) metalExternalInfo(dev uintptr, outInfo *MetalExternalInfo, errBuf *byte, errCap uintptr) int32 {
	if l.fnMetalExternalInfo == 0 {
		return StatusErrUnsupported
	}
	r := call4(l.fnMetalExternalInfo,
		dev,
		uintptr(unsafe.Pointer(outInfo)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outInfo)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) imageImportIOSurface(dev uintptr, imageID uint32, desc *IOSurfaceDesc, releaseToken uint64, outWidth, outHeight *uint32, errBuf *byte, errCap uintptr) int32 {
	if l.fnImageImportIOSurface == 0 {
		return StatusErrUnsupported
	}
	r := call8(l.fnImageImportIOSurface,
		dev,
		uintptr(imageID),
		uintptr(unsafe.Pointer(desc)),
		uintptr(releaseToken),
		uintptr(unsafe.Pointer(outWidth)),
		uintptr(unsafe.Pointer(outHeight)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(desc)
	runtime.KeepAlive(outWidth)
	runtime.KeepAlive(outHeight)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) dx12ExternalInfo(dev uintptr, outInfo *DX12ExternalInfo, errBuf *byte, errCap uintptr) int32 {
	if l.fnDX12ExternalInfo == 0 {
		return StatusErrUnsupported
	}
	r := call4(l.fnDX12ExternalInfo,
		dev,
		uintptr(unsafe.Pointer(outInfo)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outInfo)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) imageImportD3DTexture(dev uintptr, imageID uint32, desc *D3DTextureDesc, releaseToken uint64, outWidth, outHeight *uint32, errBuf *byte, errCap uintptr) int32 {
	if l.fnImageImportD3DTexture == 0 {
		return StatusErrUnsupported
	}
	r := call8(l.fnImageImportD3DTexture,
		dev,
		uintptr(imageID),
		uintptr(unsafe.Pointer(desc)),
		uintptr(releaseToken),
		uintptr(unsafe.Pointer(outWidth)),
		uintptr(unsafe.Pointer(outHeight)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(desc)
	runtime.KeepAlive(outWidth)
	runtime.KeepAlive(outHeight)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

// importNV12 calls one of the three _nv12 imports, which share one contract of eight arguments:
// fn(dev, y_image_id, uv_image_id, desc, release_token, out, err, cap).
func (l *library) importNV12(fn, dev uintptr, yID, uvID uint32, desc unsafe.Pointer, releaseToken uint64, out *ExternalNV12Out, errBuf *byte, errCap uintptr) int32 {
	if fn == 0 {
		return StatusErrUnsupported
	}
	r := call8(fn,
		dev,
		uintptr(yID),
		uintptr(uvID),
		uintptr(desc),
		uintptr(releaseToken),
		uintptr(unsafe.Pointer(out)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(desc)
	runtime.KeepAlive(out)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) imageImportIOSurfaceNV12(dev uintptr, yID, uvID uint32, desc *IOSurfaceDesc, releaseToken uint64, out *ExternalNV12Out, errBuf *byte, errCap uintptr) int32 {
	return l.importNV12(l.fnImageImportIOSurfaceNV12, dev, yID, uvID, unsafe.Pointer(desc), releaseToken, out, errBuf, errCap)
}

func (l *library) imageImportD3DTextureNV12(dev uintptr, yID, uvID uint32, desc *D3DTextureDesc, releaseToken uint64, out *ExternalNV12Out, errBuf *byte, errCap uintptr) int32 {
	return l.importNV12(l.fnImageImportD3DTextureNV12, dev, yID, uvID, unsafe.Pointer(desc), releaseToken, out, errBuf, errCap)
}

func (l *library) imageImportDMABufNV12(dev uintptr, yID, uvID uint32, desc *DMABufDesc, releaseToken uint64, out *ExternalNV12Out, errBuf *byte, errCap uintptr) int32 {
	return l.importNV12(l.fnImageImportDMABufNV12, dev, yID, uvID, unsafe.Pointer(desc), releaseToken, out, errBuf, errCap)
}

// vulkanDRMNV12Info writes up to modCap of the modifiers the device imports NV12 with to
// outMods, which may be nil when modCap is 0, and how many there are in all to outCount.
func (l *library) vulkanDRMNV12Info(dev uintptr, outMods *uint64, modCap uint32, outCount *uint32, errBuf *byte, errCap uintptr) int32 {
	if l.fnVulkanDRMNV12Info == 0 {
		return StatusErrUnsupported
	}
	r := call6(l.fnVulkanDRMNV12Info,
		dev,
		uintptr(unsafe.Pointer(outMods)),
		uintptr(modCap),
		uintptr(unsafe.Pointer(outCount)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outMods)
	runtime.KeepAlive(outCount)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) imageRetirePoll(dev uintptr, outTokens *uint64, tokenCap uint32, outCount *uint32, errBuf *byte, errCap uintptr) int32 {
	if l.fnImageRetirePoll == 0 {
		return StatusOK
	}
	r := call6(l.fnImageRetirePoll,
		dev,
		uintptr(unsafe.Pointer(outTokens)),
		uintptr(tokenCap),
		uintptr(unsafe.Pointer(outCount)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outTokens)
	runtime.KeepAlive(outCount)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) submitWouldWait(dev uintptr) bool {
	return l.fnSubmitWouldWait != 0 && uint32(call1(l.fnSubmitWouldWait, dev)) != 0
}

func (l *library) isOccluded(dev uintptr) uint32 {
	return uint32(call1(l.fnIsOccluded, dev))
}

func (l *library) surfaceCreate(dev uintptr, desc *SurfaceDesc, outHandle *uint64, outCaps *SurfaceCaps, errBuf *byte, errCap uintptr) int32 {
	r := call6(l.fnSurfaceCreate,
		dev,
		uintptr(unsafe.Pointer(desc)),
		uintptr(unsafe.Pointer(outHandle)),
		uintptr(unsafe.Pointer(outCaps)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(desc)
	runtime.KeepAlive(outHandle)
	runtime.KeepAlive(outCaps)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func (l *library) surfaceSetWindowState(dev uintptr, surfaceHandle uint64, stateFlags uint32) {
	call3(l.fnSurfaceSetWindowState, dev, uintptr(surfaceHandle), uintptr(stateFlags))
}

func (l *library) surfaceKept(dev uintptr, surfaceHandle uint64) uint32 {
	return uint32(call2(l.fnSurfaceKept, dev, uintptr(surfaceHandle)))
}

func (l *library) surfaceResetKept(dev uintptr, surfaceHandle uint64) {
	call2(l.fnSurfaceResetKept, dev, uintptr(surfaceHandle))
}

func (l *library) debugStats(dev uintptr, out *DebugStats) int32 {
	r := call2(l.fnDebugStats, dev, uintptr(unsafe.Pointer(out)))
	runtime.KeepAlive(out)
	return int32(r)
}

func (l *library) surfaceMotionCaps(dev uintptr, surface uint64) uint32 {
	return uint32(call2(l.fnSurfaceMotionCaps, dev, uintptr(surface)))
}

func (l *library) surfaceHasMotionSprite(dev uintptr, surface, spriteID, spriteVersion uint64) uint32 {
	if l.fnSurfaceHasMotionSprite == 0 {
		return 0
	}
	return uint32(call4(l.fnSurfaceHasMotionSprite, dev, uintptr(surface), uintptr(spriteID), uintptr(spriteVersion)))
}

func (l *library) surfaceMotionFramesCount(dev uintptr, surface, spriteID, spriteVersion uint64, colorRGBA uint32) uint32 {
	if l.fnSurfaceMotionFramesCount == 0 {
		return 0
	}
	return uint32(call5(l.fnSurfaceMotionFramesCount, dev, uintptr(surface), uintptr(spriteID), uintptr(spriteVersion), uintptr(colorRGBA)))
}

// setNativeMotionLayers calls ggfx_surface_set_motion_layers. The caller keeps alive what the
// layers point at until it returns.
func setNativeMotionLayers[T MotionLayer | motionLayerWithFade](l *library, dev uintptr, surface uint64, layers []T, flags uint32) int32 {
	var p unsafe.Pointer
	if len(layers) > 0 {
		p = unsafe.Pointer(&layers[0])
	}
	r := call7(l.fnSurfaceSetMotionLayers, dev, uintptr(surface), uintptr(p), uintptr(len(layers)),
		unsafe.Sizeof(layers[0]), unsafe.Sizeof(MotionTrack{}), uintptr(flags))
	runtime.KeepAlive(layers)
	return int32(r)
}

func (l *library) memoryStats(dev uintptr, out *MemoryStats) int32 {
	r := call2(l.fnMemoryStats, dev, uintptr(unsafe.Pointer(out)))
	runtime.KeepAlive(out)
	return int32(r)
}

func (l *library) surfaceSupportsLoops(dev uintptr, surface uint64) uint32 {
	return uint32(call2(l.fnSurfaceSupportsLoops, dev, uintptr(surface)))
}

func (l *library) surfaceSetLoops(dev uintptr, surface uint64, loops []NativeLoop) int32 {
	var p unsafe.Pointer
	if len(loops) > 0 {
		p = unsafe.Pointer(&loops[0])
	}
	r := call5(l.fnSurfaceSetLoops, dev, uintptr(surface), uintptr(p), uintptr(len(loops)), unsafe.Sizeof(NativeLoop{}))
	runtime.KeepAlive(loops)
	return int32(r)
}

func (l *library) acquireUploadArena(dev uintptr, minBytes uint64, outArena *UploadArena, errBuf *byte, errCap uintptr) int32 {
	r := call5(l.fnAcquireUploadArena,
		dev,
		uintptr(minBytes),
		uintptr(unsafe.Pointer(outArena)),
		uintptr(unsafe.Pointer(errBuf)),
		errCap,
	)
	runtime.KeepAlive(outArena)
	runtime.KeepAlive(errBuf)
	return int32(r)
}

func libFileName() string {
	return libFileNameFor(runtime.GOOS)
}

func libFileNameFor(goos string) string {
	switch goos {
	case "darwin":
		return "libggfx_driver.dylib"
	case "windows":
		return "ggfx_driver.dll"
	default:
		return "libggfx_driver.so"
	}
}

// LibraryPath is a driver library path fixed when the program is linked:
//
//	go build -tags ggfxzig,ggfxnoembed \
//	  -ldflags "-X github.com/ironpark/ggfx/internal/graphicsdriver/zigdriver.LibraryPath=lib/libggfx_driver.so"
//
// A relative path is taken from the directory of the executable, so a program can ship the
// library beside itself wherever it is installed. GGFX_DRIVER_LIB overrides it.
var LibraryPath string

// LibrarySHA256 pins the driver library to a SHA-256 digest (64 hex digits) fixed when the
// program is linked:
//
//	go build -tags ggfxzig,ggfxnoembed \
//	  -ldflags "-X github.com/ironpark/ggfx/internal/graphicsdriver/zigdriver.LibrarySHA256=<sha256sum of the library>"
//
// When a pin is set, every library loaded from a file — GGFX_DRIVER_LIB, [LibraryPath] or the
// search — is read and hashed before it is opened, and one whose digest differs is never
// opened, so none of its code runs. Names the dynamic loader would resolve through its own
// search path are not eligible, since the file hashed could differ from the file loaded. The
// library embedded by the ggfxzig build tag is exempt: it is part of the program and is
// checked against the embedded bytes when it is written out.
//
// Without LibrarySHA256, the GGFX_DRIVER_LIB_SHA256 environment variable sets the pin; the
// linked value always wins, so whoever controls the environment cannot replace it. A pin that
// is not 64 hex digits fails every load.
//
// The check reads the file and then asks the dynamic loader to open the same path, so it
// guards against a wrong or tampered library at rest, not against a process that can rewrite
// the file between the two steps: keep the library in a directory only its owner can write.
var LibrarySHA256 string

// libraryPin returns the SHA-256 digest libraries must match, nil if no pin is set, or an
// error if the pin is malformed.
func libraryPin() (*[sha256.Size]byte, error) {
	src, s := "LibrarySHA256", LibrarySHA256
	if s == "" {
		src, s = "GGFX_DRIVER_LIB_SHA256", os.Getenv("GGFX_DRIVER_LIB_SHA256")
	}
	if s == "" {
		return nil, nil
	}
	var sum [sha256.Size]byte
	if s = strings.TrimSpace(s); len(s) != hex.EncodedLen(len(sum)) {
		return nil, fmt.Errorf("%w: %s is not a SHA-256 digest of 64 hex digits", ErrLibraryHashMismatch, src)
	}
	if _, err := hex.Decode(sum[:], []byte(s)); err != nil {
		return nil, fmt.Errorf("%w: %s is not a SHA-256 digest of 64 hex digits: %v", ErrLibraryHashMismatch, src, err)
	}
	return &sum, nil
}

// linkedLibraryPath returns LibraryPath as a path to open, or "" if none was linked in.
func linkedLibraryPath() (string, error) {
	if LibraryPath == "" || filepath.IsAbs(LibraryPath) {
		return LibraryPath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return LibraryPath, nil
	}
	return filepath.Join(filepath.Dir(exe), LibraryPath), nil
}

// HasEmbeddedLibrary reports whether the driver library is embedded in this build, which
// the ggfxzig build tag does unless ggfxnoembed is set too.
func HasEmbeddedLibrary() bool {
	return len(embeddedLib) > 0
}

var (
	libCacheMu sync.Mutex
	libCache   = map[string]*library{}
)

// loadLibrary loads and validates the Zig driver shared library following the search order:
//  1. pathOverride, else GGFX_DRIVER_LIB, else LibraryPath — failure returns immediately.
//  2. The library embedded in the build, written to the user's cache directory.
//  3. Adjacent to the executable (plus ../Frameworks/libggfx_driver.dylib on macOS).
//  4. System library search path by filename.
//
// If [LibrarySHA256] or GGFX_DRIVER_LIB_SHA256 sets a pin, every candidate but the embedded
// library must be a file path whose contents match it before it is opened; step 4, which the
// dynamic loader resolves itself (on macOS, also from the current working directory), is
// then skipped.
//
// Successful loads are cached by resolved key; failed lookups are not cached so tests can
// switch GGFX_DRIVER_LIB or test fallback paths cleanly.
func loadLibrary(pathOverride string) (*library, error) {
	pin, err := libraryPin()
	if err != nil {
		return nil, err
	}
	explicit := cmp.Or(pathOverride, os.Getenv("GGFX_DRIVER_LIB"))
	if explicit == "" {
		if explicit, err = linkedLibraryPath(); err != nil {
			return nil, err
		}
	}
	if explicit != "" {
		return loadExplicitLibrary(explicit, pin)
	}
	return loadDefaultLibrary(pin)
}

// Both loaders hold libCacheMu across the open: loads are rare, and serializing
// them means a library is never opened twice for the same key.

func loadExplicitLibrary(path string, pin *[sha256.Size]byte) (*library, error) {
	libCacheMu.Lock()
	defer libCacheMu.Unlock()
	if cached, ok := libCache[path]; ok {
		return cached, nil
	}

	lib, err := openCandidate(libCandidate{path: path}, pin)
	if err != nil {
		return nil, err
	}
	libCache[path] = lib
	return lib, nil
}

// libCandidate is a library file the default search may load.
type libCandidate struct {
	path string
	// embedded marks the library extracted from the program itself, which is exempt from
	// the hash pin.
	embedded bool
}

// defaultLibraryCandidates lists, in order, the libraries the default search tries on goos:
// embeddedPath (if not ""), the executable's directory exeDir (if not ""), and the system
// locations.
func defaultLibraryCandidates(goos, embeddedPath, exeDir string) []libCandidate {
	name := libFileNameFor(goos)
	candidates := make([]libCandidate, 0, 5)
	if embeddedPath != "" {
		candidates = append(candidates, libCandidate{path: embeddedPath, embedded: true})
	}
	if exeDir != "" {
		candidates = append(candidates, libCandidate{path: filepath.Join(exeDir, name)})
		if goos == "darwin" {
			candidates = append(candidates, libCandidate{path: filepath.Join(exeDir, "..", "Frameworks", name)})
		}
	}
	// The dynamic loader's own search path. On macOS dlopen also searches the current
	// working directory for a leaf name; set a hash pin (LibrarySHA256) to rule that out.
	// LoadLibraryEx is limited to the application directory and System32 by
	// openLibraryHandle.
	candidates = append(candidates, libCandidate{path: name})
	return candidates
}

func loadDefaultLibrary(pin *[sha256.Size]byte) (*library, error) {
	const autoKey = ""

	libCacheMu.Lock()
	defer libCacheMu.Unlock()
	if cached, ok := libCache[autoKey]; ok {
		return cached, nil
	}

	name := libFileName()
	// The dynamic loader's errors are long, so only the last candidate's is reported, after
	// the embedded library's if that could not even be written out.
	var embedErr, lastErr error
	var embeddedPath, exeDir string
	if HasEmbeddedLibrary() {
		path, err := extractEmbeddedLibrary()
		if err != nil {
			embedErr = err
		} else {
			embeddedPath = path
		}
	}
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}

	for _, cand := range defaultLibraryCandidates(runtime.GOOS, embeddedPath, exeDir) {
		lib, err := openCandidate(cand, pin)
		if err == nil {
			libCache[autoKey] = lib
			return lib, nil
		}
		if errors.Is(err, ErrABIMismatch) || errors.Is(err, ErrLibraryHashMismatch) {
			return nil, err
		}
		lastErr = err
	}
	if embedErr != nil {
		return nil, fmt.Errorf("%w: could not load %s (%v; %v)", ErrBackendUnavailable, name, embedErr, lastErr)
	}
	return nil, fmt.Errorf("%w: could not load %s (%v)", ErrBackendUnavailable, name, lastErr)
}

// openCandidate checks cand against the loading policy and the hash pin, then opens it.
func openCandidate(cand libCandidate, pin *[sha256.Size]byte) (*library, error) {
	path, err := checkLibraryPath(runtime.GOOS, cand, pin)
	if err != nil {
		return nil, err
	}
	return openAndVerifyLibrary(path)
}

// checkLibraryPath returns the path to hand the dynamic loader for cand on goos, or an error
// if cand may not be loaded. With a pin, a path the loader would resolve through its search
// path is refused, and the file at the absolute path, which is what is returned, must match
// the pin.
func checkLibraryPath(goos string, cand libCandidate, pin *[sha256.Size]byte) (string, error) {
	path := cand.path
	bare := !strings.ContainsRune(path, '/') && (goos != "windows" || !strings.ContainsRune(path, '\\'))
	if pin == nil || cand.embedded {
		return path, nil
	}
	if bare {
		return "", fmt.Errorf("%w: %q is resolved through the loader's search path, so it cannot be checked against the library hash pin", ErrBackendUnavailable, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %v", ErrBackendUnavailable, path, err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		// A missing file is not a mismatch: the search moves on to the next candidate.
		return "", fmt.Errorf("%w: open %q: %v", ErrBackendUnavailable, abs, err)
	}
	if sum := sha256.Sum256(data); sum != *pin {
		return "", fmt.Errorf("%w: %q has SHA-256 %x, want %x", ErrLibraryHashMismatch, abs, sum, *pin)
	}
	return abs, nil
}

var (
	openLibraryHandleFn   = openLibraryHandle
	lookupLibrarySymbolFn = lookupLibrarySymbol
	closeLibraryFn        = closeLibrary
	callABIVersionFn      = func(fn uintptr) uint32 { return uint32(call0(fn)) }
)

// openAndVerifyLibrary opens the dynamic library, checks ggfx_abi_version FIRST
// before resolving any other symbol so older/newer libraries with different
// export sets always report ErrABIMismatch rather than a misleading missing-symbol
// ErrBackendUnavailable, and then resolves the remaining 16 ABI v3 symbols.
func openAndVerifyLibrary(path string) (*library, error) {
	resolvedPath, h, err := openLibraryHandleFn(path)
	if err != nil {
		return nil, fmt.Errorf("%w: open %q: %v", ErrBackendUnavailable, path, err)
	}
	abiFn, err := lookupLibrarySymbolFn(h, "ggfx_abi_version")
	if err != nil {
		closeLibraryFn(h)
		return nil, fmt.Errorf("%w: open %q: missing symbol ggfx_abi_version: %v", ErrBackendUnavailable, path, err)
	}
	if ver := callABIVersionFn(abiFn); ver != DriverABIVersion {
		closeLibraryFn(h)
		return nil, fmt.Errorf("%w: library %q reports ABI version %d, want %d", ErrABIMismatch, path, ver, DriverABIVersion)
	}

	lib := &library{
		path:         resolvedPath,
		handle:       h,
		fnABIVersion: abiFn,
	}
	for _, sym := range lib.remainingSymbols() {
		addr, err := lookupLibrarySymbolFn(h, sym.name)
		if err != nil {
			closeLibraryFn(h)
			return nil, fmt.Errorf("%w: open %q: missing symbol %s: %v", ErrBackendUnavailable, path, sym.name, err)
		}
		*sym.dst = addr
	}
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_memory_stats"); err == nil {
		lib.fnMemoryStats = addr
	}
	// Loops need both, or the surface shows none.
	supports, errSupports := lookupLibrarySymbolFn(h, "ggfx_surface_supports_loops")
	set, errSet := lookupLibrarySymbolFn(h, "ggfx_surface_set_loops")
	if errSupports == nil && errSet == nil {
		lib.fnSurfaceSupportsLoops = supports
		lib.fnSurfaceSetLoops = set
	}
	// Motion layers need both too.
	caps, errCaps := lookupLibrarySymbolFn(h, "ggfx_surface_motion_caps")
	setLayers, errSetLayers := lookupLibrarySymbolFn(h, "ggfx_surface_set_motion_layers")
	if errCaps == nil && errSetLayers == nil {
		lib.fnSurfaceMotionCaps = caps
		lib.fnSurfaceSetMotionLayers = setLayers
	}
	hasSprite, errHasSprite := lookupLibrarySymbolFn(h, "ggfx_surface_has_motion_sprite")
	framesCount, errFramesCount := lookupLibrarySymbolFn(h, "ggfx_surface_motion_frames_count")
	if errHasSprite == nil && errFramesCount == nil {
		lib.fnSurfaceHasMotionSprite = hasSprite
		lib.fnSurfaceMotionFramesCount = framesCount
	}
	// Underlay support needs supports + set_opaque + request_main_thread_present.
	supUnderlay, errSupU := lookupLibrarySymbolFn(h, "ggfx_surface_supports_underlay")
	setOpaque, errSetOp := lookupLibrarySymbolFn(h, "ggfx_surface_set_opaque")
	reqMain, errReqMain := lookupLibrarySymbolFn(h, "ggfx_surface_request_main_thread_present")
	if errSupU == nil && errSetOp == nil && errReqMain == nil {
		lib.fnSurfaceSupportsUnderlay = supUnderlay
		lib.fnSurfaceSetOpaque = setOpaque
		lib.fnSurfaceRequestMainThreadPresent = reqMain
	}
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_present_on_main_thread_no_flush"); err == nil {
		lib.fnPresentOnMainThreadNoFlush = addr
	}
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_present_next_on_main_thread"); err == nil {
		lib.fnPresentNextOnMainThread = addr
	}
	// Optional DirectComposition underlay visual exports (all 5 needed together).
	dcDev, errDCDev := lookupLibrarySymbolFn(h, "ggfx_surface_dcomp_device")
	dcCreate, errDCCreate := lookupLibrarySymbolFn(h, "ggfx_surface_dcomp_create_underlay_visual")
	dcBounds, errDCBounds := lookupLibrarySymbolFn(h, "ggfx_surface_dcomp_set_underlay_visual_bounds")
	dcRemove, errDCRemove := lookupLibrarySymbolFn(h, "ggfx_surface_dcomp_remove_underlay_visual")
	dcCommit, errDCCommit := lookupLibrarySymbolFn(h, "ggfx_surface_dcomp_commit")
	if errDCDev == nil && errDCCreate == nil && errDCBounds == nil && errDCRemove == nil && errDCCommit == nil {
		lib.fnSurfaceDCompDevice = dcDev
		lib.fnSurfaceDCompCreateUnderlayVisual = dcCreate
		lib.fnSurfaceDCompSetUnderlayVisualBounds = dcBounds
		lib.fnSurfaceDCompRemoveUnderlayVisual = dcRemove
		lib.fnSurfaceDCompCommit = dcCommit
	}
	// Optional background behind an underlay visual. It is newer than the five exports above and
	// is not one of their group: a library without it must keep them.
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_surface_dcomp_set_underlay_visual_background"); err == nil {
		lib.fnSurfaceDCompSetUnderlayVisualBackground = addr
	}
	// Optional external image retirement polling export (shared by DMA-BUF, Metal IOSurface,
	// and DX12 shared texture imports; resolved independently of DMA-BUF symbol presence so
	// Metal/DX12 builds without DMA-BUF exports still load ggfx_image_retire_poll).
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_image_retire_poll"); err == nil {
		lib.fnImageRetirePoll = addr
	}
	// Optional Vulkan DRM info & DMA-BUF external image import exports.
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_vulkan_drm_info"); err == nil {
		lib.fnVulkanDRMInfo = addr
	}
	// Optional NV12 modifier query, apart from ggfx_vulkan_drm_info, which lists no NV12.
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_vulkan_drm_nv12_info"); err == nil {
		lib.fnVulkanDRMNV12Info = addr
	}
	// The _nv12 imports are optional within each bundle below: a v0.20 driver has none of them,
	// and still loads, imports single-plane images and reports no NV12.
	if lib.fnImageRetirePoll != 0 {
		if addr, err := lookupLibrarySymbolFn(h, "ggfx_image_import_dmabuf"); err == nil {
			lib.fnImageImportDMABuf = addr
			if nv12, err := lookupLibrarySymbolFn(h, "ggfx_image_import_dmabuf_nv12"); err == nil {
				lib.fnImageImportDMABufNV12 = nv12
			}
		}
		// Optional macOS Metal IOSurface external image exports (info + import + retire_poll bundle).
		metalInfo, errMetalInfo := lookupLibrarySymbolFn(h, "ggfx_metal_external_info")
		metalImport, errMetalImport := lookupLibrarySymbolFn(h, "ggfx_image_import_iosurface")
		if errMetalInfo == nil && errMetalImport == nil {
			lib.fnMetalExternalInfo = metalInfo
			lib.fnImageImportIOSurface = metalImport
			if nv12, err := lookupLibrarySymbolFn(h, "ggfx_image_import_iosurface_nv12"); err == nil {
				lib.fnImageImportIOSurfaceNV12 = nv12
			}
		}
		// Optional Windows DX12 shared texture external image exports (info + import + retire_poll bundle).
		dx12Info, errDX12Info := lookupLibrarySymbolFn(h, "ggfx_dx12_external_info")
		dx12Import, errDX12Import := lookupLibrarySymbolFn(h, "ggfx_image_import_d3d_texture")
		if errDX12Info == nil && errDX12Import == nil {
			lib.fnDX12ExternalInfo = dx12Info
			lib.fnImageImportD3DTexture = dx12Import
			if nv12, err := lookupLibrarySymbolFn(h, "ggfx_image_import_d3d_texture_nv12"); err == nil {
				lib.fnImageImportD3DTextureNV12 = nv12
			}
		}
	}
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_submit_would_wait"); err == nil {
		lib.fnSubmitWouldWait = addr
	}
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_surface_try_sync_present"); err == nil {
		lib.fnSurfaceTrySyncPresent = addr
	}
	if addr, err := lookupLibrarySymbolFn(h, "ggfx_finish_sync_present"); err == nil {
		lib.fnFinishSyncPresent = addr
	}
	return lib, nil
}
