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
	"strings"
	"testing"

	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"
)

// wantTriangleVS is the WGSL text of the recorded triangle vertex shader.
const wantTriangleVS = `struct VSConst { c: array<vec4<u32>, 1>, sys: vec4<f32> }
@group(0) @binding(0) var<uniform> vc: VSConst;
struct VSOut { @builtin(position) pos: vec4<f32>, @location(0) v0: vec4<f32> }
@vertex fn vs_main(@location(0) in0: vec4<f32>, @location(1) in1: vec4<f32>) -> VSOut {
  let imm0 = vec4<u32>(0u, 1065353216u, 0u, 0u);
  var o0 = vec4<u32>();
  var o1 = vec4<u32>();
  var t0 = vec4<u32>();
  var t1 = vec4<u32>();
  var t2 = vec4<u32>();
  var t3 = vec4<u32>();
  var r = vec4<u32>();
  var f = vec4<f32>();
  var out: VSOut;
  r = (bitcast<vec4<u32>>(in1.xyzx));
  o1 = select(o1, r, vec4<bool>(true, true, true, false));
  r = (bitcast<vec4<u32>>(in0.xyxx));
  o0 = select(o0, r, vec4<bool>(true, true, false, false));
  r = (imm0.xxxx);
  o0 = select(o0, r, vec4<bool>(false, false, true, false));
  r = (imm0.yyyy);
  o0 = select(o0, r, vec4<bool>(false, false, false, true));
  out.pos = bitcast<vec4<f32>>(o0);
  out.pos.y *= vc.sys.x;
  if (vc.sys.y == 1.0) { out.pos.z = (out.pos.z + out.pos.w) * 0.5; }
  out.v0 = bitcast<vec4<f32>>(o1);
  return out;
}
`

// parseText parses text and fails the test on error.
func parseText(t *testing.T, text string) *Shader {
	t.Helper()
	s, err := Parse(text)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

// requireWGSL fails the test unless naga parses and validates text.
func requireWGSL(t *testing.T, text string) {
	t.Helper()
	m, _, err := wgsl.Parse(text, wgsl.ParseOptions{})
	if err != nil {
		t.Fatalf("wgsl.Parse: %v\n%s", err, text)
	}
	if _, err := valid.Validate(m, valid.Options{}); err != nil {
		t.Fatalf("valid.Validate: %v\n%s", err, text)
	}
}

// requireLine fails the test unless text has a line equal to want.
func requireLine(t *testing.T, text, want string) {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if line == want {
			return
		}
	}
	t.Errorf("text has no line %q\n%s", want, text)
}

// requireContains fails the test unless text contains want.
func requireContains(t *testing.T, text, want string) {
	t.Helper()
	if !strings.Contains(text, want) {
		t.Errorf("text has no %q", want)
	}
}

// requireTGSIError fails the test unless err starts with "tgsi: " and contains want.
func requireTGSIError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one containing %q", want)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "tgsi: ") || !strings.Contains(msg, want) {
		t.Fatalf("error %q, want prefix %q and text %q", msg, "tgsi: ", want)
	}
}

// recordedPair returns the vertex and fragment texts that a recording holds.
func recordedPair(t *testing.T, path string) (string, string) {
	t.Helper()
	var vs, fs string
	for _, rec := range recordedShaders(t, path) {
		if rec.stage == 0 && vs == "" {
			vs = rec.text
		}
		if rec.stage == 1 && fs == "" {
			fs = rec.text
		}
	}
	if vs == "" || fs == "" {
		t.Fatalf("%s holds no vertex and fragment pair", path)
	}
	return vs, fs
}

// partnerFragment returns the recorded triangle fragment shader.
func partnerFragment(t *testing.T) *Shader {
	t.Helper()
	return parseText(t, readShader(t, "triangle_fs.tgsi"))
}

// vertexPipeline links vs with fs and returns the vertex text or the first error.
func vertexPipeline(vs, fs *Shader) (string, error) {
	l, err := LinkStages(vs, fs)
	if err != nil {
		return "", err
	}
	return VertexWGSL(vs, l)
}

// numbered writes each instruction with its line number and adds the END line.
func numbered(insts []string) []string {
	out := make([]string, 0, len(insts)+1)
	for i, inst := range insts {
		out = append(out, fmt.Sprintf("%d: %s", i, inst))
	}
	return append(out, fmt.Sprintf("%d: END", len(insts)))
}

// immLines returns n immediate declarations. Immediate i holds the bit pattern i in x,
// and 1.0 in y.
func immLines(n int) []string {
	lines := make([]string, 0, n)
	for i := 0; i < n; i++ {
		lines = append(lines, fmt.Sprintf("IMM[%d] UINT32 {%d, 1065353216, 0, 0}", i, i))
	}
	return lines
}

// immReads returns one instruction for each of the n immediates. Each one adds its immediate to TEMP[0].
func immReads(n int) []string {
	insts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		insts = append(insts, fmt.Sprintf("ADD TEMP[0], TEMP[0], IMM[%d]", i))
	}
	return insts
}

