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
	"reflect"
	"strings"
	"testing"
)

// The paths of the recordings with texture shaders.
const (
	textureStream = "../../testdata/limited/texture.stream"
	probeStream   = "../../testdata/limited/probe.stream"
)

// swizzlePrefix starts the line that applies the swizzle of a view. The shaders of these tests have no
// other line that starts so.
const swizzlePrefix = "\n  f = vec4<f32>("

// recordedText returns the shader text at position i of the CREATE_OBJECT SHADER commands of a
// recording.
func recordedText(t *testing.T, path string, i int) string {
	t.Helper()
	recs := recordedShaders(t, path)
	if i >= len(recs) {
		t.Fatalf("%s holds %d shaders, want shader %d", path, len(recs), i)
	}
	return recs[i].text
}

// textureFragment returns a fragment shader that runs inst with unit 0 and writes TEMP[0] to COLOR.
// The declarations of the sampler and its view are decls.
func textureFragment(inst string, decls ...string) string {
	if len(decls) == 0 {
		decls = []string{"DCL SAMP[0]", "DCL SVIEW[0], 2D, FLOAT"}
	}
	lines := []string{"FRAG", "DCL IN[0], GENERIC[0], PERSPECTIVE", "DCL OUT[0], COLOR"}
	lines = append(lines, decls...)
	lines = append(lines, "DCL TEMP[0]", "0: "+inst, "1: MOV OUT[0], TEMP[0]", "2: END")
	return strings.Join(lines, "\n")
}

// textureVertex returns a vertex shader that runs inst with unit 0 and writes TEMP[0] to POSITION.
func textureVertex(inst string, decls ...string) string {
	if len(decls) == 0 {
		decls = []string{"DCL SAMP[0]", "DCL SVIEW[0], 2D, FLOAT"}
	}
	lines := []string{"VERT", "DCL IN[0]", "DCL OUT[0], POSITION"}
	lines = append(lines, decls...)
	lines = append(lines, "DCL TEMP[0]", "0: "+inst, "1: MOV OUT[0], TEMP[0]", "2: END")
	return strings.Join(lines, "\n")
}

// fragmentText links fs with the recorded triangle vertex shader and writes its WGSL text with views.
func fragmentText(t *testing.T, fs *Shader, views ...Swizzle) (string, error) {
	t.Helper()
	l, err := LinkStages(partnerVertex(t), fs)
	if err != nil {
		t.Fatal(err)
	}
	return FragmentWGSL(fs, l, views...)
}

// vertexText links vs with the recorded triangle fragment shader and writes its WGSL text with views.
func vertexText(t *testing.T, vs *Shader, views ...Swizzle) (string, error) {
	t.Helper()
	l, err := LinkStages(vs, partnerFragment(t))
	if err != nil {
		t.Fatal(err)
	}
	return VertexWGSL(vs, l, views...)
}

// TestTextureRecordedScene writes the two fragment shaders of the texture scene. The first one reads
// unit 0 with TEX, and the second one with TXB, which takes the bias from the w component.
func TestTextureRecordedScene(t *testing.T) {
	tests := []struct {
		name  string
		index int
		want  string
	}{
		{"TEX", 1, "  f = textureSample(tex0, samp0, (in0.xyyy).xy);"},
		{"TXB", 3, "  f = textureSampleBias(tex0, samp0, (bitcast<vec4<f32>>(t0.xyzw)).xy, (bitcast<vec4<f32>>(t0.xyzw)).w);"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vs := parseText(t, recordedText(t, textureStream, tc.index-1))
			fs := parseText(t, recordedText(t, textureStream, tc.index))
			l, err := LinkStages(vs, fs)
			if err != nil {
				t.Fatal(err)
			}
			text, err := FragmentWGSL(fs, l)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
			requireLine(t, text, "@group(0) @binding(1) var tex0: texture_2d<f32>;")
			requireLine(t, text, "@group(0) @binding(2) var samp0: sampler;")
			requireLine(t, text, tc.want)
			if strings.Contains(text, swizzlePrefix) {
				t.Errorf("an identity view writes a swizzle line\n%s", text)
			}
			vtext, err := VertexWGSL(vs, l)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, vtext)
			if strings.Contains(vtext, "texture_2d") {
				t.Errorf("the vertex shader declares no sampler, but its text has a texture\n%s", vtext)
			}
		})
	}
}

