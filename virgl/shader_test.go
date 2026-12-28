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
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/virgl/internal/tgsi"
)

// Paths of the limited recordings that the shader tests replay.
const (
	limitedTriangle = "testdata/limited/triangle.stream"
	limitedClear    = "testdata/limited/clear.stream"
	limitedScene    = "testdata/limited/scene.stream"
)

// validVertexWGSL is a vertex shader that returns its input position.
const validVertexWGSL = `@vertex fn vs_main(@location(0) in0: vec4<f32>) -> @builtin(position) vec4<f32> {
  return in0;
}
`

// missingBraceWGSL is validVertexWGSL without its closing brace.
const missingBraceWGSL = `@vertex fn vs_main(@location(0) in0: vec4<f32>) -> @builtin(position) vec4<f32> {
  return in0;
`

// constantInterpFS is a fragment shader with a CONSTANT input, which LinkStages refuses.
const constantInterpFS = `FRAG
DCL IN[0].xyz, GENERIC[0], CONSTANT
DCL OUT[0], COLOR
  0: MOV OUT[0].xyz, IN[0].xyzx
  1: END
`

// varyingFS copies the varying GENERIC[0] to the color.
const varyingFS = `FRAG
DCL IN[0], GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
  0: MOV OUT[0], IN[0]
  1: END
`

// shaderText joins the lines of a shader, then its numbered instructions and END. RESULT in an
// instruction becomes the register result.
func shaderText(lines, insts []string, result string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	for i, in := range insts {
		fmt.Fprintf(&b, "  %d: %s\n", i, strings.ReplaceAll(in, "RESULT", result))
	}
	fmt.Fprintf(&b, "  %d: END\n", len(insts))
	return b.String()
}

// lastConstantVS returns a vertex shader that declares n constants and copies only the last one.
func lastConstantVS(n int) string {
	lines := []string{
		"VERT",
		"DCL IN[0]",
		"DCL OUT[0], POSITION",
		"DCL OUT[1], GENERIC[0]",
		fmt.Sprintf("DCL CONST[0..%d]", n-1),
		"IMM[0] FLT32 {0, 1, 0, 0}",
	}
	insts := []string{
		"MOV OUT[0].xy, IN[0].xyxx",
		"MOV OUT[0].z, IMM[0].xxxx",
		"MOV OUT[0].w, IMM[0].yyyy",
		fmt.Sprintf("MOV RESULT, CONST[%d]", n-1),
	}
	return shaderText(lines, insts, "OUT[1]")
}

// varyingsPair returns the texts of two shaders with n varyings. The vertex shader copies CONST[i] to the
// varying i. The fragment shader gives the pixels of the column i the varying i, so it reads the position and
// each varying.
func varyingsPair(n int) (vs, fs string) {
	insts := []string{"MOV OUT[0].xy, IN[0].xyxx", "MOV OUT[0].z, IMM[0].xxxx", "MOV OUT[0].w, IMM[0].yyyy"}
	for i := range n {
		insts = append(insts, fmt.Sprintf("MOV OUT[%d], CONST[%d]", i+1, i))
	}
	vs = shaderText([]string{
		"VERT",
		"DCL IN[0]",
		"DCL OUT[0], POSITION",
		fmt.Sprintf("DCL OUT[1..%d], GENERIC[0]", n),
		fmt.Sprintf("DCL CONST[0..%d]", n-1),
		"IMM[0] FLT32 {0, 1, 0, 0}",
	}, insts, "")

	lines := []string{
		"FRAG",
		"PROPERTY FS_COORD_ORIGIN LOWER_LEFT",
		"PROPERTY FS_COORD_PIXEL_CENTER HALF_INTEGER",
		"DCL IN[0], POSITION, LINEAR",
		fmt.Sprintf("DCL IN[1..%d], GENERIC[0], PERSPECTIVE", n),
		"DCL OUT[0], COLOR",
		"DCL TEMP[0..2]",
	}
	insts = []string{"FLR TEMP[0].x, IN[0].xxxx", "MOV TEMP[1], IN[1]"}
	for i := 1; i < n; i++ {
		lines = append(lines, fmt.Sprintf("IMM[%d] FLT32 {%d, 0, 0, 0}", i-1, i))
		insts = append(insts,
			fmt.Sprintf("FSEQ TEMP[2].x, TEMP[0].xxxx, IMM[%d].xxxx", i-1),
			fmt.Sprintf("UCMP TEMP[1], TEMP[2].xxxx, IN[%d], TEMP[1]", i+1))
	}
	return vs, shaderText(lines, append(insts, "MOV OUT[0], TEMP[1]"), "")
}