// immediateProgram returns a shader of the stage with n immediates. Each immediate is read.
func immediateProgram(stage string, n int) string {
	lines := []string{stage, "DCL TEMP[0]"}
	if stage == "VERT" {
		lines = append(lines, "DCL IN[0]", "DCL OUT[0], POSITION")
	} else {
		lines = append(lines, "DCL OUT[0], COLOR")
	}
	lines = append(lines, immLines(n)...)
	insts := append(immReads(n), "MOV OUT[0], TEMP[0]")
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// vsProgram returns a vertex shader with the declarations of the exact-text rows.
// Its immediate holds a NaN pattern and -0.0. Its constants are CONST[0..7].
func vsProgram(insts ...string) string {
	lines := []string{
		"VERT",
		"DCL IN[0..1]",
		"DCL OUT[0], POSITION",
		"DCL TEMP[0..3]",
		"DCL CONST[0..7]",
		"IMM[0] FLT32 {0x7fc00000, -0.0, 0, 0}",
	}
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// vertexRow is one instruction and the body lines that its WGSL text holds.
type vertexRow struct {
	name  string
	inst  string
	lines []string
}

// vertexRows lists one instruction for each exact-text case of the vertex writer. A float result
// goes to f and then moves its bits to r.
var vertexRows = []vertexRow{
	{"MOV full mask", "MOV OUT[0], IN[1]", []string{"  r = (bitcast<vec4<u32>>(in1.xyzw));", "  o0 = r;"}},
	{"ADD", "ADD TEMP[0], IN[0], TEMP[1]", []string{
		"  f = (in0.xyzw) + (bitcast<vec4<f32>>(t1.xyzw));",
		"  r = bitcast<vec4<u32>>(f);",
		"  t0 = r;",
	}},
	{"MUL", "MUL TEMP[0], IN[0], TEMP[1]", []string{"  f = (in0.xyzw) * (bitcast<vec4<f32>>(t1.xyzw));"}},
	{"MAD", "MAD TEMP[0], IN[0], TEMP[1], TEMP[2]", []string{
		"  f = (in0.xyzw) * (bitcast<vec4<f32>>(t1.xyzw)) + (bitcast<vec4<f32>>(t2.xyzw));",
	}},
	{"DP2", "DP2 TEMP[0].x, IN[0], TEMP[1]", []string{
		"  f = vec4<f32>(dot((in0.xyzw).xy, (bitcast<vec4<f32>>(t1.xyzw)).xy));",
		"  t0 = select(t0, r, vec4<bool>(true, false, false, false));",
	}},
	{"DP3", "DP3 TEMP[0].y, IN[0], TEMP[1]", []string{
		"  f = vec4<f32>(dot((in0.xyzw).xyz, (bitcast<vec4<f32>>(t1.xyzw)).xyz));",
		"  t0 = select(t0, r, vec4<bool>(false, true, false, false));",
	}},
	{"DP4", "DP4 TEMP[0].w, IN[0], TEMP[1]", []string{
		"  f = vec4<f32>(dot((in0.xyzw).xyzw, (bitcast<vec4<f32>>(t1.xyzw)).xyzw));",
		"  t0 = select(t0, r, vec4<bool>(false, false, false, true));",
	}},
	{"MIN", "MIN TEMP[0], IN[0], TEMP[1]", []string{"  f = min((in0.xyzw), (bitcast<vec4<f32>>(t1.xyzw)));"}},
	{"MAX", "MAX TEMP[0], IN[0], TEMP[1]", []string{"  f = max((in0.xyzw), (bitcast<vec4<f32>>(t1.xyzw)));"}},
	{"RCP", "RCP TEMP[0], IN[0].yzwx", []string{"  f = vec4<f32>(1.0 / (in0.yzwx).x);"}},
	{"RSQ", "RSQ TEMP[0], IN[0]", []string{"  f = vec4<f32>(1.0 / sqrt(abs((in0.xyzw).x)));"}},
	{"FLR", "FLR TEMP[0], IN[0]", []string{"  f = floor((in0.xyzw));"}},
	{"FRC", "FRC TEMP[0], IN[0]", []string{"  f = fract((in0.xyzw));"}},
	{"LRP", "LRP TEMP[0], IN[0], TEMP[1], TEMP[2]", []string{
		"  f = (in0.xyzw) * (bitcast<vec4<f32>>(t1.xyzw)) + (vec4<f32>(1.0) - (in0.xyzw)) * (bitcast<vec4<f32>>(t2.xyzw));",
	}},
	{"SLT", "SLT TEMP[0], IN[0], TEMP[1]", []string{
		"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), (in0.xyzw) < (bitcast<vec4<f32>>(t1.xyzw)));",
	}},
	{"SGE", "SGE TEMP[0], IN[0], TEMP[1]", []string{
		"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), (in0.xyzw) >= (bitcast<vec4<f32>>(t1.xyzw)));",
	}},
	{"CMP", "CMP TEMP[0], IN[0], TEMP[1], TEMP[2]", []string{
		"  f = select((bitcast<vec4<f32>>(t2.xyzw)), (bitcast<vec4<f32>>(t1.xyzw)), (in0.xyzw) < vec4<f32>(0.0));",
	}},
	{"partial mask yw", "MOV TEMP[0].yw, IN[0]", []string{
		"  t0 = select(t0, r, vec4<bool>(false, true, false, true));",
	}},
	{"saturate", "MOV_SAT TEMP[0], IN[0]", []string{
		"  f = (in0.xyzw);",
		"  f = clamp(f, vec4<f32>(0.0), vec4<f32>(1.0));",
		"  r = bitcast<vec4<u32>>(f);",
		"  t0 = r;",
	}},
	{"negation", "MOV TEMP[0], -IN[0]", []string{"  f = (-(in0.xyzw));"}},
	{"absolute value", "MOV TEMP[0], |IN[0]|", []string{"  f = (abs(in0.xyzw));"}},
	{"negated absolute value of one component", "MOV TEMP[0], -|IN[0].z|", []string{
		"  f = (-(abs(in0.zzzz)));",
	}},
	{"negated temporary", "MOV TEMP[0], -TEMP[1]", []string{"  f = (-(bitcast<vec4<f32>>(t1.xyzw)));"}},
	{"swizzle", "MOV TEMP[0], IN[0].wzyx", []string{"  r = (bitcast<vec4<u32>>(in0.wzyx));"}},
	{"constant", "MOV TEMP[0], CONST[7].y", []string{"  r = (vc.c[7].yyyy);"}},
	{"MOV keeps the bits", "MOV TEMP[0].yw, TEMP[1].wzyx", []string{
		"  r = (t1.wzyx);",
		"  t0 = select(t0, r, vec4<bool>(false, true, false, true));",
	}},
	{"FSLT", "FSLT TEMP[0], IN[0], TEMP[1]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (in0.xyzw) < (bitcast<vec4<f32>>(t1.xyzw)));",
		"  t0 = r;",
	}},
	{"FSEQ", "FSEQ TEMP[0], IN[0], -TEMP[1]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (in0.xyzw) == (-(bitcast<vec4<f32>>(t1.xyzw))));",
	}},
	{"FSGE", "FSGE TEMP[0], |IN[0]|, TEMP[1]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (abs(in0.xyzw)) >= (bitcast<vec4<f32>>(t1.xyzw)));",
	}},
	{"FSNE", "FSNE TEMP[0], IN[0], CONST[1]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (in0.xyzw) != (bitcast<vec4<f32>>(vc.c[1].xyzw)));",
	}},
	{"UCMP", "UCMP TEMP[0], TEMP[1], TEMP[2], IN[0]", []string{
		"  r = select((bitcast<vec4<u32>>(in0.xyzw)), (t2.xyzw), (t1.xyzw) != vec4<u32>(0u));",
	}},
	{"SSG", "SSG TEMP[0], IN[0]", []string{
		"  f = select(select(vec4<f32>(0.0), vec4<f32>(-1.0), (in0.xyzw) < vec4<f32>(0.0)), vec4<f32>(1.0), (in0.xyzw) > vec4<f32>(0.0));",
		"  r = bitcast<vec4<u32>>(f);",
		"  t0 = r;",
	}},
	{"DIV", "DIV TEMP[0], IN[0], TEMP[1]", []string{"  f = (in0.xyzw) / (bitcast<vec4<f32>>(t1.xyzw));"}},
	{"POW", "POW TEMP[0], IN[0].yxzw, TEMP[1].zxyw", []string{
		"  f = vec4<f32>(pow((in0.yxzw).x, (bitcast<vec4<f32>>(t1.zxyw)).x));",
	}},
	{"EX2", "EX2 TEMP[0], -TEMP[1].zyxw", []string{"  f = vec4<f32>(exp2((-(bitcast<vec4<f32>>(t1.zyxw))).x));"}},
	{"AND", "AND TEMP[0], TEMP[1], IMM[0]", []string{"  r = (t1.xyzw) & (imm0.xyzw);", "  t0 = r;"}},
	{"OR", "OR TEMP[0], TEMP[1], CONST[2].xxxx", []string{"  r = (t1.xyzw) | (vc.c[2].xxxx);"}},
	{"UADD", "UADD TEMP[0], TEMP[1], IN[0]", []string{"  r = (t1.xyzw) + (bitcast<vec4<u32>>(in0.xyzw));"}},
	{"I2F", "I2F TEMP[0], TEMP[1]", []string{"  f = vec4<f32>((bitcast<vec4<i32>>(t1.xyzw)));", "  r = bitcast<vec4<u32>>(f);"}},
	{"ISLT", "ISLT TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (bitcast<vec4<i32>>(t1.xyzw)) < (bitcast<vec4<i32>>(t2.xyzw)));",
	}},
	{"ISGE", "ISGE TEMP[0], TEMP[1], IN[0]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (bitcast<vec4<i32>>(t1.xyzw)) >= (bitcast<vec4<i32>>(in0.xyzw)));",
	}},
	{"SHL", "SHL TEMP[0], TEMP[1], TEMP[2].xxxx", []string{"  r = (t1.xyzw) << ((t2.xxxx) & vec4<u32>(31u));"}},
	{"USHR", "USHR TEMP[0], TEMP[1], TEMP[2].xxxx", []string{"  r = (t1.xyzw) >> ((t2.xxxx) & vec4<u32>(31u));"}},
	{"NOT", "NOT TEMP[0], TEMP[1]", []string{
		"  r = ~(t1.xyzw);",
	}},
	{"XOR", "XOR TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = (t1.xyzw) ^ (t2.xyzw);",
	}},
	{"INEG", "INEG TEMP[0], TEMP[1]", []string{
		"  r = vec4<u32>(0u) - (t1.xyzw);",
	}},
	{"IABS", "IABS TEMP[0], TEMP[1]", []string{
		"  r = bitcast<vec4<u32>>(abs((bitcast<vec4<i32>>(t1.xyzw))));",
	}},
	{"ISSG", "ISSG TEMP[0], TEMP[1]", []string{
		"  r = bitcast<vec4<u32>>(sign((bitcast<vec4<i32>>(t1.xyzw))));",
	}},
	{"U2F", "U2F TEMP[0], TEMP[1]", []string{
		"  f = vec4<f32>((t1.xyzw));",
		"  r = bitcast<vec4<u32>>(f);",
	}},
	{"F2I", "F2I TEMP[0], -IN[0]", []string{
		"  r = bitcast<vec4<u32>>(vec4<i32>((-(in0.xyzw))));",
	}},
	{"F2U", "F2U TEMP[0], |IN[0]|", []string{
		"  r = vec4<u32>((abs(in0.xyzw)));",
	}},
	{"UMUL", "UMUL TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = (t1.xyzw) * (t2.xyzw);",
	}},
	{"UMAD", "UMAD TEMP[0], TEMP[1], TEMP[2], TEMP[3]", []string{
		"  r = (t1.xyzw) * (t2.xyzw) + (t3.xyzw);",
	}},
	{"UDIV", "UDIV TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = select((t1.xyzw) / (t2.xyzw), vec4<u32>(4294967295u), (t2.xyzw) == vec4<u32>(0u));",
	}},
	{"UMOD", "UMOD TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = select((t1.xyzw) % (t2.xyzw), vec4<u32>(4294967295u), (t2.xyzw) == vec4<u32>(0u));",
	}},
	{"IDIV", "IDIV TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = bitcast<vec4<u32>>((bitcast<vec4<i32>>(t1.xyzw)) / (bitcast<vec4<i32>>(t2.xyzw)));",
	}},
	{"MOD", "MOD TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = bitcast<vec4<u32>>((bitcast<vec4<i32>>(t1.xyzw)) % (bitcast<vec4<i32>>(t2.xyzw)));",
	}},
	{"IMAX", "IMAX TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = bitcast<vec4<u32>>(max((bitcast<vec4<i32>>(t1.xyzw)), (bitcast<vec4<i32>>(t2.xyzw))));",
	}},
	{"UMAX", "UMAX TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = max((t1.xyzw), (t2.xyzw));",
	}},
	{"UMIN", "UMIN TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = min((t1.xyzw), (t2.xyzw));",
	}},
	{"ISHR", "ISHR TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = bitcast<vec4<u32>>((bitcast<vec4<i32>>(t1.xyzw)) >> (bitcast<vec4<u32>>((bitcast<vec4<i32>>(t2.xyzw))) & vec4<u32>(31u)));",
	}},
	{"USLT", "USLT TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (t1.xyzw) < (t2.xyzw));",
	}},
	{"USGE", "USGE TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (t1.xyzw) >= (t2.xyzw));",
	}},
	{"USEQ", "USEQ TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (t1.xyzw) == (t2.xyzw));",
	}},
	{"USNE", "USNE TEMP[0], TEMP[1], TEMP[2]", []string{
		"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (t1.xyzw) != (t2.xyzw));",
	}},
	{"TRUNC", "TRUNC TEMP[0], IN[0]", []string{
		"  f = trunc((in0.xyzw));",
	}},
	{"CEIL", "CEIL TEMP[0], IN[0]", []string{
		"  f = ceil((in0.xyzw));",
	}},
	{"ROUND", "ROUND TEMP[0], IN[0]", []string{
		"  f = round((in0.xyzw));",
	}},
	{"SQRT", "SQRT TEMP[0], IN[0]", []string{
		"  f = vec4<f32>(sqrt((in0.xyzw).x));",
	}},
	{"LG2", "LG2 TEMP[0], IN[0]", []string{
		"  f = vec4<f32>(log2((in0.xyzw).x));",
	}},
	{"SIN", "SIN TEMP[0], IN[0]", []string{
		"  f = vec4<f32>(sin((in0.xyzw).x));",
	}},
	{"COS", "COS TEMP[0], IN[0]", []string{
		"  f = vec4<f32>(cos((in0.xyzw).x));",
	}},
	{"SEQ", "SEQ TEMP[0], IN[0], TEMP[1]", []string{
		"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), (in0.xyzw) == (bitcast<vec4<f32>>(t1.xyzw)));",
	}},
	{"SNE", "SNE TEMP[0], IN[0], TEMP[1]", []string{
		"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), (in0.xyzw) != (bitcast<vec4<f32>>(t1.xyzw)));",
	}},
	{"SGT", "SGT TEMP[0], IN[0], TEMP[1]", []string{
		"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), (in0.xyzw) > (bitcast<vec4<f32>>(t1.xyzw)));",
	}},
	{"SLE", "SLE TEMP[0], IN[0], TEMP[1]", []string{
		"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), (in0.xyzw) <= (bitcast<vec4<f32>>(t1.xyzw)));",
	}},
	{"IMIN", "IMIN TEMP[0], TEMP[1], IN[0]", []string{
		"  r = bitcast<vec4<u32>>(min((bitcast<vec4<i32>>(t1.xyzw)), (bitcast<vec4<i32>>(in0.xyzw))));",
	}},
}

