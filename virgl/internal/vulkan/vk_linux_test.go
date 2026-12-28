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
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/spirv"
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"
)

// The tests of this file run on a Vulkan device of the machine, which is lavapipe in the
// continuous integration. Two variables of the environment select how strict they are.
const (
	// envValidation is "1" to require VK_LAYER_KHRONOS_validation with its synchronization
	// validation, and "0" to run without the layer. Without the variable a test uses the layer when
	// it is installed.
	envValidation = "GGFX_VIRGL_VULKAN_VALIDATION"
	// envRequire is "1" to fail a test that would skip because the machine has no Vulkan loader, no
	// device that the package can use, or no C compiler with the Vulkan headers.
	envRequire = "GGFX_VIRGL_VULKAN_REQUIRE"
)

// unavailable skips the test, or fails it when the environment requires the tests to run.
func unavailable(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv(envRequire) == "1" {
		t.Fatalf("%s=1: %s", envRequire, fmt.Sprintf(format, args...))
	}
	t.Skipf(format, args...)
}

// testLibrary returns the loader, or skips the test without one.
func testLibrary(t *testing.T) *library {
	t.Helper()
	lib, err := loadLibrary()
	if err != nil {
		unavailable(t, "%v", err)
	}
	return lib
}

// validationWanted reports whether a test instance enables the validation layer.
func validationWanted(t *testing.T, lib *library) bool {
	t.Helper()
	switch v := os.Getenv(envValidation); v {
	case "1":
		return true
	case "0":
		return false
	case "":
		layers, err := lib.instanceLayers()
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(layers, validationLayerName)
	default:
		t.Fatalf("%s is %q, and it must be 0 or 1", envValidation, v)
		return false
	}
}

// testEnv is an instance and a device for one test. The cleanup of the test destroys them and then
// fails the test for each error of the validation layer.
type testEnv struct {
	t    *testing.T
	in   *instance
	info *physicalDeviceInfo
	dev  *device
	pool vkCommandPool
}

// newTestEnv creates the instance and the device. With requireValidation it skips a test that
// cannot run without the layer.
func newTestEnv(t *testing.T, requireValidation bool) *testEnv {
	t.Helper()
	lib := testLibrary(t)
	validate := validationWanted(t, lib)
	if requireValidation && !validate {
		unavailable(t, "the test needs %s", validationLayerName)
	}
	in, err := newInstance(instanceOptions{validation: validate, validateSync: validate})
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			unavailable(t, "%v", err)
		}
		t.Fatal(err)
	}
	e := &testEnv{t: t, in: in}
	// The cleanups of a test run in the reverse order, so this one runs after the cleanup of each
	// object that the test creates later.
	t.Cleanup(func() {
		if e.dev != nil {
			if err := e.dev.waitIdle(); err != nil {
				t.Error(err)
			}
			if e.pool != 0 {
				e.dev.destroyCommandPool(e.pool)
			}
			e.dev.destroy()
		}
		in.destroy()
		// The layer reports an object that the test did not destroy when the device goes.
		assertNoValidationErrors(t, in)
	})

	devices, err := in.enumeratePhysicalDevices()
	if err != nil {
		t.Fatal(err)
	}
	for _, pd := range devices {
		info, err := in.checkPhysicalDevice(pd)
		if err != nil {
			t.Logf("not used: %v", err)
			continue
		}
		e.info = info
		break
	}
	if e.info == nil {
		unavailable(t, "none of the %d Vulkan devices has what the package needs", len(devices))
	}
	if e.dev, err = in.newDevice(e.info); err != nil {
		t.Fatal(err)
	}
	if e.pool, err = e.dev.createCommandPool(0); err != nil {
		t.Fatal(err)
	}
	t.Logf("device %q, Vulkan %s, extensions %v, validation %v", e.info.name, versionString(e.info.apiVersion), e.dev.extensions, validate)
	return e
}

