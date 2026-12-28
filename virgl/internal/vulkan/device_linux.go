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
	"math"
	"os"
	"slices"
	"strings"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// Limits of the commands that the device holds before the GPU runs them.
const (
	// maxEncoderDraws is the largest number of draws of one rendering. The next draw starts a new one.
	maxEncoderDraws = 256
	// maxCommandEncoders is the largest number of renderings of one command buffer. The device submits
	// the command buffer before it starts one more.
	maxCommandEncoders = 16
	// maxCommandDraws is the largest number of draws of one command buffer. The device submits the
	// command buffer after that draw.
	maxCommandDraws = 1024
	// maxCommandBlits is the largest number of copy commands of one command buffer. The device submits
	// the command buffer after that copy, so consecutive copies do not collect without a bound.
	maxCommandBlits = 1024
	// maxPendingBytes is the number of bytes of closed resources, of replaced buffers, of staging
	// buffers, and of constants at which the device submits the command buffer. The device frees that
	// memory when the GPU ran the command buffer.
	maxPendingBytes = 64 << 20
	// maxInflight is the largest number of submitted command buffers that the GPU did not run yet. A
	// submit past it waits for the oldest one, so the GPU memory of the commands has a bound.
	maxInflight = 3
	// maxTotalPendingBytes is the bound on the bytes that wait for the current command buffer and for
	// the command buffers in flight together.
	maxTotalPendingBytes = maxPendingBytes * (maxInflight + 1)
)

// Environment variables of the device.
const (
	// envDevice is "cpu" to open a device that runs on the CPU, such as lavapipe.
	envDevice = "GGFX_VIRGL_VULKAN"
	// envDeviceValidation is "1" to open the device with VK_LAYER_KHRONOS_validation and its
	// synchronization validation.
	envDeviceValidation = "GGFX_VIRGL_VULKAN_VALIDATION"
)

var _ gpu3d.Device = (*DeviceVulkan)(nil)

// DeviceVulkanOptions selects the device that NewDeviceVulkan opens.
type DeviceVulkanOptions struct {
	// Software opens a device that runs on the CPU, such as lavapipe, and no other one. The environment
	// variable GGFX_VIRGL_VULKAN=cpu does the same.
	Software bool
	// Validation enables VK_LAYER_KHRONOS_validation with its synchronization validation. NewDeviceVulkan
	// fails when the layer is not installed. The environment variable GGFX_VIRGL_VULKAN_VALIDATION=1 does
	// the same.
	Validation bool
}

