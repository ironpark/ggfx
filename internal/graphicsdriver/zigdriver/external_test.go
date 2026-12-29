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
	"errors"
	"fmt"
	"image"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func writeNativeErrBuf(errBuf *byte, errCap uintptr, msg string) {
	if errBuf == nil || errCap == 0 {
		return
	}
	dst := unsafe.Slice(errBuf, errCap)
	n := copy(dst[:len(dst)-1], msg)
	dst[n] = 0
}

// importIOSurface imports a surface of one plane, and returns its image and its size.
func importIOSurface(g *Graphics, desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	res, err := g.NewExternalIOSurfaceImage(desc, onRelease)
	return res.Image, res.Width, res.Height, err
}

// importD3DTexture imports a texture of one plane, and returns its image and its size.
func importD3DTexture(g *Graphics, desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	res, err := g.NewExternalD3DTextureImage(desc, onRelease)
	return res.Image, res.Width, res.Height, err
}

// importDMABuf imports a buffer of one plane, and returns its image.
func importDMABuf(g *Graphics, desc graphicsdriver.DMABufDesc, onRelease func()) (graphicsdriver.Image, error) {
	res, err := g.NewExternalDMABufImage(desc, onRelease)
	return res.Image, err
}

func TestLibraryOptionalExternalTextureSymbols(t *testing.T) {
	origOpen, origLookup, origClose, origVersion := openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn
	t.Cleanup(func() {
		openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn = origOpen, origLookup, origClose, origVersion
	})
	openLibraryHandleFn = func(path string) (string, uintptr, error) { return path, 0xE001, nil }
	callABIVersionFn = func(uintptr) uint32 { return DriverABIVersion }
	closeLibraryFn = func(uintptr) {}

	t.Run("retire_poll independent of dmabuf", func(t *testing.T) {
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if name == "ggfx_image_import_dmabuf" || name == "ggfx_vulkan_drm_info" {
				return 0, errors.New("missing: " + name)
			}
			return 0x1100, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/metal_or_dx12.dylib")
		if err != nil {
			t.Fatalf("openAndVerifyLibrary: %v", err)
		}
		if lib.fnImageImportDMABuf != 0 || lib.fnVulkanDRMInfo != 0 {
			t.Fatal("missing DMA-BUF symbols should remain 0")
		}
		if lib.fnImageRetirePoll == 0 {
			t.Fatal("fnImageRetirePoll must resolve independently of DMA-BUF exports")
		}
		if !lib.hasMetalExternal() || !lib.hasDX12External() {
			t.Fatal("Metal and DX12 external bundles should resolve without DMA-BUF exports")
		}
		if lib.hasDMABufExternal() {
			t.Fatal("hasDMABufExternal should be false when ggfx_image_import_dmabuf is missing")
		}
	})

	t.Run("missing retire_poll disables all external bundles", func(t *testing.T) {
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if name == "ggfx_image_retire_poll" {
				return 0, errors.New("missing: " + name)
			}
			return 0x1200, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/no_retire.dylib")
		if err != nil {
			t.Fatalf("openAndVerifyLibrary: %v", err)
		}
		if lib.fnImageRetirePoll != 0 ||
			lib.fnImageImportDMABuf != 0 ||
			lib.fnMetalExternalInfo != 0 || lib.fnImageImportIOSurface != 0 ||
			lib.fnDX12ExternalInfo != 0 || lib.fnImageImportD3DTexture != 0 {
			t.Fatalf("missing ggfx_image_retire_poll left partial external symbols: %+v", lib)
		}
		if lib.hasDMABufExternal() || lib.hasMetalExternal() || lib.hasDX12External() {
			t.Fatal("all external bundles must be false without ggfx_image_retire_poll")
		}
	})

	t.Run("missing either metal symbol disables metal bundle only", func(t *testing.T) {
		for _, missing := range []string{"ggfx_metal_external_info", "ggfx_image_import_iosurface"} {
			lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
				if name == missing {
					return 0, errors.New("missing: " + name)
				}
				return 0x1300, nil
			}
			lib, err := openAndVerifyLibrary("/nonexistent/partial_metal.dylib")
			if err != nil {
				t.Fatalf("missing %s: openAndVerifyLibrary: %v", missing, err)
			}
			if lib.fnMetalExternalInfo != 0 || lib.fnImageImportIOSurface != 0 || lib.hasMetalExternal() {
				t.Fatalf("missing %s: Metal bundle partially resolved", missing)
			}
			if lib.fnImageRetirePoll == 0 || !lib.hasDMABufExternal() || !lib.hasDX12External() {
				t.Fatalf("missing %s: unrelated external bundles should stay resolved", missing)
			}
		}
	})

	t.Run("missing either dx12 symbol disables dx12 bundle only", func(t *testing.T) {
		for _, missing := range []string{"ggfx_dx12_external_info", "ggfx_image_import_d3d_texture"} {
			lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
				if name == missing {
					return 0, errors.New("missing: " + name)
				}
				return 0x1400, nil
			}
			lib, err := openAndVerifyLibrary("/nonexistent/partial_dx12.dll")
			if err != nil {
				t.Fatalf("missing %s: openAndVerifyLibrary: %v", missing, err)
			}
			if lib.fnDX12ExternalInfo != 0 || lib.fnImageImportD3DTexture != 0 || lib.hasDX12External() {
				t.Fatalf("missing %s: DX12 bundle partially resolved", missing)
			}
			if lib.fnImageRetirePoll == 0 || !lib.hasDMABufExternal() || !lib.hasMetalExternal() {
				t.Fatalf("missing %s: unrelated external bundles should stay resolved", missing)
			}
		}
	})

	t.Run("all external symbols present", func(t *testing.T) {
		lookupLibrarySymbolFn = func(_ uintptr, _ string) (uintptr, error) { return 0x1500, nil }
		lib, err := openAndVerifyLibrary("/nonexistent/full.dylib")
		if err != nil {
			t.Fatalf("openAndVerifyLibrary: %v", err)
		}
		if !lib.hasDMABufExternal() || !lib.hasMetalExternal() || !lib.hasDX12External() {
			t.Fatal("expected all external bundles to be available")
		}
		if lib.fnImageImportIOSurfaceNV12 == 0 || lib.fnImageImportD3DTextureNV12 == 0 ||
			lib.fnImageImportDMABufNV12 == 0 || lib.fnVulkanDRMNV12Info == 0 {
			t.Fatalf("NV12 exports not resolved: %+v", lib)
		}
	})

	nv12Symbols := []string{
		"ggfx_image_import_iosurface_nv12",
		"ggfx_image_import_d3d_texture_nv12",
		"ggfx_image_import_dmabuf_nv12",
		"ggfx_vulkan_drm_nv12_info",
	}
	nv12Fns := func(lib *library) []uintptr {
		return []uintptr{lib.fnImageImportIOSurfaceNV12, lib.fnImageImportD3DTextureNV12, lib.fnImageImportDMABufNV12, lib.fnVulkanDRMNV12Info}
	}

	// A v0.20 driver has none of the four NV12 exports. It loads all the same, with everything
	// it had before.
	t.Run("v0.20 library without NV12 symbols", func(t *testing.T) {
		var asked []string
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if slices.Contains(nv12Symbols, name) {
				asked = append(asked, name)
				return 0, errors.New("missing: " + name)
			}
			return 0x1600, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/v0_20.dylib")
		if err != nil {
			t.Fatalf("openAndVerifyLibrary: %v", err)
		}
		slices.Sort(asked)
		want := slices.Clone(nv12Symbols)
		slices.Sort(want)
		if !slices.Equal(asked, want) {
			t.Fatalf("looked up %v, want each of %v once", asked, want)
		}
		if fns := nv12Fns(lib); slices.ContainsFunc(fns, func(fn uintptr) bool { return fn != 0 }) {
			t.Fatalf("NV12 exports = %#x, want none", fns)
		}
		if !lib.hasDMABufExternal() || !lib.hasMetalExternal() || !lib.hasDX12External() || lib.fnVulkanDRMInfo == 0 {
			t.Fatal("the external bundles of a v0.20 library should stay resolved")
		}
	})

	// Each NV12 export is optional by itself.
	t.Run("missing one NV12 symbol leaves the others", func(t *testing.T) {
		for i, missing := range nv12Symbols {
			lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
				if name == missing {
					return 0, errors.New("missing: " + name)
				}
				return 0x1700, nil
			}
			lib, err := openAndVerifyLibrary("/nonexistent/partial_nv12.dylib")
			if err != nil {
				t.Fatalf("missing %s: openAndVerifyLibrary: %v", missing, err)
			}
			for j, fn := range nv12Fns(lib) {
				if (fn == 0) != (i == j) {
					t.Fatalf("missing %s: %s = %#x", missing, nv12Symbols[j], fn)
				}
			}
			if !lib.hasDMABufExternal() || !lib.hasMetalExternal() || !lib.hasDX12External() {
				t.Fatalf("missing %s: the external bundles should stay resolved", missing)
			}
		}
	})

	// An NV12 import is used in place of the single-plane import of its bundle, and falls back
	// to it: without the bundle there is no use for it.
	t.Run("NV12 import needs its bundle", func(t *testing.T) {
		for _, c := range []struct {
			missing string
			fn      func(*library) uintptr
		}{
			{"ggfx_image_import_iosurface", func(l *library) uintptr { return l.fnImageImportIOSurfaceNV12 }},
			{"ggfx_metal_external_info", func(l *library) uintptr { return l.fnImageImportIOSurfaceNV12 }},
			{"ggfx_image_import_d3d_texture", func(l *library) uintptr { return l.fnImageImportD3DTextureNV12 }},
			{"ggfx_dx12_external_info", func(l *library) uintptr { return l.fnImageImportD3DTextureNV12 }},
			{"ggfx_image_import_dmabuf", func(l *library) uintptr { return l.fnImageImportDMABufNV12 }},
		} {
			lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
				if name == c.missing {
					return 0, errors.New("missing: " + name)
				}
				return 0x1800, nil
			}
			lib, err := openAndVerifyLibrary("/nonexistent/no_bundle.dylib")
			if err != nil {
				t.Fatalf("missing %s: openAndVerifyLibrary: %v", c.missing, err)
			}
			if c.fn(lib) != 0 {
				t.Fatalf("missing %s: its NV12 import is resolved", c.missing)
			}
		}

		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if name == "ggfx_image_retire_poll" {
				return 0, errors.New("missing: " + name)
			}
			return 0x1900, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/no_retire_nv12.dylib")
		if err != nil {
			t.Fatalf("openAndVerifyLibrary: %v", err)
		}
		if lib.fnImageImportIOSurfaceNV12 != 0 || lib.fnImageImportD3DTextureNV12 != 0 || lib.fnImageImportDMABufNV12 != 0 {
			t.Fatalf("missing ggfx_image_retire_poll left NV12 imports: %+v", lib)
		}
	})
}

