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
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/msl"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
)

// mslPair translates the two shader texts to MSL and fails the test on an error.
func mslPair(t *testing.T, vs, fs string, inputs []tgsi.InputType) shaderPair {
	t.Helper()
	pair, err := translatePairFor(gpu3d.ShaderMSL, mustParseShader(t, vs), mustParseShader(t, fs), inputs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

// requireText fails the test unless text holds each part of want and no part of refuse.
func requireText(t *testing.T, what, text string, want, refuse []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, text)
		}
	}
	for _, r := range refuse {
		if strings.Contains(text, r) {
			t.Errorf("%s holds %q:\n%s", what, r, text)
		}
	}
}

// unitFS returns texFS with the sampler unit u. With constants, the shader also adds CONST[0].
func unitFS(u int, constants bool) string {
	lines := []string{
		"FRAG",
		"DCL IN[0].xy, GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		fmt.Sprintf("DCL SAMP[%d]", u),
		fmt.Sprintf("DCL SVIEW[%d], 2D, FLOAT", u),
		"DCL TEMP[0]",
	}
	insts := []string{fmt.Sprintf("TEX TEMP[0], IN[0].xyyy, SAMP[%d], 2D", u)}
	if constants {
		lines = append(lines, "DCL CONST[0]")
		insts = append(insts, "ADD TEMP[0], TEMP[0], CONST[0]")
	}
	return shaderText(lines, append(insts, "MOV OUT[0], TEMP[0]"), "")
}

// unitVS returns texVS with the sampler unit u.
func unitVS(u int) string {
	return strings.NewReplacer("SAMP[0]", fmt.Sprintf("SAMP[%d]", u), "SVIEW[0]", fmt.Sprintf("SVIEW[%d]", u)).Replace(texVS)
}

// opFS returns a fragment shader that reads the varying GENERIC[0] to TEMP[0], runs insts, and copies TEMP[0]
// to the color. lines are more declarations.
func opFS(lines []string, insts ...string) string {
	decl := append([]string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL TEMP[0..1]",
	}, lines...)
	return shaderText(decl, append(append([]string{"MOV TEMP[0], IN[0]"}, insts...), "MOV OUT[0], TEMP[0]"), "")
}

// opVS returns drawVS with insts on TEMP[0], which starts as IN[1] and ends as the varying.
func opVS(insts ...string) string {
	lines := []string{
		"VERT",
		"DCL IN[0]",
		"DCL IN[1]",
		"DCL CONST[0]",
		"DCL OUT[0], POSITION",
		"DCL OUT[1], GENERIC[0]",
		"DCL TEMP[0..1]",
		"IMM[0] FLT32 {0, 1, 0, 0}",
	}
	all := append([]string{
		"ADD OUT[0].xy, IN[0].xyxx, CONST[0].xyxx",
		"MOV OUT[0].z, IMM[0].xxxx",
		"MOV OUT[0].w, IMM[0].yyyy",
		"MOV TEMP[0], IN[1]",
	}, insts...)
	return shaderText(lines, append(all, "MOV OUT[1], TEMP[0]"), "")
}