// DeviceVulkan is a Vulkan 1.3 device with one queue. It implements gpu3d.Device. Only one goroutine
// may use a DeviceVulkan and its resources.
//
// # Commands
//
// The device records each call into the current command buffer and submits that command buffer later:
// when a texture is read, when the device closes, and at the limits of this file. The queue runs the
// command buffers in the order of their submits, so the result of a read is the result of every call
// before it.
//
// Consecutive draws with one target and one depth target share one rendering. A rendering ends when
// the next call cannot join it: a draw with another target, a draw with a texture that needs a barrier,
// an update, a copy, or a read of a texture, a clear of one of its targets, or one of the limits.
//
// # Ownership
//
// The device owns each Vulkan object that it creates, also the objects of its buffers, textures, and
// pipelines. Vulkan does not keep an object alive that a command buffer uses, so a Close of a resource
// that a command buffer in flight uses puts the objects into a queue, and the device destroys them when
// the fence of that command buffer is signaled. The device counts the memory of such objects, see
// maxPendingBytes. Close of the device destroys the objects of each resource that is still open.
type DeviceVulkan struct {
	inst *instance
	dev  *device
	mem  *allocator
	name string
	open bool
	// lost is the first error that lost the device. Every later call returns it, and Lost does.
	lost error

	// depthFormat is the format of each texture of gpu3d.FormatD24S8, and depthLinear tells that a
	// sampler can filter it.
	depthFormat vkFormat
	depthLinear bool

	// slots are the submit slots: one for the current command buffer and one for each in flight.
	slots [maxInflight + 1]submitSlot
	// cur is the slot of the current command buffer and cb is that command buffer. They are nil and 0
	// when no command waits for a submit.
	cur *submitSlot
	cb  vkCommandBuffer
	// serial is the number of cb, or of the next command buffer when cb is 0. The first one has the
	// number 1, so 0 is no command buffer.
	serial uint64
	// done is the number of the newest command buffer that completed. The queue runs the command
	// buffers in order, so each one up to done completed.
	done uint64
	// inflight holds the slots of the submitted command buffers that are not known to be complete, the
	// oldest first.
	inflight []*submitSlot
	// pass is the open rendering, and bound is the state that the commands of cb have set.
	pass  renderPass
	bound boundState
	// encoders, draws, and blits count the renderings, the draws, and the copy commands of cb.
	encoders, draws, blits int
	// pendingBytes counts the bytes that the device frees when the GPU ran cb, see maxPendingBytes.
	// inflightBytes counts the bytes that the command buffers in flight still hold.
	pendingBytes  int
	inflightBytes int
	// retired is the queue of the objects that a command buffer can still use.
	retired []retiredObject

	// ids is the last number that newID gave.
	ids  uint64
	ring constantRing
	// zero is a buffer of maxConstantBytes zeros, and zeroID names it in the key of a descriptor set. A
	// stage without constants reads it, and so does a vertex buffer slot whose buffer ends before its
	// first element.
	zero      vkBuffer
	zeroAlloc allocation
	zeroID    uint64
	// blank is a texture of one transparent black texel, and blankSampler reads it. A slot that a draw
	// leaves empty gets them, so a read of the slot is (0, 0, 0, 0) and not undefined.
	blank        *textureVulkan
	blankSampler *samplerState

	// setLayouts are the descriptor set layouts of the vertex stage and of the fragment stage, and
	// layout is the pipeline layout of each pipeline.
	setLayouts [2]vkDescriptorSetLayout
	layout     vkPipelineLayout
	// pipelineCache is the VkPipelineCache of each pipeline of the device.
	pipelineCache vkPipelineCache
	failures      failureRecord
	// samplers caches the sampler states by value. It holds at most maxStateCache states.
	// retiredSamplers counts the samplers in the queue of retired objects.
	samplers        map[samplerKey]*samplerState
	retiredSamplers int
	// copyPipelines holds the pipeline of a texture copy with a flip or a swap, for each format of a
	// destination.
	copyPipelines map[vkFormat]vkPipeline

	// buffers, textures, and pipelines hold each open resource of the device. Close destroys the
	// objects of the ones that are left.
	buffers   map[*bufferVulkan]struct{}
	textures  map[*textureVulkan]struct{}
	pipelines map[*pipelineVulkan]struct{}

	// The structures of the commands of the device. They are part of the device, so they are on the
	// heap, and a command that takes a pointer to one allocates nothing.
	scratch   barrierScratch
	sets      setScratch
	rendering renderingScratch
	fences    [1]vkFence
	submit    submitScratch
	regions   [1]vkBufferImageCopy
	copies    [1]vkImageCopy

	// createPipeline creates one graphics pipeline. NewDeviceVulkan sets the function of the device. A
	// test of the package replaces it on one device.
	createPipeline func(info *vkGraphicsPipelineCreateInfo) (vkPipeline, error)
	// afterWait runs after each wait for a command buffer. Only a test sets it, to make the device lose
	// a command buffer that the GPU ran.
	afterWait func()

	// validationErrors holds the errors that the log of the validation layer had at the end of Close,
	// see ValidationErrors.
	validationErrors []string
}

// retiredObject is an entry of the queue of retired objects: the device calls destroy when the
// command buffer with the number serial completed.
type retiredObject struct {
	serial  uint64
	bytes   int
	destroy func()
}

// renderingScratch holds the structures of one vkCmdBeginRendering.
type renderingScratch struct {
	info                  vkRenderingInfo
	color, depth, stencil vkRenderingAttachmentInfo
}

// submitScratch holds the structures of one vkQueueSubmit2.
type submitScratch struct {
	info [1]vkSubmitInfo2
	cb   vkCommandBufferSubmitInfo
}

// errDeviceClosed is the error of a call on a closed device.
var errDeviceClosed = errors.New("vulkan: device is closed")

