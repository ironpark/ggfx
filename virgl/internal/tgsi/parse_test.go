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
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/proto"
)

// shaderFiles lists the shader texts of testdata/shaders.
var shaderFiles = []string{"triangle_vs.tgsi", "triangle_fs.tgsi", "clear_vs.tgsi", "clear_fs.tgsi"}

// recordedShader is the shader text of one CREATE_OBJECT SHADER command.
type recordedShader struct {
	stage uint32
	text  string
}

// readShader returns one shader text of testdata/shaders.
func readShader(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "shaders", name))
	if err != nil {
		t.Fatal(err)
	}
	// Git can write CRLF on Windows. The recorded texts have LF.
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

// recordedShaders returns the shader texts of the CREATE_OBJECT SHADER commands of a stream.
func recordedShaders(t *testing.T, path string) []recordedShader {
	t.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []recordedShader
	for _, m := range msgs {
		// ID 6 is SUBMIT_CMD. Its body holds the command stream.
		if m.Server || len(m.Data) < 8 || binary.LittleEndian.Uint32(m.Data[4:8]) != 6 {
			continue
		}
		words, err := proto.Words(m.Data[8:])
		if err != nil {
			t.Fatal(err)
		}
		for rest := words; len(rest) > 0; {
			cmd, obj, args, next, err := proto.Next(rest)
			if err != nil {
				t.Fatal(err)
			}
			if cmd == proto.CmdCreateObject && obj == proto.ObjectShader {
				out = append(out, shaderPayload(t, args))
			}
			rest = next
		}
	}
	return out
}

// shaderPayload decodes the payload of CREATE_OBJECT SHADER: handle, stage, length, tokens,
// stream output count, and the text with its zero byte.
func shaderPayload(t *testing.T, args []uint32) recordedShader {
	t.Helper()
	if len(args) < 5 {
		t.Fatalf("shader payload has %d words", len(args))
	}
	stage, length, streamOut := args[1], args[2], args[4]
	if stage > 1 || length == 0 || length&0x80000000 != 0 || streamOut != 0 {
		t.Fatalf("shader stage %d, length %#x, stream output %d", stage, length, streamOut)
	}
	if words := len(args) - 5; words != (int(length)+3)/4 {
		t.Fatalf("shader text has %d words for %d bytes", words, length)
	}
	raw := make([]byte, 4*(len(args)-5))
	for i, w := range args[5:] {
		binary.LittleEndian.PutUint32(raw[4*i:], w)
	}
	if raw[length-1] != 0 {
		t.Fatal("shader text has no zero byte")
	}
	return recordedShader{stage: stage, text: string(raw[:length-1])}
}

// lastNumber returns the instruction number of the last line of a shader text.
func lastNumber(t *testing.T, text string) int {
	t.Helper()
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	digits, _, _ := strings.Cut(last, ":")
	n, err := strconv.Atoi(strings.TrimSpace(digits))
	if err != nil {
		t.Fatalf("last line %q has no instruction number", last)
	}
	return n
}

// wantError fails unless err names the line and contains the text want.
func wantError(t *testing.T, err error, line int, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want line %d containing %q", line, want)
	}
	prefix := fmt.Sprintf("tgsi: line %d: ", line)
	if !strings.HasPrefix(err.Error(), prefix) || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q, want line %d containing %q", err, line, want)
	}
}

// fbits returns the bit pattern of a float32 value.
func fbits(f float32) uint32 {
	return math.Float32bits(f)
}

// verifyStrings fails the test when a string below v shares its bytes with text. It walks every field, so it
// also covers a string field that a later change adds.
func verifyStrings(t *testing.T, path string, v reflect.Value, text string) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		first := uintptr(unsafe.Pointer(unsafe.StringData(text)))
		if p := uintptr(unsafe.Pointer(unsafe.StringData(v.String()))); v.Len() > 0 && p >= first && p < first+uintptr(len(text)) {
			t.Errorf("%s = %q points into the text of the shader", path, v.String())
		}
	case reflect.Pointer:
		verifyStrings(t, path, v.Elem(), text)
	case reflect.Struct:
		for i := range v.NumField() {
			verifyStrings(t, path+"."+v.Type().Field(i).Name, v.Field(i), text)
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			verifyStrings(t, fmt.Sprintf("%s[%d]", path, i), v.Index(i), text)
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			verifyStrings(t, path+" key", it.Key(), text)
			verifyStrings(t, path+" value", it.Value(), text)
		}
	}
}

// TestParseKeepsNoText verifies that a parsed shader does not keep the memory of its text. The decoder stops
// to count the text when the shader is complete.
func TestParseKeepsNoText(t *testing.T) {
	const text = `FRAG
PROPERTY FS_COLOR0_WRITES_ALL_CBUFS 1
DCL IN[0], GENERIC[0], PERSPECTIVE
DCL IN[1], COLOR[0], COLOR
DCL OUT[0], COLOR
DCL SAMP[0]
DCL SVIEW[0], 2D, FLOAT
DCL TEMP[0], LOCAL
  0: TEX TEMP[0], IN[0], SAMP[0], 2D
  1: MOV_SAT OUT[0], TEMP[0]
  2: END
`
	sh, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	verifyStrings(t, "Shader", reflect.ValueOf(sh), text)
}

func TestParseRecorded(t *testing.T) {
	streams := []string{
		"../../testdata/clear.stream",
		"../../testdata/triangle.stream",
		"../../testdata/limited/clear.stream",
		"../../testdata/limited/triangle.stream",
	}
	stages := make(map[string]uint32)
	for _, path := range streams {
		for _, rec := range recordedShaders(t, path) {
			if old, ok := stages[rec.text]; ok && old != rec.stage {
				t.Errorf("%s: one text has stages %d and %d", path, old, rec.stage)
			}
			stages[rec.text] = rec.stage
			s, err := Parse(rec.text)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if s.Vertex != (rec.stage == 0) {
				t.Errorf("%s: stage %d, but Vertex is %v", path, rec.stage, s.Vertex)
			}
			if last := lastNumber(t, rec.text); len(s.Code) != last+1 {
				t.Errorf("%s: %d instructions, last line number %d", path, len(s.Code), last)
			}
		}
	}
	want := map[string]uint32{"triangle_vs.tgsi": 0, "triangle_fs.tgsi": 1, "clear_vs.tgsi": 0, "clear_fs.tgsi": 1}
	if len(stages) != len(want) {
		t.Fatalf("found %d distinct texts, want %d", len(stages), len(want))
	}
	for name, stage := range want {
		got, ok := stages[readShader(t, name)]
		if !ok {
			t.Errorf("no recorded text equals %s", name)
		} else if got != stage {
			t.Errorf("%s: recorded stage %d, want %d", name, got, stage)
		}
	}
}

// TestParseTextureRecorded parses the shaders of the texture scene and of the probe. Parse accepts
// each of them, except the probe shader with TXL, an opcode that stays unknown.
func TestParseTextureRecorded(t *testing.T) {
	tests := []struct {
		path     string
		shaders  int // CREATE_OBJECT SHADER commands
		textures int // TEX and TXB instructions in all shaders that parse
		refused  int // shaders with TXL
	}{
		{"../../testdata/limited/texture.stream", 4, 2, 0},
		{"../../testdata/limited/probe.stream", 12, 6, 1},
	}
	for _, tc := range tests {
		recs := recordedShaders(t, tc.path)
		if len(recs) != tc.shaders {
			t.Fatalf("%s: %d shaders, want %d", tc.path, len(recs), tc.shaders)
		}
		textures, refused := 0, 0
		for _, rec := range recs {
			s, err := Parse(rec.text)
			if err != nil {
				if !strings.Contains(err.Error(), `unknown opcode "TXL"`) {
					t.Errorf("%s: %v", tc.path, err)
				}
				refused++
				continue
			}
			for _, in := range s.Code {
				if textureOps[in.Op] {
					textures++
				}
			}
		}
		if textures != tc.textures || refused != tc.refused {
			t.Errorf("%s: %d texture instructions and %d refused shaders, want %d and %d",
				tc.path, textures, refused, tc.textures, tc.refused)
		}
	}
}

