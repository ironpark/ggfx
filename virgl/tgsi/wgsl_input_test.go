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
	"strings"
	"testing"
)

// inputVS writes IN[0] to the position and IN[1] to the varying.
const inputVS = `VERT
DCL IN[0]
DCL IN[1]
DCL OUT[0], POSITION
DCL OUT[1], GENERIC[0]
  0: MOV OUT[0], IN[0]
  1: MOV OUT[1], IN[1]
  2: END
`

// inputText returns the WGSL text of inputVS with the input types.
func inputText(t *testing.T, inputs []InputType) (string, error) {
	t.Helper()
	vs := parseText(t, inputVS)
	return VertexWGSLInputs(vs, Linkage{Vertex: Links(vs)}, inputs)
}

// TestVertexInputUint verifies that an IN register of InputUint takes a vec4<u32> parameter and
// converts it to floats before the first instruction. A register of InputFloat keeps its float parameter.
func TestVertexInputUint(t *testing.T) {
	text, err := inputText(t, []InputType{InputFloat, InputUint})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireContains(t, text, "fn vs_main(@location(0) in0: vec4<f32>, @location(1) in1u: vec4<u32>) -> VSOut {")
	requireLine(t, text, "  let in1 = vec4<f32>(in1u);")
	if strings.Contains(text, "in0u") {
		t.Errorf("IN[0] of InputFloat has an integer parameter\n%s", text)
	}
	conv := strings.Index(text, "  let in1 = ")
	first := strings.Index(text, "  r = (bitcast<vec4<u32>>(in0.xyzw));")
	if conv < 0 || first < 0 || conv > first {
		t.Errorf("the conversion of IN[1] is not before the first instruction\n%s", text)
	}
}

// TestVertexInputDefaults verifies that a short list and a list of InputFloat give the text of VertexWGSL.
func TestVertexInputDefaults(t *testing.T) {
	vs := parseText(t, inputVS)
	l := Linkage{Vertex: Links(vs)}
	want, err := VertexWGSL(vs, l)
	if err != nil {
		t.Fatal(err)
	}
	for _, inputs := range [][]InputType{nil, {InputFloat}, {InputFloat, InputFloat}} {
		got, err := VertexWGSLInputs(vs, l, inputs)
		if err != nil {
			t.Fatalf("inputs %v: %v", inputs, err)
		}
		if got != want {
			t.Errorf("inputs %v: text\n%s\nwant\n%s", inputs, got, want)
		}
	}
	text, err := inputText(t, []InputType{InputUint})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireContains(t, text, "fn vs_main(@location(0) in0u: vec4<u32>, @location(1) in1: vec4<f32>) -> VSOut {")
}

// TestVertexInputErrors verifies the refusal of an unknown input type and of a list that is longer than
// the IN locations.
func TestVertexInputErrors(t *testing.T) {
	_, err := inputText(t, []InputType{InputFloat, InputType(9)})
	requireTGSIError(t, err, "IN[1] has input type 9")
	_, err = inputText(t, make([]InputType, maxInputLocation+2))
	requireTGSIError(t, err, "17 input types, at most 16")
}
