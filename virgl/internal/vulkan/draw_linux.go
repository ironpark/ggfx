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
	"errors"
	"fmt"
	"image"
	"math"
	"slices"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// maxVertexSlots is the number of vertex buffer indexes. Attribute.Buffer is below it.
const maxVertexSlots = 16

var _ gpu3d.Pipeline = (*pipelineVulkan)(nil)

// The dynamic states of each pipeline of a device. A draw sets them, so they are no part of the key of
// a pipeline of the decoder. Each pipeline declares the same ones, also the pipeline of a texture copy,
// so a state that one draw of a command buffer set holds for the next pipeline. The stride of the
// vertex buffers is one more dynamic state of some pipelines, see pipelineVulkan.
var dynamicStates = []uint32{
	vkDynamicStateViewport, vkDynamicStateScissor, vkDynamicStateCullMode, vkDynamicStateFrontFace,
	vkDynamicStateDepthTestEnable, vkDynamicStateDepthWriteEnable, vkDynamicStateDepthCompareOp,
	vkDynamicStateStencilTestEnable, vkDynamicStateStencilOp, vkDynamicStateStencilCompareMask,
	vkDynamicStateStencilWriteMask, vkDynamicStateStencilReference,
}

// pipelineRecipe is what the device needs to create a Vulkan pipeline: the modules, the vertex input
// without the strides, and the fixed state.
type pipelineRecipe struct {
	vs, fs           []uint32 // the words of the modules
	vsEntry, fsEntry []byte   // the entry point names as C strings
	// bindings holds the vertex buffer bindings in the order of their indexes. The stride of each one
	// comes from the variant.
	bindings    []vkVertexInputBindingDescription
	attributes  []vkVertexInputAttributeDescription
	divisors    []vkVertexInputBindingDivisorDescription
	topology    uint32 // a vkPrimitiveTopology value
	blend       vkPipelineColorBlendAttachmentState
	colorFormat vkFormat
	depthFormat vkFormat // 0 for a pipeline without a depth target
	// dynamicStride tells that the stride of each vertex buffer is a dynamic state.
	dynamicStride bool
}

// pipelineVariant is one Vulkan pipeline of a pipelineVulkan: the pipeline for one stride of each
// vertex buffer.
type pipelineVariant struct {
	strides [maxVertexSlots]uint32
	handle  vkPipeline
	// used is the number of the last command buffer with a draw of the variant, or 0, and tick orders
	// the variants by their last draw.
	used uint64
	tick uint64
}

// pipelineVulkan is a pipeline with the fixed state that a draw sets on the command buffer. It
// implements gpu3d.Pipeline. A Vulkan pipeline holds the target format, the blend state, and the
// topology, so a draw needs a target of that format and that topology.
//
// # Strides
//
// Vulkan has one dynamic state for the strides of all vertex buffers, and it refuses a dynamic stride
// that is above 0 and below the end of an attribute of its buffer. So a pipeline is one of two kinds:
//
//   - A descriptor without a static stride gives one Vulkan pipeline with the dynamic stride. A draw
//     gives each stride, which is 0 or at least the end of the attributes of its buffer.
//   - A descriptor with a static stride gives Vulkan pipelines that hold each stride. The buffers
//     without a static stride still take their stride from the draw, so the pipeline has one variant
//     for each set of strides that its draws use, at most maxPipelineVariants at a time. It keeps the
//     modules for the next variant.
type pipelineVulkan struct {
	dev    *DeviceVulkan
	closed bool
	// targetFormat is the format of the target of each draw, hasDepth tells that each draw has a depth
	// target, and topology is the topology of each draw.
	targetFormat gpu3d.Format
	hasDepth     bool
	topology     gpu3d.Topology
	cull         uint32 // a vkCullMode value
	frontFace    uint32 // a vkFrontFace value
	scissor      bool
	attrs        []gpu3d.Attribute

	// ends holds, for each vertex buffer index, the largest Offset plus Format.Size of the attributes
	// that read the buffer. Zero means that no attribute reads it.
	ends [maxVertexSlots]int
	// divisors holds the divisor of the attributes of each vertex buffer index. Zero is data of each
	// vertex. gpu3d.PipelineDesc.Validate gives the attributes of one buffer one divisor.
	divisors [maxVertexSlots]int
	// static holds the static stride of each vertex buffer index that an attribute reads, or 0.
	static [maxVertexSlots]int

	// vsConstants and fsConstants are the bytes of constants that the two stages read, 0 for none.
	vsConstants, fsConstants int

	// variants holds the Vulkan pipelines. A pipeline without a static stride has one.
	variants []pipelineVariant
	// recipe is nil for a pipeline without a static stride, which creates no other variant.
	recipe *pipelineRecipe
	clock  uint64
}

// hasConstantBlendFactor reports whether a factor of b reads the blend color. A DrawCall has no blend
// color, so NewPipeline refuses such a factor.
func hasConstantBlendFactor(b gpu3d.Blend) bool {
	for _, f := range []uint8{b.SrcRGB, b.DstRGB, b.SrcA, b.DstA} {
		switch f {
		case 7, 8, 0x17, 0x18:
			return true
		}
	}
	return false
}

// vertexFormatOf returns the Vulkan format of a vertex format. FormatRG16Uint gives an integer format,
// so the vertex shader reads unsigned integers. Vulkan fills the components that a format does not
// have with (0, 0, 0, 1).
func vertexFormatOf(f gpu3d.Format) (vkFormat, error) {
	switch f {
	case gpu3d.FormatR32F:
		return vkFormatR32Sfloat, nil
	case gpu3d.FormatRG32F:
		return vkFormatR32G32Sfloat, nil
	case gpu3d.FormatRGB32F:
		return vkFormatR32G32B32Sfloat, nil
	case gpu3d.FormatRGBA32F:
		return vkFormatR32G32B32A32Sfloat, nil
	case gpu3d.FormatRGBA8Vertex:
		return vkFormatR8G8B8A8Unorm, nil
	case gpu3d.FormatRG16Uint:
		return vkFormatR16G16Uint, nil
	}
	return 0, fmt.Errorf("vulkan: vertex format %d has no Vulkan format", f)
}

// attributeEnds returns, for each vertex buffer index, the largest end of the attributes that read it.
// NewPipeline has validated the buffer indexes.
func attributeEnds(attrs []gpu3d.Attribute) [maxVertexSlots]int {
	var ends [maxVertexSlots]int
	for _, a := range attrs {
		if end := a.Offset + a.Format.Size(); end > ends[a.Buffer] {
			ends[a.Buffer] = end
		}
	}
	return ends
}

// attributeDivisors returns the divisor of the attributes of each vertex buffer index. NewPipeline has
// validated that the attributes of one buffer have one divisor.
func attributeDivisors(attrs []gpu3d.Attribute) [maxVertexSlots]int {
	var divisors [maxVertexSlots]int
	for _, a := range attrs {
		divisors[a.Buffer] = a.Divisor
	}
	return divisors
}

// cullModes maps the cull face of a pipeline to a Vulkan cull mode. The cull face is 0 none, 1 front,
// or 2 back.
var cullModes = [...]uint32{vkCullModeNone, vkCullModeFrontBit, vkCullModeBackBit}

