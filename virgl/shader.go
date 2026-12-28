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
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/hlsl"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/msl"
	"github.com/gogpu/naga/spirv"
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
)

// maxShaderBytes is the largest shader text of one stage, in HLSL and in MSL. It equals the limit of gpu3d.
const maxShaderBytes = 256 << 10

// maxSPIRVBytes is the largest SPIR-V module of one stage. It equals the limit of gpu3d. A module is larger
// than a text: the vertex shader of 512 instructions of the tests has about 300 KiB of SPIR-V.
const maxSPIRVBytes = gpu3d.MaxSPIRVBytes

// shaderPair is a translated vertex and fragment shader. A source in SPIR-V holds the bytes of the module.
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

// nagaTranslateSPIRV runs the naga calls of compileSPIRV. A test replaces it to force a panic.
var nagaTranslateSPIRV = translateNagaSPIRV

// spirvCompile is spirv.Compile. A test replaces it to read the options or to return another module.
var spirvCompile = spirv.Compile

// translatePair is translatePairFor with HLSL, the language of Direct3D 11.
func translatePair(vs, fs *tgsi.Shader, inputs []tgsi.InputType, vsViews, fsViews []tgsi.Swizzle) (shaderPair, error) {
	return translatePairFor(gpu3d.ShaderHLSL, vs, fs, inputs, vsViews, fsViews)
}

