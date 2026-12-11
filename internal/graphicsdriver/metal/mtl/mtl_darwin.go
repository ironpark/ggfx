// Copyright 2018 The Ebiten Authors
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

// Package mtl provides access to Apple's Metal API (https://developer.apple.com/documentation/metal).
//
// Package mtl requires macOS version 10.12 or newer.
//
// This package is in very early stages of development.
// The API will change when opportunities for improvement are discovered; it is not yet frozen.
// Less than 20% of the Metal API surface is implemented.
// Current functionality is sufficient to render very basic geometry.
package mtl

import (
	"errors"
	"fmt"
	"runtime"
	"structs"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
)

// GPUFamily represents the functionality for families of GPUs.
//
// Reference: https://developer.apple.com/documentation/metal/mtlgpufamily?language=objc.
type GPUFamily int

const (
	GPUFamilyApple1 GPUFamily = 1001
	GPUFamilyApple2 GPUFamily = 1002
	GPUFamilyApple3 GPUFamily = 1003
	GPUFamilyApple4 GPUFamily = 1004
	GPUFamilyApple5 GPUFamily = 1005
	GPUFamilyApple6 GPUFamily = 1006
	GPUFamilyApple7 GPUFamily = 1007
	GPUFamilyApple8 GPUFamily = 1008

	GPUFamilyMac2 GPUFamily = 2002
)

// FeatureSet defines a specific platform, hardware, and software configuration.
//
// Reference: https://developer.apple.com/documentation/metal/mtlfeatureset?language=objc.
type FeatureSet uint16

const (
	FeatureSet_iOS_GPUFamily1_v1           FeatureSet = 0
	FeatureSet_iOS_GPUFamily1_v2           FeatureSet = 2
	FeatureSet_iOS_GPUFamily1_v3           FeatureSet = 5
	FeatureSet_iOS_GPUFamily1_v4           FeatureSet = 8
	FeatureSet_iOS_GPUFamily1_v5           FeatureSet = 12
	FeatureSet_iOS_GPUFamily2_v1           FeatureSet = 1
	FeatureSet_iOS_GPUFamily2_v2           FeatureSet = 3
	FeatureSet_iOS_GPUFamily2_v3           FeatureSet = 6
	FeatureSet_iOS_GPUFamily2_v4           FeatureSet = 9
	FeatureSet_iOS_GPUFamily2_v5           FeatureSet = 13
	FeatureSet_iOS_GPUFamily3_v1           FeatureSet = 4
	FeatureSet_iOS_GPUFamily3_v2           FeatureSet = 7
	FeatureSet_iOS_GPUFamily3_v3           FeatureSet = 10
	FeatureSet_iOS_GPUFamily3_v4           FeatureSet = 14
	FeatureSet_iOS_GPUFamily4_v1           FeatureSet = 11
	FeatureSet_iOS_GPUFamily4_v2           FeatureSet = 15
	FeatureSet_iOS_GPUFamily5_v1           FeatureSet = 16
	FeatureSet_tvOS_GPUFamily1_v1          FeatureSet = 30000
	FeatureSet_tvOS_GPUFamily1_v2          FeatureSet = 30001
	FeatureSet_tvOS_GPUFamily1_v3          FeatureSet = 30002
	FeatureSet_tvOS_GPUFamily1_v4          FeatureSet = 30004
	FeatureSet_tvOS_GPUFamily2_v1          FeatureSet = 30003
	FeatureSet_tvOS_GPUFamily2_v2          FeatureSet = 30005
	FeatureSet_macOS_GPUFamily1_v1         FeatureSet = 10000
	FeatureSet_macOS_GPUFamily1_v2         FeatureSet = 10001
	FeatureSet_macOS_GPUFamily1_v3         FeatureSet = 10003
	FeatureSet_macOS_GPUFamily1_v4         FeatureSet = 10004
	FeatureSet_macOS_GPUFamily2_v1         FeatureSet = 10005
	FeatureSet_macOS_ReadWriteTextureTier2 FeatureSet = 10002
)

// TextureType defines The dimension of each image, including whether multiple images are arranged into an array or
// a cube.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexturetype?language=objc.
type TextureType uint16

const (
	TextureType2D TextureType = 2
)

// PixelFormat defines data formats that describe the organization
// and characteristics of individual pixels in a texture.
//
// Reference: https://developer.apple.com/documentation/metal/mtlpixelformat?language=objc.
type PixelFormat uint16

// The data formats that describe the organization and characteristics
// of individual pixels in a texture.
const (
	PixelFormatR8UNorm        PixelFormat = 10  // Ordinary format with one 8-bit normalized unsigned integer component.
	PixelFormatRGBA8UNorm     PixelFormat = 70  // Ordinary format with four 8-bit normalized unsigned integer components in RGBA order.
	PixelFormatRGBA8UNormSRGB PixelFormat = 71  // Ordinary format with four 8-bit normalized unsigned integer components in RGBA order with conversion between sRGB and linear space.
	PixelFormatBGRA8UNorm     PixelFormat = 80  // Ordinary format with four 8-bit normalized unsigned integer components in BGRA order.
	PixelFormatBGRA8UNormSRGB PixelFormat = 81  // Ordinary format with four 8-bit normalized unsigned integer components in BGRA order with conversion between sRGB and linear space.
	PixelFormatDepth32Float   PixelFormat = 252 // A pixel format with one 32-bit floating-point component, used for a depth render target.
	PixelFormatStencil8       PixelFormat = 253 // A pixel format with an 8-bit unsigned integer component, used for a stencil render target.
)

// CullMode specifies the mode to use when culling primitives.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcullmode?language=objc.
type CullMode uint8

const (
	CullModeNone  CullMode = 0
	CullModeFront CullMode = 1
	CullModeBack  CullMode = 2
)

// Winding specifies the vertex winding rule that determines a front-facing primitive.
//
// Reference: https://developer.apple.com/documentation/metal/mtlwinding?language=objc.
type Winding uint8

const (
	WindingClockwise        Winding = 0
	WindingCounterClockwise Winding = 1
)

// PrimitiveType defines geometric primitive types for drawing commands.
//
// Reference: https://developer.apple.com/documentation/metal/mtlprimitivetype?language=objc.
type PrimitiveType uint8

// Geometric primitive types for drawing commands.
const (
	PrimitiveTypePoint         PrimitiveType = 0
	PrimitiveTypeLine          PrimitiveType = 1
	PrimitiveTypeLineStrip     PrimitiveType = 2
	PrimitiveTypeTriangle      PrimitiveType = 3
	PrimitiveTypeTriangleStrip PrimitiveType = 4
)

// LoadAction defines actions performed at the start of a rendering pass
// for a render command encoder.
//
// Reference: https://developer.apple.com/documentation/metal/mtlloadaction?language=objc.
type LoadAction uint8

// Actions performed at the start of a rendering pass for a render command encoder.
const (
	LoadActionDontCare LoadAction = 0
	LoadActionLoad     LoadAction = 1
	LoadActionClear    LoadAction = 2
)

// StoreAction defines actions performed at the end of a rendering pass
// for a render command encoder.
//
// Reference: https://developer.apple.com/documentation/metal/mtlstoreaction?language=objc.
type StoreAction uint8

// Actions performed at the end of a rendering pass for a render command encoder.
const (
	StoreActionDontCare                   StoreAction = 0
	StoreActionStore                      StoreAction = 1
	StoreActionMultisampleResolve         StoreAction = 2
	StoreActionStoreAndMultisampleResolve StoreAction = 3
	StoreActionUnknown                    StoreAction = 4
	StoreActionCustomSampleDepthStore     StoreAction = 5
)

// StorageMode defines the memory location and access permissions of a resource.
//
// Reference: https://developer.apple.com/documentation/metal/mtlstoragemode?language=objc.
type StorageMode uint8

const (
	// StorageModeShared indicates that the resource is stored in system memory
	// accessible to both the CPU and the GPU.
	StorageModeShared StorageMode = 0

	// StorageModeManaged indicates that the resource exists as a synchronized
	// memory pair with one copy stored in system memory accessible to the CPU
	// and another copy stored in video memory accessible to the GPU.
	StorageModeManaged StorageMode = 1

	// StorageModePrivate indicates that the resource is stored in memory
	// only accessible to the GPU. In iOS and tvOS, the resource is stored in
	// system memory. In macOS, the resource is stored in video memory.
	StorageModePrivate StorageMode = 2

	// StorageModeMemoryless indicates that the resource is stored in on-tile memory,
	// without CPU or GPU memory backing. The contents of the on-tile memory are undefined
	// and do not persist; the only way to populate the resource is to render into it.
	// Memoryless resources are limited to temporary render targets (i.e., Textures configured
	// with a TextureDescriptor and used with a RenderPassAttachmentDescriptor).
	StorageModeMemoryless StorageMode = 3
)

// ResourceOptions defines optional arguments used to create
// and influence behavior of buffer and texture objects.
//
// Reference: https://developer.apple.com/documentation/metal/mtlresourceoptions?language=objc.
type ResourceOptions uint16

