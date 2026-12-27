// Copyright 2022 The Ebitengine Authors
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

//go:build !playstation5

package gl

const (
	ALWAYS                          = 0x0207
	ARRAY_BUFFER                    = 0x8892
	BACK                            = 0x0405
	UNIFORM_BUFFER                  = 0x8A11
	UNIFORM_BUFFER_OFFSET_ALIGNMENT = 0x8A34
	INVALID_INDEX                   = 0xFFFFFFFF
	BLEND                           = 0x0BE2
	CCW                             = 0x0901
	CLAMP_TO_EDGE                   = 0x812F
	COLOR_ATTACHMENT0               = 0x8CE0
	COLOR_BUFFER_BIT                = 0x4000
	CULL_FACE                       = 0x0B44
	CW                              = 0x0900
	DEPTH_ATTACHMENT                = 0x8D00
	DEPTH_BUFFER_BIT                = 0x0100
	DEPTH_COMPONENT                 = 0x1902
	DEPTH_COMPONENT32F              = 0x8CAC
	DEPTH_TEST                      = 0x0B71
	DST_ALPHA                       = 0x0304
	DST_COLOR                       = 0x0306
	DYNAMIC_DRAW                    = 0x88E8
	ELEMENT_ARRAY_BUFFER            = 0x8893
	EQUAL                           = 0x0202
	FALSE                           = 0
	FLOAT                           = 0x1406
	FRAGMENT_SHADER                 = 0x8B30
	FRAMEBUFFER                     = 0x8D40
	FRAMEBUFFER_BINDING             = 0x8CA6
	FRAMEBUFFER_COMPLETE            = 0x8CD5
	FRONT                           = 0x0404
	FUNC_ADD                        = 0x8006
	FUNC_REVERSE_SUBTRACT           = 0x800b
	FUNC_SUBTRACT                   = 0x800a
	GEQUAL                          = 0x0206
	GREATER                         = 0x0204
	INFO_LOG_LENGTH                 = 0x8B84
	LEQUAL                          = 0x0203
	LESS                            = 0x0201
	LINK_STATUS                     = 0x8B82
	MAX                             = 0x8008
	MAJOR_VERSION                   = 0x821B
	MAX_TEXTURE_SIZE                = 0x0D33
	MIN                             = 0x8007
	MINOR_VERSION                   = 0x821C
	NEAREST                         = 0x2600
	NEVER                           = 0x0200
	NO_ERROR                        = 0
	NOTEQUAL                        = 0x0205
	ONE                             = 1
	ONE_MINUS_DST_ALPHA             = 0x0305
	ONE_MINUS_DST_COLOR             = 0x0307
	ONE_MINUS_SRC_ALPHA             = 0x0303
	ONE_MINUS_SRC_COLOR             = 0x0301
	PACK_ALIGNMENT                  = 0x0D05
	R8                              = 0x8229
	READ_FRAMEBUFFER                = 0x8CA8
	RED                             = 0x1903
	RGBA                            = 0x1908
	SCISSOR_TEST                    = 0x0C11
	SRC_ALPHA                       = 0x0302
	SRC_ALPHA_SATURATE              = 0x0308
	SRC_COLOR                       = 0x0300
	SYNC_GPU_COMMANDS_COMPLETE      = 0x9117
	TEXTURE0                        = 0x84C0
	TEXTURE_2D                      = 0x0DE1
	TEXTURE_MAG_FILTER              = 0x2800
	TEXTURE_MIN_FILTER              = 0x2801
	TEXTURE_SWIZZLE_A               = 0x8E45
	TEXTURE_SWIZZLE_B               = 0x8E44
	TEXTURE_SWIZZLE_G               = 0x8E43
	TEXTURE_SWIZZLE_R               = 0x8E42
	TEXTURE_WRAP_S                  = 0x2802
	TEXTURE_WRAP_T                  = 0x2803
	TIMEOUT_IGNORED                 = 0xFFFFFFFFFFFFFFFF
	TRIANGLES                       = 0x0004
	TRUE                            = 1
	UNPACK_ALIGNMENT                = 0x0CF5
	UNSIGNED_BYTE                   = 0x1401
	UNSIGNED_INT                    = 0x1405
	VERTEX_SHADER                   = 0x8B31
	ZERO                            = 0
)
