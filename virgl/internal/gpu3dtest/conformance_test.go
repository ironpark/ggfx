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

package gpu3dtest

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"image"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// TestShaderSets verifies that the suite has each shader in each shader language, with the entry point of
// its stage, and that a language without shaders gives an error. A shader in SPIR-V is a module, so the test
// reads its header and its OpEntryPoint.
func TestShaderSets(t *testing.T) {
	for _, lang := range []gpu3d.ShaderLanguage{gpu3d.ShaderHLSL, gpu3d.ShaderMSL, gpu3d.ShaderSPIRV} {
		set, err := shadersFor(lang)
		if err != nil {
			t.Fatalf("language %d: %v", lang, err)
		}
		v := reflect.ValueOf(set)
		for i := range v.NumField() {
			name, text := v.Type().Field(i).Name, v.Field(i).String()
			entry, vertex := fragmentEntry, strings.HasSuffix(name, "VS")
			if vertex {
				entry = vertexEntry
			}
			desc := gpu3d.PipelineDesc{VertexSource: text, FragmentSource: text, VertexEntry: entry, FragmentEntry: entry}
			if err := desc.Validate(); err != nil {
				t.Errorf("language %d: the shader %s: %v", lang, name, err)
			}
			if lang != gpu3d.ShaderSPIRV {
				if !strings.Contains(text, entry+"(") {
					t.Errorf("language %d: the shader %s has no entry point %s", lang, name, entry)
				}
				if len(text) > gpu3d.MaxShaderBytes || gpu3d.IsSPIRV(text) {
					t.Errorf("language %d: the shader %s has %d bytes, the limit is %d, or it is a module", lang, name, len(text), gpu3d.MaxShaderBytes)
				}
				continue
			}
			if len(text) > gpu3d.MaxSPIRVBytes {
				t.Errorf("SPIR-V: the shader %s has %d bytes, the limit is %d", name, len(text), gpu3d.MaxSPIRVBytes)
			}
			m := parseModule(t, name, text)
			model, set := uint32(4), uint32(spirvFragmentSet) // the execution model Fragment
			if vertex {
				model, set = 0, spirvVertexSet // the execution model Vertex
			}
			if len(m.entries) != 1 || m.entries[0] != (moduleEntry{model: model, name: entry}) {
				t.Errorf("SPIR-V: the shader %s has the entry points %+v, want one of the model %d with the name %s", name, m.entries, model, entry)
			}
			if m.version != 0x00010600 {
				t.Errorf("SPIR-V: the shader %s has the version word %#08x, want SPIR-V 1.6", name, m.version)
			}
			want := map[string][][2]uint32{
				"depthVS":    {{set, 0}},
				"constantFS": {{set, 0}},
				"tableFS":    {{set, 0}},
				"sampleFS":   {{set, 1}, {set, 2}},
				"wideFS":     {{set, 3}, {set, 4}},
			}[name]
			if !slices.Equal(m.bindings, want) {
				t.Errorf("SPIR-V: the shader %s has the sets and bindings %v, want %v", name, m.bindings, want)
			}
			if m.pointSize != vertex {
				t.Errorf("SPIR-V: the shader %s writes a point size: %t, want %t", name, m.pointSize, vertex)
			}
		}
	}
	if _, err := shadersFor(gpu3d.ShaderSPIRV + 1); err == nil {
		t.Error("a language without shaders gave no error")
	}

	// A second call returns the same modules.
	a, errA := shadersFor(gpu3d.ShaderSPIRV)
	b, errB := shadersFor(gpu3d.ShaderSPIRV)
	if errA != nil || errB != nil || a != b {
		t.Errorf("two calls for SPIR-V differ, or give the errors %v and %v", errA, errB)
	}
	if _, err := compileSPIRV("fn broken(", ir.StageVertex); err == nil {
		t.Error("a WGSL text with an error gave a module")
	}
	if _, err := compileSPIRV(wgslShaders.plainVS, ir.StageFragment); err == nil {
		t.Error("a vertex shader gave a module of the fragment stage")
	}
}

// moduleEntry is an OpEntryPoint of a SPIR-V module.
type moduleEntry struct {
	model uint32 // execution model: 0 for Vertex, 4 for Fragment
	name  string
}

// moduleInfo holds what the tests read in a SPIR-V module.
type moduleInfo struct {
	version   uint32
	entries   []moduleEntry
	bindings  [][2]uint32 // descriptor set and binding of each resource, sorted
	pointSize bool        // a variable has the decoration BuiltIn PointSize
}

