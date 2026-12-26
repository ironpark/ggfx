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

// Package proto holds the numbers of the virgl and vtest protocols and the
// command header of the virgl command stream.
//
// The numbers come from the headers in virgl/ref, except the resource targets,
// which the headers do not define. The tests compare each number of a header
// with that header.
package proto

import "fmt"

// Commands of the enum virgl_context_cmd, in the order of the header.
const (
	CmdNop                         = 0
	CmdCreateObject                = 1
	CmdBindObject                  = 2
	CmdDestroyObject               = 3
	CmdSetViewportState            = 4
	CmdSetFramebufferState         = 5
	CmdSetVertexBuffers            = 6
	CmdClear                       = 7
	CmdDrawVBO                     = 8
	CmdResourceInlineWrite         = 9
	CmdSetSamplerViews             = 10
	CmdSetIndexBuffer              = 11
	CmdSetConstantBuffer           = 12
	CmdSetStencilRef               = 13
	CmdSetBlendColor               = 14
	CmdSetScissorState             = 15
	CmdBlit                        = 16
	CmdResourceCopyRegion          = 17
	CmdBindSamplerStates           = 18
	CmdBeginQuery                  = 19
	CmdEndQuery                    = 20
	CmdGetQueryResult              = 21
	CmdSetPolygonStipple           = 22
	CmdSetClipState                = 23
	CmdSetSampleMask               = 24
	CmdSetStreamoutTargets         = 25
	CmdSetRenderCondition          = 26
	CmdSetUniformBuffer            = 27
	CmdSetSubCtx                   = 28
	CmdCreateSubCtx                = 29
	CmdDestroySubCtx               = 30
	CmdBindShader                  = 31
	CmdSetTessState                = 32
	CmdSetMinSamples               = 33
	CmdSetShaderBuffers            = 34
	CmdSetShaderImages             = 35
	CmdMemoryBarrier               = 36
	CmdLaunchGrid                  = 37
	CmdSetFramebufferStateNoAttach = 38
	CmdTextureBarrier              = 39
	CmdSetAtomicBuffers            = 40
	CmdSetDebugFlags               = 41
	CmdGetQueryResultQBO           = 42
	CmdTransfer3D                  = 43
	CmdEndTransfers                = 44
	CmdCopyTransfer3D              = 45
	CmdSetTweaks                   = 46
	CmdClearTexture                = 47
	CmdPipeResourceCreate          = 48
	CmdPipeResourceSetType         = 49
	CmdGetMemoryInfo               = 50
	CmdEmitStringMarker            = 51
	CmdLinkShader                  = 52
	CmdCreateVideoCodec            = 53
	CmdDestroyVideoCodec           = 54
	CmdCreateVideoBuffer           = 55
	CmdDestroyVideoBuffer          = 56
	CmdBeginFrame                  = 57
	CmdDecodeMacroblock            = 58
	CmdDecodeBitstream             = 59
	CmdEncodeBitstream             = 60
	CmdEndFrame                    = 61
	CmdClearSurface                = 62
)

