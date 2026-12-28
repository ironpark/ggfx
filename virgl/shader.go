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

package virgl

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/hlsl"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/msl"
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
)

// maxShaderBytes is the largest shader text of one stage, in each shader language. It equals the limit of gpu3d.
const maxShaderBytes = 256 << 10

// shaderPair is a translated vertex and fragment shader.
type shaderPair struct {
	vertexSource, fragmentSource string
	vertexEntry, fragmentEntry   string
	vertexConstants              int // vectors that the vertex shader declares, without sys
	fragmentConstants            int // vectors that the fragment shader declares
}

// nagaTranslate runs the naga calls of compileHLSL. A test replaces it to force a panic.
var nagaTranslate = translateNaga

// nagaTranslateMSL runs the naga calls of compileMSL. A test replaces it to force a panic.
var nagaTranslateMSL = translateNagaMSL

// mslCompile is msl.Compile. A test replaces it to return a text that needs a sizes buffer.
var mslCompile = msl.Compile

// translatePair is translatePairFor with HLSL, the language of Direct3D 11.
func translatePair(vs, fs *tgsi.Shader, inputs []tgsi.InputType, vsViews, fsViews []tgsi.Swizzle) (shaderPair, error) {
	return translatePairFor(gpu3d.ShaderHLSL, vs, fs, inputs, vsViews, fsViews)
}

// translatePairFor links vs and fs, writes the WGSL of both stages, and translates them to the shader
// language lang of a device. Element r of inputs is the input type of IN[r] of vs, and a register without an
// element reads floats. Element u of vsViews and fsViews is the swizzle of the view at sampler unit u of the
// stage. The WGSL for MSL rounds with round_bits, see tgsi.WGSLOptions.
func translatePairFor(lang gpu3d.ShaderLanguage, vs, fs *tgsi.Shader, inputs []tgsi.InputType, vsViews, fsViews []tgsi.Swizzle) (shaderPair, error) {
	var o tgsi.WGSLOptions
	switch lang {
	case gpu3d.ShaderHLSL:
	case gpu3d.ShaderMSL:
		o.ForceRoundBits = true
	default:
		return shaderPair{}, fmt.Errorf("virgl: shader: shader language %d is not supported", lang)
	}
	l, err := tgsi.LinkStages(vs, fs)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	vsSrc, err := tgsi.VertexWGSLWithOptions(vs, l, inputs, o, vsViews...)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	fsSrc, err := tgsi.FragmentWGSLWithOptions(fs, l, o, fsViews...)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	vText, vEntry, err := compileShader(lang, vsSrc, ir.StageVertex, vertexEntryWGSL)
	if err != nil {
		return shaderPair{}, err
	}
	fText, fEntry, err := compileShader(lang, fsSrc, ir.StageFragment, fragmentEntryWGSL)
	if err != nil {
		return shaderPair{}, err
	}
	return shaderPair{
		vertexSource:      vText,
		fragmentSource:    fText,
		vertexEntry:       vEntry,
		fragmentEntry:     fEntry,
		vertexConstants:   tgsi.ConstCount(vs),
		fragmentConstants: tgsi.ConstCount(fs),
	}, nil
}

// Names of the entry points in the WGSL text of tgsi. naga can give them another name in its output.
const (
	vertexEntryWGSL   = "vs_main"
	fragmentEntryWGSL = "fs_main"
)

// compileHLSL translates one WGSL stage to HLSL. It returns the text and the name of the entry point.
func compileHLSL(src string, stage ir.ShaderStage, entry string) (text, name string, err error) {
	return compileShader(gpu3d.ShaderHLSL, src, stage, entry)
}

// compileMSL translates one WGSL stage to MSL. It returns the text and the name of the entry point.
func compileMSL(src string, stage ir.ShaderStage, entry string) (text, name string, err error) {
	return compileShader(gpu3d.ShaderMSL, src, stage, entry)
}

// languageName returns the name of lang in an error text.
func languageName(lang gpu3d.ShaderLanguage) string {
	if lang == gpu3d.ShaderMSL {
		return "MSL"
	}
	return "HLSL"
}