// The format features of a depth and stencil format. A texture of gpu3d.FormatD24S8 is a target, and a
// shader reads it.
const (
	depthFormatFeatures       = vkFormatFeatureDepthStencilAttachmentBit | vkFormatFeatureSampledImageBit
	depthFormatFeaturesWanted = depthFormatFeatures | vkFormatFeatureSampledImageFilterLinearBit |
		vkFormatFeatureTransferSrcBit | vkFormatFeatureTransferDstBit
)

// deviceRank returns the rank of a physical device type among the devices that run on a GPU: a discrete
// GPU first, then an integrated one, then a virtual one, then one of another type.
func deviceRank(deviceType uint32) int {
	switch deviceType {
	case vkPhysicalDeviceTypeDiscreteGpu:
		return 0
	case vkPhysicalDeviceTypeIntegratedGpu:
		return 1
	case vkPhysicalDeviceTypeVirtualGpu:
		return 2
	}
	return 3
}

// selectPhysicalDevice returns the physical device of the instance that the package uses. With
// software it is the first device that runs on the CPU. Without software it is the best device that
// runs on a GPU, see deviceRank, and never one that runs on the CPU: a program that asks for a GPU
// must not draw on the CPU without a notice. The error wraps errors.ErrUnsupported when no device
// fits.
func selectPhysicalDevice(in *instance, software bool) (*physicalDeviceInfo, error) {
	devices, err := in.enumeratePhysicalDevices()
	if err != nil {
		return nil, err
	}
	var (
		best    *physicalDeviceInfo
		cpu     *physicalDeviceInfo
		reasons []string
	)
	for _, pd := range devices {
		info, err := in.checkPhysicalDevice(pd)
		if err != nil {
			reasons = append(reasons, err.Error())
			continue
		}
		switch {
		case info.software():
			if cpu == nil {
				cpu = info
			}
		case best == nil || deviceRank(info.deviceType) < deviceRank(best.deviceType):
			best = info
		}
	}
	switch {
	case software && cpu != nil:
		return cpu, nil
	case software:
		return nil, limitError(fmt.Errorf("vulkan: %w: %s=cpu and none of the %d Vulkan devices runs on the CPU and has what the package needs: %s",
			errors.ErrUnsupported, envDevice, len(devices), strings.Join(reasons, "; ")))
	case best != nil:
		return best, nil
	case cpu != nil:
		return nil, limitError(fmt.Errorf("vulkan: %w: the only Vulkan device that the package can use is %q, which runs on the CPU, and the package opens such a device only with %s=cpu",
			errors.ErrUnsupported, cpu.name, envDevice))
	}
	return nil, limitError(fmt.Errorf("vulkan: %w: none of the %d Vulkan devices has what the package needs: %s",
		errors.ErrUnsupported, len(devices), strings.Join(reasons, "; ")))
}

