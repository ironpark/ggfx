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

package virgl

import (
	"bytes"
	"errors"
	"fmt"
	"image"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// Limits of the object tables of one decoder. Each value is an inclusive bound.
const (
	maxSubContexts    = 64       // sub-contexts of one decoder, sub-context 0 included
	maxObjects        = 4096     // objects of one sub-context
	maxConnObjects    = 8192     // objects of one decoder
	maxConnShaders    = 1024     // shader objects of one decoder, complete or not
	maxConnShaderText = 16 << 20 // announced bytes of the incomplete shaders of one decoder
	maxShaderText     = 1 << 20  // bytes of one shader text, zero byte included
	maxShaderStage    = 5        // largest stage of BIND_SHADER
	maxVertexElements = 16       // elements of one VERTEX_ELEMENTS object
	maxVertexBuffer   = 15       // largest vertex buffer index
	maxVertexOffset   = 2047     // largest element offset, in bytes
	shaderContinue    = 1 << 31  // bit of the offset word that marks a continuation part
)

// Limits of the object tables of one family. Each value is an inclusive bound. A limit holds for the
// sum of all decoders of the family, in addition to the limits of each decoder.
const (
	maxFamilyObjects    = 32768    // objects of one family
	maxFamilyShaders    = 4096     // shader objects of one family, complete or not
	maxFamilyShaderText = 64 << 20 // announced bytes of the incomplete shaders of one family
)

// Word counts of the objects, handle included. Each count comes from the header.
const (
	blendWords        = 11 // VIRGL_OBJ_BLEND_SIZE
	rasterizerWords   = 9  // VIRGL_OBJ_RS_SIZE
	dsaWords          = 5  // VIRGL_OBJ_DSA_SIZE
	surfaceWords      = 5  // VIRGL_OBJ_SURFACE_SIZE
	samplerViewWords  = 6  // VIRGL_OBJ_SAMPLER_VIEW_SIZE
	samplerStateWords = 9  // VIRGL_OBJ_SAMPLER_STATE_SIZE
	shaderMinWords    = 5  // VIRGL_OBJ_SHADER_HDR_SIZE with no stream output
)

// blendObject is a BLEND object. The logic op function and the dither bits are not kept.
type blendObject struct {
	logicOp bool // S0 bit 1
	targets [8]gpu3d.Blend
}

// rasterizerObject is a RASTERIZER object.
type rasterizerObject struct {
	clipHalfZ, scissor, frontCCW, discard, flatShade bool
	offsetTri                                        bool // the polygon offset of filled triangles
	cullFace                                         uint8
	fillFront, fillBack                              uint8
	raw                                              [8]uint32 // the words after the handle
}

// stencilFace is one stencil word of a DSA object: S1 for the front face or S2 for the back face. The
// functions and the operations use the numbers of gpu3d.
type stencilFace struct {
	enabled     bool  // bit 0
	fn          uint8 // bits 1 to 3
	failOp      uint8 // bits 4 to 6, the operation when the stencil test fails
	passOp      uint8 // bits 7 to 9, the operation when both tests pass
	depthFailOp uint8 // bits 10 to 12, the operation when the depth test fails
	valueMask   uint8 // bits 13 to 20
	writeMask   uint8 // bits 21 to 28
}

// dsaObject is a DSA object. The alpha test is not decoded, and the draw reads it from the raw words.
type dsaObject struct {
	depthTest  bool           // S0 bit 0
	depthWrite bool           // S0 bit 1
	depthFunc  uint8          // S0 bits 2 to 4
	stencil    [2]stencilFace // the front face from S1 and the back face from S2
	raw        [4]uint32      // the words after the handle, as they arrive
}

// shaderObject is a SHADER object. Its text arrives in parts until it is complete.
type shaderObject struct {
	stage  uint32
	shader *tgsi.Shader // nil until the text is complete
	text   []byte
	want   int // full length with the zero byte
}

// vertexElement is one element of a VERTEX_ELEMENTS object.
type vertexElement struct {
	offset, divisor, buffer uint32
	format                  gpu3d.Format
	input                   tgsi.InputType // the type that the vertex shader reads before it converts the values
}

// vertexElementsObject is a VERTEX_ELEMENTS object with 0 to 16 elements.
type vertexElementsObject struct{ elements []vertexElement }

// surfaceObject is a SURFACE object. The level and layers words hold a texture surface.
type surfaceObject struct{ resource, format, level, layers uint32 }

// objectCounts holds the share of the decoder limits that the stored objects use. The counts of a
// decoder also add to the counts of its family, which hold the family limits.
type objectCounts struct {
	objects int // stored objects, shaders included
	shaders int // shader objects, complete or not
	text    int // announced lengths of the incomplete shaders, in bytes

	family *objectCounts // the counts of the family, or nil
}

// add changes the counts by the share of one stored object. Pass +1 when the object is
// stored and -1 when it is removed.
func (k *objectCounts) add(v any, sign int) {
	sh, isShader := v.(*shaderObject)
	for c := k; c != nil; c = c.family {
		c.objects += sign
		if !isShader {
			continue
		}
		c.shaders += sign
		if sh.shader == nil {
			c.text += sign * sh.want
		}
	}
}

// addText changes the announced bytes of the incomplete shaders by n.
func (k *objectCounts) addText(n int) {
	for c := k; c != nil; c = c.family {
		c.text += n
	}
}

// release gives the whole share of the decoder back to its family and sets the counts to zero.
func (k *objectCounts) release() {
	if k.family != nil {
		k.family.objects -= k.objects
		k.family.shaders -= k.shaders
		k.family.text -= k.text
	}
	k.objects, k.shaders, k.text = 0, 0, 0
}

// removeAll gives back the share of each object in objects.
func (k *objectCounts) removeAll(objects map[uint32]any) {
	for _, v := range objects {
		k.add(v, -1)
	}
}

// subContext holds the objects, the bound objects, and the render state of one sub-context.
type subContext struct {
	objects                                map[uint32]any
	counts                                 *objectCounts                 // the totals of the decoder
	blend, rasterizer, dsa, vertexElements uint32                        // bound handles, 0 is none
	shaders                                [6]uint32                     // bound shader handles by stage
	framebuffer                            struct{ color, depth uint32 } // surface handles, 0 is none
	viewport                               [6]float32                    // scale x, y, z and translate x, y, z of viewport 0
	viewportSet                            bool                          // SET_VIEWPORT_STATE has set viewport 0
	scissor                                image.Rectangle               // scissor 0, kept when scissorSet is true
	scissorSet                             bool
	vertexBuffers                          []vertexBufferBinding      // SET_VERTEX_BUFFERS, indexed by buffer
	indexBuffer                            indexBufferBinding         // SET_INDEX_BUFFER
	constants                              [2][]byte                  // vertex and fragment constants
	views, samplers                        [2][maxSamplerSlots]uint32 // view and sampler state handles by stage and slot, 0 is none
	sampleMask                             uint32                     // SET_SAMPLE_MASK, all ones until it is set
	stencilRef                             uint32                     // SET_STENCIL_REF: the front reference in bits 0 to 7, the back one in bits 8 to 15
}

// contextTable holds the sub-contexts of one decoder, the current one, and the totals of the decoder.
type contextTable struct {
	subs    map[uint32]*subContext
	current uint32
	counts  objectCounts
}

// newSubContext returns an empty sub-context that counts on counts.
func newSubContext(counts *objectCounts) *subContext {
	return &subContext{objects: make(map[uint32]any), counts: counts, sampleMask: 0xffffffff}
}

// newContextTable returns a table with sub-context 0 as the current one.
func newContextTable() *contextTable {
	t := &contextTable{subs: make(map[uint32]*subContext)}
	t.subs[0] = newSubContext(&t.counts)
	return t
}

// cur returns the current sub-context. The table always holds it.
func (t *contextTable) cur() *subContext {
	return t.subs[t.current]
}

// objectCommand applies one object or sub-context command to the table.
func (t *contextTable) objectCommand(cmd, obj uint8, args []uint32) error {
	switch cmd {
	case proto.CmdCreateObject:
		return t.cur().createObject(obj, args)
	case proto.CmdBindObject:
		return t.cur().bindObject(obj, args)
	case proto.CmdBindShader:
		return t.cur().bindShader(args)
	case proto.CmdDestroyObject:
		return t.cur().destroyObject(obj, args)
	case proto.CmdCreateSubCtx:
		return t.createSubCtx(args)
	case proto.CmdSetSubCtx:
		return t.setSubCtx(args)
	case proto.CmdDestroySubCtx:
		return t.destroySubCtx(args)
	}
	return fmt.Errorf("virgl: %s is not an object command", proto.CmdName(cmd))
}

// createSubCtx adds the sub-context whose ID is args[0].
func (t *contextTable) createSubCtx(args []uint32) error {
	if len(args) != 1 {
		return countError("CREATE_SUB_CTX", args, 1)
	}
	id := args[0]
	if _, ok := t.subs[id]; ok {
		return fmt.Errorf("virgl: sub-context %d: the ID is already in use", id)
	}
	if len(t.subs) >= maxSubContexts {
		return fmt.Errorf("virgl: sub-context %d: the connection holds %d sub-contexts, the limit is %d",
			id, len(t.subs), maxSubContexts)
	}
	t.subs[id] = newSubContext(&t.counts)
	return nil
}

// setSubCtx makes the sub-context whose ID is args[0] the current one.
func (t *contextTable) setSubCtx(args []uint32) error {
	if len(args) != 1 {
		return countError("SET_SUB_CTX", args, 1)
	}
	if _, ok := t.subs[args[0]]; !ok {
		return fmt.Errorf("virgl: sub-context %d: unknown ID", args[0])
	}
	t.current = args[0]
	return nil
}

// destroySubCtx removes the sub-context whose ID is args[0] and all its objects. The current one becomes 0.
func (t *contextTable) destroySubCtx(args []uint32) error {
	if len(args) != 1 {
		return countError("DESTROY_SUB_CTX", args, 1)
	}
	id := args[0]
	if id == 0 {
		return errors.New("virgl: sub-context 0: ID 0 cannot be destroyed")
	}
	sub, ok := t.subs[id]
	if !ok {
		return fmt.Errorf("virgl: sub-context %d: unknown ID", id)
	}
	t.counts.removeAll(sub.objects)
	delete(t.subs, id)
	if t.current == id {
		t.current = 0
	}
	return nil
}

// countError names a command or object, its handle, and both word counts.
func countError(name string, args []uint32, want int) error {
	if len(args) == 0 {
		return fmt.Errorf("virgl: %s: got 0 words, want %d", name, want)
	}
	return fmt.Errorf("virgl: %s handle %d: got %d words, want %d", name, args[0], len(args), want)
}

// verifyRoom fails when the current sub-context, the decoder, or the family holds the most objects.
func (c *subContext) verifyRoom(name string, handle uint32) error {
	if len(c.objects) >= maxObjects {
		return fmt.Errorf("virgl: %s handle %d: the sub-context holds %d objects, the limit is %d",
			name, handle, len(c.objects), maxObjects)
	}
	if c.counts.objects >= maxConnObjects {
		return fmt.Errorf("virgl: %s handle %d: the connection holds %d objects, the limit is %d",
			name, handle, c.counts.objects, maxConnObjects)
	}
	if f := c.counts.family; f != nil && f.objects >= maxFamilyObjects {
		return fmt.Errorf("virgl: %s handle %d: the family holds %d objects, the limit is %d",
			name, handle, f.objects, maxFamilyObjects)
	}
	return nil
}

// verifyShaderRoom fails when one more shader of length bytes would pass a limit of the decoder or the family.
func (c *subContext) verifyShaderRoom(handle uint32, length int) error {
	if c.counts.shaders >= maxConnShaders {
		return fmt.Errorf("virgl: SHADER handle %d: the connection holds %d shaders, the limit is %d",
			handle, c.counts.shaders, maxConnShaders)
	}
	if c.counts.text+length > maxConnShaderText {
		return fmt.Errorf("virgl: SHADER handle %d: the incomplete shaders would announce %d bytes, the limit is %d",
			handle, c.counts.text+length, maxConnShaderText)
	}
	f := c.counts.family
	if f == nil {
		return nil
	}
	if f.shaders >= maxFamilyShaders {
		return fmt.Errorf("virgl: SHADER handle %d: the family holds %d shaders, the limit is %d",
			handle, f.shaders, maxFamilyShaders)
	}
	if f.text+length > maxFamilyShaderText {
		return fmt.Errorf("virgl: SHADER handle %d: the incomplete shaders of the family would announce %d bytes, the limit is %d",
			handle, f.text+length, maxFamilyShaderText)
	}
	return nil
}

// createObject stores a new object of type obj. A SHADER command goes to createShader.
func (c *subContext) createObject(obj uint8, args []uint32) error {
	if len(args) == 0 {
		return errors.New("virgl: CREATE_OBJECT: got 0 words, want a handle")
	}
	handle := args[0]
	name := proto.ObjectName(obj)
	if handle == 0 {
		return fmt.Errorf("virgl: %s handle 0: handle 0 is reserved", name)
	}
	if obj == proto.ObjectShader {
		return c.createShader(handle, args)
	}
	if _, ok := c.objects[handle]; ok {
		return fmt.Errorf("virgl: %s handle %d: the handle is already in use", name, handle)
	}
	if err := c.verifyRoom(name, handle); err != nil {
		return err
	}
	v, err := decodeObject(obj, args)
	if err != nil {
		return err
	}
	c.objects[handle] = v
	c.counts.add(v, +1)
	return nil
}

// decodeObject builds the object of type obj from its words. args holds the handle first.
func decodeObject(obj uint8, args []uint32) (any, error) {
	name := proto.ObjectName(obj)
	switch obj {
	case proto.ObjectBlend:
		if len(args) != blendWords {
			return nil, countError(name, args, blendWords)
		}
		return decodeBlend(args), nil
	case proto.ObjectRasterizer:
		if len(args) != rasterizerWords {
			return nil, countError(name, args, rasterizerWords)
		}
		return decodeRasterizer(args), nil
	case proto.ObjectDSA:
		if len(args) != dsaWords {
			return nil, countError(name, args, dsaWords)
		}
		return decodeDSA(args), nil
	case proto.ObjectSurface:
		if len(args) != surfaceWords {
			return nil, countError(name, args, surfaceWords)
		}
		return surfaceObject{resource: args[1], format: args[2], level: args[3], layers: args[4]}, nil
	case proto.ObjectSamplerView:
		if len(args) != samplerViewWords {
			return nil, countError(name, args, samplerViewWords)
		}
		v := decodeSamplerView(args)
		if err := v.validate(args[0]); err != nil {
			return nil, err
		}
		return v, nil
	case proto.ObjectSamplerState:
		if len(args) != samplerStateWords {
			return nil, countError(name, args, samplerStateWords)
		}
		s := decodeSamplerState(args)
		if err := s.validate(args[0]); err != nil {
			return nil, err
		}
		return s, nil
	case proto.ObjectVertexElements:
		ve, err := decodeVertexElements(args)
		if err != nil {
			return nil, err
		}
		return ve, nil
	}
	return nil, fmt.Errorf("virgl: %s handle %d: the object type is not supported", name, args[0])
}

// bitSet reports whether bit n of w is set.
func bitSet(w uint32, n uint) bool {
	return w>>n&1 != 0
}

// field returns the width bits of w that start at bit shift.
func field(w uint32, shift, width uint) uint32 {
	return w >> shift & (uint32(1)<<width - 1)
}

// decodeBlend reads a BLEND object. args holds the handle, S0, S1, and eight S2 words.
func decodeBlend(args []uint32) blendObject {
	var b blendObject
	b.logicOp = bitSet(args[1], 1)
	for i := range b.targets {
		b.targets[i] = decodeBlendTarget(args[3+i])
	}
	return b
}

// decodeBlendTarget reads one S2 word of a BLEND object.
func decodeBlendTarget(w uint32) gpu3d.Blend {
	return gpu3d.Blend{
		Enable:    bitSet(w, 0),
		OpRGB:     uint8(field(w, 1, 3)),
		SrcRGB:    uint8(field(w, 4, 5)),
		DstRGB:    uint8(field(w, 9, 5)),
		OpA:       uint8(field(w, 14, 3)),
		SrcA:      uint8(field(w, 17, 5)),
		DstA:      uint8(field(w, 22, 5)),
		WriteMask: uint8(field(w, 27, 4)),
	}
}

// decodeRasterizer reads a RASTERIZER object. args holds the handle, then eight state words.
func decodeRasterizer(args []uint32) rasterizerObject {
	s0 := args[1]
	r := rasterizerObject{
		flatShade: bitSet(s0, 0),
		clipHalfZ: bitSet(s0, 2),
		discard:   bitSet(s0, 3),
		cullFace:  uint8(field(s0, 8, 2)),
		fillFront: uint8(field(s0, 10, 2)),
		fillBack:  uint8(field(s0, 12, 2)),
		scissor:   bitSet(s0, 14),
		frontCCW:  bitSet(s0, 15),
		offsetTri: bitSet(s0, rsOffsetTriBit),
	}
	copy(r.raw[:], args[1:])
	return r
}

// decodeDSA reads a DSA object. args holds the handle, then four state words. The README of
// testdata/limited names the recording that proves the position of each field.
func decodeDSA(args []uint32) dsaObject {
	s0 := args[1]
	d := dsaObject{
		depthTest:  bitSet(s0, 0),
		depthWrite: bitSet(s0, 1),
		depthFunc:  uint8(field(s0, 2, 3)),
		stencil:    [2]stencilFace{decodeStencilFace(args[2]), decodeStencilFace(args[3])},
	}
	copy(d.raw[:], args[1:])
	return d
}

// decodeStencilFace reads the S1 or the S2 word of a DSA object.
func decodeStencilFace(w uint32) stencilFace {
	return stencilFace{
		enabled:     bitSet(w, 0),
		fn:          uint8(field(w, 1, 3)),
		failOp:      uint8(field(w, 4, 3)),
		passOp:      uint8(field(w, 7, 3)),
		depthFailOp: uint8(field(w, 10, 3)),
		valueMask:   uint8(field(w, 13, 8)),
		writeMask:   uint8(field(w, 21, 8)),
	}
}

// decodeVertexElements reads a VERTEX_ELEMENTS object with 0 to 16 elements.
func decodeVertexElements(args []uint32) (vertexElementsObject, error) {
	handle := args[0]
	n := len(args) - 1
	if n%4 != 0 || n/4 > maxVertexElements {
		return vertexElementsObject{}, fmt.Errorf(
			"virgl: VERTEX_ELEMENTS handle %d: got %d words, want 1 + 4*n for n from 0 to %d",
			handle, len(args), maxVertexElements)
	}
	elems := make([]vertexElement, n/4)
	for i := range elems {
		e, err := decodeVertexElement(handle, i, args[1+4*i:5+4*i])
		if err != nil {
			return vertexElementsObject{}, err
		}
		elems[i] = e
	}
	return vertexElementsObject{elements: elems}, nil
}

// decodeVertexElement reads element i from its four words: offset, divisor, buffer index, and format.
func decodeVertexElement(handle uint32, i int, w []uint32) (vertexElement, error) {
	offset, divisor, buffer, format := w[0], w[1], w[2], w[3]
	if offset > maxVertexOffset {
		return vertexElement{}, fmt.Errorf("virgl: VERTEX_ELEMENTS handle %d: element %d offset %d is above %d",
			handle, i, offset, maxVertexOffset)
	}
	if buffer > maxVertexBuffer {
		return vertexElement{}, fmt.Errorf("virgl: VERTEX_ELEMENTS handle %d: element %d buffer index %d is above %d",
			handle, i, buffer, maxVertexBuffer)
	}
	in, ok := vertexFormat(format)
	if !ok {
		return vertexElement{}, fmt.Errorf("virgl: VERTEX_ELEMENTS handle %d: element %d format %d is not a vertex format",
			handle, i, format)
	}
	return vertexElement{offset: offset, divisor: divisor, buffer: buffer, format: in.format, input: in.typ}, nil
}

// createShader stores the first part of a shader, or adds a continuation part to it.
func (c *subContext) createShader(handle uint32, args []uint32) error {
	if len(args) < shaderMinWords {
		return fmt.Errorf("virgl: SHADER handle %d: got %d words, want at least %d", handle, len(args), shaderMinWords)
	}
	stage, offset := args[1], args[2]
	if args[4] != 0 {
		return fmt.Errorf("virgl: SHADER handle %d: stream output count %d, want 0", handle, args[4])
	}
	if stage > proto.StageFragment {
		return fmt.Errorf("virgl: SHADER handle %d: stage %d is not vertex or fragment", handle, stage)
	}
	words := args[shaderMinWords:]
	if offset&shaderContinue != 0 {
		return c.continueShader(handle, stage, offset&^shaderContinue, words)
	}
	return c.startShader(handle, stage, offset, words)
}

// startShader stores a first part. The length word is the full length with the zero byte.
func (c *subContext) startShader(handle, stage, length uint32, words []uint32) error {
	if _, ok := c.objects[handle]; ok {
		return fmt.Errorf("virgl: SHADER handle %d: the handle is already in use", handle)
	}
	if length == 0 || length > maxShaderText {
		return fmt.Errorf("virgl: SHADER handle %d: length %d is not in 1 to %d", handle, length, maxShaderText)
	}
	if err := c.verifyRoom("SHADER", handle); err != nil {
		return err
	}
	if err := c.verifyShaderRoom(handle, int(length)); err != nil {
		return err
	}
	sh := &shaderObject{stage: stage, want: int(length)}
	sh.addWords(words)
	c.objects[handle] = sh
	c.counts.add(sh, +1)
	if len(sh.text) < sh.want {
		return nil
	}
	return c.finishShader(handle, sh)
}

// continueShader adds a continuation part to an incomplete shader. The offset is the byte count so far.
func (c *subContext) continueShader(handle, stage, offset uint32, words []uint32) error {
	v, ok := c.objects[handle]
	if !ok {
		return fmt.Errorf("virgl: SHADER handle %d: continuation of an unknown handle", handle)
	}
	sh, ok := v.(*shaderObject)
	if !ok {
		return fmt.Errorf("virgl: SHADER handle %d: continuation of a %s object", handle, proto.ObjectName(objectType(v)))
	}
	if sh.shader != nil {
		return fmt.Errorf("virgl: SHADER handle %d: continuation of a complete shader", handle)
	}
	if stage != sh.stage {
		return fmt.Errorf("virgl: SHADER handle %d: continuation stage %d, first part stage %d", handle, stage, sh.stage)
	}
	if int(offset) != len(sh.text) {
		return fmt.Errorf("virgl: SHADER handle %d: continuation offset %d, want %d", handle, offset, len(sh.text))
	}
	sh.addWords(words)
	if len(sh.text) < sh.want {
		return nil
	}
	return c.finishShader(handle, sh)
}

// finishShader parses a complete text. A text that does not parse removes the object.
func (c *subContext) finishShader(handle uint32, sh *shaderObject) error {
	s, err := parseShaderText(sh.text, sh.stage)
	if err != nil {
		c.counts.add(sh, -1)
		delete(c.objects, handle)
		return fmt.Errorf("virgl: SHADER handle %d: %w", handle, err)
	}
	c.counts.addText(-sh.want)
	sh.shader = s
	sh.text = nil
	return nil
}

// addWords appends the text bytes of words. It stops at the full length.
func (s *shaderObject) addWords(words []uint32) {
	need := s.want - len(s.text)
	for _, w := range words {
		for k := 0; k < 4 && need > 0; k++ {
			s.text = append(s.text, byte(w>>(8*k)))
			need--
		}
		if need == 0 {
			return
		}
	}
}

// parseShaderText verifies the zero byte at its end, then parses the text without it.
func parseShaderText(text []byte, stage uint32) (*tgsi.Shader, error) {
	if len(text) == 0 || text[len(text)-1] != 0 {
		return nil, errors.New("the text has no zero byte at its end")
	}
	body := text[:len(text)-1]
	if bytes.IndexByte(body, 0) >= 0 {
		return nil, errors.New("the text has a zero byte before its end")
	}
	s, err := tgsi.Parse(string(body))
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	parsed := uint32(proto.StageFragment)
	if s.Vertex {
		parsed = proto.StageVertex
	}
	if parsed != stage {
		return nil, fmt.Errorf("stage word %d, the text is stage %d", stage, parsed)
	}
	return s, nil
}

// bindSlot returns the bound handle of an object type. It returns nil for a type that cannot be bound.
func (c *subContext) bindSlot(obj uint8) *uint32 {
	switch obj {
	case proto.ObjectBlend:
		return &c.blend
	case proto.ObjectRasterizer:
		return &c.rasterizer
	case proto.ObjectDSA:
		return &c.dsa
	case proto.ObjectVertexElements:
		return &c.vertexElements
	}
	return nil
}

// bindObject binds the object of type obj that args[0] names. Handle 0 unbinds.
func (c *subContext) bindObject(obj uint8, args []uint32) error {
	name := "BIND_OBJECT " + proto.ObjectName(obj)
	if len(args) != 1 {
		return countError(name, args, 1)
	}
	handle := args[0]
	slot := c.bindSlot(obj)
	if slot == nil {
		return fmt.Errorf("virgl: %s handle %d: the type cannot be bound", name, handle)
	}
	if handle == 0 {
		*slot = 0
		return nil
	}
	v, ok := c.objects[handle]
	if !ok {
		return fmt.Errorf("virgl: %s handle %d: unknown handle", name, handle)
	}
	if objectType(v) != obj {
		return fmt.Errorf("virgl: %s handle %d: the handle is a %s object", name, handle, proto.ObjectName(objectType(v)))
	}
	*slot = handle
	return nil
}

// bindShader binds the shader that args[0] names to the stage args[1]. Handle 0 unbinds.
func (c *subContext) bindShader(args []uint32) error {
	if len(args) != 2 {
		return countError("BIND_SHADER", args, 2)
	}
	handle, stage := args[0], args[1]
	if stage > maxShaderStage {
		return fmt.Errorf("virgl: BIND_SHADER handle %d: stage %d is not in 0 to %d", handle, stage, maxShaderStage)
	}
	if handle == 0 {
		c.shaders[stage] = 0
		return nil
	}
	if stage > proto.StageFragment {
		return fmt.Errorf("virgl: BIND_SHADER handle %d: stage %d takes no shader", handle, stage)
	}
	if err := c.verifyBindable(handle, stage); err != nil {
		return err
	}
	c.shaders[stage] = handle
	return nil
}

// verifyBindable fails unless handle is a complete shader of the stage.
func (c *subContext) verifyBindable(handle, stage uint32) error {
	v, ok := c.objects[handle]
	if !ok {
		return fmt.Errorf("virgl: BIND_SHADER handle %d: unknown handle", handle)
	}
	sh, ok := v.(*shaderObject)
	if !ok {
		return fmt.Errorf("virgl: BIND_SHADER handle %d: the handle is a %s object", handle, proto.ObjectName(objectType(v)))
	}
	if sh.shader == nil {
		return fmt.Errorf("virgl: BIND_SHADER handle %d: the shader is not complete", handle)
	}
	if sh.stage != stage {
		return fmt.Errorf("virgl: BIND_SHADER handle %d: the shader is stage %d, not %d", handle, sh.stage, stage)
	}
	return nil
}

// destroyObject removes the object of type obj that args[0] names, and unbinds it.
func (c *subContext) destroyObject(obj uint8, args []uint32) error {
	name := "DESTROY_OBJECT " + proto.ObjectName(obj)
	if len(args) != 1 {
		return countError(name, args, 1)
	}
	handle := args[0]
	v, ok := c.objects[handle]
	if !ok {
		return fmt.Errorf("virgl: %s handle %d: unknown handle", name, handle)
	}
	if objectType(v) != obj {
		return fmt.Errorf("virgl: %s handle %d: the handle is a %s object", name, handle, proto.ObjectName(objectType(v)))
	}
	c.counts.add(v, -1)
	delete(c.objects, handle)
	c.unbind(handle)
	return nil
}

// unbind clears each bound slot, each shader stage, each surface of the framebuffer, and each view and
// sampler slot that hold handle. A later object with the same handle is not bound.
func (c *subContext) unbind(handle uint32) {
	for _, obj := range []uint8{proto.ObjectBlend, proto.ObjectRasterizer, proto.ObjectDSA, proto.ObjectVertexElements} {
		if slot := c.bindSlot(obj); *slot == handle {
			*slot = 0
		}
	}
	for i, h := range c.shaders {
		if h == handle {
			c.shaders[i] = 0
		}
	}
	if c.framebuffer.color == handle {
		c.framebuffer.color = 0
	}
	if c.framebuffer.depth == handle {
		c.framebuffer.depth = 0
	}
	for _, slots := range []*[2][maxSamplerSlots]uint32{&c.views, &c.samplers} {
		for stage := range slots {
			for i, h := range slots[stage] {
				if h == handle {
					slots[stage][i] = 0
				}
			}
		}
	}
}

// objectType returns the object type number of a stored object.
func objectType(v any) uint8 {
	switch v.(type) {
	case blendObject:
		return proto.ObjectBlend
	case rasterizerObject:
		return proto.ObjectRasterizer
	case dsaObject:
		return proto.ObjectDSA
	case *shaderObject:
		return proto.ObjectShader
	case vertexElementsObject:
		return proto.ObjectVertexElements
	case surfaceObject:
		return proto.ObjectSurface
	case samplerViewObject:
		return proto.ObjectSamplerView
	case samplerStateObject:
		return proto.ObjectSamplerState
	}
	return proto.ObjectNull
}
