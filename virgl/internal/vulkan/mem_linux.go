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
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Sizes of the memory pools.
const (
	// memMinChunkBytes is the size of the first block of a pool. Each next block of the pool has twice the
	// size of the one before, up to memMaxChunkBytes.
	memMinChunkBytes = 4 << 20
	// memMaxChunkBytes is the largest block of a pool, and the largest resource that takes a part of a
	// block. A larger resource gets an allocation of its own.
	memMaxChunkBytes = 64 << 20
	// memChunkAlign is the multiple of the size of a block that holds one large resource.
	memChunkAlign = 64 << 10
)

// memKind is what the blocks of a pool hold. A pool never holds buffers and images together, so no
// buffer is next to an image in one VkDeviceMemory and bufferImageGranularity needs no padding.
type memKind uint8

const (
	// memBuffers are buffers in memory that the host maps.
	memBuffers memKind = iota
	// memImages are images with the optimal tiling. The host does not map their memory.
	memImages
)

// Property sets of the memory of a buffer, the one that the allocator tries first at the start. A buffer
// that the host writes takes hostWriteMemory, and a staging buffer that the host reads takes
// hostReadMemory: a read of memory that the host does not cache is slow on a GPU.
var (
	hostWriteMemory = []uint32{
		vkMemoryPropertyHostVisibleBit | vkMemoryPropertyHostCoherentBit,
		vkMemoryPropertyHostVisibleBit,
	}
	hostReadMemory = []uint32{
		vkMemoryPropertyHostVisibleBit | vkMemoryPropertyHostCoherentBit | vkMemoryPropertyHostCachedBit,
		vkMemoryPropertyHostVisibleBit | vkMemoryPropertyHostCachedBit,
		vkMemoryPropertyHostVisibleBit | vkMemoryPropertyHostCoherentBit,
		vkMemoryPropertyHostVisibleBit,
	}
	imageMemory = []uint32{vkMemoryPropertyDeviceLocalBit, 0}
)

// memSpan is a free range of a block.
type memSpan struct {
	off, size vkDeviceSize
}

// memBlock is one VkDeviceMemory. A block of a pool holds the parts of several resources, and a
// dedicated block holds one resource.
type memBlock struct {
	memory    vkDeviceMemory
	size      vkDeviceSize
	typ       uint32 // index of the memory type
	kind      memKind
	dedicated bool
	coherent  bool           // the memory type has the host coherent property
	mapped    unsafe.Pointer // address of the first byte in the host; nil for memImages
	free      []memSpan      // the free ranges in the order of their offsets; no two of them touch
	live      int            // allocations of the block
}

// allocation is a range of a memory block that one resource owns. The zero value is no allocation.
type allocation struct {
	block     *memBlock
	off, size vkDeviceSize
}

// bytes returns the mapped bytes of the allocation. The memory is not memory of Go, and it is valid
// until the allocator frees the allocation. It returns nil for memory that the host does not map.
func (a allocation) bytes() []byte {
	if a.block == nil || a.block.mapped == nil {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Add(a.block.mapped, uintptr(a.off))), int(a.size))
}

// poolKey names one pool: a memory type and what its blocks hold.
type poolKey struct {
	typ  uint32
	kind memKind
}

// allocator gives the buffers and the images of one device their memory. It takes blocks of memory from
// Vulkan and gives parts of them to the resources, because a driver has a limit on the number of its
// allocations, and one allocation for each small resource would reach it.
//
// Each memory type has a pool of blocks for buffers and another one for images. A resource that the
// driver requires an allocation of its own for, or one above memMaxChunkBytes, gets a dedicated block.
// Only the goroutine of the device uses the allocator.
type allocator struct {
	dev   *device
	limit int          // maxMemoryAllocationCount of the device
	atom  vkDeviceSize // nonCoherentAtomSize, a power of two
	count int          // blocks that exist, of each pool and dedicated
	pools map[poolKey][]*memBlock

	// refuse returns an error for an allocation that a test makes fail. Only a test sets it.
	refuse func(size vkDeviceSize) error
}