const (
	// ResourceCPUCacheModeDefaultCache is the default CPU cache mode for the resource.
	// Guarantees that read and write operations are executed in the expected order.
	ResourceCPUCacheModeDefaultCache ResourceOptions = ResourceOptions(CPUCacheModeDefaultCache) << resourceCPUCacheModeShift

	// ResourceCPUCacheModeWriteCombined is a write-combined CPU cache mode for the resource.
	// Optimized for resources that the CPU will write into, but never read.
	ResourceCPUCacheModeWriteCombined ResourceOptions = ResourceOptions(CPUCacheModeWriteCombined) << resourceCPUCacheModeShift

	// ResourceStorageModeShared indicates that the resource is stored in system memory
	// accessible to both the CPU and the GPU.
	ResourceStorageModeShared ResourceOptions = ResourceOptions(StorageModeShared) << resourceStorageModeShift

	// ResourceStorageModeManaged indicates that the resource exists as a synchronized
	// memory pair with one copy stored in system memory accessible to the CPU
	// and another copy stored in video memory accessible to the GPU.
	ResourceStorageModeManaged ResourceOptions = ResourceOptions(StorageModeManaged) << resourceStorageModeShift

	// ResourceStorageModePrivate indicates that the resource is stored in memory
	// only accessible to the GPU. In iOS and tvOS, the resource is stored
	// in system memory. In macOS, the resource is stored in video memory.
	ResourceStorageModePrivate ResourceOptions = ResourceOptions(StorageModePrivate) << resourceStorageModeShift

	// ResourceStorageModeMemoryless indicates that the resource is stored in on-tile memory,
	// without CPU or GPU memory backing. The contents of the on-tile memory are undefined
	// and do not persist; the only way to populate the resource is to render into it.
	// Memoryless resources are limited to temporary render targets (i.e., Textures configured
	// with a TextureDescriptor and used with a RenderPassAttachmentDescriptor).
	ResourceStorageModeMemoryless ResourceOptions = ResourceOptions(StorageModeMemoryless) << resourceStorageModeShift

	// ResourceHazardTrackingModeUntracked indicates that the command encoder dependencies
	// for this resource are tracked manually with Fence objects. This value is always set
	// for resources sub-allocated from a Heap object and may optionally be specified for
	// non-heap resources.
	ResourceHazardTrackingModeUntracked ResourceOptions = 1 << resourceHazardTrackingModeShift
)

const (
	resourceCPUCacheModeShift       = 0
	resourceStorageModeShift        = 4
	resourceHazardTrackingModeShift = 8
)

// CPUCacheMode is the CPU cache mode that defines the CPU mapping of a resource.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcpucachemode?language=objc.
type CPUCacheMode uint8

const (
	// CPUCacheModeDefaultCache is the default CPU cache mode for the resource.
	// Guarantees that read and write operations are executed in the expected order.
	CPUCacheModeDefaultCache CPUCacheMode = 0

	// CPUCacheModeWriteCombined is a write-combined CPU cache mode for the resource.
	// Optimized for resources that the CPU will write into, but never read.
	CPUCacheModeWriteCombined CPUCacheMode = 1
)

// IndexType is the index type for an index buffer that references vertices of geometric primitives.
//
// Reference: https://developer.apple.com/documentation/metal/mtlstoragemode?language=objc
type IndexType uint8

const (
	// IndexTypeUInt16 is a 16-bit unsigned integer used as a primitive index.
	IndexTypeUInt16 IndexType = 0

	// IndexTypeUInt32 is a 32-bit unsigned integer used as a primitive index.
	IndexTypeUInt32 IndexType = 1
)

type TextureUsage uint8

const (
	TextureUsageUnknown         TextureUsage = 0x0000
	TextureUsageShaderRead      TextureUsage = 0x0001
	TextureUsageShaderWrite     TextureUsage = 0x0002
	TextureUsageRenderTarget    TextureUsage = 0x0004
	TextureUsagePixelFormatView TextureUsage = 0x0008
)

type BlendFactor uint8

const (
	BlendFactorZero                     BlendFactor = 0
	BlendFactorOne                      BlendFactor = 1
	BlendFactorSourceColor              BlendFactor = 2
	BlendFactorOneMinusSourceColor      BlendFactor = 3
	BlendFactorSourceAlpha              BlendFactor = 4
	BlendFactorOneMinusSourceAlpha      BlendFactor = 5
	BlendFactorDestinationColor         BlendFactor = 6
	BlendFactorOneMinusDestinationColor BlendFactor = 7
	BlendFactorDestinationAlpha         BlendFactor = 8
	BlendFactorOneMinusDestinationAlpha BlendFactor = 9
	BlendFactorSourceAlphaSaturated     BlendFactor = 10
	BlendFactorBlendColor               BlendFactor = 11
	BlendFactorOneMinusBlendColor       BlendFactor = 12
	BlendFactorBlendAlpha               BlendFactor = 13
	BlendFactorOneMinusBlendAlpha       BlendFactor = 14
	BlendFactorSource1Color             BlendFactor = 15
	BlendFactorOneMinusSource1Color     BlendFactor = 16
	BlendFactorSource1Alpha             BlendFactor = 17
	BlendFactorOneMinusSource1Alpha     BlendFactor = 18
)

type BlendOperation uint8

const (
	BlendOperationAdd             BlendOperation = 0
	BlendOperationSubtract        BlendOperation = 1
	BlendOperationReverseSubtract BlendOperation = 2
	BlendOperationMin             BlendOperation = 3
	BlendOperationMax             BlendOperation = 4
)

type ColorWriteMask uint8

const (
	ColorWriteMaskNone  ColorWriteMask = 0
	ColorWriteMaskRed   ColorWriteMask = 0x1 << 3
	ColorWriteMaskGreen ColorWriteMask = 0x1 << 2
	ColorWriteMaskBlue  ColorWriteMask = 0x1 << 1
	ColorWriteMaskAlpha ColorWriteMask = 0x1 << 0
	ColorWriteMaskAll   ColorWriteMask = 0xf
)

type StencilOperation uint8

const (
	StencilOperationKeep           StencilOperation = 0
	StencilOperationZero           StencilOperation = 1
	StencilOperationReplace        StencilOperation = 2
	StencilOperationIncrementClamp StencilOperation = 3
	StencilOperationDecrementClamp StencilOperation = 4
	StencilOperationInvert         StencilOperation = 5
	StencilOperationIncrementWrap  StencilOperation = 6
	StencilOperationDecrementWrap  StencilOperation = 7
)

type CompareFunction uint8

const (
	CompareFunctionNever        CompareFunction = 0
	CompareFunctionLess         CompareFunction = 1
	CompareFunctionEqual        CompareFunction = 2
	CompareFunctionLessEqual    CompareFunction = 3
	CompareFunctionGreater      CompareFunction = 4
	CompareFunctionNotEqual     CompareFunction = 5
	CompareFunctionGreaterEqual CompareFunction = 6
	CompareFunctionAlways       CompareFunction = 7
)

type CommandBufferStatus uint8

const (
	CommandBufferStatusNotEnqueued CommandBufferStatus = 0 //The command buffer is not enqueued yet.
	CommandBufferStatusEnqueued    CommandBufferStatus = 1 // The command buffer is enqueued.
	CommandBufferStatusCommitted   CommandBufferStatus = 2 // The command buffer is committed for execution.
	CommandBufferStatusScheduled   CommandBufferStatus = 3 // The command buffer is scheduled.
	CommandBufferStatusCompleted   CommandBufferStatus = 4 // The command buffer completed execution successfully.
	CommandBufferStatusError       CommandBufferStatus = 5 // Execution of the command buffer was aborted due to an error during execution.
)

// Resource represents a memory allocation for storing specialized data
// that is accessible to the GPU.
//
// Reference: https://developer.apple.com/documentation/metal/mtlresource?language=objc.
type Resource interface {
	// resource returns the underlying id<MTLResource> pointer.
	resource() unsafe.Pointer
}

// RenderPipelineDescriptor configures new RenderPipelineState objects.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpipelinedescriptor?language=objc.
// VertexFormat is the format of a vertex attribute.
//
// Reference: https://developer.apple.com/documentation/metal/mtlvertexformat.
type VertexFormat uint

const (
	VertexFormatFloat  VertexFormat = 28
	VertexFormatFloat2 VertexFormat = 29
	VertexFormatFloat3 VertexFormat = 30
	VertexFormatFloat4 VertexFormat = 31
)

// VertexAttributeDescriptor describes one vertex attribute.
//
// Reference: https://developer.apple.com/documentation/metal/mtlvertexattributedescriptor.
type VertexAttributeDescriptor struct {
	Format      VertexFormat
	Offset      int
	BufferIndex int
}

// VertexBufferLayoutDescriptor describes how a vertex buffer is stepped through, per vertex.
//
// Reference: https://developer.apple.com/documentation/metal/mtlvertexbufferlayoutdescriptor.
type VertexBufferLayoutDescriptor struct {
	Stride int
}

// VertexDescriptor describes the vertex inputs of a render pipeline. Attributes[i] is attribute
// i and Layouts[i] is the layout of buffer i.
//
// Reference: https://developer.apple.com/documentation/metal/mtlvertexdescriptor.
type VertexDescriptor struct {
	Attributes []VertexAttributeDescriptor
	Layouts    []VertexBufferLayoutDescriptor
}

type RenderPipelineDescriptor struct {
	// VertexFunction is a programmable function that processes individual vertices in a rendering pass.
	VertexFunction Function

	// VertexDescriptor describes the vertex inputs, or nil when the vertex function reads them itself.
	VertexDescriptor *VertexDescriptor

	// FragmentFunction is a programmable function that processes individual fragments in a rendering pass.
	FragmentFunction Function

	// ColorAttachments is an array of attachments that store color data.
	ColorAttachments [1]RenderPipelineColorAttachmentDescriptor

	// DepthAttachmentPixelFormat is the pixel format of the attachment that stores depth data.
	DepthAttachmentPixelFormat PixelFormat

	// StencilAttachmentPixelFormat is the pixel format of the attachment that stores stencil data.
	StencilAttachmentPixelFormat PixelFormat
}

// RenderPipelineColorAttachmentDescriptor describes a color render target that specifies
// the color configuration and color operations associated with a render pipeline.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpipelinecolorattachmentdescriptor?language=objc.
type RenderPipelineColorAttachmentDescriptor struct {
	// PixelFormat is the pixel format of the color attachment's texture.
	PixelFormat PixelFormat

	BlendingEnabled bool

	DestinationAlphaBlendFactor BlendFactor
	DestinationRGBBlendFactor   BlendFactor
	SourceAlphaBlendFactor      BlendFactor
	SourceRGBBlendFactor        BlendFactor
	AlphaBlendOperation         BlendOperation
	RGBBlendOperation           BlendOperation

	WriteMask ColorWriteMask
}

// RenderPassDescriptor describes a group of render targets that serve as
// the output destination for pixels generated by a render pass.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpassdescriptor?language=objc.
type RenderPassDescriptor struct {
	// ColorAttachments is array of state information for attachments that store color data.
	ColorAttachments [1]RenderPassColorAttachmentDescriptor

	// DepthAttachment is state information for an attachment that stores depth data.
	DepthAttachment RenderPassDepthAttachment

	// StencilAttachment is state information for an attachment that stores stencil data.
	StencilAttachment RenderPassStencilAttachment
}