var (
	triangleVS = &Shader{
		Vertex:     true,
		Properties: map[string]int{},
		Decls: []Decl{
			{File: FileIn, First: 0, Last: 0},
			{File: FileIn, First: 1, Last: 1},
			{File: FileOut, First: 0, Last: 0, Semantic: "POSITION"},
			{File: FileOut, First: 1, Last: 1, Semantic: "GENERIC"},
			{File: FileTemp, First: 0, Last: 3},
		},
		Imms: [][4]float32{{math.Float32frombits(0), math.Float32frombits(0x3f800000), 0, 0}},
		Code: []Inst{
			{Op: "MOV", Dst: Dst{File: FileOut, Index: 1, Mask: 0x7},
				Src: []Operand{{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 0}}}},
			{Op: "MOV", Dst: Dst{File: FileOut, Index: 0, Mask: 0x3},
				Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 0, 0}}}},
			{Op: "MOV", Dst: Dst{File: FileOut, Index: 0, Mask: 0x4},
				Src: []Operand{{File: FileImm, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}}}},
			{Op: "MOV", Dst: Dst{File: FileOut, Index: 0, Mask: 0x8},
				Src: []Operand{{File: FileImm, Index: 0, Swizzle: [4]uint8{1, 1, 1, 1}}}},
			{Op: "END"},
		},
	}
	triangleFS = &Shader{
		Vertex:     false,
		Properties: map[string]int{"FS_COLOR0_WRITES_ALL_CBUFS": 1},
		Decls: []Decl{
			{File: FileIn, First: 0, Last: 0, Semantic: "GENERIC", Interp: "PERSPECTIVE"},
			{File: FileOut, First: 0, Last: 0, Semantic: "COLOR"},
			{File: FileTemp, First: 0, Last: 3},
		},
		Imms: [][4]float32{{math.Float32frombits(0x3f800000), 0, 0, 0}},
		Code: []Inst{
			{Op: "MOV", Dst: Dst{File: FileOut, Index: 0, Mask: 0x7},
				Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 0}}}},
			{Op: "MOV", Dst: Dst{File: FileOut, Index: 0, Mask: 0x8},
				Src: []Operand{{File: FileImm, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}}}},
			{Op: "END"},
		},
	}
	clearVS = &Shader{
		Vertex:     true,
		Properties: map[string]int{},
		Decls: []Decl{
			{File: FileIn, First: 0, Last: 0},
			{File: FileOut, First: 0, Last: 0, Semantic: "POSITION"},
			{File: FileConst, First: 0, Last: 3},
			{File: FileTemp, First: 0, Last: 5},
			{File: FileTemp, First: 6, Last: 9},
		},
		Code: []Inst{
			{Op: "MUL", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
				Src: []Operand{
					{File: FileConst, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
					{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}}}},
			{Op: "MUL", Dst: Dst{File: FileTemp, Index: 1, Mask: 0xf},
				Src: []Operand{
					{File: FileConst, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}},
					{File: FileIn, Index: 0, Swizzle: [4]uint8{1, 1, 1, 1}}}},
			{Op: "ADD", Dst: Dst{File: FileTemp, Index: 2, Mask: 0xf},
				Src: []Operand{
					{File: FileTemp, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}},
					{File: FileTemp, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}}}},
			{Op: "MUL", Dst: Dst{File: FileTemp, Index: 3, Mask: 0xf},
				Src: []Operand{
					{File: FileConst, Index: 2, Swizzle: [4]uint8{0, 1, 2, 3}},
					{File: FileIn, Index: 0, Swizzle: [4]uint8{2, 2, 2, 2}}}},
			{Op: "ADD", Dst: Dst{File: FileTemp, Index: 4, Mask: 0xf},
				Src: []Operand{
					{File: FileTemp, Index: 3, Swizzle: [4]uint8{0, 1, 2, 3}},
					{File: FileTemp, Index: 2, Swizzle: [4]uint8{0, 1, 2, 3}}}},
			{Op: "MUL", Dst: Dst{File: FileTemp, Index: 5, Mask: 0xf},
				Src: []Operand{
					{File: FileConst, Index: 3, Swizzle: [4]uint8{0, 1, 2, 3}},
					{File: FileIn, Index: 0, Swizzle: [4]uint8{3, 3, 3, 3}}}},
			{Op: "ADD", Dst: Dst{File: FileOut, Index: 0, Mask: 0xf},
				Src: []Operand{
					{File: FileTemp, Index: 5, Swizzle: [4]uint8{0, 1, 2, 3}},
					{File: FileTemp, Index: 4, Swizzle: [4]uint8{0, 1, 2, 3}}}},
			{Op: "END"},
		},
	}
)

func TestParseExact(t *testing.T) {
	tests := []struct {
		file string
		want *Shader
	}{
		{"triangle_vs.tgsi", triangleVS},
		{"triangle_fs.tgsi", triangleFS},
		{"clear_vs.tgsi", clearVS},
	}
	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			got, err := Parse(readShader(t, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got\n%#v\nwant\n%#v", got, tc.want)
			}
		})
	}
}

// instPreamble declares the registers of the instruction rows.
var instPreamble = []string{
	"VERT",
	"DCL IN[0..3]",
	"DCL OUT[0..3]",
	"DCL TEMP[0..3]",
	"DCL CONST[0..7]",
	"DCL SV[0..1]",
	"DCL SAMP[0..1]",
	"DCL SVIEW[0..1], 2D, FLOAT",
	"DCL ADDR[0]",
	"IMM[0] FLT32 {1, 0.5, 0, 0}",
	"IMM[1] UINT32 {0, 1, 2, 3}",
}

// instProgram places one instruction after instPreamble and ends the shader.
func instProgram(op string) string {
	lines := append(append([]string(nil), instPreamble...), "0: "+op, "1: END")
	return strings.Join(lines, "\n")
}

var instRows = []struct {
	name string
	op   string
	want Inst
}{
	{"full mask", "MOV OUT[0], IN[0]",
		Inst{Op: "MOV", Dst: Dst{File: FileOut, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"two components with a swizzle", "MOV OUT[1].xy, IN[1].yxzw",
		Inst{Op: "MOV", Dst: Dst{File: FileOut, Index: 1, Mask: 0x3},
			Src: []Operand{{File: FileIn, Index: 1, Swizzle: [4]uint8{1, 0, 2, 3}}}}},
	{"sparse mask and one component", "MOV OUT[2].yw, IN[2].x",
		Inst{Op: "MOV", Dst: Dst{File: FileOut, Index: 2, Mask: 0xa},
			Src: []Operand{{File: FileIn, Index: 2, Swizzle: [4]uint8{0, 0, 0, 0}}}}},
	{"single z mask and w swizzle", "MOV OUT[2].z, IN[2].w",
		Inst{Op: "MOV", Dst: Dst{File: FileOut, Index: 2, Mask: 0x4},
			Src: []Operand{{File: FileIn, Index: 2, Swizzle: [4]uint8{3, 3, 3, 3}}}}},
	{"explicit full mask", "MOV TEMP[1].xyzw, IN[0].zzzz",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 1, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{2, 2, 2, 2}}}}},
	{"mask xw", "MOV TEMP[0].xw, IN[0].wzyx",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x9},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{3, 2, 1, 0}}}}},
	{"mask yz", "MOV TEMP[0].yz, IN[0]",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x6},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"negation", "MOV TEMP[0], -IN[0]",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}, Neg: true}}}},
	{"absolute value", "MOV TEMP[0], |IN[0]|",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}, Abs: true}}}},
	{"absolute value of one component", "MOV TEMP[0], |IN[0].z|",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{2, 2, 2, 2}, Abs: true}}}},
	{"negated absolute value of one component", "MOV TEMP[0], -|IN[0].z|",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{2, 2, 2, 2}, Neg: true, Abs: true}}}},
	{"negated absolute value", "MOV TEMP[0], -|IN[0].xyzw|",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}, Neg: true, Abs: true}}}},
	{"saturate", "MOV_SAT TEMP[0], IN[0]",
		Inst{Op: "MOV", Sat: true, Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"saturate with a negated second source", "ADD_SAT TEMP[0].x, IN[0].x, -IN[1].wwww",
		Inst{Op: "ADD", Sat: true, Dst: Dst{File: FileTemp, Index: 0, Mask: 0x1},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{3, 3, 3, 3}, Neg: true}}}},
	{"two sources", "MUL TEMP[0], IN[0], CONST[1]",
		Inst{Op: "MUL", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileConst, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"three sources", "MAD TEMP[2].xy, IN[0], CONST[1], TEMP[3]",
		Inst{Op: "MAD", Dst: Dst{File: FileTemp, Index: 2, Mask: 0x3},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileConst, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileTemp, Index: 3, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"two indexes of CONST", "LRP TEMP[0], CONST[0][3].x, IN[0], IN[1]",
		Inst{Op: "LRP", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileConst, Index: 3, Swizzle: [4]uint8{0, 0, 0, 0}},
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"one index of CONST", "MOV TEMP[0], CONST[5]",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileConst, Index: 5, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"dot product of two components", "DP2 TEMP[0].x, IN[0], IN[1]",
		Inst{Op: "DP2", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x1},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"dot product of three components", "DP3 TEMP[0].y, IN[0].xyzw, IN[1].xyzw",
		Inst{Op: "DP3", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x2},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"dot product of four components", "DP4 TEMP[0].w, IN[0], IN[1]",
		Inst{Op: "DP4", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x8},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"minimum with an immediate", "MIN TEMP[0], IN[0], IMM[1].yyyy",
		Inst{Op: "MIN", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileImm, Index: 1, Swizzle: [4]uint8{1, 1, 1, 1}}}}},
	{"maximum with an immediate", "MAX TEMP[0], IN[0], IMM[0].zzzz",
		Inst{Op: "MAX", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileImm, Index: 0, Swizzle: [4]uint8{2, 2, 2, 2}}}}},
	{"set on less than", "SLT TEMP[0], IN[0], IN[1]",
		Inst{Op: "SLT", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"set on greater or equal", "SGE TEMP[0], IN[0], IN[1]",
		Inst{Op: "SGE", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"reciprocal", "RCP TEMP[0].x, IN[0].xxxx",
		Inst{Op: "RCP", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x1},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}}}}},
	{"reciprocal square root", "RSQ TEMP[0].w, IN[0].wwww",
		Inst{Op: "RSQ", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x8},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{3, 3, 3, 3}}}}},
	{"floor", "FLR TEMP[1], IN[1]",
		Inst{Op: "FLR", Dst: Dst{File: FileTemp, Index: 1, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"fraction", "FRC TEMP[1], IN[1]",
		Inst{Op: "FRC", Dst: Dst{File: FileTemp, Index: 1, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"compare with three sources", "CMP TEMP[0], IN[0], IN[1], IN[2]",
		Inst{Op: "CMP", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileIn, Index: 2, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"system value", "MOV TEMP[0], SV[1].yyyy",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileSysVal, Index: 1, Swizzle: [4]uint8{1, 1, 1, 1}}}}},
	{"output destination", "MOV OUT[3], IN[3]",
		Inst{Op: "MOV", Dst: Dst{File: FileOut, Index: 3, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 3, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"immediate without a swizzle", "MOV TEMP[0], IMM[1]",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileImm, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"texture sample", "TEX OUT[0], IN[0].xyyy, SAMP[0], 2D",
		Inst{Op: "TEX", Dst: Dst{File: FileOut, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 1, 1}}}, Unit: 0, Target: "2D"}},
	{"texture sample with a bias", "TXB TEMP[1].xy, TEMP[0], SAMP[1], 2D",
		Inst{Op: "TXB", Dst: Dst{File: FileTemp, Index: 1, Mask: 0x3},
			Src: []Operand{{File: FileTemp, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}}}, Unit: 1, Target: "2D"}},
	{"saturated texture sample of a 2D array", "TEX_SAT TEMP[0], -TEMP[1], SAMP[1], 2D_ARRAY",
		Inst{Op: "TEX", Sat: true, Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileTemp, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}, Neg: true}}, Unit: 1, Target: "2D_ARRAY"}},
	{"float compare with a negated source", "FSLT TEMP[0].x, -IN[0].yyyy, CONST[1].xxxx",
		Inst{Op: "FSLT", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x1},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{1, 1, 1, 1}, Neg: true},
				{File: FileConst, Index: 1, Swizzle: [4]uint8{0, 0, 0, 0}}}}},
	{"unsigned select", "UCMP TEMP[0], TEMP[1].xxxx, IMM[1], TEMP[2]",
		Inst{Op: "UCMP", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileTemp, Index: 1, Swizzle: [4]uint8{0, 0, 0, 0}},
				{File: FileImm, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}},
				{File: FileTemp, Index: 2, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"saturated power", "POW_SAT TEMP[0], IN[0].xxxx, |IN[1].yyyy|",
		Inst{Op: "POW", Sat: true, Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}},
				{File: FileIn, Index: 1, Swizzle: [4]uint8{1, 1, 1, 1}, Abs: true}}}},
	{"integer to float", "I2F TEMP[0].y, TEMP[1].xxxx",
		Inst{Op: "I2F", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x2},
			Src: []Operand{{File: FileTemp, Index: 1, Swizzle: [4]uint8{0, 0, 0, 0}}}}},
	{"shift left", "SHL TEMP[0].x, CONST[0].xxxx, IMM[1].zzzz",
		Inst{Op: "SHL", Dst: Dst{File: FileTemp, Index: 0, Mask: 0x1},
			Src: []Operand{
				{File: FileConst, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}},
				{File: FileImm, Index: 1, Swizzle: [4]uint8{2, 2, 2, 2}}}}},
	{"address load", "UARL ADDR[0].x, TEMP[2].xxxx",
		Inst{Op: "UARL", Dst: Dst{File: FileAddr, Index: 0, Mask: 0x1},
			Src: []Operand{{File: FileTemp, Index: 2, Swizzle: [4]uint8{0, 0, 0, 0}}}}},
	{"indirect constant", "MOV TEMP[0], CONST[ADDR[0].x]",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileConst, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}, Indirect: true}}}},
	{"indirect constant with an offset", "MOV TEMP[0], CONST[ADDR[0].x+3].yyyy",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileConst, Index: 3, Swizzle: [4]uint8{1, 1, 1, 1}, Indirect: true}}}},
	{"indirect constant with a negative offset", "ADD TEMP[0], -CONST[ADDR[0].w-2], IN[0]",
		Inst{Op: "ADD", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{
				{File: FileConst, Index: -2, Swizzle: [4]uint8{0, 1, 2, 3}, Neg: true, Indirect: true, AddrComp: 3},
				{File: FileIn, Index: 0, Swizzle: [4]uint8{0, 1, 2, 3}}}}},
	{"indirect constant with two indexes", "MOV TEMP[0], CONST[0][ADDR[0].x+1]",
		Inst{Op: "MOV", Dst: Dst{File: FileTemp, Index: 0, Mask: 0xf},
			Src: []Operand{{File: FileConst, Index: 1, Swizzle: [4]uint8{0, 1, 2, 3}, Indirect: true}}}},
}