// newAllocator returns the allocator of a device.
func newAllocator(dev *device) *allocator {
	limits := &dev.info.properties.limits
	return &allocator{
		dev:   dev,
		limit: int(min(limits.maxMemoryAllocationCount, 1<<30)),
		atom:  max(limits.nonCoherentAtomSize, 1),
		pools: map[poolKey][]*memBlock{},
	}
}

// alignSize returns n rounded up to a multiple of align, which is a power of two.
func alignSize(n, align vkDeviceSize) vkDeviceSize {
	return (n + align - 1) &^ (align - 1)
}

// memoryRequirements returns the memory requirements of a buffer or of an image: exactly one of the two
// handles is not 0. requires tells that the driver requires an allocation of its own for the resource.
// The method of vk_linux.go also reports an allocation that the driver only prefers, and a device with
// many small resources must not follow that wish.
func (d *device) memoryRequirements(buffer vkBuffer, image vkImage) (requirements vkMemoryRequirements, requires bool) {
	ded := &vkMemoryDedicatedRequirements{sType: vkStructureTypeMemoryDedicatedRequirements}
	out := &vkMemoryRequirements2{sType: vkStructureTypeMemoryRequirements2, pNext: unsafe.Pointer(ded)}
	if buffer != 0 {
		info := &vkBufferMemoryRequirementsInfo2{sType: vkStructureTypeBufferMemoryRequirementsInfo2, buffer: buffer}
		purego.SyscallN(d.fn.getBufferMemoryRequirements2, uintptr(d.handle), uintptr(unsafe.Pointer(info)), uintptr(unsafe.Pointer(out)))
		runtime.KeepAlive(info)
	} else {
		info := &vkImageMemoryRequirementsInfo2{sType: vkStructureTypeImageMemoryRequirementsInfo2, image: image}
		purego.SyscallN(d.fn.getImageMemoryRequirements2, uintptr(d.handle), uintptr(unsafe.Pointer(info)), uintptr(unsafe.Pointer(out)))
		runtime.KeepAlive(info)
	}
	runtime.KeepAlive(out)
	return out.memoryRequirements, ded.requiresDedicatedAllocation != vkFalse
}

// memoryTypeOf returns the index of the first memory type that typeBits allows and that has each
// property of the first element of wanted that some type has.
func (a *allocator) memoryTypeOf(typeBits uint32, wanted []uint32) (uint32, bool) {
	for _, props := range wanted {
		if typ, ok := a.dev.info.memoryType(typeBits, props); ok {
			return typ, true
		}
	}
	return 0, false
}

// allocBuffer binds memory to a new buffer. wanted lists the property sets of the memory, the best one
// first, and each one has the host visible property.
func (a *allocator) allocBuffer(buffer vkBuffer, wanted []uint32) (allocation, error) {
	req, requires := a.dev.memoryRequirements(buffer, 0)
	al, err := a.alloc(req, memBuffers, wanted, requires, buffer, 0)
	if err != nil {
		return allocation{}, err
	}
	if err := a.dev.bindBufferMemory(buffer, al.block.memory, al.off); err != nil {
		a.free(al)
		return allocation{}, err
	}
	return al, nil
}

// allocImage binds memory to a new image with the optimal tiling.
func (a *allocator) allocImage(image vkImage) (allocation, error) {
	req, requires := a.dev.memoryRequirements(0, image)
	al, err := a.alloc(req, memImages, imageMemory, requires, 0, image)
	if err != nil {
		return allocation{}, err
	}
	if err := a.dev.bindImageMemory(image, al.block.memory, al.off); err != nil {
		a.free(al)
		return allocation{}, err
	}
	return al, nil
}

