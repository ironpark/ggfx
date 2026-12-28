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
	"bytes"
	"errors"
	"unsafe"
)

const (
	// ringMinAlign is the smallest alignment of each block of the constant ring, in bytes. The alignment
	// of a device is the larger one of it and minUniformBufferOffsetAlignment.
	ringMinAlign = 256
	// maxConstantBytes is the largest block of shader constants: the limit of gpu3d.DrawCall. It is also
	// the range of the uniform buffer of each descriptor set.
	maxConstantBytes = 65536
	// ringChunkBytes is the size of one chunk of the constant ring: 1 MiB for the blocks, and
	// maxConstantBytes after them. A descriptor set binds maxConstantBytes of a chunk at the offset of a
	// block, and Vulkan requires that range to end inside the buffer, whatever the shader reads of it.
	ringChunkBytes = 1<<20 + maxConstantBytes
	// maxFreeChunks is the largest number of chunks that the ring keeps for the next use. It destroys
	// each chunk above that when the GPU read it.
	maxFreeChunks = 4
	// maxTextureSlots is the number of texture and sampler slots of one stage.
	maxTextureSlots = 16
	// setBindings is the number of bindings of the descriptor set of one stage: the constants, and a
	// texture and a sampler for each slot.
	setBindings = 1 + 2*maxTextureSlots
	// setsPerPool is the number of descriptor sets of one descriptor pool.
	setsPerPool = 64
	// maxIdlePools is the number of descriptor pools that a submit slot keeps when its command buffer
	// completed. The slot destroys the other ones.
	maxIdlePools = 2
)

// alignUp returns n rounded up to a multiple of align, which is a power of two.
func alignUp(n, align int) int {
	return (n + align - 1) &^ (align - 1)
}

// ringChunk is one host visible uniform buffer of the constant ring. The blocks of the draws fill it
// from the start.
type ringChunk struct {
	// id names the chunk in the key of a descriptor set. No other chunk, view, or sampler of the device
	// has the number.
	id     uint64
	buffer vkBuffer
	al     allocation
	mem    []byte // the mapped bytes of the buffer
	off    int    // the first free byte, a multiple of the alignment of the ring
	// serial is the number of the last command buffer that reads a block of the chunk. The chunk takes
	// a new block at a used offset only after that command buffer completed.
	serial uint64
}

// ringBlock is a block of constants in a chunk.
type ringBlock struct {
	chunk *ringChunk
	off   int // byte offset in the chunk, the dynamic offset of the uniform buffer
	size  int // bytes that the shader reads
	used  int // the first bytes of the block, which hold constants of a draw; the rest is 0
}

// constantRing holds the constants of the draws that the GPU did not run yet. A draw gets a new block
// for the constants of each stage, because the GPU reads a mapped buffer when it runs the draw, not
// when the draw is recorded.
//
// The ring fills one chunk after the other. A full chunk waits until the GPU ran the last command buffer
// that reads it, and then it is free for new blocks. No block is written again before that.
type constantRing struct {
	d     *DeviceVulkan
	align int          // alignment of each block, a power of two
	cur   *ringChunk   // the chunk that takes the next block, or nil
	full  []*ringChunk // chunks without room that a command buffer can still read
	free  []*ringChunk // chunks that no command buffer reads
	// last holds the newest block of each stage: 0 for the vertex stage, 1 for the fragment stage. A
	// draw with the same constants takes it again. It is a block of cur.
	last [2]ringBlock
}

// block returns a block of size bytes with the first bytes of data, and zeros after them, for a command
// buffer with the number serial. Size is 1 to maxConstantBytes. The second result is the number of new
// bytes that the block takes in the ring, which is 0 when the draw before had the same constants of the
// stage.
//
// A block starts at most at 1 MiB, so the maxConstantBytes that a descriptor set binds at the block end
// inside the chunk. The shader reads at most size bytes of them.
func (r *constantRing) block(stage int, data []byte, size int, serial uint64) (ringBlock, int, error) {
	data = data[:min(len(data), size)]
	if last := r.last[stage]; last.chunk != nil && last.size == size && last.used == len(data) &&
		bytes.Equal(last.chunk.mem[last.off:last.off+last.used], data) {
		last.chunk.serial = serial
		return last, 0, nil
	}
	n := alignUp(size, r.align)
	if r.cur == nil || r.cur.off+n > ringChunkBytes-maxConstantBytes {
		if err := r.nextChunk(); err != nil {
			return ringBlock{}, 0, err
		}
	}
	c := r.cur
	b := ringBlock{chunk: c, off: c.off, size: size, used: len(data)}
	// The chunk can hold the constants of an older draw here, so the whole block is written.
	clear(c.mem[c.off+copy(c.mem[c.off:], data) : c.off+n])
	if err := r.d.mem.flush(c.al, c.off, n); err != nil {
		return ringBlock{}, 0, r.d.check(err)
	}
	c.off += n
	c.serial = serial
	r.last[stage] = b
	return b, n, nil
}

