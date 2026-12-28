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

//go:build linux && (amd64 || arm64)

package vulkan

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"sync"

	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/spirv"
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// copyWGSL is the program of a texture copy with a flip or a swap of the R and B bytes. The vertex
// function makes one triangle from the vertex numbers 0 to 2, and the triangle covers the viewport,
// which is the destination rectangle. The fragment function loads one source texel without a sampler.
// The first constant maps the destination texel (x, y) to the source texel
// (x + map.x, map.y + map.z * y). Vulkan reads and writes each image in the order R, G, B, A whatever
// its byte order is, so the function swaps nothing itself.
const copyWGSL = `
struct CopyConstants {
	map: vec4<i32>,
}

@group(0) @binding(0) var<uniform> constants: CopyConstants;
@group(0) @binding(1) var copy_source: texture_2d<f32>;

@vertex
fn copy_vs(@builtin(vertex_index) id: u32) -> @builtin(position) vec4<f32> {
	let p = vec2<f32>(f32((id << 1u) & 2u), f32(id & 2u));
	return vec4<f32>(p * 2.0 - 1.0, 0.0, 1.0);
}

@fragment
fn copy_fs(@builtin(position) position: vec4<f32>) -> @location(0) vec4<f32> {
	let d = vec2<i32>(position.xy);
	let m = constants.map;
	return textureLoad(copy_source, vec2<i32>(d.x + m.x, m.y + m.z * d.y), 0);
}
`

// Names of the entry points of copyWGSL.
const (
	copyVertexEntry   = "copy_vs"
	copyFragmentEntry = "copy_fs"
)

// copyProgram holds the SPIR-V modules of copyWGSL and the names of their entry points.
type copyProgram struct {
	vs, fs           []uint32
	vsEntry, fsEntry string
}

// copyModules returns the modules of copyWGSL. The process translates the text once.
var copyModules = sync.OnceValues(func() (*copyProgram, error) {
	p := &copyProgram{}
	var err error
	if p.vs, p.vsEntry, err = compileCopyStage(ir.StageVertex, copyVertexEntry); err != nil {
		return nil, err
	}
	if p.fs, p.fsEntry, err = compileCopyStage(ir.StageFragment, copyFragmentEntry); err != nil {
		return nil, err
	}
	return p, nil
})

// compileCopyStage translates one stage of copyWGSL to a SPIR-V 1.6 module. The resources of the text
// get the descriptor set of the fragment stage, with the constants at the binding 0 and the texture at
// the binding 1, as the modules of the decoder have them. A panic of the translator is an error.
func compileCopyStage(stage ir.ShaderStage, entry string) (words []uint32, name string, err error) {
	defer func() {
		if r := recover(); r != nil {
			words, name = nil, ""
			err = fmt.Errorf("vulkan: built-in shader: translator panic: %v", r)
		}
	}()
	module, _, err := wgsl.Parse(copyWGSL, wgsl.ParseOptions{})
	if err != nil {
		return nil, "", fmt.Errorf("vulkan: built-in shader: %w", err)
	}
	if _, err := valid.Validate(module, valid.Options{}); err != nil {
		return nil, "", fmt.Errorf("vulkan: built-in shader: %w", err)
	}
	policy := backend.BoundsCheckReadZeroSkipWrite
	code, info, err := spirv.Compile(module, spirv.Options{
		Version:                  spirv.Version{Major: 1, Minor: 6},
		ForcePointSize:           true,
		DemoteToHelperInvocation: true,
		BoundsCheckPolicies:      backend.BoundsCheckPolicies{Index: policy, Buffer: policy, ImageLoad: policy, BindingArray: policy},
		BindingMap: map[ir.ResourceBinding]spirv.BindingInfo{
			{Group: 0, Binding: 0}: {DescriptorSet: 1, Binding: 0},
			{Group: 0, Binding: 1}: {DescriptorSet: 1, Binding: 1},
		},
		EntryPoint: &backend.EntryPointSelector{Stage: stage, Name: entry},
	})
	if err != nil {
		return nil, "", fmt.Errorf("vulkan: built-in shader: %w", err)
	}
	if words, err = spirvWords(string(code)); err != nil {
		return nil, "", fmt.Errorf("vulkan: built-in shader: %w", err)
	}
	if name = info.EntryPointNames[entry]; name == "" {
		return nil, "", fmt.Errorf("vulkan: built-in shader: entry point %s has no SPIR-V name", entry)
	}
	return words, name, nil
}