// topologies maps a topology to the Vulkan topology. PipelineDesc.Validate refuses an unknown one.
var topologies = [...]uint32{
	gpu3d.TopologyTriangles: vkPrimitiveTopologyTriangleList,
	gpu3d.TopologyLines:     vkPrimitiveTopologyLineList,
	gpu3d.TopologyPoints:    vkPrimitiveTopologyPointList,
}

// blendFactors maps the virgl blend factors to Vulkan blend factors.
var blendFactors = map[uint8]uint32{
	gpu3d.BlendOne:              vkBlendFactorOne,
	gpu3d.BlendSrcColor:         vkBlendFactorSrcColor,
	gpu3d.BlendSrcAlpha:         vkBlendFactorSrcAlpha,
	gpu3d.BlendDstAlpha:         vkBlendFactorDstAlpha,
	gpu3d.BlendDstColor:         vkBlendFactorDstColor,
	gpu3d.BlendSrcAlphaSaturate: vkBlendFactorSrcAlphaSaturate,
	gpu3d.BlendZero:             vkBlendFactorZero,
	gpu3d.BlendInvSrcColor:      vkBlendFactorOneMinusSrcColor,
	gpu3d.BlendInvSrcAlpha:      vkBlendFactorOneMinusSrcAlpha,
	gpu3d.BlendInvDstAlpha:      vkBlendFactorOneMinusDstAlpha,
	gpu3d.BlendInvDstColor:      vkBlendFactorOneMinusDstColor,
}

// blendFactorOf returns the Vulkan factor of the virgl factor f. The alpha flag selects the alpha
// blend. gpu3d.NormalizeBlendFactor replaces a color factor in the alpha blend, and a factor that
// reads the alpha of a target without alpha: Vulkan reads the unused byte of such a target, not 1.
// NewPipeline has validated f when blending is on.
func blendFactorOf(f uint8, alpha, targetAlpha bool) uint32 {
	return blendFactors[gpu3d.NormalizeBlendFactor(f, alpha, targetAlpha)]
}

// blendOps maps the virgl blend operations 0 to 4 to the Vulkan operations.
var blendOps = [...]uint32{vkBlendOpAdd, vkBlendOpSubtract, vkBlendOpReverseSubtract, vkBlendOpMin, vkBlendOpMax}

// blendAttachmentOf returns the color attachment of a pipeline with the blend state b for a target
// with or without alpha. The write mask applies with blending and without it. Its bits are those of
// Vulkan: R is 1, G is 2, B is 4, and A is 8.
func blendAttachmentOf(b gpu3d.Blend, targetAlpha bool) vkPipelineColorBlendAttachmentState {
	c := vkPipelineColorBlendAttachmentState{
		srcColorBlendFactor: vkBlendFactorOne,
		dstColorBlendFactor: vkBlendFactorZero,
		colorBlendOp:        vkBlendOpAdd,
		srcAlphaBlendFactor: vkBlendFactorOne,
		dstAlphaBlendFactor: vkBlendFactorZero,
		alphaBlendOp:        vkBlendOpAdd,
		colorWriteMask:      uint32(b.WriteMask & 0xf),
	}
	if b.Enable {
		c.blendEnable = vkTrue
		c.srcColorBlendFactor = blendFactorOf(b.SrcRGB, false, targetAlpha)
		c.dstColorBlendFactor = blendFactorOf(b.DstRGB, false, targetAlpha)
		c.colorBlendOp = blendOps[b.OpRGB]
		c.srcAlphaBlendFactor = blendFactorOf(b.SrcA, true, targetAlpha)
		c.dstAlphaBlendFactor = blendFactorOf(b.DstA, true, targetAlpha)
		c.alphaBlendOp = blendOps[b.OpA]
	}
	return c
}

// NewPipeline creates the Vulkan pipeline of desc for the target format, the topology, and the static
// strides of desc. The sources of desc are SPIR-V modules. A descriptor that Vulkan refused before
// takes its error from the failure record. The error text is valid UTF-8 and holds at most
// maxErrorBytes, and it holds no byte of a module. The error wraps gpu3d.ErrCompilerUnavailable when
// the system failed, not the descriptor: the host or the device has no memory.
//
// A desc with the target format gpu3d.FormatUnknown gets gpu3d.FormatRGBA8.
func (d *DeviceVulkan) NewPipeline(desc gpu3d.PipelineDesc) (gpu3d.Pipeline, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	if desc.Blend.Enable && hasConstantBlendFactor(desc.Blend) {
		return nil, errors.New("vulkan: constant blend factors are not supported")
	}
	p, recipe, err := d.pipelineOf(&desc)
	if err != nil {
		return nil, err
	}
	key := failureKeyOf(&desc)
	if err := d.failures.get(key); err != nil {
		return nil, err
	}
	// The first variant has each static stride. A buffer without one gets the end of its attributes,
	// which is the stride of a buffer that holds nothing else.
	var strides [maxVertexSlots]uint32
	for slot, end := range p.ends {
		if p.static[slot] > 0 {
			strides[slot] = uint32(p.static[slot])
		} else {
			strides[slot] = uint32(end)
		}
	}
	handle, err := d.buildPipeline(recipe, &strides)
	if err != nil {
		if d.lost != nil {
			return nil, d.lost
		}
		if transient(err) {
			return nil, limitError(fmt.Errorf("vulkan: %w: %w", gpu3d.ErrCompilerUnavailable, err))
		}
		err = limitError(fmt.Errorf("vulkan: %w", err))
		d.failures.add(key, err)
		return nil, err
	}
	p.variants = []pipelineVariant{{strides: strides, handle: handle}}
	if !recipe.dynamicStride && len(recipe.bindings) != 0 {
		p.recipe = recipe
	}
	d.pipelines[p] = struct{}{}
	return p, nil
}

