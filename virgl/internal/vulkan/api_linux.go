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

// Package vulkan draws with Vulkan 1.3. It calls the Vulkan loader through purego, without cgo.
//
// # Files
//
// api_linux.go loads the loader and resolves the functions. vk_linux.go holds the constants, the
// structures, and one method for each Vulkan function. debug_linux.go collects the messages of the
// validation layer.
//
// # Pointers
//
// A structure of the package has the layout of its C structure, and a test compares each one with
// <vulkan/vulkan.h>. Each pointer member is an unsafe.Pointer, so the garbage collector follows it: a
// structure keeps alive what its members point to, as long as the structure itself is alive.
//
// A call gives Vulkan the address of an object as a uintptr, and two things must hold until the
// call returns: the object is alive, and it is on the heap. The stack of a goroutine can move while
// a callback of the validation layer runs on it, and an object on the heap never moves.
//
// Most methods convert the pointer in the argument list of purego.SyscallN. SyscallN has the
// uintptrescapes pragma, so the compiler moves the object of such an argument to the heap and keeps
// it alive during the call. These methods also call runtime.KeepAlive after the call, so the rule
// does not rest on the pragma alone. The methods that record commands do the same by hand, without
// an allocation: see cmdArgs in vk_linux.go.
//
// Nothing in the package converts a uintptr to a pointer. Vulkan writes the address of mapped memory
// into an unsafe.Pointer, and the debug callback receives its data as a typed pointer.
//
// # Handles and integers
//
// The package builds for 64-bit Linux only. A dispatchable handle is a uintptr and each other handle
// is a uint64, so every handle and every VkDeviceSize is one machine word in a call. VkBool32 is a
// uint32 and VkResult is an int32. No function that the package calls takes a float as an argument:
// the floats of a viewport and of a clear color go through memory. A function with a float argument
// would need purego.RegisterFunc, because SyscallN loads no floating-point register.
//
// # Allocation
//
// A method that records a command allocates nothing, as long as the objects that the caller passes
// by pointer are on the heap already. A device keeps its viewport, its scissor, and its arrays of
// vertex buffers in its own structure and passes the same ones for each draw. Each other method
// allocates the slice of its arguments, and often its create info.
package vulkan

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Names of the loader. A system without the development package has only the first one.
const (
	loaderName         = "libvulkan.so.1"
	loaderFallbackName = "libvulkan.so"
)

type (
	// vkBool32 is VkBool32.
	vkBool32 uint32
	// vkResult is VkResult.
	vkResult int32
	// vkDeviceSize is VkDeviceSize.
	vkDeviceSize uint64
	// vkStructureType is VkStructureType.
	vkStructureType uint32
	// vkFormat is VkFormat.
	vkFormat uint32
)

// Dispatchable handles. Each one is a pointer of the loader.
type (
	vkInstance       uintptr
	vkPhysicalDevice uintptr
	vkDevice         uintptr
	vkQueue          uintptr
	vkCommandBuffer  uintptr
)

// Non-dispatchable handles. Each one is 64 bits on every platform.
type (
	vkBuffer                 uint64
	vkImage                  uint64
	vkImageView              uint64
	vkDeviceMemory           uint64
	vkSampler                uint64
	vkShaderModule           uint64
	vkDescriptorSetLayout    uint64
	vkPipelineLayout         uint64
	vkDescriptorPool         uint64
	vkDescriptorSet          uint64
	vkPipeline               uint64
	vkPipelineCache          uint64
	vkCommandPool            uint64
	vkFence                  uint64
	vkRenderPass             uint64
	vkDebugUtilsMessengerEXT uint64
)

const (
	vkFalse vkBool32 = 0
	vkTrue  vkBool32 = 1
)

// vkBool returns the VkBool32 of b.
func vkBool(b bool) vkBool32 {
	if b {
		return vkTrue
	}
	return vkFalse
}

// The errors that a caller tells apart. errors.Is matches them against an error of vkResultError.
var (
	// errDeviceLost is VK_ERROR_DEVICE_LOST. The device and every object of it are unusable.
	errDeviceLost = errors.New("vulkan: the device is lost")
	// errOutOfHostMemory is VK_ERROR_OUT_OF_HOST_MEMORY.
	errOutOfHostMemory = errors.New("vulkan: out of host memory")
	// errOutOfDeviceMemory is VK_ERROR_OUT_OF_DEVICE_MEMORY.
	errOutOfDeviceMemory = errors.New("vulkan: out of device memory")
	// errOutOfPoolMemory is VK_ERROR_OUT_OF_POOL_MEMORY. The caller allocates from another pool.
	errOutOfPoolMemory = errors.New("vulkan: out of pool memory")
	// errFragmentedPool is VK_ERROR_FRAGMENTED_POOL. The caller allocates from another pool.
	errFragmentedPool = errors.New("vulkan: the pool is fragmented")
)