// check fails the test for an error of a Vulkan call.
func (e *testEnv) check(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// testBuffer is a buffer in memory that the host maps.
type testBuffer struct {
	handle vkBuffer
	memory vkDeviceMemory
	data   []byte // the mapped bytes of the buffer
}

// newBuffer creates a buffer of size bytes in mapped memory. usage has vkBufferUsage bits.
func (e *testEnv) newBuffer(size int, usage uint32) *testBuffer {
	e.t.Helper()
	handle, err := e.dev.createBuffer(&vkBufferCreateInfo{
		sType:       vkStructureTypeBufferCreateInfo,
		size:        vkDeviceSize(size),
		usage:       usage,
		sharingMode: vkSharingModeExclusive,
	})
	e.check(err)
	e.t.Cleanup(func() { e.dev.destroyBuffer(handle) })
	requirements, _ := e.dev.bufferMemoryRequirements(handle)
	if requirements.size < vkDeviceSize(size) {
		e.t.Fatalf("the buffer of %d bytes needs %d bytes of memory", size, requirements.size)
	}
	memoryType, ok := e.info.memoryType(requirements.memoryTypeBits, vkMemoryPropertyHostVisibleBit|vkMemoryPropertyHostCoherentBit)
	if !ok {
		// The tests flush and invalidate each mapped range, so memory that is not coherent works too.
		if memoryType, ok = e.info.memoryType(requirements.memoryTypeBits, vkMemoryPropertyHostVisibleBit); !ok {
			e.t.Fatalf("no host visible memory type in %#x", requirements.memoryTypeBits)
		}
	}
	memory, err := e.dev.allocateMemory(&vkMemoryAllocateInfo{
		sType:           vkStructureTypeMemoryAllocateInfo,
		allocationSize:  requirements.size,
		memoryTypeIndex: memoryType,
	})
	e.check(err)
	e.t.Cleanup(func() { e.dev.freeMemory(memory) })
	e.check(e.dev.bindBufferMemory(handle, memory, 0))
	p, err := e.dev.mapMemory(memory, 0, vkWholeSize)
	e.check(err)
	return &testBuffer{handle: handle, memory: memory, data: unsafe.Slice((*byte)(p), size)}
}

// newBufferWith creates a buffer that holds the bytes of data.
func (e *testEnv) newBufferWith(usage uint32, data []byte) *testBuffer {
	e.t.Helper()
	b := e.newBuffer(len(data), usage)
	copy(b.data, data)
	e.check(e.dev.flushMappedMemoryRanges([]vkMappedMemoryRange{{
		sType: vkStructureTypeMappedMemoryRange, memory: b.memory, size: vkWholeSize,
	}}))
	return b
}

// read returns a copy of the bytes of the buffer after the device wrote them.
func (e *testEnv) read(b *testBuffer) []byte {
	e.t.Helper()
	e.check(e.dev.invalidateMappedMemoryRanges([]vkMappedMemoryRange{{
		sType: vkStructureTypeMappedMemoryRange, memory: b.memory, size: vkWholeSize,
	}}))
	return bytes.Clone(b.data)
}

// floatBytes returns the little-endian bytes of the floats.
func floatBytes(values ...float32) []byte {
	b := make([]byte, 0, 4*len(values))
	for _, v := range values {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
	}
	return b
}

// floatsOf returns the floats in the little-endian bytes of b.
func floatsOf(b []byte) []float32 {
	f := make([]float32, len(b)/4)
	for i := range f {
		f[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return f
}

// testImage is a 2D image with one level, its memory, and a view of all of it.
type testImage struct {
	handle vkImage
	view   vkImageView
	format vkFormat
	w, h   uint32
	aspect uint32 // vkImageAspect bits of the format
}

// newImage creates an image. usage has vkImageUsage bits and aspect has vkImageAspect bits.
func (e *testEnv) newImage(w, h uint32, format vkFormat, usage, aspect uint32) *testImage {
	e.t.Helper()
	handle, err := e.dev.createImage(&vkImageCreateInfo{
		sType:         vkStructureTypeImageCreateInfo,
		imageType:     vkImageType2D,
		format:        format,
		extent:        vkExtent3D{width: w, height: h, depth: 1},
		mipLevels:     1,
		arrayLayers:   1,
		samples:       vkSampleCount1Bit,
		tiling:        vkImageTilingOptimal,
		usage:         usage,
		sharingMode:   vkSharingModeExclusive,
		initialLayout: vkImageLayoutUndefined,
	})
	e.check(err)
	e.t.Cleanup(func() { e.dev.destroyImage(handle) })
	requirements, _ := e.dev.imageMemoryRequirements(handle)
	memoryType, ok := e.info.memoryType(requirements.memoryTypeBits, 0)
	if !ok {
		e.t.Fatalf("no memory type in %#x", requirements.memoryTypeBits)
	}
	memory, err := e.dev.allocateMemory(&vkMemoryAllocateInfo{
		sType:           vkStructureTypeMemoryAllocateInfo,
		allocationSize:  requirements.size,
		memoryTypeIndex: memoryType,
	})
	e.check(err)
	e.t.Cleanup(func() { e.dev.freeMemory(memory) })
	e.check(e.dev.bindImageMemory(handle, memory, 0))
	view, err := e.dev.createImageView(&vkImageViewCreateInfo{
		sType:            vkStructureTypeImageViewCreateInfo,
		image:            handle,
		viewType:         vkImageViewType2D,
		format:           format,
		subresourceRange: vkImageSubresourceRange{aspectMask: aspect, levelCount: 1, layerCount: 1},
	})
	e.check(err)
	// The cleanups run in the reverse order: the view goes before its image.
	e.t.Cleanup(func() { e.dev.destroyImageView(view) })
	return &testImage{handle: handle, view: view, format: format, w: w, h: h, aspect: aspect}
}

// access is a place of an image or of a buffer in the pipeline: stages, access types, and for an
// image its layout.
type access struct {
	stage  uint64 // vkPipelineStage2 bits
	access uint64 // vkAccess2 bits
	layout uint32 // a vkImageLayout value
}

// The places that the tests use.
var (
	accessNone          = access{vkPipelineStage2None, vkAccess2None, vkImageLayoutUndefined}
	accessColorTarget   = access{vkPipelineStage2ColorAttachmentOutputBit, vkAccess2ColorAttachmentReadBit | vkAccess2ColorAttachmentWriteBit, vkImageLayoutColorAttachmentOptimal}
	accessDepthTarget   = access{vkPipelineStage2EarlyFragmentTestsBit | vkPipelineStage2LateFragmentTestsBit, vkAccess2DepthStencilAttachmentReadBit | vkAccess2DepthStencilAttachmentWriteBit, vkImageLayoutDepthStencilAttachmentOptimal}
	accessTransferRead  = access{vkPipelineStage2AllTransferBit, vkAccess2TransferReadBit, vkImageLayoutTransferSrcOptimal}
	accessTransferWrite = access{vkPipelineStage2AllTransferBit, vkAccess2TransferWriteBit, vkImageLayoutTransferDstOptimal}
	accessSampled       = access{vkPipelineStage2FragmentShaderBit, vkAccess2ShaderSampledReadBit, vkImageLayoutShaderReadOnlyOptimal}
	accessUniform       = access{vkPipelineStage2VertexShaderBit | vkPipelineStage2FragmentShaderBit, vkAccess2UniformReadBit, 0}
	accessHostRead      = access{vkPipelineStage2HostBit, vkAccess2HostReadBit, 0}
)

// imageBarrier records a vkCmdPipelineBarrier2 that moves the image from one place to another.
func (e *testEnv) imageBarrier(cb vkCommandBuffer, img *testImage, from, to access) {
	barriers := []vkImageMemoryBarrier2{{
		sType:               vkStructureTypeImageMemoryBarrier2,
		srcStageMask:        from.stage,
		srcAccessMask:       from.access,
		dstStageMask:        to.stage,
		dstAccessMask:       to.access,
		oldLayout:           from.layout,
		newLayout:           to.layout,
		srcQueueFamilyIndex: vkQueueFamilyIgnored,
		dstQueueFamilyIndex: vkQueueFamilyIgnored,
		image:               img.handle,
		subresourceRange:    vkImageSubresourceRange{aspectMask: img.aspect, levelCount: 1, layerCount: 1},
	}}
	e.dev.cmdPipelineBarrier2(cb, &vkDependencyInfo{
		sType:                   vkStructureTypeDependencyInfo,
		imageMemoryBarrierCount: uint32(len(barriers)),
		pImageMemoryBarriers:    slicePointer(barriers),
	})
}

// bufferBarrier records a vkCmdPipelineBarrier2 that moves the whole buffer from one place to another.
func (e *testEnv) bufferBarrier(cb vkCommandBuffer, b *testBuffer, from, to access) {
	barriers := []vkBufferMemoryBarrier2{{
		sType:               vkStructureTypeBufferMemoryBarrier2,
		srcStageMask:        from.stage,
		srcAccessMask:       from.access,
		dstStageMask:        to.stage,
		dstAccessMask:       to.access,
		srcQueueFamilyIndex: vkQueueFamilyIgnored,
		dstQueueFamilyIndex: vkQueueFamilyIgnored,
		buffer:              b.handle,
		size:                vkWholeSize,
	}}
	e.dev.cmdPipelineBarrier2(cb, &vkDependencyInfo{
		sType:                    vkStructureTypeDependencyInfo,
		bufferMemoryBarrierCount: uint32(len(barriers)),
		pBufferMemoryBarriers:    slicePointer(barriers),
	})
}

// record allocates a command buffer, begins it, and runs fn. It returns the command buffer in the
// recording state.
func (e *testEnv) record(fn func(cb vkCommandBuffer)) vkCommandBuffer {
	e.t.Helper()
	buffers := make([]vkCommandBuffer, 1)
	e.check(e.dev.allocateCommandBuffers(e.pool, buffers))
	e.check(e.dev.beginCommandBuffer(buffers[0], vkCommandBufferUsageOneTimeSubmitBit))
	fn(buffers[0])
	return buffers[0]
}

// submit records the commands of fn, submits them, and waits until the device ran them.
func (e *testEnv) submit(fn func(cb vkCommandBuffer)) {
	e.t.Helper()
	cb := e.record(fn)
	e.check(e.dev.endCommandBuffer(cb))
	fence, err := e.dev.createFence(false)
	e.check(err)
	defer e.dev.destroyFence(fence)
	commands := []vkCommandBufferSubmitInfo{{sType: vkStructureTypeCommandBufferSubmitInfo, commandBuffer: cb}}
	e.check(e.dev.queueSubmit2([]vkSubmitInfo2{{
		sType:                  vkStructureTypeSubmitInfo2,
		commandBufferInfoCount: uint32(len(commands)),
		pCommandBufferInfos:    slicePointer(commands),
	}}, fence))
	signaled, err := e.dev.waitForFences([]vkFence{fence}, 60e9)
	e.check(err)
	if !signaled {
		e.t.Fatal("the device did not run the commands in 60 seconds")
	}
	e.dev.freeCommandBuffers(e.pool, []vkCommandBuffer{cb})
}

// compileWGSL translates one entry point of a WGSL text to SPIR-V 1.6 with the options of the
// package virgl. It returns the words and the name of the entry point in them.
func compileWGSL(t *testing.T, src string, stage ir.ShaderStage, entry string, extra ...spirv.Capability) ([]uint32, string) {
	t.Helper()
	module, _, err := wgsl.Parse(src, wgsl.ParseOptions{})
	if err != nil {
		t.Fatalf("WGSL: %v\n%s", err, src)
	}
	if _, err := valid.Validate(module, valid.Options{}); err != nil {
		t.Fatalf("WGSL: %v\n%s", err, src)
	}
	policy := backend.BoundsCheckReadZeroSkipWrite
	code, info, err := spirv.Compile(module, spirv.Options{
		Version:                  spirv.Version1_6,
		ExtraCapabilities:        extra,
		ForcePointSize:           true,
		DemoteToHelperInvocation: true,
		BoundsCheckPolicies:      backend.BoundsCheckPolicies{Index: policy, Buffer: policy, ImageLoad: policy, BindingArray: policy},
		EntryPoint:               &backend.EntryPointSelector{Stage: stage, Name: entry},
	})
	if err != nil {
		t.Fatalf("SPIR-V: %v\n%s", err, src)
	}
	if len(code) < 20 || len(code)%4 != 0 {
		t.Fatalf("SPIR-V has %d bytes", len(code))
	}
	words := make([]uint32, len(code)/4)
	for i := range words {
		words[i] = binary.LittleEndian.Uint32(code[4*i:])
	}
	if words[0] != 0x07230203 {
		t.Fatalf("SPIR-V starts with %#x", words[0])
	}
	name, ok := info.EntryPointNames[entry]
	if !ok {
		t.Fatalf("SPIR-V has no entry point %s: %v", entry, info.EntryPointNames)
	}
	return words, name
}

// Numbers of SPIR-V that addSignedZeroInfNanPreserve uses.
const (
	spvOpEntryPoint                       = 15
	spvOpExecutionMode                    = 16
	spvOpExecutionModeID                  = 331
	spvExecutionModeSignedZeroInfNanKeep  = 4461
	spvCapabilitySignedZeroInfNanPreserve = spirv.Capability(4466)
)

// addSignedZeroInfNanPreserve adds OpExecutionMode SignedZeroInfNanPreserve 32 for each entry point
// of a SPIR-V module, after the last entry point and the last execution mode. The module must
// declare the capability.
func addSignedZeroInfNanPreserve(t *testing.T, words []uint32) []uint32 {
	t.Helper()
	var entries []uint32
	insert := 0
	for i := 5; i < len(words); {
		op, n := words[i]&0xFFFF, int(words[i]>>16)
		if n == 0 || i+n > len(words) {
			t.Fatalf("SPIR-V: bad instruction at word %d", i)
		}
		switch op {
		case spvOpEntryPoint:
			entries = append(entries, words[i+2])
			insert = i + n
		case spvOpExecutionMode, spvOpExecutionModeID:
			insert = i + n
		}
		i += n
	}
	if insert == 0 {
		t.Fatal("SPIR-V: no entry point")
	}
	out := slices.Clone(words[:insert])
	for _, id := range entries {
		out = append(out, 4<<16|spvOpExecutionMode, id, spvExecutionModeSignedZeroInfNanKeep, 32)
	}
	return append(out, words[insert:]...)
}

// pipelineDesc describes a pipeline of a test.
type pipelineDesc struct {
	wgsl        string // the entry points vs and fs
	bindings    []vkVertexInputBindingDescription
	attributes  []vkVertexInputAttributeDescription
	divisors    []vkVertexInputBindingDivisorDescription
	topology    uint32   // a vkPrimitiveTopology value
	restart     bool     // the largest index restarts the primitive
	colorFormat vkFormat // format of the one color attachment
	depthFormat vkFormat // format of the depth and stencil attachment, or 0 without one
	additive    bool     // the color adds to the stored color
	nanPreserve bool     // the fragment shader keeps signed zeros, infinities, and NaNs
	setLayouts  []vkDescriptorSetLayout
}

// testPipeline is a pipeline and its layout.
type testPipeline struct {
	handle vkPipeline
	layout vkPipelineLayout
}

// The dynamic states of each test pipeline. They are the ones that the device of the package
// declares, so the tests record each command that sets one.
var testDynamicStates = []uint32{
	vkDynamicStateViewport, vkDynamicStateScissor, vkDynamicStateCullMode, vkDynamicStateFrontFace,
	vkDynamicStatePrimitiveTopology, vkDynamicStateDepthTestEnable, vkDynamicStateDepthWriteEnable,
	vkDynamicStateDepthCompareOp, vkDynamicStateStencilTestEnable, vkDynamicStateStencilOp,
	vkDynamicStateStencilCompareMask, vkDynamicStateStencilWriteMask, vkDynamicStateStencilReference,
}

// newPipeline compiles the shaders and creates the pipeline for dynamic rendering.
func (e *testEnv) newPipeline(desc pipelineDesc) *testPipeline {
	e.t.Helper()
	vsCode, vsName := compileWGSL(e.t, desc.wgsl, ir.StageVertex, "vs")
	var extra []spirv.Capability
	if desc.nanPreserve {
		extra = append(extra, spvCapabilitySignedZeroInfNanPreserve)
	}
	fsCode, fsName := compileWGSL(e.t, desc.wgsl, ir.StageFragment, "fs", extra...)
	if desc.nanPreserve {
		fsCode = addSignedZeroInfNanPreserve(e.t, fsCode)
	}
	vsModule, err := e.dev.createShaderModule(vsCode)
	e.check(err)
	defer e.dev.destroyShaderModule(vsModule)
	fsModule, err := e.dev.createShaderModule(fsCode)
	e.check(err)
	defer e.dev.destroyShaderModule(fsModule)

	layout, err := e.dev.createPipelineLayout(&vkPipelineLayoutCreateInfo{
		sType:          vkStructureTypePipelineLayoutCreateInfo,
		setLayoutCount: uint32(len(desc.setLayouts)),
		pSetLayouts:    slicePointer(desc.setLayouts),
	})
	e.check(err)
	e.t.Cleanup(func() { e.dev.destroyPipelineLayout(layout) })

	vsEntry, fsEntry := cString(vsName), cString(fsName)
	stages := []vkPipelineShaderStageCreateInfo{
		{sType: vkStructureTypePipelineShaderStageCreateInfo, stage: vkShaderStageVertexBit, module: vsModule, pName: slicePointer(vsEntry)},
		{sType: vkStructureTypePipelineShaderStageCreateInfo, stage: vkShaderStageFragmentBit, module: fsModule, pName: slicePointer(fsEntry)},
	}
	vertexInput := &vkPipelineVertexInputStateCreateInfo{
		sType:                           vkStructureTypePipelineVertexInputStateCreateInfo,
		vertexBindingDescriptionCount:   uint32(len(desc.bindings)),
		pVertexBindingDescriptions:      slicePointer(desc.bindings),
		vertexAttributeDescriptionCount: uint32(len(desc.attributes)),
		pVertexAttributeDescriptions:    slicePointer(desc.attributes),
	}
	if len(desc.divisors) != 0 {
		vertexInput.pNext = unsafe.Pointer(&vkPipelineVertexInputDivisorStateCreateInfo{
			sType:                     vkStructureTypePipelineVertexInputDivisorStateCreateInfoEXT,
			vertexBindingDivisorCount: uint32(len(desc.divisors)),
			pVertexBindingDivisors:    slicePointer(desc.divisors),
		})
	}
	blend := []vkPipelineColorBlendAttachmentState{{
		colorWriteMask: vkColorComponentRBit | vkColorComponentGBit | vkColorComponentBBit | vkColorComponentABit,
	}}
	if desc.additive {
		blend[0].blendEnable = vkTrue
		blend[0].srcColorBlendFactor, blend[0].dstColorBlendFactor, blend[0].colorBlendOp = vkBlendFactorOne, vkBlendFactorOne, vkBlendOpAdd
		blend[0].srcAlphaBlendFactor, blend[0].dstAlphaBlendFactor, blend[0].alphaBlendOp = vkBlendFactorOne, vkBlendFactorOne, vkBlendOpAdd
	}
	// The stride is a dynamic state only with a vertex buffer: the layer requires of such a pipeline
	// that vkCmdBindVertexBuffers2 gave the strides, and a pipeline without a buffer binds none.
	dynamicStates := slices.Clone(testDynamicStates)
	if len(desc.bindings) != 0 {
		dynamicStates = append(dynamicStates, vkDynamicStateVertexInputBindingStride)
	}
	colorFormats := []vkFormat{desc.colorFormat}
	info := &vkGraphicsPipelineCreateInfo{
		sType: vkStructureTypeGraphicsPipelineCreateInfo,
		pNext: unsafe.Pointer(&vkPipelineRenderingCreateInfo{
			sType:                   vkStructureTypePipelineRenderingCreateInfo,
			colorAttachmentCount:    uint32(len(colorFormats)),
			pColorAttachmentFormats: slicePointer(colorFormats),
			depthAttachmentFormat:   desc.depthFormat,
			stencilAttachmentFormat: desc.depthFormat,
		}),
		stageCount:        uint32(len(stages)),
		pStages:           slicePointer(stages),
		pVertexInputState: unsafe.Pointer(vertexInput),
		pInputAssemblyState: unsafe.Pointer(&vkPipelineInputAssemblyStateCreateInfo{
			sType:                  vkStructureTypePipelineInputAssemblyStateCreateInfo,
			topology:               desc.topology,
			primitiveRestartEnable: vkBool(desc.restart),
		}),
		pViewportState: unsafe.Pointer(&vkPipelineViewportStateCreateInfo{
			sType:         vkStructureTypePipelineViewportStateCreateInfo,
			viewportCount: 1,
			scissorCount:  1,
		}),
		pRasterizationState: unsafe.Pointer(&vkPipelineRasterizationStateCreateInfo{
			sType:       vkStructureTypePipelineRasterizationStateCreateInfo,
			polygonMode: vkPolygonModeFill,
			lineWidth:   1,
		}),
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
			dynamicStateCount: uint32(len(dynamicStates)),
			pDynamicStates:    slicePointer(dynamicStates),
		}),
		layout:            layout,
		basePipelineIndex: -1,
	}
	handle, err := e.dev.createGraphicsPipeline(0, info)
	e.check(err)
	e.t.Cleanup(func() { e.dev.destroyPipeline(handle) })
	return &testPipeline{handle: handle, layout: layout}
}

// setState records each dynamic state of a test pipeline: a viewport of the whole image with a
// negative height, as the device of the package sets it, a scissor of the whole image, no culling
// with counterclockwise front faces, and the depth and stencil tests off.
func (e *testEnv) setState(cb vkCommandBuffer, img *testImage, topology uint32) {
	e.dev.cmdSetViewport(cb, &vkViewport{y: float32(img.h), width: float32(img.w), height: -float32(img.h), maxDepth: 1})
	e.dev.cmdSetScissor(cb, &vkRect2D{extent: vkExtent2D{width: img.w, height: img.h}})
	e.dev.cmdSetCullMode(cb, vkCullModeNone)
	e.dev.cmdSetFrontFace(cb, vkFrontFaceCounterClockwise)
	e.dev.cmdSetPrimitiveTopology(cb, topology)
	e.dev.cmdSetDepthTestEnable(cb, false)
	e.dev.cmdSetDepthWriteEnable(cb, false)
	e.dev.cmdSetDepthCompareOp(cb, vkCompareOpAlways)
	e.dev.cmdSetStencilTestEnable(cb, false)
	e.dev.cmdSetStencilOp(cb, vkStencilFaceFrontAndBack, vkStencilOpKeep, vkStencilOpKeep, vkStencilOpKeep, vkCompareOpAlways)
	e.dev.cmdSetStencilCompareMask(cb, vkStencilFaceFrontAndBack, 0xFF)
	e.dev.cmdSetStencilWriteMask(cb, vkStencilFaceFrontAndBack, 0xFF)
	e.dev.cmdSetStencilReference(cb, vkStencilFaceFrontAndBack, 0)
}

// render clears the color image, runs draw inside one rendering into it, and returns the texels,
// which have texelSize bytes each. prepare records before the rendering, and it can be nil. With a
// depth image, a vkCmdClearDepthStencilImage sets its depth to 1 and its stencil to 0 before.
//
// The commands follow the rules that the synchronization validation checks: a barrier before each
// change of the use of an image, and one from the copy to the read of the host.
func (e *testEnv) render(color *testImage, clear vkClearValue, depth *testImage, texelSize int, prepare, draw func(cb vkCommandBuffer)) []byte {
	e.t.Helper()
	staging := e.newBuffer(int(color.w*color.h)*texelSize, vkBufferUsageTransferDstBit)
	e.submit(func(cb vkCommandBuffer) {
		if prepare != nil {
			prepare(cb)
		}
		e.imageBarrier(cb, color, accessNone, accessColorTarget)
		info := &vkRenderingInfo{
			sType:                vkStructureTypeRenderingInfo,
			renderArea:           vkRect2D{extent: vkExtent2D{width: color.w, height: color.h}},
			layerCount:           1,
			colorAttachmentCount: 1,
			pColorAttachments: unsafe.Pointer(&vkRenderingAttachmentInfo{
				sType:       vkStructureTypeRenderingAttachmentInfo,
				imageView:   color.view,
				imageLayout: vkImageLayoutColorAttachmentOptimal,
				loadOp:      vkAttachmentLoadOpClear,
				storeOp:     vkAttachmentStoreOpStore,
				clearValue:  clear,
			}),
		}
		if depth != nil {
			e.imageBarrier(cb, depth, accessNone, accessTransferWrite)
			far := clearDepthStencil(1, 0)
			e.dev.cmdClearDepthStencilImage(cb, depth.handle, vkImageLayoutTransferDstOptimal, &far,
				[]vkImageSubresourceRange{{aspectMask: depth.aspect, levelCount: 1, layerCount: 1}})
			e.imageBarrier(cb, depth, accessTransferWrite, accessDepthTarget)
			attachment := &vkRenderingAttachmentInfo{
				sType:       vkStructureTypeRenderingAttachmentInfo,
				imageView:   depth.view,
				imageLayout: vkImageLayoutDepthStencilAttachmentOptimal,
				loadOp:      vkAttachmentLoadOpLoad,
				storeOp:     vkAttachmentStoreOpStore,
			}
			info.pDepthAttachment, info.pStencilAttachment = unsafe.Pointer(attachment), unsafe.Pointer(attachment)
		}
		e.dev.cmdBeginRendering(cb, info)
		draw(cb)
		e.dev.cmdEndRendering(cb)

		e.imageBarrier(cb, color, accessColorTarget, accessTransferRead)
		e.dev.cmdCopyImageToBuffer(cb, color.handle, vkImageLayoutTransferSrcOptimal, staging.handle, []vkBufferImageCopy{{
			imageSubresource: vkImageSubresourceLayers{aspectMask: vkImageAspectColorBit, layerCount: 1},
			imageExtent:      vkExtent3D{width: color.w, height: color.h, depth: 1},
		}})
		e.bufferBarrier(cb, staging, accessTransferWrite, accessHostRead)
	})
	return e.read(staging)
}

// abiStruct pairs a structure of the package with its C structure.
type abiStruct struct {
	cName string  // name in <vulkan/vulkan.h>
	value any     // zero value of the Go structure
	size  uintptr // sizeof on 64-bit Linux
	sType string  // name of the VkStructureType of the structure, or ""
}

// abiConstant pairs a constant of the package with its C name. The value is the constant as a
// signed 64-bit integer, so an all-ones 64-bit constant is -1.
type abiConstant struct {
	cName string
	value int64
}

// The constants that the package writes by hand, not from the list of the header.
var abiManualConstants = []abiConstant{
	{"VK_API_VERSION_1_0", int64(vkAPIVersion1_0)},
	{"VK_API_VERSION_1_3", int64(vkAPIVersion1_3)},
	{"VK_TRUE", int64(vkTrue)},
	{"VK_FALSE", int64(vkFalse)},
	{"VK_WHOLE_SIZE", -1}, // vkWholeSize
	{"VK_QUEUE_FAMILY_IGNORED", int64(vkQueueFamilyIgnored)},
	{"VK_REMAINING_MIP_LEVELS", int64(vkRemainingMipLevels)},
	{"VK_REMAINING_ARRAY_LAYERS", int64(vkRemainingArrayLayers)},
	{"VK_ATTACHMENT_UNUSED", int64(vkAttachmentUnused)},
}

// The scalar types and the union that have no structure in abiStructs.
var abiSizes = []struct {
	cName string
	size  uintptr
}{
	{"VkBool32", unsafe.Sizeof(vkBool32(0))},
	{"VkResult", unsafe.Sizeof(vkResult(0))},
	{"VkDeviceSize", unsafe.Sizeof(vkDeviceSize(0))},
	{"VkStructureType", unsafe.Sizeof(vkStructureType(0))},
	{"VkFormat", unsafe.Sizeof(vkFormat(0))},
	{"VkFlags", unsafe.Sizeof(uint32(0))},
	{"VkPipelineStageFlags2", unsafe.Sizeof(uint64(0))},
	{"VkAccessFlags2", unsafe.Sizeof(uint64(0))},
	{"VkClearValue", unsafe.Sizeof(vkClearValue{})},
	{"VkClearColorValue", unsafe.Sizeof(vkClearValue{})},
	{"VkInstance", unsafe.Sizeof(vkInstance(0))},
	{"VkPhysicalDevice", unsafe.Sizeof(vkPhysicalDevice(0))},
	{"VkDevice", unsafe.Sizeof(vkDevice(0))},
	{"VkQueue", unsafe.Sizeof(vkQueue(0))},
	{"VkCommandBuffer", unsafe.Sizeof(vkCommandBuffer(0))},
	{"VkBuffer", unsafe.Sizeof(vkBuffer(0))},
	{"VkImage", unsafe.Sizeof(vkImage(0))},
	{"VkImageView", unsafe.Sizeof(vkImageView(0))},
	{"VkDeviceMemory", unsafe.Sizeof(vkDeviceMemory(0))},
	{"VkSampler", unsafe.Sizeof(vkSampler(0))},
	{"VkShaderModule", unsafe.Sizeof(vkShaderModule(0))},
	{"VkDescriptorSetLayout", unsafe.Sizeof(vkDescriptorSetLayout(0))},
	{"VkPipelineLayout", unsafe.Sizeof(vkPipelineLayout(0))},
	{"VkDescriptorPool", unsafe.Sizeof(vkDescriptorPool(0))},
	{"VkDescriptorSet", unsafe.Sizeof(vkDescriptorSet(0))},
	{"VkPipeline", unsafe.Sizeof(vkPipeline(0))},
	{"VkPipelineCache", unsafe.Sizeof(vkPipelineCache(0))},
	{"VkCommandPool", unsafe.Sizeof(vkCommandPool(0))},
	{"VkFence", unsafe.Sizeof(vkFence(0))},
	{"VkRenderPass", unsafe.Sizeof(vkRenderPass(0))},
	{"VkDebugUtilsMessengerEXT", unsafe.Sizeof(vkDebugUtilsMessengerEXT(0))},
	{"PFN_vkDebugUtilsMessengerCallbackEXT", unsafe.Sizeof(uintptr(0))},
}

// compileC compiles a C program with the C compiler of the machine to the file out and returns the
// messages of the compiler.
func compileC(program, out string) ([]byte, error) {
	cmd := exec.Command("cc", "-std=c11", "-Wall", "-Werror", "-x", "c", "-", "-o", out)
	cmd.Stdin = strings.NewReader(program)
	return cmd.CombinedOutput()
}

// TestABI compares the layout of each structure and the value of each constant of the package
// with <vulkan/vulkan.h>. The sizes of the table are checked on every machine. A C program checks
// the size of each structure, the offset and the size of each member, and each constant against
// the header: the compiler refuses the program for a difference, and the program itself reports
// the constants that the compiler cannot compare. Without a compiler and the header that part is
// skipped.
func TestABI(t *testing.T) {
	var c, run strings.Builder
	c.WriteString("#include <stddef.h>\n#include <stdio.h>\n#include <vulkan/vulkan.h>\n")
	assert := func(condition, what string) {
		fmt.Fprintf(&c, "_Static_assert(%s, \"%s\");\n", condition, what)
	}

	constants := map[string]int64{}
	for _, k := range slices.Concat(abiManualConstants, abiConstants) {
		if old, ok := constants[k.cName]; ok && old != k.value {
			t.Errorf("%s has the values %d and %d", k.cName, old, k.value)
		}
		constants[k.cName] = k.value
		if strings.HasPrefix(k.cName, "VK_PIPELINE_STAGE_2_") || strings.HasPrefix(k.cName, "VK_ACCESS_2_") {
			// The header declares a 64-bit flag as a static const variable, which is no constant
			// expression in C, so the program compares it when it runs.
			fmt.Fprintf(&run, "\tif ((long long)(%s) != %dLL) { printf(\"%s is %%lld, the package has %d\\n\", (long long)(%s)); bad = 1; }\n",
				k.cName, k.value, k.cName, k.value, k.cName)
			continue
		}
		assert(fmt.Sprintf("(long long)(%s) == %dLL", k.cName, k.value), k.cName)
	}
	for _, s := range abiSizes {
		assert(fmt.Sprintf("sizeof(%s) == %d", s.cName, s.size), "sizeof "+s.cName)
	}

	members := 0
	for _, s := range abiStructs {
		typ := reflect.TypeOf(s.value)
		if typ.Kind() != reflect.Struct {
			t.Errorf("%s: %v is not a structure", s.cName, typ)
			continue
		}
		if typ.Size() != s.size {
			t.Errorf("%s: %v has %d bytes, the C structure has %d", s.cName, typ, typ.Size(), s.size)
		}
		assert(fmt.Sprintf("sizeof(%s) == %d", s.cName, typ.Size()), "sizeof "+s.cName)
		for i := range typ.NumField() {
			f := typ.Field(i)
			// A member whose C name is a keyword of Go has an underscore after it.
			name := strings.TrimSuffix(f.Name, "_")
			assert(fmt.Sprintf("offsetof(%s, %s) == %d", s.cName, name, f.Offset), fmt.Sprintf("offsetof %s.%s", s.cName, name))
			assert(fmt.Sprintf("sizeof(((%s*)0)->%s) == %d", s.cName, name, f.Type.Size()), fmt.Sprintf("sizeof %s.%s", s.cName, name))
			members++
			if f.Type.Kind() == reflect.Pointer || f.Type.Kind() == reflect.Slice || f.Type.Kind() == reflect.String {
				t.Errorf("%s.%s is a %v: a pointer member must be an unsafe.Pointer", s.cName, name, f.Type)
			}
		}
		// A structure with a type has it first, with the chain after it.
		first := typ.Field(0)
		if hasType := first.Name == "sType"; hasType != (s.sType != "") {
			t.Errorf("%s: the first member is %s, and the structure type of the table is %q", s.cName, first.Name, s.sType)
		} else if hasType {
			if first.Type != reflect.TypeFor[vkStructureType]() || typ.Field(1).Name != "pNext" || typ.Field(1).Type != reflect.TypeFor[unsafe.Pointer]() {
				t.Errorf("%s: the structure does not start with sType and pNext", s.cName)
			}
			if _, ok := constants[s.sType]; !ok {
				t.Errorf("%s: the structure type %s is not a constant of the package", s.cName, s.sType)
			}
		}
	}
	t.Logf("%d structures with %d members, %d constants", len(abiStructs), members, len(constants))
	if t.Failed() {
		return
	}

	// The program is in the temporary directory of the test, which the test removes.
	program := t.TempDir() + "/abi"
	if out, err := compileC("#include <vulkan/vulkan.h>\nint main(void) { return 0; }\n", program); err != nil {
		unavailable(t, "no C compiler with <vulkan/vulkan.h>: %v\n%s", err, out)
	}
	fmt.Fprintf(&c, "int main(void) {\n\tint bad = 0;\n%s\treturn bad;\n}\n", run.String())
	if out, err := compileC(c.String(), program); err != nil {
		t.Fatalf("the package differs from <vulkan/vulkan.h>: %v\n%s", err, out)
	}
	if out, err := exec.Command(program).CombinedOutput(); err != nil {
		t.Errorf("the package differs from <vulkan/vulkan.h>: %v\n%s", err, out)
	}
}

// TestResultError checks the errors that vkResultError returns.
func TestResultError(t *testing.T) {
	if err := vkResultError("vkQueueSubmit2", vkSuccess); err != nil {
		t.Errorf("vkSuccess is the error %v", err)
	}
	sentinels := []error{errDeviceLost, errOutOfHostMemory, errOutOfDeviceMemory, errOutOfPoolMemory, errFragmentedPool, errors.ErrUnsupported}
	tests := []struct {
		res  vkResult
		want error // the one error of sentinels that matches, or nil
		text string
	}{
		{vkErrorDeviceLost, errDeviceLost, "vulkan: vkQueueSubmit2: VK_ERROR_DEVICE_LOST"},
		{vkErrorOutOfHostMemory, errOutOfHostMemory, "vulkan: vkQueueSubmit2: VK_ERROR_OUT_OF_HOST_MEMORY"},
		{vkErrorOutOfDeviceMemory, errOutOfDeviceMemory, "vulkan: vkQueueSubmit2: VK_ERROR_OUT_OF_DEVICE_MEMORY"},
		{vkErrorOutOfPoolMemory, errOutOfPoolMemory, "vulkan: vkQueueSubmit2: VK_ERROR_OUT_OF_POOL_MEMORY"},
		{vkErrorFragmentedPool, errFragmentedPool, "vulkan: vkQueueSubmit2: VK_ERROR_FRAGMENTED_POOL"},
		{vkErrorFeatureNotPresent, errors.ErrUnsupported, "vulkan: vkQueueSubmit2: VK_ERROR_FEATURE_NOT_PRESENT"},
		{vkErrorExtensionNotPresent, errors.ErrUnsupported, "vulkan: vkQueueSubmit2: VK_ERROR_EXTENSION_NOT_PRESENT"},
		{vkErrorIncompatibleDriver, errors.ErrUnsupported, "vulkan: vkQueueSubmit2: VK_ERROR_INCOMPATIBLE_DRIVER"},
		{vkErrorFormatNotSupported, errors.ErrUnsupported, "vulkan: vkQueueSubmit2: VK_ERROR_FORMAT_NOT_SUPPORTED"},
		{vkErrorLayerNotPresent, nil, "vulkan: vkQueueSubmit2: VK_ERROR_LAYER_NOT_PRESENT"},
		{vkErrorInitializationFailed, nil, "vulkan: vkQueueSubmit2: VK_ERROR_INITIALIZATION_FAILED"},
		{vkTimeout, nil, "vulkan: vkQueueSubmit2: VK_TIMEOUT"},
		{vkNotReady, nil, "vulkan: vkQueueSubmit2: VK_NOT_READY"},
		{vkIncomplete, nil, "vulkan: vkQueueSubmit2: VK_INCOMPLETE"},
		{vkResult(-12345), nil, "vulkan: vkQueueSubmit2: VkResult(-12345)"},
	}
	for _, tt := range tests {
		err := vkResultError("vkQueueSubmit2", tt.res)
		if err == nil {
			t.Errorf("%v is no error", tt.res)
			continue
		}
		if err.Error() != tt.text {
			t.Errorf("%v: the error is %q, want %q", tt.res, err, tt.text)
		}
		for _, sentinel := range sentinels {
			if got, want := errors.Is(fmt.Errorf("wrapped: %w", err), sentinel), sentinel == tt.want; got != want {
				t.Errorf("%v: errors.Is(%v) is %v, want %v", tt.res, sentinel, got, want)
			}
		}
	}
	// The result is the low half of the register, and the high half can hold anything.
	if got := resultOf(0xDEADBEEF_FFFFFFFC); got != vkErrorDeviceLost {
		t.Errorf("resultOf is %v, want VK_ERROR_DEVICE_LOST", got)
	}
}

// TestStrings checks the conversions between Go strings and C strings.
func TestStrings(t *testing.T) {
	if got := cString("abc"); !bytes.Equal(got, []byte{'a', 'b', 'c', 0}) {
		t.Errorf("cString is %q", got)
	}
	if got := goString(nil); got != "" {
		t.Errorf("goString(nil) is %q", got)
	}
	if got := goString(unsafe.Pointer(unsafe.SliceData(cString("VUID-1")))); got != "VUID-1" {
		t.Errorf("goString is %q", got)
	}
	long := bytes.Repeat([]byte{'x'}, maxCString+10)
	if got := goString(unsafe.Pointer(unsafe.SliceData(long))); len(got) != maxCString {
		t.Errorf("goString read %d bytes, want the limit %d", len(got), maxCString)
	}
	if got := fixedString([]byte{'a', 'b', 0, 'c'}); got != "ab" {
		t.Errorf("fixedString is %q", got)
	}
	if got := fixedString([]byte{'a', 'b'}); got != "ab" {
		t.Errorf("fixedString without NUL is %q", got)
	}
	if slicePointer([]uint32{}) != nil || slicePointer([]uint32(nil)) != nil {
		t.Error("slicePointer of an empty slice is not nil")
	}
	if !versionAtLeast(vkAPIVersion1_3|275, vkAPIVersion1_3) || versionAtLeast(1<<22|2<<12|999, vkAPIVersion1_3) ||
		!versionAtLeast(1<<22|4<<12, vkAPIVersion1_3) || versionAtLeast(1<<29|vkAPIVersion1_3, vkAPIVersion1_3) {
		t.Error("versionAtLeast is wrong")
	}
	if got := versionString(1<<22 | 3<<12 | 275); got != "1.3.275" {
		t.Errorf("versionString is %q", got)
	}
}

// callbackData returns the data of a debug callback with the name and the text. The two strings
// stay alive with the structure.
func callbackData(id, text string) *vkDebugUtilsMessengerCallbackDataEXT {
	return &vkDebugUtilsMessengerCallbackDataEXT{
		sType:           vkStructureTypeDebugUtilsMessengerCallbackDataEXT,
		pMessageIdName:  unsafe.Pointer(unsafe.SliceData(cString(id))),
		messageIdNumber: 7,
		pMessage:        unsafe.Pointer(unsafe.SliceData(cString(text))),
	}
}

// fakeReporter records what assertNoValidationErrors reports.
type fakeReporter struct {
	errors, logs []string
}

func (f *fakeReporter) Helper() {}
func (f *fakeReporter) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}
func (f *fakeReporter) Logf(format string, args ...any) {
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}

