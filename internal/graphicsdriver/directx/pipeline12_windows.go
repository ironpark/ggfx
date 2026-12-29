// Copyright 2022 The Ebiten Authors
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
	"fmt"
	"math"
	"runtime"
	"slices"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

var (
	inputElementDescsForDX12     []_D3D12_INPUT_ELEMENT_DESC
	quadInputElementDescsForDX12 []_D3D12_INPUT_ELEMENT_DESC
)

func init() {
	for i, f := range vertexAttributeFormats() {
		inputElementDescsForDX12 = append(inputElementDescsForDX12, _D3D12_INPUT_ELEMENT_DESC{
			SemanticName:         vertexAttributeSemanticName,
			SemanticIndex:        uint32(i),
			Format:               f,
			InputSlot:            0,
			AlignedByteOffset:    _D3D12_APPEND_ALIGNED_ELEMENT,
			InputSlotClass:       _D3D12_INPUT_CLASSIFICATION_PER_VERTEX_DATA,
			InstanceDataStepRate: 0,
		})
	}
	for i, f := range quadAttributeFormats() {
		quadInputElementDescsForDX12 = append(quadInputElementDescsForDX12, _D3D12_INPUT_ELEMENT_DESC{
			SemanticName:         vertexAttributeSemanticName,
			SemanticIndex:        uint32(i),
			Format:               f,
			InputSlot:            0,
			AlignedByteOffset:    _D3D12_APPEND_ALIGNED_ELEMENT,
			InputSlotClass:       _D3D12_INPUT_CLASSIFICATION_PER_INSTANCE_DATA,
			InstanceDataStepRate: 1,
		})
	}
}

// maxDrawsPerFrame is the worst-case number of draws that rewrite the SRV descriptor table before
// waiting for the GPU to reuse the frame's descriptors. CBVs are bound directly via root CBVs and
// do not consume descriptors from the heap. Each draw that changes source textures uses
// graphics.ShaderSrcImageCount (4) SRV descriptors, so the heap holds
// frameCount * maxDescriptorsPerFrame descriptors, well within the 1,000,000 of resource binding tier 1.
const (
	maxDrawsPerFrame       = 4096
	maxDescriptorsPerFrame = maxDrawsPerFrame * graphics.ShaderSrcImageCount
)

// Root parameter indices for the D3D12 graphics root signature.
const (
	rootParamInternalCBV = 0 // b0, VISIBILITY_ALL
	rootParamUserCBV     = 1 // b1, VISIBILITY_ALL (3D vertex shaders read b1 too)
	rootParamSRVTable    = 2 // t0..t3, VISIBILITY_PIXEL
)

type pipelineStates struct {
	rootSignature *_ID3D12RootSignature

	shaderDescriptorHeap *_ID3D12DescriptorHeap
	shaderDescriptorSize uint32

	// shaderDescriptorCPUStart and shaderDescriptorGPUStart are the heap's start, which a draw
	// offsets from without asking the heap again.
	shaderDescriptorCPUStart _D3D12_CPU_DESCRIPTOR_HANDLE
	shaderDescriptorGPUStart _D3D12_GPU_DESCRIPTOR_HANDLE

	// frames are the per-frame uniform rings and descriptor counts. A frame's part is reused only
	// after the GPU completed the commands that read it (see resetFrame).
	frames         [frameCount]frameUniforms12
	uniformRingUse recent.Peak
}

const descriptorPoolChunkSize = 256

// descriptorPool12 is a chunked CPU-only descriptor heap pool for RTV or DSV descriptors.
// Each chunk holds descriptorPoolChunkSize contiguous descriptors allocated once from the device;
// freed slots are returned to a free list and reused across image lifetimes without creating one
// COM descriptor heap per image.
type descriptorPool12 struct {
	heapType       _D3D12_DESCRIPTOR_HEAP_TYPE
	descriptorSize uint32
	heaps          []*_ID3D12DescriptorHeap
	heapStarts     []_D3D12_CPU_DESCRIPTOR_HANDLE
	nextIndex      int
	free           []int
}

func (p *descriptorPool12) init(heapType _D3D12_DESCRIPTOR_HEAP_TYPE, descSize uint32) {
	p.heapType = heapType
	p.descriptorSize = descSize
}

func (p *descriptorPool12) alloc(device *_ID3D12Device) (int, _D3D12_CPU_DESCRIPTOR_HANDLE, error) {
	if n := len(p.free); n > 0 {
		slot := p.free[n-1]
		p.free = p.free[:n-1]
		return slot, p.handleForSlot(slot), nil
	}
	chunkIdx := p.nextIndex / descriptorPoolChunkSize
	if chunkIdx >= len(p.heaps) {
		h, err := device.CreateDescriptorHeap(&_D3D12_DESCRIPTOR_HEAP_DESC{
			Type:           p.heapType,
			NumDescriptors: descriptorPoolChunkSize,
			Flags:          _D3D12_DESCRIPTOR_HEAP_FLAG_NONE,
			NodeMask:       0,
		})
		if err != nil {
			return -1, _D3D12_CPU_DESCRIPTOR_HANDLE{}, err
		}
		start, err := h.GetCPUDescriptorHandleForHeapStart()
		if err != nil {
			h.Release()
			return -1, _D3D12_CPU_DESCRIPTOR_HANDLE{}, err
		}
		p.heaps = append(p.heaps, h)
		p.heapStarts = append(p.heapStarts, start)
	}
	slot := p.nextIndex
	p.nextIndex++
	return slot, p.handleForSlot(slot), nil
}

func (p *descriptorPool12) handleForSlot(slot int) _D3D12_CPU_DESCRIPTOR_HANDLE {
	chunkIdx := slot / descriptorPoolChunkSize
	inChunk := slot % descriptorPoolChunkSize
	h := p.heapStarts[chunkIdx]
	h.Offset(int32(inChunk), p.descriptorSize)
	return h
}

