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
	"runtime"
	"slices"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Versions of the API, as VK_MAKE_API_VERSION packs them: 3 bits of variant, 7 bits of major,
// 10 bits of minor, and 12 bits of patch.
const (
	vkAPIVersion1_0 uint32 = 1 << 22
	vkAPIVersion1_3 uint32 = 1<<22 | 3<<12
)

// versionString returns v as major.minor.patch.
func versionString(v uint32) string {
	return fmt.Sprintf("%d.%d.%d", v>>22&0x7F, v>>12&0x3FF, v&0xFFF)
}

// versionAtLeast reports whether v is a version of Vulkan, with the variant 0, that is at least min.
// The patch does not count: it tells the version of the headers, not what the API can do.
func versionAtLeast(v, min uint32) bool {
	return v>>29 == 0 && v>>12 >= min>>12
}

// Special values of the API.
const (
	vkWholeSize            vkDeviceSize = math.MaxUint64 // VK_WHOLE_SIZE
	vkQueueFamilyIgnored   uint32       = math.MaxUint32 // VK_QUEUE_FAMILY_IGNORED
	vkRemainingMipLevels   uint32       = math.MaxUint32 // VK_REMAINING_MIP_LEVELS
	vkRemainingArrayLayers uint32       = math.MaxUint32 // VK_REMAINING_ARRAY_LAYERS
	vkAttachmentUnused     uint32       = math.MaxUint32 // VK_ATTACHMENT_UNUSED
)

// Names of the device extensions that the package uses.
const (
	// The two names of the instance divisor of a vertex attribute. The KHR extension replaced the
	// EXT one, and both have the same structures for the features and for the pipeline.
	vertexAttributeDivisorKHRExtension = "VK_KHR_vertex_attribute_divisor"
	vertexAttributeDivisorEXTExtension = "VK_EXT_vertex_attribute_divisor"
	// The restart index in a list of points, lines, or triangles.
	primitiveTopologyListRestartExtension = "VK_EXT_primitive_topology_list_restart"
	// Bresenham lines. A device works without it.
	lineRasterizationExtension = "VK_EXT_line_rasterization"
)

// Structure types, VkStructureType.
const (
	vkStructureTypeApplicationInfo                                       vkStructureType = 0
	vkStructureTypeInstanceCreateInfo                                    vkStructureType = 1
	vkStructureTypeDeviceQueueCreateInfo                                 vkStructureType = 2
	vkStructureTypeDeviceCreateInfo                                      vkStructureType = 3
	vkStructureTypeMemoryAllocateInfo                                    vkStructureType = 5
	vkStructureTypeMappedMemoryRange                                     vkStructureType = 6
	vkStructureTypeFenceCreateInfo                                       vkStructureType = 8
	vkStructureTypeBufferCreateInfo                                      vkStructureType = 12
	vkStructureTypeImageCreateInfo                                       vkStructureType = 14
	vkStructureTypeImageViewCreateInfo                                   vkStructureType = 15
	vkStructureTypeShaderModuleCreateInfo                                vkStructureType = 16
	vkStructureTypePipelineCacheCreateInfo                               vkStructureType = 17
	vkStructureTypePipelineShaderStageCreateInfo                         vkStructureType = 18
	vkStructureTypePipelineVertexInputStateCreateInfo                    vkStructureType = 19
	vkStructureTypePipelineInputAssemblyStateCreateInfo                  vkStructureType = 20
	vkStructureTypePipelineViewportStateCreateInfo                       vkStructureType = 22
	vkStructureTypePipelineRasterizationStateCreateInfo                  vkStructureType = 23
	vkStructureTypePipelineMultisampleStateCreateInfo                    vkStructureType = 24
	vkStructureTypePipelineDepthStencilStateCreateInfo                   vkStructureType = 25
	vkStructureTypePipelineColorBlendStateCreateInfo                     vkStructureType = 26
	vkStructureTypePipelineDynamicStateCreateInfo                        vkStructureType = 27
	vkStructureTypeGraphicsPipelineCreateInfo                            vkStructureType = 28
	vkStructureTypePipelineLayoutCreateInfo                              vkStructureType = 30
	vkStructureTypeSamplerCreateInfo                                     vkStructureType = 31
	vkStructureTypeDescriptorSetLayoutCreateInfo                         vkStructureType = 32
	vkStructureTypeDescriptorPoolCreateInfo                              vkStructureType = 33
	vkStructureTypeDescriptorSetAllocateInfo                             vkStructureType = 34
	vkStructureTypeWriteDescriptorSet                                    vkStructureType = 35
	vkStructureTypeCommandPoolCreateInfo                                 vkStructureType = 39
	vkStructureTypeCommandBufferAllocateInfo                             vkStructureType = 40
	vkStructureTypeCommandBufferBeginInfo                                vkStructureType = 42
	vkStructureTypePhysicalDeviceVulkan11Features                        vkStructureType = 49
	vkStructureTypePhysicalDeviceVulkan12Features                        vkStructureType = 51
	vkStructureTypePhysicalDeviceVulkan12Properties                      vkStructureType = 52
	vkStructureTypePhysicalDeviceVulkan13Features                        vkStructureType = 53
	vkStructureTypeRenderingInfo                                         vkStructureType = 1000044000
	vkStructureTypeRenderingAttachmentInfo                               vkStructureType = 1000044001
	vkStructureTypePipelineRenderingCreateInfo                           vkStructureType = 1000044002
	vkStructureTypePhysicalDeviceFeatures2                               vkStructureType = 1000059000
	vkStructureTypePhysicalDeviceProperties2                             vkStructureType = 1000059001
	vkStructureTypeMemoryDedicatedRequirements                           vkStructureType = 1000127000
	vkStructureTypeMemoryDedicatedAllocateInfo                           vkStructureType = 1000127001
	vkStructureTypeDebugUtilsObjectNameInfoEXT                           vkStructureType = 1000128000
	vkStructureTypeDebugUtilsLabelEXT                                    vkStructureType = 1000128002
	vkStructureTypeDebugUtilsMessengerCallbackDataEXT                    vkStructureType = 1000128003
	vkStructureTypeDebugUtilsMessengerCreateInfoEXT                      vkStructureType = 1000128004
	vkStructureTypeBufferMemoryRequirementsInfo2                         vkStructureType = 1000146000
	vkStructureTypeImageMemoryRequirementsInfo2                          vkStructureType = 1000146001
	vkStructureTypeMemoryRequirements2                                   vkStructureType = 1000146003
	vkStructureTypePhysicalDeviceVertexAttributeDivisorPropertiesEXT     vkStructureType = 1000190000
	vkStructureTypePipelineVertexInputDivisorStateCreateInfoEXT          vkStructureType = 1000190001
	vkStructureTypePhysicalDeviceVertexAttributeDivisorFeaturesEXT       vkStructureType = 1000190002
	vkStructureTypePhysicalDeviceFloatControlsProperties                 vkStructureType = 1000197000
	vkStructureTypeValidationFeaturesEXT                                 vkStructureType = 1000247000
	vkStructureTypePhysicalDeviceLineRasterizationFeaturesEXT            vkStructureType = 1000259000
	vkStructureTypePipelineRasterizationLineStateCreateInfoEXT           vkStructureType = 1000259001
	vkStructureTypeMemoryBarrier2                                        vkStructureType = 1000314000
	vkStructureTypeBufferMemoryBarrier2                                  vkStructureType = 1000314001
	vkStructureTypeImageMemoryBarrier2                                   vkStructureType = 1000314002
	vkStructureTypeDependencyInfo                                        vkStructureType = 1000314003
	vkStructureTypeSubmitInfo2                                           vkStructureType = 1000314004
	vkStructureTypeCommandBufferSubmitInfo                               vkStructureType = 1000314006
	vkStructureTypePhysicalDevicePrimitiveTopologyListRestartFeaturesEXT vkStructureType = 1000356000
	vkStructureTypePhysicalDeviceVertexAttributeDivisorPropertiesKHR     vkStructureType = 1000525000
)

// Results, VkResult.
const (
	vkSuccess                          vkResult = 0
	vkNotReady                         vkResult = 1
	vkTimeout                          vkResult = 2
	vkEventSet                         vkResult = 3
	vkEventReset                       vkResult = 4
	vkIncomplete                       vkResult = 5
	vkErrorOutOfHostMemory             vkResult = -1
	vkErrorOutOfDeviceMemory           vkResult = -2
	vkErrorInitializationFailed        vkResult = -3
	vkErrorDeviceLost                  vkResult = -4
	vkErrorMemoryMapFailed             vkResult = -5
	vkErrorLayerNotPresent             vkResult = -6
	vkErrorExtensionNotPresent         vkResult = -7
	vkErrorFeatureNotPresent           vkResult = -8
	vkErrorIncompatibleDriver          vkResult = -9
	vkErrorTooManyObjects              vkResult = -10
	vkErrorFormatNotSupported          vkResult = -11
	vkErrorFragmentedPool              vkResult = -12
	vkErrorUnknown                     vkResult = -13
	vkErrorOutOfPoolMemory             vkResult = -1000069000
	vkErrorInvalidExternalHandle       vkResult = -1000072003
	vkErrorFragmentation               vkResult = -1000161000
	vkErrorInvalidOpaqueCaptureAddress vkResult = -1000257000
	vkPipelineCompileRequired          vkResult = 0x3b9f5228
	vkErrorValidationFailedEXT         vkResult = -1000011001
)

// Physical device types, VkPhysicalDeviceType.
const (
	vkPhysicalDeviceTypeOther         = 0
	vkPhysicalDeviceTypeIntegratedGpu = 1
	vkPhysicalDeviceTypeDiscreteGpu   = 2
	vkPhysicalDeviceTypeVirtualGpu    = 3
	vkPhysicalDeviceTypeCpu           = 4
)

// Queue capabilities, VkQueueFlagBits.
const (
	vkQueueGraphicsBit = 0x1
	vkQueueComputeBit  = 0x2
	vkQueueTransferBit = 0x4
)

// Memory properties, VkMemoryPropertyFlagBits and VkMemoryHeapFlagBits.
const (
	vkMemoryPropertyDeviceLocalBit     = 0x1
	vkMemoryPropertyHostVisibleBit     = 0x2
	vkMemoryPropertyHostCoherentBit    = 0x4
	vkMemoryPropertyHostCachedBit      = 0x8
	vkMemoryPropertyLazilyAllocatedBit = 0x10
	vkMemoryHeapDeviceLocalBit         = 0x1
)

// Formats, VkFormat.
const (
	vkFormatUndefined          vkFormat = 0
	vkFormatR8Unorm            vkFormat = 9
	vkFormatR8G8B8A8Unorm      vkFormat = 37
	vkFormatR8G8B8A8Uint       vkFormat = 41
	vkFormatB8G8R8A8Unorm      vkFormat = 44
	vkFormatR16G16Uint         vkFormat = 81
	vkFormatR16G16B16A16Sfloat vkFormat = 97
	vkFormatR32Uint            vkFormat = 98
	vkFormatR32Sfloat          vkFormat = 100
	vkFormatR32G32Sfloat       vkFormat = 103
	vkFormatR32G32B32Sfloat    vkFormat = 106
	vkFormatR32G32B32A32Sfloat vkFormat = 109
	vkFormatD16Unorm           vkFormat = 124
	vkFormatX8D24UnormPack32   vkFormat = 125
	vkFormatD32Sfloat          vkFormat = 126
	vkFormatS8Uint             vkFormat = 127
	vkFormatD24UnormS8Uint     vkFormat = 129
	vkFormatD32SfloatS8Uint    vkFormat = 130
)

// Format features, VkFormatFeatureFlagBits.
const (
	vkFormatFeatureSampledImageBit             = 0x1
	vkFormatFeatureVertexBufferBit             = 0x40
	vkFormatFeatureColorAttachmentBit          = 0x80
	vkFormatFeatureColorAttachmentBlendBit     = 0x100
	vkFormatFeatureDepthStencilAttachmentBit   = 0x200
	vkFormatFeatureBlitSrcBit                  = 0x400
	vkFormatFeatureBlitDstBit                  = 0x800
	vkFormatFeatureSampledImageFilterLinearBit = 0x1000
	vkFormatFeatureTransferSrcBit              = 0x4000
	vkFormatFeatureTransferDstBit              = 0x8000
)

// Images: VkImageType, VkImageTiling, VkImageUsageFlagBits, VkSampleCountFlagBits, VkSharingMode.
const (
	vkImageType1D                         = 0
	vkImageType2D                         = 1
	vkImageType3D                         = 2
	vkImageTilingOptimal                  = 0
	vkImageTilingLinear                   = 1
	vkImageUsageTransferSrcBit            = 0x1
	vkImageUsageTransferDstBit            = 0x2
	vkImageUsageSampledBit                = 0x4
	vkImageUsageStorageBit                = 0x8
	vkImageUsageColorAttachmentBit        = 0x10
	vkImageUsageDepthStencilAttachmentBit = 0x20
	vkImageUsageTransientAttachmentBit    = 0x40
	vkImageUsageInputAttachmentBit        = 0x80
	vkSampleCount1Bit                     = 0x1
	vkSampleCount4Bit                     = 0x4
	vkSharingModeExclusive                = 0
	vkSharingModeConcurrent               = 1
)

// Image layouts, VkImageLayout.
const (
	vkImageLayoutUndefined                     = 0
	vkImageLayoutGeneral                       = 1
	vkImageLayoutColorAttachmentOptimal        = 2
	vkImageLayoutDepthStencilAttachmentOptimal = 3
	vkImageLayoutDepthStencilReadOnlyOptimal   = 4
	vkImageLayoutShaderReadOnlyOptimal         = 5
	vkImageLayoutTransferSrcOptimal            = 6
	vkImageLayoutTransferDstOptimal            = 7
	vkImageLayoutPreinitialized                = 8
	vkImageLayoutReadOnlyOptimal               = 0x3b9f9490
	vkImageLayoutAttachmentOptimal             = 0x3b9f9491
)

// Image views: VkImageViewType, VkComponentSwizzle, VkImageAspectFlagBits.
const (
	vkImageViewType2D          = 1
	vkComponentSwizzleIdentity = 0
	vkComponentSwizzleZero     = 1
	vkComponentSwizzleOne      = 2
	vkComponentSwizzleR        = 3
	vkComponentSwizzleG        = 4
	vkComponentSwizzleB        = 5
	vkComponentSwizzleA        = 6
	vkImageAspectColorBit      = 0x1
	vkImageAspectDepthBit      = 0x2
	vkImageAspectStencilBit    = 0x4
)

// Buffer usage, VkBufferUsageFlagBits.
const (
	vkBufferUsageTransferSrcBit   = 0x1
	vkBufferUsageTransferDstBit   = 0x2
	vkBufferUsageUniformBufferBit = 0x10
	vkBufferUsageStorageBufferBit = 0x20
	vkBufferUsageIndexBufferBit   = 0x40
	vkBufferUsageVertexBufferBit  = 0x80
)

// Samplers: VkFilter, VkSamplerMipmapMode, VkSamplerAddressMode, VkBorderColor.
const (
	vkFilterNearest                    = 0
	vkFilterLinear                     = 1
	vkSamplerMipmapModeNearest         = 0
	vkSamplerMipmapModeLinear          = 1
	vkSamplerAddressModeRepeat         = 0
	vkSamplerAddressModeMirroredRepeat = 1
	vkSamplerAddressModeClampToEdge    = 2
	vkSamplerAddressModeClampToBorder  = 3
	vkBorderColorFloatTransparentBlack = 0
	vkBorderColorIntTransparentBlack   = 1
	vkBorderColorFloatOpaqueBlack      = 2
	vkBorderColorIntOpaqueBlack        = 3
	vkBorderColorFloatOpaqueWhite      = 4
	vkBorderColorIntOpaqueWhite        = 5
)

// Compare functions, VkCompareOp.
const (
	vkCompareOpNever          = 0
	vkCompareOpLess           = 1
	vkCompareOpEqual          = 2
	vkCompareOpLessOrEqual    = 3
	vkCompareOpGreater        = 4
	vkCompareOpNotEqual       = 5
	vkCompareOpGreaterOrEqual = 6
	vkCompareOpAlways         = 7
)

// Stencil: VkStencilOp, VkStencilFaceFlagBits.
const (
	vkStencilOpKeep              = 0
	vkStencilOpZero              = 1
	vkStencilOpReplace           = 2
	vkStencilOpIncrementAndClamp = 3
	vkStencilOpDecrementAndClamp = 4
	vkStencilOpInvert            = 5
	vkStencilOpIncrementAndWrap  = 6
	vkStencilOpDecrementAndWrap  = 7
	vkStencilFaceFrontBit        = 0x1
	vkStencilFaceBackBit         = 0x2
	vkStencilFaceFrontAndBack    = 3
)

// Shaders and descriptors: VkShaderStageFlagBits, VkDescriptorType, VkDescriptorPoolCreateFlagBits.
const (
	vkShaderStageVertexBit                     = 0x1
	vkShaderStageFragmentBit                   = 0x10
	vkDescriptorTypeSampler                    = 0
	vkDescriptorTypeCombinedImageSampler       = 1
	vkDescriptorTypeSampledImage               = 2
	vkDescriptorTypeUniformBuffer              = 6
	vkDescriptorTypeUniformBufferDynamic       = 8
	vkDescriptorPoolCreateFreeDescriptorSetBit = 0x1
)

// Vertex input and assembly: VkVertexInputRate, VkPrimitiveTopology, VkIndexType.
const (
	vkVertexInputRateVertex          = 0
	vkVertexInputRateInstance        = 1
	vkPrimitiveTopologyPointList     = 0
	vkPrimitiveTopologyLineList      = 1
	vkPrimitiveTopologyLineStrip     = 2
	vkPrimitiveTopologyTriangleList  = 3
	vkPrimitiveTopologyTriangleStrip = 4
	vkPrimitiveTopologyTriangleFan   = 5
	vkIndexTypeUint16                = 0
	vkIndexTypeUint32                = 1
)