func TestIOSurfaceQueryAndDegradation(t *testing.T) {
	// Missing any single symbol in the Metal bundle degrades cleanly.
	for _, tc := range []struct {
		name string
		lib  *library
	}{
		{"nil lib", nil},
		{"empty lib", &library{}},
		{"missing info", &library{fnImageImportIOSurface: 1, fnImageRetirePoll: 1}},
		{"missing import", &library{fnMetalExternalInfo: 1, fnImageRetirePoll: 1}},
		{"missing retire_poll", &library{fnMetalExternalInfo: 1, fnImageImportIOSurface: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &Graphics{lib: tc.lib, dev: 0x1, caps: DriverCaps{MaxImageSize: 8192}}
			if info := g.QueryIOSurfaceInfo(); info.Available {
				t.Fatalf("QueryIOSurfaceInfo() = %+v, want Available=false", info)
			}
			if _, _, _, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{Surface: 0x1234}, nil); !errors.Is(err, errors.ErrUnsupported) || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("NewExternalIOSurfaceImage() err = %v, want errors.ErrUnsupported", err)
			}
		})
	}

	var (
		retStatus   atomic.Int32
		retAvail    atomic.Uint32
		retFmtCount atomic.Uint32
		gotSize     atomic.Uint32
	)
	retStatus.Store(StatusOK)
	retAvail.Store(1)
	retFmtCount.Store(2)

	fnInfo := purego.NewCallback(func(dev uintptr, info *MetalExternalInfo, errBuf *byte, errCap uintptr) uintptr {
		gotSize.Store(info.StructSize)
		st := retStatus.Load()
		if st != StatusOK {
			writeNativeErrBuf(errBuf, errCap, "metal info unsupported")
			return uintptr(st)
		}
		info.Available = retAvail.Load()
		info.SupportsOpaque = 1
		info.SupportsSharedEvent = 0
		info.FormatCount = retFmtCount.Load()
		for i := range info.Formats {
			info.Formats[i] = uint32(0x100 + i)
		}
		info.Formats[0] = graphicsdriver.IOSurfacePixelFormatBGRA
		info.Formats[1] = graphicsdriver.IOSurfacePixelFormatRGBA
		return uintptr(StatusOK)
	})

	g := &Graphics{
		lib: &library{
			fnMetalExternalInfo:    fnInfo,
			fnImageImportIOSurface: 0x1,
			fnImageRetirePoll:      0x1,
		},
		dev:  0xAA,
		caps: DriverCaps{Backend: BackendMetal, MaxImageSize: 16384},
	}

	info := g.QueryIOSurfaceInfo()
	if gotSize.Load() != uint32(unsafe.Sizeof(MetalExternalInfo{})) {
		t.Fatalf("MetalExternalInfo.StructSize = %d, want %d", gotSize.Load(), unsafe.Sizeof(MetalExternalInfo{}))
	}
	wantFormats := []uint32{graphicsdriver.IOSurfacePixelFormatBGRA, graphicsdriver.IOSurfacePixelFormatRGBA}
	if !info.Available || !info.SupportsOpaque || info.SupportsSharedEvent ||
		info.MaxImageSize != 16384 || !slices.Equal(info.PixelFormats, wantFormats) {
		t.Fatalf("QueryIOSurfaceInfo() = %+v, want Available=true SupportsOpaque=true MaxImageSize=16384 Formats=%v", info, wantFormats)
	}

	// Returned slice must be an isolated copy.
	info.PixelFormats[0] = 0
	if again := g.QueryIOSurfaceInfo(); !slices.Equal(again.PixelFormats, wantFormats) {
		t.Fatalf("mutating caller slice affected subsequent query: %v", again.PixelFormats)
	}

	// format_count > ExternalMaxFormats must clamp safely to 8.
	for _, oversized := range []uint32{ExternalMaxFormats + 4, 0xffffffff} {
		retFmtCount.Store(oversized)
		clamped := g.QueryIOSurfaceInfo()
		if !clamped.Available || len(clamped.PixelFormats) != ExternalMaxFormats {
			t.Fatalf("format_count=%d: got len=%d (avail=%v), want %d", oversized, len(clamped.PixelFormats), clamped.Available, ExternalMaxFormats)
		}
		if clamped.PixelFormats[7] != 0x107 {
			t.Fatalf("format_count=%d: Formats[7] = %#x, want 0x107", oversized, clamped.PixelFormats[7])
		}
	}
	retFmtCount.Store(2)

	// Concurrent queries from multiple goroutines must be race-free.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				got := g.QueryIOSurfaceInfo()
				if !got.Available || len(got.PixelFormats) != 2 {
					t.Errorf("concurrent QueryIOSurfaceInfo() = %+v", got)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Available == 0 and non-OK status both yield Available == false.
	retAvail.Store(0)
	if got := g.QueryIOSurfaceInfo(); got.Available {
		t.Fatalf("Available==0 returned %+v", got)
	}
	retAvail.Store(1)
	retStatus.Store(StatusErrUnsupported)
	if got := g.QueryIOSurfaceInfo(); got.Available {
		t.Fatalf("StatusErrUnsupported returned %+v", got)
	}

	// Closed device returns Available == false and ErrClosed.
	retStatus.Store(StatusOK)
	g.closed.Store(true)
	if got := g.QueryIOSurfaceInfo(); got.Available {
		t.Fatalf("closed device QueryIOSurfaceInfo() = %+v, want Available=false", got)
	}
	if _, _, _, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{Surface: 0x1234}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed device NewExternalIOSurfaceImage() err = %v, want ErrClosed", err)
	}
}

func TestD3DExternalQueryAndDegradation(t *testing.T) {
	// Missing any single symbol in the DX12 bundle degrades cleanly.
	for _, tc := range []struct {
		name string
		lib  *library
	}{
		{"nil lib", nil},
		{"empty lib", &library{}},
		{"missing info", &library{fnImageImportD3DTexture: 1, fnImageRetirePoll: 1}},
		{"missing import", &library{fnDX12ExternalInfo: 1, fnImageRetirePoll: 1}},
		{"missing retire_poll", &library{fnDX12ExternalInfo: 1, fnImageImportD3DTexture: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &Graphics{lib: tc.lib, dev: 0x1, caps: DriverCaps{MaxImageSize: 8192}}
			if info := g.QueryD3DExternalInfo(); info.Available {
				t.Fatalf("QueryD3DExternalInfo() = %+v, want Available=false", info)
			}
			if _, _, _, err := importD3DTexture(g, graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}, nil); !errors.Is(err, errors.ErrUnsupported) || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("NewExternalD3DTextureImage() err = %v, want errors.ErrUnsupported", err)
			}
		})
	}

	var (
		retStatus   atomic.Int32
		retAvail    atomic.Uint32
		retFmtCount atomic.Uint32
		gotSize     atomic.Uint32
	)
	retStatus.Store(StatusOK)
	retAvail.Store(1)
	retFmtCount.Store(3)

	fnInfo := purego.NewCallback(func(dev uintptr, info *DX12ExternalInfo, errBuf *byte, errCap uintptr) uintptr {
		gotSize.Store(info.StructSize)
		st := retStatus.Load()
		if st != StatusOK {
			writeNativeErrBuf(errBuf, errCap, "dx12 info unsupported")
			return uintptr(st)
		}
		info.Available = retAvail.Load()
		info.AdapterLUIDLow = 0x12345678
		info.AdapterLUIDHigh = -42
		info.SupportsFence = 1
		info.SupportsOpaqueSwizzle = 1
		info.FormatCount = retFmtCount.Load()
		for i := range info.Formats {
			info.Formats[i] = uint32(200 + i)
		}
		info.Formats[0] = graphicsdriver.DXGIFormatB8G8R8A8UNorm
		info.Formats[1] = graphicsdriver.DXGIFormatB8G8R8X8UNorm
		info.Formats[2] = graphicsdriver.DXGIFormatR8G8B8A8UNorm
		return uintptr(StatusOK)
	})

	g := &Graphics{
		lib: &library{
			fnDX12ExternalInfo:      fnInfo,
			fnImageImportD3DTexture: 0x1,
			fnImageRetirePoll:       0x1,
		},
		dev:  0xBB,
		caps: DriverCaps{Backend: BackendDX12, MaxImageSize: 16384},
	}

	info := g.QueryD3DExternalInfo()
	if gotSize.Load() != uint32(unsafe.Sizeof(DX12ExternalInfo{})) {
		t.Fatalf("DX12ExternalInfo.StructSize = %d, want %d", gotSize.Load(), unsafe.Sizeof(DX12ExternalInfo{}))
	}
	wantFormats := []uint32{
		graphicsdriver.DXGIFormatB8G8R8A8UNorm,
		graphicsdriver.DXGIFormatB8G8R8X8UNorm,
		graphicsdriver.DXGIFormatR8G8B8A8UNorm,
	}
	if !info.Available || info.D3DVersion != 12 ||
		info.AdapterLUIDLow != 0x12345678 || info.AdapterLUIDHigh != -42 ||
		!info.SupportsFence || !info.SupportsOpaqueSwizzle ||
		info.MaxImageSize != 16384 || !slices.Equal(info.DXGIFormats, wantFormats) {
		t.Fatalf("QueryD3DExternalInfo() = %+v", info)
	}

	// format_count > ExternalMaxFormats must clamp safely to 8.
	for _, oversized := range []uint32{ExternalMaxFormats + 3, 0xffffffff} {
		retFmtCount.Store(oversized)
		clamped := g.QueryD3DExternalInfo()
		if !clamped.Available || len(clamped.DXGIFormats) != ExternalMaxFormats {
			t.Fatalf("format_count=%d: got len=%d (avail=%v), want %d", oversized, len(clamped.DXGIFormats), clamped.Available, ExternalMaxFormats)
		}
		if clamped.DXGIFormats[7] != 207 {
			t.Fatalf("format_count=%d: DXGIFormats[7] = %d, want 207", oversized, clamped.DXGIFormats[7])
		}
	}
	retFmtCount.Store(3)

	// Concurrent queries from multiple goroutines must be race-free.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				got := g.QueryD3DExternalInfo()
				if !got.Available || got.D3DVersion != 12 || len(got.DXGIFormats) != 3 {
					t.Errorf("concurrent QueryD3DExternalInfo() = %+v", got)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Available == 0 and non-OK status both yield Available == false.
	retAvail.Store(0)
	if got := g.QueryD3DExternalInfo(); got.Available {
		t.Fatalf("Available==0 returned %+v", got)
	}
	retAvail.Store(1)
	retStatus.Store(StatusErrUnsupported)
	if got := g.QueryD3DExternalInfo(); got.Available {
		t.Fatalf("StatusErrUnsupported returned %+v", got)
	}

	// Closed device returns Available == false and ErrClosed.
	retStatus.Store(StatusOK)
	g.closed.Store(true)
	if got := g.QueryD3DExternalInfo(); got.Available {
		t.Fatalf("closed device QueryD3DExternalInfo() = %+v, want Available=false", got)
	}
	if _, _, _, err := importD3DTexture(g, graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed device NewExternalD3DTextureImage() err = %v, want ErrClosed", err)
	}
}