// TestTextureSwizzle writes the swizzle of the view after the sample of its unit.
func TestTextureSwizzle(t *testing.T) {
	fs := parseText(t, recordedText(t, textureStream, 1))
	tests := []struct {
		name  string
		views []Swizzle
		want  string // the swizzle line, or "" for none
	}{
		{"no view", nil, ""},
		{"identity", []Swizzle{IdentitySwizzle}, ""},
		{"luminance", []Swizzle{{0, 0, 0, SwizzleOne}}, "  f = vec4<f32>(f.x, f.x, f.x, 1.0);"},
		{"alpha", []Swizzle{{SwizzleZero, SwizzleZero, SwizzleZero, 3}}, "  f = vec4<f32>(0.0, 0.0, 0.0, f.w);"},
		{"red", []Swizzle{{0, SwizzleZero, SwizzleZero, SwizzleOne}}, "  f = vec4<f32>(f.x, 0.0, 0.0, 1.0);"},
		{"reverse", []Swizzle{{3, 2, 1, 0}}, "  f = vec4<f32>(f.w, f.z, f.y, f.x);"},
		{"view of another unit", []Swizzle{IdentitySwizzle, {3, 2, 1, 0}}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, err := fragmentText(t, fs, tc.views...)
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
			if tc.want == "" {
				if strings.Contains(text, swizzlePrefix) {
					t.Errorf("text has a swizzle line\n%s", text)
				}
				return
			}
			// The swizzle comes right after the sample and before the store.
			requireContains(t, text, "  f = textureSample(tex0, samp0, (in0.xyyy).xy);\n"+tc.want+"\n  r = bitcast<vec4<u32>>(f);\n  o0 = r;\n")
		})
	}
}

