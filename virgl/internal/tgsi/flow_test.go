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
	"reflect"
	"strings"
	"testing"
)

// flowFragment is a fragment shader with a branch, an ELSE, and a loop that ends with BRK inside a
// branch. Mesa writes the labels after UIF, ELSE, BGNLOOP, and ENDLOOP.
const flowFragment = `FRAG
DCL IN[0], GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL TEMP[0..1]
IMM[0] UINT32 {0, 1, 0, 0}
  0: UIF TEMP[0].xxxx :2
  1:   MOV TEMP[1], IN[0]
  2: ELSE :4
  3:   MOV TEMP[1], IMM[0]
  4: ENDIF
  5: BGNLOOP :0
  6:   UIF IN[0].yyyy :8
  7:     BRK
  8:   ENDIF
  9:   UADD TEMP[0].x, TEMP[0].xxxx, IMM[0].yyyy
 10: ENDLOOP :0
 11: MOV OUT[0], TEMP[1]
 12: END
`

// TestParseFlow reads the blocks of flowFragment. UIF has one source and no destination. ELSE,
// ENDIF, BGNLOOP, BRK, and ENDLOOP have no operands. The labels leave no trace.
func TestParseFlow(t *testing.T) {
	s := parseText(t, flowFragment)
	var ops []string
	for _, in := range s.Code {
		ops = append(ops, in.Op)
	}
	want := []string{"UIF", "MOV", "ELSE", "MOV", "ENDIF", "BGNLOOP", "UIF", "BRK", "ENDIF", "UADD", "ENDLOOP", "MOV", "END"}
	if !reflect.DeepEqual(ops, want) {
		t.Fatalf("opcodes %v, want %v", ops, want)
	}
	uif := Inst{Op: "UIF", Src: []Operand{{File: FileTemp, Index: 0, Swizzle: [4]uint8{0, 0, 0, 0}}}}
	if !reflect.DeepEqual(s.Code[0], uif) {
		t.Errorf("UIF is %#v, want %#v", s.Code[0], uif)
	}
	for _, i := range []int{2, 4, 5, 7, 8, 10} {
		if in := s.Code[i]; len(in.Src) != 0 || in.Dst != (Dst{}) || in.Sat {
			t.Errorf("instruction %d %s has operands: %#v", i, in.Op, in)
		}
	}
}

// nestedBlocks returns a shader of the stage with depth nested blocks. Odd levels are loops that end
// with BRK, and even levels are branches with an ELSE.
func nestedBlocks(vertex bool, depth int) string {
	var lines []string
	if vertex {
		lines = []string{"VERT", "DCL IN[0]", "DCL OUT[0], POSITION", "DCL TEMP[0]"}
	} else {
		lines = []string{"FRAG", "DCL IN[0], GENERIC[0], PERSPECTIVE", "DCL OUT[0], COLOR", "DCL TEMP[0]"}
	}
	var insts []string
	for d := 0; d < depth; d++ {
		if d%2 == 0 {
			insts = append(insts, "UIF TEMP[0].xxxx :0")
		} else {
			insts = append(insts, "BGNLOOP :0")
		}
	}
	insts = append(insts, "MOV TEMP[0], IN[0]")
	for d := depth - 1; d >= 0; d-- {
		if d%2 == 0 {
			insts = append(insts, "ELSE :0", "MOV TEMP[0], IN[0].yyyy", "ENDIF")
		} else {
			insts = append(insts, "BRK", "ENDLOOP :0")
		}
	}
	insts = append(insts, "MOV OUT[0], TEMP[0]")
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// TestParseFlowDepth accepts 32 nested blocks and refuses 33. The writer gives text that naga
// accepts for 32 nested blocks in both stages.
func TestParseFlowDepth(t *testing.T) {
	fs := parseText(t, nestedBlocks(false, maxDepth))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	vs := parseText(t, nestedBlocks(true, maxDepth))
	vtext, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, vtext)

	_, err = Parse(nestedBlocks(false, maxDepth+1))
	// The 33rd block opens on the line after the 4 lines of the header and the 32 lines of the
	// outer blocks.
	wantError(t, err, 4+maxDepth+1, "nesting depth 33 is above 32")
}

