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
	"image/color"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func TestLibraryOptionalPhase4And5Symbols(t *testing.T) {
	origOpen, origLookup, origClose, origVersion := openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn
	defer func() {
		openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn = origOpen, origLookup, origClose, origVersion
	}()
	openLibraryHandleFn = func(path string) (string, uintptr, error) { return path, 0xD00D, nil }
	callABIVersionFn = func(uintptr) uint32 { return DriverABIVersion }
	closeLibraryFn = func(uintptr) {}

	dcompNames := []string{
		"ggfx_surface_dcomp_device",
		"ggfx_surface_dcomp_create_underlay_visual",
		"ggfx_surface_dcomp_set_underlay_visual_bounds",
		"ggfx_surface_dcomp_remove_underlay_visual",
		"ggfx_surface_dcomp_commit",
	}

	// Missing any single DComp symbol disables the whole group (all-or-nothing).
	for _, missing := range dcompNames {
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if name == missing {
				return 0, errors.New("missing: " + name)
			}
			return 0x1000, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/fake.so")
		if err != nil {
			t.Fatalf("missing %s: openAndVerifyLibrary failed: %v", missing, err)
		}
		if lib.fnSurfaceDCompDevice != 0 || lib.fnSurfaceDCompCreateUnderlayVisual != 0 ||
			lib.fnSurfaceDCompSetUnderlayVisualBounds != 0 || lib.fnSurfaceDCompRemoveUnderlayVisual != 0 ||
			lib.fnSurfaceDCompCommit != 0 {
			t.Fatalf("missing %s: DComp symbols partially resolved", missing)
		}
	}

	// The background export is not one of that group. A library without it, as v0.21.0 is, keeps
	// all five, and a group that is missing one does not take it away either.
	const bgName = "ggfx_surface_dcomp_set_underlay_visual_background"
	for _, missing := range append([]string{bgName}, dcompNames...) {
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if name == missing {
				return 0, errors.New("missing: " + name)
			}
			return 0x1800, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/fake.so")
		if err != nil {
			t.Fatalf("missing %s: openAndVerifyLibrary failed: %v", missing, err)
		}
		group := lib.fnSurfaceDCompDevice != 0 && lib.fnSurfaceDCompCreateUnderlayVisual != 0 &&
			lib.fnSurfaceDCompSetUnderlayVisualBounds != 0 && lib.fnSurfaceDCompRemoveUnderlayVisual != 0 &&
			lib.fnSurfaceDCompCommit != 0
		bg := lib.fnSurfaceDCompSetUnderlayVisualBackground != 0
		if wantGroup, wantBG := missing == bgName, missing != bgName; group != wantGroup || bg != wantBG {
			t.Fatalf("missing %s: DComp group resolved = %t, background resolved = %t, want %t, %t",
				missing, group, bg, wantGroup, wantBG)
		}
	}

	// Missing ggfx_image_import_dmabuf leaves ggfx_image_retire_poll and ggfx_vulkan_drm_info
	// resolved (so Metal/DX12 builds without DMA-BUF symbols still poll external retirements),
	// whereas missing ggfx_image_retire_poll disables all external import bundles.
	lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
		if name == "ggfx_image_import_dmabuf" {
			return 0, errors.New("missing: " + name)
		}
		return 0x2000, nil
	}
	libNoDMABuf, err := openAndVerifyLibrary("/nonexistent/fake.so")
	if err != nil {
		t.Fatalf("missing ggfx_image_import_dmabuf: openAndVerifyLibrary failed: %v", err)
	}
	if libNoDMABuf.fnImageImportDMABuf != 0 {
		t.Fatal("missing ggfx_image_import_dmabuf: fnImageImportDMABuf should be 0")
	}
	if libNoDMABuf.fnImageRetirePoll == 0 {
		t.Fatal("missing ggfx_image_import_dmabuf: fnImageRetirePoll should still resolve independently")
	}
	if libNoDMABuf.fnVulkanDRMInfo == 0 {
		t.Fatal("missing ggfx_image_import_dmabuf: ggfx_vulkan_drm_info should still resolve")
	}

	lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
		if name == "ggfx_image_retire_poll" {
			return 0, errors.New("missing: " + name)
		}
		return 0x2000, nil
	}
	libNoRetire, err := openAndVerifyLibrary("/nonexistent/fake.so")
	if err != nil {
		t.Fatalf("missing ggfx_image_retire_poll: openAndVerifyLibrary failed: %v", err)
	}
	if libNoRetire.fnImageImportDMABuf != 0 || libNoRetire.fnImageRetirePoll != 0 ||
		libNoRetire.fnMetalExternalInfo != 0 || libNoRetire.fnImageImportIOSurface != 0 ||
		libNoRetire.fnDX12ExternalInfo != 0 || libNoRetire.fnImageImportD3DTexture != 0 {
		t.Fatal("missing ggfx_image_retire_poll: external import bundles should be disabled")
	}
	if libNoRetire.fnVulkanDRMInfo == 0 {
		t.Fatal("missing ggfx_image_retire_poll: ggfx_vulkan_drm_info should still resolve")
	}

	// All symbols present resolves everything cleanly.
	lookupLibrarySymbolFn = func(_ uintptr, _ string) (uintptr, error) { return 0x3000, nil }
	lib, err := openAndVerifyLibrary("/nonexistent/fake.so")
	if err != nil {
		t.Fatalf("all present: openAndVerifyLibrary failed: %v", err)
	}
	if lib.fnSurfaceDCompDevice == 0 || lib.fnSurfaceDCompCommit == 0 ||
		lib.fnVulkanDRMInfo == 0 || lib.fnImageImportDMABuf == 0 || lib.fnImageRetirePoll == 0 {
		t.Fatal("expected all Phase 4 & 5 optional symbols to resolve")
	}
	if lib.fnSurfaceDCompSetUnderlayVisualBackground == 0 {
		t.Fatal("expected ggfx_surface_dcomp_set_underlay_visual_background to resolve")
	}
	if lib.fnVulkanDRMNV12Info == 0 || lib.fnImageImportDMABufNV12 == 0 {
		t.Fatal("expected the NV12 DMA-BUF symbols to resolve")
	}

	// The NV12 modifier query resolves by itself, as ggfx_vulkan_drm_info does, and the NV12
	// import with the single-plane import alone.
	if libNoDMABuf.fnVulkanDRMNV12Info == 0 || libNoDMABuf.fnImageImportDMABufNV12 != 0 {
		t.Fatalf("missing ggfx_image_import_dmabuf: NV12 info %#x and import %#x, want the info alone",
			libNoDMABuf.fnVulkanDRMNV12Info, libNoDMABuf.fnImageImportDMABufNV12)
	}
	if libNoRetire.fnVulkanDRMNV12Info == 0 || libNoRetire.fnImageImportDMABufNV12 != 0 {
		t.Fatalf("missing ggfx_image_retire_poll: NV12 info %#x and import %#x, want the info alone",
			libNoRetire.fnVulkanDRMNV12Info, libNoRetire.fnImageImportDMABufNV12)
	}
}