// recordedShaderTable replays the object commands of the recording at path.
func recordedShaderTable(t *testing.T, path string) *contextTable {
	t.Helper()
	tbl := newContextTable()
	for _, words := range submitWords(t, path) {
		replay(t, tbl, words)
	}
	return tbl
}

// recordedShaders returns the vertex and fragment shaders of the triangle draw and of the clear
// draw of the limited recordings.
func recordedShaders(t *testing.T) (triVS, triFS, clearVS, clearFS *tgsi.Shader) {
	t.Helper()
	tri := recordedShaderTable(t, limitedTriangle)
	bound := tri.cur().shaders
	triVS = shaderAt(t, tri, bound[0]).shader
	triFS = shaderAt(t, tri, bound[1]).shader

	clr := recordedShaderTable(t, limitedClear)
	for _, v := range clr.cur().objects {
		sh, ok := v.(*shaderObject)
		if !ok || sh.shader == nil {
			continue
		}
		if sh.shader.Vertex {
			clearVS = sh.shader
		} else {
			clearFS = sh.shader
		}
	}
	if clearVS == nil || clearFS == nil {
		t.Fatal("the clear recording lacks a vertex or a fragment shader")
	}
	return triVS, triFS, clearVS, clearFS
}

// mustParseShader parses text and fails the test on an error.
func mustParseShader(t *testing.T, text string) *tgsi.Shader {
	t.Helper()
	s, err := tgsi.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// oversizeWGSL returns a vertex shader of n statements. Its HLSL text is above the size limit.
func oversizeWGSL(n int) string {
	var b strings.Builder
	b.WriteString("@vertex fn vs_main(@location(0) in0: vec4<f32>) -> @builtin(position) vec4<f32> {\n")
	b.WriteString("  var r = in0;\n")
	for i := 0; i < n; i++ {
		b.WriteString("  r = r * vec4<f32>(1.5, 0.5, 2.0, 0.25) + in0;\n")
	}
	b.WriteString("  return r;\n}\n")
	return b.String()
}

// bigVertexText returns a vertex shader of 512 instructions, END included, and 1000 registers.
// Most instructions are MAD with partial write masks.
func bigVertexText() string {
	masks := []string{"xy", "xz", "yzw", "w", "x"}
	var b strings.Builder
	b.WriteString("VERT\nDCL IN[0]\nDCL IN[1]\nDCL OUT[0], POSITION\nDCL OUT[1].xyz, GENERIC[0]\n")
	b.WriteString("DCL CONST[0]\nDCL TEMP[0..995]\nIMM[0] FLT32 {0, 1, 0, 0}\n")
	n := 0
	for ; n < 507; n++ {
		fmt.Fprintf(&b, "  %d: MAD TEMP[%d].%s, TEMP[%d].xyzw, CONST[0].yxwz, TEMP[%d].wzyx\n",
			n, n%996, masks[n%len(masks)], (n+1)%996, (n+2)%996)
	}
	for _, inst := range []string{
		"MOV OUT[0].xy, IN[0].xyxx",
		"MOV OUT[0].z, IMM[0].xxxx",
		"MOV OUT[0].w, IMM[0].yyyy",
		"MOV OUT[1].xyz, TEMP[0].xyzx",
	} {
		fmt.Fprintf(&b, "  %d: %s\n", n, inst)
		n++
	}
	fmt.Fprintf(&b, "  %d: END\n", n)
	return b.String()
}

// TestShaderRecorded translates the recorded pairs and verifies the text and the constant counts.
func TestShaderRecorded(t *testing.T) {
	triVS, triFS, clearVS, clearFS := recordedShaders(t)

	tri, err := translatePair(triVS, triFS, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	clr, err := translatePair(clearVS, clearFS, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		name string
		pair shaderPair
	}{{"triangle", tri}, {"clear", clr}} {
		for _, want := range []string{"LOC0", "register(b0)", "SV_Position"} {
			if !strings.Contains(p.pair.vertexSource, want) {
				t.Errorf("%s: vertex HLSL lacks %q", p.name, want)
			}
		}
		if p.pair.vertexEntry != "vs_main" || p.pair.fragmentEntry != "fs_main" {
			t.Errorf("%s: entries %q and %q, want vs_main and fs_main",
				p.name, p.pair.vertexEntry, p.pair.fragmentEntry)
		}
	}
	if tri.vertexConstants != 1 || tri.fragmentConstants != 1 {
		t.Errorf("triangle constants %d and %d, want 1 and 1", tri.vertexConstants, tri.fragmentConstants)
	}
	if clr.vertexConstants != 4 || clr.fragmentConstants != 1 {
		t.Errorf("clear constants %d and %d, want 4 and 1", clr.vertexConstants, clr.fragmentConstants)
	}
}

// TestShaderEntryName verifies that the entry name comes from the translator. The name sample is an
// HLSL keyword, so naga writes it as sample_.
func TestShaderEntryName(t *testing.T) {
	src := "@vertex fn sample(@location(0) in0: vec4<f32>) -> @builtin(position) vec4<f32> {\n  return in0;\n}\n"
	text, name, err := compileHLSL(src, ir.StageVertex, "sample")
	if err != nil {
		t.Fatal(err)
	}
	if name != "sample_" {
		t.Fatalf("entry name %q, want sample_", name)
	}
	if !strings.Contains(text, name) {
		t.Fatalf("HLSL text lacks the entry name %q", name)
	}
}

// TestShaderErrors verifies that each bad input returns an error with the prefix of this package.
func TestShaderErrors(t *testing.T) {
	triVS, triFS, _, _ := recordedShaders(t)
	constFS := mustParseShader(t, constantInterpFS)
	oversize := oversizeWGSL(8000)
	cases := []struct {
		name    string
		run     func() error
		text    string // a part of the error text
		wrapped bool   // the error wraps its cause
	}{
		{"missing brace", func() error {
			_, _, err := compileHLSL(missingBraceWGSL, ir.StageVertex, "vs_main")
			return err
		}, "", true},
		{"missing entry", func() error {
			_, _, err := compileHLSL(validVertexWGSL, ir.StageVertex, "vs_absent")
			return err
		}, "", true},
		{"above limit", func() error {
			_, _, err := compileHLSL(oversize, ir.StageVertex, "vs_main")
			return err
		}, "limit", false},
		{"wrong stages", func() error {
			_, err := translatePair(triFS, triVS, nil, nil, nil)
			return err
		}, "VERT", true},
		{"constant input", func() error {
			_, err := translatePair(triVS, constFS, nil, nil, nil)
			return err
		}, "CONSTANT", true},
		{"nil shaders", func() error {
			_, err := translatePair(nil, nil, nil, nil, nil)
			return err
		}, "nil", true},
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
			if c.wrapped && errors.Unwrap(err) == nil {
				t.Fatalf("error %q does not wrap its cause", err)
			}
		})
	}
}

