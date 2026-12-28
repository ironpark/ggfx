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
)

// TestUnorderedFloatNeq verifies the option UnorderedFloatNeq in both stages. SNE and FSNE compare floats,
// and their text is the negation of "==" without the operator "!=". USNE compares integers and keeps "!=".
// The zero options keep the text with "!=" for all three.
func TestUnorderedFloatNeq(t *testing.T) {
	neq := WGSLOptions{UnorderedFloatNeq: true}
	const a, b = "(bitcast<vec4<f32>>(imm0.xyzw))", "(bitcast<vec4<f32>>(imm0.yyyy))"
	for _, vertex := range []bool{false, true} {
		for _, c := range []struct{ op, plain, unordered string }{
			{"SNE",
				"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), " + a + " != " + b + ");",
				"  f = select(vec4<f32>(0.0), vec4<f32>(1.0), !(" + a + " == " + b + "));"},
			{"FSNE",
				"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), " + a + " != " + b + ");",
				"  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), !(" + a + " == " + b + "));"},
		} {
			insts := []string{c.op + " TEMP[0], IMM[0], IMM[0].yyyy"}
			plain := roundProgram(t, vertex, insts)
			requireLine(t, plain, c.plain)
			text := roundProgramOptions(t, vertex, insts, neq)
			requireWGSL(t, text)
			requireLine(t, text, c.unordered)
			if strings.Contains(text, "!=") {
				t.Errorf("%s, vertex %t: the text of the option holds the operator !=\n%s", c.op, vertex, text)
			}
			if !strings.Contains(text, "!(") || !strings.Contains(text, " == ") {
				t.Errorf("%s, vertex %t: the text of the option lacks !( or ==\n%s", c.op, vertex, text)
			}
			if want := strings.Replace(plain, c.plain, c.unordered, 1); text != want {
				t.Errorf("%s, vertex %t: the option changes more than the comparison\n%s\nwant\n%s", c.op, vertex, text, want)
			}
		}

		// The sign and the absolute value of an operand stay inside the comparison.
		signed := roundProgramOptions(t, vertex, []string{"FSNE TEMP[0], -IMM[0], |IMM[0].yyyy|"}, neq)
		requireWGSL(t, signed)
		requireLine(t, signed, "  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), "+
			"!((-(bitcast<vec4<f32>>(imm0.xyzw))) == (abs(bitcast<vec4<f32>>(imm0.yyyy)))));")

		// An integer comparison is exact, so it keeps its text.
		for _, inst := range []string{
			"USNE TEMP[0], IMM[0], IMM[0].yyyy",
			"UCMP TEMP[0], IMM[0], IMM[0].yyyy, IMM[0].zzzz",
			"USEQ TEMP[0], IMM[0], IMM[0].yyyy",
			"FSEQ TEMP[0], IMM[0], IMM[0].yyyy",
			"SEQ TEMP[0], IMM[0], IMM[0].yyyy",
		} {
			insts := []string{inst}
			plain, text := roundProgram(t, vertex, insts), roundProgramOptions(t, vertex, insts, neq)
			if text != plain {
				t.Errorf("%s, vertex %t: the option changes the text\n%s", inst, vertex, text)
			}
		}
		usne := roundProgramOptions(t, vertex, []string{"USNE TEMP[0], IMM[0], IMM[0].yyyy"}, neq)
		requireLine(t, usne, "  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), (imm0.xyzw) != (imm0.yyyy));")

		// A branch reads an integer, so UIF keeps "!=" too.
		branch := []string{"FSNE TEMP[0], IMM[0], IMM[0].yyyy", "UIF TEMP[0].xxxx :0", "MOV TEMP[0], IMM[0]", "ENDIF"}
		text := roundProgramOptions(t, vertex, branch, neq)
		requireWGSL(t, text)
		requireLine(t, text, "  if ((t0.xxxx).x != 0u) {")
		if n := strings.Count(text, "!="); n != 1 {
			t.Errorf("vertex %t: %d operators != in a shader with FSNE and UIF, want the one of UIF\n%s", vertex, n, text)
		}
	}
}

