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

// vertexWith returns a vertex shader with one input, a POSITION output, and the extra lines.
func vertexWith(extra ...string) string {
	lines := append([]string{"VERT", "DCL IN[0]", "DCL OUT[0], POSITION"}, extra...)
	return strings.Join(append(lines, "0: END"), "\n")
}

// lowerLeft is the origin property that a shader with the POSITION input needs.
const lowerLeft = "PROPERTY FS_COORD_ORIGIN LOWER_LEFT"

// fragmentWith returns a fragment shader with a COLOR output and the extra lines.
func fragmentWith(extra ...string) string {
	lines := append([]string{"FRAG", "DCL OUT[0], COLOR"}, extra...)
	return strings.Join(append(lines, "0: END"), "\n")
}

// TestLinkOrder verifies that the locations follow the semantic order, then the index.
func TestLinkOrder(t *testing.T) {
	vs := parseText(t, vertexWith(
		"DCL OUT[1], TEXCOORD[0]",
		"DCL OUT[2], FOG",
		"DCL OUT[3], COLOR[1]",
		"DCL OUT[4], GENERIC[2]",
		"DCL OUT[5], GENERIC[0]",
		"DCL OUT[6], COLOR[0]",
	))
	want := []Link{
		{Semantic: "GENERIC", Index: 0, Location: 0},
		{Semantic: "GENERIC", Index: 2, Location: 1},
		{Semantic: "COLOR", Index: 0, Location: 2},
		{Semantic: "COLOR", Index: 1, Location: 3},
		{Semantic: "TEXCOORD", Index: 0, Location: 4},
		{Semantic: "FOG", Index: 0, Location: 5},
	}
	if got := Links(vs); !reflect.DeepEqual(got, want) {
		t.Errorf("Links = %v, want %v", got, want)
	}
}

// TestLinkIgnoredOutputs verifies that PSIZE, EDGEFLAG, CLIPVERTEX, and BCOLOR are not varyings.
func TestLinkIgnoredOutputs(t *testing.T) {
	vs := parseText(t, vertexWith(
		"DCL OUT[1], PSIZE",
		"DCL OUT[2], EDGEFLAG",
		"DCL OUT[3], CLIPVERTEX",
		"DCL OUT[4], BCOLOR",
		"DCL OUT[5], GENERIC[0]",
	))
	want := []Link{{Semantic: "GENERIC", Index: 0, Location: 0}}
	if got := Links(vs); !reflect.DeepEqual(got, want) {
		t.Fatalf("Links = %v, want %v", got, want)
	}
	text, err := VertexWGSL(vs, Linkage{Vertex: Links(vs)})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  out.v0 = bitcast<vec4<f32>>(o5);")
	if strings.Contains(text, "@location(1)") {
		t.Errorf("an ignored output became a varying:\n%s", text)
	}
}

// TestLinkEmpty verifies that a vertex shader without varyings has no links.
func TestLinkEmpty(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], PSIZE"))
	if got := Links(vs); got != nil {
		t.Errorf("Links = %v, want none", got)
	}
}

// TestLinkNilShader verifies that Links and ConstCount accept a nil shader.
func TestLinkNilShader(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a nil shader panics: %v", r)
		}
	}()
	if got := Links(nil); got != nil {
		t.Errorf("Links(nil) = %v, want nil", got)
	}
	if got := ConstCount(nil); got != 1 {
		t.Errorf("ConstCount(nil) = %d, want 1", got)
	}
}

// TestLinkRanges verifies that an OUT range with a semantic gives consecutive indexes.
func TestLinkRanges(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1..3], GENERIC[4]"))
	wantVS := []Link{
		{Semantic: "GENERIC", Index: 4, Location: 0},
		{Semantic: "GENERIC", Index: 5, Location: 1},
		{Semantic: "GENERIC", Index: 6, Location: 2},
	}
	if got := Links(vs); !reflect.DeepEqual(got, wantVS) {
		t.Fatalf("Links = %v, want %v", got, wantVS)
	}
	fs := parseText(t, fragmentWith("DCL IN[0..1], GENERIC[5], PERSPECTIVE"))
	l, err := LinkStages(vs, fs)
	if err != nil {
		t.Fatal(err)
	}
	wantFS := []Link{
		{Semantic: "GENERIC", Index: 5, Location: 1},
		{Semantic: "GENERIC", Index: 6, Location: 2},
	}
	if !reflect.DeepEqual(l.Fragment, wantFS) {
		t.Errorf("Fragment = %v, want %v", l.Fragment, wantFS)
	}
}

