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

package tgsi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wantTriangleFS is the WGSL text of the recorded triangle fragment shader.
const wantTriangleFS = `struct FSConst { c: array<vec4<u32>, 1> }
@group(0) @binding(0) var<uniform> fc: FSConst;
struct FSIn { @location(0) v0: vec4<f32> }
@fragment fn fs_main(fin: FSIn) -> @location(0) vec4<f32> {
  let in0 = fin.v0;
  let imm0 = vec4<u32>(1065353216u, 0u, 0u, 0u);
  var o0 = vec4<u32>();
  var t0 = vec4<u32>();
  var t1 = vec4<u32>();
  var t2 = vec4<u32>();
  var t3 = vec4<u32>();
  var r = vec4<u32>();
  var f = vec4<f32>();
  r = (bitcast<vec4<u32>>(in0.xyzx));
  o0 = select(o0, r, vec4<bool>(true, true, true, false));
  r = (imm0.xxxx);
  o0 = select(o0, r, vec4<bool>(false, false, false, true));
  return bitcast<vec4<f32>>(o0);
}
`

// maxFuzzImmediates is the largest number of immediates that a fuzzed partner declares.
const maxFuzzImmediates = 80

// richVertexPartner returns a vertex shader that writes every varying kind that the fuzzed
// fragment shaders may read. It declares n immediates, and each one is read.
func richVertexPartner(n int) string {
	lines := []string{
		"VERT",
		"DCL IN[0]",
		"DCL OUT[0], POSITION",
		"DCL OUT[1], GENERIC[0]",
		"DCL OUT[2], GENERIC[1]",
		"DCL OUT[3], COLOR[0]",
		"DCL OUT[4], TEXCOORD[0]",
		"DCL OUT[5], FOG",
		"DCL TEMP[0]",
	}
	lines = append(lines, immLines(n)...)
	insts := []string{
		"MOV OUT[0], IN[0]",
		"MOV OUT[1], IN[0]",
		"MOV OUT[2], IN[0]",
		"MOV OUT[3], IN[0]",
		"MOV OUT[4], IN[0]",
		"MOV OUT[5], IN[0]",
	}
	insts = append(insts, immReads(n)...)
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// richFragmentPartner returns a fragment shader that reads every varying kind that the fuzzed
// vertex shaders may write. It declares n immediates, and each one is read.
func richFragmentPartner(n int) string {
	lines := []string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL IN[1], GENERIC[1], PERSPECTIVE",
		"DCL IN[2], COLOR[0], COLOR",
		"DCL IN[3], TEXCOORD[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL TEMP[0..1]",
	}
	lines = append(lines, immLines(n)...)
	insts := immReads(n)
	insts = append(insts,
		"ADD TEMP[0], IN[0], IN[1]",
		"MUL TEMP[1], IN[2], IN[3]",
		"ADD OUT[0], TEMP[0], TEMP[1]",
	)
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// allKindsFragment returns a fragment shader that declares 256 registers of each kind.
func allKindsFragment() string {
	lines := []string{
		"FRAG",
		"DCL IN[0..255], GENERIC[0]",
		"DCL OUT[0], COLOR",
		"DCL OUT[1..255], COLOR[1]",
		"DCL TEMP[0..255]",
		"DCL CONST[0..255]",
	}
	lines = append(lines, immLines(256)...)
	var insts []string
	for k := 0; k < 256; k++ {
		insts = append(insts, fmt.Sprintf("MAD TEMP[%d], IN[%d], CONST[%d], IMM[%d]", k, k, k, k))
	}
	for k := 0; k < 255; k++ {
		insts = append(insts, fmt.Sprintf("MOV OUT[%d], TEMP[%d]", k, k))
	}
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// partnerVertex returns the recorded triangle vertex shader.
func partnerVertex(t *testing.T) *Shader {
	t.Helper()
	return parseText(t, readShader(t, "triangle_vs.tgsi"))
}

// fragmentPipeline links vs with fs and returns the fragment text or the first error.
func fragmentPipeline(vs, fs *Shader) (string, error) {
	l, err := LinkStages(vs, fs)
	if err != nil {
		return "", err
	}
	return FragmentWGSL(fs, l)
}

// opcodeFragment returns a fragment shader that runs inst and then copies TEMP[0] to COLOR.
func opcodeFragment(inst string) string {
	return strings.Join([]string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL IN[1], GENERIC[1], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL CONST[0..1]",
		"DCL TEMP[0..3]",
		"DCL ADDR[0]",
		"IMM[0] FLT32 {1, 0.5, -1, 0}",
		"0: " + inst,
		"1: MOV OUT[0], TEMP[0]",
		"2: END",
	}, "\n")
}

// TestFragmentKill verifies the text of KILL_IF. It discards the pixel when one component is below 0.
func TestFragmentKill(t *testing.T) {
	fs := parseText(t, strings.Join([]string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL TEMP[0]",
		"0: KILL_IF -TEMP[0].xxxx",
		"1: KILL_IF IN[0]",
		"2: MOV OUT[0], IN[0]",
		"3: END",
	}, "\n"))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  if (any((-(bitcast<vec4<f32>>(t0.xxxx))) < vec4<f32>(0.0))) { discard; }")
	requireLine(t, text, "  if (any((in0.xyzw) < vec4<f32>(0.0))) { discard; }")
}