// Rasterization: VkPolygonMode, VkCullModeFlagBits, VkFrontFace, VkLineRasterizationModeEXT.
const (
	vkPolygonModeFill                           = 0
	vkCullModeNone                              = 0
	vkCullModeFrontBit                          = 0x1
	vkCullModeBackBit                           = 0x2
	vkCullModeFrontAndBack                      = 3
	vkFrontFaceCounterClockwise                 = 0
	vkFrontFaceClockwise                        = 1
	vkLineRasterizationModeDefaultEXT           = 0
	vkLineRasterizationModeRectangularEXT       = 1
	vkLineRasterizationModeBresenhamEXT         = 2
	vkLineRasterizationModeRectangularSmoothEXT = 3
)

// Blending: VkBlendFactor, VkBlendOp, VkColorComponentFlagBits, VkLogicOp.
const (
	vkBlendFactorZero                  = 0
	vkBlendFactorOne                   = 1
	vkBlendFactorSrcColor              = 2
	vkBlendFactorOneMinusSrcColor      = 3
	vkBlendFactorDstColor              = 4
	vkBlendFactorOneMinusDstColor      = 5
	vkBlendFactorSrcAlpha              = 6
	vkBlendFactorOneMinusSrcAlpha      = 7
	vkBlendFactorDstAlpha              = 8
	vkBlendFactorOneMinusDstAlpha      = 9
	vkBlendFactorConstantColor         = 10
	vkBlendFactorOneMinusConstantColor = 11
	vkBlendFactorConstantAlpha         = 12
	vkBlendFactorOneMinusConstantAlpha = 13
	vkBlendFactorSrcAlphaSaturate      = 14
	vkBlendOpAdd                       = 0
	vkBlendOpSubtract                  = 1
	vkBlendOpReverseSubtract           = 2
	vkBlendOpMin                       = 3
	vkBlendOpMax                       = 4
	vkColorComponentRBit               = 0x1
	vkColorComponentGBit               = 0x2
	vkColorComponentBBit               = 0x4
	vkColorComponentABit               = 0x8
	vkLogicOpCopy                      = 3
)

// Dynamic states, VkDynamicState.
const (
	vkDynamicStateViewport                 = 0
	vkDynamicStateScissor                  = 1
	vkDynamicStateLineWidth                = 2
	vkDynamicStateDepthBias                = 3
	vkDynamicStateBlendConstants           = 4
	vkDynamicStateDepthBounds              = 5
	vkDynamicStateStencilCompareMask       = 6
	vkDynamicStateStencilWriteMask         = 7
	vkDynamicStateStencilReference         = 8
	vkDynamicStateCullMode                 = 0x3b9edcf8
	vkDynamicStateFrontFace                = 0x3b9edcf9
	vkDynamicStatePrimitiveTopology        = 0x3b9edcfa
	vkDynamicStateViewportWithCount        = 0x3b9edcfb
	vkDynamicStateScissorWithCount         = 0x3b9edcfc
	vkDynamicStateVertexInputBindingStride = 0x3b9edcfd
	vkDynamicStateDepthTestEnable          = 0x3b9edcfe
	vkDynamicStateDepthWriteEnable         = 0x3b9edcff
	vkDynamicStateDepthCompareOp           = 0x3b9edd00
	vkDynamicStateDepthBoundsTestEnable    = 0x3b9edd01
	vkDynamicStateStencilTestEnable        = 0x3b9edd02
	vkDynamicStateStencilOp                = 0x3b9edd03
	vkDynamicStateRasterizerDiscardEnable  = 0x3ba08aa9
	vkDynamicStateDepthBiasEnable          = 0x3ba08aaa
	vkDynamicStatePrimitiveRestartEnable   = 0x3ba08aac
)

// Commands: VkPipelineBindPoint, VkCommandPoolCreateFlagBits, VkCommandPoolResetFlagBits, VkCommandBufferLevel, VkCommandBufferUsageFlagBits, VkFenceCreateFlagBits.
const (
	vkPipelineBindPointGraphics              = 0
	vkCommandPoolCreateTransientBit          = 0x1
	vkCommandPoolCreateResetCommandBufferBit = 0x2
	vkCommandPoolResetReleaseResourcesBit    = 0x1
	vkCommandBufferLevelPrimary              = 0
	vkCommandBufferUsageOneTimeSubmitBit     = 0x1
	vkFenceCreateSignaledBit                 = 0x1
)

// Rendering: VkAttachmentLoadOp, VkAttachmentStoreOp, VkResolveModeFlagBits.
const (
	vkAttachmentLoadOpLoad      = 0
	vkAttachmentLoadOpClear     = 1
	vkAttachmentLoadOpDontCare  = 2
	vkAttachmentStoreOpStore    = 0
	vkAttachmentStoreOpDontCare = 1
	vkResolveModeNone           = 0
)

// Pipeline stages of synchronization2, VkPipelineStageFlagBits2. They are 64-bit flags.
const (
	vkPipelineStage2None                     = 0
	vkPipelineStage2TopOfPipeBit             = 0x1
	vkPipelineStage2VertexInputBit           = 0x4
	vkPipelineStage2VertexShaderBit          = 0x8
	vkPipelineStage2FragmentShaderBit        = 0x80
	vkPipelineStage2EarlyFragmentTestsBit    = 0x100
	vkPipelineStage2LateFragmentTestsBit     = 0x200
	vkPipelineStage2ColorAttachmentOutputBit = 0x400
	vkPipelineStage2AllTransferBit           = 0x1000
	vkPipelineStage2BottomOfPipeBit          = 0x2000
	vkPipelineStage2HostBit                  = 0x4000
	vkPipelineStage2AllGraphicsBit           = 0x8000
	vkPipelineStage2AllCommandsBit           = 0x10000
	vkPipelineStage2CopyBit                  = 0x100000000
	vkPipelineStage2ResolveBit               = 0x200000000
	vkPipelineStage2BlitBit                  = 0x400000000
	vkPipelineStage2ClearBit                 = 0x800000000
	vkPipelineStage2IndexInputBit            = 0x1000000000
	vkPipelineStage2VertexAttributeInputBit  = 0x2000000000
)

// Access types of synchronization2, VkAccessFlagBits2. They are 64-bit flags.
const (
	vkAccess2None                           = 0
	vkAccess2IndexReadBit                   = 0x2
	vkAccess2VertexAttributeReadBit         = 0x4
	vkAccess2UniformReadBit                 = 0x8
	vkAccess2ShaderReadBit                  = 0x20
	vkAccess2ShaderWriteBit                 = 0x40
	vkAccess2ColorAttachmentReadBit         = 0x80
	vkAccess2ColorAttachmentWriteBit        = 0x100
	vkAccess2DepthStencilAttachmentReadBit  = 0x200
	vkAccess2DepthStencilAttachmentWriteBit = 0x400
	vkAccess2TransferReadBit                = 0x800
	vkAccess2TransferWriteBit               = 0x1000
	vkAccess2HostReadBit                    = 0x2000
	vkAccess2HostWriteBit                   = 0x4000
	vkAccess2MemoryReadBit                  = 0x8000
	vkAccess2MemoryWriteBit                 = 0x10000
	vkAccess2ShaderSampledReadBit           = 0x100000000
)

// Debug messenger and validation features of the instance.
const (
	vkDebugUtilsMessageSeverityVerboseBitEXT              = 0x1
	vkDebugUtilsMessageSeverityInfoBitEXT                 = 0x10
	vkDebugUtilsMessageSeverityWarningBitEXT              = 0x100
	vkDebugUtilsMessageSeverityErrorBitEXT                = 0x1000
	vkDebugUtilsMessageTypeGeneralBitEXT                  = 0x1
	vkDebugUtilsMessageTypeValidationBitEXT               = 0x2
	vkDebugUtilsMessageTypePerformanceBitEXT              = 0x4
	vkValidationFeatureEnableGpuAssistedEXT               = 0
	vkValidationFeatureEnableBestPracticesEXT             = 2
	vkValidationFeatureEnableSynchronizationValidationEXT = 4
)

// Float controls, VkShaderFloatControlsIndependence.
const (
	vkShaderFloatControlsIndependence32BitOnly = 0
	vkShaderFloatControlsIndependenceAll       = 1
	vkShaderFloatControlsIndependenceNone      = 2
)

// vkOffset2D is VkOffset2D.
type vkOffset2D struct {
	x int32
	y int32
}

// vkExtent2D is VkExtent2D.
type vkExtent2D struct {
	width  uint32
	height uint32
}

// vkOffset3D is VkOffset3D.
type vkOffset3D struct {
	x int32
	y int32
	z int32
}

// vkExtent3D is VkExtent3D.
type vkExtent3D struct {
	width  uint32
	height uint32
	depth  uint32
}

// vkRect2D is VkRect2D.
type vkRect2D struct {
	offset vkOffset2D
	extent vkExtent2D
}

// vkViewport is VkViewport.
type vkViewport struct {
	x        float32
	y        float32
	width    float32
	height   float32
	minDepth float32
	maxDepth float32
}

// vkComponentMapping is VkComponentMapping.
type vkComponentMapping struct {
	r uint32
	g uint32
	b uint32
	a uint32
}

// vkImageSubresourceRange is VkImageSubresourceRange.
type vkImageSubresourceRange struct {
	aspectMask     uint32
	baseMipLevel   uint32
	levelCount     uint32
	baseArrayLayer uint32
	layerCount     uint32
}

// vkImageSubresourceLayers is VkImageSubresourceLayers.
type vkImageSubresourceLayers struct {
	aspectMask     uint32
	mipLevel       uint32
	baseArrayLayer uint32
	layerCount     uint32
}

// vkClearAttachment is VkClearAttachment.
type vkClearAttachment struct {
	aspectMask      uint32
	colorAttachment uint32
	clearValue      vkClearValue
}

// vkClearRect is VkClearRect.
type vkClearRect struct {
	rect           vkRect2D
	baseArrayLayer uint32
	layerCount     uint32
}

// vkApplicationInfo is VkApplicationInfo.
type vkApplicationInfo struct {
	sType              vkStructureType
	pNext              unsafe.Pointer
	pApplicationName   unsafe.Pointer
	applicationVersion uint32
	pEngineName        unsafe.Pointer
	engineVersion      uint32
	apiVersion         uint32
}

// vkInstanceCreateInfo is VkInstanceCreateInfo.
type vkInstanceCreateInfo struct {
	sType                   vkStructureType
	pNext                   unsafe.Pointer
	flags                   uint32
	pApplicationInfo        unsafe.Pointer
	enabledLayerCount       uint32
	ppEnabledLayerNames     unsafe.Pointer
	enabledExtensionCount   uint32
	ppEnabledExtensionNames unsafe.Pointer
}

// vkExtensionProperties is VkExtensionProperties.
type vkExtensionProperties struct {
	extensionName [256]byte
	specVersion   uint32
}

// vkLayerProperties is VkLayerProperties.
type vkLayerProperties struct {
	layerName             [256]byte
	specVersion           uint32
	implementationVersion uint32
	description           [256]byte
}

// vkValidationFeaturesEXT is VkValidationFeaturesEXT.
type vkValidationFeaturesEXT struct {
	sType                          vkStructureType
	pNext                          unsafe.Pointer
	enabledValidationFeatureCount  uint32
	pEnabledValidationFeatures     unsafe.Pointer
	disabledValidationFeatureCount uint32
	pDisabledValidationFeatures    unsafe.Pointer
}

// vkDebugUtilsLabelEXT is VkDebugUtilsLabelEXT.
type vkDebugUtilsLabelEXT struct {
	sType      vkStructureType
	pNext      unsafe.Pointer
	pLabelName unsafe.Pointer
	color      [4]float32
}

// vkDebugUtilsObjectNameInfoEXT is VkDebugUtilsObjectNameInfoEXT.
type vkDebugUtilsObjectNameInfoEXT struct {
	sType        vkStructureType
	pNext        unsafe.Pointer
	objectType   uint32
	objectHandle uint64
	pObjectName  unsafe.Pointer
}

// vkDebugUtilsMessengerCallbackDataEXT is VkDebugUtilsMessengerCallbackDataEXT.
type vkDebugUtilsMessengerCallbackDataEXT struct {
	sType            vkStructureType
	pNext            unsafe.Pointer
	flags            uint32
	pMessageIdName   unsafe.Pointer
	messageIdNumber  int32
	pMessage         unsafe.Pointer
	queueLabelCount  uint32
	pQueueLabels     unsafe.Pointer
	cmdBufLabelCount uint32
	pCmdBufLabels    unsafe.Pointer
	objectCount      uint32
	pObjects         unsafe.Pointer
}

// vkDebugUtilsMessengerCreateInfoEXT is VkDebugUtilsMessengerCreateInfoEXT.
type vkDebugUtilsMessengerCreateInfoEXT struct {
	sType           vkStructureType
	pNext           unsafe.Pointer
	flags           uint32
	messageSeverity uint32
	messageType     uint32
	pfnUserCallback uintptr
	pUserData       uintptr
}

// vkPhysicalDeviceLimits is VkPhysicalDeviceLimits.
type vkPhysicalDeviceLimits struct {
	maxImageDimension1D                             uint32
	maxImageDimension2D                             uint32
	maxImageDimension3D                             uint32
	maxImageDimensionCube                           uint32
	maxImageArrayLayers                             uint32
	maxTexelBufferElements                          uint32
	maxUniformBufferRange                           uint32
	maxStorageBufferRange                           uint32
	maxPushConstantsSize                            uint32
	maxMemoryAllocationCount                        uint32
	maxSamplerAllocationCount                       uint32
	bufferImageGranularity                          vkDeviceSize
	sparseAddressSpaceSize                          vkDeviceSize
	maxBoundDescriptorSets                          uint32
	maxPerStageDescriptorSamplers                   uint32
	maxPerStageDescriptorUniformBuffers             uint32
	maxPerStageDescriptorStorageBuffers             uint32
	maxPerStageDescriptorSampledImages              uint32
	maxPerStageDescriptorStorageImages              uint32
	maxPerStageDescriptorInputAttachments           uint32
	maxPerStageResources                            uint32
	maxDescriptorSetSamplers                        uint32
	maxDescriptorSetUniformBuffers                  uint32
	maxDescriptorSetUniformBuffersDynamic           uint32
	maxDescriptorSetStorageBuffers                  uint32
	maxDescriptorSetStorageBuffersDynamic           uint32
	maxDescriptorSetSampledImages                   uint32
	maxDescriptorSetStorageImages                   uint32
	maxDescriptorSetInputAttachments                uint32
	maxVertexInputAttributes                        uint32
	maxVertexInputBindings                          uint32
	maxVertexInputAttributeOffset                   uint32
	maxVertexInputBindingStride                     uint32
	maxVertexOutputComponents                       uint32
	maxTessellationGenerationLevel                  uint32
	maxTessellationPatchSize                        uint32
	maxTessellationControlPerVertexInputComponents  uint32
	maxTessellationControlPerVertexOutputComponents uint32
	maxTessellationControlPerPatchOutputComponents  uint32
	maxTessellationControlTotalOutputComponents     uint32
	maxTessellationEvaluationInputComponents        uint32
	maxTessellationEvaluationOutputComponents       uint32
	maxGeometryShaderInvocations                    uint32
	maxGeometryInputComponents                      uint32
	maxGeometryOutputComponents                     uint32
	maxGeometryOutputVertices                       uint32
	maxGeometryTotalOutputComponents                uint32
	maxFragmentInputComponents                      uint32
	maxFragmentOutputAttachments                    uint32
	maxFragmentDualSrcAttachments                   uint32
	maxFragmentCombinedOutputResources              uint32
	maxComputeSharedMemorySize                      uint32
	maxComputeWorkGroupCount                        [3]uint32
	maxComputeWorkGroupInvocations                  uint32
	maxComputeWorkGroupSize                         [3]uint32
	subPixelPrecisionBits                           uint32
	subTexelPrecisionBits                           uint32
	mipmapPrecisionBits                             uint32
	maxDrawIndexedIndexValue                        uint32
	maxDrawIndirectCount                            uint32
	maxSamplerLodBias                               float32
	maxSamplerAnisotropy                            float32
	maxViewports                                    uint32
	maxViewportDimensions                           [2]uint32
	viewportBoundsRange                             [2]float32
	viewportSubPixelBits                            uint32
	minMemoryMapAlignment                           uintptr
	minTexelBufferOffsetAlignment                   vkDeviceSize
	minUniformBufferOffsetAlignment                 vkDeviceSize
	minStorageBufferOffsetAlignment                 vkDeviceSize
	minTexelOffset                                  int32
	maxTexelOffset                                  uint32
	minTexelGatherOffset                            int32
	maxTexelGatherOffset                            uint32
	minInterpolationOffset                          float32
	maxInterpolationOffset                          float32
	subPixelInterpolationOffsetBits                 uint32
	maxFramebufferWidth                             uint32
	maxFramebufferHeight                            uint32
	maxFramebufferLayers                            uint32
	framebufferColorSampleCounts                    uint32
	framebufferDepthSampleCounts                    uint32
	framebufferStencilSampleCounts                  uint32
	framebufferNoAttachmentsSampleCounts            uint32
	maxColorAttachments                             uint32
	sampledImageColorSampleCounts                   uint32
	sampledImageIntegerSampleCounts                 uint32
	sampledImageDepthSampleCounts                   uint32
	sampledImageStencilSampleCounts                 uint32
	storageImageSampleCounts                        uint32
	maxSampleMaskWords                              uint32
	timestampComputeAndGraphics                     vkBool32
	timestampPeriod                                 float32
	maxClipDistances                                uint32
	maxCullDistances                                uint32
	maxCombinedClipAndCullDistances                 uint32
	discreteQueuePriorities                         uint32
	pointSizeRange                                  [2]float32
	lineWidthRange                                  [2]float32
	pointSizeGranularity                            float32
	lineWidthGranularity                            float32
	strictLines                                     vkBool32
	standardSampleLocations                         vkBool32
	optimalBufferCopyOffsetAlignment                vkDeviceSize
	optimalBufferCopyRowPitchAlignment              vkDeviceSize
	nonCoherentAtomSize                             vkDeviceSize
}