// TestDebugCallback checks the one debug callback of the process without Vulkan: it finds the log
// of its key, it works when C code calls it, on several threads at once, and after the release of
// a log, and it does not let a panic cross into C.
func TestDebugCallback(t *testing.T) {
	const errorBit, warningBit, infoBit = vkDebugUtilsMessageSeverityErrorBitEXT, vkDebugUtilsMessageSeverityWarningBitEXT, vkDebugUtilsMessageSeverityInfoBitEXT
	a, b := newValidationLog(), newValidationLog()
	defer b.release()
	if a.key == 0 || b.key == 0 || a.key == b.key {
		t.Fatalf("the keys of two logs are %d and %d", a.key, b.key)
	}
	callback := debugCallback()
	if callback == 0 || callback != debugCallback() || a.messengerInfo().pfnUserCallback != callback || b.messengerInfo().pfnUserCallback != callback {
		t.Fatal("the process has more than one debug callback")
	}
	if got := a.messengerInfo().pUserData; got != a.key {
		t.Errorf("the user data of the messenger is %d, want the key %d", got, a.key)
	}

	// call runs the callback as Vulkan does: through its C address.
	call := func(severity uint32, data *vkDebugUtilsMessengerCallbackDataEXT, key uintptr) {
		t.Helper()
		r, _, _ := purego.SyscallN(callback, uintptr(severity), vkDebugUtilsMessageTypeValidationBitEXT, uintptr(unsafe.Pointer(data)), key)
		if uint32(r) != uint32(vkFalse) {
			t.Errorf("the callback returned %d, want VK_FALSE", uint32(r))
		}
	}
	call(errorBit, callbackData("VUID-a", "first\n  error"), a.key)
	call(warningBit, callbackData("WARN-a", "a warning"), a.key)
	call(infoBit, callbackData("INFO-a", "not kept"), a.key)
	call(errorBit, callbackData("VUID-b", "error of b"), b.key)
	call(errorBit, nil, a.key)                              // no data
	call(errorBit, callbackData("VUID-x", "no log"), 1<<40) // a key without a log

	errorsA, n := a.takeErrors()
	if n != 1 || len(errorsA) != 1 || errorsA[0].id != "VUID-a" || errorsA[0].text != "first\n  error" || errorsA[0].number != 7 ||
		errorsA[0].severity != errorBit || errorsA[0].types != vkDebugUtilsMessageTypeValidationBitEXT {
		t.Errorf("the errors of a are %d: %+v", n, errorsA)
	}
	if again, n := a.takeErrors(); n != 0 || len(again) != 0 {
		t.Errorf("takeErrors did not forget the errors: %d", n)
	}
	if warnings, n := a.takeWarnings(); n != 1 || len(warnings) != 1 || warnings[0].id != "WARN-a" {
		t.Errorf("the warnings of a are %d: %+v", n, warnings)
	}
	if got := errorsA[0].String(); got != "error [VUID-a]: first\n  error" {
		t.Errorf("the message is %q", got)
	}

	// The errors of b reach a test through the instance of the log.
	in := &instance{validation: true, log: b}
	fake := &fakeReporter{}
	call(warningBit, callbackData("WARN-b", "warning of b"), b.key)
	assertNoValidationErrors(fake, in)
	if len(fake.errors) != 1 || fake.errors[0] != "vulkan validation error [VUID-b]: error of b" || len(fake.logs) != 1 {
		t.Errorf("assertNoValidationErrors reported %q and logged %q", fake.errors, fake.logs)
	}
	fake = &fakeReporter{}
	assertNoValidationErrors(fake, in)
	if len(fake.errors) != 0 {
		t.Errorf("assertNoValidationErrors reported the same errors twice: %q", fake.errors)
	}
	// An instance that was to validate and has no log fails the test, and so does no instance.
	for _, bad := range []*instance{nil, {validation: true}} {
		fake = &fakeReporter{}
		assertNoValidationErrors(fake, bad)
		if len(fake.errors) != 1 {
			t.Errorf("assertNoValidationErrors accepted the instance %+v: %q", bad, fake.errors)
		}
	}
	fake = &fakeReporter{}
	assertNoValidationErrors(fake, &instance{})
	if len(fake.errors) != 0 {
		t.Errorf("assertNoValidationErrors refused an instance without validation: %q", fake.errors)
	}

	// The log keeps a limited number of messages and counts the rest.
	for range maxValidationMessages + 5 {
		call(errorBit, callbackData("VUID-many", "again"), b.key)
	}
	fake = &fakeReporter{}
	assertNoValidationErrors(fake, in)
	if want := maxReportedErrors + 1; len(fake.errors) != want {
		t.Errorf("assertNoValidationErrors reported %d lines for %d errors, want %d", len(fake.errors), maxValidationMessages+5, want)
	} else if last := fake.errors[want-1]; last != fmt.Sprintf("vulkan validation: %d more errors", maxValidationMessages+5-maxReportedErrors) {
		t.Errorf("the last line is %q", last)
	}

	// Several threads report at once, to two logs.
	const threads, each = 8, 200
	var wg sync.WaitGroup
	for i := range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l := a
			if i%2 == 1 {
				l = b
			}
			data := callbackData("VUID-thread", "concurrent")
			for range each {
				purego.SyscallN(callback, errorBit, vkDebugUtilsMessageTypeValidationBitEXT, uintptr(unsafe.Pointer(data)), l.key)
				l.takeWarnings()
			}
		}()
	}
	wg.Wait()
	for _, l := range []*validationLog{a, b} {
		if kept, n := l.takeErrors(); n != threads/2*each || len(kept) != maxValidationMessages {
			t.Errorf("a log has %d errors and kept %d, want %d and %d", n, len(kept), threads/2*each, maxValidationMessages)
		}
	}

	// A callback after the release of its log does nothing.
	a.release()
	call(errorBit, callbackData("VUID-late", "after release"), a.key)
	if _, n := a.takeErrors(); n != 0 {
		t.Errorf("a released log got %d errors", n)
	}
	a.release() // a second release does nothing

	// A fault inside the callback is a panic that the callback recovers from: it must not unwind
	// into the C code that called it. The message here is in memory that no one may read.
	page, err := syscall.Mmap(-1, 0, os.Getpagesize(), syscall.PROT_NONE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Munmap(page)
	func() {
		defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
		data := &vkDebugUtilsMessengerCallbackDataEXT{pMessage: unsafe.Pointer(unsafe.SliceData(page))}
		if got := debugTrampoline(errorBit, 0, data, b.key); got != uint32(vkFalse) {
			t.Errorf("the callback returned %d after a panic, want VK_FALSE", got)
		}
	}()
	if _, n := b.takeErrors(); n != 0 {
		t.Errorf("the callback recorded %d errors of a message that it could not read", n)
	}
	fake = &fakeReporter{}
	assertNoValidationErrors(fake, in)
	if len(fake.errors) != 1 || !strings.Contains(fake.errors[0], "recovered from 1 panics") {
		t.Errorf("assertNoValidationErrors did not report the panic of the callback: %q", fake.errors)
	}
	if n := debugPanics.Load(); n != 0 {
		t.Errorf("the panic counter is %d after the report", n)
	}
}

// TestMissingLayer checks that an instance with a layer that is not installed fails, and that the
// failure does not look like a system without Vulkan: a caller that asked for validation must
// not skip it.
func TestMissingLayer(t *testing.T) {
	testLibrary(t)
	in, err := newInstance(instanceOptions{layers: []string{"VK_LAYER_GGFX_not_installed"}})
	if err == nil {
		in.destroy()
		t.Fatal("newInstance accepted a layer that is not installed")
	}
	if errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), "VK_LAYER_GGFX_not_installed") {
		t.Errorf("the error is %v", err)
	}
	if _, err := newInstance(instanceOptions{validateSync: true}); err == nil {
		t.Error("newInstance accepted the synchronization validation without the layer")
	}
	// Two instances at once, and an instance without validation, have no log to mix up.
	plain, err := newInstance(instanceOptions{})
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			unavailable(t, "%v", err)
		}
		t.Fatal(err)
	}
	defer plain.destroy()
	if plain.log != nil || plain.messenger != 0 || plain.fn.createDebugUtilsMessengerEXT != 0 {
		t.Error("an instance without validation has a debug messenger")
	}
	unused := newValidationLog()
	defer unused.release()
	if _, err := plain.createDebugUtilsMessenger(unused); err == nil {
		t.Error("createDebugUtilsMessenger worked without the extension")
	}
	if !versionAtLeast(plain.version, vkAPIVersion1_3) {
		t.Errorf("the loader has Vulkan %s", versionString(plain.version))
	}
}

// TestValidationSelfTest breaks one rule of Vulkan on purpose, a viewport of the width 0, and
// checks that the debug messenger gets the error of the validation layer and that
// assertNoValidationErrors fails a test for it. Without this test, a layer that does not run
// would look like a program without errors.
func TestValidationSelfTest(t *testing.T) {
	e := newTestEnv(t, true)
	if e.in.log == nil || e.in.messenger == 0 {
		t.Fatal("the instance has no debug messenger")
	}
	assertNoValidationErrors(t, e.in) // the creation of the device reported nothing

	const vuid = "VUID-VkViewport-width-01770"
	cb := e.record(func(cb vkCommandBuffer) {
		e.dev.cmdSetViewport(cb, &vkViewport{width: 0, height: 1, maxDepth: 1})
	})
	found, n := e.in.log.takeErrors()
	if n == 0 {
		t.Fatalf("the validation layer reported nothing for a viewport of the width 0")
	}
	if !slices.ContainsFunc(found, func(m validationMessage) bool { return strings.Contains(m.id, vuid) && m.text != "" }) {
		t.Errorf("no error has the name %s: %v", vuid, found)
	}

	// The same mistake again, now through the helper that the tests of the device use.
	e.dev.cmdSetViewport(cb, &vkViewport{width: 0, height: 1, maxDepth: 1})
	fake := &fakeReporter{}
	assertNoValidationErrors(fake, e.in)
	if len(fake.errors) == 0 || !strings.Contains(fake.errors[0], vuid) {
		t.Errorf("assertNoValidationErrors did not fail for the viewport: %q", fake.errors)
	}
	e.check(e.dev.resetCommandPool(e.pool, vkCommandPoolResetReleaseResourcesBit))
}

// TestValidationSync checks that the instance of the tests runs the synchronization validation:
// a copy that reads a buffer right after a fill of it, without a barrier, is an error.
func TestValidationSync(t *testing.T) {
	e := newTestEnv(t, true)
	src := e.newBuffer(64, vkBufferUsageTransferSrcBit|vkBufferUsageTransferDstBit)
	dst := e.newBuffer(64, vkBufferUsageTransferDstBit)
	e.record(func(cb vkCommandBuffer) {
		e.dev.cmdFillBuffer(cb, src.handle, 0, 64, 0x01020304)
		e.dev.cmdCopyBuffer(cb, src.handle, dst.handle, []vkBufferCopy{{size: 64}})
	})
	found, n := e.in.log.takeErrors()
	if n == 0 {
		t.Fatal("the synchronization validation reported nothing for a read after a write without a barrier")
	}
	if !slices.ContainsFunc(found, func(m validationMessage) bool { return strings.Contains(m.id, "SYNC-HAZARD-READ-AFTER-WRITE") }) {
		t.Errorf("no error is SYNC-HAZARD-READ-AFTER-WRITE: %v", found)
	}
	e.check(e.dev.resetCommandPool(e.pool, 0))

	// The same two commands with the barrier between them are correct.
	e.submit(func(cb vkCommandBuffer) {
		e.dev.cmdFillBuffer(cb, src.handle, 0, 64, 0x01020304)
		e.bufferBarrier(cb, src, accessTransferWrite, accessTransferRead)
		e.dev.cmdCopyBuffer(cb, src.handle, dst.handle, []vkBufferCopy{{size: 64}})
		e.bufferBarrier(cb, dst, accessTransferWrite, accessHostRead)
	})
	if got := e.read(dst); !bytes.Equal(got, bytes.Repeat([]byte{4, 3, 2, 1}, 16)) {
		t.Errorf("the copy of the filled buffer is % x", got)
	}
}

// TestCheckPhysicalDevice checks that the device of the tests passes the requirements of the
// package, and that a device that lacks one of them fails with errors.ErrUnsupported and the name
// of what it lacks.
func TestCheckPhysicalDevice(t *testing.T) {
	e := newTestEnv(t, false)
	p := e.info
	if err := p.check(); err != nil {
		t.Fatal(err)
	}
	if p.name == "" || p.handle == 0 || len(p.queueFamilies) == 0 || p.memory.memoryTypeCount == 0 || p.memory.memoryHeapCount == 0 {
		t.Errorf("the description of the device is incomplete: %q, %d queue families, %d memory types", p.name, len(p.queueFamilies), p.memory.memoryTypeCount)
	}
	if p.properties12.sType != vkStructureTypePhysicalDeviceVulkan12Properties || p.features13.sType != vkStructureTypePhysicalDeviceVulkan13Features {
		t.Error("the device did not fill the structures of Vulkan 1.2 and 1.3")
	}
	if p.properties12.pNext != nil || p.features12.pNext != nil || p.features13.pNext != nil || p.divisorFeatures.pNext != nil ||
		p.listRestartFeatures.pNext != nil || p.lineFeatures.pNext != nil {
		t.Error("the description keeps a chain of the query")
	}
	if got := fixedString(p.properties12.driverName[:]); got == "" {
		t.Error("the driver has no name")
	}
	t.Logf("driver %s %s, type %d, maxVertexAttribDivisor %d, Bresenham lines %v, software %v",
		fixedString(p.properties12.driverName[:]), fixedString(p.properties12.driverInfo[:]), p.deviceType, p.maxVertexAttribDivisor, p.bresenhamLines(), p.software())
	if e.dev.lines != p.bresenhamLines() || slices.Contains(e.dev.extensions, lineRasterizationExtension) != p.bresenhamLines() {
		t.Errorf("the device enabled the extensions %v, and Bresenham lines are %v", e.dev.extensions, p.bresenhamLines())
	}
	if _, ok := p.memoryType(^uint32(0), vkMemoryPropertyHostVisibleBit); !ok {
		t.Error("the device has no host visible memory")
	}
	if _, ok := p.memoryType(0, 0); ok {
		t.Error("memoryType found a type in an empty set")
	}

	tests := []struct {
		name   string
		change func(p *physicalDeviceInfo)
	}{
		{"Vulkan 1.2", func(p *physicalDeviceInfo) { p.apiVersion = 1<<22 | 2<<12 | 300 }},
		{"a graphics queue family", func(p *physicalDeviceInfo) {
			p.queueFamilies = []vkQueueFamilyProperties{{queueFlags: vkQueueComputeBit | vkQueueTransferBit, queueCount: 1}}
		}},
		{"dynamicRendering", func(p *physicalDeviceInfo) { p.features13.dynamicRendering = vkFalse }},
		{"synchronization2", func(p *physicalDeviceInfo) { p.features13.synchronization2 = vkFalse }},
		{"shaderDemoteToHelperInvocation", func(p *physicalDeviceInfo) { p.features13.shaderDemoteToHelperInvocation = vkFalse }},
		{"robustBufferAccess", func(p *physicalDeviceInfo) { p.features.robustBufferAccess = vkFalse }},
		{"fullDrawIndexUint32", func(p *physicalDeviceInfo) { p.features.fullDrawIndexUint32 = vkFalse }},
		{"shaderSignedZeroInfNanPreserveFloat32", func(p *physicalDeviceInfo) { p.properties12.shaderSignedZeroInfNanPreserveFloat32 = vkFalse }},
		{vertexAttributeDivisorKHRExtension + " or " + vertexAttributeDivisorEXTExtension, func(p *physicalDeviceInfo) {
			p.extensions = slices.DeleteFunc(slices.Clone(p.extensions), func(s string) bool {
				return s == vertexAttributeDivisorKHRExtension || s == vertexAttributeDivisorEXTExtension
			})
		}},
		{"vertexAttributeInstanceRateDivisor", func(p *physicalDeviceInfo) { p.divisorFeatures.vertexAttributeInstanceRateDivisor = vkFalse }},
		{"maxVertexAttribDivisor is 65535", func(p *physicalDeviceInfo) { p.maxVertexAttribDivisor = 65535 }},
		{primitiveTopologyListRestartExtension, func(p *physicalDeviceInfo) {
			p.extensions = slices.DeleteFunc(slices.Clone(p.extensions), func(s string) bool { return s == primitiveTopologyListRestartExtension })
		}},
		{"primitiveTopologyListRestart", func(p *physicalDeviceInfo) { p.listRestartFeatures.primitiveTopologyListRestart = vkFalse }},
		{"maxImageDimension2D is 8191", func(p *physicalDeviceInfo) { p.properties.limits.maxImageDimension2D = 8191 }},
		{"maxFramebufferWidth is 4096", func(p *physicalDeviceInfo) { p.properties.limits.maxFramebufferWidth = 4096 }},
		{"maxFramebufferHeight is 4096", func(p *physicalDeviceInfo) { p.properties.limits.maxFramebufferHeight = 4096 }},
		{"maxViewportDimensions[0] is 4096", func(p *physicalDeviceInfo) { p.properties.limits.maxViewportDimensions[0] = 4096 }},
		{"maxViewportDimensions[1] is 4096", func(p *physicalDeviceInfo) { p.properties.limits.maxViewportDimensions[1] = 4096 }},
		{"maxUniformBufferRange is 65535", func(p *physicalDeviceInfo) { p.properties.limits.maxUniformBufferRange = 65535 }},
		{"maxBoundDescriptorSets is 1", func(p *physicalDeviceInfo) { p.properties.limits.maxBoundDescriptorSets = 1 }},
		{"maxPerStageDescriptorSamplers is 15", func(p *physicalDeviceInfo) { p.properties.limits.maxPerStageDescriptorSamplers = 15 }},
		{"maxPerStageDescriptorSampledImages is 15", func(p *physicalDeviceInfo) { p.properties.limits.maxPerStageDescriptorSampledImages = 15 }},
		{"maxDescriptorSetUniformBuffersDynamic is 1", func(p *physicalDeviceInfo) { p.properties.limits.maxDescriptorSetUniformBuffersDynamic = 1 }},
		{"maxVertexInputBindings is 15", func(p *physicalDeviceInfo) { p.properties.limits.maxVertexInputBindings = 15 }},
		{"maxVertexInputAttributes is 15", func(p *physicalDeviceInfo) { p.properties.limits.maxVertexInputAttributes = 15 }},
		{"maxVertexInputAttributeOffset is 2046", func(p *physicalDeviceInfo) { p.properties.limits.maxVertexInputAttributeOffset = 2046 }},
		{"maxVertexInputBindingStride is 2047", func(p *physicalDeviceInfo) { p.properties.limits.maxVertexInputBindingStride = 2047 }},
	}
	for _, tt := range tests {
		lacking := *p
		tt.change(&lacking)
		err := lacking.check()
		if err == nil || !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), tt.name) || !strings.Contains(err.Error(), p.name) {
			t.Errorf("a device without %s: the error is %v", tt.name, err)
		}
		if _, err := e.in.newDevice(&lacking); err == nil {
			t.Fatalf("newDevice accepted a device without %s", tt.name)
		}
	}
	// Two things that lack are both in the error.
	lacking := *p
	lacking.features13.synchronization2, lacking.properties.limits.maxBoundDescriptorSets = vkFalse, 1
	if err := lacking.check(); err == nil || !strings.Contains(err.Error(), "synchronization2; maxBoundDescriptorSets is 1 and must be at least 2") {
		t.Errorf("the error of two lacks is %v", err)
	}
	// A device with only the older divisor extension works.
	older := *p
	older.extensions = append(slices.DeleteFunc(slices.Clone(p.extensions), func(s string) bool { return s == vertexAttributeDivisorKHRExtension }), vertexAttributeDivisorEXTExtension)
	if err := older.check(); err != nil || older.divisorExtension() != vertexAttributeDivisorEXTExtension {
		t.Errorf("a device with %s: %v, %q", vertexAttributeDivisorEXTExtension, err, older.divisorExtension())
	}
}