// TestLinkUnpairedFragmentInput verifies that an input without a varying is a constant.
func TestLinkUnpairedFragmentInput(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]"))
	fs := parseText(t, fragmentWith(
		"DCL IN[0], GENERIC[0], PERSPECTIVE",
		"DCL IN[1], GENERIC[7], PERSPECTIVE",
	))
	l, err := LinkStages(vs, fs)
	if err != nil {
		t.Fatal(err)
	}
	wantFS := []Link{{Semantic: "GENERIC", Index: 0, Location: 0}}
	if !reflect.DeepEqual(l.Fragment, wantFS) {
		t.Errorf("Fragment = %v, want %v", l.Fragment, wantFS)
	}
	text, err := FragmentWGSL(fs, l)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  let in0 = fin.v0;")
	requireLine(t, text, "  let in1 = vec4<f32>(0.0, 0.0, 0.0, 1.0);")
}

// TestLinkUnreadVertexOutput verifies that an unread varying is in both structures.
func TestLinkUnreadVertexOutput(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]", "DCL OUT[2], GENERIC[1]"))
	fs := parseText(t, fragmentWith("DCL IN[0], GENERIC[1], PERSPECTIVE"))
	l, err := LinkStages(vs, fs)
	if err != nil {
		t.Fatal(err)
	}
	wantVS := []Link{
		{Semantic: "GENERIC", Index: 0, Location: 0},
		{Semantic: "GENERIC", Index: 1, Location: 1},
	}
	if !reflect.DeepEqual(l.Vertex, wantVS) {
		t.Errorf("Vertex = %v, want %v", l.Vertex, wantVS)
	}
	wantFS := []Link{{Semantic: "GENERIC", Index: 1, Location: 1}}
	if !reflect.DeepEqual(l.Fragment, wantFS) {
		t.Errorf("Fragment = %v, want %v", l.Fragment, wantFS)
	}
	vtext, err := VertexWGSL(vs, l)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, vtext)
	requireLine(t, vtext, "struct VSOut { @builtin(position) pos: vec4<f32>, @location(0) v0: vec4<f32>, @location(1) v1: vec4<f32> }")
	ftext, err := FragmentWGSL(fs, l)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, ftext)
	requireLine(t, ftext, "struct FSIn { @location(0) v0: vec4<f32>, @location(1) v1: vec4<f32> }")
	requireLine(t, ftext, "  let in0 = fin.v1;")
}

// TestLinkConstantRefused verifies that CONSTANT interpolation of a fragment input is refused.
// Direct3D 11 takes the first vertex of a flat varying, and Mesa expects the last one.
func TestLinkConstantRefused(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]"))
	fs := parseText(t, fragmentWith("DCL IN[0], GENERIC[0], CONSTANT"))
	_, err := LinkStages(vs, fs)
	requireTGSIError(t, err, "IN[0] interpolation CONSTANT is not supported")
	_, err = FragmentWGSL(fs, Linkage{})
	requireTGSIError(t, err, "IN[0] interpolation CONSTANT is not supported")
}

// TestLinkSixteenVaryings verifies the largest accepted number of varyings and the first refused number.
func TestLinkSixteenVaryings(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1..16], GENERIC[0]"))
	l, err := LinkStages(vs, partnerFragment(t))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(l.Vertex); n != 16 || l.Vertex[15].Location != 15 {
		t.Fatalf("%d varyings, want 16 with the last at location 15", n)
	}
	text, err := VertexWGSL(vs, l)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  out.v15 = bitcast<vec4<f32>>(o16);")

	over := parseText(t, vertexWith("DCL OUT[1..17], GENERIC[0]"))
	_, err = LinkStages(over, partnerFragment(t))
	requireTGSIError(t, err, "17 varyings, at most 16")
	_, err = VertexWGSL(over, Linkage{Vertex: Links(over)})
	requireTGSIError(t, err, "17 varyings, at most 16")
}