func TestSurfaceUnderlayAndDCompWiring(t *testing.T) {
	// Unsupported fallback when DComp symbols are absent.
	gNoSym := &Graphics{
		lib:  &library{},
		dev:  0x1,
		caps: DriverCaps{Backend: BackendDX12},
	}
	sNoSym := &Surface{g: gNoSym, id: 7}
	if got := sNoSym.DCompDevice(); got != 0 {
		t.Fatalf("DCompDevice without symbols = %#x, want 0", got)
	}
	if _, err := sNoSym.CreateUnderlayVisual(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("CreateUnderlayVisual without symbols = %v, want ErrUnsupported", err)
	}
	if err := sNoSym.SetUnderlayVisualBounds(0x10, image.Rect(0, 0, 10, 10), image.Rect(0, 0, 10, 10), true); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SetUnderlayVisualBounds without symbols = %v, want ErrUnsupported", err)
	}
	if err := sNoSym.SetUnderlayVisualBackground(0x10, color.Black); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SetUnderlayVisualBackground without symbols = %v, want ErrUnsupported", err)
	}
	sNoSym.RemoveUnderlayVisual(0x10) // must not panic
	if err := sNoSym.CommitDComp(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("CommitDComp without symbols = %v, want ErrUnsupported", err)
	}

	// Verify DX12 SupportsUnderlay does not require a main-thread runner, whereas Metal does,
	// and SyncNextPresent needs a runner, ggfx_finish_sync_present and ggfx_surface_try_sync_present
	// on DX12.
	fnSupportsUnderlay := purego.NewCallback(func(dev, surface uintptr) uintptr {
		if dev == 0xAA && surface == 7 {
			return 1
		}
		return 0
	})
	fnDCompDev := purego.NewCallback(func(dev, surface uintptr) uintptr {
		if dev == 0xAA && surface == 7 {
			return 0xCAFEBABE
		}
		return 0
	})
	var createdSurface uintptr
	fnCreateVis := purego.NewCallback(func(dev, surface uintptr, outVisPtr *uintptr, errBuf *byte, errCap uintptr) uintptr {
		createdSurface = surface
		*outVisPtr = 0xDEADBEEF
		return uintptr(StatusOK)
	})
	var removedVis uintptr
	fnRemoveVis := purego.NewCallback(func(dev, surface, vis uintptr) uintptr {
		removedVis = vis
		return 0
	})
	var committed bool
	fnCommit := purego.NewCallback(func(dev, surface, errBuf, errCap uintptr) uintptr {
		committed = (dev == 0xAA && surface == 7)
		return uintptr(StatusOK)
	})

	lib := &library{
		fnSurfaceSupportsUnderlay:          fnSupportsUnderlay,
		fnSurfaceDCompDevice:               fnDCompDev,
		fnSurfaceDCompCreateUnderlayVisual: fnCreateVis,
		fnSurfaceDCompRemoveUnderlayVisual: fnRemoveVis,
		fnSurfaceDCompCommit:               fnCommit,
	}

	gMetal := &Graphics{lib: lib, dev: 0xAA, caps: DriverCaps{Backend: BackendMetal}}
	sMetal := &Surface{g: gMetal, id: 7}
	if sMetal.SupportsUnderlay() {
		t.Fatal("Metal SupportsUnderlay without mainThreadRunner = true, want false")
	}
	gMetal.runOnMainThread = func(f func()) { f() }
	if sMetal.SupportsUnderlay() {
		t.Fatal("Metal SupportsUnderlay without fnPresentNextOnMainThread = true, want false")
	}
	libWithPresent := *lib
	libWithPresent.fnPresentNextOnMainThread = 0x1
	gMetal.lib = &libWithPresent
	if !sMetal.SupportsUnderlay() {
		t.Fatal("Metal SupportsUnderlay with mainThreadRunner and fnPresentNextOnMainThread = false, want true")
	}

	gDX := &Graphics{lib: lib, dev: 0xAA, caps: DriverCaps{Backend: BackendDX12}}
	sDX := &Surface{g: gDX, id: 7}
	if !sDX.SupportsUnderlay() {
		t.Fatal("DX12 SupportsUnderlay without mainThreadRunner = false, want true")
	}
	libWithTry := *lib
	libWithTry.fnSurfaceTrySyncPresent = purego.NewCallback(func(dev, surface uintptr) uintptr { return 1 })
	libWithFinish := libWithTry
	libWithFinish.fnFinishSyncPresent = 0x1
	gDX.lib = &libWithFinish
	if sDX.SyncNextPresent(func() {}) {
		t.Fatal("DX12 SyncNextPresent without mainThreadRunner = true, want false")
	}
	gDX.runOnMainThread = func(f func()) { f() }
	gDX.lib = &libWithTry
	if sDX.SyncNextPresent(func() {}) {
		t.Fatal("DX12 SyncNextPresent without ggfx_finish_sync_present = true, want false")
	}
	libWithoutTry := libWithFinish
	libWithoutTry.fnSurfaceTrySyncPresent = 0
	gDX.lib = &libWithoutTry
	if sDX.SyncNextPresent(func() {}) || len(gDX.takeAllSyncHooksOrdered()) != 0 {
		t.Fatal("DX12 SyncNextPresent without ggfx_surface_try_sync_present accepted the hook")
	}
	gDX.lib = &libWithFinish
	if (&Surface{g: gDX, id: 8}).SyncNextPresent(func() {}) {
		t.Fatal("SyncNextPresent on a surface without DirectComposition = true, want false")
	}
	if !sDX.SyncNextPresent(func() {}) {
		t.Fatal("DX12 SyncNextPresent = false, want true")
	}
	if got := sDX.DCompDevice(); got != 0xCAFEBABE {
		t.Fatalf("DCompDevice = %#x, want 0xCAFEBABE", got)
	}
	vis, err := sDX.CreateUnderlayVisual()
	if err != nil || vis != 0xDEADBEEF || createdSurface != 7 {
		t.Fatalf("CreateUnderlayVisual = (%#x, %v, surface=%d), want (0xDEADBEEF, nil, 7)", vis, err, createdSurface)
	}
	sDX.RemoveUnderlayVisual(vis)
	if removedVis != 0xDEADBEEF {
		t.Fatalf("RemoveUnderlayVisual received %#x, want 0xDEADBEEF", removedVis)
	}
	if err := sDX.CommitDComp(); err != nil || !committed {
		t.Fatalf("CommitDComp = (%v, committed=%v), want (nil, true)", err, committed)
	}

	// That library has the five exports of v0.21.0 and no background: they work as before, and
	// only the background is unsupported, for a color and for its removal alike.
	if gDX.lib.fnSurfaceDCompSetUnderlayVisualBackground != 0 {
		t.Fatal("the library under test has a background export")
	}
	for _, c := range []color.Color{color.Black, nil} {
		if err := sDX.SetUnderlayVisualBackground(vis, c); !errors.Is(err, errors.ErrUnsupported) || !errors.Is(err, ErrUnsupported) {
			t.Fatalf("SetUnderlayVisualBackground(%v) without its export = %v, want ErrUnsupported", c, err)
		}
	}
	if got := sDX.DCompDevice(); got != 0xCAFEBABE {
		t.Fatalf("DCompDevice after an unsupported background = %#x, want 0xCAFEBABE", got)
	}

	// Disposed surface fails closed cleanly.
	sDX.disposed.Store(true)
	if sDX.DCompDevice() != 0 {
		t.Fatal("disposed surface DCompDevice != 0")
	}
	if _, err := sDX.CreateUnderlayVisual(); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("disposed surface CreateUnderlayVisual = %v, want ErrUnknownHandle", err)
	}
	if err := sDX.CommitDComp(); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("disposed surface CommitDComp = %v, want ErrUnknownHandle", err)
	}
}

