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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const maxSyscallArgs = 6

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
	return callN(fn, 1, a1, 0, 0, 0, 0, 0)
}

//go:uintptrescapes
func call2(fn, a1, a2 uintptr) uintptr {
	return callN(fn, 2, a1, a2, 0, 0, 0, 0)
}

//go:uintptrescapes
func call3(fn, a1, a2, a3 uintptr) uintptr {
	return callN(fn, 3, a1, a2, a3, 0, 0, 0)
}

//go:uintptrescapes
func call5(fn, a1, a2, a3, a4, a5 uintptr) uintptr {
	return callN(fn, 5, a1, a2, a3, a4, a5, 0)
}

//go:uintptrescapes
func call6(fn, a1, a2, a3, a4, a5, a6 uintptr) uintptr {
	return callN(fn, 6, a1, a2, a3, a4, a5, a6)
}

func callN(fn uintptr, n int, a1, a2, a3, a4, a5, a6 uintptr) uintptr {
	buf := syscallArgsPool.Get().(*[maxSyscallArgs]uintptr)
	buf[0], buf[1], buf[2], buf[3], buf[4], buf[5] = a1, a2, a3, a4, a5, a6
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
	switch runtime.GOOS {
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

// linkedLibraryPath returns LibraryPath as a path to open, or "" if none was linked in.
func linkedLibraryPath() string {
	if LibraryPath == "" || filepath.IsAbs(LibraryPath) {
		return LibraryPath
	}
	exe, err := os.Executable()
	if err != nil {
		return LibraryPath
	}
	return filepath.Join(filepath.Dir(exe), LibraryPath)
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
// Successful loads are cached by resolved key; failed lookups are not cached so tests can
// switch GGFX_DRIVER_LIB or test fallback paths cleanly.
func loadLibrary(pathOverride string) (*library, error) {
	explicit := cmp.Or(pathOverride, os.Getenv("GGFX_DRIVER_LIB"), linkedLibraryPath())
	if explicit != "" {
		return loadExplicitLibrary(explicit)
	}
	return loadDefaultLibrary()
}

// Both loaders hold libCacheMu across the open: loads are rare, and serializing
// them means a library is never opened twice for the same key.

func loadExplicitLibrary(path string) (*library, error) {
	libCacheMu.Lock()
	defer libCacheMu.Unlock()
	if cached, ok := libCache[path]; ok {
		return cached, nil
	}

	lib, err := openAndVerifyLibrary(path)
	if err != nil {
		return nil, err
	}
	libCache[path] = lib
	return lib, nil
}

func loadDefaultLibrary() (*library, error) {
	const autoKey = ""

	libCacheMu.Lock()
	defer libCacheMu.Unlock()
	if cached, ok := libCache[autoKey]; ok {
		return cached, nil
	}

	name := libFileName()
	candidates := make([]string, 0, 4)
	// The dynamic loader's errors are long, so only the last candidate's is reported, after
	// the embedded library's if that could not even be written out.
	var embedErr, lastErr error
	if HasEmbeddedLibrary() {
		path, err := extractEmbeddedLibrary()
		if err != nil {
			embedErr = err
		} else {
			candidates = append(candidates, path)
		}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(dir, name))
		if runtime.GOOS == "darwin" {
			candidates = append(candidates, filepath.Join(dir, "..", "Frameworks", name))
		}
	}
	candidates = append(candidates, name)

	for _, cand := range candidates {
		lib, err := openAndVerifyLibrary(cand)
		if err == nil {
			libCache[autoKey] = lib
			return lib, nil
		}
		if errors.Is(err, ErrABIMismatch) {
			return nil, err
		}
		lastErr = err
	}
	if embedErr != nil {
		return nil, fmt.Errorf("%w: could not load %s (%v; %v)", ErrBackendUnavailable, name, embedErr, lastErr)
	}
	return nil, fmt.Errorf("%w: could not load %s (%v)", ErrBackendUnavailable, name, lastErr)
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
	return lib, nil
}