// vkPhysicalDeviceSparseProperties is VkPhysicalDeviceSparseProperties.
type vkPhysicalDeviceSparseProperties struct {
	residencyStandard2DBlockShape            vkBool32
	residencyStandard2DMultisampleBlockShape vkBool32
	residencyStandard3DBlockShape            vkBool32
	residencyAlignedMipSize                  vkBool32
	residencyNonResidentStrict               vkBool32
}

// vkPhysicalDeviceProperties is VkPhysicalDeviceProperties.
type vkPhysicalDeviceProperties struct {
	apiVersion        uint32
	driverVersion     uint32
	vendorID          uint32
	deviceID          uint32
	deviceType        uint32
	deviceName        [256]byte
	pipelineCacheUUID [16]uint8
	limits            vkPhysicalDeviceLimits
	sparseProperties  vkPhysicalDeviceSparseProperties
}

// vkPhysicalDeviceProperties2 is VkPhysicalDeviceProperties2.
type vkPhysicalDeviceProperties2 struct {
	sType      vkStructureType
	pNext      unsafe.Pointer
	properties vkPhysicalDeviceProperties
}

// vkConformanceVersion is VkConformanceVersion.
type vkConformanceVersion struct {
	major    uint8
	minor    uint8
	subminor uint8
	patch    uint8
}

// vkPhysicalDeviceVulkan12Properties is VkPhysicalDeviceVulkan12Properties.
type vkPhysicalDeviceVulkan12Properties struct {
	sType                                                vkStructureType
	pNext                                                unsafe.Pointer
	driverID                                             uint32
	driverName                                           [256]byte
	driverInfo                                           [256]byte
	conformanceVersion                                   vkConformanceVersion
	denormBehaviorIndependence                           uint32
	roundingModeIndependence                             uint32
	shaderSignedZeroInfNanPreserveFloat16                vkBool32
	shaderSignedZeroInfNanPreserveFloat32                vkBool32
	shaderSignedZeroInfNanPreserveFloat64                vkBool32
	shaderDenormPreserveFloat16                          vkBool32
	shaderDenormPreserveFloat32                          vkBool32
	shaderDenormPreserveFloat64                          vkBool32
	shaderDenormFlushToZeroFloat16                       vkBool32
	shaderDenormFlushToZeroFloat32                       vkBool32
	shaderDenormFlushToZeroFloat64                       vkBool32
	shaderRoundingModeRTEFloat16                         vkBool32
	shaderRoundingModeRTEFloat32                         vkBool32
	shaderRoundingModeRTEFloat64                         vkBool32
	shaderRoundingModeRTZFloat16                         vkBool32
	shaderRoundingModeRTZFloat32                         vkBool32
	shaderRoundingModeRTZFloat64                         vkBool32
	maxUpdateAfterBindDescriptorsInAllPools              uint32
	shaderUniformBufferArrayNonUniformIndexingNative     vkBool32
	shaderSampledImageArrayNonUniformIndexingNative      vkBool32
	shaderStorageBufferArrayNonUniformIndexingNative     vkBool32
	shaderStorageImageArrayNonUniformIndexingNative      vkBool32
	shaderInputAttachmentArrayNonUniformIndexingNative   vkBool32
	robustBufferAccessUpdateAfterBind                    vkBool32
	quadDivergentImplicitLod                             vkBool32
	maxPerStageDescriptorUpdateAfterBindSamplers         uint32
	maxPerStageDescriptorUpdateAfterBindUniformBuffers   uint32
	maxPerStageDescriptorUpdateAfterBindStorageBuffers   uint32
	maxPerStageDescriptorUpdateAfterBindSampledImages    uint32
	maxPerStageDescriptorUpdateAfterBindStorageImages    uint32
	maxPerStageDescriptorUpdateAfterBindInputAttachments uint32
	maxPerStageUpdateAfterBindResources                  uint32
	maxDescriptorSetUpdateAfterBindSamplers              uint32
	maxDescriptorSetUpdateAfterBindUniformBuffers        uint32
	maxDescriptorSetUpdateAfterBindUniformBuffersDynamic uint32
	maxDescriptorSetUpdateAfterBindStorageBuffers        uint32
	maxDescriptorSetUpdateAfterBindStorageBuffersDynamic uint32
	maxDescriptorSetUpdateAfterBindSampledImages         uint32
	maxDescriptorSetUpdateAfterBindStorageImages         uint32
	maxDescriptorSetUpdateAfterBindInputAttachments      uint32
	supportedDepthResolveModes                           uint32
	supportedStencilResolveModes                         uint32
	independentResolveNone                               vkBool32
	independentResolve                                   vkBool32
	filterMinmaxSingleComponentFormats                   vkBool32
	filterMinmaxImageComponentMapping                    vkBool32
	maxTimelineSemaphoreValueDifference                  uint64
	framebufferIntegerColorSampleCounts                  uint32
}

// vkPhysicalDeviceFloatControlsProperties is VkPhysicalDeviceFloatControlsProperties.
type vkPhysicalDeviceFloatControlsProperties struct {
	sType                                 vkStructureType
	pNext                                 unsafe.Pointer
	denormBehaviorIndependence            uint32
	roundingModeIndependence              uint32
	shaderSignedZeroInfNanPreserveFloat16 vkBool32
	shaderSignedZeroInfNanPreserveFloat32 vkBool32
	shaderSignedZeroInfNanPreserveFloat64 vkBool32
	shaderDenormPreserveFloat16           vkBool32
	shaderDenormPreserveFloat32           vkBool32
	shaderDenormPreserveFloat64           vkBool32
	shaderDenormFlushToZeroFloat16        vkBool32
	shaderDenormFlushToZeroFloat32        vkBool32
	shaderDenormFlushToZeroFloat64        vkBool32
	shaderRoundingModeRTEFloat16          vkBool32
	shaderRoundingModeRTEFloat32          vkBool32
	shaderRoundingModeRTEFloat64          vkBool32
	shaderRoundingModeRTZFloat16          vkBool32
	shaderRoundingModeRTZFloat32          vkBool32
	shaderRoundingModeRTZFloat64          vkBool32
}

// vkPhysicalDeviceVertexAttributeDivisorPropertiesEXT is VkPhysicalDeviceVertexAttributeDivisorPropertiesEXT.
type vkPhysicalDeviceVertexAttributeDivisorPropertiesEXT struct {
	sType                  vkStructureType
	pNext                  unsafe.Pointer
	maxVertexAttribDivisor uint32
}

// vkPhysicalDeviceVertexAttributeDivisorPropertiesKHR is VkPhysicalDeviceVertexAttributeDivisorPropertiesKHR.
type vkPhysicalDeviceVertexAttributeDivisorPropertiesKHR struct {
	sType                        vkStructureType
	pNext                        unsafe.Pointer
	maxVertexAttribDivisor       uint32
	supportsNonZeroFirstInstance vkBool32
}

// vkPhysicalDeviceFeatures is VkPhysicalDeviceFeatures.
type vkPhysicalDeviceFeatures struct {
	robustBufferAccess                      vkBool32
	fullDrawIndexUint32                     vkBool32
	imageCubeArray                          vkBool32
	independentBlend                        vkBool32
	geometryShader                          vkBool32
	tessellationShader                      vkBool32
	sampleRateShading                       vkBool32
	dualSrcBlend                            vkBool32
	logicOp                                 vkBool32
	multiDrawIndirect                       vkBool32
	drawIndirectFirstInstance               vkBool32
	depthClamp                              vkBool32
	depthBiasClamp                          vkBool32
	fillModeNonSolid                        vkBool32
	depthBounds                             vkBool32
	wideLines                               vkBool32
	largePoints                             vkBool32
	alphaToOne                              vkBool32
	multiViewport                           vkBool32
	samplerAnisotropy                       vkBool32
	textureCompressionETC2                  vkBool32
	textureCompressionASTC_LDR              vkBool32
	textureCompressionBC                    vkBool32
	occlusionQueryPrecise                   vkBool32
	pipelineStatisticsQuery                 vkBool32
	vertexPipelineStoresAndAtomics          vkBool32
	fragmentStoresAndAtomics                vkBool32
	shaderTessellationAndGeometryPointSize  vkBool32
	shaderImageGatherExtended               vkBool32
	shaderStorageImageExtendedFormats       vkBool32
	shaderStorageImageMultisample           vkBool32
	shaderStorageImageReadWithoutFormat     vkBool32
	shaderStorageImageWriteWithoutFormat    vkBool32
	shaderUniformBufferArrayDynamicIndexing vkBool32
	shaderSampledImageArrayDynamicIndexing  vkBool32
	shaderStorageBufferArrayDynamicIndexing vkBool32
	shaderStorageImageArrayDynamicIndexing  vkBool32
	shaderClipDistance                      vkBool32
	shaderCullDistance                      vkBool32
	shaderFloat64                           vkBool32
	shaderInt64                             vkBool32
	shaderInt16                             vkBool32
	shaderResourceResidency                 vkBool32
	shaderResourceMinLod                    vkBool32
	sparseBinding                           vkBool32
	sparseResidencyBuffer                   vkBool32
	sparseResidencyImage2D                  vkBool32
	sparseResidencyImage3D                  vkBool32
	sparseResidency2Samples                 vkBool32
	sparseResidency4Samples                 vkBool32
	sparseResidency8Samples                 vkBool32
	sparseResidency16Samples                vkBool32
	sparseResidencyAliased                  vkBool32
	variableMultisampleRate                 vkBool32
	inheritedQueries                        vkBool32
}

// vkPhysicalDeviceFeatures2 is VkPhysicalDeviceFeatures2.
type vkPhysicalDeviceFeatures2 struct {
	sType    vkStructureType
	pNext    unsafe.Pointer
	features vkPhysicalDeviceFeatures
}

// vkPhysicalDeviceVulkan11Features is VkPhysicalDeviceVulkan11Features.
type vkPhysicalDeviceVulkan11Features struct {
	sType                              vkStructureType
	pNext                              unsafe.Pointer
	storageBuffer16BitAccess           vkBool32
	uniformAndStorageBuffer16BitAccess vkBool32
	storagePushConstant16              vkBool32
	storageInputOutput16               vkBool32
	multiview                          vkBool32
	multiviewGeometryShader            vkBool32
	multiviewTessellationShader        vkBool32
	variablePointersStorageBuffer      vkBool32
	variablePointers                   vkBool32
	protectedMemory                    vkBool32
	samplerYcbcrConversion             vkBool32
	shaderDrawParameters               vkBool32
}

// vkPhysicalDeviceVulkan12Features is VkPhysicalDeviceVulkan12Features.
type vkPhysicalDeviceVulkan12Features struct {
	sType                                              vkStructureType
	pNext                                              unsafe.Pointer
	samplerMirrorClampToEdge                           vkBool32
	drawIndirectCount                                  vkBool32
	storageBuffer8BitAccess                            vkBool32
	uniformAndStorageBuffer8BitAccess                  vkBool32
	storagePushConstant8                               vkBool32
	shaderBufferInt64Atomics                           vkBool32
	shaderSharedInt64Atomics                           vkBool32
	shaderFloat16                                      vkBool32
	shaderInt8                                         vkBool32
	descriptorIndexing                                 vkBool32
	shaderInputAttachmentArrayDynamicIndexing          vkBool32
	shaderUniformTexelBufferArrayDynamicIndexing       vkBool32
	shaderStorageTexelBufferArrayDynamicIndexing       vkBool32
	shaderUniformBufferArrayNonUniformIndexing         vkBool32
	shaderSampledImageArrayNonUniformIndexing          vkBool32
	shaderStorageBufferArrayNonUniformIndexing         vkBool32
	shaderStorageImageArrayNonUniformIndexing          vkBool32
	shaderInputAttachmentArrayNonUniformIndexing       vkBool32
	shaderUniformTexelBufferArrayNonUniformIndexing    vkBool32
	shaderStorageTexelBufferArrayNonUniformIndexing    vkBool32
	descriptorBindingUniformBufferUpdateAfterBind      vkBool32
	descriptorBindingSampledImageUpdateAfterBind       vkBool32
	descriptorBindingStorageImageUpdateAfterBind       vkBool32
	descriptorBindingStorageBufferUpdateAfterBind      vkBool32
	descriptorBindingUniformTexelBufferUpdateAfterBind vkBool32
	descriptorBindingStorageTexelBufferUpdateAfterBind vkBool32
	descriptorBindingUpdateUnusedWhilePending          vkBool32
	descriptorBindingPartiallyBound                    vkBool32
	descriptorBindingVariableDescriptorCount           vkBool32
	runtimeDescriptorArray                             vkBool32
	samplerFilterMinmax                                vkBool32
	scalarBlockLayout                                  vkBool32
	imagelessFramebuffer                               vkBool32
	uniformBufferStandardLayout                        vkBool32
	shaderSubgroupExtendedTypes                        vkBool32
	separateDepthStencilLayouts                        vkBool32
	hostQueryReset                                     vkBool32
	timelineSemaphore                                  vkBool32
	bufferDeviceAddress                                vkBool32
	bufferDeviceAddressCaptureReplay                   vkBool32
	bufferDeviceAddressMultiDevice                     vkBool32
	vulkanMemoryModel                                  vkBool32
	vulkanMemoryModelDeviceScope                       vkBool32
	vulkanMemoryModelAvailabilityVisibilityChains      vkBool32
	shaderOutputViewportIndex                          vkBool32
	shaderOutputLayer                                  vkBool32
	subgroupBroadcastDynamicId                         vkBool32
}

// vkPhysicalDeviceVulkan13Features is VkPhysicalDeviceVulkan13Features.
type vkPhysicalDeviceVulkan13Features struct {
	sType                                              vkStructureType
	pNext                                              unsafe.Pointer
	robustImageAccess                                  vkBool32
	inlineUniformBlock                                 vkBool32
	descriptorBindingInlineUniformBlockUpdateAfterBind vkBool32
	pipelineCreationCacheControl                       vkBool32
	privateData                                        vkBool32
	shaderDemoteToHelperInvocation                     vkBool32
	shaderTerminateInvocation                          vkBool32
	subgroupSizeControl                                vkBool32
	computeFullSubgroups                               vkBool32
	synchronization2                                   vkBool32
	textureCompressionASTC_HDR                         vkBool32
	shaderZeroInitializeWorkgroupMemory                vkBool32
	dynamicRendering                                   vkBool32
	shaderIntegerDotProduct                            vkBool32
	maintenance4                                       vkBool32
}

// vkPhysicalDeviceVertexAttributeDivisorFeatures is VkPhysicalDeviceVertexAttributeDivisorFeaturesEXT.
type vkPhysicalDeviceVertexAttributeDivisorFeatures struct {
	sType                                  vkStructureType
	pNext                                  unsafe.Pointer
	vertexAttributeInstanceRateDivisor     vkBool32
	vertexAttributeInstanceRateZeroDivisor vkBool32
}

// vkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT is VkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT.
type vkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT struct {
	sType                             vkStructureType
	pNext                             unsafe.Pointer
	primitiveTopologyListRestart      vkBool32
	primitiveTopologyPatchListRestart vkBool32
}

// vkPhysicalDeviceLineRasterizationFeatures is VkPhysicalDeviceLineRasterizationFeaturesEXT.
type vkPhysicalDeviceLineRasterizationFeatures struct {
	sType                    vkStructureType
	pNext                    unsafe.Pointer
	rectangularLines         vkBool32
	bresenhamLines           vkBool32
	smoothLines              vkBool32
	stippledRectangularLines vkBool32
	stippledBresenhamLines   vkBool32
	stippledSmoothLines      vkBool32
}

// vkQueueFamilyProperties is VkQueueFamilyProperties.
type vkQueueFamilyProperties struct {
	queueFlags                  uint32
	queueCount                  uint32
	timestampValidBits          uint32
	minImageTransferGranularity vkExtent3D
}

// vkMemoryType is VkMemoryType.
type vkMemoryType struct {
	propertyFlags uint32
	heapIndex     uint32
}

// vkMemoryHeap is VkMemoryHeap.
type vkMemoryHeap struct {
	size  vkDeviceSize
	flags uint32
}

// vkPhysicalDeviceMemoryProperties is VkPhysicalDeviceMemoryProperties.
type vkPhysicalDeviceMemoryProperties struct {
	memoryTypeCount uint32
	memoryTypes     [32]vkMemoryType
	memoryHeapCount uint32
	memoryHeaps     [16]vkMemoryHeap
}

// vkFormatProperties is VkFormatProperties.
type vkFormatProperties struct {
	linearTilingFeatures  uint32
	optimalTilingFeatures uint32
	bufferFeatures        uint32
}

// vkImageFormatProperties is VkImageFormatProperties.
type vkImageFormatProperties struct {
	maxExtent       vkExtent3D
	maxMipLevels    uint32
	maxArrayLayers  uint32
	sampleCounts    uint32
	maxResourceSize vkDeviceSize
}

// vkDeviceQueueCreateInfo is VkDeviceQueueCreateInfo.
type vkDeviceQueueCreateInfo struct {
	sType            vkStructureType
	pNext            unsafe.Pointer
	flags            uint32
	queueFamilyIndex uint32
	queueCount       uint32
	pQueuePriorities unsafe.Pointer
}

// vkDeviceCreateInfo is VkDeviceCreateInfo.
type vkDeviceCreateInfo struct {
	sType                   vkStructureType
	pNext                   unsafe.Pointer
	flags                   uint32
	queueCreateInfoCount    uint32
	pQueueCreateInfos       unsafe.Pointer
	enabledLayerCount       uint32
	ppEnabledLayerNames     unsafe.Pointer
	enabledExtensionCount   uint32
	ppEnabledExtensionNames unsafe.Pointer
	pEnabledFeatures        unsafe.Pointer
}

// vkMemoryRequirements is VkMemoryRequirements.
type vkMemoryRequirements struct {
	size           vkDeviceSize
	alignment      vkDeviceSize
	memoryTypeBits uint32
}