// TestDeviceObjects creates and destroys the objects that the render tests do not need, and checks
// the queries of formats, the fences, and the pools.
func TestDeviceObjects(t *testing.T) {
	e := newTestEnv(t, false)
	dev, in, pd := e.dev, e.in, e.info.handle

	// Formats. Each device has RGBA8 as a color target, and one of the two depth and stencil formats.
	rgba := in.formatProperties(pd, vkFormatR8G8B8A8Unorm)
	const colorFeatures = vkFormatFeatureColorAttachmentBit | vkFormatFeatureSampledImageBit | vkFormatFeatureColorAttachmentBlendBit
	if rgba.optimalTilingFeatures&colorFeatures != colorFeatures {
		t.Errorf("the features of RGBA8 are %#x", rgba.optimalTilingFeatures)
	}
	if got := in.formatProperties(pd, vkFormatR32G32B32Sfloat).bufferFeatures; got&vkFormatFeatureVertexBufferBit == 0 {
		t.Errorf("RGB32F is no vertex format: %#x", got)
	}
	d24 := in.formatProperties(pd, vkFormatD24UnormS8Uint).optimalTilingFeatures&vkFormatFeatureDepthStencilAttachmentBit != 0
	d32 := in.formatProperties(pd, vkFormatD32SfloatS8Uint).optimalTilingFeatures&vkFormatFeatureDepthStencilAttachmentBit != 0
	if !d24 && !d32 {
		t.Error("the device has no depth and stencil format")
	}
	t.Logf("D24S8 %v, D32FS8 %v", d24, d32)
	limits, err := in.imageFormatProperties(pd, vkFormatR8G8B8A8Unorm, vkImageType2D, vkImageTilingOptimal,
		vkImageUsageColorAttachmentBit|vkImageUsageSampledBit|vkImageUsageTransferSrcBit|vkImageUsageTransferDstBit, 0)
	if err != nil || limits.maxExtent.width < minImageDimension2D || limits.maxExtent.height < minImageDimension2D || limits.maxMipLevels == 0 ||
		limits.sampleCounts&vkSampleCount1Bit == 0 || limits.maxResourceSize == 0 {
		t.Errorf("the limits of an RGBA8 image are %+v, %v", limits, err)
	}
	// A depth format is no color target. The error tells that, and it is no failure of the device.
	if _, err := in.imageFormatProperties(pd, vkFormatD32Sfloat, vkImageType2D, vkImageTilingOptimal, vkImageUsageColorAttachmentBit, 0); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("a depth image as a color target: %v", err)
	}

	// Fences.
	fence, err := dev.createFence(true)
	e.check(err)
	defer dev.destroyFence(fence)
	if signaled, err := dev.fenceStatus(fence); err != nil || !signaled {
		t.Errorf("a fence that was created signaled: %v, %v", signaled, err)
	}
	if signaled, err := dev.waitForFences([]vkFence{fence}, 0); err != nil || !signaled {
		t.Errorf("the wait for a signaled fence: %v, %v", signaled, err)
	}
	e.check(dev.resetFences([]vkFence{fence}))
	if signaled, err := dev.fenceStatus(fence); err != nil || signaled {
		t.Errorf("a fence after its reset: %v, %v", signaled, err)
	}
	if signaled, err := dev.waitForFences([]vkFence{fence}, 1000); err != nil || signaled {
		t.Errorf("the wait for a fence that nothing signals: %v, %v", signaled, err)
	}
	if signaled, err := dev.waitForFences(nil, 0); err != nil || !signaled {
		t.Errorf("the wait for no fence: %v, %v", signaled, err)
	}
	e.check(dev.resetFences(nil))

	// A pipeline cache, and a command pool whose buffers reset one by one.
	cache, err := dev.createPipelineCache()
	e.check(err)
	dev.destroyPipelineCache(cache)
	pool, err := dev.createCommandPool(vkCommandPoolCreateTransientBit | vkCommandPoolCreateResetCommandBufferBit)
	e.check(err)
	buffers := make([]vkCommandBuffer, 3)
	e.check(dev.allocateCommandBuffers(pool, buffers))
	if buffers[0] == 0 || buffers[1] == 0 || buffers[2] == 0 || buffers[0] == buffers[1] || buffers[1] == buffers[2] {
		t.Errorf("the command buffers are %#x", buffers)
	}
	e.check(dev.allocateCommandBuffers(pool, nil))
	e.check(dev.beginCommandBuffer(buffers[0], 0))
	e.check(dev.endCommandBuffer(buffers[0]))
	e.check(dev.resetCommandPool(pool, 0))
	dev.freeCommandBuffers(pool, buffers[:1])
	dev.freeCommandBuffers(pool, nil)
	dev.destroyCommandPool(pool) // frees the two other buffers

	// Memory that is mapped twice in a row, and a buffer with its requirements.
	b := e.newBufferWith(vkBufferUsageVertexBufferBit, []byte{1, 2, 3, 4, 5, 6, 7, 8})
	dev.unmapMemory(b.memory)
	p, err := dev.mapMemory(b.memory, 4, 4)
	e.check(err)
	if got := unsafe.Slice((*byte)(p), 4); !bytes.Equal(got, []byte{5, 6, 7, 8}) {
		t.Errorf("the mapped bytes from 4 on are % x", got)
	}
	requirements, _ := dev.bufferMemoryRequirements(b.handle)
	if requirements.size < 8 || requirements.alignment == 0 || requirements.memoryTypeBits == 0 {
		t.Errorf("the requirements of a buffer are %+v", requirements)
	}
	e.check(dev.waitIdle())
}

// colorWGSL draws vertices that have a position and a color.
const colorWGSL = `
struct VOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) color: vec4<f32>,
}
@vertex fn vs(@location(0) p: vec3<f32>, @location(1) c: vec4<f32>) -> VOut {
	var o: VOut;
	o.pos = vec4<f32>(p, 1.0);
	o.color = c;
	return o;
}
@fragment fn fs(@location(0) color: vec4<f32>) -> @location(0) vec4<f32> {
	return color;
}
`

// colorVertex is the layout of a vertex of colorWGSL: 3 floats of position and 4 floats of color.
var (
	colorBindings   = []vkVertexInputBindingDescription{{binding: 0, stride: 28, inputRate: vkVertexInputRateVertex}}
	colorAttributes = []vkVertexInputAttributeDescription{
		{location: 0, binding: 0, format: vkFormatR32G32B32Sfloat, offset: 0},
		{location: 1, binding: 0, format: vkFormatR32G32B32A32Sfloat, offset: 12},
	}
)

// bindOne binds one vertex buffer with its stride through vkCmdBindVertexBuffers2.
func (e *testEnv) bindOne(cb vkCommandBuffer, b *testBuffer, stride int) {
	e.dev.cmdBindVertexBuffers2(cb, 0, []vkBuffer{b.handle}, []vkDeviceSize{0}, []vkDeviceSize{vkDeviceSize(len(b.data))}, []vkDeviceSize{vkDeviceSize(stride)})
}

// TestRenderTriangle draws one triangle into an RGBA8 image and reads the image back: the least
// that a device of the package does, with dynamic rendering, the barriers of synchronization2,
// and a copy to a buffer that the host reads.
func TestRenderTriangle(t *testing.T) {
	e := newTestEnv(t, false)
	const side = 16
	target := e.newImage(side, side, vkFormatR8G8B8A8Unorm, vkImageUsageColorAttachmentBit|vkImageUsageTransferSrcBit, vkImageAspectColorBit)
	pipeline := e.newPipeline(pipelineDesc{
		wgsl: colorWGSL, bindings: colorBindings, attributes: colorAttributes,
		topology: vkPrimitiveTopologyTriangleList, colorFormat: target.format,
	})
	// The half of clip space below the diagonal from (1, -1) to (-1, 1), in red.
	vertices := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(
		-1, -1, 0, 1, 0, 0, 1,
		1, -1, 0, 1, 0, 0, 1,
		-1, 1, 0, 1, 0, 0, 1,
	))
	texels := e.render(target, clearColor(0, 0, 1, 1), nil, 4, nil, func(cb vkCommandBuffer) {
		e.dev.cmdBindPipeline(cb, pipeline.handle)
		e.setState(cb, target, vkPrimitiveTopologyTriangleList)
		e.bindOne(cb, vertices, 28)
		e.dev.cmdDraw(cb, 3, 1, 0, 0)
	})
	assertNoValidationErrors(t, e.in)

	red, blue := [4]byte{255, 0, 0, 255}, [4]byte{0, 0, 255, 255}
	inside := 0
	for row := range side {
		for col := range side {
			// The viewport has a negative height, so clip space y points up and row 0 is the top.
			x, y := (float64(col)+0.5)/side*2-1, 1-(float64(row)+0.5)/side*2
			if x+y == 0 {
				continue // the center is on the edge
			}
			want := blue
			if x+y < 0 {
				want = red
				inside++
			}
			if got := [4]byte(texels[4*(row*side+col):]); got != want {
				t.Errorf("texel (%d, %d) is %v, want %v", col, row, got, want)
			}
		}
	}
	if inside != side*(side-1)/2 {
		t.Fatalf("the test covers %d texels inside the triangle", inside)
	}
}

// TestNegativeViewportHeight checks the coordinate system that the package relies on. With the
// viewport y = Y+H and height = -H, clip space y points up as in OpenGL, the fragment coordinate
// of row r is r + 0.5 from the top, and a triangle that is counterclockwise in clip space is a
// front face for VK_FRONT_FACE_COUNTER_CLOCKWISE.
func TestNegativeViewportHeight(t *testing.T) {
	e := newTestEnv(t, false)
	const side = 8
	target := e.newImage(side, side, vkFormatR32G32B32A32Sfloat, vkImageUsageColorAttachmentBit|vkImageUsageTransferSrcBit, vkImageAspectColorBit)
	pipeline := e.newPipeline(pipelineDesc{
		wgsl: `
@vertex fn vs(@location(0) p: vec3<f32>, @location(1) c: vec4<f32>) -> @builtin(position) vec4<f32> {
	return vec4<f32>(p.x + c.x, p.y, p.z, 1.0);
}
@fragment fn fs(@builtin(position) p: vec4<f32>, @builtin(front_facing) front: bool) -> @location(0) vec4<f32> {
	return vec4<f32>(p.x, p.y, select(0.0, 1.0, front), 1.0);
}
`,
		bindings: colorBindings, attributes: colorAttributes,
		topology: vkPrimitiveTopologyTriangleList, colorFormat: target.format,
	})
	// A triangle that covers the upper half of clip space, y from 0 to 1. Its vertices go
	// counterclockwise when y points up. The second one has them in the other order.
	vertices := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(
		-1, 0, 0, 0, 0, 0, 0,
		3, 0, 0, 0, 0, 0, 0,
		-1, 4, 0, 0, 0, 0, 0,

		-1, 0, 0, 0, 0, 0, 0,
		-1, 4, 0, 0, 0, 0, 0,
		3, 0, 0, 0, 0, 0, 0,
	))
	draw := func(cullMode uint32, firstVertex uint32) []float32 {
		return floatsOf(e.render(target, clearColor(-1, -1, -1, -1), nil, 16, nil, func(cb vkCommandBuffer) {
			e.dev.cmdBindPipeline(cb, pipeline.handle)
			e.setState(cb, target, vkPrimitiveTopologyTriangleList)
			e.dev.cmdSetCullMode(cb, cullMode)
			e.bindOne(cb, vertices, 28)
			e.dev.cmdDraw(cb, 3, 1, firstVertex, 0)
		}))
	}
	// expect checks the texels: covered tells that the triangle drew the upper half, and front is
	// the front_facing of its fragments.
	expect := func(name string, texels []float32, covered bool, front float32) {
		t.Helper()
		for row := range side {
			for col := range side {
				want := [4]float32{-1, -1, -1, -1}
				if covered && row < side/2 {
					want = [4]float32{float32(col) + 0.5, float32(row) + 0.5, front, 1}
				}
				if got := [4]float32(texels[4*(row*side+col):]); got != want {
					t.Errorf("%s: texel (%d, %d) is %v, want %v", name, col, row, got, want)
				}
			}
		}
	}
	expect("counterclockwise, no culling", draw(vkCullModeNone, 0), true, 1)
	expect("counterclockwise, back faces culled", draw(vkCullModeBackBit, 0), true, 1)
	expect("counterclockwise, front faces culled", draw(vkCullModeFrontBit, 0), false, 0)
	expect("clockwise, no culling", draw(vkCullModeNone, 3), true, 0)
	expect("clockwise, back faces culled", draw(vkCullModeBackBit, 3), false, 0)
	expect("clockwise, front faces culled", draw(vkCullModeFrontBit, 3), true, 0)
	assertNoValidationErrors(t, e.in)
}

// TestVertexStrideAndDivisors draws four instances of a rectangle with four vertex buffers: one
// of each vertex, one that advances with each instance, one that advances with each second
// instance, and one with the stride 0, which gives each vertex the same value. The stride is a
// dynamic state, set by vkCmdBindVertexBuffers2.
func TestVertexStrideAndDivisors(t *testing.T) {
	e := newTestEnv(t, false)
	const w, h = 8, 2
	target := e.newImage(w, h, vkFormatR32G32B32A32Sfloat, vkImageUsageColorAttachmentBit|vkImageUsageTransferSrcBit, vkImageAspectColorBit)
	pipeline := e.newPipeline(pipelineDesc{
		wgsl: `
struct VOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) color: vec4<f32>,
}
@vertex fn vs(@location(0) p: vec2<f32>, @location(1) dx: f32, @location(2) r: f32, @location(3) g: f32) -> VOut {
	var o: VOut;
	o.pos = vec4<f32>(p.x + dx, p.y, 0.0, 1.0);
	o.color = vec4<f32>(r, g, dx, 1.0);
	return o;
}
@fragment fn fs(@location(0) color: vec4<f32>) -> @location(0) vec4<f32> {
	return color;
}
`,
		bindings: []vkVertexInputBindingDescription{
			{binding: 0, stride: 8, inputRate: vkVertexInputRateVertex},
			{binding: 1, stride: 4, inputRate: vkVertexInputRateInstance},
			{binding: 2, stride: 4, inputRate: vkVertexInputRateInstance},
			{binding: 3, stride: 4, inputRate: vkVertexInputRateVertex}, // the draw binds it with the stride 0
		},
		attributes: []vkVertexInputAttributeDescription{
			{location: 0, binding: 0, format: vkFormatR32G32Sfloat},
			{location: 1, binding: 1, format: vkFormatR32Sfloat},
			{location: 2, binding: 2, format: vkFormatR32Sfloat},
			{location: 3, binding: 3, format: vkFormatR32Sfloat},
		},
		divisors: []vkVertexInputBindingDivisorDescription{
			{binding: 1, divisor: 1},
			{binding: 2, divisor: 2},
		},
		topology: vkPrimitiveTopologyTriangleList, colorFormat: target.format,
	})
	// The rectangle of the two left columns. Instance i moves it right by 2 columns, 0.5 in clip space.
	corners := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(
		-1, -1, -0.5, -1, -1, 1,
		-1, 1, -0.5, -1, -0.5, 1,
	))
	offsets := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(0, 0.5, 1, 1.5))
	reds := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(0.25, 0.75))
	// With a stride of 4 the vertices after the first one would read 9.
	greens := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(0.5, 9, 9, 9, 9, 9))
	buffers := []vkBuffer{corners.handle, offsets.handle, reds.handle, greens.handle}
	texels := floatsOf(e.render(target, clearColor(-1, -1, -1, -1), nil, 16, nil, func(cb vkCommandBuffer) {
		e.dev.cmdBindPipeline(cb, pipeline.handle)
		e.setState(cb, target, vkPrimitiveTopologyTriangleList)
		e.dev.cmdBindVertexBuffers2(cb, 0, buffers, []vkDeviceSize{0, 0, 0, 0}, []vkDeviceSize{48, 16, 8, 24}, []vkDeviceSize{8, 4, 4, 0})
		e.dev.cmdDraw(cb, 6, 4, 0, 0)
	}))
	assertNoValidationErrors(t, e.in)
	for row := range h {
		for col := range w {
			instance := col / 2
			want := [4]float32{[]float32{0.25, 0.25, 0.75, 0.75}[instance], 0.5, 0.5 * float32(instance), 1}
			got := [4]float32(texels[4*(row*w+col):])
			for i := range got {
				if math.Abs(float64(got[i]-want[i])) > 1e-5 {
					t.Errorf("texel (%d, %d) of instance %d is %v, want %v", col, row, instance, got, want)
					break
				}
			}
		}
	}
}

// TestPointListRestart draws a list of points with 32-bit indexes that have the restart index
// 0xFFFFFFFF between them. VK_EXT_primitive_topology_list_restart makes the index a restart in a
// list, and without it the index would be a vertex far outside the buffer. The shader marks such
// a vertex, and the points add to the image, so a point that the restart index drew shows
// wherever it lands.
func TestPointListRestart(t *testing.T) {
	e := newTestEnv(t, false)
	const side = 8
	target := e.newImage(side, side, vkFormatR8G8B8A8Unorm, vkImageUsageColorAttachmentBit|vkImageUsageTransferSrcBit, vkImageAspectColorBit)
	pipeline := e.newPipeline(pipelineDesc{
		wgsl: `
struct VOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) @interpolate(flat) far: f32,
}
@vertex fn vs(@location(0) p: vec2<f32>, @builtin(vertex_index) i: u32) -> VOut {
	var o: VOut;
	// p is a texel of the 8 by 8 image, and the point is at its center.
	o.pos = vec4<f32>((p.x + 0.5) / 4.0 - 1.0, 1.0 - (p.y + 0.5) / 4.0, 0.0, 1.0);
	o.far = select(0.0, 1.0, i > 100u);
	return o;
}
@fragment fn fs(@location(0) @interpolate(flat) far: f32) -> @location(0) vec4<f32> {
	return vec4<f32>(0.25, far, 0.0, 0.25);
}
`,
		bindings:   []vkVertexInputBindingDescription{{binding: 0, stride: 8, inputRate: vkVertexInputRateVertex}},
		attributes: []vkVertexInputAttributeDescription{{location: 0, binding: 0, format: vkFormatR32G32Sfloat}},
		topology:   vkPrimitiveTopologyPointList, restart: true, additive: true, colorFormat: target.format,
	})
	points := [][2]int{{1, 1}, {3, 1}, {5, 2}, {2, 6}}
	var positions []float32
	for _, p := range points {
		positions = append(positions, float32(p[0]), float32(p[1]))
	}
	vertices := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(positions...))
	const restart = 0xFFFFFFFF
	var indexBytes []byte
	for _, index := range []uint32{0, restart, 1, 2, restart, 3} {
		indexBytes = binary.LittleEndian.AppendUint32(indexBytes, index)
	}
	indexes := e.newBufferWith(vkBufferUsageIndexBufferBit, indexBytes)
	texels := e.render(target, clearColor(0, 0, 0, 0), nil, 4, nil, func(cb vkCommandBuffer) {
		e.dev.cmdBindPipeline(cb, pipeline.handle)
		e.setState(cb, target, vkPrimitiveTopologyPointList)
		e.bindOne(cb, vertices, 8)
		e.dev.cmdBindIndexBuffer(cb, indexes.handle, 0, vkIndexTypeUint32)
		e.dev.cmdDrawIndexed(cb, 6, 1, 0, 0, 0)
	})
	assertNoValidationErrors(t, e.in)
	for row := range side {
		for col := range side {
			got := [4]byte(texels[4*(row*side+col):])
			want := [4]byte{}
			if slices.Contains(points, [2]int{col, row}) {
				want = [4]byte{64, 0, 0, 64} // one point: 0.25 once
			}
			if got != want {
				t.Errorf("texel (%d, %d) is %v, want %v", col, row, got, want)
			}
		}
	}
}

