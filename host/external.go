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

package host

import (
	"slices"

	"github.com/ironpark/ggfx/internal/render"
)

// IOSurfaceInfo describes the active macOS Metal driver's external IOSurface import
// capabilities.
type IOSurfaceInfo struct {
	Available bool
	// PixelFormats are the OSType pixel formats that can be imported: 'BGRA' (0x42475241) and
	// 'RGBA' (0x52474241), and where the driver imports NV12, '420v' (0x34323076) and '420f'
	// (0x34323066) (see [ggfx.IOSurfaceDesc]). An import of a format not listed fails.
	PixelFormats        []uint32
	SupportsOpaque      bool // MTLTextureSwizzle available for Opaque: true
	SupportsSharedEvent bool // false in v1 (reserved for follow-up)
	MaxImageSize        int
}

// QueryIOSurfaceInfo reports the active graphics driver's macOS IOSurface import
// capabilities. It is safe to call from any goroutine. It returns a zero IOSurfaceInfo
// (Available == false) before [Init], after [Terminate], or when the active graphics
// driver does not support IOSurface import.
func QueryIOSurfaceInfo() IOSurfaceInfo {
	info := render.QueryIOSurfaceInfo()
	if !info.Available {
		return IOSurfaceInfo{}
	}
	return IOSurfaceInfo{
		Available:           true,
		PixelFormats:        slices.Clone(info.PixelFormats),
		SupportsOpaque:      info.SupportsOpaque,
		SupportsSharedEvent: info.SupportsSharedEvent,
		MaxImageSize:        info.MaxImageSize,
	}
}

// D3DExternalInfo describes the active Windows Direct3D driver's external shared
// texture import capabilities.
type D3DExternalInfo struct {
	Available       bool
	D3DVersion      int    // 11 or 12
	AdapterLUIDLow  uint32 // Win32 LUID.LowPart
	AdapterLUIDHigh int32  // Win32 LUID.HighPart
	// DXGIFormats are the DXGI_FORMAT values that can be imported: 87 (BGRA8), 88 (BGRX8) and 28
	// (RGBA8), and where the driver and the device import NV12, 103 (DXGI_FORMAT_NV12) (see
	// [ggfx.D3DSharedTextureDesc]). An import of a format not listed fails.
	DXGIFormats           []uint32
	SupportsFence         bool // shared ID3D11Fence / ID3D12Fence NT handle wait supported
	SupportsOpaqueSwizzle bool // true on D3D12, false on D3D11
	MaxImageSize          int
}

// QueryD3DExternalInfo reports the active graphics driver's Windows Direct3D shared
// texture import capabilities. It is safe to call from any goroutine. It returns a zero
// D3DExternalInfo (Available == false) before [Init], after [Terminate], or when the
// active graphics driver does not support Direct3D shared texture import.
//
// Windows defaults to Direct3D 11 unless configured for Direct3D 12 or built with
// -tags ggfxzig. On Direct3D 11, SupportsOpaqueSwizzle is false and Opaque: true is
// supported only for DXGI_FORMAT_B8G8R8X8_UNORM (88).
func QueryD3DExternalInfo() D3DExternalInfo {
	info := render.QueryD3DExternalInfo()
	if !info.Available {
		return D3DExternalInfo{}
	}
	return D3DExternalInfo{
		Available:             true,
		D3DVersion:            info.D3DVersion,
		AdapterLUIDLow:        info.AdapterLUIDLow,
		AdapterLUIDHigh:       info.AdapterLUIDHigh,
		DXGIFormats:           slices.Clone(info.DXGIFormats),
		SupportsFence:         info.SupportsFence,
		SupportsOpaqueSwizzle: info.SupportsOpaqueSwizzle,
		MaxImageSize:          info.MaxImageSize,
	}
}