// TestShaderMSLRecorded translates the recorded pairs to MSL 2.1. The text has the Metal attributes and no
// part of HLSL, and the names and the constant counts equal the ones of HLSL.
func TestShaderMSLRecorded(t *testing.T) {
	triVS, triFS, clearVS, clearFS := recordedShaders(t)
	for _, c := range []struct {
		name   string
		vs, fs *tgsi.Shader
	}{{"triangle", triVS, triFS}, {"clear", clearVS, clearFS}} {
		pair, err := translatePairFor(gpu3d.ShaderMSL, c.vs, c.fs, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		hlsl, err := translatePairFor(gpu3d.ShaderHLSL, c.vs, c.fs, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		hlslRefuse := []string{"register(", "SV_Position", "SV_Target", "cbuffer"}
		requireText(t, c.name+" vertex MSL", pair.vertexSource,
			[]string{"// language: metal2.1", "#include <metal_stdlib>", "vertex vs_mainOutput vs_main(", "[[attribute(0)]]",
				"[[position]]", "[[stage_in]]", "constant VSConst& vc [[buffer(16)]]"}, hlslRefuse)
		requireText(t, c.name+" fragment MSL", pair.fragmentSource,
			[]string{"// language: metal2.1", "fragment fs_mainOutput fs_main(", "[[color(0)]]"}, hlslRefuse)
		if pair.vertexEntry != "vs_main" || pair.fragmentEntry != "fs_main" {
			t.Errorf("%s: entries %q and %q, want vs_main and fs_main", c.name, pair.vertexEntry, pair.fragmentEntry)
		}
		if pair.vertexConstants != hlsl.vertexConstants || pair.fragmentConstants != hlsl.fragmentConstants {
			t.Errorf("%s: constants %d and %d, HLSL has %d and %d", c.name,
				pair.vertexConstants, pair.fragmentConstants, hlsl.vertexConstants, hlsl.fragmentConstants)
		}
		if pair.vertexSource == hlsl.vertexSource || pair.fragmentSource == hlsl.fragmentSource {
			t.Errorf("%s: the MSL text equals the HLSL text", c.name)
		}
		for _, s := range []string{pair.vertexSource, pair.fragmentSource} {
			if len(s) == 0 || len(s) > gpu3d.MaxShaderBytes {
				t.Errorf("%s: a text of %d bytes, want 1 to %d", c.name, len(s), gpu3d.MaxShaderBytes)
			}
		}
	}
}

// TestShaderPairDefaultIsHLSL verifies that translatePair gives the text of translatePairFor with HLSL, and
// that a language that the decoder does not know is an error.
func TestShaderPairDefaultIsHLSL(t *testing.T) {
	vs, fs := mustParseShader(t, drawVS), mustParseShader(t, drawFS)
	a, err := translatePair(vs, fs, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := translatePairFor(gpu3d.ShaderHLSL, vs, fs, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Error("translatePair differs from translatePairFor with ShaderHLSL")
	}
	_, err = translatePairFor(gpu3d.ShaderLanguage(7), vs, fs, nil, nil, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "virgl: shader: ") || !strings.Contains(err.Error(), "language 7") {
		t.Errorf("language 7: error %v, want an error of this package that names the language", err)
	}
}

// TestShaderMSLConstantSlots verifies the buffer slot of the constants of each stage. The vertex buffers take
// the slots 0 to 15 of the vertex function, so its constants take the slot 16. The constants of the fragment
// function take the slot 0.
func TestShaderMSLConstantSlots(t *testing.T) {
	pair := mslPair(t, drawVS, unitFS(0, true), nil)
	requireText(t, "vertex MSL", pair.vertexSource, []string{"constant VSConst& vc [[buffer(16)]]"}, []string{"[[buffer(0)]]", "fake"})
	requireText(t, "fragment MSL", pair.fragmentSource, []string{"constant FSConst& fc [[buffer(0)]]"}, []string{"[[buffer(16)]]", "fake"})
	if n := strings.Count(pair.vertexSource, "[[buffer("); n != 1 {
		t.Errorf("the vertex text has %d buffers, want 1", n)
	}
	if n := strings.Count(pair.fragmentSource, "[[buffer("); n != 1 {
		t.Errorf("the fragment text has %d buffers, want 1", n)
	}
	// A fragment shader without constants binds no buffer.
	plain := mslPair(t, drawVS, drawFS, nil)
	requireText(t, "fragment MSL without constants", plain.fragmentSource, nil, []string{"[[buffer("})
}

// TestShaderMSLSamplerSlots verifies that the texture and the sampler of each sampler unit u take the slot u
// in both stages, also beside the constants.
func TestShaderMSLSamplerSlots(t *testing.T) {
	for u := range tgsi.MaxSamplerUnits {
		pair := mslPair(t, unitVS(u), unitFS(u, true), nil)
		tex := fmt.Sprintf("metal::texture2d<float, metal::access::sample> tex%d_ [[texture(%d)]]", u, u)
		samp := fmt.Sprintf("metal::sampler samp%d_ [[sampler(%d)]]", u, u)
		for _, s := range []struct{ what, text, buffer string }{
			{"vertex", pair.vertexSource, "[[buffer(16)]]"},
			{"fragment", pair.fragmentSource, "[[buffer(0)]]"},
		} {
			requireText(t, fmt.Sprintf("unit %d: %s MSL", u, s.what), s.text, []string{tex, samp, s.buffer}, []string{"fake"})
			if n := strings.Count(s.text, "[[texture("); n != 1 {
				t.Errorf("unit %d: the %s text has %d textures, want 1", u, s.what, n)
			}
			if n := strings.Count(s.text, "[[sampler("); n != 1 {
				t.Errorf("unit %d: the %s text has %d samplers, want 1", u, s.what, n)
			}
		}
	}
	// Two units of one shader keep their own slots.
	two := shaderText([]string{
		"FRAG", "DCL IN[0].xy, GENERIC[0], PERSPECTIVE", "DCL OUT[0], COLOR",
		"DCL SAMP[2]", "DCL SVIEW[2], 2D, FLOAT", "DCL SAMP[9]", "DCL SVIEW[9], 2D, FLOAT", "DCL TEMP[0..1]",
	}, []string{
		"TEX TEMP[0], IN[0].xyyy, SAMP[2], 2D",
		"TEX TEMP[1], IN[0].xyyy, SAMP[9], 2D",
		"ADD OUT[0], TEMP[0], TEMP[1]",
	}, "")
	pair := mslPair(t, drawVS, two, nil)
	requireText(t, "fragment MSL of two units", pair.fragmentSource,
		[]string{"tex2_ [[texture(2)]]", "samp2_ [[sampler(2)]]", "tex9_ [[texture(9)]]", "samp9_ [[sampler(9)]]"}, []string{"fake"})
}

// TestShaderMSLBindingMap verifies the slots of mslBindings for each binding of tgsi, and that the two entry
// points share no pointer.
func TestShaderMSLBindingMap(t *testing.T) {
	m := mslBindings()
	if len(m) != 2 {
		t.Fatalf("%d entry points, want 2", len(m))
	}
	for name, constSlot := range map[string]uint8{"vs_main": 16, "fs_main": 0} {
		r, ok := m[name]
		if !ok {
			t.Fatalf("no entry point %s", name)
		}
		if r.SizesBuffer != nil || r.ImmediatesBuffer != nil {
			t.Errorf("%s: a sizes buffer or an immediates buffer is set", name)
		}
		if want := 1 + 2*tgsi.MaxSamplerUnits; len(r.Resources) != want {
			t.Errorf("%s: %d resources, want %d", name, len(r.Resources), want)
		}
		c := r.Resources[ir.ResourceBinding{Group: 0, Binding: 0}]
		if c.Buffer == nil || *c.Buffer != constSlot || c.Texture != nil || c.Sampler != nil || c.Mutable {
			t.Errorf("%s: constants %+v, want only the buffer %d", name, c, constSlot)
		}
		for u := range tgsi.MaxSamplerUnits {
			tex := r.Resources[ir.ResourceBinding{Group: 0, Binding: tgsi.TextureBinding(u)}]
			if tex.Texture == nil || *tex.Texture != uint8(u) || tex.Buffer != nil || tex.Sampler != nil {
				t.Errorf("%s: texture of unit %d is %+v, want only the texture %d", name, u, tex, u)
			}
			samp := r.Resources[ir.ResourceBinding{Group: 0, Binding: tgsi.SamplerBinding(u)}]
			if samp.Sampler == nil || samp.Sampler.Slot != uint8(u) || samp.Sampler.IsInline || samp.Buffer != nil || samp.Texture != nil {
				t.Errorf("%s: sampler of unit %d is %+v, want only the sampler %d", name, u, samp, u)
			}
		}
	}
	vs := m["vs_main"].Resources[ir.ResourceBinding{}]
	fs := m["fs_main"].Resources[ir.ResourceBinding{}]
	if vs.Buffer == fs.Buffer {
		t.Error("the two entry points share the pointer of the constant slot")
	}
}

// TestShaderMSLOptions verifies each option that translateNagaMSL gives to naga, for both stages.
func TestShaderMSLOptions(t *testing.T) {
	var got []msl.Options
	saved := mslCompile
	t.Cleanup(func() { mslCompile = saved })
	mslCompile = func(m *ir.Module, o msl.Options) (string, msl.TranslationInfo, error) {
		got = append(got, o)
		return saved(m, o)
	}
	mslPair(t, drawVS, drawFS, nil)
	if len(got) != 2 {
		t.Fatalf("%d calls of msl.Compile, want 2", len(got))
	}
	policies := backend.BoundsCheckPolicies{
		Index:        backend.BoundsCheckReadZeroSkipWrite,
		Buffer:       backend.BoundsCheckReadZeroSkipWrite,
		ImageLoad:    backend.BoundsCheckReadZeroSkipWrite,
		BindingArray: backend.BoundsCheckReadZeroSkipWrite,
	}
	for i, want := range []backend.EntryPointSelector{
		{Stage: ir.StageVertex, Name: "vs_main"},
		{Stage: ir.StageFragment, Name: "fs_main"},
	} {
		o := got[i]
		if o.LangVersion != (msl.Version{Major: 2, Minor: 1}) {
			t.Errorf("%s: LangVersion %v, want 2.1", want.Name, o.LangVersion)
		}
		if !o.AllowAndForcePointSize {
			t.Errorf("%s: AllowAndForcePointSize is false", want.Name)
		}
		if o.FakeMissingBindings || o.SkipLoopBounding || o.SkipIntDivChecks {
			t.Errorf("%s: FakeMissingBindings %t, SkipLoopBounding %t, SkipIntDivChecks %t, want all false",
				want.Name, o.FakeMissingBindings, o.SkipLoopBounding, o.SkipIntDivChecks)
		}
		if o.BoundsCheckPolicies != policies {
			t.Errorf("%s: BoundsCheckPolicies %+v, want read zero and skip write for each", want.Name, o.BoundsCheckPolicies)
		}
		if o.EntryPoint == nil || *o.EntryPoint != want {
			t.Errorf("%s: EntryPoint %+v, want %+v", want.Name, o.EntryPoint, want)
		}
		if !reflect.DeepEqual(o.PerEntryPointMap, mslBindings()) {
			t.Errorf("%s: PerEntryPointMap differs from mslBindings", want.Name)
		}
		if o.InlineSamplers != nil || o.VertexPulling != nil || o.ClampFragDepth != nil || o.FixedSampleMask != nil {
			t.Errorf("%s: an option that the decoder does not use is set: %+v", want.Name, o)
		}
	}
}

// TestShaderMSLPointSize verifies that the vertex function writes the point size 1. Metal leaves the size of a
// point undefined without it. The fragment function has no such output.
func TestShaderMSLPointSize(t *testing.T) {
	pair := mslPair(t, drawVS, drawFS, nil)
	requireText(t, "vertex MSL", pair.vertexSource,
		[]string{"float _point_size [[point_size]];", "return vs_mainOutput { _tmp.pos, _tmp.v0_, 1.0 };"}, nil)
	if n := strings.Count(pair.vertexSource, "[[point_size]]"); n != 1 {
		t.Errorf("the vertex text has %d point sizes, want 1", n)
	}
	requireText(t, "fragment MSL", pair.fragmentSource, nil, []string{"point_size"})
}

// TestShaderMSLRoundBits verifies that ROUND calls round_bits in MSL, in both stages and without a loop. naga
// writes round of WGSL as metal::round, which rounds a half away from zero. The HLSL text of the same pair
// keeps round. The other rounding opcodes keep the function of Metal without a loop.
func TestShaderMSLRoundBits(t *testing.T) {
	vs, fs := opVS("ROUND TEMP[0], TEMP[0]"), opFS(nil, "ROUND TEMP[0], TEMP[0]")
	pair := mslPair(t, vs, fs, nil)
	for _, s := range []struct{ what, text string }{{"vertex", pair.vertexSource}, {"fragment", pair.fragmentSource}} {
		requireText(t, s.what+" MSL", s.text,
			[]string{"metal::float4 round_bits(", "metal::float4 trunc_bits(", " = round_bits("},
			[]string{"metal::round(", "metal::rint(", "floor_bits", "ceil_bits", "fract_bits"})
	}
	hlsl, err := translatePair(mustParseShader(t, vs), mustParseShader(t, fs), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct{ what, text string }{{"vertex", hlsl.vertexSource}, {"fragment", hlsl.fragmentSource}} {
		requireText(t, s.what+" HLSL", s.text, []string{"round("}, []string{"round_bits", "trunc_bits"})
	}
	for _, c := range []struct{ op, want string }{
		{"FLR", "metal::floor("}, {"CEIL", "metal::ceil("}, {"TRUNC", "metal::trunc("}, {"FRC", "metal::fract("},
	} {
		pair := mslPair(t, opVS(c.op+" TEMP[0], TEMP[0]"), opFS(nil, c.op+" TEMP[0], TEMP[0]"), nil)
		requireText(t, c.op+" vertex MSL", pair.vertexSource, []string{c.want}, []string{"_bits"})
		requireText(t, c.op+" fragment MSL", pair.fragmentSource, []string{c.want}, []string{"_bits"})
	}
	// A shader with a loop rounds with the helpers in each language, as before.
	loop := []string{"BGNLOOP :0", "BRK", "ENDLOOP :0", "ROUND TEMP[0], TEMP[0]", "FLR TEMP[1], TEMP[0]"}
	looped := mslPair(t, drawVS, opFS(nil, loop...), nil)
	requireText(t, "fragment MSL with a loop", looped.fragmentSource,
		[]string{" = round_bits(", " = floor_bits("}, []string{"metal::round(", "metal::floor("})
}

// TestShaderMSLOpcodes verifies the Metal text of the opcodes that need a function of the fragment stage: the
// bias of TXB, the discard of KILL_IF, and the derivatives of DDX and DDY.
func TestShaderMSLOpcodes(t *testing.T) {
	sampler := []string{"DCL SAMP[0]", "DCL SVIEW[0], 2D, FLOAT"}
	cases := []struct {
		name   string
		fs     string
		want   []string
		refuse []string
	}{
		{"TXB", opFS(sampler, "TXB TEMP[0], TEMP[0], SAMP[0], 2D"),
			[]string{"tex0_.sample(samp0_, ", ", metal::bias("}, []string{"metal::level("}},
		{"TEX", opFS(sampler, "TEX TEMP[0], TEMP[0], SAMP[0], 2D"),
			[]string{"tex0_.sample(samp0_, "}, []string{"metal::bias(", "metal::level("}},
		{"KILL_IF", opFS(nil, "KILL_IF TEMP[0].xxxx"),
			[]string{"metal::discard_fragment();", "metal::any("}, nil},
		{"DDX", opFS(nil, "DDX TEMP[0], TEMP[0]"), []string{"metal::dfdx("}, []string{"metal::dfdy("}},
		{"DDY", opFS(nil, "DDY TEMP[0], TEMP[0]"), []string{"metal::dfdy("}, []string{"metal::dfdx("}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pair := mslPair(t, drawVS, c.fs, nil)
			requireText(t, "fragment MSL", pair.fragmentSource, c.want, c.refuse)
		})
	}
	// A vertex shader samples the level 0, because it has no derivatives.
	pair := mslPair(t, texVS, drawFS, nil)
	requireText(t, "vertex MSL", pair.vertexSource, []string{"tex0_.sample(samp0_, ", ", metal::level(0.0))"}, []string{"metal::bias("})
}

// TestShaderMSLChecks verifies the checks that the options keep: a loop has a bound, an integer division calls
// the helper of naga, and an indirect constant outside the array reads zero.
func TestShaderMSLChecks(t *testing.T) {
	loop := mslPair(t, drawVS, opFS(nil, "BGNLOOP :0", "BRK", "ENDLOOP :0"), nil)
	requireText(t, "fragment MSL with a loop", loop.fragmentSource,
		[]string{"loop_bound", "if (metal::all(loop_bound == uint2(0u))) { break; }"}, nil)

	div := mslPair(t, drawVS, opFS(nil, "UDIV TEMP[0], TEMP[0], TEMP[0]", "UMOD TEMP[0], TEMP[0], TEMP[0]"), nil)
	requireText(t, "fragment MSL with a division", div.fragmentSource, []string{"naga_div(", "naga_mod("}, nil)

	indirect := mslPair(t, drawVS, opFS([]string{"DCL CONST[0..3]", "DCL ADDR[0]"},
		"UARL ADDR[0].x, TEMP[0].xxxx", "MOV TEMP[0], CONST[ADDR[0].x+1]"), nil)
	requireText(t, "fragment MSL with an indirect constant", indirect.fragmentSource,
		[]string{"< 4u) ? ", " : metal::uint4 {})"}, nil)
}

// TestShaderMSLUintInput verifies that an IN register of an unsigned format is an unsigned attribute that the
// vertex function converts to floats, as FormatRG16Uint needs. A float register stays a float attribute.
func TestShaderMSLUintInput(t *testing.T) {
	const uintVS = `VERT
DCL IN[0]
DCL IN[1]
DCL CONST[0]
DCL OUT[0], POSITION
DCL OUT[1], GENERIC[0]
IMM[0] FLT32 {0, 1, 0, 0}
  0: MOV OUT[0].xy, IN[0].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: MUL OUT[1], IN[1], CONST[0]
  4: END
`
	uints := mslPair(t, uintVS, drawFS, []tgsi.InputType{tgsi.InputFloat, tgsi.InputUint})
	requireText(t, "vertex MSL with an unsigned input", uints.vertexSource,
		[]string{"metal::float4 in0_ [[attribute(0)]];", "metal::uint4 in1u [[attribute(1)]];",
			"metal::float4 in1_ = static_cast<metal::float4>(in1u);"}, nil)
	floats := mslPair(t, uintVS, drawFS, nil)
	requireText(t, "vertex MSL with float inputs", floats.vertexSource,
		[]string{"metal::float4 in0_ [[attribute(0)]];", "metal::float4 in1_ [[attribute(1)]];"}, []string{"metal::uint4 in1u"})
	if uints.fragmentSource != floats.fragmentSource {
		t.Error("the input type of the vertex shader changes the fragment text")
	}
}

// TestShaderMSLEntryName verifies that the entry name comes from the translator. The name main is the name of
// a function that Metal reserves, so naga writes another name.
func TestShaderMSLEntryName(t *testing.T) {
	src := "@vertex fn main(@location(0) in0: vec4<f32>) -> @builtin(position) vec4<f32> {\n  return in0;\n}\n"
	text, name, err := compileMSL(src, ir.StageVertex, "main")
	if err != nil {
		t.Fatal(err)
	}
	if name == "" || name == "main" {
		t.Fatalf("entry name %q, want a name other than main", name)
	}
	if !strings.Contains(text, " "+name+"(") {
		t.Fatalf("MSL text lacks the entry name %q:\n%s", name, text)
	}
}

// bindingWGSL returns a fragment shader that reads a uniform at the binding number.
func bindingWGSL(binding int) string {
	return fmt.Sprintf("struct U { v: vec4<f32> }\n@group(0) @binding(%d) var<uniform> u: U;\n"+
		"@fragment fn fs_main() -> @location(0) vec4<f32> {\n  return u.v;\n}\n", binding)
}

// sizesWGSL is a fragment shader that reads the length of a runtime-sized array. Its MSL text needs a sizes
// buffer.
const sizesWGSL = `struct S { a: array<vec4<f32>> }
@group(0) @binding(0) var<storage, read> s: S;
@fragment fn fs_main() -> @location(0) vec4<f32> {
  return vec4<f32>(f32(arrayLength(&s.a)));
}
`

// TestShaderMSLErrors verifies that each bad input returns an error with the prefix of this package, and no
// text.
func TestShaderMSLErrors(t *testing.T) {
	triVS, triFS, _, _ := recordedShaders(t)
	constFS := mustParseShader(t, constantInterpFS)
	oversize := oversizeWGSL(8000)
	stage := func(src string, stage ir.ShaderStage, entry string) func() error {
		return func() error {
			text, name, err := compileMSL(src, stage, entry)
			if err != nil && (text != "" || name != "") {
				t.Errorf("got text of %d bytes and name %q with the error %v", len(text), name, err)
			}
			return err
		}
	}
	pair := func(vs, fs *tgsi.Shader) func() error {
		return func() error {
			p, err := translatePairFor(gpu3d.ShaderMSL, vs, fs, nil, nil, nil)
			if err != nil && p != (shaderPair{}) {
				t.Errorf("got the pair %+v with the error %v", p, err)
			}
			return err
		}
	}
	cases := []struct {
		name    string
		run     func() error
		text    string // a part of the error text
		wrapped error  // the error wraps this cause, or any cause for errAny
	}{
		{"missing brace", stage(missingBraceWGSL, ir.StageVertex, "vs_main"), "", errAny},
		{"missing entry", stage(validVertexWGSL, ir.StageVertex, "vs_absent"), "", backend.ErrEntryPointNotFound},
		{"wrong stage", stage(validVertexWGSL, ir.StageFragment, "vs_main"), "", backend.ErrEntryPointNotFound},
		{"above limit", stage(oversize, ir.StageVertex, "vs_main"), "MSL text is", nil},
		{"binding without a slot", stage(bindingWGSL(40), ir.StageFragment, "fs_main"), "", backend.ErrMissingBinding},
		{"buffer at a texture binding", stage(bindingWGSL(1), ir.StageFragment, "fs_main"), "", backend.ErrMissingBinding},
		{"sizes buffer", stage(sizesWGSL, ir.StageFragment, "fs_main"), "", errAny},
		{"wrong stages", pair(triFS, triVS), "VERT", errAny},
		{"constant input", pair(triVS, constFS), "CONSTANT", errAny},
		{"nil shaders", pair(nil, nil), "nil", errAny},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.run()
			if err == nil {
				t.Fatal("got no error")
			}
			if !strings.HasPrefix(err.Error(), "virgl: shader: ") {
				t.Fatalf("error %q lacks the prefix virgl: shader:", err)
			}
			if !strings.Contains(err.Error(), c.text) {
				t.Fatalf("error %q lacks %q", err, c.text)
			}
			switch c.wrapped {
			case nil:
			case errAny:
				if errors.Unwrap(err) == nil {
					t.Fatalf("error %q does not wrap its cause", err)
				}
			default:
				if !errors.Is(err, c.wrapped) {
					t.Fatalf("error %q does not wrap %q", err, c.wrapped)
				}
			}
		})
	}
	// The binding 0 has a slot, so the same shader translates with it.
	if _, _, err := compileMSL(bindingWGSL(0), ir.StageFragment, "fs_main"); err != nil {
		t.Errorf("binding 0: %v", err)
	}
}

// errAny tells TestShaderMSLErrors that an error wraps some cause.
var errAny = errors.New("any cause")

// TestShaderMSLSizeLimit verifies the limit of maxShaderBytes at its edge, with a translator that returns a
// text of a set size. The limit of MSL is the limit of HLSL and of gpu3d.
func TestShaderMSLSizeLimit(t *testing.T) {
	saved := nagaTranslateMSL
	t.Cleanup(func() { nagaTranslateMSL = saved })
	for _, n := range []int{1, maxShaderBytes, maxShaderBytes + 1, 4 * maxShaderBytes} {
		nagaTranslateMSL = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
			return strings.Repeat("m", n), map[string]string{"vs_main": "vs_main"}, nil
		}
		text, name, err := compileMSL(validVertexWGSL, ir.StageVertex, "vs_main")
		desc := gpu3d.PipelineDesc{VertexSource: strings.Repeat("m", n), FragmentSource: "f", VertexEntry: "v", FragmentEntry: "f"}
		want := n <= 256<<10
		if (err == nil) != want || (desc.Validate() == nil) != want {
			t.Fatalf("%d bytes of MSL: virgl error %v and gpu3d error %v, want both accepted: %t", n, err, desc.Validate(), want)
		}
		if want && (len(text) != n || name != "vs_main") {
			t.Errorf("%d bytes of MSL: got %d bytes and the name %q", n, len(text), name)
		}
		if !want {
			if text != "" || name != "" {
				t.Errorf("%d bytes of MSL: got %d bytes and the name %q with an error", n, len(text), name)
			}
			if msg := fmt.Sprintf("virgl: shader: MSL text is %d bytes, the limit is 262144", n); err.Error() != msg {
				t.Errorf("error %q, want %q", err, msg)
			}
		}
	}
	// A translator that returns no name of the entry point is an error.
	nagaTranslateMSL = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
		return "text", map[string]string{"other": "other"}, nil
	}
	_, _, err := compileMSL(validVertexWGSL, ir.StageVertex, "vs_main")
	if want := "virgl: shader: entry point vs_main has no MSL name"; err == nil || err.Error() != want {
		t.Errorf("error %v, want %q", err, want)
	}
}

