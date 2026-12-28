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
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"weak"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// Limits and word counts of the draw state. Each limit is an inclusive bound.
const (
	maxVertexBindings  = 16        // vertex buffers of SET_VERTEX_BUFFERS
	maxBindingStride   = 2048      // bytes between two vertices
	maxBindingOffset   = 256 << 20 // byte offset of a vertex buffer
	maxConstantBytes   = 65536     // bytes of the constants of one stage
	maxDrawCount       = 1 << 20   // vertices of one draw
	maxSubmitDraws     = 65536     // draws and clears of one submit
	maxSubmitVertices  = 1 << 24   // vertices of one submit
	maxSubmitPipelines = 512       // pipelines that one submit creates
	maxPipelines       = 256       // cached pipelines of one decoder
	maxAttributeSlots  = 16        // attributes of one pipeline
	vertexStrideAlign  = 4         // a stride is a multiple of 4 bytes, see gpu3d.VertexBuffer
	vertexBindWords    = 3         // stride, offset, and resource of one vertex buffer
	drawVBOWords       = 12        // words of DRAW_VBO
	drawVBOWordsMax    = 14        // words of DRAW_VBO with two ignored words
	drawPoints         = 0         // mode of points, PIPE_PRIM_POINTS
	drawLines          = 1         // mode of separate lines, PIPE_PRIM_LINES
	drawTriangles      = 4         // mode of separate triangles, PIPE_PRIM_TRIANGLES
	cullAll            = 3         // cull face that draws nothing
	constantVector     = 16        // bytes of one constant vector
)

// Bits of the state words that change the picture. The offsets follow virgl_protocol.h.
const (
	dsaAlphaEnableBit = 8  // VIRGL_OBJ_DSA_S0_ALPHA_ENABLED in S0 of DSA
	rsPolyStippleBit  = 22 // VIRGL_OBJ_RS_S0_POLY_STIPPLE_ENABLE in S0 of RASTERIZER
	rsPointSizeBit    = 24 // VIRGL_OBJ_RS_S0_POINT_SIZE_PER_VERTEX: the vertex shader gives the point size
	rsLineStippleBit  = 27 // VIRGL_OBJ_RS_S0_LINE_STIPPLE_ENABLE in S0 of RASTERIZER
	rsLineLastBit     = 28 // VIRGL_OBJ_RS_S0_LINE_LAST_PIXEL in S0 of RASTERIZER
	rsWordPointSize   = 1  // index of the point size, a float32, in the words after the handle of RASTERIZER
	rsWordSprite      = 2  // index of the sprite coordinate bits in the words after the handle of RASTERIZER
	rsWordS3          = 3  // index of S3 in the words after the handle of RASTERIZER
	rsWordLineWidth   = 4  // index of the line width, a float32, in the words after the handle of RASTERIZER
	rsClipPlaneShift  = 24 // VIRGL_OBJ_RS_S3_CLIP_PLANE_ENABLE, eight bits from bit 24

	// The polygon offset of RASTERIZER. offset.stream of testdata/limited proves each position.
	rsOffsetTriBit    = 20 // S0 bit of GL_POLYGON_OFFSET_FILL, the offset of filled triangles
	rsWordOffsetUnits = 5  // index of the units of glPolygonOffset, a float32, in the words after the handle
	rsWordOffsetScale = 6  // index of the factor of glPolygonOffset, a float32, in the words after the handle
)

// vertexBufferBinding is one vertex buffer of SET_VERTEX_BUFFERS. Resource 0 is an unbound slot.
type vertexBufferBinding struct{ stride, offset, resource uint32 }

// indexBufferBinding is the index buffer of SET_INDEX_BUFFER. Resource 0 is no index buffer.
type indexBufferBinding struct{ resource, size, offset uint32 }

// pipelineKey holds the fields of a pipeline descriptor that the cache compares. A device can build the whole
// state of a pipeline in NewPipeline, and that state depends on the format of the color target and on whether
// the draw has a depth target. So both are a part of the key, and each pipeline of such a device counts toward
// the limits of the decoder. A Vulkan device also builds the topology into a pipeline, and the strides of a
// draw with a short stride, see deviceState. These fields are zero on each other device, so they make no new
// key there.
type pipelineKey struct {
	pairKey      // the shaders and the state that their text depends on
	attrs        [maxAttributeSlots]gpu3d.Attribute
	attrCount    int
	blend        gpu3d.Blend
	cull         uint8
	frontCCW     bool
	scissor      bool
	targetFormat gpu3d.Format // format of the color target, FormatRGBX8 and FormatRGBA8 differ
	hasDepth     bool         // the draw has a depth target
	// topology of the draw, only on a device with gpu3d.ShaderSPIRV
	topology gpu3d.Topology
	// staticStrideMode tells that the pipeline fixes the stride of each vertex buffer that an element reads,
	// and staticStrides holds those strides, which can be 0. Only a device with gpu3d.ShaderSPIRV sets them,
	// see deviceState. Without the mode, staticStrides is all 0.
	staticStrideMode bool
	staticStrides    [maxVertexBindings]int
}

