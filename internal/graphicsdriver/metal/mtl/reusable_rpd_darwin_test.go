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

package mtl

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
)

var (
	sel_texture     = objc.RegisterName("texture")
	sel_loadAction  = objc.RegisterName("loadAction")
	sel_storeAction = objc.RegisterName("storeAction")
)

func TestReusableRenderPassDescriptorDirtyAndClearGating(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	device, err := CreateSystemDefaultDevice()
	if err != nil {
		t.Skipf("no Metal device: %v", err)
	}
	cq := device.NewCommandQueue()
	defer cq.Release()

	const size = 8
	colorTex := device.NewTextureWithDescriptor(TextureDescriptor{
		TextureType: TextureType2D,
		PixelFormat: PixelFormatRGBA8UNorm,
		Width:       size,
		Height:      size,
		StorageMode: StorageModeShared,
		Usage:       TextureUsageRenderTarget | TextureUsageShaderRead,
	})
	defer colorTex.Release()

	depthTex := device.NewTextureWithDescriptor(TextureDescriptor{
		TextureType: TextureType2D,
		PixelFormat: PixelFormatDepth32Float,
		Width:       size,
		Height:      size,
		StorageMode: StorageModePrivate,
		Usage:       TextureUsageRenderTarget,
	})
	defer depthTex.Release()

	stencilTex := device.NewTextureWithDescriptor(TextureDescriptor{
		TextureType: TextureType2D,
		PixelFormat: PixelFormatStencil8,
		Width:       size,
		Height:      size,
		StorageMode: StorageModePrivate,
		Usage:       TextureUsageRenderTarget,
	})
	defer stencilTex.Release()

	reusable := NewReusableRenderPassDescriptor()
	defer reusable.Release()

	readPixel0 := func() [4]byte {
		var px [4]byte
		if err := colorTex.GetBytes(px[:], 4, RegionMake2D(0, 0, 1, 1), 0); err != nil {
			t.Fatalf("GetBytes: %v", err)
		}
		return px
	}

	runPass := func(rpd RenderPassDescriptor, encode func(RenderCommandEncoder)) {
		cb := cq.CommandBuffer()
		rce := cb.RenderCommandEncoderWithReusableDescriptor(&reusable, rpd)
		if encode != nil {
			encode(rce)
		}
		rce.EndEncoding()
		cb.Commit()
		cb.WaitUntilCompleted()
	}

	// 1. 2D LoadActionLoad must not set clearColor or touch depth/stencil dirty flags.
	var rpd RenderPassDescriptor
	rpd.ColorAttachments[0] = RenderPassColorAttachmentDescriptor{
		RenderPassAttachmentDescriptor: RenderPassAttachmentDescriptor{
			LoadAction:  LoadActionLoad,
			StoreAction: StoreActionStore,
			Texture:     colorTex,
		},
		ClearColor: ClearColor{Red: 1, Green: 0, Blue: 0, Alpha: 1},
	}
	runPass(rpd, nil)
	if reusable.clearColorSet || reusable.clearDepthSet || reusable.depthDirty || reusable.stencilDirty {
		t.Fatalf("after 2D load pass: clearColorSet=%v clearDepthSet=%v depthDirty=%v stencilDirty=%v, want all false",
			reusable.clearColorSet, reusable.clearDepthSet, reusable.depthDirty, reusable.stencilDirty)
	}
	if got := cocoa.MsgSend0(reusable.colorAttachment0, sel_texture); got != 0 {
		t.Fatalf("colorAttachment0.texture not cleared after encoder creation: %#x", got)
	}

	// 2. 2D LoadActionClear with {0,0,0,0} must override Metal's default {0,0,0,1}.
	rpd.ColorAttachments[0].LoadAction = LoadActionClear
	rpd.ColorAttachments[0].ClearColor = ClearColor{Red: 0, Green: 0, Blue: 0, Alpha: 0}
	runPass(rpd, nil)
	if !reusable.clearColorSet || reusable.lastClearColor != (ClearColor{}) {
		t.Fatalf("after transparent clear: clearColorSet=%v lastClearColor=%+v", reusable.clearColorSet, reusable.lastClearColor)
	}
	if got := readPixel0(); got != [4]byte{0, 0, 0, 0} {
		t.Fatalf("transparent clear pixel = %v, want [0 0 0 0]", got)
	}

	// 3. 2D LoadActionClear with blue {0,0,1,1}.
	blue := ClearColor{Red: 0, Green: 0, Blue: 1, Alpha: 1}
	rpd.ColorAttachments[0].ClearColor = blue
	runPass(rpd, nil)
	if reusable.lastClearColor != blue {
		t.Fatalf("lastClearColor = %+v, want %+v", reusable.lastClearColor, blue)
	}
	if got := readPixel0(); got != [4]byte{0, 0, 255, 255} {
		t.Fatalf("blue clear pixel = %v, want [0 0 255 255]", got)
	}

	// 4. 2D LoadActionLoad with a different ClearColor must skip setClearColor (keeping lastClearColor=blue)
	// and preserve existing blue pixels.
	rpd.ColorAttachments[0].LoadAction = LoadActionLoad
	rpd.ColorAttachments[0].ClearColor = ClearColor{Red: 1, Green: 1, Blue: 0, Alpha: 1}
	runPass(rpd, nil)
	if reusable.lastClearColor != blue {
		t.Fatalf("LoadActionLoad overwrote lastClearColor to %+v, want %+v", reusable.lastClearColor, blue)
	}
	if got := readPixel0(); got != [4]byte{0, 0, 255, 255} {
		t.Fatalf("after LoadActionLoad pixel = %v, want [0 0 255 255]", got)
	}

	// 5. Compile a tiny depth-testing shader to verify real GPU depth clear/load across 3D/2D alternation.
	const depthTestMSL = `#include <metal_stdlib>
using namespace metal;
vertex float4 vs_main(uint vid [[vertex_id]], constant float& z [[buffer(0)]]) {
	float2 p = float2((vid == 1) ? 3.0 : -1.0, (vid == 2) ? 3.0 : -1.0);
	return float4(p, z, 1.0);
}
fragment float4 fs_main(constant float4& col [[buffer(0)]]) {
	return col;
}
`
	lib, err := device.NewLibraryWithSource(depthTestMSL, CompileOptions{})
	if err != nil {
		t.Fatalf("NewLibraryWithSource: %v", err)
	}
	defer lib.Release()
	vs, err := lib.NewFunctionWithName("vs_main")
	if err != nil {
		t.Fatalf("NewFunctionWithName vs: %v", err)
	}
	defer vs.Release()
	fs, err := lib.NewFunctionWithName("fs_main")
	if err != nil {
		t.Fatalf("NewFunctionWithName fs: %v", err)
	}
	defer fs.Release()

	rpld := RenderPipelineDescriptor{
		VertexFunction:             vs,
		FragmentFunction:           fs,
		DepthAttachmentPixelFormat: PixelFormatDepth32Float,
	}
	rpld.ColorAttachments[0].PixelFormat = PixelFormatRGBA8UNorm
	rpld.ColorAttachments[0].WriteMask = ColorWriteMaskAll
	rpsDepth, err := device.NewRenderPipelineStateWithDescriptor(rpld)
	if err != nil {
		t.Fatalf("NewRenderPipelineStateWithDescriptor: %v", err)
	}
	defer rpsDepth.Release()

	dssLess := device.NewDepthStencilStateWithDescriptor(DepthStencilDescriptor{
		DepthCompareFunction: CompareFunctionLess,
		DepthWriteEnabled:    true,
	})
	defer dssLess.Release()

	drawZ := func(rce RenderCommandEncoder, z float32, col [4]float32) {
		rce.SetRenderPipelineState(rpsDepth)
		rce.SetDepthStencilState(dssLess)
		rce.SetVertexBytes(unsafe.Pointer(&z), unsafe.Sizeof(z), 0)
		rce.SetFragmentBytes(unsafe.Pointer(&col), unsafe.Sizeof(col), 0)
		rce.DrawPrimitives(PrimitiveTypeTriangle, 0, 3)
	}

	// 6. 3D pass: clear depth to 0.5, clear color to black, draw green at z=0.75 (rejected) and red at z=0.25 (accepted).
	rpd3D := RenderPassDescriptor{
		ColorAttachments: [1]RenderPassColorAttachmentDescriptor{{
			RenderPassAttachmentDescriptor: RenderPassAttachmentDescriptor{
				LoadAction:  LoadActionClear,
				StoreAction: StoreActionStore,
				Texture:     colorTex,
			},
			ClearColor: ClearColor{Red: 0, Green: 0, Blue: 0, Alpha: 1},
		}},
		DepthAttachment: RenderPassDepthAttachment{
			RenderPassAttachmentDescriptor: RenderPassAttachmentDescriptor{
				LoadAction:  LoadActionClear,
				StoreAction: StoreActionStore,
				Texture:     depthTex,
			},
			ClearDepth: 0.5,
		},
	}
	runPass(rpd3D, func(rce RenderCommandEncoder) {
		drawZ(rce, 0.75, [4]float32{0, 1, 0, 1}) // > 0.5, fails
		drawZ(rce, 0.25, [4]float32{1, 0, 0, 1}) // < 0.5, passes
	})
	if !reusable.depthDirty || !reusable.clearDepthSet || reusable.lastClearDepth != 0.5 {
		t.Fatalf("after 3D clear(0.5): depthDirty=%v clearDepthSet=%v lastClearDepth=%v",
			reusable.depthDirty, reusable.clearDepthSet, reusable.lastClearDepth)
	}
	if got := cocoa.MsgSend0(reusable.depthAttachment, sel_texture); got != 0 {
		t.Fatalf("depthAttachment.texture not cleared after encoder creation: %#x", got)
	}
	if got := readPixel0(); got != [4]byte{255, 0, 0, 255} {
		t.Fatalf("3D pass depth 0.5 pixel = %v, want red [255 0 0 255]", got)
	}

	// 7. 3D pass with LoadActionLoad and ClearDepth=0: must keep lastClearDepth=0.5 and keep depth=0.25.
	rpd3DLoad := rpd3D
	rpd3DLoad.ColorAttachments[0].LoadAction = LoadActionLoad
	rpd3DLoad.DepthAttachment.LoadAction = LoadActionLoad
	rpd3DLoad.DepthAttachment.ClearDepth = 0.0
	runPass(rpd3DLoad, func(rce RenderCommandEncoder) {
		drawZ(rce, 0.4, [4]float32{0, 1, 0, 1}) // > 0.25, fails
	})
	if reusable.lastClearDepth != 0.5 {
		t.Fatalf("3D LoadActionLoad clobbered lastClearDepth to %v, want 0.5", reusable.lastClearDepth)
	}
	if got := readPixel0(); got != [4]byte{255, 0, 0, 255} {
		t.Fatalf("3D load pass pixel = %v, want red [255 0 0 255]", got)
	}

	// 8. Interleave a 2D pass (no depth): depthDirty resets to false, depth load/store reset to 0,
	// and lastClearDepth remains 0.5.
	runPass(rpd, nil)
	if reusable.depthDirty {
		t.Fatal("depthDirty remained true after attached->detached 2D pass")
	}
	if reusable.lastClearDepth != 0.5 {
		t.Fatalf("2D pass clobbered lastClearDepth to %v, want 0.5", reusable.lastClearDepth)
	}
	if la := LoadAction(cocoa.MsgSend0(reusable.depthAttachment, sel_loadAction)); la != LoadActionDontCare {
		t.Fatalf("depthAttachment.loadAction = %d after detach, want %d", la, LoadActionDontCare)
	}
	if sa := StoreAction(cocoa.MsgSend0(reusable.depthAttachment, sel_storeAction)); sa != StoreActionDontCare {
		t.Fatalf("depthAttachment.storeAction = %d after detach, want %d", sa, StoreActionDontCare)
	}

	// 9. Second 2D pass: depthDirty stays false.
	runPass(rpd, nil)
	if reusable.depthDirty {
		t.Fatal("depthDirty became true on second 2D pass")
	}

	// 10. Return to 3D with ClearDepth=1.0: z=0.75 must now pass.
	rpd3D.DepthAttachment.ClearDepth = 1.0
	runPass(rpd3D, func(rce RenderCommandEncoder) {
		drawZ(rce, 0.75, [4]float32{0, 1, 0, 1})
	})
	if !reusable.depthDirty || reusable.lastClearDepth != 1.0 {
		t.Fatalf("after 3D clear(1.0): depthDirty=%v lastClearDepth=%v", reusable.depthDirty, reusable.lastClearDepth)
	}
	if got := readPixel0(); got != [4]byte{0, 255, 0, 255} {
		t.Fatalf("3D pass depth 1.0 pixel = %v, want green [0 255 0 255]", got)
	}

	// 11. Stencil attach -> detach transition.
	rpdStencil := RenderPassDescriptor{
		ColorAttachments: [1]RenderPassColorAttachmentDescriptor{{
			RenderPassAttachmentDescriptor: RenderPassAttachmentDescriptor{
				LoadAction:  LoadActionLoad,
				StoreAction: StoreActionStore,
				Texture:     colorTex,
			},
		}},
		StencilAttachment: RenderPassStencilAttachment{
			RenderPassAttachmentDescriptor: RenderPassAttachmentDescriptor{
				LoadAction:  LoadActionClear,
				StoreAction: StoreActionStore,
				Texture:     stencilTex,
			},
		},
	}
	runPass(rpdStencil, nil)
	if !reusable.stencilDirty || reusable.depthDirty {
		t.Fatalf("after stencil pass: stencilDirty=%v depthDirty=%v, want true, false", reusable.stencilDirty, reusable.depthDirty)
	}
	if got := cocoa.MsgSend0(reusable.stencilAttachment, sel_texture); got != 0 {
		t.Fatalf("stencilAttachment.texture not cleared after encoder creation: %#x", got)
	}
	runPass(rpd, nil)
	if reusable.stencilDirty {
		t.Fatal("stencilDirty remained true after detach")
	}
	if la := LoadAction(cocoa.MsgSend0(reusable.stencilAttachment, sel_loadAction)); la != LoadActionDontCare {
		t.Fatalf("stencilAttachment.loadAction = %d after detach, want %d", la, LoadActionDontCare)
	}
	if sa := StoreAction(cocoa.MsgSend0(reusable.stencilAttachment, sel_storeAction)); sa != StoreActionDontCare {
		t.Fatalf("stencilAttachment.storeAction = %d after detach, want %d", sa, StoreActionDontCare)
	}
}