// TestDepthStencilState checks each dynamic state of the depth and stencil tests with three
// triangles that cover the image, and the two commands that clear a depth and stencil image.
func TestDepthStencilState(t *testing.T) {
	e := newTestEnv(t, false)
	format := vkFormatD24UnormS8Uint
	if e.in.formatProperties(e.info.handle, format).optimalTilingFeatures&vkFormatFeatureDepthStencilAttachmentBit == 0 {
		format = vkFormatD32SfloatS8Uint
	}
	const side = 4
	target := e.newImage(side, side, vkFormatR8G8B8A8Unorm, vkImageUsageColorAttachmentBit|vkImageUsageTransferSrcBit, vkImageAspectColorBit)
	depth := e.newImage(side, side, format, vkImageUsageDepthStencilAttachmentBit|vkImageUsageTransferDstBit, vkImageAspectDepthBit|vkImageAspectStencilBit)
	pipeline := e.newPipeline(pipelineDesc{
		wgsl: colorWGSL, bindings: colorBindings, attributes: colorAttributes,
		topology: vkPrimitiveTopologyTriangleList, colorFormat: target.format, depthFormat: format,
	})
	// Three triangles that each cover the image: red at the depth 0.5, green at 0.75, blue at 0.25.
	var vertices []float32
	for _, tri := range []struct{ z, r, g, b float32 }{{0.5, 1, 0, 0}, {0.75, 0, 1, 0}, {0.25, 0, 0, 1}} {
		for _, xy := range [][2]float32{{-1, -1}, {3, -1}, {-1, 3}} {
			vertices = append(vertices, xy[0], xy[1], tri.z, tri.r, tri.g, tri.b, 1)
		}
	}
	buffer := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(vertices...))
	const both = vkStencilFaceFrontAndBack
	texels := e.render(target, clearColor(0, 0, 0, 1), depth, 4, nil, func(cb vkCommandBuffer) {
		dev := e.dev
		dev.cmdBindPipeline(cb, pipeline.handle)
		e.setState(cb, target, vkPrimitiveTopologyTriangleList)
		e.bindOne(cb, buffer, 28)

		// Red into the left half. It writes its depth, and the low 4 bits of the reference 0xF5
		// into the stencil: the test always passes, and the write mask is 0x0F. The two other
		// operations would write something else.
		dev.cmdSetScissor(cb, &vkRect2D{extent: vkExtent2D{width: side / 2, height: side}})
		dev.cmdSetDepthTestEnable(cb, true)
		dev.cmdSetDepthWriteEnable(cb, true)
		dev.cmdSetDepthCompareOp(cb, vkCompareOpLess)
		dev.cmdSetStencilTestEnable(cb, true)
		dev.cmdSetStencilOp(cb, both, vkStencilOpInvert, vkStencilOpReplace, vkStencilOpZero, vkCompareOpAlways)
		dev.cmdSetStencilWriteMask(cb, both, 0x0F)
		dev.cmdSetStencilReference(cb, both, 0xF5)
		dev.cmdDraw(cb, 3, 1, 0, 0)

		// The stencil of the lower left quarter goes back to 0.
		dev.cmdClearAttachments(cb,
			[]vkClearAttachment{{aspectMask: vkImageAspectStencilBit, clearValue: clearDepthStencil(0, 0)}},
			[]vkClearRect{{rect: vkRect2D{offset: vkOffset2D{x: 0, y: side / 2}, extent: vkExtent2D{width: side / 2, height: side / 2}}, layerCount: 1}})

		// Green everywhere, behind red and before the cleared depth: it shows in the right half.
		dev.cmdSetScissor(cb, &vkRect2D{extent: vkExtent2D{width: side, height: side}})
		dev.cmdSetStencilTestEnable(cb, false)
		dev.cmdDraw(cb, 3, 1, 3, 0)

		// Blue where the stencil equals the reference under the compare mask 0x0F: the upper left
		// quarter. The depth test is off, so its depth does not count.
		dev.cmdSetDepthTestEnable(cb, false)
		dev.cmdSetDepthWriteEnable(cb, false)
		dev.cmdSetStencilTestEnable(cb, true)
		dev.cmdSetStencilOp(cb, both, vkStencilOpKeep, vkStencilOpKeep, vkStencilOpKeep, vkCompareOpEqual)
		dev.cmdSetStencilCompareMask(cb, both, 0x0F)
		dev.cmdSetStencilReference(cb, both, 0xA5)
		dev.cmdDraw(cb, 3, 1, 6, 0)
	})
	assertNoValidationErrors(t, e.in)
	for row := range side {
		for col := range side {
			want := [4]byte{0, 255, 0, 255} // green
			if col < side/2 {
				want = [4]byte{255, 0, 0, 255} // red
				if row < side/2 {
					want = [4]byte{0, 0, 255, 255} // blue
				}
			}
			if got := [4]byte(texels[4*(row*side+col):]); got != want {
				t.Errorf("texel (%d, %d) is %v, want %v", col, row, got, want)
			}
		}
	}
}

// TestDescriptorsAndCopies draws a texture with the descriptor sets of the package: set 0 of the
// vertex shader and set 1 of the fragment shader, each with a dynamic uniform buffer at binding 0,
// and a sampled image and a sampler in set 1. The texture and the constants arrive through each
// copy command: buffer to image, image to image, buffer to buffer, and a fill.
func TestDescriptorsAndCopies(t *testing.T) {
	e := newTestEnv(t, false)
	dev := e.dev
	const side = 4
	target := e.newImage(side, side, vkFormatR8G8B8A8Unorm, vkImageUsageColorAttachmentBit|vkImageUsageTransferSrcBit, vkImageAspectColorBit)
	first := e.newImage(2, 2, vkFormatR8G8B8A8Unorm, vkImageUsageTransferSrcBit|vkImageUsageTransferDstBit, vkImageAspectColorBit)
	texture := e.newImage(2, 2, vkFormatR8G8B8A8Unorm, vkImageUsageSampledBit|vkImageUsageTransferDstBit, vkImageAspectColorBit)

	vsBindings := []vkDescriptorSetLayoutBinding{
		{binding: 0, descriptorType: vkDescriptorTypeUniformBufferDynamic, descriptorCount: 1, stageFlags: vkShaderStageVertexBit},
	}
	fsBindings := []vkDescriptorSetLayoutBinding{
		{binding: 0, descriptorType: vkDescriptorTypeUniformBufferDynamic, descriptorCount: 1, stageFlags: vkShaderStageFragmentBit},
		{binding: 1, descriptorType: vkDescriptorTypeSampledImage, descriptorCount: 1, stageFlags: vkShaderStageFragmentBit},
		{binding: 2, descriptorType: vkDescriptorTypeSampler, descriptorCount: 1, stageFlags: vkShaderStageFragmentBit},
	}
	var layouts []vkDescriptorSetLayout
	for _, bindings := range [][]vkDescriptorSetLayoutBinding{vsBindings, fsBindings} {
		layout, err := dev.createDescriptorSetLayout(&vkDescriptorSetLayoutCreateInfo{
			sType:        vkStructureTypeDescriptorSetLayoutCreateInfo,
			bindingCount: uint32(len(bindings)),
			pBindings:    slicePointer(bindings),
		})
		e.check(err)
		t.Cleanup(func() { dev.destroyDescriptorSetLayout(layout) })
		layouts = append(layouts, layout)
	}
	pipeline := e.newPipeline(pipelineDesc{
		wgsl: `
struct U {
	v: vec4<f32>,
}
@group(0) @binding(0) var<uniform> vsU: U;
@group(1) @binding(0) var<uniform> fsU: U;
@group(1) @binding(1) var tex: texture_2d<f32>;
@group(1) @binding(2) var smp: sampler;
struct VOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) uv: vec2<f32>,
}
@vertex fn vs(@builtin(vertex_index) i: u32) -> VOut {
	// One triangle that covers the image: (-1, -1), (3, -1), (-1, 3).
	let x = f32(i32(i & 1u) * 4 - 1);
	let y = f32(i32(i >> 1u) * 4 - 1);
	var o: VOut;
	o.pos = vec4<f32>(x * vsU.v.x, y * vsU.v.y, 0.0, 1.0);
	o.uv = vec2<f32>(x * 0.5 + 0.5, 0.5 - y * 0.5);
	return o;
}
@fragment fn fs(@location(0) uv: vec2<f32>) -> @location(0) vec4<f32> {
	return textureSample(tex, smp, uv) * fsU.v;
}
`,
		topology: vkPrimitiveTopologyTriangleList, colorFormat: target.format, setLayouts: layouts,
	})

	sampler, err := dev.createSampler(&vkSamplerCreateInfo{
		sType:        vkStructureTypeSamplerCreateInfo,
		magFilter:    vkFilterNearest,
		minFilter:    vkFilterNearest,
		mipmapMode:   vkSamplerMipmapModeNearest,
		addressModeU: vkSamplerAddressModeClampToEdge,
		addressModeV: vkSamplerAddressModeClampToEdge,
		addressModeW: vkSamplerAddressModeClampToEdge,
		borderColor:  vkBorderColorFloatTransparentBlack,
	})
	e.check(err)
	t.Cleanup(func() { dev.destroySampler(sampler) })

	// The staging buffer holds the 4 texels and then the constants of the fragment shader.
	texelBytes := []byte{
		255, 0, 0, 255, 0, 255, 0, 255,
		0, 0, 255, 255, 255, 255, 255, 255,
	}
	tint := [4]float32{1, 0.5, 1, 1}
	staging := e.newBufferWith(vkBufferUsageTransferSrcBit, slices.Concat(texelBytes, floatBytes(tint[:]...)))
	// The constants of the vertex shader are at 256 and the ones of the fragment shader at 512, so
	// each set has a dynamic offset of its own. The bytes before stay 0xEE.
	const vsOffset, fsOffset, constSize = 256, 512, 16
	uniforms := e.newBufferWith(vkBufferUsageUniformBufferBit|vkBufferUsageTransferDstBit, bytes.Repeat([]byte{0xEE}, 768))

	sizes := []vkDescriptorPoolSize{
		{type_: vkDescriptorTypeUniformBufferDynamic, descriptorCount: 2},
		{type_: vkDescriptorTypeSampledImage, descriptorCount: 1},
		{type_: vkDescriptorTypeSampler, descriptorCount: 1},
	}
	pool, err := dev.createDescriptorPool(&vkDescriptorPoolCreateInfo{
		sType:         vkStructureTypeDescriptorPoolCreateInfo,
		maxSets:       2,
		poolSizeCount: uint32(len(sizes)),
		pPoolSizes:    slicePointer(sizes),
	})
	e.check(err)
	t.Cleanup(func() { dev.destroyDescriptorPool(pool) })
	sets := make([]vkDescriptorSet, 2)
	e.check(dev.allocateDescriptorSets(pool, layouts, sets))
	// The pool was made for two sets. A driver may give a third one, and lavapipe does. One that
	// refuses it tells the caller with one of the two errors of a pool.
	if err := dev.allocateDescriptorSets(pool, layouts[:1], make([]vkDescriptorSet, 1)); err != nil && !errors.Is(err, errOutOfPoolMemory) && !errors.Is(err, errFragmentedPool) {
		t.Errorf("a third set from a pool of two: %v", err)
	}
	if e.in.log != nil {
		e.in.log.takeErrors() // the layer reports the full pool, which is the point of the call
	}
	// After a reset the pool gives the sets again.
	e.check(dev.resetDescriptorPool(pool))
	e.check(dev.allocateDescriptorSets(pool, layouts, sets))
	e.check(dev.allocateDescriptorSets(pool, nil, nil))

	bufferInfo := []vkDescriptorBufferInfo{{buffer: uniforms.handle, range_: constSize}}
	imageInfo := []vkDescriptorImageInfo{{imageView: texture.view, imageLayout: vkImageLayoutShaderReadOnlyOptimal}}
	samplerInfo := []vkDescriptorImageInfo{{sampler: sampler}}
	dev.updateDescriptorSets([]vkWriteDescriptorSet{
		{sType: vkStructureTypeWriteDescriptorSet, dstSet: sets[0], dstBinding: 0, descriptorCount: 1, descriptorType: vkDescriptorTypeUniformBufferDynamic, pBufferInfo: slicePointer(bufferInfo)},
		{sType: vkStructureTypeWriteDescriptorSet, dstSet: sets[1], dstBinding: 0, descriptorCount: 1, descriptorType: vkDescriptorTypeUniformBufferDynamic, pBufferInfo: slicePointer(bufferInfo)},
		{sType: vkStructureTypeWriteDescriptorSet, dstSet: sets[1], dstBinding: 1, descriptorCount: 1, descriptorType: vkDescriptorTypeSampledImage, pImageInfo: slicePointer(imageInfo)},
		{sType: vkStructureTypeWriteDescriptorSet, dstSet: sets[1], dstBinding: 2, descriptorCount: 1, descriptorType: vkDescriptorTypeSampler, pImageInfo: slicePointer(samplerInfo)},
	})
	dev.updateDescriptorSets(nil)

	whole := []vkImageSubresourceRange{{aspectMask: vkImageAspectColorBit, levelCount: 1, layerCount: 1}}
	layers := vkImageSubresourceLayers{aspectMask: vkImageAspectColorBit, layerCount: 1}
	extent := vkExtent3D{width: 2, height: 2, depth: 1}
	texels := e.render(target, clearColor(0, 0, 0, 0), nil, 4, func(cb vkCommandBuffer) {
		// The first image: cleared to a color that must not show, then the texels of the buffer.
		e.imageBarrier(cb, first, accessNone, accessTransferWrite)
		magenta := clearColor(1, 0, 1, 1)
		dev.cmdClearColorImage(cb, first.handle, vkImageLayoutTransferDstOptimal, &magenta, whole)
		e.imageBarrier(cb, first, accessTransferWrite, accessTransferWrite)
		dev.cmdCopyBufferToImage(cb, staging.handle, first.handle, vkImageLayoutTransferDstOptimal,
			[]vkBufferImageCopy{{imageSubresource: layers, imageExtent: extent}})
		// The texture is a copy of the first image.
		e.imageBarrier(cb, first, accessTransferWrite, accessTransferRead)
		e.imageBarrier(cb, texture, accessNone, accessTransferWrite)
		dev.cmdCopyImage(cb, first.handle, vkImageLayoutTransferSrcOptimal, texture.handle, vkImageLayoutTransferDstOptimal,
			[]vkImageCopy{{srcSubresource: layers, dstSubresource: layers, extent: extent}})
		e.imageBarrier(cb, texture, accessTransferWrite, accessSampled)
		// The constants of the vertex shader are four floats of 1, and the ones of the fragment
		// shader come from the staging buffer.
		dev.cmdFillBuffer(cb, uniforms.handle, vsOffset, constSize, math.Float32bits(1))
		dev.cmdCopyBuffer(cb, staging.handle, uniforms.handle, []vkBufferCopy{{srcOffset: vkDeviceSize(len(texelBytes)), dstOffset: fsOffset, size: constSize}})
		e.bufferBarrier(cb, uniforms, accessTransferWrite, accessUniform)
	}, func(cb vkCommandBuffer) {
		dev.cmdBindPipeline(cb, pipeline.handle)
		e.setState(cb, target, vkPrimitiveTopologyTriangleList)
		dev.cmdBindDescriptorSets(cb, pipeline.layout, 0, sets, []uint32{vsOffset, fsOffset})
		dev.cmdDraw(cb, 3, 1, 0, 0)
	})
	assertNoValidationErrors(t, e.in)

	for row := range side {
		for col := range side {
			texel := texelBytes[4*(row/2*2+col/2):]
			got := texels[4*(row*side+col):][:4]
			for i := range 4 {
				// A half of 255 rounds up or down.
				if want := float64(texel[i]) * float64(tint[i]); math.Abs(float64(got[i])-want) > 0.6 {
					t.Errorf("texel (%d, %d) is %v, want %v times %v", col, row, got, texel[:4], tint)
					break
				}
			}
		}
	}
	// The fill and the copy wrote their 16 bytes and nothing around them.
	constants := e.read(uniforms)
	want := bytes.Repeat([]byte{0xEE}, 768)
	copy(want[vsOffset:], floatBytes(1, 1, 1, 1))
	copy(want[fsOffset:], floatBytes(tint[:]...))
	if !bytes.Equal(constants, want) {
		t.Errorf("the uniform buffer is % x", constants)
	}
}

// TestSignedZeroInfNanPreserve checks the execution mode that the package adds to each fragment
// shader. With it, a division of zero by zero is a NaN that is not equal to itself, a division by
// zero is an infinity, and the zero keeps its sign. A driver compiles the shader with an optimizer
// that may assume otherwise without the mode.
//
// lavapipe gives the same result without the mode, so on lavapipe the test shows that the device
// and the validation layer accept a module with the mode, not that the mode changes the result.
func TestSignedZeroInfNanPreserve(t *testing.T) {
	e := newTestEnv(t, false)
	target := e.newImage(2, 2, vkFormatR32G32B32A32Sfloat, vkImageUsageColorAttachmentBit|vkImageUsageTransferSrcBit, vkImageAspectColorBit)
	pipeline := e.newPipeline(pipelineDesc{
		wgsl: `
struct VOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) @interpolate(flat) zero: f32,
}
@vertex fn vs(@location(0) p: vec3<f32>, @location(1) c: vec4<f32>) -> VOut {
	var o: VOut;
	o.pos = vec4<f32>(p, 1.0);
	o.zero = c.x;
	return o;
}
@fragment fn fs(@location(0) @interpolate(flat) zero: f32) -> @location(0) vec4<f32> {
	let nan = zero / zero;
	let inf = 1.0 / zero;
	let negative = 1.0 / -zero;
	return vec4<f32>(
		select(0.0, 1.0, !(nan == nan)),
		select(0.0, 1.0, nan != nan),
		select(0.0, 1.0, inf > 3.0e38),
		select(0.0, 1.0, negative < -3.0e38));
}
`,
		bindings: colorBindings, attributes: colorAttributes,
		topology: vkPrimitiveTopologyTriangleList, colorFormat: target.format, nanPreserve: true,
	})
	vertices := e.newBufferWith(vkBufferUsageVertexBufferBit, floatBytes(
		-1, -1, 0, 0, 0, 0, 0,
		3, -1, 0, 0, 0, 0, 0,
		-1, 3, 0, 0, 0, 0, 0,
	))
	texels := floatsOf(e.render(target, clearColor(-1, -1, -1, -1), nil, 16, nil, func(cb vkCommandBuffer) {
		e.dev.cmdBindPipeline(cb, pipeline.handle)
		e.setState(cb, target, vkPrimitiveTopologyTriangleList)
		e.bindOne(cb, vertices, 28)
		e.dev.cmdDraw(cb, 3, 1, 0, 0)
	}))
	assertNoValidationErrors(t, e.in)
	for i := range 4 {
		got := [4]float32(texels[4*i:])
		// The second value is NaN != NaN as naga writes it. It is logged and not checked: the
		// package virgl writes a float inequality as !(a == b), which is the first value.
		if got[0] != 1 || got[2] != 1 || got[3] != 1 {
			t.Errorf("texel %d is %v, want 1 for !(NaN == NaN), for 1/0 > 3e38, and for 1/-0 < -3e38", i, got)
		}
		if i == 0 {
			t.Logf("NaN != NaN as naga writes it: %v", got[1])
		}
	}
}

// raceEnabled reports whether the test binary has the race detector.
func raceEnabled() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "-race" {
			return setting.Value == "true"
		}
	}
	return false
}