// pipelineEntry is a cached pipeline with the constant counts of its shaders. The shader text is not kept.
type pipelineEntry struct {
	pipe              gpu3d.Pipeline
	vertexConstants   int // vectors that the vertex shader declares
	fragmentConstants int // vectors that the fragment shader declares
}

// drawArgs holds the words of DRAW_VBO that a draw uses.
type drawArgs struct {
	topology     gpu3d.Topology
	first, count uint32
	indexed      bool
	bias         int32
	instances    uint32 // 1 to maxDrawInstances; parseDrawArgs gives a count of 0 one instance
}

// drawState holds the bound objects and the targets of one draw.
type drawState struct {
	target       gpu3d.Texture
	targetFormat gpu3d.Format // format of the descriptor of target
	bounds       image.Rectangle
	// the depth surface: depthRes is nil without one, and depth is nil for a depth record
	depth    gpu3d.Texture
	depthRes *resource
	vs, fs   *tgsi.Shader
	elems    []vertexElement
	rs       rasterizerObject
	blend    blendObject
	dsa      dsaObject
}

// setVertexBuffers stores the vertex buffer bindings of the current sub-context. The new list
// replaces the old one. Resource 0 leaves a slot unbound.
func (d *Decoder) setVertexBuffers(args []uint32) error {
	if len(args)%vertexBindWords != 0 {
		return fmt.Errorf("virgl: got %d words, want %d for each buffer", len(args), vertexBindWords)
	}
	n := len(args) / vertexBindWords
	if n > maxVertexBindings {
		return fmt.Errorf("virgl: %d vertex buffers, the limit is %d", n, maxVertexBindings)
	}
	list := make([]vertexBufferBinding, n)
	for i := range list {
		w := args[vertexBindWords*i:]
		if w[0] > maxBindingStride {
			return fmt.Errorf("virgl: buffer %d stride %d is above %d", i, w[0], maxBindingStride)
		}
		if w[1] > maxBindingOffset {
			return fmt.Errorf("virgl: buffer %d offset %d is above %d", i, w[1], maxBindingOffset)
		}
		list[i] = vertexBufferBinding{stride: w[0], offset: w[1], resource: w[2]}
	}
	d.ctx.cur().vertexBuffers = list
	return nil
}

// setIndexBuffer stores the index buffer of the current sub-context. One word with handle 0
// unbinds it. Three words hold the handle, the index size, and the offset.
func (d *Decoder) setIndexBuffer(args []uint32) error {
	switch len(args) {
	case 1:
		if args[0] != 0 {
			return fmt.Errorf("virgl: %d word with handle %d, want 0 to unbind", len(args), args[0])
		}
		d.ctx.cur().indexBuffer = indexBufferBinding{}
		return nil
	case 3:
		return d.bindIndexBuffer(args[0], args[1], args[2])
	}
	return fmt.Errorf("virgl: got %d words, want 1 or 3", len(args))
}

// bindIndexBuffer stores an index buffer after its index size is checked.
func (d *Decoder) bindIndexBuffer(handle, size, offset uint32) error {
	switch size {
	case 2, 4:
	case 1:
		return errors.New("virgl: 1-byte indexes are not supported, want 2 or 4")
	default:
		return fmt.Errorf("virgl: index size %d, want 2 or 4", size)
	}
	d.ctx.cur().indexBuffer = indexBufferBinding{resource: handle, size: size, offset: offset}
	return nil
}

// setConstantBuffer stores the constants of the vertex or the fragment stage. The data words are
// copied as little-endian bytes, and zero data words remove the constants. Index 0 is the only index.
func (d *Decoder) setConstantBuffer(args []uint32) error {
	if len(args) < 2 {
		return fmt.Errorf("virgl: got %d words, want at least 2", len(args))
	}
	stage, index, data := args[0], args[1], args[2:]
	if index != 0 {
		return fmt.Errorf("virgl: constant buffer index %d, want 0", index)
	}
	if stage > maxShaderStage {
		return fmt.Errorf("virgl: constant buffer stage %d is not in 0 to %d", stage, maxShaderStage)
	}
	if stage > proto.StageFragment {
		if len(data) != 0 {
			return fmt.Errorf("virgl: stage %d takes no constants", stage)
		}
		return nil
	}
	if n := 4 * len(data); n > maxConstantBytes {
		return fmt.Errorf("virgl: constant data is %d bytes, the limit is %d", n, maxConstantBytes)
	}
	d.ctx.cur().constants[stage] = constantBytes(data)
	return nil
}