func (p *descriptorPool12) freeSlot(slot int) {
	if slot < 0 || slot >= p.nextIndex {
		return
	}
	p.free = append(p.free, slot)
}

func (p *descriptorPool12) release() {
	for i, h := range p.heaps {
		if h != nil {
			h.Release()
			p.heaps[i] = nil
		}
	}
	p.heaps = nil
	p.heapStarts = nil
	p.nextIndex = 0
	p.free = nil
}

// srvTableKey uniquely identifies a 4-slot pixel shader SRV descriptor table within a frame.
// For regular images, disposed images are not released until the frame completes or the GPU drains
// (which clears srvCache), so resource pointers remain unique for the life of the frame slot.
// For external images (which retire independently via retireFence and may have different DXGI
// formats or opaque swizzle views), dxgiFmts, opaqueMask, and monotonic extViewID prevent any
// cache collision, and invalidateResourceSRV evicts retired pointers across all frame slots.
// The two planes of an NV12 texture are one resource: they differ in dxgiFmts (R8_UNORM and
// R8G8_UNORM), in planeSlices and in extViewIDs, so that a table never has one for the other.
type srvTableKey struct {
	resources   [graphics.ShaderSrcImageCount]*_ID3D12Resource
	formats     [graphics.ShaderSrcImageCount]graphicsdriver.PixelFormat
	dxgiFmts    [graphics.ShaderSrcImageCount]_DXGI_FORMAT
	planeSlices [graphics.ShaderSrcImageCount]uint32
	extViewIDs  [graphics.ShaderSrcImageCount]uint64
	opaqueMask  uint8
}

func makeSRVTableKey(srcs [graphics.ShaderSrcImageCount]*image12) srvTableKey {
	var key srvTableKey
	for i, src := range srcs {
		if src != nil {
			key.resources[i] = src.resource()
			key.formats[i] = src.format
			if src.external {
				key.dxgiFmts[i] = src.dxgiFormat
				key.planeSlices[i] = src.planeSlice
				key.extViewIDs[i] = src.extViewID
				if src.opaque {
					key.opaqueMask |= 1 << uint(i)
				}
			}
		}
	}
	return key
}

// frameUniforms12 is one frame's upload ring for the uniform blocks and its share of the shader
// descriptor heap.
type frameUniforms12 struct {
	// buffer is persistently mapped at data. Each draw takes the next aligned range from offset.
	buffer     *_ID3D12Resource
	gpuAddress _D3D12_GPU_VIRTUAL_ADDRESS
	data       unsafe.Pointer
	size       uint64
	offset     uint64
	peakUse    uint64

	// retired are the buffers the ring outgrew this frame. The GPU might still read them until the
	// frame completes.
	retired      []*_ID3D12Resource
	retiredBytes uint64

	// Cached last-uploaded uniform blocks within this frame. Safe across ring growth because
	// retired buffers stay alive until reset().
	lastInternalVersion uint64
	lastInternalGPU     _D3D12_GPU_VIRTUAL_ADDRESS
	lastInternalSize    uint64
	lastUserVersion     uint64
	lastUserGPU         _D3D12_GPU_VIRTUAL_ADDRESS
	lastUserSize        uint64
	// zeroUserGPU is a 256B-aligned zero-initialized ring slice reused within the frame for draws
	// with no user uniform data so b1 always receives a valid non-null GPU virtual address.
	zeroUserGPU _D3D12_GPU_VIRTUAL_ADDRESS

	// descriptors is how many SRV descriptors have been taken from this frame's share of the heap.
	descriptors int
	// srvCache caches GPU descriptor table handles by source texture tuple within this frame slot.
	srvCache map[srvTableKey]_D3D12_GPU_DESCRIPTOR_HANDLE
}

const (
	// minUniformRingSize is the initial size of a frame's uniform ring in bytes: 128 draws without
	// a large user block.
	minUniformRingSize = 64 * 1024

	// maxUniformRingBytes bounds each frame slot's persistently mapped uniform ring (active buffer
	// plus any outgrown retired buffers in the slot). 16 MiB matches maxUploadArenaSize so repeated
	// uniform-changing draws with unchanged SRVs drain instead of growing the ring without bound.
	// A single draw needing more than this budget is allowed once the slot is drained empty, and
	// its oversized buffer is released on the next reset.
	maxUniformRingBytes = 16 * 1024 * 1024
)

// nextUniformRingSize computes the next uniform ring buffer size for a request of size bytes
// without integer overflow. Ordinary requests grow geometrically up to maxUniformRingBytes;
// oversized single-draw requests get an exact-size buffer.
func nextUniformRingSize(curSize, size uint64) uint64 {
	if size > maxUniformRingBytes {
		return size
	}
	doubled := curSize * 2
	if doubled < curSize {
		doubled = maxUniformRingBytes
	}
	return min(max(doubled, size, minUniformRingSize), maxUniformRingBytes)
}

// shouldReleaseUniformRing reports whether a uniform ring buffer of curSize bytes should be
// released on reset. Oversized buffers (> maxUniformRingBytes) are always released immediately;
// normal buffers are released on frame-end reset (use != nil) once recent.Peak ages out.
func shouldReleaseUniformRing(curSize, peak uint64, use *recent.Peak) bool {
	if curSize == 0 {
		return false
	}
	if curSize > maxUniformRingBytes {
		if use != nil {
			use.ObserveNow(int(min(peak, maxUniformRingBytes)))
		}
		return true
	}
	if use == nil {
		return false
	}
	clampedPeak := min(peak, maxUniformRingBytes)
	want := min(uint64(use.Capacity(int(curSize), int(clampedPeak), minUniformRingSize)), maxUniformRingBytes)
	return want < curSize
}

