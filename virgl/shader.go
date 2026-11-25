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
	"fmt"

	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/hlsl"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"

	"github.com/ironpark/ggfx/virgl/tgsi"
)

// maxHLSLBytes is the largest HLSL text of one stage. It equals the limit of gpu3d.
const maxHLSLBytes = 256 << 10

// shaderPair is a translated vertex and fragment shader.
type shaderPair struct {
	vertexHLSL, fragmentHLSL   string
	vertexEntry, fragmentEntry string
	vertexConstants            int // vectors that the vertex shader declares, without sys
	fragmentConstants          int // vectors that the fragment shader declares
}

// nagaTranslate runs the naga calls of compileHLSL. A test replaces it to force a panic.
var nagaTranslate = translateNaga

// translatePair links vs and fs, writes the WGSL of both stages, and translates them to HLSL.
func translatePair(vs, fs *tgsi.Shader) (shaderPair, error) {
	l, err := tgsi.LinkStages(vs, fs)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	vsSrc, err := tgsi.VertexWGSL(vs, l)
	if err != nil {
		return shaderPair{}, fmt.Errorf("virgl: shader: %w", err)
	}
	fsSrc, err := tgsi.FragmentWGSL(fs, l)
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
		vertexHLSL:        vHLSL,
		fragmentHLSL:      fHLSL,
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
	if len(text) > maxHLSLBytes {
		return "", "", fmt.Errorf("virgl: shader: HLSL text is %d bytes, the limit is %d", len(text), maxHLSLBytes)
	}
	name = names[entry]
	if name == "" {
		return "", "", fmt.Errorf("virgl: shader: entry point %s has no HLSL name", entry)
	}
	return text, name, nil
}

// translateNaga parses, validates, and writes HLSL for one WGSL stage. It returns the text and
// the names of the entry points.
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
	o.BindingMap = map[ir.ResourceBinding]hlsl.BindTarget{{Group: 0, Binding: 0}: {Register: 0}}
	o.FakeMissingBindings = true
	o.EntryPoint = &backend.EntryPointSelector{Stage: stage, Name: entry}
	text, info, err := hlsl.Compile(m, o)
	if err != nil {
		return "", nil, err
	}
	return text, info.EntryPointNames, nil
}