// RenderPassColorAttachmentDescriptor describes a color render target that serves
// as the output destination for color pixels generated by a render pass.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpasscolorattachmentdescriptor?language=objc.
type RenderPassColorAttachmentDescriptor struct {
	RenderPassAttachmentDescriptor
	ClearColor ClearColor
}

// RenderPassDepthAttachment describes a depth render target that serves as the output
// destination for depth pixels generated by a render pass.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpassdepthattachmentdescriptor?language=objc.
type RenderPassDepthAttachment struct {
	RenderPassAttachmentDescriptor
	ClearDepth float64
}

// RenderPassStencilAttachment describes a stencil render target that serves as the output
// destination for stencil pixels generated by a render pass.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpassstencilattachmentdescriptor?language=objc.
type RenderPassStencilAttachment struct {
	RenderPassAttachmentDescriptor
}

// RenderPassAttachmentDescriptor describes a render target that serves
// as the output destination for pixels generated by a render pass.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpassattachmentdescriptor?language=objc.
type RenderPassAttachmentDescriptor struct {
	LoadAction  LoadAction
	StoreAction StoreAction
	Texture     Texture
}

// ClearColor is an RGBA value used for a color pixel.
//
// Reference: https://developer.apple.com/documentation/metal/mtlclearcolor?language=objc.
type ClearColor struct {
	_                       structs.HostLayout
	Red, Green, Blue, Alpha float64
}

// TextureDescriptor configures new Texture objects.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexturedescriptor?language=objc.
type TextureDescriptor struct {
	TextureType TextureType
	PixelFormat PixelFormat
	Width       int
	Height      int
	StorageMode StorageMode
	Usage       TextureUsage
}

// TextureSwizzle selects the source of a channel when a texture is sampled or read.
//
// Reference: https://developer.apple.com/documentation/metal/mtltextureswizzle?language=objc.
type TextureSwizzle uint8

const (
	TextureSwizzleZero  TextureSwizzle = 0
	TextureSwizzleOne   TextureSwizzle = 1
	TextureSwizzleRed   TextureSwizzle = 2
	TextureSwizzleGreen TextureSwizzle = 3
	TextureSwizzleBlue  TextureSwizzle = 4
	TextureSwizzleAlpha TextureSwizzle = 5
)

// TextureSwizzleChannels is the channel mapping of a texture: where each of its sampled red, green,
// blue and alpha come from. It is applied to sampling and reading in shaders, not to rendering into
// the texture or to blits. A texture that is a render target cannot have one: a swizzled view of it
// can (see Texture.NewTextureViewWithSwizzle).
//
// Reference: https://developer.apple.com/documentation/metal/mtltextureswizzlechannels?language=objc.
type TextureSwizzleChannels struct {
	Red, Green, Blue, Alpha TextureSwizzle
}

// packed returns the channels as the four bytes of MTLTextureSwizzleChannels, which both arm64 and
// amd64 pass by value in one integer register.
func (c TextureSwizzleChannels) packed() uintptr {
	return uintptr(c.Red) | uintptr(c.Green)<<8 | uintptr(c.Blue)<<16 | uintptr(c.Alpha)<<24
}

// TextureSwizzleAvailable reports whether textures can be swizzled, as texture descriptors and
// texture views: macOS 10.15+ and iOS 13+.
func TextureSwizzleAvailable() bool {
	textureDescriptor := objc.ID(class_MTLTextureDescriptor).Send(sel_new)
	defer textureDescriptor.Send(sel_release)
	return textureDescriptor.Send(sel_respondsToSelector, sel_setSwizzle) != 0
}

// Device is abstract representation of the GPU that
// serves as the primary interface for a Metal app.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice?language=objc.
type Device struct {
	device objc.ID

	// Headless indicates whether a device is configured as headless.
	Headless bool

	// LowPower indicates whether a device is low-power.
	LowPower bool

	// HasUnifiedMemory indicates whether the GPU shares system memory with the CPU
	// (Apple Silicon / integrated unified memory).
	HasUnifiedMemory bool

	// Name is the name of the device.
	Name string
}

var (
	class_MTLRenderPipelineDescriptor = objc.GetClass("MTLRenderPipelineDescriptor")
	class_MTLVertexDescriptor         = objc.GetClass("MTLVertexDescriptor")
	class_MTLTextureDescriptor        = objc.GetClass("MTLTextureDescriptor")
	class_MTLDepthStencilDescriptor   = objc.GetClass("MTLDepthStencilDescriptor")
	class_MTLRenderPassDescriptor     = objc.GetClass("MTLRenderPassDescriptor")
)

var (
	sel_length                                                                                                                        = objc.RegisterName("length")
	sel_isHeadless                                                                                                                    = objc.RegisterName("isHeadless")
	sel_isLowPower                                                                                                                    = objc.RegisterName("isLowPower")
	sel_hasUnifiedMemory                                                                                                              = objc.RegisterName("hasUnifiedMemory")
	sel_name                                                                                                                          = objc.RegisterName("name")
	sel_supportsFamily                                                                                                                = objc.RegisterName("supportsFamily:")
	sel_supportsFeatureSet                                                                                                            = objc.RegisterName("supportsFeatureSet:")
	sel_newCommandQueue                                                                                                               = objc.RegisterName("newCommandQueue")
	sel_newCommandQueueWithMaxCommandBufferCount                                                                                      = objc.RegisterName("newCommandQueueWithMaxCommandBufferCount:")
	sel_newLibraryWithSource_options_error                                                                                            = objc.RegisterName("newLibraryWithSource:options:error:")
	sel_release                                                                                                                       = objc.RegisterName("release")
	sel_retain                                                                                                                        = objc.RegisterName("retain")
	sel_new                                                                                                                           = objc.RegisterName("new")
	sel_localizedDescription                                                                                                          = objc.RegisterName("localizedDescription")
	sel_setVertexFunction                                                                                                             = objc.RegisterName("setVertexFunction:")
	sel_setFragmentFunction                                                                                                           = objc.RegisterName("setFragmentFunction:")
	sel_setVertexDescriptor                                                                                                           = objc.RegisterName("setVertexDescriptor:")
	sel_vertexDescriptor                                                                                                              = objc.RegisterName("vertexDescriptor")
	sel_attributes                                                                                                                    = objc.RegisterName("attributes")
	sel_layouts                                                                                                                       = objc.RegisterName("layouts")
	sel_setFormat                                                                                                                     = objc.RegisterName("setFormat:")
	sel_setOffset                                                                                                                     = objc.RegisterName("setOffset:")
	sel_setBufferIndex                                                                                                                = objc.RegisterName("setBufferIndex:")
	sel_setStride                                                                                                                     = objc.RegisterName("setStride:")
	sel_colorAttachments                                                                                                              = objc.RegisterName("colorAttachments")
	sel_objectAtIndexedSubscript                                                                                                      = objc.RegisterName("objectAtIndexedSubscript:")
	sel_setPixelFormat                                                                                                                = objc.RegisterName("setPixelFormat:")
	sel_setBlendingEnabled                                                                                                            = objc.RegisterName("setBlendingEnabled:")
	sel_setDestinationAlphaBlendFactor                                                                                                = objc.RegisterName("setDestinationAlphaBlendFactor:")
	sel_setDestinationRGBBlendFactor                                                                                                  = objc.RegisterName("setDestinationRGBBlendFactor:")
	sel_setSourceAlphaBlendFactor                                                                                                     = objc.RegisterName("setSourceAlphaBlendFactor:")
	sel_setSourceRGBBlendFactor                                                                                                       = objc.RegisterName("setSourceRGBBlendFactor:")
	sel_setAlphaBlendOperation                                                                                                        = objc.RegisterName("setAlphaBlendOperation:")
	sel_setRgbBlendOperation                                                                                                          = objc.RegisterName("setRgbBlendOperation:")
	sel_setWriteMask                                                                                                                  = objc.RegisterName("setWriteMask:")
	sel_setDepthAttachmentPixelFormat                                                                                                 = objc.RegisterName("setDepthAttachmentPixelFormat:")
	sel_setStencilAttachmentPixelFormat                                                                                               = objc.RegisterName("setStencilAttachmentPixelFormat:")
	sel_newRenderPipelineStateWithDescriptor_error                                                                                    = objc.RegisterName("newRenderPipelineStateWithDescriptor:error:")
	sel_newBufferWithBytes_length_options                                                                                             = objc.RegisterName("newBufferWithBytes:length:options:")
	sel_newBufferWithLength_options                                                                                                   = objc.RegisterName("newBufferWithLength:options:")
	sel_setTextureType                                                                                                                = objc.RegisterName("setTextureType:")
	sel_didModifyRange                                                                                                                = objc.RegisterName("didModifyRange:")
	sel_setWidth                                                                                                                      = objc.RegisterName("setWidth:")
	sel_setHeight                                                                                                                     = objc.RegisterName("setHeight:")
	sel_width                                                                                                                         = objc.RegisterName("width")
	sel_height                                                                                                                        = objc.RegisterName("height")
	sel_contents                                                                                                                      = objc.RegisterName("contents")
	sel_setStorageMode                                                                                                                = objc.RegisterName("setStorageMode:")
	sel_newTextureViewWithPixelFormat_textureType_levels_slices_swizzle                                                               = objc.RegisterName("newTextureViewWithPixelFormat:textureType:levels:slices:swizzle:")
	sel_setSwizzle                                                                                                                    = objc.RegisterName("setSwizzle:")
	sel_setUsage                                                                                                                      = objc.RegisterName("setUsage:")
	sel_newTextureWithDescriptor                                                                                                      = objc.RegisterName("newTextureWithDescriptor:")
	sel_newTextureWithDescriptor_iosurface_plane                                                                                      = objc.RegisterName("newTextureWithDescriptor:iosurface:plane:")
	sel_commandBuffer                                                                                                                 = objc.RegisterName("commandBuffer")
	sel_status                                                                                                                        = objc.RegisterName("status")
	sel_error                                                                                                                         = objc.RegisterName("error")
	sel_presentDrawable                                                                                                               = objc.RegisterName("presentDrawable:")
	sel_commit                                                                                                                        = objc.RegisterName("commit")
	sel_waitUntilCompleted                                                                                                            = objc.RegisterName("waitUntilCompleted")
	sel_waitUntilScheduled                                                                                                            = objc.RegisterName("waitUntilScheduled")
	sel_renderCommandEncoderWithDescriptor                                                                                            = objc.RegisterName("renderCommandEncoderWithDescriptor:")
	sel_depthAttachment                                                                                                               = objc.RegisterName("depthAttachment")
	sel_setClearDepth                                                                                                                 = objc.RegisterName("setClearDepth:")
	sel_stencilAttachment                                                                                                             = objc.RegisterName("stencilAttachment")
	sel_setClearStencil                                                                                                               = objc.RegisterName("setClearStencil:")
	sel_setLoadAction                                                                                                                 = objc.RegisterName("setLoadAction:")
	sel_setStoreAction                                                                                                                = objc.RegisterName("setStoreAction:")
	sel_setTexture                                                                                                                    = objc.RegisterName("setTexture:")
	sel_setClearColor                                                                                                                 = objc.RegisterName("setClearColor:")
	sel_blitCommandEncoder                                                                                                            = objc.RegisterName("blitCommandEncoder")
	sel_endEncoding                                                                                                                   = objc.RegisterName("endEncoding")
	sel_setRenderPipelineState                                                                                                        = objc.RegisterName("setRenderPipelineState:")
	sel_setViewport                                                                                                                   = objc.RegisterName("setViewport:")
	sel_setScissorRect                                                                                                                = objc.RegisterName("setScissorRect:")
	sel_setVertexBuffer_offset_atIndex                                                                                                = objc.RegisterName("setVertexBuffer:offset:atIndex:")
	sel_setVertexBytes_length_atIndex                                                                                                 = objc.RegisterName("setVertexBytes:length:atIndex:")
	sel_setFragmentBytes_length_atIndex                                                                                               = objc.RegisterName("setFragmentBytes:length:atIndex:")
	sel_setFragmentTexture_atIndex                                                                                                    = objc.RegisterName("setFragmentTexture:atIndex:")
	sel_setBlendColorRed_green_blue_alpha                                                                                             = objc.RegisterName("setBlendColorRed:green:blue:alpha:")
	sel_setDepthStencilState                                                                                                          = objc.RegisterName("setDepthStencilState:")
	sel_setCullMode                                                                                                                   = objc.RegisterName("setCullMode:")
	sel_setFrontFacingWinding                                                                                                         = objc.RegisterName("setFrontFacingWinding:")
	sel_drawPrimitives_vertexStart_vertexCount                                                                                        = objc.RegisterName("drawPrimitives:vertexStart:vertexCount:")
	sel_drawIndexedPrimitives_indexCount_indexType_indexBuffer_indexBufferOffset                                                      = objc.RegisterName("drawIndexedPrimitives:indexCount:indexType:indexBuffer:indexBufferOffset:")
	sel_synchronizeResource                                                                                                           = objc.RegisterName("synchronizeResource:")
	sel_synchronizeTexture_slice_level                                                                                                = objc.RegisterName("synchronizeTexture:slice:level:")
	sel_copyFromTexture_sourceSlice_sourceLevel_sourceOrigin_sourceSize_toTexture_destinationSlice_destinationLevel_destinationOrigin = objc.RegisterName("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:")
	sel_newFunctionWithName                                                                                                           = objc.RegisterName("newFunctionWithName:")
	sel_setDepthCompareFunction                                                                                                       = objc.RegisterName("setDepthCompareFunction:")
	sel_setDepthWriteEnabled                                                                                                          = objc.RegisterName("setDepthWriteEnabled:")
	sel_backFaceStencil                                                                                                               = objc.RegisterName("backFaceStencil")
	sel_frontFaceStencil                                                                                                              = objc.RegisterName("frontFaceStencil")
	sel_setStencilFailureOperation                                                                                                    = objc.RegisterName("setStencilFailureOperation:")
	sel_setDepthFailureOperation                                                                                                      = objc.RegisterName("setDepthFailureOperation:")
	sel_setDepthStencilPassOperation                                                                                                  = objc.RegisterName("setDepthStencilPassOperation:")
	sel_setStencilCompareFunction                                                                                                     = objc.RegisterName("setStencilCompareFunction:")
	sel_newDepthStencilStateWithDescriptor                                                                                            = objc.RegisterName("newDepthStencilStateWithDescriptor:")
	sel_replaceRegion_mipmapLevel_withBytes_bytesPerRow                                                                               = objc.RegisterName("replaceRegion:mipmapLevel:withBytes:bytesPerRow:")
	sel_getBytes_bytesPerRow_fromRegion_mipmapLevel                                                                                   = objc.RegisterName("getBytes:bytesPerRow:fromRegion:mipmapLevel:")
	sel_respondsToSelector                                                                                                            = objc.RegisterName("respondsToSelector:")
)