// TestVertexAddress verifies the text of UARL and of each form of an indirect constant. An index
// outside the declared constants reads 0.
func TestVertexAddress(t *testing.T) {
	vs := parseText(t, strings.Join([]string{
		"VERT",
		"DCL IN[0]",
		"DCL OUT[0], POSITION",
		"DCL TEMP[0..1]",
		"DCL CONST[0..7]",
		"DCL ADDR[0]",
		"0: UARL ADDR[0].x, TEMP[1].xxxx",
		"1: MOV TEMP[0], CONST[ADDR[0].x+3]",
		"2: MOV TEMP[1], CONST[0][ADDR[0].x-2].yyyy",
		"3: ADD TEMP[1], CONST[ADDR[0].x], IN[0]",
		"4: MOV OUT[0], TEMP[0]",
		"5: END",
	}, "\n"))
	text, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	for _, want := range []string{
		"  var a0 = vec4<u32>();",
		"  r = (t1.xxxx);",
		"  a0 = select(a0, r, vec4<bool>(true, false, false, false));",
		"  r = (select(vec4<u32>(), vc.c[min(a0.x + 3u, 7u)], a0.x + 3u < 8u).xyzw);",
		"  r = (select(vec4<u32>(), vc.c[min(a0.x - 2u, 7u)], a0.x - 2u < 8u).yyyy);",
		"  f = (bitcast<vec4<f32>>(select(vec4<u32>(), vc.c[min(a0.x, 7u)], a0.x < 8u).xyzw)) + (in0.xyzw);",
	} {
		requireLine(t, text, want)
	}
}