// nextChunk makes a free chunk or a new chunk the current one. The chunk before it joins the full ones.
func (r *constantRing) nextChunk() error {
	var next *ringChunk
	if n := len(r.free); n > 0 {
		next, r.free = r.free[n-1], r.free[:n-1]
		next.off = 0
	} else {
		buffer, al, err := r.d.newHostBuffer(ringChunkBytes, vkBufferUsageUniformBufferBit, hostWriteMemory)
		if err != nil {
			return err
		}
		next = &ringChunk{id: r.d.newID(), buffer: buffer, al: al, mem: al.bytes()}
	}
	if r.cur != nil {
		r.full = append(r.full, r.cur)
	}
	r.cur = next
	r.last = [2]ringBlock{}
	return nil
}

// reclaim frees the chunks that the GPU finished with: each command buffer up to the number done
// completed. It keeps at most maxFreeChunks free chunks and destroys the others. The current chunk
// starts again at its first byte when no command buffer reads it.
func (r *constantRing) reclaim(done uint64) {
	kept := r.full[:0]
	for _, c := range r.full {
		switch {
		case c.serial > done:
			kept = append(kept, c)
		case len(r.free) < maxFreeChunks:
			r.free = append(r.free, c)
		default:
			r.d.destroyHostBuffer(c.buffer, c.al)
		}
	}
	clear(r.full[len(kept):])
	r.full = kept
	if r.cur != nil && r.cur.off > 0 && r.cur.serial <= done {
		r.cur.off = 0
		r.last = [2]ringBlock{}
	}
}

// release destroys every chunk. Close of the device calls it after the GPU ran every command buffer.
func (r *constantRing) release() {
	if r.cur != nil {
		r.d.destroyHostBuffer(r.cur.buffer, r.cur.al)
	}
	for _, c := range r.full {
		r.d.destroyHostBuffer(c.buffer, c.al)
	}
	for _, c := range r.free {
		r.d.destroyHostBuffer(c.buffer, c.al)
	}
	*r = constantRing{d: r.d, align: r.align}
}

// setKey names the contents of the descriptor set of one stage: the chunk of the constants, and the
// view and the sampler of each slot. The numbers are those of ringChunk.id, textureVulkan.viewID, and
// samplerState.id, which the device gives once. So a key never names another object later, and the
// constants of a draw change only the dynamic offset of the set, not the set.
type setKey struct {
	stage    uint8 // 0 for the vertex stage, 1 for the fragment stage
	chunk    uint64
	views    [maxTextureSlots]uint64
	samplers [maxTextureSlots]uint64
}

// descriptorPool is a descriptor pool with the number of the sets that it gave.
type descriptorPool struct {
	handle vkDescriptorPool
	sets   int
}

// submitSlot holds what one command buffer needs from its start to its completion: a command pool with
// one command buffer, the descriptor pools of the descriptor sets of its draws, and the fence of its
// submit. A device has one slot for the command buffer that it records and one for each command buffer
// in flight, and it uses a slot again when the GPU ran its command buffer.
type submitSlot struct {
	pool  vkCommandPool
	cb    vkCommandBuffer
	fence vkFence
	// pools are the descriptor pools of the slot. The sets of the command buffer come from the first
	// pool with room, and a new pool joins when no pool has room.
	pools []descriptorPool
	// sets holds each descriptor set of the command buffer under its contents. A draw with contents
	// that an older draw of the command buffer had takes that set again.
	sets map[setKey]vkDescriptorSet
	// serial is the number of the command buffer, and bytes is the number of bytes that the GPU frees
	// when it ran the command buffer, see maxPendingBytes.
	serial uint64
	bytes  int
	busy   bool // the slot holds the current command buffer or one in flight
}