func TestExternalIOSurfaceImportLifecycleAndRollback(t *testing.T) {
	var (
		importStatus  int32 = StatusOK
		importErrMsg  string
		importW       uint32 = 17
		importH       uint32 = 9
		importCalls   int
		lastImageID   uint32
		lastDesc      IOSurfaceDesc
		importedToks  []uint64
		readyToRetire []uint64
		destroyed     bool
	)

	fnInfo := purego.NewCallback(func(dev uintptr, info *MetalExternalInfo, errBuf *byte, errCap uintptr) uintptr {
		info.Available = 1
		info.SupportsOpaque = 1
		info.FormatCount = 1
		info.Formats[0] = graphicsdriver.IOSurfacePixelFormatBGRA
		return uintptr(StatusOK)
	})
	fnImport := purego.NewCallback(func(dev, imageID uintptr, desc *IOSurfaceDesc, releaseToken uintptr, outW, outH *uint32, errBuf *byte, errCap uintptr) uintptr {
		importCalls++
		lastImageID = uint32(imageID)
		lastDesc = *desc
		if importStatus != StatusOK {
			writeNativeErrBuf(errBuf, errCap, importErrMsg)
			return uintptr(importStatus)
		}
		*outW = importW
		*outH = importH
		if releaseToken != 0 {
			importedToks = append(importedToks, uint64(releaseToken))
		}
		return uintptr(StatusOK)
	})
	fnRetirePoll := purego.NewCallback(func(dev uintptr, outTokens *uint64, tokenCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
		n := min(len(readyToRetire), int(tokenCap))
		if n > 0 && outTokens != nil {
			copy(unsafe.Slice(outTokens, n), readyToRetire[:n])
			readyToRetire = readyToRetire[n:]
		}
		*outCount = uint32(n)
		return uintptr(StatusOK)
	})
	fnSubmit := purego.NewCallback(func(dev, batchPtr, flushMode, outResPtr, errBuf, errCap uintptr) uintptr {
		return uintptr(StatusOK)
	})
	fnDestroy := purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr {
		destroyed = true
		return uintptr(StatusOK)
	})

	g := &Graphics{
		lib: &library{
			fnMetalExternalInfo:    fnInfo,
			fnImageImportIOSurface: fnImport,
			fnImageRetirePoll:      fnRetirePoll,
			fnSubmit:               fnSubmit,
			fnDeviceDestroy:        fnDestroy,
		},
		dev:  0xDD,
		caps: DriverCaps{Backend: BackendMetal, MaxImageSize: 8192, Flags: CapFlagInstancedQuads},
	}
	g.ring.init(2)

	// Zero Surface handle is rejected before calling into native code.
	if _, _, _, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{}, func() {
		t.Error("onRelease must not be called on validation error")
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero surface err = %v, want ErrInvalidArgument", err)
	}
	if importCalls != 0 {
		t.Fatalf("native import called %d times on invalid desc, want 0", importCalls)
	}

	// Native C failure must recycle image ID, remove token from extReleases, and never call onRelease.
	importStatus = StatusErrInvalidArgument
	importErrMsg = "bad iosurface stride"
	failedRelease := false
	if _, _, _, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{Surface: 0xDEAD, Opaque: true}, func() {
		failedRelease = true
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("native failure err = %v, want ErrInvalidArgument", err)
	}
	if failedRelease {
		t.Fatal("onRelease called on native failure")
	}
	g.extReleaseMu.Lock()
	leakedTokens := len(g.extReleases)
	g.extReleaseMu.Unlock()
	if leakedTokens != 0 {
		t.Fatalf("extReleases leaked %d tokens after native failure", leakedTokens)
	}

	// Native StatusOK with zero dimensions fails cleanly without leaking callback or reusing ID early.
	importStatus = StatusOK
	importW, importH = 0, 9
	zeroDimRelease := false
	if _, _, _, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{Surface: 0xBEEF}, func() {
		zeroDimRelease = true
	}); !errors.Is(err, ErrInternal) {
		t.Fatalf("zero-dimension import err = %v, want ErrInternal", err)
	}
	if zeroDimRelease {
		t.Fatal("onRelease must not be called on zero-dimension error")
	}
	if len(g.pendingDisposeImages) != 1 || g.pendingDisposeImages[0] != 1 {
		t.Fatalf("pendingDisposeImages = %v, want [1]", g.pendingDisposeImages)
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("flush zero-dim disposal: %v", err)
	}
	// Even if native later retires the zero-dim token, its unregistered callback must never fire.
	if len(importedToks) != 1 {
		t.Fatalf("expected 1 recorded token from zero-dim import, got %v", importedToks)
	}
	zeroDimToken := importedToks[0]
	readyToRetire = append(readyToRetire, zeroDimToken)
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases after zero-dim retire: %v", err)
	}
	g.waitExternalReleases()
	if zeroDimRelease {
		t.Fatal("zero-dim callback fired when native retired its token")
	}
	importedToks = importedToks[:0]

	// Successful import with odd dimensions 17x9 and Opaque: true marshals descriptor accurately
	// and propagates exact (17, 9) without InternalImageSize rounding.
	importW, importH = 17, 9
	var releasedMu sync.Mutex
	var released []string
	img1, w, h, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{
		Surface: 0xCAFE0001,
		Opaque:  true,
	}, func() {
		// Re-entering QueryIOSurfaceInfo from onRelease must not deadlock.
		_ = g.QueryIOSurfaceInfo()
		releasedMu.Lock()
		released = append(released, "img1")
		releasedMu.Unlock()
	})
	if err != nil {
		t.Fatalf("NewExternalIOSurfaceImage img1: %v", err)
	}
	if w != 17 || h != 9 {
		t.Fatalf("dimensions = %dx%d, want 17x9", w, h)
	}
	zigImg1 := img1.(*Image)
	if !zigImg1.external || zigImg1.width != 17 || zigImg1.height != 9 ||
		zigImg1.internalWidth != 17 || zigImg1.internalHeight != 9 ||
		zigImg1.format != graphicsdriver.PixelFormatRGBA8 {
		t.Fatalf("unexpected Image fields: %+v", zigImg1)
	}
	if lastImageID != 1 {
		t.Fatalf("img1 imageID = %d, want recycled 1", lastImageID)
	}
	if lastDesc.StructSize != uint32(unsafe.Sizeof(IOSurfaceDesc{})) ||
		lastDesc.Flags != ExternalImageFlagOpaque ||
		lastDesc.Surface != 0xCAFE0001 ||
		lastDesc.SharedEvent != 0 ||
		lastDesc.SharedEventValue != 0 {
		t.Fatalf("marshalled IOSurfaceDesc = %+v", lastDesc)
	}

	// External image guards: WritePixels and draw-as-dst rejected; ClearDepth is a no-op.
	if err := img1.ClearDepth(1.0, image.Rect(0, 0, 17, 9)); err != nil {
		t.Fatalf("ClearDepth on external image = %v, want nil no-op", err)
	}
	if err := img1.WritePixels([]graphicsdriver.PixelsArgs{{
		Pixels: make([]byte, 4),
		Region: image.Rect(0, 0, 1, 1),
	}}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("WritePixels on external image = %v, want ErrInvalidArgument", err)
	}
	fakeShader := &Shader{g: g, id: 1}
	if err := g.DrawTriangles(
		img1,
		[graphics.ShaderSrcImageCount]graphicsdriver.Image{},
		fakeShader,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 1, 1), IndexCount: 3}},
		0,
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		make([]uint32, InternalUniformDwords),
		graphicsdriver.UniformVersions{Internal: 1},
	); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("DrawTriangles into external image = %v, want ErrInvalidArgument", err)
	}
	if err := g.DrawQuads(
		img1,
		[graphics.ShaderSrcImageCount]graphicsdriver.Image{},
		fakeShader,
		[]graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 1, 1), QuadCount: 1}},
		0,
		graphicsdriver.BlendCopy,
		make([]uint32, InternalUniformDwords),
		graphicsdriver.UniformVersions{Internal: 1},
	); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("DrawQuads into external image = %v, want ErrInvalidArgument", err)
	}

	// Second import with Opaque: false checks Flags == 0 and stays alive until Close().
	img2, w2, h2, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{
		Surface: 0xCAFE0002,
		Opaque:  false,
	}, func() {
		releasedMu.Lock()
		released = append(released, "img2")
		releasedMu.Unlock()
	})
	if err != nil || w2 != 17 || h2 != 9 {
		t.Fatalf("NewExternalIOSurfaceImage img2 = (%dx%d, %v)", w2, h2, err)
	}
	if lastDesc.Flags != 0 {
		t.Fatalf("Opaque=false Flags = %#x, want 0", lastDesc.Flags)
	}

	// Dispose img1, retire its token, verify ExternalReleaseDispatcher fires only img1.
	img1.Dispose()
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases before retire: %v", err)
	}
	g.waitExternalReleases()
	releasedMu.Lock()
	if len(released) != 0 {
		t.Fatalf("onRelease fired prematurely: %v", released)
	}
	releasedMu.Unlock()

	readyToRetire = append(readyToRetire, importedToks[0])
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases after retire: %v", err)
	}
	g.waitExternalReleases()
	releasedMu.Lock()
	if !slices.Equal(released, []string{"img1"}) {
		t.Fatalf("after img1 retirement: released = %v, want [img1]", released)
	}
	releasedMu.Unlock()

	// Drain >64 tokens in one PollExternalReleases call (exercises multi-chunk polling).
	var bulkCount atomic.Int32
	const bulkTotal = 70
	var bulkImgs []graphicsdriver.Image
	startTok := len(importedToks)
	for range bulkTotal {
		im, _, _, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{Surface: 0xCAFE1000}, func() {
			bulkCount.Add(1)
		})
		if err != nil {
			t.Fatalf("bulk import: %v", err)
		}
		bulkImgs = append(bulkImgs, im)
	}
	for _, im := range bulkImgs {
		im.Dispose()
	}
	readyToRetire = append(readyToRetire, importedToks[startTok:]...)
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases bulk: %v", err)
	}
	g.waitExternalReleases()
	if got := bulkCount.Load(); got != bulkTotal {
		t.Fatalf("bulk retired callbacks = %d, want %d", got, bulkTotal)
	}

	// Close destroys the native device and drains remaining unretired img2 callback.
	_ = img2
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !destroyed {
		t.Fatal("deviceDestroy not called by Close")
	}
	g.waitExternalReleases()
	releasedMu.Lock()
	if !slices.Equal(released, []string{"img1", "img2"}) {
		t.Fatalf("after Close: released = %v, want [img1 img2]", released)
	}
	releasedMu.Unlock()
}

