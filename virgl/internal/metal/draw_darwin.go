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
	"errors"
	"fmt"
	"image"
	"math"
	"slices"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

const (
	// maxStateCache is the largest number of objects in one state cache.
	maxStateCache = 256
	// maxVertexSlots is the number of vertex buffer indexes. Attribute.Buffer is below it.
	maxVertexSlots = 16
	// maxTextureSlots is the number of texture and sampler slots of one stage.
	maxTextureSlots = 16
	// vertexConstantSlot is the buffer index of the constants of a vertex function. The vertex buffers
	// take the indexes below it.
	vertexConstantSlot = 16
	// fragmentConstantSlot is the buffer index of the constants of a fragment function.
	fragmentConstantSlot = 0
	// maxLODClamp is the upper bound of the level of detail of every sampler state: no bound.
	maxLODClamp = math.MaxFloat32
)

var _ gpu3d.Pipeline = (*pipelineMetal)(nil)

// pipelineMetal is a render pipeline state with the fixed state that a draw sets on the encoder. It
// implements gpu3d.Pipeline. The pipeline state holds the target format and the blend state, so a draw
// needs a target of that format.
type pipelineMetal struct {
	dev   *DeviceMetal
	state mtlRenderPipelineState // nil after Close
	// targetFormat is the format of the target of each draw, and hasDepth tells that each draw has a
	// depth target.
	targetFormat gpu3d.Format
	hasDepth     bool
	cull         mtlCullMode
	winding      mtlWinding
	scissor      bool
	attrs        []gpu3d.Attribute

	// ends holds, for each vertex buffer index, the largest Offset plus Format.Size of the attributes
	// that read the buffer. Zero means that no attribute reads it.
	ends [maxVertexSlots]int
	// divisors holds the divisor of the attributes of each vertex buffer index. Zero is data of each
	// vertex. gpu3d.PipelineDesc.Validate gives the attributes of one buffer one divisor.
	divisors [maxVertexSlots]int

	// vsConstants and fsConstants are the bytes of constants that the two functions read, 0 for none.
	vsConstants, fsConstants int
	// Bit i of these masks is set when the function reads texture i or sampler i.
	vsTextures, fsTextures uint16
	vsSamplers, fsSamplers uint16
}

