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

import "unsafe"

// imageUse is one way in which a command uses an image: the layout that the command needs, the pipeline
// stages and the access types of the use, and whether the use writes the image.
type imageUse struct {
	layout uint32 // a vkImageLayout value
	stage  uint64 // vkPipelineStage2 bits
	access uint64 // vkAccess2 bits
	write  bool
}

// The uses of the images of a device. Each layout belongs to one use.
var (
	// useColorTarget is the color attachment of a rendering. The load of the attachment, a blend, and the
	// store are in the one stage of the color output.
	useColorTarget = imageUse{
		layout: vkImageLayoutColorAttachmentOptimal,
		stage:  vkPipelineStage2ColorAttachmentOutputBit,
		access: vkAccess2ColorAttachmentReadBit | vkAccess2ColorAttachmentWriteBit,
		write:  true,
	}
	// useDepthTarget is the depth and stencil attachment of a rendering. The load is in the early tests
	// and the store in the late ones.
	useDepthTarget = imageUse{
		layout: vkImageLayoutDepthStencilAttachmentOptimal,
		stage:  vkPipelineStage2EarlyFragmentTestsBit | vkPipelineStage2LateFragmentTestsBit,
		access: vkAccess2DepthStencilAttachmentReadBit | vkAccess2DepthStencilAttachmentWriteBit,
		write:  true,
	}
	// useSampled is a texture that the shaders of a draw read. A set of the vertex stage and a set of the
	// fragment stage can hold the same texture, so the use always names both stages.
	useSampled = imageUse{
		layout: vkImageLayoutShaderReadOnlyOptimal,
		stage:  vkPipelineStage2VertexShaderBit | vkPipelineStage2FragmentShaderBit,
		access: vkAccess2ShaderSampledReadBit,
	}
	// useTransferSrc is the source of a copy.
	useTransferSrc = imageUse{
		layout: vkImageLayoutTransferSrcOptimal,
		stage:  vkPipelineStage2AllTransferBit,
		access: vkAccess2TransferReadBit,
	}
	// useTransferDst is the destination of a copy or of a clear command.
	useTransferDst = imageUse{
		layout: vkImageLayoutTransferDstOptimal,
		stage:  vkPipelineStage2AllTransferBit,
		access: vkAccess2TransferWriteBit,
		write:  true,
	}
)

// imageState is what the commands of a device did with an image so far. It is the state at the end of
// the commands that the device recorded, which is the state at the start of the next command, because
// the queue runs the command buffers in the order of their submits.
type imageState struct {
	initialized bool   // false for a new image, whose layout is vkImageLayoutUndefined
	layout      uint32 // the layout after the last barrier
	// The stages and the access types of the last write, and of each read after it. A barrier of the next
	// use names all of them as its source, so the use runs after them.
	writeStage, writeAccess uint64
	readStage, readAccess   uint64
}

// needs reports whether the use u needs a barrier before it. A write needs one each time, also in the
// layout that the image has: a second rendering loads what the first one stored, and a second copy must
// not run before the first one. A read needs one for another layout, and for stages or access types that
// no barrier after the last write named.
func (s *imageState) needs(u imageUse) bool {
	if !s.initialized || u.write || s.layout != u.layout {
		return true
	}
	return u.stage&^s.readStage != 0 || u.access&^s.readAccess != 0
}