// hasUniformRoom reports whether the frame slot can serve a uniform allocation of needBytes
// without exceeding maxUniformRingBytes. An empty slot (no live bytes in buffer or retired) always
// allows a single draw even if needBytes exceeds maxUniformRingBytes.
func (f *frameUniforms12) hasUniformRoom(needBytes uint64) bool {
	if needBytes == 0 {
		return true
	}
	// Fast path: fits in remaining free room of the current non-oversized buffer without growing.
	if f.size > 0 && f.size <= maxUniformRingBytes && f.offset <= f.size && needBytes <= f.size-f.offset {
		return true
	}
	// Oversized single draw: allow only once the slot has been drained empty.
	if needBytes > maxUniformRingBytes {
		return f.offset == 0 && f.retiredBytes == 0
	}
	// Growing: if the current buffer has been written to (offset > 0), it must be retired while
	// GPU commands in this slot still reference it; if offset == 0, alloc replaces it in place.
	keptBytes := f.retiredBytes
	if f.offset > 0 {
		if f.size > maxUniformRingBytes || keptBytes > maxUniformRingBytes-f.size {
			return false
		}
		keptBytes += f.size
	}
	if keptBytes > maxUniformRingBytes {
		return false
	}
	newSize := nextUniformRingSize(f.size, needBytes)
	return newSize <= maxUniformRingBytes-keptBytes
}

// drawUniformPlan computes the aligned sizes, reuse flags, and total ring bytes needed for a draw.
func (f *frameUniforms12) drawUniformPlan(shaderUserSize uint32, userLen int, versions graphicsdriver.UniformVersions) (internalSize, userSize, needSize uint64, emptyUser, reuseInternal, reuseUser bool) {
	internalSize = alignUpConstantBuffer(internalConstantBufferSize)
	userSize = userConstantBufferAlignedSize(shaderUserSize)
	emptyUser = userLen == 0 && userSize == constantBufferAlignment
	reuseInternal = versions.Internal != 0 && f.lastInternalVersion == versions.Internal && f.lastInternalSize == internalSize && f.lastInternalGPU != 0
	if emptyUser {
		reuseUser = f.zeroUserGPU != 0
	} else {
		reuseUser = versions.User != 0 && f.lastUserVersion == versions.User && f.lastUserSize == userSize && f.lastUserGPU != 0
	}
	if !reuseInternal {
		needSize += internalSize
	}
	if !reuseUser {
		needSize += userSize
	}
	return internalSize, userSize, needSize, emptyUser, reuseInternal, reuseUser
}

// alloc returns the GPU and CPU addresses of size bytes of the ring, growing it when it is full.
// size must be a multiple of constantBufferAlignment, so every range stays aligned.
func (f *frameUniforms12) alloc(device *_ID3D12Device, size uint64) (_D3D12_GPU_VIRTUAL_ADDRESS, unsafe.Pointer, error) {
	if size == 0 {
		return 0, nil, nil
	}
	if f.buffer == nil || f.offset > f.size || size > f.size-f.offset {
		newSize := nextUniformRingSize(f.size, size)
		if newSize > uint64(math.MaxInt) {
			return 0, nil, fmt.Errorf("directx: uniform ring allocation size %d exceeds address space limit", newSize)
		}
		if f.buffer != nil {
			if f.offset == 0 {
				// Nothing in this frame slot references the current buffer yet, so release it in place.
				f.buffer.Unmap(0, nil)
				f.buffer.Release()
			} else {
				// The commands recorded so far might read the old buffer. Keep it until the frame is reset.
				f.retired = append(f.retired, f.buffer)
				f.retiredBytes += f.size
			}
		}
		f.buffer, f.gpuAddress, f.data, f.size, f.offset = nil, 0, nil, 0, 0

		b, err := createBuffer(device, newSize, _D3D12_HEAP_TYPE_UPLOAD)
		if err != nil {
			return 0, nil, err
		}
		// An upload heap resource can stay mapped while the GPU reads it; the CPU only writes it.
		m, err := b.Map(0, &_D3D12_RANGE{Begin: 0, End: 0})
		if err != nil {
			b.Release()
			return 0, nil, err
		}
		if m == nil {
			b.Release()
			return 0, nil, fmt.Errorf("directx: ID3D12Resource::Map failed")
		}
		f.buffer = b
		f.gpuAddress = b.GetGPUVirtualAddress()
		f.data = m
		f.size = newSize
	}
	off := f.offset
	f.offset += size
	totalUsed := f.retiredBytes + f.offset
	if totalUsed < f.retiredBytes {
		totalUsed = maxUniformRingBytes
	}
	f.peakUse = max(f.peakUse, totalUsed)
	return f.gpuAddress + _D3D12_GPU_VIRTUAL_ADDRESS(off), unsafe.Add(f.data, off), nil
}

// reset makes the whole ring and the descriptors available again. The caller must make sure that
// the GPU completed the commands that used them. When use is non-nil (frame-end reset), an
// over-provisioned buffer is released once recent.Peak ages out; any oversized buffer above
// maxUniformRingBytes is always released immediately.
func (f *frameUniforms12) reset(use *recent.Peak) {
	for i, b := range f.retired {
		b.Unmap(0, nil)
		b.Release()
		f.retired[i] = nil
	}
	f.retired = f.retired[:0]
	f.retiredBytes = 0
	f.offset = 0
	f.descriptors = 0
	clear(f.srvCache)
	f.lastInternalVersion = 0
	f.lastInternalGPU = 0
	f.lastInternalSize = 0
	f.lastUserVersion = 0
	f.lastUserGPU = 0
	f.lastUserSize = 0
	f.zeroUserGPU = 0

	var peak uint64
	if use != nil {
		peak = f.peakUse
		f.peakUse = 0
	}
	if f.buffer != nil {
		if shouldReleaseUniformRing(f.size, peak, use) {
			f.buffer.Unmap(0, nil)
			f.buffer.Release()
			f.buffer, f.gpuAddress, f.data, f.size = nil, 0, nil, 0
		}
	} else if use != nil {
		use.ObserveNow(int(min(peak, maxUniformRingBytes)))
	}
}