// NewDeviceVulkan opens a Vulkan 1.3 device. Without options it is the best device that runs on a GPU.
// The error wraps errors.ErrUnsupported when the system has no Vulkan loader or no device that the
// package can use.
func NewDeviceVulkan(o DeviceVulkanOptions) (_ *DeviceVulkan, ferr error) {
	software := o.Software || os.Getenv(envDevice) == "cpu"
	validation := o.Validation || os.Getenv(envDeviceValidation) == "1"
	in, err := newInstance(instanceOptions{validation: validation, validateSync: validation})
	if err != nil {
		return nil, err
	}
	d := &DeviceVulkan{
		inst:          in,
		open:          true,
		serial:        1,
		failures:      newFailureRecord(),
		samplers:      map[samplerKey]*samplerState{},
		copyPipelines: map[vkFormat]vkPipeline{},
		buffers:       map[*bufferVulkan]struct{}{},
		textures:      map[*textureVulkan]struct{}{},
		pipelines:     map[*pipelineVulkan]struct{}{},
	}
	defer func() {
		if ferr != nil {
			d.Close()
		}
	}()
	info, err := selectPhysicalDevice(in, software)
	if err != nil {
		return nil, err
	}
	d.name = info.name
	if err := d.selectDepthFormat(info); err != nil {
		return nil, err
	}
	dev, err := in.newDevice(info)
	if err != nil {
		return nil, err
	}
	d.dev = dev
	d.mem = newAllocator(d.dev)
	d.createPipeline = func(info *vkGraphicsPipelineCreateInfo) (vkPipeline, error) {
		return d.dev.createGraphicsPipeline(d.pipelineCache, info)
	}
	limits := &info.properties.limits
	align := max(int(min(limits.minUniformBufferOffsetAlignment, maxConstantBytes)), ringMinAlign)
	if align&(align-1) != 0 || align > maxConstantBytes {
		return nil, fmt.Errorf("vulkan: %w: the device %q has the uniform buffer alignment %d", errors.ErrUnsupported, d.name, limits.minUniformBufferOffsetAlignment)
	}
	d.ring = constantRing{d: d, align: align}
	for i := range d.slots {
		if err := d.newSubmitSlot(&d.slots[i]); err != nil {
			return nil, err
		}
	}
	if err := d.createSetLayouts(); err != nil {
		return nil, err
	}
	cache, err := d.dev.createPipelineCache()
	if err != nil {
		return nil, err
	}
	d.pipelineCache = cache
	zero, zeroAlloc, err := d.newHostBuffer(maxConstantBytes, vkBufferUsageUniformBufferBit|vkBufferUsageVertexBufferBit, hostWriteMemory)
	if err != nil {
		return nil, err
	}
	d.zero, d.zeroAlloc = zero, zeroAlloc
	clear(d.zeroAlloc.bytes())
	if err := d.mem.flush(d.zeroAlloc, 0, maxConstantBytes); err != nil {
		return nil, err
	}
	d.zeroID = d.newID()
	blankSampler, err := d.newSampler(samplerKey{})
	if err != nil {
		return nil, err
	}
	d.blankSampler = blankSampler
	blank, err := d.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	if err != nil {
		return nil, err
	}
	d.blank = blank.(*textureVulkan)
	// The blank texture is not a resource of a caller.
	delete(d.textures, d.blank)
	return d, nil
}

// selectDepthFormat selects the format of the depth and stencil textures: 24 bits of depth when the
// device has that format with each feature, and 32 bits of float otherwise.
func (d *DeviceVulkan) selectDepthFormat(info *physicalDeviceInfo) error {
	d24 := d.inst.formatProperties(info.handle, vkFormatD24UnormS8Uint).optimalTilingFeatures
	if d24&depthFormatFeaturesWanted == depthFormatFeaturesWanted {
		d.depthFormat, d.depthLinear = vkFormatD24UnormS8Uint, true
		return nil
	}
	d32 := d.inst.formatProperties(info.handle, vkFormatD32SfloatS8Uint).optimalTilingFeatures
	if d32&depthFormatFeatures != depthFormatFeatures {
		return fmt.Errorf("vulkan: %w: the device %q has no depth and stencil format that is a target and that a shader reads", errors.ErrUnsupported, info.name)
	}
	d.depthFormat, d.depthLinear = vkFormatD32SfloatS8Uint, d32&vkFormatFeatureSampledImageFilterLinearBit != 0
	return nil
}

// AdapterName returns the name of the physical device.
func (d *DeviceVulkan) AdapterName() string {
	return d.name
}

// ShaderLanguage returns gpu3d.ShaderSPIRV: NewPipeline takes SPIR-V modules.
func (d *DeviceVulkan) ShaderLanguage() gpu3d.ShaderLanguage {
	return gpu3d.ShaderSPIRV
}

// TextureMemoryBytes returns the estimate of gpu3d for a color format, and for a depth texture of 24
// bits of depth. A device without that format stores a texel of gpu3d.FormatD24S8 as 32 bits of float
// and 8 bits of stencil, in up to 8 bytes, so the estimate is that of 8 bytes for each texel.
func (d *DeviceVulkan) TextureMemoryBytes(desc gpu3d.TextureDesc) int {
	if desc.Format.Depth() && d.depthFormat == vkFormatD32SfloatS8Uint {
		return max(2*gpu3d.TiledBytes(desc.Width, desc.Height, gpu3d.FormatD24S8), gpu3d.MinResourceBytes)
	}
	return desc.MemoryBytes()
}