// TestFragmentOrigin verifies that a shader without the POSITION input accepts the origin UPPER_LEFT,
// LOWER_LEFT, or no origin property.
func TestFragmentOrigin(t *testing.T) {
	for _, origin := range []string{"", "PROPERTY FS_COORD_ORIGIN UPPER_LEFT", lowerLeft} {
		fs := parseText(t, fragmentWith(origin, "DCL IN[0], GENERIC[0], PERSPECTIVE"))
		text, err := fragmentPipeline(partnerVertex(t), fs)
		if err != nil {
			t.Fatalf("%q: %v", origin, err)
		}
		requireWGSL(t, text)
	}
}

// TestFragmentLowerLeft verifies that a shader with the origin LOWER_LEFT reads the position of the
// pixel as it is. The kill recording shows that the y of that position is the row of the resource plus 0.5.
func TestFragmentLowerLeft(t *testing.T) {
	fs := parseText(t, strings.Join([]string{
		"FRAG",
		"PROPERTY FS_COORD_ORIGIN LOWER_LEFT",
		"PROPERTY FS_COORD_PIXEL_CENTER HALF_INTEGER",
		"DCL IN[0], POSITION, LINEAR",
		"DCL OUT[0], COLOR",
		"0: MOV OUT[0], IN[0]",
		"1: END",
	}, "\n"))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  let in0 = fin.pos;")
	requireLine(t, text, "  return bitcast<vec4<f32>>(o0);")
}

// TestFragmentRecorded writes the recorded fragment shaders and validates the text with naga.
func TestFragmentRecorded(t *testing.T) {
	tests := []struct {
		name   string
		stream string
		want   string
	}{
		{"triangle", "../../testdata/limited/triangle.stream", wantTriangleFS},
		{"triangle first recording", "../../testdata/triangle.stream", wantTriangleFS},
		{"clear", "../../testdata/limited/clear.stream", ""},
		{"clear first recording", "../../testdata/clear.stream", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vsText, fsText := recordedPair(t, tc.stream)
			vs, fs := parseText(t, vsText), parseText(t, fsText)
			l, err := LinkStages(vs, fs)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := VertexWGSL(vs, l); err != nil {
				t.Fatal(err)
			}
			text, err := FragmentWGSL(fs, l)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
			if tc.want != "" && text != tc.want {
				t.Errorf("FragmentWGSL text\n%s\nwant\n%s", text, tc.want)
			}
		})
	}
}