func (f *frameUniforms12) release() {
	f.reset(nil)
	if f.buffer != nil {
		f.buffer.Unmap(0, nil)
		f.buffer.Release()
	}
	*f = frameUniforms12{}
}

// constantBufferAlignment is the alignment a constant buffer view's location and size need.
const constantBufferAlignment = 256

func alignUpConstantBuffer(x uint64) uint64 {
	if x == 0 {
		return 0
	}
	return ((x-1)/constantBufferAlignment + 1) * constantBufferAlignment
}

// userConstantBufferAlignedSize returns the 256B-aligned ring allocation size for b1.
// Shaders with no user uniform block still get a 256B zeroed slice so root CBV b1 is never null.
func userConstantBufferAlignedSize(shaderUserSize uint32) uint64 {
	return max(alignUpConstantBuffer(uint64(shaderUserSize)), constantBufferAlignment)
}

// writeConstantBuffer copies src dwords into dst and zeroes any trailing unused dwords so reused
// ring buffer slices never expose stale data from earlier frames.
func writeConstantBuffer(dst, src []uint32) {
	copied := copy(dst, src)
	clear(dst[copied:])
}

func (p *pipelineStates) initialize(device *_ID3D12Device) (ferr error) {
	// Create a CBV/SRV/UAV descriptor heap. Each frame owns maxDescriptorsPerFrame contiguous
	// descriptors, allocated linearly as 4-descriptor SRV tables (CBVs are bound as root CBVs).
	shaderH, err := device.CreateDescriptorHeap(&_D3D12_DESCRIPTOR_HEAP_DESC{
		Type:           _D3D12_DESCRIPTOR_HEAP_TYPE_CBV_SRV_UAV,
		NumDescriptors: frameCount * maxDescriptorsPerFrame,
		Flags:          _D3D12_DESCRIPTOR_HEAP_FLAG_SHADER_VISIBLE,
		NodeMask:       0,
	})
	if err != nil {
		return err
	}
	p.shaderDescriptorHeap = shaderH
	defer func() {
		if ferr != nil {
			p.release()
		}
	}()
	p.shaderDescriptorSize = device.GetDescriptorHandleIncrementSize(_D3D12_DESCRIPTOR_HEAP_TYPE_CBV_SRV_UAV)
	if p.shaderDescriptorCPUStart, err = shaderH.GetCPUDescriptorHandleForHeapStart(); err != nil {
		return err
	}
	if p.shaderDescriptorGPUStart, err = shaderH.GetGPUDescriptorHandleForHeapStart(); err != nil {
		return err
	}

	return nil
}

// release releases the objects created by initialize, the root signature, and the uniform rings.
// The caller must make sure that the GPU no longer uses them.
func (p *pipelineStates) release() {
	for i := range p.frames {
		p.frames[i].release()
	}
	if p.shaderDescriptorHeap != nil {
		p.shaderDescriptorHeap.Release()
		p.shaderDescriptorHeap = nil
	}
	if p.rootSignature != nil {
		p.rootSignature.Release()
		p.rootSignature = nil
	}
	p.shaderDescriptorSize = 0
	p.shaderDescriptorCPUStart = _D3D12_CPU_DESCRIPTOR_HANDLE{}
	p.shaderDescriptorGPUStart = _D3D12_GPU_DESCRIPTOR_HANDLE{}
	p.uniformRingUse = recent.Peak{}
}

// needsSRVDescriptors reports whether binding key on listState requires allocating a new
// 4-descriptor SRV table from frameIndex's share of the shader descriptor heap.
func (p *pipelineStates) needsSRVDescriptors(frameIndex int, listState *drawListState12, key srvTableKey) bool {
	if listState != nil && listState.srvValid && listState.srvKey == key {
		return false
	}
	_, ok := p.frames[frameIndex].srvCache[key]
	return !ok
}

// hasRoom reports whether the frame has enough descriptors (when needSRV is true) and uniform ring
// budget left for a draw that uploads needUniformBytes of uniform data.
func (p *pipelineStates) hasRoom(frameIndex int, needUniformBytes uint64, needSRV bool) bool {
	f := &p.frames[frameIndex]
	if needSRV && f.descriptors+graphics.ShaderSrcImageCount > maxDescriptorsPerFrame {
		return false
	}
	return f.hasUniformRoom(needUniformBytes)
}

// resetFrame makes the frame's uniform ring and descriptors available again. The caller must make
// sure that the GPU completed the frame's commands submitted so far. Pass shrink=true on frame-end
// resets so recent.Peak can shrink over-provisioned ring buffers.
func (p *pipelineStates) resetFrame(frameIndex int, shrink bool) {
	var use *recent.Peak
	if shrink {
		use = &p.uniformRingUse
	}
	p.frames[frameIndex].reset(use)
}

// invalidateResourceSRV evicts every cached SRV table entry referencing res across all frame slots
// so an external resource retired mid-frame cannot collide with a future COM allocation at the
// same address.
func (p *pipelineStates) invalidateResourceSRV(res *_ID3D12Resource) {
	if res == nil {
		return
	}
	for i := range p.frames {
		cache := p.frames[i].srvCache
		for k := range cache {
			if slices.Contains(k.resources[:], res) {
				delete(cache, k)
			}
		}
	}
}