// cmdNames holds the C name of each command without the prefix VIRGL_CCMD_.
// The position in the array is the command number.
var cmdNames = [...]string{
	"NOP",
	"CREATE_OBJECT",
	"BIND_OBJECT",
	"DESTROY_OBJECT",
	"SET_VIEWPORT_STATE",
	"SET_FRAMEBUFFER_STATE",
	"SET_VERTEX_BUFFERS",
	"CLEAR",
	"DRAW_VBO",
	"RESOURCE_INLINE_WRITE",
	"SET_SAMPLER_VIEWS",
	"SET_INDEX_BUFFER",
	"SET_CONSTANT_BUFFER",
	"SET_STENCIL_REF",
	"SET_BLEND_COLOR",
	"SET_SCISSOR_STATE",
	"BLIT",
	"RESOURCE_COPY_REGION",
	"BIND_SAMPLER_STATES",
	"BEGIN_QUERY",
	"END_QUERY",
	"GET_QUERY_RESULT",
	"SET_POLYGON_STIPPLE",
	"SET_CLIP_STATE",
	"SET_SAMPLE_MASK",
	"SET_STREAMOUT_TARGETS",
	"SET_RENDER_CONDITION",
	"SET_UNIFORM_BUFFER",
	"SET_SUB_CTX",
	"CREATE_SUB_CTX",
	"DESTROY_SUB_CTX",
	"BIND_SHADER",
	"SET_TESS_STATE",
	"SET_MIN_SAMPLES",
	"SET_SHADER_BUFFERS",
	"SET_SHADER_IMAGES",
	"MEMORY_BARRIER",
	"LAUNCH_GRID",
	"SET_FRAMEBUFFER_STATE_NO_ATTACH",
	"TEXTURE_BARRIER",
	"SET_ATOMIC_BUFFERS",
	"SET_DEBUG_FLAGS",
	"GET_QUERY_RESULT_QBO",
	"TRANSFER3D",
	"END_TRANSFERS",
	"COPY_TRANSFER3D",
	"SET_TWEAKS",
	"CLEAR_TEXTURE",
	"PIPE_RESOURCE_CREATE",
	"PIPE_RESOURCE_SET_TYPE",
	"GET_MEMORY_INFO",
	"EMIT_STRING_MARKER",
	"LINK_SHADER",
	"CREATE_VIDEO_CODEC",
	"DESTROY_VIDEO_CODEC",
	"CREATE_VIDEO_BUFFER",
	"DESTROY_VIDEO_BUFFER",
	"BEGIN_FRAME",
	"DECODE_MACROBLOCK",
	"DECODE_BITSTREAM",
	"ENCODE_BITSTREAM",
	"END_FRAME",
	"CLEAR_SURFACE",
}

// CmdName returns the C name of a command without the prefix VIRGL_CCMD_.
// It returns "command N" for a number that the header does not define.
func CmdName(cmd uint8) string {
	if int(cmd) < len(cmdNames) {
		return cmdNames[cmd]
	}
	return fmt.Sprintf("command %d", cmd)
}

// Object types of the enum virgl_object_type.
const (
	ObjectNull            = 0
	ObjectBlend           = 1
	ObjectRasterizer      = 2
	ObjectDSA             = 3
	ObjectShader          = 4
	ObjectVertexElements  = 5
	ObjectSamplerView     = 6
	ObjectSamplerState    = 7
	ObjectSurface         = 8
	ObjectQuery           = 9
	ObjectStreamoutTarget = 10
	ObjectMSAASurface     = 11
)

// objectNames holds the C name of each object type without the prefix
// VIRGL_OBJECT_. The position in the array is the object type.
var objectNames = [...]string{
	"NULL",
	"BLEND",
	"RASTERIZER",
	"DSA",
	"SHADER",
	"VERTEX_ELEMENTS",
	"SAMPLER_VIEW",
	"SAMPLER_STATE",
	"SURFACE",
	"QUERY",
	"STREAMOUT_TARGET",
	"MSAA_SURFACE",
}

// ObjectName returns the C name of an object type without the prefix VIRGL_OBJECT_.
// It returns "object N" for a number that the header does not define.
func ObjectName(obj uint8) string {
	if int(obj) < len(objectNames) {
		return objectNames[obj]
	}
	return fmt.Sprintf("object %d", obj)
}

// Shader stages of the enum virgl_shader_stage, in the Gallium order.
const (
	StageVertex      = 0
	StageFragment    = 1
	StageGeometry    = 2
	StageTessControl = 3
	StageTessEval    = 4
	StageCompute     = 5
)

// Resource targets. The virgl headers do not define these values.
const (
	TargetBuffer    = 0
	TargetTexture2D = 2
)