// constantBytes returns the little-endian bytes of words. It returns nil for no words.
func constantBytes(words []uint32) []byte {
	if len(words) == 0 {
		return nil
	}
	b := make([]byte, 4*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint32(b[4*i:], w)
	}
	return b
}

// setSampleMask stores the sample mask of the current sub-context. The draw refuses a mask whose lowest
// bit is 0.
func (d *Decoder) setSampleMask(args []uint32) error {
	if len(args) != 1 {
		return fmt.Errorf("virgl: got %d words, want 1", len(args))
	}
	d.ctx.cur().sampleMask = args[0]
	return nil
}

// drawVBO runs DRAW_VBO. parseDrawArgs verifies the words first, and the vertices of each instance count
// toward the limits of the submit. A draw of zero vertices then does nothing.
func (d *Decoder) drawVBO(args []uint32) error {
	p, err := parseDrawArgs(args)
	if err != nil {
		return err
	}
	if err := d.countDraw(p.count * p.instances); err != nil {
		return err
	}
	if p.count == 0 {
		return nil
	}
	return d.draw(p)
}

// countDraw adds one draw or clear of count vertices to the counts of the submit. A clear passes 0.
// It fails when the submit passes the limit of draws and clears or the limit of vertices.
func (d *Decoder) countDraw(count uint32) error {
	d.submitDraws++
	if d.submitDraws > maxSubmitDraws {
		return fmt.Errorf("virgl: submit has %d draws and clears, the limit is %d", d.submitDraws, maxSubmitDraws)
	}
	d.submitVerts += int(count)
	if d.submitVerts > maxSubmitVertices {
		return fmt.Errorf("virgl: submit has %d vertices, the limit is %d", d.submitVerts, maxSubmitVertices)
	}
	return nil
}

// parseDrawArgs verifies the words of DRAW_VBO and keeps the fields that a draw uses. The recordings
// prove the instance counts 1 to 4 with the start instance 0. One rule draws each count, so the decoder
// accepts the counts up to maxDrawInstances. A count of 0 draws one instance, as the decoder did before
// it drew instances. The vertices of all instances are at most maxDrawCount.
func parseDrawArgs(args []uint32) (drawArgs, error) {
	if n := len(args); n != drawVBOWords && n != drawVBOWordsMax {
		return drawArgs{}, fmt.Errorf("virgl: got %d words, want %d or %d", n, drawVBOWords, drawVBOWordsMax)
	}
	topology, ok := topologyOf(args[2])
	switch {
	case !ok:
		return drawArgs{}, fmt.Errorf("virgl: mode %d, want 0 (points), 1 (lines), or 4 (triangles)", args[2])
	case args[3] > 1:
		return drawArgs{}, fmt.Errorf("virgl: indexed %d, want 0 or 1", args[3])
	case args[4] > maxDrawInstances:
		return drawArgs{}, fmt.Errorf("virgl: instance count %d is above %d", args[4], maxDrawInstances)
	case args[6] != 0:
		return drawArgs{}, fmt.Errorf("virgl: start instance %d, want 0", args[6])
	case args[7] != 0:
		return drawArgs{}, fmt.Errorf("virgl: primitive restart %d, want 0", args[7])
	case args[11] != 0:
		return drawArgs{}, fmt.Errorf("virgl: count from stream output handle %d, want 0", args[11])
	case args[1] > maxDrawCount:
		return drawArgs{}, fmt.Errorf("virgl: count %d is above %d", args[1], maxDrawCount)
	}
	n := max(args[4], 1)
	// Both factors are at most 1 << 20 and 1 << 16 here, so the product fits in 64 bits.
	if v := uint64(args[1]) * uint64(n); v > maxDrawCount {
		return drawArgs{}, fmt.Errorf("virgl: count %d times instance count %d is %d, above %d", args[1], n, v, maxDrawCount)
	}
	return drawArgs{topology: topology, first: args[0], count: args[1], indexed: args[3] == 1, bias: int32(args[5]), instances: n}, nil
}

// topologyOf returns the topology of the draw mode. The flag is false for a mode outside primMask. The
// guest driver converts each other mode, such as a strip or a fan, to one of these three.
func topologyOf(mode uint32) (gpu3d.Topology, bool) {
	switch mode {
	case drawPoints:
		return gpu3d.TopologyPoints, true
	case drawLines:
		return gpu3d.TopologyLines, true
	case drawTriangles:
		return gpu3d.TopologyTriangles, true
	}
	return 0, false
}

// draw runs one draw of the current sub-context. A draw that paints nothing returns nil.
func (d *Decoder) draw(p drawArgs) error {
	call, wideIdx, ok, err := d.buildDraw(p)
	if err != nil || !ok {
		return err
	}
	if wideIdx != nil {
		buf, err := d.wideIndexBuffer(wideIdx)
		if err != nil {
			return err
		}
		defer buf.Close()
		call.IndexBuffer, call.IndexSize, call.IndexOffset = buf, wideIndexSize, 0
	}
	if err := d.dev.Draw(call); err != nil {
		return fmt.Errorf("virgl: draw: %w", err)
	}
	return nil
}