// pipelineOf returns the pipeline of desc without a Vulkan pipeline, and the recipe of its variants.
// It tests what the device can refuse without a call of Vulkan.
func (d *DeviceVulkan) pipelineOf(desc *gpu3d.PipelineDesc) (*pipelineVulkan, *pipelineRecipe, error) {
	targetFormat := desc.TargetFormat
	if targetFormat == gpu3d.FormatUnknown {
		targetFormat = gpu3d.FormatRGBA8
	}
	colorFormat, ok := d.formatOf(targetFormat)
	if !ok || !targetFormat.Color() {
		return nil, nil, fmt.Errorf("vulkan: target format %d has no Vulkan format", targetFormat)
	}
	r := &pipelineRecipe{
		vsEntry:     cString(desc.VertexEntry),
		fsEntry:     cString(desc.FragmentEntry),
		topology:    topologies[desc.Topology],
		blend:       blendAttachmentOf(desc.Blend, gpu3d.FormatHasAlpha(targetFormat)),
		colorFormat: colorFormat,
	}
	if desc.HasDepth {
		r.depthFormat = d.depthFormat
	}
	var err error
	if r.vs, err = spirvWords(desc.VertexSource); err != nil {
		return nil, nil, fmt.Errorf("vulkan: vertex shader: %w", err)
	}
	if r.fs, err = spirvWords(desc.FragmentSource); err != nil {
		return nil, nil, fmt.Errorf("vulkan: fragment shader: %w", err)
	}
	p := &pipelineVulkan{
		dev:          d,
		targetFormat: targetFormat,
		hasDepth:     desc.HasDepth,
		topology:     desc.Topology,
		cull:         cullModes[desc.CullFace],
		frontFace:    vkFrontFaceClockwise,
		scissor:      desc.Scissor,
		attrs:        slices.Clone(desc.Attributes),
		ends:         attributeEnds(desc.Attributes),
		divisors:     attributeDivisors(desc.Attributes),
	}
	if desc.FrontCCW {
		p.frontFace = vkFrontFaceCounterClockwise
	}
	if p.vsConstants, err = constantBytes(r.vs, 0, "vertex"); err != nil {
		return nil, nil, err
	}
	if p.fsConstants, err = constantBytes(r.fs, 1, "fragment"); err != nil {
		return nil, nil, err
	}

	for _, a := range desc.Attributes {
		format, err := vertexFormatOf(a.Format)
		if err != nil {
			return nil, nil, err
		}
		r.attributes = append(r.attributes, vkVertexInputAttributeDescription{
			location: uint32(a.Slot), binding: uint32(a.Buffer), format: format, offset: uint32(a.Offset),
		})
	}
	limit := d.dev.info.maxVertexAttribDivisor
	r.dynamicStride = true
	for slot, end := range p.ends {
		if end == 0 {
			continue
		}
		binding := vkVertexInputBindingDescription{binding: uint32(slot), inputRate: vkVertexInputRateVertex}
		if div := p.divisors[slot]; div > 0 {
			if uint64(div) > uint64(limit) {
				return nil, nil, fmt.Errorf("vulkan: Attribute.Divisor %d is above the limit %d of the device", div, limit)
			}
			binding.inputRate = vkVertexInputRateInstance
			if div > 1 {
				r.divisors = append(r.divisors, vkVertexInputBindingDivisorDescription{binding: uint32(slot), divisor: uint32(div)})
			}
		}
		r.bindings = append(r.bindings, binding)
		if p.static[slot] = desc.StaticStrides[slot]; p.static[slot] > 0 {
			r.dynamicStride = false
		}
	}
	if len(r.bindings) == 0 {
		// The validation layer requires of a pipeline with the dynamic stride that a draw bound a
		// buffer with a stride, and a draw without a vertex buffer binds none.
		r.dynamicStride = false
	}
	return p, r, nil
}

// constantBytes returns the bytes of constants that the stage of a module reads from the descriptor
// set: a multiple of 16 up to maxConstantBytes, or 0 for none.
func constantBytes(words []uint32, set uint32, stage string) (int, error) {
	n, ok := uniformBlockBytes(words, set)
	if !ok {
		// The device cannot tell the size, so each block of the stage has the largest size.
		return maxConstantBytes, nil
	}
	if n > maxConstantBytes {
		return 0, fmt.Errorf("vulkan: the %s shader reads %d bytes of constants, the limit is %d", stage, n, maxConstantBytes)
	}
	return alignUp(n, 16), nil
}

// buildPipeline creates the Vulkan pipeline of a recipe with the stride of each vertex buffer index.
// It destroys the modules before it returns: a pipeline keeps what it needs of them. The error names
// the step that failed, and it holds no byte of a module.
func (d *DeviceVulkan) buildPipeline(r *pipelineRecipe, strides *[maxVertexSlots]uint32) (vkPipeline, error) {
	vs, err := d.dev.createShaderModule(r.vs)
	if err != nil {
		return 0, fmt.Errorf("vertex shader: %w", d.check(err))
	}
	defer d.dev.destroyShaderModule(vs)
	fs, err := d.dev.createShaderModule(r.fs)
	if err != nil {
		return 0, fmt.Errorf("fragment shader: %w", d.check(err))
	}
	defer d.dev.destroyShaderModule(fs)

	stages := []vkPipelineShaderStageCreateInfo{
		{sType: vkStructureTypePipelineShaderStageCreateInfo, stage: vkShaderStageVertexBit, module: vs, pName: slicePointer(r.vsEntry)},
		{sType: vkStructureTypePipelineShaderStageCreateInfo, stage: vkShaderStageFragmentBit, module: fs, pName: slicePointer(r.fsEntry)},
	}
	bindings := slices.Clone(r.bindings)
	for i := range bindings {
		bindings[i].stride = strides[bindings[i].binding]
	}
	vertexInput := &vkPipelineVertexInputStateCreateInfo{
		sType:                           vkStructureTypePipelineVertexInputStateCreateInfo,
		vertexBindingDescriptionCount:   uint32(len(bindings)),
		pVertexBindingDescriptions:      slicePointer(bindings),
		vertexAttributeDescriptionCount: uint32(len(r.attributes)),
		pVertexAttributeDescriptions:    slicePointer(r.attributes),
	}
	if len(r.divisors) != 0 {
		vertexInput.pNext = unsafe.Pointer(&vkPipelineVertexInputDivisorStateCreateInfo{
			sType:                     vkStructureTypePipelineVertexInputDivisorStateCreateInfoEXT,
			vertexBindingDivisorCount: uint32(len(r.divisors)),
			pVertexBindingDivisors:    slicePointer(r.divisors),
		})
	}
	raster := &vkPipelineRasterizationStateCreateInfo{
		sType:       vkStructureTypePipelineRasterizationStateCreateInfo,
		polygonMode: vkPolygonModeFill,
		lineWidth:   1,
	}
	if d.dev.lines && r.topology == vkPrimitiveTopologyLineList {
		// Bresenham lines are the lines of OpenGL and of Direct3D 11 without multisampling.
		raster.pNext = unsafe.Pointer(&vkPipelineRasterizationLineStateCreateInfo{
			sType:                 vkStructureTypePipelineRasterizationLineStateCreateInfoEXT,
			lineRasterizationMode: vkLineRasterizationModeBresenhamEXT,
		})
	}
	states := dynamicStates
	if r.dynamicStride {
		states = append(slices.Clone(states), vkDynamicStateVertexInputBindingStride)
	}
	blend := []vkPipelineColorBlendAttachmentState{r.blend}
	colorFormats := []vkFormat{r.colorFormat}
	info := &vkGraphicsPipelineCreateInfo{
		sType: vkStructureTypeGraphicsPipelineCreateInfo,
		pNext: unsafe.Pointer(&vkPipelineRenderingCreateInfo{
			sType:                   vkStructureTypePipelineRenderingCreateInfo,
			colorAttachmentCount:    uint32(len(colorFormats)),
			pColorAttachmentFormats: slicePointer(colorFormats),
			depthAttachmentFormat:   r.depthFormat,
			stencilAttachmentFormat: r.depthFormat,
		}),
		stageCount:        uint32(len(stages)),
		pStages:           slicePointer(stages),
		pVertexInputState: unsafe.Pointer(vertexInput),
		pInputAssemblyState: unsafe.Pointer(&vkPipelineInputAssemblyStateCreateInfo{
			sType:    vkStructureTypePipelineInputAssemblyStateCreateInfo,
			topology: r.topology,
			// The largest index of the index size ends a primitive, also in a list.
			primitiveRestartEnable: vkTrue,
		}),
		pViewportState: unsafe.Pointer(&vkPipelineViewportStateCreateInfo{
			sType:         vkStructureTypePipelineViewportStateCreateInfo,
			viewportCount: 1,
			scissorCount:  1,
		}),
		pRasterizationState: unsafe.Pointer(raster),
		pMultisampleState: unsafe.Pointer(&vkPipelineMultisampleStateCreateInfo{
			sType:                vkStructureTypePipelineMultisampleStateCreateInfo,
			rasterizationSamples: vkSampleCount1Bit,
		}),
		pDepthStencilState: unsafe.Pointer(&vkPipelineDepthStencilStateCreateInfo{
			sType:          vkStructureTypePipelineDepthStencilStateCreateInfo,
			maxDepthBounds: 1,
		}),
		pColorBlendState: unsafe.Pointer(&vkPipelineColorBlendStateCreateInfo{
			sType:           vkStructureTypePipelineColorBlendStateCreateInfo,
			attachmentCount: uint32(len(blend)),
			pAttachments:    slicePointer(blend),
		}),
		pDynamicState: unsafe.Pointer(&vkPipelineDynamicStateCreateInfo{
			sType:             vkStructureTypePipelineDynamicStateCreateInfo,
			dynamicStateCount: uint32(len(states)),
			pDynamicStates:    slicePointer(states),
		}),
		layout:            d.layout,
		basePipelineIndex: -1,
	}
	handle, err := d.createPipeline(info)
	if err != nil {
		return 0, fmt.Errorf("pipeline state: %w", d.check(err))
	}
	return handle, nil
}