// CreateSystemDefaultDevice returns the preferred system default Metal device.
//
// Reference: https://developer.apple.com/documentation/metal/1433401-mtlcreatesystemdefaultdevice?language=objc.
func CreateSystemDefaultDevice() (Device, error) {
	metal, err := purego.Dlopen("/System/Library/Frameworks/Metal.framework/Metal", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return Device{}, err
	}

	mtlCreateSystemDefaultDevice, err := purego.Dlsym(metal, "MTLCreateSystemDefaultDevice")
	if err != nil {
		return Device{}, err
	}

	d, _, _ := purego.SyscallN(mtlCreateSystemDefaultDevice)
	if d == 0 {
		return Device{}, fmt.Errorf("mtl: MTLCreateSystemDefaultDevice returned 0")
	}
	var (
		headless         bool
		lowPower         bool
		hasUnifiedMemory bool
		name             string
	)
	if runtime.GOOS == "ios" {
		hasUnifiedMemory = true
	} else {
		headless = uint8(objc.ID(d).Send(sel_isHeadless)) != 0
		lowPower = uint8(objc.ID(d).Send(sel_isLowPower)) != 0
		if objc.ID(d).Send(sel_respondsToSelector, sel_hasUnifiedMemory) != 0 {
			hasUnifiedMemory = uint8(objc.ID(d).Send(sel_hasUnifiedMemory)) != 0
		}
	}
	name = cocoa.NSString{ID: objc.ID(d).Send(sel_name)}.String()

	return Device{
		device:           objc.ID(d),
		Headless:         headless,
		LowPower:         lowPower,
		HasUnifiedMemory: hasUnifiedMemory,
		Name:             name,
	}, nil
}

// Device returns the underlying id<MTLDevice> pointer.
func (d Device) Device() unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&d.device)) }

// RespondsToSelector returns a Boolean value that indicates whether the receiver implements or inherits a method that can respond to a specified message.
//
// Reference: https://developer.apple.com/documentation/objectivec/1418956-nsobject/1418583-respondstoselector?language=objc.
func (d Device) RespondsToSelector(sel objc.SEL) bool {
	return d.device.Send(sel_respondsToSelector, sel) != 0
}

// SupportsFamily returns a Boolean value that indicates whether the GPU device supports the feature set of a specific GPU family.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/3143473-supportsfamily?language=objc.
func (d Device) SupportsFamily(gpuFamily GPUFamily) bool {
	return d.device.Send(sel_supportsFamily, uintptr(gpuFamily)) != 0
}

// SupportsFeatureSet reports whether device d supports feature set fs.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433418-supportsfeatureset?language=objc.
func (d Device) SupportsFeatureSet(fs FeatureSet) bool {
	return d.device.Send(sel_supportsFeatureSet, uintptr(fs)) != 0
}

// NewCommandQueue creates a queue you use to submit rendering and computation commands to a GPU.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433388-newcommandqueue?language=objc.
func (d Device) NewCommandQueue() CommandQueue {
	return CommandQueue{d.device.Send(sel_newCommandQueue)}
}

// NewCommandQueueWithMaxCommandBufferCount creates a command queue with an explicit upper bound
// on the number of uncompleted command buffers it can hold.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433384-newcommandqueuewithmaxcommandbuf?language=objc.
func (d Device) NewCommandQueueWithMaxCommandBufferCount(maxCommandBufferCount int) CommandQueue {
	return CommandQueue{d.device.Send(sel_newCommandQueueWithMaxCommandBufferCount, uintptr(maxCommandBufferCount))}
}

// NewLibraryWithSource synchronously creates a Metal library instance by compiling the functions in a source string.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433431-newlibrarywithsource?language=objc.
func (d Device) NewLibraryWithSource(source string, opt CompileOptions) (Library, error) {
	s := cocoa.NSString_alloc().InitWithUTF8String(source)
	defer s.ID.Send(sel_release)

	var err cocoa.NSError
	l := d.device.Send(
		sel_newLibraryWithSource_options_error,
		s.ID,
		0,
		unsafe.Pointer(&err),
	)
	if l == 0 {
		return Library{}, errors.New(cocoa.NSString{ID: err.Send(sel_localizedDescription)}.String())
	}

	return Library{l}, nil
}