func TestExternalD3DTextureImportLifecycleAndRollback(t *testing.T) {
	var (
		importStatus  int32 = StatusOK
		importErrMsg  string
		importW       uint32 = 17
		importH       uint32 = 9
		importCalls   int
		lastImageID   uint32
		lastDesc      D3DTextureDesc
		importedToks  []uint64
		readyToRetire []uint64
		destroyed     bool
	)

	fnInfo := purego.NewCallback(func(dev uintptr, info *DX12ExternalInfo, errBuf *byte, errCap uintptr) uintptr {
		info.Available = 1
		info.SupportsFence = 1
		info.SupportsOpaqueSwizzle = 1
		info.FormatCount = 1
		info.Formats[0] = graphicsdriver.DXGIFormatB8G8R8A8UNorm
		return uintptr(StatusOK)
	})
	fnImport := purego.NewCallback(func(dev, imageID uintptr, desc *D3DTextureDesc, releaseToken uintptr, outW, outH *uint32, errBuf *byte, errCap uintptr) uintptr {
		importCalls++
		lastImageID = uint32(imageID)
		lastDesc = *desc
		if importStatus != StatusOK {
			writeNativeErrBuf(errBuf, errCap, importErrMsg)
			return uintptr(importStatus)
		}
		*outW = importW
		*outH = importH
		if releaseToken != 0 {
			importedToks = append(importedToks, uint64(releaseToken))
		}
		return uintptr(StatusOK)
	})
	fnRetirePoll := purego.NewCallback(func(dev uintptr, outTokens *uint64, tokenCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
		n := min(len(readyToRetire), int(tokenCap))
		if n > 0 && outTokens != nil {
			copy(unsafe.Slice(outTokens, n), readyToRetire[:n])
			readyToRetire = readyToRetire[n:]
		}
		*outCount = uint32(n)
		return uintptr(StatusOK)
	})
	fnSubmit := purego.NewCallback(func(dev, batchPtr, flushMode, outResPtr, errBuf, errCap uintptr) uintptr {
		return uintptr(StatusOK)
	})
	fnDestroy := purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr {
		destroyed = true
		return uintptr(StatusOK)
	})

	g := &Graphics{
		lib: &library{
			fnDX12ExternalInfo:      fnInfo,
			fnImageImportD3DTexture: fnImport,
			fnImageRetirePoll:       fnRetirePoll,
			fnSubmit:                fnSubmit,
			fnDeviceDestroy:         fnDestroy,
		},
		dev:  0xEE,
		caps: DriverCaps{Backend: BackendDX12, MaxImageSize: 8192},
	}
	g.ring.init(2)

	// Zero Handle rejected before native call.
	if _, _, _, err := importD3DTexture(g, graphicsdriver.D3DSharedTextureDesc{}, func() {
		t.Error("onRelease must not be called on validation error")
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero handle err = %v, want ErrInvalidArgument", err)
	}
	if importCalls != 0 {
		t.Fatalf("native import called %d times on invalid desc, want 0", importCalls)
	}

	// Native failure rolls back ID and token.
	importStatus = StatusErrUnsupported
	importErrMsg = "unsupported dxgi format"
	failedRelease := false
	if _, _, _, err := importD3DTexture(g, graphicsdriver.D3DSharedTextureDesc{
		Handle:     0x1111,
		Fence:      0x2222,
		FenceValue: 99,
		Opaque:     true,
	}, func() {
		failedRelease = true
	}); !errors.Is(err, errors.ErrUnsupported) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("native failure err = %v, want ErrUnsupported", err)
	}
	if failedRelease {
		t.Fatal("onRelease called on native failure")
	}
	g.extReleaseMu.Lock()
	leakedTokens := len(g.extReleases)
	g.extReleaseMu.Unlock()
	if leakedTokens != 0 {
		t.Fatalf("extReleases leaked %d tokens after native failure", leakedTokens)
	}

	// Native StatusOK with zero dimensions fails cleanly without leaking callback or reusing ID early.
	importStatus = StatusOK
	importW, importH = 17, 0
	zeroDimRelease := false
	if _, _, _, err := importD3DTexture(g, graphicsdriver.D3DSharedTextureDesc{Handle: 0x3333}, func() {
		zeroDimRelease = true
	}); !errors.Is(err, ErrInternal) {
		t.Fatalf("zero-dimension import err = %v, want ErrInternal", err)
	}
	if zeroDimRelease {
		t.Fatal("onRelease must not be called on zero-dimension error")
	}
	if len(g.pendingDisposeImages) != 1 || g.pendingDisposeImages[0] != 1 {
		t.Fatalf("pendingDisposeImages = %v, want [1]", g.pendingDisposeImages)
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("flush zero-dim disposal: %v", err)
	}
	readyToRetire = append(readyToRetire, importedToks...)
	importedToks = importedToks[:0]
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases after zero-dim retire: %v", err)
	}
	g.waitExternalReleases()
	if zeroDimRelease {
		t.Fatal("zero-dim callback fired when native retired its token")
	}

	// Successful import marshals Handle/Fence/FenceValue/Flags and returns authoritative 17x9.
	importW, importH = 17, 9
	importStatus = StatusOK
	var releasedMu sync.Mutex
	var released []string
	img1, w, h, err := importD3DTexture(g, graphicsdriver.D3DSharedTextureDesc{
		Handle:     0xAA01,
		Fence:      0xBB02,
		FenceValue: 0x0123456789ABCDEF,
		Opaque:     true,
	}, func() {
		_ = g.QueryD3DExternalInfo()
		releasedMu.Lock()
		released = append(released, "d3d1")
		releasedMu.Unlock()
	})
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage img1: %v", err)
	}
	if lastImageID != 1 {
		t.Fatalf("img1 imageID = %d, want recycled 1", lastImageID)
	}
	if w != 17 || h != 9 {
		t.Fatalf("dimensions = %dx%d, want 17x9", w, h)
	}
	zigImg1 := img1.(*Image)
	if !zigImg1.external || zigImg1.width != 17 || zigImg1.height != 9 ||
		zigImg1.internalWidth != 17 || zigImg1.internalHeight != 9 {
		t.Fatalf("unexpected Image fields: %+v", zigImg1)
	}
	if lastDesc.StructSize != uint32(unsafe.Sizeof(D3DTextureDesc{})) ||
		lastDesc.Flags != ExternalImageFlagOpaque ||
		lastDesc.Handle != 0xAA01 ||
		lastDesc.Fence != 0xBB02 ||
		lastDesc.FenceValue != 0x0123456789ABCDEF {
		t.Fatalf("marshalled D3DTextureDesc = %+v", lastDesc)
	}

	// Second image stays unretired until Close().
	img2, _, _, err := importD3DTexture(g, graphicsdriver.D3DSharedTextureDesc{
		Handle: 0xAA02,
	}, func() {
		releasedMu.Lock()
		released = append(released, "d3d2")
		releasedMu.Unlock()
	})
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage img2: %v", err)
	}
	if lastDesc.Flags != 0 || lastDesc.Fence != 0 || lastDesc.FenceValue != 0 {
		t.Fatalf("second D3DTextureDesc = %+v", lastDesc)
	}

	// Retire img1 via End() -> pollRetiredExternalImages.
	img1.Dispose()
	readyToRetire = append(readyToRetire, importedToks[0])
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End: %v", err)
	}
	g.waitExternalReleases()
	releasedMu.Lock()
	if !slices.Equal(released, []string{"d3d1"}) {
		t.Fatalf("after img1 retire: released = %v, want [d3d1]", released)
	}
	releasedMu.Unlock()

	// Close drains remaining img2.
	_ = img2
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !destroyed {
		t.Fatal("deviceDestroy not called by Close")
	}
	g.waitExternalReleases()
	releasedMu.Lock()
	if !slices.Equal(released, []string{"d3d1", "d3d2"}) {
		t.Fatalf("after Close: released = %v, want [d3d1 d3d2]", released)
	}
	releasedMu.Unlock()
}

func TestExternalUntrackedNilReleasePollsNativeRetire(t *testing.T) {
	var (
		lastToken   uint64 = 99
		pollCalls   int
		trimCalls   int
		submitCalls int
	)

	fnImport := purego.NewCallback(func(dev, imageID uintptr, desc *IOSurfaceDesc, releaseToken uintptr, outW, outH *uint32, errBuf *byte, errCap uintptr) uintptr {
		lastToken = uint64(releaseToken)
		*outW = 16
		*outH = 16
		return uintptr(StatusOK)
	})
	fnRetirePoll := purego.NewCallback(func(dev uintptr, outTokens *uint64, tokenCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
		pollCalls++
		*outCount = 0
		return uintptr(StatusOK)
	})
	fnSubmit := purego.NewCallback(func(dev, batchPtr, flushMode, outResPtr, errBuf, errCap uintptr) uintptr {
		submitCalls++
		return uintptr(StatusOK)
	})
	fnTrim := purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr {
		trimCalls++
		return uintptr(StatusOK)
	})
	fnDestroy := purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr {
		return uintptr(StatusOK)
	})

	g := &Graphics{
		lib: &library{
			fnMetalExternalInfo:    0x1,
			fnImageImportIOSurface: fnImport,
			fnImageRetirePoll:      fnRetirePoll,
			fnSubmit:               fnSubmit,
			fnDeviceTrim:           fnTrim,
			fnDeviceDestroy:        fnDestroy,
		},
		dev:  0xFF,
		caps: DriverCaps{Backend: BackendMetal, MaxImageSize: 4096},
	}
	g.ring.init(2)
	defer func() { _ = g.Close() }()

	// Direct zigdriver import with nil onRelease passes release_token == 0.
	img, w, h, err := importIOSurface(g, graphicsdriver.IOSurfaceDesc{Surface: 0x5555}, nil)
	if err != nil || w != 16 || h != 16 {
		t.Fatalf("NewExternalIOSurfaceImage(nil) = (%dx%d, %v)", w, h, err)
	}
	if lastToken != 0 {
		t.Fatalf("release_token with nil onRelease = %d, want 0", lastToken)
	}

	// While live (not yet disposed), PollExternalReleases does not call native retire poll.
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases while live: %v", err)
	}
	if pollCalls != 0 {
		t.Fatalf("pollCalls while live = %d, want 0", pollCalls)
	}

	// Once disposed, PollExternalReleases submits the disposal and invokes ggfx_image_retire_poll
	// even though extReleases is empty, so native deferred OS resources are reclaimed.
	img.Dispose()
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases after dispose: %v", err)
	}
	if submitCalls == 0 || pollCalls == 0 {
		t.Fatalf("after dispose: submitCalls=%d pollCalls=%d, want both > 0", submitCalls, pollCalls)
	}

	// Subsequent PollExternalReleases continues polling until Trim confirms GPU idle.
	prevPolls := pollCalls
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("second PollExternalReleases: %v", err)
	}
	if pollCalls != prevPolls+1 {
		t.Fatalf("second poll did not invoke native retire poll: got %d, want %d", pollCalls, prevPolls+1)
	}

	if err := g.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if trimCalls != 1 {
		t.Fatalf("trimCalls = %d, want 1", trimCalls)
	}

	// After Trim completes with no pending disposals, untracked polling resets to idle.
	pollsAfterTrim := pollCalls
	if err := g.PollExternalReleases(); err != nil {
		t.Fatalf("PollExternalReleases after Trim: %v", err)
	}
	if pollCalls != pollsAfterTrim {
		t.Fatalf("PollExternalReleases after Trim still polled (%d vs %d)", pollCalls, pollsAfterTrim)
	}
}