// compileShader translates one WGSL stage to the language lang. It returns the text and the name of the
// entry point. The same rules hold for each language: a panic of naga is an error, the text has at most
// maxShaderBytes, and the name does not point into src.
func compileShader(lang gpu3d.ShaderLanguage, src string, stage ir.ShaderStage, entry string) (text, name string, err error) {
	// The shader text comes from a guest, and naga is third-party code.
	// A panic in naga must not stop the program, so this function returns it as an error.
	defer func() {
		if r := recover(); r != nil {
			text, name = "", ""
			err = fmt.Errorf("virgl: shader: translator panic: %v", r)
		}
	}()
	translate := nagaTranslate
	if lang == gpu3d.ShaderMSL {
		translate = nagaTranslateMSL
	}
	var names map[string]string
	text, names, err = translate(src, stage, entry)
	if err != nil {
		return "", "", fmt.Errorf("virgl: shader: %w", err)
	}
	if len(text) > maxShaderBytes {
		return "", "", fmt.Errorf("virgl: shader: %s text is %d bytes, the limit is %d", languageName(lang), len(text), maxShaderBytes)
	}
	name = strings.Clone(names[entry]) // naga returns a part of src, and a cache keeps the name
	if name == "" {
		return "", "", fmt.Errorf("virgl: shader: entry point %s has no %s name", entry, languageName(lang))
	}
	return text, name, nil
}

// Buffer slots of the constants in MSL. A Metal vertex function shares its buffer slots with the vertex
// buffers, which take the slots 0 to 15, so its constants take the slot after them.
const (
	mslVertexConstSlot   = 16
	mslFragmentConstSlot = 0
)

// errSizesBuffer is the error for an MSL text that reads the length of a runtime-sized array from a sizes
// buffer. The WGSL of tgsi has only arrays of a fixed length, and the device binds no such buffer.
var errSizesBuffer = errors.New("the MSL text needs a sizes buffer, which is not supported")

// translateNagaMSL parses, validates, and writes MSL 2.1 for one WGSL stage. It returns the text and the
// names of the entry points. mslBindings gives the slots. A resource without a slot is an error, not a
// placeholder. Each index and each texel load that is out of bounds reads zero, and a write there does
// nothing. A loop keeps its bound and an integer division keeps its check. The vertex function writes
// a point size of 1, which Metal needs to draw points.
func translateNagaMSL(src string, stage ir.ShaderStage, entry string) (string, map[string]string, error) {
	m, _, err := wgsl.Parse(src, wgsl.ParseOptions{})
	if err != nil {
		return "", nil, err
	}
	if _, err := valid.Validate(m, valid.Options{}); err != nil {
		return "", nil, err
	}
	text, info, err := mslCompile(m, msl.Options{
		LangVersion:      msl.Version{Major: 2, Minor: 1},
		PerEntryPointMap: mslBindings(),
		BoundsCheckPolicies: backend.BoundsCheckPolicies{
			Index:        backend.BoundsCheckReadZeroSkipWrite,
			Buffer:       backend.BoundsCheckReadZeroSkipWrite,
			ImageLoad:    backend.BoundsCheckReadZeroSkipWrite,
			BindingArray: backend.BoundsCheckReadZeroSkipWrite,
		},
		SkipLoopBounding:       false,
		SkipIntDivChecks:       false,
		FakeMissingBindings:    false,
		EntryPoint:             &backend.EntryPointSelector{Stage: stage, Name: entry},
		AllowAndForcePointSize: true,
	})
	if err != nil {
		return "", nil, err
	}
	if info.RequiresSizesBuffer {
		return "", nil, errSizesBuffer
	}
	return text, info.EntryPointNames, nil
}

// mslBindings returns the slots of the two entry points of tgsi. The key is the name in the WGSL text. The
// constant buffer of binding 0 takes mslVertexConstSlot in the vertex function and mslFragmentConstSlot
// in the fragment function. The texture and the sampler of each sampler unit u take the slot u.
func mslBindings() map[string]msl.EntryPointResources {
	stage := func(constSlot uint8) msl.EntryPointResources {
		m := map[ir.ResourceBinding]msl.BindTarget{{Group: 0, Binding: 0}: {Buffer: &constSlot}}
		for u := range tgsi.MaxSamplerUnits {
			slot := uint8(u)
			m[ir.ResourceBinding{Group: 0, Binding: tgsi.TextureBinding(u)}] = msl.BindTarget{Texture: &slot}
			m[ir.ResourceBinding{Group: 0, Binding: tgsi.SamplerBinding(u)}] = msl.BindTarget{Sampler: &msl.BindSamplerTarget{Slot: slot}}
		}
		return msl.EntryPointResources{Resources: m}
	}
	return map[string]msl.EntryPointResources{
		vertexEntryWGSL:   stage(mslVertexConstSlot),
		fragmentEntryWGSL: stage(mslFragmentConstSlot),
	}
}