// TestVertexIndirectErrors edits the indirect operand of a parsed shader into forms that Parse does not
// make. The writer returns an error for each form and does not panic.
func TestVertexIndirectErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(o *Operand)
		want string
	}{
		{"component 4", func(o *Operand) { o.AddrComp = 4 }, "component 4 of ADDR[0] is not x, y, z or w"},
		{"ADDR without a declaration", func(o *Operand) { o.AddrIndex = 1 }, "ADDR[1] is not declared"},
		{"negative ADDR", func(o *Operand) { o.AddrIndex = -1 }, "ADDR[-1] is not declared"},
		{"offset above the range", func(o *Operand) { o.Index = maxIndex + 1 }, "indirect offset 4096 is outside -4095 to 4095"},
		{"offset below the range", func(o *Operand) { o.Index = -maxIndex - 1 }, "indirect offset -4096 is outside -4095 to 4095"},
		{"indirect TEMP", func(o *Operand) { o.File = FileTemp }, "indirect addressing of TEMP is not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := parseText(t, strings.Join([]string{
				"VERT",
				"DCL IN[0]",
				"DCL OUT[0], POSITION",
				"DCL TEMP[0]",
				"DCL CONST[0..7]",
				"DCL ADDR[0]",
				"0: UARL ADDR[0].x, CONST[0].xxxx",
				"1: MOV OUT[0], CONST[ADDR[0].x+3]",
				"2: END",
			}, "\n"))
			tc.edit(&vs.Code[1].Src[0])
			_, err := VertexWGSL(vs, Linkage{})
			requireTGSIError(t, err, tc.want)
		})
	}
}