func TestExternalQueryConcurrentWithClose(t *testing.T) {
	var destroyed atomic.Bool
	var sawDestroyed atomic.Bool

	fnMetalInfo := purego.NewCallback(func(dev uintptr, info *MetalExternalInfo, errBuf *byte, errCap uintptr) uintptr {
		if destroyed.Load() || dev == 0 {
			sawDestroyed.Store(true)
			return uintptr(StatusErrInvalidArgument)
		}
		info.Available = 1
		info.FormatCount = 1
		info.Formats[0] = graphicsdriver.IOSurfacePixelFormatBGRA
		return uintptr(StatusOK)
	})
	fnDX12Info := purego.NewCallback(func(dev uintptr, info *DX12ExternalInfo, errBuf *byte, errCap uintptr) uintptr {
		if destroyed.Load() || dev == 0 {
			sawDestroyed.Store(true)
			return uintptr(StatusErrInvalidArgument)
		}
		info.Available = 1
		info.FormatCount = 1
		info.Formats[0] = graphicsdriver.DXGIFormatB8G8R8A8UNorm
		return uintptr(StatusOK)
	})
	fnDestroy := purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr {
		destroyed.Store(true)
		return uintptr(StatusOK)
	})

	g := &Graphics{
		lib: &library{
			fnMetalExternalInfo:     fnMetalInfo,
			fnImageImportIOSurface:  0x1,
			fnDX12ExternalInfo:      fnDX12Info,
			fnImageImportD3DTexture: 0x1,
			fnImageRetirePoll:       0x1,
			fnDeviceDestroy:         fnDestroy,
		},
		dev:  0xABCD,
		caps: DriverCaps{MaxImageSize: 8192},
	}
	g.ring.init(2)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 200 {
				_ = g.QueryIOSurfaceInfo()
				_ = g.QueryD3DExternalInfo()
			}
		}()
	}
	close(start)
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	if sawDestroyed.Load() {
		t.Fatal("query observed destroyed device handle concurrently with Close")
	}
}

// The NV12 formats are reported where the loaded driver has the _nv12 import and its device
// says it supports NV12, and nowhere else: a v0.20 driver has no import and leaves the flags 0,
// where it has a reserved field.
func TestExternalNV12FormatGating(t *testing.T) {
	const (
		bgra    = graphicsdriver.IOSurfacePixelFormatBGRA
		rgba    = graphicsdriver.IOSurfacePixelFormatRGBA
		limited = graphicsdriver.IOSurfacePixelFormatNV12Limited
		full    = graphicsdriver.IOSurfacePixelFormatNV12Full
		nv12    = graphicsdriver.DXGIFormatNV12
		b8      = graphicsdriver.DXGIFormatB8G8R8A8UNorm
		r8      = graphicsdriver.DXGIFormatR8G8B8A8UNorm
	)
	for _, c := range []struct {
		name      string
		export    bool
		flags     uint32
		metal     []uint32 // the formats the driver lists
		wantMetal []uint32
		dx12      []uint32
		wantDX12  []uint32
	}{
		{"v0.20 library", false, 0, []uint32{bgra, rgba}, []uint32{bgra, rgba}, []uint32{b8, r8}, []uint32{b8, r8}},
		{"export and no flag", true, 0, []uint32{bgra, rgba}, []uint32{bgra, rgba}, []uint32{b8, r8}, []uint32{b8, r8}},
		{"flag and no export", false, externalNV12FlagSupported, []uint32{bgra, rgba}, []uint32{bgra, rgba}, []uint32{b8, r8}, []uint32{b8, r8}},
		{"export and flag", true, externalNV12FlagSupported, []uint32{bgra, rgba}, []uint32{bgra, rgba, limited, full}, []uint32{b8, r8}, []uint32{b8, r8, nv12}},
		{"other flags alone", true, ^externalNV12FlagSupported, []uint32{bgra}, []uint32{bgra}, []uint32{b8}, []uint32{b8}},
		{"other flags too", true, 0xffffffff, []uint32{bgra}, []uint32{bgra, limited, full}, []uint32{b8}, []uint32{b8, nv12}},
		{"no other format", true, externalNV12FlagSupported, nil, []uint32{limited, full}, nil, []uint32{nv12}},
		{"no format at all", true, 0, nil, nil, nil, nil},
		// The driver lists no NV12 format itself. One that did is told apart by the flag alike.
		{"listed without flag", true, 0, []uint32{bgra, full, limited}, []uint32{bgra}, []uint32{nv12, b8}, []uint32{b8}},
		{"listed without export", false, externalNV12FlagSupported, []uint32{limited, bgra}, []uint32{bgra}, []uint32{b8, nv12}, []uint32{b8}},
		{"listed with flag", true, externalNV12FlagSupported, []uint32{full, bgra}, []uint32{bgra, limited, full}, []uint32{nv12, b8}, []uint32{b8, nv12}},
	} {
		t.Run(c.name, func(t *testing.T) {
			lib := &library{
				fnMetalExternalInfo: purego.NewCallback(func(dev uintptr, info *MetalExternalInfo, errBuf *byte, errCap uintptr) uintptr {
					info.Available = 1
					info.FormatCount = uint32(copy(info.Formats[:], c.metal))
					info.NV12Flags = c.flags
					return uintptr(StatusOK)
				}),
				fnDX12ExternalInfo: purego.NewCallback(func(dev uintptr, info *DX12ExternalInfo, errBuf *byte, errCap uintptr) uintptr {
					info.Available = 1
					info.FormatCount = uint32(copy(info.Formats[:], c.dx12))
					info.NV12Flags = c.flags
					return uintptr(StatusOK)
				}),
				fnImageImportIOSurface:  0x1,
				fnImageImportD3DTexture: 0x1,
				fnImageRetirePoll:       0x1,
			}
			if c.export {
				lib.fnImageImportIOSurfaceNV12 = 0x1
				lib.fnImageImportD3DTextureNV12 = 0x1
			}
			g := &Graphics{lib: lib, dev: 0xAA, caps: DriverCaps{MaxImageSize: 4096}}

			metal := g.QueryIOSurfaceInfo()
			if !metal.Available || !slices.Equal(metal.PixelFormats, c.wantMetal) {
				t.Errorf("QueryIOSurfaceInfo() = %+v, want PixelFormats %#x", metal, c.wantMetal)
			}
			dx12 := g.QueryD3DExternalInfo()
			if !dx12.Available || !slices.Equal(dx12.DXGIFormats, c.wantDX12) {
				t.Errorf("QueryD3DExternalInfo() = %+v, want DXGIFormats %v", dx12, c.wantDX12)
			}
		})
	}

	// The import of one platform says nothing of the other.
	t.Run("export of the other platform", func(t *testing.T) {
		flagged := func(lib *library) *Graphics {
			lib.fnMetalExternalInfo = purego.NewCallback(func(dev uintptr, info *MetalExternalInfo, errBuf *byte, errCap uintptr) uintptr {
				info.Available, info.NV12Flags = 1, externalNV12FlagSupported
				return uintptr(StatusOK)
			})
			lib.fnDX12ExternalInfo = purego.NewCallback(func(dev uintptr, info *DX12ExternalInfo, errBuf *byte, errCap uintptr) uintptr {
				info.Available, info.NV12Flags = 1, externalNV12FlagSupported
				return uintptr(StatusOK)
			})
			lib.fnImageImportIOSurface, lib.fnImageImportD3DTexture, lib.fnImageRetirePoll = 0x1, 0x1, 0x1
			return &Graphics{lib: lib, dev: 0xAA}
		}
		g := flagged(&library{fnImageImportD3DTextureNV12: 0x1, fnImageImportDMABufNV12: 0x1})
		if got := g.QueryIOSurfaceInfo().PixelFormats; len(got) != 0 {
			t.Errorf("PixelFormats without the IOSurface NV12 import = %#x", got)
		}
		g = flagged(&library{fnImageImportIOSurfaceNV12: 0x1, fnImageImportDMABufNV12: 0x1})
		if got := g.QueryD3DExternalInfo().DXGIFormats; len(got) != 0 {
			t.Errorf("DXGIFormats without the D3D NV12 import = %v", got)
		}
	})
}

// nv12Driver is a native driver of fakes. The _nv12 import of each kind returns status and, for
// StatusOK, writes out; the single-plane import returns legacyStatus and, where it gives a
// size, legacyW x legacyH. Both record what they were called with last.
type nv12Driver struct {
	status int32
	errMsg string
	out    ExternalNV12Out

	legacyStatus     int32
	legacyErrMsg     string
	legacyW, legacyH uint32

	calls       int
	yID, uvID   uint32
	token       uint64
	structSize  uint32 // out.StructSize as the import got it
	outWasZero  bool   // whether the rest of out came in zero
	fourCC      uint32 // of a DMABufDesc
	legacyCalls int
	legacyID    uint32
	legacyToken uint64

	ready []uint64 // the tokens the next retire poll reports
	polls int
}

func (d *nv12Driver) nv12Imported(yID, uvID, token uintptr, out *ExternalNV12Out, errBuf *byte, errCap uintptr) uintptr {
	d.calls++
	d.yID, d.uvID, d.token = uint32(yID), uint32(uvID), uint64(token)
	d.structSize = out.StructSize
	d.outWasZero = *out == ExternalNV12Out{StructSize: out.StructSize}
	if d.status != StatusOK {
		writeNativeErrBuf(errBuf, errCap, d.errMsg)
		return uintptr(d.status)
	}
	res := d.out
	res.StructSize = out.StructSize
	*out = res
	return uintptr(StatusOK)
}

// importNV12 is the _nv12 import of an IOSurface or of a D3D texture.
func (d *nv12Driver) importNV12() uintptr {
	return purego.NewCallback(func(dev, yID, uvID, desc, token uintptr, out *ExternalNV12Out, errBuf *byte, errCap uintptr) uintptr {
		return d.nv12Imported(yID, uvID, token, out, errBuf, errCap)
	})
}

// importDMABufNV12 is the _nv12 import of a DMA-BUF.
func (d *nv12Driver) importDMABufNV12() uintptr {
	return purego.NewCallback(func(dev, yID, uvID uintptr, desc *DMABufDesc, token uintptr, out *ExternalNV12Out, errBuf *byte, errCap uintptr) uintptr {
		d.fourCC = desc.FourCC
		return d.nv12Imported(yID, uvID, token, out, errBuf, errCap)
	})
}