// resultError is a VkResult that a Vulkan function returned.
type resultError struct {
	op  string   // the Vulkan function
	res vkResult // its result, not vkSuccess
}

func (e *resultError) Error() string {
	return "vulkan: " + e.op + ": " + e.res.String()
}

// Is matches the errors of the package, and errors.ErrUnsupported for a result that tells that the
// system cannot do what the caller asked for.
func (e *resultError) Is(target error) bool {
	switch target {
	case errDeviceLost:
		return e.res == vkErrorDeviceLost
	case errOutOfHostMemory:
		return e.res == vkErrorOutOfHostMemory
	case errOutOfDeviceMemory:
		return e.res == vkErrorOutOfDeviceMemory
	case errOutOfPoolMemory:
		return e.res == vkErrorOutOfPoolMemory
	case errFragmentedPool:
		return e.res == vkErrorFragmentedPool
	case errors.ErrUnsupported:
		switch e.res {
		case vkErrorIncompatibleDriver, vkErrorExtensionNotPresent, vkErrorFeatureNotPresent, vkErrorFormatNotSupported:
			return true
		}
	}
	return false
}

// vkResultError returns nil for vkSuccess, and an error that names op and res for each other result.
// A result above zero, such as vkTimeout, vkNotReady, or vkIncomplete, is not a failure of Vulkan,
// so a caller that expects one checks for it before it calls vkResultError.
func vkResultError(op string, res vkResult) error {
	if res == vkSuccess {
		return nil
	}
	return &resultError{op: op, res: res}
}

// resultOf returns the VkResult in the first result of purego.SyscallN. A C function returns an
// int32 in the low half of the register, and the high half is not defined.
func resultOf(r1 uintptr) vkResult {
	return vkResult(int32(uint32(r1)))
}

// String returns the name of r in the Vulkan headers.
func (r vkResult) String() string {
	switch r {
	case vkSuccess:
		return "VK_SUCCESS"
	case vkNotReady:
		return "VK_NOT_READY"
	case vkTimeout:
		return "VK_TIMEOUT"
	case vkEventSet:
		return "VK_EVENT_SET"
	case vkEventReset:
		return "VK_EVENT_RESET"
	case vkIncomplete:
		return "VK_INCOMPLETE"
	case vkErrorOutOfHostMemory:
		return "VK_ERROR_OUT_OF_HOST_MEMORY"
	case vkErrorOutOfDeviceMemory:
		return "VK_ERROR_OUT_OF_DEVICE_MEMORY"
	case vkErrorInitializationFailed:
		return "VK_ERROR_INITIALIZATION_FAILED"
	case vkErrorDeviceLost:
		return "VK_ERROR_DEVICE_LOST"
	case vkErrorMemoryMapFailed:
		return "VK_ERROR_MEMORY_MAP_FAILED"
	case vkErrorLayerNotPresent:
		return "VK_ERROR_LAYER_NOT_PRESENT"
	case vkErrorExtensionNotPresent:
		return "VK_ERROR_EXTENSION_NOT_PRESENT"
	case vkErrorFeatureNotPresent:
		return "VK_ERROR_FEATURE_NOT_PRESENT"
	case vkErrorIncompatibleDriver:
		return "VK_ERROR_INCOMPATIBLE_DRIVER"
	case vkErrorTooManyObjects:
		return "VK_ERROR_TOO_MANY_OBJECTS"
	case vkErrorFormatNotSupported:
		return "VK_ERROR_FORMAT_NOT_SUPPORTED"
	case vkErrorFragmentedPool:
		return "VK_ERROR_FRAGMENTED_POOL"
	case vkErrorUnknown:
		return "VK_ERROR_UNKNOWN"
	case vkErrorOutOfPoolMemory:
		return "VK_ERROR_OUT_OF_POOL_MEMORY"
	case vkErrorInvalidExternalHandle:
		return "VK_ERROR_INVALID_EXTERNAL_HANDLE"
	case vkErrorFragmentation:
		return "VK_ERROR_FRAGMENTATION"
	case vkErrorInvalidOpaqueCaptureAddress:
		return "VK_ERROR_INVALID_OPAQUE_CAPTURE_ADDRESS"
	case vkPipelineCompileRequired:
		return "VK_PIPELINE_COMPILE_REQUIRED"
	case vkErrorValidationFailedEXT:
		return "VK_ERROR_VALIDATION_FAILED_EXT"
	}
	return fmt.Sprintf("VkResult(%d)", int32(r))
}

