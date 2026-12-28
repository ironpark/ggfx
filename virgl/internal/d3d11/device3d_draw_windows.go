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
	"errors"
	"fmt"
	"image"
	"slices"
	"strings"
	"unicode"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

var (
	_ gpu3d.Device   = (*Device3D)(nil)
	_ gpu3d.Pipeline = (*pipeline3D)(nil)
)

const (
	// maxStateCache is the largest number of objects in one state cache.
	maxStateCache = 256
	// maxErrorBytes is the largest length of an error of NewPipeline, in bytes.
	maxErrorBytes = 4096
	// maxVertexSlots is the number of vertex buffer indexes. Attribute.Buffer is below it.
	maxVertexSlots = 16
	// minConstantBytes is the size of the smallest constant buffer, in bytes.
	minConstantBytes = 256
)

// pipeline3D is a compiled shader pair with its input layout and its fixed state. It implements
// gpu3d.Pipeline.
type pipeline3D struct {
	dev    *Device3D
	state  pipelineState
	vs     *_ID3D11VertexShader
	ps     *_ID3D11PixelShader
	layout *_ID3D11InputLayout // created for the attributes, which may be none

	// ends holds, for each vertex buffer index, the largest Offset plus Format.Size of the
	// attributes that read the buffer. Zero means that no attribute reads it.
	ends [maxVertexSlots]int
	// divisors holds the divisor of the attributes of each vertex buffer index. Zero is data of each
	// vertex. gpu3d.PipelineDesc.Validate gives the attributes of one buffer one divisor.
	divisors [maxVertexSlots]int
}

// pipelineState is the part of a pipeline descriptor that a draw reads. It keeps no shader source.
type pipelineState struct {
	attrs    []gpu3d.Attribute
	blend    gpu3d.Blend
	cullFace uint8
	frontCCW bool
	scissor  bool
}

// constantBuffer3D is a dynamic constant buffer of one shader stage.
type constantBuffer3D struct {
	buf  *_ID3D11Buffer
	size int // size of buf in bytes
}

// release releases the buffer. The constant buffer can grow again after it.
func (c *constantBuffer3D) release() {
	if c.buf != nil {
		c.buf.Release()
		c.buf = nil
	}
	c.size = 0
}

// stateObject is a Direct3D state object that a cache releases.
type stateObject interface {
	Release() uint32
}

// cachedState returns the object of key from cache. When the cache has no such object, it creates
// one with create. A full cache releases all its objects and then empties.
func cachedState[K comparable, V stateObject](cache map[K]V, key K, create func(K) (V, error)) (V, error) {
	if obj, ok := cache[key]; ok {
		return obj, nil
	}
	if len(cache) >= maxStateCache {
		releaseCache(cache)
	}
	obj, err := create(key)
	if err != nil {
		var zero V
		return zero, err
	}
	cache[key] = obj
	return obj, nil
}

// releaseCache releases every object of cache and empties the cache.
func releaseCache[K comparable, V stateObject](cache map[K]V) {
	for _, obj := range cache {
		obj.Release()
	}
	clear(cache)
}

// releaseCaches releases the cached states, the constant buffers, and the shaders of the depth clear and
// of the texture copy. It also empties the bytecode cache and the failure record. Close calls it while
// the context is open, because the caches exist only for a ready device.
func (d *Device3D) releaseCaches() {
	releaseCache(d.rasterizers)
	releaseCache(d.blends)
	releaseCache(d.depthStencils)
	releaseCache(d.samplers)
	d.vsConstants.release()
	d.fsConstants.release()
	d.depthClear.release()
	d.copyShaders.release()
	d.bytecode.reset()
	d.failures.reset()
}

