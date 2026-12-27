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

// This file has no platform suffix so that the HLSL quad-expansion vertex shader
// signature can be verified against naga's HLSL output on every platform.

package directx

import "fmt"

const quadVertexEntryPoint = "ggfx_quad_vertex"

// quadVertexShaderHLSL returns the SM 5.0 HLSL vertex shader that expands one 48-byte
// per-instance graphics.QuadInstance (3 float4 attributes at LOC0..LOC2) into 6 triangle-list
// vertices via SV_VertexID (0..5), emitting an output signature identical to naga's HLSL
// translation of prelude's GgfxVertexOut (LOC0 src_pos, LOC1 color, LOC2 custom, SV_Position).
//
// In GgfxInternal, projection begins at dword 8 + 12*textureCount, i.e. float4 register
// 2 + 3*textureCount (c14 = byte offset 224 when textureCount == 4). Because WGSL stores
// matrices column-major, naga declares uniform matrices as row_major float4x4 and multiplies
// with mul(vec, mat).
func quadVertexShaderHLSL(textureCount int) string {
	padVec4s := 2 + 3*textureCount
	return fmt.Sprintf(`cbuffer ggfx_internal : register(b0) {
    float4 _pad[%d];
    row_major float4x4 projection;
};

struct GgfxQuadIn {
    float4 dst_rect : LOC0;
    float4 src_rect : LOC1;
    float4 color : LOC2;
    uint vid : SV_VertexID;
};

struct GgfxQuadOut {
    float2 src_pos : LOC0;
    float4 color : LOC1;
    float4 custom : LOC2;
    float4 position : SV_Position;
};

GgfxQuadOut %s(GgfxQuadIn input) {
    static const uint cornerIdx[6] = { 0u, 1u, 2u, 1u, 2u, 3u };
    uint c = cornerIdx[input.vid];
    bool right = (c & 1u) != 0u;
    bool bottom = (c & 2u) != 0u;
    float2 dst_pos = float2(
        right ? input.dst_rect.z : input.dst_rect.x,
        bottom ? input.dst_rect.w : input.dst_rect.y
    );
    float2 src_pos = float2(
        right ? input.src_rect.z : input.src_rect.x,
        bottom ? input.src_rect.w : input.src_rect.y
    );
    GgfxQuadOut output;
    output.position = mul(float4(dst_pos, 0.0, 1.0), projection);
    output.src_pos = src_pos;
    output.color = input.color;
    output.custom = float4(0.0, 0.0, 0.0, 0.0);
    return output;
}
`, padVec4s, quadVertexEntryPoint)
}