// TestVertexText compares the exact lines of each row with the writer output.
func TestVertexText(t *testing.T) {
	for _, row := range vertexRows {
		t.Run(row.name, func(t *testing.T) {
			vs := parseText(t, vsProgram(row.inst))
			text, err := VertexWGSL(vs, Linkage{Vertex: Links(vs)})
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
			for _, line := range row.lines {
				requireLine(t, text, line)
			}
			requireLine(t, text, "struct VSConst { c: array<vec4<u32>, 8>, sys: vec4<f32> }")
			requireLine(t, text, "  let imm0 = vec4<u32>(2143289344u, 2147483648u, 0u, 0u);")
			requireLine(t, text, "  out.pos = bitcast<vec4<f32>>(o0);")
			requireLine(t, text, "  out.pos.y *= vc.sys.x;")
			requireLine(t, text, "  if (vc.sys.y == 1.0) { out.pos.z = (out.pos.z + out.pos.w) * 0.5; }")
		})
	}
}

// TestVertexUnusedOutput verifies an output that no instruction writes.
// It keeps its variable, and it keeps its location because it is a varying.
// An ignored output keeps only its variable.
func TestVertexUnusedOutput(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]", "DCL OUT[2], PSIZE"))
	text, err := VertexWGSL(vs, Linkage{Vertex: Links(vs)})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  var o1 = vec4<u32>();")
	requireLine(t, text, "  var o2 = vec4<u32>();")
	requireLine(t, text, "  out.v0 = bitcast<vec4<f32>>(o1);")
	requireLine(t, text, "struct VSOut { @builtin(position) pos: vec4<f32>, @location(0) v0: vec4<f32> }")
	if strings.Contains(text, "@location(1)") {
		t.Errorf("ignored output PSIZE became a varying:\n%s", text)
	}
}

// TestVertexNoVaryings verifies the output structure without varyings.
func TestVertexNoVaryings(t *testing.T) {
	vs := parseText(t, vertexWith())
	text, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "struct VSOut { @builtin(position) pos: vec4<f32> }")
	requireLine(t, text, "@vertex fn vs_main(@location(0) in0: vec4<f32>) -> VSOut {")
}