// declRows lists single DCL lines and the declaration that each one makes.
var declRows = []struct {
	name string
	line string
	want Decl
}{
	{"single register", "DCL IN[0]", Decl{File: FileIn, First: 0, Last: 0}},
	{"range", "DCL IN[2..5]", Decl{File: FileIn, First: 2, Last: 5}},
	{"range of temporaries", "DCL TEMP[6..9]", Decl{File: FileTemp, First: 6, Last: 9}},
	{"largest index", "DCL TEMP[4095]", Decl{File: FileTemp, First: 4095, Last: 4095}},
	{"constant range", "DCL CONST[0..3]", Decl{File: FileConst, First: 0, Last: 3}},
	{"constant with two indexes", "DCL CONST[0][0..3]", Decl{File: FileConst, First: 0, Last: 3}},
	{"constant with two single indexes", "DCL CONST[0][5]", Decl{File: FileConst, First: 5, Last: 5}},
	{"output with a semantic", "DCL OUT[0], POSITION", Decl{File: FileOut, First: 0, Last: 0, Semantic: "POSITION"}},
	{"mask before a semantic", "DCL OUT[1].xyz, GENERIC[0]", Decl{File: FileOut, First: 1, Last: 1, Semantic: "GENERIC"}},
	{"semantic and interpolation", "DCL IN[0].xyzw, GENERIC[3], PERSPECTIVE",
		Decl{File: FileIn, First: 0, Last: 0, Semantic: "GENERIC", SemIndex: 3, Interp: "PERSPECTIVE"}},
	{"interpolation before a semantic", "DCL IN[0], PERSPECTIVE, GENERIC[0]",
		Decl{File: FileIn, First: 0, Last: 0, Semantic: "GENERIC", Interp: "PERSPECTIVE"}},
	{"bare COLOR of an input is an interpolation", "DCL IN[1], COLOR", Decl{File: FileIn, First: 1, Last: 1, Interp: "COLOR"}},
	{"indexed COLOR of an input is a semantic", "DCL IN[1], COLOR[1]", Decl{File: FileIn, First: 1, Last: 1, Semantic: "COLOR", SemIndex: 1}},
	{"bare COLOR of an output is a semantic", "DCL OUT[0], COLOR", Decl{File: FileOut, First: 0, Last: 0, Semantic: "COLOR"}},
	{"texture coordinate with interpolation", "DCL IN[0], TEXCOORD[7], LINEAR",
		Decl{File: FileIn, First: 0, Last: 0, Semantic: "TEXCOORD", SemIndex: 7, Interp: "LINEAR"}},
	{"face", "DCL IN[0], FACE", Decl{File: FileIn, First: 0, Last: 0, Semantic: "FACE"}},
	{"system value", "DCL SV[0], VERTEXID", Decl{File: FileSysVal, First: 0, Last: 0, Semantic: "VERTEXID"}},
	{"system value with an index", "DCL SV[1], INSTANCEID", Decl{File: FileSysVal, First: 1, Last: 1, Semantic: "INSTANCEID"}},
	{"clip distance", "DCL OUT[0], CLIPDIST[1]", Decl{File: FileOut, First: 0, Last: 0, Semantic: "CLIPDIST", SemIndex: 1}},
	{"array part is kept out", "DCL TEMP[0..3], ARRAY(2)", Decl{File: FileTemp, First: 0, Last: 3}},
	{"local part is kept out", "DCL TEMP[0], LOCAL", Decl{File: FileTemp, First: 0, Last: 0}},
	{"centroid part is kept out", "DCL IN[0].xy, GENERIC[0], PERSPECTIVE, CENTROID",
		Decl{File: FileIn, First: 0, Last: 0, Semantic: "GENERIC", Interp: "PERSPECTIVE"}},
	{"all parts", "DCL IN[0].xyzw, POSITION, CONSTANT, LOCAL, ARRAY(4)",
		Decl{File: FileIn, First: 0, Last: 0, Semantic: "POSITION", Interp: "CONSTANT"}},
	{"sampler", "DCL SAMP[0]", Decl{File: FileSamp, First: 0, Last: 0}},
	{"sampler view of 2D", "DCL SVIEW[1], 2D, FLOAT", Decl{File: FileSview, First: 1, Last: 1, Target: "2D", Return: "FLOAT"}},
	{"range of sampler views", "DCL SVIEW[0..3], 2D, FLOAT", Decl{File: FileSview, First: 0, Last: 3, Target: "2D", Return: "FLOAT"}},
	{"sampler view of a 2D array", "DCL SVIEW[0], 2D_ARRAY, FLOAT", Decl{File: FileSview, First: 0, Last: 0, Target: "2D_ARRAY", Return: "FLOAT"}},
	{"sampler view of a 2D shadow", "DCL SVIEW[0], SHADOW2D, FLOAT", Decl{File: FileSview, First: 0, Last: 0, Target: "SHADOW2D", Return: "FLOAT"}},
	{"sampler view of unsigned texels", "DCL SVIEW[2], 2D, UINT", Decl{File: FileSview, First: 2, Last: 2, Target: "2D", Return: "UINT"}},
	{"single mask component", "DCL IN[0].x", Decl{File: FileIn, First: 0, Last: 0}},
	{"address register", "DCL ADDR[0]", Decl{File: FileAddr, First: 0, Last: 0}},
}