// NewRenderPipelineStateWithDescriptor synchronously creates a render pipeline state.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433369-newrenderpipelinestatewithdescri?language=objc.
func (d Device) NewRenderPipelineStateWithDescriptor(rpd RenderPipelineDescriptor) (RenderPipelineState, error) {
	renderPipelineDescriptor := objc.ID(class_MTLRenderPipelineDescriptor).Send(sel_new)
	renderPipelineDescriptor.Send(sel_setVertexFunction, rpd.VertexFunction.function)
	renderPipelineDescriptor.Send(sel_setFragmentFunction, rpd.FragmentFunction.function)
	colorAttachments0 := renderPipelineDescriptor.Send(sel_colorAttachments).Send(sel_objectAtIndexedSubscript, 0)
	colorAttachments0.Send(sel_setPixelFormat, uintptr(rpd.ColorAttachments[0].PixelFormat))
	colorAttachments0.Send(sel_setBlendingEnabled, rpd.ColorAttachments[0].BlendingEnabled)
	colorAttachments0.Send(sel_setDestinationAlphaBlendFactor, uintptr(rpd.ColorAttachments[0].DestinationAlphaBlendFactor))
	colorAttachments0.Send(sel_setDestinationRGBBlendFactor, uintptr(rpd.ColorAttachments[0].DestinationRGBBlendFactor))
	colorAttachments0.Send(sel_setSourceAlphaBlendFactor, uintptr(rpd.ColorAttachments[0].SourceAlphaBlendFactor))
	colorAttachments0.Send(sel_setSourceRGBBlendFactor, uintptr(rpd.ColorAttachments[0].SourceRGBBlendFactor))
	colorAttachments0.Send(sel_setAlphaBlendOperation, uintptr(rpd.ColorAttachments[0].AlphaBlendOperation))
	colorAttachments0.Send(sel_setRgbBlendOperation, uintptr(rpd.ColorAttachments[0].RGBBlendOperation))
	colorAttachments0.Send(sel_setWriteMask, uintptr(rpd.ColorAttachments[0].WriteMask))
	if rpd.DepthAttachmentPixelFormat != 0 {
		renderPipelineDescriptor.Send(sel_setDepthAttachmentPixelFormat, uintptr(rpd.DepthAttachmentPixelFormat))
	}
	renderPipelineDescriptor.Send(sel_setStencilAttachmentPixelFormat, uintptr(rpd.StencilAttachmentPixelFormat))
	if vd := rpd.VertexDescriptor; vd != nil {
		vertexDescriptor := objc.ID(class_MTLVertexDescriptor).Send(sel_vertexDescriptor)
		attributes := vertexDescriptor.Send(sel_attributes)
		for i, a := range vd.Attributes {
			attribute := attributes.Send(sel_objectAtIndexedSubscript, i)
			attribute.Send(sel_setFormat, uintptr(a.Format))
			attribute.Send(sel_setOffset, uintptr(a.Offset))
			attribute.Send(sel_setBufferIndex, uintptr(a.BufferIndex))
		}
		layouts := vertexDescriptor.Send(sel_layouts)
		for i, l := range vd.Layouts {
			layout := layouts.Send(sel_objectAtIndexedSubscript, i)
			layout.Send(sel_setStride, uintptr(l.Stride))
		}
		renderPipelineDescriptor.Send(sel_setVertexDescriptor, vertexDescriptor)
	}
	var err cocoa.NSError
	renderPipelineState := d.device.Send(sel_newRenderPipelineStateWithDescriptor_error,
		renderPipelineDescriptor,
		unsafe.Pointer(&err),
	)
	renderPipelineDescriptor.Send(sel_release)
	if renderPipelineState == 0 {
		return RenderPipelineState{}, errors.New(cocoa.NSString{ID: err.Send(sel_localizedDescription)}.String())
	}

	return RenderPipelineState{renderPipelineState}, nil
}

func isManagedOptions(opt ResourceOptions) bool {
	return runtime.GOOS != "ios" && (opt>>resourceStorageModeShift)&0xf == ResourceOptions(StorageModeManaged)
}

func newBuffer(id objc.ID, opt ResourceOptions) Buffer {
	if id == 0 {
		return Buffer{}
	}
	mode := StorageMode((opt >> resourceStorageModeShift) & 0xf)
	var contents uintptr
	if mode != StorageModePrivate && mode != StorageModeMemoryless {
		contents = cocoa.MsgSend0(id, sel_contents)
	}
	return Buffer{
		buffer:   id,
		length:   cocoa.MsgSend0(id, sel_length),
		contents: contents,
		managed:  isManagedOptions(opt),
	}
}

// NewBufferWithBytes allocates a new buffer of a given length and initializes its contents by copying existing data into it.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433429-newbufferwithbytes?language=objc.
func (d Device) NewBufferWithBytes(bytes unsafe.Pointer, length uintptr, opt ResourceOptions) Buffer {
	id := d.device.Send(sel_newBufferWithBytes_length_options, bytes, length, uintptr(opt))
	return newBuffer(id, opt)
}

// NewBufferWithLength allocates a new zero-filled buffer of a given length.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433375-newbufferwithlength?language=objc.
func (d Device) NewBufferWithLength(length uintptr, opt ResourceOptions) Buffer {
	id := d.device.Send(sel_newBufferWithLength_options, length, uintptr(opt))
	return newBuffer(id, opt)
}

// NewTextureWithDescriptor creates a new texture instance.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433425-newtexturewithdescriptor?language=objc.
func (d Device) NewTextureWithDescriptor(td TextureDescriptor) Texture {
	textureDescriptor := objc.ID(class_MTLTextureDescriptor).Send(sel_new)
	textureDescriptor.Send(sel_setTextureType, uintptr(td.TextureType))
	textureDescriptor.Send(sel_setPixelFormat, uintptr(td.PixelFormat))
	textureDescriptor.Send(sel_setWidth, uintptr(td.Width))
	textureDescriptor.Send(sel_setHeight, uintptr(td.Height))
	textureDescriptor.Send(sel_setStorageMode, uintptr(td.StorageMode))
	textureDescriptor.Send(sel_setUsage, uintptr(td.Usage))
	texture := d.device.Send(sel_newTextureWithDescriptor, textureDescriptor)
	textureDescriptor.Send(sel_release)
	return Texture{
		texture: texture,
	}
}

// NewTextureWithIOSurface creates a texture whose storage is plane of the IOSurface surface,
// which another process, the window server, can show.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/newtexture(descriptor:iosurface:plane:)?language=objc.
func (d Device) NewTextureWithIOSurface(td TextureDescriptor, surface uintptr, plane int) Texture {
	textureDescriptor := objc.ID(class_MTLTextureDescriptor).Send(sel_new)
	textureDescriptor.Send(sel_setTextureType, uintptr(td.TextureType))
	textureDescriptor.Send(sel_setPixelFormat, uintptr(td.PixelFormat))
	textureDescriptor.Send(sel_setWidth, uintptr(td.Width))
	textureDescriptor.Send(sel_setHeight, uintptr(td.Height))
	textureDescriptor.Send(sel_setStorageMode, uintptr(td.StorageMode))
	textureDescriptor.Send(sel_setUsage, uintptr(td.Usage))
	texture := d.device.Send(sel_newTextureWithDescriptor_iosurface_plane, textureDescriptor, surface, uintptr(plane))
	textureDescriptor.Send(sel_release)
	return Texture{
		texture: texture,
	}
}

// NewDepthStencilStateWithDescriptor creates a depth-stencil state instance.
//
// Reference: https://developer.apple.com/documentation/metal/mtldevice/1433412-newdepthstencilstatewithdescript?language=objc.
func (d Device) NewDepthStencilStateWithDescriptor(dsd DepthStencilDescriptor) DepthStencilState {
	depthStencilDescriptor := objc.ID(class_MTLDepthStencilDescriptor).Send(sel_new)
	depthStencilDescriptor.Send(sel_setDepthCompareFunction, uintptr(dsd.DepthCompareFunction))
	depthStencilDescriptor.Send(sel_setDepthWriteEnabled, dsd.DepthWriteEnabled)
	if dsd.BackFaceStencil != (StencilDescriptor{}) {
		backFaceStencil := depthStencilDescriptor.Send(sel_backFaceStencil)
		backFaceStencil.Send(sel_setStencilFailureOperation, uintptr(dsd.BackFaceStencil.StencilFailureOperation))
		backFaceStencil.Send(sel_setDepthFailureOperation, uintptr(dsd.BackFaceStencil.DepthFailureOperation))
		backFaceStencil.Send(sel_setDepthStencilPassOperation, uintptr(dsd.BackFaceStencil.DepthStencilPassOperation))
		backFaceStencil.Send(sel_setStencilCompareFunction, uintptr(dsd.BackFaceStencil.StencilCompareFunction))
	}
	if dsd.FrontFaceStencil != (StencilDescriptor{}) {
		frontFaceStencil := depthStencilDescriptor.Send(sel_frontFaceStencil)
		frontFaceStencil.Send(sel_setStencilFailureOperation, uintptr(dsd.FrontFaceStencil.StencilFailureOperation))
		frontFaceStencil.Send(sel_setDepthFailureOperation, uintptr(dsd.FrontFaceStencil.DepthFailureOperation))
		frontFaceStencil.Send(sel_setDepthStencilPassOperation, uintptr(dsd.FrontFaceStencil.DepthStencilPassOperation))
		frontFaceStencil.Send(sel_setStencilCompareFunction, uintptr(dsd.FrontFaceStencil.StencilCompareFunction))
	}
	depthStencilState := d.device.Send(sel_newDepthStencilStateWithDescriptor, depthStencilDescriptor)
	depthStencilDescriptor.Send(sel_release)
	return DepthStencilState{
		depthStencilState: depthStencilState,
	}
}

// CompileOptions specifies optional compilation settings for
// the graphics or compute functions within a library.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcompileoptions?language=objc.
type CompileOptions struct {
	// TODO.
}

// Drawable is a displayable resource that can be rendered or written to.
//
// Reference: https://developer.apple.com/documentation/metal/mtldrawable?language=objc.
type Drawable interface {
	// Drawable returns the underlying id<MTLDrawable> pointer.
	Drawable() unsafe.Pointer
}

// CommandQueue is a queue that organizes the order
// in which command buffers are executed by the GPU.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandqueue?language=objc.
type CommandQueue struct {
	commandQueue objc.ID
}

func (cq CommandQueue) Release() {
	cq.commandQueue.Send(sel_release)
}

// CommandBuffer returns a command buffer from the command queue that maintains strong references to resources.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandqueue/1508686-commandbuffer?language=objc.
func (cq CommandQueue) CommandBuffer() CommandBuffer {
	return CommandBuffer{objc.ID(cocoa.MsgSend0(cq.commandQueue, sel_commandBuffer))}
}

// CommandBuffer is a container that stores encoded commands
// that are committed to and executed by the GPU.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer?language=objc.
type CommandBuffer struct {
	commandBuffer objc.ID
}

func (cb CommandBuffer) Retain() {
	cocoa.MsgSend0(cb.commandBuffer, sel_retain)
}