// copyMap returns the constants of copyWGSL for the copy c. The fragment function gets the texel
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

// CopyTexture copies the texels of c. A copy without a flip between two formats of one Vulkan format
// is a vkCmdCopyImage. A flip, or a swap of the R and B bytes, draws with the built-in functions of
// copyWGSL. That draw needs UsageSampled on the source and UsageRenderTarget on the destination.
func (d *DeviceVulkan) CopyTexture(c gpu3d.TextureCopy) error {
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
		return fmt.Errorf("vulkan: TextureCopy.SrcRect %v is outside the source %v", c.SrcRect, src.bounds())
	}
	rect := c.DstRect()
	if !rect.In(dst.bounds()) {
		return fmt.Errorf("vulkan: the destination rectangle %v is outside the destination %v", rect, dst.bounds())
	}
	if !c.FlipY && src.format == dst.format {
		return d.blitCopy(src, dst, c, rect)
	}
	if dst.desc.Usage&gpu3d.UsageRenderTarget == 0 {
		return errors.New("vulkan: TextureCopy.Dst has no UsageRenderTarget, which a flip or a swap needs")
	}
	if src.desc.Usage&gpu3d.UsageSampled == 0 {
		return errors.New("vulkan: TextureCopy.Src has no UsageSampled, which a flip or a swap needs")
	}
	return d.drawCopy(src, dst, c, rect)
}

// openCopyTexture returns the texture of t when it is an open texture of d. The field names t in the
// error.
func (d *DeviceVulkan) openCopyTexture(t gpu3d.Texture, field string) (*textureVulkan, error) {
	tex, ok := t.(*textureVulkan)
	if !ok || tex == nil || tex.dev != d || tex.closed {
		return nil, fmt.Errorf("vulkan: %s is not an open texture of this device", field)
	}
	return tex, nil
}

// blitCopy copies the texels of c with vkCmdCopyImage into the destination rectangle rect. The
// textures have one Vulkan format, and the rectangles are inside them.
func (d *DeviceVulkan) blitCopy(src, dst *textureVulkan, c gpu3d.TextureCopy, rect image.Rectangle) error {
	if err := d.resolve(src); err != nil {
		return err
	}
	if rect != dst.bounds() {
		if err := d.resolve(dst); err != nil {
			return err
		}
	}
	if err := d.transfer(); err != nil {
		return err
	}
	if rect == dst.bounds() {
		// The copy writes every texel, so a clear before it shows nothing.
		dst.clear = pendingClear{}
	}
	d.transition(src, useTransferSrc)
	d.transition(dst, useTransferDst)
	layers := vkImageSubresourceLayers{aspectMask: vkImageAspectColorBit, layerCount: 1}
	d.copies[0] = vkImageCopy{
		srcSubresource: layers,
		srcOffset:      vkOffset3D{x: int32(c.SrcRect.Min.X), y: int32(c.SrcRect.Min.Y)},
		dstSubresource: layers,
		dstOffset:      vkOffset3D{x: int32(rect.Min.X), y: int32(rect.Min.Y)},
		extent:         vkExtent3D{width: uint32(rect.Dx()), height: uint32(rect.Dy()), depth: 1},
	}
	d.dev.cmdCopyImage(d.cb, src.image, vkImageLayoutTransferSrcOptimal, dst.image, vkImageLayoutTransferDstOptimal, d.copies[:])
	src.used, dst.used = d.serial, d.serial
	d.blits++
	d.settle()
	return nil
}