// immRows lists single IMM lines and the bit pattern of each value.
var immRows = []struct {
	name string
	line string
	want [4]uint32
}{
	{"float bit patterns", "IMM[0] FLT32 {0x3f800000, 0x0, 0x80000000, 0x7f800000}",
		[4]uint32{0x3f800000, 0, 0x80000000, 0x7f800000}},
	{"float bit patterns in capitals", "IMM[0] FLT32 {0x3F800000, 0x00000001, 0xffffffff, 0x0}",
		[4]uint32{0x3f800000, 1, 0xffffffff, 0}},
	{"float decimals", "IMM[0] FLT32 {1.5, 0.0, .25, -2.5}",
		[4]uint32{fbits(1.5), 0, fbits(0.25), fbits(-2.5)}},
	{"float with exponents", "IMM[0] FLT32 {1e-3, 2E2, 3e0, 4}",
		[4]uint32{fbits(1e-3), fbits(200), fbits(3), fbits(4)}},
	{"unsigned bit patterns", "IMM[0] UINT32 {0, 4294967295, 0x10, 1065353216}",
		[4]uint32{0, 0xffffffff, 0x10, 0x3f800000}},
	{"signed bit patterns", "IMM[0] INT32 {-1, -2147483648, 2147483647, 0}",
		[4]uint32{0xffffffff, 0x80000000, 0x7fffffff, 0}},
	{"signed decimals", "IMM[0] INT32 {42, -42, 0, 1}",
		[4]uint32{42, 0xffffffd6, 0, 1}},
}

// propRows lists single PROPERTY lines and the map that each one makes.
var propRows = []struct {
	name string
	line string
	want map[string]int
}{
	{"decimal value", "PROPERTY FS_COLOR0_WRITES_ALL_CBUFS 1", map[string]int{"FS_COLOR0_WRITES_ALL_CBUFS": 1}},
	{"zero value", "PROPERTY A_1 0", map[string]int{"A_1": 0}},
	{"largest decimal value", "PROPERTY E 4095", map[string]int{"E": 4095}},
	{"upper left", "PROPERTY B_2 UPPER_LEFT", map[string]int{"B_2": 0}},
	{"lower left", "PROPERTY C LOWER_LEFT", map[string]int{"C": 1}},
	{"half integer", "PROPERTY D HALF_INTEGER", map[string]int{"D": 0}},
	{"integer", "PROPERTY F INTEGER", map[string]int{"F": 1}},
}

// declProgram places one DCL line before the END line.
func declProgram(line string) string {
	return "VERT\n" + line + "\n0: END"
}

func TestParseLines(t *testing.T) {
	t.Run("instructions", func(t *testing.T) {
		for _, tc := range instRows {
			t.Run(tc.name, func(t *testing.T) {
				s, err := Parse(instProgram(tc.op))
				if err != nil {
					t.Fatal(err)
				}
				if len(s.Code) != 2 {
					t.Fatalf("%d instructions, want 2", len(s.Code))
				}
				if !reflect.DeepEqual(s.Code[0], tc.want) {
					t.Errorf("got %#v, want %#v", s.Code[0], tc.want)
				}
			})
		}
	})
	t.Run("declarations", func(t *testing.T) {
		for _, tc := range declRows {
			t.Run(tc.name, func(t *testing.T) {
				s, err := Parse(declProgram(tc.line))
				if err != nil {
					t.Fatal(err)
				}
				if len(s.Decls) != 1 || !reflect.DeepEqual(s.Decls[0], tc.want) {
					t.Errorf("got %#v, want one declaration %#v", s.Decls, tc.want)
				}
			})
		}
	})
	t.Run("immediates", func(t *testing.T) {
		for _, tc := range immRows {
			t.Run(tc.name, func(t *testing.T) {
				s, err := Parse(declProgram(tc.line))
				if err != nil {
					t.Fatal(err)
				}
				if len(s.Imms) != 1 {
					t.Fatalf("%d immediates, want 1", len(s.Imms))
				}
				for i, v := range s.Imms[0] {
					if got := math.Float32bits(v); got != tc.want[i] {
						t.Errorf("value %d is %#x, want %#x", i, got, tc.want[i])
					}
				}
			})
		}
	})
	t.Run("properties", func(t *testing.T) {
		for _, tc := range propRows {
			t.Run(tc.name, func(t *testing.T) {
				s, err := Parse(declProgram(tc.line))
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(s.Properties, tc.want) {
					t.Errorf("got %v, want %v", s.Properties, tc.want)
				}
			})
		}
	})
	t.Run("line ends", func(t *testing.T) {
		want, err := Parse("VERT\nDCL IN[0]\n0: END\n")
		if err != nil {
			t.Fatal(err)
		}
		texts := map[string]string{
			"crlf":                 "VERT\r\nDCL IN[0]\r\n0: END\r\n",
			"tabs as blanks":       "VERT\n\tDCL\tIN[0]\n0:\tEND\n",
			"blank lines and ends": "\n\n  VERT  \n\n DCL IN[0]   \n   0: END   \n\n",
		}
		for name, text := range texts {
			got, err := Parse(text)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: got %#v, want %#v", name, got, want)
			}
		}
	})
}

// errorCase is a text that Parse refuses. line is the line of the error, and
// want is a part of the error text.
type errorCase struct {
	name string
	text string
	line int
	want string
}

// errPreamble declares the registers of the error rows. Its last line is line 7.
var errPreamble = []string{
	"VERT",
	"DCL IN[0..3]",
	"DCL OUT[0..3]",
	"DCL TEMP[0..3]",
	"DCL CONST[0..3]",
	"DCL SV[0..1]",
	"IMM[0] FLT32 {1, 0, 0, 0}",
}

// inBody returns a shader with the body after errPreamble.
func inBody(body ...string) string {
	return strings.Join(append(append([]string(nil), errPreamble...), body...), "\n")
}

// texBody returns a fragment shader that declares one sampler and one 2D view, with the instruction
// inst on line 7 and END after it.
func texBody(inst string) string {
	return "FRAG\nDCL IN[0]\nDCL OUT[0], COLOR\nDCL SAMP[0]\nDCL SVIEW[0], 2D, FLOAT\nDCL TEMP[0]\n" + inst + "\n1: END"
}

// addrBody returns inBody with a DCL ADDR[0] line before the body. Body line k is on line bodyLine(k+1).
func addrBody(body ...string) string {
	return inBody(append([]string{"DCL ADDR[0]"}, body...)...)
}

// bodyLine returns the line number of body line k, counted from 0.
func bodyLine(k int) int {
	return len(errPreamble) + 1 + k
}

