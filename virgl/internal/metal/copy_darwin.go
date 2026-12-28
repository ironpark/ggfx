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

package metal

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// copyMSL is the program of a texture copy with a flip or a swap of the R and B bytes. The vertex
// function makes one triangle from the vertex numbers 0 to 2, and the triangle covers the viewport,
// which is the destination rectangle. The fragment function reads one source texel without a filter.
// The first constant maps the destination texel (x, y) to the source texel
// (x + map.x, map.y + map.z * y). Metal reads and writes each texture in the order R, G, B, A whatever
// its byte order is, so the function swaps nothing itself.
const copyMSL = `#include <metal_stdlib>
using namespace metal;

struct CopyConstants {
    int4 map;
};

struct CopyVertex {
    float4 position [[position]];
};

vertex CopyVertex copyVertex(uint id [[vertex_id]]) {
    float2 p = float2(float((id << 1) & 2), float(id & 2));
    CopyVertex v;
    v.position = float4(p * 2.0 - 1.0, 0.0, 1.0);
    return v;
}

fragment float4 copyFragment(CopyVertex in [[stage_in]],
                             constant CopyConstants& constants [[buffer(0)]],
                             texture2d<float> copySource [[texture(0)]]) {
    int2 d = int2(in.position.xy);
    int4 map = constants.map;
    return copySource.read(uint2(uint(d.x + map.x), uint(map.y + map.z * d.y)), 0);
}
`

// copyMap returns the constants of copyMSL for the copy c. The fragment function gets the texel
// coordinates of the destination texture, not of the destination rectangle.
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

// CopyTexture copies the texels of c. A copy without a flip between two formats of one Metal format is
// a copy of a blit encoder. A flip, or a swap of the R and B bytes, draws with the built-in functions
// of copyMSL. That draw needs UsageSampled on the source and UsageRenderTarget on the destination.
func (d *DeviceMetal) CopyTexture(c gpu3d.TextureCopy) error {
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
		return fmt.Errorf("metal: TextureCopy.SrcRect %v is outside the source %v", c.SrcRect, src.bounds())
	}
	rect := c.DstRect()
	if !rect.In(dst.bounds()) {
		return fmt.Errorf("metal: the destination rectangle %v is outside the destination %v", rect, dst.bounds())
	}
	if !c.FlipY && src.format == dst.format {
		return d.do(func() error { return d.blitCopy(src, dst, c, rect) })
	}
	if dst.desc.Usage&gpu3d.UsageRenderTarget == 0 {
		return errors.New("metal: TextureCopy.Dst has no UsageRenderTarget, which a flip or a swap needs")
	}
	if src.desc.Usage&gpu3d.UsageSampled == 0 {
		return errors.New("metal: TextureCopy.Src has no UsageSampled, which a flip or a swap needs")
	}
	return d.do(func() error { return d.drawCopy(src, dst, c, rect) })
}

// openCopyTexture returns the texture of t when it is an open texture of d. The field names t in the
// error.
func (d *DeviceMetal) openCopyTexture(t gpu3d.Texture, field string) (*textureMetal, error) {
	tex, ok := t.(*textureMetal)
	if !ok || tex == nil || tex.dev != d || tex.tex.id == 0 {
		return nil, fmt.Errorf("metal: %s is not an open texture of this device", field)
	}
	return tex, nil
}

// blitCopy copies the texels of c with a blit encoder into the destination rectangle rect. The textures
// have one Metal format, and the rectangles are inside them.
func (d *DeviceMetal) blitCopy(src, dst *textureMetal, c gpu3d.TextureCopy, rect image.Rectangle) error {
	if err := d.resolve(src); err != nil {
		return err
	}
	if rect != dst.bounds() {
		if err := d.resolve(dst); err != nil {
			return err
		}
	}
	enc, err := d.blitEncoder()
	if err != nil {
		return err
	}
	if rect == dst.bounds() {
		// The copy writes every texel, so a clear before it shows nothing.
		dst.clear = pendingClear{}
	}
	enc.copyFromTextureToTexture(src.tex,
		mtlOrigin{x: uintptr(c.SrcRect.Min.X), y: uintptr(c.SrcRect.Min.Y)},
		mtlSize{width: uintptr(rect.Dx()), height: uintptr(rect.Dy()), depth: 1},
		dst.tex, mtlOrigin{x: uintptr(rect.Min.X), y: uintptr(rect.Min.Y)})
	src.used, dst.used = d.serial, d.serial
	d.blits++
	d.settle()
	return nil
}

