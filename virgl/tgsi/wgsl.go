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
	"math"
	"strings"
)

// maxVertexConstants is the largest number of constant vectors of a vertex shader.
// The sys vector follows the constants in a buffer of 65536 bytes.
const maxVertexConstants = 4095

// ConstCount returns the number of vectors in the constant buffer.
// It is the highest CONST index plus one, and at least one. A nil shader has one.
func ConstCount(s *Shader) int {
	n := 1
	if s == nil {
		return n
	}
	for _, d := range s.Decls {
		if d.File == FileConst && d.Last+1 > n {
			n = d.Last + 1
		}
	}
	return n
}

// outName returns the WGSL name of an OUT register.
func outName(index int) string {
	return fmt.Sprintf("o%d", index)
}

// regName returns the WGSL name of a register that an instruction reads or writes.
// Constants use the name of their buffer, constName.
func regName(file File, index int, constName string) (string, error) {
	switch file {
	case FileIn:
		return fmt.Sprintf("in%d", index), nil
	case FileOut:
		return outName(index), nil
	case FileTemp:
		return fmt.Sprintf("t%d", index), nil
	case FileImm:
		return fmt.Sprintf("imm%d", index), nil
	case FileConst:
		return fmt.Sprintf("%s.c[%d]", constName, index), nil
	}
	return "", fmt.Errorf("tgsi: register %s[%d] has no WGSL name", file, index)
}

// swizzleText returns the four letters of a swizzle, such as "xyzw".
func swizzleText(sw [4]uint8) string {
	const letters = "xyzw"
	return string([]byte{letters[sw[0]], letters[sw[1]], letters[sw[2]], letters[sw[3]]})
}

// operandText returns the WGSL text of a source operand in parentheses.
// The swizzle applies first, then abs, then neg: "-(abs(t0.xyzw))".
func operandText(o Operand, constName string) (string, error) {
	name, err := regName(o.File, o.Index, constName)
	if err != nil {
		return "", err
	}
	for _, c := range o.Swizzle {
		if c > 3 {
			return "", fmt.Errorf("tgsi: swizzle component %d of %s is not x, y, z or w", c, name)
		}
	}
	s := name + "." + swizzleText(o.Swizzle)
	if o.Abs {
		s = "abs(" + s + ")"
	}
	if o.Neg {
		s = "-(" + s + ")"
	}
	return "(" + s + ")", nil
}

// dotText returns the dot product of the leading components of a and b, splatted to a vector.
// The swizzle selects the components, such as ".xy" for DP2.
func dotText(a, b, swizzle string) string {
	return "vec4<f32>(dot(" + a + swizzle + ", " + b + swizzle + "))"
}

// compareText returns 1.0 where the comparison of a and b holds, and 0.0 elsewhere.
func compareText(a, b, op string) string {
	return "select(vec4<f32>(0.0), vec4<f32>(1.0), " + a + " " + op + " " + b + ")"
}

// exprText returns the WGSL expression of an opcode. Each argument is one parenthesized operand.
func exprText(op string, a []string) (string, error) {
	switch op {
	case "MOV":
		return a[0], nil
	case "ADD":
		return a[0] + " + " + a[1], nil
	case "MUL":
		return a[0] + " * " + a[1], nil
	case "MAD":
		return a[0] + " * " + a[1] + " + " + a[2], nil
	case "DP2":
		return dotText(a[0], a[1], ".xy"), nil
	case "DP3":
		return dotText(a[0], a[1], ".xyz"), nil
	case "DP4":
		return dotText(a[0], a[1], ".xyzw"), nil
	case "MIN":
		return "min(" + a[0] + ", " + a[1] + ")", nil
	case "MAX":
		return "max(" + a[0] + ", " + a[1] + ")", nil
	case "RCP":
		return "vec4<f32>(1.0 / " + a[0] + ".x)", nil
	case "RSQ":
		return "vec4<f32>(1.0 / sqrt(abs(" + a[0] + ".x)))", nil
	case "FLR":
		return "floor(" + a[0] + ")", nil
	case "FRC":
		return "fract(" + a[0] + ")", nil
	case "LRP":
		return a[0] + " * " + a[1] + " + (vec4<f32>(1.0) - " + a[0] + ") * " + a[2], nil
	case "SLT":
		return compareText(a[0], a[1], "<"), nil
	case "SGE":
		return compareText(a[0], a[1], ">="), nil
	case "CMP":
		return "select(" + a[2] + ", " + a[1] + ", " + a[0] + " < vec4<f32>(0.0))", nil
	}
	return "", fmt.Errorf("tgsi: opcode %s has no WGSL form", op)
}