var errorCases = []errorCase{
	// Text and line level.
	{"empty text", "", 1, "want VERT or FRAG"},
	{"unknown stage", "GEOM\n0: END", 1, "want VERT or FRAG"},
	{"stage with a second word", "VERT X\n0: END", 1, "want VERT or FRAG"},
	{"lower case stage", "vert\n0: END", 1, "want VERT or FRAG"},
	{"trailing NUL byte", "VERT\n0: END\x00", 2, "invalid byte 0x00"},
	{"DEL byte", "VERT\nDCL IN[0]\x7f\n0: END", 2, "invalid byte 0x7f"},
	{"UTF-8 byte", "VERT\nDCL IN[0] \xc3\xa9\n0: END", 2, "invalid byte 0xc3"},
	{"control byte in the stage line", "VERT\x01\n0: END", 1, "invalid byte 0x01"},
	{"line of 1025 bytes", "VERT\nDCL IN[0]" + strings.Repeat(" ", 1016) + "\n0: END", 2, "line of 1025 bytes"},
	{"missing END", "VERT\nDCL IN[0]", 2, "missing END"},
	{"missing END before blank lines", "VERT\nDCL IN[0]\n\n   \n", 2, "missing END"},
	{"text after END", "VERT\n0: END\nDCL IN[0]", 3, "text after END"},
	{"second END", "VERT\n0: END\n1: END", 3, "text after END"},
	{"unknown statement", "VERT\nFOO IN[0]\n0: END", 2, `unknown statement "FOO"`},
	{"second stage line", "VERT\nVERT\n0: END", 2, `unknown statement "VERT"`},
	{"END without a number", "VERT\nEND", 2, `unknown statement "END"`},
	{"carriage return inside a register", "VERT\nDCL IN\r[0]\n0: END", 2, "needs an index in brackets"},

	// Instruction numbers and opcodes.
	{"instruction number gap", inBody("1: MOV OUT[0], IN[0]", "2: END"), bodyLine(0), "instruction number 1, want 0"},
	{"repeated instruction number", inBody("0: MOV OUT[0], IN[0]", "0: END"), bodyLine(1), "instruction number 0, want 1"},
	{"instruction number not a number", inBody("x: END"), bodyLine(0), `instruction number "x" is not a number`},
	{"instruction without a number", inBody("MOV OUT[0], IN[0]"), bodyLine(0), `unknown statement "MOV"`},
	{"unknown opcode", inBody("0: TXL OUT[0], IN[0]", "1: END"), bodyLine(0), `unknown opcode "TXL"`},
	{"lower case opcode", inBody("0: mov OUT[0], IN[0]", "1: END"), bodyLine(0), `unknown opcode "mov"`},
	{"bad saturate suffix", inBody("0: MOV_sat OUT[0], IN[0]", "1: END"), bodyLine(0), `unknown opcode "MOV_sat"`},
	{"saturate on END", inBody("0: END_SAT"), bodyLine(0), "END takes no _SAT"},
	{"opcode outside the table", inBody("0: BREV TEMP[0], TEMP[1]", "1: END"), bodyLine(0), `unknown opcode "BREV"`},
	{"IF", inBody("0: IF TEMP[0].xxxx :2", "1: ENDIF", "2: END"), bodyLine(0),
		"opcode IF is a branch on a float value, which the translation does not support"},
	{"DDX in a vertex shader", inBody("0: DDX TEMP[0].x, TEMP[1].xxxx", "1: END"), bodyLine(0), "DDX is only for a fragment shader"},
	{"DDY in a vertex shader", inBody("0: DDY TEMP[0].x, TEMP[1].xxxx", "1: END"), bodyLine(0), "DDY is only for a fragment shader"},
	{"DDX without a destination", "FRAG\nDCL TEMP[0]\n0: DDX TEMP[0]\n1: END", 3, "DDX needs 2 operands, got 1"},
	{"DDX inside a loop", "FRAG\nDCL TEMP[0..1]\n0: BGNLOOP :0\n1: DDX TEMP[0].x, TEMP[1].xxxx\n2: BRK\n3: ENDLOOP :0\n4: END", 4,
		"DDX inside the BGNLOOP of instruction 0"},
	{"DDY inside a branch of an inner loop", "FRAG\nDCL TEMP[0..1]\n0: BGNLOOP :0\n1: BGNLOOP :0\n2: UIF TEMP[1].xxxx :4\n" +
		"3: DDY_SAT TEMP[0].x, TEMP[1].xxxx\n4: ENDIF\n5: BRK\n6: ENDLOOP :0\n7: BRK\n8: ENDLOOP :0\n9: END", 6,
		"DDY inside the BGNLOOP of instruction 1"},

	// Blocks of UIF, ELSE, ENDIF, BGNLOOP, BRK, and ENDLOOP.
	{"ELSE without UIF", inBody("0: ELSE :1", "1: END"), bodyLine(0), "ELSE has no open UIF"},
	{"ENDIF without UIF", inBody("0: ENDIF", "1: END"), bodyLine(0), "ENDIF has no open UIF"},
	{"ENDLOOP without BGNLOOP", inBody("0: ENDLOOP :0", "1: END"), bodyLine(0), "ENDLOOP has no open BGNLOOP"},
	{"BRK outside a loop", inBody("0: BRK", "1: END"), bodyLine(0), "BRK is outside a loop"},
	{"BRK in a branch outside a loop", inBody("0: UIF TEMP[0].xxxx :2", "1: BRK", "2: ENDIF", "3: END"), bodyLine(1),
		"BRK is outside a loop"},
	{"BRK after its loop", inBody("0: BGNLOOP :0", "1: ENDLOOP :0", "2: BRK", "3: END"), bodyLine(2), "BRK is outside a loop"},
	{"CONT outside a loop", inBody("0: CONT", "1: END"), bodyLine(0), "CONT is outside a loop"},
	{"CONT in a branch outside a loop", inBody("0: UIF TEMP[0].xxxx :2", "1: CONT", "2: ENDIF", "3: END"), bodyLine(1),
		"CONT is outside a loop"},
	{"CONT after its loop", inBody("0: BGNLOOP :0", "1: ENDLOOP :0", "2: CONT", "3: END"), bodyLine(2), "CONT is outside a loop"},
	{"second ELSE", inBody("0: UIF TEMP[0].xxxx :1", "1: ELSE :3", "2: ELSE :3", "3: ENDIF", "4: END"), bodyLine(2),
		"the UIF of instruction 0 has a second ELSE"},
	{"ENDIF closes a loop", inBody("0: UIF TEMP[0].xxxx :3", "1: BGNLOOP :0", "2: ENDIF", "3: END"), bodyLine(2),
		"ENDIF does not match the BGNLOOP of instruction 1"},
	{"ELSE inside a loop of a branch", inBody("0: UIF TEMP[0].xxxx :2", "1: BGNLOOP :0", "2: ELSE :3", "3: END"), bodyLine(2),
		"ELSE does not match the BGNLOOP of instruction 1"},
	{"ENDLOOP closes a branch", inBody("0: BGNLOOP :0", "1: UIF TEMP[0].xxxx :2", "2: ENDLOOP :0", "3: END"), bodyLine(2),
		"ENDLOOP does not match the UIF of instruction 1"},
	{"END inside a branch", inBody("0: UIF TEMP[0].xxxx :1", "1: END"), bodyLine(1), "END leaves the UIF of instruction 0 open"},
	{"END inside a loop", inBody("0: BGNLOOP :0", "1: UIF TEMP[0].xxxx :2", "2: ENDIF", "3: END"), bodyLine(3),
		"END leaves the BGNLOOP of instruction 0 open"},
	{"UIF without a source", inBody("0: UIF :1", "1: ENDIF", "2: END"), bodyLine(0), "UIF needs 1 operands, got 0"},
	{"UIF with a destination", inBody("0: UIF TEMP[0], TEMP[1].xxxx :1", "1: ENDIF", "2: END"), bodyLine(0),
		"UIF needs 1 operands, got 2"},
	{"negated UIF source", inBody("0: UIF -TEMP[0].xxxx :1", "1: ENDIF", "2: END"), bodyLine(0),
		"UIF takes no sign or absolute value on source 0"},
	{"saturated UIF", inBody("0: UIF_SAT TEMP[0].xxxx :1", "1: ENDIF", "2: END"), bodyLine(0), "UIF_SAT is not supported"},
	{"ELSE with an operand", inBody("0: UIF TEMP[0].xxxx :1", "1: ELSE TEMP[0] :2", "2: ENDIF", "3: END"), bodyLine(1),
		"ELSE needs 0 operands, got 1"},
	{"BRK with an operand", inBody("0: BGNLOOP :0", "1: BRK TEMP[0]", "2: ENDLOOP :0", "3: END"), bodyLine(1),
		"BRK needs 0 operands, got 1"},
	{"CONT with an operand", inBody("0: BGNLOOP :0", "1: CONT TEMP[0]", "2: ENDLOOP :0", "3: END"), bodyLine(1),
		"CONT needs 0 operands, got 1"},
	{"CONT with a label", inBody("0: BGNLOOP :0", "1: CONT :0", "2: ENDLOOP :0", "3: END"), bodyLine(1), "CONT needs 0 operands, got 1"},
	{"ENDIF with a label", inBody("0: UIF TEMP[0].xxxx :1", "1: ENDIF :2", "2: END"), bodyLine(1), "ENDIF needs 0 operands, got 1"},
	{"label not a number", inBody("0: BGNLOOP :x", "1: ENDLOOP :0", "2: END"), bodyLine(0), `label ":x" is not a number`},
	{"empty label", inBody("0: BGNLOOP :", "1: ENDLOOP :0", "2: END"), bodyLine(0), `label ":" is not a number`},
	{"label above the limit", inBody("0: BGNLOOP :4096", "1: ENDLOOP :0", "2: END"), bodyLine(0), "above 4095"},
	{"label on MOV", inBody("0: MOV TEMP[0], IN[0] :1", "1: END"), bodyLine(0), `unexpected " :1" after the register`},
	{"KILL_IF in a vertex shader", inBody("0: KILL_IF TEMP[0]", "1: END"), bodyLine(0), "KILL_IF is only for a fragment shader"},
	{"KILL_IF with a destination", "FRAG\nDCL TEMP[0..1]\n0: KILL_IF TEMP[0], TEMP[1]\n1: END", 3, "KILL_IF needs 1 operands, got 2"},
	{"saturated KILL_IF", "FRAG\nDCL TEMP[0]\n0: KILL_IF_SAT TEMP[0]\n1: END", 3, "KILL_IF_SAT is not supported"},
	{"negated integer source", inBody("0: UADD TEMP[0], -TEMP[1], TEMP[2]", "1: END"), bodyLine(0),
		"UADD takes no sign or absolute value on source 0"},
	{"absolute integer source", inBody("0: AND TEMP[0], TEMP[1], |TEMP[2]|", "1: END"), bodyLine(0),
		"AND takes no sign or absolute value on source 1"},
	{"negated source of I2F", inBody("0: I2F TEMP[0], -TEMP[1]", "1: END"), bodyLine(0), "I2F takes no sign or absolute value"},
	{"negated value of UCMP", inBody("0: UCMP TEMP[0], TEMP[1], -TEMP[2], TEMP[3]", "1: END"), bodyLine(0),
		"UCMP takes no sign or absolute value on source 1"},
	{"saturated integer result", inBody("0: AND_SAT TEMP[0], TEMP[1], TEMP[2]", "1: END"), bodyLine(0),
		"AND_SAT is not supported, the result is not a float"},
	{"saturated compare result", inBody("0: FSLT_SAT TEMP[0], TEMP[1], TEMP[2]", "1: END"), bodyLine(0), "FSLT_SAT is not supported"},
	{"UARL into a temporary", inBody("0: UARL TEMP[0].x, TEMP[1].xxxx", "1: END"), bodyLine(0), "UARL needs an ADDR destination"},
	{"MOV into an address register", addrBody("0: MOV ADDR[0].x, TEMP[1].xxxx", "1: END"), bodyLine(1),
		"destination ADDR is only for UARL"},
	{"END with an operand", inBody("0: END OUT[0]"), bodyLine(0), "END takes no operands"},
	{"too many sources", inBody("0: MOV OUT[0], IN[0], IN[1]", "1: END"), bodyLine(0), "MOV needs 2 operands, got 3"},
	{"too few sources", inBody("0: ADD OUT[0], IN[0]", "1: END"), bodyLine(0), "ADD needs 3 operands, got 2"},
	{"MAD with two sources", inBody("0: MAD TEMP[0], IN[0], IN[1]", "1: END"), bodyLine(0), "MAD needs 4 operands, got 3"},
	{"no operands", inBody("0: MOV", "1: END"), bodyLine(0), "MOV needs 2 operands, got 0"},
	{"operands without a comma", inBody("0: MOV TEMP[0] IN[0]", "1: END"), bodyLine(0), "MOV needs 2 operands, got 1"},
	{"empty operand", inBody("0: MOV TEMP[0],, IN[0]", "1: END"), bodyLine(0), "empty operand"},

	// Destinations.
	{"destination IN", inBody("0: MOV IN[0], IN[1]", "1: END"), bodyLine(0), "destination IN must be OUT, TEMP, or ADDR"},
	{"destination IMM", inBody("0: MOV IMM[0], IN[0]", "1: END"), bodyLine(0), "destination IMM must be OUT, TEMP, or ADDR"},
	{"negated destination", inBody("0: MOV -OUT[0], IN[0]", "1: END"), bodyLine(0), "needs a file name"},
	{"absolute destination", inBody("0: MOV |OUT[0]|, IN[0]", "1: END"), bodyLine(0), "needs a file name"},
	{"destination mask out of order", inBody("0: MOV OUT[0].yx, IN[0]", "1: END"), bodyLine(0), "not in xyzw order"},
	{"destination mask with a repeated letter", inBody("0: MOV OUT[0].xx, IN[0]", "1: END"), bodyLine(0), "not in xyzw order"},
	{"empty destination mask", inBody("0: MOV OUT[0]., IN[0]", "1: END"), bodyLine(0), "empty write mask"},
	{"destination mask letter", inBody("0: MOV OUT[0].xq, IN[0]", "1: END"), bodyLine(0), "not x, y, z or w"},
	{"destination with two indexes", inBody("0: MOV TEMP[0][1], IN[0]", "1: END"), bodyLine(0), "only CONST takes two indexes"},
	{"destination index above the limit", inBody("0: MOV OUT[4096], IN[0]", "1: END"), bodyLine(0), "above 4095"},
	{"undeclared destination", inBody("0: MOV TEMP[4], IN[0]", "1: END"), bodyLine(0), "TEMP[4] is not declared"},

	// Sources.
	{"read of OUT", inBody("0: MOV TEMP[0], OUT[0]", "1: END"), bodyLine(0), "OUT is not readable"},
	{"read of SAMP", inBody("0: MOV TEMP[0], SAMP[0]", "1: END"), bodyLine(0), "SAMP is not a source file"},
	{"undeclared ADDR", inBody("0: MOV TEMP[0], CONST[ADDR[0].x]", "1: END"), bodyLine(0), "ADDR[0] is not declared"},
	{"read of ADDR", addrBody("0: MOV TEMP[0], ADDR[0].xxxx", "1: END"), bodyLine(1), "ADDR is not a source file"},
	{"indirect temporary", addrBody("0: MOV TEMP[0], TEMP[ADDR[0].x]", "1: END"), bodyLine(1), "indirect addressing of TEMP is not supported"},
	{"indirect input", addrBody("0: MOV TEMP[0], IN[ADDR[0].x+1]", "1: END"), bodyLine(1), "indirect addressing of IN is not supported"},
	{"indirect destination", addrBody("0: MOV TEMP[ADDR[0].x], TEMP[1]", "1: END"), bodyLine(1), "is not a number"},
	{"indirect index without a component", addrBody("0: MOV TEMP[0], CONST[ADDR[0]]", "1: END"), bodyLine(1), "indirect index"},
	{"indirect index with two components", addrBody("0: MOV TEMP[0], CONST[ADDR[0].xy]", "1: END"), bodyLine(1), "indirect index"},
	{"indirect index with a product", addrBody("0: MOV TEMP[0], CONST[ADDR[0].x*2]", "1: END"), bodyLine(1), "indirect index"},
	{"indirect index from a temporary", addrBody("0: MOV TEMP[0], CONST[TEMP[0].x]", "1: END"), bodyLine(1), "indirect index"},
	{"nested indirect index", addrBody("0: MOV TEMP[0], CONST[ADDR[ADDR[0].x].x]", "1: END"), bodyLine(1), "indirect index"},
	{"indirect offset above the limit", addrBody("0: MOV TEMP[0], CONST[ADDR[0].x+4096]", "1: END"), bodyLine(1), "above 4095"},
	{"indirect constant without a declaration", "VERT\nDCL TEMP[0]\nDCL ADDR[0]\n0: MOV TEMP[0], CONST[ADDR[0].x]\n1: END", 4,
		"CONST is not declared"},
	{"swizzle of two letters", inBody("0: MOV TEMP[0], IN[0].xy", "1: END"), bodyLine(0), "has 2 letters, want 1 or 4"},
	{"swizzle of three letters", inBody("0: MOV TEMP[0], IN[0].xyz", "1: END"), bodyLine(0), "has 3 letters, want 1 or 4"},
	{"swizzle letter q", inBody("0: MOV TEMP[0], IN[0].xyzq", "1: END"), bodyLine(0), "not x, y, z or w"},
	{"swizzle with color letters", inBody("0: MOV TEMP[0], IN[0].rgba", "1: END"), bodyLine(0), "not x, y, z or w"},
	{"absolute value without a closing bar", inBody("0: MOV TEMP[0], |IN[0]", "1: END"), bodyLine(0), "missing closing |"},
	{"closing bar without an opening bar", inBody("0: MOV TEMP[0], IN[0]|", "1: END"), bodyLine(0), `unexpected "|" after the register`},
	{"double negation", inBody("0: MOV TEMP[0], --IN[0]", "1: END"), bodyLine(0), "needs a file name"},
	{"sign without a register", inBody("0: MOV TEMP[0], -", "1: END"), bodyLine(0), "needs a file name"},
	{"source index above the limit", inBody("0: MOV TEMP[0], IN[4096]", "1: END"), bodyLine(0), "above 4095"},
	{"negative source index", inBody("0: MOV TEMP[0], IN[-1]", "1: END"), bodyLine(0), "is not a number"},
	{"source without a closing bracket", inBody("0: MOV TEMP[0], IN[0", "1: END"), bodyLine(0), "missing ]"},
	{"destination without an index", inBody("0: MOV TEMP, IN[0]", "1: END"), bodyLine(0), "needs an index in brackets"},
	{"text after a source", inBody("0: MOV TEMP[0], IN[0]x", "1: END"), bodyLine(0), `unexpected "x" after the register`},
	{"space in a register", inBody("0: MOV TEMP[0], IN [0]", "1: END"), bodyLine(0), "needs an index in brackets"},
	{"unknown register file", inBody("0: MOV TEMP[0], FOO[0]", "1: END"), bodyLine(0), `unknown register file "FOO"`},
	{"undeclared temporary", inBody("0: MOV TEMP[9], IN[0]", "1: END"), bodyLine(0), "TEMP[9] is not declared"},
	{"undeclared input", inBody("0: MOV TEMP[0], IN[9]", "1: END"), bodyLine(0), "IN[9] is not declared"},
	{"undeclared constant", inBody("0: MOV TEMP[0], CONST[0][9]", "1: END"), bodyLine(0), "CONST[9] is not declared"},
	{"undeclared immediate", inBody("0: MOV TEMP[0], IMM[2].x", "1: END"), bodyLine(0), "IMM[2] is not declared"},
	{"undeclared system value", inBody("0: MOV TEMP[0], SV[2].x", "1: END"), bodyLine(0), "SV[2] is not declared"},
	{"first index of CONST not 0", inBody("0: MOV TEMP[0], CONST[1][0]", "1: END"), bodyLine(0), "first index of CONST must be 0"},
	{"two indexes on an input", inBody("0: MOV TEMP[0], IN[0][0]", "1: END"), bodyLine(0), "only CONST takes two indexes"},
	{"use before declaration", "VERT\nDCL IN[0]\n0: MOV TEMP[0], IN[0]\nDCL TEMP[0]\n1: END", 3, "TEMP[0] is not declared"},

	// DCL lines.
	{"DCL without a register", "VERT\nDCL\n0: END", 2, "DCL needs a register"},
	{"DCL unknown file", "VERT\nDCL FOO[0]\n0: END", 2, `unknown register file "FOO"`},
	{"DCL of IMM", "VERT\nDCL IMM[0]\n0: END", 2, "IMM is declared by an IMM line"},
	{"DCL index above the limit", "VERT\nDCL TEMP[4096]\n0: END", 2, "above 4095"},
	{"DCL index not a number", "VERT\nDCL IN[x]\n0: END", 2, "is not a number"},
	{"DCL reversed range", "VERT\nDCL IN[2..1]\n0: END", 2, "range 2..1 is empty"},
	{"DCL without brackets", "VERT\nDCL IN\n0: END", 2, "needs an index in brackets"},
	{"DCL without a closing bracket", "VERT\nDCL IN[0\n0: END", 2, "missing ]"},
	{"DCL two indexes on an input", "VERT\nDCL IN[0][0]\n0: END", 2, "only CONST takes two indexes"},
	{"DCL first index of CONST not 0", "VERT\nDCL CONST[1][0..3]\n0: END", 2, "first index of CONST must be 0"},
	{"DCL mask out of order", "VERT\nDCL IN[0].yx\n0: END", 2, "not in xyzw order"},
	{"DCL empty mask", "VERT\nDCL IN[0].\n0: END", 2, "empty write mask"},
	{"DCL unknown semantic", "VERT\nDCL IN[0], FOO\n0: END", 2, "unknown semantic or interpolation"},
	{"DCL unknown indexed semantic", "VERT\nDCL IN[0], FOO[1]\n0: END", 2, "unknown semantic or interpolation"},
	{"DCL semantic index not a number", "VERT\nDCL IN[0], GENERIC[x]\n0: END", 2, "is not a number"},
	{"DCL text after a semantic", "VERT\nDCL IN[0], GENERIC[0]x\n0: END", 2, `unexpected "x"`},
	{"DCL two semantics", "VERT\nDCL OUT[0], POSITION, FOG\n0: END", 2, "duplicate semantic"},
	{"DCL two interpolations", "VERT\nDCL IN[0], CONSTANT, LINEAR\n0: END", 2, "duplicate interpolation"},
	{"DCL two LOCAL parts", "VERT\nDCL TEMP[0], LOCAL, LOCAL\n0: END", 2, "duplicate LOCAL"},
	{"DCL two CENTROID parts", "FRAG\nDCL IN[0], GENERIC[0], PERSPECTIVE, CENTROID, CENTROID\n0: END", 2, "duplicate CENTROID"},
	{"DCL CENTROID of an output", "FRAG\nDCL OUT[0], COLOR, CENTROID\n0: END", 2, "CENTROID is only for an input"},
	{"DCL two ARRAY parts", "VERT\nDCL TEMP[0], ARRAY(2), ARRAY(3)\n0: END", 2, "duplicate ARRAY"},
	{"DCL ARRAY not a number", "VERT\nDCL TEMP[0], ARRAY(x)\n0: END", 2, "is not a number"},
	{"DCL ARRAY without a closing parenthesis", "VERT\nDCL TEMP[0], ARRAY(2\n0: END", 2, "ARRAY needs a closing )"},
	{"DCL overlapping registers", "VERT\nDCL TEMP[0..3]\nDCL TEMP[2]\n0: END", 3, "overlaps"},
	{"DCL overlapping ranges", "VERT\nDCL IN[0..3]\nDCL IN[3..5]\n0: END", 3, "overlaps"},
	{"DCL empty operand", "VERT\nDCL IN[0],, POSITION\n0: END", 2, "empty operand"},
	{"DCL trailing comma", "VERT\nDCL IN[0], \n0: END", 2, "empty operand"},
	{"DCL SAMP with a part", "VERT\nDCL SAMP[0], 2D\n0: END", 2, "SAMP takes no parts"},
	{"DCL SVIEW without parts", "VERT\nDCL SVIEW[0]\n0: END", 2, "SVIEW needs a target and a return type"},
	{"DCL SVIEW without a return type", "VERT\nDCL SVIEW[0], 2D\n0: END", 2, "SVIEW needs a target and a return type"},
	{"DCL SVIEW with four return types", "VERT\nDCL SVIEW[0], 2D, FLOAT, FLOAT, FLOAT, FLOAT\n0: END", 2,
		"SVIEW needs a target and a return type"},
	{"DCL SVIEW unknown target", "VERT\nDCL SVIEW[0], 4D, FLOAT\n0: END", 2, `unknown texture target "4D"`},
	{"DCL SVIEW unknown return type", "VERT\nDCL SVIEW[0], 2D, HALF\n0: END", 2, `unknown return type "HALF"`},
	{"DCL SVIEW return type first", "VERT\nDCL SVIEW[0], FLOAT, 2D\n0: END", 2, `unknown texture target "FLOAT"`},

	// Texture instructions. texBody declares SAMP[0] and SVIEW[0] before the instruction on line 7.
	{"TEX with three operands", texBody("0: TEX OUT[0], IN[0], SAMP[0]"), 7, "TEX needs 4 operands, got 3"},
	{"TXB with five operands", texBody("0: TXB OUT[0], IN[0], SAMP[0], 2D, 2D"), 7, "TXB needs 4 operands, got 5"},
	{"TEX with an input as the sampler", texBody("0: TEX OUT[0], IN[0], IN[0], 2D"), 7, "TEX needs a SAMP register, not IN"},
	{"TEX of an undeclared sampler", texBody("0: TEX OUT[0], IN[0], SAMP[1], 2D"), 7, "SAMP[1] is not declared"},
	{"TEX sampler with a swizzle", texBody("0: TEX OUT[0], IN[0], SAMP[0].x, 2D"), 7, `unexpected ".x" after the register`},
	{"TEX negated sampler", texBody("0: TEX OUT[0], IN[0], -SAMP[0], 2D"), 7, "needs a file name"},
	{"TEX unknown target", texBody("0: TEX OUT[0], IN[0], SAMP[0], 4D"), 7, `unknown texture target "4D"`},
	{"TEX coordinate from a sampler", texBody("0: TEX OUT[0], SAMP[0], SAMP[0], 2D"), 7, "SAMP is not a source file"},
	{"TEX into an input", texBody("0: TEX IN[0], IN[0], SAMP[0], 2D"), 7, "destination IN must be OUT, TEMP, or ADDR"},
	{"TXL stays unknown", texBody("0: TXL OUT[0], IN[0], SAMP[0], 2D"), 7, `unknown opcode "TXL"`},
	{"TXP stays unknown", texBody("0: TXP OUT[0], IN[0], SAMP[0], 2D"), 7, `unknown opcode "TXP"`},

	// IMM lines.
	{"IMM gap", "VERT\nIMM[1] FLT32 {1, 0, 0, 0}\n0: END", 2, "immediate 1, want 0"},
	{"IMM unknown type", "VERT\nIMM[0] FLT64 {1, 0, 0, 0}\n0: END", 2, `unknown immediate type "FLT64"`},
	{"IMM three values", "VERT\nIMM[0] FLT32 {1, 0, 0}\n0: END", 2, "four values, got 3"},
	{"IMM five values", "VERT\nIMM[0] FLT32 {1, 0, 0, 0, 0}\n0: END", 2, "four values, got 5"},
	{"IMM without braces", "VERT\nIMM[0] FLT32 1, 0, 0, 0\n0: END", 2, "need braces"},
	{"IMM empty value", "VERT\nIMM[0] FLT32 {1, , 0, 0}\n0: END", 2, "empty immediate value"},
	{"IMM nan", "VERT\nIMM[0] FLT32 {nan, 0, 0, 0}\n0: END", 2, "is not a decimal number"},
	{"IMM inf", "VERT\nIMM[0] FLT32 {inf, 0, 0, 0}\n0: END", 2, "is not a decimal number"},
	{"IMM float overflow", "VERT\nIMM[0] FLT32 {1e39, 0, 0, 0}\n0: END", 2, "is not a valid 32-bit float"},
	{"IMM hex pattern too long", "VERT\nIMM[0] FLT32 {0x123456789, 0, 0, 0}\n0: END", 2, "is not a 32-bit unsigned number"},
	{"IMM hex pattern empty", "VERT\nIMM[0] FLT32 {0x, 0, 0, 0}\n0: END", 2, "is not a 32-bit unsigned number"},
	{"UINT32 negative", "VERT\nIMM[0] UINT32 {-1, 0, 0, 0}\n0: END", 2, "is not a 32-bit unsigned number"},
	{"UINT32 too large", "VERT\nIMM[0] UINT32 {4294967296, 0, 0, 0}\n0: END", 2, "is not a 32-bit unsigned number"},
	{"INT32 too large", "VERT\nIMM[0] INT32 {2147483648, 0, 0, 0}\n0: END", 2, "is not a 32-bit signed number"},
	{"INT32 hex", "VERT\nIMM[0] INT32 {0x10, 0, 0, 0}\n0: END", 2, "is not a 32-bit signed number"},
	{"IMM index above the limit", "VERT\nIMM[4096] FLT32 {1, 0, 0, 0}\n0: END", 2, "above 4095"},

	// PROPERTY lines.
	{"PROPERTY with one word", "VERT\nPROPERTY FOO\n0: END", 2, "needs a name and a value"},
	{"PROPERTY lower case name", "VERT\nPROPERTY foo 1\n0: END", 2, `property name "foo"`},
	{"PROPERTY name with a dash", "VERT\nPROPERTY A-B 1\n0: END", 2, `property name "A-B"`},
	{"PROPERTY negative value", "VERT\nPROPERTY FOO -1\n0: END", 2, `property value "-1"`},
	{"PROPERTY unknown word", "VERT\nPROPERTY FOO FLAT\n0: END", 2, `property value "FLAT"`},
	{"PROPERTY given twice", "VERT\nPROPERTY FOO 1\nPROPERTY FOO 2\n0: END", 3, "given twice"},
}