// TestFragmentText verifies the fragment text of the shapes that the recordings do not hold.
func TestFragmentText(t *testing.T) {
	t.Run("no input has no parameter", func(t *testing.T) {
		vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]"))
		fs := parseText(t, fragmentWith("DCL CONST[0..3]", "DCL TEMP[0]"))
		text, err := fragmentPipeline(vs, fs)
		if err != nil {
			t.Fatal(err)
		}
		requireWGSL(t, text)
		requireLine(t, text, "struct FSConst { c: array<vec4<u32>, 4> }")
		requireLine(t, text, "@fragment fn fs_main() -> @location(0) vec4<f32> {")
		requireLine(t, text, "  var o0 = vec4<u32>();")
		requireLine(t, text, "  return bitcast<vec4<f32>>(o0);")
		if strings.Contains(text, "FSIn") {
			t.Errorf("a shader without input declares FSIn:\n%s", text)
		}
	})
	t.Run("color 0 is returned, color 1 is ignored", func(t *testing.T) {
		fs := parseText(t, "FRAG\nDCL OUT[0], COLOR[1]\nDCL OUT[1], COLOR[0]\n0: END")
		text, err := FragmentWGSL(fs, Linkage{})
		if err != nil {
			t.Fatal(err)
		}
		requireWGSL(t, text)
		requireLine(t, text, "  var o0 = vec4<u32>();")
		requireLine(t, text, "  return bitcast<vec4<f32>>(o1);")
	})
	t.Run("color interpolation is perspective", func(t *testing.T) {
		vs := parseText(t, vertexWith("DCL OUT[1], COLOR[0]"))
		fs := parseText(t, fragmentWith("DCL IN[0], COLOR[0], COLOR"))
		l, err := LinkStages(vs, fs)
		if err != nil {
			t.Fatal(err)
		}
		text, err := FragmentWGSL(fs, l)
		if err != nil {
			t.Fatal(err)
		}
		requireWGSL(t, text)
		requireLine(t, text, "struct FSIn { @location(0) v0: vec4<f32> }")
	})
}