// cString returns s with a NUL byte after it, as a C function reads a string. Vulkan names have no
// NUL byte, and a string that has one ends there for the C function.
func cString(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

// maxCString is the longest C string that goString reads, in bytes. A message of the validation
// layer has a few kilobytes.
const maxCString = 64 << 10

// goString returns a copy of the C string at p, without its NUL byte. It reads at most maxCString
// bytes, and it returns "" for a nil pointer.
func goString(p unsafe.Pointer) string {
	if p == nil {
		return ""
	}
	n := 0
	for n < maxCString && *(*byte)(unsafe.Add(p, n)) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(p), n))
}

// fixedString returns the C string in the array b, which a Vulkan structure holds: the bytes before
// the first NUL byte, or all of b when it has none.
func fixedString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// slicePointer returns the pointer that a Vulkan structure holds for the array s: its first element,
// or nil for an empty slice.
func slicePointer[T any](s []T) unsafe.Pointer {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Pointer(unsafe.SliceData(s))
}

// proc names one Vulkan function and the place that gets its address.
type proc struct {
	addr     *uintptr
	name     string
	optional bool // an extension that is not enabled leaves the address 0
}

// resolveProcs sets the address of each function with get. A function that is not optional and
// that get does not know is an error that wraps errors.ErrUnsupported: the driver is older than
// Vulkan 1.3, or the library is not a Vulkan loader.
func resolveProcs(get func(name string) uintptr, procs []proc) error {
	for _, p := range procs {
		*p.addr = get(p.name)
		if *p.addr == 0 && !p.optional {
			return fmt.Errorf("vulkan: %w: the function %s is missing", errors.ErrUnsupported, p.name)
		}
	}
	return nil
}

// globalFuncs are the functions that work without an instance.
type globalFuncs struct {
	enumerateInstanceVersion             uintptr
	enumerateInstanceExtensionProperties uintptr
	enumerateInstanceLayerProperties     uintptr
	createInstance                       uintptr
}

func (f *globalFuncs) procs() []proc {
	return []proc{
		{&f.enumerateInstanceVersion, "vkEnumerateInstanceVersion", false},
		{&f.enumerateInstanceExtensionProperties, "vkEnumerateInstanceExtensionProperties", false},
		{&f.enumerateInstanceLayerProperties, "vkEnumerateInstanceLayerProperties", false},
		{&f.createInstance, "vkCreateInstance", false},
	}
}

// instanceFuncs are the functions of one instance and of its physical devices.
type instanceFuncs struct {
	destroyInstance                        uintptr
	enumeratePhysicalDevices               uintptr
	getPhysicalDeviceProperties            uintptr
	getPhysicalDeviceProperties2           uintptr
	getPhysicalDeviceFeatures2             uintptr
	getPhysicalDeviceQueueFamilyProperties uintptr
	getPhysicalDeviceMemoryProperties      uintptr
	getPhysicalDeviceFormatProperties      uintptr
	getPhysicalDeviceImageFormatProperties uintptr
	enumerateDeviceExtensionProperties     uintptr
	createDevice                           uintptr
	getDeviceProcAddr                      uintptr

	// VK_EXT_debug_utils. They are 0 when the instance did not enable the extension.
	createDebugUtilsMessengerEXT  uintptr
	destroyDebugUtilsMessengerEXT uintptr
}

func (f *instanceFuncs) procs() []proc {
	return []proc{
		{&f.destroyInstance, "vkDestroyInstance", false},
		{&f.enumeratePhysicalDevices, "vkEnumeratePhysicalDevices", false},
		{&f.getPhysicalDeviceProperties, "vkGetPhysicalDeviceProperties", false},
		{&f.getPhysicalDeviceProperties2, "vkGetPhysicalDeviceProperties2", false},
		{&f.getPhysicalDeviceFeatures2, "vkGetPhysicalDeviceFeatures2", false},
		{&f.getPhysicalDeviceQueueFamilyProperties, "vkGetPhysicalDeviceQueueFamilyProperties", false},
		{&f.getPhysicalDeviceMemoryProperties, "vkGetPhysicalDeviceMemoryProperties", false},
		{&f.getPhysicalDeviceFormatProperties, "vkGetPhysicalDeviceFormatProperties", false},
		{&f.getPhysicalDeviceImageFormatProperties, "vkGetPhysicalDeviceImageFormatProperties", false},
		{&f.enumerateDeviceExtensionProperties, "vkEnumerateDeviceExtensionProperties", false},
		{&f.createDevice, "vkCreateDevice", false},
		{&f.getDeviceProcAddr, "vkGetDeviceProcAddr", false},
		{&f.createDebugUtilsMessengerEXT, "vkCreateDebugUtilsMessengerEXT", true},
		{&f.destroyDebugUtilsMessengerEXT, "vkDestroyDebugUtilsMessengerEXT", true},
	}
}

