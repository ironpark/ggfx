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

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/virgl/tgsi"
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

	tri, err := translatePair(triVS, triFS)
	if err != nil {
		t.Fatal(err)
	}
	clr, err := translatePair(clearVS, clearFS)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		name string
		pair shaderPair
	}{{"triangle", tri}, {"clear", clr}} {
		for _, want := range []string{"LOC0", "register(b0)", "SV_Position"} {
			if !strings.Contains(p.pair.vertexHLSL, want) {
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
			_, err := translatePair(triFS, triVS)
			return err
		}, "VERT", true},
		{"constant input", func() error {
			_, err := translatePair(triVS, constFS)
			return err
		}, "CONSTANT", true},
		{"nil shaders", func() error {
			_, err := translatePair(nil, nil)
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
		first, err := translatePair(c.vs, c.fs)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5 {
			again, err := translatePair(c.vs, c.fs)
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
	pair, err := translatePair(vs, triFS)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("translatePair took %v; HLSL bytes: vertex %d, fragment %d",
		elapsed, len(pair.vertexHLSL), len(pair.fragmentHLSL))
	if elapsed >= 10*time.Second {
		t.Fatalf("translatePair took %v, want less than 10s", elapsed)
	}
}