// copyPipeline returns the pipeline of copyWGSL for a destination of the format. The device keeps one
// for each format. It does not record a failure of the built-in functions, so the next copy creates
// the pipeline again.
func (d *DeviceVulkan) copyPipeline(format vkFormat) (vkPipeline, error) {
	if pipeline, ok := d.copyPipelines[format]; ok {
		return pipeline, nil
	}
	program, err := copyModules()
	if err != nil {
		return 0, limitError(err)
	}
	recipe := &pipelineRecipe{
		vs:          program.vs,
		fs:          program.fs,
		vsEntry:     cString(program.vsEntry),
		fsEntry:     cString(program.fsEntry),
		topology:    vkPrimitiveTopologyTriangleList,
		blend:       blendAttachmentOf(gpu3d.Blend{WriteMask: 0xf}, true),
		colorFormat: format,
	}
	var strides [maxVertexSlots]uint32
	pipeline, err := d.buildPipeline(recipe, &strides)
	if err != nil {
		if d.lost != nil {
			return 0, d.lost
		}
		return 0, limitError(fmt.Errorf("vulkan: built-in %w", err))
	}
	d.copyPipelines[format] = pipeline
	return pipeline, nil
}

// drawCopy copies the texels of c with one draw of copyWGSL into the destination rectangle rect. The
// textures are open, and the rectangles are inside them. The rendering loads the destination and
// stores it, so the texels outside the rectangle stay.
//
// Every step that can fail runs before dst.clear or the rendering is touched, so a failed copy leaves
// the destination unchanged. The rendering ends with the draw.
func (d *DeviceVulkan) drawCopy(src, dst *textureVulkan, c gpu3d.TextureCopy, rect image.Rectangle) error {
	pipeline, err := d.copyPipeline(dst.format)
	if err != nil {
		return err
	}
	if err := d.prepareSampled(d.blank); err != nil {
		return err
	}
	if err := d.prepareSampled(src); err != nil {
		return err
	}
	d.endPass()
	if d.encoders >= maxCommandEncoders {
		d.flush()
	}
	if err := d.commands(); err != nil {
		return err
	}
	// The command buffer of the rendering is open, so no submit comes between the constants, the
	// descriptor sets, and the draw that reads them.
	constants := copyMap(c)
	chunk, buffer, offset, err := d.stageConstants(1, constants[:], len(constants))
	if err != nil {
		return err
	}
	want := drawState{
		pipeline:  pipeline,
		cull:      vkCullModeNone,
		frontFace: vkFrontFaceClockwise,
		// The fragment function reads the texel coordinates of the destination, so the viewport has no
		// flip.
		viewport: vkViewport{
			x:        float32(rect.Min.X),
			y:        float32(rect.Min.Y),
			width:    float32(rect.Dx()),
			height:   float32(rect.Dy()),
			maxDepth: 1,
		},
		// Vulkan clips the triangle to the viewport with its corners at fractions of a texel at best, so
		// the scissor is the rectangle too.
		scissor: vkRect2D{
			offset: vkOffset2D{x: int32(rect.Min.X), y: int32(rect.Min.Y)},
			extent: vkExtent2D{width: uint32(rect.Dx()), height: uint32(rect.Dy())},
		},
		depthFunc:  vkCompareOpAlways,
		front:      d.bound.front,
		back:       d.bound.back,
		readMask:   d.bound.readMask,
		writeMask:  d.bound.writeMask,
		stencilRef: d.bound.stencilRef,
	}
	var vs, fs stageBinding
	fs.textures[0], fs.samplers[0] = src, d.blankSampler
	if want.sets[0], err = d.stageDescriptors(0, d.zeroID, d.zero, &vs); err != nil {
		return err
	}
	if want.sets[1], err = d.stageDescriptors(1, chunk, buffer, &fs); err != nil {
		return err
	}
	want.offsets[1] = offset
	if rect == dst.bounds() {
		// The draw writes every texel. The clear to 0 stays as the load operation, which costs a GPU
		// with tiles less than a load of the old texels.
		dst.clear = pendingClear{color: true}
	}
	d.encoders++
	d.beginPass(dst, nil)
	d.apply(&want)
	d.dev.cmdDraw(d.cb, 3, 1, 0, 0)
	src.used, dst.used = d.serial, d.serial
	d.draws++
	d.endPass()
	d.settle()
	return nil
}