// Formats of the enum virgl_formats. The numbers are the header numbers.
const (
	FormatB8G8R8A8Unorm     = 1
	FormatB8G8R8X8Unorm     = 2
	FormatZ16Unorm          = 16
	FormatZ32Unorm          = 17
	FormatZ32Float          = 18
	FormatZ24UnormS8Uint    = 19
	FormatS8UintZ24Unorm    = 20
	FormatZ24X8Unorm        = 21
	FormatR32Float          = 28
	FormatR32G32Float       = 29
	FormatR32G32B32Float    = 30
	FormatR32G32B32A32Float = 31
	FormatR16G16Uscaled     = 53 // GL_UNSIGNED_SHORT with 2 components, not normalized
	FormatR8Unorm           = 64
	FormatR8G8B8A8Unorm     = 67
	FormatR16G16B16A16Float = 94 // number from the RES_CREATE of a GL_RGBA16F texture in testdata/limited/probe.stream
	FormatR8G8B8X8Unorm     = 134
)

// Bind flags of virgl_hw.h. Each value is the macro expression of the header.
const (
	BindDepthStencil          = 1 << 0
	BindRenderTarget          = 1 << 1
	BindSamplerView           = 1 << 3
	BindVertexBuffer          = 1 << 4
	BindIndexBuffer           = 1 << 5
	BindConstantBuffer        = 1 << 6
	BindDisplayTarget         = 1 << 7
	BindCommandArgs           = 1 << 8
	BindStreamOutput          = 1 << 11
	BindShaderBuffer          = 1 << 14
	BindQueryBuffer           = 1 << 15
	BindCursor                = 1 << 16
	BindCustom                = 1 << 17
	BindScanout               = 1 << 18
	BindStaging               = 1 << 19
	BindShared                = 1 << 20
	BindPreferEmulatedBGRA    = 1 << 21
	BindLinear                = 1 << 22
	BindSharedSubflags        = 0xff << 24
	BindMinigbmCameraWrite    = 1 << 24
	BindMinigbmCameraRead     = 1 << 25
	BindMinigbmHWVideoDecoder = 1 << 26
	BindMinigbmHWVideoEncoder = 1 << 27
	BindMinigbmSWReadOften    = 1 << 28
	BindMinigbmSWReadRarely   = 1 << 29
	BindMinigbmSWWriteOften   = 1 << 30
	BindMinigbmSWWriteRarely  = 1 << 31
	BindMinigbmProtected      = 0xf << 28
)

// Message IDs of vtest_protocol.h.
const (
	MsgGetCaps               = 1
	MsgResourceCreate        = 2
	MsgResourceUnref         = 3
	MsgTransferGet           = 4
	MsgTransferPut           = 5
	MsgSubmitCmd             = 6
	MsgResourceBusyWait      = 7
	MsgCreateRenderer        = 8
	MsgGetCaps2              = 9
	MsgPingProtocolVersion   = 10
	MsgProtocolVersion       = 11
	MsgResourceCreate2       = 12
	MsgTransferGet2          = 13
	MsgTransferPut2          = 14
	MsgGetParam              = 15
	MsgGetCapset             = 16
	MsgContextInit           = 17
	MsgResourceCreateBlob    = 18
	MsgSyncCreate            = 19
	MsgSyncUnref             = 20
	MsgSyncRead              = 21
	MsgSyncWrite             = 22
	MsgSyncWait              = 23
	MsgSubmitCmd2            = 24
	MsgDrmSyncCreate         = 25
	MsgDrmSyncDestroy        = 26
	MsgDrmSyncHandleToFd     = 27
	MsgDrmSyncFdToHandle     = 28
	MsgDrmSyncImportSyncFile = 29
	MsgDrmSyncExportSyncFile = 30
	MsgDrmSyncWait           = 31
	MsgDrmSyncReset          = 32
	MsgDrmSyncSignal         = 33
	MsgDrmSyncTimelineSignal = 34
	MsgDrmSyncTimelineWait   = 35
	MsgDrmSyncQuery          = 36
	MsgDrmSyncTransfer       = 37
	MsgResourceExportFd      = 38
)