// alloc returns a range of memory for the requirements. It takes the range from a block of the pool of
// the memory type and the kind, and it makes a new block when no block of the pool has room. With
// dedicated, or for a range above memMaxChunkBytes, the range is a block of its own, which names the
// buffer or the image that it is for.
func (a *allocator) alloc(req vkMemoryRequirements, kind memKind, wanted []uint32, dedicated bool, buffer vkBuffer, image vkImage) (allocation, error) {
	if req.size == 0 {
		return allocation{}, errors.New("vulkan: the driver asks for no memory for a resource")
	}
	if a.refuse != nil {
		if err := a.refuse(req.size); err != nil {
			return allocation{}, err
		}
	}
	typ, ok := a.memoryTypeOf(req.memoryTypeBits, wanted)
	if !ok {
		return allocation{}, fmt.Errorf("vulkan: no memory type of the device %q fits the memory types %#x of a resource", a.dev.info.name, req.memoryTypeBits)
	}
	coherent := a.dev.info.memory.memoryTypes[typ].propertyFlags&vkMemoryPropertyHostCoherentBit != 0
	size, align := req.size, max(req.alignment, 1)
	if align&(align-1) != 0 {
		return allocation{}, fmt.Errorf("vulkan: the alignment %d of a resource is not a power of two", align)
	}
	if kind == memBuffers && !coherent {
		// A flush and an invalidate take ranges of whole atoms, so the range of a resource is one.
		align = max(align, a.atom)
		size = alignSize(size, a.atom)
	}
	if dedicated || size > memMaxChunkBytes {
		b, err := a.newBlock(size, typ, kind, coherent, true, buffer, image)
		if err != nil {
			return allocation{}, err
		}
		b.free, b.live = nil, 1
		return allocation{block: b, size: size}, nil
	}
	key := poolKey{typ: typ, kind: kind}
	for _, b := range a.pools[key] {
		if al, ok := b.take(size, align); ok {
			return al, nil
		}
	}
	chunk := min(vkDeviceSize(memMaxChunkBytes), vkDeviceSize(memMinChunkBytes)<<min(len(a.pools[key]), 4))
	chunk = max(chunk, alignSize(size, memChunkAlign))
	b, err := a.newBlock(chunk, typ, kind, coherent, false, 0, 0)
	if err != nil {
		return allocation{}, err
	}
	a.pools[key] = append(a.pools[key], b)
	al, ok := b.take(size, align)
	if !ok {
		// A new block starts at the offset 0 and holds the size, so this is an error of the allocator.
		panic("vulkan: a new memory block has no room for its first resource")
	}
	return al, nil
}

// newBlock allocates one VkDeviceMemory of size bytes of the memory type, and maps it for memBuffers. It
// refuses a block past the limit of the driver on the number of allocations.
func (a *allocator) newBlock(size vkDeviceSize, typ uint32, kind memKind, coherent, dedicated bool, buffer vkBuffer, image vkImage) (*memBlock, error) {
	if a.count >= a.limit {
		return nil, fmt.Errorf("vulkan: the device has %d memory allocations, which is the limit of the driver", a.count)
	}
	info := &vkMemoryAllocateInfo{sType: vkStructureTypeMemoryAllocateInfo, allocationSize: size, memoryTypeIndex: typ}
	if dedicated && (buffer != 0 || image != 0) {
		info.pNext = unsafe.Pointer(&vkMemoryDedicatedAllocateInfo{
			sType: vkStructureTypeMemoryDedicatedAllocateInfo, image: image, buffer: buffer,
		})
	}
	memory, err := a.dev.allocateMemory(info)
	if err != nil {
		return nil, err
	}
	b := &memBlock{memory: memory, size: size, typ: typ, kind: kind, dedicated: dedicated, coherent: coherent,
		free: []memSpan{{size: size}}}
	if kind == memBuffers {
		// The block stays mapped until it is free. Vulkan lets the host keep a mapping while the device
		// uses the memory.
		if b.mapped, err = a.dev.mapMemory(memory, 0, size); err != nil {
			a.dev.freeMemory(memory)
			return nil, err
		}
	}
	a.count++
	return b, nil
}