// TestParseKill reads KILL_IF in a fragment shader. It has one source and no destination.
func TestParseKill(t *testing.T) {
	s, err := Parse("FRAG\nDCL IN[0], GENERIC[0], PERSPECTIVE\nDCL OUT[0], COLOR\n0: KILL_IF -IN[0].wwww\n1: END")
	if err != nil {
		t.Fatal(err)
	}
	want := Inst{Op: "KILL_IF", Src: []Operand{{File: FileIn, Index: 0, Swizzle: [4]uint8{3, 3, 3, 3}, Neg: true}}}
	if len(s.Code) != 2 || !reflect.DeepEqual(s.Code[0], want) {
		t.Fatalf("got %#v, want %#v and END", s.Code, want)
	}
}

func TestParseErrors(t *testing.T) {
	if len(errorCases) < 60 {
		t.Fatalf("%d error cases, want at least 60", len(errorCases))
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.text)
			wantError(t, err, tc.line, tc.want)
		})
	}
}

// TestParseErrorLineCut verifies that an error shows only the first 80 bytes of its line.
func TestParseErrorLineCut(t *testing.T) {
	const tail = "TAILMARK"
	long := "0: TXL " + strings.Repeat("IN[0], ", 20) + tail
	_, err := Parse(inBody(long, "1: END"))
	wantError(t, err, bodyLine(0), `unknown opcode "TXL"`)
	if want := fmt.Sprintf("%q", long[:80]); !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not show %s", err, want)
	}
	if strings.Contains(err.Error(), tail) {
		t.Errorf("error %q shows the bytes after 80", err)
	}
}