// drawListState12 is the state set on the draw command list since its last Reset, which a draw
// need not set again. Reset discards a command list's state, so every Reset must clear this.
type drawListState12 struct {
	// invariantsSet reports whether the root signature, the descriptor heap and the primitive
	// topology, which no draw changes, are set.
	invariantsSet bool

	rtvImage      *image12
	rtvBackIndex  int
	viewportW     int
	viewportH     int
	vertexBuffer  _D3D12_VERTEX_BUFFER_VIEW
	indexBuffer   _D3D12_INDEX_BUFFER_VIEW
	pipelineState *_ID3D12PipelineState
	scissor       _D3D12_RECT
	scissorValid  bool

	// Cached root CBV (b0, b1) and SRV descriptor table bindings for the current command list.
	// Cleared whenever the command list or frame uniform ring/descriptor heap is reset.
	internalCBVValid bool
	internalCBVGPU   _D3D12_GPU_VIRTUAL_ADDRESS
	userCBVValid     bool
	userCBVGPU       _D3D12_GPU_VIRTUAL_ADDRESS

	srvValid bool
	srvKey   srvTableKey
}

func (d *drawListState12) resetDescriptorBindings() {
	d.internalCBVValid = false
	d.internalCBVGPU = 0
	d.userCBVValid = false
	d.userCBVGPU = 0
	d.srvValid = false
	d.srvKey = srvTableKey{}
}

// bindInternalCBV reports whether root parameter 0 (b0) needs to be bound to gpuAddr, updating the
// cached command-list binding.
func (d *drawListState12) bindInternalCBV(gpuAddr _D3D12_GPU_VIRTUAL_ADDRESS) bool {
	if d.internalCBVValid && d.internalCBVGPU == gpuAddr {
		return false
	}
	d.internalCBVValid = true
	d.internalCBVGPU = gpuAddr
	return true
}

// bindUserCBV reports whether root parameter 1 (b1) needs to be bound to gpuAddr, updating the
// cached command-list binding.
func (d *drawListState12) bindUserCBV(gpuAddr _D3D12_GPU_VIRTUAL_ADDRESS) bool {
	if d.userCBVValid && d.userCBVGPU == gpuAddr {
		return false
	}
	d.userCBVValid = true
	d.userCBVGPU = gpuAddr
	return true
}

// nullShaderResourceViewDesc describes the view in a source texture's slot that a draw does not use,
// so that no slot keeps a stale view of a released texture.
var nullShaderResourceViewDesc = _D3D12_SHADER_RESOURCE_VIEW_DESC{
	Format:                  _DXGI_FORMAT_R8G8B8A8_UNORM,
	ViewDimension:           _D3D12_SRV_DIMENSION_TEXTURE2D,
	Shader4ComponentMapping: uint32(_D3D12_DEFAULT_SHADER_4_COMPONENT_MAPPING),
	Texture2D: _D3D12_TEX2D_SRV{
		MipLevels: 1,
	},
}