// translateNaga parses, validates, and writes HLSL for one WGSL stage. It returns the text and
// the names of the entry points. The texture and the sampler of sampler unit u use register u.
func translateNaga(src string, stage ir.ShaderStage, entry string) (string, map[string]string, error) {
	m, _, err := wgsl.Parse(src, wgsl.ParseOptions{})
	if err != nil {
		return "", nil, err
	}
	if _, err := valid.Validate(m, valid.Options{}); err != nil {
		return "", nil, err
	}
	o := hlsl.DefaultOptions()
	o.ShaderModel = backend.ShaderModel{Major: 5, Minor: 0}
	o.BindingMap = shaderBindings()
	o.FakeMissingBindings = true
	o.EntryPoint = &backend.EntryPointSelector{Stage: stage, Name: entry}
	text, info, err := hlsl.Compile(m, o)
	if err != nil {
		return "", nil, err
	}
	text, err = rewriteSamplers(text)
	if err != nil {
		return "", nil, err
	}
	return defineSelect(text), info.EntryPointNames, nil
}

// selectHLSL defines select for the vector types that the decoder writes. In a definition, the
// ternary operator works on each component.
const selectHLSL = `float4 select(bool4 c, float4 a, float4 b) { return c ? a : b; }
uint4 select(bool4 c, uint4 a, uint4 b) { return c ? a : b; }
bool4 select(bool4 c, bool4 a, bool4 b) { return c ? a : b; }
`

// defineSelect puts selectHLSL before a text that calls select. naga writes select for a vector
// condition for each shader model. That function is part of HLSL 2021, and the compiler of
// Direct3D 11 (shader model 5.0) does not have it.
func defineSelect(text string) string {
	if !strings.Contains(text, "select(") {
		return text
	}
	return selectHLSL + text
}

// shaderBindings maps the constant buffer of binding 0 to register 0. It maps the texture and the
// sampler of each sampler unit u to register u.
func shaderBindings() map[ir.ResourceBinding]hlsl.BindTarget {
	m := map[ir.ResourceBinding]hlsl.BindTarget{{Group: 0, Binding: 0}: {Register: 0}}
	for u := range tgsi.MaxSamplerUnits {
		m[ir.ResourceBinding{Group: 0, Binding: tgsi.TextureBinding(u)}] = hlsl.BindTarget{Register: uint32(u)}
		m[ir.ResourceBinding{Group: 0, Binding: tgsi.SamplerBinding(u)}] = hlsl.BindTarget{Register: uint32(u)}
	}
	return m
}

// Lines of the sampler heap of naga. naga reads each sampler from a heap through an index buffer, as
// Direct3D 12 does. Direct3D 11 has no sampler heap, so rewriteSamplers binds each sampler to a register.
var (
	heapLines    = regexp.MustCompile(`(?m)^(SamplerState nagaSamplerHeap|SamplerComparisonState nagaComparisonSamplerHeap)\[\d+\]: register\(s\d+, space\d+\);\n`)
	indexLines   = regexp.MustCompile(`(?m)^StructuredBuffer<uint> \w*SamplerIndexArray\w* : register\(t\d+, space\d+\);\n`)
	samplerLines = regexp.MustCompile(`(?m)^static const SamplerState (\w+) = nagaSamplerHeap\[\w+\[(\d+)\]\];$`)
)

// errSamplerHeap is the error for a sampler heap that rewriteSamplers cannot remove. compileShader adds
// the prefix of the package.
var errSamplerHeap = errors.New("the HLSL text keeps a sampler heap")

// rewriteSamplers removes the sampler heap from the HLSL text of naga. Each sampler that reads index N
// of the heap becomes a sampler of register sN. A comparison sampler keeps its heap, so the function
// fails for it.
func rewriteSamplers(text string) (string, error) {
	text = heapLines.ReplaceAllString(text, "")
	text = indexLines.ReplaceAllString(text, "")
	text = samplerLines.ReplaceAllString(text, "SamplerState $1 : register(s$2);")
	if strings.Contains(text, "SamplerHeap") || strings.Contains(text, "SamplerIndexArray") {
		return "", errSamplerHeap
	}
	return text, nil
}
