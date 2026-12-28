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
	"image"
	"slices"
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
			if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0x1234}, nil); !errors.Is(err, errors.ErrUnsupported) || !errors.Is(err, ErrUnsupported) {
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
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0x1234}, nil); !errors.Is(err, ErrClosed) {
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
			if _, _, _, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}, nil); !errors.Is(err, errors.ErrUnsupported) || !errors.Is(err, ErrUnsupported) {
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
	if _, _, _, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x1234}, nil); !errors.Is(err, ErrClosed) {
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
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{}, func() {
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
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0xDEAD, Opaque: true}, func() {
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
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0xBEEF}, func() {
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
	img1, w, h, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{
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
	img2, w2, h2, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{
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
		im, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0xCAFE1000}, func() {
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
	if _, _, _, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{}, func() {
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
	if _, _, _, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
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
	if _, _, _, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{Handle: 0x3333}, func() {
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
	img1, w, h, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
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
	img2, _, _, err := g.NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc{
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
	img, w, h, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0x5555}, nil)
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