// NewPipeline gets the bytecode of the shaders of desc and creates the input layout. A stage that the
// device compiled before takes its bytecode from the bytecode cache, and a stage that failed before
// takes its error from the failure record. Another stage compiles. The compiler text is part of the
// error. The error text is valid UTF-8 and holds at most maxErrorBytes. The error wraps
// gpu3d.ErrCompilerUnavailable when the compiler failed, not the text. The pipeline keeps no shader source.
func (d *Device3D) NewPipeline(desc gpu3d.PipelineDesc) (gpu3d.Pipeline, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	if desc.Blend.Enable && hasConstantBlendFactor(desc.Blend) {
		return nil, errors.New("d3d11: constant blend factors are not supported")
	}
	vsCode, err := d.stageBytecode(desc.VertexSource, desc.VertexEntry, "vs_5_0")
	if err != nil {
		return nil, limitError(fmt.Errorf("d3d11: vertex shader: %w", err))
	}
	psCode, err := d.stageBytecode(desc.FragmentSource, desc.FragmentEntry, "ps_5_0")
	if err != nil {
		return nil, limitError(fmt.Errorf("d3d11: fragment shader: %w", err))
	}
	p, err := d.newPipeline(desc, vsCode, psCode)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// limitedError is an error with a limited text. Its cause is gpu3d.ErrCompilerUnavailable for a failure of
// the compiler, and nil for another error. It does not hold the error with the complete text.
type limitedError struct {
	text  string
	cause error
}

// Error returns the limited text.
func (e *limitedError) Error() string { return e.text }

// Unwrap returns the cause, or nil.
func (e *limitedError) Unwrap() error { return e.cause }

// limitError returns an error whose text is valid UTF-8, has no control character except newline and
// tab, and has at most maxErrorBytes. The cut keeps whole UTF-8 characters. The error wraps
// gpu3d.ErrCompilerUnavailable when err does, and no other error.
func limitError(err error) error {
	msg := strings.Map(keepErrorRune, strings.ToValidUTF8(err.Error(), "�"))
	limited := &limitedError{text: truncateUTF8(msg, maxErrorBytes)}
	if errors.Is(err, gpu3d.ErrCompilerUnavailable) {
		limited.cause = gpu3d.ErrCompilerUnavailable
	}
	return limited
}

// keepErrorRune returns r, or -1 to drop it, when r is a control character other than newline and
// tab. A compiler text can hold a NUL byte at its end.
func keepErrorRune(r rune) rune {
	if unicode.IsControl(r) && r != '\n' && r != '\t' {
		return -1
	}
	return r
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

// newPipeline creates the shaders and the input layout from the bytecode of the two stages. It releases
// every object that it created when a step fails.
func (d *Device3D) newPipeline(desc gpu3d.PipelineDesc, vsCode, psCode []byte) (*pipeline3D, error) {
	vs, err := d.createVertexShader(vsCode)
	if err != nil {
		return nil, err
	}
	ps, err := d.createPixelShader(psCode)
	if err != nil {
		vs.Release()
		return nil, err
	}
	layout, err := d.newInputLayout(desc.Attributes, vsCode)
	if err != nil {
		ps.Release()
		vs.Release()
		return nil, err
	}
	// The pipeline keeps the state that a draw reads. It does not keep the shader source or the entries.
	return &pipeline3D{
		dev: d,
		state: pipelineState{
			attrs:    slices.Clone(desc.Attributes),
			blend:    desc.Blend,
			cullFace: desc.CullFace,
			frontCCW: desc.FrontCCW,
			scissor:  desc.Scissor,
		},
		vs:       vs,
		ps:       ps,
		layout:   layout,
		ends:     attributeEnds(desc.Attributes),
		divisors: attributeDivisors(desc.Attributes),
	}, nil
}

// vertexAttributeSemanticName is the semantic of every vertex attribute. The HLSL output of naga gives
// attribute i the semantic LOC with the index i.
var vertexAttributeSemanticName = &([]byte("LOC\000"))[0]

// newInputLayout creates the input layout of attrs against the bytecode of the vertex shader. Without
// attributes the layout has no elements. Direct3D accepts that only for a shader without inputs. An
// attribute with the divisor d is data of each d instances, and Direct3D steps its buffer once for each
// d instances.
func (d *Device3D) newInputLayout(attrs []gpu3d.Attribute, vsCode []byte) (*_ID3D11InputLayout, error) {
	elems := make([]_D3D11_INPUT_ELEMENT_DESC, len(attrs))
	for i, a := range attrs {
		format, err := vertexFormat3D(a.Format)
		if err != nil {
			return nil, err
		}
		class := _D3D11_INPUT_PER_VERTEX_DATA
		if a.Divisor > 0 {
			class = _D3D11_INPUT_PER_INSTANCE_DATA
		}
		elems[i] = _D3D11_INPUT_ELEMENT_DESC{
			SemanticName:         vertexAttributeSemanticName,
			SemanticIndex:        uint32(a.Slot),
			Format:               format,
			InputSlot:            uint32(a.Buffer),
			AlignedByteOffset:    uint32(a.Offset),
			InputSlotClass:       class,
			InstanceDataStepRate: uint32(a.Divisor),
		}
	}
	return d.device.CreateInputLayout(elems, unsafe.Pointer(unsafe.SliceData(vsCode)), uintptr(len(vsCode)))
}

// vertexFormat3D returns the DXGI format of a vertex format. FormatRG16Uint gives an integer format, so
// the vertex shader reads unsigned integers and converts them to floats.
func vertexFormat3D(f gpu3d.Format) (_DXGI_FORMAT, error) {
	switch f {
	case gpu3d.FormatR32F:
		return _DXGI_FORMAT_R32_FLOAT, nil
	case gpu3d.FormatRG32F:
		return _DXGI_FORMAT_R32G32_FLOAT, nil
	case gpu3d.FormatRGB32F:
		return _DXGI_FORMAT_R32G32B32_FLOAT, nil
	case gpu3d.FormatRGBA32F:
		return _DXGI_FORMAT_R32G32B32A32_FLOAT, nil
	case gpu3d.FormatRGBA8Vertex:
		return _DXGI_FORMAT_R8G8B8A8_UNORM, nil
	case gpu3d.FormatRG16Uint:
		return _DXGI_FORMAT_R16G16_UINT, nil
	}
	return _DXGI_FORMAT_UNKNOWN, fmt.Errorf("d3d11: vertex format %d has no DXGI format", f)
}

// attributeEnds returns, for each vertex buffer index, the largest end of the attributes that
// read it. NewPipeline has validated the buffer indexes.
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

// Close releases the shaders and the input layout. A second call does nothing.
func (p *pipeline3D) Close() {
	if p.layout != nil {
		p.layout.Release()
		p.layout = nil
	}
	if p.vs != nil {
		p.vs.Release()
		p.vs = nil
	}
	if p.ps != nil {
		p.ps.Release()
		p.ps = nil
	}
}

// checkSlots returns an error when an attribute reads a vertex buffer that the draw does not have.
func (p *pipeline3D) checkSlots(buffers int) error {
	for _, a := range p.state.attrs {
		if a.Buffer >= buffers {
			return fmt.Errorf("d3d11: the attribute at slot %d reads DrawCall.VertexBuffers[%d], which is missing", a.Slot, a.Buffer)
		}
	}
	return nil
}

// drawBinding holds the objects that one draw binds.
type drawBinding struct {
	target *texture3D
	depth  *texture3D // nil for a draw without a depth target
	pipe   *pipeline3D
	vbs    []*buffer3D
	ib     *buffer3D // nil for a draw without indexes
	rect   image.Rectangle

	// vsViews and fsViews hold one view for each slot of DrawCall.VSTextures and DrawCall.FSTextures.
	// The samplers have the same length. An empty slot holds nil.
	vsViews, fsViews       []*_ID3D11ShaderResourceView
	vsSamplers, fsSamplers []*_ID3D11SamplerState

	vsCB *_ID3D11Buffer
	fsCB *_ID3D11Buffer
	rs   *_ID3D11RasterizerState
	bs   *_ID3D11BlendState
	ds   *_ID3D11DepthStencilState
}

// Draw runs one draw call. It tests each object and each range before it binds anything, so a
// failed draw leaves the bindings of the device unchanged.
func (d *Device3D) Draw(c gpu3d.DrawCall) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := d.ready(); err != nil {
		return err
	}
	target, err := d.openTarget(c.Target)
	if err != nil {
		return err
	}
	depth, err := d.openDepthTarget(c.DepthTarget, target)
	if err != nil {
		return err
	}
	pipe, err := d.openPipeline(c.Pipeline)
	if err != nil {
		return err
	}
	vbs, err := d.openVertexBuffers(c.VertexBuffers)
	if err != nil {
		return err
	}
	ib, err := d.openIndexBuffer(c.IndexBuffer)
	if err != nil {
		return err
	}
	vsViews, err := d.openTextures("DrawCall.VSTextures", c.VSTextures, target, depth)
	if err != nil {
		return err
	}
	fsViews, err := d.openTextures("DrawCall.FSTextures", c.FSTextures, target, depth)
	if err != nil {
		return err
	}
	if err := pipe.checkSlots(len(c.VertexBuffers)); err != nil {
		return err
	}
	rect, ok := drawRect(c, pipe, target.bounds())
	if !ok {
		return nil
	}
	if err := checkRanges(c, pipe, vbs, ib); err != nil {
		return err
	}
	return d.runDraw(c, drawBinding{target: target, depth: depth, pipe: pipe, vbs: vbs, ib: ib, rect: rect, vsViews: vsViews, fsViews: fsViews})
}

// openDepthTarget returns the texture of t when it is an open depth target of d with the size of the
// color target. It returns nil when t is nil. Direct3D 11 needs one size for the two targets.
func (d *Device3D) openDepthTarget(t gpu3d.Texture, target *texture3D) (*texture3D, error) {
	if t == nil {
		return nil, nil
	}
	tex, ok := t.(*texture3D)
	if !ok || tex == nil || tex.dev != d || tex.tex == nil {
		return nil, errors.New("d3d11: DrawCall.DepthTarget is not an open texture of this device")
	}
	if tex.dsv == nil {
		return nil, errors.New("d3d11: DrawCall.DepthTarget has no UsageDepthStencil")
	}
	if tex.desc.Width != target.desc.Width || tex.desc.Height != target.desc.Height {
		return nil, fmt.Errorf("d3d11: DrawCall.DepthTarget is %d x %d, DrawCall.Target is %d x %d",
			tex.desc.Width, tex.desc.Height, target.desc.Width, target.desc.Height)
	}
	return tex, nil
}

// openTarget returns the texture of t when it is an open render target of d.
func (d *Device3D) openTarget(t gpu3d.Texture) (*texture3D, error) {
	tex, ok := t.(*texture3D)
	if !ok || tex == nil || tex.dev != d || tex.tex == nil {
		return nil, errors.New("d3d11: DrawCall.Target is not an open texture of this device")
	}
	if tex.rtv == nil {
		return nil, errors.New("d3d11: DrawCall.Target has no UsageRenderTarget")
	}
	return tex, nil
}

// openPipeline returns the pipeline of p when it is an open pipeline of d.
func (d *Device3D) openPipeline(p gpu3d.Pipeline) (*pipeline3D, error) {
	pipe, ok := p.(*pipeline3D)
	if !ok || pipe == nil || pipe.dev != d || pipe.vs == nil {
		return nil, errors.New("d3d11: DrawCall.Pipeline is not an open pipeline of this device")
	}
	return pipe, nil
}

// openBuffer returns the buffer of b when it is an open buffer of d with the usage use. The field
// and the usage name appear in the error.
func (d *Device3D) openBuffer(b gpu3d.Buffer, field string, use gpu3d.Usage, useName string) (*buffer3D, error) {
	buf, ok := b.(*buffer3D)
	if !ok || buf == nil || buf.dev != d || buf.buf == nil {
		return nil, fmt.Errorf("d3d11: %s is not an open buffer of this device", field)
	}
	if buf.desc.Usage&use == 0 {
		return nil, fmt.Errorf("d3d11: %s has no %s", field, useName)
	}
	return buf, nil
}

// openVertexBuffers returns the buffers of vbs. Each buffer needs UsageVertex.
func (d *Device3D) openVertexBuffers(vbs []gpu3d.VertexBuffer) ([]*buffer3D, error) {
	out := make([]*buffer3D, len(vbs))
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
func (d *Device3D) openIndexBuffer(b gpu3d.Buffer) (*buffer3D, error) {
	if b == nil {
		return nil, nil
	}
	return d.openBuffer(b, "DrawCall.IndexBuffer", gpu3d.UsageIndex, "UsageIndex")
}

// openTextures returns the shader resource views of the bindings of one stage. An empty slot gets a
// nil view. A bound texture is an open sampled texture of d, and it is not the target or the depth
// target of the draw, because Direct3D cannot read and write a texture in one draw.
func (d *Device3D) openTextures(field string, list []gpu3d.TextureBinding, target, depth *texture3D) ([]*_ID3D11ShaderResourceView, error) {
	views := make([]*_ID3D11ShaderResourceView, len(list))
	for i, b := range list {
		if b.Texture == nil {
			continue
		}
		name := fmt.Sprintf("%s[%d].Texture", field, i)
		tex, ok := b.Texture.(*texture3D)
		if !ok || tex == nil || tex.dev != d || tex.tex == nil {
			return nil, fmt.Errorf("d3d11: %s is not an open texture of this device", name)
		}
		if tex == target {
			return nil, fmt.Errorf("d3d11: %s is DrawCall.Target", name)
		}
		if tex == depth {
			return nil, fmt.Errorf("d3d11: %s is DrawCall.DepthTarget", name)
		}
		if tex.srv == nil {
			return nil, fmt.Errorf("d3d11: %s has no UsageSampled", name)
		}
		views[i] = tex.srv
	}
	return views, nil
}

// drawRect returns the scissor rectangle of a draw into a target with the bounds. The flag is false
// when the draw paints nothing: it has no vertex, an empty viewport, or an empty scissor.
func drawRect(c gpu3d.DrawCall, pipe *pipeline3D, bounds image.Rectangle) (image.Rectangle, bool) {
	if c.Count == 0 || c.Viewport.W == 0 || c.Viewport.H == 0 {
		return image.Rectangle{}, false
	}
	if !pipe.state.scissor {
		return bounds, true
	}
	r := c.Scissor.Intersect(bounds)
	return r, !r.Empty()
}

// checkRanges returns an error when a draw reads past the end of a buffer. An indexed draw tests
// the index buffer only, because Direct3D returns zeros for a vertex outside its buffer.
func checkRanges(c gpu3d.DrawCall, pipe *pipeline3D, vbs []*buffer3D, ib *buffer3D) error {
	if ib != nil {
		return checkIndexRange(c, ib)
	}
	return checkVertexRanges(c, pipe, vbs)
}

// checkVertexRanges returns an error when a vertex buffer that an attribute reads is too short. The
// last byte of the draw of a slot is at offset + stride*last + end. The last element of data of each
// vertex is first+count-1. The last element of data of each d instances is (instances-1)/d.
func checkVertexRanges(c gpu3d.DrawCall, pipe *pipeline3D, vbs []*buffer3D) error {
	lastVertex := int64(c.First) + int64(c.Count) - 1
	lastInstance := int64(max(c.Instances, 1) - 1)
	for slot, end := range pipe.ends {
		if end == 0 {
			continue
		}
		last := lastVertex
		if div := pipe.divisors[slot]; div > 0 {
			last = lastInstance / int64(div)
		}
		vb := c.VertexBuffers[slot]
		need := int64(vb.Offset) + int64(vb.Stride)*last + int64(end)
		if size := vbs[slot].desc.Size; need > int64(size) {
			return fmt.Errorf("d3d11: DrawCall.VertexBuffers[%d] needs %d bytes, the buffer has %d", slot, need, size)
		}
	}
	return nil
}

// checkIndexRange returns an error when the indexes of the draw end past the index buffer.
func checkIndexRange(c gpu3d.DrawCall, ib *buffer3D) error {
	need := int64(c.IndexOffset) + int64(c.IndexSize)*(int64(c.First)+int64(c.Count))
	if size := ib.desc.Size; need > int64(size) {
		return fmt.Errorf("d3d11: DrawCall.IndexBuffer needs %d bytes, the buffer has %d", need, size)
	}
	return nil
}

// runDraw creates the constant buffers and the states, binds the draw, runs it, and unbinds it. The
// creations come before the first bind, so an error changes no binding.
func (d *Device3D) runDraw(c gpu3d.DrawCall, b drawBinding) error {
	var err error
	if b.vsCB, err = d.updateConstants(&d.vsConstants, c.VSConstants); err != nil {
		return err
	}
	if b.fsCB, err = d.updateConstants(&d.fsConstants, c.FSConstants); err != nil {
		return err
	}
	if b.rs, b.bs, b.ds, err = d.stateObjects(b.pipe.state, hasAlpha3D(b.target.desc.Format), c.DepthStencil); err != nil {
		return err
	}
	if b.vsSamplers, b.fsSamplers, err = d.drawSamplers(c); err != nil {
		return err
	}
	d.bind(c, b)
	d.issue(c)
	d.unbind(vertexSlots(c.VertexBuffers), len(c.VSTextures), len(c.FSTextures))
	return nil
}

// vertexSlots returns the number of vertex buffer slots that Direct3D binds for vbs. There is at
// least one slot, because IASetVertexBuffers needs a first element.
func vertexSlots(vbs []gpu3d.VertexBuffer) int {
	return max(len(vbs), 1)
}

// constantBufferSize returns the size of the constant buffer for n bytes. It is the next power of
// two, and at least minConstantBytes.
func constantBufferSize(n int) int {
	size := minConstantBytes
	for size < n {
		size *= 2
	}
	return size
}

// newConstantBuffer creates a dynamic constant buffer of size bytes that the CPU writes.
func (d *Device3D) newConstantBuffer(size int) (*_ID3D11Buffer, error) {
	return d.device.CreateBuffer(&_D3D11_BUFFER_DESC{
		ByteWidth:      uint32(size),
		Usage:          _D3D11_USAGE_DYNAMIC,
		BindFlags:      uint32(_D3D11_BIND_CONSTANT_BUFFER),
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_WRITE),
	}, nil)
}

// updateConstants writes data to the constant buffer cb and returns the buffer. It grows cb when
// cb is too small. It returns nil when data is empty.
func (d *Device3D) updateConstants(cb *constantBuffer3D, data []byte) (*_ID3D11Buffer, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if need := constantBufferSize(len(data)); cb.buf == nil || cb.size < need {
		buf, err := d.newConstantBuffer(need)
		if err != nil {
			return nil, err
		}
		cb.release()
		cb.buf, cb.size = buf, need
	}
	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := d.context.Map(unsafe.Pointer(cb.buf), 0, _D3D11_MAP_WRITE_DISCARD, 0, &mapped); err != nil {
		return nil, err
	}
	// WRITE_DISCARD leaves the old bytes in the memory, so the bytes after data are cleared too.
	dst := unsafe.Slice((*byte)(mapped.pData), cb.size)
	clear(dst[copy(dst, data):])
	d.context.Unmap(unsafe.Pointer(cb.buf), 0)
	return cb.buf, nil
}

// stateObjects returns the rasterizer and blend states of the pipeline state st for a target with or
// without alpha, and the depth-stencil state of ds.
func (d *Device3D) stateObjects(st pipelineState, targetAlpha bool, ds gpu3d.DepthStencil) (*_ID3D11RasterizerState, *_ID3D11BlendState, *_ID3D11DepthStencilState, error) {
	rs, err := d.cachedRasterizer(rasterizerDesc(st))
	if err != nil {
		return nil, nil, nil, err
	}
	bs, err := d.cachedBlend(blendDesc(st.blend, targetAlpha))
	if err != nil {
		return nil, nil, nil, err
	}
	dss, err := d.cachedDepthStencil(depthStencilDesc(ds))
	if err != nil {
		return nil, nil, nil, err
	}
	return rs, bs, dss, nil
}

// cachedRasterizer returns the rasterizer state of desc from the cache.
func (d *Device3D) cachedRasterizer(desc _D3D11_RASTERIZER_DESC) (*_ID3D11RasterizerState, error) {
	return cachedState(d.rasterizers, desc, func(k _D3D11_RASTERIZER_DESC) (*_ID3D11RasterizerState, error) {
		return d.device.CreateRasterizerState(&k)
	})
}

// cachedBlend returns the blend state of desc from the cache.
func (d *Device3D) cachedBlend(desc _D3D11_BLEND_DESC) (*_ID3D11BlendState, error) {
	return cachedState(d.blends, desc, func(k _D3D11_BLEND_DESC) (*_ID3D11BlendState, error) {
		return d.device.CreateBlendState(&k)
	})
}

// cachedDepthStencil returns the depth-stencil state of desc from the cache.
func (d *Device3D) cachedDepthStencil(desc _D3D11_DEPTH_STENCIL_DESC) (*_ID3D11DepthStencilState, error) {
	return cachedState(d.depthStencils, desc, func(k _D3D11_DEPTH_STENCIL_DESC) (*_ID3D11DepthStencilState, error) {
		return d.device.CreateDepthStencilState(&k)
	})
}

// drawSamplers returns the sampler states of the bound slots of both stages. An empty slot gets nil.
// The cache is emptied first when the new states may not fit, so no state of the draw is released.
func (d *Device3D) drawSamplers(c gpu3d.DrawCall) (vs, fs []*_ID3D11SamplerState, err error) {
	missing := 0
	for _, list := range [][]gpu3d.TextureBinding{c.VSTextures, c.FSTextures} {
		for _, b := range list {
			// An empty slot has a sampler that DrawCall.Validate does not test, so it gets no state.
			if b.Texture == nil {
				continue
			}
			if _, ok := d.samplers[samplerDesc3D(b.Sampler)]; !ok {
				missing++
			}
		}
	}
	if len(d.samplers)+missing > maxStateCache {
		releaseCache(d.samplers)
	}
	if vs, err = d.stageSamplers(c.VSTextures); err != nil {
		return nil, nil, err
	}
	if fs, err = d.stageSamplers(c.FSTextures); err != nil {
		return nil, nil, err
	}
	return vs, fs, nil
}

// stageSamplers returns the sampler states of the bindings of one stage from the cache.
func (d *Device3D) stageSamplers(list []gpu3d.TextureBinding) ([]*_ID3D11SamplerState, error) {
	out := make([]*_ID3D11SamplerState, len(list))
	for i, b := range list {
		if b.Texture == nil {
			continue
		}
		s, err := cachedState(d.samplers, samplerDesc3D(b.Sampler), func(k _D3D11_SAMPLER_DESC) (*_ID3D11SamplerState, error) {
			return d.device.CreateSamplerState(&k)
		})
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// wrapModes3D maps a gpu3d wrap to a Direct3D address mode.
var wrapModes3D = [...]_D3D11_TEXTURE_ADDRESS_MODE{
	gpu3d.WrapRepeat:        _D3D11_TEXTURE_ADDRESS_WRAP,
	gpu3d.WrapClampToEdge:   _D3D11_TEXTURE_ADDRESS_CLAMP,
	gpu3d.WrapClampToBorder: _D3D11_TEXTURE_ADDRESS_BORDER,
	gpu3d.WrapMirrorRepeat:  _D3D11_TEXTURE_ADDRESS_MIRROR,
}

// samplerFilter3D returns the Direct3D filter of s. The filter sets one bit for each linear filter.
func samplerFilter3D(s gpu3d.SamplerDesc) _D3D11_FILTER {
	f := _D3D11_FILTER_MIN_MAG_MIP_POINT
	if s.MinFilter == gpu3d.FilterLinear {
		f |= _D3D11_FILTER_MIN_LINEAR_MAG_MIP_POINT
	}
	if s.MagFilter == gpu3d.FilterLinear {
		f |= _D3D11_FILTER_MIN_POINT_MAG_LINEAR_MIP_POINT
	}
	if s.MipFilter == gpu3d.FilterLinear {
		f |= _D3D11_FILTER_MIN_MAG_POINT_MIP_LINEAR
	}
	return f
}

// samplerDesc3D returns the Direct3D sampler state of s. SamplerDesc.Validate has limited the wraps
// and the filters. Direct3D ignores the comparison function of a filter without comparison, but it
// needs a valid value.
func samplerDesc3D(s gpu3d.SamplerDesc) _D3D11_SAMPLER_DESC {
	return _D3D11_SAMPLER_DESC{
		Filter:         samplerFilter3D(s),
		AddressU:       wrapModes3D[s.WrapS],
		AddressV:       wrapModes3D[s.WrapT],
		AddressW:       wrapModes3D[s.WrapR],
		MipLODBias:     s.LODBias,
		MaxAnisotropy:  1,
		ComparisonFunc: _D3D11_COMPARISON_NEVER,
		BorderColor:    s.Border,
		MinLOD:         s.MinLOD,
		MaxLOD:         s.MaxLOD,
	}
}

// cullModes3D maps the cull face of a pipeline to a Direct3D cull mode. The cull face is 0 none,
// 1 front, or 2 back.
var cullModes3D = [...]_D3D11_CULL_MODE{_D3D11_CULL_NONE, _D3D11_CULL_FRONT, _D3D11_CULL_BACK}

// rasterizerDesc returns the rasterizer state of the pipeline state st. The depth clip is always on.
func rasterizerDesc(st pipelineState) _D3D11_RASTERIZER_DESC {
	return _D3D11_RASTERIZER_DESC{
		FillMode:              _D3D11_FILL_SOLID,
		CullMode:              cullModes3D[st.cullFace],
		FrontCounterClockwise: boolBOOL(st.frontCCW),
		DepthClipEnable:       1,
		ScissorEnable:         boolBOOL(st.scissor),
	}
}

// boolBOOL returns the Direct3D BOOL of v.
func boolBOOL(v bool) _BOOL {
	if v {
		return 1
	}
	return 0
}

// blendFactors3D maps the virgl blend factors to Direct3D blend factors.
var blendFactors3D = map[uint8]_D3D11_BLEND{
	1:    _D3D11_BLEND_ONE,
	2:    _D3D11_BLEND_SRC_COLOR,
	3:    _D3D11_BLEND_SRC_ALPHA,
	4:    _D3D11_BLEND_DEST_ALPHA,
	5:    _D3D11_BLEND_DEST_COLOR,
	6:    _D3D11_BLEND_SRC_ALPHA_SAT,
	0x11: _D3D11_BLEND_ZERO,
	0x12: _D3D11_BLEND_INV_SRC_COLOR,
	0x13: _D3D11_BLEND_INV_SRC_ALPHA,
	0x14: _D3D11_BLEND_INV_DEST_ALPHA,
	0x15: _D3D11_BLEND_INV_DEST_COLOR,
}

// alphaBlendFactors3D replaces a factor of the alpha blend that Direct3D does not allow. A color
// factor becomes its alpha factor, and SRC_ALPHA_SATURATE becomes ONE.
var alphaBlendFactors3D = map[_D3D11_BLEND]_D3D11_BLEND{
	_D3D11_BLEND_SRC_COLOR:      _D3D11_BLEND_SRC_ALPHA,
	_D3D11_BLEND_INV_SRC_COLOR:  _D3D11_BLEND_INV_SRC_ALPHA,
	_D3D11_BLEND_DEST_COLOR:     _D3D11_BLEND_DEST_ALPHA,
	_D3D11_BLEND_INV_DEST_COLOR: _D3D11_BLEND_INV_DEST_ALPHA,
	_D3D11_BLEND_SRC_ALPHA_SAT:  _D3D11_BLEND_ONE,
}

// blendFactor3D returns the Direct3D factor of the virgl factor f. The alpha flag selects the alpha
// blend. A target without alpha reads DST_ALPHA as 1 and INV_DST_ALPHA as 0. The color factor
// SRC_ALPHA_SATURATE is min(source alpha, 1 - destination alpha), so it is 0 on such a target.
// NewPipeline has validated f when blending is on.
func blendFactor3D(f uint8, alpha, targetAlpha bool) _D3D11_BLEND {
	b := blendFactors3D[f]
	if alpha {
		if a, ok := alphaBlendFactors3D[b]; ok {
			b = a
		}
	}
	if !targetAlpha {
		switch b {
		case _D3D11_BLEND_DEST_ALPHA:
			return _D3D11_BLEND_ONE
		case _D3D11_BLEND_INV_DEST_ALPHA:
			return _D3D11_BLEND_ZERO
		case _D3D11_BLEND_SRC_ALPHA_SAT:
			return _D3D11_BLEND_ZERO
		}
	}
	return b
}

// hasAlpha3D reports whether a target of format f stores alpha.
func hasAlpha3D(f gpu3d.Format) bool {
	return f == gpu3d.FormatRGBA8 || f == gpu3d.FormatBGRA8 || f == gpu3d.FormatRGBA16F
}

// blendOps3D maps the virgl blend operations 0 to 4 to the Direct3D operations 1 to 5.
var blendOps3D = [...]_D3D11_BLEND_OP{
	_D3D11_BLEND_OP_ADD,
	_D3D11_BLEND_OP_SUBTRACT,
	_D3D11_BLEND_OP_REV_SUBTRACT,
	_D3D11_BLEND_OP_MIN,
	_D3D11_BLEND_OP_MAX,
}

// blendOp3D returns the Direct3D operation of the virgl operation op. NewPipeline has limited op to
// 0 to 4 when blending is on.
func blendOp3D(op uint8) _D3D11_BLEND_OP {
	return blendOps3D[op]
}

// blendDesc returns the blend state of b for a target with or without alpha. The write mask applies
// with blending and without it.
func blendDesc(b gpu3d.Blend, targetAlpha bool) _D3D11_BLEND_DESC {
	rt := _D3D11_RENDER_TARGET_BLEND_DESC{
		SrcBlend:              _D3D11_BLEND_ONE,
		DestBlend:             _D3D11_BLEND_ZERO,
		BlendOp:               _D3D11_BLEND_OP_ADD,
		SrcBlendAlpha:         _D3D11_BLEND_ONE,
		DestBlendAlpha:        _D3D11_BLEND_ZERO,
		BlendOpAlpha:          _D3D11_BLEND_OP_ADD,
		RenderTargetWriteMask: b.WriteMask,
	}
	if b.Enable {
		rt.BlendEnable = 1
		rt.SrcBlend = blendFactor3D(b.SrcRGB, false, targetAlpha)
		rt.DestBlend = blendFactor3D(b.DstRGB, false, targetAlpha)
		rt.BlendOp = blendOp3D(b.OpRGB)
		rt.SrcBlendAlpha = blendFactor3D(b.SrcA, true, targetAlpha)
		rt.DestBlendAlpha = blendFactor3D(b.DstA, true, targetAlpha)
		rt.BlendOpAlpha = blendOp3D(b.OpA)
	}
	return _D3D11_BLEND_DESC{RenderTarget: [8]_D3D11_RENDER_TARGET_BLEND_DESC{rt}}
}

// depthStencilDesc returns the depth-stencil state of s. A test that is off gets the values of the
// state with both tests off, so equal states share one cache entry. Zero is not a valid comparison or
// stencil operation, so those fields always get valid values. The depth write needs the depth test,
// as in OpenGL.
func depthStencilDesc(s gpu3d.DepthStencil) _D3D11_DEPTH_STENCIL_DESC {
	keep := _D3D11_DEPTH_STENCILOP_DESC{
		StencilFailOp:      _D3D11_STENCIL_OP_KEEP,
		StencilDepthFailOp: _D3D11_STENCIL_OP_KEEP,
		StencilPassOp:      _D3D11_STENCIL_OP_KEEP,
		StencilFunc:        _D3D11_COMPARISON_ALWAYS,
	}
	desc := _D3D11_DEPTH_STENCIL_DESC{
		DepthWriteMask:   _D3D11_DEPTH_WRITE_MASK_ZERO,
		DepthFunc:        _D3D11_COMPARISON_ALWAYS,
		StencilReadMask:  _D3D11_DEFAULT_STENCIL_READ_MASK,
		StencilWriteMask: _D3D11_DEFAULT_STENCIL_WRITE_MASK,
		FrontFace:        keep,
		BackFace:         keep,
	}
	if s.DepthTest {
		desc.DepthEnable = 1
		desc.DepthFunc = compare3D(s.DepthFunc)
		if s.DepthWrite {
			desc.DepthWriteMask = _D3D11_DEPTH_WRITE_MASK_ALL
		}
	}
	if s.StencilTest {
		desc.StencilEnable = 1
		desc.StencilReadMask = s.ReadMask
		desc.StencilWriteMask = s.WriteMask
		desc.FrontFace = stencilFace3D(s.Front)
		desc.BackFace = stencilFace3D(s.Back)
	}
	return desc
}

// compare3D returns the Direct3D comparison of a virgl compare function. The Direct3D number is the
// virgl number plus 1.
func compare3D(fn uint8) _D3D11_COMPARISON_FUNC {
	return _D3D11_COMPARISON_FUNC(fn) + _D3D11_COMPARISON_NEVER
}

// stencilOps3D maps the virgl stencil operations to Direct3D. The virgl INCR and DECR stop at the
// ends of the range, as the Direct3D INCR_SAT and DECR_SAT do. The virgl INCR_WRAP and DECR_WRAP
// wrap, as the Direct3D INCR and DECR do.
var stencilOps3D = [...]_D3D11_STENCIL_OP{
	gpu3d.StencilKeep:     _D3D11_STENCIL_OP_KEEP,
	gpu3d.StencilZero:     _D3D11_STENCIL_OP_ZERO,
	gpu3d.StencilReplace:  _D3D11_STENCIL_OP_REPLACE,
	gpu3d.StencilIncr:     _D3D11_STENCIL_OP_INCR_SAT,
	gpu3d.StencilDecr:     _D3D11_STENCIL_OP_DECR_SAT,
	gpu3d.StencilIncrWrap: _D3D11_STENCIL_OP_INCR,
	gpu3d.StencilDecrWrap: _D3D11_STENCIL_OP_DECR,
	gpu3d.StencilInvert:   _D3D11_STENCIL_OP_INVERT,
}

// stencilOp3D returns the Direct3D operation of a virgl stencil operation. DepthStencil.Validate
// limits op to the map.
func stencilOp3D(op uint8) _D3D11_STENCIL_OP {
	return stencilOps3D[op]
}

// stencilFace3D returns the Direct3D stencil test of one face.
func stencilFace3D(f gpu3d.StencilFace) _D3D11_DEPTH_STENCILOP_DESC {
	return _D3D11_DEPTH_STENCILOP_DESC{
		StencilFailOp:      stencilOp3D(f.FailOp),
		StencilDepthFailOp: stencilOp3D(f.DepthFailOp),
		StencilPassOp:      stencilOp3D(f.PassOp),
		StencilFunc:        compare3D(f.Func),
	}
}

// viewport3D returns the Direct3D viewport of v.
func viewport3D(v gpu3d.Viewport) _D3D11_VIEWPORT {
	return _D3D11_VIEWPORT{
		TopLeftX: v.X,
		TopLeftY: v.Y,
		Width:    v.W,
		Height:   v.H,
		MinDepth: v.MinZ,
		MaxDepth: v.MaxZ,
	}
}

// rect3D returns the Direct3D rectangle of r. The rows of r are the rows of the target.
func rect3D(r image.Rectangle) _D3D11_RECT {
	return _D3D11_RECT{
		left:   int32(r.Min.X),
		top:    int32(r.Min.Y),
		right:  int32(r.Max.X),
		bottom: int32(r.Max.Y),
	}
}

// topology3D returns the Direct3D topology of t. DrawCall.Validate refuses an unknown value.
func topology3D(t gpu3d.Topology) _D3D11_PRIMITIVE_TOPOLOGY {
	switch t {
	case gpu3d.TopologyLines:
		return _D3D11_PRIMITIVE_TOPOLOGY_LINELIST
	case gpu3d.TopologyPoints:
		return _D3D11_PRIMITIVE_TOPOLOGY_POINTLIST
	}
	return _D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST
}

// indexFormat3D returns the DXGI format of an index of size bytes. Every size but 4 is 2 bytes.
func indexFormat3D(size int) _DXGI_FORMAT {
	if size == 4 {
		return _DXGI_FORMAT_R32_UINT
	}
	return _DXGI_FORMAT_R16_UINT
}

// bind binds the state and the resources of one draw to the device context.
func (d *Device3D) bind(c gpu3d.DrawCall, b drawBinding) {
	ctx := d.context
	ctx.IASetInputLayout(b.pipe.layout)
	d.bindVertexBuffers(c.VertexBuffers, b.vbs)

	var ib *_ID3D11Buffer
	var ibOffset uint32
	if b.ib != nil {
		ib = b.ib.buf
		ibOffset = uint32(c.IndexOffset)
	}
	ctx.IASetIndexBuffer(ib, indexFormat3D(c.IndexSize), ibOffset)
	ctx.IASetPrimitiveTopology(topology3D(c.Topology))

	ctx.VSSetShader(b.pipe.vs, nil)
	ctx.PSSetShader(b.pipe.ps, nil)
	ctx.VSSetConstantBuffers(0, []*_ID3D11Buffer{b.vsCB})
	ctx.PSSetConstantBuffers(0, []*_ID3D11Buffer{b.fsCB})
	if len(b.vsViews) > 0 {
		ctx.VSSetShaderResources(0, b.vsViews)
		ctx.VSSetSamplers(0, b.vsSamplers)
	}
	if len(b.fsViews) > 0 {
		ctx.PSSetShaderResources(0, b.fsViews)
		ctx.PSSetSamplers(0, b.fsSamplers)
	}

	ctx.RSSetState(b.rs)
	ctx.OMSetBlendState(b.bs, nil, 0xffffffff)
	ctx.OMSetDepthStencilState(b.ds, uint32(c.DepthStencil.StencilRef))
	ctx.RSSetViewports([]_D3D11_VIEWPORT{viewport3D(c.Viewport)})
	ctx.RSSetScissorRects([]_D3D11_RECT{rect3D(b.rect)})
	var dsv *_ID3D11DepthStencilView
	if b.depth != nil {
		dsv = b.depth.dsv
	}
	ctx.OMSetRenderTargets([]*_ID3D11RenderTargetView{b.target.rtv}, dsv)
}

// bindVertexBuffers binds the buffers of vbs to the slots 0 to len(vbs)-1. Direct3D needs one slot,
// so a draw without buffers binds one nil slot.
func (d *Device3D) bindVertexBuffers(vbs []gpu3d.VertexBuffer, bufs []*buffer3D) {
	n := vertexSlots(vbs)
	d3dBufs := make([]*_ID3D11Buffer, n)
	strides := make([]uint32, n)
	offsets := make([]uint32, n)
	for i, vb := range vbs {
		d3dBufs[i] = bufs[i].buf
		strides[i] = uint32(vb.Stride)
		offsets[i] = uint32(vb.Offset)
	}
	d.context.IASetVertexBuffers(0, d3dBufs, strides, offsets)
}

// issue runs the draw of c. DrawCall.Validate limits the first vertex, the count, and the instances to
// 32 bits. A draw of more than one instance uses the instanced call with the start instance 0. A draw of
// one instance uses the plain call, which reads element 0 of the data of each d instances.
func (d *Device3D) issue(c gpu3d.DrawCall) {
	n := uint32(max(c.Instances, 1))
	switch {
	case c.IndexBuffer != nil && n > 1:
		d.context.DrawIndexedInstanced(uint32(c.Count), n, uint32(c.First), int32(c.BaseVertex), 0)
	case c.IndexBuffer != nil:
		d.context.DrawIndexed(uint32(c.Count), uint32(c.First), int32(c.BaseVertex))
	case n > 1:
		d.context.DrawInstanced(uint32(c.Count), n, uint32(c.First), 0)
	default:
		d.context.Draw(uint32(c.Count), uint32(c.First))
	}
}

// unbind unbinds the render target, the vertex buffers, the index buffer, the constant buffers, the
// textures, and the samplers, so that each resource can be updated or closed. The slots is the number
// of vertex buffer slots that the draw bound. The vsTextures and fsTextures are the numbers of texture
// slots of the two stages.
func (d *Device3D) unbind(slots, vsTextures, fsTextures int) {
	ctx := d.context
	ctx.OMSetRenderTargets([]*_ID3D11RenderTargetView{nil}, nil)
	ctx.IASetVertexBuffers(0, make([]*_ID3D11Buffer, slots), make([]uint32, slots), make([]uint32, slots))
	ctx.IASetIndexBuffer(nil, _DXGI_FORMAT_R16_UINT, 0)
	ctx.VSSetConstantBuffers(0, []*_ID3D11Buffer{nil})
	ctx.PSSetConstantBuffers(0, []*_ID3D11Buffer{nil})
	if vsTextures > 0 {
		ctx.VSSetShaderResources(0, make([]*_ID3D11ShaderResourceView, vsTextures))
		ctx.VSSetSamplers(0, make([]*_ID3D11SamplerState, vsTextures))
	}
	if fsTextures > 0 {
		ctx.PSSetShaderResources(0, make([]*_ID3D11ShaderResourceView, fsTextures))
		ctx.PSSetSamplers(0, make([]*_ID3D11SamplerState, fsTextures))
	}
}