// outOfRangeColor is a color whose RGBA breaks the contract of color.Color: its components are
// above 0xffff.
type outOfRangeColor struct{}

func (outOfRangeColor) RGBA() (r, g, b, a uint32) {
	return 0xffff_ffff, 0x0123_4567, 0x8000_ab00, 0xffff_ffff
}

func TestUnderlayBackgroundRGB(t *testing.T) {
	for _, tc := range []struct {
		name     string
		c        color.Color
		hasColor bool
		rgb      uint32
	}{
		{"nil", nil, false, 0},
		// Black is a color, not the lack of one.
		{"black", color.Black, true, 0x000000},
		{"white", color.White, true, 0xffffff},
		{"opaque RGBA", color.RGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xff}, true, 0x123456},
		{"opaque NRGBA", color.NRGBA{R: 0xfe, G: 0x01, B: 0x80, A: 0xff}, true, 0xfe0180},
		{"opaque RGBA64", color.RGBA64{R: 0x12ff, G: 0x3400, B: 0x56ab, A: 0xffff}, true, 0x123456},
		{"gray", color.Gray{Y: 0x7f}, true, 0x7f7f7f},
		// Translucent colors are premultiplied: they are what they look like over opaque black.
		{"translucent NRGBA", color.NRGBA{R: 0xff, G: 0x80, B: 0x00, A: 0x80}, true, 0x804000},
		{"premultiplied RGBA", color.RGBA{R: 0x40, G: 0x20, B: 0x10, A: 0x40}, true, 0x402010},
		{"transparent", color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0}, true, 0x000000},
		{"transparent RGBA", color.Transparent, true, 0x000000},
		// Whatever RGBA returns, no bit above the three bytes is set: the driver rejects those.
		{"out of range", outOfRangeColor{}, true, 0xff45ab},
	} {
		hasColor, rgb := underlayBackgroundRGB(tc.c)
		if hasColor != tc.hasColor || rgb != tc.rgb {
			t.Errorf("%s: underlayBackgroundRGB = (%t, %#08x), want (%t, %#08x)", tc.name, hasColor, rgb, tc.hasColor, tc.rgb)
		}
		if rgb&0xff00_0000 != 0 {
			t.Errorf("%s: rgb %#x has bits above 0x00RRGGBB", tc.name, rgb)
		}
	}
}

func TestSurfaceUnderlayVisualBackground(t *testing.T) {
	type call struct {
		dev, surface, visual, hasColor, rgb, errCap uintptr
	}
	var calls []call
	var failWith int32
	fnBackground := purego.NewCallback(func(dev, surface, visual, hasColor, rgb uintptr, errBuf *byte, errCap uintptr) uintptr {
		calls = append(calls, call{dev, surface, visual, hasColor, rgb, errCap})
		if failWith != StatusOK {
			copy(unsafe.Slice(errBuf, errCap), "directx: no such visual\x00")
		}
		return uintptr(uint32(failWith))
	})
	g := &Graphics{
		lib:  &library{fnSurfaceDCompSetUnderlayVisualBackground: fnBackground},
		dev:  0xAA,
		caps: DriverCaps{Backend: BackendDX12},
	}
	s := &Surface{g: g, id: 7}
	const vis = 0xDEADBEE1 // odd: it is passed through as an address, never as a Go pointer

	// What the driver gets for each kind of color.
	for _, tc := range []struct {
		name          string
		c             color.Color
		hasColor, rgb uintptr
	}{
		{"nil", nil, 0, 0},
		{"black", color.Black, 1, 0x000000},
		{"opaque", color.RGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xff}, 1, 0x123456},
		{"translucent NRGBA", color.NRGBA{R: 0xff, G: 0x80, B: 0x00, A: 0x80}, 1, 0x804000},
		{"out of range", outOfRangeColor{}, 1, 0xff45ab},
	} {
		calls = nil
		if err := s.SetUnderlayVisualBackground(vis, tc.c); err != nil {
			t.Fatalf("%s: SetUnderlayVisualBackground = %v", tc.name, err)
		}
		want := call{dev: 0xAA, surface: 7, visual: vis, hasColor: tc.hasColor, rgb: tc.rgb, errCap: 256}
		if len(calls) != 1 || calls[0] != want {
			t.Fatalf("%s: the driver got %+v, want one call %+v", tc.name, calls, want)
		}
	}

	// The driver's status and message are the error.
	failWith = StatusErrInvalidArgument
	err := s.SetUnderlayVisualBackground(vis, color.White)
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "directx: no such visual") ||
		!strings.Contains(err.Error(), "surface_dcomp_set_underlay_visual_background") {
		t.Fatalf("failed SetUnderlayVisualBackground = %v, want ErrInvalidArgument with the driver's message", err)
	}
	failWith = StatusErrUnsupported
	if err := s.SetUnderlayVisualBackground(vis, nil); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SetUnderlayVisualBackground on a backend without DirectComposition = %v, want ErrUnsupported", err)
	}
	failWith = StatusErrDeviceLost
	if err := s.SetUnderlayVisualBackground(vis, color.White); !deviceLost(err) {
		t.Fatalf("SetUnderlayVisualBackground on a lost device = %v, want a device loss", err)
	}
	failWith = StatusOK

	// A zero visual never reaches the driver, with or without a color.
	calls = nil
	for _, c := range []color.Color{color.White, nil} {
		if err := s.SetUnderlayVisualBackground(0, c); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("SetUnderlayVisualBackground(0, %v) = %v, want ErrInvalidArgument", c, err)
		}
	}

	// It takes neither the lock of the shared error buffer, which a present on the main thread and
	// the other DirectComposition calls hold, nor asks the color under the device lock.
	g.mainErrMu.Lock()
	done := make(chan error, 1)
	go func() { done <- s.SetUnderlayVisualBackground(vis, lockProbeColor{t: t, g: g}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SetUnderlayVisualBackground with mainErrMu held = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SetUnderlayVisualBackground waits for mainErrMu")
	}
	g.mainErrMu.Unlock()
	if len(calls) != 1 || calls[0].rgb != 0x010203 {
		t.Fatalf("the driver got %+v, want one call with rgb 0x010203", calls)
	}

	// A closed device and a disposed surface fail before the driver is called; the surface first.
	calls = nil
	g.closed.Store(true)
	if err := s.SetUnderlayVisualBackground(vis, color.White); !errors.Is(err, ErrClosed) {
		t.Fatalf("SetUnderlayVisualBackground after Close = %v, want ErrClosed", err)
	}
	if err := s.SetUnderlayVisualBackground(vis, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("SetUnderlayVisualBackground(nil) after Close = %v, want ErrClosed", err)
	}
	g.closed.Store(false)
	g.dev = 0
	if err := s.SetUnderlayVisualBackground(vis, color.White); !errors.Is(err, ErrClosed) {
		t.Fatalf("SetUnderlayVisualBackground without a device = %v, want ErrClosed", err)
	}
	g.dev = 0xAA
	s.disposed.Store(true)
	for _, v := range []uintptr{vis, 0} {
		if err := s.SetUnderlayVisualBackground(v, color.White); !errors.Is(err, ErrUnknownHandle) {
			t.Fatalf("disposed surface SetUnderlayVisualBackground(%#x) = %v, want ErrUnknownHandle", v, err)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("the driver was called %d times for a closed device or a disposed surface", len(calls))
	}
}

// lockProbeColor is a color whose RGBA fails the test if it runs under the device lock.
type lockProbeColor struct {
	t *testing.T
	g *Graphics
}

func (c lockProbeColor) RGBA() (r, g, b, a uint32) {
	if !c.g.devMu.TryLock() {
		c.t.Error("c.RGBA ran with the device lock held")
	} else {
		c.g.devMu.Unlock()
	}
	return 0x0101, 0x0202, 0x0303, 0xffff
}

// TestUnderlayVisualBackgroundRealDriver calls ggfx_surface_dcomp_set_underlay_visual_background
// in the real driver on every backend, for its seven arguments to arrive where the driver reads
// them. The driver checks them before it looks at the backend: a null visual and a color with bits
// above 0x00RRGGBB are invalid everywhere, with the driver's message written through err_buf.
func TestUnderlayVisualBackgroundRealDriver(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() { _ = g.Close() }()
	if g.lib.fnSurfaceDCompSetUnderlayVisualBackground == 0 {
		t.Skip("driver does not export ggfx_surface_dcomp_set_underlay_visual_background")
	}
	call := func(surface uint64, visual uintptr, hasColor bool, rgb uint32) error {
		var errBuf [256]byte
		st := g.lib.surfaceDCompSetUnderlayVisualBackground(g.dev, surface, visual, hasColor, rgb, &errBuf[0], uintptr(len(errBuf)))
		return statusToError("surface_dcomp_set_underlay_visual_background", st, errBuf[:])
	}
	for _, tc := range []struct {
		name     string
		surface  uint64
		visual   uintptr
		hasColor bool
		rgb      uint32
		message  string
	}{
		{"zero surface", 0, 0x11, true, 0x112233, "surface_handle is 0"},
		{"null visual", 1, 0, true, 0x112233, "visual is null"},
		{"high bits", 1, 0x11, true, 0x0100_0000, "0x01000000"},
	} {
		err := call(tc.surface, tc.visual, tc.hasColor, tc.rgb)
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: %v, want ErrInvalidArgument with %q", tc.name, err, tc.message)
		}
	}
	if g.Caps().Backend == BackendDX12 {
		return // there the visual is looked up, which is the backend's own test
	}
	// Elsewhere there is no DirectComposition; without a color, rgb's high bits do not matter.
	for _, rgb := range []uint32{0x112233, 0xff00_0000} {
		hasColor := rgb == 0x112233
		if err := call(1, 0x11, hasColor, rgb); !errors.Is(err, ErrUnsupported) {
			t.Errorf("hasColor %t, rgb %#x on %v: %v, want ErrUnsupported", hasColor, rgb, g.Caps().Backend, err)
		}
	}
	s := &Surface{g: g, id: 1}
	if err := s.SetUnderlayVisualBackground(0x11, color.NRGBA{R: 0xff, A: 0x80}); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("SetUnderlayVisualBackground on %v = %v, want ErrUnsupported", g.Caps().Backend, err)
	}
}

