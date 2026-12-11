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

//go:build 386 || arm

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
	Texture2D     _D3D12_TEX2D_DSV                             // Union
	_             [12 - unsafe.Sizeof(_D3D12_TEX2D_DSV{})]byte // Padding for union
}

type _D3D12_RESOURCE_DESC struct {
	_                structs.HostLayout
	Dimension        _D3D12_RESOURCE_DIMENSION
	_                [4]byte // Padding
	Alignment        uint64
	Width            uint64
	Height           uint32
	DepthOrArraySize uint16
	MipLevels        uint16
	Format           _DXGI_FORMAT
	SampleDesc       _DXGI_SAMPLE_DESC
	Layout           _D3D12_TEXTURE_LAYOUT
	Flags            _D3D12_RESOURCE_FLAGS

	// This is a pseudo padding which D3D12_RESOURCE_DESC1 would use.
	// Mysteriously, some functions don't work correctly without this hack (#2867).
	_ [12]byte
}

type _D3D12_ROOT_PARAMETER struct {
	_                structs.HostLayout
	ParameterType    _D3D12_ROOT_PARAMETER_TYPE
	union            [3]uintptr // Union of _D3D12_ROOT_DESCRIPTOR_TABLE (8B), _D3D12_ROOT_CONSTANTS (12B), and _D3D12_ROOT_DESCRIPTOR (8B)
	ShaderVisibility _D3D12_SHADER_VISIBILITY
}

func (p *_D3D12_ROOT_PARAMETER) setDescriptorTable(t _D3D12_ROOT_DESCRIPTOR_TABLE) {
	p.union[0] = uintptr(t.NumDescriptorRanges)
	p.union[1] = uintptr(unsafe.Pointer(t.pDescriptorRanges))
	p.union[2] = 0
}

func (p *_D3D12_ROOT_PARAMETER) setDescriptor(d _D3D12_ROOT_DESCRIPTOR) {
	p.union[0] = uintptr(d.ShaderRegister)
	p.union[1] = uintptr(d.RegisterSpace)
	p.union[2] = 0
}

func (p *_D3D12_ROOT_PARAMETER) descriptor() _D3D12_ROOT_DESCRIPTOR {
	return _D3D12_ROOT_DESCRIPTOR{
		ShaderRegister: uint32(p.union[0]),
		RegisterSpace:  uint32(p.union[1]),
	}
}

func (p *_D3D12_ROOT_PARAMETER) descriptorTableRaw() (numRanges uint32, ptr uintptr) {
	return uint32(p.union[0]), p.union[1]
}

// Verify 32-bit C ABI layout of D3D12_ROOT_PARAMETER and its union variants.
// Both D3D12_ROOT_DESCRIPTOR_TABLE and D3D12_ROOT_DESCRIPTOR are 8 bytes on 32-bit,
// while D3D12_ROOT_CONSTANTS (3 UINTs) makes the C union 12 bytes total.
var (
	_ [unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR{}) - 8]struct{}
	_ [8 - unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR{})]struct{}
	_ [unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR_TABLE{}) - 8]struct{}
	_ [8 - unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR_TABLE{})]struct{}
	_ [unsafe.Sizeof(_D3D12_ROOT_PARAMETER{}.union) - 12]struct{}
	_ [12 - unsafe.Sizeof(_D3D12_ROOT_PARAMETER{}.union)]struct{}
	_ [unsafe.Sizeof(_D3D12_ROOT_PARAMETER{}) - 20]struct{}
	_ [20 - unsafe.Sizeof(_D3D12_ROOT_PARAMETER{})]struct{}
	_ [unsafe.Alignof(_D3D12_ROOT_PARAMETER{}) - 4]struct{}
	_ [4 - unsafe.Alignof(_D3D12_ROOT_PARAMETER{})]struct{}
	_ [unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.ParameterType) - 0]struct{}
	_ [unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.union) - 4]struct{}
	_ [4 - unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.union)]struct{}
	_ [unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.ShaderVisibility) - 16]struct{}
	_ [16 - unsafe.Offsetof(_D3D12_ROOT_PARAMETER{}.ShaderVisibility)]struct{}
)

type _D3D12_TEXTURE_COPY_LOCATION_SubresourceIndex struct {
	_                structs.HostLayout
	pResource        *_ID3D12Resource
	Type             _D3D12_TEXTURE_COPY_TYPE
	SubresourceIndex uint32
	_                [unsafe.Sizeof(_D3D12_PLACED_SUBRESOURCE_FOOTPRINT{}) - unsafe.Sizeof(uint32(0))]byte // Padding for union
}

// Verify the x86 C layout of the pointer-sized D3D12 structs that cross the ABI (see the shared
// assertions in d3d12_windows.go for how the values were taken). Each line fails to compile unless
// the Go size or offset equals the d3d12.h one.
var (
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_AUTO_BREADCRUMB_NODE{})-40]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_CPU_DESCRIPTOR_HANDLE{})-4]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_DRED_ALLOCATION_NODE{})-16]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_DRED_AUTO_BREADCRUMBS_OUTPUT{})-4]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_DRED_PAGE_FAULT_OUTPUT{})-16]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_GRAPHICS_PIPELINE_STATE_DESC{})-572]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_INPUT_ELEMENT_DESC{})-28]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_RANGE{})-8]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_RESOURCE_BARRIER_Transition{})-24]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_ROOT_SIGNATURE_DESC{})-20]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_SHADER_BYTECODE{})-8]
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_TEXTURE_COPY_LOCATION_PlacedFootPrint{})-40]
	_ = [1]struct{}{}[unsafe.Offsetof(_D3D12_TEXTURE_COPY_LOCATION_PlacedFootPrint{}.PlacedFootprint)-8]

	// D3D12_RESOURCE_DESC is 56 bytes in C. The Go struct is 64 bytes for the #2867 pseudo
	// padding, which covers the 4 bytes of C tail padding that a 52-byte Go struct would lack.
	_ = [1]struct{}{}[unsafe.Sizeof(_D3D12_RESOURCE_DESC{})-64]
)
