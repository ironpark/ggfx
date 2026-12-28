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

package metal

import (
	"fmt"
	"structs"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The constants of this file have the names and the values of the Metal headers of the macOS SDK, with
// the prefix MTL in lower case. Each type is the integer type of its C enum.

// mtlPixelFormat is MTLPixelFormat, the layout of the texels of a texture.
type mtlPixelFormat uintptr

const (
	mtlPixelFormatInvalid               mtlPixelFormat = 0
	mtlPixelFormatR8Unorm               mtlPixelFormat = 10
	mtlPixelFormatRGBA8Unorm            mtlPixelFormat = 70
	mtlPixelFormatBGRA8Unorm            mtlPixelFormat = 80
	mtlPixelFormatRGBA16Float           mtlPixelFormat = 115
	mtlPixelFormatDepth32Float_Stencil8 mtlPixelFormat = 260
)

// mtlTextureType is MTLTextureType.
type mtlTextureType uintptr

const mtlTextureType2D mtlTextureType = 2

// mtlTextureSwizzle is MTLTextureSwizzle, the source of one channel that a shader reads.
type mtlTextureSwizzle uint8

const (
	mtlTextureSwizzleZero  mtlTextureSwizzle = 0
	mtlTextureSwizzleOne   mtlTextureSwizzle = 1
	mtlTextureSwizzleRed   mtlTextureSwizzle = 2
	mtlTextureSwizzleGreen mtlTextureSwizzle = 3
	mtlTextureSwizzleBlue  mtlTextureSwizzle = 4
	mtlTextureSwizzleAlpha mtlTextureSwizzle = 5
)

// mtlVertexFormat is MTLVertexFormat, the layout of a vertex attribute in a vertex buffer.
type mtlVertexFormat uintptr

const (
	mtlVertexFormatInvalid          mtlVertexFormat = 0
	mtlVertexFormatUChar4Normalized mtlVertexFormat = 9
	mtlVertexFormatUShort2          mtlVertexFormat = 13
	mtlVertexFormatFloat            mtlVertexFormat = 28
	mtlVertexFormatFloat2           mtlVertexFormat = 29
	mtlVertexFormatFloat3           mtlVertexFormat = 30
	mtlVertexFormatFloat4           mtlVertexFormat = 31
)

// mtlVertexStepFunction is MTLVertexStepFunction, when a vertex buffer moves to its next element.
type mtlVertexStepFunction uintptr

const (
	mtlVertexStepFunctionConstant    mtlVertexStepFunction = 0 // never; the step rate is 0
	mtlVertexStepFunctionPerVertex   mtlVertexStepFunction = 1 // each vertex; the step rate is 1
	mtlVertexStepFunctionPerInstance mtlVertexStepFunction = 2 // each step rate instances
)

// mtlBufferLayoutStrideDynamic is MTLBufferLayoutStrideDynamic, NSUIntegerMax. A vertex buffer layout
// with this stride takes its stride from setVertexBufferWithStride, so one pipeline state draws with
// every stride. It needs macOS 14: see mtlDevice.supportsDynamicStride.
const mtlBufferLayoutStrideDynamic = ^uintptr(0)

// mtlColorWriteMask is MTLColorWriteMask. Red is the highest bit and alpha the lowest.
type mtlColorWriteMask uintptr

const (
	mtlColorWriteMaskNone  mtlColorWriteMask = 0
	mtlColorWriteMaskAlpha mtlColorWriteMask = 1
	mtlColorWriteMaskBlue  mtlColorWriteMask = 2
	mtlColorWriteMaskGreen mtlColorWriteMask = 4
	mtlColorWriteMaskRed   mtlColorWriteMask = 8
	mtlColorWriteMaskAll   mtlColorWriteMask = 15
)

// mtlBlendFactor is MTLBlendFactor.
type mtlBlendFactor uintptr

const (
	mtlBlendFactorZero                     mtlBlendFactor = 0
	mtlBlendFactorOne                      mtlBlendFactor = 1
	mtlBlendFactorSourceColor              mtlBlendFactor = 2
	mtlBlendFactorOneMinusSourceColor      mtlBlendFactor = 3
	mtlBlendFactorSourceAlpha              mtlBlendFactor = 4
	mtlBlendFactorOneMinusSourceAlpha      mtlBlendFactor = 5
	mtlBlendFactorDestinationColor         mtlBlendFactor = 6
	mtlBlendFactorOneMinusDestinationColor mtlBlendFactor = 7
	mtlBlendFactorDestinationAlpha         mtlBlendFactor = 8
	mtlBlendFactorOneMinusDestinationAlpha mtlBlendFactor = 9
	mtlBlendFactorSourceAlphaSaturated     mtlBlendFactor = 10
	mtlBlendFactorBlendColor               mtlBlendFactor = 11
	mtlBlendFactorOneMinusBlendColor       mtlBlendFactor = 12
	mtlBlendFactorBlendAlpha               mtlBlendFactor = 13
	mtlBlendFactorOneMinusBlendAlpha       mtlBlendFactor = 14
)

// mtlBlendOperation is MTLBlendOperation.
type mtlBlendOperation uintptr

const (
	mtlBlendOperationAdd             mtlBlendOperation = 0
	mtlBlendOperationSubtract        mtlBlendOperation = 1
	mtlBlendOperationReverseSubtract mtlBlendOperation = 2
	mtlBlendOperationMin             mtlBlendOperation = 3
	mtlBlendOperationMax             mtlBlendOperation = 4
)

// mtlCompareFunction is MTLCompareFunction. The zero value never passes.
type mtlCompareFunction uintptr

const (
	mtlCompareFunctionNever        mtlCompareFunction = 0
	mtlCompareFunctionLess         mtlCompareFunction = 1
	mtlCompareFunctionEqual        mtlCompareFunction = 2
	mtlCompareFunctionLessEqual    mtlCompareFunction = 3
	mtlCompareFunctionGreater      mtlCompareFunction = 4
	mtlCompareFunctionNotEqual     mtlCompareFunction = 5
	mtlCompareFunctionGreaterEqual mtlCompareFunction = 6
	mtlCompareFunctionAlways       mtlCompareFunction = 7
)

// mtlStencilOperation is MTLStencilOperation.
type mtlStencilOperation uintptr

const (
	mtlStencilOperationKeep           mtlStencilOperation = 0
	mtlStencilOperationZero           mtlStencilOperation = 1
	mtlStencilOperationReplace        mtlStencilOperation = 2
	mtlStencilOperationIncrementClamp mtlStencilOperation = 3
	mtlStencilOperationDecrementClamp mtlStencilOperation = 4
	mtlStencilOperationInvert         mtlStencilOperation = 5
	mtlStencilOperationIncrementWrap  mtlStencilOperation = 6
	mtlStencilOperationDecrementWrap  mtlStencilOperation = 7
)

// mtlCullMode is MTLCullMode.
type mtlCullMode uintptr

const (
	mtlCullModeNone  mtlCullMode = 0
	mtlCullModeFront mtlCullMode = 1
	mtlCullModeBack  mtlCullMode = 2
)

// mtlWinding is MTLWinding, the order of the vertices of a front face.
type mtlWinding uintptr

const (
	mtlWindingClockwise        mtlWinding = 0
	mtlWindingCounterClockwise mtlWinding = 1
)

// mtlPrimitiveType is MTLPrimitiveType.
type mtlPrimitiveType uintptr

const (
	mtlPrimitiveTypePoint         mtlPrimitiveType = 0
	mtlPrimitiveTypeLine          mtlPrimitiveType = 1
	mtlPrimitiveTypeLineStrip     mtlPrimitiveType = 2
	mtlPrimitiveTypeTriangle      mtlPrimitiveType = 3
	mtlPrimitiveTypeTriangleStrip mtlPrimitiveType = 4
)

// mtlIndexType is MTLIndexType, the size of one index.
type mtlIndexType uintptr

const (
	mtlIndexTypeUInt16 mtlIndexType = 0
	mtlIndexTypeUInt32 mtlIndexType = 1
)

// mtlSamplerMinMagFilter is MTLSamplerMinMagFilter.
type mtlSamplerMinMagFilter uintptr

const (
	mtlSamplerMinMagFilterNearest mtlSamplerMinMagFilter = 0
	mtlSamplerMinMagFilterLinear  mtlSamplerMinMagFilter = 1
)

// mtlSamplerMipFilter is MTLSamplerMipFilter.
type mtlSamplerMipFilter uintptr

const (
	mtlSamplerMipFilterNotMipmapped mtlSamplerMipFilter = 0
	mtlSamplerMipFilterNearest      mtlSamplerMipFilter = 1
	mtlSamplerMipFilterLinear       mtlSamplerMipFilter = 2
)

// mtlSamplerAddressMode is MTLSamplerAddressMode.
type mtlSamplerAddressMode uintptr

const (
	mtlSamplerAddressModeClampToEdge        mtlSamplerAddressMode = 0
	mtlSamplerAddressModeMirrorClampToEdge  mtlSamplerAddressMode = 1
	mtlSamplerAddressModeRepeat             mtlSamplerAddressMode = 2
	mtlSamplerAddressModeMirrorRepeat       mtlSamplerAddressMode = 3
	mtlSamplerAddressModeClampToZero        mtlSamplerAddressMode = 4
	mtlSamplerAddressModeClampToBorderColor mtlSamplerAddressMode = 5
)

// mtlSamplerBorderColor is MTLSamplerBorderColor, the only border colors that Metal has.
type mtlSamplerBorderColor uintptr

const (
	mtlSamplerBorderColorTransparentBlack mtlSamplerBorderColor = 0 // (0, 0, 0, 0)
	mtlSamplerBorderColorOpaqueBlack      mtlSamplerBorderColor = 1 // (0, 0, 0, 1)
	mtlSamplerBorderColorOpaqueWhite      mtlSamplerBorderColor = 2 // (1, 1, 1, 1)
)

// mtlLoadAction is MTLLoadAction, what a render pass does to an attachment when it starts.
type mtlLoadAction uintptr

const (
	mtlLoadActionDontCare mtlLoadAction = 0
	mtlLoadActionLoad     mtlLoadAction = 1
	mtlLoadActionClear    mtlLoadAction = 2
)

// mtlStoreAction is MTLStoreAction, what a render pass does to an attachment when it ends.
type mtlStoreAction uintptr

const (
	mtlStoreActionDontCare mtlStoreAction = 0
	mtlStoreActionStore    mtlStoreAction = 1
)

// mtlStorageMode is MTLStorageMode, where the memory of a resource is.
type mtlStorageMode uintptr

const (
	mtlStorageModeShared  mtlStorageMode = 0 // the CPU and the GPU reach it
	mtlStorageModeManaged mtlStorageMode = 1 // a CPU copy and a GPU copy; only a GPU with its own memory
	mtlStorageModePrivate mtlStorageMode = 2 // only the GPU reaches it
)

// mtlResourceOptions is MTLResourceOptions, the storage mode and the cache mode of a buffer.
type mtlResourceOptions uintptr

const (
	mtlResourceCPUCacheModeDefaultCache    mtlResourceOptions = 0
	mtlResourceCPUCacheModeWriteCombined   mtlResourceOptions = 1
	mtlResourceStorageModeShared           mtlResourceOptions = mtlResourceOptions(mtlStorageModeShared) << 4
	mtlResourceStorageModeManaged          mtlResourceOptions = mtlResourceOptions(mtlStorageModeManaged) << 4
	mtlResourceStorageModePrivate          mtlResourceOptions = mtlResourceOptions(mtlStorageModePrivate) << 4
	mtlResourceHazardTrackingModeUntracked mtlResourceOptions = 1 << 8
)

// mtlTextureUsage is MTLTextureUsage.
type mtlTextureUsage uintptr

const (
	mtlTextureUsageUnknown         mtlTextureUsage = 0x00
	mtlTextureUsageShaderRead      mtlTextureUsage = 0x01
	mtlTextureUsageShaderWrite     mtlTextureUsage = 0x02
	mtlTextureUsageRenderTarget    mtlTextureUsage = 0x04
	mtlTextureUsagePixelFormatView mtlTextureUsage = 0x10
)

// mtlBlitOption is MTLBlitOption. A copy between a buffer and a texture of depth and stencil names the
// one part that it copies.
type mtlBlitOption uintptr

const (
	mtlBlitOptionNone                    mtlBlitOption = 0
	mtlBlitOptionDepthFromDepthStencil   mtlBlitOption = 1
	mtlBlitOptionStencilFromDepthStencil mtlBlitOption = 2
)

// mtlCommandBufferStatus is MTLCommandBufferStatus.
type mtlCommandBufferStatus uintptr

const (
	mtlCommandBufferStatusNotEnqueued mtlCommandBufferStatus = 0
	mtlCommandBufferStatusEnqueued    mtlCommandBufferStatus = 1
	mtlCommandBufferStatusCommitted   mtlCommandBufferStatus = 2
	mtlCommandBufferStatusScheduled   mtlCommandBufferStatus = 3
	mtlCommandBufferStatusCompleted   mtlCommandBufferStatus = 4
	mtlCommandBufferStatusError       mtlCommandBufferStatus = 5
)

// The codes of mtlCommandBufferErrorDomain, MTLCommandBufferError.
const (
	mtlCommandBufferErrorNone            = 0
	mtlCommandBufferErrorInternal        = 1
	mtlCommandBufferErrorTimeout         = 2
	mtlCommandBufferErrorPageFault       = 3
	mtlCommandBufferErrorAccessRevoked   = 4
	mtlCommandBufferErrorNotPermitted    = 7
	mtlCommandBufferErrorOutOfMemory     = 8
	mtlCommandBufferErrorInvalidResource = 9
	mtlCommandBufferErrorMemoryless      = 10
	mtlCommandBufferErrorDeviceRemoved   = 11
	mtlCommandBufferErrorStackOverflow   = 12
)

// The codes of mtlLibraryErrorDomain, MTLLibraryError. A compile that fails because of the shader text
// has mtlLibraryErrorCompileFailure. mtlLibraryErrorInternal is a failure of the compiler itself.
const (
	mtlLibraryErrorUnsupported      = 1
	mtlLibraryErrorInternal         = 2
	mtlLibraryErrorCompileFailure   = 3
	mtlLibraryErrorCompileWarning   = 4
	mtlLibraryErrorFunctionNotFound = 5
	mtlLibraryErrorFileNotFound     = 6
)

// The domains of the errors of Metal: the values of MTLLibraryErrorDomain and
// MTLCommandBufferErrorDomain.
const (
	mtlLibraryErrorDomain       = "MTLLibraryErrorDomain"
	mtlCommandBufferErrorDomain = "MTLCommandBufferErrorDomain"
)

// mtlLanguageVersion2_1 is MTLLanguageVersion2_1, the version of the Metal shading language that the
// package compiles: the one that naga writes.
const mtlLanguageVersion2_1 = 2<<16 | 1

// MTLMathMode and MTLMathFloatingPointFunctions of macOS 15. mtlMathModeSafe keeps IEEE 754 arithmetic,
// and mtlMathFloatingPointFunctionsPrecise selects the precise functions. Together they are what
// fastMathEnabled = NO is on macOS 14.
const (
	mtlMathModeSafe    = 0
	mtlMathModeRelaxed = 1
	mtlMathModeFast    = 2

	mtlMathFloatingPointFunctionsFast    = 0
	mtlMathFloatingPointFunctionsPrecise = 1
)

// The structs that Metal takes by value. Their layout is the C layout. How each one is passed differs
// between arm64 and amd64: see structarg_darwin_arm64.go and structarg_darwin_amd64.go.

// mtlViewport is MTLViewport: six doubles, 48 bytes. The origin can be negative and the size can go
// past the target.
type mtlViewport struct {
	_                               structs.HostLayout
	originX, originY, width, height float64
	znear, zfar                     float64
}

// mtlScissorRect is MTLScissorRect: four unsigned integers, 32 bytes. It must be inside the target.
type mtlScissorRect struct {
	_                   structs.HostLayout
	x, y, width, height uintptr
}

// mtlClearColor is MTLClearColor: four doubles, 32 bytes.
type mtlClearColor struct {
	_                       structs.HostLayout
	red, green, blue, alpha float64
}

// mtlOrigin is MTLOrigin: three unsigned integers, 24 bytes.
type mtlOrigin struct {
	_       structs.HostLayout
	x, y, z uintptr
}

// mtlSize is MTLSize: three unsigned integers, 24 bytes. The depth of a 2D size is 1.
type mtlSize struct {
	_                    structs.HostLayout
	width, height, depth uintptr
}

// mtlRegion is MTLRegion: an origin and a size, 48 bytes.
type mtlRegion struct {
	_      structs.HostLayout
	origin mtlOrigin
	size   mtlSize
}

// mtlRegion2D returns the region of w by h texels at (x, y), like MTLRegionMake2D.
func mtlRegion2D(x, y, w, h int) mtlRegion {
	return mtlRegion{
		origin: mtlOrigin{x: uintptr(x), y: uintptr(y)},
		size:   mtlSize{width: uintptr(w), height: uintptr(h), depth: 1},
	}
}

// nsRange is NSRange: a location and a length, 16 bytes.
type nsRange struct {
	_                structs.HostLayout
	location, length uintptr
}

// mtlTextureSwizzleChannels is MTLTextureSwizzleChannels: four bytes, the sources of the red, green, blue,
// and alpha that a shader reads. It applies to a read in a shader, not to a draw into the texture or to a
// copy.
type mtlTextureSwizzleChannels struct {
	_                       structs.HostLayout
	red, green, blue, alpha mtlTextureSwizzle
}

// packed returns the four bytes in one word. A struct of four bytes is passed like a 32-bit integer on
// arm64 and on amd64.
func (c mtlTextureSwizzleChannels) packed() uintptr {
	return uintptr(c.red) | uintptr(c.green)<<8 | uintptr(c.blue)<<16 | uintptr(c.alpha)<<24
}

var (
	selAlloc                                 = objc.RegisterName("alloc")
	selNew                                   = objc.RegisterName("new")
	selRetain                                = objc.RegisterName("retain")
	selRelease                               = objc.RegisterName("release")
	selRespondsToSelector                    = objc.RegisterName("respondsToSelector:")
	selInitWithBytesLengthEncoding           = objc.RegisterName("initWithBytes:length:encoding:")
	selDataUsingEncodingAllowLossyConversion = objc.RegisterName("dataUsingEncoding:allowLossyConversion:")
	selBytes                                 = objc.RegisterName("bytes")
	selLength                                = objc.RegisterName("length")
	selCount                                 = objc.RegisterName("count")
	selObjectAtIndex                         = objc.RegisterName("objectAtIndex:")
	selObjectAtIndexedSubscript              = objc.RegisterName("objectAtIndexedSubscript:")
	selDomain                                = objc.RegisterName("domain")
	selCode                                  = objc.RegisterName("code")
	selLocalizedDescription                  = objc.RegisterName("localizedDescription")

	selName                 = objc.RegisterName("name")
	selIsLowPower           = objc.RegisterName("isLowPower")
	selIsRemovable          = objc.RegisterName("isRemovable")
	selHasUnifiedMemory     = objc.RegisterName("hasUnifiedMemory")
	selCurrentAllocatedSize = objc.RegisterName("currentAllocatedSize")
	selNewCommandQueue      = objc.RegisterName("newCommandQueue")

	selNewBufferWithLengthOptions = objc.RegisterName("newBufferWithLength:options:")
	selContents                   = objc.RegisterName("contents")

	selSetTextureType           = objc.RegisterName("setTextureType:")
	selSetPixelFormat           = objc.RegisterName("setPixelFormat:")
	selSetWidth                 = objc.RegisterName("setWidth:")
	selSetHeight                = objc.RegisterName("setHeight:")
	selSetStorageMode           = objc.RegisterName("setStorageMode:")
	selSetUsage                 = objc.RegisterName("setUsage:")
	selNewTextureWithDescriptor = objc.RegisterName("newTextureWithDescriptor:")
	selWidth                    = objc.RegisterName("width")
	selHeight                   = objc.RegisterName("height")
	selPixelFormat              = objc.RegisterName("pixelFormat")
	selNewTextureView           = objc.RegisterName("newTextureViewWithPixelFormat:textureType:levels:slices:swizzle:")
	selReplaceRegion            = objc.RegisterName("replaceRegion:mipmapLevel:withBytes:bytesPerRow:")
	selGetBytes                 = objc.RegisterName("getBytes:bytesPerRow:fromRegion:mipmapLevel:")

	selSetLanguageVersion               = objc.RegisterName("setLanguageVersion:")
	selSetFastMathEnabled               = objc.RegisterName("setFastMathEnabled:")
	selSetMathMode                      = objc.RegisterName("setMathMode:")
	selSetMathFloatingPointFunctions    = objc.RegisterName("setMathFloatingPointFunctions:")
	selSetPreserveInvariance            = objc.RegisterName("setPreserveInvariance:")
	selNewLibraryWithSourceOptionsError = objc.RegisterName("newLibraryWithSource:options:error:")
	selNewFunctionWithName              = objc.RegisterName("newFunctionWithName:")

	selSetVertexFunction               = objc.RegisterName("setVertexFunction:")
	selSetFragmentFunction             = objc.RegisterName("setFragmentFunction:")
	selSetVertexDescriptor             = objc.RegisterName("setVertexDescriptor:")
	selAttributes                      = objc.RegisterName("attributes")
	selLayouts                         = objc.RegisterName("layouts")
	selSetFormat                       = objc.RegisterName("setFormat:")
	selSetOffset                       = objc.RegisterName("setOffset:")
	selSetBufferIndex                  = objc.RegisterName("setBufferIndex:")
	selSetStride                       = objc.RegisterName("setStride:")
	selSetStepFunction                 = objc.RegisterName("setStepFunction:")
	selSetStepRate                     = objc.RegisterName("setStepRate:")
	selColorAttachments                = objc.RegisterName("colorAttachments")
	selSetBlendingEnabled              = objc.RegisterName("setBlendingEnabled:")
	selSetSourceRGBBlendFactor         = objc.RegisterName("setSourceRGBBlendFactor:")
	selSetDestinationRGBBlendFactor    = objc.RegisterName("setDestinationRGBBlendFactor:")
	selSetRgbBlendOperation            = objc.RegisterName("setRgbBlendOperation:")
	selSetSourceAlphaBlendFactor       = objc.RegisterName("setSourceAlphaBlendFactor:")
	selSetDestinationAlphaBlendFactor  = objc.RegisterName("setDestinationAlphaBlendFactor:")
	selSetAlphaBlendOperation          = objc.RegisterName("setAlphaBlendOperation:")
	selSetWriteMask                    = objc.RegisterName("setWriteMask:")
	selSetDepthAttachmentPixelFormat   = objc.RegisterName("setDepthAttachmentPixelFormat:")
	selSetStencilAttachmentPixelFormat = objc.RegisterName("setStencilAttachmentPixelFormat:")
	selNewRenderPipelineState          = objc.RegisterName("newRenderPipelineStateWithDescriptor:error:")

	selSetDepthCompareFunction      = objc.RegisterName("setDepthCompareFunction:")
	selSetDepthWriteEnabled         = objc.RegisterName("setDepthWriteEnabled:")
	selSetFrontFaceStencil          = objc.RegisterName("setFrontFaceStencil:")
	selSetBackFaceStencil           = objc.RegisterName("setBackFaceStencil:")
	selSetStencilCompareFunction    = objc.RegisterName("setStencilCompareFunction:")
	selSetStencilFailureOperation   = objc.RegisterName("setStencilFailureOperation:")
	selSetDepthFailureOperation     = objc.RegisterName("setDepthFailureOperation:")
	selSetDepthStencilPassOperation = objc.RegisterName("setDepthStencilPassOperation:")
	selSetReadMask                  = objc.RegisterName("setReadMask:")
	selNewDepthStencilState         = objc.RegisterName("newDepthStencilStateWithDescriptor:")

	selSetMinFilter      = objc.RegisterName("setMinFilter:")
	selSetMagFilter      = objc.RegisterName("setMagFilter:")
	selSetMipFilter      = objc.RegisterName("setMipFilter:")
	selSetSAddressMode   = objc.RegisterName("setSAddressMode:")
	selSetTAddressMode   = objc.RegisterName("setTAddressMode:")
	selSetRAddressMode   = objc.RegisterName("setRAddressMode:")
	selSetBorderColor    = objc.RegisterName("setBorderColor:")
	selSetLodMinClamp    = objc.RegisterName("setLodMinClamp:")
	selSetLodMaxClamp    = objc.RegisterName("setLodMaxClamp:")
	selSetMaxAnisotropy  = objc.RegisterName("setMaxAnisotropy:")
	selNewSamplerState   = objc.RegisterName("newSamplerStateWithDescriptor:")
	selCommandBuffer     = objc.RegisterName("commandBuffer")
	selCommit            = objc.RegisterName("commit")
	selWaitUntilComplete = objc.RegisterName("waitUntilCompleted")
	selStatus            = objc.RegisterName("status")
	selError             = objc.RegisterName("error")

	selRenderCommandEncoder = objc.RegisterName("renderCommandEncoderWithDescriptor:")
	selBlitCommandEncoder   = objc.RegisterName("blitCommandEncoder")
	selDepthAttachment      = objc.RegisterName("depthAttachment")
	selStencilAttachment    = objc.RegisterName("stencilAttachment")
	selSetTexture           = objc.RegisterName("setTexture:")
	selSetLoadAction        = objc.RegisterName("setLoadAction:")
	selSetStoreAction       = objc.RegisterName("setStoreAction:")
	selSetClearColor        = objc.RegisterName("setClearColor:")
	selSetClearDepth        = objc.RegisterName("setClearDepth:")
	selSetClearStencil      = objc.RegisterName("setClearStencil:")
	selEndEncoding          = objc.RegisterName("endEncoding")

	selSetRenderPipelineState        = objc.RegisterName("setRenderPipelineState:")
	selSetDepthStencilState          = objc.RegisterName("setDepthStencilState:")
	selSetStencilReferenceValue      = objc.RegisterName("setStencilReferenceValue:")
	selSetStencilReferenceValues     = objc.RegisterName("setStencilFrontReferenceValue:backReferenceValue:")
	selSetViewport                   = objc.RegisterName("setViewport:")
	selSetScissorRect                = objc.RegisterName("setScissorRect:")
	selSetCullMode                   = objc.RegisterName("setCullMode:")
	selSetFrontFacingWinding         = objc.RegisterName("setFrontFacingWinding:")
	selSetBlendColor                 = objc.RegisterName("setBlendColorRed:green:blue:alpha:")
	selSetVertexBuffer               = objc.RegisterName("setVertexBuffer:offset:atIndex:")
	selSetVertexBufferStride         = objc.RegisterName("setVertexBuffer:offset:attributeStride:atIndex:")
	selSetVertexBufferOffset         = objc.RegisterName("setVertexBufferOffset:atIndex:")
	selSetVertexBufferOffsetStride   = objc.RegisterName("setVertexBufferOffset:attributeStride:atIndex:")
	selSetVertexTexture              = objc.RegisterName("setVertexTexture:atIndex:")
	selSetVertexSamplerState         = objc.RegisterName("setVertexSamplerState:atIndex:")
	selSetFragmentBuffer             = objc.RegisterName("setFragmentBuffer:offset:atIndex:")
	selSetFragmentBufferOffset       = objc.RegisterName("setFragmentBufferOffset:atIndex:")
	selSetFragmentTexture            = objc.RegisterName("setFragmentTexture:atIndex:")
	selSetFragmentSamplerState       = objc.RegisterName("setFragmentSamplerState:atIndex:")
	selDrawPrimitives                = objc.RegisterName("drawPrimitives:vertexStart:vertexCount:instanceCount:baseInstance:")
	selDrawIndexedPrimitives         = objc.RegisterName("drawIndexedPrimitives:indexCount:indexType:indexBuffer:indexBufferOffset:instanceCount:baseVertex:baseInstance:")
	selCopyFromBufferToTexture       = objc.RegisterName("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:")
	selCopyFromBufferToTextureOption = objc.RegisterName("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:options:")
	selCopyFromTextureToBuffer       = objc.RegisterName("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toBuffer:destinationOffset:destinationBytesPerRow:destinationBytesPerImage:")
	selCopyFromTextureToBufferOption = objc.RegisterName("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toBuffer:destinationOffset:destinationBytesPerRow:destinationBytesPerImage:options:")
	selCopyFromTextureToTexture      = objc.RegisterName("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:")
	selCopyFromBufferToBuffer        = objc.RegisterName("copyFromBuffer:sourceOffset:toBuffer:destinationOffset:size:")
	selFillBuffer                    = objc.RegisterName("fillBuffer:range:value:")
	selSynchronizeResource           = objc.RegisterName("synchronizeResource:")
)

// mtlDevice is an id<MTLDevice>, one GPU.
type mtlDevice struct {
	id objc.ID
}

// createSystemDefaultDevice returns the default Metal device of the system, which the caller releases.
//
// MTLCreateSystemDefaultDevice returns nil in a process that has no connection to the window server,
// such as a command-line program in some sessions. Then the device is the first of MTLCopyAllDevices
// that is neither low-power nor removable, or the first one.
func createSystemDefaultDevice() (mtlDevice, error) {
	if err := loadRuntime(); err != nil {
		return mtlDevice{}, err
	}
	var dev objc.ID
	withAutoreleasePool(func() {
		d, _, _ := purego.SyscallN(fnCreateSystemDefaultDevice)
		if dev = objc.ID(d); dev != 0 {
			return
		}
		a, _, _ := purego.SyscallN(fnCopyAllDevices)
		all := objc.ID(a)
		if all == 0 {
			return
		}
		defer release(all)
		for i, n := uintptr(0), msgSend(all, selCount); i < n; i++ {
			d := objc.ID(msgSend(all, selObjectAtIndex, i))
			if dev == 0 {
				dev = d
			}
			if !msgSendBool(d, selIsLowPower) && !msgSendBool(d, selIsRemovable) {
				dev = d
				break
			}
		}
		// The array owns its devices, so the device needs a reference of its own.
		retain(dev)
	})
	if dev == 0 {
		return mtlDevice{}, errNoDevice
	}
	return mtlDevice{dev}, nil
}

// release drops the reference of the caller to the device.
func (d mtlDevice) release() { release(d.id) }

// name returns the name of the GPU.
func (d mtlDevice) name() string {
	var s string
	withAutoreleasePool(func() {
		s = goString(objc.ID(msgSend(d.id, selName)))
	})
	return s
}

// hasUnifiedMemory reports whether the GPU shares the memory of the CPU, as Apple silicon does. A GPU
// without it has no texture of mtlStorageModeShared.
func (d mtlDevice) hasUnifiedMemory() bool {
	return respondsToSelector(d.id, selHasUnifiedMemory) && msgSendBool(d.id, selHasUnifiedMemory)
}

// currentAllocatedSize returns the bytes that the resources of the device take in this process.
func (d mtlDevice) currentAllocatedSize() uintptr {
	return msgSend(d.id, selCurrentAllocatedSize)
}

// supportsDynamicStride reports whether a vertex buffer layout can have mtlBufferLayoutStrideDynamic,
// which needs macOS 14. It asks a render command encoder of the device for
// setVertexBuffer:offset:attributeStride:atIndex:, so the answer is what the running system does, not
// what its version number says. It encodes an empty render pass of one texel, so a caller asks once.
func (d mtlDevice) supportsDynamicStride() bool {
	ok := false
	withAutoreleasePool(func() {
		target := d.newTexture(1, 1, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
		queue := d.newCommandQueue()
		defer target.release()
		defer queue.release()
		if target.id == 0 || queue.id == 0 {
			return
		}
		cb := queue.commandBuffer()
		defer cb.release()
		enc := cb.renderCommandEncoder(&mtlRenderPassDescriptor{
			color: mtlRenderPassAttachment{texture: target, loadAction: mtlLoadActionDontCare, storeAction: mtlStoreActionDontCare},
		})
		defer enc.release()
		if enc.id == 0 {
			return
		}
		ok = respondsToSelector(enc.id, selSetVertexBufferStride)
		enc.endEncoding()
		cb.commit()
	})
	return ok
}

// newCommandQueue returns a new command queue, which the caller releases.
func (d mtlDevice) newCommandQueue() mtlCommandQueue {
	return mtlCommandQueue{objc.ID(msgSend(d.id, selNewCommandQueue))}
}

// newBufferWithLength returns a new buffer of n bytes, all 0, which the caller releases. Its id is nil
// when the device cannot make it. n is not 0.
func (d mtlDevice) newBufferWithLength(n uintptr, opts mtlResourceOptions) mtlBuffer {
	return mtlBuffer{objc.ID(msgSend(d.id, selNewBufferWithLengthOptions, n, uintptr(opts)))}
}

// newTexture returns a new 2D texture of one level, which the caller releases. Its id is nil when the
// device cannot make it. The texels of a new texture are not defined.
func (d mtlDevice) newTexture(width, height int, format mtlPixelFormat, storageMode mtlStorageMode, usage mtlTextureUsage) mtlTexture {
	desc := objc.ID(msgSend(objc.ID(classMTLTextureDescriptor), selNew))
	defer release(desc)
	msgSend(desc, selSetTextureType, uintptr(mtlTextureType2D))
	msgSend(desc, selSetPixelFormat, uintptr(format))
	msgSend(desc, selSetWidth, uintptr(width))
	msgSend(desc, selSetHeight, uintptr(height))
	msgSend(desc, selSetStorageMode, uintptr(storageMode))
	msgSend(desc, selSetUsage, uintptr(usage))
	return mtlTexture{objc.ID(msgSend(d.id, selNewTextureWithDescriptor, uintptr(desc)))}
}

// newLibraryWithSource compiles the Metal shading language text src, version 2.1, and returns the library,
// which the caller releases. A compile that fails returns the error of Metal with its domain and code. A
// compile that only warns returns the library and no error.
//
// safeMath turns the fast math of the compiler off: the mathMode safe and the precise functions on
// macOS 15, fastMathEnabled = NO before that. Without it the compiler assumes that no value is NaN or
// infinite, so NaN == NaN can be true and 0 * infinity can be 0. preserveInvariance makes a position
// with [[invariant]] the same in every pipeline that computes it the same way.
func (d mtlDevice) newLibraryWithSource(src string, safeMath, preserveInvariance bool) (mtlLibrary, *mtlError) {
	var (
		lib  mtlLibrary
		merr *mtlError
	)
	withAutoreleasePool(func() {
		source := nsString(src)
		if source == 0 {
			merr = packageError("the shader source is not valid UTF-8")
			return
		}
		defer release(source)
		opts := objc.ID(msgSend(objc.ID(classMTLCompileOptions), selNew))
		defer release(opts)
		msgSend(opts, selSetLanguageVersion, mtlLanguageVersion2_1)
		if safeMath {
			if respondsToSelector(opts, selSetMathMode) {
				msgSend(opts, selSetMathMode, mtlMathModeSafe)
				msgSend(opts, selSetMathFloatingPointFunctions, mtlMathFloatingPointFunctionsPrecise)
			} else {
				msgSend(opts, selSetFastMathEnabled, 0)
			}
		}
		if preserveInvariance && respondsToSelector(opts, selSetPreserveInvariance) {
			msgSend(opts, selSetPreserveInvariance, 1)
		}
		// The NSError that Metal stores here is autoreleased, so nsErrorInfo copies it inside the pool.
		var nsErr objc.ID
		id := objc.ID(msgSend(d.id, selNewLibraryWithSourceOptionsError,
			uintptr(source), uintptr(opts), uintptr(unsafe.Pointer(&nsErr))))
		if id == 0 {
			if merr = nsErrorInfo(nsErr); merr == nil {
				merr = &mtlError{
					domain:  mtlLibraryErrorDomain,
					code:    mtlLibraryErrorInternal,
					message: "the compiler returned no library and no error",
				}
			}
			return
		}
		lib = mtlLibrary{id}
	})
	return lib, merr
}

// mtlVertexAttribute describes one input of the vertex function.
type mtlVertexAttribute struct {
	index       int             // the number in [[attribute(index)]], 0 to 30
	format      mtlVertexFormat // layout of the element in the buffer
	offset      uintptr         // byte offset of the element in one vertex
	bufferIndex uintptr         // index of the vertex buffer in the buffer table of the vertex function
}

// mtlVertexBufferLayout describes how one vertex buffer steps.
type mtlVertexBufferLayout struct {
	bufferIndex  uintptr               // index in the buffer table of the vertex function
	stride       uintptr               // bytes between two elements, or mtlBufferLayoutStrideDynamic
	stepFunction mtlVertexStepFunction // constant, each vertex, or each stepRate instances
	stepRate     uintptr               // 0 for constant, 1 for each vertex, the divisor for instances
}

// mtlRenderPipelineColorAttachment is the format and the blend state of the color attachment. Every
// field is set as it is: a zero writeMask writes no channel.
type mtlRenderPipelineColorAttachment struct {
	pixelFormat                 mtlPixelFormat
	blendingEnabled             bool
	sourceRGBBlendFactor        mtlBlendFactor
	destinationRGBBlendFactor   mtlBlendFactor
	rgbBlendOperation           mtlBlendOperation
	sourceAlphaBlendFactor      mtlBlendFactor
	destinationAlphaBlendFactor mtlBlendFactor
	alphaBlendOperation         mtlBlendOperation
	writeMask                   mtlColorWriteMask
}

// mtlRenderPipelineDescriptor describes a render pipeline state of one color attachment.
type mtlRenderPipelineDescriptor struct {
	vertexFunction   mtlFunction
	fragmentFunction mtlFunction
	attributes       []mtlVertexAttribute
	layouts          []mtlVertexBufferLayout
	colorAttachment  mtlRenderPipelineColorAttachment
	// The format of the depth and the stencil attachment, or mtlPixelFormatInvalid for none. A texture
	// of mtlPixelFormatDepth32Float_Stencil8 is both, so both fields name it.
	depthAttachmentPixelFormat   mtlPixelFormat
	stencilAttachmentPixelFormat mtlPixelFormat
}

// newRenderPipelineState links the functions of desc and returns the pipeline state, which the caller
// releases. A failure returns the error of Metal.
//
// It leaves inputPrimitiveTopology unspecified, so one state draws points, lines, and triangles. A vertex
// function that writes [[point_size]] does not link with the topology of lines or of triangles.
func (d mtlDevice) newRenderPipelineState(desc *mtlRenderPipelineDescriptor) (mtlRenderPipelineState, *mtlError) {
	var (
		state mtlRenderPipelineState
		merr  *mtlError
	)
	withAutoreleasePool(func() {
		rpd := desc.new()
		defer release(rpd)
		var nsErr objc.ID
		id := objc.ID(msgSend(d.id, selNewRenderPipelineState, uintptr(rpd), uintptr(unsafe.Pointer(&nsErr))))
		if id == 0 {
			if merr = nsErrorInfo(nsErr); merr == nil {
				merr = packageError("the device returned no pipeline state and no error")
			}
			return
		}
		state = mtlRenderPipelineState{id}
	})
	return state, merr
}

// new returns a new MTLRenderPipelineDescriptor with the values of desc, which the caller releases.
func (desc *mtlRenderPipelineDescriptor) new() objc.ID {
	rpd := objc.ID(msgSend(objc.ID(classMTLRenderPipelineDescriptor), selNew))
	msgSend(rpd, selSetVertexFunction, uintptr(desc.vertexFunction.id))
	msgSend(rpd, selSetFragmentFunction, uintptr(desc.fragmentFunction.id))

	if len(desc.attributes) > 0 || len(desc.layouts) > 0 {
		vd := objc.ID(msgSend(objc.ID(classMTLVertexDescriptor), selNew))
		defer release(vd)
		attributes := objc.ID(msgSend(vd, selAttributes))
		for _, a := range desc.attributes {
			attribute := objc.ID(msgSend(attributes, selObjectAtIndexedSubscript, uintptr(a.index)))
			msgSend(attribute, selSetFormat, uintptr(a.format))
			msgSend(attribute, selSetOffset, a.offset)
			msgSend(attribute, selSetBufferIndex, a.bufferIndex)
		}
		layouts := objc.ID(msgSend(vd, selLayouts))
		for _, l := range desc.layouts {
			layout := objc.ID(msgSend(layouts, selObjectAtIndexedSubscript, l.bufferIndex))
			msgSend(layout, selSetStride, l.stride)
			msgSend(layout, selSetStepFunction, uintptr(l.stepFunction))
			msgSend(layout, selSetStepRate, l.stepRate)
		}
		msgSend(rpd, selSetVertexDescriptor, uintptr(vd))
	}

	c := &desc.colorAttachment
	color := objc.ID(msgSend(objc.ID(msgSend(rpd, selColorAttachments)), selObjectAtIndexedSubscript, 0))
	msgSend(color, selSetPixelFormat, uintptr(c.pixelFormat))
	msgSend(color, selSetBlendingEnabled, boolArg(c.blendingEnabled))
	msgSend(color, selSetSourceRGBBlendFactor, uintptr(c.sourceRGBBlendFactor))
	msgSend(color, selSetDestinationRGBBlendFactor, uintptr(c.destinationRGBBlendFactor))
	msgSend(color, selSetRgbBlendOperation, uintptr(c.rgbBlendOperation))
	msgSend(color, selSetSourceAlphaBlendFactor, uintptr(c.sourceAlphaBlendFactor))
	msgSend(color, selSetDestinationAlphaBlendFactor, uintptr(c.destinationAlphaBlendFactor))
	msgSend(color, selSetAlphaBlendOperation, uintptr(c.alphaBlendOperation))
	msgSend(color, selSetWriteMask, uintptr(c.writeMask))
	msgSend(rpd, selSetDepthAttachmentPixelFormat, uintptr(desc.depthAttachmentPixelFormat))
	msgSend(rpd, selSetStencilAttachmentPixelFormat, uintptr(desc.stencilAttachmentPixelFormat))
	return rpd
}

// mtlStencilDescriptor is the stencil test of one face. Every field is set as it is: the zero value never
// passes and has empty masks.
type mtlStencilDescriptor struct {
	stencilCompareFunction    mtlCompareFunction
	stencilFailureOperation   mtlStencilOperation // the stencil test fails
	depthFailureOperation     mtlStencilOperation // the stencil test passes and the depth test fails
	depthStencilPassOperation mtlStencilOperation // both tests pass
	readMask                  uint32              // mask of the reference and the stored value in the compare
	writeMask                 uint32              // bits of the stored value that an operation changes
}

// mtlDepthStencilDescriptor describes a depth and stencil state. Every field is set as it is, so the
// zero value fails the depth test of every fragment. No depth test is mtlCompareFunctionAlways with
// depthWriteEnabled false. A nil face has no stencil test.
type mtlDepthStencilDescriptor struct {
	depthCompareFunction mtlCompareFunction
	depthWriteEnabled    bool
	frontFaceStencil     *mtlStencilDescriptor
	backFaceStencil      *mtlStencilDescriptor
}

// newDepthStencilState returns a new depth and stencil state, which the caller releases.
func (d mtlDevice) newDepthStencilState(desc *mtlDepthStencilDescriptor) mtlDepthStencilState {
	var state mtlDepthStencilState
	withAutoreleasePool(func() {
		dsd := objc.ID(msgSend(objc.ID(classMTLDepthStencilDescriptor), selNew))
		defer release(dsd)
		msgSend(dsd, selSetDepthCompareFunction, uintptr(desc.depthCompareFunction))
		msgSend(dsd, selSetDepthWriteEnabled, boolArg(desc.depthWriteEnabled))
		setFace := func(sel objc.SEL, f *mtlStencilDescriptor) {
			if f == nil {
				return
			}
			// The descriptor copies the face, so the face is released here.
			sd := objc.ID(msgSend(objc.ID(classMTLStencilDescriptor), selNew))
			defer release(sd)
			msgSend(sd, selSetStencilCompareFunction, uintptr(f.stencilCompareFunction))
			msgSend(sd, selSetStencilFailureOperation, uintptr(f.stencilFailureOperation))
			msgSend(sd, selSetDepthFailureOperation, uintptr(f.depthFailureOperation))
			msgSend(sd, selSetDepthStencilPassOperation, uintptr(f.depthStencilPassOperation))
			msgSend(sd, selSetReadMask, uintptr(f.readMask))
			msgSend(sd, selSetWriteMask, uintptr(f.writeMask))
			msgSend(dsd, sel, uintptr(sd))
		}
		setFace(selSetFrontFaceStencil, desc.frontFaceStencil)
		setFace(selSetBackFaceStencil, desc.backFaceStencil)
		state = mtlDepthStencilState{objc.ID(msgSend(d.id, selNewDepthStencilState, uintptr(dsd)))}
	})
	return state
}

// mtlSamplerDescriptor describes a sampler state. Every field is set as it is. The zero value reads the
// nearest texel of level 0 and clamps to the edge.
type mtlSamplerDescriptor struct {
	minFilter, magFilter                     mtlSamplerMinMagFilter
	mipFilter                                mtlSamplerMipFilter
	sAddressMode, tAddressMode, rAddressMode mtlSamplerAddressMode
	borderColor                              mtlSamplerBorderColor // of mtlSamplerAddressModeClampToBorderColor
	lodMinClamp, lodMaxClamp                 float32               // range of the level of detail
	maxAnisotropy                            uintptr               // 1 to 16; 0 is 1
}

// newSamplerState returns a new sampler state, which the caller releases.
func (d mtlDevice) newSamplerState(desc *mtlSamplerDescriptor) mtlSamplerState {
	var state mtlSamplerState
	withAutoreleasePool(func() {
		sd := objc.ID(msgSend(objc.ID(classMTLSamplerDescriptor), selNew))
		defer release(sd)
		msgSend(sd, selSetMinFilter, uintptr(desc.minFilter))
		msgSend(sd, selSetMagFilter, uintptr(desc.magFilter))
		msgSend(sd, selSetMipFilter, uintptr(desc.mipFilter))
		msgSend(sd, selSetSAddressMode, uintptr(desc.sAddressMode))
		msgSend(sd, selSetTAddressMode, uintptr(desc.tAddressMode))
		msgSend(sd, selSetRAddressMode, uintptr(desc.rAddressMode))
		msgSend(sd, selSetBorderColor, uintptr(desc.borderColor))
		sendFloat32(sd, selSetLodMinClamp, desc.lodMinClamp)
		sendFloat32(sd, selSetLodMaxClamp, desc.lodMaxClamp)
		msgSend(sd, selSetMaxAnisotropy, max(desc.maxAnisotropy, 1))
		state = mtlSamplerState{objc.ID(msgSend(d.id, selNewSamplerState, uintptr(sd)))}
	})
	return state
}

// mtlCommandQueue is an id<MTLCommandQueue>. It runs its command buffers in the order of their commits.
type mtlCommandQueue struct {
	id objc.ID
}

// release drops the reference of the caller to the queue.
func (q mtlCommandQueue) release() { release(q.id) }

// commandBuffer returns a new command buffer, which the caller owns and releases. The caller can release
// it after the commit: Metal keeps a committed command buffer alive until it completed. A command buffer
// keeps the resources that it uses alive.
//
// Metal returns the command buffer autoreleased. commandBuffer retains it and drains the pool, so the
// reference of the caller is the only one that the call leaves.
func (q mtlCommandQueue) commandBuffer() mtlCommandBuffer {
	var cb mtlCommandBuffer
	withAutoreleasePool(func() {
		cb.id = retain(objc.ID(msgSend(q.id, selCommandBuffer)))
	})
	return cb
}

// mtlCommandBuffer is an id<MTLCommandBuffer>, the commands of one commit.
type mtlCommandBuffer struct {
	id objc.ID
}

// release drops the reference of the caller to the command buffer.
func (cb mtlCommandBuffer) release() { release(cb.id) }

// commit hands the command buffer to the GPU. Every encoder of it ended before.
func (cb mtlCommandBuffer) commit() { msgSend(cb.id, selCommit) }

// waitUntilCompleted blocks until the GPU ran the committed command buffer.
func (cb mtlCommandBuffer) waitUntilCompleted() { msgSend(cb.id, selWaitUntilComplete) }

// status returns how far the command buffer is.
func (cb mtlCommandBuffer) status() mtlCommandBufferStatus {
	return mtlCommandBufferStatus(msgSend(cb.id, selStatus))
}

// err returns the error of a command buffer whose status is mtlCommandBufferStatusError, or nil.
func (cb mtlCommandBuffer) err() *mtlError {
	var merr *mtlError
	withAutoreleasePool(func() {
		merr = nsErrorInfo(objc.ID(msgSend(cb.id, selError)))
	})
	return merr
}

// mtlRenderPassAttachment is one attachment of a render pass. A nil texture is no attachment.
type mtlRenderPassAttachment struct {
	texture     mtlTexture
	loadAction  mtlLoadAction
	storeAction mtlStoreAction
}

// mtlRenderPassDescriptor describes the attachments of a render pass. A clear value counts only when
// the load action of its attachment is mtlLoadActionClear. A texture of
// mtlPixelFormatDepth32Float_Stencil8 is the depth and the stencil attachment.
type mtlRenderPassDescriptor struct {
	color        mtlRenderPassAttachment
	clearColor   mtlClearColor
	depth        mtlRenderPassAttachment
	clearDepth   float64
	stencil      mtlRenderPassAttachment
	clearStencil uint32
}

// renderCommandEncoder returns a new render command encoder of the pass, which the caller owns. The
// caller calls endEncoding and then release, before it makes the next encoder of the command buffer and
// before the commit. The textures of the pass stay alive through the command buffer.
//
// Metal returns the encoder autoreleased. renderCommandEncoder retains it and drains the pool, like
// mtlCommandQueue.commandBuffer.
func (cb mtlCommandBuffer) renderCommandEncoder(desc *mtlRenderPassDescriptor) mtlRenderCommandEncoder {
	var enc mtlRenderCommandEncoder
	withAutoreleasePool(func() {
		rpd := objc.ID(msgSend(objc.ID(classMTLRenderPassDescriptor), selNew))
		defer release(rpd)
		attach := func(a objc.ID, d *mtlRenderPassAttachment) bool {
			if d.texture.id == 0 {
				return false
			}
			msgSend(a, selSetTexture, uintptr(d.texture.id))
			msgSend(a, selSetLoadAction, uintptr(d.loadAction))
			msgSend(a, selSetStoreAction, uintptr(d.storeAction))
			return d.loadAction == mtlLoadActionClear
		}
		color := objc.ID(msgSend(objc.ID(msgSend(rpd, selColorAttachments)), selObjectAtIndexedSubscript, 0))
		if attach(color, &desc.color) {
			setClearColor(color, desc.clearColor)
		}
		depth := objc.ID(msgSend(rpd, selDepthAttachment))
		if attach(depth, &desc.depth) {
			setClearDepth(depth, desc.clearDepth)
		}
		stencil := objc.ID(msgSend(rpd, selStencilAttachment))
		if attach(stencil, &desc.stencil) {
			msgSend(stencil, selSetClearStencil, uintptr(desc.clearStencil))
		}
		enc.id = retain(objc.ID(msgSend(cb.id, selRenderCommandEncoder, uintptr(rpd))))
	})
	return enc
}

// blitCommandEncoder returns a new blit command encoder, which the caller owns. The caller calls
// endEncoding and then release, before it makes the next encoder of the command buffer and before the
// commit.
//
// Metal returns the encoder autoreleased. blitCommandEncoder retains it and drains the pool, like
// mtlCommandQueue.commandBuffer.
func (cb mtlCommandBuffer) blitCommandEncoder() mtlBlitCommandEncoder {
	var enc mtlBlitCommandEncoder
	withAutoreleasePool(func() {
		enc.id = retain(objc.ID(msgSend(cb.id, selBlitCommandEncoder)))
	})
	return enc
}

// mtlBuffer is an id<MTLBuffer>.
type mtlBuffer struct {
	id objc.ID
}

// release drops the reference of the caller to the buffer.
func (b mtlBuffer) release() { release(b.id) }

// length returns the size of the buffer in bytes.
func (b mtlBuffer) length() uintptr { return msgSend(b.id, selLength) }

// contents returns the address of the bytes of a buffer of mtlStorageModeShared, which is not Go
// memory. The address is valid until the last release. Only a shared buffer has contents to use: Metal
// documents nil for a buffer of mtlStorageModePrivate, and Apple silicon returns an address for it all
// the same, which the CPU must not read or write.
func (b mtlBuffer) contents() unsafe.Pointer {
	return ptrOf(msgSend(b.id, selContents))
}

// bytes returns the contents of a buffer of mtlStorageModeShared as a slice, or nil when Metal returns no
// address. The slice is valid until the last release of the buffer.
func (b mtlBuffer) bytes() []byte {
	p := b.contents()
	if p == nil {
		return nil
	}
	return unsafe.Slice((*byte)(p), b.length())
}

// mtlTexture is an id<MTLTexture>.
type mtlTexture struct {
	id objc.ID
}

// release drops the reference of the caller to the texture.
func (t mtlTexture) release() { release(t.id) }

// width returns the width of the texture in texels.
func (t mtlTexture) width() int { return int(msgSend(t.id, selWidth)) }

// height returns the height of the texture in texels.
func (t mtlTexture) height() int { return int(msgSend(t.id, selHeight)) }

// pixelFormat returns the format of the texels.
func (t mtlTexture) pixelFormat() mtlPixelFormat {
	return mtlPixelFormat(msgSend(t.id, selPixelFormat))
}

// newTextureViewWithSwizzle returns a view of the texture with the format and the channel sources, which
// the caller releases. The view shares the texels of the texture and keeps it alive. A view of another
// format needs mtlTextureUsagePixelFormatView on the texture; a view of the same format does not.
//
// A shader reads a view where it reads the texture. A render target cannot have a swizzle of its own, so
// the view is how a shader reads a depth target as (D, 0, 0, 1).
func (t mtlTexture) newTextureViewWithSwizzle(format mtlPixelFormat, swizzle mtlTextureSwizzleChannels) mtlTexture {
	return mtlTexture{t.newTextureView(format, mtlTextureType2D, nsRange{length: 1}, nsRange{length: 1}, swizzle)}
}

// checkTransfer returns an error unless p holds the rows of the region with bytesPerRow.
func checkTransfer(p []byte, bytesPerRow int, region mtlRegion) error {
	if region.size.depth != 1 {
		return fmt.Errorf("metal: the depth of the region is %d, not 1", region.size.depth)
	}
	if bytesPerRow <= 0 {
		return fmt.Errorf("metal: the row has %d bytes", bytesPerRow)
	}
	if want := uint64(region.size.height) * uint64(bytesPerRow); uint64(len(p)) < want {
		return fmt.Errorf("metal: the region needs %d bytes, the slice has %d", want, len(p))
	}
	return nil
}

// replaceRegion copies rows of bytesPerRow bytes from p to the region of level 0. The texture is not of
// mtlStorageModePrivate. p holds bytesPerRow bytes for each row of the region.
func (t mtlTexture) replaceRegion(region mtlRegion, p []byte, bytesPerRow int) error {
	if err := checkTransfer(p, bytesPerRow, region); err != nil {
		return err
	}
	if region.size.width == 0 || region.size.height == 0 {
		return nil
	}
	t.replaceRegionBytes(region, 0, unsafe.Pointer(&p[0]), uintptr(bytesPerRow))
	return nil
}

// getBytes copies the region of level 0 to p in rows of bytesPerRow bytes. The texture is not of
// mtlStorageModePrivate, and the GPU finished every command that writes it. p holds bytesPerRow bytes for
// each row of the region.
func (t mtlTexture) getBytes(p []byte, bytesPerRow int, region mtlRegion) error {
	if err := checkTransfer(p, bytesPerRow, region); err != nil {
		return err
	}
	if region.size.width == 0 || region.size.height == 0 {
		return nil
	}
	t.getBytesRegion(unsafe.Pointer(&p[0]), uintptr(bytesPerRow), region, 0)
	return nil
}

// mtlLibrary is an id<MTLLibrary>, compiled functions.
type mtlLibrary struct {
	id objc.ID
}

// release drops the reference of the caller to the library.
func (l mtlLibrary) release() { release(l.id) }

// newFunctionWithName returns the function of the name, which the caller releases. Its id is nil when the
// library has no function of the name.
func (l mtlLibrary) newFunctionWithName(name string) mtlFunction {
	n := nsString(name)
	if n == 0 {
		return mtlFunction{}
	}
	defer release(n)
	return mtlFunction{objc.ID(msgSend(l.id, selNewFunctionWithName, uintptr(n)))}
}

// mtlFunction is an id<MTLFunction>, one entry point of a library.
type mtlFunction struct {
	id objc.ID
}

// release drops the reference of the caller to the function.
func (f mtlFunction) release() { release(f.id) }

// mtlRenderPipelineState is an id<MTLRenderPipelineState>.
type mtlRenderPipelineState struct {
	id objc.ID
}

// release drops the reference of the caller to the pipeline state.
func (s mtlRenderPipelineState) release() { release(s.id) }

// mtlDepthStencilState is an id<MTLDepthStencilState>.
type mtlDepthStencilState struct {
	id objc.ID
}

// release drops the reference of the caller to the state.
func (s mtlDepthStencilState) release() { release(s.id) }

// mtlSamplerState is an id<MTLSamplerState>.
type mtlSamplerState struct {
	id objc.ID
}

// release drops the reference of the caller to the state.
func (s mtlSamplerState) release() { release(s.id) }

// mtlRenderCommandEncoder is an id<MTLRenderCommandEncoder>. It encodes the draws of one render pass.
//
// The encoder keeps no state of an earlier encoder: a new one has no pipeline state, a viewport of the
// whole target, no scissor, no culling, and clockwise front faces.
//
// The methods with a struct, a double, or more arguments than the registers hold are in
// structarg_darwin_arm64.go and structarg_darwin_amd64.go: setViewport, setScissorRect,
// setVertexBufferWithStride, drawPrimitives, and drawIndexedPrimitives.
type mtlRenderCommandEncoder struct {
	id objc.ID
}

// release drops the reference of the caller to the encoder. endEncoding ran before.
func (e mtlRenderCommandEncoder) release() { release(e.id) }

// endEncoding ends the render pass. The encoder takes no command after it.
func (e mtlRenderCommandEncoder) endEncoding() { msgSend(e.id, selEndEncoding) }

// setRenderPipelineState sets the pipeline state of the next draws.
func (e mtlRenderCommandEncoder) setRenderPipelineState(s mtlRenderPipelineState) {
	msgSend(e.id, selSetRenderPipelineState, uintptr(s.id))
}

// setDepthStencilState sets the depth and stencil tests of the next draws.
func (e mtlRenderCommandEncoder) setDepthStencilState(s mtlDepthStencilState) {
	msgSend(e.id, selSetDepthStencilState, uintptr(s.id))
}

// setStencilReferenceValue sets the stencil reference of both faces.
func (e mtlRenderCommandEncoder) setStencilReferenceValue(ref uint32) {
	msgSend(e.id, selSetStencilReferenceValue, uintptr(ref))
}

// setStencilReferenceValues sets the stencil reference of the front faces and of the back faces.
func (e mtlRenderCommandEncoder) setStencilReferenceValues(front, back uint32) {
	msgSend(e.id, selSetStencilReferenceValues, uintptr(front), uintptr(back))
}

// setCullMode sets which faces the next draws drop.
func (e mtlRenderCommandEncoder) setCullMode(m mtlCullMode) {
	msgSend(e.id, selSetCullMode, uintptr(m))
}

// setFrontFacingWinding sets the vertex order of a front face.
func (e mtlRenderCommandEncoder) setFrontFacingWinding(w mtlWinding) {
	msgSend(e.id, selSetFrontFacingWinding, uintptr(w))
}

// setBlendColor sets the constant color of the blend factors.
func (e mtlRenderCommandEncoder) setBlendColor(red, green, blue, alpha float32) {
	sendFloat32x4(e.id, selSetBlendColor, red, green, blue, alpha)
}

// setVertexBuffer binds a buffer to an index of the buffer table of the vertex function. A buffer whose
// layout has mtlBufferLayoutStrideDynamic takes setVertexBufferWithStride instead.
func (e mtlRenderCommandEncoder) setVertexBuffer(b mtlBuffer, offset, index int) {
	msgSend(e.id, selSetVertexBuffer, uintptr(b.id), uintptr(offset), uintptr(index))
}

// setVertexBufferOffset changes the offset of the buffer that is bound to the index.
func (e mtlRenderCommandEncoder) setVertexBufferOffset(offset, index int) {
	msgSend(e.id, selSetVertexBufferOffset, uintptr(offset), uintptr(index))
}

// setVertexBufferOffsetWithStride changes the offset and the stride of the buffer that is bound to the
// index, whose layout has mtlBufferLayoutStrideDynamic.
func (e mtlRenderCommandEncoder) setVertexBufferOffsetWithStride(offset, stride, index int) {
	msgSend(e.id, selSetVertexBufferOffsetStride, uintptr(offset), uintptr(stride), uintptr(index))
}

// setVertexTexture binds a texture to an index of the texture table of the vertex function. A nil
// texture empties the index.
func (e mtlRenderCommandEncoder) setVertexTexture(t mtlTexture, index int) {
	msgSend(e.id, selSetVertexTexture, uintptr(t.id), uintptr(index))
}

// setVertexSamplerState binds a sampler to an index of the sampler table of the vertex function.
func (e mtlRenderCommandEncoder) setVertexSamplerState(s mtlSamplerState, index int) {
	msgSend(e.id, selSetVertexSamplerState, uintptr(s.id), uintptr(index))
}

// setFragmentBuffer binds a buffer to an index of the buffer table of the fragment function.
func (e mtlRenderCommandEncoder) setFragmentBuffer(b mtlBuffer, offset, index int) {
	msgSend(e.id, selSetFragmentBuffer, uintptr(b.id), uintptr(offset), uintptr(index))
}

// setFragmentBufferOffset changes the offset of the buffer that is bound to the index.
func (e mtlRenderCommandEncoder) setFragmentBufferOffset(offset, index int) {
	msgSend(e.id, selSetFragmentBufferOffset, uintptr(offset), uintptr(index))
}

// setFragmentTexture binds a texture to an index of the texture table of the fragment function. A nil
// texture empties the index.
func (e mtlRenderCommandEncoder) setFragmentTexture(t mtlTexture, index int) {
	msgSend(e.id, selSetFragmentTexture, uintptr(t.id), uintptr(index))
}

// setFragmentSamplerState binds a sampler to an index of the sampler table of the fragment function.
func (e mtlRenderCommandEncoder) setFragmentSamplerState(s mtlSamplerState, index int) {
	msgSend(e.id, selSetFragmentSamplerState, uintptr(s.id), uintptr(index))
}

// mtlBlitCommandEncoder is an id<MTLBlitCommandEncoder>. It encodes copies between buffers and textures.
//
// The copies with an origin or a size, and fillBuffer, are in structarg_darwin_arm64.go and
// structarg_darwin_amd64.go.
type mtlBlitCommandEncoder struct {
	id objc.ID
}

// release drops the reference of the caller to the encoder. endEncoding ran before.
func (e mtlBlitCommandEncoder) release() { release(e.id) }

// endEncoding ends the encoder. It takes no command after it.
func (e mtlBlitCommandEncoder) endEncoding() { msgSend(e.id, selEndEncoding) }

// copyFromBufferToBuffer copies size bytes between two buffers.
func (e mtlBlitCommandEncoder) copyFromBufferToBuffer(src mtlBuffer, srcOffset int, dst mtlBuffer, dstOffset, size int) {
	msgSend(e.id, selCopyFromBufferToBuffer, uintptr(src.id), uintptr(srcOffset), uintptr(dst.id), uintptr(dstOffset), uintptr(size))
}

// synchronizeTexture copies the GPU copy of a texture of mtlStorageModeManaged to its CPU copy, so
// getBytes reads what the GPU wrote. Only a texture of mtlStorageModeManaged takes it.
func (e mtlBlitCommandEncoder) synchronizeTexture(t mtlTexture) {
	msgSend(e.id, selSynchronizeResource, uintptr(t.id))
}