// vkMemoryRequirements2 is VkMemoryRequirements2.
type vkMemoryRequirements2 struct {
	sType              vkStructureType
	pNext              unsafe.Pointer
	memoryRequirements vkMemoryRequirements
}

// vkMemoryDedicatedRequirements is VkMemoryDedicatedRequirements.
type vkMemoryDedicatedRequirements struct {
	sType                       vkStructureType
	pNext                       unsafe.Pointer
	prefersDedicatedAllocation  vkBool32
	requiresDedicatedAllocation vkBool32
}

// vkMemoryDedicatedAllocateInfo is VkMemoryDedicatedAllocateInfo.
type vkMemoryDedicatedAllocateInfo struct {
	sType  vkStructureType
	pNext  unsafe.Pointer
	image  vkImage
	buffer vkBuffer
}

// vkMemoryAllocateInfo is VkMemoryAllocateInfo.
type vkMemoryAllocateInfo struct {
	sType           vkStructureType
	pNext           unsafe.Pointer
	allocationSize  vkDeviceSize
	memoryTypeIndex uint32
}

// vkMappedMemoryRange is VkMappedMemoryRange.
type vkMappedMemoryRange struct {
	sType  vkStructureType
	pNext  unsafe.Pointer
	memory vkDeviceMemory
	offset vkDeviceSize
	size   vkDeviceSize
}

// vkBufferCreateInfo is VkBufferCreateInfo.
type vkBufferCreateInfo struct {
	sType                 vkStructureType
	pNext                 unsafe.Pointer
	flags                 uint32
	size                  vkDeviceSize
	usage                 uint32
	sharingMode           uint32
	queueFamilyIndexCount uint32
	pQueueFamilyIndices   unsafe.Pointer
}

// vkBufferMemoryRequirementsInfo2 is VkBufferMemoryRequirementsInfo2.
type vkBufferMemoryRequirementsInfo2 struct {
	sType  vkStructureType
	pNext  unsafe.Pointer
	buffer vkBuffer
}

// vkImageCreateInfo is VkImageCreateInfo.
type vkImageCreateInfo struct {
	sType                 vkStructureType
	pNext                 unsafe.Pointer
	flags                 uint32
	imageType             uint32
	format                vkFormat
	extent                vkExtent3D
	mipLevels             uint32
	arrayLayers           uint32
	samples               uint32
	tiling                uint32
	usage                 uint32
	sharingMode           uint32
	queueFamilyIndexCount uint32
	pQueueFamilyIndices   unsafe.Pointer
	initialLayout         uint32
}

// vkImageMemoryRequirementsInfo2 is VkImageMemoryRequirementsInfo2.
type vkImageMemoryRequirementsInfo2 struct {
	sType vkStructureType
	pNext unsafe.Pointer
	image vkImage
}

// vkImageViewCreateInfo is VkImageViewCreateInfo.
type vkImageViewCreateInfo struct {
	sType            vkStructureType
	pNext            unsafe.Pointer
	flags            uint32
	image            vkImage
	viewType         uint32
	format           vkFormat
	components       vkComponentMapping
	subresourceRange vkImageSubresourceRange
}

// vkSamplerCreateInfo is VkSamplerCreateInfo.
type vkSamplerCreateInfo struct {
	sType                   vkStructureType
	pNext                   unsafe.Pointer
	flags                   uint32
	magFilter               uint32
	minFilter               uint32
	mipmapMode              uint32
	addressModeU            uint32
	addressModeV            uint32
	addressModeW            uint32
	mipLodBias              float32
	anisotropyEnable        vkBool32
	maxAnisotropy           float32
	compareEnable           vkBool32
	compareOp               uint32
	minLod                  float32
	maxLod                  float32
	borderColor             uint32
	unnormalizedCoordinates vkBool32
}

// vkShaderModuleCreateInfo is VkShaderModuleCreateInfo.
type vkShaderModuleCreateInfo struct {
	sType    vkStructureType
	pNext    unsafe.Pointer
	flags    uint32
	codeSize uintptr
	pCode    unsafe.Pointer
}

// vkDescriptorSetLayoutBinding is VkDescriptorSetLayoutBinding.
type vkDescriptorSetLayoutBinding struct {
	binding            uint32
	descriptorType     uint32
	descriptorCount    uint32
	stageFlags         uint32
	pImmutableSamplers unsafe.Pointer
}

// vkDescriptorSetLayoutCreateInfo is VkDescriptorSetLayoutCreateInfo.
type vkDescriptorSetLayoutCreateInfo struct {
	sType        vkStructureType
	pNext        unsafe.Pointer
	flags        uint32
	bindingCount uint32
	pBindings    unsafe.Pointer
}

// vkPushConstantRange is VkPushConstantRange.
type vkPushConstantRange struct {
	stageFlags uint32
	offset     uint32
	size       uint32
}

// vkPipelineLayoutCreateInfo is VkPipelineLayoutCreateInfo.
type vkPipelineLayoutCreateInfo struct {
	sType                  vkStructureType
	pNext                  unsafe.Pointer
	flags                  uint32
	setLayoutCount         uint32
	pSetLayouts            unsafe.Pointer
	pushConstantRangeCount uint32
	pPushConstantRanges    unsafe.Pointer
}

// vkDescriptorPoolSize is VkDescriptorPoolSize.
type vkDescriptorPoolSize struct {
	type_           uint32
	descriptorCount uint32
}

// vkDescriptorPoolCreateInfo is VkDescriptorPoolCreateInfo.
type vkDescriptorPoolCreateInfo struct {
	sType         vkStructureType
	pNext         unsafe.Pointer
	flags         uint32
	maxSets       uint32
	poolSizeCount uint32
	pPoolSizes    unsafe.Pointer
}

// vkDescriptorSetAllocateInfo is VkDescriptorSetAllocateInfo.
type vkDescriptorSetAllocateInfo struct {
	sType              vkStructureType
	pNext              unsafe.Pointer
	descriptorPool     vkDescriptorPool
	descriptorSetCount uint32
	pSetLayouts        unsafe.Pointer
}

// vkDescriptorImageInfo is VkDescriptorImageInfo.
type vkDescriptorImageInfo struct {
	sampler     vkSampler
	imageView   vkImageView
	imageLayout uint32
}

// vkDescriptorBufferInfo is VkDescriptorBufferInfo.
type vkDescriptorBufferInfo struct {
	buffer vkBuffer
	offset vkDeviceSize
	range_ vkDeviceSize
}

// vkWriteDescriptorSet is VkWriteDescriptorSet.
type vkWriteDescriptorSet struct {
	sType            vkStructureType
	pNext            unsafe.Pointer
	dstSet           vkDescriptorSet
	dstBinding       uint32
	dstArrayElement  uint32
	descriptorCount  uint32
	descriptorType   uint32
	pImageInfo       unsafe.Pointer
	pBufferInfo      unsafe.Pointer
	pTexelBufferView unsafe.Pointer
}

// vkPipelineCacheCreateInfo is VkPipelineCacheCreateInfo.
type vkPipelineCacheCreateInfo struct {
	sType           vkStructureType
	pNext           unsafe.Pointer
	flags           uint32
	initialDataSize uintptr
	pInitialData    unsafe.Pointer
}

// vkPipelineShaderStageCreateInfo is VkPipelineShaderStageCreateInfo.
type vkPipelineShaderStageCreateInfo struct {
	sType               vkStructureType
	pNext               unsafe.Pointer
	flags               uint32
	stage               uint32
	module              vkShaderModule
	pName               unsafe.Pointer
	pSpecializationInfo unsafe.Pointer
}

// vkVertexInputBindingDescription is VkVertexInputBindingDescription.
type vkVertexInputBindingDescription struct {
	binding   uint32
	stride    uint32
	inputRate uint32
}

// vkVertexInputAttributeDescription is VkVertexInputAttributeDescription.
type vkVertexInputAttributeDescription struct {
	location uint32
	binding  uint32
	format   vkFormat
	offset   uint32
}

// vkPipelineVertexInputStateCreateInfo is VkPipelineVertexInputStateCreateInfo.
type vkPipelineVertexInputStateCreateInfo struct {
	sType                           vkStructureType
	pNext                           unsafe.Pointer
	flags                           uint32
	vertexBindingDescriptionCount   uint32
	pVertexBindingDescriptions      unsafe.Pointer
	vertexAttributeDescriptionCount uint32
	pVertexAttributeDescriptions    unsafe.Pointer
}

// vkVertexInputBindingDivisorDescription is VkVertexInputBindingDivisorDescriptionEXT.
type vkVertexInputBindingDivisorDescription struct {
	binding uint32
	divisor uint32
}

// vkPipelineVertexInputDivisorStateCreateInfo is VkPipelineVertexInputDivisorStateCreateInfoEXT.
type vkPipelineVertexInputDivisorStateCreateInfo struct {
	sType                     vkStructureType
	pNext                     unsafe.Pointer
	vertexBindingDivisorCount uint32
	pVertexBindingDivisors    unsafe.Pointer
}

// vkPipelineInputAssemblyStateCreateInfo is VkPipelineInputAssemblyStateCreateInfo.
type vkPipelineInputAssemblyStateCreateInfo struct {
	sType                  vkStructureType
	pNext                  unsafe.Pointer
	flags                  uint32
	topology               uint32
	primitiveRestartEnable vkBool32
}

// vkPipelineViewportStateCreateInfo is VkPipelineViewportStateCreateInfo.
type vkPipelineViewportStateCreateInfo struct {
	sType         vkStructureType
	pNext         unsafe.Pointer
	flags         uint32
	viewportCount uint32
	pViewports    unsafe.Pointer
	scissorCount  uint32
	pScissors     unsafe.Pointer
}

// vkPipelineRasterizationStateCreateInfo is VkPipelineRasterizationStateCreateInfo.
type vkPipelineRasterizationStateCreateInfo struct {
	sType                   vkStructureType
	pNext                   unsafe.Pointer
	flags                   uint32
	depthClampEnable        vkBool32
	rasterizerDiscardEnable vkBool32
	polygonMode             uint32
	cullMode                uint32
	frontFace               uint32
	depthBiasEnable         vkBool32
	depthBiasConstantFactor float32
	depthBiasClamp          float32
	depthBiasSlopeFactor    float32
	lineWidth               float32
}

// vkPipelineRasterizationLineStateCreateInfo is VkPipelineRasterizationLineStateCreateInfoEXT.
type vkPipelineRasterizationLineStateCreateInfo struct {
	sType                 vkStructureType
	pNext                 unsafe.Pointer
	lineRasterizationMode uint32
	stippledLineEnable    vkBool32
	lineStippleFactor     uint32
	lineStipplePattern    uint16
}

// vkPipelineMultisampleStateCreateInfo is VkPipelineMultisampleStateCreateInfo.
type vkPipelineMultisampleStateCreateInfo struct {
	sType                 vkStructureType
	pNext                 unsafe.Pointer
	flags                 uint32
	rasterizationSamples  uint32
	sampleShadingEnable   vkBool32
	minSampleShading      float32
	pSampleMask           unsafe.Pointer
	alphaToCoverageEnable vkBool32
	alphaToOneEnable      vkBool32
}

// vkStencilOpState is VkStencilOpState.
type vkStencilOpState struct {
	failOp      uint32
	passOp      uint32
	depthFailOp uint32
	compareOp   uint32
	compareMask uint32
	writeMask   uint32
	reference   uint32
}

// vkPipelineDepthStencilStateCreateInfo is VkPipelineDepthStencilStateCreateInfo.
type vkPipelineDepthStencilStateCreateInfo struct {
	sType                 vkStructureType
	pNext                 unsafe.Pointer
	flags                 uint32
	depthTestEnable       vkBool32
	depthWriteEnable      vkBool32
	depthCompareOp        uint32
	depthBoundsTestEnable vkBool32
	stencilTestEnable     vkBool32
	front                 vkStencilOpState
	back                  vkStencilOpState
	minDepthBounds        float32
	maxDepthBounds        float32
}

// vkPipelineColorBlendAttachmentState is VkPipelineColorBlendAttachmentState.
type vkPipelineColorBlendAttachmentState struct {
	blendEnable         vkBool32
	srcColorBlendFactor uint32
	dstColorBlendFactor uint32
	colorBlendOp        uint32
	srcAlphaBlendFactor uint32
	dstAlphaBlendFactor uint32
	alphaBlendOp        uint32
	colorWriteMask      uint32
}

// vkPipelineColorBlendStateCreateInfo is VkPipelineColorBlendStateCreateInfo.
type vkPipelineColorBlendStateCreateInfo struct {
	sType           vkStructureType
	pNext           unsafe.Pointer
	flags           uint32
	logicOpEnable   vkBool32
	logicOp         uint32
	attachmentCount uint32
	pAttachments    unsafe.Pointer
	blendConstants  [4]float32
}

// vkPipelineDynamicStateCreateInfo is VkPipelineDynamicStateCreateInfo.
type vkPipelineDynamicStateCreateInfo struct {
	sType             vkStructureType
	pNext             unsafe.Pointer
	flags             uint32
	dynamicStateCount uint32
	pDynamicStates    unsafe.Pointer
}

// vkPipelineRenderingCreateInfo is VkPipelineRenderingCreateInfo.
type vkPipelineRenderingCreateInfo struct {
	sType                   vkStructureType
	pNext                   unsafe.Pointer
	viewMask                uint32
	colorAttachmentCount    uint32
	pColorAttachmentFormats unsafe.Pointer
	depthAttachmentFormat   vkFormat
	stencilAttachmentFormat vkFormat
}

// vkGraphicsPipelineCreateInfo is VkGraphicsPipelineCreateInfo.
type vkGraphicsPipelineCreateInfo struct {
	sType               vkStructureType
	pNext               unsafe.Pointer
	flags               uint32
	stageCount          uint32
	pStages             unsafe.Pointer
	pVertexInputState   unsafe.Pointer
	pInputAssemblyState unsafe.Pointer
	pTessellationState  unsafe.Pointer
	pViewportState      unsafe.Pointer
	pRasterizationState unsafe.Pointer
	pMultisampleState   unsafe.Pointer
	pDepthStencilState  unsafe.Pointer
	pColorBlendState    unsafe.Pointer
	pDynamicState       unsafe.Pointer
	layout              vkPipelineLayout
	renderPass          vkRenderPass
	subpass             uint32
	basePipelineHandle  vkPipeline
	basePipelineIndex   int32
}

// vkCommandPoolCreateInfo is VkCommandPoolCreateInfo.
type vkCommandPoolCreateInfo struct {
	sType            vkStructureType
	pNext            unsafe.Pointer
	flags            uint32
	queueFamilyIndex uint32
}

// vkCommandBufferAllocateInfo is VkCommandBufferAllocateInfo.
type vkCommandBufferAllocateInfo struct {
	sType              vkStructureType
	pNext              unsafe.Pointer
	commandPool        vkCommandPool
	level              uint32
	commandBufferCount uint32
}

// vkCommandBufferBeginInfo is VkCommandBufferBeginInfo.
type vkCommandBufferBeginInfo struct {
	sType            vkStructureType
	pNext            unsafe.Pointer
	flags            uint32
	pInheritanceInfo unsafe.Pointer
}

// vkFenceCreateInfo is VkFenceCreateInfo.
type vkFenceCreateInfo struct {
	sType vkStructureType
	pNext unsafe.Pointer
	flags uint32
}

// vkCommandBufferSubmitInfo is VkCommandBufferSubmitInfo.
type vkCommandBufferSubmitInfo struct {
	sType         vkStructureType
	pNext         unsafe.Pointer
	commandBuffer vkCommandBuffer
	deviceMask    uint32
}

// vkSubmitInfo2 is VkSubmitInfo2.
type vkSubmitInfo2 struct {
	sType                    vkStructureType
	pNext                    unsafe.Pointer
	flags                    uint32
	waitSemaphoreInfoCount   uint32
	pWaitSemaphoreInfos      unsafe.Pointer
	commandBufferInfoCount   uint32
	pCommandBufferInfos      unsafe.Pointer
	signalSemaphoreInfoCount uint32
	pSignalSemaphoreInfos    unsafe.Pointer
}

// vkMemoryBarrier2 is VkMemoryBarrier2.
type vkMemoryBarrier2 struct {
	sType         vkStructureType
	pNext         unsafe.Pointer
	srcStageMask  uint64
	srcAccessMask uint64
	dstStageMask  uint64
	dstAccessMask uint64
}

// vkBufferMemoryBarrier2 is VkBufferMemoryBarrier2.
type vkBufferMemoryBarrier2 struct {
	sType               vkStructureType
	pNext               unsafe.Pointer
	srcStageMask        uint64
	srcAccessMask       uint64
	dstStageMask        uint64
	dstAccessMask       uint64
	srcQueueFamilyIndex uint32
	dstQueueFamilyIndex uint32
	buffer              vkBuffer
	offset              vkDeviceSize
	size                vkDeviceSize
}

// vkImageMemoryBarrier2 is VkImageMemoryBarrier2.
type vkImageMemoryBarrier2 struct {
	sType               vkStructureType
	pNext               unsafe.Pointer
	srcStageMask        uint64
	srcAccessMask       uint64
	dstStageMask        uint64
	dstAccessMask       uint64
	oldLayout           uint32
	newLayout           uint32
	srcQueueFamilyIndex uint32
	dstQueueFamilyIndex uint32
	image               vkImage
	subresourceRange    vkImageSubresourceRange
}

// vkDependencyInfo is VkDependencyInfo.
type vkDependencyInfo struct {
	sType                    vkStructureType
	pNext                    unsafe.Pointer
	dependencyFlags          uint32
	memoryBarrierCount       uint32
	pMemoryBarriers          unsafe.Pointer
	bufferMemoryBarrierCount uint32
	pBufferMemoryBarriers    unsafe.Pointer
	imageMemoryBarrierCount  uint32
	pImageMemoryBarriers     unsafe.Pointer
}