func TestVulkanDRMInfoQuery(t *testing.T) {
	// Missing symbol or closed device returns Available == false.
	gEmpty := &Graphics{lib: &library{}, dev: 0x1}
	if info := gEmpty.QueryVulkanDRMInfo(); info.Available {
		t.Fatalf("QueryVulkanDRMInfo without symbol = %+v, want Available=false", info)
	}

	nativeMods := []VulkanDRMModifier{
		{FourCC: graphicsdriver.DRMFormatARGB8888, Modifier: 0},
		{FourCC: graphicsdriver.DRMFormatARGB8888, Modifier: 0x0100000000000001},
		{FourCC: graphicsdriver.DRMFormatXRGB8888, Modifier: 0},
	}
	var calls int
	fnDRMInfo := purego.NewCallback(func(dev uintptr, info *VulkanDRMInfo, outMods *VulkanDRMModifier, modCap uintptr, errBuf *byte, errCap uintptr) uintptr {
		calls++
		info.Available = 1
		info.HasRender = 1
		info.RenderMajor = 226
		info.RenderMinor = 128
		info.ModifierCount = uint32(len(nativeMods))
		if outMods != nil && modCap > 0 {
			dst := unsafe.Slice(outMods, modCap)
			copy(dst, nativeMods)
		}
		return uintptr(StatusOK)
	})

	g := &Graphics{
		lib: &library{fnVulkanDRMInfo: fnDRMInfo},
		dev: 0xBB,
	}
	got := g.QueryVulkanDRMInfo()
	if calls != 2 {
		t.Fatalf("expected two-pass DRM query (count + fill), got %d calls", calls)
	}
	if !got.Available || got.RenderMajor != 226 || got.RenderMinor != 128 || got.RenderNode != "/dev/dri/renderD128" {
		t.Fatalf("unexpected DRM info: %+v", got)
	}
	wantFormats := []uint32{graphicsdriver.DRMFormatARGB8888, graphicsdriver.DRMFormatXRGB8888}
	if !slices.Equal(got.Formats, wantFormats) {
		t.Fatalf("Formats = %v, want %v", got.Formats, wantFormats)
	}
	if !slices.Equal(got.Modifiers[graphicsdriver.DRMFormatARGB8888], []uint64{0, 0x0100000000000001}) {
		t.Fatalf("ARGB8888 modifiers = %v", got.Modifiers[graphicsdriver.DRMFormatARGB8888])
	}
	if !slices.Equal(got.Modifiers[graphicsdriver.DRMFormatXRGB8888], []uint64{0}) {
		t.Fatalf("XRGB8888 modifiers = %v", got.Modifiers[graphicsdriver.DRMFormatXRGB8888])
	}
}