// variantFor returns the Vulkan pipeline of p for the vertex buffers of a draw. A pipeline with the
// dynamic stride has one. A pipeline with a static stride has one for each set of strides, and the
// function creates the one of the draw when the pipeline does not hold it. A pipeline with
// maxPipelineVariants loses the one that drew longest ago first.
func (p *pipelineVulkan) variantFor(vbs []gpu3d.VertexBuffer) (*pipelineVariant, error) {
	p.clock++
	if p.recipe == nil {
		p.variants[0].tick = p.clock
		return &p.variants[0], nil
	}
	var strides [maxVertexSlots]uint32
	for slot, end := range p.ends {
		if end != 0 {
			strides[slot] = uint32(vbs[slot].Stride)
		}
	}
	oldest := 0
	for i := range p.variants {
		v := &p.variants[i]
		if v.strides == strides {
			v.tick = p.clock
			return v, nil
		}
		if v.tick < p.variants[oldest].tick {
			oldest = i
		}
	}
	d := p.dev
	handle, err := d.buildPipeline(p.recipe, &strides)
	if err != nil {
		if d.lost != nil {
			return nil, d.lost
		}
		return nil, limitError(fmt.Errorf("vulkan: %w", err))
	}
	v := pipelineVariant{strides: strides, handle: handle, tick: p.clock}
	if len(p.variants) < maxPipelineVariants {
		p.variants = append(p.variants, v)
		return &p.variants[len(p.variants)-1], nil
	}
	old := p.variants[oldest]
	d.retire(old.used, 0, func() { d.dev.destroyPipeline(old.handle) })
	p.variants[oldest] = v
	return &p.variants[oldest], nil
}

// destroy destroys the Vulkan pipelines at once. No command buffer that did not complete uses them.
func (p *pipelineVulkan) destroy() {
	for _, v := range p.variants {
		p.dev.dev.destroyPipeline(v.handle)
	}
	p.variants, p.recipe = nil, nil
}

// Close releases the pipeline. A draw that is recorded before uses it all the same: the device
// destroys each Vulkan pipeline when the GPU ran its draws. A second call does nothing.
func (p *pipelineVulkan) Close() {
	if p.closed {
		return
	}
	p.closed = true
	d := p.dev
	if !d.open || p.variants == nil {
		// Close of the device destroyed the pipeline.
		return
	}
	delete(d.pipelines, p)
	for _, v := range p.variants {
		d.retire(v.used, 0, func() { d.dev.destroyPipeline(v.handle) })
	}
	p.variants, p.recipe = nil, nil
}

// checkSlots returns an error when an attribute reads a vertex buffer that the draw does not have.
func (p *pipelineVulkan) checkSlots(buffers int) error {
	for _, a := range p.attrs {
		if a.Buffer >= buffers {
			return fmt.Errorf("vulkan: the attribute at slot %d reads DrawCall.VertexBuffers[%d], which is missing", a.Slot, a.Buffer)
		}
	}
	return nil
}

// checkStrides returns an error when a stride of the draw is not one that the pipeline can draw with:
// a stride that differs from the static stride of its buffer, or, for a pipeline with the dynamic
// stride, a stride above 0 and below the end of the attributes of its buffer.
func (p *pipelineVulkan) checkStrides(vbs []gpu3d.VertexBuffer) error {
	for slot, end := range p.ends {
		if end == 0 {
			continue
		}
		stride := vbs[slot].Stride
		switch static := p.static[slot]; {
		case static > 0 && stride != static:
			return fmt.Errorf("vulkan: DrawCall.VertexBuffers[%d].Stride is %d, DrawCall.Pipeline has PipelineDesc.StaticStrides[%d] %d", slot, stride, slot, static)
		case p.recipe == nil && stride > 0 && stride < end:
			return fmt.Errorf("vulkan: DrawCall.VertexBuffers[%d].Stride %d is below the %d bytes of its attributes, which needs PipelineDesc.StaticStrides[%d]", slot, stride, end, slot)
		}
	}
	return nil
}

// compareOps maps the virgl compare functions to Vulkan. The numbers are the same.
var compareOps = [...]uint32{
	gpu3d.CompareNever:    vkCompareOpNever,
	gpu3d.CompareLess:     vkCompareOpLess,
	gpu3d.CompareEqual:    vkCompareOpEqual,
	gpu3d.CompareLEqual:   vkCompareOpLessOrEqual,
	gpu3d.CompareGreater:  vkCompareOpGreater,
	gpu3d.CompareNotEqual: vkCompareOpNotEqual,
	gpu3d.CompareGEqual:   vkCompareOpGreaterOrEqual,
	gpu3d.CompareAlways:   vkCompareOpAlways,
}

// stencilOps maps the virgl stencil operations to Vulkan. The numbers differ: the virgl INCR and DECR
// stop at the ends of the range, and the virgl INVERT is 7, which is the wrapping decrement of Vulkan.
var stencilOps = [...]uint32{
	gpu3d.StencilKeep:     vkStencilOpKeep,
	gpu3d.StencilZero:     vkStencilOpZero,
	gpu3d.StencilReplace:  vkStencilOpReplace,
	gpu3d.StencilIncr:     vkStencilOpIncrementAndClamp,
	gpu3d.StencilDecr:     vkStencilOpDecrementAndClamp,
	gpu3d.StencilIncrWrap: vkStencilOpIncrementAndWrap,
	gpu3d.StencilDecrWrap: vkStencilOpDecrementAndWrap,
	gpu3d.StencilInvert:   vkStencilOpInvert,
}

// stencilFace is the stencil state of one face in Vulkan values.
type stencilFace struct {
	fail, pass, depthFail, compare uint32
}

// stencilFaceOf returns the Vulkan values of a stencil face.
func stencilFaceOf(f gpu3d.StencilFace) stencilFace {
	return stencilFace{
		fail:      stencilOps[f.FailOp],
		pass:      stencilOps[f.PassOp],
		depthFail: stencilOps[f.DepthFailOp],
		compare:   compareOps[f.Func],
	}
}

// vertexBinding is a vertex buffer of a command buffer at one index.
type vertexBinding struct {
	buffer         vkBuffer
	offset, stride vkDeviceSize
}