func (cb CommandBuffer) Release() {
	cocoa.MsgSend0(cb.commandBuffer, sel_release)
}

// Status returns the current stage in the lifetime of the command buffer.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443048-status?language=objc.
func (cb CommandBuffer) Status() CommandBufferStatus {
	return CommandBufferStatus(cocoa.MsgSend0(cb.commandBuffer, sel_status))
}

// Error returns the error that caused the command buffer to abort execution, or nil if none.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443001-error?language=objc.
func (cb CommandBuffer) Error() error {
	if cb.commandBuffer == 0 {
		return nil
	}
	errID := objc.ID(cocoa.MsgSend0(cb.commandBuffer, sel_error))
	if errID == 0 {
		return nil
	}
	return errors.New(cocoa.NSString{ID: errID.Send(sel_localizedDescription)}.String())
}

// PresentDrawable registers a drawable presentation to occur as soon as possible.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443029-presentdrawable?language=objc.
func (cb CommandBuffer) PresentDrawable(d Drawable) {
	cocoa.MsgSend1(cb.commandBuffer, sel_presentDrawable, uintptr(d.Drawable()))
}

// Commit commits this command buffer for execution as soon as possible.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443003-commit?language=objc.
func (cb CommandBuffer) Commit() {
	cocoa.MsgSend0(cb.commandBuffer, sel_commit)
}

// WaitUntilCompleted waits for the execution of this command buffer to complete.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443039-waituntilcompleted?language=objc.
func (cb CommandBuffer) WaitUntilCompleted() {
	cocoa.MsgSend0(cb.commandBuffer, sel_waitUntilCompleted)
}

// WaitUntilScheduled blocks execution of the current thread until the command buffer is scheduled.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443036-waituntilscheduled?language=objc.
func (cb CommandBuffer) WaitUntilScheduled() {
	cocoa.MsgSend0(cb.commandBuffer, sel_waitUntilScheduled)
}

// ReusableRenderPassDescriptor caches an MTLRenderPassDescriptor and its attachment
// descriptors on a single thread so creating render command encoders avoids allocating
// a new Objective-C descriptor per pass.
type ReusableRenderPassDescriptor struct {
	descriptor        objc.ID
	colorAttachment0  objc.ID
	depthAttachment   objc.ID
	stencilAttachment objc.ID

	clearColorSet  bool
	lastClearColor ClearColor
	clearDepthSet  bool
	lastClearDepth float64
}

// NewReusableRenderPassDescriptor allocates a reusable MTLRenderPassDescriptor.
// Call Release when it is no longer needed.
func NewReusableRenderPassDescriptor() ReusableRenderPassDescriptor {
	desc := objc.ID(cocoa.MsgSend0(objc.ID(class_MTLRenderPassDescriptor), sel_new))
	if desc == 0 {
		return ReusableRenderPassDescriptor{}
	}
	colorAttachments := objc.ID(cocoa.MsgSend0(desc, sel_colorAttachments))
	color0 := objc.ID(cocoa.MsgSend1(colorAttachments, sel_objectAtIndexedSubscript, 0))
	depth := objc.ID(cocoa.MsgSend0(desc, sel_depthAttachment))
	stencil := objc.ID(cocoa.MsgSend0(desc, sel_stencilAttachment))
	return ReusableRenderPassDescriptor{
		descriptor:        desc,
		colorAttachment0:  color0,
		depthAttachment:   depth,
		stencilAttachment: stencil,
	}
}

// IsZero reports whether r has not been allocated or has been released.
func (r *ReusableRenderPassDescriptor) IsZero() bool {
	return r == nil || r.descriptor == 0
}

// Release clears all attachment texture references and releases the underlying descriptor.
func (r *ReusableRenderPassDescriptor) Release() {
	if r == nil || r.descriptor == 0 {
		return
	}
	cocoa.MsgSend1(r.colorAttachment0, sel_setTexture, 0)
	cocoa.MsgSend1(r.depthAttachment, sel_setTexture, 0)
	cocoa.MsgSend1(r.stencilAttachment, sel_setTexture, 0)
	cocoa.MsgSend0(r.descriptor, sel_release)
	*r = ReusableRenderPassDescriptor{}
}

// RenderCommandEncoderWithReusableDescriptor creates a render command encoder by populating
// all color, depth, and stencil attachment fields on reusable, then immediately clearing all
// attachment texture references so reusable never retains textures past encoder creation.
func (cb CommandBuffer) RenderCommandEncoderWithReusableDescriptor(reusable *ReusableRenderPassDescriptor, rpd RenderPassDescriptor) RenderCommandEncoder {
	if reusable.IsZero() {
		return cb.RenderCommandEncoderWithDescriptor(rpd)
	}
	send1 := func(id objc.ID, sel objc.SEL, a uintptr) { cocoa.MsgSend1(id, sel, a) }

	// Color attachment 0.
	send1(reusable.colorAttachment0, sel_setLoadAction, uintptr(rpd.ColorAttachments[0].LoadAction))
	send1(reusable.colorAttachment0, sel_setStoreAction, uintptr(rpd.ColorAttachments[0].StoreAction))
	send1(reusable.colorAttachment0, sel_setTexture, uintptr(rpd.ColorAttachments[0].Texture.texture))
	if !reusable.clearColorSet || reusable.lastClearColor != rpd.ColorAttachments[0].ClearColor {
		reusable.colorAttachment0.Send(sel_setClearColor, rpd.ColorAttachments[0].ClearColor)
		reusable.lastClearColor = rpd.ColorAttachments[0].ClearColor
		reusable.clearColorSet = true
	}

	// Depth attachment: always overwrite load/store/texture/clear to avoid inheriting stale state.
	send1(reusable.depthAttachment, sel_setLoadAction, uintptr(rpd.DepthAttachment.LoadAction))
	send1(reusable.depthAttachment, sel_setStoreAction, uintptr(rpd.DepthAttachment.StoreAction))
	send1(reusable.depthAttachment, sel_setTexture, uintptr(rpd.DepthAttachment.Texture.texture))
	if !reusable.clearDepthSet || reusable.lastClearDepth != rpd.DepthAttachment.ClearDepth {
		reusable.depthAttachment.Send(sel_setClearDepth, rpd.DepthAttachment.ClearDepth)
		reusable.lastClearDepth = rpd.DepthAttachment.ClearDepth
		reusable.clearDepthSet = true
	}

	// Stencil attachment: always overwrite load/store/texture/clear to avoid inheriting stale state.
	send1(reusable.stencilAttachment, sel_setLoadAction, uintptr(rpd.StencilAttachment.LoadAction))
	send1(reusable.stencilAttachment, sel_setStoreAction, uintptr(rpd.StencilAttachment.StoreAction))
	send1(reusable.stencilAttachment, sel_setTexture, uintptr(rpd.StencilAttachment.Texture.texture))
	send1(reusable.stencilAttachment, sel_setClearStencil, 0)

	rce := objc.ID(cocoa.MsgSend1(cb.commandBuffer, sel_renderCommandEncoderWithDescriptor, uintptr(reusable.descriptor)))

	// Clear texture references immediately so reusable never extends texture/drawable lifetime.
	send1(reusable.colorAttachment0, sel_setTexture, 0)
	send1(reusable.depthAttachment, sel_setTexture, 0)
	send1(reusable.stencilAttachment, sel_setTexture, 0)

	return RenderCommandEncoder{CommandEncoder{rce}}
}

// RenderCommandEncoderWithDescriptor creates a render command encoder from a descriptor.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1442999-rendercommandencoderwithdescript?language=objc.
func (cb CommandBuffer) RenderCommandEncoderWithDescriptor(rpd RenderPassDescriptor) RenderCommandEncoder {
	send0 := func(id objc.ID, sel objc.SEL) objc.ID { return objc.ID(cocoa.MsgSend0(id, sel)) }
	send1 := func(id objc.ID, sel objc.SEL, a uintptr) { cocoa.MsgSend1(id, sel, a) }
	var renderPassDescriptor = send0(objc.ID(class_MTLRenderPassDescriptor), sel_new)
	var colorAttachments0 = objc.ID(cocoa.MsgSend1(send0(renderPassDescriptor, sel_colorAttachments), sel_objectAtIndexedSubscript, 0))
	send1(colorAttachments0, sel_setLoadAction, uintptr(rpd.ColorAttachments[0].LoadAction))
	send1(colorAttachments0, sel_setStoreAction, uintptr(rpd.ColorAttachments[0].StoreAction))
	send1(colorAttachments0, sel_setTexture, uintptr(rpd.ColorAttachments[0].Texture.texture))
	if rpd.ColorAttachments[0].LoadAction == LoadActionClear {
		// The clear color is four doubles, which MsgSend cannot pass. It matters only to a clear.
		colorAttachments0.Send(sel_setClearColor, rpd.ColorAttachments[0].ClearColor)
	}
	if rpd.DepthAttachment.Texture.texture != 0 {
		var depthAttachment = send0(renderPassDescriptor, sel_depthAttachment)
		send1(depthAttachment, sel_setLoadAction, uintptr(rpd.DepthAttachment.LoadAction))
		send1(depthAttachment, sel_setStoreAction, uintptr(rpd.DepthAttachment.StoreAction))
		send1(depthAttachment, sel_setTexture, uintptr(rpd.DepthAttachment.Texture.texture))
		if rpd.DepthAttachment.LoadAction == LoadActionClear {
			depthAttachment.Send(sel_setClearDepth, rpd.DepthAttachment.ClearDepth)
		}
	}
	if rpd.StencilAttachment.Texture.texture != 0 {
		var stencilAttachment = send0(renderPassDescriptor, sel_stencilAttachment)
		send1(stencilAttachment, sel_setLoadAction, uintptr(rpd.StencilAttachment.LoadAction))
		send1(stencilAttachment, sel_setStoreAction, uintptr(rpd.StencilAttachment.StoreAction))
		send1(stencilAttachment, sel_setTexture, uintptr(rpd.StencilAttachment.Texture.texture))
	}
	var rce = objc.ID(cocoa.MsgSend1(cb.commandBuffer, sel_renderCommandEncoderWithDescriptor, uintptr(renderPassDescriptor)))
	send0(renderPassDescriptor, sel_release)
	return RenderCommandEncoder{CommandEncoder{rce}}
}