// RequiresVertexBoundsCheck returns true. The caller keeps each vertex and each instance of a draw
// inside its vertex buffer, as for the other devices: a read outside a buffer gives a value that
// depends on the driver.
func (d *DeviceVulkan) RequiresVertexBoundsCheck() bool {
	return true
}

// Lost returns nil while the device works. After a Vulkan function reported the loss of the device, or
// a command buffer failed, it returns the error of the first failure, and every other call of the
// device and of its resources returns the same error. A closed device has no error, so Lost returns
// nil after Close.
func (d *DeviceVulkan) Lost() error {
	if !d.open {
		return nil
	}
	if d.lost == nil {
		d.reap()
	}
	return d.lost
}

// ready returns an error when the device is closed or lost. It first asks the fence of each command
// buffer in flight for its state, so the device learns of a failure at the next call and not at the
// next read.
func (d *DeviceVulkan) ready() error {
	if !d.open {
		return errDeviceClosed
	}
	if d.lost == nil {
		d.reap()
	}
	return d.lost
}

// fail records err as the reason of the loss of the device. The first reason stays. The text of the
// error is valid UTF-8 without control characters, and it has at most maxErrorBytes.
func (d *DeviceVulkan) fail(err error) {
	if d.lost != nil {
		return
	}
	d.lost = errors.New(limitText("vulkan: the device is lost: " + err.Error()))
}

// check returns err. When err tells that Vulkan lost the device, check records the loss and returns
// the error of the lost device, so each Vulkan result of the device goes through it.
func (d *DeviceVulkan) check(err error) error {
	if err != nil && errors.Is(err, errDeviceLost) {
		d.fail(err)
		return d.lost
	}
	return err
}

// newID returns a number that names one chunk, one view, or one sampler in the key of a descriptor
// set. The device gives each number once.
func (d *DeviceVulkan) newID() uint64 {
	d.ids++
	return d.ids
}

// inUse reports whether a command buffer that did not complete can read or write a resource. The
// argument is the number of the last command buffer that uses the resource, or 0 for none.
func (d *DeviceVulkan) inUse(serial uint64) bool {
	return serial > d.done
}

// newHostBuffer creates a buffer of size bytes in memory that the host maps. wanted lists the
// property sets of the memory, the best one first. The bytes of the buffer are those of the
// allocation, which the caller writes before the first read.
func (d *DeviceVulkan) newHostBuffer(size int, usage uint32, wanted []uint32) (vkBuffer, allocation, error) {
	buffer, err := d.dev.createBuffer(&vkBufferCreateInfo{
		sType:       vkStructureTypeBufferCreateInfo,
		size:        vkDeviceSize(size),
		usage:       usage,
		sharingMode: vkSharingModeExclusive,
	})
	if err != nil {
		return 0, allocation{}, d.check(err)
	}
	al, err := d.mem.allocBuffer(buffer, wanted)
	if err != nil {
		d.dev.destroyBuffer(buffer)
		return 0, allocation{}, d.check(err)
	}
	return buffer, al, nil
}

// destroyHostBuffer destroys a buffer of newHostBuffer and frees its memory. No command buffer that
// did not complete uses the buffer.
func (d *DeviceVulkan) destroyHostBuffer(buffer vkBuffer, al allocation) {
	d.dev.destroyBuffer(buffer)
	d.mem.free(al)
}

// retire destroys an object when no command buffer uses it any longer. used is the number of the last
// command buffer that uses the object, or 0, and bytes is the memory that the object holds. An object
// that no command buffer uses goes at once. Another one joins the queue of retired objects, and its
// bytes count for the command buffer that uses it, see maxPendingBytes.
func (d *DeviceVulkan) retire(used uint64, bytes int, destroy func()) {
	if !d.inUse(used) {
		destroy()
		return
	}
	if d.cb != 0 && used >= d.serial {
		d.pendingBytes += bytes
		d.retired = append(d.retired, retiredObject{serial: d.serial, bytes: bytes, destroy: destroy})
		return
	}
	for _, s := range d.inflight {
		if s.serial >= used {
			s.bytes += bytes
			d.inflightBytes += bytes
			d.retired = append(d.retired, retiredObject{serial: s.serial, bytes: bytes, destroy: destroy})
			return
		}
	}
	// A lost device did not submit the command buffer of the object. Close destroys the object.
	d.retired = append(d.retired, retiredObject{serial: math.MaxUint64, bytes: bytes, destroy: destroy})
}

