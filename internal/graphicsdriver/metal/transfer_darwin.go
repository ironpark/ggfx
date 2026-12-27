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
	"fmt"
	"image"
	"structs"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
)

// Pixel uploads, the copy of the last presented frame into a kept drawable and, with unified
// memory, pixel readback are render passes, not blits. On Apple Silicon a process that encodes
// MTLBlitCommandEncoders makes the AGX driver keep a separate Blit/Compute shared memory pool of
// about 200 MB as "graphics" footprint for as long as it keeps rendering; currentAllocatedSize
// does not count it. A render pass orders with draws as a blit encoder does and keeps the
// destination texture private (and so compressed).
//
// An upload draws a quad over each region whose fragments read their pixel from the staging
// buffer; a copy draws a triangle over the destination, scissored to each rectangle, whose
// fragments read the pixel of the source at an offset from theirs. Fragment positions are pixel
// centers in a framebuffer whose origin is the top left, so uint(position.xy) is the pixel
// written, as a blit would address it.
const transferMSL = `#include <metal_stdlib>
using namespace metal;

struct ggfx_upload_params {
	float4 ndc_rect;
	uint2 origin;
	uint bytes_per_row;
	uint pad;
};

vertex float4 ggfx_upload_vs(uint vid [[vertex_id]], constant ggfx_upload_params& p [[buffer(1)]]) {
	float x = (vid & 1u) ? p.ndc_rect.z : p.ndc_rect.x;
	float y = (vid & 2u) ? p.ndc_rect.w : p.ndc_rect.y;
	return float4(x, y, 0.0, 1.0);
}

// Rows of RGBA8 pixels are 4-byte aligned: a region's staged rows start at a 16-byte aligned
// offset and are 4 * width bytes long.
fragment float4 ggfx_upload_rgba8_fs(float4 pos [[position]], const device uchar4* src [[buffer(0)]], constant ggfx_upload_params& p [[buffer(1)]]) {
	uint2 xy = uint2(pos.xy) - p.origin;
	return float4(src[xy.y * (p.bytes_per_row / 4u) + xy.x]) * (1.0 / 255.0);
}

fragment float4 ggfx_upload_r8_fs(float4 pos [[position]], const device uchar* src [[buffer(0)]], constant ggfx_upload_params& p [[buffer(1)]]) {
	uint2 xy = uint2(pos.xy) - p.origin;
	return float4(float(src[xy.y * p.bytes_per_row + xy.x]) * (1.0 / 255.0), 0.0, 0.0, 1.0);
}

vertex float4 ggfx_copy_vs(uint vid [[vertex_id]]) {
	return float4((vid == 1u) ? 3.0 : -1.0, (vid == 2u) ? 3.0 : -1.0, 0.0, 1.0);
}

fragment float4 ggfx_copy_fs(float4 pos [[position]], texture2d<float> src [[texture(0)]], constant int2& offset [[buffer(0)]]) {
	return src.read(uint2(int2(pos.xy) + offset));
}
`

// uploadParams is ggfx_upload_params.
type uploadParams struct {
	_           structs.HostLayout
	ndcRect     [4]float32
	originX     uint32
	originY     uint32
	bytesPerRow uint32
	_           uint32
}

// Buffer indices of transferMSL.
const (
	transferSourceBufferIndex = 0
	transferParamsBufferIndex = 1
	transferOffsetBufferIndex = 0
)

// transferKind is what a transfer pipeline does.
type transferKind uint8

const (
	transferUpload transferKind = iota
	transferCopy
)

type transferPipelineKey struct {
	kind   transferKind
	format mtl.PixelFormat
}

