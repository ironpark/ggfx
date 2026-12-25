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
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
)

// refusedFS returns drawFS with the instructions of body before its MOV. The body uses TEMP[0].
func refusedFS(body ...string) string {
	var b strings.Builder
	b.WriteString("FRAG\nDCL IN[0], GENERIC[0], PERSPECTIVE\nDCL OUT[0], COLOR\nDCL TEMP[0]\n")
	insts := append(append([]string(nil), body...), "MOV OUT[0], IN[0]", "END")
	for i, in := range insts {
		fmt.Fprintf(&b, "  %d: %s\n", i, in)
	}
	return b.String()
}

// refusedVS returns drawVS with the instructions of body before its first ADD. The body uses OUT[1].
func refusedVS(body ...string) string {
	var b strings.Builder
	b.WriteString("VERT\nDCL IN[0]\nDCL IN[1]\nDCL CONST[0]\nDCL OUT[0], POSITION\nDCL OUT[1], GENERIC[0]\n")
	b.WriteString("IMM[0] FLT32 {0, 1, 0, 0}\n")
	insts := append(append([]string(nil), body...), "ADD OUT[0].xy, IN[0].xyxx, CONST[0].xyxx",
		"MOV OUT[0].z, IMM[0].xxxx", "MOV OUT[0].w, IMM[0].yyyy", "MOV OUT[1], IN[1]", "END")
	for i, in := range insts {
		fmt.Fprintf(&b, "  %d: %s\n", i, in)
	}
	return b.String()
}

// nestedLoops returns n BGNLOOP lines and then n pairs of BRK and ENDLOOP lines.
func nestedLoops(n int) []string {
	var lines []string
	for range n {
		lines = append(lines, "BGNLOOP :0")
	}
	for range n {
		lines = append(lines, "BRK", "ENDLOOP :0")
	}
	return lines
}

// TestShaderRefusals creates shaders that the decoder refuses. They hold a branch on a float value, a
// jump to the next iteration, blocks that do not nest, or blocks nested too deep. Others hold a
// derivative in a vertex shader or inside a loop, or an opcode that the decoder does not know. Each
// CREATE_OBJECT fails with the reason. After each failure, the context creates and binds a valid
// shader and draws with it.
func TestShaderRefusals(t *testing.T) {
	cases := []struct {
		name   string
		stage  uint32
		text   string
		reason string
	}{
		{"IF", proto.StageFragment, refusedFS("IF IN[0].xxxx :2", "MOV TEMP[0], IN[0]", "ENDIF"),
			"opcode IF is a branch on a float value"},
		{"CONT", proto.StageFragment, refusedFS("BGNLOOP :2", "CONT", "ENDLOOP :0"), "opcode CONT is a jump to the next iteration"},
		{"ELSE without UIF", proto.StageFragment, refusedFS("ELSE :1"), "ELSE has no open UIF"},
		{"ENDLOOP closes a branch", proto.StageFragment, refusedFS("UIF IN[0].xxxx :1", "ENDLOOP :0"),
			"ENDLOOP does not match the UIF of instruction 0"},
		{"BRK outside a loop", proto.StageVertex, refusedVS("BRK"), "BRK is outside a loop"},
		{"open branch", proto.StageFragment, refusedFS("UIF IN[0].xxxx :1"), "END leaves the UIF of instruction 0 open"},
		{"33 nested loops", proto.StageFragment, refusedFS(nestedLoops(33)...), "nesting depth 33 is above 32"},
		{"DDX in a vertex shader", proto.StageVertex, refusedVS("DDX OUT[1], IN[1]"), "DDX is only for a fragment shader"},
		{"DDX inside a loop", proto.StageFragment, refusedFS("BGNLOOP :0", "DDX TEMP[0], IN[0]", "BRK", "ENDLOOP :0"),
			"DDX inside the BGNLOOP of instruction 0"},
		{"DDY inside a branch of a loop", proto.StageFragment, refusedFS("BGNLOOP :0", "UIF IN[0].xxxx :3",
			"DDY TEMP[0], IN[0]", "ENDIF", "BRK", "ENDLOOP :0"), "DDY inside the BGNLOOP of instruction 0"},
		{"opcode outside the table", proto.StageFragment, refusedFS("BREV TEMP[0], IN[0]"), `unknown opcode "BREV"`},
	}
	dec, dev := newDrawFixture(t, "fs")
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bad := uint32(100 + i)
			wantCommandErr(t, dec.Submit(shaderCmd(bad, c.stage, c.text)), 0, "CREATE_OBJECT", c.reason)
			good := uint32(200 + i)
			mustSubmit(t, dec, flat(shaderCmd(good, proto.StageFragment, drawFS), bindStageCmd(good, proto.StageFragment), plainDraw(3)))
			if len(dev.draws) != i+1 {
				t.Fatalf("%d draws, want %d", len(dev.draws), i+1)
			}
		})
	}
}