// TestVertexConstCount verifies the array size of the constants.
func TestVertexConstCount(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
	}{
		{"no constants", vertexWith(), 1},
		{"one index", vertexWith("DCL CONST[0][5]"), 6},
		{"range and single", vertexWith("DCL CONST[0..3]", "DCL CONST[9]"), 10},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ConstCount(parseText(t, tc.text)); got != tc.want {
				t.Errorf("ConstCount = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestVertexConstantLimit verifies that 4095 constant vectors pass and 4096 are refused,
// because the sys vector must fit in the 65536 bytes of the buffer.
func TestVertexConstantLimit(t *testing.T) {
	ok := parseText(t, vertexWith("DCL CONST[0..4094]"))
	text, err := VertexWGSL(ok, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "struct VSConst { c: array<vec4<u32>, 4095>, sys: vec4<f32> }")

	over := parseText(t, vertexWith("DCL CONST[0..4095]"))
	_, err = VertexWGSL(over, Linkage{})
	requireTGSIError(t, err, "4096 constant vectors, at most 4095")
}

// TestVertexRegisterLimit verifies that 1024 IN, OUT, and TEMP registers pass and 1025 are refused.
// vertexWith declares IN[0] and OUT[0], so two registers are already in use.
func TestVertexRegisterLimit(t *testing.T) {
	ok := parseText(t, vertexWith("DCL TEMP[0..1021]"))
	if _, err := VertexWGSL(ok, Linkage{}); err != nil {
		t.Fatal(err)
	}
	over := parseText(t, vertexWith("DCL TEMP[0..1022]"))
	_, err := VertexWGSL(over, Linkage{})
	requireTGSIError(t, err, "1025 registers, the limit is 1024")
}

// TestVertexParamLocations verifies that the location of an input is its register number.
func TestVertexParamLocations(t *testing.T) {
	vs := parseText(t, "VERT\nDCL IN[2]\nDCL OUT[0], POSITION\n0: END")
	text, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "@vertex fn vs_main(@location(2) in2: vec4<f32>) -> VSOut {")
}

// TestVertexImmediateBits verifies that the bit patterns of immediates keep every bit.
func TestVertexImmediateBits(t *testing.T) {
	vs := parseText(t, "VERT\nDCL IN[0]\nDCL OUT[0], POSITION\nDCL TEMP[0]\n"+
		"IMM[0] UINT32 {1065353217, 2139095041, 0, 0}\n"+
		"0: MOV TEMP[0], IMM[0]\n1: MOV OUT[0], TEMP[0]\n2: END")
	text, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  let imm0 = vec4<u32>(1065353217u, 2139095041u, 0u, 0u);")
}

// TestVertexRegisterNames verifies the names of high register numbers of each kind.
// A name that wraps around would name a different register.
func TestVertexRegisterNames(t *testing.T) {
	lines := []string{
		"VERT",
		"DCL IN[0]",
		"DCL OUT[0], POSITION",
		"DCL OUT[33], PSIZE",
		"DCL TEMP[0..65]",
		"DCL CONST[0..9]",
	}
	lines = append(lines, immLines(42)...)
	lines = append(lines, numbered([]string{
		"MOV TEMP[65], CONST[9]",
		"MOV TEMP[64], IMM[41]",
		"MOV OUT[33], TEMP[65]",
		"MOV OUT[0], TEMP[64]",
	})...)
	vs := parseText(t, strings.Join(lines, "\n"))
	text, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	for _, want := range []string{
		"  let imm41 = vec4<u32>(41u, 1065353216u, 0u, 0u);",
		"  var t65 = vec4<u32>();",
		"  var t0 = vec4<u32>();",
		"  var o33 = vec4<u32>();",
		"  r = (vc.c[9].xyzw);",
		"  t65 = r;",
		"  r = (imm41.xyzw);",
		"  t64 = r;",
		"  r = (t65.xyzw);",
		"  o33 = r;",
		"  r = (t64.xyzw);",
		"  o0 = r;",
	} {
		requireLine(t, text, want)
	}
}

// wgslWords lists the WGSL keywords, reserved words, and predeclared type names.
var wgslWords = wordSet(`
alias break case const const_assert continue continuing default diagnostic discard
else enable false fn for if let loop while override requires return struct switch true var
NULL Self abstract active alignas alignof as asm asm_fragment async attribute auto await
become binding_array cast catch class co_await co_return co_yield coherent column_major
common compile compile_fragment concept const_cast consteval constexpr constinit crate
debugger decltype delete demote demote_to_helper do dynamic_cast enum explicit export
extends extern external fallthrough filter final finally friend from fxgroup get goto
groupshared highp impl implements import inline instanceof interface layout lowp macro
macro_rules match mediump meta mod module move mut mutable namespace new nil noexcept
noinline nointerpolation noperspective null nullptr of operator package packoffset
partition pass patch pixelfragment precise precision premerge priv protected pub public
readonly ref regardless register reinterpret_cast require resource restrict self set
shared sizeof smooth snorm static static_assert static_cast std subroutine super target
template this thread_local throw trait try type typedef typeid typename typeof union
unless unorm unsafe unsized use using varying virtual volatile wgsl where with writeonly
yield
bool f16 f32 i32 u32 i64 u64 vec2 vec3 vec4 mat2x2 mat2x3 mat2x4 mat3x2 mat3x3 mat3x4
mat4x2 mat4x3 mat4x4 array atomic ptr sampler sampler_comparison texture_1d texture_2d
texture_2d_array texture_3d texture_cube texture_cube_array texture_multisampled_2d
texture_storage_1d texture_storage_2d texture_storage_2d_array texture_storage_3d
texture_depth_2d texture_depth_2d_array texture_depth_cube texture_depth_cube_array
texture_depth_multisampled_2d
`)

// wordSet returns the words of s as a set.
func wordSet(s string) map[string]bool {
	set := make(map[string]bool)
	for _, w := range strings.Fields(s) {
		set[w] = true
	}
	return set
}

// TestVertexGeneratedNames verifies that no generated name is a WGSL word, for 256 registers of each kind.
func TestVertexGeneratedNames(t *testing.T) {
	for _, file := range []File{FileIn, FileOut, FileTemp, FileImm, FileConst, FileAddr} {
		for k := 0; k < 256; k++ {
			name, err := regName(file, k, "vc")
			if err != nil {
				t.Fatal(err)
			}
			base, _, _ := strings.Cut(name, ".")
			if wgslWords[base] {
				t.Errorf("%s register %d is named %s, a WGSL word", file, k, name)
			}
		}
	}
	for _, name := range []string{"r", "f", "out", "fin", "vc", "fc", "pos", "sys", "c",
		"VSConst", "VSOut", "FSConst", "FSIn", "vs_main", "fs_main"} {
		if wgslWords[name] {
			t.Errorf("name %s is a WGSL word", name)
		}
	}
}

// allKindsVertex returns a vertex shader that declares 256 registers of each kind.
func allKindsVertex() string {
	lines := []string{
		"VERT",
		"DCL IN[0..15]",
		"DCL OUT[0], POSITION",
		"DCL OUT[1..255], PSIZE",
		"DCL TEMP[0..255]",
		"DCL CONST[0..255]",
	}
	lines = append(lines, immLines(256)...)
	var insts []string
	for k := 0; k < 256; k++ {
		insts = append(insts, fmt.Sprintf("MAD TEMP[%d], CONST[%d], IMM[%d], TEMP[%d]", k, k, k, k))
	}
	for k := 0; k < 16; k++ {
		insts = append(insts, fmt.Sprintf("MOV OUT[0], IN[%d]", k))
	}
	insts = append(insts, "MOV OUT[255], TEMP[255]")
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// TestVertexAllKinds verifies that a shader with 256 registers of each kind passes naga.
func TestVertexAllKinds(t *testing.T) {
	vs := parseText(t, allKindsVertex())
	text, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	for _, name := range []string{"in15", "o255", "t255", "imm255", "vc.c[255]"} {
		requireContains(t, text, name)
	}
}

// TestVertexImmediateNames verifies that 70 immediates, each one read, pass naga.
func TestVertexImmediateNames(t *testing.T) {
	vs := parseText(t, immediateProgram("VERT", 70))
	text, err := vertexPipeline(vs, partnerFragment(t))
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireContains(t, text, "  let imm32 = vec4<u32>(")
	requireContains(t, text, "  let imm69 = vec4<u32>(")
}

// TestVertexRecorded writes the recorded vertex shaders and validates the text with naga.
func TestVertexRecorded(t *testing.T) {
	tests := []struct {
		name   string
		stream string
		want   string
	}{
		{"triangle", "../../testdata/limited/triangle.stream", wantTriangleVS},
		{"triangle first recording", "../../testdata/triangle.stream", wantTriangleVS},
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
			text, err := VertexWGSL(vs, l)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
			ftext, err := FragmentWGSL(fs, l)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, ftext)
			if tc.want != "" && text != tc.want {
				t.Errorf("VertexWGSL text\n%s\nwant\n%s", text, tc.want)
			}
		})
	}
}