// TestCommandAllocations checks that a recording command allocates nothing: one with numbers and
// handles, and one with a pointer when the caller keeps the object of the pointer. The poll of a
// fence allocates nothing either.
func TestCommandAllocations(t *testing.T) {
	e := newTestEnv(t, false)
	vertices := e.newBuffer(64, vkBufferUsageVertexBufferBit|vkBufferUsageIndexBufferBit)
	// What a device keeps for its commands.
	state := &struct {
		viewport                vkViewport
		scissor                 vkRect2D
		buffers                 [2]vkBuffer
		offsets, sizes, strides [2]vkDeviceSize
	}{
		viewport: vkViewport{width: 4, height: 4, maxDepth: 1},
		scissor:  vkRect2D{extent: vkExtent2D{width: 4, height: 4}},
		buffers:  [2]vkBuffer{vertices.handle, vertices.handle},
		sizes:    [2]vkDeviceSize{64, 64},
	}
	dev := e.dev
	fence, err := dev.createFence(true)
	e.check(err)
	defer dev.destroyFence(fence)
	cb := e.record(func(vkCommandBuffer) {})
	allocs := testing.AllocsPerRun(200, func() {
		dev.cmdSetCullMode(cb, vkCullModeBackBit)
		dev.cmdSetFrontFace(cb, vkFrontFaceCounterClockwise)
		dev.cmdSetDepthTestEnable(cb, true)
		dev.cmdSetStencilOp(cb, vkStencilFaceFrontAndBack, vkStencilOpKeep, vkStencilOpKeep, vkStencilOpKeep, vkCompareOpAlways)
		dev.cmdSetStencilReference(cb, vkStencilFaceFrontAndBack, 1)
		dev.cmdSetViewport(cb, &state.viewport)
		dev.cmdSetScissor(cb, &state.scissor)
		dev.cmdBindVertexBuffers2(cb, 0, state.buffers[:], state.offsets[:], state.sizes[:], state.strides[:])
		dev.cmdBindIndexBuffer(cb, vertices.handle, 0, vkIndexTypeUint16)
		if signaled, err := dev.fenceStatus(fence); err != nil || !signaled {
			t.Errorf("the status of a signaled fence: %v, %v", signaled, err)
		}
	})
	// The race detector makes the pool of purego drop a part of what a call puts back, so a call
	// allocates there now and then.
	if allocs != 0 && !raceEnabled() {
		t.Errorf("the commands allocate %v times for each run, want 0", allocs)
	}
	e.check(dev.endCommandBuffer(cb))
	e.check(dev.resetCommandPool(e.pool, 0))
	assertNoValidationErrors(t, e.in)

	// A wrong number of offsets, sizes, or strides would let Vulkan read past a slice.
	for i, call := range []func(){
		func() { dev.cmdBindVertexBuffers2(cb, 0, state.buffers[:], state.offsets[:1], nil, nil) },
		func() { dev.cmdBindVertexBuffers2(cb, 0, state.buffers[:], state.offsets[:], state.sizes[:1], nil) },
		func() { dev.cmdBindVertexBuffers2(cb, 0, state.buffers[:], state.offsets[:], nil, state.strides[:1]) },
		func() {
			_ = dev.allocateDescriptorSets(0, make([]vkDescriptorSetLayout, 2), make([]vkDescriptorSet, 1))
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("call %d with slices of different lengths did not panic", i)
				}
			}()
			call()
		}()
	}
}