// TestFlowText verifies the WGSL text of the blocks of flowFragment. UIF reads the 32 bits of x. Each
// iteration of a loop ends the loop when the counter of the invocation is at maxLoopIterations, and
// then adds 1 to the counter.
func TestFlowText(t *testing.T) {
	text, err := fragmentPipeline(partnerVertex(t), parseText(t, flowFragment))
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	want := strings.Join([]string{
		"  if ((t0.xxxx).x != 0u) {",
		"    r = (bitcast<vec4<u32>>(in0.xyzw));",
		"    t1 = r;",
		"  } else {",
		"    r = (imm0.xyzw);",
		"    t1 = r;",
		"  }",
		"  loop {",
		"    if (lc >= 65536u) { break; }",
		"    lc += 1u;",
		"    if ((bitcast<vec4<u32>>(in0.yyyy)).x != 0u) {",
		"      break;",
		"    }",
		"    r = (t0.xxxx) + (imm0.yyyy);",
		"    t0 = select(t0, r, vec4<bool>(true, false, false, false));",
		"  }",
		"  r = (t1.xyzw);",
		"  o0 = r;",
	}, "\n")
	if !strings.Contains(text, want) {
		t.Errorf("text does not hold the blocks\n%s\nwant\n%s", text, want)
	}
	requireLine(t, text, "  var lc = 0u;")
}

// TestFlowContinue verifies the text of CONT. It is a continue of the inner loop. The loop counts an
// iteration at its start, before the CONT, so a CONT cannot leave the budget.
func TestFlowContinue(t *testing.T) {
	fs := parseText(t, strings.Join([]string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL TEMP[0]",
		"0: BGNLOOP :0",
		"1:   UIF IN[0].xxxx :3",
		"2:     CONT",
		"3:   ENDIF",
		"4:   BRK",
		"5: ENDLOOP :0",
		"6: MOV OUT[0], TEMP[0]",
		"7: END",
	}, "\n"))
	if in := fs.Code[2]; in.Op != "CONT" || len(in.Src) != 0 || in.Dst != (Dst{}) || in.Sat {
		t.Errorf("instruction 2 is %#v, want CONT without operands", in)
	}
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	want := strings.Join([]string{
		"  loop {",
		"    if (lc >= 65536u) { break; }",
		"    lc += 1u;",
		"    if ((bitcast<vec4<u32>>(in0.xxxx)).x != 0u) {",
		"      continue;",
		"    }",
		"    break;",
		"  }",
	}, "\n")
	if !strings.Contains(text, want) {
		t.Errorf("text does not hold the loop\n%s\nwant\n%s", text, want)
	}
}

