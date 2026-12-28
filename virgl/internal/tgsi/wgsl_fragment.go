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
)

// FragmentWGSL writes the WGSL text of a fragment shader. The linked inputs of s must equal
// l.Fragment. The input structure holds every varying of the vertex shader, also the unread ones.
// Direct3D 11 needs the same register order in both stages up to the last register that
// the pixel shader reads, so the two structures must list the same varyings. Element u of views is
// the swizzle of the sampler view at unit u. A unit without an element keeps each component.
func FragmentWGSL(s *Shader, l Linkage, views ...Swizzle) (string, error) {
	return FragmentWGSLWithOptions(s, l, WGSLOptions{}, views...)
}

// FragmentWGSLWithOptions is FragmentWGSL with the options o of the backend that compiles the text.
func FragmentWGSLWithOptions(s *Shader, l Linkage, o WGSLOptions, views ...Swizzle) (string, error) {
	if err := requireStage(s, false, "FragmentWGSL"); err != nil {
		return "", err
	}
	if err := validateRegisterCount(s); err != nil {
		return "", err
	}
	if err := validateFragmentProperties(s); err != nil {
		return "", err
	}
	if err := validateSamplers(s, views); err != nil {
		return "", err
	}
	if err := validateFragmentInputs(s); err != nil {
		return "", err
	}
	if err := validateLinkage(l); err != nil {
		return "", err
	}
	if !sameLinks(l.Fragment, linkedInputs(s, l.Vertex)) {
		return "", fmt.Errorf("tgsi: FragmentWGSL linkage does not match the linked inputs of the shader")
	}
	color, found, err := fragmentColor(s)
	if err != nil {
		return "", err
	}
	code, err := codeText(s, "fc", views, o)
	if err != nil {
		return "", err
	}
	vars, err := varText(s)
	if err != nil {
		return "", err
	}
	inputStruct, param := fsInputStruct(s, l)
	var b strings.Builder
	fmt.Fprintf(&b, "struct FSConst { c: array<vec4<u32>, %d> }\n", ConstCount(s))
	b.WriteString("@group(0) @binding(0) var<uniform> fc: FSConst;\n")
	b.WriteString(samplerText(s))
	b.WriteString(inputStruct)
	b.WriteString(roundHelpers(s, o))
	fmt.Fprintf(&b, "@fragment fn fs_main(%s) -> @location(0) vec4<f32> {\n", param)
	b.WriteString(fsInputLets(s, l))
	b.WriteString(immText(s))
	b.WriteString(vars)
	b.WriteString(code)
	if found {
		fmt.Fprintf(&b, "  return bitcast<vec4<f32>>(%s);\n}\n", outName(color))
	} else {
		b.WriteString("  return vec4<f32>();\n}\n")
	}
	return b.String(), nil
}

// validateFragmentProperties refuses a coordinate property that the writer does not support.
// FS_COORD_ORIGIN can be UPPER_LEFT (0) or LOWER_LEFT (1). A shader without the property has 0.
// A shader that reads the POSITION input must declare LOWER_LEFT, and the writer reads the position
// as it is. The kill recording shows that with LOWER_LEFT, the y of the position is the row of the
// resource plus 0.5, for both signs of the viewport scale y. Mesa puts the flip of y in the program,
// with constants. No recording reads the position with UPPER_LEFT, so the writer refuses that pair.
// FS_COORD_PIXEL_CENTER must be HALF_INTEGER (0). Other properties, such as
// FS_COLOR0_WRITES_ALL_CBUFS, are ignored.
func validateFragmentProperties(s *Shader) error {
	origin, ok := s.Properties["FS_COORD_ORIGIN"]
	if ok && origin != 0 && origin != 1 {
		return fmt.Errorf("tgsi: property FS_COORD_ORIGIN is %d, only 0 and 1 are supported", origin)
	}
	if origin != 1 && hasPosition(registers(s, FileIn)) {
		return fmt.Errorf("tgsi: the POSITION input needs the property FS_COORD_ORIGIN LOWER_LEFT, the origin is %d", origin)
	}
	if v, ok := s.Properties["FS_COORD_PIXEL_CENTER"]; ok && v != 0 {
		return fmt.Errorf("tgsi: property FS_COORD_PIXEL_CENTER is %d, only 0 is supported", v)
	}
	return nil
}

// fragmentColor returns the OUT register of COLOR[0], and whether the shader declares one.
// COLOR[1] and higher are declared and ignored. A shader without COLOR[0] returns zero.
func fragmentColor(s *Shader) (int, bool, error) {
	color, found := -1, 0
	for _, r := range registers(s, FileOut) {
		switch {
		case r.semantic == "":
			return -1, false, fmt.Errorf("tgsi: OUT[%d] has no semantic", r.reg)
		case r.semantic == "COLOR" && r.index == 0:
			color = r.reg
			found++
		case r.semantic == "COLOR":
			// COLOR[1] and higher are declared and ignored.
		default:
			return -1, false, fmt.Errorf("tgsi: OUT semantic %s is not supported in a fragment shader", r.semantic)
		}
	}
	if found > 1 {
		return -1, false, fmt.Errorf("tgsi: COLOR[0] is declared twice")
	}
	return color, found == 1, nil
}

// fsInputStruct writes the input structure and returns the text of the parameter.
// A shader without IN registers has neither a structure nor a parameter.
// A structure without members is not written, and its function has no parameter.
func fsInputStruct(s *Shader, l Linkage) (string, string) {
	ins := registers(s, FileIn)
	if len(ins) == 0 {
		return "", ""
	}
	var members []string
	if hasPosition(ins) {
		members = append(members, "@builtin(position) pos: vec4<f32>")
	}
	members = append(members, varyingMembers(l.Vertex)...)
	if len(members) == 0 {
		return "", ""
	}
	return structText("FSIn", members), "fin: FSIn"
}

// hasPosition reports whether one of the IN registers is the POSITION input.
func hasPosition(ins []sigReg) bool {
	for _, r := range ins {
		if r.semantic == "POSITION" {
			return true
		}
	}
	return false
}

// fsInputLets writes one let declaration for each IN register.
func fsInputLets(s *Shader, l Linkage) string {
	var b strings.Builder
	for _, r := range registers(s, FileIn) {
		fmt.Fprintf(&b, "  let in%d = %s;\n", r.reg, fsInputValue(r, l))
	}
	return b.String()
}

// fsInputValue returns the value of an IN register: the position, a linked varying, or a constant.
// A register without a varying partner has the constant (0, 0, 0, 1).
func fsInputValue(r sigReg, l Linkage) string {
	if r.semantic == "POSITION" {
		return "fin.pos"
	}
	if i := findLink(l.Vertex, r.semantic, r.index); i >= 0 {
		return fmt.Sprintf("fin.v%d", l.Vertex[i].Location)
	}
	return "vec4<f32>(0.0, 0.0, 0.0, 1.0)"
}