// buildDraw checks the state and builds the call of one draw. The flag is false when the draw
// paints nothing: the rasterizer discards it, the cull face removes its triangles, or the scissor is
// empty. A line or a point has no face, so no cull face removes it.
// Each sampler unit of the shaders needs a view and a sampler state in its slot.
// Vertex buffers and index data are verified before pipelineFor so malformed draws fail without
// triggering shader translation or compilation. A device that needs it also gets no draw that reads a
// vertex or an instance past a vertex buffer, see checkVertexBounds.
func (d *Decoder) buildDraw(p drawArgs) (gpu3d.DrawCall, []byte, bool, error) {
	sub := d.ctx.cur()
	st, err := d.loadDrawState()
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	if err := st.checkState(sub, p.topology); err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	ds, depthTarget, err := st.depthStencil(sub, p.topology)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	if st.rs.discard || (st.rs.cullFace == cullAll && p.topology == gpu3d.TopologyTriangles) {
		return gpu3d.DrawCall{}, nil, false, nil
	}
	scissor, ok, err := scissorOf(sub, st.rs.scissor, st.bounds)
	if err != nil || !ok {
		return gpu3d.DrawCall{}, nil, false, err
	}
	vp, err := viewportOf(sub.viewport, st.rs.clipHalfZ)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	if err := vp.Validate(); err != nil {
		return gpu3d.DrawCall{}, nil, false, fmt.Errorf("virgl: viewport: %w", err)
	}
	key, err := pipelineKeyOf(sub, st)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	key.hasDepth = depthTarget != nil
	if p.topology != gpu3d.TopologyTriangles {
		key.cull = 0
	}
	if d.dev.ShaderLanguage() == gpu3d.ShaderSPIRV {
		key.deviceState(sub, st.elems, p.topology)
	}
	vsTex, err := d.stageTextures(sub, st.vs, proto.StageVertex, st.target, depthTarget, &key.vsViews)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	fsTex, err := d.stageTextures(sub, st.fs, proto.StageFragment, st.target, depthTarget, &key.fsViews)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	vbs, err := d.vertexBuffersOf(sub, st.elems)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	ib, size, offset, err := d.indexBufferOf(sub, p.indexed)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	var wideIdx []byte
	if p.indexed {
		wideIdx, err = d.drawIndexes(p)
		if err != nil {
			return gpu3d.DrawCall{}, nil, false, err
		}
	}
	if d.dev.RequiresVertexBoundsCheck() {
		if err := d.checkVertexBounds(sub, st.elems, p); err != nil {
			return gpu3d.DrawCall{}, nil, false, err
		}
	}
	entry, err := d.pipelineFor(key, st.vs, st.fs)
	if err != nil {
		return gpu3d.DrawCall{}, nil, false, err
	}
	vsConst, fsConst := stageConstants(sub, entry.vertexConstants, entry.fragmentConstants, st.rs.clipHalfZ)
	return gpu3d.DrawCall{
		Target:        st.target,
		Pipeline:      entry.pipe,
		VertexBuffers: vbs,
		IndexBuffer:   ib,
		IndexSize:     size,
		IndexOffset:   offset,
		VSConstants:   vsConst,
		FSConstants:   fsConst,
		Viewport:      vp,
		Scissor:       scissor,
		First:         firstVertex(p),
		Count:         int(p.count),
		BaseVertex:    int(p.bias),
		Instances:     int(p.instances),
		Topology:      p.topology,
		VSTextures:    vsTex,
		FSTextures:    fsTex,
		DepthTarget:   depthTarget,
		DepthStencil:  ds,
	}, wideIdx, true, nil
}

// loadDrawState returns the bound objects of the current sub-context. The checks run in the order:
// color, depth, shaders, vertex elements, rasterizer, blend, DSA, and viewport. A depth surface must
// have the size of the color surface.
func (d *Decoder) loadDrawState() (drawState, error) {
	sub := d.ctx.cur()
	var st drawState
	if sub.framebuffer.color == 0 {
		return st, errors.New("virgl: no color surface is set")
	}
	tex, format, bounds, err := d.drawTarget(sub.framebuffer.color)
	if err != nil {
		return st, err
	}
	st.target, st.targetFormat, st.bounds = tex, format, bounds
	if sub.framebuffer.depth != 0 {
		if st.depth, st.depthRes, err = d.drawDepth(sub.framebuffer.depth, bounds); err != nil {
			return st, err
		}
	}
	vs, err := boundObject[*shaderObject](sub, sub.shaders[proto.StageVertex], "vertex shader")
	if err != nil {
		return st, err
	}
	fs, err := boundObject[*shaderObject](sub, sub.shaders[proto.StageFragment], "fragment shader")
	if err != nil {
		return st, err
	}
	st.vs, st.fs = vs.shader, fs.shader
	ve, err := boundObject[vertexElementsObject](sub, sub.vertexElements, "vertex elements object")
	if err != nil {
		return st, err
	}
	st.elems = ve.elements
	if st.rs, err = boundObject[rasterizerObject](sub, sub.rasterizer, "rasterizer"); err != nil {
		return st, err
	}
	if st.blend, err = boundObject[blendObject](sub, sub.blend, "blend object"); err != nil {
		return st, err
	}
	if st.dsa, err = boundObject[dsaObject](sub, sub.dsa, "DSA object"); err != nil {
		return st, err
	}
	if !sub.viewportSet {
		return st, errors.New("virgl: no viewport is set")
	}
	return st, nil
}