// TestFlowLoopBudget verifies that all loops of a shader share one iteration counter. The shader
// declares the counter with the value 0, and no BGNLOOP sets it again. So one invocation runs at most
// maxLoopIterations iterations of all its loops together. A shader without a loop declares no counter.
func TestFlowLoopBudget(t *testing.T) {
	fs := parseText(t, strings.Join([]string{
		"FRAG",
		"DCL OUT[0], COLOR",
		"DCL TEMP[0]",
		"0: BGNLOOP :0",
		"1:   BGNLOOP :0",
		"2:     BRK",
		"3:   ENDLOOP :0",
		"4:   BRK",
		"5: ENDLOOP :0",
		"6: BGNLOOP :0",
		"7:   BRK",
		"8: ENDLOOP :0",
		"9: MOV OUT[0], TEMP[0]",
		"10: END",
	}, "\n"))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  var lc = 0u;")
	if n := strings.Count(text, "lc = 0u;"); n != 1 {
		t.Errorf("the counter is set to 0 %d times, want 1 for the declaration\n%s", n, text)
	}
	if n := strings.Count(text, "if (lc >= 65536u) { break; }\n"); n != 3 {
		t.Errorf("%d loops read the counter, want 3\n%s", n, text)
	}
	if n := strings.Count(text, "lc += 1u;\n"); n != 3 {
		t.Errorf("%d loops count an iteration, want 3\n%s", n, text)
	}
	requireLine(t, text, "      if (lc >= 65536u) { break; }")

	plain, err := fragmentPipeline(partnerVertex(t), parseText(t, flowTexture("TEX TEMP[0], IN[0], SAMP[0], 2D", false)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "var lc") || strings.Contains(plain, "(lc >=") {
		t.Errorf("a shader without a loop declares a counter\n%s", plain)
	}
}

// TestFlowRound verifies that a shader with a loop rounds with the functions of roundText, also outside the
// loop. A shader without a loop uses the functions of WGSL. The module holds roundText only when it needs it.
func TestFlowRound(t *testing.T) {
	ops := []struct{ op, plain, loop string }{
		{"FLR", "  f = floor((bitcast<vec4<f32>>(t0.xyzw)));", "  f = floor_bits(bitcast<vec4<f32>>(t0.xyzw));"},
		{"FRC", "  f = fract((bitcast<vec4<f32>>(t0.xyzw)));", "  f = fract_bits(bitcast<vec4<f32>>(t0.xyzw));"},
		{"TRUNC", "  f = trunc((bitcast<vec4<f32>>(t0.xyzw)));", "  f = trunc_bits(bitcast<vec4<f32>>(t0.xyzw));"},
		{"CEIL", "  f = ceil((bitcast<vec4<f32>>(t0.xyzw)));", "  f = ceil_bits(bitcast<vec4<f32>>(t0.xyzw));"},
		{"ROUND", "  f = round((bitcast<vec4<f32>>(t0.xyzw)));", "  f = round_bits(bitcast<vec4<f32>>(t0.xyzw));"},
		{"F2I", "  r = bitcast<vec4<u32>>(vec4<i32>((bitcast<vec4<f32>>(t0.xyzw))));",
			"  r = bitcast<vec4<u32>>(vec4<i32>(trunc_bits(bitcast<vec4<f32>>(t0.xyzw))));"},
		{"SQRT", "  f = vec4<f32>(sqrt((bitcast<vec4<f32>>(t0.xyzw)).x));", "  f = vec4<f32>(sqrt((bitcast<vec4<f32>>(t0.xyzw)).x));"},
	}
	for _, c := range ops {
		for _, loop := range []bool{false, true} {
			for _, vertex := range []bool{false, true} {
				insts, want := []string{"MOV TEMP[0], IMM[0]", c.op + " TEMP[0], TEMP[0]"}, c.plain
				if loop {
					want = c.loop
					insts = append([]string{"BGNLOOP :0", "BRK", "ENDLOOP :0"}, insts...)
				}
				text := roundProgram(t, vertex, insts)
				requireWGSL(t, text)
				requireLine(t, text, want)
				if got, want := strings.Contains(text, roundText), loop && c.op != "SQRT"; got != want {
					t.Errorf("%s, loop %t, vertex %t: the text holds roundText: %t, want %t", c.op, loop, vertex, got, want)
				}
			}
		}
	}
}

// TestFlowRoundForced verifies the option ForceRoundBits. Without a loop, ROUND calls round_bits, and the
// module holds trunc_bits and round_bits only. Each other rounding opcode keeps the function of WGSL and adds
// no helper. With a loop, the text equals the text without the option. The zero options give the text of
// VertexWGSL and FragmentWGSL.
func TestFlowRoundForced(t *testing.T) {
	force := WGSLOptions{ForceRoundBits: true}
	loopInsts := []string{"BGNLOOP :0", "BRK", "ENDLOOP :0"}
	for _, vertex := range []bool{false, true} {
		for _, op := range []string{"FLR", "FRC", "TRUNC", "CEIL", "ROUND", "F2I", "SQRT"} {
			insts := []string{"MOV TEMP[0], IMM[0]", op + " TEMP[0], TEMP[0]"}
			plain := roundProgram(t, vertex, insts)
			forced := roundProgramOptions(t, vertex, insts, force)
			requireWGSL(t, forced)
			if op != "ROUND" {
				if forced != plain {
					t.Errorf("%s, vertex %t: the option changes the text\n%s", op, vertex, forced)
				}
			} else {
				requireLine(t, forced, "  f = round_bits(bitcast<vec4<f32>>(t0.xyzw));")
				if strings.Contains(forced, "round(") {
					t.Errorf("ROUND, vertex %t: the text calls round of WGSL\n%s", vertex, forced)
				}
				if !strings.Contains(forced, truncBitsText+roundBitsText) || strings.Contains(forced, "floor_bits") {
					t.Errorf("ROUND, vertex %t: want trunc_bits and round_bits only\n%s", vertex, forced)
				}
			}
			looped := append(append([]string{}, loopInsts...), insts...)
			if a, b := roundProgram(t, vertex, looped), roundProgramOptions(t, vertex, looped, force); a != b {
				t.Errorf("%s, vertex %t: the option changes the text of a shader with a loop\n%s", op, vertex, b)
			}
		}
		// A shader without ROUND gets no helper, and two ROUND get the helpers once.
		none := roundProgramOptions(t, vertex, []string{"MOV TEMP[0], IMM[0]"}, force)
		if strings.Contains(none, "_bits") {
			t.Errorf("vertex %t: a shader without ROUND holds a helper\n%s", vertex, none)
		}
		two := roundProgramOptions(t, vertex, []string{"ROUND TEMP[0], IMM[0]", "ROUND TEMP[0], TEMP[0]"}, force)
		requireWGSL(t, two)
		if n := strings.Count(two, "fn round_bits("); n != 1 {
			t.Errorf("vertex %t: round_bits is defined %d times, want 1\n%s", vertex, n, two)
		}
		if n := strings.Count(two, "round_bits(") - 1; n != 2 {
			t.Errorf("vertex %t: round_bits is called %d times, want 2\n%s", vertex, n, two)
		}
	}
	if roundText != truncBitsText+floorBitsText+roundBitsText {
		t.Error("roundText is not the three parts in order")
	}
}

// roundProgram returns the WGSL text of a shader of the stage that runs insts and writes TEMP[0].
func roundProgram(t *testing.T, vertex bool, insts []string) string {
	t.Helper()
	text := roundProgramOptions(t, vertex, insts, WGSLOptions{})
	// The functions without options give the same text.
	s, plain, err := roundShader(t, vertex, insts), "", error(nil)
	if vertex {
		plain, err = VertexWGSL(s, Linkage{})
	} else {
		plain, err = fragmentPipeline(partnerVertex(t), s)
	}
	if err != nil {
		t.Fatal(err)
	}
	if plain != text {
		t.Fatalf("the zero options change the text\n%s\nwant\n%s", text, plain)
	}
	return text
}

// roundShader returns the parsed shader of roundProgram.
func roundShader(t *testing.T, vertex bool, insts []string) *Shader {
	t.Helper()
	insts = append(append([]string{}, insts...), "MOV OUT[0], TEMP[0]")
	lines := []string{"FRAG", "DCL OUT[0], COLOR"}
	if vertex {
		lines = []string{"VERT", "DCL OUT[0], POSITION"}
	}
	lines = append(append(lines, "DCL TEMP[0]", "IMM[0] FLT32 {0.25, 1, 2, 3}"), numbered(insts)...)
	return parseText(t, strings.Join(lines, "\n"))
}

// roundProgramOptions is roundProgram with the options o.
func roundProgramOptions(t *testing.T, vertex bool, insts []string, o WGSLOptions) string {
	t.Helper()
	s := roundShader(t, vertex, insts)
	text, err := "", error(nil)
	if vertex {
		text, err = VertexWGSLWithOptions(s, Linkage{}, nil, o)
	} else {
		var l Linkage
		if l, err = LinkStages(partnerVertex(t), s); err == nil {
			text, err = FragmentWGSLWithOptions(s, l, o)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// flowTexture returns a fragment shader that runs the instruction inst inside a branch, or inside a
// loop when loop is true.
func flowTexture(inst string, loop bool) string {
	open, close := "UIF IN[0].xxxx :2", "ENDIF"
	if loop {
		open, close = "BGNLOOP :0", "ENDLOOP :0"
	}
	insts := []string{open, inst, close, "MOV OUT[0], TEMP[0]"}
	if loop {
		insts = []string{open, inst, "BRK", close, "MOV OUT[0], TEMP[0]"}
	}
	lines := []string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL SAMP[0]",
		"DCL SVIEW[0], 2D, FLOAT",
		"DCL TEMP[0]",
	}
	return strings.Join(append(lines, numbered(insts)...), "\n")
}

// TestFlowSamples verifies that TEX and TXB keep their implicit level inside a branch. Inside a loop,
// both read level 0, because the HLSL compiler refuses an implicit level in a loop whose number of
// iterations differs between pixels.
func TestFlowSamples(t *testing.T) {
	for _, tc := range []struct {
		name string
		inst string
		loop bool
		want string
	}{
		{"TEX in a branch", "TEX TEMP[0], IN[0], SAMP[0], 2D", false, "    f = textureSample(tex0, samp0, (in0.xyzw).xy);"},
		{"TXB in a branch", "TXB TEMP[0], IN[0], SAMP[0], 2D", false,
			"    f = textureSampleBias(tex0, samp0, (in0.xyzw).xy, (in0.xyzw).w);"},
		{"TEX in a loop", "TEX TEMP[0], IN[0], SAMP[0], 2D", true, "    f = textureSampleLevel(tex0, samp0, (in0.xyzw).xy, 0.0);"},
		{"TXB in a loop", "TXB TEMP[0], IN[0], SAMP[0], 2D", true, "    f = textureSampleLevel(tex0, samp0, (in0.xyzw).xy, 0.0);"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := parseText(t, flowTexture(tc.inst, tc.loop))
			text, err := fragmentPipeline(partnerVertex(t), fs)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
			requireLine(t, text, tc.want)
		})
	}
}

// TestFlowSampleAfterLoop verifies that a sample after the end of a loop keeps its implicit level.
func TestFlowSampleAfterLoop(t *testing.T) {
	fs := parseText(t, strings.Join([]string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL SAMP[0]",
		"DCL SVIEW[0], 2D, FLOAT",
		"DCL TEMP[0]",
		"0: BGNLOOP :0",
		"1:   TEX TEMP[0], IN[0], SAMP[0], 2D",
		"2:   BRK",
		"3: ENDLOOP :0",
		"4: TEX OUT[0], IN[0], SAMP[0], 2D",
		"5: END",
	}, "\n"))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "    f = textureSampleLevel(tex0, samp0, (in0.xyzw).xy, 0.0);")
	requireLine(t, text, "  f = textureSample(tex0, samp0, (in0.xyzw).xy);")
}