// instructionsText returns a shader with n instructions, END included.
func instructionsText(n int) string {
	lines := []string{"VERT", "DCL IN[0]", "DCL TEMP[0]"}
	for i := 0; i < n-1; i++ {
		lines = append(lines, fmt.Sprintf("%d: MOV TEMP[0], IN[0]", i))
	}
	lines = append(lines, fmt.Sprintf("%d: END", n-1))
	return strings.Join(lines, "\n")
}

// countedText returns a shader with n lines of one kind, from line 2 on.
func countedText(n int, line func(i int) string) string {
	lines := []string{"VERT"}
	for i := 0; i < n; i++ {
		lines = append(lines, line(i))
	}
	lines = append(lines, "0: END")
	return strings.Join(lines, "\n")
}

func TestParseLimits(t *testing.T) {
	t.Run("instructions", func(t *testing.T) {
		s, err := Parse(instructionsText(512))
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Code) != 512 || s.Code[511].Op != "END" {
			t.Fatalf("%d instructions, want 512 ending with END", len(s.Code))
		}
		// The END line is line 516: three lines of declarations, then 513 instructions.
		_, err = Parse(instructionsText(513))
		wantError(t, err, 516, "more than 512 instructions")
	})
	t.Run("declarations", func(t *testing.T) {
		text := countedText(256, func(i int) string { return fmt.Sprintf("DCL IN[%d]", i) })
		if _, err := Parse(text); err != nil {
			t.Fatal(err)
		}
		text = countedText(257, func(i int) string { return fmt.Sprintf("DCL IN[%d]", i) })
		_, err := Parse(text)
		wantError(t, err, 258, "more than 256 declarations")
	})
	t.Run("immediates", func(t *testing.T) {
		text := countedText(256, func(i int) string { return fmt.Sprintf("IMM[%d] UINT32 {0, 0, 0, 0}", i) })
		if _, err := Parse(text); err != nil {
			t.Fatal(err)
		}
		text = countedText(257, func(i int) string { return fmt.Sprintf("IMM[%d] UINT32 {0, 0, 0, 0}", i) })
		_, err := Parse(text)
		wantError(t, err, 258, "more than 256 immediates")
	})
	t.Run("properties", func(t *testing.T) {
		text := countedText(64, func(i int) string { return fmt.Sprintf("PROPERTY P%d 0", i) })
		if _, err := Parse(text); err != nil {
			t.Fatal(err)
		}
		text = countedText(65, func(i int) string { return fmt.Sprintf("PROPERTY P%d 0", i) })
		_, err := Parse(text)
		wantError(t, err, 66, "more than 64 properties")
	})
	t.Run("property name", func(t *testing.T) {
		if _, err := Parse("VERT\nPROPERTY " + strings.Repeat("P", 64) + " 0\n0: END"); err != nil {
			t.Fatal(err)
		}
		_, err := Parse("VERT\nPROPERTY " + strings.Repeat("P", 65) + " 0\n0: END")
		wantError(t, err, 2, "property name has 65 bytes, the limit is 64")
	})
	t.Run("register index", func(t *testing.T) {
		if _, err := Parse("VERT\nDCL TEMP[4095]\n0: END"); err != nil {
			t.Fatal(err)
		}
		_, err := Parse("VERT\nDCL TEMP[4096]\n0: END")
		wantError(t, err, 2, "above 4095")
	})
	t.Run("text size", func(t *testing.T) {
		base := "VERT\nDCL IN[0]\nDCL OUT[0], POSITION\n0: MOV OUT[0], IN[0]\n1: END"
		text := base + strings.Repeat("\n", 1<<20-len(base))
		if len(text) != 1<<20 {
			t.Fatalf("text has %d bytes", len(text))
		}
		s, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Code) != 2 {
			t.Fatalf("%d instructions, want 2", len(s.Code))
		}
		_, err = Parse(text + "\n")
		wantError(t, err, 1, "above 1 MiB")
	})
	t.Run("line size", func(t *testing.T) {
		line := "DCL IN[0]" + strings.Repeat(" ", 1024-len("DCL IN[0]"))
		if _, err := Parse("VERT\n" + line + "\n0: END"); err != nil {
			t.Fatal(err)
		}
		_, err := Parse("VERT\n" + line + " \n0: END")
		wantError(t, err, 2, "line of 1025 bytes is above 1024")
	})
}