// drawState is the state that one draw needs on the command buffer.
type drawState struct {
	pipeline vkPipeline
	// strides tells that the pipeline takes the stride of each vertex buffer from its binding.
	strides         bool
	viewport        vkViewport
	scissor         vkRect2D
	cull, frontFace uint32
	depthTest       bool
	depthWrite      bool
	depthFunc       uint32
	stencilTest     bool
	front, back     stencilFace
	readMask        uint32
	writeMask       uint32
	stencilRef      uint32
	sets            [2]vkDescriptorSet
	offsets         [2]uint32
	// vertex holds the vertex buffer of each index that the pipeline reads. A buffer of 0 is an index
	// that it does not read.
	vertex      [maxVertexSlots]vertexBinding
	index       vkBuffer // 0 for a draw without indexes
	indexOffset vkDeviceSize
	indexType   uint32
}

// boundState is the state that the commands of the current command buffer have set. A new command
// buffer has none of it.
type boundState struct {
	// valid is false for a new command buffer, whose dynamic states are not set. The first draw sets
	// each of them, also the ones that it does not need: a driver reads each dynamic state that the
	// pipeline declares.
	valid bool
	drawState
	indexSet bool
	// keys and keySets hold the contents and the handle of the descriptor set that the last draw of
	// each stage asked for. A keySets of 0 is no set. The next draw with the same contents takes the
	// set without a search.
	keys    [2]setKey
	keySets [2]vkDescriptorSet
	// The arrays of one vkCmdBindVertexBuffers2. They are part of the device, so the command allocates
	// nothing.
	buffers          [maxVertexSlots]vkBuffer
	offsets64        [maxVertexSlots]vkDeviceSize
	strides64        [maxVertexSlots]vkDeviceSize
	viewportScratch  vkViewport
	scissorScratch   vkRect2D
	setScratch       [2]vkDescriptorSet
	setOffsetScratch [2]uint32
}

// renderPass is the open rendering of a device with its targets. Consecutive draws with the same
// targets record into it.
type renderPass struct {
	open   bool
	target *textureVulkan // nil for a rendering of a depth texture alone
	depth  *textureVulkan // nil for a rendering without a depth target
	draws  int            // draws of the rendering
}

// apply sets the state want on the current command buffer. It sends only what differs from the state
// that the commands before have set, and everything for a new command buffer.
func (d *DeviceVulkan) apply(want *drawState) {
	dev, cb, b := d.dev, d.cb, &d.bound
	all := !b.valid
	if all || b.pipeline != want.pipeline {
		dev.cmdBindPipeline(cb, want.pipeline)
		if all || b.strides != want.strides {
			// The strides of the bindings hold only for pipelines of one kind, so each buffer is bound
			// again.
			b.vertex = [maxVertexSlots]vertexBinding{}
		}
		b.pipeline, b.strides = want.pipeline, want.strides
	}
	if all || b.viewport != want.viewport {
		b.viewport, b.viewportScratch = want.viewport, want.viewport
		dev.cmdSetViewport(cb, &b.viewportScratch)
	}
	if all || b.scissor != want.scissor {
		b.scissor, b.scissorScratch = want.scissor, want.scissor
		dev.cmdSetScissor(cb, &b.scissorScratch)
	}
	if all || b.cull != want.cull {
		b.cull = want.cull
		dev.cmdSetCullMode(cb, want.cull)
	}
	if all || b.frontFace != want.frontFace {
		b.frontFace = want.frontFace
		dev.cmdSetFrontFace(cb, want.frontFace)
	}
	if all || b.depthTest != want.depthTest {
		b.depthTest = want.depthTest
		dev.cmdSetDepthTestEnable(cb, want.depthTest)
	}
	if all || b.depthWrite != want.depthWrite {
		b.depthWrite = want.depthWrite
		dev.cmdSetDepthWriteEnable(cb, want.depthWrite)
	}
	if all || b.depthFunc != want.depthFunc {
		b.depthFunc = want.depthFunc
		dev.cmdSetDepthCompareOp(cb, want.depthFunc)
	}
	if all || b.stencilTest != want.stencilTest {
		b.stencilTest = want.stencilTest
		dev.cmdSetStencilTestEnable(cb, want.stencilTest)
	}
	// vkCmdSetStencilOp takes the operations in the order fail, pass, depth fail.
	if all || b.front != want.front {
		b.front = want.front
		dev.cmdSetStencilOp(cb, vkStencilFaceFrontBit, want.front.fail, want.front.pass, want.front.depthFail, want.front.compare)
	}
	if all || b.back != want.back {
		b.back = want.back
		dev.cmdSetStencilOp(cb, vkStencilFaceBackBit, want.back.fail, want.back.pass, want.back.depthFail, want.back.compare)
	}
	if all || b.readMask != want.readMask {
		b.readMask = want.readMask
		dev.cmdSetStencilCompareMask(cb, vkStencilFaceFrontAndBack, want.readMask)
	}
	if all || b.writeMask != want.writeMask {
		b.writeMask = want.writeMask
		dev.cmdSetStencilWriteMask(cb, vkStencilFaceFrontAndBack, want.writeMask)
	}
	if all || b.stencilRef != want.stencilRef {
		b.stencilRef = want.stencilRef
		dev.cmdSetStencilReference(cb, vkStencilFaceFrontAndBack, want.stencilRef)
	}
	for stage := range want.sets {
		if all || b.sets[stage] != want.sets[stage] || b.offsets[stage] != want.offsets[stage] {
			b.sets[stage], b.offsets[stage] = want.sets[stage], want.offsets[stage]
			b.setScratch[stage], b.setOffsetScratch[stage] = want.sets[stage], want.offsets[stage]
			dev.cmdBindDescriptorSets(cb, d.layout, uint32(stage), b.setScratch[stage:stage+1], b.setOffsetScratch[stage:stage+1])
		}
	}
	for slot := range want.vertex {
		v := want.vertex[slot]
		if v.buffer == 0 || v == b.vertex[slot] {
			continue
		}
		b.vertex[slot] = v
		b.buffers[slot], b.offsets64[slot], b.strides64[slot] = v.buffer, v.offset, v.stride
		var strides []vkDeviceSize
		if want.strides {
			strides = b.strides64[slot : slot+1]
		}
		dev.cmdBindVertexBuffers2(cb, uint32(slot), b.buffers[slot:slot+1], b.offsets64[slot:slot+1], nil, strides)
	}
	if want.index != 0 && (!b.indexSet || b.index != want.index || b.indexOffset != want.indexOffset || b.indexType != want.indexType) {
		b.indexSet, b.index, b.indexOffset, b.indexType = true, want.index, want.indexOffset, want.indexType
		dev.cmdBindIndexBuffer(cb, want.index, want.indexOffset, want.indexType)
	}
	b.valid = true
}

// stageBinding holds the textures and the samplers that one stage of a draw binds. Slot i is nil
// when the draw binds nothing there.
type stageBinding struct {
	textures [maxTextureSlots]*textureVulkan
	samplers [maxTextureSlots]*samplerState
}

// drawBinding holds the objects that one draw binds.
type drawBinding struct {
	target *textureVulkan
	depth  *textureVulkan // nil for a draw without a depth target
	pipe   *pipelineVulkan
	vbs    []*bufferVulkan
	ib     *bufferVulkan // nil for a draw without indexes
	rect   image.Rectangle
	vs, fs stageBinding
}

