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

// TestShaderRefusals creates a fragment shader with flow control, a derivative, and an opcode that the
// decoder does not know. Each CREATE_OBJECT fails with the reason. After each failure, the context
// creates and binds a valid shader and draws with it.
func TestShaderRefusals(t *testing.T) {
	cases := []struct {
		name   string
		text   string
		reason string
	}{
		{"UIF", refusedFS("UIF TEMP[0].xxxx :2", "MOV TEMP[0], IN[0]", "ENDIF"), "opcode UIF is flow control"},
		{"BGNLOOP", refusedFS("BGNLOOP :2", "BRK", "ENDLOOP :0"), "opcode BGNLOOP is flow control"},
		{"DDX", refusedFS("DDX TEMP[0].x, IN[0].xxxx"), "opcode DDX is a derivative"},
		{"opcode outside the table", refusedFS("F2I TEMP[0], IN[0]"), `unknown opcode "F2I"`},
	}
	dec, dev := newDrawFixture(t, "fs")
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bad := uint32(10 + i)
			wantCommandErr(t, dec.Submit(shaderCmd(bad, proto.StageFragment, c.text)), 0, "CREATE_OBJECT", c.reason)
			good := uint32(20 + i)
			mustSubmit(t, dec, flat(shaderCmd(good, proto.StageFragment, drawFS), bindStageCmd(good, proto.StageFragment), plainDraw(3)))
			if len(dev.draws) != i+1 {
				t.Fatalf("%d draws, want %d", len(dev.draws), i+1)
			}
		})
	}
}