// NV12 has a query of its own, which a v0.20 driver lacks and a backend may not answer. It adds
// the format where the driver can import it, and never makes QueryVulkanDRMInfo fail.
func TestVulkanDRMNV12InfoQuery(t *testing.T) {
	const (
		argb = graphicsdriver.DRMFormatARGB8888
		xrgb = graphicsdriver.DRMFormatXRGB8888
		nv12 = graphicsdriver.DRMFormatNV12
		tile = uint64(0x0100000000000002)
	)
	rgbMods := []VulkanDRMModifier{{FourCC: argb, Modifier: 0}, {FourCC: argb, Modifier: tile}, {FourCC: xrgb, Modifier: 0}}
	rgbFormats := []uint32{argb, xrgb}

	type nv12Call struct {
		status int32
		total  uint32   // *out_count on StatusOK
		mods   []uint64 // written to out_mods, as many as fit
	}
	for _, c := range []struct {
		name       string
		noInfo     bool // the driver has no ggfx_vulkan_drm_nv12_info
		noImport   bool // the driver has no ggfx_image_import_dmabuf_nv12
		legacy     []VulkanDRMModifier
		calls      []nv12Call // the answers of the NV12 query, the last one repeated
		wantCalls  int
		wantNV12   []uint64 // nil if NV12 is left out
		wantLegacy []uint32
	}{
		{name: "v0.20 library", noInfo: true, noImport: true, legacy: rgbMods, wantLegacy: rgbFormats},
		{name: "info without import", noImport: true, legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 2, []uint64{0, tile}}}, wantLegacy: rgbFormats},
		{name: "import without info", noInfo: true, legacy: rgbMods, wantLegacy: rgbFormats},
		{name: "modifiers", legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 2, []uint64{0, tile}}}, wantCalls: 2, wantNV12: []uint64{0, tile}, wantLegacy: rgbFormats},
		{name: "one modifier", legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 1, []uint64{tile}}}, wantCalls: 2, wantNV12: []uint64{tile}, wantLegacy: rgbFormats},
		{name: "unsupported", legacy: rgbMods,
			calls: []nv12Call{{status: StatusErrUnsupported}}, wantCalls: 1, wantLegacy: rgbFormats},
		{name: "no modifier", legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 0, nil}}, wantCalls: 1, wantLegacy: rgbFormats},
		{name: "other error", legacy: rgbMods,
			calls: []nv12Call{{status: StatusErrInternal}}, wantCalls: 1, wantLegacy: rgbFormats},
		{name: "error of the second call", legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 2, nil}, {status: StatusErrOutOfMemory}}, wantCalls: 2, wantLegacy: rgbFormats},
		{name: "unsupported at the second call", legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 2, nil}, {status: StatusErrUnsupported}}, wantCalls: 2, wantLegacy: rgbFormats},
		{name: "none left at the second call", legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 2, nil}, {StatusOK, 0, nil}}, wantCalls: 2, wantLegacy: rgbFormats},
		{name: "fewer at the second call", legacy: rgbMods,
			calls: []nv12Call{{StatusOK, 3, nil}, {StatusOK, 1, []uint64{tile}}}, wantCalls: 2, wantNV12: []uint64{tile}, wantLegacy: rgbFormats},
		// The list grew between the two calls: the buffer is grown and filled again.
		{name: "more at the second call", legacy: rgbMods,
			calls:     []nv12Call{{StatusOK, 1, nil}, {StatusOK, 3, []uint64{7}}, {StatusOK, 3, []uint64{0, tile, 9}}},
			wantCalls: 3, wantNV12: []uint64{0, tile, 9}, wantLegacy: rgbFormats},
		// A count that never settles is given up on.
		{name: "ever more", legacy: rgbMods,
			calls:     []nv12Call{{StatusOK, 1, nil}, {StatusOK, 2, nil}, {StatusOK, 3, nil}, {StatusOK, 4, nil}, {StatusOK, 5, nil}},
			wantCalls: 5, wantLegacy: rgbFormats},
		{name: "NV12 alone", legacy: nil,
			calls: []nv12Call{{StatusOK, 1, []uint64{0}}}, wantCalls: 2, wantNV12: []uint64{0}},
		{name: "nothing at all", legacy: nil,
			calls: []nv12Call{{StatusOK, 0, nil}}, wantCalls: 1},
		// ggfx_vulkan_drm_info lists no NV12. If it did, that would not be NV12 to import.
		{name: "listed by the old query of a v0.20 library", noInfo: true, noImport: true,
			legacy: append([]VulkanDRMModifier{{FourCC: nv12, Modifier: 5}}, rgbMods...), wantLegacy: rgbFormats},
		{name: "listed by the old query and unsupported",
			legacy: append(slices.Clone(rgbMods), VulkanDRMModifier{FourCC: nv12, Modifier: 5}),
			calls:  []nv12Call{{status: StatusErrUnsupported}}, wantCalls: 1, wantLegacy: rgbFormats},
		{name: "listed by both queries",
			legacy: append(slices.Clone(rgbMods), VulkanDRMModifier{FourCC: nv12, Modifier: 5}),
			calls:  []nv12Call{{StatusOK, 2, []uint64{0, tile}}}, wantCalls: 2, wantNV12: []uint64{0, tile}, wantLegacy: rgbFormats},
	} {
		t.Run(c.name, func(t *testing.T) {
			var nv12Calls int
			var nilBufferWithCap, firstHadBuffer, countWasSet bool
			lib := &library{
				fnVulkanDRMInfo: purego.NewCallback(func(dev uintptr, info *VulkanDRMInfo, outMods *VulkanDRMModifier, modCap uintptr, errBuf *byte, errCap uintptr) uintptr {
					info.Available = 1
					info.ModifierCount = uint32(len(c.legacy))
					if outMods != nil && modCap > 0 {
						copy(unsafe.Slice(outMods, modCap), c.legacy)
					}
					return uintptr(StatusOK)
				}),
			}
			if !c.noInfo {
				lib.fnVulkanDRMNV12Info = purego.NewCallback(func(dev uintptr, outMods *uint64, modCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
					call := c.calls[min(nv12Calls, len(c.calls)-1)]
					nv12Calls++
					if nv12Calls == 1 && (outMods != nil || modCap != 0) {
						firstHadBuffer = true
					}
					if outMods == nil && modCap != 0 {
						nilBufferWithCap = true
					}
					if *outCount != 0 {
						countWasSet = true
					}
					if call.status != StatusOK {
						writeNativeErrBuf(errBuf, errCap, "no NV12 modifiers")
						return uintptr(call.status)
					}
					if outMods != nil && modCap > 0 {
						copy(unsafe.Slice(outMods, modCap), call.mods)
					}
					*outCount = call.total
					return uintptr(StatusOK)
				})
			}
			if !c.noImport {
				lib.fnImageImportDMABufNV12 = 0x1
			}

			g := &Graphics{lib: lib, dev: 0xBB}
			got := g.QueryVulkanDRMInfo()
			if !got.Available {
				t.Fatalf("QueryVulkanDRMInfo() = %+v, want Available", got)
			}
			if nv12Calls != c.wantCalls {
				t.Errorf("%d calls of the NV12 query, want %d", nv12Calls, c.wantCalls)
			}
			if firstHadBuffer || nilBufferWithCap || countWasSet {
				t.Errorf("NV12 query: first call with a buffer %v, nil buffer with a capacity %v, count not zeroed %v",
					firstHadBuffer, nilBufferWithCap, countWasSet)
			}

			wantFormats := slices.Clone(c.wantLegacy)
			if c.wantNV12 != nil {
				wantFormats = append(wantFormats, nv12)
			}
			if !slices.Equal(got.Formats, wantFormats) {
				t.Errorf("Formats = %#x, want %#x", got.Formats, wantFormats)
			}
			mods, listed := got.Modifiers[nv12]
			if listed != (c.wantNV12 != nil) || !slices.Equal(mods, c.wantNV12) {
				t.Errorf("Modifiers[NV12] = %#x (listed %v), want %#x", mods, listed, c.wantNV12)
			}
			if len(got.Modifiers) != len(wantFormats) {
				t.Errorf("Modifiers has %d formats, want the %d of Formats", len(got.Modifiers), len(wantFormats))
			}
			if len(c.wantLegacy) > 0 {
				if !slices.Equal(got.Modifiers[argb], []uint64{0, tile}) || !slices.Equal(got.Modifiers[xrgb], []uint64{0}) {
					t.Errorf("RGB modifiers = %#x and %#x", got.Modifiers[argb], got.Modifiers[xrgb])
				}
			}
		})
	}

	// Legacy RGBA unavailable (Available=0) does not suppress independent NV12 discovery;
	// render node fields from the successful legacy query are preserved.
	t.Run("legacy unavailable with NV12 split linear", func(t *testing.T) {
		var nv12Calls int
		g := &Graphics{dev: 0xBB, lib: &library{
			fnVulkanDRMInfo: purego.NewCallback(func(dev uintptr, info *VulkanDRMInfo, outMods *VulkanDRMModifier, modCap uintptr, errBuf *byte, errCap uintptr) uintptr {
				info.Available = 0
				info.HasRender = 1
				info.RenderMajor = drmMajor
				info.RenderMinor = 128
				return uintptr(StatusOK)
			}),
			fnVulkanDRMNV12Info: purego.NewCallback(func(dev uintptr, outMods *uint64, modCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
				nv12Calls++
				if outMods != nil && modCap > 0 {
					*outMods = 0
				}
				*outCount = 1
				return uintptr(StatusOK)
			}),
			fnImageImportDMABufNV12: 0x1,
		}}
		got := g.QueryVulkanDRMInfo()
		if !got.Available || nv12Calls != 2 {
			t.Fatalf("QueryVulkanDRMInfo() = %+v after %d NV12 queries, want Available with 2 NV12 queries", got, nv12Calls)
		}
		if got.RenderMajor != drmMajor || got.RenderMinor != 128 || got.RenderNode == "" {
			t.Errorf("render node fields lost: major=%d minor=%d node=%q", got.RenderMajor, got.RenderMinor, got.RenderNode)
		}
		if !slices.Equal(got.Formats, []uint32{nv12}) || !slices.Equal(got.Modifiers[nv12], []uint64{0}) {
			t.Errorf("Formats=%#x Modifiers=%#v, want NV12=[0]", got.Formats, got.Modifiers)
		}
	})

	t.Run("unavailable when both legacy and NV12 are empty", func(t *testing.T) {
		var nv12Calls int
		g := &Graphics{dev: 0xBB, lib: &library{
			fnVulkanDRMInfo: purego.NewCallback(func(dev uintptr, info *VulkanDRMInfo, outMods *VulkanDRMModifier, modCap uintptr, errBuf *byte, errCap uintptr) uintptr {
				info.Available = 0
				return uintptr(StatusOK)
			}),
			fnVulkanDRMNV12Info: purego.NewCallback(func(dev uintptr, outMods *uint64, modCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
				nv12Calls++
				*outCount = 0
				return uintptr(StatusOK)
			}),
			fnImageImportDMABufNV12: 0x1,
		}}
		if got := g.QueryVulkanDRMInfo(); got.Available || len(got.Formats) != 0 || nv12Calls != 1 {
			t.Fatalf("QueryVulkanDRMInfo() = %+v after %d NV12 queries, want unavailable after 1 query", got, nv12Calls)
		}
	})
}

