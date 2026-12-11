// Copyright 2022 The Ebiten Authors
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

//go:build amd64 || arm64

package directx

import (
	"structs"
	"unsafe"
)

type _D3D12_DEPTH_STENCIL_VIEW_DESC struct {
	_             structs.HostLayout
	Format        _DXGI_FORMAT
	ViewDimension _D3D12_DSV_DIMENSION
	Flags         _D3D12_DSV_FLAGS
	_             [4]byte                                      // Padding
	Texture2D     _D3D12_TEX2D_DSV                             // Union
	_             [12 - unsafe.Sizeof(_D3D12_TEX2D_DSV{})]byte // Padding for union
}

type _D3D12_RESOURCE_DESC struct {
	_                structs.HostLayout
	Dimension        _D3D12_RESOURCE_DIMENSION
	Alignment        uint64
	Width            uint64
	Height           uint32
	DepthOrArraySize uint16
	MipLevels        uint16
	Format           _DXGI_FORMAT
	SampleDesc       _DXGI_SAMPLE_DESC
	Layout           _D3D12_TEXTURE_LAYOUT
	Flags            _D3D12_RESOURCE_FLAGS
}

type _D3D12_ROOT_PARAMETER struct {
	_                structs.HostLayout
	ParameterType    _D3D12_ROOT_PARAMETER_TYPE
	union            [2]uintptr // Union of _D3D12_ROOT_DESCRIPTOR_TABLE (16B), _D3D12_ROOT_CONSTANTS (12B), and _D3D12_ROOT_DESCRIPTOR (8B)
	ShaderVisibility _D3D12_SHADER_VISIBILITY
}

func (p *_D3D12_ROOT_PARAMETER) setDescriptorTable(t _D3D12_ROOT_DESCRIPTOR_TABLE) {
	p.union[0] = uintptr(t.NumDescriptorRanges)
	p.union[1] = uintptr(unsafe.Pointer(t.pDescriptorRanges))
}

func (p *_D3D12_ROOT_PARAMETER) setDescriptor(d _D3D12_ROOT_DESCRIPTOR) {
	p.union[0] = uintptr(d.ShaderRegister) | (uintptr(d.RegisterSpace) << 32)
	p.union[1] = 0
}

func (p *_D3D12_ROOT_PARAMETER) descriptor() _D3D12_ROOT_DESCRIPTOR {
	return _D3D12_ROOT_DESCRIPTOR{
		ShaderRegister: uint32(p.union[0]),
		RegisterSpace:  uint32(p.union[0] >> 32),
	}
}

func (p *_D3D12_ROOT_PARAMETER) descriptorTableRaw() (numRanges uint32, ptr uintptr) {
	return uint32(p.union[0]), p.union[1]
}

// Verify 64-bit C ABI layout of D3D12_ROOT_PARAMETER and its union variants.
var (
	_ [unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR{}) - 8]struct{}
	_ [8 - unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR{})]struct{}
	_ [unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR_TABLE{}) - 16]struct{}
	_ [16 - unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR_TABLE{})]struct{}
	_ [unsafe.Sizeof(_D3D12_ROOT_PARAMETER{}.union) - 16]struct{}
	_ [16 - unsafe.Sizeof(_D3D12_ROOT_PARAMETER{}.union)]struct{}
	_ [unsafe.Sizeof(_D3D12_ROOT_PARAMETER{}) - 32]struct{}
	_ [32 - unsafe.Sizeof(_D3D12_ROOT_PARAMETER{})]struct{}
	_ [unsafe.Alignof(_D3D12_ROOT_PARAMETER{}) - 8]struct{}
	_ [8 - unsafe.Alignof(_D3D12_ROOT_PARAMETER{})]struct{}
	_ [unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.ParameterType) - 0]struct{}
	_ [unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.union) - 8]struct{}
	_ [8 - unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.union)]struct{}
	_ [unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.ShaderVisibility) - 24]struct{}
	_ [24 - unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.ShaderVisibility)]struct{}
)

type _D3D12_TEXTURE_COPY_LOCATION_SubresourceIndex struct {
	_                structs.HostLayout
	pResource        *_ID3D12Resource
	Type             _D3D12_TEXTURE_COPY_TYPE
	_                [4]byte // Padding so the union matches 8-byte aligned D3D12_PLACED_SUBRESOURCE_FOOTPRINT
	SubresourceIndex uint32
	_                [unsafe.Sizeof(_D3D12_PLACED_SUBRESOURCE_FOOTPRINT{}) - unsafe.Sizeof(uint32(0))]byte // Padding for union
}

// Verify the x64/ARM64 C layout of the pointer-sized D3D12 structs that cross the ABI (see the
// shared assertions in d3d12_windows.go for how the values were taken). Each line fails to compile
// unless the Go size or offset equals the d3d12.h one.
var (
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_AUTO_BREADCRUMB_NODE{})-80]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_CPU_DESCRIPTOR_HANDLE{})-8]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_DRED_ALLOCATION_NODE{})-32]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_DRED_AUTO_BREADCRUMBS_OUTPUT{})-8]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_DRED_PAGE_FAULT_OUTPUT{})-24]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_GRAPHICS_PIPELINE_STATE_DESC{})-656]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_INPUT_ELEMENT_DESC{})-32]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_RANGE{})-16]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_RESOURCE_BARRIER_Transition{})-32]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_RESOURCE_DESC{})-56]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_ROOT_SIGNATURE_DESC{})-40]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_SHADER_BYTECODE{})-16]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_TEXTURE_COPY_LOCATION_PlacedFootPrint{})-48]
	_ = [1]struct{}{}[unsafe.Offsetof(_D3D12_TEXTURE_COPY_LOCATION_PlacedFootPrint{}.PlacedFootprint)-16]
)