// prepareDraw binds root signature, descriptor heap, uniform root CBVs (b0, b1), cached SRV
// descriptor table (t0..t3), and pipeline state for either an indexed triangle draw or an
// instanced quad draw. The caller must make sure that hasRoom holds.
func (p *pipelineStates) prepareDraw(device *_ID3D12Device, commandList *_ID3D12GraphicsCommandList, listState *drawListState12, frameIndex int, rtvFormat, dsvFormat _DXGI_FORMAT, srcs [graphics.ShaderSrcImageCount]*image12, srvKey srvTableKey, shader *shader12, internal, user []uint32, versions graphicsdriver.UniformVersions, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, instancedQuads bool) error {
	f := &p.frames[frameIndex]

	ps, err := shader.pipelineState(blend, renderState, rtvFormat, dsvFormat, instancedQuads)
	if err != nil {
		return err
	}
	rs, err := p.ensureRootSignature(device)
	if err != nil {
		return err
	}

	// Reuse already-uploaded uniform ring slices when the block version and CBV size match the
	// previous draw in this frame (retired ring buffers remain valid until resetFrame).
	// A shader without a user uniform block still gets a real, 256B-aligned zeroed ring slice
	// rather than a null GPU virtual address.
	internalSize, userSize, needSize, emptyUser, reuseInternal, reuseUser := f.drawUniformPlan(shader.userConstantBufferSize, len(user), versions)
	if len(internal) > 0 && uint64(len(internal))*4 > internalSize {
		return fmt.Errorf("directx: internal uniform block (%d bytes) exceeds constant buffer size (%d bytes)", uint64(len(internal))*4, internalSize)
	}
	if len(user) > 0 && uint64(len(user))*4 > userSize {
		return fmt.Errorf("directx: user uniform block (%d bytes) exceeds shader size (%d bytes)", uint64(len(user))*4, userSize)
	}

	var allocGPU _D3D12_GPU_VIRTUAL_ADDRESS
	var allocCPU unsafe.Pointer
	if needSize > 0 {
		allocGPU, allocCPU, err = f.alloc(device, needSize)
		if err != nil {
			return err
		}
	}

	internalGPU := f.lastInternalGPU
	if !reuseInternal {
		internalGPU = allocGPU
		writeConstantBuffer(unsafe.Slice((*uint32)(allocCPU), internalSize/4), internal)
		allocGPU += _D3D12_GPU_VIRTUAL_ADDRESS(internalSize)
		allocCPU = unsafe.Add(allocCPU, internalSize)
		f.lastInternalVersion = versions.Internal
		f.lastInternalGPU = internalGPU
		f.lastInternalSize = internalSize
	}

	var userGPU _D3D12_GPU_VIRTUAL_ADDRESS
	if emptyUser {
		if reuseUser {
			userGPU = f.zeroUserGPU
		} else {
			userGPU = allocGPU
			writeConstantBuffer(unsafe.Slice((*uint32)(allocCPU), userSize/4), nil)
			f.zeroUserGPU = userGPU
		}
	} else {
		userGPU = f.lastUserGPU
		if !reuseUser {
			userGPU = allocGPU
			writeConstantBuffer(unsafe.Slice((*uint32)(allocCPU), userSize/4), user)
			f.lastUserVersion = versions.User
			f.lastUserGPU = userGPU
			f.lastUserSize = userSize
		}
	}

	if !listState.invariantsSet {
		commandList.SetGraphicsRootSignature(rs)
		var heaps [1]*_ID3D12DescriptorHeap
		heaps[0] = p.shaderDescriptorHeap
		commandList.SetDescriptorHeaps(heaps[:])
		commandList.IASetPrimitiveTopology(_D3D_PRIMITIVE_TOPOLOGY_TRIANGLELIST)
		listState.invariantsSet = true
	}

	// Bind root CBVs independently so changing only internal (b0) or only user (b1) uniforms
	// avoids rebinding the unchanged slot, without consuming shader descriptor heap entries.
	if listState.bindInternalCBV(internalGPU) {
		commandList.SetGraphicsRootConstantBufferView(rootParamInternalCBV, internalGPU)
	}
	if listState.bindUserCBV(userGPU) {
		commandList.SetGraphicsRootConstantBufferView(rootParamUserCBV, userGPU)
	}

	// Bind the SRV table only when the source textures or formats differ from the previous draw on
	// this command list, reusing cached descriptor tables from earlier in the same frame slot.
	if !listState.srvValid || listState.srvKey != srvKey {
		gh, ok := f.srvCache[srvKey]
		if !ok {
			if f.descriptors+graphics.ShaderSrcImageCount > maxDescriptorsPerFrame {
				return fmt.Errorf("directx: too many draws in a frame")
			}
			srvOffset := int32(frameIndex*maxDescriptorsPerFrame + f.descriptors)
			f.descriptors += graphics.ShaderSrcImageCount

			h := p.shaderDescriptorCPUStart
			h.Offset(srvOffset, p.shaderDescriptorSize)
			for i, src := range srcs {
				if i > 0 {
					h.Offset(1, p.shaderDescriptorSize)
				}
				if src == nil {
					device.CreateShaderResourceView(nil, &nullShaderResourceViewDesc, h)
					continue
				}
				desc := src.shaderResourceViewDesc()
				device.CreateShaderResourceView(srvKey.resources[i], &desc, h)
			}

			gh = p.shaderDescriptorGPUStart
			gh.Offset(srvOffset, p.shaderDescriptorSize)
			if f.srvCache == nil {
				f.srvCache = make(map[srvTableKey]_D3D12_GPU_DESCRIPTOR_HANDLE)
			}
			f.srvCache[srvKey] = gh
		}
		commandList.SetGraphicsRootDescriptorTable(rootParamSRVTable, gh)

		listState.srvValid = true
		listState.srvKey = srvKey
	}

	if listState.pipelineState != ps {
		commandList.SetPipelineState(ps)
		listState.pipelineState = ps
	}

	return nil
}

// drawTriangles records an indexed triangle draw. internal is the internal uniform block and user
// the user's block. The caller must make sure that hasRoom holds.
func (p *pipelineStates) drawTriangles(device *_ID3D12Device, commandList *_ID3D12GraphicsCommandList, listState *drawListState12, frameIndex int, rtvFormat, dsvFormat _DXGI_FORMAT, srcs [graphics.ShaderSrcImageCount]*image12, srvKey srvTableKey, shader *shader12, dstRegions []graphicsdriver.DstRegion, internal, user []uint32, versions graphicsdriver.UniformVersions, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, indexOffset int) error {
	if err := p.prepareDraw(device, commandList, listState, frameIndex, rtvFormat, dsvFormat, srcs, srvKey, shader, internal, user, versions, blend, renderState, false); err != nil {
		return err
	}

	var rBuf [1]_D3D12_RECT
	for _, dstRegion := range dstRegions {
		r := _D3D12_RECT{
			left:   int32(dstRegion.Region.Min.X),
			top:    int32(dstRegion.Region.Min.Y),
			right:  int32(dstRegion.Region.Max.X),
			bottom: int32(dstRegion.Region.Max.Y),
		}
		if !listState.scissorValid || listState.scissor != r {
			rBuf[0] = r
			commandList.RSSetScissorRects(rBuf[:])
			listState.scissor = r
			listState.scissorValid = true
		}
		commandList.DrawIndexedInstanced(uint32(dstRegion.IndexCount), 1, uint32(indexOffset), 0, 0)
		indexOffset += dstRegion.IndexCount
	}

	return nil
}

// drawQuads records an index-free instanced quad draw (6 vertices per quad instance).
// The caller must make sure that hasRoom holds.
func (p *pipelineStates) drawQuads(device *_ID3D12Device, commandList *_ID3D12GraphicsCommandList, listState *drawListState12, frameIndex int, rtvFormat, dsvFormat _DXGI_FORMAT, srcs [graphics.ShaderSrcImageCount]*image12, srvKey srvTableKey, shader *shader12, dstRegions []graphicsdriver.QuadDstRegion, internal, user []uint32, versions graphicsdriver.UniformVersions, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, quadOffset int) error {
	if err := p.prepareDraw(device, commandList, listState, frameIndex, rtvFormat, dsvFormat, srcs, srvKey, shader, internal, user, versions, blend, renderState, true); err != nil {
		return err
	}

	var rBuf [1]_D3D12_RECT
	for _, dstRegion := range dstRegions {
		if dstRegion.QuadCount <= 0 {
			continue
		}
		r := _D3D12_RECT{
			left:   int32(dstRegion.Region.Min.X),
			top:    int32(dstRegion.Region.Min.Y),
			right:  int32(dstRegion.Region.Max.X),
			bottom: int32(dstRegion.Region.Max.Y),
		}
		if !listState.scissorValid || listState.scissor != r {
			rBuf[0] = r
			commandList.RSSetScissorRects(rBuf[:])
			listState.scissor = r
			listState.scissorValid = true
		}
		commandList.DrawInstanced(6, uint32(dstRegion.QuadCount), 0, uint32(quadOffset))
		quadOffset += dstRegion.QuadCount
	}

	return nil
}