// NewPipeline compiles the shaders of desc and links the pipeline state for the target format of desc.
// A text that the device compiled before takes its library from the library cache, and a stage that
// failed before takes its error from the failure record. The compiler text is part of the error. The
// error text is valid UTF-8 and holds at most maxErrorBytes. The error wraps
// gpu3d.ErrCompilerUnavailable when the compiler failed, not the text. The pipeline keeps no shader
// source.
//
// A desc with the target format gpu3d.FormatUnknown gets gpu3d.FormatRGBA8.
func (d *DeviceMetal) NewPipeline(desc gpu3d.PipelineDesc) (gpu3d.Pipeline, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	if desc.Blend.Enable && hasConstantBlendFactor(desc.Blend) {
		return nil, errors.New("metal: constant blend factors are not supported")
	}
	var p *pipelineMetal
	err := d.do(func() (err error) {
		p, err = d.newPipeline(desc)
		return err
	})
	if err != nil {
		return nil, err
	}
	return p, nil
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

// newPipeline compiles the two stages and links the pipeline state. It releases every object that it
// created when a step fails.
func (d *DeviceMetal) newPipeline(desc gpu3d.PipelineDesc) (*pipelineMetal, error) {
	targetFormat := desc.TargetFormat
	if targetFormat == gpu3d.FormatUnknown {
		targetFormat = gpu3d.FormatRGBA8
	}
	format, ok := pixelFormatOf(targetFormat)
	if !ok {
		return nil, fmt.Errorf("metal: target format %d has no Metal format", targetFormat)
	}
	vsText, fsText := textKey(sha256.Sum256([]byte(desc.VertexSource))), textKey(sha256.Sum256([]byte(desc.FragmentSource)))
	vs, err := d.stageFunction(desc.VertexSource, vsText, desc.VertexEntry, mtlFunctionTypeVertex, &d.failures)
	if err != nil {
		return nil, limitError(fmt.Errorf("metal: vertex shader: %w", err))
	}
	defer vs.release()
	fs, err := d.stageFunction(desc.FragmentSource, fsText, desc.FragmentEntry, mtlFunctionTypeFragment, &d.failures)
	if err != nil {
		return nil, limitError(fmt.Errorf("metal: fragment shader: %w", err))
	}
	defer fs.release()

	rpd := &mtlRenderPipelineDescriptor{
		vertexFunction:   vs,
		fragmentFunction: fs,
		colorAttachment:  colorAttachmentOf(desc.Blend, format, gpu3d.FormatHasAlpha(targetFormat)),
	}
	if rpd.attributes, rpd.layouts, err = vertexDescriptorOf(desc.Attributes); err != nil {
		return nil, err
	}
	if desc.HasDepth {
		rpd.depthAttachmentPixelFormat = mtlPixelFormatDepth32Float_Stencil8
		rpd.stencilAttachmentPixelFormat = mtlPixelFormatDepth32Float_Stencil8
	}
	var (
		state            mtlRenderPipelineState
		vertex, fragment []mtlBinding
	)
	err = d.linkQuarantined([]textKey{vsText, fsText}, func() *mtlError {
		var merr *mtlError
		state, vertex, fragment, merr = d.linkPipeline(d.dev, rpd)
		return merr
	})
	if err != nil {
		return nil, limitError(fmt.Errorf("metal: pipeline state: %w", err))
	}
	// The pipeline keeps the state that a draw reads. It does not keep the shader source or the entries.
	p := &pipelineMetal{
		dev:          d,
		state:        state,
		targetFormat: targetFormat,
		hasDepth:     desc.HasDepth,
		cull:         cullModes[desc.CullFace],
		winding:      mtlWindingClockwise,
		scissor:      desc.Scissor,
		attrs:        slices.Clone(desc.Attributes),
		ends:         attributeEnds(desc.Attributes),
		divisors:     attributeDivisors(desc.Attributes),
	}
	if desc.FrontCCW {
		p.winding = mtlWindingCounterClockwise
	}
	if err := p.readBindings(vertex, fragment); err != nil {
		state.release()
		return nil, err
	}
	return p, nil
}

// readBindings stores what the two functions read: the bytes of their constants, and their texture and
// sampler slots. It refuses a function that reads a resource that a draw does not bind, because Metal
// does not define such a read.
func (p *pipelineMetal) readBindings(vertex, fragment []mtlBinding) error {
	stages := []struct {
		name               string
		bindings           []mtlBinding
		constantSlot       int
		constants          *int
		textures, samplers *uint16
	}{
		{"vertex", vertex, vertexConstantSlot, &p.vsConstants, &p.vsTextures, &p.vsSamplers},
		{"fragment", fragment, fragmentConstantSlot, &p.fsConstants, &p.fsTextures, &p.fsSamplers},
	}
	for i, s := range stages {
		for _, b := range s.bindings {
			switch b.typ {
			case mtlBindingTypeBuffer:
				// Metal lists the buffers of the vertex descriptor with the buffers of the function.
				if i == 0 && b.index < maxVertexSlots && p.ends[b.index] > 0 {
					continue
				}
				if b.index != s.constantSlot {
					return fmt.Errorf("metal: the %s function reads buffer %d, which no draw binds", s.name, b.index)
				}
				if b.size < 0 || b.size > maxConstantBytes {
					return fmt.Errorf("metal: the %s function reads %d bytes of constants, the limit is %d", s.name, uint(b.size), maxConstantBytes)
				}
				*s.constants = b.size
			case mtlBindingTypeTexture:
				if b.index >= maxTextureSlots {
					return fmt.Errorf("metal: the %s function reads texture %d, the limit is %d", s.name, b.index, maxTextureSlots-1)
				}
				if b.textureType != mtlTextureType2D {
					return fmt.Errorf("metal: the %s function reads texture %d as the texture type %d, not as a 2D texture", s.name, b.index, b.textureType)
				}
				*s.textures |= 1 << b.index
			case mtlBindingTypeSampler:
				if b.index >= maxTextureSlots {
					return fmt.Errorf("metal: the %s function reads sampler %d, the limit is %d", s.name, b.index, maxTextureSlots-1)
				}
				*s.samplers |= 1 << b.index
			default:
				return fmt.Errorf("metal: the %s function reads a resource of the type %d at index %d, which no draw binds", s.name, b.typ, b.index)
			}
		}
	}
	return nil
}

// vertexFormatOf returns the Metal format of a vertex format. FormatRG16Uint gives an integer format, so
// the vertex function reads unsigned integers. Metal fills the components that a format does not have
// with (0, 0, 0, 1).
func vertexFormatOf(f gpu3d.Format) (mtlVertexFormat, error) {
	switch f {
	case gpu3d.FormatR32F:
		return mtlVertexFormatFloat, nil
	case gpu3d.FormatRG32F:
		return mtlVertexFormatFloat2, nil
	case gpu3d.FormatRGB32F:
		return mtlVertexFormatFloat3, nil
	case gpu3d.FormatRGBA32F:
		return mtlVertexFormatFloat4, nil
	case gpu3d.FormatRGBA8Vertex:
		return mtlVertexFormatUChar4Normalized, nil
	case gpu3d.FormatRG16Uint:
		return mtlVertexFormatUShort2, nil
	}
	return mtlVertexFormatInvalid, fmt.Errorf("metal: vertex format %d has no Metal format", f)
}

// vertexDescriptorOf returns the attributes and the buffer layouts of attrs. Attribute i of the vertex
// function is the attribute with the slot i. Each buffer that an attribute reads has a layout with the
// dynamic stride, so the stride of a draw is no part of the pipeline state. A buffer with the divisor 0
// steps once for each vertex, and a buffer with the divisor d steps once for each d instances.
func vertexDescriptorOf(attrs []gpu3d.Attribute) ([]mtlVertexAttribute, []mtlVertexBufferLayout, error) {
	attributes := make([]mtlVertexAttribute, len(attrs))
	var layouts []mtlVertexBufferLayout
	var seen uint16 // bit n is set when buffer n has a layout
	for i, a := range attrs {
		format, err := vertexFormatOf(a.Format)
		if err != nil {
			return nil, nil, err
		}
		attributes[i] = mtlVertexAttribute{index: a.Slot, format: format, offset: uintptr(a.Offset), bufferIndex: uintptr(a.Buffer)}
		if seen&(1<<a.Buffer) != 0 {
			continue
		}
		seen |= 1 << a.Buffer
		layout := mtlVertexBufferLayout{
			bufferIndex:  uintptr(a.Buffer),
			stride:       mtlBufferLayoutStrideDynamic,
			stepFunction: mtlVertexStepFunctionPerVertex,
			stepRate:     1,
		}
		if a.Divisor > 0 {
			layout.stepFunction, layout.stepRate = mtlVertexStepFunctionPerInstance, uintptr(a.Divisor)
		}
		layouts = append(layouts, layout)
	}
	return attributes, layouts, nil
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

// cullModes maps the cull face of a pipeline to a Metal cull mode. The cull face is 0 none, 1 front,
// or 2 back.
var cullModes = [...]mtlCullMode{mtlCullModeNone, mtlCullModeFront, mtlCullModeBack}

// blendFactors maps the virgl blend factors to Metal blend factors.
var blendFactors = map[uint8]mtlBlendFactor{
	gpu3d.BlendOne:              mtlBlendFactorOne,
	gpu3d.BlendSrcColor:         mtlBlendFactorSourceColor,
	gpu3d.BlendSrcAlpha:         mtlBlendFactorSourceAlpha,
	gpu3d.BlendDstAlpha:         mtlBlendFactorDestinationAlpha,
	gpu3d.BlendDstColor:         mtlBlendFactorDestinationColor,
	gpu3d.BlendSrcAlphaSaturate: mtlBlendFactorSourceAlphaSaturated,
	gpu3d.BlendZero:             mtlBlendFactorZero,
	gpu3d.BlendInvSrcColor:      mtlBlendFactorOneMinusSourceColor,
	gpu3d.BlendInvSrcAlpha:      mtlBlendFactorOneMinusSourceAlpha,
	gpu3d.BlendInvDstAlpha:      mtlBlendFactorOneMinusDestinationAlpha,
	gpu3d.BlendInvDstColor:      mtlBlendFactorOneMinusDestinationColor,
}

// blendFactorOf returns the Metal factor of the virgl factor f. The alpha flag selects the alpha blend.
// gpu3d.NormalizeBlendFactor replaces a color factor in the alpha blend, and a factor that reads the
// alpha of a target without alpha: Metal reads the unused byte of such a target, not 1. NewPipeline has
// validated f when blending is on.
func blendFactorOf(f uint8, alpha, targetAlpha bool) mtlBlendFactor {
	return blendFactors[gpu3d.NormalizeBlendFactor(f, alpha, targetAlpha)]
}

// blendOps maps the virgl blend operations 0 to 4 to the Metal operations.
var blendOps = [...]mtlBlendOperation{
	mtlBlendOperationAdd,
	mtlBlendOperationSubtract,
	mtlBlendOperationReverseSubtract,
	mtlBlendOperationMin,
	mtlBlendOperationMax,
}

// colorWriteMaskOf returns the Metal write mask of a gpu3d write mask. The bits have the reverse order:
// gpu3d has R in bit 0 and A in bit 3, and Metal has R in bit 3 and A in bit 0.
func colorWriteMaskOf(mask uint8) mtlColorWriteMask {
	var m mtlColorWriteMask
	if mask&1 != 0 {
		m |= mtlColorWriteMaskRed
	}
	if mask&2 != 0 {
		m |= mtlColorWriteMaskGreen
	}
	if mask&4 != 0 {
		m |= mtlColorWriteMaskBlue
	}
	if mask&8 != 0 {
		m |= mtlColorWriteMaskAlpha
	}
	return m
}

// colorAttachmentOf returns the color attachment of a pipeline state with the blend state b for a
// target of the pixel format, with or without alpha. The write mask applies with blending and without it.
func colorAttachmentOf(b gpu3d.Blend, format mtlPixelFormat, targetAlpha bool) mtlRenderPipelineColorAttachment {
	c := mtlRenderPipelineColorAttachment{
		pixelFormat:                 format,
		sourceRGBBlendFactor:        mtlBlendFactorOne,
		destinationRGBBlendFactor:   mtlBlendFactorZero,
		rgbBlendOperation:           mtlBlendOperationAdd,
		sourceAlphaBlendFactor:      mtlBlendFactorOne,
		destinationAlphaBlendFactor: mtlBlendFactorZero,
		alphaBlendOperation:         mtlBlendOperationAdd,
		writeMask:                   colorWriteMaskOf(b.WriteMask),
	}
	if b.Enable {
		c.blendingEnabled = true
		c.sourceRGBBlendFactor = blendFactorOf(b.SrcRGB, false, targetAlpha)
		c.destinationRGBBlendFactor = blendFactorOf(b.DstRGB, false, targetAlpha)
		c.rgbBlendOperation = blendOps[b.OpRGB]
		c.sourceAlphaBlendFactor = blendFactorOf(b.SrcA, true, targetAlpha)
		c.destinationAlphaBlendFactor = blendFactorOf(b.DstA, true, targetAlpha)
		c.alphaBlendOperation = blendOps[b.OpA]
	}
	return c
}

// Close releases the pipeline state. A draw that is encoded before uses it all the same. A second call
// does nothing.
func (p *pipelineMetal) Close() {
	if p.state.id == 0 {
		return
	}
	withAutoreleasePool(func() {
		p.state.release()
		p.state = mtlRenderPipelineState{}
	})
}

// checkSlots returns an error when an attribute reads a vertex buffer that the draw does not have.
func (p *pipelineMetal) checkSlots(buffers int) error {
	for _, a := range p.attrs {
		if a.Buffer >= buffers {
			return fmt.Errorf("metal: the attribute at slot %d reads DrawCall.VertexBuffers[%d], which is missing", a.Slot, a.Buffer)
		}
	}
	return nil
}

// samplerKey is the part of a sampler state that changes what a read of a 2D texture of one level
// gives. Equal keys share one sampler state.
type samplerKey struct {
	wrapS, wrapT gpu3d.Wrap
	min, mag     gpu3d.Filter
	border       mtlSamplerBorderColor // 0 unless a wrap is WrapClampToBorder
}

// borderColors are the border colors of Metal. It has no other one.
var borderColors = map[[4]float32]mtlSamplerBorderColor{
	{0, 0, 0, 0}: mtlSamplerBorderColorTransparentBlack,
	{0, 0, 0, 1}: mtlSamplerBorderColorOpaqueBlack,
	{1, 1, 1, 1}: mtlSamplerBorderColorOpaqueWhite,
}

// samplerKeyOf returns the key of the sampler state s, which SamplerDesc.Validate accepted. It drops
// what a read of a 2D texture of one level does not use:
//
//   - WrapR, because the texture has two coordinates, and MipFilter, because it has one level.
//   - Border, unless WrapS or WrapT is WrapClampToBorder.
//   - The level of detail. It only selects the filter: the magnification filter at a level of 0 or below,
//     and the minification filter above 0. So a range of levels at or below 0 gives the magnification
//     filter for both, and a range above 0 gives the minification filter for both.
//
// Metal has three border colors and no bias of the level of detail in a sampler state. The device
// refuses another border color of a wrap that reads it, and a bias that can change the filter, which
// is a bias other than 0 with two different filters. It does not replace them with a near state, which
// would draw wrong texels without a notice.
func samplerKeyOf(s gpu3d.SamplerDesc) (samplerKey, error) {
	k := samplerKey{wrapS: s.WrapS, wrapT: s.WrapT, min: s.MinFilter, mag: s.MagFilter}
	if s.WrapS == gpu3d.WrapClampToBorder || s.WrapT == gpu3d.WrapClampToBorder {
		border, ok := borderColors[s.Border]
		if !ok {
			return samplerKey{}, fmt.Errorf("metal: SamplerDesc.Border %v is not a border color of Metal, which has (0, 0, 0, 0), (0, 0, 0, 1), and (1, 1, 1, 1)", s.Border)
		}
		k.border = border
	}
	if s.MinFilter != s.MagFilter {
		if s.LODBias != 0 {
			return samplerKey{}, fmt.Errorf("metal: SamplerDesc.LODBias %g with two different filters is not supported", s.LODBias)
		}
		switch {
		case s.MaxLOD <= 0:
			k.min = k.mag
		case s.MinLOD > 0:
			k.mag = k.min
		}
	}
	return k, nil
}

// wrapModes maps a gpu3d wrap to a Metal address mode.
var wrapModes = [...]mtlSamplerAddressMode{
	gpu3d.WrapRepeat:        mtlSamplerAddressModeRepeat,
	gpu3d.WrapClampToEdge:   mtlSamplerAddressModeClampToEdge,
	gpu3d.WrapClampToBorder: mtlSamplerAddressModeClampToBorderColor,
	gpu3d.WrapMirrorRepeat:  mtlSamplerAddressModeMirrorRepeat,
}

// filters maps a gpu3d filter to a Metal filter.
var filters = [...]mtlSamplerMinMagFilter{
	gpu3d.FilterNearest: mtlSamplerMinMagFilterNearest,
	gpu3d.FilterLinear:  mtlSamplerMinMagFilterLinear,
}

// descriptor returns the Metal sampler state of the key.
func (k samplerKey) descriptor() *mtlSamplerDescriptor {
	return &mtlSamplerDescriptor{
		minFilter:    filters[k.min],
		magFilter:    filters[k.mag],
		mipFilter:    mtlSamplerMipFilterNotMipmapped,
		sAddressMode: wrapModes[k.wrapS],
		tAddressMode: wrapModes[k.wrapT],
		rAddressMode: mtlSamplerAddressModeClampToEdge,
		borderColor:  k.border,
		lodMaxClamp:  maxLODClamp,
	}
}

// samplerOf returns the sampler state of s from the cache. A full cache releases all its states first.
// A state that an encoded draw uses stays alive through its command buffer.
func (d *DeviceMetal) samplerOf(s gpu3d.SamplerDesc) (mtlSamplerState, error) {
	key, err := samplerKeyOf(s)
	if err != nil {
		return mtlSamplerState{}, err
	}
	if state, ok := d.samplers[key]; ok {
		return state, nil
	}
	if len(d.samplers) >= maxStateCache {
		releaseStates(d.samplers)
	}
	state := d.dev.newSamplerState(key.descriptor())
	if state.id == 0 {
		return mtlSamplerState{}, errors.New("metal: cannot create a sampler state")
	}
	d.samplers[key] = state
	return state, nil
}

// depthStencilKey is a depth and stencil state without the reference, which a draw sets on the encoder.
// A test that is off has the values of the state with both tests off, so equal states share one cache
// entry.
type depthStencilKey struct {
	depthFunc           uint8 // gpu3d.CompareAlways without the depth test
	depthWrite          bool
	stencil             bool
	front, back         gpu3d.StencilFace
	readMask, writeMask uint8
}

// depthStencilKeyOf returns the key of the state s, which DepthStencil.Validate accepted. The depth
// write needs the depth test, as in OpenGL.
func depthStencilKeyOf(s gpu3d.DepthStencil) depthStencilKey {
	k := depthStencilKey{depthFunc: gpu3d.CompareAlways}
	if s.DepthTest {
		k.depthFunc, k.depthWrite = s.DepthFunc, s.DepthWrite
	}
	if s.StencilTest {
		k.stencil, k.front, k.back, k.readMask, k.writeMask = true, s.Front, s.Back, s.ReadMask, s.WriteMask
	}
	return k
}

// compareFunctions maps the virgl compare functions to Metal. The numbers are the same.
var compareFunctions = [...]mtlCompareFunction{
	gpu3d.CompareNever:    mtlCompareFunctionNever,
	gpu3d.CompareLess:     mtlCompareFunctionLess,
	gpu3d.CompareEqual:    mtlCompareFunctionEqual,
	gpu3d.CompareLEqual:   mtlCompareFunctionLessEqual,
	gpu3d.CompareGreater:  mtlCompareFunctionGreater,
	gpu3d.CompareNotEqual: mtlCompareFunctionNotEqual,
	gpu3d.CompareGEqual:   mtlCompareFunctionGreaterEqual,
	gpu3d.CompareAlways:   mtlCompareFunctionAlways,
}

// stencilOperations maps the virgl stencil operations to Metal. The numbers differ: the virgl INCR and
// DECR stop at the ends of the range, and the virgl INVERT is 7, which is the wrapping decrement of
// Metal.
var stencilOperations = [...]mtlStencilOperation{
	gpu3d.StencilKeep:     mtlStencilOperationKeep,
	gpu3d.StencilZero:     mtlStencilOperationZero,
	gpu3d.StencilReplace:  mtlStencilOperationReplace,
	gpu3d.StencilIncr:     mtlStencilOperationIncrementClamp,
	gpu3d.StencilDecr:     mtlStencilOperationDecrementClamp,
	gpu3d.StencilIncrWrap: mtlStencilOperationIncrementWrap,
	gpu3d.StencilDecrWrap: mtlStencilOperationDecrementWrap,
	gpu3d.StencilInvert:   mtlStencilOperationInvert,
}

// descriptor returns the Metal depth and stencil state of the key.
func (k depthStencilKey) descriptor() *mtlDepthStencilDescriptor {
	desc := &mtlDepthStencilDescriptor{
		depthCompareFunction: compareFunctions[k.depthFunc],
		depthWriteEnabled:    k.depthWrite,
	}
	if k.stencil {
		face := func(f gpu3d.StencilFace) *mtlStencilDescriptor {
			return &mtlStencilDescriptor{
				stencilCompareFunction:    compareFunctions[f.Func],
				stencilFailureOperation:   stencilOperations[f.FailOp],
				depthFailureOperation:     stencilOperations[f.DepthFailOp],
				depthStencilPassOperation: stencilOperations[f.PassOp],
				readMask:                  uint32(k.readMask),
				writeMask:                 uint32(k.writeMask),
			}
		}
		desc.frontFaceStencil, desc.backFaceStencil = face(k.front), face(k.back)
	}
	return desc
}

// depthStencilOf returns the depth and stencil state of s from the cache. A full cache releases all its
// states first.
func (d *DeviceMetal) depthStencilOf(s gpu3d.DepthStencil) (mtlDepthStencilState, error) {
	key := depthStencilKeyOf(s)
	if state, ok := d.depthStencils[key]; ok {
		return state, nil
	}
	if len(d.depthStencils) >= maxStateCache {
		releaseStates(d.depthStencils)
	}
	state := d.dev.newDepthStencilState(key.descriptor())
	if state.id == 0 {
		return mtlDepthStencilState{}, errors.New("metal: cannot create a depth and stencil state")
	}
	d.depthStencils[key] = state
	return state, nil
}

// vertexBinding is a vertex buffer of an encoder at one index.
type vertexBinding struct {
	buf            objc.ID
	offset, stride int
}

// constantBinding is the block of constants of one stage of an encoder.
type constantBinding struct {
	buf    objc.ID
	offset int
}

// boundState is the state of a render command encoder that the draws set. A nil object is one that no
// draw of the pass has set.
type boundState struct {
	// valid is false for a new encoder, whose viewport, scissor, cull mode, and winding are those of
	// Metal and not the fields here.
	valid                    bool
	pipeline, depthStencil   objc.ID
	stencilRef               uint32
	cull                     mtlCullMode
	winding                  mtlWinding
	viewport                 mtlViewport
	scissor                  mtlScissorRect
	vsConstants, fsConstants constantBinding
	vertex                   [maxVertexSlots]vertexBinding
	vsTextures, fsTextures   [maxTextureSlots]objc.ID
	vsSamplers, fsSamplers   [maxTextureSlots]objc.ID
}

// renderPass is the open render pass of a device: the encoder, its targets, and the state that its draws
// have set. Consecutive draws with the same targets encode into it.
type renderPass struct {
	enc    mtlRenderCommandEncoder // nil when no pass is open
	target *textureMetal
	depth  *textureMetal // nil for a pass without a depth target
	draws  int           // draws of the pass
	bound  boundState
}

// stageBinding holds the textures and the sampler states that one stage of a draw binds. Slot i is nil
// when the draw binds nothing there.
type stageBinding struct {
	textures [maxTextureSlots]*textureMetal
	samplers [maxTextureSlots]mtlSamplerState
}

// drawBinding holds the objects that one draw binds.
type drawBinding struct {
	target *textureMetal
	depth  *textureMetal // nil for a draw without a depth target
	pipe   *pipelineMetal
	vbs    []*bufferMetal
	ib     *bufferMetal // nil for a draw without indexes
	rect   image.Rectangle
	vs, fs stageBinding
}

// Draw runs one draw call. It tests each object and each range before it encodes anything, so a
// failed draw leaves the render pass unchanged.
func (d *DeviceMetal) Draw(c gpu3d.DrawCall) error {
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
	if err := checkRanges(c, b.pipe, b.vbs, b.ib); err != nil {
		return err
	}
	return d.do(func() error { return d.runDraw(c, &b) })
}

// checkTargets returns an error when the targets of a draw are not those that the pipeline state was
// linked for. A pipeline state of Metal holds the pixel format of its target, the blend state for that
// format, and whether it has a depth target.
func (p *pipelineMetal) checkTargets(target, depth *textureMetal) error {
	if target.desc.Format != p.targetFormat {
		return fmt.Errorf("metal: DrawCall.Target has the format %d, DrawCall.Pipeline has PipelineDesc.TargetFormat %d", target.desc.Format, p.targetFormat)
	}
	if (depth != nil) != p.hasDepth {
		return fmt.Errorf("metal: DrawCall.DepthTarget is set: %t, DrawCall.Pipeline has PipelineDesc.HasDepth %t", depth != nil, p.hasDepth)
	}
	return nil
}

// openTarget returns the texture of t when it is an open render target of d.
func (d *DeviceMetal) openTarget(t gpu3d.Texture) (*textureMetal, error) {
	tex, ok := t.(*textureMetal)
	if !ok || tex == nil || tex.dev != d || tex.tex.id == 0 {
		return nil, errors.New("metal: DrawCall.Target is not an open texture of this device")
	}
	if tex.desc.Usage&gpu3d.UsageRenderTarget == 0 {
		return nil, errors.New("metal: DrawCall.Target has no UsageRenderTarget")
	}
	return tex, nil
}

// openDepthTarget returns the texture of t when it is an open depth target of d with the size of the
// color target. It returns nil when t is nil. Metal needs one size for the two targets.
func (d *DeviceMetal) openDepthTarget(t gpu3d.Texture, target *textureMetal) (*textureMetal, error) {
	if t == nil {
		return nil, nil
	}
	tex, ok := t.(*textureMetal)
	if !ok || tex == nil || tex.dev != d || tex.tex.id == 0 {
		return nil, errors.New("metal: DrawCall.DepthTarget is not an open texture of this device")
	}
	if tex.desc.Usage&gpu3d.UsageDepthStencil == 0 {
		return nil, errors.New("metal: DrawCall.DepthTarget has no UsageDepthStencil")
	}
	if tex.desc.Width != target.desc.Width || tex.desc.Height != target.desc.Height {
		return nil, fmt.Errorf("metal: DrawCall.DepthTarget is %d x %d, DrawCall.Target is %d x %d",
			tex.desc.Width, tex.desc.Height, target.desc.Width, target.desc.Height)
	}
	return tex, nil
}

// openPipeline returns the pipeline of p when it is an open pipeline of d.
func (d *DeviceMetal) openPipeline(p gpu3d.Pipeline) (*pipelineMetal, error) {
	pipe, ok := p.(*pipelineMetal)
	if !ok || pipe == nil || pipe.dev != d || pipe.state.id == 0 {
		return nil, errors.New("metal: DrawCall.Pipeline is not an open pipeline of this device")
	}
	return pipe, nil
}

// openBuffer returns the buffer of b when it is an open buffer of d with the usage use. The field and
// the usage name appear in the error.
func (d *DeviceMetal) openBuffer(b gpu3d.Buffer, field string, use gpu3d.Usage, useName string) (*bufferMetal, error) {
	buf, ok := b.(*bufferMetal)
	if !ok || buf == nil || buf.dev != d || buf.buf.id == 0 {
		return nil, fmt.Errorf("metal: %s is not an open buffer of this device", field)
	}
	if buf.desc.Usage&use == 0 {
		return nil, fmt.Errorf("metal: %s has no %s", field, useName)
	}
	return buf, nil
}

// openVertexBuffers returns the buffers of vbs. Each buffer needs UsageVertex.
func (d *DeviceMetal) openVertexBuffers(vbs []gpu3d.VertexBuffer) ([]*bufferMetal, error) {
	out := make([]*bufferMetal, len(vbs))
	for i, vb := range vbs {
		field := fmt.Sprintf("DrawCall.VertexBuffers[%d].Buffer", i)
		buf, err := d.openBuffer(vb.Buffer, field, gpu3d.UsageVertex, "UsageVertex")
		if err != nil {
			return nil, err
		}
		out[i] = buf
	}
	return out, nil
}

// openIndexBuffer returns the index buffer of b, or nil when b is nil. The buffer needs UsageIndex.
func (d *DeviceMetal) openIndexBuffer(b gpu3d.Buffer) (*bufferMetal, error) {
	if b == nil {
		return nil, nil
	}
	return d.openBuffer(b, "DrawCall.IndexBuffer", gpu3d.UsageIndex, "UsageIndex")
}

// openTextures stores the textures of the bindings of one stage in out. An empty slot stays nil. A
// bound texture is an open sampled texture of d, and it is not the target or the depth target of the
// draw, because Metal cannot read and write a texture in one render pass.
func (d *DeviceMetal) openTextures(field string, list []gpu3d.TextureBinding, target, depth *textureMetal, out *stageBinding) error {
	for i, b := range list {
		if b.Texture == nil {
			continue
		}
		name := fmt.Sprintf("%s[%d].Texture", field, i)
		tex, ok := b.Texture.(*textureMetal)
		if !ok || tex == nil || tex.dev != d || tex.tex.id == 0 {
			return fmt.Errorf("metal: %s is not an open texture of this device", name)
		}
		if tex == target {
			return fmt.Errorf("metal: %s is DrawCall.Target", name)
		}
		if tex == depth {
			return fmt.Errorf("metal: %s is DrawCall.DepthTarget", name)
		}
		if tex.desc.Usage&gpu3d.UsageSampled == 0 {
			return fmt.Errorf("metal: %s has no UsageSampled", name)
		}
		out.textures[i] = tex
	}
	return nil
}

// viewportRect returns the texels whose centers are inside the viewport v. The rasterizer of OpenGL and
// of Direct3D draws no texel outside it, because they clip each primitive to the viewport. Metal clips
// to the viewport with its corners rounded to whole texels at best, so a draw of Metal gets the
// rectangle as a part of its scissor.
func viewportRect(v gpu3d.Viewport) image.Rectangle {
	edge := func(f float64) int { return int(math.Ceil(f - 0.5)) }
	x, y := float64(v.X), float64(v.Y)
	return image.Rect(edge(x), edge(y), edge(x+float64(v.W)), edge(y+float64(v.H)))
}

// drawRect returns the scissor rectangle of a draw into a target with the bounds: the texels of the
// viewport, of the target, and of the scissor of a pipeline that has one. The flag is false when the
// draw paints nothing: it has no vertex, an empty viewport, or an empty scissor.
func drawRect(c gpu3d.DrawCall, pipe *pipelineMetal, bounds image.Rectangle) (image.Rectangle, bool) {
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
// DeviceMetal.RequiresVertexBoundsCheck.
func checkRanges(c gpu3d.DrawCall, pipe *pipelineMetal, vbs []*bufferMetal, ib *bufferMetal) error {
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
func checkVertexRanges(c gpu3d.DrawCall, pipe *pipelineMetal, vbs []*bufferMetal, indexed bool) error {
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
			return fmt.Errorf("metal: DrawCall.VertexBuffers[%d] needs %d bytes, the buffer has %d", slot, need, size)
		}
	}
	return nil
}

// checkIndexRange returns an error when the indexes of the draw end past the index buffer. The first
// index is at IndexOffset + First*IndexSize.
func checkIndexRange(c gpu3d.DrawCall, ib *bufferMetal) error {
	need := int64(c.IndexOffset) + int64(c.IndexSize)*(int64(c.First)+int64(c.Count))
	if size := ib.desc.Size; need > int64(size) {
		return fmt.Errorf("metal: DrawCall.IndexBuffer needs %d bytes, the buffer has %d", need, size)
	}
	return nil
}

// drawSamplers stores the sampler states of the bound slots of one stage in b.
func (d *DeviceMetal) drawSamplers(list []gpu3d.TextureBinding, b *stageBinding) error {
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

// fill gives each slot that a function reads and the draw leaves empty the blank texture or the blank
// sampler of the device, so the function reads (0, 0, 0, 0) there.
func (b *stageBinding) fill(d *DeviceMetal, textures, samplers uint16) {
	for i := range maxTextureSlots {
		if textures&(1<<i) != 0 && b.textures[i] == nil {
			b.textures[i] = d.blank
		}
		if samplers&(1<<i) != 0 && b.samplers[i].id == 0 {
			b.samplers[i] = d.blankSampler
		}
	}
}

// renderPassFor makes the render pass of the targets the open one. Draws with the same targets share a
// pass of at most maxEncoderDraws draws. A new pass takes the pending clears of its targets as its load
// actions.
func (d *DeviceMetal) renderPassFor(target, depth *textureMetal) error {
	if d.pass.enc.id != 0 && d.pass.target == target && d.pass.depth == depth && d.pass.draws < maxEncoderDraws {
		return nil
	}
	cb, err := d.reserveEncoder()
	if err != nil {
		return err
	}
	enc := cb.renderCommandEncoder(passDescriptor(target, depth))
	if enc.id == 0 {
		d.fail(packageError("the command buffer returned no render encoder"))
		return d.lost
	}
	d.pass = renderPass{enc: enc, target: target, depth: depth}
	target.used = d.serial
	if depth != nil {
		depth.used = d.serial
	}
	return nil
}

// stageConstants returns the block of the constant ring with the constants data of one stage of a
// draw, whose function reads size bytes. The bytes after data are 0, so the function never reads the
// constants of an older draw. A stage without constants reads the buffer of zeros of the device.
func (d *DeviceMetal) stageConstants(stage int, data []byte, size int) (constantBinding, error) {
	if size == 0 || len(data) == 0 {
		return constantBinding{buf: d.zero.id}, nil
	}
	block, n, err := d.ring.block(stage, data, size, d.serial)
	if err != nil {
		return constantBinding{}, err
	}
	d.pendingBytes += n
	return constantBinding{buf: block.chunk.buf.id, offset: block.off}, nil
}

// runDraw encodes one draw. Every object that can fail comes before the first command of the draw, so
// an error leaves the render pass without a part of the draw.
func (d *DeviceMetal) runDraw(c gpu3d.DrawCall, b *drawBinding) error {
	if err := d.drawSamplers(c.VSTextures, &b.vs); err != nil {
		return err
	}
	if err := d.drawSamplers(c.FSTextures, &b.fs); err != nil {
		return err
	}
	var dss mtlDepthStencilState
	if b.depth != nil {
		var err error
		if dss, err = d.depthStencilOf(c.DepthStencil); err != nil {
			return err
		}
	}
	b.vs.fill(d, b.pipe.vsTextures, b.pipe.vsSamplers)
	b.fs.fill(d, b.pipe.fsTextures, b.pipe.fsSamplers)
	// A texture that a function reads holds its texels before the pass of the draw starts.
	for _, stage := range []*stageBinding{&b.vs, &b.fs} {
		for _, t := range stage.textures {
			if t != nil {
				if err := d.resolve(t); err != nil {
					return err
				}
			}
		}
	}
	if err := d.renderPassFor(b.target, b.depth); err != nil {
		return err
	}
	// The pass is open, so no commit comes between the constants and the draw that reads them.
	vsConstants, err := d.stageConstants(0, c.VSConstants, b.pipe.vsConstants)
	if err != nil {
		return err
	}
	fsConstants, err := d.stageConstants(1, c.FSConstants, b.pipe.fsConstants)
	if err != nil {
		return err
	}

	want := boundState{
		valid:        true,
		pipeline:     b.pipe.state.id,
		depthStencil: dss.id,
		stencilRef:   uint32(c.DepthStencil.StencilRef),
		cull:         b.pipe.cull,
		winding:      b.pipe.winding,
		viewport: mtlViewport{
			originX: float64(c.Viewport.X),
			originY: float64(c.Viewport.Y),
			width:   float64(c.Viewport.W),
			height:  float64(c.Viewport.H),
			znear:   float64(c.Viewport.MinZ),
			zfar:    float64(c.Viewport.MaxZ),
		},
		scissor: mtlScissorRect{
			x:      uintptr(b.rect.Min.X),
			y:      uintptr(b.rect.Min.Y),
			width:  uintptr(b.rect.Dx()),
			height: uintptr(b.rect.Dy()),
		},
		vsConstants: vsConstants,
		fsConstants: fsConstants,
	}
	// A line and a point have no face. Metal takes them as front faces, so the stencil test of the front
	// applies, and the cull mode must not drop them.
	if c.Topology != gpu3d.TopologyTriangles {
		want.cull = mtlCullModeNone
	}
	serial := d.serial
	for slot, end := range b.pipe.ends {
		if end == 0 {
			continue
		}
		vb, buf := c.VertexBuffers[slot], b.vbs[slot]
		if vb.Offset+end > buf.desc.Size {
			// No element of the buffer is inside it. Metal does not take an offset at or past the end of
			// a buffer, and an indexed draw that reads no vertex is valid. The slot reads zeros.
			want.vertex[slot] = vertexBinding{buf: d.zero.id}
			continue
		}
		want.vertex[slot] = vertexBinding{buf: buf.buf.id, offset: vb.Offset, stride: vb.Stride}
		buf.used = serial
	}
	for i := range maxTextureSlots {
		if t := b.vs.textures[i]; t != nil {
			want.vsTextures[i], t.used = t.sampled().id, serial
		}
		if t := b.fs.textures[i]; t != nil {
			want.fsTextures[i], t.used = t.sampled().id, serial
		}
		want.vsSamplers[i], want.fsSamplers[i] = b.vs.samplers[i].id, b.fs.samplers[i].id
	}
	d.pass.apply(&want)

	enc := d.pass.enc
	instances := max(c.Instances, 1)
	primitive := primitiveTypes[c.Topology]
	if b.ib != nil {
		indexType := mtlIndexTypeUInt16
		if c.IndexSize == 4 {
			indexType = mtlIndexTypeUInt32
		}
		enc.drawIndexedPrimitives(primitive, c.Count, indexType, b.ib.buf, c.IndexOffset+c.First*c.IndexSize, instances, c.BaseVertex, 0)
		b.ib.used = serial
	} else {
		enc.drawPrimitives(primitive, c.First, c.Count, instances, 0)
	}
	b.target.used = serial
	if b.depth != nil {
		b.depth.used = serial
	}
	d.pass.draws++
	d.draws++
	d.settle()
	return nil
}

// primitiveTypes maps a topology to the Metal primitive type. DrawCall.Validate refuses an unknown
// topology.
var primitiveTypes = [...]mtlPrimitiveType{
	gpu3d.TopologyTriangles: mtlPrimitiveTypeTriangle,
	gpu3d.TopologyLines:     mtlPrimitiveTypeLine,
	gpu3d.TopologyPoints:    mtlPrimitiveTypePoint,
}

// apply sets the state want on the encoder of the pass. It sends only what differs from the state that
// the draws before have set, and it leaves an object alone that want does not name.
func (p *renderPass) apply(want *boundState) {
	enc, b := p.enc, &p.bound
	if b.pipeline != want.pipeline {
		enc.setRenderPipelineState(mtlRenderPipelineState{want.pipeline})
	}
	if want.depthStencil == 0 {
		// A pass without a depth target has no depth and stencil state.
		want.depthStencil, want.stencilRef = b.depthStencil, b.stencilRef
	}
	if b.depthStencil != want.depthStencil {
		enc.setDepthStencilState(mtlDepthStencilState{want.depthStencil})
	}
	if b.stencilRef != want.stencilRef {
		enc.setStencilReferenceValue(want.stencilRef)
	}
	if !b.valid || b.cull != want.cull {
		enc.setCullMode(want.cull)
	}
	if !b.valid || b.winding != want.winding {
		enc.setFrontFacingWinding(want.winding)
	}
	if !b.valid || b.viewport != want.viewport {
		enc.setViewport(want.viewport)
	}
	if !b.valid || b.scissor != want.scissor {
		enc.setScissorRect(want.scissor)
	}
	if b.vsConstants != want.vsConstants {
		enc.setVertexBuffer(mtlBuffer{want.vsConstants.buf}, want.vsConstants.offset, vertexConstantSlot)
	}
	if b.fsConstants != want.fsConstants {
		enc.setFragmentBuffer(mtlBuffer{want.fsConstants.buf}, want.fsConstants.offset, fragmentConstantSlot)
	}
	for i := range maxVertexSlots {
		v := &want.vertex[i]
		if v.buf == 0 {
			*v = b.vertex[i]
		} else if *v != b.vertex[i] {
			enc.setVertexBufferWithStride(mtlBuffer{v.buf}, v.offset, v.stride, i)
		}
	}
	for i := range maxTextureSlots {
		if t := &want.vsTextures[i]; *t == 0 {
			*t = b.vsTextures[i]
		} else if *t != b.vsTextures[i] {
			enc.setVertexTexture(mtlTexture{*t}, i)
		}
		if t := &want.fsTextures[i]; *t == 0 {
			*t = b.fsTextures[i]
		} else if *t != b.fsTextures[i] {
			enc.setFragmentTexture(mtlTexture{*t}, i)
		}
		if s := &want.vsSamplers[i]; *s == 0 {
			*s = b.vsSamplers[i]
		} else if *s != b.vsSamplers[i] {
			enc.setVertexSamplerState(mtlSamplerState{*s}, i)
		}
		if s := &want.fsSamplers[i]; *s == 0 {
			*s = b.fsSamplers[i]
		} else if *s != b.fsSamplers[i] {
			enc.setFragmentSamplerState(mtlSamplerState{*s}, i)
		}
	}
	*b = *want
}