// transition fills the barrier b for the use u of the image and stores the use in the state. It returns
// false, and leaves b alone, when the use needs no barrier. The caller sets the image and the aspects of
// the barrier.
//
// The source of the barrier is the last write and each read after it. That is more than a read after a
// read needs, and it is what a change of the layout needs: Vulkan writes the image when it changes the
// layout. A later barrier that names a stage of this one as its source runs after this one, so the
// chain of the barriers orders each use of the image.
func (s *imageState) transition(u imageUse, b *vkImageMemoryBarrier2) bool {
	if !s.needs(u) {
		return false
	}
	*b = vkImageMemoryBarrier2{
		sType:               vkStructureTypeImageMemoryBarrier2,
		srcStageMask:        s.writeStage | s.readStage,
		srcAccessMask:       s.writeAccess | s.readAccess,
		dstStageMask:        u.stage,
		dstAccessMask:       u.access,
		oldLayout:           s.layout,
		newLayout:           u.layout,
		srcQueueFamilyIndex: vkQueueFamilyIgnored,
		dstQueueFamilyIndex: vkQueueFamilyIgnored,
	}
	if !s.initialized {
		// A new image has no texels to keep and nothing to wait for.
		b.oldLayout, b.srcStageMask, b.srcAccessMask = vkImageLayoutUndefined, vkPipelineStage2None, vkAccess2None
	}
	switch {
	case u.write:
		s.writeStage, s.writeAccess, s.readStage, s.readAccess = u.stage, u.access, 0, 0
	case s.layout != u.layout || !s.initialized:
		// The change of the layout ordered each older read, so only the new read counts from here on.
		s.readStage, s.readAccess = u.stage, u.access
	default:
		s.readStage, s.readAccess = s.readStage|u.stage, s.readAccess|u.access
	}
	s.initialized, s.layout = true, u.layout
	return true
}

// barrierScratch holds the structures of one vkCmdPipelineBarrier2. The device keeps one, so a barrier
// allocates nothing: the structures are in the memory of the device, which is on the heap.
type barrierScratch struct {
	info   vkDependencyInfo
	image  vkImageMemoryBarrier2
	buffer vkBufferMemoryBarrier2
}

// transition records the barrier that the use u of the texture needs, if it needs one. A barrier is not
// a command of a rendering, so the caller ended the open rendering before. The barrier of a depth and
// stencil image names both aspects: the two have one layout on a device without
// separateDepthStencilLayouts.
func (d *DeviceVulkan) transition(t *textureVulkan, u imageUse) {
	s := &d.scratch
	if !t.state.transition(u, &s.image) {
		return
	}
	if d.pass.open {
		panic("vulkan: a barrier inside a rendering")
	}
	// The command buffer names the image from here on, also when the command of the caller fails.
	t.used = d.serial
	s.image.image = t.image
	s.image.subresourceRange = vkImageSubresourceRange{aspectMask: t.aspects(), levelCount: 1, layerCount: 1}
	s.info = vkDependencyInfo{
		sType:                   vkStructureTypeDependencyInfo,
		imageMemoryBarrierCount: 1,
		pImageMemoryBarriers:    unsafe.Pointer(&s.image),
	}
	d.dev.cmdPipelineBarrier2(d.cb, &s.info)
	s.info = vkDependencyInfo{}
}

// hostReadBarrier records the barrier between a copy into a staging buffer and the read of the host. The
// host reads after the fence of the command buffer, and the barrier tells Vulkan that the write of the
// copy is complete and visible then.
func (d *DeviceVulkan) hostReadBarrier(buffer vkBuffer, size int) {
	s := &d.scratch
	s.buffer = vkBufferMemoryBarrier2{
		sType:               vkStructureTypeBufferMemoryBarrier2,
		srcStageMask:        vkPipelineStage2AllTransferBit,
		srcAccessMask:       vkAccess2TransferWriteBit,
		dstStageMask:        vkPipelineStage2HostBit,
		dstAccessMask:       vkAccess2HostReadBit,
		srcQueueFamilyIndex: vkQueueFamilyIgnored,
		dstQueueFamilyIndex: vkQueueFamilyIgnored,
		buffer:              buffer,
		size:                vkDeviceSize(size),
	}
	s.info = vkDependencyInfo{
		sType:                    vkStructureTypeDependencyInfo,
		bufferMemoryBarrierCount: 1,
		pBufferMemoryBarriers:    unsafe.Pointer(&s.buffer),
	}
	d.dev.cmdPipelineBarrier2(d.cb, &s.info)
	s.info = vkDependencyInfo{}
}