// newSubmitSlot creates the command pool, the command buffer, and the fence of the slot s.
func (d *DeviceVulkan) newSubmitSlot(s *submitSlot) error {
	pool, err := d.dev.createCommandPool(0)
	if err != nil {
		return err
	}
	// A field takes its object only after the function that creates it succeeded: destroySubmitSlot
	// takes a field that is not 0 as an object of the slot.
	s.pool = pool
	buffers := []vkCommandBuffer{0}
	if err := d.dev.allocateCommandBuffers(s.pool, buffers); err != nil {
		return err
	}
	s.cb = buffers[0]
	fence, err := d.dev.createFence(false)
	if err != nil {
		return err
	}
	s.fence = fence
	s.sets = map[setKey]vkDescriptorSet{}
	return nil
}

// destroySubmitSlot destroys the objects of the slot. The GPU ran its command buffer.
func (d *DeviceVulkan) destroySubmitSlot(s *submitSlot) {
	for _, p := range s.pools {
		d.dev.destroyDescriptorPool(p.handle)
	}
	if s.fence != 0 {
		d.dev.destroyFence(s.fence)
	}
	if s.pool != 0 {
		// The command pool frees its command buffer.
		d.dev.destroyCommandPool(s.pool)
	}
	*s = submitSlot{}
}

// recycle makes the slot ready for the next command buffer: it forgets the descriptor sets, resets the
// descriptor pools that gave sets, and destroys the pools above maxIdlePools. The GPU ran the command
// buffer of the slot, or the device never submitted it.
func (d *DeviceVulkan) recycle(s *submitSlot) {
	clear(s.sets)
	for i := range s.pools {
		p := &s.pools[i]
		if i >= maxIdlePools {
			d.dev.destroyDescriptorPool(p.handle)
			continue
		}
		if p.sets != 0 {
			// vkResetDescriptorPool has no error in Vulkan 1.3.
			_ = d.dev.resetDescriptorPool(p.handle)
			p.sets = 0
		}
	}
	if len(s.pools) > maxIdlePools {
		clear(s.pools[maxIdlePools:])
		s.pools = s.pools[:maxIdlePools]
	}
	s.serial, s.bytes, s.busy = 0, 0, false
}

// createSetLayouts creates the descriptor set layout of each stage and the pipeline layout of both.
// Set 0 belongs to the vertex stage and set 1 to the fragment stage. Each one has the constants at the
// binding 0 as a uniform buffer with a dynamic offset, the texture of the slot u at the binding 1+2u,
// and the sampler of the slot u at the binding 2+2u.
func (d *DeviceVulkan) createSetLayouts() error {
	for stage, flags := range []uint32{vkShaderStageVertexBit, vkShaderStageFragmentBit} {
		bindings := make([]vkDescriptorSetLayoutBinding, 0, setBindings)
		bindings = append(bindings, vkDescriptorSetLayoutBinding{
			binding: 0, descriptorType: vkDescriptorTypeUniformBufferDynamic, descriptorCount: 1, stageFlags: flags,
		})
		for u := range uint32(maxTextureSlots) {
			bindings = append(bindings,
				vkDescriptorSetLayoutBinding{binding: 1 + 2*u, descriptorType: vkDescriptorTypeSampledImage, descriptorCount: 1, stageFlags: flags},
				vkDescriptorSetLayoutBinding{binding: 2 + 2*u, descriptorType: vkDescriptorTypeSampler, descriptorCount: 1, stageFlags: flags})
		}
		layout, err := d.dev.createDescriptorSetLayout(&vkDescriptorSetLayoutCreateInfo{
			sType:        vkStructureTypeDescriptorSetLayoutCreateInfo,
			bindingCount: uint32(len(bindings)),
			pBindings:    slicePointer(bindings),
		})
		if err != nil {
			return err
		}
		d.setLayouts[stage] = layout
	}
	layouts := d.setLayouts[:]
	layout, err := d.dev.createPipelineLayout(&vkPipelineLayoutCreateInfo{
		sType:          vkStructureTypePipelineLayoutCreateInfo,
		setLayoutCount: uint32(len(layouts)),
		pSetLayouts:    slicePointer(layouts),
	})
	if err != nil {
		return err
	}
	d.layout = layout
	return nil
}

// setScratch holds the structures of one vkAllocateDescriptorSets and one vkUpdateDescriptorSets. The
// device keeps one, so a new descriptor set allocates no memory of Go.
type setScratch struct {
	layout [1]vkDescriptorSetLayout
	set    [1]vkDescriptorSet
	buffer vkDescriptorBufferInfo
	images [2 * maxTextureSlots]vkDescriptorImageInfo
	writes [setBindings]vkWriteDescriptorSet
}