func (d *nv12Driver) importSized() uintptr {
	return purego.NewCallback(func(dev, id, desc, token uintptr, outW, outH *uint32, errBuf *byte, errCap uintptr) uintptr {
		d.legacyCalls++
		d.legacyID, d.legacyToken = uint32(id), uint64(token)
		if d.legacyStatus != StatusOK {
			writeNativeErrBuf(errBuf, errCap, d.legacyErrMsg)
			return uintptr(d.legacyStatus)
		}
		*outW, *outH = d.legacyW, d.legacyH
		return uintptr(StatusOK)
	})
}

func (d *nv12Driver) importUnsized() uintptr {
	return purego.NewCallback(func(dev, id, desc, token uintptr, errBuf *byte, errCap uintptr) uintptr {
		d.legacyCalls++
		d.legacyID, d.legacyToken = uint32(id), uint64(token)
		if d.legacyStatus != StatusOK {
			writeNativeErrBuf(errBuf, errCap, d.legacyErrMsg)
			return uintptr(d.legacyStatus)
		}
		return uintptr(StatusOK)
	})
}

// nv12Kind is one of the three imports: the exports of its driver, with the _nv12 one or as a
// v0.20 driver has them, and an import of a 320x240 surface (single-plane via run, NV12 via
// runNV12; for opaque handles both call the same descriptor).
type nv12Kind struct {
	name     string
	nv12Op   string
	legacyOp string
	backend  uint32
	evenOnly bool
	lib      func(d *nv12Driver, v020 bool) *library
	run      func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error)
	runNV12  func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error)
}

var nv12TestDMABufDesc = graphicsdriver.DMABufDesc{
	Width: 320, Height: 240, FourCC: graphicsdriver.DRMFormatARGB8888, SyncFileFD: -1,
	Planes: []graphicsdriver.DMABufPlane{{FD: 11, Stride: 320 * 4}},
}

var nv12TestDMABufNV12Desc = graphicsdriver.DMABufDesc{
	Width: 320, Height: 240, FourCC: graphicsdriver.DRMFormatNV12, SyncFileFD: -1,
	Planes: []graphicsdriver.DMABufPlane{
		{FD: 11, Stride: 320, Offset: 0},
		{FD: 11, Stride: 320, Offset: 320 * 240},
	},
}

var nv12Kinds = []nv12Kind{
	{
		name: "IOSurface", nv12Op: "image_import_iosurface_nv12", legacyOp: "image_import_iosurface", backend: BackendMetal,
		lib: func(d *nv12Driver, v020 bool) *library {
			lib := &library{fnMetalExternalInfo: 0x1, fnImageImportIOSurface: d.importSized()}
			if !v020 {
				lib.fnImageImportIOSurfaceNV12 = d.importNV12()
			}
			return lib
		},
		run: func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
			return g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0xCAFE}, onRelease)
		},
		runNV12: func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
			return g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0xCAFE}, onRelease)
		},
	},
	{
		name: "D3DTexture", nv12Op: "image_import_d3d_texture_nv12", legacyOp: "image_import_d3d_texture", backend: BackendDX12,
		lib: func(d *nv12Driver, v020 bool) *library {
			lib := &library{fnDX12ExternalInfo: 0x1, fnImageImportD3DTexture: d.importSized()}
			if !v020 {
				lib.fnImageImportD3DTextureNV12 = d.importNV12()
			}
			return lib
		},
		run: func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
			return g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0xCAFE}, onRelease)
		},
		runNV12: func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
			return g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0xCAFE}, onRelease)
		},
	},
	{
		name: "DMABuf", nv12Op: "image_import_dmabuf_nv12", legacyOp: "image_import_dmabuf", backend: BackendVulkan, evenOnly: true,
		lib: func(d *nv12Driver, v020 bool) *library {
			lib := &library{fnImageImportDMABuf: d.importUnsized()}
			if !v020 {
				lib.fnImageImportDMABufNV12 = d.importDMABufNV12()
			}
			return lib
		},
		run: func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
			return g.NewExternalDMABufImage(nv12TestDMABufDesc, onRelease)
		},
		runNV12: func(g *Graphics, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
			return g.NewExternalDMABufImage(nv12TestDMABufNV12Desc, onRelease)
		},
	},
}

func newNV12Fixture(t *testing.T, k nv12Kind, v020 bool) (*Graphics, *nv12Driver) {
	t.Helper()
	d := &nv12Driver{legacyW: 320, legacyH: 240}
	lib := k.lib(d, v020)
	lib.fnImageRetirePoll = purego.NewCallback(func(dev uintptr, outTokens *uint64, tokenCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
		d.polls++
		n := copy(unsafe.Slice(outTokens, tokenCap), d.ready)
		d.ready = d.ready[n:]
		*outCount = uint32(n)
		return uintptr(StatusOK)
	})
	lib.fnSubmit = purego.NewCallback(func(dev, batchPtr, flushMode, outResPtr, errBuf, errCap uintptr) uintptr {
		return uintptr(StatusOK)
	})
	lib.fnDeviceDestroy = purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr { return uintptr(StatusOK) })
	g := &Graphics{lib: lib, dev: 0xDD, caps: DriverCaps{Backend: k.backend, MaxImageSize: 8192}}
	g.ring.init(2)
	t.Cleanup(func() { _ = g.Close() })
	return g, d
}

// externalState is what the driver keeps of the external images besides the images themselves.
type externalState struct {
	tokens    int      // registered release callbacks
	untracked []uint32 // IDs imported with a nil onRelease, sorted
	disposing []uint32 // IDs whose disposal is queued, in order
}

func (g *Graphics) externalState() externalState {
	g.extReleaseMu.Lock()
	defer g.extReleaseMu.Unlock()
	st := externalState{tokens: len(g.extReleases), disposing: slices.Clone(g.pendingDisposeImages)}
	for id := range g.extUntrackedIDs {
		st.untracked = append(st.untracked, id)
	}
	slices.Sort(st.untracked)
	if int(g.extUntrackedCount.Load()) != len(st.untracked) {
		panic("extUntrackedCount is out of step with extUntrackedIDs")
	}
	return st
}

func (st externalState) equal(o externalState) bool {
	return st.tokens == o.tokens && slices.Equal(st.untracked, o.untracked) && slices.Equal(st.disposing, o.disposing)
}

func checkExternalPlane(t *testing.T, name string, img graphicsdriver.Image, id uint32, width, height int) {
	t.Helper()
	zi, ok := img.(*Image)
	if !ok {
		t.Fatalf("%s is %T, want *Image", name, img)
	}
	if zi.id != id || zi.width != width || zi.height != height || zi.internalWidth != width || zi.internalHeight != height ||
		!zi.external || zi.format != graphicsdriver.PixelFormatRGBA8 || zi.withDepth || zi.screen {
		t.Fatalf("%s = %+v, want external RGBA8 image %d of %dx%d", name, zi, id, width, height)
	}
}