// BlitCommandEncoder creates an encoder object that can encode
// memory operation (blit) commands into this command buffer.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443001-makeblitcommandencoder?language=objc.
func (cb CommandBuffer) BlitCommandEncoder() BlitCommandEncoder {
	ce := objc.ID(cocoa.MsgSend0(cb.commandBuffer, sel_blitCommandEncoder))
	return BlitCommandEncoder{CommandEncoder{ce}}
}

// CommandEncoder is an encoder that writes sequential GPU commands
// into a command buffer.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandbuffer/1443001-blitcommandencoder?language=objc.
type CommandEncoder struct {
	commandEncoder objc.ID
}

// EndEncoding declares that all command generation from this encoder is completed.
//
// Reference: https://developer.apple.com/documentation/metal/mtlcommandencoder/1458038-endencoding?language=objc.
func (ce CommandEncoder) EndEncoding() {
	cocoa.MsgSend0(ce.commandEncoder, sel_endEncoding)
}

// RenderCommandEncoder is an encoder that specifies graphics-rendering commands
// and executes graphics functions.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder?language=objc.
type RenderCommandEncoder struct {
	CommandEncoder
}

func (rce RenderCommandEncoder) Release() {
	cocoa.MsgSend0(rce.commandEncoder, sel_release)
}

// SetRenderPipelineState sets the current render pipeline state object.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1515811-setrenderpipelinestate?language=objc.
func (rce RenderCommandEncoder) SetRenderPipelineState(rps RenderPipelineState) {
	cocoa.MsgSend1(rce.commandEncoder, sel_setRenderPipelineState, uintptr(rps.renderPipelineState))
}

// SetVertexBuffer sets a buffer for the vertex shader function at an index
// in the buffer argument table with an offset that specifies the start of the data.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1515829-setvertexbuffer?language=objc.
func (rce RenderCommandEncoder) SetVertexBuffer(buf Buffer, offset, index int) {
	cocoa.MsgSend3(rce.commandEncoder, sel_setVertexBuffer_offset_atIndex, uintptr(buf.buffer), uintptr(offset), uintptr(index))
}

// SetVertexBytes sets a block of data for the vertex function.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1515846-setvertexbytes?language=objc.
func (rce RenderCommandEncoder) SetVertexBytes(bytes unsafe.Pointer, length uintptr, index int) {
	cocoa.MsgSend3(rce.commandEncoder, sel_setVertexBytes_length_atIndex, uintptr(bytes), length, uintptr(index))
}

var sel_setFragmentBuffer_offset_atIndex = objc.RegisterName("setFragmentBuffer:offset:atIndex:")

func (rce RenderCommandEncoder) SetFragmentBytes(bytes unsafe.Pointer, length uintptr, index int) {
	cocoa.MsgSend3(rce.commandEncoder, sel_setFragmentBytes_length_atIndex, uintptr(bytes), length, uintptr(index))
}

func (rce RenderCommandEncoder) SetFragmentBuffer(buffer Buffer, offset, index int) {
	cocoa.MsgSend3(rce.commandEncoder, sel_setFragmentBuffer_offset_atIndex, uintptr(buffer.buffer), uintptr(offset), uintptr(index))
}

// SetFragmentTexture sets a texture for the fragment function at an index in the texture argument table.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1515390-setfragmenttexture?language=objc.
func (rce RenderCommandEncoder) SetFragmentTexture(texture Texture, index int) {
	cocoa.MsgSend2(rce.commandEncoder, sel_setFragmentTexture_atIndex, uintptr(texture.texture), uintptr(index))
}

func (rce RenderCommandEncoder) SetBlendColor(red, green, blue, alpha float32) {
	rce.commandEncoder.Send(sel_setBlendColorRed_green_blue_alpha, red, green, blue, alpha)
}

// SetDepthStencilState sets the depth and stencil test state.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1516119-setdepthstencilstate?language=objc.
func (rce RenderCommandEncoder) SetDepthStencilState(depthStencilState DepthStencilState) {
	cocoa.MsgSend1(rce.commandEncoder, sel_setDepthStencilState, uintptr(depthStencilState.depthStencilState))
}

// SetCullMode controls whether to cull front-facing, back-facing, or no primitives.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1515907-setcullmode?language=objc.
func (rce RenderCommandEncoder) SetCullMode(cullMode CullMode) {
	cocoa.MsgSend1(rce.commandEncoder, sel_setCullMode, uintptr(cullMode))
}

// SetFrontFacingWinding specifies the winding order of front-facing primitives.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1515731-setfrontfacingwinding?language=objc.
func (rce RenderCommandEncoder) SetFrontFacingWinding(winding Winding) {
	cocoa.MsgSend1(rce.commandEncoder, sel_setFrontFacingWinding, uintptr(winding))
}

// DrawPrimitives renders one instance of primitives using vertex data
// in contiguous array elements.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1516326-drawprimitives?language=objc.
func (rce RenderCommandEncoder) DrawPrimitives(typ PrimitiveType, vertexStart, vertexCount int) {
	cocoa.MsgSend3(rce.commandEncoder, sel_drawPrimitives_vertexStart_vertexCount, uintptr(typ), uintptr(vertexStart), uintptr(vertexCount))
}

// DrawIndexedPrimitives encodes a command to render one instance of primitives using an index list specified in a buffer.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrendercommandencoder/1515542-drawindexedprimitives
func (rce RenderCommandEncoder) DrawIndexedPrimitives(typ PrimitiveType, indexCount int, indexType IndexType, indexBuffer Buffer, indexBufferOffset int) {
	cocoa.MsgSend5(rce.commandEncoder,
		sel_drawIndexedPrimitives_indexCount_indexType_indexBuffer_indexBufferOffset,
		uintptr(typ), uintptr(indexCount), uintptr(indexType), uintptr(indexBuffer.buffer), uintptr(indexBufferOffset))
}

// BlitCommandEncoder is an encoder that specifies resource copy
// and resource synchronization commands.
//
// Reference: https://developer.apple.com/documentation/metal/mtlblitcommandencoder?language=objc.
type BlitCommandEncoder struct {
	CommandEncoder
}

// Synchronize flushes any copy of the specified resource from its corresponding
// Device caches and, if needed, invalidates any CPU caches.
//
// Reference: https://developer.apple.com/documentation/metal/mtlblitcommandencoder/1400775-synchronize?language=objc.
func (bce BlitCommandEncoder) Synchronize(resource Resource) {
	if runtime.GOOS == "ios" {
		return
	}
	bce.commandEncoder.Send(sel_synchronizeResource, resource.resource())
}

// SynchronizeTexture encodes a command that synchronizes a part of the CPU’s copy of a texture so that it matches the GPU’s copy.
//
// Reference: https://developer.apple.com/documentation/metal/mtlblitcommandencoder/1400757-synchronizetexture?language=objc.
func (bce BlitCommandEncoder) SynchronizeTexture(texture Texture, slice int, level int) {
	if runtime.GOOS == "ios" {
		return
	}
	bce.commandEncoder.Send(sel_synchronizeTexture_slice_level, texture.texture, slice, level)
}

// CopyFromTexture encodes a command that copies image data from a texture’s slice into another slice.
//
// Reference: https://developer.apple.com/documentation/metal/mtlblitcommandencoder/1400754-copyfromtexture?language=objc.
func (bce BlitCommandEncoder) CopyFromTexture(sourceTexture Texture, sourceSlice int, sourceLevel int, sourceOrigin Origin, sourceSize Size, destinationTexture Texture, destinationSlice int, destinationLevel int, destinationOrigin Origin) {
	bce.commandEncoder.Send(sel_copyFromTexture_sourceSlice_sourceLevel_sourceOrigin_sourceSize_toTexture_destinationSlice_destinationLevel_destinationOrigin,
		sourceTexture, sourceSlice, sourceLevel, sourceOrigin, sourceSize, destinationTexture, destinationSlice, destinationLevel, destinationOrigin)
}

var sel_copyFromBuffer_sourceOffset_sourceBytesPerRow_sourceBytesPerImage_sourceSize_toTexture_destinationSlice_destinationLevel_destinationOrigin = objc.RegisterName("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:")
var sel_copyFromTexture_sourceSlice_sourceLevel_sourceOrigin_sourceSize_toBuffer_destinationOffset_destinationBytesPerRow_destinationBytesPerImage = objc.RegisterName("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toBuffer:destinationOffset:destinationBytesPerRow:destinationBytesPerImage:")

// Library is a collection of compiled graphics or compute functions.
//
// Reference: https://developer.apple.com/documentation/metal/mtllibrary?language=objc.
type Library struct {
	library objc.ID
}

// NewFunctionWithName returns a pre-compiled, non-specialized function.
//
// Reference: https://developer.apple.com/documentation/metal/mtllibrary/1515524-newfunctionwithname?language=objc.
func (l Library) NewFunctionWithName(name string) (Function, error) {
	n := cocoa.NSString_alloc().InitWithUTF8String(name)
	defer n.ID.Send(sel_release)

	f := l.library.Send(sel_newFunctionWithName, n.ID)
	if f == 0 {
		return Function{}, fmt.Errorf("function %q not found", name)
	}
	return Function{f}, nil
}

func (l Library) Release() {
	l.library.Send(sel_release)
}

// Texture is a memory allocation for storing formatted
// image data that is accessible to the GPU.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexture?language=objc.
type Texture struct {
	texture objc.ID
}

// NewTexture returns a Texture that wraps an existing id<MTLTexture> pointer.
func NewTexture(texture objc.ID) Texture {
	return Texture{texture: texture}
}

// resource implements the Resource interface.
func (t Texture) resource() unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&t.texture))
}