// destroyRetired destroys each retired object whose command buffer completed: the ones with a number
// up to done.
func (d *DeviceVulkan) destroyRetired(done uint64) {
	// A destroy function does not retire another object, so the queue does not change in the loop.
	kept := d.retired[:0]
	for _, r := range d.retired {
		if r.serial <= done {
			r.destroy()
		} else {
			kept = append(kept, r)
		}
	}
	clear(d.retired[len(kept):])
	d.retired = kept
}

// reap frees the slots of the command buffers in flight that completed, the oldest first. It does not
// wait.
//
// A fence that Vulkan cannot tell the state of loses the device, and its command buffer stays in
// flight: the GPU can still run it, so the device frees nothing that it uses. See Close.
func (d *DeviceVulkan) reap() {
	for len(d.inflight) > 0 {
		signaled, err := d.dev.fenceStatus(d.inflight[0].fence)
		if err != nil {
			d.fail(err)
			return
		}
		if !signaled {
			return
		}
		d.complete()
	}
}

// complete frees the slot of the oldest command buffer in flight, whose fence is signaled, and
// destroys the objects and frees the constants that only it and the ones before it use. Only a
// signaled fence tells that the GPU is done with them, so no caller calls it after a query or a wait
// that failed.
func (d *DeviceVulkan) complete() {
	s := d.inflight[0]
	n := copy(d.inflight, d.inflight[1:])
	d.inflight[n] = nil
	d.inflight = d.inflight[:n]
	d.inflightBytes = max(d.inflightBytes-s.bytes, 0)
	d.done = s.serial
	d.recycle(s)
	d.ring.reclaim(d.done)
	d.destroyRetired(d.done)
}

// errFenceTimeout is the error of a wait without a time limit that returned before its fence was
// signaled.
var errFenceTimeout = errors.New("vulkan: vkWaitForFences returned before the fence of a command buffer was signaled")

// waitOldest waits until the GPU ran the oldest command buffer in flight, and frees its slot.
//
// A wait that failed, or that returned without the signal, loses the device and returns the error of
// the lost device. The command buffer then stays in flight with everything that it uses, as in reap,
// and the caller stops waiting: the next wait would fail the same way.
func (d *DeviceVulkan) waitOldest() error {
	d.fences[0] = d.inflight[0].fence
	signaled, err := d.dev.waitForFences(d.fences[:], math.MaxUint64)
	if err == nil && !signaled {
		err = errFenceTimeout
	}
	if err != nil {
		d.fail(err)
		return d.lost
	}
	if d.afterWait != nil {
		d.afterWait()
	}
	d.complete()
	return nil
}

// drain waits for the oldest command buffers while more than maxInflight are in flight or their bytes
// are above maxTotalPendingBytes. It needs no current command buffer: a Close of a resource that a
// command buffer in flight uses adds its bytes to that command buffer. A wait that failed ends it.
func (d *DeviceVulkan) drain() {
	for len(d.inflight) > maxInflight || (len(d.inflight) > 0 && d.inflightBytes > maxTotalPendingBytes) {
		if d.waitOldest() != nil {
			return
		}
	}
}

// commands makes sure that a command buffer takes the next command. It begins one in a free slot when
// none is open. A new command buffer has no dynamic state and no binding, so the next draw sets each
// of them.
func (d *DeviceVulkan) commands() error {
	if d.cb != 0 {
		return nil
	}
	if d.lost != nil {
		return d.lost
	}
	var s *submitSlot
	for i := range d.slots {
		if !d.slots[i].busy {
			s = &d.slots[i]
			break
		}
	}
	if s == nil {
		// flush keeps at most maxInflight command buffers in flight, so one slot is free.
		panic("vulkan: no free submit slot")
	}
	err := d.dev.resetCommandPool(s.pool, 0)
	if err == nil {
		err = d.dev.beginCommandBuffer(s.cb, vkCommandBufferUsageOneTimeSubmitBit)
	}
	if err != nil {
		d.fail(err)
		return d.lost
	}
	s.busy, s.serial = true, d.serial
	d.cur, d.cb = s, s.cb
	d.bound = boundState{}
	return nil
}