// transferPipeline returns the pipeline that does kind into a color attachment of format.
func (g *Graphics) transferPipeline(kind transferKind, format mtl.PixelFormat) (mtl.RenderPipelineState, error) {
	key := transferPipelineKey{kind: kind, format: format}
	if rps, ok := g.transferPipelines[key]; ok {
		return rps, nil
	}
	if g.transferLib == (mtl.Library{}) {
		lib, err := g.device.NewLibraryWithSource(transferMSL, mtl.CompileOptions{})
		if err != nil {
			return mtl.RenderPipelineState{}, fmt.Errorf("metal: compiling the transfer library failed: %w", err)
		}
		g.transferLib = lib
	}
	vsName, fsName := "ggfx_copy_vs", "ggfx_copy_fs"
	if kind == transferUpload {
		vsName, fsName = "ggfx_upload_vs", "ggfx_upload_rgba8_fs"
		if format == mtl.PixelFormatR8UNorm {
			fsName = "ggfx_upload_r8_fs"
		}
	}
	vs, err := g.transferLib.NewFunctionWithName(vsName)
	if err != nil {
		return mtl.RenderPipelineState{}, fmt.Errorf("metal: transfer function %s: %w", vsName, err)
	}
	defer vs.Release()
	fs, err := g.transferLib.NewFunctionWithName(fsName)
	if err != nil {
		return mtl.RenderPipelineState{}, fmt.Errorf("metal: transfer function %s: %w", fsName, err)
	}
	defer fs.Release()

	rpd := mtl.RenderPipelineDescriptor{
		VertexFunction:   vs,
		FragmentFunction: fs,
	}
	rpd.ColorAttachments[0].PixelFormat = format
	rpd.ColorAttachments[0].WriteMask = mtl.ColorWriteMaskAll
	rps, err := g.device.NewRenderPipelineStateWithDescriptor(rpd)
	if err != nil {
		return mtl.RenderPipelineState{}, fmt.Errorf("metal: transfer pipeline (%d, %d): %w", kind, format, err)
	}
	if g.transferPipelines == nil {
		g.transferPipelines = map[transferPipelineKey]mtl.RenderPipelineState{}
	}
	g.transferPipelines[key] = rps
	return rps, nil
}

// releaseTransfer releases the transfer library and pipelines.
func (g *Graphics) releaseTransfer() {
	for k, rps := range g.transferPipelines {
		rps.Release()
		delete(g.transferPipelines, k)
	}
	g.transferPipelines = nil
	if g.transferLib != (mtl.Library{}) {
		g.transferLib.Release()
		g.transferLib = mtl.Library{}
	}
}

// encodeUpload encodes a render pass that writes the pixels of args, staged in buf from offset
// as WritePixels lays them out, into dst's texture. No encoder may be open.
func (g *Graphics) encodeUpload(dst *Image, buf mtl.Buffer, offset uintptr, args []graphicsdriver.PixelsArgs) error {
	rps, err := g.transferPipeline(transferUpload, dst.colorPixelFormat())
	if err != nil {
		return err
	}
	w, h := dst.internalSize()

	var rpd mtl.RenderPassDescriptor
	rpd.ColorAttachments[0].LoadAction = mtl.LoadActionLoad
	if len(args) == 1 && args[0].Region.Eq(image.Rect(0, 0, w, h)) {
		// The upload writes every pixel.
		rpd.ColorAttachments[0].LoadAction = mtl.LoadActionDontCare
	}
	rpd.ColorAttachments[0].StoreAction = mtl.StoreActionStore
	rpd.ColorAttachments[0].Texture = dst.texture
	rce := g.renderCommandEncoder(rpd)
	rce.SetViewport(mtl.Viewport{Width: float64(w), Height: float64(h), ZFar: 1})
	rce.SetRenderPipelineState(rps)

	bpp := dst.format.BytesPerPixel()
	o := offset
	for _, a := range args {
		if len(a.Pixels) == 0 {
			continue
		}
		r := a.Region
		p := &g.uploadParams
		*p = uploadParams{
			ndcRect: [4]float32{
				2*float32(r.Min.X)/float32(w) - 1,
				1 - 2*float32(r.Min.Y)/float32(h),
				2*float32(r.Max.X)/float32(w) - 1,
				1 - 2*float32(r.Max.Y)/float32(h),
			},
			originX:     uint32(r.Min.X),
			originY:     uint32(r.Min.Y),
			bytesPerRow: uint32(bpp * r.Dx()),
		}
		// The offset is 16-byte aligned, which a device buffer argument needs at most.
		rce.SetFragmentBuffer(buf, int(o), transferSourceBufferIndex)
		rce.SetVertexBytes(unsafe.Pointer(p), unsafe.Sizeof(*p), transferParamsBufferIndex)
		rce.SetFragmentBytes(unsafe.Pointer(p), unsafe.Sizeof(*p), transferParamsBufferIndex)
		// The quad covers the region exactly; the scissor keeps rasterization from straying a
		// pixel past it.
		rce.SetScissorRect(mtl.ScissorRect{X: r.Min.X, Y: r.Min.Y, Width: r.Dx(), Height: r.Dy()})
		rce.DrawPrimitives(mtl.PrimitiveTypeTriangleStrip, 0, 4)
		o += alignUploadOffset(uintptr(len(a.Pixels)))
	}
	rce.EndEncoding()
	return nil
}