// The three _nv12 imports share one contract, and the driver one way of following it.
func TestExternalNV12Import(t *testing.T) {
	flush := func(t *testing.T, g *Graphics) {
		t.Helper()
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("End: %v", err)
		}
	}
	poll := func(t *testing.T, g *Graphics) {
		t.Helper()
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases: %v", err)
		}
		g.waitExternalReleases()
	}

	for _, k := range nv12Kinds {
		t.Run(k.name, func(t *testing.T) {
			// An error registers nothing here, as the driver registered nothing: the IDs are
			// those of the next import, and the callback is forgotten.
			t.Run("error", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, false)
				d.status, d.errMsg = StatusErrInvalidArgument, "bad surface"
				d.out = ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 120}
				var released atomic.Int32
				res, err := k.run(g, func() { released.Add(1) })
				if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "bad surface") || !strings.Contains(err.Error(), k.nv12Op) {
					t.Fatalf("err = %v, want ErrInvalidArgument of %s with the driver's message", err, k.nv12Op)
				}
				if res != (graphicsdriver.ExternalImageResult{}) {
					t.Fatalf("result of a failed import = %+v", res)
				}
				if d.calls != 1 || d.legacyCalls != 0 {
					t.Fatalf("%d _nv12 and %d single-plane calls, want 1 and 0", d.calls, d.legacyCalls)
				}
				if d.yID == 0 || d.uvID == 0 || d.yID == d.uvID || d.token == 0 {
					t.Fatalf("called with IDs %d, %d and token %d", d.yID, d.uvID, d.token)
				}
				if st := g.externalState(); !st.equal(externalState{}) {
					t.Fatalf("state after a failed import = %+v, want nothing", st)
				}
				yID, uvID, token := d.yID, d.uvID, d.token

				d.status = StatusOK
				d.out = ExternalNV12Out{Width: 320, Height: 240}
				next, err := k.run(g, nil)
				if err != nil {
					t.Fatal(err)
				}
				if d.yID != yID || d.uvID != uvID {
					t.Fatalf("the next import got IDs %d, %d, want the %d, %d of the failed one", d.yID, d.uvID, yID, uvID)
				}
				// The driver never took the token. Were it to report it, nothing is called.
				d.ready = []uint64{token}
				next.Dispose()
				poll(t, g)
				if d.polls == 0 || released.Load() != 0 {
					t.Fatalf("%d polls, onRelease of a failed import called %d times", d.polls, released.Load())
				}
			})

			// A surface of one plane registers the Y ID alone: the other is free again at once.
			t.Run("single plane", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, false)
				d.out = ExternalNV12Out{Width: 320, Height: 240}
				var released atomic.Int32
				res, err := k.run(g, func() { released.Add(1) })
				if err != nil {
					t.Fatal(err)
				}
				if d.calls != 1 || d.legacyCalls != 0 {
					t.Fatalf("%d _nv12 and %d single-plane calls, want 1 and 0", d.calls, d.legacyCalls)
				}
				if d.structSize != 32 || !d.outWasZero {
					t.Fatalf("out came in with StructSize %d, the rest zero: %v", d.structSize, d.outWasZero)
				}
				if d.yID == 0 || d.uvID == 0 || d.yID == d.uvID || d.token == 0 {
					t.Fatalf("called with IDs %d, %d and token %d", d.yID, d.uvID, d.token)
				}
				want := graphicsdriver.ExternalImageResult{Image: res.Image, Width: 320, Height: 240}
				if res != want || res.IsNV12() {
					t.Fatalf("result = %+v, want one image of 320x240 and the rest zero", res)
				}
				checkExternalPlane(t, "Image", res.Image, d.yID, 320, 240)
				if st := g.externalState(); !st.equal(externalState{tokens: 1}) {
					t.Fatalf("state = %+v, want one token", st)
				}
				if !slices.Contains(g.imageIDs.free, d.uvID) || slices.Contains(g.imageIDs.free, d.yID) {
					t.Fatalf("free IDs = %v, want the chroma ID %d and not the Y ID %d", g.imageIDs.free, d.uvID, d.yID)
				}

				token := d.token
				res.Image.Dispose()
				flush(t, g)
				poll(t, g)
				if released.Load() != 0 {
					t.Fatal("onRelease called before the driver retired the token")
				}
				d.ready = []uint64{token}
				poll(t, g)
				if released.Load() != 1 {
					t.Fatalf("onRelease called %d times, want 1", released.Load())
				}
			})

			// With a nil onRelease there is no token, and the ID is what tells that the driver
			// has something to retire once the image is disposed.
			t.Run("single plane without callback", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, false)
				d.out = ExternalNV12Out{Width: 320, Height: 240}
				res, err := k.run(g, nil)
				if err != nil {
					t.Fatal(err)
				}
				if d.token != 0 {
					t.Fatalf("token of a nil onRelease = %d, want 0", d.token)
				}
				if st := g.externalState(); !st.equal(externalState{untracked: []uint32{d.yID}}) {
					t.Fatalf("state = %+v, want the Y ID %d alone untracked", st, d.yID)
				}
				poll(t, g)
				if d.polls != 0 {
					t.Fatalf("%d polls while the image lives, want 0", d.polls)
				}
				res.Image.Dispose()
				poll(t, g)
				if d.polls == 0 {
					t.Fatal("the disposal of an image without callback was not polled for")
				}
			})

			// An NV12 surface registers both IDs, over one backing with one token.
			t.Run("NV12", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, false)
				d.out = ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 120, YUVMatrix: yuvMatrixBT601, YUVRange: yuvRangeFull}
				var released atomic.Int32
				res, err := k.runNV12(g, func() { released.Add(1) })
				if err != nil {
					t.Fatal(err)
				}
				if d.calls != 1 || d.legacyCalls != 0 {
					t.Fatalf("%d _nv12 and %d single-plane calls, want 1 and 0", d.calls, d.legacyCalls)
				}
				want := graphicsdriver.ExternalImageResult{
					Image: res.Image, UVImage: res.UVImage,
					Width: 320, Height: 240, UVWidth: 160, UVHeight: 120,
					YUVMatrix: graphicsdriver.YUVMatrixBT601, YUVRange: graphicsdriver.YUVRangeFull,
				}
				if res != want || !res.IsNV12() {
					t.Fatalf("result = %+v, want %+v", res, want)
				}
				checkExternalPlane(t, "Image", res.Image, d.yID, 320, 240)
				checkExternalPlane(t, "UVImage", res.UVImage, d.uvID, 160, 120)
				if st := g.externalState(); !st.equal(externalState{tokens: 1}) {
					t.Fatalf("state = %+v, want one token for the two planes", st)
				}
				if slices.Contains(g.imageIDs.free, d.yID) || slices.Contains(g.imageIDs.free, d.uvID) {
					t.Fatalf("free IDs = %v hold one of the registered %d, %d", g.imageIDs.free, d.yID, d.uvID)
				}

				// The planes are read-only like any external image.
				for _, img := range []graphicsdriver.Image{res.Image, res.UVImage} {
					if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}}); !errors.Is(err, ErrInvalidArgument) {
						t.Fatalf("WritePixels on a plane = %v, want ErrInvalidArgument", err)
					}
				}

				// The driver retires the token once, after both planes are disposed.
				yID, uvID, token := d.yID, d.uvID, d.token
				res.UVImage.Dispose()
				if st := g.externalState(); !slices.Equal(st.disposing, []uint32{uvID}) {
					t.Fatalf("disposing %v, want the chroma ID %d", st.disposing, uvID)
				}
				flush(t, g)
				poll(t, g)
				res.Image.Dispose()
				flush(t, g)
				poll(t, g)
				if released.Load() != 0 {
					t.Fatal("onRelease called before the driver retired the token")
				}
				d.ready = []uint64{token}
				poll(t, g)
				poll(t, g)
				if released.Load() != 1 {
					t.Fatalf("onRelease called %d times, want 1", released.Load())
				}
				if !slices.Contains(g.imageIDs.free, yID) || !slices.Contains(g.imageIDs.free, uvID) {
					t.Fatalf("free IDs = %v, want the disposed %d and %d", g.imageIDs.free, yID, uvID)
				}
			})

			// Without a token, both IDs are tracked: the disposal of either plane has the
			// driver polled.
			t.Run("NV12 without callback", func(t *testing.T) {
				for _, first := range []string{"Y", "UV"} {
					g, d := newNV12Fixture(t, k, false)
					d.out = ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 120}
					res, err := k.runNV12(g, nil)
					if err != nil {
						t.Fatal(err)
					}
					if d.token != 0 {
						t.Fatalf("token of a nil onRelease = %d, want 0", d.token)
					}
					if res.YUVMatrix != graphicsdriver.YUVMatrixDefault || res.YUVRange != graphicsdriver.YUVRangeDefault {
						t.Fatalf("matrix %d and range %d of a surface that names none, want the defaults", res.YUVMatrix, res.YUVRange)
					}
					ids := []uint32{d.yID, d.uvID}
					slices.Sort(ids)
					if st := g.externalState(); !st.equal(externalState{untracked: ids}) {
						t.Fatalf("state = %+v, want both IDs %v untracked", st, ids)
					}
					poll(t, g)
					if d.polls != 0 {
						t.Fatalf("%d polls while the planes live, want 0", d.polls)
					}

					a, b, left := res.Image, res.UVImage, d.uvID
					if first == "UV" {
						a, b, left = res.UVImage, res.Image, d.yID
					}
					a.Dispose()
					if st := g.externalState(); !slices.Equal(st.untracked, []uint32{left}) {
						t.Fatalf("%s disposed first: untracked %v, want %d", first, st.untracked, left)
					}
					poll(t, g)
					if d.polls == 0 {
						t.Fatalf("%s disposed first: the driver was not polled", first)
					}
					b.Dispose()
					if st := g.externalState(); len(st.untracked) != 0 {
						t.Fatalf("%s disposed first: untracked %v after both disposals", first, st.untracked)
					}
				}
			})

			// The chroma plane of an odd size rounds up, as that of an IOSurface does.
			t.Run("NV12 of an odd size", func(t *testing.T) {
				if k.evenOnly {
					t.Skip("descriptor requires even NV12 dimensions")
				}
				g, d := newNV12Fixture(t, k, false)
				d.out = ExternalNV12Out{Width: 17, Height: 9, UVWidth: 9, UVHeight: 5, YUVMatrix: yuvMatrixBT2020, YUVRange: yuvRangeLimited}
				res, err := k.runNV12(g, nil)
				if err != nil {
					t.Fatal(err)
				}
				if res.Width != 17 || res.Height != 9 || res.UVWidth != 9 || res.UVHeight != 5 ||
					res.YUVMatrix != graphicsdriver.YUVMatrixBT2020 || res.YUVRange != graphicsdriver.YUVRangeLimited {
					t.Fatalf("result = %+v", res)
				}
				checkExternalPlane(t, "UVImage", res.UVImage, d.uvID, 9, 5)
			})

			// The driver said it imported, and then described something that cannot be. What
			// it registered is disposed, its IDs kept until the disposal reaches it, and the
			// callback dropped: the caller, told of an error, keeps the surface.
			t.Run("bogus out", func(t *testing.T) {
				for _, c := range []struct {
					name string
					out  ExternalNV12Out
					nv12 bool // whether the driver registered the chroma ID
				}{
					{"zero width", ExternalNV12Out{Width: 0, Height: 9}, false},
					{"zero height", ExternalNV12Out{Width: 17, Height: 0}, false},
					{"zero size", ExternalNV12Out{}, false},
					{"width past int32", ExternalNV12Out{Width: 1 << 31, Height: 9}, false},
					{"height past int32", ExternalNV12Out{Width: 9, Height: 0xffffffff}, false},
					{"zero width with chroma", ExternalNV12Out{Width: 0, Height: 240, UVWidth: 160, UVHeight: 120}, true},
					{"chroma width too large", ExternalNV12Out{Width: 320, Height: 240, UVWidth: 161, UVHeight: 120}, true},
					{"chroma height too small", ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 119}, true},
					{"chroma of the luma size", ExternalNV12Out{Width: 320, Height: 240, UVWidth: 320, UVHeight: 240}, true},
					{"chroma rounded down", ExternalNV12Out{Width: 17, Height: 9, UVWidth: 8, UVHeight: 4}, true},
					{"chroma width alone", ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160}, true},
					{"chroma height alone", ExternalNV12Out{Width: 320, Height: 240, UVHeight: 120}, true},
					{"unknown matrix", ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 120, YUVMatrix: yuvMatrixBT2020 + 1}, true},
					{"unknown range", ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 120, YUVRange: yuvRangeFull + 1}, true},
				} {
					for _, withCallback := range []bool{true, false} {
						t.Run(fmt.Sprintf("%s/callback=%v", c.name, withCallback), func(t *testing.T) {
							g, d := newNV12Fixture(t, k, false)
							d.out = c.out
							var released atomic.Int32
							var onRelease func()
							if withCallback {
								onRelease = func() { released.Add(1) }
							}
							res, err := k.run(g, onRelease)
							if !errors.Is(err, ErrInternal) || !strings.Contains(err.Error(), k.nv12Op) {
								t.Fatalf("err = %v, want ErrInternal of %s", err, k.nv12Op)
							}
							if res != (graphicsdriver.ExternalImageResult{}) {
								t.Fatalf("result of a failed import = %+v", res)
							}
							if d.legacyCalls != 0 {
								t.Fatal("the single-plane import was called")
							}
							yID, uvID, token := d.yID, d.uvID, d.token

							wantDisposing := []uint32{yID}
							if c.nv12 {
								wantDisposing = append(wantDisposing, uvID)
							}
							if st := g.externalState(); !st.equal(externalState{disposing: wantDisposing}) {
								t.Fatalf("state = %+v, want the disposal of %v and nothing else", st, wantDisposing)
							}
							// No registered ID is one the next import may take.
							for _, id := range wantDisposing {
								if slices.Contains(g.imageIDs.free, id) || !slices.Contains(g.imageIDs.pending, id) {
									t.Fatalf("ID %d: free %v, pending %v, want it pending", id, g.imageIDs.free, g.imageIDs.pending)
								}
							}
							if !c.nv12 && !slices.Contains(g.imageIDs.free, uvID) {
								t.Fatalf("free IDs = %v, want the chroma ID %d the driver left unused", g.imageIDs.free, uvID)
							}
							d.out = ExternalNV12Out{Width: 320, Height: 240}
							next, err := k.run(g, nil)
							if err != nil {
								t.Fatal(err)
							}
							if slices.Contains(wantDisposing, d.yID) || slices.Contains(wantDisposing, d.uvID) {
								t.Fatalf("the next import took IDs %d, %d, of which the driver still has %v", d.yID, d.uvID, wantDisposing)
							}
							next.Dispose()

							// Once the disposal has reached the driver the IDs are free, and the
							// driver is polled so that it lets go of the surface. The token it
							// retires then is one nothing is registered for.
							flush(t, g)
							for _, id := range wantDisposing {
								if !slices.Contains(g.imageIDs.free, id) {
									t.Fatalf("free IDs = %v after the flush, want %d", g.imageIDs.free, id)
								}
							}
							if token != 0 {
								d.ready = []uint64{token}
							}
							polls := d.polls
							poll(t, g)
							if d.polls == polls {
								t.Fatal("the driver was not polled after the disposal")
							}
							if released.Load() != 0 {
								t.Fatalf("onRelease of a failed import called %d times", released.Load())
							}
						})
					}
				}
			})

			// A driver whose backend has no NV12 import answers "unsupported" for every
			// surface through the _nv12 export. The single-plane export still imports one
			// of one plane, under the same Y ID and token.
			t.Run("unsupported falls back to the single-plane import", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, false)
				d.status, d.errMsg = StatusErrUnsupported, "no NV12 in this backend"
				var released atomic.Int32
				res, err := k.run(g, func() { released.Add(1) })
				if err != nil {
					t.Fatal(err)
				}
				if d.calls != 1 || d.legacyCalls != 1 {
					t.Fatalf("%d _nv12 and %d single-plane calls, want 1 and 1", d.calls, d.legacyCalls)
				}
				if d.legacyID != d.yID || d.legacyToken != d.token || d.token == 0 {
					t.Fatalf("retried as ID %d with token %d, want the Y ID %d and token %d", d.legacyID, d.legacyToken, d.yID, d.token)
				}
				want := graphicsdriver.ExternalImageResult{Image: res.Image, Width: 320, Height: 240}
				if res != want {
					t.Fatalf("result = %+v, want one image of 320x240", res)
				}
				checkExternalPlane(t, "Image", res.Image, d.yID, 320, 240)
				if st := g.externalState(); !st.equal(externalState{tokens: 1}) {
					t.Fatalf("state = %+v, want one token", st)
				}
				if !slices.Contains(g.imageIDs.free, d.uvID) {
					t.Fatalf("free IDs = %v, want the chroma ID %d", g.imageIDs.free, d.uvID)
				}

				res.Image.Dispose()
				flush(t, g)
				d.ready = []uint64{d.token}
				poll(t, g)
				if released.Load() != 1 {
					t.Fatalf("onRelease called %d times, want 1", released.Load())
				}

				// Without a callback the one ID is tracked.
				res, err = k.run(g, nil)
				if err != nil {
					t.Fatal(err)
				}
				if st := g.externalState(); !st.equal(externalState{untracked: []uint32{d.yID}}) || d.legacyToken != 0 {
					t.Fatalf("state = %+v with token %d, want the Y ID %d alone untracked", st, d.legacyToken, d.yID)
				}
				res.Dispose()
			})

			// Where neither export imports the surface, the error is that of the _nv12 one,
			// which takes every surface the other does.
			t.Run("unsupported by both imports", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, false)
				d.status, d.errMsg = StatusErrUnsupported, "this device imports no NV12"
				d.legacyStatus, d.legacyErrMsg = StatusErrUnsupported, "planar surface"
				var released atomic.Int32
				_, err := k.run(g, func() { released.Add(1) })
				if !errors.Is(err, ErrUnsupported) || !errors.Is(err, errors.ErrUnsupported) ||
					!strings.Contains(err.Error(), "this device imports no NV12") || !strings.Contains(err.Error(), k.nv12Op) {
					t.Fatalf("err = %v, want the ErrUnsupported of %s", err, k.nv12Op)
				}
				if d.calls != 1 || d.legacyCalls != 1 {
					t.Fatalf("%d _nv12 and %d single-plane calls, want 1 and 1", d.calls, d.legacyCalls)
				}
				if st := g.externalState(); !st.equal(externalState{}) {
					t.Fatalf("state after a failed import = %+v, want nothing", st)
				}
				yID, uvID := d.yID, d.uvID
				d.status, d.out = StatusOK, ExternalNV12Out{Width: 320, Height: 240}
				if _, err := k.run(g, nil); err != nil {
					t.Fatal(err)
				}
				if d.yID != yID || d.uvID != uvID {
					t.Fatalf("the next import got IDs %d, %d, want the %d, %d of the failed one", d.yID, d.uvID, yID, uvID)
				}
				if released.Load() != 0 {
					t.Fatal("onRelease of a failed import called")
				}
			})

			// Any other error of the retry is the one that says what is wrong.
			t.Run("unsupported and then another error", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, false)
				d.status, d.errMsg = StatusErrUnsupported, "no NV12 in this backend"
				d.legacyStatus, d.legacyErrMsg = StatusErrInvalidArgument, "bad stride"
				_, err := k.run(g, func() { t.Error("onRelease of a failed import called") })
				if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "bad stride") || !strings.Contains(err.Error(), k.legacyOp) {
					t.Fatalf("err = %v, want the ErrInvalidArgument of %s", err, k.legacyOp)
				}
				if st := g.externalState(); !st.equal(externalState{}) {
					t.Fatalf("state after a failed import = %+v, want nothing", st)
				}
			})

			// A v0.20 driver has no _nv12 export: the single-plane one imports as before.
			t.Run("v0.20 library", func(t *testing.T) {
				g, d := newNV12Fixture(t, k, true)
				var released atomic.Int32
				res, err := k.run(g, func() { released.Add(1) })
				if err != nil {
					t.Fatal(err)
				}
				if d.calls != 0 || d.legacyCalls != 1 || d.legacyID == 0 || d.legacyToken == 0 {
					t.Fatalf("%d _nv12 and %d single-plane calls (ID %d, token %d)", d.calls, d.legacyCalls, d.legacyID, d.legacyToken)
				}
				want := graphicsdriver.ExternalImageResult{Image: res.Image, Width: 320, Height: 240}
				if res != want {
					t.Fatalf("result = %+v, want one image of 320x240", res)
				}
				checkExternalPlane(t, "Image", res.Image, d.legacyID, 320, 240)
				if len(g.imageIDs.free) != 0 || g.imageIDs.next != 1 {
					t.Fatalf("IDs: next %d, free %v, want the one ID of the import taken", g.imageIDs.next, g.imageIDs.free)
				}

				d.legacyStatus, d.legacyErrMsg = StatusErrUnsupported, "planar surface"
				if _, err := k.run(g, nil); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "planar surface") {
					t.Fatalf("err = %v, want the ErrUnsupported of the single-plane import", err)
				}
				if st := g.externalState(); !st.equal(externalState{tokens: 1}) {
					t.Fatalf("state = %+v, want the token of the first import alone", st)
				}
			})
		})
	}
}