// A DMA-BUF says its format, so the driver knows an NV12 buffer before it asks.
func TestExternalDMABufNV12Import(t *testing.T) {
	kind := nv12Kinds[2]
	nv12Desc := graphicsdriver.DMABufDesc{
		Width: 320, Height: 240, FourCC: graphicsdriver.DRMFormatNV12, SyncFileFD: -1,
		Planes: []graphicsdriver.DMABufPlane{{FD: 11, Stride: 320}, {FD: 11, Stride: 320, Offset: 320 * 240}},
	}

	// A v0.20 driver has no import for it, and is not asked.
	t.Run("v0.20 library", func(t *testing.T) {
		g, d := newNV12Fixture(t, kind, true)
		res, err := g.NewExternalDMABufImage(nv12Desc, func() { t.Error("onRelease of a failed import called") })
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("err = %v, want ErrUnsupported", err)
		}
		if res != (graphicsdriver.ExternalImageResult{}) || d.calls != 0 || d.legacyCalls != 0 {
			t.Fatalf("result %+v after %d _nv12 and %d single-plane calls, want nothing and none", res, d.calls, d.legacyCalls)
		}
		if st := g.externalState(); !st.equal(externalState{}) || g.imageIDs.next != 0 {
			t.Fatalf("state = %+v with %d IDs taken, want nothing", st, g.imageIDs.next)
		}
		// An invalid NV12 buffer is an invalid argument all the same.
		odd := nv12Desc
		odd.Width = 321
		if _, err := g.NewExternalDMABufImage(odd, nil); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("err of an odd width = %v, want ErrInvalidArgument", err)
		}
	})

	t.Run("NV12", func(t *testing.T) {
		g, d := newNV12Fixture(t, kind, false)
		d.out = ExternalNV12Out{Width: 320, Height: 240, UVWidth: 160, UVHeight: 120}
		res, err := g.NewExternalDMABufImage(nv12Desc, nil)
		if err != nil {
			t.Fatal(err)
		}
		if d.fourCC != graphicsdriver.DRMFormatNV12 || d.calls != 1 || d.legacyCalls != 0 {
			t.Fatalf("format %#x after %d _nv12 and %d single-plane calls", d.fourCC, d.calls, d.legacyCalls)
		}
		want := graphicsdriver.ExternalImageResult{Image: res.Image, UVImage: res.UVImage, Width: 320, Height: 240, UVWidth: 160, UVHeight: 120}
		if res != want {
			t.Fatalf("result = %+v, want %+v", res, want)
		}
		checkExternalPlane(t, "Image", res.Image, d.yID, 320, 240)
		checkExternalPlane(t, "UVImage", res.UVImage, d.uvID, 160, 120)
		res.Dispose()
	})

	// The single-plane import takes no NV12, so "unsupported" is the answer as it is.
	t.Run("unsupported", func(t *testing.T) {
		g, d := newNV12Fixture(t, kind, false)
		d.status, d.errMsg = StatusErrUnsupported, "no NV12 modifier"
		_, err := g.NewExternalDMABufImage(nv12Desc, func() { t.Error("onRelease of a failed import called") })
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "no NV12 modifier") {
			t.Fatalf("err = %v, want the ErrUnsupported of the driver", err)
		}
		if d.calls != 1 || d.legacyCalls != 0 {
			t.Fatalf("%d _nv12 and %d single-plane calls, want 1 and 0", d.calls, d.legacyCalls)
		}
		if st := g.externalState(); !st.equal(externalState{}) || !slices.Equal(g.imageIDs.free, []uint32{d.uvID, d.yID}) {
			t.Fatalf("state = %+v, free IDs %v, want nothing kept", st, g.imageIDs.free)
		}
	})

	// The size of an image of one plane is the one the driver gives too, where it gives one.
	t.Run("single plane", func(t *testing.T) {
		g, d := newNV12Fixture(t, kind, false)
		d.out = ExternalNV12Out{Width: 320, Height: 240}
		res, err := g.NewExternalDMABufImage(nv12TestDMABufDesc, nil)
		if err != nil {
			t.Fatal(err)
		}
		if d.fourCC != graphicsdriver.DRMFormatARGB8888 || res.UVImage != nil || res.Width != 320 || res.Height != 240 {
			t.Fatalf("format %#x, result %+v", d.fourCC, res)
		}
		res.Dispose()
	})
}