// encodeTextureCopy encodes a render pass that copies rects of dst from src: the pixel at p of
// dst from the one at p.Add(offset) of src. No encoder may be open.
func (g *Graphics) encodeTextureCopy(src, dst mtl.Texture, rects []image.Rectangle, offset image.Point) error {
	return g.encodeTextureCopySized(src, dst, dst.Width(), dst.Height(), rects, offset)
}

// encodeTextureCopySized is encodeTextureCopy when the caller already knows dst's immutable
// dimensions, avoiding extra Width()/Height() objc_msgSend calls.
func (g *Graphics) encodeTextureCopySized(src, dst mtl.Texture, dstW, dstH int, rects []image.Rectangle, offset image.Point) error {
	rps, err := g.transferPipeline(transferCopy, dst.PixelFormat())
	if err != nil {
		return err
	}
	bounds := image.Rect(0, 0, dstW, dstH)

	var rpd mtl.RenderPassDescriptor
	rpd.ColorAttachments[0].LoadAction = mtl.LoadActionLoad
	if len(rects) == 1 && bounds.In(rects[0]) {
		// The copy writes every pixel.
		rpd.ColorAttachments[0].LoadAction = mtl.LoadActionDontCare
	}
	rpd.ColorAttachments[0].StoreAction = mtl.StoreActionStore
	rpd.ColorAttachments[0].Texture = dst
	rce := g.renderCommandEncoder(rpd)
	rce.SetViewport(mtl.Viewport{Width: float64(bounds.Dx()), Height: float64(bounds.Dy()), ZFar: 1})
	rce.SetRenderPipelineState(rps)
	rce.SetFragmentTexture(src, 0)
	o := &g.copyOffset
	*o = [2]int32{int32(offset.X), int32(offset.Y)}
	rce.SetFragmentBytes(unsafe.Pointer(o), unsafe.Sizeof(*o), transferOffsetBufferIndex)
	for _, r := range rects {
		r = r.Intersect(bounds)
		if r.Empty() {
			continue
		}
		rce.SetScissorRect(mtl.ScissorRect{X: r.Min.X, Y: r.Min.Y, Width: r.Dx(), Height: r.Dy()})
		rce.DrawPrimitives(mtl.PrimitiveTypeTriangle, 0, 3)
	}
	rce.EndEncoding()
	return nil
}

// encodeReadback encodes render passes that copy the regions of args from src into buf, laid out
// as ReadPixels reads them: each into a linear texture of src's format over buf. No encoder may
// be open.
func (g *Graphics) encodeReadback(src mtl.Texture, buf mtl.Buffer, align uintptr, bpp int, args []graphicsdriver.PixelsArgs) error {
	format := src.PixelFormat()
	var o uintptr
	for _, arg := range args {
		r := arg.Region
		if r.Empty() {
			continue
		}
		bpr := alignUp(uintptr(bpp*r.Dx()), align)
		dst := buf.NewTextureWithDescriptor(mtl.TextureDescriptor{
			TextureType: mtl.TextureType2D,
			PixelFormat: format,
			Width:       r.Dx(),
			Height:      r.Dy(),
			StorageMode: mtl.StorageModeShared,
			Usage:       mtl.TextureUsageRenderTarget,
		}, int(o), int(bpr))
		if dst == (mtl.Texture{}) {
			return fmt.Errorf("metal: newTextureWithDescriptor(%dx%d) on the readback buffer failed", r.Dx(), r.Dy())
		}
		// The command buffer keeps dst for as long as it needs it.
		all := [...]image.Rectangle{image.Rect(0, 0, r.Dx(), r.Dy())}
		err := g.encodeTextureCopySized(src, dst, r.Dx(), r.Dy(), all[:], r.Min)
		dst.Release()
		if err != nil {
			return err
		}
		o += alignUp(bpr*uintptr(r.Dy()), align)
	}
	return nil
}
