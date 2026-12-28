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

package gpu3dtest

import (
	"fmt"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// Entry points of each shader of the suite, in both languages. The Metal Shading Language reserves the name
// main, so no shader uses it.
const (
	vertexEntry   = "vs_main"
	fragmentEntry = "fs_main"
)

// shaderSet holds the shaders of the suite in one language. Each vertex shader reads a 2D position at
// slot 0 and an RGB color at slot 1, and each fragment shader gets the color and the position of its pixel.
// A shader follows the bindings that the decoder gives its own shaders: the constants of the vertex stage
// are buffer 16 in MSL and b0 in HLSL, the constants of the fragment stage are buffer 0 and b0, and
// texture u and sampler u of a stage are unit u.
type shaderSet struct {
	// plainVS passes the position on with the depth 0, and the color.
	plainVS string
	// depthVS is plainVS with the depth of the first float of the vertex constants.
	depthVS string
	// colorFS returns the color of the vertex with the alpha 1.
	colorFS string
	// constantFS returns the first vector of the fragment constants.
	constantFS string
	// tableFS returns vector 64*y+x of 4096 vectors of fragment constants for the pixel (x, y).
	tableFS string
	// sampleFS samples texture 0 with sampler 0. The coordinates run from 0 to 1 over a target of 64 pixels.
	sampleFS string
	// wideFS samples texture 1 with sampler 1. The coordinates run from -0.5 to 1.5 over a target of 64
	// pixels, so a texture of 4 texels covers the pixels 16 to 47, with 8 pixels for each texel.
	wideFS string
}

// shadersFor returns the shaders in the language of a device.
func shadersFor(lang gpu3d.ShaderLanguage) (shaderSet, error) {
	switch lang {
	case gpu3d.ShaderHLSL:
		return hlslShaders, nil
	case gpu3d.ShaderMSL:
		return mslShaders, nil
	}
	return shaderSet{}, fmt.Errorf("gpu3dtest: the suite has no shaders in the shader language %d", lang)
}

// hlslIO declares the input and the output of each HLSL vertex shader. The output is the input of each
// fragment shader.
const hlslIO = `
struct VSIn {
	float2 pos : LOC0;
	float3 col : LOC1;
};

struct VSOut {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};
`

var hlslShaders = shaderSet{
	plainVS: hlslIO + `
VSOut vs_main(VSIn i) {
	VSOut o;
	o.pos = float4(i.pos, 0.0, 1.0);
	o.col = i.col;
	return o;
}
`,
	depthVS: hlslIO + `
cbuffer VSConstants : register(b0) {
	float4 zc;
};

VSOut vs_main(VSIn i) {
	VSOut o;
	o.pos = float4(i.pos, zc.x, 1.0);
	o.col = i.col;
	return o;
}
`,
	colorFS: hlslIO + `
float4 fs_main(VSOut i) : SV_Target {
	return float4(i.col, 1.0);
}
`,
	constantFS: hlslIO + `
cbuffer FSConstants : register(b0) {
	float4 tint;
};

float4 fs_main(VSOut i) : SV_Target {
	return tint;
}
`,
	tableFS: hlslIO + `
cbuffer FSConstants : register(b0) {
	float4 c[4096];
};

float4 fs_main(VSOut i) : SV_Target {
	int idx = (int)i.pos.y * 64 + (int)i.pos.x;
	return c[idx];
}
`,
	sampleFS: hlslIO + `
Texture2D<float4> tex0 : register(t0);
SamplerState samp0 : register(s0);

float4 fs_main(VSOut i) : SV_Target {
	return tex0.Sample(samp0, i.pos.xy / 64.0);
}
`,
	wideFS: hlslIO + `
Texture2D<float4> tex1 : register(t1);
SamplerState samp1 : register(s1);

float4 fs_main(VSOut i) : SV_Target {
	return tex1.Sample(samp1, i.pos.xy / 32.0 - 0.5);
}
`,
}

// mslIO declares the input and the output of each MSL vertex shader. The output is the input of each
// fragment shader.
const mslIO = `#include <metal_stdlib>

using namespace metal;

struct VSIn {
    float2 pos [[attribute(0)]];
    float3 col [[attribute(1)]];
};

struct VSOut {
    float4 pos [[position]];
    float3 col [[user(loc0)]];
};
`

var mslShaders = shaderSet{
	plainVS: mslIO + `
vertex VSOut vs_main(VSIn i [[stage_in]]) {
    VSOut o;
    o.pos = float4(i.pos, 0.0, 1.0);
    o.col = i.col;
    return o;
}
`,
	depthVS: mslIO + `
struct VSConstants {
    float4 zc;
};

vertex VSOut vs_main(VSIn i [[stage_in]], constant VSConstants& vc [[buffer(16)]]) {
    VSOut o;
    o.pos = float4(i.pos, vc.zc.x, 1.0);
    o.col = i.col;
    return o;
}
`,
	colorFS: mslIO + `
fragment float4 fs_main(VSOut i [[stage_in]]) {
    return float4(i.col, 1.0);
}
`,
	constantFS: mslIO + `
struct FSConstants {
    float4 tint;
};

fragment float4 fs_main(VSOut i [[stage_in]], constant FSConstants& fc [[buffer(0)]]) {
    return fc.tint;
}
`,
	tableFS: mslIO + `
struct FSConstants {
    float4 c[4096];
};

fragment float4 fs_main(VSOut i [[stage_in]], constant FSConstants& fc [[buffer(0)]]) {
    int idx = int(i.pos.y) * 64 + int(i.pos.x);
    return fc.c[idx];
}
`,
	sampleFS: mslIO + `
fragment float4 fs_main(VSOut i [[stage_in]], texture2d<float> tex0 [[texture(0)]], sampler samp0 [[sampler(0)]]) {
    return tex0.sample(samp0, i.pos.xy / 64.0);
}
`,
	wideFS: mslIO + `
fragment float4 fs_main(VSOut i [[stage_in]], texture2d<float> tex1 [[texture(1)]], sampler samp1 [[sampler(1)]]) {
    return tex1.sample(samp1, i.pos.xy / 32.0 - 0.5);
}
`,
}