// newDescriptorPool adds a descriptor pool with room for setsPerPool sets of a stage to the slot.
func (d *DeviceVulkan) newDescriptorPool(s *submitSlot) error {
	sizes := []vkDescriptorPoolSize{
		{type_: vkDescriptorTypeUniformBufferDynamic, descriptorCount: setsPerPool},
		{type_: vkDescriptorTypeSampledImage, descriptorCount: setsPerPool * maxTextureSlots},
		{type_: vkDescriptorTypeSampler, descriptorCount: setsPerPool * maxTextureSlots},
	}
	handle, err := d.dev.createDescriptorPool(&vkDescriptorPoolCreateInfo{
		sType:         vkStructureTypeDescriptorPoolCreateInfo,
		maxSets:       setsPerPool,
		poolSizeCount: uint32(len(sizes)),
		pPoolSizes:    slicePointer(sizes),
	})
	if err != nil {
		return err
	}
	s.pools = append(s.pools, descriptorPool{handle: handle})
	return nil
}

// allocateSet returns a new descriptor set of the stage from the pools of the slot. The device counts
// the sets of each pool and takes the next pool at setsPerPool, so no call asks a full pool. A driver
// can still refuse a set of a pool with fewer sets, and then the pool counts as full.
func (d *DeviceVulkan) allocateSet(s *submitSlot, stage int) (vkDescriptorSet, error) {
	sc := &d.sets
	sc.layout[0] = d.setLayouts[stage]
	for i := 0; ; i++ {
		if i == len(s.pools) {
			if err := d.newDescriptorPool(s); err != nil {
				return 0, d.check(err)
			}
		}
		p := &s.pools[i]
		if p.sets >= setsPerPool {
			continue
		}
		err := d.dev.allocateDescriptorSets(p.handle, sc.layout[:], sc.set[:])
		if err == nil {
			p.sets++
			return sc.set[0], nil
		}
		if !errors.Is(err, errOutOfPoolMemory) && !errors.Is(err, errFragmentedPool) {
			return 0, d.check(err)
		}
		if p.sets == 0 {
			// A new pool has no room for one set, so the next pool would have none either.
			return 0, err
		}
		p.sets = setsPerPool
	}
}

// stageSet returns the descriptor set of the current command buffer with the contents of key. It
// makes the set when no draw of the command buffer had the contents: the uniform buffer is
// maxConstantBytes of buffer from the dynamic offset of a draw, and the slot u has views[u] and
// samplers[u].
func (d *DeviceVulkan) stageSet(key *setKey, buffer vkBuffer, views *[maxTextureSlots]vkImageView, samplers *[maxTextureSlots]vkSampler) (vkDescriptorSet, error) {
	s := d.cur
	if set, ok := s.sets[*key]; ok {
		return set, nil
	}
	set, err := d.allocateSet(s, int(key.stage))
	if err != nil {
		return 0, err
	}
	sc := &d.sets
	sc.buffer = vkDescriptorBufferInfo{buffer: buffer, range_: maxConstantBytes}
	sc.writes[0] = vkWriteDescriptorSet{
		sType:           vkStructureTypeWriteDescriptorSet,
		dstSet:          set,
		descriptorCount: 1,
		descriptorType:  vkDescriptorTypeUniformBufferDynamic,
		pBufferInfo:     unsafe.Pointer(&sc.buffer),
	}
	for u := range maxTextureSlots {
		image, sampler := &sc.images[2*u], &sc.images[2*u+1]
		*image = vkDescriptorImageInfo{imageView: views[u], imageLayout: vkImageLayoutShaderReadOnlyOptimal}
		*sampler = vkDescriptorImageInfo{sampler: samplers[u]}
		sc.writes[1+2*u] = vkWriteDescriptorSet{
			sType:           vkStructureTypeWriteDescriptorSet,
			dstSet:          set,
			dstBinding:      uint32(1 + 2*u),
			descriptorCount: 1,
			descriptorType:  vkDescriptorTypeSampledImage,
			pImageInfo:      unsafe.Pointer(image),
		}
		sc.writes[2+2*u] = vkWriteDescriptorSet{
			sType:           vkStructureTypeWriteDescriptorSet,
			dstSet:          set,
			dstBinding:      uint32(2 + 2*u),
			descriptorCount: 1,
			descriptorType:  vkDescriptorTypeSampler,
			pImageInfo:      unsafe.Pointer(sampler),
		}
	}
	d.dev.updateDescriptorSets(sc.writes[:])
	s.sets[*key] = set
	return set, nil
}