// parseModule reads a SPIR-V module. It fails the test for a module that is not whole words, that lacks the
// magic number, or whose instruction passes the end.
func parseModule(t *testing.T, name, module string) moduleInfo {
	t.Helper()
	if len(module) < 20 || len(module)%4 != 0 || !gpu3d.IsSPIRV(module) {
		t.Fatalf("SPIR-V: the shader %s of %d bytes has no header of a module", name, len(module))
	}
	words := make([]uint32, len(module)/4)
	for i := range words {
		words[i] = binary.LittleEndian.Uint32([]byte(module[4*i:]))
	}
	const (
		opEntryPoint  = 15
		opDecorate    = 71
		decBuiltIn    = 11
		decBinding    = 33
		decSet        = 34
		builtInPointS = 1
	)
	info := moduleInfo{version: words[1]}
	sets, binds := map[uint32]uint32{}, map[uint32]uint32{}
	for i := 5; i < len(words); {
		op, n := words[i]&0xffff, int(words[i]>>16)
		if n == 0 || i+n > len(words) {
			t.Fatalf("SPIR-V: the shader %s has an instruction of %d words at the word %d of %d", name, n, i, len(words))
		}
		args := words[i+1 : i+n]
		switch {
		case op == opEntryPoint && len(args) >= 3:
			var raw []byte
			for _, w := range args[2:] {
				raw = binary.LittleEndian.AppendUint32(raw, w)
			}
			text, _, _ := bytes.Cut(raw, []byte{0})
			info.entries = append(info.entries, moduleEntry{model: args[0], name: string(text)})
		case op == opDecorate && len(args) == 3 && args[1] == decSet:
			sets[args[0]] = args[2]
		case op == opDecorate && len(args) == 3 && args[1] == decBinding:
			binds[args[0]] = args[2]
		case op == opDecorate && len(args) == 3 && args[1] == decBuiltIn && args[2] == builtInPointS:
			info.pointSize = true
		}
		i += n
	}
	for id, set := range sets {
		b, ok := binds[id]
		if !ok {
			t.Fatalf("SPIR-V: the shader %s has a descriptor set without a binding", name)
		}
		info.bindings = append(info.bindings, [2]uint32{set, b})
	}
	slices.SortFunc(info.bindings, func(a, b [2]uint32) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	return info
}

// spirvValVariable names the environment variable that holds the command of spirv-val, the validator of
// SPIRV-Tools. The command reads a module from its standard input. An example runs the validator of a
// container: "docker run --rm -i IMAGE spirv-val". Without the variable, the test runs the spirv-val of
// PATH.
const spirvValVariable = "GGFX_SPIRV_VAL"

// TestShaderSetSPIRVValidator gives each SPIR-V module of the suite to spirv-val with the rules of Vulkan
// 1.3. The test needs spirv-val, see spirvValVariable.
func TestShaderSetSPIRVValidator(t *testing.T) {
	command := strings.Fields(os.Getenv(spirvValVariable))
	if len(command) == 0 {
		p, err := exec.LookPath("spirv-val")
		if err != nil {
			t.Skipf("no spirv-val in PATH, and %s is not set", spirvValVariable)
		}
		command = []string{p}
	}
	run := func(module string) ([]byte, error) {
		cmd := exec.Command(command[0], append(command[1:], "--target-env", "vulkan1.3")...)
		cmd.Stdin = strings.NewReader(module)
		return cmd.CombinedOutput()
	}
	set, err := shadersFor(gpu3d.ShaderSPIRV)
	if err != nil {
		t.Fatal(err)
	}
	// The validator must refuse a module, or the test proves nothing.
	if out, err := run(set.plainVS[:len(set.plainVS)-4]); err == nil {
		t.Fatalf("spirv-val accepts a module without its last word:\n%s", out)
	}
	v := reflect.ValueOf(set)
	for i := range v.NumField() {
		if out, err := run(v.Field(i).String()); err != nil {
			t.Errorf("spirv-val refuses the shader %s: %v\n%s", v.Type().Field(i).Name, err, out)
		}
	}
}

// TestStored verifies the bytes that the suite expects from a read of each format.
func TestStored(t *testing.T) {
	c := [4]byte{1, 2, 3, 4}
	for _, tc := range []struct {
		format gpu3d.Format
		want   []byte
	}{
		{gpu3d.FormatRGBA8, []byte{1, 2, 3, 4}},
		{gpu3d.FormatBGRA8, []byte{3, 2, 1, 4}},
		{gpu3d.FormatRGBX8, []byte{1, 2, 3, 255}},
		{gpu3d.FormatBGRX8, []byte{3, 2, 1, 255}},
		{gpu3d.FormatR8, []byte{1}},
	} {
		if got := stored(tc.format, c); !bytes.Equal(got, tc.want) || len(got) != tc.format.Size() {
			t.Errorf("stored(%d) = %v, want %v", tc.format, got, tc.want)
		}
	}
}

// TestCopied verifies the image that the suite expects after a copy with and without a flip.
func TestCopied(t *testing.T) {
	c := gpu3d.TextureCopy{SrcRect: image.Rect(10, 20, 14, 23), DstOrigin: image.Pt(2, 3)}
	plain := copied(gpu3d.FormatRGBA8, c)
	if got, want := plain(2, 3), copySource(10, 20); got != want {
		t.Errorf("first texel of the copy = %v, want %v", got, want)
	}
	if got, want := plain(5, 5), copySource(13, 22); got != want {
		t.Errorf("last texel of the copy = %v, want %v", got, want)
	}
	if got := plain(6, 5); got != copyFill {
		t.Errorf("texel outside the copy = %v, want %v", got, copyFill)
	}
	c.FlipY = true
	flipped := copied(gpu3d.FormatBGRX8, c)
	s := copySource(10, 22)
	if got, want := flipped(2, 3), [4]byte{s[2], s[1], s[0], 255}; got != want {
		t.Errorf("first texel of the flipped copy = %v, want %v", got, want)
	}
}

// TestQuadList verifies that the triangles of a quad are counterclockwise in clip space.
func TestQuadList(t *testing.T) {
	q := quadList(-1, -1, 1, 1, [3]float32{})
	if len(q) != 6 || len(vertexBytes(q)) != 6*vertexStride {
		t.Fatalf("%d vertices and %d bytes, want 6 and %d", len(q), len(vertexBytes(q)), 6*vertexStride)
	}
	for i := 0; i < len(q); i += 3 {
		a, b, c := q[i], q[i+1], q[i+2]
		if area := (b[0]-a[0])*(c[1]-a[1]) - (c[0]-a[0])*(b[1]-a[1]); area <= 0 {
			t.Errorf("triangle %d has the area %g, want a counterclockwise triangle", i/3, area)
		}
	}
}