// TestShaderDeterministic verifies that translating the same pair twice gives the same text.
func TestShaderDeterministic(t *testing.T) {
	triVS, triFS, clearVS, clearFS := recordedShaders(t)
	for _, c := range []struct {
		name   string
		vs, fs *tgsi.Shader
	}{{"triangle", triVS, triFS}, {"clear", clearVS, clearFS}} {
		first, err := translatePair(c.vs, c.fs, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5 {
			again, err := translatePair(c.vs, c.fs, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if again != first {
				t.Fatalf("%s: run %d differs from the first run", c.name, i+2)
			}
		}
	}
}

// TestShaderTranslatorPanic verifies that a panic in the translator becomes an error.
func TestShaderTranslatorPanic(t *testing.T) {
	saved := nagaTranslate
	t.Cleanup(func() { nagaTranslate = saved })
	nagaTranslate = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
		panic("naga boom")
	}
	text, name, err := compileHLSL(validVertexWGSL, ir.StageVertex, "vs_main")
	if err == nil {
		t.Fatal("got no error after a panic")
	}
	if want := "virgl: shader: translator panic: naga boom"; err.Error() != want {
		t.Fatalf("error %q, want %q", err, want)
	}
	if text != "" || name != "" {
		t.Fatalf("got text of %d bytes and name %q after a panic", len(text), name)
	}
}

// TestShaderTime translates the largest shader that the parser accepts and verifies its time.
func TestShaderTime(t *testing.T) {
	_, triFS, _, _ := recordedShaders(t)
	vs := mustParseShader(t, bigVertexText())
	if len(vs.Code) != 512 {
		t.Fatalf("%d instructions, want 512", len(vs.Code))
	}
	registers := 0
	for _, d := range vs.Decls {
		if d.File == tgsi.FileIn || d.File == tgsi.FileOut || d.File == tgsi.FileTemp {
			registers += d.Last - d.First + 1
		}
	}
	if registers != 1000 {
		t.Fatalf("%d registers, want 1000", registers)
	}
	start := time.Now()
	pair, err := translatePair(vs, triFS, nil, nil, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("translatePair took %v; HLSL bytes: vertex %d, fragment %d",
		elapsed, len(pair.vertexSource), len(pair.fragmentSource))
	if elapsed >= 10*time.Second {
		t.Fatalf("translatePair took %v, want less than 10s", elapsed)
	}
}

// heapHLSL is the HLSL that naga writes for a fragment shader with sampler unit 0.
const heapHLSL = `cbuffer fc : register(b0) { FSConst fc; }
Texture2D<float4> tex0_ : register(t0);
SamplerState nagaSamplerHeap[2048]: register(s0, space0);
SamplerComparisonState nagaComparisonSamplerHeap[2048]: register(s0, space1);
StructuredBuffer<uint> nagaGroup0SamplerIndexArray : register(t0, space255);
static const SamplerState samp0_ = nagaSamplerHeap[nagaGroup0SamplerIndexArray[0]];
Texture2D<float4> tex3_ : register(t3);
static const SamplerState samp3_ = nagaSamplerHeap[nagaGroup0SamplerIndexArray[3]];

float4 fs_main() : SV_Target0
`

// TestShaderSamplerRegisters verifies that each sampler of naga becomes a sampler of register s<N>,
// and that no line of the sampler heap stays. Direct3D 11 has no sampler heap.
func TestShaderSamplerRegisters(t *testing.T) {
	got, err := rewriteSamplers(heapHLSL)
	if err != nil {
		t.Fatal(err)
	}
	want := `cbuffer fc : register(b0) { FSConst fc; }
Texture2D<float4> tex0_ : register(t0);
SamplerState samp0_ : register(s0);
Texture2D<float4> tex3_ : register(t3);
SamplerState samp3_ : register(s3);

float4 fs_main() : SV_Target0
`
	if got != want {
		t.Fatalf("rewriteSamplers:\n%s\nwant:\n%s", got, want)
	}
	compare := heapHLSL + "static const SamplerComparisonState samp1_ = nagaComparisonSamplerHeap[nagaGroup0SamplerIndexArray[1]];\n"
	if _, err := rewriteSamplers(compare); err == nil || err.Error() != "the HLSL text keeps a sampler heap" {
		t.Fatalf("comparison sampler: error %v, want the heap error", err)
	}

	unit3 := strings.NewReplacer("SAMP[0]", "SAMP[3]", "SVIEW[0]", "SVIEW[3]").Replace(texFS)
	pair, err := translatePair(mustParseShader(t, drawVS), mustParseShader(t, unit3), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Texture2D<float4> tex3_ : register(t3);", "SamplerState samp3_ : register(s3);"} {
		if !strings.Contains(pair.fragmentSource, line) {
			t.Errorf("fragment HLSL lacks %q:\n%s", line, pair.fragmentSource)
		}
	}
	if strings.Contains(pair.fragmentSource, "SamplerHeap") || strings.Contains(pair.vertexSource, "SamplerHeap") {
		t.Errorf("the HLSL keeps a sampler heap:\n%s", pair.fragmentSource)
	}
}

// TestSelectHasADefinition verifies that a text with a select of a vector condition also defines
// select, and that a text without a select stays as it is. The compiler of Direct3D 11 refuses a
// call of select without a definition.
func TestSelectHasADefinition(t *testing.T) {
	const src = "@vertex fn vs_main(@location(0) p: vec4<f32>) -> @builtin(position) vec4<f32> {\n" +
		"  return select(vec4<f32>(0.0), p, p < vec4<f32>(1.0));\n}\n"
	text, _, err := compileHLSL(src, ir.StageVertex, "vs_main")
	if err != nil {
		t.Fatal(err)
	}
	call := strings.LastIndex(text, "select(")
	def := strings.Index(text, "float4 select(bool4 c, float4 a, float4 b)")
	if def < 0 || call <= def {
		t.Fatalf("the definition of select is at %d and its last call is at %d, want the definition first:\n%s", def, call, text)
	}
	text, _, err = compileHLSL(validVertexWGSL, ir.StageVertex, "vs_main")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "select(") {
		t.Fatalf("a text without a select has one:\n%s", text)
	}
}

// TestShaderKeepsNoSource verifies that no string of a translated pair points into the WGSL text of naga. The
// caches of pipelines keep the names of the entry points, and they do not count the WGSL text.
func TestShaderKeepsNoSource(t *testing.T) {
	var sources []string
	saved := nagaTranslate
	t.Cleanup(func() { nagaTranslate = saved })
	nagaTranslate = func(src string, stage ir.ShaderStage, entry string) (string, map[string]string, error) {
		sources = append(sources, src)
		return saved(src, stage, entry)
	}
	pair, err := translatePair(mustParseShader(t, drawVS), mustParseShader(t, drawFS), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("%d WGSL texts, want 2", len(sources))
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