// vkRenderingAttachmentInfo is VkRenderingAttachmentInfo.
type vkRenderingAttachmentInfo struct {
	sType              vkStructureType
	pNext              unsafe.Pointer
	imageView          vkImageView
	imageLayout        uint32
	resolveMode        uint32
	resolveImageView   vkImageView
	resolveImageLayout uint32
	loadOp             uint32
	storeOp            uint32
	clearValue         vkClearValue
}

// vkRenderingInfo is VkRenderingInfo.
type vkRenderingInfo struct {
	sType                vkStructureType
	pNext                unsafe.Pointer
	flags                uint32
	renderArea           vkRect2D
	layerCount           uint32
	viewMask             uint32
	colorAttachmentCount uint32
	pColorAttachments    unsafe.Pointer
	pDepthAttachment     unsafe.Pointer
	pStencilAttachment   unsafe.Pointer
}

// vkBufferCopy is VkBufferCopy.
type vkBufferCopy struct {
	srcOffset vkDeviceSize
	dstOffset vkDeviceSize
	size      vkDeviceSize
}

// vkImageCopy is VkImageCopy.
type vkImageCopy struct {
	srcSubresource vkImageSubresourceLayers
	srcOffset      vkOffset3D
	dstSubresource vkImageSubresourceLayers
	dstOffset      vkOffset3D
	extent         vkExtent3D
}

// vkBufferImageCopy is VkBufferImageCopy.
type vkBufferImageCopy struct {
	bufferOffset      vkDeviceSize
	bufferRowLength   uint32
	bufferImageHeight uint32
	imageSubresource  vkImageSubresourceLayers
	imageOffset       vkOffset3D
	imageExtent       vkExtent3D
}

// vkClearValue is the union VkClearValue: four 32-bit words that hold a color as floats or as
// integers, or a depth and a stencil. VkClearColorValue has the same size and the same first
// words, so a command that takes one gets a vkClearValue.
type vkClearValue [4]uint32

// clearColor returns the clear value of a color of floats.
func clearColor(r, g, b, a float32) vkClearValue {
	return vkClearValue{math.Float32bits(r), math.Float32bits(g), math.Float32bits(b), math.Float32bits(a)}
}

// clearDepthStencil returns the clear value of a depth and a stencil, as VkClearDepthStencilValue.
func clearDepthStencil(depth float32, stencil uint32) vkClearValue {
	return vkClearValue{math.Float32bits(depth), stencil}
}

// instanceOptions selects what newInstance enables.
type instanceOptions struct {
	// validation enables VK_LAYER_KHRONOS_validation and sends its errors and warnings to the log of
	// the instance. newInstance fails when the layer is not installed.
	validation bool
	// validateSync also enables the synchronization validation of the layer. It needs validation.
	validateSync bool
	// layers are more layers to enable. newInstance fails when one is not installed.
	layers []string
}

// instance is a VkInstance of Vulkan 1.3 and its functions.
type instance struct {
	lib        *library
	handle     vkInstance
	fn         instanceFuncs
	version    uint32                   // version of the loader
	validation bool                     // the validation layer is enabled
	log        *validationLog           // messages of the layer; nil without validation
	messenger  vkDebugUtilsMessengerEXT // 0 without validation
}

// instanceVersion calls vkEnumerateInstanceVersion.
func (l *library) instanceVersion() (uint32, error) {
	var version uint32
	r, _, _ := purego.SyscallN(l.global.enumerateInstanceVersion, uintptr(unsafe.Pointer(&version)))
	if err := vkResultError("vkEnumerateInstanceVersion", resultOf(r)); err != nil {
		return 0, err
	}
	return version, nil
}

// instanceLayers calls vkEnumerateInstanceLayerProperties and returns the names of the layers.
func (l *library) instanceLayers() ([]string, error) {
	for {
		var count uint32
		r, _, _ := purego.SyscallN(l.global.enumerateInstanceLayerProperties, uintptr(unsafe.Pointer(&count)), 0)
		if err := vkResultError("vkEnumerateInstanceLayerProperties", resultOf(r)); err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, nil
		}
		props := make([]vkLayerProperties, count)
		r, _, _ = purego.SyscallN(l.global.enumerateInstanceLayerProperties, uintptr(unsafe.Pointer(&count)),
			uintptr(unsafe.Pointer(unsafe.SliceData(props))))
		runtime.KeepAlive(props)
		res := resultOf(r)
		if res == vkIncomplete {
			continue // a layer appeared between the two calls
		}
		if err := vkResultError("vkEnumerateInstanceLayerProperties", res); err != nil {
			return nil, err
		}
		names := make([]string, 0, count)
		for i := range props[:min(int(count), len(props))] {
			names = append(names, fixedString(props[i].layerName[:]))
		}
		return names, nil
	}
}

// instanceExtensions calls vkEnumerateInstanceExtensionProperties and returns the names of the
// extensions of the layer, or of the loader and the drivers when layer is "".
func (l *library) instanceExtensions(layer string) ([]string, error) {
	var clayer []byte
	if layer != "" {
		clayer = cString(layer)
	}
	return enumerateExtensions("vkEnumerateInstanceExtensionProperties", func(count *uint32, props *vkExtensionProperties) vkResult {
		r, _, _ := purego.SyscallN(l.global.enumerateInstanceExtensionProperties, uintptr(unsafe.Pointer(unsafe.SliceData(clayer))),
			uintptr(unsafe.Pointer(count)), uintptr(unsafe.Pointer(props)))
		runtime.KeepAlive(clayer)
		return resultOf(r)
	})
}

// enumerateExtensions runs the two calls of a function that lists extensions. call gets a nil
// array for the first call.
func enumerateExtensions(op string, call func(count *uint32, props *vkExtensionProperties) vkResult) ([]string, error) {
	for {
		var count uint32
		if err := vkResultError(op, call(&count, nil)); err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, nil
		}
		props := make([]vkExtensionProperties, count)
		res := call(&count, unsafe.SliceData(props))
		if res == vkIncomplete {
			continue // an extension appeared between the two calls
		}
		if err := vkResultError(op, res); err != nil {
			return nil, err
		}
		names := make([]string, 0, count)
		for i := range props[:min(int(count), len(props))] {
			names = append(names, fixedString(props[i].extensionName[:]))
		}
		return names, nil
	}
}

// cStringArray returns the array of C strings that a Vulkan structure holds for names. The array
// keeps the strings alive.
func cStringArray(names []string) []unsafe.Pointer {
	a := make([]unsafe.Pointer, len(names))
	for i, name := range names {
		a[i] = unsafe.Pointer(unsafe.SliceData(cString(name)))
	}
	return a
}

// newInstance creates an instance that asks for Vulkan 1.3. The error wraps errors.ErrUnsupported
// when the system has no loader of Vulkan 1.3. A layer of the options that is not installed is an
// error that does not wrap it: a caller that asked for validation must not run without it.
func newInstance(opts instanceOptions) (*instance, error) {
	lib, err := loadLibrary()
	if err != nil {
		return nil, err
	}
	version, err := lib.instanceVersion()
	if err != nil {
		return nil, err
	}
	if !versionAtLeast(version, vkAPIVersion1_3) {
		return nil, fmt.Errorf("vulkan: %w: the loader has Vulkan %s, and the package needs 1.3", errors.ErrUnsupported, versionString(version))
	}
	if opts.validateSync && !opts.validation {
		return nil, errors.New("vulkan: the synchronization validation needs the validation layer")
	}

	layers := slices.Clone(opts.layers)
	var extensions []string
	if opts.validation {
		layers = append(layers, validationLayerName)
		extensions = append(extensions, debugUtilsExtension)
		if opts.validateSync {
			extensions = append(extensions, validationFeaturesExtension)
		}
	}
	if len(layers) != 0 {
		installed, err := lib.instanceLayers()
		if err != nil {
			return nil, err
		}
		for _, name := range layers {
			if !slices.Contains(installed, name) {
				return nil, fmt.Errorf("vulkan: the layer %s is not installed", name)
			}
		}
	}
	if len(extensions) != 0 {
		// The loader, a driver, or the validation layer itself provides the extensions.
		available, err := lib.instanceExtensions("")
		if err != nil {
			return nil, err
		}
		ofLayer, err := lib.instanceExtensions(validationLayerName)
		if err != nil {
			return nil, err
		}
		for _, name := range extensions {
			if !slices.Contains(available, name) && !slices.Contains(ofLayer, name) {
				return nil, fmt.Errorf("vulkan: the instance extension %s is missing, and the validation needs it", name)
			}
		}
	}

	in := &instance{lib: lib, version: version, validation: opts.validation}
	appName := cString("ggfx-virgl")
	app := &vkApplicationInfo{
		sType:            vkStructureTypeApplicationInfo,
		pApplicationName: unsafe.Pointer(unsafe.SliceData(appName)),
		pEngineName:      unsafe.Pointer(unsafe.SliceData(appName)),
		apiVersion:       vkAPIVersion1_3,
	}
	layerNames, extensionNames := cStringArray(layers), cStringArray(extensions)
	info := &vkInstanceCreateInfo{
		sType:                   vkStructureTypeInstanceCreateInfo,
		pApplicationInfo:        unsafe.Pointer(app),
		enabledLayerCount:       uint32(len(layerNames)),
		ppEnabledLayerNames:     slicePointer(layerNames),
		enabledExtensionCount:   uint32(len(extensionNames)),
		ppEnabledExtensionNames: slicePointer(extensionNames),
	}
	if opts.validation {
		in.log = newValidationLog()
		// A messenger in the chain of the instance reports the problems of vkCreateInstance and of
		// vkDestroyInstance, which have no instance to create a messenger with.
		messengerInfo := in.log.messengerInfo()
		info.pNext = unsafe.Pointer(messengerInfo)
		if opts.validateSync {
			enables := []uint32{vkValidationFeatureEnableSynchronizationValidationEXT}
			messengerInfo.pNext = unsafe.Pointer(&vkValidationFeaturesEXT{
				sType:                         vkStructureTypeValidationFeaturesEXT,
				enabledValidationFeatureCount: uint32(len(enables)),
				pEnabledValidationFeatures:    slicePointer(enables),
			})
		}
	}
	r, _, _ := purego.SyscallN(lib.global.createInstance, uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&in.handle)))
	runtime.KeepAlive(info)
	if err := vkResultError("vkCreateInstance", resultOf(r)); err != nil {
		if in.log != nil {
			in.log.release()
		}
		return nil, err
	}
	if err := resolveProcs(func(name string) uintptr { return lib.instanceProc(in.handle, name) }, in.fn.procs()); err != nil {
		// Without vkDestroyInstance the instance stays. That is a loader that is not one of Vulkan.
		in.destroy()
		return nil, err
	}
	if opts.validation {
		if in.messenger, err = in.createDebugUtilsMessenger(in.log); err != nil {
			in.destroy()
			return nil, err
		}
	}
	return in, nil
}

// destroy destroys the messenger and the instance. The caller destroyed each device of the
// instance before. The log of the instance keeps its messages, so a test reads after destroy what
// the layer reported during it.
func (in *instance) destroy() {
	if in.handle == 0 {
		return
	}
	if in.messenger != 0 {
		in.destroyDebugUtilsMessenger(in.messenger)
		in.messenger = 0
	}
	if in.fn.destroyInstance != 0 {
		purego.SyscallN(in.fn.destroyInstance, uintptr(in.handle), 0)
	}
	in.handle = 0
	if in.log != nil {
		in.log.release()
	}
}

// enumeratePhysicalDevices calls vkEnumeratePhysicalDevices.
func (in *instance) enumeratePhysicalDevices() ([]vkPhysicalDevice, error) {
	for {
		var count uint32
		r, _, _ := purego.SyscallN(in.fn.enumeratePhysicalDevices, uintptr(in.handle), uintptr(unsafe.Pointer(&count)), 0)
		if err := vkResultError("vkEnumeratePhysicalDevices", resultOf(r)); err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, nil
		}
		devices := make([]vkPhysicalDevice, count)
		r, _, _ = purego.SyscallN(in.fn.enumeratePhysicalDevices, uintptr(in.handle), uintptr(unsafe.Pointer(&count)),
			uintptr(unsafe.Pointer(unsafe.SliceData(devices))))
		runtime.KeepAlive(devices)
		res := resultOf(r)
		if res == vkIncomplete {
			continue // a device appeared between the two calls
		}
		if err := vkResultError("vkEnumeratePhysicalDevices", res); err != nil {
			return nil, err
		}
		return devices[:min(int(count), len(devices))], nil
	}
}

// physicalDeviceProperties calls vkGetPhysicalDeviceProperties, which each version of Vulkan has.
func (in *instance) physicalDeviceProperties(pd vkPhysicalDevice) *vkPhysicalDeviceProperties {
	props := &vkPhysicalDeviceProperties{}
	purego.SyscallN(in.fn.getPhysicalDeviceProperties, uintptr(pd), uintptr(unsafe.Pointer(props)))
	runtime.KeepAlive(props)
	return props
}

// physicalDeviceProperties2 calls vkGetPhysicalDeviceProperties2. The caller sets sType and the
// chain of props. The physical device must have Vulkan 1.1.
func (in *instance) physicalDeviceProperties2(pd vkPhysicalDevice, props *vkPhysicalDeviceProperties2) {
	purego.SyscallN(in.fn.getPhysicalDeviceProperties2, uintptr(pd), uintptr(unsafe.Pointer(props)))
	runtime.KeepAlive(props)
}

// physicalDeviceFeatures2 calls vkGetPhysicalDeviceFeatures2. The caller sets sType and the chain
// of features. The physical device must have Vulkan 1.1.
func (in *instance) physicalDeviceFeatures2(pd vkPhysicalDevice, features *vkPhysicalDeviceFeatures2) {
	purego.SyscallN(in.fn.getPhysicalDeviceFeatures2, uintptr(pd), uintptr(unsafe.Pointer(features)))
	runtime.KeepAlive(features)
}

// queueFamilyProperties calls vkGetPhysicalDeviceQueueFamilyProperties.
func (in *instance) queueFamilyProperties(pd vkPhysicalDevice) []vkQueueFamilyProperties {
	var count uint32
	purego.SyscallN(in.fn.getPhysicalDeviceQueueFamilyProperties, uintptr(pd), uintptr(unsafe.Pointer(&count)), 0)
	if count == 0 {
		return nil
	}
	families := make([]vkQueueFamilyProperties, count)
	purego.SyscallN(in.fn.getPhysicalDeviceQueueFamilyProperties, uintptr(pd), uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(unsafe.SliceData(families))))
	runtime.KeepAlive(families)
	return families[:min(int(count), len(families))]
}

// memoryProperties calls vkGetPhysicalDeviceMemoryProperties.
func (in *instance) memoryProperties(pd vkPhysicalDevice) *vkPhysicalDeviceMemoryProperties {
	props := &vkPhysicalDeviceMemoryProperties{}
	purego.SyscallN(in.fn.getPhysicalDeviceMemoryProperties, uintptr(pd), uintptr(unsafe.Pointer(props)))
	runtime.KeepAlive(props)
	return props
}

// formatProperties calls vkGetPhysicalDeviceFormatProperties.
func (in *instance) formatProperties(pd vkPhysicalDevice, format vkFormat) vkFormatProperties {
	props := &vkFormatProperties{}
	purego.SyscallN(in.fn.getPhysicalDeviceFormatProperties, uintptr(pd), uintptr(format), uintptr(unsafe.Pointer(props)))
	runtime.KeepAlive(props)
	return *props
}

// imageFormatProperties calls vkGetPhysicalDeviceImageFormatProperties. The error wraps
// errors.ErrUnsupported when the device has no image of the format with these parameters.
func (in *instance) imageFormatProperties(pd vkPhysicalDevice, format vkFormat, imageType, tiling, usage, flags uint32) (vkImageFormatProperties, error) {
	props := &vkImageFormatProperties{}
	r, _, _ := purego.SyscallN(in.fn.getPhysicalDeviceImageFormatProperties, uintptr(pd), uintptr(format),
		uintptr(imageType), uintptr(tiling), uintptr(usage), uintptr(flags), uintptr(unsafe.Pointer(props)))
	runtime.KeepAlive(props)
	if err := vkResultError("vkGetPhysicalDeviceImageFormatProperties", resultOf(r)); err != nil {
		return vkImageFormatProperties{}, err
	}
	return *props, nil
}

// deviceExtensions calls vkEnumerateDeviceExtensionProperties and returns the names of the
// extensions of the physical device.
func (in *instance) deviceExtensions(pd vkPhysicalDevice) ([]string, error) {
	return enumerateExtensions("vkEnumerateDeviceExtensionProperties", func(count *uint32, props *vkExtensionProperties) vkResult {
		r, _, _ := purego.SyscallN(in.fn.enumerateDeviceExtensionProperties, uintptr(pd), 0,
			uintptr(unsafe.Pointer(count)), uintptr(unsafe.Pointer(props)))
		return resultOf(r)
	})
}

// The limits that a physical device must reach. The decoder relies on each one.
const (
	minImageDimension2D           = 8192  // maxImageDimension2D, maxFramebufferWidth and Height, maxViewportDimensions
	minUniformBufferRange         = 65536 // maxUniformBufferRange
	minBoundDescriptorSets        = 2     // maxBoundDescriptorSets
	minPerStageSamplers           = 16    // maxPerStageDescriptorSamplers and SampledImages
	minDynamicUniformBuffers      = 2     // maxDescriptorSetUniformBuffersDynamic
	minVertexAttribDivisor        = 65536 // maxVertexAttribDivisor, the largest divisor of the decoder
	minVertexInputBindings        = 16    // maxVertexInputBindings and maxVertexInputAttributes
	minVertexInputAttributeOffset = 2047  // maxVertexInputAttributeOffset
	minVertexInputBindingStride   = 2048  // maxVertexInputBindingStride
)