// boundObject returns the object of type T that handle names. A zero handle means that no object is
// bound, and the error names what is missing.
func boundObject[T any](c *subContext, handle uint32, what string) (T, error) {
	var zero T
	if handle == 0 {
		return zero, fmt.Errorf("virgl: no %s is bound", what)
	}
	v, ok := c.objects[handle].(T)
	if !ok {
		return zero, fmt.Errorf("virgl: %s handle %d is not bound", what, handle)
	}
	return v, nil
}

// drawTarget returns the texture, the format, and the bounds of the color surface handle. The format is the
// format of the descriptor of the texture.
func (d *Decoder) drawTarget(handle uint32) (gpu3d.Texture, gpu3d.Format, image.Rectangle, error) {
	tex, res, err := d.colorSurface(handle)
	if err != nil {
		return nil, gpu3d.FormatUnknown, image.Rectangle{}, err
	}
	return tex, res.textureDesc().Format, image.Rect(0, 0, int(res.args.Width), int(res.args.Height)), nil
}

// checkState returns an error for a state that a draw of the topology does not support. Flat shading
// needs a fragment with no COLOR input, and the logic op is refused.
func (st drawState) checkState(sub *subContext, topology gpu3d.Topology) error {
	if sub.viewport[0] < 0 {
		return fmt.Errorf("virgl: viewport x scale %g is not supported", sub.viewport[0])
	}
	if err := st.checkTopology(topology); err != nil {
		return err
	}
	if st.rs.flatShade && readsColor(st.fs) {
		return errors.New("virgl: flat shading of a COLOR input is not supported")
	}
	if st.blend.logicOp {
		return errors.New("virgl: logic op is not supported")
	}
	return st.checkPicture(sub)
}

// checkTopology refuses the rasterizer state that changes the picture of one topology. For triangles, each
// fill mode must be fill, and the stipple is refused. For points, a sprite coordinate is refused, because
// the decoder does not compute it. Direct3D 11 draws a point of one pixel and a line of one pixel without
// the last pixel, so a larger width, the line stipple, the last pixel, and a larger size of the rasterizer
// state are refused. The decoder draws points and lines without smoothing, also when the smooth bit is 1,
// and it ignores the size that a vertex shader writes. The state of another topology changes no pixel, so it
// is ignored.
func (st drawState) checkTopology(topology gpu3d.Topology) error {
	switch topology {
	case gpu3d.TopologyTriangles:
		if st.rs.fillFront != 0 {
			return fmt.Errorf("virgl: front fill mode %d, want 0 (fill)", st.rs.fillFront)
		}
		if st.rs.fillBack != 0 {
			return fmt.Errorf("virgl: back fill mode %d, want 0 (fill)", st.rs.fillBack)
		}
		if bitSet(st.rs.raw[0], rsPolyStippleBit) {
			return errors.New("virgl: polygon stipple is not supported")
		}
	case gpu3d.TopologyPoints:
		if sprite := st.rs.raw[rsWordSprite]; sprite != 0 {
			return fmt.Errorf("virgl: point sprite coordinate %#x is not supported", sprite)
		}
		if size := math.Float32frombits(st.rs.raw[rsWordPointSize]); !bitSet(st.rs.raw[0], rsPointSizeBit) && !(size <= 1) {
			return fmt.Errorf("virgl: point size %g is not supported, the maximum is 1", size)
		}
	case gpu3d.TopologyLines:
		return checkLine(st.rs)
	}
	return nil
}

// checkLine refuses the rasterizer state that changes the pixels of a line.
func checkLine(rs rasterizerObject) error {
	if bitSet(rs.raw[0], rsLineStippleBit) {
		return errors.New("virgl: line stipple is not supported")
	}
	if bitSet(rs.raw[0], rsLineLastBit) {
		return errors.New("virgl: the last pixel of a line is not supported")
	}
	if width := math.Float32frombits(rs.raw[rsWordLineWidth]); !(width <= 1) {
		return fmt.Errorf("virgl: line width %g is not supported, the maximum is 1", width)
	}
	return nil
}

