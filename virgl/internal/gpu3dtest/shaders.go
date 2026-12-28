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
	"sync"

	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/spirv"
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// Entry points of each shader of the suite, in each language. The Metal Shading Language reserves the name
// main, so no shader uses it.
const (
	vertexEntry   = "vs_main"
	fragmentEntry = "fs_main"
)

// shaderSet holds the shaders of the suite in one language. Each vertex shader reads a 2D position at
// slot 0 and an RGB color at slot 1, and each fragment shader gets the color and the position of its pixel.
// A shader follows the bindings that the decoder gives its own shaders: the constants of the vertex stage
// are buffer 16 in MSL and b0 in HLSL, the constants of the fragment stage are buffer 0 and b0, and
// texture u and sampler u of a stage are unit u. In SPIR-V, the vertex stage has the descriptor set 0 and the
// fragment stage has the descriptor set 1. In its set, the constants are the binding 0, the texture u is
// the binding 1 + 2u, and the sampler u is the binding 2 + 2u. A shader in SPIR-V holds the bytes of its
// module.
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
	case gpu3d.ShaderSPIRV:
		return spirvShaders()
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

// wgslIO declares the input and the output of each WGSL vertex shader. The output is the input of each
// fragment shader.
const wgslIO = `
struct VSIn {
	@location(0) pos: vec2<f32>,
	@location(1) col: vec3<f32>,
}

struct VSOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) col: vec3<f32>,
}
`

// wgslShaders holds the WGSL texts of the SPIR-V modules of the suite. No device compiles WGSL: spirvShaders
// translates each text. A text has the group 0, and the binding numbers of the decoder: 0 for the constants,
// 1 + 2u for the texture u, and 2 + 2u for the sampler u.
var wgslShaders = shaderSet{
	plainVS: wgslIO + `
@vertex
fn vs_main(i: VSIn) -> VSOut {
	var o: VSOut;
	o.pos = vec4<f32>(i.pos, 0.0, 1.0);
	o.col = i.col;
	return o;
}
`,
	depthVS: wgslIO + `
struct VSConstants {
	zc: vec4<f32>,
}

@group(0) @binding(0) var<uniform> vc: VSConstants;

@vertex
fn vs_main(i: VSIn) -> VSOut {
	var o: VSOut;
	o.pos = vec4<f32>(i.pos, vc.zc.x, 1.0);
	o.col = i.col;
	return o;
}
`,
	colorFS: wgslIO + `
@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return vec4<f32>(i.col, 1.0);
}
`,
	constantFS: wgslIO + `
struct FSConstants {
	tint: vec4<f32>,
}

@group(0) @binding(0) var<uniform> fc: FSConstants;

@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return fc.tint;
}
`,
	tableFS: wgslIO + `
struct FSConstants {
	c: array<vec4<f32>, 4096>,
}

@group(0) @binding(0) var<uniform> fc: FSConstants;

@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	let idx = i32(i.pos.y) * 64 + i32(i.pos.x);
	return fc.c[idx];
}
`,
	sampleFS: wgslIO + `
@group(0) @binding(1) var tex0: texture_2d<f32>;
@group(0) @binding(2) var samp0: sampler;

@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return textureSample(tex0, samp0, i.pos.xy / 64.0);
}
`,
	wideFS: wgslIO + `
@group(0) @binding(3) var tex1: texture_2d<f32>;
@group(0) @binding(4) var samp1: sampler;

@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return textureSample(tex1, samp1, i.pos.xy / 32.0 - 0.5);
}
`,
}

// Descriptor sets of the two stages of a SPIR-V module, and the bindings of one set: the constants, 16
// textures, and 16 samplers.
const (
	spirvVertexSet   = 0
	spirvFragmentSet = 1
	spirvBindings    = 33
)

// spirvShaders returns the SPIR-V modules of the suite. It translates the texts of wgslShaders at the first
// call, and each later call returns the same modules or the same error.
var spirvShaders = sync.OnceValues(func() (shaderSet, error) {
	var set shaderSet
	for _, s := range []struct {
		name  string
		out   *string
		text  string
		stage ir.ShaderStage
	}{
		{"plainVS", &set.plainVS, wgslShaders.plainVS, ir.StageVertex},
		{"depthVS", &set.depthVS, wgslShaders.depthVS, ir.StageVertex},
		{"colorFS", &set.colorFS, wgslShaders.colorFS, ir.StageFragment},
		{"constantFS", &set.constantFS, wgslShaders.constantFS, ir.StageFragment},
		{"tableFS", &set.tableFS, wgslShaders.tableFS, ir.StageFragment},
		{"sampleFS", &set.sampleFS, wgslShaders.sampleFS, ir.StageFragment},
		{"wideFS", &set.wideFS, wgslShaders.wideFS, ir.StageFragment},
	} {
		module, err := compileSPIRV(s.text, s.stage)
		if err != nil {
			return shaderSet{}, fmt.Errorf("gpu3dtest: the SPIR-V module of the shader %s: %w", s.name, err)
		}
		*s.out = module
	}
	return set, nil
})

// compileSPIRV translates one WGSL text of the suite to a SPIR-V 1.6 module for Vulkan, and returns the
// bytes of the module. The options are the options of the decoder for its own shaders: the vertex stage
// gets the descriptor set 0 and the fragment stage the descriptor set 1, each resource keeps its binding
// number, the vertex function writes a point size of 1, and the module leaves the y of a position as it is.
// So a shader gives the same picture as its HLSL and MSL texts on a device that turns the picture with its
// viewport.
func compileSPIRV(text string, stage ir.ShaderStage) (string, error) {
	m, _, err := wgsl.Parse(text, wgsl.ParseOptions{})
	if err != nil {
		return "", err
	}
	if _, err := valid.Validate(m, valid.Options{}); err != nil {
		return "", err
	}
	set, entry := uint32(spirvVertexSet), vertexEntry
	if stage == ir.StageFragment {
		set, entry = spirvFragmentSet, fragmentEntry
	}
	bindings := make(map[ir.ResourceBinding]spirv.BindingInfo, spirvBindings)
	for b := range uint32(spirvBindings) {
		bindings[ir.ResourceBinding{Group: 0, Binding: b}] = spirv.BindingInfo{DescriptorSet: set, Binding: b}
	}
	module, _, err := spirv.Compile(m, spirv.Options{
		Version:                  spirv.Version{Major: 1, Minor: 6},
		ForcePointSize:           true,
		AdjustCoordinateSpace:    false,
		DemoteToHelperInvocation: true,
		BoundsCheckPolicies: backend.BoundsCheckPolicies{
			Index:        backend.BoundsCheckReadZeroSkipWrite,
			Buffer:       backend.BoundsCheckReadZeroSkipWrite,
			ImageLoad:    backend.BoundsCheckReadZeroSkipWrite,
			BindingArray: backend.BoundsCheckReadZeroSkipWrite,
		},
		BindingMap: bindings,
		EntryPoint: &backend.EntryPointSelector{Stage: stage, Name: entry},
	})
	if err != nil {
		return "", err
	}
	return string(module), nil
}