// deviceFuncs are the functions of one device. vkGetDeviceProcAddr returns the functions of the
// driver itself, so a call does not go through the dispatch of the loader. Each one is in the core
// of Vulkan 1.3.
type deviceFuncs struct {
	destroyDevice  uintptr
	getDeviceQueue uintptr
	deviceWaitIdle uintptr

	createBuffer                 uintptr
	destroyBuffer                uintptr
	getBufferMemoryRequirements2 uintptr
	bindBufferMemory             uintptr
	createImage                  uintptr
	destroyImage                 uintptr
	getImageMemoryRequirements2  uintptr
	bindImageMemory              uintptr
	createImageView              uintptr
	destroyImageView             uintptr
	allocateMemory               uintptr
	freeMemory                   uintptr
	mapMemory                    uintptr
	unmapMemory                  uintptr
	flushMappedMemoryRanges      uintptr
	invalidateMappedMemoryRanges uintptr
	createSampler                uintptr
	destroySampler               uintptr
	createShaderModule           uintptr
	destroyShaderModule          uintptr
	createDescriptorSetLayout    uintptr
	destroyDescriptorSetLayout   uintptr
	createPipelineLayout         uintptr
	destroyPipelineLayout        uintptr
	createDescriptorPool         uintptr
	resetDescriptorPool          uintptr
	destroyDescriptorPool        uintptr
	allocateDescriptorSets       uintptr
	updateDescriptorSets         uintptr
	createGraphicsPipelines      uintptr
	destroyPipeline              uintptr
	createPipelineCache          uintptr
	destroyPipelineCache         uintptr
	createCommandPool            uintptr
	resetCommandPool             uintptr
	destroyCommandPool           uintptr
	allocateCommandBuffers       uintptr
	freeCommandBuffers           uintptr
	beginCommandBuffer           uintptr
	endCommandBuffer             uintptr
	createFence                  uintptr
	destroyFence                 uintptr
	resetFences                  uintptr
	getFenceStatus               uintptr
	waitForFences                uintptr
	queueSubmit2                 uintptr
	cmdPipelineBarrier2          uintptr
	cmdBeginRendering            uintptr
	cmdEndRendering              uintptr
	cmdBindPipeline              uintptr
	cmdBindDescriptorSets        uintptr
	cmdBindVertexBuffers2        uintptr
	cmdBindIndexBuffer           uintptr
	cmdSetViewport               uintptr
	cmdSetScissor                uintptr
	cmdSetCullMode               uintptr
	cmdSetFrontFace              uintptr
	cmdSetPrimitiveTopology      uintptr
	cmdSetDepthTestEnable        uintptr
	cmdSetDepthWriteEnable       uintptr
	cmdSetDepthCompareOp         uintptr
	cmdSetStencilTestEnable      uintptr
	cmdSetStencilOp              uintptr
	cmdSetStencilCompareMask     uintptr
	cmdSetStencilWriteMask       uintptr
	cmdSetStencilReference       uintptr
	cmdDraw                      uintptr
	cmdDrawIndexed               uintptr
	cmdCopyBuffer                uintptr
	cmdCopyImage                 uintptr
	cmdCopyBufferToImage         uintptr
	cmdCopyImageToBuffer         uintptr
	cmdFillBuffer                uintptr
	cmdClearColorImage           uintptr
	cmdClearDepthStencilImage    uintptr
	cmdClearAttachments          uintptr
}