// checkPicture refuses the alpha test, the clip planes, and a sample mask whose lowest bit is 0. Each of
// these states changes the picture, and the decoder does not draw it.
func (st drawState) checkPicture(sub *subContext) error {
	if bitSet(st.dsa.raw[0], dsaAlphaEnableBit) {
		return errors.New("virgl: alpha test is not supported")
	}
	if st.rs.raw[rsWordS3]>>rsClipPlaneShift != 0 {
		return errors.New("virgl: clip plane is not supported")
	}
	if sub.sampleMask&1 == 0 {
		return fmt.Errorf("virgl: sample mask %#x is not supported, the lowest bit must be 1", sub.sampleMask)
	}
	return nil
}

// readsColor reports whether the shader declares a COLOR input.
func readsColor(s *tgsi.Shader) bool {
	for _, d := range s.Decls {
		if d.File == tgsi.FileIn && d.Semantic == "COLOR" {
			return true
		}
	}
	return false
}

// scissorOf returns the scissor of a draw and whether the draw paints a pixel. Without the rasterizer
// scissor the rectangle is zero. With it, the stored scissor is cut to the target bounds.
func scissorOf(sub *subContext, on bool, bounds image.Rectangle) (image.Rectangle, bool, error) {
	if !on {
		return image.Rectangle{}, true, nil
	}
	if !sub.scissorSet {
		return image.Rectangle{}, false, errors.New("virgl: no scissor state is set")
	}
	r := sub.scissor.Intersect(bounds)
	return r, !r.Empty(), nil
}

// viewportOf returns the Direct3D viewport of the scale and translate values v. The viewport holds the
// box of the scale and translate, and its origin is at the top left. The depth range is tz - sz to
// tz + sz. With clipHalfZ, the shader does not change z, and the range is tz to tz + sz. A range that is
// reversed or outside 0 to 1 is an error, because Direct3D 11 refuses it.
func viewportOf(v [6]float32, clipHalfZ bool) (gpu3d.Viewport, error) {
	sx := float32(math.Abs(float64(v[0])))
	sy := float32(math.Abs(float64(v[1])))
	sz, tz := v[2], v[5]
	lo, hi := tz-sz, tz+sz
	if clipHalfZ {
		lo = tz
	}
	lo, hi = snapDepth(lo), snapDepth(hi)
	switch {
	case !finite(lo) || !finite(hi):
		return gpu3d.Viewport{}, fmt.Errorf("virgl: viewport depth range %g to %g is not finite", lo, hi)
	case lo > hi:
		return gpu3d.Viewport{}, fmt.Errorf("virgl: viewport depth range %g to %g is reversed", lo, hi)
	case lo < 0 || hi > 1:
		return gpu3d.Viewport{}, fmt.Errorf("virgl: viewport depth range %g to %g is outside 0 to 1", lo, hi)
	}
	return gpu3d.Viewport{X: v[3] - sx, Y: v[4] - sy, W: 2 * sx, H: 2 * sy, MinZ: lo, MaxZ: hi}, nil
}

// depthRangeSlack is the largest distance below 0 or above 1 that snapDepth moves to 0 or 1. Mesa sends
// float32 values of the scale and the translate, so tz - sz and tz + sz can miss 0 and 1 by a rounding step.
const depthRangeSlack = 1e-6

// snapDepth returns 0 for a depth in -depthRangeSlack to 0, 1 for a depth in 1 to 1 + depthRangeSlack,
// and z for any other value.
func snapDepth(z float32) float32 {
	switch {
	case z < 0 && z >= -depthRangeSlack:
		return 0
	case z > 1 && z <= 1+depthRangeSlack:
		return 1
	}
	return z
}

// finite reports whether f is not NaN and not infinite.
func finite(f float32) bool {
	return !math.IsNaN(float64(f)) && !math.IsInf(float64(f), 0)
}

// sysVector returns the sys vector of the vertex stage: the flip, the depth change, and two zeros.
// The flip is -1 when the viewport scale y is positive. The depth change is 1 unless clipHalfZ is set.
func sysVector(sy float32, clipHalfZ bool) [4]float32 {
	sys := [4]float32{1, 1, 0, 0}
	if sy > 0 {
		sys[0] = -1
	}
	if clipHalfZ {
		sys[1] = 0
	}
	return sys
}

// stageConstants returns the vertex constants, which end with the sys vector, and the fragment
// constants. Each stage holds the vectors that its shader declares.
func stageConstants(sub *subContext, vertexVectors, fragmentVectors int, clipHalfZ bool) (vs, fs []byte) {
	sys := sysVector(sub.viewport[1], clipHalfZ)
	vs = append(fitConstants(sub.constants[proto.StageVertex], constantVector*vertexVectors), floatBytes(sys)...)
	fs = fitConstants(sub.constants[proto.StageFragment], constantVector*fragmentVectors)
	return vs, fs
}