// verifyShader fails when s breaks an invariant that every accepted shader keeps.
func verifyShader(t *testing.T, s *Shader) {
	t.Helper()
	n := len(s.Code)
	if n == 0 || n > maxInsts || s.Code[n-1].Op != "END" {
		t.Fatalf("%d instructions, not ending with END", n)
	}
	if len(s.Decls) > maxDecls || len(s.Imms) > maxImms || len(s.Properties) > maxProps {
		t.Fatalf("%d decls, %d imms, %d properties", len(s.Decls), len(s.Imms), len(s.Properties))
	}
	for _, d := range s.Decls {
		if d.First < 0 || d.First > d.Last || d.Last > maxIndex {
			t.Fatalf("declaration %+v is out of range", d)
		}
	}
	var open blocks
	for i, in := range s.Code {
		if (in.Op == "END") != (i == n-1) {
			t.Fatalf("END at instruction %d of %d", i, n)
		}
		if err := open.step(i, in.Op); err != nil {
			t.Fatalf("instruction %d: %v", i, err)
		}
		if in.Op == "END" {
			continue
		}
		if want, ok := opSources[in.Op]; !ok || len(in.Src) != want {
			t.Fatalf("instruction %d: %s with %d sources", i, in.Op, len(in.Src))
		}
		if err := validateInst(in, s.Vertex); err != nil {
			t.Fatalf("instruction %d: %v", i, err)
		}
		switch {
		case noDestination[in.Op]:
			if in.Dst != (Dst{}) {
				t.Fatalf("instruction %d: %s has the destination %+v", i, in.Op, in.Dst)
			}
		case in.Dst.Mask == 0 || (in.Dst.File != FileOut && in.Dst.File != FileTemp && in.Dst.File != FileAddr):
			t.Fatalf("instruction %d: destination %+v", i, in.Dst)
		default:
			verifyDeclared(t, s, in.Dst.File, in.Dst.Index)
		}
		if textureOps[in.Op] {
			verifyDeclared(t, s, FileSamp, in.Unit)
			if !textureTargets[in.Target] {
				t.Fatalf("instruction %d: texture target %q", i, in.Target)
			}
		}
		for _, o := range in.Src {
			if o.Indirect {
				// The index is ADDR[AddrIndex] plus the offset in Index, so only the ADDR register and a
				// CONST range must be declared.
				verifyDeclared(t, s, FileAddr, o.AddrIndex)
				if o.File != FileConst || o.AddrComp > 3 || o.Index < -maxIndex || o.Index > maxIndex ||
					!slices.ContainsFunc(s.Decls, func(d Decl) bool { return d.File == FileConst }) {
					t.Fatalf("instruction %d: indirect operand %+v", i, o)
				}
			} else {
				verifyDeclared(t, s, o.File, o.Index)
			}
			for _, c := range o.Swizzle {
				if c > 3 {
					t.Fatalf("instruction %d: swizzle component %d", i, c)
				}
			}
		}
	}
}

// verifyDeclared fails unless the register of file and index is declared.
func verifyDeclared(t *testing.T, s *Shader, file File, index int) {
	t.Helper()
	if index < 0 || index > maxIndex {
		t.Fatalf("%s[%d] is out of range", file, index)
	}
	if file == FileImm {
		if index >= len(s.Imms) {
			t.Fatalf("IMM[%d] is not declared", index)
		}
		return
	}
	for _, d := range s.Decls {
		if d.File == file && d.First <= index && index <= d.Last {
			return
		}
	}
	t.Fatalf("%s[%d] is not declared", file, index)
}

// sameShader compares two shaders. Immediates compare by bit pattern, so NaN values equal themselves.
func sameShader(a, b *Shader) bool {
	if a.Vertex != b.Vertex || !reflect.DeepEqual(a.Properties, b.Properties) ||
		!reflect.DeepEqual(a.Decls, b.Decls) || !reflect.DeepEqual(a.Code, b.Code) ||
		len(a.Imms) != len(b.Imms) {
		return false
	}
	for i := range a.Imms {
		for j := range a.Imms[i] {
			if math.Float32bits(a.Imms[i][j]) != math.Float32bits(b.Imms[i][j]) {
				return false
			}
		}
	}
	return true
}

func FuzzParse(f *testing.F) {
	for _, name := range shaderFiles {
		data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "shaders", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(data))
	}
	for _, c := range errorCases {
		f.Add(c.text)
	}
	for _, r := range instRows {
		f.Add(instProgram(r.op))
	}
	for _, r := range declRows {
		f.Add(declProgram(r.line))
	}
	for _, r := range immRows {
		f.Add(declProgram(r.line))
	}
	for _, r := range propRows {
		f.Add(declProgram(r.line))
	}
	f.Add(flowFragment)
	f.Add(nestedBlocks(true, maxDepth))
	f.Fuzz(func(t *testing.T, text string) {
		s, err := Parse(text)
		if err != nil {
			return
		}
		verifyShader(t, s)
		again, err := Parse(text)
		if err != nil {
			t.Fatalf("second parse failed: %v", err)
		}
		if !sameShader(s, again) {
			t.Fatal("second parse gives another shader")
		}
	})
}