// physicalDeviceInfo is what the package reads of one physical device.
type physicalDeviceInfo struct {
	handle     vkPhysicalDevice
	name       string // deviceName
	apiVersion uint32 // version of Vulkan of the device
	deviceType uint32 // a vkPhysicalDeviceType value

	extensions []string                   // names of the device extensions
	properties vkPhysicalDeviceProperties // the limits are properties.limits

	// The members below are zero for a device that has less than Vulkan 1.3.
	properties12           vkPhysicalDeviceVulkan12Properties
	maxVertexAttribDivisor uint32 // 0 without a divisor extension
	features               vkPhysicalDeviceFeatures
	features12             vkPhysicalDeviceVulkan12Features
	features13             vkPhysicalDeviceVulkan13Features
	divisorFeatures        vkPhysicalDeviceVertexAttributeDivisorFeatures
	listRestartFeatures    vkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT
	lineFeatures           vkPhysicalDeviceLineRasterizationFeatures

	queueFamilies []vkQueueFamilyProperties
	memory        vkPhysicalDeviceMemoryProperties
}

// hasExtension reports whether the device has the extension name.
func (p *physicalDeviceInfo) hasExtension(name string) bool {
	return slices.Contains(p.extensions, name)
}

// divisorExtension returns the name of the divisor extension to enable: the KHR one when the device
// has it, the EXT one otherwise, and "" when it has neither.
func (p *physicalDeviceInfo) divisorExtension() string {
	switch {
	case p.hasExtension(vertexAttributeDivisorKHRExtension):
		return vertexAttributeDivisorKHRExtension
	case p.hasExtension(vertexAttributeDivisorEXTExtension):
		return vertexAttributeDivisorEXTExtension
	}
	return ""
}

// software reports whether the device runs on the CPU, as lavapipe does.
func (p *physicalDeviceInfo) software() bool {
	return p.deviceType == vkPhysicalDeviceTypeCpu
}

// bresenhamLines reports whether the device can draw Bresenham lines.
func (p *physicalDeviceInfo) bresenhamLines() bool {
	return p.hasExtension(lineRasterizationExtension) && p.lineFeatures.bresenhamLines != vkFalse
}

// graphicsQueueFamily returns the index of the first queue family that draws. Such a family also
// copies: the specification gives each graphics queue the transfer commands.
func (p *physicalDeviceInfo) graphicsQueueFamily() (uint32, bool) {
	for i := range p.queueFamilies {
		if f := &p.queueFamilies[i]; f.queueFlags&vkQueueGraphicsBit != 0 && f.queueCount != 0 {
			return uint32(i), true
		}
	}
	return 0, false
}

// memoryType returns the index of the first memory type that typeBits allows and that has each
// property of required. typeBits is the memoryTypeBits of a VkMemoryRequirements.
func (p *physicalDeviceInfo) memoryType(typeBits, required uint32) (uint32, bool) {
	for i := range min(p.memory.memoryTypeCount, uint32(len(p.memory.memoryTypes))) {
		if typeBits&(1<<i) != 0 && p.memory.memoryTypes[i].propertyFlags&required == required {
			return i, true
		}
	}
	return 0, false
}

// inspectPhysicalDevice reads the properties, the features, the extensions, the queue families, and
// the memory of a physical device. It does not judge them: check does.
func (in *instance) inspectPhysicalDevice(pd vkPhysicalDevice) (*physicalDeviceInfo, error) {
	p := &physicalDeviceInfo{handle: pd}
	p.properties = *in.physicalDeviceProperties(pd)
	p.name = fixedString(p.properties.deviceName[:])
	p.apiVersion = p.properties.apiVersion
	p.deviceType = p.properties.deviceType
	var err error
	if p.extensions, err = in.deviceExtensions(pd); err != nil {
		return nil, fmt.Errorf("%w (device %q)", err, p.name)
	}
	p.queueFamilies = in.queueFamilyProperties(pd)
	p.memory = *in.memoryProperties(pd)
	if !versionAtLeast(p.apiVersion, vkAPIVersion1_3) {
		// The structures below are of Vulkan 1.2 and 1.3. An older device does not know them.
		return p, nil
	}

	// A structure of an extension goes into a chain only when the device has the extension.
	divisor := p.divisorExtension()
	listRestart := p.hasExtension(primitiveTopologyListRestartExtension)
	lines := p.hasExtension(lineRasterizationExtension)

	// VkPhysicalDeviceVulkan12Properties holds the float controls. The specification forbids
	// VkPhysicalDeviceFloatControlsProperties in the same chain.
	props := &vkPhysicalDeviceProperties2{sType: vkStructureTypePhysicalDeviceProperties2}
	props12 := &vkPhysicalDeviceVulkan12Properties{sType: vkStructureTypePhysicalDeviceVulkan12Properties}
	props.pNext = unsafe.Pointer(props12)
	divisorKHR := &vkPhysicalDeviceVertexAttributeDivisorPropertiesKHR{sType: vkStructureTypePhysicalDeviceVertexAttributeDivisorPropertiesKHR}
	divisorEXT := &vkPhysicalDeviceVertexAttributeDivisorPropertiesEXT{sType: vkStructureTypePhysicalDeviceVertexAttributeDivisorPropertiesEXT}
	switch divisor {
	case vertexAttributeDivisorKHRExtension:
		props12.pNext = unsafe.Pointer(divisorKHR)
	case vertexAttributeDivisorEXTExtension:
		props12.pNext = unsafe.Pointer(divisorEXT)
	}
	in.physicalDeviceProperties2(pd, props)
	p.properties12 = *props12
	p.properties12.pNext = nil
	p.maxVertexAttribDivisor = max(divisorKHR.maxVertexAttribDivisor, divisorEXT.maxVertexAttribDivisor)

	features := &vkPhysicalDeviceFeatures2{sType: vkStructureTypePhysicalDeviceFeatures2}
	features12 := &vkPhysicalDeviceVulkan12Features{sType: vkStructureTypePhysicalDeviceVulkan12Features}
	features13 := &vkPhysicalDeviceVulkan13Features{sType: vkStructureTypePhysicalDeviceVulkan13Features}
	divisorFeatures := &vkPhysicalDeviceVertexAttributeDivisorFeatures{sType: vkStructureTypePhysicalDeviceVertexAttributeDivisorFeaturesEXT}
	listRestartFeatures := &vkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT{sType: vkStructureTypePhysicalDevicePrimitiveTopologyListRestartFeaturesEXT}
	lineFeatures := &vkPhysicalDeviceLineRasterizationFeatures{sType: vkStructureTypePhysicalDeviceLineRasterizationFeaturesEXT}
	features.pNext = unsafe.Pointer(features12)
	features12.pNext = unsafe.Pointer(features13)
	last := &features13.pNext
	if divisor != "" {
		*last = unsafe.Pointer(divisorFeatures)
		last = &divisorFeatures.pNext
	}
	if listRestart {
		*last = unsafe.Pointer(listRestartFeatures)
		last = &listRestartFeatures.pNext
	}
	if lines {
		*last = unsafe.Pointer(lineFeatures)
	}
	in.physicalDeviceFeatures2(pd, features)
	p.features = features.features
	p.features12, p.features13 = *features12, *features13
	p.divisorFeatures, p.listRestartFeatures, p.lineFeatures = *divisorFeatures, *listRestartFeatures, *lineFeatures
	p.features12.pNext, p.features13.pNext = nil, nil
	p.divisorFeatures.pNext, p.listRestartFeatures.pNext, p.lineFeatures.pNext = nil, nil, nil
	return p, nil
}

// check reports whether the device has what the package needs: Vulkan 1.3, the features, the
// extensions, and the limits. The error wraps errors.ErrUnsupported and names each thing that is
// missing.
func (p *physicalDeviceInfo) check() error {
	var missing []string
	need := func(ok bool, what string) {
		if !ok {
			missing = append(missing, what)
		}
	}
	atLeast := func(have, want uint32, name string) {
		if have < want {
			missing = append(missing, fmt.Sprintf("%s is %d and must be at least %d", name, have, want))
		}
	}

	if !versionAtLeast(p.apiVersion, vkAPIVersion1_3) {
		// The features and the properties of such a device were not read, so the rest tells nothing.
		return fmt.Errorf("vulkan: %w: the device %q has Vulkan %s, and the package needs 1.3",
			errors.ErrUnsupported, p.name, versionString(p.apiVersion))
	}
	_, hasQueue := p.graphicsQueueFamily()
	need(hasQueue, "a graphics queue family")

	need(p.features13.dynamicRendering != vkFalse, "dynamicRendering")
	need(p.features13.synchronization2 != vkFalse, "synchronization2")
	need(p.features13.shaderDemoteToHelperInvocation != vkFalse, "shaderDemoteToHelperInvocation")
	need(p.features.robustBufferAccess != vkFalse, "robustBufferAccess")
	need(p.features.fullDrawIndexUint32 != vkFalse, "fullDrawIndexUint32")
	need(p.properties12.shaderSignedZeroInfNanPreserveFloat32 != vkFalse, "shaderSignedZeroInfNanPreserveFloat32")

	if p.divisorExtension() == "" {
		need(false, vertexAttributeDivisorKHRExtension+" or "+vertexAttributeDivisorEXTExtension)
	} else {
		need(p.divisorFeatures.vertexAttributeInstanceRateDivisor != vkFalse, "vertexAttributeInstanceRateDivisor")
		atLeast(p.maxVertexAttribDivisor, minVertexAttribDivisor, "maxVertexAttribDivisor")
	}
	if !p.hasExtension(primitiveTopologyListRestartExtension) {
		need(false, primitiveTopologyListRestartExtension)
	} else {
		need(p.listRestartFeatures.primitiveTopologyListRestart != vkFalse, "primitiveTopologyListRestart")
	}

	l := &p.properties.limits
	atLeast(l.maxImageDimension2D, minImageDimension2D, "maxImageDimension2D")
	atLeast(l.maxFramebufferWidth, minImageDimension2D, "maxFramebufferWidth")
	atLeast(l.maxFramebufferHeight, minImageDimension2D, "maxFramebufferHeight")
	atLeast(l.maxViewportDimensions[0], minImageDimension2D, "maxViewportDimensions[0]")
	atLeast(l.maxViewportDimensions[1], minImageDimension2D, "maxViewportDimensions[1]")
	atLeast(l.maxUniformBufferRange, minUniformBufferRange, "maxUniformBufferRange")
	atLeast(l.maxBoundDescriptorSets, minBoundDescriptorSets, "maxBoundDescriptorSets")
	atLeast(l.maxPerStageDescriptorSamplers, minPerStageSamplers, "maxPerStageDescriptorSamplers")
	atLeast(l.maxPerStageDescriptorSampledImages, minPerStageSamplers, "maxPerStageDescriptorSampledImages")
	atLeast(l.maxDescriptorSetUniformBuffersDynamic, minDynamicUniformBuffers, "maxDescriptorSetUniformBuffersDynamic")
	atLeast(l.maxVertexInputBindings, minVertexInputBindings, "maxVertexInputBindings")
	atLeast(l.maxVertexInputAttributes, minVertexInputBindings, "maxVertexInputAttributes")
	atLeast(l.maxVertexInputAttributeOffset, minVertexInputAttributeOffset, "maxVertexInputAttributeOffset")
	atLeast(l.maxVertexInputBindingStride, minVertexInputBindingStride, "maxVertexInputBindingStride")

	if len(missing) != 0 {
		return fmt.Errorf("vulkan: %w: the device %q lacks: %s", errors.ErrUnsupported, p.name, strings.Join(missing, "; "))
	}
	return nil
}

// checkPhysicalDevice reads a physical device and reports whether it has what the package needs.
// It returns the description also with an error of check, so a caller can name the device.
func (in *instance) checkPhysicalDevice(pd vkPhysicalDevice) (*physicalDeviceInfo, error) {
	p, err := in.inspectPhysicalDevice(pd)
	if err != nil {
		return nil, err
	}
	return p, p.check()
}

// device is a VkDevice with one graphics queue, and its functions. It enables the features and
// the extensions that check requires, and Bresenham lines when the physical device has them.
//
// A method that has the name of a Vulkan function without its prefix calls that function and adds
// nothing. Vulkan lets several threads use one device, and it requires of the caller that no two
// threads use one command pool, one queue, or one descriptor pool at a time. The methods that
// record commands, the ones with the prefix cmd, and fenceStatus also share a scratch of the
// device, so one goroutine at a time calls them.
type device struct {
	instance    *instance
	info        *physicalDeviceInfo
	handle      vkDevice
	fn          deviceFuncs
	queue       vkQueue
	queueFamily uint32
	extensions  []string // the enabled device extensions
	lines       bool     // VK_EXT_line_rasterization and bresenhamLines are enabled

	// The arguments and the pointers of the recording command that runs. See cmdArgs.
	args [cmdArgs]uintptr
	pin  [cmdPins]unsafe.Pointer
}

// newDevice creates a device of a physical device that passed check.
func (in *instance) newDevice(p *physicalDeviceInfo) (*device, error) {
	if err := p.check(); err != nil {
		return nil, err
	}
	family, _ := p.graphicsQueueFamily()
	d := &device{instance: in, info: p, queueFamily: family, lines: p.bresenhamLines()}
	d.extensions = []string{p.divisorExtension(), primitiveTopologyListRestartExtension}
	if d.lines {
		d.extensions = append(d.extensions, lineRasterizationExtension)
	}

	// The chain enables exactly the features that the package uses. A feature that is on and not
	// used costs time on some drivers, robustBufferAccess most of all, and that one is needed.
	features := &vkPhysicalDeviceFeatures2{sType: vkStructureTypePhysicalDeviceFeatures2}
	features.features.robustBufferAccess = vkTrue
	features.features.fullDrawIndexUint32 = vkTrue
	features13 := &vkPhysicalDeviceVulkan13Features{
		sType:                          vkStructureTypePhysicalDeviceVulkan13Features,
		dynamicRendering:               vkTrue,
		synchronization2:               vkTrue,
		shaderDemoteToHelperInvocation: vkTrue,
	}
	divisorFeatures := &vkPhysicalDeviceVertexAttributeDivisorFeatures{
		sType:                              vkStructureTypePhysicalDeviceVertexAttributeDivisorFeaturesEXT,
		vertexAttributeInstanceRateDivisor: vkTrue,
	}
	listRestartFeatures := &vkPhysicalDevicePrimitiveTopologyListRestartFeaturesEXT{
		sType:                        vkStructureTypePhysicalDevicePrimitiveTopologyListRestartFeaturesEXT,
		primitiveTopologyListRestart: vkTrue,
	}
	features.pNext = unsafe.Pointer(features13)
	features13.pNext = unsafe.Pointer(divisorFeatures)
	divisorFeatures.pNext = unsafe.Pointer(listRestartFeatures)
	if d.lines {
		listRestartFeatures.pNext = unsafe.Pointer(&vkPhysicalDeviceLineRasterizationFeatures{
			sType:          vkStructureTypePhysicalDeviceLineRasterizationFeaturesEXT,
			bresenhamLines: vkTrue,
		})
	}

	priorities := []float32{1}
	queueInfo := &vkDeviceQueueCreateInfo{
		sType:            vkStructureTypeDeviceQueueCreateInfo,
		queueFamilyIndex: family,
		queueCount:       1,
		pQueuePriorities: slicePointer(priorities),
	}
	extensionNames := cStringArray(d.extensions)
	info := &vkDeviceCreateInfo{
		sType:                   vkStructureTypeDeviceCreateInfo,
		pNext:                   unsafe.Pointer(features), // pEnabledFeatures stays nil with a VkPhysicalDeviceFeatures2
		queueCreateInfoCount:    1,
		pQueueCreateInfos:       unsafe.Pointer(queueInfo),
		enabledExtensionCount:   uint32(len(extensionNames)),
		ppEnabledExtensionNames: slicePointer(extensionNames),
	}
	r, _, _ := purego.SyscallN(in.fn.createDevice, uintptr(p.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&d.handle)))
	runtime.KeepAlive(info)
	if err := vkResultError("vkCreateDevice", resultOf(r)); err != nil {
		return nil, fmt.Errorf("%w (device %q)", err, p.name)
	}
	get := func(name string) uintptr { return deviceProc(in.fn.getDeviceProcAddr, d.handle, name) }
	if err := resolveProcs(get, d.fn.procs()); err != nil {
		if d.fn.destroyDevice != 0 {
			purego.SyscallN(d.fn.destroyDevice, uintptr(d.handle), 0)
		}
		return nil, err
	}
	purego.SyscallN(d.fn.getDeviceQueue, uintptr(d.handle), uintptr(family), 0, uintptr(unsafe.Pointer(&d.queue)))
	return d, nil
}

// destroy calls vkDestroyDevice. The caller destroyed each object of the device before.
func (d *device) destroy() {
	if d.handle == 0 {
		return
	}
	purego.SyscallN(d.fn.destroyDevice, uintptr(d.handle), 0)
	d.handle = 0
}

// waitIdle calls vkDeviceWaitIdle.
func (d *device) waitIdle() error {
	r, _, _ := purego.SyscallN(d.fn.deviceWaitIdle, uintptr(d.handle))
	return vkResultError("vkDeviceWaitIdle", resultOf(r))
}

// created returns the handle that a function of Vulkan stored for a new object, and the error of the
// result r of the function op. A function that failed gives its output no value that the caller can
// use, so the handle of a failure is 0, whatever the function stored: the caller never destroys it.
func created[H ~uint64](handle H, op string, r uintptr) (H, error) {
	if err := vkResultError(op, resultOf(r)); err != nil {
		return 0, err
	}
	return handle, nil
}

// createBuffer calls vkCreateBuffer.
func (d *device) createBuffer(info *vkBufferCreateInfo) (vkBuffer, error) {
	var buffer vkBuffer
	r, _, _ := purego.SyscallN(d.fn.createBuffer, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&buffer)))
	runtime.KeepAlive(info)
	return created(buffer, "vkCreateBuffer", r)
}

// destroyBuffer calls vkDestroyBuffer.
func (d *device) destroyBuffer(buffer vkBuffer) {
	purego.SyscallN(d.fn.destroyBuffer, uintptr(d.handle), uintptr(buffer), 0)
}