// TestFragmentNoColorOutput verifies that a fragment shader without COLOR[0] returns zero.
func TestFragmentNoColorOutput(t *testing.T) {
	fs := parseText(t, "FRAG\nDCL OUT[0], COLOR[1]\n0: END")
	text, err := FragmentWGSL(fs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  return vec4<f32>();")
}

// TestFragmentColorIndex verifies that only COLOR[0] is the color output.
func TestFragmentColorIndex(t *testing.T) {
	t.Run("COLOR 4 is not COLOR 0", func(t *testing.T) {
		fs := parseText(t, "FRAG\nDCL OUT[0], COLOR[0]\nDCL OUT[1], COLOR[4]\n0: END")
		text, err := FragmentWGSL(fs, Linkage{})
		if err != nil {
			t.Fatal(err)
		}
		requireWGSL(t, text)
		requireLine(t, text, "  return bitcast<vec4<f32>>(o0);")
	})
	t.Run("COLOR 4 alone gives zero", func(t *testing.T) {
		fs := parseText(t, "FRAG\nDCL OUT[0], COLOR[4]\n0: END")
		text, err := FragmentWGSL(fs, Linkage{})
		if err != nil {
			t.Fatal(err)
		}
		requireWGSL(t, text)
		requireLine(t, text, "  return vec4<f32>();")
	})
}

// fragmentErrorCases lists fragment shaders that the fragment writer or the linker refuses.
var fragmentErrorCases = []struct {
	name string
	text string
	want string
}{
	{"IN without semantic", "FRAG\nDCL IN[0]\nDCL OUT[0], COLOR\n0: END", "IN[0] has no semantic"},
	{"FACE input", "FRAG\nDCL IN[0], FACE\nDCL OUT[0], COLOR\n0: END", "IN semantic FACE is not supported"},
	{"PRIMID input", "FRAG\nDCL IN[0], PRIMID\nDCL OUT[0], COLOR\n0: END", "IN semantic PRIMID is not supported"},
	{"PCOORD input", "FRAG\nDCL IN[0], PCOORD\nDCL OUT[0], COLOR\n0: END", "IN semantic PCOORD is not supported"},
	{"NORMAL input", "FRAG\nDCL IN[0], NORMAL\nDCL OUT[0], COLOR\n0: END", "IN semantic NORMAL is not supported"},
	{"system value", "FRAG\nDCL SV[0], INSTANCEID\nDCL OUT[0], COLOR\n0: END", "with semantic INSTANCEID is not supported"},
	{"LINEAR interpolation", "FRAG\nDCL IN[0], GENERIC[0], LINEAR\nDCL OUT[0], COLOR\n0: END", "interpolation LINEAR is not supported"},
	{"CONSTANT interpolation", "FRAG\nDCL IN[0], GENERIC[0], CONSTANT\nDCL OUT[0], COLOR\n0: END", "IN[0] interpolation CONSTANT is not supported"},
	{"input declared twice", "FRAG\nDCL IN[0], GENERIC[0]\nDCL IN[1], GENERIC[0]\nDCL OUT[0], COLOR\n0: END", "GENERIC[0] is declared twice"},
	{"POSITION input with index 1", "FRAG\nPROPERTY FS_COORD_ORIGIN LOWER_LEFT\nDCL IN[0], POSITION[1]\nDCL OUT[0], COLOR\n0: END", "POSITION[1] input is not supported"},
	{"POSITION input without an origin", "FRAG\nDCL IN[0], POSITION, LINEAR\nDCL OUT[0], COLOR\n0: END",
		"the POSITION input needs the property FS_COORD_ORIGIN LOWER_LEFT, the origin is 0"},
	{"POSITION input with UPPER_LEFT", "FRAG\nPROPERTY FS_COORD_ORIGIN UPPER_LEFT\nDCL IN[0], POSITION, LINEAR\nDCL OUT[0], COLOR\n0: END",
		"the POSITION input needs the property FS_COORD_ORIGIN LOWER_LEFT, the origin is 0"},
	{"COLOR 0 declared twice", "FRAG\nDCL OUT[0], COLOR\nDCL OUT[1], COLOR[0]\n0: END", "COLOR[0] is declared twice"},
	{"POSITION output", "FRAG\nDCL OUT[0], COLOR\nDCL OUT[1], POSITION\n0: END", "OUT semantic POSITION is not supported"},
	{"STENCIL output", "FRAG\nDCL OUT[0], COLOR\nDCL OUT[1], STENCIL\n0: END", "OUT semantic STENCIL is not supported"},
	{"output without semantic", "FRAG\nDCL OUT[0], COLOR\nDCL OUT[1]\n0: END", "OUT[1] has no semantic"},
	{"generic output", "FRAG\nDCL OUT[0], COLOR\nDCL OUT[1], GENERIC[0]\n0: END", "OUT semantic GENERIC is not supported"},
	{"FS_COORD_ORIGIN", "FRAG\nPROPERTY FS_COORD_ORIGIN 2\nDCL OUT[0], COLOR\n0: END", "property FS_COORD_ORIGIN is 2"},
	{"FS_COORD_PIXEL_CENTER", "FRAG\nPROPERTY FS_COORD_PIXEL_CENTER INTEGER\nDCL OUT[0], COLOR\n0: END", "property FS_COORD_PIXEL_CENTER is 1"},
}

// TestFragmentErrors verifies each refusal of the fragment writer and the linker.
func TestFragmentErrors(t *testing.T) {
	t.Run("wrong stage", func(t *testing.T) {
		_, err := FragmentWGSL(partnerVertex(t), Linkage{})
		requireTGSIError(t, err, "FragmentWGSL needs a FRAG shader")
	})
	t.Run("link without a fragment input", func(t *testing.T) {
		fs := parseText(t, fragmentWith("DCL IN[0], GENERIC[0], PERSPECTIVE"))
		l := Linkage{Fragment: []Link{{Semantic: "GENERIC", Index: 0}}}
		_, err := FragmentWGSL(fs, l)
		requireTGSIError(t, err, "does not match the linked inputs of the shader")
	})
	for _, tc := range fragmentErrorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fragmentPipeline(partnerVertex(t), parseText(t, tc.text))
			requireTGSIError(t, err, tc.want)
		})
	}
}

// TestFragmentImmediateNames verifies that 70 immediates, each one read, pass naga.
func TestFragmentImmediateNames(t *testing.T) {
	fs := parseText(t, immediateProgram("FRAG", 70))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireContains(t, text, "  let imm32 = vec4<u32>(")
	requireContains(t, text, "  let imm69 = vec4<u32>(")
}

// TestFragmentConstantLimit verifies that a fragment shader accepts 4096 constant vectors.
func TestFragmentConstantLimit(t *testing.T) {
	fs := parseText(t, fragmentWith("DCL CONST[0..4095]"))
	text, err := FragmentWGSL(fs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "struct FSConst { c: array<vec4<u32>, 4096> }")
}