// TestUnorderedFloatNeqWithRound verifies that the two options do not change each other. With both, ROUND
// calls round_bits and FSNE has the text of UnorderedFloatNeq. round_bits keeps its "!=" of two whole
// numbers, see roundBitsText.
func TestUnorderedFloatNeqWithRound(t *testing.T) {
	both := WGSLOptions{ForceRoundBits: true, UnorderedFloatNeq: true}
	insts := []string{"ROUND TEMP[0], IMM[0]", "FSNE TEMP[0], TEMP[0], IMM[0].yyyy", "SNE TEMP[0], TEMP[0], IMM[0]"}
	for _, vertex := range []bool{false, true} {
		text := roundProgramOptions(t, vertex, insts, both)
		requireWGSL(t, text)
		requireLine(t, text, "  f = round_bits(bitcast<vec4<f32>>(imm0.xyzw));")
		requireLine(t, text, "  r = select(vec4<u32>(0u), vec4<u32>(4294967295u), "+
			"!((bitcast<vec4<f32>>(t0.xyzw)) == (bitcast<vec4<f32>>(imm0.yyyy))));")
		requireLine(t, text, "  f = select(vec4<f32>(0.0), vec4<f32>(1.0), "+
			"!((bitcast<vec4<f32>>(t0.xyzw)) == (bitcast<vec4<f32>>(imm0.xyzw))));")
		if !strings.Contains(text, truncBitsText+roundBitsText) {
			t.Errorf("vertex %t: the text lacks trunc_bits and round_bits\n%s", vertex, text)
		}
		body := strings.Replace(text, roundBitsText, "", 1)
		if strings.Contains(body, "!=") {
			t.Errorf("vertex %t: the text outside round_bits holds the operator !=\n%s", vertex, text)
		}
		round := roundProgramOptions(t, vertex, insts, WGSLOptions{ForceRoundBits: true})
		if strings.Count(round, "!=") != 3 {
			t.Errorf("vertex %t: without UnorderedFloatNeq, want != in round_bits, FSNE, and SNE\n%s", vertex, round)
		}
	}
	if n := strings.Count(roundText, "!="); n != 1 || !strings.Contains(roundBitsText, "let odd = trunc_bits(t * 0.5) != t * 0.5;") {
		t.Errorf("roundText holds %d operators !=, want only the one of odd in round_bits", n)
	}
}