// take returns the first free range of the block that holds size bytes at a multiple of align.
func (b *memBlock) take(size, align vkDeviceSize) (allocation, bool) {
	for i, s := range b.free {
		off := alignSize(s.off, align)
		if off < s.off || off-s.off > s.size || s.size-(off-s.off) < size {
			continue
		}
		// The range leaves a free part before it, after it, both, or none.
		before := memSpan{off: s.off, size: off - s.off}
		after := memSpan{off: off + size, size: s.off + s.size - (off + size)}
		switch {
		case before.size != 0 && after.size != 0:
			b.free = append(b.free, memSpan{})
			copy(b.free[i+2:], b.free[i+1:])
			b.free[i], b.free[i+1] = before, after
		case before.size != 0:
			b.free[i] = before
		case after.size != 0:
			b.free[i] = after
		default:
			b.free = append(b.free[:i], b.free[i+1:]...)
		}
		b.live++
		return allocation{block: b, off: off, size: size}, true
	}
	return allocation{}, false
}

// give puts the range of an allocation of the block back into the free ranges and joins it with the
// free ranges that touch it.
func (b *memBlock) give(al allocation) {
	i := 0
	for i < len(b.free) && b.free[i].off < al.off {
		i++
	}
	span := memSpan{off: al.off, size: al.size}
	joinsBefore := i > 0 && b.free[i-1].off+b.free[i-1].size == span.off
	joinsAfter := i < len(b.free) && span.off+span.size == b.free[i].off
	switch {
	case joinsBefore && joinsAfter:
		b.free[i-1].size += span.size + b.free[i].size
		b.free = append(b.free[:i], b.free[i+1:]...)
	case joinsBefore:
		b.free[i-1].size += span.size
	case joinsAfter:
		b.free[i].off, b.free[i].size = span.off, b.free[i].size+span.size
	default:
		b.free = append(b.free, memSpan{})
		copy(b.free[i+1:], b.free[i:])
		b.free[i] = span
	}
	b.live--
}

// free gives the range of an allocation back. The caller destroyed the buffer or the image of the range
// before. A dedicated block goes back to Vulkan, and so does a block of a pool that has no allocation
// left, unless it is the only block of its pool: the next resource then needs no new block.
func (a *allocator) free(al allocation) {
	b := al.block
	if b == nil {
		return
	}
	if b.dedicated {
		a.release(b)
		return
	}
	b.give(al)
	if b.live != 0 {
		return
	}
	key := poolKey{typ: b.typ, kind: b.kind}
	blocks := a.pools[key]
	if len(blocks) == 1 {
		return
	}
	for i, other := range blocks {
		if other == b {
			a.pools[key] = append(blocks[:i], blocks[i+1:]...)
			break
		}
	}
	a.release(b)
}

// release frees the memory of a block. vkFreeMemory also unmaps it.
func (a *allocator) release(b *memBlock) {
	a.dev.freeMemory(b.memory)
	b.memory, b.mapped = 0, nil
	a.count--
}

// destroy frees each block of each pool. The caller destroyed each resource before.
func (a *allocator) destroy() {
	for key, blocks := range a.pools {
		for _, b := range blocks {
			a.release(b)
		}
		delete(a.pools, key)
	}
}

// atomRange returns the range of whole atoms around n bytes at the offset off of an allocation. The
// range of an allocation of memory that is not coherent starts and ends at an atom.
func (a *allocator) atomRange(al allocation, off, n int) vkMappedMemoryRange {
	start := (al.off + vkDeviceSize(off)) &^ (a.atom - 1)
	end := min(alignSize(al.off+vkDeviceSize(off)+vkDeviceSize(n), a.atom), al.block.size)
	return vkMappedMemoryRange{sType: vkStructureTypeMappedMemoryRange, memory: al.block.memory, offset: start, size: end - start}
}

// flush makes n bytes that the host wrote at the offset off of an allocation visible to the device.
// Coherent memory needs no flush.
func (a *allocator) flush(al allocation, off, n int) error {
	if al.block == nil || al.block.coherent || n == 0 {
		return nil
	}
	return a.dev.flushMappedMemoryRanges([]vkMappedMemoryRange{a.atomRange(al, off, n)})
}

// invalidate makes n bytes that the device wrote at the offset off of an allocation visible to the host.
// Coherent memory needs no invalidate.
func (a *allocator) invalidate(al allocation, off, n int) error {
	if al.block == nil || al.block.coherent || n == 0 {
		return nil
	}
	return a.dev.invalidateMappedMemoryRanges([]vkMappedMemoryRange{a.atomRange(al, off, n)})
}