// fitConstants returns size bytes of the guest constants. Extra bytes are cut, and missing bytes are zero.
func fitConstants(guest []byte, size int) []byte {
	out := make([]byte, size)
	copy(out, guest)
	return out
}

// floatBytes returns the little-endian bytes of four floats.
func floatBytes(v [4]float32) []byte {
	b := make([]byte, 16)
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

// pipelineKeyOf returns the cache key of a draw, without the depth flag, which buildDraw sets. Each vertex
// element becomes an attribute with its offset, format, and divisor. The input type of an element that the
// vertex shader reads is a part of the shader text. An element needs a vertex buffer index that has a binding,
// and each IN register of the vertex shader needs an element.
func pipelineKeyOf(sub *subContext, st drawState) (pipelineKey, error) {
	key := pipelineKey{
		pairKey:      pairKey{vs: weak.Make(st.vs), fs: weak.Make(st.fs)},
		blend:        normalizeBlend(st.blend.targets[0]),
		cull:         st.rs.cullFace,
		frontCCW:     st.rs.frontCCW,
		scissor:      st.rs.scissor,
		attrCount:    len(st.elems),
		targetFormat: st.targetFormat,
	}
	for i, e := range st.elems {
		if int(e.buffer) >= len(sub.vertexBuffers) {
			return pipelineKey{}, fmt.Errorf("virgl: element %d reads vertex buffer %d, which is not bound", i, e.buffer)
		}
		key.attrs[i] = gpu3d.Attribute{
			Slot:    i,
			Buffer:  int(e.buffer),
			Offset:  int(e.offset),
			Format:  e.format,
			Divisor: attributeDivisor(e.divisor),
		}
	}
	if err := verifyInputs(st.vs, len(st.elems)); err != nil {
		return pipelineKey{}, err
	}
	for _, d := range st.vs.Decls {
		if d.File != tgsi.FileIn {
			continue
		}
		for r := d.First; r <= d.Last; r++ {
			key.inputs[r] = st.elems[r].input
		}
	}
	return key, nil
}

// deviceState sets the fields of the key that only a Vulkan device builds into a pipeline: the topology of
// the draw, and the strides of a draw with a short stride. buildDraw calls it for a device with
// gpu3d.ShaderSPIRV only, so the pipelines of Direct3D 11 and Metal keep one key for each topology and
// each stride.
//
// Vulkan takes the stride of a vertex buffer at the draw, as the other devices do, but it refuses a stride
// above 0 that is below the end of an attribute of the buffer. A stride that is fixed in the pipeline has
// no such rule. Vulkan sets the strides of all vertex buffers at the draw or none of them. So a draw with
// one short stride, which is above 0 and below the end of an element that reads the buffer, fixes the
// stride of each buffer that an element reads, also a stride of 0. The whole set of strides is a part of
// the key then, and the device creates exactly one pipeline for a key: each set of strides counts toward
// the limits of the pipelines, as each other part of the key does, and a draw with a cached key creates
// nothing. A short stride is rare. A draw without one keeps each stride a value of the draw, and such
// draws share one pipeline.
//
// A stride that is not a multiple of 4 fixes nothing, also next to a short stride of another buffer: the
// device refuses the draw, and the decoder makes no pipeline with a stride that gpu3d refuses.
func (k *pipelineKey) deviceState(sub *subContext, elems []vertexElement, topology gpu3d.Topology) {
	k.topology = topology
	var end [maxVertexBindings]int // end of the last element of each vertex buffer, in bytes of a vertex
	for _, e := range elems {
		if int(e.buffer) < len(end) {
			end[e.buffer] = max(end[e.buffer], int(e.offset)+e.format.Size())
		}
	}
	short := false
	var strides [maxVertexBindings]int
	for slot, b := range sub.vertexBuffers {
		if slot >= len(end) || end[slot] == 0 {
			continue
		}
		stride := int(b.stride)
		if stride%vertexStrideAlign != 0 {
			return
		}
		strides[slot] = stride
		short = short || (stride > 0 && stride < end[slot])
	}
	if short {
		k.staticStrideMode, k.staticStrides = true, strides
	}
}

// firstVertex returns the first vertex of a draw. An indexed draw has none. Mesa sends the start of an
// indexed draw and also the index buffer offset that holds it. The host reads the indexes from the
// offset, so the start is ignored.
func firstVertex(p drawArgs) int {
	if p.indexed {
		return 0
	}
	return int(p.first)
}

// normalizeBlend returns the blend state that a pipeline needs. With blending off, only the write mask
// counts, so the other fields are zero.
func normalizeBlend(b gpu3d.Blend) gpu3d.Blend {
	if b.Enable {
		return b
	}
	return gpu3d.Blend{WriteMask: b.WriteMask}
}

// desc returns the pipeline descriptor of the key, with the translated shaders of pair.
func (k pipelineKey) desc(pair shaderPair) gpu3d.PipelineDesc {
	return gpu3d.PipelineDesc{
		VertexSource:     pair.vertexSource,
		FragmentSource:   pair.fragmentSource,
		VertexEntry:      pair.vertexEntry,
		FragmentEntry:    pair.fragmentEntry,
		Attributes:       k.attrs[:k.attrCount],
		Blend:            k.blend,
		CullFace:         k.cull,
		FrontCCW:         k.frontCCW,
		Scissor:          k.scissor,
		TargetFormat:     k.targetFormat,
		HasDepth:         k.hasDepth,
		Topology:         k.topology,
		StaticStrideMode: k.staticStrideMode,
		StaticStrides:    k.staticStrides,
	}
}

// pipelineFor returns the cached pipeline of key, which names vs and fs. A new key creates a pipeline from
// the translated shader pair. A full cache closes all of its pipelines before it stores the new one. A full
// family closes the largest cache of its decoders after the new pipeline is created, so a failed translation
// or compile does not evict live sibling caches.
func (d *Decoder) pipelineFor(key pipelineKey, vs, fs *tgsi.Shader) (pipelineEntry, error) {
	if e, ok := d.pipelines[key]; ok {
		return e, nil
	}
	d.submitPipelines++
	if d.submitPipelines > maxSubmitPipelines {
		return pipelineEntry{}, fmt.Errorf("virgl: submit has %d new pipelines, the limit is %d", d.submitPipelines, maxSubmitPipelines)
	}
	pair, err := d.pairFor(key.pairKey, vs, fs)
	if err != nil {
		return pipelineEntry{}, err
	}
	pipe, err := d.dev.NewPipeline(key.desc(pair))
	if err != nil {
		return pipelineEntry{}, fmt.Errorf("virgl: pipeline: %w", err)
	}
	if len(d.pipelines) >= maxPipelines {
		d.closePipelines()
	}
	if d.fam.pipelines >= maxFamilyPipelines {
		d.fam.largestCache(d).closePipelines()
	}
	e := pipelineEntry{pipe: pipe, vertexConstants: pair.vertexConstants, fragmentConstants: pair.fragmentConstants}
	d.pipelines[key] = e
	d.fam.pipelines++
	return e, nil
}

// largestCache returns the open decoder of the family with the most cached pipelines. It returns d when no
// other decoder has more pipelines than d.
func (f *family) largestCache(d *Decoder) *Decoder {
	largest := d
	for other := range f.decoders {
		if len(other.pipelines) > len(largest.pipelines) {
			largest = other
		}
	}
	return largest
}

// closePipelines closes every cached pipeline of the decoder, gives them back to the family, and empties the cache.
func (d *Decoder) closePipelines() {
	for _, e := range d.pipelines {
		e.pipe.Close()
	}
	d.fam.pipelines -= len(d.pipelines)
	clear(d.pipelines)
}

// vertexBuffersOf returns the vertex buffers of a draw. The draw passes the buffers 0 to the highest
// buffer that an element reads, and each of them needs a binding. A buffer between them that no element reads
// has the stride 0 and the offset 0, so its values cannot refuse the draw.
func (d *Decoder) vertexBuffersOf(sub *subContext, elems []vertexElement) ([]gpu3d.VertexBuffer, error) {
	n := 0
	var read uint32 // bit i is set when an element reads buffer i
	for _, e := range elems {
		n = max(n, int(e.buffer)+1)
		read |= 1 << e.buffer
	}
	out := make([]gpu3d.VertexBuffer, n)
	for i := range out {
		if i >= len(sub.vertexBuffers) || sub.vertexBuffers[i].resource == 0 {
			return nil, fmt.Errorf("virgl: vertex buffer %d is not bound, the draw needs buffers 0 to %d", i, n-1)
		}
		b := sub.vertexBuffers[i]
		buf, err := d.res.gpuBuffer(b.resource)
		if err != nil {
			return nil, err
		}
		out[i] = gpu3d.VertexBuffer{Buffer: buf}
		if read&(1<<i) != 0 {
			out[i].Stride, out[i].Offset = int(b.stride), int(b.offset)
		}
	}
	return out, nil
}

// indexBufferOf returns the index buffer of an indexed draw, with its size and offset. A draw without
// indexes has no index buffer.
func (d *Decoder) indexBufferOf(sub *subContext, indexed bool) (gpu3d.Buffer, int, int, error) {
	if !indexed {
		return nil, 0, 0, nil
	}
	ib := sub.indexBuffer
	if ib.resource == 0 {
		return nil, 0, 0, errors.New("virgl: indexed draw has no index buffer")
	}
	buf, err := d.res.gpuBuffer(ib.resource)
	if err != nil {
		return nil, 0, 0, err
	}
	return buf, int(ib.size), int(ib.offset), nil
}