// endPass ends the open rendering, if there is one.
func (d *DeviceVulkan) endPass() {
	if d.pass.open {
		d.dev.cmdEndRendering(d.cb)
		d.pass = renderPass{}
	}
}

// flush ends the open rendering and submits the current command buffer, if there is one. Then it
// waits for the oldest command buffers, see drain, also when it submitted nothing. A lost device
// submits nothing.
func (d *DeviceVulkan) flush() {
	d.endPass()
	d.submitCommands()
	d.drain()
}

// submitCommands submits the current command buffer, whose rendering ended. It does nothing without
// one.
func (d *DeviceVulkan) submitCommands() {
	pending := d.pendingBytes
	d.pendingBytes = 0
	if d.cb == 0 {
		return
	}
	s := d.cur
	if d.lost == nil {
		err := d.dev.endCommandBuffer(d.cb)
		if err == nil {
			d.fences[0] = s.fence
			err = d.dev.resetFences(d.fences[:])
		}
		if err == nil {
			d.submit.cb = vkCommandBufferSubmitInfo{sType: vkStructureTypeCommandBufferSubmitInfo, commandBuffer: d.cb}
			d.submit.info[0] = vkSubmitInfo2{
				sType:                  vkStructureTypeSubmitInfo2,
				commandBufferInfoCount: 1,
				pCommandBufferInfos:    unsafe.Pointer(&d.submit.cb),
			}
			err = d.dev.queueSubmit2(d.submit.info[:], s.fence)
		}
		if err != nil {
			// The commands of the command buffer did not run, so the resources do not hold what the
			// device recorded for them.
			d.fail(err)
		}
	}
	if d.lost != nil {
		d.recycle(s)
	} else {
		s.bytes = pending
		d.inflight = append(d.inflight, s)
		d.inflightBytes += pending
	}
	d.cur, d.cb = nil, 0
	d.serial++
	d.encoders, d.draws, d.blits = 0, 0, 0
}

// waitUntilDone waits until the command buffer numbered serial has completed. If serial is the open
// command buffer, it submits that command buffer first.
func (d *DeviceVulkan) waitUntilDone(serial uint64) error {
	if !d.inUse(serial) {
		return d.lost
	}
	if d.cb != 0 && serial == d.serial {
		d.flush()
	}
	for len(d.inflight) > 0 && d.inUse(serial) {
		if err := d.waitOldest(); err != nil {
			return err
		}
	}
	return d.lost
}

// finish submits the current command buffer and waits until the GPU ran every command. It returns the
// error of a lost device, so the caller does not read what a failed command buffer left. After a wait
// that failed, command buffers stay in flight.
func (d *DeviceVulkan) finish() error {
	d.flush()
	for len(d.inflight) > 0 {
		if err := d.waitOldest(); err != nil {
			return err
		}
	}
	return d.lost
}

// settle submits the current command buffer when it reached a limit, and it waits for the command
// buffers in flight when their bytes are above the limit, with or without a current command buffer.
// A method calls it when its own commands are complete, so a submit never splits them.
func (d *DeviceVulkan) settle() {
	if d.pendingBytes >= maxPendingBytes || d.draws >= maxCommandDraws || d.blits >= maxCommandBlits ||
		d.inflightBytes+d.pendingBytes > maxTotalPendingBytes {
		d.flush()
	}
}

// reservePass ends the open rendering and makes room for one more rendering in the current command
// buffer. It submits a command buffer that has maxCommandEncoders.
func (d *DeviceVulkan) reservePass() error {
	d.endPass()
	if d.encoders >= maxCommandEncoders {
		d.flush()
	}
	if err := d.commands(); err != nil {
		return err
	}
	d.encoders++
	return nil
}

// transfer ends the open rendering and makes sure that a command buffer takes a copy command, which
// is not a command of a rendering.
func (d *DeviceVulkan) transfer() error {
	d.endPass()
	return d.commands()
}