// TestFlowDerivatives verifies the text of DDX and DDY. DDY is the derivative along the rows of the
// resource. The deriv recording shows that it follows a growing y of the POSITION input.
func TestFlowDerivatives(t *testing.T) {
	fs := parseText(t, opcodeFragment("DDX TEMP[0].xy, IN[1].xyyy"))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  f = dpdx((in1.xyyy));")
	fs = parseText(t, opcodeFragment("DDY_SAT TEMP[0], -TEMP[1].xxxx"))
	text, err = fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  f = dpdy((-(bitcast<vec4<f32>>(t1.xxxx))));")
	requireLine(t, text, "  f = clamp(f, vec4<f32>(0.0), vec4<f32>(1.0));")
}

// TestFlowDerivativeAfterLoop verifies that a DDX after the end of a loop is accepted. Parse and the
// writer refuse a derivative only inside an open loop.
func TestFlowDerivativeAfterLoop(t *testing.T) {
	fs := parseText(t, strings.Join([]string{
		"FRAG",
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL TEMP[0]",
		"0: BGNLOOP :0",
		"1:   BRK",
		"2: ENDLOOP :0",
		"3: DDX TEMP[0], IN[0]",
		"4: MOV OUT[0], TEMP[0]",
		"5: END",
	}, "\n"))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  f = dpdx((in0.xyzw));")
}