// Draw runs one draw call. It tests each object and each range before it records anything, so a
// failed draw leaves the rendering unchanged.
func (d *DeviceVulkan) Draw(c gpu3d.DrawCall) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := d.ready(); err != nil {
		return err
	}
	b := drawBinding{}
	var err error
	if b.target, err = d.openTarget(c.Target); err != nil {
		return err
	}
	if b.depth, err = d.openDepthTarget(c.DepthTarget, b.target); err != nil {
		return err
	}
	if b.pipe, err = d.openPipeline(c.Pipeline); err != nil {
		return err
	}
	if err := b.pipe.checkTargets(b.target, b.depth); err != nil {
		return err
	}
	if c.Topology != b.pipe.topology {
		return fmt.Errorf("vulkan: DrawCall.Topology is %d, DrawCall.Pipeline has PipelineDesc.Topology %d", c.Topology, b.pipe.topology)
	}
	if b.vbs, err = d.openVertexBuffers(c.VertexBuffers); err != nil {
		return err
	}
	if b.ib, err = d.openIndexBuffer(c.IndexBuffer); err != nil {
		return err
	}
	if err := d.openTextures("DrawCall.VSTextures", c.VSTextures, b.target, b.depth, &b.vs); err != nil {
		return err
	}
	if err := d.openTextures("DrawCall.FSTextures", c.FSTextures, b.target, b.depth, &b.fs); err != nil {
		return err
	}
	if err := b.pipe.checkSlots(len(c.VertexBuffers)); err != nil {
		return err
	}
	var ok bool
	if b.rect, ok = drawRect(c, b.pipe, b.target.bounds()); !ok {
		return nil
	}
	if err := d.checkViewport(c.Viewport); err != nil {
		return err
	}
	if err := b.pipe.checkStrides(c.VertexBuffers); err != nil {
		return err
	}
	if err := checkRanges(c, b.pipe, b.vbs, b.ib); err != nil {
		return err
	}
	return d.runDraw(c, &b)
}

// checkTargets returns an error when the targets of a draw are not those that the pipeline was created
// for. A Vulkan pipeline holds the format of its target, the blend state for that format, and whether
// it has a depth target.
func (p *pipelineVulkan) checkTargets(target, depth *textureVulkan) error {
	if target.desc.Format != p.targetFormat {
		return fmt.Errorf("vulkan: DrawCall.Target has the format %d, DrawCall.Pipeline has PipelineDesc.TargetFormat %d", target.desc.Format, p.targetFormat)
	}
	if (depth != nil) != p.hasDepth {
		return fmt.Errorf("vulkan: DrawCall.DepthTarget is set: %t, DrawCall.Pipeline has PipelineDesc.HasDepth %t", depth != nil, p.hasDepth)
	}
	return nil
}

// checkViewport returns an error when the device cannot set the viewport v, which Viewport.Validate
// accepted and which is not empty. gpu3d allows a viewport of 32768 texels and an origin down to
// -32768, and a Vulkan device can have smaller limits.
func (d *DeviceVulkan) checkViewport(v gpu3d.Viewport) error {
	limits := &d.dev.info.properties.limits
	if v.W > float32(limits.maxViewportDimensions[0]) || v.H > float32(limits.maxViewportDimensions[1]) {
		return fmt.Errorf("vulkan: the viewport of %g x %g is above the limit %d x %d of the device", v.W, v.H, limits.maxViewportDimensions[0], limits.maxViewportDimensions[1])
	}
	lo, hi := limits.viewportBoundsRange[0], limits.viewportBoundsRange[1]
	if v.X < lo || v.Y < lo || v.X+v.W > hi || v.Y+v.H > hi {
		return fmt.Errorf("vulkan: the viewport from (%g, %g) to (%g, %g) is outside the range %g to %g of the device", v.X, v.Y, v.X+v.W, v.Y+v.H, lo, hi)
	}
	return nil
}

// openTarget returns the texture of t when it is an open render target of d.
func (d *DeviceVulkan) openTarget(t gpu3d.Texture) (*textureVulkan, error) {
	tex, ok := t.(*textureVulkan)
	if !ok || tex == nil || tex.dev != d || tex.closed {
		return nil, errors.New("vulkan: DrawCall.Target is not an open texture of this device")
	}
	if tex.desc.Usage&gpu3d.UsageRenderTarget == 0 {
		return nil, errors.New("vulkan: DrawCall.Target has no UsageRenderTarget")
	}
	return tex, nil
}

// openDepthTarget returns the texture of t when it is an open depth target of d with the size of the
// color target. It returns nil when t is nil. A rendering needs one size for the two targets.
func (d *DeviceVulkan) openDepthTarget(t gpu3d.Texture, target *textureVulkan) (*textureVulkan, error) {
	if t == nil {
		return nil, nil
	}
	tex, ok := t.(*textureVulkan)
	if !ok || tex == nil || tex.dev != d || tex.closed {
		return nil, errors.New("vulkan: DrawCall.DepthTarget is not an open texture of this device")
	}
	if tex.desc.Usage&gpu3d.UsageDepthStencil == 0 {
		return nil, errors.New("vulkan: DrawCall.DepthTarget has no UsageDepthStencil")
	}
	if tex.desc.Width != target.desc.Width || tex.desc.Height != target.desc.Height {
		return nil, fmt.Errorf("vulkan: DrawCall.DepthTarget is %d x %d, DrawCall.Target is %d x %d",
			tex.desc.Width, tex.desc.Height, target.desc.Width, target.desc.Height)
	}
	return tex, nil
}

// openPipeline returns the pipeline of p when it is an open pipeline of d.
func (d *DeviceVulkan) openPipeline(p gpu3d.Pipeline) (*pipelineVulkan, error) {
	pipe, ok := p.(*pipelineVulkan)
	if !ok || pipe == nil || pipe.dev != d || pipe.closed {
		return nil, errors.New("vulkan: DrawCall.Pipeline is not an open pipeline of this device")
	}
	return pipe, nil
}

// openVertexBuffers returns the buffers of vbs. Each buffer is an open buffer of d with UsageVertex.
func (d *DeviceVulkan) openVertexBuffers(vbs []gpu3d.VertexBuffer) ([]*bufferVulkan, error) {
	out := make([]*bufferVulkan, len(vbs))
	for i, vb := range vbs {
		buf, ok := vb.Buffer.(*bufferVulkan)
		if !ok || buf == nil || buf.dev != d || buf.closed {
			return nil, fmt.Errorf("vulkan: DrawCall.VertexBuffers[%d].Buffer is not an open buffer of this device", i)
		}
		if buf.desc.Usage&gpu3d.UsageVertex == 0 {
			return nil, fmt.Errorf("vulkan: DrawCall.VertexBuffers[%d].Buffer has no UsageVertex", i)
		}
		out[i] = buf
	}
	return out, nil
}