// buildRootParameters constructs the 3-slot graphics root signature parameters (b0 internal CBV,
// b1 user CBV, and t0..t3 pixel SRV descriptor table referencing srvRange).
//
// Caller contract: srvRange's raw pointer is written into the opaque byte union of
// rootParams[rootParamSRVTable], which is invisible to Go's garbage collector and stack copier.
// Callers MUST pin srvRange with runtime.Pinner and keep it pinned for as long as the returned
// parameters are serialized or inspected.
func buildRootParameters(srvRange *_D3D12_DESCRIPTOR_RANGE) [3]_D3D12_ROOT_PARAMETER {
	var rootParams [3]_D3D12_ROOT_PARAMETER
	rootParams[rootParamInternalCBV] = _D3D12_ROOT_PARAMETER{
		ParameterType:    _D3D12_ROOT_PARAMETER_TYPE_CBV,
		ShaderVisibility: _D3D12_SHADER_VISIBILITY_ALL,
	}
	rootParams[rootParamInternalCBV].setDescriptor(_D3D12_ROOT_DESCRIPTOR{
		ShaderRegister: 0, // b0: internal uniforms
		RegisterSpace:  0,
	})

	rootParams[rootParamUserCBV] = _D3D12_ROOT_PARAMETER{
		ParameterType:    _D3D12_ROOT_PARAMETER_TYPE_CBV,
		ShaderVisibility: _D3D12_SHADER_VISIBILITY_ALL,
	}
	rootParams[rootParamUserCBV].setDescriptor(_D3D12_ROOT_DESCRIPTOR{
		ShaderRegister: 1, // b1: user uniforms (read by both PS and 3D VS)
		RegisterSpace:  0,
	})

	rootParams[rootParamSRVTable] = _D3D12_ROOT_PARAMETER{
		ParameterType:    _D3D12_ROOT_PARAMETER_TYPE_DESCRIPTOR_TABLE,
		ShaderVisibility: _D3D12_SHADER_VISIBILITY_PIXEL,
	}
	rootParams[rootParamSRVTable].setDescriptorTable(_D3D12_ROOT_DESCRIPTOR_TABLE{
		NumDescriptorRanges: 1,
		pDescriptorRanges:   srvRange,
	})
	return rootParams
}

// ensureRootSignature returns the root signature owned by p, which the caller must not release.
func (p *pipelineStates) ensureRootSignature(device *_ID3D12Device) (*_ID3D12RootSignature, error) {
	if p.rootSignature != nil {
		return p.rootSignature, nil
	}

	srv := _D3D12_DESCRIPTOR_RANGE{
		RangeType:                         _D3D12_DESCRIPTOR_RANGE_TYPE_SRV, // t0..t3
		NumDescriptors:                    graphics.ShaderSrcImageCount,
		BaseShaderRegister:                0,
		RegisterSpace:                     0,
		OffsetInDescriptorsFromTableStart: 0,
	}

	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&srv)

	rootParams := buildRootParameters(&srv)

	// Create a root signature.
	sig, err := _D3D12SerializeRootSignature(&_D3D12_ROOT_SIGNATURE_DESC{
		NumParameters:     uint32(len(rootParams)),
		pParameters:       &rootParams[0],
		NumStaticSamplers: 0,
		pStaticSamplers:   nil,
		Flags:             _D3D12_ROOT_SIGNATURE_FLAG_ALLOW_INPUT_ASSEMBLER_INPUT_LAYOUT,
	}, _D3D_ROOT_SIGNATURE_VERSION_1_0)
	if err != nil {
		return nil, err
	}
	defer sig.Release()

	rs, err := device.CreateRootSignature(0, sig.GetBufferPointer(), sig.GetBufferSize())
	if err != nil {
		return nil, err
	}

	p.rootSignature = rs

	return p.rootSignature, nil
}

func cullModeToD3D12(c graphicsdriver.CullMode) _D3D12_CULL_MODE {
	switch c {
	case graphicsdriver.CullNone:
		return _D3D12_CULL_MODE_NONE
	case graphicsdriver.CullBack:
		return _D3D12_CULL_MODE_BACK
	case graphicsdriver.CullFront:
		return _D3D12_CULL_MODE_FRONT
	default:
		panic(fmt.Sprintf("directx: invalid cull mode %d", c))
	}
}

func depthFuncToD3D12(f graphicsdriver.DepthFunc) _D3D12_COMPARISON_FUNC {
	switch f {
	case graphicsdriver.DepthNone, graphicsdriver.DepthAlways:
		return _D3D12_COMPARISON_FUNC_ALWAYS
	case graphicsdriver.DepthLess:
		return _D3D12_COMPARISON_FUNC_LESS
	case graphicsdriver.DepthLessEqual:
		return _D3D12_COMPARISON_FUNC_LESS_EQUAL
	case graphicsdriver.DepthGreater:
		return _D3D12_COMPARISON_FUNC_GREATER
	case graphicsdriver.DepthGreaterEqual:
		return _D3D12_COMPARISON_FUNC_GREATER_EQUAL
	case graphicsdriver.DepthEqual:
		return _D3D12_COMPARISON_FUNC_EQUAL
	default:
		panic(fmt.Sprintf("directx: invalid depth func %d", f))
	}
}