// boolList returns the four flags of a write mask, x first.
func boolList(mask uint8) string {
	flags := make([]string, 4)
	for c := range flags {
		flags[c] = "false"
		if mask&(1<<c) != 0 {
			flags[c] = "true"
		}
	}
	return strings.Join(flags, ", ")
}

// storeText writes r to dst under mask. A full mask copies r. A partial mask keeps the other components.
func storeText(dst string, mask uint8) string {
	if mask == fullMask {
		return "  " + dst + " = r;\n"
	}
	return fmt.Sprintf("  %s = select(%s, r, vec4<bool>(%s));\n", dst, dst, boolList(mask))
}

// instText writes the statements of one instruction: the value in r, the clamp, and the store. A
// texture instruction applies the swizzle of its unit before the clamp. The vertex flag selects the
// sample of a vertex shader.
func instText(in Inst, vertex bool, constName string, views []Swizzle) (string, error) {
	want, ok := opSources[in.Op]
	if !ok {
		return "", fmt.Errorf("tgsi: opcode %s has no WGSL form", in.Op)
	}
	if want != len(in.Src) {
		return "", fmt.Errorf("tgsi: %s needs %d sources, got %d", in.Op, want, len(in.Src))
	}
	if in.Dst.File != FileOut && in.Dst.File != FileTemp {
		return "", fmt.Errorf("tgsi: %s destination %s must be OUT or TEMP", in.Op, in.Dst.File)
	}
	args := make([]string, len(in.Src))
	for i, o := range in.Src {
		text, err := operandText(o, constName)
		if err != nil {
			return "", err
		}
		args[i] = text
	}
	var expr, swizzle string
	if textureOps[in.Op] {
		expr = textureExpr(in, vertex, args[0])
		swizzle = swizzleLine(viewSwizzle(views, in.Unit))
	} else {
		var err error
		if expr, err = exprText(in.Op, args); err != nil {
			return "", err
		}
	}
	dst, err := regName(in.Dst.File, in.Dst.Index, constName)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  r = %s;\n", expr)
	b.WriteString(swizzle)
	if in.Sat {
		b.WriteString("  r = clamp(r, vec4<f32>(0.0), vec4<f32>(1.0));\n")
	}
	b.WriteString(storeText(dst, in.Dst.Mask))
	return b.String(), nil
}

// codeText writes the statements of the instructions of s. END writes nothing. Element u of views is
// the swizzle of the view at sampler unit u.
func codeText(s *Shader, constName string, views []Swizzle) (string, error) {
	var b strings.Builder
	for _, in := range s.Code {
		if in.Op == "END" {
			continue
		}
		text, err := instText(in, s.Vertex, constName, views)
		if err != nil {
			return "", err
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

// bitsList writes the bit pattern of each value as an unsigned number, such as 1065353216u.
func bitsList(v [4]float32) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = fmt.Sprintf("%du", math.Float32bits(x))
	}
	return strings.Join(parts, ", ")
}

// immText writes one let declaration for each immediate. The values keep their bit patterns.
func immText(s *Shader) string {
	var b strings.Builder
	for i, v := range s.Imms {
		fmt.Fprintf(&b, "  let imm%d = bitcast<vec4<f32>>(vec4<u32>(%s));\n", i, bitsList(v))
	}
	return b.String()
}

// varText declares one variable for each OUT and TEMP register, and the scratch variable r.
func varText(s *Shader) (string, error) {
	var b strings.Builder
	for _, file := range []File{FileOut, FileTemp} {
		for _, r := range registers(s, file) {
			name, err := regName(file, r.reg, "")
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "  var %s = vec4<f32>();\n", name)
		}
	}
	b.WriteString("  var r = vec4<f32>();\n")
	return b.String(), nil
}