// Close submits the commands that wait, waits until the GPU ran every command, and destroys every
// object of the device, also the objects of each buffer, texture, and pipeline that is still open.
// Such a resource stays valid for its own Close only. A second call does nothing.
//
// Vulkan does not let a program destroy an object that a command buffer in flight uses. So when
// neither the fences nor vkDeviceWaitIdle can tell that the GPU is idle, Close destroys nothing: the
// objects, the device, and the instance stay until the process ends. That is a leak in a state that
// has no way back, and it is not a use of freed memory by the driver.
func (d *DeviceVulkan) Close() {
	if !d.open {
		return
	}
	idle := true
	if d.dev != nil {
		_ = d.finish()
		if idle = d.idle(); idle {
			d.release()
		}
	}
	if idle {
		d.inst.destroy()
	}
	// The instance stays in d for the log of the validation layer, which a test reads after Close. The
	// layer reports an object that the device did not destroy during the destruction, so the device
	// keeps the errors of the log only now.
	if d.inst.log != nil {
		d.validationErrors = d.inst.log.errorLines()
	}
	d.open = false
	d.lost = nil
}

// idle waits until the GPU runs no command of the device, and reports whether the device can destroy
// its objects. That holds after a wait that succeeded. It also holds for a device that Vulkan lost:
// Vulkan ends the wait of a lost device in finite time and lets the program destroy the objects of
// that device. Another error, such as a host without memory, tells nothing about the GPU.
func (d *DeviceVulkan) idle() bool {
	err := d.dev.waitIdle()
	return err == nil || errors.Is(err, errDeviceLost)
}

// release destroys every object of the device and the device. The GPU runs no command, see idle.
func (d *DeviceVulkan) release() {
	for p := range d.pipelines {
		p.destroy()
	}
	for t := range d.textures {
		t.destroy()
	}
	for b := range d.buffers {
		b.destroy()
	}
	clear(d.pipelines)
	clear(d.textures)
	clear(d.buffers)
	d.destroyRetired(math.MaxUint64)
	if d.blank != nil {
		d.blank.destroy()
		d.blank = nil
	}
	for _, s := range d.samplers {
		d.dev.destroySampler(s.handle)
	}
	clear(d.samplers)
	if d.blankSampler != nil {
		d.dev.destroySampler(d.blankSampler.handle)
		d.blankSampler = nil
	}
	for _, p := range d.copyPipelines {
		d.dev.destroyPipeline(p)
	}
	clear(d.copyPipelines)
	d.failures.reset()
	if d.mem != nil {
		d.ring.release()
		if d.zero != 0 {
			d.destroyHostBuffer(d.zero, d.zeroAlloc)
			d.zero = 0
		}
	}
	d.inflight, d.inflightBytes, d.pendingBytes = nil, 0, 0
	for i := range d.slots {
		d.destroySubmitSlot(&d.slots[i])
	}
	d.dev.destroyPipelineCache(d.pipelineCache)
	d.dev.destroyPipelineLayout(d.layout)
	for _, l := range d.setLayouts {
		d.dev.destroyDescriptorSetLayout(l)
	}
	d.pipelineCache, d.layout, d.setLayouts = 0, 0, [2]vkDescriptorSetLayout{}
	if d.mem != nil {
		d.mem.destroy()
	}
	d.dev.destroy()
}

// ValidationErrors returns the errors that the validation layer reported for the device, one line for
// each, and nil for a device without the layer or without an error. An open device returns the errors
// up to the call. A closed device returns the errors up to the end of Close, which include the ones of
// the destruction, such as an object that the device did not destroy. The list has at most
// maxValidationMessages errors, and then one more line with the number of the errors without a text.
//
// A test of another package reads it after Close, so a command that draws the right texels and breaks
// a rule of Vulkan still fails that test. The method reads the log and does not empty it.
func (d *DeviceVulkan) ValidationErrors() []string {
	if !d.open {
		return slices.Clone(d.validationErrors)
	}
	if d.inst == nil || d.inst.log == nil {
		return nil
	}
	return d.inst.log.errorLines()
}

// ValidationEnabled reports whether the device runs the validation layer and collects its errors. A
// test reads it, so a ValidationErrors without an error is a clean run and not a missing layer.
func (d *DeviceVulkan) ValidationEnabled() bool {
	return d.inst != nil && d.inst.validation && d.inst.log != nil
}