// openIndexBuffer returns the index buffer of b, or nil when b is nil. The buffer is an open buffer of
// d with UsageIndex.
func (d *DeviceVulkan) openIndexBuffer(b gpu3d.Buffer) (*bufferVulkan, error) {
	if b == nil {
		return nil, nil
	}
	buf, ok := b.(*bufferVulkan)
	if !ok || buf == nil || buf.dev != d || buf.closed {
		return nil, errors.New("vulkan: DrawCall.IndexBuffer is not an open buffer of this device")
	}
	if buf.desc.Usage&gpu3d.UsageIndex == 0 {
		return nil, errors.New("vulkan: DrawCall.IndexBuffer has no UsageIndex")
	}
	return buf, nil
}

// openTextures stores the textures of the bindings of one stage in out. An empty slot stays nil. A
// bound texture is an open sampled texture of d, and it is not the target or the depth target of the
// draw, because Vulkan cannot read and write an image in one rendering.
func (d *DeviceVulkan) openTextures(field string, list []gpu3d.TextureBinding, target, depth *textureVulkan, out *stageBinding) error {
	for i, b := range list {
		if b.Texture == nil {
			continue
		}
		tex, ok := b.Texture.(*textureVulkan)
		switch {
		case !ok || tex == nil || tex.dev != d || tex.closed:
			return fmt.Errorf("vulkan: %s[%d].Texture is not an open texture of this device", field, i)
		case tex == target:
			return fmt.Errorf("vulkan: %s[%d].Texture is DrawCall.Target", field, i)
		case tex == depth:
			return fmt.Errorf("vulkan: %s[%d].Texture is DrawCall.DepthTarget", field, i)
		case tex.desc.Usage&gpu3d.UsageSampled == 0:
			return fmt.Errorf("vulkan: %s[%d].Texture has no UsageSampled", field, i)
		case tex.desc.Format.Depth() && !d.depthLinear && (b.Sampler.MinFilter == gpu3d.FilterLinear || b.Sampler.MagFilter == gpu3d.FilterLinear):
			return fmt.Errorf("vulkan: %s[%d].Sampler has a linear filter, and the device %q cannot filter a depth texture", field, i, d.name)
		}
		out.textures[i] = tex
	}
	return nil
}

// viewportRect returns the texels whose centers are inside the viewport v. The rasterizer of OpenGL and
// of Direct3D draws no texel outside it, because they clip each primitive to the viewport. Vulkan lets
// a point and a line reach past the viewport, so a draw gets the rectangle as a part of its scissor.
func viewportRect(v gpu3d.Viewport) image.Rectangle {
	edge := func(f float64) int { return int(math.Ceil(f - 0.5)) }
	x, y := float64(v.X), float64(v.Y)
	return image.Rect(edge(x), edge(y), edge(x+float64(v.W)), edge(y+float64(v.H)))
}

// drawRect returns the scissor rectangle of a draw into a target with the bounds: the texels of the
// viewport, of the target, and of the scissor of a pipeline that has one. The flag is false when the
// draw paints nothing: it has no vertex, an empty viewport, or an empty scissor.
func drawRect(c gpu3d.DrawCall, pipe *pipelineVulkan, bounds image.Rectangle) (image.Rectangle, bool) {
	if c.Count == 0 || c.Viewport.W == 0 || c.Viewport.H == 0 {
		return image.Rectangle{}, false
	}
	r := viewportRect(c.Viewport).Intersect(bounds)
	if pipe.scissor {
		r = r.Intersect(c.Scissor)
	}
	return r, !r.Empty()
}

// checkRanges returns an error when a draw reads past the end of a buffer. An indexed draw tests the
// index buffer and the data of each instance. The device cannot test the vertices of an indexed draw
// without a read of each index, so the caller keeps them inside the vertex buffers, see
// DeviceVulkan.RequiresVertexBoundsCheck.
func checkRanges(c gpu3d.DrawCall, pipe *pipelineVulkan, vbs []*bufferVulkan, ib *bufferVulkan) error {
	if ib != nil {
		if err := checkIndexRange(c, ib); err != nil {
			return err
		}
	}
	return checkVertexRanges(c, pipe, vbs, ib != nil)
}

// checkVertexRanges returns an error when a vertex buffer that an attribute reads is too short. The
// last byte of the draw of a slot is at offset + stride*last + end. The last element of data of each
// vertex is first+count-1. The last element of data of each d instances is (instances-1)/d. An indexed
// draw tests the data of each instance only.
func checkVertexRanges(c gpu3d.DrawCall, pipe *pipelineVulkan, vbs []*bufferVulkan, indexed bool) error {
	lastVertex := int64(c.First) + int64(c.Count) - 1
	lastInstance := int64(max(c.Instances, 1) - 1)
	for slot, end := range pipe.ends {
		if end == 0 {
			continue
		}
		last := lastVertex
		if div := pipe.divisors[slot]; div > 0 {
			last = lastInstance / int64(div)
		} else if indexed {
			continue
		}
		vb := c.VertexBuffers[slot]
		need := int64(vb.Offset) + int64(vb.Stride)*last + int64(end)
		if size := vbs[slot].desc.Size; need > int64(size) {
			return fmt.Errorf("vulkan: DrawCall.VertexBuffers[%d] needs %d bytes, the buffer has %d", slot, need, size)
		}
	}
	return nil
}

// checkIndexRange returns an error when the indexes of the draw end past the index buffer. The first
// index is at IndexOffset + First*IndexSize.
func checkIndexRange(c gpu3d.DrawCall, ib *bufferVulkan) error {
	need := int64(c.IndexOffset) + int64(c.IndexSize)*(int64(c.First)+int64(c.Count))
	if size := ib.desc.Size; need > int64(size) {
		return fmt.Errorf("vulkan: DrawCall.IndexBuffer needs %d bytes, the buffer has %d", need, size)
	}
	return nil
}

// drawSamplers stores the samplers of the bound slots of one stage in b.
func (d *DeviceVulkan) drawSamplers(list []gpu3d.TextureBinding, b *stageBinding) error {
	for i, binding := range list {
		// An empty slot has a sampler that DrawCall.Validate does not test, so it gets no state.
		if binding.Texture == nil {
			continue
		}
		state, err := d.samplerOf(binding.Sampler)
		if err != nil {
			return err
		}
		b.samplers[i] = state
	}
	return nil
}

// prepareSampled records what a texture needs before a shader of a rendering reads it: its pending
// clear, and the barrier to the layout of a read. Neither is a command of a rendering, so the open
// rendering ends when the texture needs one.
func (d *DeviceVulkan) prepareSampled(t *textureVulkan) error {
	if err := d.resolve(t); err != nil {
		return err
	}
	if !t.state.needs(useSampled) {
		return nil
	}
	if err := d.transfer(); err != nil {
		return err
	}
	d.transition(t, useSampled)
	return nil
}

// passFor makes the rendering of the targets the open one. Draws with the same targets share a
// rendering of at most maxEncoderDraws draws. A new rendering takes the pending clears of its targets
// as its load operations.
func (d *DeviceVulkan) passFor(target, depth *textureVulkan) error {
	if d.pass.open && d.pass.target == target && d.pass.depth == depth && d.pass.draws < maxEncoderDraws {
		return nil
	}
	if err := d.reservePass(); err != nil {
		return err
	}
	d.beginPass(target, depth)
	return nil
}