// TestTextureSwizzleSaturate applies the swizzle before the clamp of _SAT.
func TestTextureSwizzleSaturate(t *testing.T) {
	fs := parseText(t, textureFragment("TEX_SAT TEMP[0], IN[0], SAMP[0], 2D"))
	text, err := fragmentText(t, fs, Swizzle{SwizzleOne, 0, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireContains(t, text, "  f = vec4<f32>(1.0, f.x, f.x, f.x);\n  f = clamp(f, vec4<f32>(0.0), vec4<f32>(1.0));\n")
}

// TestTextureVertexStage reads level 0 in a vertex shader, as the probe shader of step 35 does.
func TestTextureVertexStage(t *testing.T) {
	vs := parseText(t, recordedText(t, probeStream, 10))
	if !vs.Vertex {
		t.Fatal("shader 10 of the probe is not a vertex shader")
	}
	text, err := vertexText(t, vs, Swizzle{0, 1, 2, SwizzleOne})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	requireLine(t, text, "@group(0) @binding(1) var tex0: texture_2d<f32>;")
	requireLine(t, text, "@group(0) @binding(2) var samp0: sampler;")
	requireLine(t, text, "  f = textureSampleLevel(tex0, samp0, (bitcast<vec4<f32>>(t1.xyxx)).xy, 0.0);")
	requireLine(t, text, "  f = vec4<f32>(f.x, f.y, f.z, 1.0);")
}

// TestTextureUnits declares two units, as the probe shader of step 33 does.
func TestTextureUnits(t *testing.T) {
	fs := parseText(t, recordedText(t, probeStream, 3))
	if got, want := SamplerUnits(fs), []int{0, 1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("SamplerUnits = %v, want %v", got, want)
	}
	text, err := fragmentText(t, fs, IdentitySwizzle, Swizzle{0, 0, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	requireWGSL(t, text)
	for _, line := range []string{
		"@group(0) @binding(1) var tex0: texture_2d<f32>;",
		"@group(0) @binding(2) var samp0: sampler;",
		"@group(0) @binding(3) var tex1: texture_2d<f32>;",
		"@group(0) @binding(4) var samp1: sampler;",
		"  f = textureSample(tex1, samp1, (in0.xyyy).xy);",
		"  f = vec4<f32>(f.x, f.x, f.x, f.x);",
	} {
		requireLine(t, text, line)
	}
	for _, want := range []struct {
		unit             int
		texture, sampler uint32
	}{{0, 1, 2}, {1, 3, 4}, {15, 31, 32}} {
		if tb, sb := TextureBinding(want.unit), SamplerBinding(want.unit); tb != want.texture || sb != want.sampler {
			t.Errorf("unit %d: bindings %d and %d, want %d and %d", want.unit, tb, sb, want.texture, want.sampler)
		}
	}
	if units := SamplerUnits(parseText(t, textureFragment("MOV TEMP[0], IN[0]", "DCL SAMP[2..3]", "DCL SVIEW[2..3], 2D, FLOAT"))); !reflect.DeepEqual(units, []int{2, 3}) {
		t.Errorf("SamplerUnits of a range = %v, want [2 3]", units)
	}
	if units := SamplerUnits(partnerVertex(t)); len(units) != 0 {
		t.Errorf("SamplerUnits of a shader without samplers = %v, want none", units)
	}
}

// TestTextureRefusals refuses the targets, the return types, and the stages that are not supported.
func TestTextureRefusals(t *testing.T) {
	tests := []struct {
		name   string
		vertex bool
		text   string
		views  []Swizzle
		want   string
	}{
		{"2D array view of the probe", false, "", nil, "SVIEW[0] has target 2D_ARRAY, only 2D is supported"},
		{"shadow view of the probe", false, "", nil, "SVIEW[0] has target SHADOW2D, only 2D is supported"},
		{"TEX of a 2D array target", false, textureFragment("TEX TEMP[0], IN[0], SAMP[0], 2D_ARRAY"), nil,
			"TEX target 2D_ARRAY is not supported, only 2D"},
		{"TXB of a rectangle target", false, textureFragment("TXB TEMP[0], IN[0], SAMP[0], RECT"), nil,
			"TXB target RECT is not supported, only 2D"},
		{"unsigned view", false, textureFragment("TEX TEMP[0], IN[0], SAMP[0], 2D", "DCL SAMP[0]", "DCL SVIEW[0], 2D, UINT"), nil,
			"SVIEW[0] has return type UINT, only FLOAT is supported"},
		{"sampler without a view", false, textureFragment("TEX TEMP[0], IN[0], SAMP[0], 2D", "DCL SAMP[0]"), nil,
			"SAMP[0] has no SVIEW[0] declaration"},
		{"sampler 16", false, textureFragment("MOV TEMP[0], IN[0]", "DCL SAMP[16]", "DCL SVIEW[16], 2D, FLOAT"), nil,
			"SAMP[16] is above 15"},
		{"sampler range to 16", false, textureFragment("MOV TEMP[0], IN[0]", "DCL SAMP[0..16]", "DCL SVIEW[0..16], 2D, FLOAT"), nil,
			"SAMP[16] is above 15"},
		{"view 16", false, textureFragment("MOV TEMP[0], IN[0]", "DCL SVIEW[16], 2D, FLOAT"), nil,
			"SVIEW[16] is above 15"},
		{"TXB in a vertex shader", true, textureVertex("TXB TEMP[0], IN[0], SAMP[0], 2D"), nil,
			"TXB is not supported in a vertex shader"},
		{"swizzle component 6", false, textureFragment("TEX TEMP[0], IN[0], SAMP[0], 2D"), []Swizzle{{0, 1, 6, 3}},
			"swizzle of unit 0 has component 6, the limit is 5"},
		{"seventeen views", false, textureFragment("TEX TEMP[0], IN[0], SAMP[0], 2D"), make([]Swizzle, 17),
			"17 view swizzles, the limit is 16"},
	}
	probe := map[string]int{"2D array view of the probe": 5, "shadow view of the probe": 7}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text := tc.text
			if i, ok := probe[tc.name]; ok {
				text = recordedText(t, probeStream, i)
			}
			s := parseText(t, text)
			var err error
			if tc.vertex {
				_, err = vertexText(t, s, tc.views...)
			} else {
				_, err = fragmentText(t, s, tc.views...)
			}
			requireTGSIError(t, err, tc.want)
		})
	}
}

// TestTextureOpcodeValid verifies that naga accepts each form of the texture instructions.
func TestTextureOpcodeValid(t *testing.T) {
	fragments := []string{
		"TEX TEMP[0], IN[0], SAMP[0], 2D",
		"TEX TEMP[0].xz, -IN[0].yxzw, SAMP[0], 2D",
		"TEX_SAT TEMP[0], |IN[0]|, SAMP[0], 2D",
		"TXB TEMP[0], IN[0], SAMP[0], 2D",
		"TXB_SAT TEMP[0].w, IN[0].wzyx, SAMP[0], 2D",
	}
	for _, inst := range fragments {
		t.Run("fragment "+inst, func(t *testing.T) {
			text, err := fragmentText(t, parseText(t, textureFragment(inst)), Swizzle{SwizzleZero, 1, SwizzleOne, 0})
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
		})
	}
	for _, inst := range []string{"TEX TEMP[0], IN[0], SAMP[0], 2D", "TEX_SAT TEMP[0].xy, IN[0].zwzw, SAMP[0], 2D"} {
		t.Run("vertex "+inst, func(t *testing.T) {
			text, err := vertexText(t, parseText(t, textureVertex(inst)), Swizzle{2, 1, 0, 3})
			if err != nil {
				t.Fatal(err)
			}
			requireWGSL(t, text)
		})
	}
}
