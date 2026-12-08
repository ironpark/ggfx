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

package directx

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"unsafe"

	"github.com/ironpark/ggfx/internal/gpu3d"
)

// copyHLSL is the program of a texture copy with a flip or a swap of the R and B bytes. The vertex stage
// makes one triangle from the vertex IDs 0 to 2, and the triangle covers the viewport, which is the
// destination rectangle. The pixel stage reads one source texel without a filter. The first constant
// maps the destination texel (x, y) to the source texel (x + map.x, map.y + map.z * y). The views of the
// two textures convert the byte order of each format.
const copyHLSL = `
cbuffer CopyConstants : register(b0) {
	int4 copyMap;
};

Texture2D<float4> copySource : register(t0);

float4 vsMain(uint id : SV_VertexID) : SV_Position {
	float2 p = float2((id << 1) & 2, id & 2);
	return float4(p * 2.0 - 1.0, 0.0, 1.0);
}

float4 psMain(float4 pos : SV_Position) : SV_Target {
	int2 d = int2(pos.xy);
	return copySource.Load(int3(d.x + copyMap.x, copyMap.y + copyMap.z * d.y, 0));
}
`

// copyMap returns the constants of copyHLSL for the copy c. The pixel stage gets the texel coordinates
// of the destination texture, not of the destination rectangle.
func copyMap(c gpu3d.TextureCopy) [16]byte {
	x := c.SrcRect.Min.X - c.DstOrigin.X
	y, step := c.SrcRect.Min.Y-c.DstOrigin.Y, 1
	if c.FlipY {
		y, step = c.SrcRect.Max.Y-1+c.DstOrigin.Y, -1
	}
	var b [16]byte
	for i, v := range []int{x, y, step} {
		binary.LittleEndian.PutUint32(b[4*i:], uint32(int32(v)))
	}
	return b
}

// CopyTexture copies the texels of c. A copy without a flip between two formats of one DXGI format uses
// CopySubresourceRegion. A flip, or a swap of the R and B bytes, draws with the built-in shaders of
// copyHLSL. That draw needs UsageSampled on the source and UsageRenderTarget on the destination.
func (d *Device3D) CopyTexture(c gpu3d.TextureCopy) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := d.ready(); err != nil {
		return err
	}
	src, err := d.openCopyTexture(c.Src, "TextureCopy.Src")
	if err != nil {
		return err
	}
	dst, err := d.openCopyTexture(c.Dst, "TextureCopy.Dst")
	if err != nil {
		return err
	}
	if err := gpu3d.ValidateCopyFormats(src.desc.Format, dst.desc.Format); err != nil {
		return err
	}
	if !c.SrcRect.In(src.bounds()) {
		return fmt.Errorf("directx: TextureCopy.SrcRect %v is outside the source %v", c.SrcRect, src.bounds())
	}
	rect := c.DstRect()
	if !rect.In(dst.bounds()) {
		return fmt.Errorf("directx: the destination rectangle %v is outside the destination %v", rect, dst.bounds())
	}
	srcFormat, _ := dxgiTextureFormat(src.desc.Format)
	dstFormat, _ := dxgiTextureFormat(dst.desc.Format)
	if !c.FlipY && srcFormat == dstFormat {
		box := rectBox(c.SrcRect)
		d.context.CopySubresourceRegion(unsafe.Pointer(dst.tex), 0, uint32(rect.Min.X), uint32(rect.Min.Y), 0,
			unsafe.Pointer(src.tex), 0, &box)
		return nil
	}
	return d.drawCopy(src, dst, c, rect)
}

// openCopyTexture returns the texture of t when it is an open texture of d. The field names t in the
// error.
func (d *Device3D) openCopyTexture(t gpu3d.Texture, field string) (*texture3D, error) {
	tex, ok := t.(*texture3D)
	if !ok || tex == nil || tex.dev != d || tex.tex == nil {
		return nil, fmt.Errorf("directx: %s is not an open texture of this device", field)
	}
	return tex, nil
}

// drawCopy copies the texels of c with one draw of copyHLSL into the destination rectangle rect. The
// textures are open, and the rectangles are inside them.
//
// The objects come before the first bind, so an error changes no binding. The draw unbinds its target,
// its shader resource, and its constant buffer, so it leaves the bindings as it found them.
func (d *Device3D) drawCopy(src, dst *texture3D, c gpu3d.TextureCopy, rect image.Rectangle) error {
	if dst.rtv == nil {
		return errors.New("directx: TextureCopy.Dst has no UsageRenderTarget, which a flip or a swap needs")
	}
	if src.srv == nil {
		return errors.New("directx: TextureCopy.Src has no UsageSampled, which a flip or a swap needs")
	}
	vs, ps, err := d.builtin(&d.copyShaders, copyHLSL)
	if err != nil {
		return err
	}
	rs, err := d.cachedRasterizer(builtinRasterizer)
	if err != nil {
		return err
	}
	bs, err := d.cachedBlend(blendDesc(gpu3d.Blend{WriteMask: 0xf}, true))
	if err != nil {
		return err
	}
	ds, err := d.cachedDepthStencil(depthStencilDesc(gpu3d.DepthStencil{}))
	if err != nil {
		return err
	}
	constants := copyMap(c)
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
	ctx.PSSetShaderResources(0, []*_ID3D11ShaderResourceView{src.srv})
	ctx.RSSetState(rs)
	ctx.OMSetBlendState(bs, nil, 0xffffffff)
	ctx.OMSetDepthStencilState(ds, 0)
	ctx.RSSetViewports([]_D3D11_VIEWPORT{{
		TopLeftX: float32(rect.Min.X),
		TopLeftY: float32(rect.Min.Y),
		Width:    float32(rect.Dx()),
		Height:   float32(rect.Dy()),
		MaxDepth: 1,
	}})
	ctx.OMSetRenderTargets([]*_ID3D11RenderTargetView{dst.rtv}, nil)
	ctx.Draw(3, 0)
	ctx.OMSetRenderTargets([]*_ID3D11RenderTargetView{nil}, nil)
	ctx.PSSetShaderResources(0, []*_ID3D11ShaderResourceView{nil})
	ctx.PSSetConstantBuffers(0, []*_ID3D11Buffer{nil})
	return nil
}