// stageConstants returns the chunk and the offset of the constants data of one stage of a draw, whose
// shader reads size bytes. The bytes after data are 0, so the shader never reads the constants of an
// older draw. A stage without constants reads the buffer of zeros of the device.
func (d *DeviceVulkan) stageConstants(stage int, data []byte, size int) (id uint64, buffer vkBuffer, offset uint32, err error) {
	if size == 0 || len(data) == 0 {
		return d.zeroID, d.zero, 0, nil
	}
	block, n, err := d.ring.block(stage, data, size, d.serial)
	if err != nil {
		return 0, 0, 0, err
	}
	d.pendingBytes += n
	return block.chunk.id, block.chunk.buffer, uint32(block.off), nil
}

// stageDescriptors returns the descriptor set of one stage of a draw: the chunk of its constants, and
// the view and the sampler of each slot. A slot that the draw leaves empty reads the blank texture
// with the blank sampler. It marks each texture and each sampler as used by the current command
// buffer.
func (d *DeviceVulkan) stageDescriptors(stage int, chunk uint64, buffer vkBuffer, b *stageBinding) (vkDescriptorSet, error) {
	key := setKey{stage: uint8(stage), chunk: chunk}
	serial := d.serial
	for i := range maxTextureSlots {
		t, s := b.textures[i], b.samplers[i]
		if t == nil {
			t, s = d.blank, d.blankSampler
		}
		t.used, s.used = serial, serial
		key.views[i], key.samplers[i] = t.viewID, s.id
	}
	if set := d.bound.keySets[stage]; set != 0 && d.bound.keys[stage] == key {
		return set, nil
	}
	set, ok := d.cur.sets[key]
	if !ok {
		var views [maxTextureSlots]vkImageView
		var samplers [maxTextureSlots]vkSampler
		for i := range maxTextureSlots {
			t, s := b.textures[i], b.samplers[i]
			if t == nil {
				t, s = d.blank, d.blankSampler
			}
			views[i], samplers[i] = t.sampled(), s.handle
		}
		var err error
		if set, err = d.stageSet(&key, buffer, &views, &samplers); err != nil {
			return 0, err
		}
	}
	d.bound.keys[stage], d.bound.keySets[stage] = key, set
	return set, nil
}

// runDraw records one draw. Every object that can fail comes before the first command of the draw, so
// an error leaves the rendering without a part of the draw.
func (d *DeviceVulkan) runDraw(c gpu3d.DrawCall, b *drawBinding) error {
	variant, err := b.pipe.variantFor(c.VertexBuffers)
	if err != nil {
		return err
	}
	d.reserveSamplers()
	if err := d.drawSamplers(c.VSTextures, &b.vs); err != nil {
		return err
	}
	if err := d.drawSamplers(c.FSTextures, &b.fs); err != nil {
		return err
	}
	// A texture that a shader reads holds its texels, and it has the layout of a read, before the
	// rendering of the draw starts.
	if err := d.prepareSampled(d.blank); err != nil {
		return err
	}
	for _, stage := range []*stageBinding{&b.vs, &b.fs} {
		for _, t := range stage.textures {
			if t != nil {
				if err := d.prepareSampled(t); err != nil {
					return err
				}
			}
		}
	}
	if err := d.passFor(b.target, b.depth); err != nil {
		return err
	}
	// The rendering is open, so no submit comes between the constants, the descriptor sets, and the
	// draw that reads them.
	want := drawState{
		pipeline:  variant.handle,
		strides:   b.pipe.recipe == nil && len(b.pipe.attrs) != 0,
		cull:      b.pipe.cull,
		frontFace: b.pipe.frontFace,
		// The clip space of the shaders has y up, as in OpenGL, Direct3D, and Metal. The negative height
		// turns it for Vulkan, whose clip space has y down.
		viewport: vkViewport{
			x:        c.Viewport.X,
			y:        c.Viewport.Y + c.Viewport.H,
			width:    c.Viewport.W,
			height:   -c.Viewport.H,
			minDepth: c.Viewport.MinZ,
			maxDepth: c.Viewport.MaxZ,
		},
		scissor: vkRect2D{
			offset: vkOffset2D{x: int32(b.rect.Min.X), y: int32(b.rect.Min.Y)},
			extent: vkExtent2D{width: uint32(b.rect.Dx()), height: uint32(b.rect.Dy())},
		},
		depthFunc: vkCompareOpAlways,
		// A draw without a stencil test keeps the stencil state of the draw before, so it sets none.
		front:      d.bound.front,
		back:       d.bound.back,
		readMask:   d.bound.readMask,
		writeMask:  d.bound.writeMask,
		stencilRef: d.bound.stencilRef,
	}
	// A line and a point have no face. Vulkan takes them as front faces, so the stencil test of the
	// front applies, and the cull mode must not drop them.
	if c.Topology != gpu3d.TopologyTriangles {
		want.cull = vkCullModeNone
	}
	if ds := c.DepthStencil; b.depth != nil {
		if ds.DepthTest {
			// The depth write needs the depth test, as in OpenGL.
			want.depthTest, want.depthWrite, want.depthFunc = true, ds.DepthWrite, compareOps[ds.DepthFunc]
		}
		if ds.StencilTest {
			want.stencilTest = true
			want.front, want.back = stencilFaceOf(ds.Front), stencilFaceOf(ds.Back)
			want.readMask, want.writeMask, want.stencilRef = uint32(ds.ReadMask), uint32(ds.WriteMask), uint32(ds.StencilRef)
		}
	}
	stages := [2]struct {
		data []byte
		size int
		b    *stageBinding
	}{{c.VSConstants, b.pipe.vsConstants, &b.vs}, {c.FSConstants, b.pipe.fsConstants, &b.fs}}
	for i, s := range stages {
		chunk, buffer, offset, err := d.stageConstants(i, s.data, s.size)
		if err != nil {
			return err
		}
		if want.sets[i], err = d.stageDescriptors(i, chunk, buffer, s.b); err != nil {
			return err
		}
		want.offsets[i] = offset
	}

	serial := d.serial
	for slot, end := range b.pipe.ends {
		if end == 0 {
			continue
		}
		vb, buf := c.VertexBuffers[slot], b.vbs[slot]
		if vb.Offset+end > buf.desc.Size {
			// No element of the buffer is inside it. Vulkan does not take an offset at or past the end of
			// a buffer, and an indexed draw that reads no vertex is valid. The slot reads zeros.
			want.vertex[slot] = vertexBinding{buffer: d.zero, stride: vkDeviceSize(vb.Stride)}
			continue
		}
		want.vertex[slot] = vertexBinding{buffer: buf.buffer, offset: vkDeviceSize(vb.Offset), stride: vkDeviceSize(vb.Stride)}
		buf.used = serial
	}
	if b.ib != nil {
		want.index, want.indexOffset, want.indexType = b.ib.buffer, vkDeviceSize(c.IndexOffset), vkIndexTypeUint16
		if c.IndexSize == 4 {
			want.indexType = vkIndexTypeUint32
		}
		b.ib.used = serial
	}
	d.apply(&want)

	instances := uint32(max(c.Instances, 1))
	if b.ib != nil {
		d.dev.cmdDrawIndexed(d.cb, uint32(c.Count), instances, uint32(c.First), int32(c.BaseVertex), 0)
	} else {
		d.dev.cmdDraw(d.cb, uint32(c.Count), instances, uint32(c.First), 0)
	}
	variant.used = serial
	b.target.used = serial
	if b.depth != nil {
		b.depth.used = serial
	}
	d.pass.draws++
	d.draws++
	d.settle()
	return nil
}