// TestVertexDeterministic verifies that two calls give the same text.
func TestVertexDeterministic(t *testing.T) {
	vsText, fsText := recordedPair(t, "../../testdata/limited/triangle.stream")
	shaders := []*Shader{
		parseText(t, vsText),
		parseText(t, vertexWith("DCL OUT[1..3], GENERIC[4]", "DCL OUT[4], COLOR[0]", "DCL OUT[5], FOG", "DCL OUT[6], TEXCOORD[1]")),
	}
	fs := parseText(t, fsText)
	for i, vs := range shaders {
		first, err := vertexPipeline(vs, fs)
		if err != nil {
			t.Fatal(err)
		}
		second, err := vertexPipeline(vs, fs)
		if err != nil {
			t.Fatal(err)
		}
		if first != second {
			t.Errorf("shader %d: two calls give different texts", i)
		}
	}
}

// vertexErrorCases lists vertex shaders that the vertex writer refuses.
var vertexErrorCases = []struct {
	name string
	text string
	want string
}{
	{"no POSITION output", "VERT\nDCL IN[0]\nDCL OUT[0], GENERIC[0]\n0: END", "POSITION[0] must be declared once, found 0"},
	{"two POSITION outputs", "VERT\nDCL IN[0]\nDCL OUT[0], POSITION\nDCL OUT[1], POSITION\n0: END", "found 2"},
	{"POSITION with index 1", "VERT\nDCL IN[0]\nDCL OUT[0..1], POSITION\n0: END", "POSITION[1] is not supported"},
	{"clip distance output", vertexWith("DCL OUT[1], CLIPDIST"), "OUT semantic CLIPDIST is not supported"},
	{"normal output", vertexWith("DCL OUT[1], NORMAL"), "OUT semantic NORMAL is not supported"},
	{"system value", vertexWith("DCL SV[0], VERTEXID"), "VERTEXID"},
	{"input above location 15", vertexWith("DCL IN[14..16]"), "IN[16] is above location 15"},
	{"17 varyings", vertexWith("DCL OUT[1..17], GENERIC[0]"), "17 varyings, at most 16"},
	{"varying declared twice", vertexWith("DCL OUT[1], GENERIC[0]", "DCL OUT[2], GENERIC[0]"), "GENERIC[0] is declared twice"},
	{"output without semantic", vertexWith("DCL OUT[1]"), "OUT[1] has no semantic"},
}

// TestVertexErrors verifies each refusal of the vertex writer.
func TestVertexErrors(t *testing.T) {
	t.Run("wrong stage", func(t *testing.T) {
		_, err := VertexWGSL(partnerFragment(t), Linkage{})
		requireTGSIError(t, err, "VertexWGSL needs a VERT shader")
	})
	t.Run("linked varying not written by the shader", func(t *testing.T) {
		vs := parseText(t, vertexWith())
		_, err := VertexWGSL(vs, Linkage{Vertex: []Link{{Semantic: "GENERIC", Index: 5}}})
		requireTGSIError(t, err, "does not match the varyings of the shader")
	})
	for _, tc := range vertexErrorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := vertexPipeline(parseText(t, tc.text), partnerFragment(t))
			requireTGSIError(t, err, tc.want)
		})
	}
}