// TestFlowVertex verifies that a vertex shader takes branches and loops, and that a sample in a loop
// of a vertex shader reads level 0.
func TestFlowVertex(t *testing.T) {
	vs := parseText(t, strings.Join([]string{
		"VERT",
		"DCL IN[0]",
		"DCL OUT[0], POSITION",
		"DCL SAMP[0]",
		"DCL SVIEW[0], 2D, FLOAT",
		"DCL TEMP[0]",
		"0: BGNLOOP :0",
		"1:   UIF TEMP[0].xxxx :3",
		"2:     BRK",
		"3:   ENDIF",
		"4:   TEX TEMP[0], IN[0], SAMP[0], 2D",
		"5: ENDLOOP :0",
		"6: MOV OUT[0], TEMP[0]",
		"7: END",
	}, "\n"))
	text, err := VertexWGSL(vs, Linkage{})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "    if ((t0.xxxx).x != 0u) {")
	requireLine(t, text, "    f = textureSampleLevel(tex0, samp0, (in0.xyzw).xy, 0.0);")
}

// TestFlowWriterRefusals gives the writer shaders that Parse refuses. The writer returns an error with
// the tgsi prefix for each one and does not panic.
func TestFlowWriterRefusals(t *testing.T) {
	color := []Decl{{File: FileOut, First: 0, Last: 0, Semantic: "COLOR"}, {File: FileTemp, First: 0, Last: 0}}
	uif := Inst{Op: "UIF", Src: []Operand{{File: FileTemp, Swizzle: identity}}}
	ddx := Inst{Op: "DDX", Dst: Dst{File: FileTemp, Mask: fullMask}, Src: []Operand{{File: FileTemp, Swizzle: identity}}}
	ddy := ddx
	ddy.Op = "DDY"
	deep := make([]Inst, 0, maxDepth+2)
	for range maxDepth + 1 {
		deep = append(deep, Inst{Op: "BGNLOOP"})
	}
	for _, tc := range []struct {
		name   string
		vertex bool
		code   []Inst
		want   string
	}{
		{"ELSE without UIF", false, []Inst{{Op: "ELSE"}, {Op: "END"}}, "ELSE has no open UIF"},
		{"ENDLOOP without BGNLOOP", false, []Inst{{Op: "ENDLOOP"}, {Op: "END"}}, "ENDLOOP has no open BGNLOOP"},
		{"BRK outside a loop", false, []Inst{uif, {Op: "BRK"}, {Op: "ENDIF"}, {Op: "END"}}, "BRK is outside a loop"},
		{"CONT outside a loop", false, []Inst{uif, {Op: "CONT"}, {Op: "ENDIF"}, {Op: "END"}}, "CONT is outside a loop"},
		{"open UIF", false, []Inst{uif, {Op: "END"}}, "END leaves the UIF of instruction 0 open"},
		{"open UIF without END", false, []Inst{uif}, "the UIF of instruction 0 is not closed"},
		{"too deep", false, append(deep, Inst{Op: "END"}), "nesting depth 33 is above 32"},
		{"UIF with a sign", false, []Inst{{Op: "UIF", Src: []Operand{{File: FileTemp, Swizzle: identity, Neg: true}}},
			{Op: "ENDIF"}, {Op: "END"}}, "UIF takes no sign or absolute value on source 0"},
		{"UIF without a source", false, []Inst{{Op: "UIF"}, {Op: "ENDIF"}, {Op: "END"}}, "UIF needs 1 sources, got 0"},
		{"DDX in a vertex shader", true, []Inst{ddx, {Op: "END"}}, "DDX is only for a fragment shader"},
		{"DDX inside a loop", false, []Inst{{Op: "BGNLOOP"}, ddx, {Op: "BRK"}, {Op: "ENDLOOP"}, {Op: "END"}},
			"DDX inside the BGNLOOP of instruction 0"},
		{"DDY inside a branch of a loop", false, []Inst{{Op: "BGNLOOP"}, uif, ddy, {Op: "ENDIF"}, {Op: "BRK"}, {Op: "ENDLOOP"},
			{Op: "END"}}, "DDY inside the BGNLOOP of instruction 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.vertex {
				s := &Shader{Vertex: true, Properties: map[string]int{}, Decls: []Decl{
					{File: FileIn, First: 0, Last: 0}, {File: FileOut, First: 0, Last: 0, Semantic: "POSITION"},
					{File: FileTemp, First: 0, Last: 0}}, Code: tc.code}
				_, err = VertexWGSL(s, Linkage{})
			} else {
				s := &Shader{Properties: map[string]int{}, Decls: color, Code: tc.code}
				_, err = FragmentWGSL(s, Linkage{})
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			requireTGSIPrefix(t, err)
		})
	}
}