func TestDrawPrimitivesInstanced(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	device, err := CreateSystemDefaultDevice()
	if err != nil {
		t.Skipf("no Metal device: %v", err)
	}
	cq := device.NewCommandQueue()
	defer cq.Release()

	const instMSL = `#include <metal_stdlib>
using namespace metal;
struct RectInst {
	float4 ndc;
	float4 col;
};
struct Out {
	float4 pos [[position]];
	float4 col;
};
vertex Out vs_inst(uint vid [[vertex_id]], uint iid [[instance_id]], const device RectInst* rects [[buffer(0)]]) {
	RectInst r = rects[iid];
	float x = (vid & 1u) ? r.ndc.z : r.ndc.x;
	float y = (vid & 2u) ? r.ndc.w : r.ndc.y;
	Out o;
	o.pos = float4(x, y, 0.0, 1.0);
	o.col = r.col;
	return o;
}
fragment float4 fs_inst(Out in [[stage_in]]) {
	return in.col;
}
`
	lib, err := device.NewLibraryWithSource(instMSL, CompileOptions{})
	if err != nil {
		t.Fatalf("NewLibraryWithSource: %v", err)
	}
	defer lib.Release()
	vs, err := lib.NewFunctionWithName("vs_inst")
	if err != nil {
		t.Fatalf("vs_inst: %v", err)
	}
	defer vs.Release()
	fs, err := lib.NewFunctionWithName("fs_inst")
	if err != nil {
		t.Fatalf("fs_inst: %v", err)
	}
	defer fs.Release()

	rpld := RenderPipelineDescriptor{
		VertexFunction:   vs,
		FragmentFunction: fs,
	}
	rpld.ColorAttachments[0].PixelFormat = PixelFormatRGBA8UNorm
	rpld.ColorAttachments[0].WriteMask = ColorWriteMaskAll
	rps, err := device.NewRenderPipelineStateWithDescriptor(rpld)
	if err != nil {
		t.Fatalf("NewRenderPipelineStateWithDescriptor: %v", err)
	}
	defer rps.Release()

	const w, h = 16, 4
	tex := device.NewTextureWithDescriptor(TextureDescriptor{
		TextureType: TextureType2D,
		PixelFormat: PixelFormatRGBA8UNorm,
		Width:       w,
		Height:      h,
		StorageMode: StorageModeShared,
		Usage:       TextureUsageRenderTarget | TextureUsageShaderRead,
	})
	defer tex.Release()

	type rectInst struct {
		ndc [4]float32
		col [4]float32
	}
	// Four 4-pixel-wide vertical strips across x=[0..16). Draw only instances 1 and 2 via baseInstance=1.
	insts := [4]rectInst{
		{ndc: [4]float32{-1.0, -1.0, -0.5, 1.0}, col: [4]float32{1, 0, 0, 1}}, // x=[0,4): skipped
		{ndc: [4]float32{-0.5, -1.0, 0.0, 1.0}, col: [4]float32{0, 1, 0, 1}},  // x=[4,8): drawn
		{ndc: [4]float32{0.0, -1.0, 0.5, 1.0}, col: [4]float32{0, 0, 1, 1}},   // x=[8,12): drawn
		{ndc: [4]float32{0.5, -1.0, 1.0, 1.0}, col: [4]float32{1, 1, 0, 1}},   // x=[12,16): skipped
	}

	cb := cq.CommandBuffer()
	var rpd RenderPassDescriptor
	rpd.ColorAttachments[0] = RenderPassColorAttachmentDescriptor{
		RenderPassAttachmentDescriptor: RenderPassAttachmentDescriptor{
			LoadAction:  LoadActionClear,
			StoreAction: StoreActionStore,
			Texture:     tex,
		},
		ClearColor: ClearColor{},
	}
	rce := cb.RenderCommandEncoderWithDescriptor(rpd)
	rce.SetRenderPipelineState(rps)
	rce.SetVertexBytes(unsafe.Pointer(&insts[0]), unsafe.Sizeof(insts), 0)
	rce.DrawPrimitivesInstanced(PrimitiveTypeTriangleStrip, 0, 4, 2, 1)
	rce.EndEncoding()
	cb.Commit()
	cb.WaitUntilCompleted()

	pix := make([]byte, w*h*4)
	if err := tex.GetBytes(pix, w*4, RegionMake2D(0, 0, w, h), 0); err != nil {
		t.Fatalf("GetBytes: %v", err)
	}
	pixelAt := func(x, y int) [4]byte {
		off := (y*w + x) * 4
		return [4]byte(pix[off : off+4])
	}
	checks := []struct {
		x    int
		want [4]byte
	}{
		{2, [4]byte{0, 0, 0, 0}},      // instance 0 not drawn
		{6, [4]byte{0, 255, 0, 255}},  // instance 1 green
		{10, [4]byte{0, 0, 255, 255}}, // instance 2 blue
		{14, [4]byte{0, 0, 0, 0}},     // instance 3 not drawn
	}
	for _, c := range checks {
		if got := pixelAt(c.x, 2); got != c.want {
			t.Errorf("pixel(%d, 2) = %v, want %v", c.x, got, c.want)
		}
	}
}