func (f *deviceFuncs) procs() []proc {
	return []proc{
		{&f.destroyDevice, "vkDestroyDevice", false},
		{&f.getDeviceQueue, "vkGetDeviceQueue", false},
		{&f.deviceWaitIdle, "vkDeviceWaitIdle", false},
		{&f.createBuffer, "vkCreateBuffer", false},
		{&f.destroyBuffer, "vkDestroyBuffer", false},
		{&f.getBufferMemoryRequirements2, "vkGetBufferMemoryRequirements2", false},
		{&f.bindBufferMemory, "vkBindBufferMemory", false},
		{&f.createImage, "vkCreateImage", false},
		{&f.destroyImage, "vkDestroyImage", false},
		{&f.getImageMemoryRequirements2, "vkGetImageMemoryRequirements2", false},
		{&f.bindImageMemory, "vkBindImageMemory", false},
		{&f.createImageView, "vkCreateImageView", false},
		{&f.destroyImageView, "vkDestroyImageView", false},
		{&f.allocateMemory, "vkAllocateMemory", false},
		{&f.freeMemory, "vkFreeMemory", false},
		{&f.mapMemory, "vkMapMemory", false},
		{&f.unmapMemory, "vkUnmapMemory", false},
		{&f.flushMappedMemoryRanges, "vkFlushMappedMemoryRanges", false},
		{&f.invalidateMappedMemoryRanges, "vkInvalidateMappedMemoryRanges", false},
		{&f.createSampler, "vkCreateSampler", false},
		{&f.destroySampler, "vkDestroySampler", false},
		{&f.createShaderModule, "vkCreateShaderModule", false},
		{&f.destroyShaderModule, "vkDestroyShaderModule", false},
		{&f.createDescriptorSetLayout, "vkCreateDescriptorSetLayout", false},
		{&f.destroyDescriptorSetLayout, "vkDestroyDescriptorSetLayout", false},
		{&f.createPipelineLayout, "vkCreatePipelineLayout", false},
		{&f.destroyPipelineLayout, "vkDestroyPipelineLayout", false},
		{&f.createDescriptorPool, "vkCreateDescriptorPool", false},
		{&f.resetDescriptorPool, "vkResetDescriptorPool", false},
		{&f.destroyDescriptorPool, "vkDestroyDescriptorPool", false},
		{&f.allocateDescriptorSets, "vkAllocateDescriptorSets", false},
		{&f.updateDescriptorSets, "vkUpdateDescriptorSets", false},
		{&f.createGraphicsPipelines, "vkCreateGraphicsPipelines", false},
		{&f.destroyPipeline, "vkDestroyPipeline", false},
		{&f.createPipelineCache, "vkCreatePipelineCache", false},
		{&f.destroyPipelineCache, "vkDestroyPipelineCache", false},
		{&f.createCommandPool, "vkCreateCommandPool", false},
		{&f.resetCommandPool, "vkResetCommandPool", false},
		{&f.destroyCommandPool, "vkDestroyCommandPool", false},
		{&f.allocateCommandBuffers, "vkAllocateCommandBuffers", false},
		{&f.freeCommandBuffers, "vkFreeCommandBuffers", false},
		{&f.beginCommandBuffer, "vkBeginCommandBuffer", false},
		{&f.endCommandBuffer, "vkEndCommandBuffer", false},
		{&f.createFence, "vkCreateFence", false},
		{&f.destroyFence, "vkDestroyFence", false},
		{&f.resetFences, "vkResetFences", false},
		{&f.getFenceStatus, "vkGetFenceStatus", false},
		{&f.waitForFences, "vkWaitForFences", false},
		{&f.queueSubmit2, "vkQueueSubmit2", false},
		{&f.cmdPipelineBarrier2, "vkCmdPipelineBarrier2", false},
		{&f.cmdBeginRendering, "vkCmdBeginRendering", false},
		{&f.cmdEndRendering, "vkCmdEndRendering", false},
		{&f.cmdBindPipeline, "vkCmdBindPipeline", false},
		{&f.cmdBindDescriptorSets, "vkCmdBindDescriptorSets", false},
		{&f.cmdBindVertexBuffers2, "vkCmdBindVertexBuffers2", false},
		{&f.cmdBindIndexBuffer, "vkCmdBindIndexBuffer", false},
		{&f.cmdSetViewport, "vkCmdSetViewport", false},
		{&f.cmdSetScissor, "vkCmdSetScissor", false},
		{&f.cmdSetCullMode, "vkCmdSetCullMode", false},
		{&f.cmdSetFrontFace, "vkCmdSetFrontFace", false},
		{&f.cmdSetPrimitiveTopology, "vkCmdSetPrimitiveTopology", false},
		{&f.cmdSetDepthTestEnable, "vkCmdSetDepthTestEnable", false},
		{&f.cmdSetDepthWriteEnable, "vkCmdSetDepthWriteEnable", false},
		{&f.cmdSetDepthCompareOp, "vkCmdSetDepthCompareOp", false},
		{&f.cmdSetStencilTestEnable, "vkCmdSetStencilTestEnable", false},
		{&f.cmdSetStencilOp, "vkCmdSetStencilOp", false},
		{&f.cmdSetStencilCompareMask, "vkCmdSetStencilCompareMask", false},
		{&f.cmdSetStencilWriteMask, "vkCmdSetStencilWriteMask", false},
		{&f.cmdSetStencilReference, "vkCmdSetStencilReference", false},
		{&f.cmdDraw, "vkCmdDraw", false},
		{&f.cmdDrawIndexed, "vkCmdDrawIndexed", false},
		{&f.cmdCopyBuffer, "vkCmdCopyBuffer", false},
		{&f.cmdCopyImage, "vkCmdCopyImage", false},
		{&f.cmdCopyBufferToImage, "vkCmdCopyBufferToImage", false},
		{&f.cmdCopyImageToBuffer, "vkCmdCopyImageToBuffer", false},
		{&f.cmdFillBuffer, "vkCmdFillBuffer", false},
		{&f.cmdClearColorImage, "vkCmdClearColorImage", false},
		{&f.cmdClearDepthStencilImage, "vkCmdClearDepthStencilImage", false},
		{&f.cmdClearAttachments, "vkCmdClearAttachments", false},
	}
}