// translatePairFor links vs and fs, writes the WGSL of both stages, and translates them to the shader
// language lang of a device. Element r of inputs is the input type of IN[r] of vs, and a register without an
// element reads floats. Element u of vsViews and fsViews is the swizzle of the view at sampler unit u of the
// stage. The WGSL for MSL and for SPIR-V rounds with round_bits, and the WGSL for SPIR-V compares floats for
// "not equal" without the operator "!=", see tgsi.WGSLOptions.
func translatePairFor(lang gpu3d.ShaderLanguage, vs, fs *tgsi.Shader, inputs []tgsi.InputType, vsViews, fsViews []tgsi.Swizzle) (shaderPair, error) {
	var o tgsi.WGSLOptions
	switch lang {
	case gpu3d.ShaderHLSL:
	case gpu3d.ShaderMSL:
		o.ForceRoundBits = true
	case gpu3d.ShaderSPIRV:
		// naga writes round of WGSL as Round of GLSL.std.450, and SPIR-V leaves the result of a half to the
		// driver. round_bits gives the even number on each driver. ClampFloatToInt keeps NaN and out-of-range
		// F2I/F2U conversions defined in SPIR-V, matching the clamps that the HLSL and MSL writers emit.
		o.ForceRoundBits = true
		o.UnorderedFloatNeq = true
		o.ClampFloatToInt = true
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

// compileSPIRV translates one WGSL stage to a SPIR-V module. It returns the bytes of the module and the
// name of the entry point.
func compileSPIRV(src string, stage ir.ShaderStage, entry string) (module, name string, err error) {
	return compileShader(gpu3d.ShaderSPIRV, src, stage, entry)
}

// languageName returns the name of lang in an error text.
func languageName(lang gpu3d.ShaderLanguage) string {
	switch lang {
	case gpu3d.ShaderMSL:
		return "MSL"
	case gpu3d.ShaderSPIRV:
		return "SPIR-V"
	}
	return "HLSL"
}

// compileShader translates one WGSL stage to the language lang. It returns the text, or the bytes of the
// module for SPIR-V, and the name of the entry point. The same rules hold for each language: a panic of
// naga is an error, the text has at most maxShaderBytes and the module at most maxSPIRVBytes, and the name
// does not point into src. No error holds a byte of a module.
func compileShader(lang gpu3d.ShaderLanguage, src string, stage ir.ShaderStage, entry string) (text, name string, err error) {
	// The shader text comes from a guest, and naga is third-party code.
	// A panic in naga must not stop the program, so this function returns it as an error.
	defer func() {
		if r := recover(); r != nil {
			text, name = "", ""
			err = fmt.Errorf("virgl: shader: translator panic: %v", r)
		}
	}()
	translate, what, limit := nagaTranslate, "text", maxShaderBytes
	switch lang {
	case gpu3d.ShaderMSL:
		translate = nagaTranslateMSL
	case gpu3d.ShaderSPIRV:
		translate, what, limit = nagaTranslateSPIRV, "module", maxSPIRVBytes
	}
	var names map[string]string
	text, names, err = translate(src, stage, entry)
	if err != nil {
		return "", "", fmt.Errorf("virgl: shader: %w", err)
	}
	if len(text) > limit {
		return "", "", fmt.Errorf("virgl: shader: %s %s is %d bytes, the limit is %d", languageName(lang), what, len(text), limit)
	}
	if lang == gpu3d.ShaderSPIRV && !spirvHeader(text) {
		return "", "", fmt.Errorf("virgl: shader: SPIR-V module of %d bytes has no header of a module", len(text))
	}
	name = strings.Clone(names[entry]) // naga returns a part of src, and a cache keeps the name
	if name == "" {
		return "", "", fmt.Errorf("virgl: shader: entry point %s has no %s name", entry, languageName(lang))
	}
	return text, name, nil
}

// Descriptor sets of the two stages in SPIR-V. A Vulkan device gives each stage its own set, so a set holds
// the 1 constant buffer, the 16 textures, and the 16 samplers of one stage only.
const (
	spirvVertexSet   = 0
	spirvFragmentSet = 1
)

// Numbers of the SPIR-V specification that the decoder reads and writes in a module.
const (
	spirvHeaderWords = 5 // magic number, version, generator, bound of the ids, and schema
	spirvWordBytes   = 4 // bytes of one word

	spvOpExtension       = 10  // OpExtension
	spvOpExtInstImport   = 11  // OpExtInstImport
	spvOpMemoryModel     = 14  // OpMemoryModel
	spvOpEntryPoint      = 15  // OpEntryPoint: execution model, id of the function, name, ids of the interface
	spvOpExecutionMode   = 16  // OpExecutionMode: id of the entry point, mode, operands of the mode
	spvOpCapability      = 17  // OpCapability
	spvOpExecutionModeID = 331 // OpExecutionModeId

	spvExecutionModelVertex   = 0
	spvExecutionModelFragment = 4

	// The capability SignedZeroInfNanPreserve and the execution mode of the same name have two numbers.
	spvCapabilitySignedZeroInfNanPreserve = 4466
	spvModeSignedZeroInfNanPreserve       = 4461
	spvFloatWidth                         = 32 // operand of the mode: the width of the float type it holds for
)

// errSPIRVLayout is the error for a module of naga that preserveNaN cannot read.
var errSPIRVLayout = errors.New("the SPIR-V module has no layout that the decoder can read")

// spirvHeader reports whether module has the header of a SPIR-V module: at least five words, whole words,
// and the magic number in little-endian order.
func spirvHeader[T string | []byte](module T) bool {
	return len(module) >= spirvHeaderWords*spirvWordBytes && len(module)%spirvWordBytes == 0 &&
		gpu3d.IsSPIRV(string(module[:spirvWordBytes]))
}

// translateNagaSPIRV parses, validates, and writes SPIR-V 1.6 for one WGSL stage. It returns the bytes of
// the module and the names of the entry points. spirvBindings gives the descriptor set and the binding of
// each resource, and a resource without an entry is an error, not a placeholder. Each index and each texel
// load that is out of bounds reads zero, and a write there does nothing. A loop keeps its bound and an
// integer division keeps its check. The vertex function writes a point size of 1, which Vulkan needs to
// draw points. The module leaves the y of a position as it is, because the device turns the picture with
// a viewport of a negative height. A discard makes a helper invocation, so the derivatives of the other
// pixels of its quad stay defined, as WGSL wants.
//
// A NaN and an infinity must pass through each operation: TGSI compares a NaN, and a guest stores bit
// patterns that are a NaN in a float register. Without a promise, a Vulkan driver is free to compute as if
// no value is a NaN. So the module declares the capability SignedZeroInfNanPreserve, and preserveNaN gives
// its entry point the execution mode of that name. naga v0.22.12 declares a capability on request and
// writes no execution mode of a float control.
func translateNagaSPIRV(src string, stage ir.ShaderStage, entry string) (string, map[string]string, error) {
	m, _, err := wgsl.Parse(src, wgsl.ParseOptions{})
	if err != nil {
		return "", nil, err
	}
	if _, err := valid.Validate(m, valid.Options{}); err != nil {
		return "", nil, err
	}
	module, info, err := spirvCompile(m, spirv.Options{
		Version:                  spirv.Version{Major: 1, Minor: 6},
		ExtraCapabilities:        []spirv.Capability{spvCapabilitySignedZeroInfNanPreserve},
		ForcePointSize:           true,
		AdjustCoordinateSpace:    false,
		DemoteToHelperInvocation: true,
		BoundsCheckPolicies: backend.BoundsCheckPolicies{
			Index:        backend.BoundsCheckReadZeroSkipWrite,
			Buffer:       backend.BoundsCheckReadZeroSkipWrite,
			ImageLoad:    backend.BoundsCheckReadZeroSkipWrite,
			BindingArray: backend.BoundsCheckReadZeroSkipWrite,
		},
		SkipLoopBounding:    false,
		SkipIntDivChecks:    false,
		BindingMap:          spirvBindings(stage),
		FakeMissingBindings: false,
		EntryPoint:          &backend.EntryPointSelector{Stage: stage, Name: entry},
	})
	if err != nil {
		return "", nil, err
	}
	module, err = preserveNaN(module, stage, entry)
	if err != nil {
		return "", nil, err
	}
	return string(module), info.EntryPointNames, nil
}

// spirvBindings returns the descriptor set and the binding of each resource of the entry point of a stage.
// The vertex stage has the set spirvVertexSet and the fragment stage has the set spirvFragmentSet. In its
// set, each resource keeps the binding number of the WGSL text of tgsi: the constant buffer is 0, the
// texture of sampler unit u is tgsi.TextureBinding(u), and its sampler is tgsi.SamplerBinding(u).
func spirvBindings(stage ir.ShaderStage) map[ir.ResourceBinding]spirv.BindingInfo {
	set := uint32(spirvVertexSet)
	if stage == ir.StageFragment {
		set = spirvFragmentSet
	}
	m := map[ir.ResourceBinding]spirv.BindingInfo{{Group: 0, Binding: 0}: {DescriptorSet: set, Binding: 0}}
	for u := range tgsi.MaxSamplerUnits {
		tex, samp := tgsi.TextureBinding(u), tgsi.SamplerBinding(u)
		m[ir.ResourceBinding{Group: 0, Binding: tex}] = spirv.BindingInfo{DescriptorSet: set, Binding: tex}
		m[ir.ResourceBinding{Group: 0, Binding: samp}] = spirv.BindingInfo{DescriptorSet: set, Binding: samp}
	}
	return m
}

// spirvExecutionModel returns the SPIR-V number of the execution model of a stage of the decoder.
func spirvExecutionModel(stage ir.ShaderStage) uint32 {
	if stage == ir.StageFragment {
		return spvExecutionModelFragment
	}
	return spvExecutionModelVertex
}

// preserveNaN returns module with the instruction "OpExecutionMode id SignedZeroInfNanPreserve 32" for the
// entry point of the stage with the name entry, where id is the id of its function. SPIR-V orders a module
// in sections: the capabilities, the extensions, the imports, the memory model, the entry points, and
// then the execution modes. The new instruction goes after the last entry point and the last execution
// mode, which is the end of that section. A module that has the instruction stays as it is. The module
// must declare the capability SignedZeroInfNanPreserve, which the mode needs, and it must hold the entry
// point. The result is a new slice.
func preserveNaN(module []byte, stage ir.ShaderStage, entry string) ([]byte, error) {
	if !spirvHeader(module) {
		return nil, errSPIRVLayout
	}
	word := func(i int) uint32 { return binary.LittleEndian.Uint32(module[spirvWordBytes*i:]) }
	words := len(module) / spirvWordBytes
	var (
		capability bool   // the module declares the capability
		id         uint32 // id of the function of the entry point, 0 before it is found
		has        bool   // the module has the execution mode for id
		at         = -1   // index of the word where the section of the execution modes ends
	)
scan:
	for i := spirvHeaderWords; i < words; {
		op, n := word(i)&0xffff, int(word(i)>>16)
		if n == 0 || n > words-i {
			return nil, errSPIRVLayout
		}
		switch op {
		case spvOpCapability:
			capability = capability || (n == 2 && word(i+1) == spvCapabilitySignedZeroInfNanPreserve)
		case spvOpExtension, spvOpExtInstImport, spvOpMemoryModel, spvOpExecutionModeID:
		case spvOpEntryPoint:
			if n >= 4 && word(i+1) == spirvExecutionModel(stage) && spirvLiteral(module[spirvWordBytes*(i+3):spirvWordBytes*(i+n)]) == entry {
				id = word(i + 2)
			}
		case spvOpExecutionMode:
			has = has || (n == 4 && id != 0 && word(i+1) == id && word(i+2) == spvModeSignedZeroInfNanPreserve && word(i+3) == spvFloatWidth)
		default:
			// The first instruction of a later section ends the section of the execution modes.
			at = i
			break scan
		}
		i += n
	}
	if at < 0 || id == 0 || !capability {
		return nil, errSPIRVLayout
	}
	if has {
		return append([]byte(nil), module...), nil
	}
	out := make([]byte, 0, len(module)+4*spirvWordBytes)
	out = append(out, module[:spirvWordBytes*at]...)
	for _, w := range [...]uint32{4<<16 | spvOpExecutionMode, id, spvModeSignedZeroInfNanPreserve, spvFloatWidth} {
		out = binary.LittleEndian.AppendUint32(out, w)
	}
	return append(out, module[spirvWordBytes*at:]...), nil
}

// spirvLiteral returns the string that the words of b hold: the bytes before the first zero byte. It
// returns the whole of b when b has no zero byte.
func spirvLiteral(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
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