// opcodeInsts holds one instruction for each opcode that the parser accepts, except END and KILL_IF.
// TestFragmentKill covers KILL_IF, which only a fragment shader takes.
var opcodeInsts = []string{
	"MOV TEMP[0], -IN[1].yxwz",
	"ADD_SAT TEMP[0], IN[0], CONST[1]",
	"MUL TEMP[0].xz, |IN[0]|, IMM[0]",
	"MAD TEMP[0], IN[0], CONST[1], IMM[0].yyyy",
	"DP2 TEMP[0].x, IN[0], CONST[1]",
	"DP3 TEMP[0].y, IN[0], CONST[1]",
	"DP4 TEMP[0].w, IN[0], CONST[1]",
	"MIN TEMP[0], IN[0], CONST[1]",
	"MAX TEMP[0], IN[0], CONST[1]",
	"RCP TEMP[0], IN[0].xxxx",
	"RSQ TEMP[0], IN[0].yyyy",
	"FLR TEMP[0], IN[0]",
	"FRC TEMP[0], IN[0]",
	"LRP TEMP[0], IN[0], CONST[1], IN[1]",
	"SLT TEMP[0], IN[0], CONST[1]",
	"SGE TEMP[0], IN[0], CONST[1]",
	"CMP TEMP[0], IN[0], CONST[1], IN[1]",
	"FSLT TEMP[0], IN[0], -CONST[1]",
	"FSEQ TEMP[0], IN[0], CONST[1]",
	"FSGE TEMP[0], IN[0], |CONST[1]|",
	"FSNE TEMP[0], IN[0], CONST[1]",
	"UCMP TEMP[0], TEMP[1], CONST[1], IN[1]",
	"SSG TEMP[0], -IN[0]",
	"DIV_SAT TEMP[0], IN[0], CONST[1]",
	"POW TEMP[0], IN[0].xxxx, CONST[1].yyyy",
	"EX2 TEMP[0], IN[0].xxxx",
	"AND TEMP[0], TEMP[1], IMM[0]",
	"OR TEMP[0], CONST[1], IN[1]",
	"UADD TEMP[0].xy, TEMP[1], IMM[0].xxxx",
	"I2F TEMP[0], CONST[1]",
	"ISLT TEMP[0], TEMP[1], CONST[1]",
	"ISGE TEMP[0], IN[0], TEMP[1]",
	"SHL TEMP[0], TEMP[1], IMM[0]",
	"USHR TEMP[0], TEMP[1], CONST[1].wwww",
	"IMIN TEMP[0], TEMP[1], CONST[1].xxxx",
	"NOT TEMP[0], CONST[ADDR[0].x+1]",
	"XOR TEMP[0].yw, TEMP[1], IMM[0]",
	"INEG TEMP[0], IN[1].wzyx",
	"IABS TEMP[0], CONST[1]",
	"ISSG TEMP[0], TEMP[1]",
	"U2F_SAT TEMP[0], CONST[1]",
	"F2I TEMP[0], -|IN[0]|",
	"F2U TEMP[0], IN[0]",
	"UMUL TEMP[0], TEMP[1], IMM[0]",
	"UMAD TEMP[0], TEMP[1], CONST[1], IN[1]",
	"UDIV TEMP[0], TEMP[1], IMM[0].wwww",
	"UMOD TEMP[0], TEMP[1], IMM[0].wwww",
	"IDIV TEMP[0], TEMP[1], IMM[0].wwww",
	"MOD TEMP[0], TEMP[1], IMM[0].wwww",
	"IMAX TEMP[0], TEMP[1], CONST[1].xxxx",
	"UMAX TEMP[0], TEMP[1], CONST[1]",
	"UMIN TEMP[0], IN[0], CONST[1]",
	"ISHR TEMP[0], TEMP[1], IMM[0].yyyy",
	"USLT TEMP[0], TEMP[1], CONST[1]",
	"USGE TEMP[0], TEMP[1], CONST[1]",
	"USEQ TEMP[0], TEMP[1], CONST[1]",
	"USNE TEMP[0].x, TEMP[1], IMM[0].wwww",
	"SEQ TEMP[0], IN[0], CONST[1]",
	"SNE TEMP[0], IN[0], -CONST[1]",
	"SGT TEMP[0], IN[0], CONST[1]",
	"SLE TEMP[0], IN[0], CONST[1]",
	"TRUNC TEMP[0], -IN[0]",
	"CEIL TEMP[0], IN[0]",
	"ROUND TEMP[0], |IN[0]|",
	"SQRT_SAT TEMP[0], IN[0].yyyy",
	"LG2 TEMP[0], |IN[0].xxxx|",
	"SIN TEMP[0], IN[0].xxxx",
	"COS TEMP[0].z, -IN[0].xxxx",
	"UARL ADDR[0].x, CONST[1].xxxx",
	"MOV TEMP[0], CONST[ADDR[0].x+1]",
}

// opcodeVertex returns a vertex shader that runs inst and then copies TEMP[0] to POSITION.
func opcodeVertex(inst string) string {
	return strings.Join([]string{
		"VERT",
		"DCL IN[0..1]",
		"DCL OUT[0], POSITION",
		"DCL TEMP[0..3]",
		"DCL CONST[0..1]",
		"DCL ADDR[0]",
		"IMM[0] FLT32 {1, 0.5, -1, 0}",
		"0: " + inst,
		"1: MOV OUT[0], TEMP[0]",
		"2: END",
	}, "\n")
}

// TestOpcodeValid verifies that naga accepts one shader for each opcode in both stages.
func TestOpcodeValid(t *testing.T) {
	for _, inst := range opcodeInsts {
		t.Run(inst, func(t *testing.T) {
			vtext, err := vertexPipeline(parseText(t, opcodeVertex(inst)), partnerFragment(t))
			if err != nil {
				t.Fatalf("vertex: %v", err)
			}
			requireWGSL(t, vtext)
			ftext, err := fragmentPipeline(partnerVertex(t), parseText(t, opcodeFragment(inst)))
			if err != nil {
				t.Fatalf("fragment: %v", err)
			}
			requireWGSL(t, ftext)
		})
	}
}