// TestShaderMSLSizesBuffer verifies that a text that needs a sizes buffer is refused, also when naga returns
// it without an error. The device binds no sizes buffer, so the shader would read a length that is not there.
func TestShaderMSLSizesBuffer(t *testing.T) {
	saved := mslCompile
	t.Cleanup(func() { mslCompile = saved })
	calls := 0
	mslCompile = func(m *ir.Module, o msl.Options) (string, msl.TranslationInfo, error) {
		calls++
		text, info, err := saved(m, o)
		info.RequiresSizesBuffer = true
		return text, info, err
	}
	text, name, err := compileMSL(validVertexWGSL, ir.StageVertex, "vs_main")
	if !errors.Is(err, errSizesBuffer) || text != "" || name != "" {
		t.Fatalf("got %d bytes, the name %q, and the error %v, want only the error of the sizes buffer", len(text), name, err)
	}
	if want := "virgl: shader: the MSL text needs a sizes buffer, which is not supported"; err.Error() != want {
		t.Errorf("error %q, want %q", err, want)
	}
	_, err = translatePairFor(gpu3d.ShaderMSL, mustParseShader(t, drawVS), mustParseShader(t, drawFS), nil, nil, nil)
	if !errors.Is(err, errSizesBuffer) {
		t.Errorf("pair: error %v, want the error of the sizes buffer", err)
	}
	if calls != 2 {
		t.Errorf("%d calls of msl.Compile, want 2: the pair stops at its vertex stage", calls)
	}
	// The HLSL path does not call msl.Compile.
	if _, err := translatePair(mustParseShader(t, drawVS), mustParseShader(t, drawFS), nil, nil, nil); err != nil {
		t.Errorf("HLSL pair: %v", err)
	}
	if calls != 2 {
		t.Errorf("the HLSL pair called msl.Compile")
	}
}