// TestLinkFragmentPositionInput verifies that a POSITION input is a built-in and not a link.
func TestLinkFragmentPositionInput(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]"))
	fs := parseText(t, fragmentWith(lowerLeft, "DCL IN[0], POSITION", "DCL IN[1], GENERIC[0], PERSPECTIVE"))
	l, err := LinkStages(vs, fs)
	if err != nil {
		t.Fatal(err)
	}
	wantFS := []Link{{Semantic: "GENERIC", Index: 0, Location: 0}}
	if !reflect.DeepEqual(l.Fragment, wantFS) {
		t.Errorf("Fragment = %v, want %v", l.Fragment, wantFS)
	}
	text, err := FragmentWGSL(fs, l)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "struct FSIn { @builtin(position) pos: vec4<f32>, @location(0) v0: vec4<f32> }")
	requireLine(t, text, "  let in0 = fin.pos;")
	requireLine(t, text, "  let in1 = fin.v0;")
}

// TestLinkPositionInterpolation verifies that the interpolation of a POSITION input is ignored.
func TestLinkPositionInterpolation(t *testing.T) {
	vs := parseText(t, vertexWith())
	for _, tc := range []struct{ name, interp string }{
		{"none", ""},
		{"PERSPECTIVE", ", PERSPECTIVE"},
		{"LINEAR", ", LINEAR"},
		{"CONSTANT", ", CONSTANT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := parseText(t, fragmentWith(lowerLeft, "DCL IN[0], POSITION"+tc.interp))
			l, err := LinkStages(vs, fs)
			if err != nil {
				t.Fatal(err)
			}
			text, err := FragmentWGSL(fs, l)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
			requireLine(t, text, "struct FSIn { @builtin(position) pos: vec4<f32> }")
			requireLine(t, text, "  let in0 = fin.pos;")
		})
	}
}

// TestLinkFragmentOrder verifies that the linked inputs follow the location order, not the declaration order.
func TestLinkFragmentOrder(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]", "DCL OUT[2], GENERIC[1]"))
	fs := parseText(t, fragmentWith(
		"DCL IN[0], GENERIC[1], PERSPECTIVE",
		"DCL IN[1], GENERIC[0], PERSPECTIVE",
	))
	l, err := LinkStages(vs, fs)
	if err != nil {
		t.Fatal(err)
	}
	want := []Link{
		{Semantic: "GENERIC", Index: 0, Location: 0},
		{Semantic: "GENERIC", Index: 1, Location: 1},
	}
	if !reflect.DeepEqual(l.Fragment, want) {
		t.Fatalf("Fragment = %v, want %v", l.Fragment, want)
	}
	text, err := FragmentWGSL(fs, l)
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "  let in0 = fin.v1;")
	requireLine(t, text, "  let in1 = fin.v0;")
}

// TestLinkStagesStage verifies that LinkStages refuses the stages in the wrong order.
func TestLinkStagesStage(t *testing.T) {
	_, err := LinkStages(partnerFragment(t), partnerVertex(t))
	requireTGSIError(t, err, "LinkStages needs a VERT shader")
	_, err = LinkStages(partnerVertex(t), partnerVertex(t))
	requireTGSIError(t, err, "LinkStages needs a FRAG shader")
}

// TestLinkageMatch verifies that each writer refuses the linkage of another pair.
func TestLinkageMatch(t *testing.T) {
	rich, err := LinkStages(parseText(t, richVertexPartner(0)), parseText(t, richFragmentPartner(0)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = VertexWGSL(partnerVertex(t), rich)
	requireTGSIError(t, err, "does not match the varyings of the shader")
	_, err = FragmentWGSL(partnerFragment(t), rich)
	requireTGSIError(t, err, "does not match the linked inputs of the shader")
}

// TestLinkValidateLocation verifies that a varying outside the locations 0 to 15 is refused.
func TestLinkValidateLocation(t *testing.T) {
	vs := parseText(t, vertexWith("DCL OUT[1], GENERIC[0]"))
	for _, location := range []int{-1, 16} {
		bad := Linkage{Vertex: []Link{{Semantic: "GENERIC", Index: 0, Location: location}}}
		want := fmt.Sprintf("has location %d, want 0 to 15", location)
		_, err := VertexWGSL(vs, bad)
		requireTGSIError(t, err, want)
		_, err = FragmentWGSL(partnerFragment(t), bad)
		requireTGSIError(t, err, want)
	}
}