// The constants of the ABI are those of graphicsdriver, which the driver converts between
// without a table.
func TestExternalNV12ResultValues(t *testing.T) {
	for _, c := range []struct {
		name      string
		abi, core uint32
	}{
		{"yuvMatrixDefault", yuvMatrixDefault, uint32(graphicsdriver.YUVMatrixDefault)},
		{"yuvMatrixBT601", yuvMatrixBT601, uint32(graphicsdriver.YUVMatrixBT601)},
		{"yuvMatrixBT709", yuvMatrixBT709, uint32(graphicsdriver.YUVMatrixBT709)},
		{"yuvMatrixBT2020", yuvMatrixBT2020, uint32(graphicsdriver.YUVMatrixBT2020)},
		{"yuvRangeDefault", yuvRangeDefault, uint32(graphicsdriver.YUVRangeDefault)},
		{"yuvRangeLimited", yuvRangeLimited, uint32(graphicsdriver.YUVRangeLimited)},
		{"yuvRangeFull", yuvRangeFull, uint32(graphicsdriver.YUVRangeFull)},
		{"drmFormatNV12", drmFormatNV12, graphicsdriver.DRMFormatNV12},
	} {
		if c.abi != c.core {
			t.Errorf("%s = %#x, and graphicsdriver has %#x", c.name, c.abi, c.core)
		}
	}

	// Every matrix and range the ABI has passes through an import as itself.
	g, d := newNV12Fixture(t, nv12Kinds[0], false)
	for m := yuvMatrixDefault; m <= yuvMatrixBT2020; m++ {
		for r := yuvRangeDefault; r <= yuvRangeFull; r++ {
			d.out = ExternalNV12Out{Width: 4, Height: 4, UVWidth: 2, UVHeight: 2, YUVMatrix: m, YUVRange: r}
			res, err := nv12Kinds[0].run(g, nil)
			if err != nil {
				t.Fatalf("matrix %d, range %d: %v", m, r, err)
			}
			if uint32(res.YUVMatrix) != m || uint32(res.YUVRange) != r {
				t.Errorf("matrix %d, range %d came out as %d, %d", m, r, res.YUVMatrix, res.YUVRange)
			}
			if graphicsdriver.ValidateYUVOptions(res.YUVMatrix, res.YUVRange) != nil {
				t.Errorf("matrix %d, range %d is not one graphicsdriver has", m, r)
			}
			res.Dispose()
		}
	}
}

// A DMA-BUF descriptor carries both expected dimensions and whether the buffer is NV12;
// a driver returning StatusOK with mismatched dimensions or plane kind is rejected through
// the bogus-output disposal path.
func TestExternalDMABufNV12OutputMismatch(t *testing.T) {
	dmabufKind := nv12Kinds[2]
	cases := []struct {
		name         string
		desc         graphicsdriver.DMABufDesc
		out          ExternalNV12Out
		wantChromaID bool
	}{
		{
			name:         "single plane wrong dimensions",
			desc:         nv12TestDMABufDesc,
			out:          ExternalNV12Out{Width: 17, Height: 9},
			wantChromaID: false,
		},
		{
			name:         "single plane returns NV12",
			desc:         nv12TestDMABufDesc,
			out:          ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 120},
			wantChromaID: true,
		},
		{
			name:         "NV12 returns single plane",
			desc:         nv12TestDMABufNV12Desc,
			out:          ExternalNV12Out{Width: 320, Height: 240},
			wantChromaID: false,
		},
		{
			name:         "NV12 wrong dimensions",
			desc:         nv12TestDMABufNV12Desc,
			out:          ExternalNV12Out{Width: 160, Height: 120, UVWidth: 80, UVHeight: 60},
			wantChromaID: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, d := newNV12Fixture(t, dmabufKind, false)
			d.out = c.out
			var released atomic.Int32
			res, err := g.NewExternalDMABufImage(c.desc, func() { released.Add(1) })
			if !errors.Is(err, ErrInternal) {
				t.Fatalf("err = %v, want ErrInternal", err)
			}
			if res != (graphicsdriver.ExternalImageResult{}) {
				t.Fatalf("res = %+v, want zero", res)
			}
			wantDisposing := []uint32{d.yID}
			if c.wantChromaID {
				wantDisposing = append(wantDisposing, d.uvID)
			}
			if st := g.externalState(); !st.equal(externalState{disposing: wantDisposing}) {
				t.Fatalf("state = %+v, want disposing %v", st, wantDisposing)
			}
			if released.Load() != 0 {
				t.Fatalf("onRelease called %d times, want 0", released.Load())
			}
		})
	}
}