// TestShaderMSLTranslatorPanic verifies that a panic in the MSL translator becomes an error, in the function
// that the decoder replaces and inside msl.Compile. The HLSL translator has its own function.
func TestShaderMSLTranslatorPanic(t *testing.T) {
	savedTranslate, savedCompile := nagaTranslateMSL, mslCompile
	t.Cleanup(func() { nagaTranslateMSL, mslCompile = savedTranslate, savedCompile })

	nagaTranslateMSL = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
		panic("naga msl boom")
	}
	text, name, err := compileMSL(validVertexWGSL, ir.StageVertex, "vs_main")
	if want := "virgl: shader: translator panic: naga msl boom"; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	if text != "" || name != "" {
		t.Fatalf("got text of %d bytes and name %q after a panic", len(text), name)
	}
	if _, _, err := compileHLSL(validVertexWGSL, ir.StageVertex, "vs_main"); err != nil {
		t.Errorf("HLSL after a panic of the MSL translator: %v", err)
	}
	pair, err := translatePairFor(gpu3d.ShaderMSL, mustParseShader(t, drawVS), mustParseShader(t, drawFS), nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "translator panic") || pair != (shaderPair{}) {
		t.Errorf("pair: %+v and error %v, want only the error of the panic", pair, err)
	}

	nagaTranslateMSL = savedTranslate
	mslCompile = func(*ir.Module, msl.Options) (string, msl.TranslationInfo, error) {
		var m map[string]int
		m["boom"] = 1 // a runtime error, as a bug of naga gives
		return "", msl.TranslationInfo{}, nil
	}
	text, name, err = compileMSL(validVertexWGSL, ir.StageVertex, "vs_main")
	if err == nil || !strings.HasPrefix(err.Error(), "virgl: shader: translator panic: ") || text != "" || name != "" {
		t.Fatalf("got %d bytes, the name %q, and the error %v, want only the error of the panic", len(text), name, err)
	}

	// The HLSL translator that panics does not change MSL.
	mslCompile = savedCompile
	savedHLSL := nagaTranslate
	t.Cleanup(func() { nagaTranslate = savedHLSL })
	nagaTranslate = func(string, ir.ShaderStage, string) (string, map[string]string, error) { panic("hlsl boom") }
	if _, _, err := compileMSL(validVertexWGSL, ir.StageVertex, "vs_main"); err != nil {
		t.Errorf("MSL after a panic of the HLSL translator: %v", err)
	}
}