// TestFlowAndroidForms parses three forms that an Android 16 guest sent. They are a nested branch with ELSE,
// two nested loops with BRK inside a branch, and DDX and DDY inside an ELSE block.
func TestFlowAndroidForms(t *testing.T) {
	fs := parseText(t, strings.Join([]string{
		"FRAG",
		"DCL IN[0].xy, GENERIC[9], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL TEMP[0..9]",
		"IMM[0] UINT32 {0, 4294967293, 3, 1}",
		"  0: MOV TEMP[0].x, IMM[0].yyyy",
		"  1: UIF TEMP[1].xxxx :3",
		"  2:   MOV TEMP[2], IN[0]",
		"  3: ELSE :8",
		"  4:   DDX TEMP[3].x, TEMP[2].xxxx",
		"  5:   DDY TEMP[4].x, TEMP[2].yyyy",
		"  6:   ADD TEMP[2].x, TEMP[3].xxxx, TEMP[4].xxxx",
		"  7:   MOV TEMP[5], TEMP[2]",
		"  8: ENDIF",
		"  9: BGNLOOP :0",
		" 10:   ISLT TEMP[6].x, IMM[0].zzzz, TEMP[0].xxxx",
		" 11:   UIF TEMP[6].xxxx :13",
		" 12:     BRK",
		" 13:   ENDIF",
		" 14:   MOV TEMP[7].x, IMM[0].yyyy",
		" 15:   BGNLOOP :0",
		" 16:     ISLT TEMP[8].x, IMM[0].zzzz, TEMP[7].xxxx",
		" 17:     UIF TEMP[8].xxxx :19",
		" 18:       BRK",
		" 19:     ENDIF",
		" 20:     UADD TEMP[7].x, TEMP[7].xxxx, IMM[0].wwww",
		" 21:   ENDLOOP :0",
		" 22:   UADD TEMP[0].x, TEMP[0].xxxx, IMM[0].wwww",
		" 23: ENDLOOP :0",
		" 24: MOV OUT[0], TEMP[5]",
		" 25: END",
	}, "\n"))
	text, err := fragmentPipeline(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "    f = dpdx((bitcast<vec4<f32>>(t2.xxxx)));")
	requireLine(t, text, fmt.Sprintf("      if (lc >= %du) { break; }", maxLoopIterations))
}