// newPipelineState creates a pipeline state that draws into a render target view of rtvFormat
// (and optional depth stencil view of dsvFormat).
//
// An R8 target (an A8 image) blends its red channel by the color part of blend. It has no alpha
// channel, so a destination-alpha factor reads 1, as graphicsdriver.PixelFormatA8 documents;
// the alpha part of blend is unused. R8_UNORM is a required render target and blendable format
// at feature level 11_0, the lowest Direct3D 12 runs at.
func (p *pipelineStates) newPipelineState(device *_ID3D12Device, vsh, psh *_ID3DBlob, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, rtvFormat, dsvFormat _DXGI_FORMAT, is3D bool, instancedQuads bool) (*_ID3D12PipelineState, error) {
	rootSignature, err := p.ensureRootSignature(device)
	if err != nil {
		return nil, err
	}

	inputLayout := inputElementDescsForDX12
	if instancedQuads {
		inputLayout = quadInputElementDescsForDX12
	}

	writeMask := uint8(_D3D12_COLOR_WRITE_ENABLE_ALL)

	var depthEnable _BOOL
	var depthWriteMask _D3D12_DEPTH_WRITE_MASK
	depthFunc := _D3D12_COMPARISON_FUNC_ALWAYS
	if dsvFormat != _DXGI_FORMAT_UNKNOWN && (renderState.DepthTest != graphicsdriver.DepthNone || renderState.DepthWrite) {
		depthEnable = 1
		if renderState.DepthWrite {
			depthWriteMask = _D3D12_DEPTH_WRITE_MASK_ALL
		}
		depthFunc = depthFuncToD3D12(renderState.DepthTest)
	}
	var depthClipEnable _BOOL
	if is3D || depthEnable != 0 {
		depthClipEnable = 1
	}
	var frontCCW _BOOL
	if is3D {
		frontCCW = 1
	}

	// Create a pipeline state.
	psoDesc := _D3D12_GRAPHICS_PIPELINE_STATE_DESC{
		pRootSignature: rootSignature,
		VS: _D3D12_SHADER_BYTECODE{
			pShaderBytecode: vsh.GetBufferPointer(),
			BytecodeLength:  vsh.GetBufferSize(),
		},
		PS: _D3D12_SHADER_BYTECODE{
			pShaderBytecode: psh.GetBufferPointer(),
			BytecodeLength:  psh.GetBufferSize(),
		},
		BlendState: _D3D12_BLEND_DESC{
			AlphaToCoverageEnable:  0,
			IndependentBlendEnable: 0,
			RenderTarget: [8]_D3D12_RENDER_TARGET_BLEND_DESC{
				{
					BlendEnable:           1,
					LogicOpEnable:         0,
					SrcBlend:              blendFactorToD3D[_D3D12_BLEND](blend.BlendFactorSourceRGB, false),
					DestBlend:             blendFactorToD3D[_D3D12_BLEND](blend.BlendFactorDestinationRGB, false),
					BlendOp:               blendOperationToD3D[_D3D12_BLEND_OP](blend.BlendOperationRGB),
					SrcBlendAlpha:         blendFactorToD3D[_D3D12_BLEND](blend.BlendFactorSourceAlpha, true),
					DestBlendAlpha:        blendFactorToD3D[_D3D12_BLEND](blend.BlendFactorDestinationAlpha, true),
					BlendOpAlpha:          blendOperationToD3D[_D3D12_BLEND_OP](blend.BlendOperationAlpha),
					LogicOp:               _D3D12_LOGIC_OP_NOOP,
					RenderTargetWriteMask: writeMask,
				},
			},
		},
		SampleMask: math.MaxUint32,
		RasterizerState: _D3D12_RASTERIZER_DESC{
			FillMode:              _D3D12_FILL_MODE_SOLID,
			CullMode:              cullModeToD3D12(renderState.CullMode),
			FrontCounterClockwise: frontCCW,
			DepthBias:             _D3D12_DEFAULT_DEPTH_BIAS,
			DepthBiasClamp:        _D3D12_DEFAULT_DEPTH_BIAS_CLAMP,
			SlopeScaledDepthBias:  _D3D12_DEFAULT_SLOPE_SCALED_DEPTH_BIAS,
			DepthClipEnable:       depthClipEnable,
			MultisampleEnable:     0,
			AntialiasedLineEnable: 0,
			ForcedSampleCount:     0,
			ConservativeRaster:    _D3D12_CONSERVATIVE_RASTERIZATION_MODE_OFF,
		},
		DepthStencilState: _D3D12_DEPTH_STENCIL_DESC{
			DepthEnable:    depthEnable,
			DepthWriteMask: depthWriteMask,
			DepthFunc:      depthFunc,
		},
		InputLayout: _D3D12_INPUT_LAYOUT_DESC{
			pInputElementDescs: &inputLayout[0],
			NumElements:        uint32(len(inputLayout)),
		},
		PrimitiveTopologyType: _D3D12_PRIMITIVE_TOPOLOGY_TYPE_TRIANGLE,
		NumRenderTargets:      1,
		RTVFormats: [8]_DXGI_FORMAT{
			rtvFormat,
		},
		DSVFormat: dsvFormat,
		SampleDesc: _DXGI_SAMPLE_DESC{
			Count:   1,
			Quality: 0,
		},
	}

	s, err := device.CreateGraphicsPipelineState(&psoDesc)
	if err != nil {
		return nil, err
	}
	return s, nil
}
