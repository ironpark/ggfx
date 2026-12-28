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
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"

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

// translatePair links vs and fs, writes the WGSL of both stages, and translates them to HLSL. Element r
// of inputs is the input type of IN[r] of vs, and a register without an element reads floats. Element u
// of vsViews and fsViews is the swizzle of the view at sampler unit u of the stage.
func translatePair(vs, fs *tgsi.Shader, inputs []tgsi.InputType, vsViews, fsViews []tgsi.Swizzle) (shaderPair, error) {
	l, err := tgsi.LinkStages(vs, fs)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	vsSrc, err := tgsi.VertexWGSLInputs(vs, l, inputs, vsViews...)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	fsSrc, err := tgsi.FragmentWGSL(fs, l, fsViews...)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	vHLSL, vEntry, err := compileHLSL(vsSrc, ir.StageVertex, "vs_main")
	if err != nil {
		return shaderPair{}, err
	}
	fHLSL, fEntry, err := compileHLSL(fsSrc, ir.StageFragment, "fs_main")
	if err != nil {
		return shaderPair{}, err
	}
	return shaderPair{
		vertexSource:      vHLSL,
		fragmentSource:    fHLSL,
		vertexEntry:       vEntry,
		fragmentEntry:     fEntry,
		vertexConstants:   tgsi.ConstCount(vs),
		fragmentConstants: tgsi.ConstCount(fs),
	}, nil
}

// compileHLSL translates one WGSL stage to HLSL. It returns the text and the name of the entry point.
func compileHLSL(src string, stage ir.ShaderStage, entry string) (text, name string, err error) {
	// The shader text comes from a guest, and naga is third-party code.
	// A panic in naga must not stop the program, so this function returns it as an error.
	defer func() {
		if r := recover(); r != nil {
			text, name = "", ""
			err = fmt.Errorf("virgl: shader: translator panic: %v", r)
		}
	}()
	var names map[string]string
	text, names, err = nagaTranslate(src, stage, entry)
	if err != nil {
		return "", "", fmt.Errorf("virgl: shader: %w", err)
	}
	if len(text) > maxShaderBytes {
		return "", "", fmt.Errorf("virgl: shader: HLSL text is %d bytes, the limit is %d", len(text), maxShaderBytes)
	}
	name = strings.Clone(names[entry]) // naga returns a part of src, and a cache keeps the name
	if name == "" {
		return "", "", fmt.Errorf("virgl: shader: entry point %s has no HLSL name", entry)
	}
	return text, name, nil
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

// errSamplerHeap is the error for a sampler heap that rewriteSamplers cannot remove. compileHLSL adds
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