func TestExternalDMABufImportAndDeferredRelease(t *testing.T) {
	var (
		failImport    bool
		lastDesc      DMABufDesc
		lastImageID   uint32
		importedToks  []uint64
		readyToRetire []uint64
		destroyed     bool
	)

	fnImport := purego.NewCallback(func(dev, imageID uintptr, desc *DMABufDesc, releaseToken uintptr, errBuf *byte, errCap uintptr) uintptr {
		if failImport {
			return uintptr(StatusErrInvalidArgument)
		}
		lastImageID = uint32(imageID)
		lastDesc = *desc
		if releaseToken != 0 {
			importedToks = append(importedToks, uint64(releaseToken))
		}
		return uintptr(StatusOK)
	})
	fnRetirePoll := purego.NewCallback(func(dev uintptr, outTokens *uint64, tokenCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
		n := min(len(readyToRetire), int(tokenCap))
		if n > 0 && outTokens != nil {
			dst := unsafe.Slice(outTokens, n)
			copy(dst, readyToRetire[:n])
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
			fnImageImportDMABuf: fnImport,
			fnImageRetirePoll:   fnRetirePoll,
			fnSubmit:            fnSubmit,
			fnDeviceDestroy:     fnDestroy,
		},
		dev:  0xCC,
		caps: DriverCaps{Backend: BackendVulkan, MaxImageSize: 4096},
	}
	g.ring.init(2)

	desc := graphicsdriver.DMABufDesc{
		Width:      320,
		Height:     240,
		FourCC:     graphicsdriver.DRMFormatARGB8888,
		SyncFileFD: 15,
		Planes: []graphicsdriver.DMABufPlane{
			{FD: 11, Stride: 320 * 4, Offset: 64, Modifier: 0x0100000000000001},
		},
	}

	// Failed import must not invoke onRelease and must recycle the allocated image ID.
	failImport = true
	failedReleaseCalled := false
	if _, err := importDMABuf(g, desc, func() { failedReleaseCalled = true }); err == nil {
		t.Fatal("expected import failure")
	}
	if failedReleaseCalled {
		t.Fatal("onRelease must not be called when import fails")
	}
	failImport = false

	// Successful import marshals descriptor accurately and reuses recycled image ID 1.
	var released []string
	img1, err := importDMABuf(g, desc, func() {
		// Verify lock-free callback execution by querying DRM info / acquiring no deadlock.
		_ = g.QueryVulkanDRMInfo()
		released = append(released, "img1")
	})
	if err != nil {
		t.Fatalf("NewExternalDMABufImage img1 failed: %v", err)
	}
	if lastImageID != 1 {
		t.Fatalf("img1 imageID = %d, want recycled 1", lastImageID)
	}
	if zi := img1.(*Image); zi.width != 320 || zi.height != 240 || !zi.external {
		t.Fatalf("img1 = %+v, want an external image of the 320x240 of desc", zi)
	}
	if lastDesc.StructSize != uint32(unsafe.Sizeof(DMABufDesc{})) ||
		lastDesc.Width != 320 || lastDesc.Height != 240 ||
		lastDesc.FourCC != graphicsdriver.DRMFormatARGB8888 ||
		lastDesc.SyncFileFD != 15 || lastDesc.PlaneCount != 1 ||
		lastDesc.Planes[0].FD != 11 || lastDesc.Planes[0].Stride != 1280 ||
		lastDesc.Planes[0].Offset != 64 || lastDesc.Planes[0].Modifier != 0x0100000000000001 {
		t.Fatalf("marshalled DMABufDesc mismatch: %+v", lastDesc)
	}

	// External images are read-only: WritePixels and DrawTriangles-as-dst must be rejected.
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

	// Second external image stays un-retired until Close().
	img2, err := importDMABuf(g, desc, func() {
		released = append(released, "img2")
	})
	if err != nil {
		t.Fatalf("NewExternalDMABufImage img2 failed: %v", err)
	}
	if len(importedToks) != 2 {
		t.Fatalf("expected 2 release tokens, got %v", importedToks)
	}

	// Disposing img1 and submitting before GPU signals fence must NOT fire onRelease prematurely.
	img1.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End failed: %v", err)
	}
	g.waitExternalReleases()
	if len(released) != 0 {
		t.Fatalf("onRelease fired prematurely before GPU fence retirement: %v", released)
	}

	// Once GPU fence retires img1's token, next submission poll fires ONLY img1's callback.
	readyToRetire = append(readyToRetire, importedToks[0])
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End failed: %v", err)
	}
	// onRelease runs on the release dispatcher goroutine, not the render thread.
	g.waitExternalReleases()
	if !slices.Equal(released, []string{"img1"}) {
		t.Fatalf("after img1 GPU retirement: released = %v, want [img1]", released)
	}

	// Closing the device destroys the GPU device first and dispatches remaining onRelease callbacks.
	_ = img2
	if err := g.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !destroyed {
		t.Fatal("deviceDestroy was not invoked by Close")
	}
	g.waitExternalReleases()
	if !slices.Equal(released, []string{"img1", "img2"}) {
		t.Fatalf("after Close: released = %v, want [img1 img2]", released)
	}
}