// copyPipeline returns the pipeline state of copyMSL for a destination of the pixel format. The device
// keeps one for each format. It does not record a failure of the built-in functions, so the next copy
// compiles them again.
func (d *DeviceMetal) copyPipeline(format mtlPixelFormat) (mtlRenderPipelineState, error) {
	if state, ok := d.copyPipelines[format]; ok {
		return state, nil
	}
	text := textKey(sha256.Sum256([]byte(copyMSL)))
	vs, err := d.stageFunction(copyMSL, text, "copyVertex", mtlFunctionTypeVertex, nil)
	if err != nil {
		return mtlRenderPipelineState{}, limitError(fmt.Errorf("metal: built-in vertex shader: %w", err))
	}
	defer vs.release()
	fs, err := d.stageFunction(copyMSL, text, "copyFragment", mtlFunctionTypeFragment, nil)
	if err != nil {
		return mtlRenderPipelineState{}, limitError(fmt.Errorf("metal: built-in fragment shader: %w", err))
	}
	defer fs.release()
	var state mtlRenderPipelineState
	err = d.linkQuarantined([]textKey{text}, func() *mtlError {
		var merr *mtlError
		state, merr = d.linkCopy(d.dev, &mtlRenderPipelineDescriptor{
			vertexFunction:   vs,
			fragmentFunction: fs,
			colorAttachment:  colorAttachmentOf(gpu3d.Blend{WriteMask: 0xf}, format, true),
		})
		return merr
	})
	if err != nil {
		return mtlRenderPipelineState{}, limitError(fmt.Errorf("metal: built-in pipeline state: %w", err))
	}
	d.copyPipelines[format] = state
	return state, nil
}

// drawCopy copies the texels of c with one draw of copyMSL into the destination rectangle rect. The
// textures are open, and the rectangles are inside them. The pass loads the destination and stores it,
// so the texels outside the rectangle stay.
//
// Every step that can fail runs before dst.clear or the render pass is touched, so a failed copy leaves
// the destination unchanged. The pass ends with the draw, so no later draw inherits its bindings.
func (d *DeviceMetal) drawCopy(src, dst *textureMetal, c gpu3d.TextureCopy, rect image.Rectangle) error {
	state, err := d.copyPipeline(dst.format)
	if err != nil {
		return err
	}
	if err := d.resolve(src); err != nil {
		return err
	}
	d.endEncoding()
	if d.encoders >= maxCommandEncoders {
		d.flush()
		if d.lost != nil {
			return d.lost
		}
	}
	constants := copyMap(c)
	block, n, err := d.ring.block(1, constants[:], len(constants), d.serial)
	if err != nil {
		return err
	}
	d.pendingBytes += n
	savedClear := dst.clear
	if rect == dst.bounds() {
		// The draw writes every texel. The clear to 0 stays as the load action, which costs a GPU of
		// Apple less than a load of the old texels.
		dst.clear = pendingClear{color: true}
	}
	if err := d.renderPassFor(dst, nil); err != nil {
		dst.clear = savedClear
		return err
	}

	enc := d.pass.enc
	enc.setRenderPipelineState(state)
	enc.setViewport(mtlViewport{
		originX: float64(rect.Min.X),
		originY: float64(rect.Min.Y),
		width:   float64(rect.Dx()),
		height:  float64(rect.Dy()),
		zfar:    1,
	})
	// Metal does not promise to clip the triangle to the viewport, so the scissor is the rectangle too.
	enc.setScissorRect(mtlScissorRect{
		x:      uintptr(rect.Min.X),
		y:      uintptr(rect.Min.Y),
		width:  uintptr(rect.Dx()),
		height: uintptr(rect.Dy()),
	})
	enc.setFragmentBuffer(block.chunk.buf, block.off, fragmentConstantSlot)
	enc.setFragmentTexture(src.sampled(), 0)
	enc.drawPrimitives(mtlPrimitiveTypeTriangle, 0, 3, 1, 0)
	src.used, dst.used = d.serial, d.serial
	d.draws++
	d.endEncoding()
	d.settle()
	return nil
}