// TestShaderMSLDeterministic verifies that translating the same pair to MSL twice gives the same text.
func TestShaderMSLDeterministic(t *testing.T) {
	triVS, triFS, clearVS, clearFS := recordedShaders(t)
	for _, c := range []struct {
		name   string
		vs, fs *tgsi.Shader
	}{{"triangle", triVS, triFS}, {"clear", clearVS, clearFS}} {
		first, err := translatePairFor(gpu3d.ShaderMSL, c.vs, c.fs, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5 {
			again, err := translatePairFor(gpu3d.ShaderMSL, c.vs, c.fs, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if again != first {
				t.Fatalf("%s: run %d differs from the first run", c.name, i+2)
			}
		}
	}
}

// TestShaderMSLKeepsNoSource verifies that no string of a pair in MSL points into the WGSL text of naga, as
// TestShaderKeepsNoSource does for HLSL.
func TestShaderMSLKeepsNoSource(t *testing.T) {
	var sources []string
	saved := nagaTranslateMSL
	t.Cleanup(func() { nagaTranslateMSL = saved })
	nagaTranslateMSL = func(src string, stage ir.ShaderStage, entry string) (string, map[string]string, error) {
		sources = append(sources, src)
		return saved(src, stage, entry)
	}
	pair := mslPair(t, drawVS, drawFS, nil)
	if len(sources) != 2 {
		t.Fatalf("%d WGSL texts, want 2", len(sources))
	}
	for _, src := range sources {
		if !strings.Contains(src, "fn vs_main(") && !strings.Contains(src, "fn fs_main(") {
			t.Errorf("a WGSL text has no entry point of tgsi:\n%s", src)
		}
	}
	for _, s := range []string{pair.vertexSource, pair.fragmentSource, pair.vertexEntry, pair.fragmentEntry} {
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		for _, src := range sources {
			if first := uintptr(unsafe.Pointer(unsafe.StringData(src))); p >= first && p < first+uintptr(len(src)) {
				t.Errorf("a string of %d bytes points into a WGSL text of %d bytes", len(s), len(src))
			}
		}
	}
}

// TestShaderMSLLargest translates the largest shader that the parser accepts to MSL. naga writes a longer
// text for MSL than for HLSL: this shader has 203 KiB of HLSL and 264 KiB of MSL with naga v0.22.8. So the
// result is a pair inside the limit, or the error of the limit and no text. A shader of half that size
// has a text inside the limit.
func TestShaderMSLLargest(t *testing.T) {
	_, triFS, _, _ := recordedShaders(t)
	pair, err := translatePairFor(gpu3d.ShaderMSL, mustParseShader(t, bigVertexText()), triFS, nil, nil, nil)
	switch {
	case err == nil:
		t.Logf("MSL bytes: vertex %d, fragment %d", len(pair.vertexSource), len(pair.fragmentSource))
		if n := len(pair.vertexSource); n == 0 || n > maxShaderBytes {
			t.Errorf("the vertex text has %d bytes, want 1 to %d", n, maxShaderBytes)
		}
	case !strings.HasPrefix(err.Error(), "virgl: shader: MSL text is ") || !strings.HasSuffix(err.Error(), ", the limit is 262144"):
		t.Errorf("error %q, want the error of the size limit", err)
	default:
		t.Logf("the largest shader is refused: %v", err)
		if pair != (shaderPair{}) {
			t.Errorf("got the pair %+v with an error", pair)
		}
	}

	// 250 instructions of the same kind.
	var b strings.Builder
	b.WriteString("VERT\nDCL IN[0]\nDCL IN[1]\nDCL OUT[0], POSITION\nDCL OUT[1].xyz, GENERIC[0]\n")
	b.WriteString("DCL CONST[0]\nDCL TEMP[0..995]\nIMM[0] FLT32 {0, 1, 0, 0}\n")
	n := 0
	for ; n < 246; n++ {
		fmt.Fprintf(&b, "  %d: MAD TEMP[%d].xyz, TEMP[%d].xyzw, CONST[0].yxwz, TEMP[%d].wzyx\n", n, n%996, (n+1)%996, (n+2)%996)
	}
	for _, inst := range []string{"MOV OUT[0].xy, IN[0].xyxx", "MOV OUT[0].z, IMM[0].xxxx", "MOV OUT[0].w, IMM[0].yyyy", "MOV OUT[1].xyz, TEMP[0].xyzx"} {
		fmt.Fprintf(&b, "  %d: %s\n", n, inst)
		n++
	}
	fmt.Fprintf(&b, "  %d: END\n", n)
	half, err := translatePairFor(gpu3d.ShaderMSL, mustParseShader(t, b.String()), triFS, nil, nil, nil)
	if err != nil {
		t.Fatalf("a shader of %d instructions: %v", n+1, err)
	}
	if got := len(half.vertexSource); got == 0 || got > maxShaderBytes {
		t.Errorf("a shader of %d instructions has %d bytes of MSL, want 1 to %d", n+1, got, maxShaderBytes)
	}
}