// library is the loaded Vulkan loader.
type library struct {
	getInstanceProcAddr uintptr // vkGetInstanceProcAddr
	getDeviceProcAddr   uintptr // vkGetDeviceProcAddr of the loader; a device uses the one of its instance
	global              globalFuncs
}

var (
	libraryOnce sync.Once
	theLibrary  *library
	errLibrary  error
)

// loadLibrary loads the Vulkan loader and resolves the functions that need no instance. It does the
// work once and returns the same result after that. The error wraps errors.ErrUnsupported when the
// system has no loader or the loader is older than Vulkan 1.1.
func loadLibrary() (*library, error) {
	libraryOnce.Do(func() {
		theLibrary, errLibrary = openLibrary()
	})
	return theLibrary, errLibrary
}

func openLibrary() (*library, error) {
	// RTLD_LOCAL keeps the symbols of the loader out of the lookup of each library that the process
	// loads later. The loader stays loaded until the process ends: drivers and layers do not all
	// survive an unload.
	handle, err := purego.Dlopen(loaderName, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		var err2 error
		if handle, err2 = purego.Dlopen(loaderFallbackName, purego.RTLD_NOW|purego.RTLD_LOCAL); err2 != nil {
			return nil, fmt.Errorf("vulkan: %w: cannot load the Vulkan loader: %v; %v", errors.ErrUnsupported, err, err2)
		}
	}
	l := &library{}
	symbols := []proc{
		{&l.getInstanceProcAddr, "vkGetInstanceProcAddr", false},
		{&l.getDeviceProcAddr, "vkGetDeviceProcAddr", false},
	}
	for _, s := range symbols {
		if *s.addr, err = purego.Dlsym(handle, s.name); err != nil || *s.addr == 0 {
			return nil, fmt.Errorf("vulkan: %w: the Vulkan loader has no %s: %v", errors.ErrUnsupported, s.name, err)
		}
	}
	// A loader of Vulkan 1.0 has no vkEnumerateInstanceVersion, so resolveProcs refuses it.
	if err := resolveProcs(func(name string) uintptr { return l.instanceProc(0, name) }, l.global.procs()); err != nil {
		return nil, err
	}
	return l, nil
}

// instanceProc returns the address of the function name of the instance, or 0. The instance 0
// gives the functions that need no instance.
func (l *library) instanceProc(instance vkInstance, name string) uintptr {
	cname := cString(name)
	addr, _, _ := purego.SyscallN(l.getInstanceProcAddr, uintptr(instance), uintptr(unsafe.Pointer(unsafe.SliceData(cname))))
	runtime.KeepAlive(cname)
	return addr
}

// deviceProc returns the address of the function name of the device, or 0. getDeviceProcAddr is the
// vkGetDeviceProcAddr of the instance of the device.
func deviceProc(getDeviceProcAddr uintptr, device vkDevice, name string) uintptr {
	cname := cString(name)
	addr, _, _ := purego.SyscallN(getDeviceProcAddr, uintptr(device), uintptr(unsafe.Pointer(unsafe.SliceData(cname))))
	runtime.KeepAlive(cname)
	return addr
}
