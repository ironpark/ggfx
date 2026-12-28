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

// Package d3d11 implements gpu3d.Device with Direct3D 11.
//
// The files d3d11, d3d, dxgi, and api hold the Direct3D bindings. They are a copy of the declarations of
// github.com/ironpark/ggfx/internal/graphicsdriver/directx that this package uses, and they add the
// declarations that only this package needs. The module virgl does not import ggfx, so a change of the
// renderer cannot break it.
package d3d11

import (
	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// Device3DOptions are the options of NewDevice3D.
type Device3DOptions struct {
	// WARP selects the software adapter of Windows.
	WARP bool

	// Compile compiles the HLSL text src of one stage and returns the bytecode of the entry point for
	// the target profile. The device calls it for each stage of a pipeline and of a built-in draw that
	// is not in its bytecode cache. Nil selects CompileStage, which runs D3DCompile in the calling
	// process. An error that wraps gpu3d.ErrCompilerUnavailable marks a failure of the compiler, and the
	// device does not record it. The device copies the bytecode, so Compile can use its buffer again.
	Compile func(src, entry, target string) ([]byte, error)
}

// Device3D is a Direct3D 11 device with its immediate context. It implements gpu3d.Device.
// Only one goroutine, locked to its thread, may use a Device3D.
type Device3D struct {
	device  *_ID3D11Device
	context *_ID3D11DeviceContext
	name    string

	// rasterizers, blends, depthStencils, and samplers cache the states by value. Each cache holds at most
	// maxStateCache objects.
	rasterizers   map[_D3D11_RASTERIZER_DESC]*_ID3D11RasterizerState
	blends        map[_D3D11_BLEND_DESC]*_ID3D11BlendState
	depthStencils map[_D3D11_DEPTH_STENCIL_DESC]*_ID3D11DepthStencilState
	samplers      map[_D3D11_SAMPLER_DESC]*_ID3D11SamplerState

	// pendingBytes counts the bytes of the closed resources and of the updates since the last finish.
	pendingBytes int

	// vsConstants and fsConstants are the constant buffers of the vertex and pixel stages.
	vsConstants constantBuffer3D
	fsConstants constantBuffer3D

	// depthClear holds the shaders of a depth and stencil clear. copyShaders holds the shaders of a
	// texture copy with a flip or with a swap of the R and B bytes.
	depthClear  builtinShaders
	copyShaders builtinShaders

	// bytecode keeps the bytecode of the stages that compiled, so a known text does not compile again.
	// A pipeline that closes does not remove its bytecode. Close empties the cache.
	bytecode bytecodeCache
	// failures keeps the error text of the stages that failed to compile, so a known bad text does not
	// compile again. Close empties the record.
	failures failureRecord
	// compile compiles one stage and returns its bytecode. NewDevice3D sets the option Compile, or
	// CompileStage without the option. A test of the package replaces it on one device to count the
	// compiles of that device.
	compile func(src, entry, target string) ([]byte, error)
}

// NewDevice3D creates a Direct3D 11 device with its immediate context.
func NewDevice3D(o Device3DOptions) (_ *Device3D, ferr error) {
	compile := o.Compile
	if compile == nil {
		compile = CompileStage
	}
	driverType := _D3D_DRIVER_TYPE_HARDWARE
	if o.WARP {
		driverType = _D3D_DRIVER_TYPE_WARP
	}

	// Shader model 5.0 needs feature level 11.0.
	featureLevels := []_D3D_FEATURE_LEVEL{_D3D_FEATURE_LEVEL_11_0}

	// The adapter must be nil when the driver type is not unknown.
	d, _, c, err := _D3D11CreateDevice(nil, driverType, 0, 0, featureLevels, true, true)
	if err != nil {
		return nil, err
	}
	device := (*_ID3D11Device)(d)
	context := (*_ID3D11DeviceContext)(c)
	defer func() {
		if ferr != nil {
			context.Release()
			device.Release()
		}
	}()

	// The DXGI device, the adapter, and the adapter1 are not kept, so each one is released here.
	dd, err := device.QueryInterface(&_IID_IDXGIDevice)
	if err != nil {
		return nil, err
	}
	dxgiDevice := (*_IDXGIDevice)(dd)
	defer dxgiDevice.Release()

	adapter, err := dxgiDevice.GetAdapter()
	if err != nil {
		return nil, err
	}
	defer adapter.Release()

	ad, err := adapter.QueryInterface(&_IID_IDXGIAdapter1)
	if err != nil {
		return nil, err
	}
	adapter1 := (*_IDXGIAdapter1)(ad)
	defer adapter1.Release()

	desc, err := adapter1.GetDesc1()
	if err != nil {
		return nil, err
	}
	return &Device3D{
		device:        device,
		context:       context,
		name:          windows.UTF16ToString(desc.Description[:]),
		rasterizers:   map[_D3D11_RASTERIZER_DESC]*_ID3D11RasterizerState{},
		blends:        map[_D3D11_BLEND_DESC]*_ID3D11BlendState{},
		depthStencils: map[_D3D11_DEPTH_STENCIL_DESC]*_ID3D11DepthStencilState{},
		samplers:      map[_D3D11_SAMPLER_DESC]*_ID3D11SamplerState{},
		bytecode:      newBytecodeCache(),
		failures:      newFailureRecord(),
		compile:       compile,
	}, nil
}

// AdapterName returns the description of the adapter of the device.
func (d *Device3D) AdapterName() string {
	return d.name
}

// ShaderLanguage returns gpu3d.ShaderHLSL: NewPipeline compiles HLSL for shader model 5.0.
func (d *Device3D) ShaderLanguage() gpu3d.ShaderLanguage {
	return gpu3d.ShaderHLSL
}

// TextureMemoryBytes returns the estimate of gpu3d. Direct3D 11 stores each format in the bytes of
// Format.Size.
func (d *Device3D) TextureMemoryBytes(desc gpu3d.TextureDesc) int {
	return desc.MemoryBytes()
}

// RequiresVertexBoundsCheck returns false. Direct3D 11 reads zeros for a vertex element outside its
// buffer.
func (d *Device3D) RequiresVertexBoundsCheck() bool {
	return false
}

// Close releases the caches, the constant buffers, the context, and the device. A second call does
// nothing.
func (d *Device3D) Close() {
	if d.context != nil {
		d.context.ClearState()
		d.context.Flush()
		d.releaseCaches()
		d.context.Release()
		d.context = nil
	}
	if d.device != nil {
		d.device.Release()
		d.device = nil
	}
}