// structText writes a struct with its members on one line.
func structText(name string, members []string) string {
	return "struct " + name + " { " + strings.Join(members, ", ") + " }\n"
}

// varyingMembers writes one struct member for each varying, in the order of links.
func varyingMembers(links []Link) []string {
	members := make([]string, 0, len(links))
	for _, v := range links {
		members = append(members, fmt.Sprintf("@location(%d) v%d: vec4<f32>", v.Location, v.Location))
	}
	return members
}

// vsOutText writes the output structure of a vertex shader: the position and the varyings.
func vsOutText(links []Link) string {
	members := append([]string{"@builtin(position) pos: vec4<f32>"}, varyingMembers(links)...)
	return structText("VSOut", members)
}

// positionReg returns the OUT register of POSITION[0]. validateVertex has verified that it exists.
func positionReg(s *Shader) int {
	for _, r := range registers(s, FileOut) {
		if r.semantic == "POSITION" && r.index == 0 {
			return r.reg
		}
	}
	return -1
}

// vertexParams writes the parameters of the vertex function: one for each IN register,
// at the location of its register number. Direct3D fills the missing components with 0, 0, 0, 1.
func vertexParams(s *Shader) string {
	var params []string
	for _, r := range registers(s, FileIn) {
		params = append(params, fmt.Sprintf("@location(%d) in%d: vec4<f32>", r.reg, r.reg))
	}
	return strings.Join(params, ", ")
}

// sameLinkage refuses a vertex linkage that does not list the varyings of the shader.
func sameLinkage(s *Shader, l Linkage) error {
	if !sameLinks(l.Vertex, Links(s)) {
		return fmt.Errorf("tgsi: VertexWGSL linkage does not match the varyings of the shader")
	}
	return nil
}

// VertexWGSL writes the WGSL text of a vertex shader. The output structure holds the varyings of l,
// which must be the varyings of s. The position lines flip y with sys.x and halve z with sys.y.
// Element u of views is the swizzle of the sampler view at unit u. A unit without an element keeps
// each component.
func VertexWGSL(s *Shader, l Linkage, views ...Swizzle) (string, error) {
	if err := requireStage(s, true, "VertexWGSL"); err != nil {
		return "", err
	}
	if err := validateVertex(s); err != nil {
		return "", err
	}
	if err := validateSamplers(s, views); err != nil {
		return "", err
	}
	if err := validateRegisterCount(s); err != nil {
		return "", err
	}
	if n := ConstCount(s); n > maxVertexConstants {
		return "", fmt.Errorf("tgsi: %d constant vectors, at most %d in a vertex shader", n, maxVertexConstants)
	}
	if err := validateLinkage(l); err != nil {
		return "", err
	}
	if err := sameLinkage(s, l); err != nil {
		return "", err
	}
	code, err := codeText(s, "vc", views)
	if err != nil {
		return "", err
	}
	vars, err := varText(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "struct VSConst { c: array<vec4<f32>, %d>, sys: vec4<f32> }\n", ConstCount(s))
	b.WriteString("@group(0) @binding(0) var<uniform> vc: VSConst;\n")
	b.WriteString(samplerText(s))
	b.WriteString(vsOutText(l.Vertex))
	fmt.Fprintf(&b, "@vertex fn vs_main(%s) -> VSOut {\n", vertexParams(s))
	b.WriteString(immText(s))
	b.WriteString(vars)
	b.WriteString("  var out: VSOut;\n")
	b.WriteString(code)
	fmt.Fprintf(&b, "  out.pos = %s;\n", outName(positionReg(s)))
	b.WriteString("  out.pos.y *= vc.sys.x;\n")
	b.WriteString("  if (vc.sys.y == 1.0) { out.pos.z = (out.pos.z + out.pos.w) * 0.5; }\n")
	for i, r := range varyingOuts(s) {
		fmt.Fprintf(&b, "  out.v%d = %s;\n", i, outName(r.reg))
	}
	b.WriteString("  return out;\n}\n")
	return b.String(), nil
}