// bufferMemoryRequirements calls vkGetBufferMemoryRequirements2. dedicated tells that the driver
// prefers or requires an allocation of its own for the buffer.
func (d *device) bufferMemoryRequirements(buffer vkBuffer) (requirements vkMemoryRequirements, dedicated bool) {
	info := &vkBufferMemoryRequirementsInfo2{sType: vkStructureTypeBufferMemoryRequirementsInfo2, buffer: buffer}
	ded := &vkMemoryDedicatedRequirements{sType: vkStructureTypeMemoryDedicatedRequirements}
	out := &vkMemoryRequirements2{sType: vkStructureTypeMemoryRequirements2, pNext: unsafe.Pointer(ded)}
	purego.SyscallN(d.fn.getBufferMemoryRequirements2, uintptr(d.handle), uintptr(unsafe.Pointer(info)), uintptr(unsafe.Pointer(out)))
	runtime.KeepAlive(info)
	runtime.KeepAlive(out)
	return out.memoryRequirements, ded.prefersDedicatedAllocation != vkFalse || ded.requiresDedicatedAllocation != vkFalse
}

// bindBufferMemory calls vkBindBufferMemory.
func (d *device) bindBufferMemory(buffer vkBuffer, memory vkDeviceMemory, offset vkDeviceSize) error {
	r, _, _ := purego.SyscallN(d.fn.bindBufferMemory, uintptr(d.handle), uintptr(buffer), uintptr(memory), uintptr(offset))
	return vkResultError("vkBindBufferMemory", resultOf(r))
}

// createImage calls vkCreateImage.
func (d *device) createImage(info *vkImageCreateInfo) (vkImage, error) {
	var image vkImage
	r, _, _ := purego.SyscallN(d.fn.createImage, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&image)))
	runtime.KeepAlive(info)
	return created(image, "vkCreateImage", r)
}

// destroyImage calls vkDestroyImage.
func (d *device) destroyImage(image vkImage) {
	purego.SyscallN(d.fn.destroyImage, uintptr(d.handle), uintptr(image), 0)
}

// imageMemoryRequirements calls vkGetImageMemoryRequirements2. dedicated tells that the driver
// prefers or requires an allocation of its own for the image.
func (d *device) imageMemoryRequirements(image vkImage) (requirements vkMemoryRequirements, dedicated bool) {
	info := &vkImageMemoryRequirementsInfo2{sType: vkStructureTypeImageMemoryRequirementsInfo2, image: image}
	ded := &vkMemoryDedicatedRequirements{sType: vkStructureTypeMemoryDedicatedRequirements}
	out := &vkMemoryRequirements2{sType: vkStructureTypeMemoryRequirements2, pNext: unsafe.Pointer(ded)}
	purego.SyscallN(d.fn.getImageMemoryRequirements2, uintptr(d.handle), uintptr(unsafe.Pointer(info)), uintptr(unsafe.Pointer(out)))
	runtime.KeepAlive(info)
	runtime.KeepAlive(out)
	return out.memoryRequirements, ded.prefersDedicatedAllocation != vkFalse || ded.requiresDedicatedAllocation != vkFalse
}

// bindImageMemory calls vkBindImageMemory.
func (d *device) bindImageMemory(image vkImage, memory vkDeviceMemory, offset vkDeviceSize) error {
	r, _, _ := purego.SyscallN(d.fn.bindImageMemory, uintptr(d.handle), uintptr(image), uintptr(memory), uintptr(offset))
	return vkResultError("vkBindImageMemory", resultOf(r))
}

// createImageView calls vkCreateImageView.
func (d *device) createImageView(info *vkImageViewCreateInfo) (vkImageView, error) {
	var view vkImageView
	r, _, _ := purego.SyscallN(d.fn.createImageView, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&view)))
	runtime.KeepAlive(info)
	return created(view, "vkCreateImageView", r)
}

// destroyImageView calls vkDestroyImageView.
func (d *device) destroyImageView(view vkImageView) {
	purego.SyscallN(d.fn.destroyImageView, uintptr(d.handle), uintptr(view), 0)
}

// allocateMemory calls vkAllocateMemory.
func (d *device) allocateMemory(info *vkMemoryAllocateInfo) (vkDeviceMemory, error) {
	var memory vkDeviceMemory
	r, _, _ := purego.SyscallN(d.fn.allocateMemory, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&memory)))
	runtime.KeepAlive(info)
	return created(memory, "vkAllocateMemory", r)
}

// freeMemory calls vkFreeMemory. It also unmaps the memory.
func (d *device) freeMemory(memory vkDeviceMemory) {
	purego.SyscallN(d.fn.freeMemory, uintptr(d.handle), uintptr(memory), 0)
}

// mapMemory calls vkMapMemory and returns the address of the first mapped byte. The memory is not
// memory of Go: the garbage collector ignores the pointer, and the bytes are valid until
// unmapMemory or freeMemory. A caller reads and writes them with unsafe.Slice.
func (d *device) mapMemory(memory vkDeviceMemory, offset, size vkDeviceSize) (unsafe.Pointer, error) {
	var data unsafe.Pointer
	r, _, _ := purego.SyscallN(d.fn.mapMemory, uintptr(d.handle), uintptr(memory), uintptr(offset), uintptr(size), 0, uintptr(unsafe.Pointer(&data)))
	if err := vkResultError("vkMapMemory", resultOf(r)); err != nil {
		return nil, err
	}
	if data == nil {
		return nil, errors.New("vulkan: vkMapMemory returned no address")
	}
	return data, nil
}

// unmapMemory calls vkUnmapMemory.
func (d *device) unmapMemory(memory vkDeviceMemory) {
	purego.SyscallN(d.fn.unmapMemory, uintptr(d.handle), uintptr(memory))
}

// flushMappedMemoryRanges calls vkFlushMappedMemoryRanges. Memory without the host coherent
// property needs it after a write of the host.
func (d *device) flushMappedMemoryRanges(ranges []vkMappedMemoryRange) error {
	r, _, _ := purego.SyscallN(d.fn.flushMappedMemoryRanges, uintptr(d.handle), uintptr(len(ranges)), uintptr(unsafe.Pointer(unsafe.SliceData(ranges))))
	runtime.KeepAlive(ranges)
	return vkResultError("vkFlushMappedMemoryRanges", resultOf(r))
}

// invalidateMappedMemoryRanges calls vkInvalidateMappedMemoryRanges. Memory without the host
// coherent property needs it before a read of the host.
func (d *device) invalidateMappedMemoryRanges(ranges []vkMappedMemoryRange) error {
	r, _, _ := purego.SyscallN(d.fn.invalidateMappedMemoryRanges, uintptr(d.handle), uintptr(len(ranges)), uintptr(unsafe.Pointer(unsafe.SliceData(ranges))))
	runtime.KeepAlive(ranges)
	return vkResultError("vkInvalidateMappedMemoryRanges", resultOf(r))
}

// createSampler calls vkCreateSampler.
func (d *device) createSampler(info *vkSamplerCreateInfo) (vkSampler, error) {
	var sampler vkSampler
	r, _, _ := purego.SyscallN(d.fn.createSampler, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&sampler)))
	runtime.KeepAlive(info)
	return created(sampler, "vkCreateSampler", r)
}

// destroySampler calls vkDestroySampler.
func (d *device) destroySampler(sampler vkSampler) {
	purego.SyscallN(d.fn.destroySampler, uintptr(d.handle), uintptr(sampler), 0)
}

// createShaderModule calls vkCreateShaderModule for the SPIR-V words of code. Vulkan copies them.
func (d *device) createShaderModule(code []uint32) (vkShaderModule, error) {
	info := &vkShaderModuleCreateInfo{
		sType:    vkStructureTypeShaderModuleCreateInfo,
		codeSize: uintptr(len(code)) * 4,
		pCode:    slicePointer(code),
	}
	var module vkShaderModule
	r, _, _ := purego.SyscallN(d.fn.createShaderModule, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&module)))
	runtime.KeepAlive(info)
	return created(module, "vkCreateShaderModule", r)
}

// destroyShaderModule calls vkDestroyShaderModule.
func (d *device) destroyShaderModule(module vkShaderModule) {
	purego.SyscallN(d.fn.destroyShaderModule, uintptr(d.handle), uintptr(module), 0)
}

// createDescriptorSetLayout calls vkCreateDescriptorSetLayout.
func (d *device) createDescriptorSetLayout(info *vkDescriptorSetLayoutCreateInfo) (vkDescriptorSetLayout, error) {
	var layout vkDescriptorSetLayout
	r, _, _ := purego.SyscallN(d.fn.createDescriptorSetLayout, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&layout)))
	runtime.KeepAlive(info)
	return created(layout, "vkCreateDescriptorSetLayout", r)
}

// destroyDescriptorSetLayout calls vkDestroyDescriptorSetLayout.
func (d *device) destroyDescriptorSetLayout(layout vkDescriptorSetLayout) {
	purego.SyscallN(d.fn.destroyDescriptorSetLayout, uintptr(d.handle), uintptr(layout), 0)
}

// createPipelineLayout calls vkCreatePipelineLayout.
func (d *device) createPipelineLayout(info *vkPipelineLayoutCreateInfo) (vkPipelineLayout, error) {
	var layout vkPipelineLayout
	r, _, _ := purego.SyscallN(d.fn.createPipelineLayout, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&layout)))
	runtime.KeepAlive(info)
	return created(layout, "vkCreatePipelineLayout", r)
}

// destroyPipelineLayout calls vkDestroyPipelineLayout.
func (d *device) destroyPipelineLayout(layout vkPipelineLayout) {
	purego.SyscallN(d.fn.destroyPipelineLayout, uintptr(d.handle), uintptr(layout), 0)
}

// createDescriptorPool calls vkCreateDescriptorPool.
func (d *device) createDescriptorPool(info *vkDescriptorPoolCreateInfo) (vkDescriptorPool, error) {
	var pool vkDescriptorPool
	r, _, _ := purego.SyscallN(d.fn.createDescriptorPool, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&pool)))
	runtime.KeepAlive(info)
	return created(pool, "vkCreateDescriptorPool", r)
}

// resetDescriptorPool calls vkResetDescriptorPool. It frees each set of the pool.
func (d *device) resetDescriptorPool(pool vkDescriptorPool) error {
	r, _, _ := purego.SyscallN(d.fn.resetDescriptorPool, uintptr(d.handle), uintptr(pool), 0)
	return vkResultError("vkResetDescriptorPool", resultOf(r))
}

// destroyDescriptorPool calls vkDestroyDescriptorPool.
func (d *device) destroyDescriptorPool(pool vkDescriptorPool) {
	purego.SyscallN(d.fn.destroyDescriptorPool, uintptr(d.handle), uintptr(pool), 0)
}

// allocateDescriptorSets calls vkAllocateDescriptorSets for one set of each layout and stores the
// sets in sets, which has the length of layouts. errors.Is tells errOutOfPoolMemory and
// errFragmentedPool of a pool that has no room, and the caller then takes another pool.
func (d *device) allocateDescriptorSets(pool vkDescriptorPool, layouts []vkDescriptorSetLayout, sets []vkDescriptorSet) error {
	if len(sets) != len(layouts) {
		panic("vulkan: allocateDescriptorSets needs one set for each layout")
	}
	if len(layouts) == 0 {
		return nil
	}
	info := &vkDescriptorSetAllocateInfo{
		sType:              vkStructureTypeDescriptorSetAllocateInfo,
		descriptorPool:     pool,
		descriptorSetCount: uint32(len(layouts)),
		pSetLayouts:        slicePointer(layouts),
	}
	r, _, _ := purego.SyscallN(d.fn.allocateDescriptorSets, uintptr(d.handle), uintptr(unsafe.Pointer(info)), uintptr(unsafe.Pointer(unsafe.SliceData(sets))))
	runtime.KeepAlive(info)
	runtime.KeepAlive(sets)
	return vkResultError("vkAllocateDescriptorSets", resultOf(r))
}

// updateDescriptorSets calls vkUpdateDescriptorSets with writes and without copies.
func (d *device) updateDescriptorSets(writes []vkWriteDescriptorSet) {
	if len(writes) == 0 {
		return
	}
	purego.SyscallN(d.fn.updateDescriptorSets, uintptr(d.handle), uintptr(len(writes)), uintptr(unsafe.Pointer(unsafe.SliceData(writes))), 0, 0)
	runtime.KeepAlive(writes)
}

// createGraphicsPipeline calls vkCreateGraphicsPipelines for one pipeline. cache can be 0.
func (d *device) createGraphicsPipeline(cache vkPipelineCache, info *vkGraphicsPipelineCreateInfo) (vkPipeline, error) {
	var pipeline vkPipeline
	r, _, _ := purego.SyscallN(d.fn.createGraphicsPipelines, uintptr(d.handle), uintptr(cache), 1, uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&pipeline)))
	runtime.KeepAlive(info)
	// Vulkan can return a pipeline together with a failure of another one, and one call creates one
	// pipeline here, so there is nothing to destroy.
	return created(pipeline, "vkCreateGraphicsPipelines", r)
}

// destroyPipeline calls vkDestroyPipeline.
func (d *device) destroyPipeline(pipeline vkPipeline) {
	purego.SyscallN(d.fn.destroyPipeline, uintptr(d.handle), uintptr(pipeline), 0)
}

// createPipelineCache calls vkCreatePipelineCache for an empty cache.
func (d *device) createPipelineCache() (vkPipelineCache, error) {
	info := &vkPipelineCacheCreateInfo{sType: vkStructureTypePipelineCacheCreateInfo}
	var cache vkPipelineCache
	r, _, _ := purego.SyscallN(d.fn.createPipelineCache, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&cache)))
	runtime.KeepAlive(info)
	return created(cache, "vkCreatePipelineCache", r)
}

// destroyPipelineCache calls vkDestroyPipelineCache.
func (d *device) destroyPipelineCache(cache vkPipelineCache) {
	purego.SyscallN(d.fn.destroyPipelineCache, uintptr(d.handle), uintptr(cache), 0)
}

// createCommandPool calls vkCreateCommandPool for the queue family of the device. flags are
// vkCommandPoolCreate bits.
func (d *device) createCommandPool(flags uint32) (vkCommandPool, error) {
	info := &vkCommandPoolCreateInfo{sType: vkStructureTypeCommandPoolCreateInfo, flags: flags, queueFamilyIndex: d.queueFamily}
	var pool vkCommandPool
	r, _, _ := purego.SyscallN(d.fn.createCommandPool, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&pool)))
	runtime.KeepAlive(info)
	return created(pool, "vkCreateCommandPool", r)
}

// resetCommandPool calls vkResetCommandPool. Each command buffer of the pool goes back to the
// initial state. flags are vkCommandPoolReset bits.
func (d *device) resetCommandPool(pool vkCommandPool, flags uint32) error {
	r, _, _ := purego.SyscallN(d.fn.resetCommandPool, uintptr(d.handle), uintptr(pool), uintptr(flags))
	return vkResultError("vkResetCommandPool", resultOf(r))
}

// destroyCommandPool calls vkDestroyCommandPool. It frees each command buffer of the pool.
func (d *device) destroyCommandPool(pool vkCommandPool) {
	purego.SyscallN(d.fn.destroyCommandPool, uintptr(d.handle), uintptr(pool), 0)
}

// allocateCommandBuffers calls vkAllocateCommandBuffers for one primary command buffer for each
// element of buffers.
func (d *device) allocateCommandBuffers(pool vkCommandPool, buffers []vkCommandBuffer) error {
	if len(buffers) == 0 {
		return nil
	}
	info := &vkCommandBufferAllocateInfo{
		sType:              vkStructureTypeCommandBufferAllocateInfo,
		commandPool:        pool,
		level:              vkCommandBufferLevelPrimary,
		commandBufferCount: uint32(len(buffers)),
	}
	r, _, _ := purego.SyscallN(d.fn.allocateCommandBuffers, uintptr(d.handle), uintptr(unsafe.Pointer(info)), uintptr(unsafe.Pointer(unsafe.SliceData(buffers))))
	runtime.KeepAlive(info)
	runtime.KeepAlive(buffers)
	return vkResultError("vkAllocateCommandBuffers", resultOf(r))
}

// freeCommandBuffers calls vkFreeCommandBuffers.
func (d *device) freeCommandBuffers(pool vkCommandPool, buffers []vkCommandBuffer) {
	if len(buffers) == 0 {
		return
	}
	purego.SyscallN(d.fn.freeCommandBuffers, uintptr(d.handle), uintptr(pool), uintptr(len(buffers)), uintptr(unsafe.Pointer(unsafe.SliceData(buffers))))
	runtime.KeepAlive(buffers)
}

// beginCommandBuffer calls vkBeginCommandBuffer. flags are vkCommandBufferUsage bits.
func (d *device) beginCommandBuffer(cb vkCommandBuffer, flags uint32) error {
	info := &vkCommandBufferBeginInfo{sType: vkStructureTypeCommandBufferBeginInfo, flags: flags}
	r, _, _ := purego.SyscallN(d.fn.beginCommandBuffer, uintptr(cb), uintptr(unsafe.Pointer(info)))
	runtime.KeepAlive(info)
	return vkResultError("vkBeginCommandBuffer", resultOf(r))
}

// endCommandBuffer calls vkEndCommandBuffer.
func (d *device) endCommandBuffer(cb vkCommandBuffer) error {
	r, _, _ := purego.SyscallN(d.fn.endCommandBuffer, uintptr(cb))
	return vkResultError("vkEndCommandBuffer", resultOf(r))
}

// createFence calls vkCreateFence. signaled creates the fence in the signaled state.
func (d *device) createFence(signaled bool) (vkFence, error) {
	info := &vkFenceCreateInfo{sType: vkStructureTypeFenceCreateInfo}
	if signaled {
		info.flags = vkFenceCreateSignaledBit
	}
	var fence vkFence
	r, _, _ := purego.SyscallN(d.fn.createFence, uintptr(d.handle), uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&fence)))
	runtime.KeepAlive(info)
	return created(fence, "vkCreateFence", r)
}