// TestFragmentRegisterLimit verifies that 1024 IN, OUT, and TEMP registers pass and 1025 are refused.
// fragmentWith declares OUT[0], so one register is already in use.
func TestFragmentRegisterLimit(t *testing.T) {
	ok := parseText(t, fragmentWith("DCL TEMP[0..1022]"))
	if _, err := FragmentWGSL(ok, Linkage{}); err != nil {
		t.Fatal(err)
	}
	over := parseText(t, fragmentWith("DCL TEMP[0..1023]"))
	_, err := FragmentWGSL(over, Linkage{})
	requireTGSIError(t, err, "1025 registers, the limit is 1024")
}

// TestFragmentAllKinds verifies that a shader with 256 registers of each kind passes naga.
func TestFragmentAllKinds(t *testing.T) {
	fs := parseText(t, allKindsFragment())
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	for _, name := range []string{"in255", "o255", "t255", "imm255", "fc.c[255]"} {
		requireContains(t, text, name)
	}
}

// TestFragmentDeterministic verifies that two calls give the same text.
func TestFragmentDeterministic(t *testing.T) {
	vs := parseText(t, richVertexPartner(3))
	fs := parseText(t, richFragmentPartner(3))
	first, err := fragmentPipeline(vs, fs)
	if err != nil {
		t.Fatal(err)
	}
	second, err := fragmentPipeline(vs, fs)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Error("two calls give different texts")
	}
}

// requireTGSIPrefix fails the test unless err starts with "tgsi: ".
func requireTGSIPrefix(t *testing.T, err error) {
	t.Helper()
	if !strings.HasPrefix(err.Error(), "tgsi: ") {
		t.Fatalf("error %q does not start with tgsi: ", err)
	}
}

// fuzzVertex writes the vertex text of vs and the fragment text of the rich partner.
// The partner declares n immediates.
func fuzzVertex(t *testing.T, vs *Shader, n int) {
	t.Helper()
	fs := parseText(t, richFragmentPartner(n))
	l, err := LinkStages(vs, fs)
	if err != nil {
		requireTGSIPrefix(t, err)
		return
	}
	vtext, err := VertexWGSL(vs, l)
	if err != nil {
		requireTGSIPrefix(t, err)
	} else {
		requireWGSL(t, vtext)
	}
	ftext, err := FragmentWGSL(fs, l)
	if err != nil {
		t.Fatalf("the partner fragment shader: %v", err)
	}
	requireWGSL(t, ftext)
}

// fuzzFragment writes the fragment text of fs and the vertex text of the rich partner.
// The partner declares n immediates.
func fuzzFragment(t *testing.T, fs *Shader, n int) {
	t.Helper()
	vs := parseText(t, richVertexPartner(n))
	l, err := LinkStages(vs, fs)
	if err != nil {
		requireTGSIPrefix(t, err)
		return
	}
	ftext, err := FragmentWGSL(fs, l)
	if err != nil {
		requireTGSIPrefix(t, err)
	} else {
		requireWGSL(t, ftext)
	}
	vtext, err := VertexWGSL(vs, l)
	if err != nil {
		t.Fatalf("the partner vertex shader: %v", err)
	}
	requireWGSL(t, vtext)
}

// FuzzWGSL verifies that each accepted shader gives an error with the tgsi prefix or a text that naga accepts.
// The fuzz byte sets the number of immediates of the partner shader, from 0 to 80.
func FuzzWGSL(f *testing.F) {
	for _, name := range shaderFiles {
		data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "shaders", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(data), uint8(0))
	}
	f.Add(richVertexPartner(0), uint8(maxFuzzImmediates))
	f.Add(richFragmentPartner(0), uint8(maxFuzzImmediates))
	for _, r := range instRows {
		f.Add(instProgram(r.op), uint8(0))
	}
	f.Add(flowFragment, uint8(0))
	f.Add(nestedBlocks(false, maxDepth), uint8(0))
	f.Add(nestedBlocks(true, maxDepth), uint8(0))
	f.Fuzz(func(t *testing.T, text string, immediates uint8) {
		s, err := Parse(text)
		if err != nil {
			return
		}
		n := int(immediates) % (maxFuzzImmediates + 1)
		if s.Vertex {
			fuzzVertex(t, s, n)
		} else {
			fuzzFragment(t, s, n)
		}
	})
}
