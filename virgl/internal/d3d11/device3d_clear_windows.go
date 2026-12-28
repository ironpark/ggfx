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

package d3d11

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// depthClearHLSL is the program of a depth and stencil clear. The vertex stage makes one triangle from
// the vertex IDs 0 to 2, and the triangle covers the viewport. The pixel stage writes the depth of the
// first constant and has no color output.
const depthClearHLSL = `
cbuffer ClearConstants : register(b0) {
	float4 clearDepth;
};

float4 vsMain(uint id : SV_VertexID) : SV_Position {
	float2 p = float2((id << 1) & 2, id & 2);
	return float4(p * 2.0 - 1.0, 0.0, 1.0);
}

float psMain() : SV_Depth {
	return clearDepth.x;
}
`

// builtinShaders holds the vertex shader and the pixel shader of a built-in draw: a depth and stencil
// clear, or a texture copy. The first draw of each kind creates them, and releaseCaches releases them.
type builtinShaders struct {
	vs *_ID3D11VertexShader
	ps *_ID3D11PixelShader
}

// release releases the shaders. The next draw of the kind creates them again.
func (s *builtinShaders) release() {
	if s.vs != nil {
		s.vs.Release()
		s.vs = nil
	}
	if s.ps != nil {
		s.ps.Release()
		s.ps = nil
	}
}

// builtinRasterizer is the rasterizer state of a built-in draw: no cull and no scissor.
var builtinRasterizer = _D3D11_RASTERIZER_DESC{
	FillMode:        _D3D11_FILL_SOLID,
	CullMode:        _D3D11_CULL_NONE,
	DepthClipEnable: 1,
}

// builtin returns the shaders vsMain and psMain of the program src, which s keeps. It creates them at
// the first call for s. The bytecode comes from the bytecode cache of the device. The device does not
// record a failed compile of these stages, so the next call compiles them again.
func (d *Device3D) builtin(s *builtinShaders, src string) (*_ID3D11VertexShader, *_ID3D11PixelShader, error) {
	if s.vs != nil && s.ps != nil {
		return s.vs, s.ps, nil
	}
	s.release()
	vsCode, err := d.builtinBytecode(src, "vsMain", "vs_5_0")
	if err != nil {
		return nil, nil, limitError(fmt.Errorf("d3d11: built-in vertex shader: %w", err))
	}
	psCode, err := d.builtinBytecode(src, "psMain", "ps_5_0")
	if err != nil {
		return nil, nil, limitError(fmt.Errorf("d3d11: built-in fragment shader: %w", err))
	}
	if s.vs, err = d.createVertexShader(vsCode); err != nil {
		return nil, nil, err
	}
	if s.ps, err = d.createPixelShader(psCode); err != nil {
		s.release()
		return nil, nil, err
	}
	return s.vs, s.ps, nil
}

// depthClearState returns the depth-stencil state of the clear c. The depth part writes with ALWAYS. The
// stencil part replaces each value with the reference through the write mask 0xff, and the reference is
// the clear value.
func depthClearState(c gpu3d.DepthStencilClear) gpu3d.DepthStencil {
	var s gpu3d.DepthStencil
	if c.Depth {
		s.DepthTest, s.DepthWrite, s.DepthFunc = true, true, gpu3d.CompareAlways
	}
	if c.Stencil {
		replace := gpu3d.StencilFace{
			Func:        gpu3d.CompareAlways,
			FailOp:      gpu3d.StencilReplace,
			DepthFailOp: gpu3d.StencilReplace,
			PassOp:      gpu3d.StencilReplace,
		}
		s.StencilTest, s.Front, s.Back = true, replace, replace
		s.ReadMask, s.WriteMask, s.StencilRef = 0xff, 0xff, c.S
	}
	return s
}

// clearDepthStencil sets the parts of each texel of the depth texture t that c selects. It draws one
// triangle over the texture with no render target. ClearDepthStencilView is not used, because a Go
// syscall on windows/arm64 does not pass its float depth in S0. c is valid, and t has a depth view.
//
// The objects come before the first bind, so an error changes no binding. Each draw binds every state
// that it reads, and between two calls the device holds no target and no constant buffer. The clear
// unbinds its depth view and its constant buffer, so it leaves the bindings as it found them.
func (d *Device3D) clearDepthStencil(t *texture3D, c gpu3d.DepthStencilClear) error {
	vs, ps, err := d.builtin(&d.depthClear, depthClearHLSL)
	if err != nil {
		return err
	}
	rs, err := d.cachedRasterizer(builtinRasterizer)
	if err != nil {
		return err
	}
	s := depthClearState(c)
	ds, err := d.cachedDepthStencil(depthStencilDesc(s))
	if err != nil {
		return err
	}
	var constants [16]byte
	binary.LittleEndian.PutUint32(constants[:], math.Float32bits(c.Z))
	cb, err := d.updateConstants(&d.fsConstants, constants[:])
	if err != nil {
		return err
	}

	ctx := d.context
	ctx.IASetInputLayout(nil)
	ctx.IASetPrimitiveTopology(_D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST)
	ctx.VSSetShader(vs, nil)
	ctx.PSSetShader(ps, nil)
	ctx.PSSetConstantBuffers(0, []*_ID3D11Buffer{cb})
	ctx.RSSetState(rs)
	ctx.OMSetDepthStencilState(ds, uint32(s.StencilRef))
	ctx.RSSetViewports([]_D3D11_VIEWPORT{{
		Width:    float32(t.desc.Width),
		Height:   float32(t.desc.Height),
		MaxDepth: 1,
	}})
	ctx.OMSetRenderTargets(nil, t.dsv)
	ctx.Draw(3, 0)
	ctx.OMSetRenderTargets([]*_ID3D11RenderTargetView{nil}, nil)
	ctx.PSSetConstantBuffers(0, []*_ID3D11Buffer{nil})
	return nil
}