// destroyFence calls vkDestroyFence.
func (d *device) destroyFence(fence vkFence) {
	purego.SyscallN(d.fn.destroyFence, uintptr(d.handle), uintptr(fence), 0)
}

// resetFences calls vkResetFences.
func (d *device) resetFences(fences []vkFence) error {
	if len(fences) == 0 {
		return nil
	}
	r, _, _ := purego.SyscallN(d.fn.resetFences, uintptr(d.handle), uintptr(len(fences)), uintptr(unsafe.Pointer(unsafe.SliceData(fences))))
	runtime.KeepAlive(fences)
	return vkResultError("vkResetFences", resultOf(r))
}

// fenceStatus calls vkGetFenceStatus. It returns true for a signaled fence and false for one that
// is not ready. errors.Is tells errDeviceLost in the error. A device polls its fences before each
// call, so the method allocates nothing: it uses the scratch of the recording commands, see
// cmdArgs, and the same goroutine calls it.
func (d *device) fenceStatus(fence vkFence) (signaled bool, err error) {
	d.args = [cmdArgs]uintptr{uintptr(d.handle), uintptr(fence)}
	r, _, _ := purego.SyscallN(d.fn.getFenceStatus, d.args[:2]...)
	switch res := resultOf(r); res {
	case vkSuccess:
		return true, nil
	case vkNotReady:
		return false, nil
	default:
		return false, vkResultError("vkGetFenceStatus", res)
	}
}

// waitForFences calls vkWaitForFences and waits for each fence, at most timeout nanoseconds. It
// returns true when each fence is signaled and false after the timeout. errors.Is tells
// errDeviceLost in the error.
func (d *device) waitForFences(fences []vkFence, timeout uint64) (signaled bool, err error) {
	if len(fences) == 0 {
		return true, nil
	}
	r, _, _ := purego.SyscallN(d.fn.waitForFences, uintptr(d.handle), uintptr(len(fences)),
		uintptr(unsafe.Pointer(unsafe.SliceData(fences))), uintptr(vkTrue), uintptr(timeout))
	runtime.KeepAlive(fences)
	switch res := resultOf(r); res {
	case vkSuccess:
		return true, nil
	case vkTimeout:
		return false, nil
	default:
		return false, vkResultError("vkWaitForFences", res)
	}
}

// queueSubmit2 calls vkQueueSubmit2 on the queue of the device. fence can be 0.
func (d *device) queueSubmit2(submits []vkSubmitInfo2, fence vkFence) error {
	r, _, _ := purego.SyscallN(d.fn.queueSubmit2, uintptr(d.queue), uintptr(len(submits)), uintptr(unsafe.Pointer(unsafe.SliceData(submits))), uintptr(fence))
	runtime.KeepAlive(submits)
	return vkResultError("vkQueueSubmit2", resultOf(r))
}

// The methods below record commands. A recording command returns nothing: Vulkan reports a failure
// of it at vkEndCommandBuffer.
//
// A draw records about twenty of them, so they allocate nothing. purego.SyscallN allocates the
// slice of its arguments when a call lists them, and it does not when a call passes a slice that
// exists, so each method writes its arguments to d.args and passes that. The compiler then does not
// see the pointers among the arguments, and the method does what the compiler does for a listed
// argument: it stores each pointer in d.pin until the command returns. The store keeps the object
// alive, and it tells the compiler that the object leaves the stack, so the object is on the heap
// and does not move when a callback of the validation layer grows the stack.
//
// d.args and d.pin belong to the device, so one goroutine at a time records commands with a device.
// fenceStatus uses d.args too.

// cmdArgs and cmdPins are the largest numbers of arguments and of pointers of a recording command.
const (
	cmdArgs = 8
	cmdPins = 4
)

// pinArg keeps the pointer p of a recording command in slot i until unpin, and returns its address.
func (d *device) pinArg(i int, p unsafe.Pointer) uintptr {
	d.pin[i] = p
	return uintptr(p)
}

// unpin forgets the pointers of the last recording command.
func (d *device) unpin() {
	d.pin = [cmdPins]unsafe.Pointer{}
}

// cmdPipelineBarrier2 calls vkCmdPipelineBarrier2.
func (d *device) cmdPipelineBarrier2(cb vkCommandBuffer, info *vkDependencyInfo) {
	d.args = [cmdArgs]uintptr{uintptr(cb), d.pinArg(0, unsafe.Pointer(info))}
	purego.SyscallN(d.fn.cmdPipelineBarrier2, d.args[:2]...)
	d.unpin()
}

// cmdBeginRendering calls vkCmdBeginRendering.
func (d *device) cmdBeginRendering(cb vkCommandBuffer, info *vkRenderingInfo) {
	d.args = [cmdArgs]uintptr{uintptr(cb), d.pinArg(0, unsafe.Pointer(info))}
	purego.SyscallN(d.fn.cmdBeginRendering, d.args[:2]...)
	d.unpin()
}

// cmdEndRendering calls vkCmdEndRendering.
func (d *device) cmdEndRendering(cb vkCommandBuffer) {
	d.args = [cmdArgs]uintptr{uintptr(cb)}
	purego.SyscallN(d.fn.cmdEndRendering, d.args[:1]...)
}

// cmdBindPipeline calls vkCmdBindPipeline for a graphics pipeline.
func (d *device) cmdBindPipeline(cb vkCommandBuffer, pipeline vkPipeline) {
	d.args = [cmdArgs]uintptr{uintptr(cb), vkPipelineBindPointGraphics, uintptr(pipeline)}
	purego.SyscallN(d.fn.cmdBindPipeline, d.args[:3]...)
}

// cmdBindDescriptorSets calls vkCmdBindDescriptorSets for a graphics pipeline. dynamicOffsets has
// one offset for each dynamic uniform buffer of the sets, in the order of the sets and the bindings.
func (d *device) cmdBindDescriptorSets(cb vkCommandBuffer, layout vkPipelineLayout, firstSet uint32, sets []vkDescriptorSet, dynamicOffsets []uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), vkPipelineBindPointGraphics, uintptr(layout), uintptr(firstSet),
		uintptr(len(sets)), d.pinArg(0, unsafe.Pointer(unsafe.SliceData(sets))),
		uintptr(len(dynamicOffsets)), d.pinArg(1, unsafe.Pointer(unsafe.SliceData(dynamicOffsets)))}
	purego.SyscallN(d.fn.cmdBindDescriptorSets, d.args[:8]...)
	d.unpin()
}

// cmdBindVertexBuffers2 calls vkCmdBindVertexBuffers2 for the bindings from firstBinding on. offsets
// has the length of buffers. sizes and strides have that length or are nil: nil sizes bind each
// buffer to its end, and nil strides leave the strides of the pipeline. The method panics for a
// slice of another length, which Vulkan would read past.
func (d *device) cmdBindVertexBuffers2(cb vkCommandBuffer, firstBinding uint32, buffers []vkBuffer, offsets, sizes, strides []vkDeviceSize) {
	n := len(buffers)
	if len(offsets) != n || (sizes != nil && len(sizes) != n) || (strides != nil && len(strides) != n) {
		panic("vulkan: cmdBindVertexBuffers2 needs one offset, one size, and one stride for each buffer")
	}
	if n == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(firstBinding), uintptr(n),
		d.pinArg(0, unsafe.Pointer(unsafe.SliceData(buffers))), d.pinArg(1, unsafe.Pointer(unsafe.SliceData(offsets))),
		d.pinArg(2, unsafe.Pointer(unsafe.SliceData(sizes))), d.pinArg(3, unsafe.Pointer(unsafe.SliceData(strides)))}
	purego.SyscallN(d.fn.cmdBindVertexBuffers2, d.args[:7]...)
	d.unpin()
}

// cmdBindIndexBuffer calls vkCmdBindIndexBuffer. indexType is a vkIndexType value.
func (d *device) cmdBindIndexBuffer(cb vkCommandBuffer, buffer vkBuffer, offset vkDeviceSize, indexType uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(buffer), uintptr(offset), uintptr(indexType)}
	purego.SyscallN(d.fn.cmdBindIndexBuffer, d.args[:4]...)
}

// cmdSetViewport calls vkCmdSetViewport for the one viewport. The floats of the viewport go
// through memory, so the call needs no floating-point register. No function of the package takes
// a float as an argument.
func (d *device) cmdSetViewport(cb vkCommandBuffer, viewport *vkViewport) {
	d.args = [cmdArgs]uintptr{uintptr(cb), 0, 1, d.pinArg(0, unsafe.Pointer(viewport))}
	purego.SyscallN(d.fn.cmdSetViewport, d.args[:4]...)
	d.unpin()
}

// cmdSetScissor calls vkCmdSetScissor for the one scissor.
func (d *device) cmdSetScissor(cb vkCommandBuffer, scissor *vkRect2D) {
	d.args = [cmdArgs]uintptr{uintptr(cb), 0, 1, d.pinArg(0, unsafe.Pointer(scissor))}
	purego.SyscallN(d.fn.cmdSetScissor, d.args[:4]...)
	d.unpin()
}

// cmdSetCullMode calls vkCmdSetCullMode. cullMode has vkCullMode bits.
func (d *device) cmdSetCullMode(cb vkCommandBuffer, cullMode uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(cullMode)}
	purego.SyscallN(d.fn.cmdSetCullMode, d.args[:2]...)
}

// cmdSetFrontFace calls vkCmdSetFrontFace. frontFace is a vkFrontFace value.
func (d *device) cmdSetFrontFace(cb vkCommandBuffer, frontFace uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(frontFace)}
	purego.SyscallN(d.fn.cmdSetFrontFace, d.args[:2]...)
}

// cmdSetPrimitiveTopology calls vkCmdSetPrimitiveTopology. The topology must be of the class of
// the topology of the pipeline: points, lines, or triangles.
func (d *device) cmdSetPrimitiveTopology(cb vkCommandBuffer, topology uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(topology)}
	purego.SyscallN(d.fn.cmdSetPrimitiveTopology, d.args[:2]...)
}

// cmdSetDepthTestEnable calls vkCmdSetDepthTestEnable.
func (d *device) cmdSetDepthTestEnable(cb vkCommandBuffer, enable bool) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(vkBool(enable))}
	purego.SyscallN(d.fn.cmdSetDepthTestEnable, d.args[:2]...)
}

// cmdSetDepthWriteEnable calls vkCmdSetDepthWriteEnable.
func (d *device) cmdSetDepthWriteEnable(cb vkCommandBuffer, enable bool) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(vkBool(enable))}
	purego.SyscallN(d.fn.cmdSetDepthWriteEnable, d.args[:2]...)
}

// cmdSetDepthCompareOp calls vkCmdSetDepthCompareOp. compareOp is a vkCompareOp value.
func (d *device) cmdSetDepthCompareOp(cb vkCommandBuffer, compareOp uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(compareOp)}
	purego.SyscallN(d.fn.cmdSetDepthCompareOp, d.args[:2]...)
}

// cmdSetStencilTestEnable calls vkCmdSetStencilTestEnable.
func (d *device) cmdSetStencilTestEnable(cb vkCommandBuffer, enable bool) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(vkBool(enable))}
	purego.SyscallN(d.fn.cmdSetStencilTestEnable, d.args[:2]...)
}

// cmdSetStencilOp calls vkCmdSetStencilOp. faceMask has vkStencilFace bits. The order of the
// operations is the one of Vulkan: fail, pass, depth fail. gpu3d.StencilFace has another order.
func (d *device) cmdSetStencilOp(cb vkCommandBuffer, faceMask, failOp, passOp, depthFailOp, compareOp uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(faceMask), uintptr(failOp), uintptr(passOp), uintptr(depthFailOp), uintptr(compareOp)}
	purego.SyscallN(d.fn.cmdSetStencilOp, d.args[:6]...)
}

// cmdSetStencilCompareMask calls vkCmdSetStencilCompareMask.
func (d *device) cmdSetStencilCompareMask(cb vkCommandBuffer, faceMask, compareMask uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(faceMask), uintptr(compareMask)}
	purego.SyscallN(d.fn.cmdSetStencilCompareMask, d.args[:3]...)
}

// cmdSetStencilWriteMask calls vkCmdSetStencilWriteMask.
func (d *device) cmdSetStencilWriteMask(cb vkCommandBuffer, faceMask, writeMask uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(faceMask), uintptr(writeMask)}
	purego.SyscallN(d.fn.cmdSetStencilWriteMask, d.args[:3]...)
}

// cmdSetStencilReference calls vkCmdSetStencilReference.
func (d *device) cmdSetStencilReference(cb vkCommandBuffer, faceMask, reference uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(faceMask), uintptr(reference)}
	purego.SyscallN(d.fn.cmdSetStencilReference, d.args[:3]...)
}

// cmdDraw calls vkCmdDraw.
func (d *device) cmdDraw(cb vkCommandBuffer, vertexCount, instanceCount, firstVertex, firstInstance uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(vertexCount), uintptr(instanceCount), uintptr(firstVertex), uintptr(firstInstance)}
	purego.SyscallN(d.fn.cmdDraw, d.args[:5]...)
}

// cmdDrawIndexed calls vkCmdDrawIndexed.
func (d *device) cmdDrawIndexed(cb vkCommandBuffer, indexCount, instanceCount, firstIndex uint32, vertexOffset int32, firstInstance uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(indexCount), uintptr(instanceCount), uintptr(firstIndex),
		uintptr(vertexOffset), uintptr(firstInstance)}
	purego.SyscallN(d.fn.cmdDrawIndexed, d.args[:6]...)
}

// cmdCopyBuffer calls vkCmdCopyBuffer.
func (d *device) cmdCopyBuffer(cb vkCommandBuffer, src, dst vkBuffer, regions []vkBufferCopy) {
	if len(regions) == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(src), uintptr(dst), uintptr(len(regions)), d.pinArg(0, unsafe.Pointer(unsafe.SliceData(regions)))}
	purego.SyscallN(d.fn.cmdCopyBuffer, d.args[:5]...)
	d.unpin()
}

// cmdCopyImage calls vkCmdCopyImage. The layouts are vkImageLayout values.
func (d *device) cmdCopyImage(cb vkCommandBuffer, src vkImage, srcLayout uint32, dst vkImage, dstLayout uint32, regions []vkImageCopy) {
	if len(regions) == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(src), uintptr(srcLayout), uintptr(dst), uintptr(dstLayout),
		uintptr(len(regions)), d.pinArg(0, unsafe.Pointer(unsafe.SliceData(regions)))}
	purego.SyscallN(d.fn.cmdCopyImage, d.args[:7]...)
	d.unpin()
}

// cmdCopyBufferToImage calls vkCmdCopyBufferToImage.
func (d *device) cmdCopyBufferToImage(cb vkCommandBuffer, src vkBuffer, dst vkImage, dstLayout uint32, regions []vkBufferImageCopy) {
	if len(regions) == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(src), uintptr(dst), uintptr(dstLayout),
		uintptr(len(regions)), d.pinArg(0, unsafe.Pointer(unsafe.SliceData(regions)))}
	purego.SyscallN(d.fn.cmdCopyBufferToImage, d.args[:6]...)
	d.unpin()
}

// cmdCopyImageToBuffer calls vkCmdCopyImageToBuffer.
func (d *device) cmdCopyImageToBuffer(cb vkCommandBuffer, src vkImage, srcLayout uint32, dst vkBuffer, regions []vkBufferImageCopy) {
	if len(regions) == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(src), uintptr(srcLayout), uintptr(dst),
		uintptr(len(regions)), d.pinArg(0, unsafe.Pointer(unsafe.SliceData(regions)))}
	purego.SyscallN(d.fn.cmdCopyImageToBuffer, d.args[:6]...)
	d.unpin()
}

// cmdFillBuffer calls vkCmdFillBuffer. It writes the word data to size bytes from offset on, and
// both are multiples of 4.
func (d *device) cmdFillBuffer(cb vkCommandBuffer, dst vkBuffer, offset, size vkDeviceSize, data uint32) {
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(dst), uintptr(offset), uintptr(size), uintptr(data)}
	purego.SyscallN(d.fn.cmdFillBuffer, d.args[:5]...)
}

// cmdClearColorImage calls vkCmdClearColorImage outside a rendering. color holds a color.
func (d *device) cmdClearColorImage(cb vkCommandBuffer, image vkImage, layout uint32, color *vkClearValue, ranges []vkImageSubresourceRange) {
	if len(ranges) == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(image), uintptr(layout), d.pinArg(0, unsafe.Pointer(color)),
		uintptr(len(ranges)), d.pinArg(1, unsafe.Pointer(unsafe.SliceData(ranges)))}
	purego.SyscallN(d.fn.cmdClearColorImage, d.args[:6]...)
	d.unpin()
}

// cmdClearDepthStencilImage calls vkCmdClearDepthStencilImage outside a rendering. value holds a
// depth and a stencil, and the aspects of the ranges select what the command clears.
func (d *device) cmdClearDepthStencilImage(cb vkCommandBuffer, image vkImage, layout uint32, value *vkClearValue, ranges []vkImageSubresourceRange) {
	if len(ranges) == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(image), uintptr(layout), d.pinArg(0, unsafe.Pointer(value)),
		uintptr(len(ranges)), d.pinArg(1, unsafe.Pointer(unsafe.SliceData(ranges)))}
	purego.SyscallN(d.fn.cmdClearDepthStencilImage, d.args[:6]...)
	d.unpin()
}

// cmdClearAttachments calls vkCmdClearAttachments inside a rendering.
func (d *device) cmdClearAttachments(cb vkCommandBuffer, attachments []vkClearAttachment, rects []vkClearRect) {
	if len(attachments) == 0 || len(rects) == 0 {
		return
	}
	d.args = [cmdArgs]uintptr{uintptr(cb), uintptr(len(attachments)), d.pinArg(0, unsafe.Pointer(unsafe.SliceData(attachments))),
		uintptr(len(rects)), d.pinArg(1, unsafe.Pointer(unsafe.SliceData(rects)))}
	purego.SyscallN(d.fn.cmdClearAttachments, d.args[:5]...)
	d.unpin()
}