// NewTextureViewWithSwizzle returns a view of the first level and slice of t, of pixel format pf
// and the given channel mapping. t must have TextureUsagePixelFormatView, unless pf is its own
// format. A view can be sampled where t can, and swizzled where t, as a render target, cannot be.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexture/newtextureview(pixelformat:texturetype:levels:slices:swizzle:)?language=objc.
func (t Texture) NewTextureViewWithSwizzle(pf PixelFormat, tt TextureType, swizzle TextureSwizzleChannels) Texture {
	// levels and slices are NSRanges, passed by value as two integers each: {0, 1}.
	v := t.texture.Send(sel_newTextureViewWithPixelFormat_textureType_levels_slices_swizzle,
		uintptr(pf), uintptr(tt), uintptr(0), uintptr(1), uintptr(0), uintptr(1), swizzle.packed())
	return Texture{texture: v}
}

func (t Texture) Release() {
	cocoa.MsgSend0(t.texture, sel_release)
}

// Retain keeps the texture alive until a matching Release.
func (t Texture) Retain() {
	cocoa.MsgSend0(t.texture, sel_retain)
}

// checkPixelsForTransfer returns an error unless pixels is large enough for transferring region with bytesPerRow.
//
// The underlying selectors are the convenience forms without a slice or a bytes-per-image argument, so a
// transfer always covers region.Size.Height rows of bytesPerRow bytes in slice 0, and the region must be 2D.
func checkPixelsForTransfer(pixels []byte, bytesPerRow int, region Region, funcName string) error {
	if region.Size.Depth != 1 {
		return fmt.Errorf("mtl: region depth must be 1 but was %d at %s", region.Size.Depth, funcName)
	}
	if want := region.Size.Height * bytesPerRow; len(pixels) < want {
		return fmt.Errorf("mtl: len(pixels) must be at least %d but was %d at %s", want, len(pixels), funcName)
	}
	return nil
}

// GetBytes copies a block of pixels from the storage allocation of texture
// slice zero into pixels.
//
// GetBytes returns an error if len(pixels) is less than region.Size.Height * bytesPerRow.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexture/1515751-getbytes?language=objc.
func (t Texture) GetBytes(pixels []byte, bytesPerRow int, region Region, level int) error {
	if err := checkPixelsForTransfer(pixels, bytesPerRow, region, "GetBytes"); err != nil {
		return err
	}
	if len(pixels) == 0 || region.Size.Width == 0 || region.Size.Height == 0 {
		return nil
	}
	t.texture.Send(sel_getBytes_bytesPerRow_fromRegion_mipmapLevel, &pixels[0], uintptr(bytesPerRow), region, level)
	return nil
}

// ReplaceRegion copies a block of pixels from pixels into the storage allocation for slice 0 of a texture.
//
// ReplaceRegion returns an error if len(pixels) is less than region.Size.Height * bytesPerRow.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexture/1515464-replaceregion?language=objc.
func (t Texture) ReplaceRegion(region Region, level int, pixels []byte, bytesPerRow int) error {
	if err := checkPixelsForTransfer(pixels, bytesPerRow, region, "ReplaceRegion"); err != nil {
		return err
	}
	if len(pixels) == 0 || region.Size.Width == 0 || region.Size.Height == 0 {
		return nil
	}
	t.texture.Send(sel_replaceRegion_mipmapLevel_withBytes_bytesPerRow, region, level, unsafe.Pointer(&pixels[0]), bytesPerRow)
	return nil
}

// Width is the width of the texture image for the base level mipmap, in pixels.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexture/1515339-width?language=objc.
func (t Texture) Width() int {
	return int(cocoa.MsgSend0(t.texture, sel_width))
}

// Height is the height of the texture image for the base level mipmap, in pixels.
//
// Reference: https://developer.apple.com/documentation/metal/mtltexture/1515938-height?language=objc.
func (t Texture) Height() int {
	return int(cocoa.MsgSend0(t.texture, sel_height))
}

// Buffer is a memory allocation for storing unformatted data
// that is accessible to the GPU.
//
// Reference: https://developer.apple.com/documentation/metal/mtlbuffer?language=objc.
type Buffer struct {
	buffer   objc.ID
	length   uintptr
	contents uintptr // cached non-Go pointer returned by [MTLBuffer contents]
	managed  bool
}

// resource implements the Resource interface.
func (b Buffer) resource() unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&b.buffer))
}

// Length returns the logical size of the buffer, in bytes.
//
// Reference: https://developer.apple.com/documentation/metal/mtlbuffer/1515373-length?language=objc.
func (b Buffer) Length() uintptr {
	return b.length
}

func (b Buffer) CopyToContents(data unsafe.Pointer, lengthInBytes uintptr) {
	contents := b.Contents()
	copy(unsafe.Slice((*byte)(contents), lengthInBytes), unsafe.Slice((*byte)(data), lengthInBytes))
	if b.managed {
		// The argument is an NSRange, which is passed in two integer registers.
		cocoa.MsgSend2(b.buffer, sel_didModifyRange, 0, lengthInBytes)
	}
}

// Contents returns the address of the buffer's contents, which is not Go memory.
//
// Reference: https://developer.apple.com/documentation/metal/mtlbuffer/1515716-contents?language=objc.
func (b Buffer) Contents() unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&b.contents))
}

// DidModifyRange tells Metal that length bytes of the contents from offset were modified by the CPU.
// It does nothing where the buffer's memory is shared (iOS or Apple Silicon unified memory).
//
// Reference: https://developer.apple.com/documentation/metal/mtlbuffer/1516121-didmodifyrange?language=objc.
func (b Buffer) DidModifyRange(offset, length uintptr) {
	if b.managed {
		// The argument is an NSRange, which is passed in two integer registers.
		cocoa.MsgSend2(b.buffer, sel_didModifyRange, offset, length)
	}
}

func (b Buffer) Retain() {
	cocoa.MsgSend0(b.buffer, sel_retain)
}

func (b Buffer) Release() {
	cocoa.MsgSend0(b.buffer, sel_release)
}

// Function represents a programmable graphics or compute function executed by the GPU.
//
// Reference: https://developer.apple.com/documentation/metal/mtlfunction?language=objc.
type Function struct {
	function objc.ID
}

func (f Function) Release() {
	f.function.Send(sel_release)
}

// RenderPipelineState contains the graphics functions
// and configuration state used in a render pass.
//
// Reference: https://developer.apple.com/documentation/metal/mtlrenderpipelinestate?language=objc.
type RenderPipelineState struct {
	renderPipelineState objc.ID
}

func (r RenderPipelineState) Release() {
	r.renderPipelineState.Send(sel_release)
}

// Region is a rectangular block of pixels in an image or texture,
// defined by its upper-left corner and its size.
//
// Reference: https://developer.apple.com/documentation/metal/mtlregion?language=objc.
type Region struct {
	_      structs.HostLayout
	Origin Origin // The location of the upper-left corner of the block.
	Size   Size   // The size of the block.
}

// Origin represents the location of a pixel in an image or texture relative
// to the upper-left corner, whose coordinates are (0, 0).
//
// Reference: https://developer.apple.com/documentation/metal/mtlorigin?language=objc.
type Origin struct {
	_ structs.HostLayout
	X int
	Y int
	Z int
}

// Size represents the set of dimensions that declare the size of an object,
// such as an image, texture, threadgroup, or grid.
//
// Reference: https://developer.apple.com/documentation/metal/mtlsize?language=objc.
type Size struct {
	_      structs.HostLayout
	Width  int
	Height int
	Depth  int
}

// RegionMake2D returns a 2D, rectangular region for image or texture data.
//
// Reference: https://developer.apple.com/documentation/metal/1515675-mtlregionmake2d?language=objc.
func RegionMake2D(x, y, width, height int) Region {
	return Region{
		Origin: Origin{X: x, Y: y, Z: 0},
		Size:   Size{Width: width, Height: height, Depth: 1},
	}
}

// Viewport is a 3D rectangular region for the viewport clipping.
//
// Reference: https://developer.apple.com/documentation/metal/mtlviewport?language=objc.
type Viewport struct {
	_       structs.HostLayout
	OriginX float64
	OriginY float64
	Width   float64
	Height  float64
	ZNear   float64
	ZFar    float64
}

// ScissorRect is a rectangle for the scissor fragment test.
//
// Reference: https://developer.apple.com/documentation/metal/mtlscissorrect?language=objc.
type ScissorRect struct {
	_      structs.HostLayout
	X      int
	Y      int
	Width  int
	Height int
}

// DepthStencilState is a depth and stencil state object that specifies the depth and stencil configuration and operations used in a render pass.
//
// Reference: https://developer.apple.com/documentation/metal/mtldepthstencilstate?language=objc.
type DepthStencilState struct {
	depthStencilState objc.ID
}

func (d DepthStencilState) Release() {
	d.depthStencilState.Send(sel_release)
}

// DepthStencilDescriptor is an object that configures new MTLDepthStencilState objects.
//
// Reference: https://developer.apple.com/documentation/metal/mtldepthstencildescriptor?language=objc.
type DepthStencilDescriptor struct {
	// DepthCompareFunction is the comparison performed between a fragment's depth value and the depth attachment's value.
	DepthCompareFunction CompareFunction

	// DepthWriteEnabled specifies whether depth values can be written to the depth attachment.
	DepthWriteEnabled bool

	// BackFaceStencil is the stencil descriptor for back-facing primitives.
	BackFaceStencil StencilDescriptor

	// FrontFaceStencil is The stencil descriptor for front-facing primitives.
	FrontFaceStencil StencilDescriptor
}

// StencilDescriptor is an object that defines the front-facing or back-facing stencil operations of a depth and stencil state object.
//
// Reference: https://developer.apple.com/documentation/metal/mtlstencildescriptor?language=objc.
type StencilDescriptor struct {
	// StencilFailureOperation is the operation that is performed to update the values in the stencil attachment when the stencil test fails.
	StencilFailureOperation StencilOperation

	// DepthFailureOperation is the operation that is performed to update the values in the stencil attachment when the stencil test passes, but the depth test fails.
	DepthFailureOperation StencilOperation

	// DepthStencilPassOperation is the operation that is performed to update the values in the stencil attachment when both the stencil test and the depth test pass.
	DepthStencilPassOperation StencilOperation

	// StencilCompareFunction is the comparison that is performed between the masked reference value and a masked value in the stencil attachment.
	StencilCompareFunction CompareFunction
}