// TestUnorderedFloatNeqOpcodes writes one shader for each opcode with the option, in both stages. naga
// accepts each text. Only the text of SNE and FSNE differs from the text without the option, and the operator
// "!=" stays only in the integer comparisons of USNE and UCMP.
func TestUnorderedFloatNeqOpcodes(t *testing.T) {
	neq := WGSLOptions{UnorderedFloatNeq: true}
	seen := map[string]bool{}
	for _, inst := range opcodeInsts {
		op, _, _ := strings.Cut(inst, " ")
		op = strings.TrimSuffix(op, "_SAT")
		seen[op] = true
		t.Run(inst, func(t *testing.T) {
			vs, pfs := parseText(t, opcodeVertex(inst)), partnerFragment(t)
			vl, err := LinkStages(vs, pfs)
			if err != nil {
				t.Fatal(err)
			}
			vplain, err := VertexWGSLWithOptions(vs, vl, nil, WGSLOptions{})
			if err != nil {
				t.Fatal(err)
			}
			vtext, err := VertexWGSLWithOptions(vs, vl, nil, neq)
			if err != nil {
				t.Fatal(err)
			}
			fs := parseText(t, opcodeFragment(inst))
			fl, err := LinkStages(partnerVertex(t), fs)
			if err != nil {
				t.Fatal(err)
			}
			fplain, err := FragmentWGSLWithOptions(fs, fl, WGSLOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ftext, err := FragmentWGSLWithOptions(fs, fl, neq)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct{ stage, plain, text string }{{"vertex", vplain, vtext}, {"fragment", fplain, ftext}} {
				requireWGSL(t, c.text)
				floatNeq := op == "SNE" || op == "FSNE"
				if changed := c.text != c.plain; changed != floatNeq {
					t.Errorf("%s: the option changes the text: %t, want %t\n%s", c.stage, changed, floatNeq, c.text)
				}
				want := 0
				if op == "USNE" || op == "UCMP" {
					want = 1
				}
				if n := strings.Count(c.text, "!="); n != want {
					t.Errorf("%s: %d operators !=, want %d\n%s", c.stage, n, want, c.text)
				}
				if n := strings.Count(c.plain, "!="); floatNeq && n != 1 {
					t.Errorf("%s: %d operators != without the option, want 1\n%s", c.stage, n, c.plain)
				}
			}
		})
	}
	for _, op := range []string{"SNE", "FSNE", "USNE", "UCMP"} {
		if !seen[op] {
			t.Errorf("opcodeInsts has no %s", op)
		}
	}
}

// TestClampFloatToInt verifies that WGSLOptions.ClampFloatToInt emits f2i_clamp and f2u_clamp only
// for shaders with F2I or F2U, works with loops (wrapping trunc_bits for F2I), and leaves other opcodes
// unchanged.
func TestClampFloatToInt(t *testing.T) {
	opt := WGSLOptions{ClampFloatToInt: true}
	for _, tc := range []struct {
		name     string
		insts    []string
		wantF2I  bool
		wantF2U  bool
		wantCall string
	}{
		{"F2I", []string{"F2I TEMP[0], TEMP[1]"}, true, false, "bitcast<vec4<u32>>(f2i_clamp("},
		{"F2U", []string{"F2U TEMP[0], TEMP[1]"}, false, true, "f2u_clamp("},
		{"F2I_in_loop", []string{"BGNLOOP :0", "F2I TEMP[0], TEMP[1]", "BRK", "ENDLOOP :0"}, true, false, "bitcast<vec4<u32>>(f2i_clamp(trunc_bits("},
		{"MOV", []string{"MOV TEMP[0], TEMP[1]"}, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{
				"VERT",
				"DCL IN[0]",
				"DCL OUT[0], POSITION",
				"DCL TEMP[0..1]",
				"  0: MOV TEMP[1], IN[0]",
			}
			for i, inst := range tc.insts {
				lines = append(lines, fmt.Sprintf("  %d: %s", i+1, inst))
			}
			lines = append(lines,
				fmt.Sprintf("  %d: MOV OUT[0], TEMP[0]", len(tc.insts)+1),
				fmt.Sprintf("  %d: END", len(tc.insts)+2),
			)
			vs := parseText(t, strings.Join(lines, "\n")+"\n")
			l, err := LinkStages(vs, partnerFragment(t))
			if err != nil {
				t.Fatal(err)
			}
			plain, err := VertexWGSLWithOptions(vs, l, nil, WGSLOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := VertexWGSLWithOptions(vs, l, nil, opt)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, got)
			if strings.Contains(got, "fn f2i_clamp(") != tc.wantF2I {
				t.Errorf("f2i_clamp presence = %v, want %v", !tc.wantF2I, tc.wantF2I)
			}
			if strings.Contains(got, "fn f2u_clamp(") != tc.wantF2U {
				t.Errorf("f2u_clamp presence = %v, want %v", !tc.wantF2U, tc.wantF2U)
			}
			if tc.wantCall != "" && !strings.Contains(got, tc.wantCall) {
				t.Errorf("missing call %q in:\n%s", tc.wantCall, got)
			}
			if !tc.wantF2I && !tc.wantF2U && got != plain {
				t.Errorf("ClampFloatToInt changed shader without F2I/F2U")
			}
		})
	}
}