// The driver keeps the disposals of a batch that failed for the next one. A poll submits them, as
// there may be no next batch until the image is released, but not while that would wait for the GPU.
func TestPollExternalReleasesSubmitsRequeuedDisposals(t *testing.T) {
	var token uint64
	var ready []uint64
	var submits int
	status, wait := StatusOK, uintptr(0)
	g := &Graphics{
		lib: &library{
			fnImageImportDMABuf: purego.NewCallback(func(dev, imageID uintptr, desc *DMABufDesc, releaseToken uintptr, errBuf *byte, errCap uintptr) uintptr {
				token = uint64(releaseToken)
				return uintptr(StatusOK)
			}),
			fnImageRetirePoll: purego.NewCallback(func(dev uintptr, outTokens *uint64, tokenCap uintptr, outCount *uint32, errBuf *byte, errCap uintptr) uintptr {
				*outCount = uint32(copy(unsafe.Slice(outTokens, tokenCap), ready))
				ready = nil
				return uintptr(StatusOK)
			}),
			fnSubmit: purego.NewCallback(func(dev, batchPtr, flushMode, outResPtr, errBuf, errCap uintptr) uintptr {
				submits++
				if status == StatusOK {
					ready = append(ready, token)
				}
				return uintptr(status)
			}),
			fnSubmitWouldWait: purego.NewCallback(func(dev uintptr) uintptr { return wait }),
			fnDeviceDestroy:   purego.NewCallback(func(dev, errBuf, errCap uintptr) uintptr { return uintptr(StatusOK) }),
		},
		dev:  0xCC,
		caps: DriverCaps{Backend: BackendVulkan, MaxImageSize: 4096},
	}
	g.ring.init(2)
	defer func() { _ = g.Close() }()

	released := 0
	img, err := importDMABuf(g, graphicsdriver.DMABufDesc{
		Width: 16, Height: 16, FourCC: graphicsdriver.DRMFormatARGB8888,
		Planes: []graphicsdriver.DMABufPlane{{FD: 11, Stride: 64}},
	}, func() { released++ })
	if err != nil {
		t.Fatal(err)
	}
	poll := func(wantErr error, wantSubmits, wantReleased int) {
		t.Helper()
		if err := g.PollExternalReleases(); !errors.Is(err, wantErr) {
			t.Fatalf("PollExternalReleases = %v, want %v", err, wantErr)
		}
		g.waitExternalReleases()
		if submits != wantSubmits || released != wantReleased {
			t.Fatalf("%d submits and %d releases, want %d and %d", submits, released, wantSubmits, wantReleased)
		}
	}
	poll(nil, 0, 0)

	img.Dispose()
	status = StatusErrOutOfMemory
	if err := g.End(graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("End = %v, want ErrOutOfMemory", err)
	}
	poll(ErrOutOfMemory, 2, 0)

	status, wait = StatusOK, 1
	poll(nil, 2, 0)
	wait = 0
	poll(nil, 3, 1)
	poll(nil, 3, 1)
}

// SubmitWouldWait is true while the GPU works on the frame whose slot the next batch takes, and
// false once it is done, on the backends that tell.
func TestSubmitWouldWaitRealDriver(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() { _ = g.Close() }()
	if g.SubmitWouldWait() {
		t.Fatal("SubmitWouldWait = true before any batch")
	}

	const size = 4096
	img, err := g.NewImage(size, size, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Dispose()
	pix := make([]byte, 4*size*size)
	frame := func(writes int) {
		t.Helper()
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		// Batch up to 3 writes (192 MiB < 256 MiB max shared arena) per WritePixels call so
		// End(FlushModeEndFrame) submits the entire upload in one vkQueueSubmit rather than
		// flushing 64 MiB chunks one at a time via intermediate submits.
		for rem := writes; rem > 0; {
			n := min(rem, 3)
			args := make([]graphicsdriver.PixelsArgs, n)
			for i := range args {
				args[i] = graphicsdriver.PixelsArgs{Pixels: pix, Region: image.Rect(0, 0, size, size)}
			}
			if err := img.WritePixels(args); err != nil {
				t.Fatal(err)
			}
			rem -= n
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
	}

	// The GPU may finish the first frame while the second, empty one is made: try several times,
	// scaling up upload volume on two-slot backends (Vulkan, DX12) if early attempts finish before
	// SubmitWouldWait polls.
	twoSlotWait := g.Caps().Backend == BackendVulkan || g.Caps().Backend == BackendDX12
	waited := false
	for attempt := range 10 {
		writes := 3
		if twoSlotWait && attempt >= 3 {
			writes = 6
		}
		frame(writes)
		frame(0)
		waited = waited || g.SubmitWouldWait()
		for deadline := time.Now().Add(10 * time.Second); g.SubmitWouldWait(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("SubmitWouldWait stays true for an idle GPU")
			}
		}
		if waited {
			break
		}
	}
	if waited != twoSlotWait {
		t.Errorf("SubmitWouldWait was true with the GPU busy: %v, want %v on backend %v", waited, twoSlotWait, g.Caps().Backend)
	}
}

// TestUnderlayVisualBoundsRealDriver calls ggfx_surface_dcomp_set_underlay_visual_bounds in the
// real driver on every backend. On darwin/arm64 a call with more than eight arguments passes the
// extra ones on the stack, where Apple packs 4-byte values but purego writes 8-byte slots, so the
// driver would read err_buf and err_cap from the wrong slots and crash. The visual is null so
// that no backend dereferences it: DX12 must reject it as an invalid argument, writing its
// message through err_buf, and the other backends must report the call as unsupported.
func TestUnderlayVisualBoundsRealDriver(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() { _ = g.Close() }()
	if g.lib.fnSurfaceDCompSetUnderlayVisualBounds == 0 {
		t.Skip("driver does not export ggfx_surface_dcomp_set_underlay_visual_bounds")
	}
	s := &Surface{g: g, id: 1}
	far := image.Rect(1<<40, -(1 << 40), 1<<40+1, -(1<<40)+1)
	err := s.SetUnderlayVisualBounds(0, image.Rect(0, 0, 100, 100), far, true)
	want := ErrUnsupported
	if g.Caps().Backend == BackendDX12 {
		want = ErrInvalidArgument
	}
	if !errors.Is(err, want) {
		t.Fatalf("SetUnderlayVisualBounds on %v = %v, want %v", g.Caps().Backend, err, want)
	}
}

func TestUnderlayClip(t *testing.T) {
	bounds := image.Rect(0, 0, 100, 100)
	for _, tc := range []struct {
		name        string
		clip        image.Rectangle
		visible     bool
		wantClip    image.Rectangle
		wantVisible bool
	}{
		{"no clip", image.Rectangle{}, true, image.Rectangle{}, true},
		{"inside", image.Rect(10, 10, 20, 20), true, image.Rect(10, 10, 20, 20), true},
		{"partly outside", image.Rect(90, -5, 150, 10), true, image.Rect(90, 0, 100, 10), true},
		{"disjoint", image.Rect(200, 0, 300, 10), true, image.Rectangle{}, false},
		{"beyond int32", image.Rect(1<<40, 0, 1<<40+1, 1), true, image.Rectangle{}, false},
		{"hidden stays hidden", image.Rect(10, 10, 20, 20), false, image.Rect(10, 10, 20, 20), false},
	} {
		gotClip, gotVisible := underlayClip(bounds, tc.clip, tc.visible)
		if gotClip != tc.wantClip || gotVisible != tc.wantVisible {
			t.Errorf("%s: underlayClip = %v, %v, want %v, %v", tc.name, gotClip, gotVisible, tc.wantClip, tc.wantVisible)
		}
	}
}

func TestClampedRect(t *testing.T) {
	for _, tc := range []struct {
		in   image.Rectangle
		want Rect
	}{
		{image.Rect(1, 2, 3, 4), Rect{X0: 1, Y0: 2, X1: 3, Y1: 4}},
		{image.Rectangle{}, Rect{}},
		{image.Rect(5, 5, 5, 9), Rect{}},
		{image.Rect(1<<40, 0, 1<<40+1, 1), Rect{X0: math.MaxInt32, Y0: 0, X1: math.MaxInt32, Y1: 1}},
		{image.Rect(-(1 << 40), -(1 << 40), 10, 10), Rect{X0: math.MinInt32, Y0: math.MinInt32, X1: 10, Y1: 10}},
	} {
		if got := clampedRect(tc.in); got != tc.want {
			t.Errorf("clampedRect(%v) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
}