// The structures of the package. The sizes are the ones of the C structures on 64-bit Linux.
var abiStructs = []abiStruct{
	{"VkOffset2D", vkOffset2D{}, 8, ""},
	{"VkExtent2D", vkExtent2D{}, 8, ""},
	{"VkOffset3D", vkOffset3D{}, 12, ""},
	{"VkExtent3D", vkExtent3D{}, 12, ""},
	{"VkRect2D", vkRect2D{}, 16, ""},
	{"VkViewport", vkViewport{}, 24, ""},
	{"VkComponentMapping", vkComponentMapping{}, 16, ""},
	{"VkImageSubresourceRange", vkImageSubresourceRange{}, 20, ""},
	{"VkImageSubresourceLayers", vkImageSubresourceLayers{}, 16, ""},
	{"VkClearAttachment", vkClearAttachment{}, 24, ""},
	{"VkClearRect", vkClearRect{}, 24, ""},
	{"VkApplicationInfo", vkApplicationInfo{}, 48, "VK_STRUCTURE_TYPE_APPLICATION_INFO"},
	{"VkInstanceCreateInfo", vkInstanceCreateInfo{}, 64, "VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO"},
	{"VkExtensionProperties", vkExtensionProperties{}, 260, ""},
	{"VkLayerProperties", vkLayerProperties{}, 520, ""},
	{"VkValidationFeaturesEXT", vkValidationFeaturesEXT{}, 48, "VK_STRUCTURE_TYPE_VALIDATION_FEATURES_EXT"},
	{"VkDebugUtilsLabelEXT", vkDebugUtilsLabelEXT{}, 40, "VK_STRUCTURE_TYPE_DEBUG_UTILS_LABEL_EXT"},
	{"VkDebugUtilsObjectNameInfoEXT", vkDebugUtilsObjectNameInfoEXT{}, 40, "VK_STRUCTURE_TYPE_DEBUG_UTILS_OBJECT_NAME_INFO_EXT"},
	{"VkDebugUtilsMessengerCallbackDataEXT", vkDebugUtilsMessengerCallbackDataEXT{}, 96, "VK_STRUCTURE_TYPE_DEBUG_UTILS_MESSENGER_CALLBACK_DATA_EXT"},
	{"VkDebugUtilsMessengerCreateInfoEXT", vkDebugUtilsMessengerCreateInfoEXT{}, 48, "VK_STRUCTURE_TYPE_DEBUG_UTILS_MESSENGER_CREATE_INFO_EXT"},
	{"VkPhysicalDeviceLimits", vkPhysicalDeviceLimits{}, 504, ""},
	{"VkPhysicalDeviceSparseProperties", vkPhysicalDeviceSparseProperties{}, 20, ""},
	{"VkPhysicalDeviceProperties", vkPhysicalDeviceProperties{}, 824, ""},
	{"VkPhysicalDeviceProperties2", vkPhysicalDeviceProperties2{}, 840, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_PROPERTIES_2"},
	{"VkConformanceVersion", vkConformanceVersion{}, 4, ""},
	{"VkPhysicalDeviceVulkan12Properties", vkPhysicalDeviceVulkan12Properties{}, 736, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_2_PROPERTIES"},
	{"VkPhysicalDeviceFloatControlsProperties", vkPhysicalDeviceFloatControlsProperties{}, 88, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_FLOAT_CONTROLS_PROPERTIES"},
	{"VkPhysicalDeviceVertexAttributeDivisorPropertiesEXT", vkPhysicalDeviceVertexAttributeDivisorPropertiesEXT{}, 24, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VERTEX_ATTRIBUTE_DIVISOR_PROPERTIES_EXT"},
	{"VkPhysicalDeviceVertexAttributeDivisorPropertiesKHR", vkPhysicalDeviceVertexAttributeDivisorPropertiesKHR{}, 24, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VERTEX_ATTRIBUTE_DIVISOR_PROPERTIES_KHR"},
	{"VkPhysicalDeviceFeatures", vkPhysicalDeviceFeatures{}, 220, ""},
	{"VkPhysicalDeviceFeatures2", vkPhysicalDeviceFeatures2{}, 240, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_FEATURES_2"},
	{"VkPhysicalDeviceVulkan11Features", vkPhysicalDeviceVulkan11Features{}, 64, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_1_FEATURES"},
	{"VkPhysicalDeviceVulkan12Features", vkPhysicalDeviceVulkan12Features{}, 208, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_2_FEATURES"},
	{"VkPhysicalDeviceVulkan13Features", vkPhysicalDeviceVulkan13Features{}, 80, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_3_FEATURES"},
	{"VkPhysicalDeviceVertexAttributeDivisorFeaturesEXT", vkPhysicalDeviceVertexAttributeDivisorFeatures{}, 24, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VERTEX_ATTRIBUTE_DIVISOR_FEATURES_EXT"},
	{"VkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT", vkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT{}, 24, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_PRIMITIVE_TOPOLOGY_LIST_RESTART_FEATURES_EXT"},
	{"VkPhysicalDeviceLineRasterizationFeaturesEXT", vkPhysicalDeviceLineRasterizationFeatures{}, 40, "VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_LINE_RASTERIZATION_FEATURES_EXT"},
	{"VkQueueFamilyProperties", vkQueueFamilyProperties{}, 24, ""},
	{"VkMemoryType", vkMemoryType{}, 8, ""},
	{"VkMemoryHeap", vkMemoryHeap{}, 16, ""},
	{"VkPhysicalDeviceMemoryProperties", vkPhysicalDeviceMemoryProperties{}, 520, ""},
	{"VkFormatProperties", vkFormatProperties{}, 12, ""},
	{"VkImageFormatProperties", vkImageFormatProperties{}, 32, ""},
	{"VkDeviceQueueCreateInfo", vkDeviceQueueCreateInfo{}, 40, "VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO"},
	{"VkDeviceCreateInfo", vkDeviceCreateInfo{}, 72, "VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO"},
	{"VkMemoryRequirements", vkMemoryRequirements{}, 24, ""},
	{"VkMemoryRequirements2", vkMemoryRequirements2{}, 40, "VK_STRUCTURE_TYPE_MEMORY_REQUIREMENTS_2"},
	{"VkMemoryDedicatedRequirements", vkMemoryDedicatedRequirements{}, 24, "VK_STRUCTURE_TYPE_MEMORY_DEDICATED_REQUIREMENTS"},
	{"VkMemoryDedicatedAllocateInfo", vkMemoryDedicatedAllocateInfo{}, 32, "VK_STRUCTURE_TYPE_MEMORY_DEDICATED_ALLOCATE_INFO"},
	{"VkMemoryAllocateInfo", vkMemoryAllocateInfo{}, 32, "VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO"},
	{"VkMappedMemoryRange", vkMappedMemoryRange{}, 40, "VK_STRUCTURE_TYPE_MAPPED_MEMORY_RANGE"},
	{"VkBufferCreateInfo", vkBufferCreateInfo{}, 56, "VK_STRUCTURE_TYPE_BUFFER_CREATE_INFO"},
	{"VkBufferMemoryRequirementsInfo2", vkBufferMemoryRequirementsInfo2{}, 24, "VK_STRUCTURE_TYPE_BUFFER_MEMORY_REQUIREMENTS_INFO_2"},
	{"VkImageCreateInfo", vkImageCreateInfo{}, 88, "VK_STRUCTURE_TYPE_IMAGE_CREATE_INFO"},
	{"VkImageMemoryRequirementsInfo2", vkImageMemoryRequirementsInfo2{}, 24, "VK_STRUCTURE_TYPE_IMAGE_MEMORY_REQUIREMENTS_INFO_2"},
	{"VkImageViewCreateInfo", vkImageViewCreateInfo{}, 80, "VK_STRUCTURE_TYPE_IMAGE_VIEW_CREATE_INFO"},
	{"VkSamplerCreateInfo", vkSamplerCreateInfo{}, 80, "VK_STRUCTURE_TYPE_SAMPLER_CREATE_INFO"},
	{"VkShaderModuleCreateInfo", vkShaderModuleCreateInfo{}, 40, "VK_STRUCTURE_TYPE_SHADER_MODULE_CREATE_INFO"},
	{"VkDescriptorSetLayoutBinding", vkDescriptorSetLayoutBinding{}, 24, ""},
	{"VkDescriptorSetLayoutCreateInfo", vkDescriptorSetLayoutCreateInfo{}, 32, "VK_STRUCTURE_TYPE_DESCRIPTOR_SET_LAYOUT_CREATE_INFO"},
	{"VkPushConstantRange", vkPushConstantRange{}, 12, ""},
	{"VkPipelineLayoutCreateInfo", vkPipelineLayoutCreateInfo{}, 48, "VK_STRUCTURE_TYPE_PIPELINE_LAYOUT_CREATE_INFO"},
	{"VkDescriptorPoolSize", vkDescriptorPoolSize{}, 8, ""},
	{"VkDescriptorPoolCreateInfo", vkDescriptorPoolCreateInfo{}, 40, "VK_STRUCTURE_TYPE_DESCRIPTOR_POOL_CREATE_INFO"},
	{"VkDescriptorSetAllocateInfo", vkDescriptorSetAllocateInfo{}, 40, "VK_STRUCTURE_TYPE_DESCRIPTOR_SET_ALLOCATE_INFO"},
	{"VkDescriptorImageInfo", vkDescriptorImageInfo{}, 24, ""},
	{"VkDescriptorBufferInfo", vkDescriptorBufferInfo{}, 24, ""},
	{"VkWriteDescriptorSet", vkWriteDescriptorSet{}, 64, "VK_STRUCTURE_TYPE_WRITE_DESCRIPTOR_SET"},
	{"VkPipelineCacheCreateInfo", vkPipelineCacheCreateInfo{}, 40, "VK_STRUCTURE_TYPE_PIPELINE_CACHE_CREATE_INFO"},
	{"VkPipelineShaderStageCreateInfo", vkPipelineShaderStageCreateInfo{}, 48, "VK_STRUCTURE_TYPE_PIPELINE_SHADER_STAGE_CREATE_INFO"},
	{"VkVertexInputBindingDescription", vkVertexInputBindingDescription{}, 12, ""},
	{"VkVertexInputAttributeDescription", vkVertexInputAttributeDescription{}, 16, ""},
	{"VkPipelineVertexInputStateCreateInfo", vkPipelineVertexInputStateCreateInfo{}, 48, "VK_STRUCTURE_TYPE_PIPELINE_VERTEX_INPUT_STATE_CREATE_INFO"},
	{"VkVertexInputBindingDivisorDescriptionEXT", vkVertexInputBindingDivisorDescription{}, 8, ""},
	{"VkPipelineVertexInputDivisorStateCreateInfoEXT", vkPipelineVertexInputDivisorStateCreateInfo{}, 32, "VK_STRUCTURE_TYPE_PIPELINE_VERTEX_INPUT_DIVISOR_STATE_CREATE_INFO_EXT"},
	{"VkPipelineInputAssemblyStateCreateInfo", vkPipelineInputAssemblyStateCreateInfo{}, 32, "VK_STRUCTURE_TYPE_PIPELINE_INPUT_ASSEMBLY_STATE_CREATE_INFO"},
	{"VkPipelineViewportStateCreateInfo", vkPipelineViewportStateCreateInfo{}, 48, "VK_STRUCTURE_TYPE_PIPELINE_VIEWPORT_STATE_CREATE_INFO"},
	{"VkPipelineRasterizationStateCreateInfo", vkPipelineRasterizationStateCreateInfo{}, 64, "VK_STRUCTURE_TYPE_PIPELINE_RASTERIZATION_STATE_CREATE_INFO"},
	{"VkPipelineRasterizationLineStateCreateInfoEXT", vkPipelineRasterizationLineStateCreateInfo{}, 32, "VK_STRUCTURE_TYPE_PIPELINE_RASTERIZATION_LINE_STATE_CREATE_INFO_EXT"},
	{"VkPipelineMultisampleStateCreateInfo", vkPipelineMultisampleStateCreateInfo{}, 48, "VK_STRUCTURE_TYPE_PIPELINE_MULTISAMPLE_STATE_CREATE_INFO"},
	{"VkStencilOpState", vkStencilOpState{}, 28, ""},
	{"VkPipelineDepthStencilStateCreateInfo", vkPipelineDepthStencilStateCreateInfo{}, 104, "VK_STRUCTURE_TYPE_PIPELINE_DEPTH_STENCIL_STATE_CREATE_INFO"},
	{"VkPipelineColorBlendAttachmentState", vkPipelineColorBlendAttachmentState{}, 32, ""},
	{"VkPipelineColorBlendStateCreateInfo", vkPipelineColorBlendStateCreateInfo{}, 56, "VK_STRUCTURE_TYPE_PIPELINE_COLOR_BLEND_STATE_CREATE_INFO"},
	{"VkPipelineDynamicStateCreateInfo", vkPipelineDynamicStateCreateInfo{}, 32, "VK_STRUCTURE_TYPE_PIPELINE_DYNAMIC_STATE_CREATE_INFO"},
	{"VkPipelineRenderingCreateInfo", vkPipelineRenderingCreateInfo{}, 40, "VK_STRUCTURE_TYPE_PIPELINE_RENDERING_CREATE_INFO"},
	{"VkGraphicsPipelineCreateInfo", vkGraphicsPipelineCreateInfo{}, 144, "VK_STRUCTURE_TYPE_GRAPHICS_PIPELINE_CREATE_INFO"},
	{"VkCommandPoolCreateInfo", vkCommandPoolCreateInfo{}, 24, "VK_STRUCTURE_TYPE_COMMAND_POOL_CREATE_INFO"},
	{"VkCommandBufferAllocateInfo", vkCommandBufferAllocateInfo{}, 32, "VK_STRUCTURE_TYPE_COMMAND_BUFFER_ALLOCATE_INFO"},
	{"VkCommandBufferBeginInfo", vkCommandBufferBeginInfo{}, 32, "VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO"},
	{"VkFenceCreateInfo", vkFenceCreateInfo{}, 24, "VK_STRUCTURE_TYPE_FENCE_CREATE_INFO"},
	{"VkCommandBufferSubmitInfo", vkCommandBufferSubmitInfo{}, 32, "VK_STRUCTURE_TYPE_COMMAND_BUFFER_SUBMIT_INFO"},
	{"VkSubmitInfo2", vkSubmitInfo2{}, 64, "VK_STRUCTURE_TYPE_SUBMIT_INFO_2"},
	{"VkMemoryBarrier2", vkMemoryBarrier2{}, 48, "VK_STRUCTURE_TYPE_MEMORY_BARRIER_2"},
	{"VkBufferMemoryBarrier2", vkBufferMemoryBarrier2{}, 80, "VK_STRUCTURE_TYPE_BUFFER_MEMORY_BARRIER_2"},
	{"VkImageMemoryBarrier2", vkImageMemoryBarrier2{}, 96, "VK_STRUCTURE_TYPE_IMAGE_MEMORY_BARRIER_2"},
	{"VkDependencyInfo", vkDependencyInfo{}, 64, "VK_STRUCTURE_TYPE_DEPENDENCY_INFO"},
	{"VkRenderingAttachmentInfo", vkRenderingAttachmentInfo{}, 72, "VK_STRUCTURE_TYPE_RENDERING_ATTACHMENT_INFO"},
	{"VkRenderingInfo", vkRenderingInfo{}, 72, "VK_STRUCTURE_TYPE_RENDERING_INFO"},
	{"VkBufferCopy", vkBufferCopy{}, 24, ""},
	{"VkImageCopy", vkImageCopy{}, 68, ""},
	{"VkBufferImageCopy", vkBufferImageCopy{}, 56, ""},
}

// The constants of the package that have the name of a C constant.
var abiConstants = []abiConstant{
	{"VK_STRUCTURE_TYPE_APPLICATION_INFO", int64(vkStructureTypeApplicationInfo)},
	{"VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO", int64(vkStructureTypeInstanceCreateInfo)},
	{"VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO", int64(vkStructureTypeDeviceQueueCreateInfo)},
	{"VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO", int64(vkStructureTypeDeviceCreateInfo)},
	{"VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO", int64(vkStructureTypeMemoryAllocateInfo)},
	{"VK_STRUCTURE_TYPE_MAPPED_MEMORY_RANGE", int64(vkStructureTypeMappedMemoryRange)},
	{"VK_STRUCTURE_TYPE_FENCE_CREATE_INFO", int64(vkStructureTypeFenceCreateInfo)},
	{"VK_STRUCTURE_TYPE_BUFFER_CREATE_INFO", int64(vkStructureTypeBufferCreateInfo)},
	{"VK_STRUCTURE_TYPE_IMAGE_CREATE_INFO", int64(vkStructureTypeImageCreateInfo)},
	{"VK_STRUCTURE_TYPE_IMAGE_VIEW_CREATE_INFO", int64(vkStructureTypeImageViewCreateInfo)},
	{"VK_STRUCTURE_TYPE_SHADER_MODULE_CREATE_INFO", int64(vkStructureTypeShaderModuleCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_CACHE_CREATE_INFO", int64(vkStructureTypePipelineCacheCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_SHADER_STAGE_CREATE_INFO", int64(vkStructureTypePipelineShaderStageCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_VERTEX_INPUT_STATE_CREATE_INFO", int64(vkStructureTypePipelineVertexInputStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_INPUT_ASSEMBLY_STATE_CREATE_INFO", int64(vkStructureTypePipelineInputAssemblyStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_VIEWPORT_STATE_CREATE_INFO", int64(vkStructureTypePipelineViewportStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_RASTERIZATION_STATE_CREATE_INFO", int64(vkStructureTypePipelineRasterizationStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_MULTISAMPLE_STATE_CREATE_INFO", int64(vkStructureTypePipelineMultisampleStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_DEPTH_STENCIL_STATE_CREATE_INFO", int64(vkStructureTypePipelineDepthStencilStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_COLOR_BLEND_STATE_CREATE_INFO", int64(vkStructureTypePipelineColorBlendStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_DYNAMIC_STATE_CREATE_INFO", int64(vkStructureTypePipelineDynamicStateCreateInfo)},
	{"VK_STRUCTURE_TYPE_GRAPHICS_PIPELINE_CREATE_INFO", int64(vkStructureTypeGraphicsPipelineCreateInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_LAYOUT_CREATE_INFO", int64(vkStructureTypePipelineLayoutCreateInfo)},
	{"VK_STRUCTURE_TYPE_SAMPLER_CREATE_INFO", int64(vkStructureTypeSamplerCreateInfo)},
	{"VK_STRUCTURE_TYPE_DESCRIPTOR_SET_LAYOUT_CREATE_INFO", int64(vkStructureTypeDescriptorSetLayoutCreateInfo)},
	{"VK_STRUCTURE_TYPE_DESCRIPTOR_POOL_CREATE_INFO", int64(vkStructureTypeDescriptorPoolCreateInfo)},
	{"VK_STRUCTURE_TYPE_DESCRIPTOR_SET_ALLOCATE_INFO", int64(vkStructureTypeDescriptorSetAllocateInfo)},
	{"VK_STRUCTURE_TYPE_WRITE_DESCRIPTOR_SET", int64(vkStructureTypeWriteDescriptorSet)},
	{"VK_STRUCTURE_TYPE_COMMAND_POOL_CREATE_INFO", int64(vkStructureTypeCommandPoolCreateInfo)},
	{"VK_STRUCTURE_TYPE_COMMAND_BUFFER_ALLOCATE_INFO", int64(vkStructureTypeCommandBufferAllocateInfo)},
	{"VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO", int64(vkStructureTypeCommandBufferBeginInfo)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_1_FEATURES", int64(vkStructureTypePhysicalDeviceVulkan11Features)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_2_FEATURES", int64(vkStructureTypePhysicalDeviceVulkan12Features)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_2_PROPERTIES", int64(vkStructureTypePhysicalDeviceVulkan12Properties)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_3_FEATURES", int64(vkStructureTypePhysicalDeviceVulkan13Features)},
	{"VK_STRUCTURE_TYPE_RENDERING_INFO", int64(vkStructureTypeRenderingInfo)},
	{"VK_STRUCTURE_TYPE_RENDERING_ATTACHMENT_INFO", int64(vkStructureTypeRenderingAttachmentInfo)},
	{"VK_STRUCTURE_TYPE_PIPELINE_RENDERING_CREATE_INFO", int64(vkStructureTypePipelineRenderingCreateInfo)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_FEATURES_2", int64(vkStructureTypePhysicalDeviceFeatures2)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_PROPERTIES_2", int64(vkStructureTypePhysicalDeviceProperties2)},
	{"VK_STRUCTURE_TYPE_MEMORY_DEDICATED_REQUIREMENTS", int64(vkStructureTypeMemoryDedicatedRequirements)},
	{"VK_STRUCTURE_TYPE_MEMORY_DEDICATED_ALLOCATE_INFO", int64(vkStructureTypeMemoryDedicatedAllocateInfo)},
	{"VK_STRUCTURE_TYPE_DEBUG_UTILS_OBJECT_NAME_INFO_EXT", int64(vkStructureTypeDebugUtilsObjectNameInfoEXT)},
	{"VK_STRUCTURE_TYPE_DEBUG_UTILS_LABEL_EXT", int64(vkStructureTypeDebugUtilsLabelEXT)},
	{"VK_STRUCTURE_TYPE_DEBUG_UTILS_MESSENGER_CALLBACK_DATA_EXT", int64(vkStructureTypeDebugUtilsMessengerCallbackDataEXT)},
	{"VK_STRUCTURE_TYPE_DEBUG_UTILS_MESSENGER_CREATE_INFO_EXT", int64(vkStructureTypeDebugUtilsMessengerCreateInfoEXT)},
	{"VK_STRUCTURE_TYPE_BUFFER_MEMORY_REQUIREMENTS_INFO_2", int64(vkStructureTypeBufferMemoryRequirementsInfo2)},
	{"VK_STRUCTURE_TYPE_IMAGE_MEMORY_REQUIREMENTS_INFO_2", int64(vkStructureTypeImageMemoryRequirementsInfo2)},
	{"VK_STRUCTURE_TYPE_MEMORY_REQUIREMENTS_2", int64(vkStructureTypeMemoryRequirements2)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VERTEX_ATTRIBUTE_DIVISOR_PROPERTIES_EXT", int64(vkStructureTypePhysicalDeviceVertexAttributeDivisorPropertiesEXT)},
	{"VK_STRUCTURE_TYPE_PIPELINE_VERTEX_INPUT_DIVISOR_STATE_CREATE_INFO_EXT", int64(vkStructureTypePipelineVertexInputDivisorStateCreateInfoEXT)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VERTEX_ATTRIBUTE_DIVISOR_FEATURES_EXT", int64(vkStructureTypePhysicalDeviceVertexAttributeDivisorFeaturesEXT)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_FLOAT_CONTROLS_PROPERTIES", int64(vkStructureTypePhysicalDeviceFloatControlsProperties)},
	{"VK_STRUCTURE_TYPE_VALIDATION_FEATURES_EXT", int64(vkStructureTypeValidationFeaturesEXT)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_LINE_RASTERIZATION_FEATURES_EXT", int64(vkStructureTypePhysicalDeviceLineRasterizationFeaturesEXT)},
	{"VK_STRUCTURE_TYPE_PIPELINE_RASTERIZATION_LINE_STATE_CREATE_INFO_EXT", int64(vkStructureTypePipelineRasterizationLineStateCreateInfoEXT)},
	{"VK_STRUCTURE_TYPE_MEMORY_BARRIER_2", int64(vkStructureTypeMemoryBarrier2)},
	{"VK_STRUCTURE_TYPE_BUFFER_MEMORY_BARRIER_2", int64(vkStructureTypeBufferMemoryBarrier2)},
	{"VK_STRUCTURE_TYPE_IMAGE_MEMORY_BARRIER_2", int64(vkStructureTypeImageMemoryBarrier2)},
	{"VK_STRUCTURE_TYPE_DEPENDENCY_INFO", int64(vkStructureTypeDependencyInfo)},
	{"VK_STRUCTURE_TYPE_SUBMIT_INFO_2", int64(vkStructureTypeSubmitInfo2)},
	{"VK_STRUCTURE_TYPE_COMMAND_BUFFER_SUBMIT_INFO", int64(vkStructureTypeCommandBufferSubmitInfo)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_PRIMITIVE_TOPOLOGY_LIST_RESTART_FEATURES_EXT", int64(vkStructureTypePhysicalDevicePrimitiveTopologyListRestartFeaturesEXT)},
	{"VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VERTEX_ATTRIBUTE_DIVISOR_PROPERTIES_KHR", int64(vkStructureTypePhysicalDeviceVertexAttributeDivisorPropertiesKHR)},
	{"VK_SUCCESS", int64(vkSuccess)},
	{"VK_NOT_READY", int64(vkNotReady)},
	{"VK_TIMEOUT", int64(vkTimeout)},
	{"VK_EVENT_SET", int64(vkEventSet)},
	{"VK_EVENT_RESET", int64(vkEventReset)},
	{"VK_INCOMPLETE", int64(vkIncomplete)},
	{"VK_ERROR_OUT_OF_HOST_MEMORY", int64(vkErrorOutOfHostMemory)},
	{"VK_ERROR_OUT_OF_DEVICE_MEMORY", int64(vkErrorOutOfDeviceMemory)},
	{"VK_ERROR_INITIALIZATION_FAILED", int64(vkErrorInitializationFailed)},
	{"VK_ERROR_DEVICE_LOST", int64(vkErrorDeviceLost)},
	{"VK_ERROR_MEMORY_MAP_FAILED", int64(vkErrorMemoryMapFailed)},
	{"VK_ERROR_LAYER_NOT_PRESENT", int64(vkErrorLayerNotPresent)},
	{"VK_ERROR_EXTENSION_NOT_PRESENT", int64(vkErrorExtensionNotPresent)},
	{"VK_ERROR_FEATURE_NOT_PRESENT", int64(vkErrorFeatureNotPresent)},
	{"VK_ERROR_INCOMPATIBLE_DRIVER", int64(vkErrorIncompatibleDriver)},
	{"VK_ERROR_TOO_MANY_OBJECTS", int64(vkErrorTooManyObjects)},
	{"VK_ERROR_FORMAT_NOT_SUPPORTED", int64(vkErrorFormatNotSupported)},
	{"VK_ERROR_FRAGMENTED_POOL", int64(vkErrorFragmentedPool)},
	{"VK_ERROR_UNKNOWN", int64(vkErrorUnknown)},
	{"VK_ERROR_OUT_OF_POOL_MEMORY", int64(vkErrorOutOfPoolMemory)},
	{"VK_ERROR_INVALID_EXTERNAL_HANDLE", int64(vkErrorInvalidExternalHandle)},
	{"VK_ERROR_FRAGMENTATION", int64(vkErrorFragmentation)},
	{"VK_ERROR_INVALID_OPAQUE_CAPTURE_ADDRESS", int64(vkErrorInvalidOpaqueCaptureAddress)},
	{"VK_PIPELINE_COMPILE_REQUIRED", int64(vkPipelineCompileRequired)},
	{"VK_ERROR_VALIDATION_FAILED_EXT", int64(vkErrorValidationFailedEXT)},
	{"VK_PHYSICAL_DEVICE_TYPE_OTHER", int64(vkPhysicalDeviceTypeOther)},
	{"VK_PHYSICAL_DEVICE_TYPE_INTEGRATED_GPU", int64(vkPhysicalDeviceTypeIntegratedGpu)},
	{"VK_PHYSICAL_DEVICE_TYPE_DISCRETE_GPU", int64(vkPhysicalDeviceTypeDiscreteGpu)},
	{"VK_PHYSICAL_DEVICE_TYPE_VIRTUAL_GPU", int64(vkPhysicalDeviceTypeVirtualGpu)},
	{"VK_PHYSICAL_DEVICE_TYPE_CPU", int64(vkPhysicalDeviceTypeCpu)},
	{"VK_QUEUE_GRAPHICS_BIT", int64(vkQueueGraphicsBit)},
	{"VK_QUEUE_COMPUTE_BIT", int64(vkQueueComputeBit)},
	{"VK_QUEUE_TRANSFER_BIT", int64(vkQueueTransferBit)},
	{"VK_MEMORY_PROPERTY_DEVICE_LOCAL_BIT", int64(vkMemoryPropertyDeviceLocalBit)},
	{"VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT", int64(vkMemoryPropertyHostVisibleBit)},
	{"VK_MEMORY_PROPERTY_HOST_COHERENT_BIT", int64(vkMemoryPropertyHostCoherentBit)},
	{"VK_MEMORY_PROPERTY_HOST_CACHED_BIT", int64(vkMemoryPropertyHostCachedBit)},
	{"VK_MEMORY_PROPERTY_LAZILY_ALLOCATED_BIT", int64(vkMemoryPropertyLazilyAllocatedBit)},
	{"VK_MEMORY_HEAP_DEVICE_LOCAL_BIT", int64(vkMemoryHeapDeviceLocalBit)},
	{"VK_FORMAT_UNDEFINED", int64(vkFormatUndefined)},
	{"VK_FORMAT_R8_UNORM", int64(vkFormatR8Unorm)},
	{"VK_FORMAT_R8G8B8A8_UNORM", int64(vkFormatR8G8B8A8Unorm)},
	{"VK_FORMAT_R8G8B8A8_UINT", int64(vkFormatR8G8B8A8Uint)},
	{"VK_FORMAT_B8G8R8A8_UNORM", int64(vkFormatB8G8R8A8Unorm)},
	{"VK_FORMAT_R16G16_UINT", int64(vkFormatR16G16Uint)},
	{"VK_FORMAT_R16G16B16A16_SFLOAT", int64(vkFormatR16G16B16A16Sfloat)},
	{"VK_FORMAT_R32_UINT", int64(vkFormatR32Uint)},
	{"VK_FORMAT_R32_SFLOAT", int64(vkFormatR32Sfloat)},
	{"VK_FORMAT_R32G32_SFLOAT", int64(vkFormatR32G32Sfloat)},
	{"VK_FORMAT_R32G32B32_SFLOAT", int64(vkFormatR32G32B32Sfloat)},
	{"VK_FORMAT_R32G32B32A32_SFLOAT", int64(vkFormatR32G32B32A32Sfloat)},
	{"VK_FORMAT_D16_UNORM", int64(vkFormatD16Unorm)},
	{"VK_FORMAT_X8_D24_UNORM_PACK32", int64(vkFormatX8D24UnormPack32)},
	{"VK_FORMAT_D32_SFLOAT", int64(vkFormatD32Sfloat)},
	{"VK_FORMAT_S8_UINT", int64(vkFormatS8Uint)},
	{"VK_FORMAT_D24_UNORM_S8_UINT", int64(vkFormatD24UnormS8Uint)},
	{"VK_FORMAT_D32_SFLOAT_S8_UINT", int64(vkFormatD32SfloatS8Uint)},
	{"VK_FORMAT_FEATURE_SAMPLED_IMAGE_BIT", int64(vkFormatFeatureSampledImageBit)},
	{"VK_FORMAT_FEATURE_VERTEX_BUFFER_BIT", int64(vkFormatFeatureVertexBufferBit)},
	{"VK_FORMAT_FEATURE_COLOR_ATTACHMENT_BIT", int64(vkFormatFeatureColorAttachmentBit)},
	{"VK_FORMAT_FEATURE_COLOR_ATTACHMENT_BLEND_BIT", int64(vkFormatFeatureColorAttachmentBlendBit)},
	{"VK_FORMAT_FEATURE_DEPTH_STENCIL_ATTACHMENT_BIT", int64(vkFormatFeatureDepthStencilAttachmentBit)},
	{"VK_FORMAT_FEATURE_BLIT_SRC_BIT", int64(vkFormatFeatureBlitSrcBit)},
	{"VK_FORMAT_FEATURE_BLIT_DST_BIT", int64(vkFormatFeatureBlitDstBit)},
	{"VK_FORMAT_FEATURE_SAMPLED_IMAGE_FILTER_LINEAR_BIT", int64(vkFormatFeatureSampledImageFilterLinearBit)},
	{"VK_FORMAT_FEATURE_TRANSFER_SRC_BIT", int64(vkFormatFeatureTransferSrcBit)},
	{"VK_FORMAT_FEATURE_TRANSFER_DST_BIT", int64(vkFormatFeatureTransferDstBit)},
	{"VK_IMAGE_TYPE_1D", int64(vkImageType1D)},
	{"VK_IMAGE_TYPE_2D", int64(vkImageType2D)},
	{"VK_IMAGE_TYPE_3D", int64(vkImageType3D)},
	{"VK_IMAGE_TILING_OPTIMAL", int64(vkImageTilingOptimal)},
	{"VK_IMAGE_TILING_LINEAR", int64(vkImageTilingLinear)},
	{"VK_IMAGE_USAGE_TRANSFER_SRC_BIT", int64(vkImageUsageTransferSrcBit)},
	{"VK_IMAGE_USAGE_TRANSFER_DST_BIT", int64(vkImageUsageTransferDstBit)},
	{"VK_IMAGE_USAGE_SAMPLED_BIT", int64(vkImageUsageSampledBit)},
	{"VK_IMAGE_USAGE_STORAGE_BIT", int64(vkImageUsageStorageBit)},
	{"VK_IMAGE_USAGE_COLOR_ATTACHMENT_BIT", int64(vkImageUsageColorAttachmentBit)},
	{"VK_IMAGE_USAGE_DEPTH_STENCIL_ATTACHMENT_BIT", int64(vkImageUsageDepthStencilAttachmentBit)},
	{"VK_IMAGE_USAGE_TRANSIENT_ATTACHMENT_BIT", int64(vkImageUsageTransientAttachmentBit)},
	{"VK_IMAGE_USAGE_INPUT_ATTACHMENT_BIT", int64(vkImageUsageInputAttachmentBit)},
	{"VK_SAMPLE_COUNT_1_BIT", int64(vkSampleCount1Bit)},
	{"VK_SAMPLE_COUNT_4_BIT", int64(vkSampleCount4Bit)},
	{"VK_SHARING_MODE_EXCLUSIVE", int64(vkSharingModeExclusive)},
	{"VK_SHARING_MODE_CONCURRENT", int64(vkSharingModeConcurrent)},
	{"VK_IMAGE_LAYOUT_UNDEFINED", int64(vkImageLayoutUndefined)},
	{"VK_IMAGE_LAYOUT_GENERAL", int64(vkImageLayoutGeneral)},
	{"VK_IMAGE_LAYOUT_COLOR_ATTACHMENT_OPTIMAL", int64(vkImageLayoutColorAttachmentOptimal)},
	{"VK_IMAGE_LAYOUT_DEPTH_STENCIL_ATTACHMENT_OPTIMAL", int64(vkImageLayoutDepthStencilAttachmentOptimal)},
	{"VK_IMAGE_LAYOUT_DEPTH_STENCIL_READ_ONLY_OPTIMAL", int64(vkImageLayoutDepthStencilReadOnlyOptimal)},
	{"VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL", int64(vkImageLayoutShaderReadOnlyOptimal)},
	{"VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL", int64(vkImageLayoutTransferSrcOptimal)},
	{"VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL", int64(vkImageLayoutTransferDstOptimal)},
	{"VK_IMAGE_LAYOUT_PREINITIALIZED", int64(vkImageLayoutPreinitialized)},
	{"VK_IMAGE_LAYOUT_READ_ONLY_OPTIMAL", int64(vkImageLayoutReadOnlyOptimal)},
	{"VK_IMAGE_LAYOUT_ATTACHMENT_OPTIMAL", int64(vkImageLayoutAttachmentOptimal)},
	{"VK_IMAGE_VIEW_TYPE_2D", int64(vkImageViewType2D)},
	{"VK_COMPONENT_SWIZZLE_IDENTITY", int64(vkComponentSwizzleIdentity)},
	{"VK_COMPONENT_SWIZZLE_ZERO", int64(vkComponentSwizzleZero)},
	{"VK_COMPONENT_SWIZZLE_ONE", int64(vkComponentSwizzleOne)},
	{"VK_COMPONENT_SWIZZLE_R", int64(vkComponentSwizzleR)},
	{"VK_COMPONENT_SWIZZLE_G", int64(vkComponentSwizzleG)},
	{"VK_COMPONENT_SWIZZLE_B", int64(vkComponentSwizzleB)},
	{"VK_COMPONENT_SWIZZLE_A", int64(vkComponentSwizzleA)},
	{"VK_IMAGE_ASPECT_COLOR_BIT", int64(vkImageAspectColorBit)},
	{"VK_IMAGE_ASPECT_DEPTH_BIT", int64(vkImageAspectDepthBit)},
	{"VK_IMAGE_ASPECT_STENCIL_BIT", int64(vkImageAspectStencilBit)},
	{"VK_BUFFER_USAGE_TRANSFER_SRC_BIT", int64(vkBufferUsageTransferSrcBit)},
	{"VK_BUFFER_USAGE_TRANSFER_DST_BIT", int64(vkBufferUsageTransferDstBit)},
	{"VK_BUFFER_USAGE_UNIFORM_BUFFER_BIT", int64(vkBufferUsageUniformBufferBit)},
	{"VK_BUFFER_USAGE_STORAGE_BUFFER_BIT", int64(vkBufferUsageStorageBufferBit)},
	{"VK_BUFFER_USAGE_INDEX_BUFFER_BIT", int64(vkBufferUsageIndexBufferBit)},
	{"VK_BUFFER_USAGE_VERTEX_BUFFER_BIT", int64(vkBufferUsageVertexBufferBit)},
	{"VK_FILTER_NEAREST", int64(vkFilterNearest)},
	{"VK_FILTER_LINEAR", int64(vkFilterLinear)},
	{"VK_SAMPLER_MIPMAP_MODE_NEAREST", int64(vkSamplerMipmapModeNearest)},
	{"VK_SAMPLER_MIPMAP_MODE_LINEAR", int64(vkSamplerMipmapModeLinear)},
	{"VK_SAMPLER_ADDRESS_MODE_REPEAT", int64(vkSamplerAddressModeRepeat)},
	{"VK_SAMPLER_ADDRESS_MODE_MIRRORED_REPEAT", int64(vkSamplerAddressModeMirroredRepeat)},
	{"VK_SAMPLER_ADDRESS_MODE_CLAMP_TO_EDGE", int64(vkSamplerAddressModeClampToEdge)},
	{"VK_SAMPLER_ADDRESS_MODE_CLAMP_TO_BORDER", int64(vkSamplerAddressModeClampToBorder)},
	{"VK_BORDER_COLOR_FLOAT_TRANSPARENT_BLACK", int64(vkBorderColorFloatTransparentBlack)},
	{"VK_BORDER_COLOR_INT_TRANSPARENT_BLACK", int64(vkBorderColorIntTransparentBlack)},
	{"VK_BORDER_COLOR_FLOAT_OPAQUE_BLACK", int64(vkBorderColorFloatOpaqueBlack)},
	{"VK_BORDER_COLOR_INT_OPAQUE_BLACK", int64(vkBorderColorIntOpaqueBlack)},
	{"VK_BORDER_COLOR_FLOAT_OPAQUE_WHITE", int64(vkBorderColorFloatOpaqueWhite)},
	{"VK_BORDER_COLOR_INT_OPAQUE_WHITE", int64(vkBorderColorIntOpaqueWhite)},
	{"VK_COMPARE_OP_NEVER", int64(vkCompareOpNever)},
	{"VK_COMPARE_OP_LESS", int64(vkCompareOpLess)},
	{"VK_COMPARE_OP_EQUAL", int64(vkCompareOpEqual)},
	{"VK_COMPARE_OP_LESS_OR_EQUAL", int64(vkCompareOpLessOrEqual)},
	{"VK_COMPARE_OP_GREATER", int64(vkCompareOpGreater)},
	{"VK_COMPARE_OP_NOT_EQUAL", int64(vkCompareOpNotEqual)},
	{"VK_COMPARE_OP_GREATER_OR_EQUAL", int64(vkCompareOpGreaterOrEqual)},
	{"VK_COMPARE_OP_ALWAYS", int64(vkCompareOpAlways)},
	{"VK_STENCIL_OP_KEEP", int64(vkStencilOpKeep)},
	{"VK_STENCIL_OP_ZERO", int64(vkStencilOpZero)},
	{"VK_STENCIL_OP_REPLACE", int64(vkStencilOpReplace)},
	{"VK_STENCIL_OP_INCREMENT_AND_CLAMP", int64(vkStencilOpIncrementAndClamp)},
	{"VK_STENCIL_OP_DECREMENT_AND_CLAMP", int64(vkStencilOpDecrementAndClamp)},
	{"VK_STENCIL_OP_INVERT", int64(vkStencilOpInvert)},
	{"VK_STENCIL_OP_INCREMENT_AND_WRAP", int64(vkStencilOpIncrementAndWrap)},
	{"VK_STENCIL_OP_DECREMENT_AND_WRAP", int64(vkStencilOpDecrementAndWrap)},
	{"VK_STENCIL_FACE_FRONT_BIT", int64(vkStencilFaceFrontBit)},
	{"VK_STENCIL_FACE_BACK_BIT", int64(vkStencilFaceBackBit)},
	{"VK_STENCIL_FACE_FRONT_AND_BACK", int64(vkStencilFaceFrontAndBack)},
	{"VK_SHADER_STAGE_VERTEX_BIT", int64(vkShaderStageVertexBit)},
	{"VK_SHADER_STAGE_FRAGMENT_BIT", int64(vkShaderStageFragmentBit)},
	{"VK_DESCRIPTOR_TYPE_SAMPLER", int64(vkDescriptorTypeSampler)},
	{"VK_DESCRIPTOR_TYPE_COMBINED_IMAGE_SAMPLER", int64(vkDescriptorTypeCombinedImageSampler)},
	{"VK_DESCRIPTOR_TYPE_SAMPLED_IMAGE", int64(vkDescriptorTypeSampledImage)},
	{"VK_DESCRIPTOR_TYPE_UNIFORM_BUFFER", int64(vkDescriptorTypeUniformBuffer)},
	{"VK_DESCRIPTOR_TYPE_UNIFORM_BUFFER_DYNAMIC", int64(vkDescriptorTypeUniformBufferDynamic)},
	{"VK_DESCRIPTOR_POOL_CREATE_FREE_DESCRIPTOR_SET_BIT", int64(vkDescriptorPoolCreateFreeDescriptorSetBit)},
	{"VK_VERTEX_INPUT_RATE_VERTEX", int64(vkVertexInputRateVertex)},
	{"VK_VERTEX_INPUT_RATE_INSTANCE", int64(vkVertexInputRateInstance)},
	{"VK_PRIMITIVE_TOPOLOGY_POINT_LIST", int64(vkPrimitiveTopologyPointList)},
	{"VK_PRIMITIVE_TOPOLOGY_LINE_LIST", int64(vkPrimitiveTopologyLineList)},
	{"VK_PRIMITIVE_TOPOLOGY_LINE_STRIP", int64(vkPrimitiveTopologyLineStrip)},
	{"VK_PRIMITIVE_TOPOLOGY_TRIANGLE_LIST", int64(vkPrimitiveTopologyTriangleList)},
	{"VK_PRIMITIVE_TOPOLOGY_TRIANGLE_STRIP", int64(vkPrimitiveTopologyTriangleStrip)},
	{"VK_PRIMITIVE_TOPOLOGY_TRIANGLE_FAN", int64(vkPrimitiveTopologyTriangleFan)},
	{"VK_INDEX_TYPE_UINT16", int64(vkIndexTypeUint16)},
	{"VK_INDEX_TYPE_UINT32", int64(vkIndexTypeUint32)},
	{"VK_POLYGON_MODE_FILL", int64(vkPolygonModeFill)},
	{"VK_CULL_MODE_NONE", int64(vkCullModeNone)},
	{"VK_CULL_MODE_FRONT_BIT", int64(vkCullModeFrontBit)},
	{"VK_CULL_MODE_BACK_BIT", int64(vkCullModeBackBit)},
	{"VK_CULL_MODE_FRONT_AND_BACK", int64(vkCullModeFrontAndBack)},
	{"VK_FRONT_FACE_COUNTER_CLOCKWISE", int64(vkFrontFaceCounterClockwise)},
	{"VK_FRONT_FACE_CLOCKWISE", int64(vkFrontFaceClockwise)},
	{"VK_LINE_RASTERIZATION_MODE_DEFAULT_EXT", int64(vkLineRasterizationModeDefaultEXT)},
	{"VK_LINE_RASTERIZATION_MODE_RECTANGULAR_EXT", int64(vkLineRasterizationModeRectangularEXT)},
	{"VK_LINE_RASTERIZATION_MODE_BRESENHAM_EXT", int64(vkLineRasterizationModeBresenhamEXT)},
	{"VK_LINE_RASTERIZATION_MODE_RECTANGULAR_SMOOTH_EXT", int64(vkLineRasterizationModeRectangularSmoothEXT)},
	{"VK_BLEND_FACTOR_ZERO", int64(vkBlendFactorZero)},
	{"VK_BLEND_FACTOR_ONE", int64(vkBlendFactorOne)},
	{"VK_BLEND_FACTOR_SRC_COLOR", int64(vkBlendFactorSrcColor)},
	{"VK_BLEND_FACTOR_ONE_MINUS_SRC_COLOR", int64(vkBlendFactorOneMinusSrcColor)},
	{"VK_BLEND_FACTOR_DST_COLOR", int64(vkBlendFactorDstColor)},
	{"VK_BLEND_FACTOR_ONE_MINUS_DST_COLOR", int64(vkBlendFactorOneMinusDstColor)},
	{"VK_BLEND_FACTOR_SRC_ALPHA", int64(vkBlendFactorSrcAlpha)},
	{"VK_BLEND_FACTOR_ONE_MINUS_SRC_ALPHA", int64(vkBlendFactorOneMinusSrcAlpha)},
	{"VK_BLEND_FACTOR_DST_ALPHA", int64(vkBlendFactorDstAlpha)},
	{"VK_BLEND_FACTOR_ONE_MINUS_DST_ALPHA", int64(vkBlendFactorOneMinusDstAlpha)},
	{"VK_BLEND_FACTOR_CONSTANT_COLOR", int64(vkBlendFactorConstantColor)},
	{"VK_BLEND_FACTOR_ONE_MINUS_CONSTANT_COLOR", int64(vkBlendFactorOneMinusConstantColor)},
	{"VK_BLEND_FACTOR_CONSTANT_ALPHA", int64(vkBlendFactorConstantAlpha)},
	{"VK_BLEND_FACTOR_ONE_MINUS_CONSTANT_ALPHA", int64(vkBlendFactorOneMinusConstantAlpha)},
	{"VK_BLEND_FACTOR_SRC_ALPHA_SATURATE", int64(vkBlendFactorSrcAlphaSaturate)},
	{"VK_BLEND_OP_ADD", int64(vkBlendOpAdd)},
	{"VK_BLEND_OP_SUBTRACT", int64(vkBlendOpSubtract)},
	{"VK_BLEND_OP_REVERSE_SUBTRACT", int64(vkBlendOpReverseSubtract)},
	{"VK_BLEND_OP_MIN", int64(vkBlendOpMin)},
	{"VK_BLEND_OP_MAX", int64(vkBlendOpMax)},
	{"VK_COLOR_COMPONENT_R_BIT", int64(vkColorComponentRBit)},
	{"VK_COLOR_COMPONENT_G_BIT", int64(vkColorComponentGBit)},
	{"VK_COLOR_COMPONENT_B_BIT", int64(vkColorComponentBBit)},
	{"VK_COLOR_COMPONENT_A_BIT", int64(vkColorComponentABit)},
	{"VK_LOGIC_OP_COPY", int64(vkLogicOpCopy)},
	{"VK_DYNAMIC_STATE_VIEWPORT", int64(vkDynamicStateViewport)},
	{"VK_DYNAMIC_STATE_SCISSOR", int64(vkDynamicStateScissor)},
	{"VK_DYNAMIC_STATE_LINE_WIDTH", int64(vkDynamicStateLineWidth)},
	{"VK_DYNAMIC_STATE_DEPTH_BIAS", int64(vkDynamicStateDepthBias)},
	{"VK_DYNAMIC_STATE_BLEND_CONSTANTS", int64(vkDynamicStateBlendConstants)},
	{"VK_DYNAMIC_STATE_DEPTH_BOUNDS", int64(vkDynamicStateDepthBounds)},
	{"VK_DYNAMIC_STATE_STENCIL_COMPARE_MASK", int64(vkDynamicStateStencilCompareMask)},
	{"VK_DYNAMIC_STATE_STENCIL_WRITE_MASK", int64(vkDynamicStateStencilWriteMask)},
	{"VK_DYNAMIC_STATE_STENCIL_REFERENCE", int64(vkDynamicStateStencilReference)},
	{"VK_DYNAMIC_STATE_CULL_MODE", int64(vkDynamicStateCullMode)},
	{"VK_DYNAMIC_STATE_FRONT_FACE", int64(vkDynamicStateFrontFace)},
	{"VK_DYNAMIC_STATE_PRIMITIVE_TOPOLOGY", int64(vkDynamicStatePrimitiveTopology)},
	{"VK_DYNAMIC_STATE_VIEWPORT_WITH_COUNT", int64(vkDynamicStateViewportWithCount)},
	{"VK_DYNAMIC_STATE_SCISSOR_WITH_COUNT", int64(vkDynamicStateScissorWithCount)},
	{"VK_DYNAMIC_STATE_VERTEX_INPUT_BINDING_STRIDE", int64(vkDynamicStateVertexInputBindingStride)},
	{"VK_DYNAMIC_STATE_DEPTH_TEST_ENABLE", int64(vkDynamicStateDepthTestEnable)},
	{"VK_DYNAMIC_STATE_DEPTH_WRITE_ENABLE", int64(vkDynamicStateDepthWriteEnable)},
	{"VK_DYNAMIC_STATE_DEPTH_COMPARE_OP", int64(vkDynamicStateDepthCompareOp)},
	{"VK_DYNAMIC_STATE_DEPTH_BOUNDS_TEST_ENABLE", int64(vkDynamicStateDepthBoundsTestEnable)},
	{"VK_DYNAMIC_STATE_STENCIL_TEST_ENABLE", int64(vkDynamicStateStencilTestEnable)},
	{"VK_DYNAMIC_STATE_STENCIL_OP", int64(vkDynamicStateStencilOp)},
	{"VK_DYNAMIC_STATE_RASTERIZER_DISCARD_ENABLE", int64(vkDynamicStateRasterizerDiscardEnable)},
	{"VK_DYNAMIC_STATE_DEPTH_BIAS_ENABLE", int64(vkDynamicStateDepthBiasEnable)},
	{"VK_DYNAMIC_STATE_PRIMITIVE_RESTART_ENABLE", int64(vkDynamicStatePrimitiveRestartEnable)},
	{"VK_PIPELINE_BIND_POINT_GRAPHICS", int64(vkPipelineBindPointGraphics)},
	{"VK_COMMAND_POOL_CREATE_TRANSIENT_BIT", int64(vkCommandPoolCreateTransientBit)},
	{"VK_COMMAND_POOL_CREATE_RESET_COMMAND_BUFFER_BIT", int64(vkCommandPoolCreateResetCommandBufferBit)},
	{"VK_COMMAND_POOL_RESET_RELEASE_RESOURCES_BIT", int64(vkCommandPoolResetReleaseResourcesBit)},
	{"VK_COMMAND_BUFFER_LEVEL_PRIMARY", int64(vkCommandBufferLevelPrimary)},
	{"VK_COMMAND_BUFFER_USAGE_ONE_TIME_SUBMIT_BIT", int64(vkCommandBufferUsageOneTimeSubmitBit)},
	{"VK_FENCE_CREATE_SIGNALED_BIT", int64(vkFenceCreateSignaledBit)},
	{"VK_ATTACHMENT_LOAD_OP_LOAD", int64(vkAttachmentLoadOpLoad)},
	{"VK_ATTACHMENT_LOAD_OP_CLEAR", int64(vkAttachmentLoadOpClear)},
	{"VK_ATTACHMENT_LOAD_OP_DONT_CARE", int64(vkAttachmentLoadOpDontCare)},
	{"VK_ATTACHMENT_STORE_OP_STORE", int64(vkAttachmentStoreOpStore)},
	{"VK_ATTACHMENT_STORE_OP_DONT_CARE", int64(vkAttachmentStoreOpDontCare)},
	{"VK_RESOLVE_MODE_NONE", int64(vkResolveModeNone)},
	{"VK_PIPELINE_STAGE_2_NONE", int64(vkPipelineStage2None)},
	{"VK_PIPELINE_STAGE_2_TOP_OF_PIPE_BIT", int64(vkPipelineStage2TopOfPipeBit)},
	{"VK_PIPELINE_STAGE_2_VERTEX_INPUT_BIT", int64(vkPipelineStage2VertexInputBit)},
	{"VK_PIPELINE_STAGE_2_VERTEX_SHADER_BIT", int64(vkPipelineStage2VertexShaderBit)},
	{"VK_PIPELINE_STAGE_2_FRAGMENT_SHADER_BIT", int64(vkPipelineStage2FragmentShaderBit)},
	{"VK_PIPELINE_STAGE_2_EARLY_FRAGMENT_TESTS_BIT", int64(vkPipelineStage2EarlyFragmentTestsBit)},
	{"VK_PIPELINE_STAGE_2_LATE_FRAGMENT_TESTS_BIT", int64(vkPipelineStage2LateFragmentTestsBit)},
	{"VK_PIPELINE_STAGE_2_COLOR_ATTACHMENT_OUTPUT_BIT", int64(vkPipelineStage2ColorAttachmentOutputBit)},
	{"VK_PIPELINE_STAGE_2_ALL_TRANSFER_BIT", int64(vkPipelineStage2AllTransferBit)},
	{"VK_PIPELINE_STAGE_2_BOTTOM_OF_PIPE_BIT", int64(vkPipelineStage2BottomOfPipeBit)},
	{"VK_PIPELINE_STAGE_2_HOST_BIT", int64(vkPipelineStage2HostBit)},
	{"VK_PIPELINE_STAGE_2_ALL_GRAPHICS_BIT", int64(vkPipelineStage2AllGraphicsBit)},
	{"VK_PIPELINE_STAGE_2_ALL_COMMANDS_BIT", int64(vkPipelineStage2AllCommandsBit)},
	{"VK_PIPELINE_STAGE_2_COPY_BIT", int64(vkPipelineStage2CopyBit)},
	{"VK_PIPELINE_STAGE_2_RESOLVE_BIT", int64(vkPipelineStage2ResolveBit)},
	{"VK_PIPELINE_STAGE_2_BLIT_BIT", int64(vkPipelineStage2BlitBit)},
	{"VK_PIPELINE_STAGE_2_CLEAR_BIT", int64(vkPipelineStage2ClearBit)},
	{"VK_PIPELINE_STAGE_2_INDEX_INPUT_BIT", int64(vkPipelineStage2IndexInputBit)},
	{"VK_PIPELINE_STAGE_2_VERTEX_ATTRIBUTE_INPUT_BIT", int64(vkPipelineStage2VertexAttributeInputBit)},
	{"VK_ACCESS_2_NONE", int64(vkAccess2None)},
	{"VK_ACCESS_2_INDEX_READ_BIT", int64(vkAccess2IndexReadBit)},
	{"VK_ACCESS_2_VERTEX_ATTRIBUTE_READ_BIT", int64(vkAccess2VertexAttributeReadBit)},
	{"VK_ACCESS_2_UNIFORM_READ_BIT", int64(vkAccess2UniformReadBit)},
	{"VK_ACCESS_2_SHADER_READ_BIT", int64(vkAccess2ShaderReadBit)},
	{"VK_ACCESS_2_SHADER_WRITE_BIT", int64(vkAccess2ShaderWriteBit)},
	{"VK_ACCESS_2_COLOR_ATTACHMENT_READ_BIT", int64(vkAccess2ColorAttachmentReadBit)},
	{"VK_ACCESS_2_COLOR_ATTACHMENT_WRITE_BIT", int64(vkAccess2ColorAttachmentWriteBit)},
	{"VK_ACCESS_2_DEPTH_STENCIL_ATTACHMENT_READ_BIT", int64(vkAccess2DepthStencilAttachmentReadBit)},
	{"VK_ACCESS_2_DEPTH_STENCIL_ATTACHMENT_WRITE_BIT", int64(vkAccess2DepthStencilAttachmentWriteBit)},
	{"VK_ACCESS_2_TRANSFER_READ_BIT", int64(vkAccess2TransferReadBit)},
	{"VK_ACCESS_2_TRANSFER_WRITE_BIT", int64(vkAccess2TransferWriteBit)},
	{"VK_ACCESS_2_HOST_READ_BIT", int64(vkAccess2HostReadBit)},
	{"VK_ACCESS_2_HOST_WRITE_BIT", int64(vkAccess2HostWriteBit)},
	{"VK_ACCESS_2_MEMORY_READ_BIT", int64(vkAccess2MemoryReadBit)},
	{"VK_ACCESS_2_MEMORY_WRITE_BIT", int64(vkAccess2MemoryWriteBit)},
	{"VK_ACCESS_2_SHADER_SAMPLED_READ_BIT", int64(vkAccess2ShaderSampledReadBit)},
	{"VK_DEBUG_UTILS_MESSAGE_SEVERITY_VERBOSE_BIT_EXT", int64(vkDebugUtilsMessageSeverityVerboseBitEXT)},
	{"VK_DEBUG_UTILS_MESSAGE_SEVERITY_INFO_BIT_EXT", int64(vkDebugUtilsMessageSeverityInfoBitEXT)},
	{"VK_DEBUG_UTILS_MESSAGE_SEVERITY_WARNING_BIT_EXT", int64(vkDebugUtilsMessageSeverityWarningBitEXT)},
	{"VK_DEBUG_UTILS_MESSAGE_SEVERITY_ERROR_BIT_EXT", int64(vkDebugUtilsMessageSeverityErrorBitEXT)},
	{"VK_DEBUG_UTILS_MESSAGE_TYPE_GENERAL_BIT_EXT", int64(vkDebugUtilsMessageTypeGeneralBitEXT)},
	{"VK_DEBUG_UTILS_MESSAGE_TYPE_VALIDATION_BIT_EXT", int64(vkDebugUtilsMessageTypeValidationBitEXT)},
	{"VK_DEBUG_UTILS_MESSAGE_TYPE_PERFORMANCE_BIT_EXT", int64(vkDebugUtilsMessageTypePerformanceBitEXT)},
	{"VK_VALIDATION_FEATURE_ENABLE_GPU_ASSISTED_EXT", int64(vkValidationFeatureEnableGpuAssistedEXT)},
	{"VK_VALIDATION_FEATURE_ENABLE_BEST_PRACTICES_EXT", int64(vkValidationFeatureEnableBestPracticesEXT)},
	{"VK_VALIDATION_FEATURE_ENABLE_SYNCHRONIZATION_VALIDATION_EXT", int64(vkValidationFeatureEnableSynchronizationValidationEXT)},
	{"VK_SHADER_FLOAT_CONTROLS_INDEPENDENCE_32_BIT_ONLY", int64(vkShaderFloatControlsIndependence32BitOnly)},
	{"VK_SHADER_FLOAT_CONTROLS_INDEPENDENCE_ALL", int64(vkShaderFloatControlsIndependenceAll)},
	{"VK_SHADER_FLOAT_CONTROLS_INDEPENDENCE_NONE", int64(vkShaderFloatControlsIndependenceNone)},
}
